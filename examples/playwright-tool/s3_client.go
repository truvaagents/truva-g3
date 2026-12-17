package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/truvaagents/truva-g3/telemetry"
)

// S3Client handles all S3/MinIO operations: upload, download, listing, and pre-signed URLs.
type S3Client struct {
	client        *s3.Client
	presignClient *s3.PresignClient
	bucket        string
	endpoint      string
}

// NewS3Client creates an S3 client configured for MinIO or AWS S3.
// When S3_ENDPOINT is set, uses path-style addressing for MinIO compatibility.
// When S3_ENDPOINT is empty, uses standard AWS SDK credential chain and virtual-hosted-style.
func NewS3Client(endpoint, bucket, accessKey, secretKey, region string) (*S3Client, error) {
	opts := []func(*config.LoadOptions) error{
		config.WithRegion(region), config.WithHTTPClient(telemetry.NewTracedHTTPClient(nil)),
	}
	if endpoint != "" || (accessKey != "" && secretKey != "") {
		opts = append(opts, config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(accessKey, secretKey, "")))
	}
	cfg, err := config.LoadDefaultConfig(context.Background(), opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}

	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
			o.UsePathStyle = true // Required for MinIO path-style addressing
		}
		// Real AWS S3 uses virtual-hosted-style by default — no override needed
	})

	return &S3Client{
		client:        client,
		presignClient: s3.NewPresignClient(client),
		bucket:        bucket,
		endpoint:      endpoint,
	}, nil
}

// Resolve artifacts relative to this run, including during the open itself.
func (c *S3Client) uploadFile(ctx context.Context, root *os.Root, key, filePath string) (size int64, retErr error) {
	file, err := root.Open(filePath)
	if err != nil {
		return 0, fmt.Errorf("open artifact: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, file.Close()) }()
	stat, err := file.Stat()
	if err != nil {
		return 0, fmt.Errorf("failed to stat file %s: %w", filePath, err)
	}

	if !stat.Mode().IsRegular() {
		return 0, errors.New("expected a regular artifact file")
	}
	contentType := inferContentType(filePath)

	_, err = c.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      &c.bucket,
		Key:         &key,
		Body:        file,
		ContentType: &contentType,
	})
	if err != nil {
		return 0, fmt.Errorf("failed to upload to S3 key %s: %w", key, err)
	}

	return stat.Size(), nil
}

// UploadContent uploads string content to S3
func (c *S3Client) UploadContent(ctx context.Context, key string, content string, contentType string) error {
	_, err := c.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      &c.bucket,
		Key:         &key,
		Body:        strings.NewReader(content),
		ContentType: &contentType,
	})
	if err != nil {
		return fmt.Errorf("failed to upload content to S3 key %s: %w", key, err)
	}
	return nil
}

// UploadDirectory uploads regular files only. A test may leave links or
// special files in its output tree. Never follow them into other directories.
func (c *S3Client) UploadDirectory(ctx context.Context, prefix, dir string) (artifacts []ArtifactInfo, retErr error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("invalid artifact directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, root.Close()) }()
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		key := prefix + "/" + path
		size, err := c.uploadFile(ctx, root, key, filepath.FromSlash(path))
		if err != nil {
			return err
		}
		artifacts = append(artifacts, ArtifactInfo{Type: inferArtifactType(path), Name: filepath.Base(path), SizeBytes: size, S3Key: key})
		return nil
	})
	return artifacts, err
}

// GeneratePresignedURL creates a time-limited GET URL for an S3 object
func (c *S3Client) GeneratePresignedURL(ctx context.Context, key string, expiry time.Duration) (string, error) {
	presignResult, err := c.presignClient.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: &c.bucket,
		Key:    &key,
	}, s3.WithPresignExpires(expiry))
	if err != nil {
		return "", fmt.Errorf("failed to generate pre-signed URL for %s: %w", key, err)
	}
	return presignResult.URL, nil
}

// ListObjects lists all objects under a given prefix
func (c *S3Client) ListObjects(ctx context.Context, prefix string) ([]ArtifactInfo, error) {
	var artifacts []ArtifactInfo

	input := &s3.ListObjectsV2Input{
		Bucket: &c.bucket,
		Prefix: &prefix,
	}

	output, err := c.client.ListObjectsV2(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("failed to list objects with prefix %s: %w", prefix, err)
	}

	for _, obj := range output.Contents {
		key := *obj.Key
		artifacts = append(artifacts, ArtifactInfo{
			Type:      inferArtifactType(key),
			Name:      filepath.Base(key),
			SizeBytes: *obj.Size,
			S3Key:     key,
		})
	}

	return artifacts, nil
}

// GetContent downloads an object's content as a string
func (c *S3Client) GetContent(ctx context.Context, key string) (content string, retErr error) {
	output, err := c.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: &c.bucket,
		Key:    &key,
	})
	if err != nil {
		return "", fmt.Errorf("failed to get S3 object %s: %w", key, err)
	}
	defer func() { retErr = errors.Join(retErr, output.Body.Close()) }()

	data, err := io.ReadAll(output.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read S3 object %s: %w", key, err)
	}
	return string(data), nil
}

// inferContentType returns a MIME type based on file extension
func inferContentType(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".zip":
		return "application/zip"
	case ".json":
		return "application/json"
	case ".ts":
		return "text/typescript"
	case ".html":
		return "text/html"
	default:
		return "application/octet-stream"
	}
}

// inferArtifactType categorizes an artifact based on its path/name
func inferArtifactType(path string) string {
	lower := strings.ToLower(path)
	if strings.Contains(lower, "screenshot") || strings.HasSuffix(lower, ".png") || strings.HasSuffix(lower, ".jpg") {
		return "screenshot"
	}
	if strings.Contains(lower, "trace") || strings.HasSuffix(lower, ".zip") {
		return "trace"
	}
	if strings.HasSuffix(lower, ".ts") || strings.HasSuffix(lower, ".js") {
		return "script"
	}
	return "other"
}
