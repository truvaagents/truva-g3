package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type replyCommentRequest struct {
	commentContextRequest
	ProfileVersion string `json:"profile_version"`
	HeadSHA        string `json:"head_commit_sha"`
	Fingerprint    string `json:"source_fingerprint"`
	Body           string `json:"body"`
	ReplyKey       string `json:"reply_key"`
}
type replyCommentResult struct {
	CommentID   int64  `json:"comment_id"`
	AuthorID    int64  `json:"author_id"`
	Author      string `json:"author"`
	PosterID    string `json:"poster_id"`
	URL         string `json:"url"`
	Disposition string `json:"disposition"`
}

func replyReceipt(r replyRecord, disposition string) replyCommentResult {
	return replyCommentResult{CommentID: r.CommentID, AuthorID: r.AuthorID, Author: r.AuthorLogin, PosterID: r.PosterID, URL: r.URL, Disposition: disposition}
}

func replyUnknown() error {
	return localError(409, "REPLY_OUTCOME_UNKNOWN", "A reply attempt has no durably confirmed receipt. This key will not send again and this thread is paused. Reuse the exact request to retrieve a receipt after the original writer completes; otherwise operator reconciliation is required. Do not change reply_key to bypass this refusal.")
}

func (t *repositoryTool) replyToComment(ctx context.Context, req replyCommentRequest) (any, error) {
	p, err := t.profile(req.ProfileID)
	if err != nil {
		return nil, err
	}
	if !p.AllowPRReview {
		return nil, localError(403, "PR_REVIEW_DISABLED", "PR review posting is disabled")
	}
	if req.ProfileVersion != p.Version {
		return nil, localError(409, "PROFILE_CHANGED", "profile_version must match current repository policy")
	}
	if !shaPattern.MatchString(req.HeadSHA) || req.Fingerprint == "" {
		return nil, localError(400, "INVALID_REQUEST", "exact head_commit_sha and source_fingerprint are required")
	}
	if err := validateMetadata(req.Body, "body", t.config.Ext.ReviewBodyBytes-256, false); err != nil {
		return nil, localError(400, "INVALID_REQUEST", err.Error())
	}
	if strings.TrimSpace(req.Body) == "" {
		return nil, localError(400, "INVALID_REQUEST", "reply body must not be empty")
	}
	if err := validateMetadata(req.ReplyKey, "reply_key", t.config.Limits.KeyBytes, true); err != nil {
		return nil, localError(400, "INVALID_REQUEST", err.Error())
	}
	if t.comments == nil {
		return nil, localError(503, "REVIEW_JOURNAL_UNAVAILABLE", "durable comment journal is required")
	}
	encoded, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	intent := hashBytes(encoded)
	key := hashBytes([]byte(strconv.FormatInt(p.RepositoryID, 10) + "/" + strconv.Itoa(req.PRNumber) + "/" + req.PosterID + "/" + req.ReplyKey))
	r, err := t.comments.LoadReply(ctx, key)
	if err != nil {
		return nil, reviewJournalFailure(err, "Could not read the durable reply journal. Retry with the same reply_key to check for an earlier reply.")
	}
	if r != nil {
		if r.Intent != intent {
			return nil, localError(409, "IDEMPOTENCY_CONFLICT", "reply_key belongs to another exact reply; retain the original key and payload for reconciliation")
		}
		if r.CommentID <= 0 {
			return nil, replyUnknown()
		}
		return replyReceipt(*r, "existing"), nil
	}
	thread, err := t.commentContext(ctx, req.commentContextRequest)
	if err != nil {
		return nil, err
	}
	if !thread.Eligible || !thread.Complete {
		return nil, localError(409, "COMMENT_NOT_ELIGIBLE", thread.Reason)
	}
	if thread.PR.HeadSHA != req.HeadSHA {
		return nil, localError(409, "STALE_HEAD", "PR head changed; re-evaluate the reply against current source")
	}
	if thread.Fingerprint != req.Fingerprint {
		return nil, localError(409, "STALE_COMMENT", "discussion changed; read the thread and regenerate the reply")
	}
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	marker := "<!-- repository-tool-reply:" + hex.EncodeToString(nonce[:]) + " -->"
	record := replyRecord{Key: key, Intent: intent, PosterID: req.PosterID, Kind: req.Kind, Thread: thread.ThreadKey, RepositoryID: p.RepositoryID, PRNumber: req.PRNumber, SourceID: req.CommentID, RootID: thread.Root.ID, ExpectedAuthorID: thread.PosterAuthorID, Marker: marker, Body: req.Body + "\n\n" + marker}
	if t.botUserID > 0 {
		record.ExpectedAuthorID = t.botUserID
	}
	began, err := t.comments.BeginReply(ctx, record, t.config.Ext.ReviewRecords)
	if err != nil {
		return nil, reviewJournalFailure(err, "This call stopped before sending the reply to GitHub. Retry with the same reply_key.")
	}
	if !began {
		return nil, replyUnknown()
	}
	// A replica may have read the same snapshot before BeginReply. Only its
	// winner can POST, and the durable pending-thread record closes the gap
	// between GitHub creating the comment and its receipt being saved here.
	endpoint := repoPath(p) + "/issues/" + strconv.Itoa(req.PRNumber) + "/comments"
	var posted discussionComment
	validReceipt := false
	if req.Kind == "review_comment" {
		endpoint = repoPath(p) + "/pulls/" + strconv.Itoa(req.PRNumber) + "/comments/" + strconv.FormatInt(thread.Root.ID, 10) + "/replies"
		var c githubReviewComment
		_, err = t.github.Do(ctx, http.MethodPost, endpoint, nil, map[string]string{"body": record.Body}, &c)
		posted = reviewDiscussion(c)
		validReceipt = c.Body == record.Body && c.InReplyToID == thread.Root.ID && validCommentParent(c.PullRequestURL, p, req.PRNumber, "pulls")
	} else {
		var c githubIssueComment
		_, err = t.github.Do(ctx, http.MethodPost, endpoint, nil, map[string]string{"body": record.Body}, &c)
		posted = issueDiscussion(c)
		validReceipt = c.Body == record.Body && validCommentParent(c.IssueURL, p, req.PRNumber, "issues")
	}
	journal, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err != nil && reviewNotSent(err) {
		if abandonErr := t.comments.AbandonReply(journal, record); abandonErr != nil {
			return nil, replyUnknown()
		}
		return nil, err
	}
	if t.botUserID > 0 && posted.AuthorID != t.botUserID {
		validReceipt = false
	}
	if err != nil || !validReceipt || posted.ID <= 0 || posted.ID == req.CommentID || posted.AuthorID <= 0 || posted.URL == "" {
		return nil, replyUnknown()
	}
	record.CommentID, record.AuthorID, record.AuthorLogin, record.URL = posted.ID, posted.AuthorID, posted.Author, posted.URL
	if err := t.comments.CompleteReply(journal, record); err != nil {
		t.logWarn(ctx, "Reply created but durable receipt could not be saved", map[string]any{"operation": "reply_to_pull_request_comment", "error_type": "journal_error", "comment_id": posted.ID})
		return nil, confirmedReplyJournalFailure("REPLY_OUTCOME_UNKNOWN", 409, posted.ID, err)
	}
	return replyReceipt(record, "created"), nil
}

