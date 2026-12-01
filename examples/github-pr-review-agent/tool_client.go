package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"strings"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
)

type GitHubToolClient struct {
	HTTPClient *http.Client
	Agent      *PRReviewAgent
}

func NewGitHubToolClient(client *http.Client, agent *PRReviewAgent) *GitHubToolClient {
	return &GitHubToolClient{client, agent}
}

type ToolCallError struct{ Code, Message string }

func (e *ToolCallError) Error() string { return e.Code + ": " + e.Message }

type CreatePRReviewRequest struct {
	PosterID       string                `json:"poster_id,omitempty"`
	ProfileID      string                `json:"profile_id"`
	ProfileVersion string                `json:"profile_version"`
	PullNumber     int                   `json:"pull_request_number"`
	CommitID       string                `json:"head_commit_sha"`
	Event          string                `json:"event"`
	Body           string                `json:"body"`
	ReviewKey      string                `json:"review_key"`
	Comments       []GitHubReviewComment `json:"comments,omitempty"`
}

type GitHubReviewComment struct {
	AllowSourceReply bool   `json:"allow_source_reply,omitempty"`
	Path             string `json:"path"`
	Line             int    `json:"line"`
	Side             string `json:"side"`
	Body             string `json:"body"`
}

type CreatePRReviewResponse struct {
	ID                int64  `json:"review_id"`
	HTMLURL           string `json:"url"`
	State             string `json:"state"`
	Disposition       string `json:"disposition"`
	PositionsVerified bool   `json:"positions_verified"`
}

type changesPage struct {
	ProfileID      string `json:"profile_id"`
	ProfileVersion string `json:"profile_version"`
	MergeBase      string `json:"merge_base_sha"`
	PR             struct {
		Number         int    `json:"number"`
		Title          string `json:"title"`
		Body           string `json:"body"`
		State          string `json:"state"`
		HeadSHA        string `json:"head_sha"`
		BaseSHA        string `json:"base_sha"`
		BaseRepository string `json:"base_repository"`
	} `json:"pull_request"`
	Files         []ChangedFileEntry `json:"files"`
	HasMore       bool               `json:"has_more"`
	Cursor        string             `json:"next_cursor"`
	Complete      bool               `json:"complete"`
	RawOffset     *int               `json:"raw_returned_offset"`
	RawCount      *int               `json:"raw_returned_count"`
	Total         *int               `json:"upstream_changed_files"`
	ScopeFiltered bool               `json:"scope_filtered"`
}

func (p changesPage) continuesInventory(offset, total int, first bool) bool {
	if p.RawOffset == nil && p.RawCount == nil && p.Total == nil {
		return first && !p.HasMore && p.Complete
	}
	if p.RawOffset == nil || p.RawCount == nil || p.Total == nil || *p.RawOffset != offset || *p.Total != total {
		return false
	}
	count := *p.RawCount
	if count < len(p.Files) || (!p.ScopeFiltered && count != len(p.Files)) || count > total-offset {
		return false
	}
	if p.HasMore {
		return count > 0 && count < total-offset
	}
	return count == total-offset && (!first || p.Complete)
}

func (c *GitHubToolClient) ResolveProfile(ctx context.Context, input ReviewPRInput) (RepositoryProfile, error) {
	var out struct {
		Profiles []RepositoryProfile `json:"profiles"`
	}
	if err := c.callCapability(ctx, "list_repository_profiles", struct{}{}, &out); err != nil {
		return RepositoryProfile{}, err
	}
	var matches []RepositoryProfile
	for _, p := range out.Profiles {
		if input.ProfileID != "" && p.ID != input.ProfileID {
			continue
		}
		if strings.EqualFold(p.Repository, input.Owner+"/"+input.Repo) {
			matches = append(matches, p)
		}
	}
	if len(matches) != 1 {
		return RepositoryProfile{}, fmt.Errorf("repository/profile must resolve unambiguously to %s/%s", input.Owner, input.Repo)
	}
	return matches[0], nil
}

