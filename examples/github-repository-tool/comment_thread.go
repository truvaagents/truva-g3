package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const commentCommand = "/pr-review"

type commentContextRequest struct {
	ProfileID string `json:"profile_id"`
	PRNumber  int    `json:"pull_request_number"`
	CommentID int64  `json:"comment_id"`
	Kind      string `json:"comment_kind"`
	PosterID  string `json:"poster_id"`
}

type discussionComment struct {
	Line              int    `json:"line,omitempty"`
	OriginalLine      int    `json:"original_line,omitempty"`
	Side              string `json:"side,omitempty"`
	OriginalCommitSHA string `json:"original_commit_sha,omitempty"`
	AuthorType        string `json:"author_type,omitempty"`
	ID                int64  `json:"id"`
	AuthorID          int64  `json:"author_id"`
	Author            string `json:"author"`
	Body              string `json:"body"`
	Path              string `json:"path,omitempty"`
	CommitSHA         string `json:"commit_sha,omitempty"`
	InReplyToID       int64  `json:"in_reply_to_id,omitempty"`
	ReviewID          int64  `json:"review_id,omitempty"`
	URL               string `json:"url"`
}

type commentContextResult struct {
	AllowSourceReply bool `json:"allow_source_reply,omitempty"`
	identityResult
	PR             pullRequestView     `json:"pull_request"`
	Source         discussionComment   `json:"source"`
	Root           discussionComment   `json:"root"`
	Thread         []discussionComment `json:"thread"`
	Fingerprint    string              `json:"source_fingerprint"`
	Origin         string              `json:"source_origin"`
	Eligible       bool                `json:"eligible"`
	Reason         string              `json:"reason"`
	Complete       bool                `json:"complete"`
	ThreadKey      string              `json:"thread_key"`
	PosterID       string              `json:"poster_id"`
	PosterAuthorID int64               `json:"poster_author_id,omitempty"`
}

func reviewDiscussion(c githubReviewComment) discussionComment {
	r := discussionComment{ID: c.ID, Author: login(c.User), Body: c.Body, Path: c.Path, CommitSHA: c.CommitID, InReplyToID: c.InReplyToID, ReviewID: c.ReviewID, URL: c.URL}
	r.Side, r.OriginalCommitSHA = c.Side, c.OriginalCommitID
	if c.Line != nil {
		r.Line = *c.Line
	}
	if c.OriginalLine != nil {
		r.OriginalLine = *c.OriginalLine
	}
	if c.User != nil {
		r.AuthorID = c.User.ID
		r.AuthorType = c.User.Type
	}
	return r
}
func issueDiscussion(c githubIssueComment) discussionComment {
	r := discussionComment{ID: c.ID, Author: login(c.User), Body: c.Body, URL: c.URL}
	if c.User != nil {
		r.AuthorID = c.User.ID
		r.AuthorType = c.User.Type
	}
	return r
}

func validCommentParent(raw string, p repositoryProfile, number int, kind string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && strings.EqualFold(u.Host, "api.github.com") && u.User == nil && u.RawQuery == "" && u.Fragment == "" && strings.EqualFold(u.Path, repoPath(p)+"/"+kind+"/"+strconv.Itoa(number))
}

func (t *repositoryTool) canonicalComment(ctx context.Context, p repositoryProfile, req commentContextRequest, id int64) (discussionComment, error) {
	endpoint := repoPath(p)
	if req.Kind == "review_comment" {
		var c githubReviewComment
		_, err := t.githubFor(p).Do(ctx, http.MethodGet, endpoint+"/pulls/comments/"+strconv.FormatInt(id, 10), nil, nil, &c)
		if err != nil {
			return discussionComment{}, err
		}
		if c.ID != id || !validCommentParent(c.PullRequestURL, p, req.PRNumber, "pulls") {
			return discussionComment{}, localError(409, "COMMENT_SCOPE_MISMATCH", "comment does not belong to this repository and PR")
		}
		if !inScope(c.Path, p.ReadPrefixes) {
			return discussionComment{}, localError(403, "REPOSITORY_SCOPE_DENIED", "comment path is outside read scope")
		}
		return reviewDiscussion(c), nil
	}
	var c githubIssueComment
	_, err := t.githubFor(p).Do(ctx, http.MethodGet, endpoint+"/issues/comments/"+strconv.FormatInt(id, 10), nil, nil, &c)
	if err != nil {
		return discussionComment{}, err
	}
	if c.ID != id || !validCommentParent(c.IssueURL, p, req.PRNumber, "issues") {
		return discussionComment{}, localError(409, "COMMENT_SCOPE_MISMATCH", "comment does not belong to this repository and PR")
	}
	return issueDiscussion(c), nil
}

