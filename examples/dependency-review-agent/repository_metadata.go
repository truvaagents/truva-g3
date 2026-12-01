package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
)

type profileIdentity struct {
	ID           string `json:"profile_id"`
	Version      string `json:"profile_version"`
	Repository   string `json:"repository"`
	RepositoryID int64  `json:"repository_id"`
}

type revisionReceipt struct {
	profileIdentity
	Ref string `json:"ref"`
	SHA string `json:"source_commit_sha"`
}

var (
	errProfileSelection = errors.New("repository profile did not resolve uniquely")
	errProfileMissing   = errors.New("no configured profile matches the requested owner/repository")
	errResourceMissing  = errors.New("repository resource was not found")
)

// Select both metadata endpoints on the same healthy provider replica.
func metadataEndpoints(services []*core.ServiceInfo, namespace, operation string) (string, string) {
	for _, service := range services {
		if service == nil || service.Name != repositoryTool || service.Health != core.HealthHealthy || !inReadNamespace(service, namespace) {
			continue
		}
		var profilesURL, operationURL string
		for _, cap := range service.Capabilities {
			if cap.Internal || !strings.HasPrefix(cap.Endpoint, "/") {
				continue
			}
			endpoint := url.URL{Scheme: "http", Host: net.JoinHostPort(service.Address, strconv.Itoa(service.Port)), Path: cap.Endpoint}
			switch cap.Name {
			case "list_repository_profiles":
				profilesURL = endpoint.String()
			case operation:
				operationURL = endpoint.String()
			}
		}
		if profilesURL != "" && operationURL != "" {
			return profilesURL, operationURL
		}
	}
	return "", ""
}

// The profile and the requested metadata endpoint come from the same registered replica.
func (a *dependencyAgent) resolveReviewProfile(ctx context.Context, owner, repo, profileID, operation string) (profileIdentity, string, error) {
	services, err := a.reads.Discovery.FindService(ctx, repositoryTool)
	if err != nil {
		return profileIdentity{}, "", err
	}
	profilesURL, operationURL := metadataEndpoints(services, a.reads.namespace, operation)
	if profilesURL == "" {
		return profileIdentity{}, "", errNotReady
	}

	var catalog struct {
		Profiles []profileIdentity `json:"profiles"`
	}
	if err := a.readMetadata(ctx, profilesURL, struct{}{}, &catalog); err != nil {
		return profileIdentity{}, "", err
	}
	var matches []profileIdentity
	for _, profile := range catalog.Profiles {
		if strings.EqualFold(profile.Repository, owner+"/"+repo) && (profileID == "" || profile.ID == profileID) {
			matches = append(matches, profile)
		}
	}
	if len(matches) == 0 {
		return profileIdentity{}, "", errProfileMissing
	}
	if len(matches) != 1 {
		return profileIdentity{}, "", errProfileSelection
	}
	profile := matches[0]
	if profile.ID == "" || profile.Version == "" || profile.RepositoryID <= 0 {
		return profileIdentity{}, "", errors.New("repository profile has incomplete identity")
	}

	return profile, operationURL, nil
}

func (a *dependencyAgent) readMetadata(ctx context.Context, endpoint string, input, output any) error {
	raw, err := json.Marshal(input)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	baggage := telemetry.GetBaggage(ctx)
	requestID := baggage["request_id"]
	originalRequestID := baggage["original_request_id"]
	if requestID == "" {
		requestID = core.GetRequestID(ctx)
	}
	if originalRequestID == "" {
		originalRequestID = core.GetOriginalRequestID(ctx)
	}
	// Metadata can be fetched before a managed execution assigns its own ID.
	if caller, ok := core.IncomingCallFromContext(ctx); ok {
		if requestID == "" {
			requestID = caller.RequestID
		}
		if originalRequestID == "" {
			originalRequestID = caller.OriginalRequestID
		}
	}
	if requestID != "" {
		req.Header.Set("X-TruvaG3-Request-ID", requestID)
		if originalRequestID != "" {
			req.Header.Set("X-TruvaG3-Original-Request-ID", originalRequestID)
		}
	}
	req.Header.Set("X-TruvaG3-Agent-Name", serviceName)
	resp, err := a.repositoryHTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	const maxMetadataBytes = 1 << 20
	raw, err = io.ReadAll(io.LimitReader(resp.Body, maxMetadataBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > maxMetadataBytes {
		return errors.New("repository metadata exceeded its limit")
	}
	var envelope struct {
		Success bool            `json:"success"`
		Data    json.RawMessage `json:"data"`
		Error   *core.ToolError `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return err
	}
	if resp.StatusCode == http.StatusConflict && envelope.Error != nil && envelope.Error.Code == "PR_COMPARISON_CHANGED" {
		return errTargetChanged
	}
	if resp.StatusCode == http.StatusNotFound && envelope.Error != nil && envelope.Error.Code == "RESOURCE_NOT_FOUND_OR_INACCESSIBLE" {
		return errResourceMissing
	}
	if resp.StatusCode == http.StatusTooManyRequests && !envelope.Success && envelope.Error != nil &&
		envelope.Error.Category == core.CategoryRateLimit {
		problem := &core.ToolError{
			Code: envelope.Error.Code, Category: core.CategoryRateLimit,
			Message: "The upstream service rate-limited this request", Retryable: envelope.Error.Retryable,
		}
		if seconds, err := strconv.ParseUint(envelope.Error.Details["retry_after"], 10, 63); err == nil && seconds > 0 {
			problem.Details = map[string]string{"retry_after": strconv.FormatUint(seconds, 10)}
		}
		return problem
	}
	if resp.StatusCode != http.StatusOK || !envelope.Success || envelope.Error != nil {
		if envelope.Error != nil && (envelope.Error.Category == core.CategoryInputError ||
			envelope.Error.Category == core.CategoryNotFound || envelope.Error.Category == core.CategoryRateLimit) {
			return &core.ToolError{Code: envelope.Error.Code, Category: envelope.Error.Category,
				Message: "the downstream tool could not complete the read", Retryable: envelope.Error.Retryable}
		}
		return errors.New("repository metadata read failed")
	}
	return json.Unmarshal(envelope.Data, output)
}