func (c *GitHubToolClient) Changes(ctx context.Context, profile RepositoryProfile, number int, cursor string) (changesPage, error) {
	var page changesPage
	err := c.callCapability(ctx, "get_pull_request_changes", map[string]any{"profile_id": profile.ID, "pull_request_number": number, "page_size": 100, "cursor": cursor}, &page)
	return page, err
}

func (c *GitHubToolClient) GetPRBundle(ctx context.Context, input ReviewPRInput) (PRBundleManifest, error) {
	profile, err := c.ResolveProfile(ctx, input)
	if err != nil {
		return PRBundleManifest{}, err
	}
	bundle := PRBundleManifest{Profile: profile, Owner: input.Owner, Repo: input.Repo, PullNumber: input.PullNumber}
	// The provider's complete flag describes a single page. Multi-page
	// inventories need a contiguous sequence ending at the same upstream total.
	nextOffset, total := 0, -1
	pagesVerified := true
	cursor := ""
	for pageNo := 0; ; pageNo++ {
		page, err := c.Changes(ctx, profile, input.PullNumber, cursor)
		if err != nil {
			return bundle, err
		}
		if page.ProfileVersion != profile.Version || page.ProfileID != profile.ID || !strings.EqualFold(page.PR.BaseRepository, profile.Repository) {
			return bundle, fmt.Errorf("repository/profile changed while reading PR")
		}
		if pageNo == 0 {
			bundle.HeadSHA = page.PR.HeadSHA
			bundle.BaseSHA = page.PR.BaseSHA
			bundle.MergeBaseSHA = page.MergeBase
			bundle.Title = page.PR.Title
			bundle.Body = page.PR.Body
			bundle.State = page.PR.State
		}
		if bundle.HeadSHA != page.PR.HeadSHA || bundle.BaseSHA != page.PR.BaseSHA || bundle.MergeBaseSHA != page.MergeBase {
			return bundle, fmt.Errorf("PR changed during pagination")
		}
		if pageNo == 0 && page.Total != nil {
			total = *page.Total
		}
		pagesVerified = pagesVerified && page.continuesInventory(nextOffset, total, pageNo == 0)
		if pagesVerified && page.RawCount != nil {
			nextOffset += *page.RawCount
		}
		bundle.ChangedFiles = append(bundle.ChangedFiles, page.Files...)
		if len(bundle.ChangedFiles) > c.Agent.Config.MaxFiles {
			bundle.ChangedFiles = bundle.ChangedFiles[:c.Agent.Config.MaxFiles]
			bundle.InventoryIncomplete = true
			bundle.Gaps = append(bundle.Gaps, SkippedFile{"(changes)", "file limit reached"})
			break
		}
		if page.ScopeFiltered {
			bundle.InventoryIncomplete = true
			bundle.Gaps = append(bundle.Gaps, SkippedFile{"(changes)", "repository scope excludes changed files"})
		}
		if !page.HasMore {
			if !pagesVerified {
				bundle.InventoryIncomplete = true
				bundle.Gaps = append(bundle.Gaps, SkippedFile{"(changes)", "changed-file coverage incomplete"})
			}
			break
		}
		if pageNo >= 29 || page.Cursor == "" || page.Cursor == cursor {
			return bundle, fmt.Errorf("changed-file pagination exceeded its bound")
		}
		cursor = page.Cursor
	}
	if bundle.State != "open" {
		return bundle, fmt.Errorf("PR is not open")
	}
	if input.HeadSHA != "" && input.HeadSHA != bundle.HeadSHA {
		return bundle, fmt.Errorf("STALE_HEAD: queued PR head has changed")
	}
	if bundle.MergeBaseSHA == "" {
		return bundle, fmt.Errorf("merge-base evidence unavailable")
	}
	for pageNo := 1; pageNo <= 10; pageNo++ {
		var page struct {
			PR struct {
				HeadSHA string `json:"head_sha"`
			} `json:"pull_request"`
			Reviews          []ExistingComment `json:"reviews"`
			Comments         []ExistingComment `json:"review_comments"`
			Issues           []ExistingComment `json:"issue_comments"`
			ReviewsMore      bool              `json:"reviews_has_more"`
			CommentsMore     bool              `json:"review_comments_has_more"`
			IssuesMore       bool              `json:"issue_comments_has_more"`
			ScopeFiltered    bool              `json:"scope_filtered"`
			DirectHeadParent string            `json:"direct_head_parent"`
		}
		if err := c.callCapability(ctx, "list_pull_request_comments", map[string]any{"profile_id": profile.ID, "pull_request_number": input.PullNumber, "page": pageNo, "page_size": 100, "identify_poster": reviewerPosterID}, &page); err != nil {
			bundle.Gaps = append(bundle.Gaps, SkippedFile{"(discussion)", err.Error()})
			break
		}
		if page.PR.HeadSHA != bundle.HeadSHA {
			return bundle, fmt.Errorf("PR head changed during discussion read")
		}
		if validWebhookHead(page.DirectHeadParent) {
			if bundle.DirectHeadParent != "" && bundle.DirectHeadParent != page.DirectHeadParent {
				return bundle, fmt.Errorf("PR ancestry changed during discussion read")
			}
			bundle.DirectHeadParent = page.DirectHeadParent
		}
		bundle.Comments = append(bundle.Comments, page.Reviews...)
		bundle.Comments = append(bundle.Comments, page.Comments...)
		bundle.Comments = append(bundle.Comments, page.Issues...)
		if page.ScopeFiltered {
			bundle.Gaps = append(bundle.Gaps, SkippedFile{"(discussion)", "comments filtered by scope"})
		}
		if !page.ReviewsMore && !page.CommentsMore && !page.IssuesMore {
			break
		}
		if pageNo == 10 {
			bundle.Gaps = append(bundle.Gaps, SkippedFile{"(discussion)", "pagination limit reached"})
		}
	}
	return bundle, nil
}