var ownedReviewMarker = regexp.MustCompile(`<!-- repository-tool-review:([a-f0-9]{32}):([a-f0-9]{32}) -->`)

// A copied marker or a matching login never establishes ownership. The durable
// record must name this exact canonical review ID and numeric author identity.
func (t *repositoryTool) rootOwnership(ctx context.Context, p repositoryProfile, req commentContextRequest, root discussionComment) (string, *reviewRecord, error) {
	if root.InReplyToID != 0 || root.ReviewID <= 0 {
		return "external", nil, nil
	}
	var review githubReview
	_, err := t.githubFor(p).Do(ctx, http.MethodGet, repoPath(p)+"/pulls/"+strconv.Itoa(req.PRNumber)+"/reviews/"+strconv.FormatInt(root.ReviewID, 10), nil, nil, &review)
	if err != nil {
		return "", nil, err
	}
	marker := ownedReviewMarker.FindStringSubmatch(review.Body)
	if len(marker) != 3 || review.ID != root.ReviewID {
		return "external", nil, nil
	}
	r, err := t.reviews.LoadReview(ctx, marker[1])
	if err != nil {
		return "", nil, err
	}
	if r == nil || r.PosterID != req.PosterID || r.Intent != marker[2] {
		return "external", nil, nil
	}
	if r.State != reviewCompleted {
		return "pending", nil, nil
	}
	if r.ReviewID != review.ID || r.AuthorID <= 0 || review.User == nil || r.AuthorID != review.User.ID || root.AuthorID != r.AuthorID {
		return "external", nil, nil
	}
	return "own", r, nil
}

func (t *repositoryTool) getCommentContext(ctx context.Context, req commentContextRequest) (any, error) {
	return t.commentContext(ctx, req)
}

