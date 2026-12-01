package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

const maxWebhookBytes = 10 * 1024 * 1024

type pullRequestEvent struct {
	Action      string `json:"action"`
	Number      int    `json:"number"`
	PullRequest struct {
		Number int  `json:"number"`
		Draft  bool `json:"draft"`
		Head   struct {
			SHA string `json:"sha"`
		} `json:"head"`
	} `json:"pull_request"`
	Repository struct {
		ID       int64  `json:"id"`
		FullName string `json:"full_name"`
		Name     string `json:"name"`
		Owner    struct {
			Login string `json:"login"`
		} `json:"owner"`
	} `json:"repository"`
}

// handleGitHubWebhook receives pull_request webhooks, verifies the HMAC
// signature and persists a review intent that any worker can claim.
func (a *PRReviewAgent) handleGitHubWebhook(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	const op = "github_webhook"
	reqID := requestID(r)
	w, complete := a.observeReviewRequest(w, r, op)
	defer complete()

	if r.Method != http.MethodPost {
		err := fmt.Errorf("method %s not allowed", r.Method)
		a.recordWebhookError(ctx, w, op, "method_not_allowed", "method not allowed",
			http.StatusMethodNotAllowed, reqID, err)
		return
	}
	if !a.Config.WebhookEnabled {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"status": "disabled",
			"reason": "webhook-triggered reviews are disabled",
		})
		return
	}

	// Signature verification needs the raw bytes.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBytes))
	if err != nil {
		a.recordWebhookError(ctx, w, op, "body_read_error",
			"request body too large or unreadable",
			http.StatusBadRequest, reqID, err)
		return
	}

	if !verifyGitHubSignature(body, r.Header.Get("X-Hub-Signature-256"), a.Config.WebhookSecret) {
		err := fmt.Errorf("HMAC SHA-256 signature did not match")
		a.recordWebhookError(ctx, w, op, "invalid_signature", "invalid signature",
			http.StatusUnauthorized, reqID, err)
		return
	}

	if kind := r.Header.Get("X-GitHub-Event"); kind == "pull_request_review_comment" || kind == "issue_comment" {
		a.handleCommentWebhook(w, r, body, kind)
		return
	}
	if r.Header.Get("X-GitHub-Event") != "pull_request" {
		a.Logger.InfoWithContext(ctx, op+": skipped (non-pull_request event)", map[string]interface{}{
			"operation":  op,
			"event":      r.Header.Get("X-GitHub-Event"),
			"request_id": reqID,
		})
		writeJSON(w, http.StatusOK, map[string]string{"status": "skipped", "reason": "non-pull_request event"})
		return
	}

	var event pullRequestEvent
	if err := json.Unmarshal(body, &event); err != nil {
		a.recordWebhookError(ctx, w, op, "decode_error", "invalid JSON",
			http.StatusBadRequest, reqID, err)
		return
	}

	if !shouldReviewAction(event.Action) {
		a.Logger.InfoWithContext(ctx, op+": skipped (unsupported action)", map[string]interface{}{
			"operation":  op,
			"action":     event.Action,
			"request_id": reqID,
		})
		writeJSON(w, http.StatusOK, map[string]string{"status": "skipped", "reason": "action " + event.Action})
		return
	}

	if event.PullRequest.Draft && !a.Config.ReviewDrafts {
		a.Logger.InfoWithContext(ctx, op+": skipped (draft PR)", map[string]interface{}{
			"operation":  op,
			"request_id": reqID,
		})
		writeJSON(w, http.StatusOK, map[string]string{"status": "skipped", "reason": "draft"})
		return
	}

	owner, repo := event.Repository.Owner.Login, event.Repository.Name
	if owner == "" || repo == "" {
		// Some payloads populate only full_name.
		if parts := strings.SplitN(event.Repository.FullName, "/", 2); len(parts) == 2 {
			owner, repo = parts[0], parts[1]
		}
	}
	pullNumber := event.Number
	if pullNumber == 0 {
		pullNumber = event.PullRequest.Number
	}
	if !a.Config.AllowedRepos.Contains(owner + "/" + repo) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "skipped", "reason": "repository not configured"})
		return
	}
	headSHA := strings.ToLower(event.PullRequest.Head.SHA)
	deliveryID := r.Header.Get("X-GitHub-Delivery")

	if owner == "" || repo == "" || pullNumber <= 0 || event.Repository.ID <= 0 || !validWebhookHead(headSHA) {
		err := fmt.Errorf("missing owner=%q repo=%q pr=%d head_sha=%q", owner, repo, pullNumber, headSHA)
		a.recordWebhookError(ctx, w, op, "missing_fields",
			"missing owner/repo/pull_number/head_sha in payload",
			http.StatusBadRequest, reqID, err)
		return
	}

	// Enrich the request span with business context so Jaeger searches like
	// `truvag3.agent.name:github-pr-review-agent github.repo:payments` work.
	telemetry.SetSpanAttributes(ctx,
		attribute.String("github.owner", owner),
		attribute.String("github.repo", repo),
		attribute.Int("github.pull_number", pullNumber),
		attribute.String("github.head_sha", headSHA),
		attribute.String("github.delivery_id", deliveryID),
		attribute.String("github.action", event.Action),
	)

	a.Logger.InfoWithContext(ctx, op+": starting", map[string]interface{}{
		"operation":   op,
		"owner":       owner,
		"repo":        repo,
		"pull_number": pullNumber,
		"head_sha":    headSHA,
		"action":      event.Action,
		"request_id":  reqID,
	})

	if a.webhookTasks == nil {
		a.recordWebhookError(ctx, w, op, "admission_unavailable", "review admission unavailable",
			http.StatusServiceUnavailable, reqID, fmt.Errorf("webhook task store is not configured"))
		return
	}
	taskID := webhookTaskPrefix + webhookDigest(fmt.Sprintf("%d/%d/%s", event.Repository.ID, pullNumber, headSHA))
	input := map[string]any{
		"owner": owner, "repo": repo, "pull_number": pullNumber, "head_sha": headSHA,
		"post_review": a.Config.DefaultPost, "request_id": reqID,
		"webhook_repository_id": fmt.Sprint(event.Repository.ID),
	}
	task := core.NewTaskWithTimeout(taskID, "review_pr", input, a.Config.TaskTimeout)
	tc := telemetry.GetTraceContext(ctx)
	task.SetTraceContext(tc.TraceID, tc.SpanID)
	created, err := a.webhookTasks.admit(ctx, task, deliveryID)
	if err != nil {
		a.recordWebhookError(ctx, w, op, "admission_failed", "review admission could not be confirmed",
			http.StatusServiceUnavailable, reqID, err)
		return
	}
	status := "accepted"
	if !created {
		status = "duplicate"
	}
	telemetry.AddSpanEvent(ctx, "review.webhook.admitted",
		attribute.String("request_id", reqID), attribute.String("task.id", taskID),
		attribute.String("status", status))
	a.Logger.InfoWithContext(ctx, "Review webhook stored", map[string]any{
		"operation": op, "task_id": taskID, "request_id": reqID, "status": status,
	})
	writeJSON(w, http.StatusAccepted, map[string]string{"task_id": taskID, "status": status})
}

func shouldReviewAction(action string) bool {
	switch action {
	case "opened", "reopened", "synchronize", "ready_for_review":
		return true
	default:
		return false
	}
}

// verifyGitHubSignature verifies X-Hub-Signature-256 ("sha256=...") against
// HMAC-SHA256(secret, body). When secret is empty or header is missing,
// returns false.
func verifyGitHubSignature(body []byte, signatureHeader, secret string) bool {
	if secret == "" || signatureHeader == "" {
		return false
	}
	const prefix = "sha256="
	if !strings.HasPrefix(signatureHeader, prefix) {
		return false
	}
	provided, err := hex.DecodeString(strings.TrimPrefix(signatureHeader, prefix))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(provided, mac.Sum(nil))
}

func validWebhookHead(sha string) bool {
	return len(sha) == 40 && strings.Trim(sha, "0123456789abcdef") == ""
}