func (c *GitHubToolClient) ReadFile(ctx context.Context, profile, sha, path string) (string, error) {
	var out struct {
		Text string `json:"content_text"`
		SHA  string `json:"source_commit_sha"`
		Path string `json:"path"`
		Size int    `json:"size_bytes"`
	}
	err := c.callCapability(ctx, "read_repository_file", map[string]any{"profile_id": profile, "source_commit_sha": sha, "path": path, "max_bytes": 4 << 20}, &out)
	if err != nil {
		return "", err
	}
	if out.SHA != sha || out.Path != path || len(out.Text) != out.Size {
		return "", fmt.Errorf("file identity/size mismatch")
	}
	return out.Text, nil
}

func (c *GitHubToolClient) CreatePRReview(ctx context.Context, req CreatePRReviewRequest) (CreatePRReviewResponse, error) {
	// Older retained drafts already have a content-bound idempotency key. Refuse
	// an unsafe payload rather than changing its bytes during reconciliation.
	for _, comment := range req.Comments {
		if publicationText(comment.Path) != comment.Path || publicationText(comment.Body) != comment.Body {
			return CreatePRReviewResponse{}, &ToolCallError{"SENSITIVE_REVIEW", "retained comment contains credential material; create a fresh review"}
		}
	}
	if publicationText(req.Body) != req.Body {
		return CreatePRReviewResponse{}, &ToolCallError{"SENSITIVE_REVIEW", "retained review contains credential material; create a fresh review"}
	}
	var out CreatePRReviewResponse
	err := c.callCapability(ctx, "create_pull_request_review", req, &out)
	if err == nil && (out.ID <= 0 || out.HTMLURL == "" || (out.Disposition != "created" && out.Disposition != "existing")) {
		err = fmt.Errorf("publication returned no confirmed receipt")
	}
	return out, err
}

