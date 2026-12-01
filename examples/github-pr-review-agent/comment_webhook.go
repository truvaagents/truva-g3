package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// Called only after the shared webhook gate and HMAC verification. Payload
// authors and bodies are never used to decide ownership or model context.
func (a *PRReviewAgent) handleCommentWebhook(w http.ResponseWriter, r *http.Request, body []byte, kind string) {
	var event struct {
		Action     string `json:"action"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		PullRequest struct {
			Number int `json:"number"`
		} `json:"pull_request"`
		Issue struct {
			Number      int             `json:"number"`
			PullRequest json.RawMessage `json:"pull_request"`
		} `json:"issue"`
		Comment struct {
			ID          int64 `json:"id"`
			InReplyToID int64 `json:"in_reply_to_id"`
		} `json:"comment"`
	}
	if err := json.Unmarshal(body, &event); err != nil {
		writeReviewError(r.Context(), w, 400, fmt.Errorf("invalid comment webhook JSON"))
		return
	}
	if event.Action != "created" {
		writeJSON(w, 200, map[string]string{"status": "skipped", "reason": "comment action is not created"})
		return
	}
	parts := strings.Split(event.Repository.FullName, "/")
	if len(parts) != 2 || event.Comment.ID <= 0 {
		writeReviewError(r.Context(), w, 400, fmt.Errorf("repository and positive comment ID required"))
		return
	}
	input := commentInput{
		Owner:      parts[0],
		Repo:       parts[1],
		PullNumber: event.PullRequest.Number,
		CommentID:  event.Comment.ID,
		Kind:       "review_comment",
		PostReply:  a.Config.DefaultPost,
	}
	if kind == "issue_comment" {
		if len(event.Issue.PullRequest) == 0 || string(event.Issue.PullRequest) == "null" {
			writeJSON(w, 200, map[string]string{"status": "skipped", "reason": "regular issue"})
			return
		}
		input.PullNumber, input.Kind = event.Issue.Number, "issue_comment"
	} else if event.Comment.InReplyToID <= 0 {
		writeJSON(w, 200, map[string]string{"status": "skipped", "reason": "top-level review comment"})
		return
	}
	if !a.Config.AllowedRepos.Contains(input.Owner + "/" + input.Repo) {
		writeJSON(w, 200, map[string]string{"status": "skipped", "reason": "repository not configured"})
		return
	}
	values := commentInputValues(input)
	validated, err := parseCommentInput(values)
	if err != nil {
		writeReviewError(r.Context(), w, 400, err)
		return
	}
	task, _, err := a.admitComment(r.Context(), validated, requestID(r), true, r.Header.Get("X-GitHub-Delivery"))
	if err != nil {
		writeAdmissionError(r.Context(), w, err)
		return
	}
	writeTask(w, task)
}