func (t *repositoryTool) commentContext(ctx context.Context, req commentContextRequest) (commentContextResult, error) {
	out := commentContextResult{Origin: "external", Reason: "unaddressed", PosterID: req.PosterID, Thread: []discussionComment{}}
	p, err := t.profile(req.ProfileID)
	if err != nil {
		return out, err
	}
	if req.PRNumber <= 0 || req.CommentID <= 0 || (req.Kind != "review_comment" && req.Kind != "issue_comment") || strings.TrimSpace(req.PosterID) == "" || len(req.PosterID) > 128 {
		return out, localError(400, "INVALID_REQUEST", "positive PR/comment IDs, comment_kind review_comment or issue_comment, and poster_id are required")
	}
	if err := validateMetadata(req.PosterID, "poster_id", 128, true); err != nil {
		return out, localError(400, "INVALID_REQUEST", err.Error())
	}
	if t.comments == nil || t.reviews == nil {
		return out, localError(503, "REVIEW_JOURNAL_UNAVAILABLE", "durable comment ownership journal is required")
	}
	if err = t.checkIdentity(ctx, p); err != nil {
		return out, err
	}
	pr, err := t.getPR(ctx, p, req.PRNumber)
	if err != nil {
		return out, err
	}
	out.identityResult, out.PR = profileIdentity(p), viewPR(pr)
	out.Source, err = t.canonicalComment(ctx, p, req, req.CommentID)
	if err != nil {
		return out, err
	}
	if len(out.Source.Body) > t.config.Ext.ReviewBodyBytes {
		return out, localError(422, "LIMIT_EXCEEDED", "source comment exceeds review_body_bytes")
	}
	out.Root = out.Source
	if req.Kind == "review_comment" && out.Source.InReplyToID > 0 {
		out.Root, err = t.canonicalComment(ctx, p, req, out.Source.InReplyToID)
		if err != nil {
			return out, err
		}
		if out.Root.InReplyToID != 0 {
			return out, localError(409, "INVALID_COMMENT_THREAD", "reply must refer to a top-level review comment")
		}
	}
	threadID := out.Root.ID
	if req.Kind == "issue_comment" {
		threadID = 0
	}
	out.ThreadKey = hashBytes([]byte(fmt.Sprintf("%d/%d/%s/%d", p.RepositoryID, req.PRNumber, req.Kind, threadID)))
	// ID lookup happens before command/body parsing, so editing an agent's
	// comment cannot turn it into a new human request.
	sent, pending, err := t.comments.ReadCommentOrigin(ctx, out.ThreadKey, out.Source.ID)
	if err != nil {
		return out, err
	}
	if sent != nil {
		if sent.CommentID != out.Source.ID || sent.AuthorID != out.Source.AuthorID || sent.RepositoryID != p.RepositoryID || sent.PRNumber != req.PRNumber {
			return out, localError(409, "COMMENT_IDENTITY_CONFLICT", "outgoing receipt does not match canonical comment identity")
		}
		out.Origin, out.Reason, out.Complete = "automation", "outgoing_comment", true
		return out, nil
	}
	if out.Source.AuthorID <= 0 || out.Source.AuthorType == "Bot" {
		out.Origin, out.Reason, out.Complete = "automation", "nonhuman_or_unknown_actor", true
		return out, nil
	}
	if pending != nil {
		out.Origin, out.Reason = "pending", "thread_has_unconfirmed_write"
		return out, nil
	}
	if req.Kind == "review_comment" {
		ownership, record, err := t.rootOwnership(ctx, p, req, out.Root)
		if err != nil {
			return out, err
		}
		if record != nil {
			out.PosterAuthorID = record.AuthorID
			out.AllowSourceReply = record.allowsSourceReply(out.Root)
		}
		if ownership == "pending" {
			out.Origin, out.Reason = "pending", "review_has_unconfirmed_write"
			return out, nil
		}
		if ownership == "own" && out.Source.InReplyToID == 0 {
			out.Origin = "automation"
		}
		if ownership != "own" || out.Source.InReplyToID == 0 {
			out.Reason, out.Complete = "unowned_or_top_level_comment", true
			return out, nil
		}
	} else if !addressedComment(out.Source.Body) {
		out.Complete = true
		return out, nil
	}
	if pr.State != "open" || pr.Base.Ref != p.BaseBranch {
		out.Reason, out.Complete = "pr_not_open_or_base_mismatch", true
		return out, nil
	}
	endpoint := repoPath(p) + "/pulls/" + strconv.Itoa(req.PRNumber) + "/comments"
	if req.Kind == "issue_comment" {
		endpoint = repoPath(p) + "/issues/" + strconv.Itoa(req.PRNumber) + "/comments"
	}
	threadBytes := 0
	for page := 1; page <= t.config.Ext.CommentThreadPages; page++ {
		var items []discussionComment
		var headers http.Header
		if req.Kind == "review_comment" {
			var comments []githubReviewComment
			headers, err = t.githubFor(p).Do(ctx, http.MethodGet, endpoint, url.Values{"per_page": {"100"}, "page": {strconv.Itoa(page)}}, nil, &comments)
			for _, c := range comments {
				if c.ID == out.Root.ID || c.InReplyToID == out.Root.ID {
					items = append(items, reviewDiscussion(c))
				}
			}
		} else {
			var comments []githubIssueComment
			headers, err = t.githubFor(p).Do(ctx, http.MethodGet, endpoint, url.Values{"per_page": {"100"}, "page": {strconv.Itoa(page)}}, nil, &comments)
			for _, c := range comments {
				items = append(items, issueDiscussion(c))
			}
		}
		if err != nil {
			return out, err
		}
		for _, c := range items {
			threadBytes += len(c.Body)
			if threadBytes > t.config.Ext.CommentThreadBytes || len(c.Body) > t.config.Ext.ReviewBodyBytes || len(out.Thread) >= t.config.Ext.CommentThreadComments {
				out.Reason = "thread_context_limit"
				return out, nil
			}
			out.Thread = append(out.Thread, c)
		}
		more, err := nextPage(headers, endpoint)
		if err != nil {
			return out, err
		}
		if !more {
			out.Complete = true
			break
		}
	}
	if !out.Complete {
		out.Reason = "thread_page_limit"
		return out, nil
	}
	// Fingerprint the entire discussion snapshot. A new or edited reply makes
	// a retained answer stale, even when the triggering comment is unchanged.
	encoded, err := json.Marshal(struct {
		Source, Root     discussionComment
		Thread           []discussionComment
		AllowSourceReply bool `json:"allow_source_reply,omitempty"`
	}{out.Source, out.Root, out.Thread, out.AllowSourceReply})
	if err != nil {
		return out, err
	}
	out.Fingerprint = hashBytes(encoded)
	out.Eligible, out.Reason = true, "addressed"
	return out, nil
}

func addressedComment(body string) bool {
	line := strings.SplitN(strings.TrimSpace(body), "\n", 2)[0]
	return line == commentCommand || strings.HasPrefix(line, commentCommand+" ") || strings.HasPrefix(line, commentCommand+"\t")
}