func (c *GitHubToolClient) callCapability(ctx context.Context, capability string, input, output any) error {
	return c.callService(ctx, "github-repository-tool", capability, input, output)
}

func (c *GitHubToolClient) callService(ctx context.Context, name, capability string, input, output any) (err error) {
	defer func() {
		if err != nil {
			telemetry.RecordSpanError(ctx, err)
		}
	}()
	if c.Agent == nil {
		return fmt.Errorf("discovery not ready")
	}
	discovery := c.Agent.GetDiscovery()
	if discovery == nil {
		return fmt.Errorf("discovery not ready")
	}
	services, err := discovery.FindService(ctx, name)
	if err != nil {
		return err
	}
	// Discovery implementations may share a Redis keyspace across namespaces.
	// Resolve membership and the public endpoint before choosing a replica.
	svc := selectProvider(services, c.Agent.Config.Namespace, name, capability)
	if svc == nil {
		return fmt.Errorf("no healthy %s registered", name)
	}
	endpoint := capabilityEndpoint(svc, capability)
	body, err := json.Marshal(input)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("http://%s:%d%s", svc.Address, svc.Port, endpoint), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// The task may have its own request ID and a retained caller, including when a worker runs it.
	baggage := telemetry.GetBaggage(ctx)
	requestID := baggage["request_id"]
	if requestID == "" {
		requestID = core.GetRequestID(ctx)
	}
	originalRequestID := baggage["original_request_id"]
	if caller, ok := core.IncomingCallFromContext(ctx); ok && caller.OriginalRequestID != "" {
		originalRequestID = caller.OriginalRequestID
	}
	if originalRequestID == "" {
		originalRequestID = core.GetOriginalRequestID(ctx)
	}
	if requestID != "" {
		req.Header.Set("X-TruvaG3-Request-ID", requestID)
		if originalRequestID != "" {
			req.Header.Set("X-TruvaG3-Original-Request-ID", originalRequestID)
		}
	}
	req.Header.Set("X-TruvaG3-Agent-Name", reviewerPosterID)
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20+1))
	if err != nil {
		return err
	}
	if len(raw) > 32<<20 {
		return fmt.Errorf("tool response too large")
	}
	var wrapper struct {
		Success bool            `json:"success"`
		Data    json.RawMessage `json:"data"`
		Error   *core.ToolError `json:"error"`
	}
	if err = json.Unmarshal(raw, &wrapper); err != nil {
		return fmt.Errorf("invalid tool envelope: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !wrapper.Success {
		if wrapper.Error != nil {
			return &ToolCallError{wrapper.Error.Code, wrapper.Error.Message}
		}
		return fmt.Errorf("%s.%s failed: HTTP %d", name, capability, resp.StatusCode)
	}
	if len(wrapper.Data) == 0 || string(wrapper.Data) == "null" {
		return fmt.Errorf("tool returned no data")
	}
	return json.Unmarshal(wrapper.Data, output)
}

func selectProvider(services []*core.ServiceInfo, namespace, name, capability string) *core.ServiceInfo {
	var fallback *core.ServiceInfo
	for _, s := range services {
		if s == nil || s.Name != name || s.Health == core.HealthUnhealthy {
			continue
		}
		registered, _ := s.Metadata["namespace"].(string)
		if registered != namespace || capabilityEndpoint(s, capability) == "" {
			continue
		}
		if s.Health == core.HealthHealthy {
			return s
		}
		if fallback == nil {
			fallback = s
		}
	}
	return fallback
}

func capabilityEndpoint(svc *core.ServiceInfo, name string) string {
	for _, cap := range svc.Capabilities {
		if !cap.Internal && cap.Name == name {
			return cap.Endpoint
		}
	}
	return ""
}