// Preserve GitHub's receipt even when durable ownership could not be saved.
func confirmedReplyJournalFailure(code string, status int, commentID int64, err error) *operationError {
	problem := localError(status, code, "GitHub confirmed the reply. Its durable receipt could not be saved. Reconcile using the original reply_key and confirmed_comment_id.")
	problem.Problem.Details = map[string]string{"confirmed_comment_id": strconv.FormatInt(commentID, 10)}
	problem.cause = err
	return problem
}

type reconcileReplyRequest struct {
	ProfileID          string `json:"profile_id"`
	PRNumber           int    `json:"pull_request_number"`
	PosterID           string `json:"poster_id"`
	ReplyKey           string `json:"reply_key"`
	ConfirmedCommentID int64  `json:"confirmed_comment_id"`
}

// Recovery needs an operator-provided outgoing ID from the original POST's
// receipt/audit evidence. We deliberately never adopt an ID discovered by
// searching bodies or logins: a human sharing the account can copy either.
// This operation only reads GitHub and repairs the durable local receipt.
func (t *repositoryTool) reconcileCommentReply(ctx context.Context, req reconcileReplyRequest) (any, error) {
	p, err := t.profile(req.ProfileID)
	if err != nil {
		return nil, err
	}
	if req.PRNumber <= 0 || req.ConfirmedCommentID <= 0 || req.PosterID == "" || req.ReplyKey == "" {
		return nil, localError(400, "INVALID_REQUEST", "PR number, poster_id, original reply_key and operator-confirmed outgoing comment ID are required")
	}
	if t.comments == nil {
		return nil, localError(503, "REVIEW_JOURNAL_UNAVAILABLE", "durable comment journal is required")
	}
	if err := t.checkIdentity(ctx, p); err != nil {
		return nil, err
	}
	if _, err := t.getPR(ctx, p, req.PRNumber); err != nil {
		return nil, err
	}
	key := hashBytes([]byte(strconv.FormatInt(p.RepositoryID, 10) + "/" + strconv.Itoa(req.PRNumber) + "/" + req.PosterID + "/" + req.ReplyKey))
	r, err := t.comments.LoadReply(ctx, key)
	if err != nil {
		return nil, reviewJournalFailure(err, "Could not read the durable reply journal. Retry reconciliation with the original reply_key and confirmed_comment_id.")
	}
	if r == nil {
		return nil, localError(404, "REPLY_NOT_FOUND", "original durable reply intent not found")
	}
	if r.CommentID > 0 {
		if r.CommentID != req.ConfirmedCommentID {
			return nil, localError(409, "COMMENT_IDENTITY_CONFLICT", "reply already has another outgoing comment ID")
		}
		return replyReceipt(*r, "existing"), nil
	}
	c, err := t.canonicalComment(ctx, p, commentContextRequest{PRNumber: req.PRNumber, Kind: r.Kind}, req.ConfirmedCommentID)
	if err != nil {
		return nil, err
	}
	if c.AuthorID <= 0 || c.Body != r.Body || (r.Kind == "review_comment" && c.InReplyToID != r.RootID) || (r.ExpectedAuthorID > 0 && c.AuthorID != r.ExpectedAuthorID) {
		return nil, localError(409, "COMMENT_IDENTITY_CONFLICT", "operator-provided comment does not match the exact pending reply, parent and expected poster")
	}
	r.CommentID, r.AuthorID, r.AuthorLogin, r.URL = c.ID, c.AuthorID, c.Author, c.URL
	if err := t.comments.CompleteReply(ctx, *r); err != nil {
		return nil, confirmedReplyJournalFailure("REVIEW_JOURNAL_UNAVAILABLE", 503, c.ID, err)
	}
	return replyReceipt(*r, "existing"), nil
}
