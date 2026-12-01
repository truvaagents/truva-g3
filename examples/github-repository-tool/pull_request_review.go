package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PR review support: reading existing feedback and posting one grouped review.
// Posting is off unless a profile sets allow_pr_review. APPROVE is never
// accepted: an automated reviewer may comment or request changes, not approve.

// GitHub serves review and comment lists in pages of at most 100. The page
// bound keeps a caller from walking an unbounded number of pages.
const (
	maxCommentPageSize = 100
	maxCommentPage     = 1000
)

type listCommentsRequest struct {
	ProfileID      string `json:"profile_id"`
	PRNumber       int    `json:"pull_request_number"`
	PageSize       int    `json:"page_size,omitempty"`
	Page           int    `json:"page,omitempty"`
	IdentifyPoster string `json:"identify_poster,omitempty"`
}

type reviewView struct {
	ID              int64  `json:"id"`
	Author          string `json:"author"`
	State           string `json:"state"`
	Body            string `json:"body"`
	BodyTruncated   bool   `json:"body_truncated,omitempty"`
	CommitSHA       string `json:"commit_sha"`
	SubmittedAt     string `json:"submitted_at"`
	URL             string `json:"url"`
	ConfirmedPoster string `json:"confirmed_poster,omitempty"`
}

type reviewCommentView struct {
	ID                int64  `json:"id"`
	Author            string `json:"author"`
	Path              string `json:"path"`
	Line              int    `json:"line,omitempty"`
	OriginalLine      int    `json:"original_line,omitempty"`
	Side              string `json:"side,omitempty"`
	CommitSHA         string `json:"commit_sha"`
	Body              string `json:"body"`
	BodyTruncated     bool   `json:"body_truncated,omitempty"`
	InReplyToID       int64  `json:"in_reply_to_id,omitempty"`
	ReviewID          int64  `json:"review_id,omitempty"`
	CreatedAt         string `json:"created_at"`
	URL               string `json:"url"`
	ConfirmedPoster   string `json:"confirmed_poster,omitempty"`
	OriginalCommitSHA string `json:"original_commit_sha,omitempty"`
}

type issueCommentView struct {
	ID            int64  `json:"id"`
	Author        string `json:"author"`
	Body          string `json:"body"`
	BodyTruncated bool   `json:"body_truncated,omitempty"`
	CreatedAt     string `json:"created_at"`
	URL           string `json:"url"`
}

type commentsResult struct {
	identityResult
	PR                    pullRequestView     `json:"pull_request"`
	Page                  int                 `json:"page"`
	Reviews               []reviewView        `json:"reviews"`
	ReviewsHasMore        bool                `json:"reviews_has_more"`
	ReviewComments        []reviewCommentView `json:"review_comments"`
	ReviewCommentsHasMore bool                `json:"review_comments_has_more"`
	IssueComments         []issueCommentView  `json:"issue_comments"`
	IssueCommentsHasMore  bool                `json:"issue_comments_has_more"`
	Complete              bool                `json:"complete"`
	ScopeFiltered         bool                `json:"scope_filtered"`
	DirectHeadParent      string              `json:"direct_head_parent,omitempty"`
}

type githubUser struct {
	Login string `json:"login"`
	ID    int64  `json:"id"`
	Type  string `json:"type"`
}

type githubReview struct {
	// Set only on the immediate authenticated POST response, never on reads
	// that find a marker a human could have copied under a shared account.
	posterConfirmed bool
	ID              int64       `json:"id"`
	User            *githubUser `json:"user"`
	Body            string      `json:"body"`
	State           string      `json:"state"`
	CommitID        string      `json:"commit_id"`
	SubmittedAt     string      `json:"submitted_at"`
	URL             string      `json:"html_url"`
}

type githubReviewComment struct {
	OriginalCommitID string      `json:"original_commit_id"`
	PullRequestURL   string      `json:"pull_request_url"`
	ID               int64       `json:"id"`
	User             *githubUser `json:"user"`
	Body             string      `json:"body"`
	Path             string      `json:"path"`
	Line             *int        `json:"line"`
	OriginalLine     *int        `json:"original_line"`
	Side             string      `json:"side"`
	CommitID         string      `json:"commit_id"`
	InReplyToID      int64       `json:"in_reply_to_id"`
	ReviewID         int64       `json:"pull_request_review_id"`
	CreatedAt        string      `json:"created_at"`
	URL              string      `json:"html_url"`
}

type githubIssueComment struct {
	IssueURL  string      `json:"issue_url"`
	ID        int64       `json:"id"`
	User      *githubUser `json:"user"`
	Body      string      `json:"body"`
	CreatedAt string      `json:"created_at"`
	URL       string      `json:"html_url"`
}

func login(user *githubUser) string {
	if user == nil {
		return ""
	}
	return user.Login
}

func (t *repositoryTool) confirmedReview(ctx context.Context, review githubReview, poster string) *reviewRecord {
	if poster == "" || t.reviews == nil || review.ID <= 0 || review.User == nil || review.User.ID <= 0 {
		return nil
	}
	markers := ownedReviewMarker.FindAllStringSubmatch(review.Body, 2)
	if len(markers) != 1 {
		return nil
	}
	marker := markers[0]
	record, err := t.reviews.LoadReview(ctx, marker[1])
	if err != nil || record == nil || record.State != reviewCompleted ||
		record.Intent != marker[2] || record.PosterID != poster || record.ReviewID != review.ID ||
		record.AuthorID != review.User.ID || record.HeadSHA != review.CommitID {
		return nil
	}
	return record
}

// boundBody shortens a comment body to the configured review-body limit on a
// UTF-8 boundary and reports whether it did.
func (t *repositoryTool) boundBody(body string) (string, bool) {
	max := t.config.Ext.ReviewBodyBytes
	if len(body) <= max {
		return body, false
	}
	return strings.ToValidUTF8(body[:max], ""), true
}

func (t *repositoryTool) listPullRequestComments(ctx context.Context, request listCommentsRequest) (any, error) {
	if request.PRNumber <= 0 {
		return nil, localError(400, "INVALID_PR_NUMBER", "pull_request_number must be a positive integer")
	}
	if request.IdentifyPoster != "" {
		if err := validateMetadata(request.IdentifyPoster, "identify_poster", 128, true); err != nil {
			return nil, localError(400, "INVALID_REQUEST", err.Error())
		}
	}
	p, err := t.profile(request.ProfileID)
	if err != nil {
		return nil, err
	}
	// GitHub caps these list pages at 100 entries.
	size := request.PageSize
	if size == 0 {
		size = min(t.config.Limits.PageSize, maxCommentPageSize)
	}
	page := request.Page
	if page == 0 {
		page = 1
	}
	if size < 1 || size > maxCommentPageSize || page < 1 || page > maxCommentPage {
		return nil, localError(400, "INVALID_PAGE_SIZE", fmt.Sprintf("page_size must be between 1 and %d and page between 1 and %d", maxCommentPageSize, maxCommentPage))
	}
	if err = t.checkIdentity(ctx, p); err != nil {
		return nil, err
	}
	pr, err := t.getPR(ctx, p, request.PRNumber)
	if err != nil {
		return nil, err
	}
	result := commentsResult{identityResult: profileIdentity(p), PR: viewPR(pr), Page: page, Reviews: []reviewView{}, ReviewComments: []reviewCommentView{}, IssueComments: []issueCommentView{}}
	query := url.Values{"per_page": {strconv.Itoa(size)}, "page": {strconv.Itoa(page)}}
	number := strconv.Itoa(request.PRNumber)

	var reviews []githubReview
	endpoint := repoPath(p) + "/pulls/" + number + "/reviews"
	headers, err := t.githubFor(p).Do(ctx, http.MethodGet, endpoint, query, nil, &reviews)
	if err != nil {
		return nil, err
	}
	if result.ReviewsHasMore, err = nextPage(headers, endpoint); err != nil {
		return nil, err
	}
	confirmed := make(map[int64]*reviewRecord)
	for _, review := range reviews {
		view := reviewView{ID: review.ID, Author: login(review.User), State: review.State, CommitSHA: review.CommitID, SubmittedAt: review.SubmittedAt, URL: review.URL}
		view.Body, view.BodyTruncated = t.boundBody(review.Body)
		record := t.confirmedReview(ctx, review, request.IdentifyPoster)
		confirmed[review.ID] = record
		if record != nil && !view.BodyTruncated && record.BodyHash != "" {
			suffix := "\n\n" + ownedReviewMarker.FindString(review.Body)
			if before, ok := strings.CutSuffix(review.Body, suffix); ok && hashBytes([]byte(before)) == record.BodyHash {
				view.ConfirmedPoster = record.PosterID
			}
		}
		result.Reviews = append(result.Reviews, view)
	}

	var comments []githubReviewComment
	endpoint = repoPath(p) + "/pulls/" + number + "/comments"
	if headers, err = t.githubFor(p).Do(ctx, http.MethodGet, endpoint, query, nil, &comments); err != nil {
		return nil, err
	}
	if result.ReviewCommentsHasMore, err = nextPage(headers, endpoint); err != nil {
		return nil, err
	}
	extraReviews := 0
	for _, comment := range comments {
		// An inline comment quotes a file path; the read scope applies to it too.
		if validatePath(comment.Path, false) != nil || !inScope(comment.Path, p.ReadPrefixes) {
			result.ScopeFiltered = true
			continue
		}
		view := reviewCommentView{ID: comment.ID, Author: login(comment.User), Path: comment.Path, Side: comment.Side, CommitSHA: comment.CommitID, InReplyToID: comment.InReplyToID, ReviewID: comment.ReviewID, CreatedAt: comment.CreatedAt, URL: comment.URL}
		if comment.Line != nil {
			view.Line = *comment.Line
		}
		if comment.OriginalLine != nil {
			view.OriginalLine = *comment.OriginalLine
		}
		view.Body, view.BodyTruncated = t.boundBody(comment.Body)
		view.OriginalCommitSHA = comment.OriginalCommitID
		if request.IdentifyPoster != "" && comment.ReviewID > 0 && comment.InReplyToID == 0 && comment.User != nil && !view.BodyTruncated {
			record, seen := confirmed[comment.ReviewID]
			if !seen && t.reviews != nil && extraReviews < 8 {
				extraReviews++
				var parent githubReview
				if _, err := t.githubFor(p).Do(ctx, http.MethodGet, repoPath(p)+"/pulls/"+number+"/reviews/"+strconv.FormatInt(comment.ReviewID, 10), nil, nil, &parent); err == nil && parent.ID == comment.ReviewID {
					record = t.confirmedReview(ctx, parent, request.IdentifyPoster)
				}
				confirmed[comment.ReviewID] = record
			}
			if record != nil && comment.User.ID == record.AuthorID && record.allowsSourceReply(reviewDiscussion(comment)) {
				view.ConfirmedPoster = record.PosterID
			}
		}
		result.ReviewComments = append(result.ReviewComments, view)
	}

	var issueComments []githubIssueComment
	endpoint = repoPath(p) + "/issues/" + number + "/comments"
	if headers, err = t.githubFor(p).Do(ctx, http.MethodGet, endpoint, query, nil, &issueComments); err != nil {
		return nil, err
	}
	if result.IssueCommentsHasMore, err = nextPage(headers, endpoint); err != nil {
		return nil, err
	}
	for _, comment := range issueComments {
		view := issueCommentView{ID: comment.ID, Author: login(comment.User), CreatedAt: comment.CreatedAt, URL: comment.URL}
		view.Body, view.BodyTruncated = t.boundBody(comment.Body)
		result.IssueComments = append(result.IssueComments, view)
	}
	result.Complete = page == 1 && !result.ReviewsHasMore && !result.ReviewCommentsHasMore && !result.IssueCommentsHasMore && !result.ScopeFiltered
	for _, record := range confirmed {
		if record != nil && record.HeadSHA != pr.Head.SHA {
			var commit gitCommit
			_, err := t.githubFor(p).Do(ctx, http.MethodGet, repoPath(p)+"/git/commits/"+pr.Head.SHA, nil, nil, &commit)
			if err == nil && commit.SHA == pr.Head.SHA && len(commit.Parents) == 1 && shaPattern.MatchString(commit.Parents[0].SHA) {
				result.DirectHeadParent = commit.Parents[0].SHA
			}
			break
		}
	}
	return result, nil
}

type reviewComment struct {
	AllowSourceReply bool   `json:"allow_source_reply,omitempty"`
	Path             string `json:"path"`
	Line             int    `json:"line"`
	StartLine        int    `json:"start_line,omitempty"`
	Side             string `json:"side,omitempty"`
	Body             string `json:"body"`
}

type createReviewRequest struct {
	PosterID       string          `json:"poster_id,omitempty"`
	ProfileID      string          `json:"profile_id"`
	ProfileVersion string          `json:"profile_version"`
	PRNumber       int             `json:"pull_request_number"`
	HeadSHA        string          `json:"head_commit_sha"`
	Event          string          `json:"event"`
	Body           string          `json:"body"`
	ReviewKey      string          `json:"review_key"`
	Comments       []reviewComment `json:"comments,omitempty"`
	DryRun         bool            `json:"dry_run,omitempty"`
}

type createReviewResult struct {
	identityResult
	PRNumber          int    `json:"pull_request_number"`
	HeadSHA           string `json:"head_commit_sha"`
	Event             string `json:"event"`
	CommentCount      int    `json:"comment_count"`
	Disposition       string `json:"disposition"`
	Replayed          bool   `json:"replayed"`
	DryRun            bool   `json:"dry_run"`
	PositionsVerified bool   `json:"positions_verified"`
	ReviewID          int64  `json:"review_id,omitempty"`
	URL               string `json:"url,omitempty"`
	State             string `json:"state,omitempty"`
}

// reviewLocks serializes calls that share a review key inside this process.
// The journal record is what protects across restarts and replicas.
var reviewLocks sync.Map

const reviewMarkerPrefix = "<!-- repository-tool-review:"

// reviewKeyDigest identifies one review_key on one pull request of one repository.
func reviewKeyDigest(p repositoryProfile, prNumber int, key string) string {
	return hashBytes([]byte(strconv.FormatInt(p.RepositoryID, 10) + "\x00" + strconv.Itoa(prNumber) + "\x00" + key))[:32]
}

// reviewIntent is a digest of everything that makes a review what it is: the
// commit it was written against, the decision, the body and every inline
// comment. A key belongs to exactly one intent.
func reviewIntent(p repositoryProfile, request createReviewRequest) string {
	type comment struct {
		Path             string `json:"path"`
		Line             int    `json:"line"`
		StartLine        int    `json:"start_line"`
		Side             string `json:"side"`
		Body             string `json:"body"`
		AllowSourceReply bool   `json:"allow_source_reply,omitempty"`
	}
	intent := struct {
		RepositoryID int64     `json:"repository_id"`
		PRNumber     int       `json:"pr_number"`
		HeadSHA      string    `json:"head_sha"`
		Event        string    `json:"event"`
		Body         string    `json:"body"`
		Comments     []comment `json:"comments"`
	}{p.RepositoryID, request.PRNumber, request.HeadSHA, request.Event, request.Body, []comment{}}
	for _, c := range request.Comments {
		side := c.Side
		if side == "" {
			side = "RIGHT"
		}
		intent.Comments = append(intent.Comments, comment{c.Path, c.Line, c.StartLine, side, c.Body, c.AllowSourceReply})
	}
	encoded, _ := json.Marshal(intent)
	return hashBytes(encoded)[:32]
}

// reviewMarker is an invisible HTML comment appended to a posted review. It
// lets the tool recognize its own review on GitHub, and which intent it
// carries, even if the journal record is unavailable.
func reviewMarker(keyDigest, intent string) string {
	return reviewMarkerPrefix + keyDigest + ":" + intent + " -->"
}

var hunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

type lineSpan struct{ from, to int }

// commentableLines returns the line ranges of a unified-diff patch that GitHub
// accepts for inline comments: every line inside a hunk, on its own side.
func commentableLines(patch string) (left, right []lineSpan) {
	for _, line := range strings.Split(patch, "\n") {
		m := hunkHeader.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		span := func(start, count string) (lineSpan, bool) {
			from, _ := strconv.Atoi(start)
			n := 1
			if count != "" {
				n, _ = strconv.Atoi(count)
			}
			if n == 0 {
				return lineSpan{}, false
			}
			return lineSpan{from, from + n - 1}, true
		}
		if s, ok := span(m[1], m[2]); ok {
			left = append(left, s)
		}
		if s, ok := span(m[3], m[4]); ok {
			right = append(right, s)
		}
	}
	return left, right
}

func within(spans []lineSpan, line int) bool {
	for _, s := range spans {
		if line >= s.from && line <= s.to {
			return true
		}
	}
	return false
}

func (t *repositoryTool) validateReviewRequest(request createReviewRequest, p repositoryProfile) error {
	if request.PosterID != "" {
		if err := validateMetadata(request.PosterID, "poster_id", 128, true); err != nil {
			return localError(400, "INVALID_REQUEST", err.Error())
		}
	}
	if request.ProfileVersion != p.Version {
		return localError(409, "PROFILE_CHANGED", "profile_version must match the current configured repository policy")
	}
	if !p.AllowPRReview {
		return localError(403, "PR_REVIEW_DISABLED", "PR review posting is disabled for this profile; an operator enables it with allow_pr_review")
	}
	if request.PRNumber <= 0 {
		return localError(400, "INVALID_PR_NUMBER", "pull_request_number must be a positive integer")
	}
	if !shaPattern.MatchString(request.HeadSHA) {
		return localError(400, "INVALID_COMMIT_SHA", "head_commit_sha must be a full lowercase Git commit SHA")
	}
	switch request.Event {
	case "COMMENT", "REQUEST_CHANGES":
	case "APPROVE":
		return localError(400, "REVIEW_EVENT_NOT_ALLOWED", "event APPROVE is not accepted; use COMMENT or REQUEST_CHANGES")
	default:
		return localError(400, "INVALID_REQUEST", "event must be COMMENT or REQUEST_CHANGES")
	}
	if err := validateMetadata(request.Body, "body", t.config.Ext.ReviewBodyBytes, false); err != nil {
		return localError(400, "INVALID_REQUEST", err.Error())
	}
	if err := validateMetadata(request.ReviewKey, "review_key", t.config.Limits.KeyBytes, true); err != nil {
		return localError(400, "INVALID_REQUEST", err.Error())
	}
	if len(request.Comments) > t.config.Ext.ReviewComments {
		return localError(422, "LIMIT_EXCEEDED", fmt.Sprintf("comments received %d entries; allowed %d", len(request.Comments), t.config.Ext.ReviewComments))
	}
	for i, comment := range request.Comments {
		field := fmt.Sprintf("comments[%d]", i)
		if err := validatePath(comment.Path, false); err != nil {
			return localError(400, "INVALID_PATH", field+".path: "+err.Error())
		}
		if !inScope(comment.Path, p.ReadPrefixes) {
			return localError(403, "REPOSITORY_SCOPE_DENIED", field+".path is outside read_prefixes")
		}
		if comment.Line < 1 || comment.StartLine < 0 || (comment.StartLine != 0 && comment.StartLine > comment.Line) {
			return localError(400, "INVALID_COMMENT_POSITION", field+": line must be at least 1 and start_line, when given, no greater than line")
		}
		if comment.Side != "" && comment.Side != "LEFT" && comment.Side != "RIGHT" {
			return localError(400, "INVALID_COMMENT_POSITION", field+".side must be LEFT or RIGHT")
		}
		if err := validateMetadata(comment.Body, field+".body", t.config.Ext.ReviewBodyBytes, false); err != nil {
			return localError(400, "INVALID_REQUEST", err.Error())
		}
	}
	return nil
}

// changedFilePatches returns the patch of every file the PR changes, or
// complete=false when the listing could not be read in full.
func (t *repositoryTool) changedFilePatches(ctx context.Context, p repositoryProfile, pr githubPR) (patches map[string]*string, complete bool, err error) {
	patches = map[string]*string{}
	if pr.ChangedFiles > 3000 {
		return patches, false, nil
	}
	endpoint := repoPath(p) + "/pulls/" + strconv.Itoa(pr.Number) + "/files"
	for page := 1; ; page++ {
		var files []githubChangedFile
		headers, err := t.githubFor(p).Do(ctx, http.MethodGet, endpoint, url.Values{"per_page": {"100"}, "page": {strconv.Itoa(page)}}, nil, &files)
		if err != nil {
			return nil, false, err
		}
		for _, file := range files {
			patches[file.Filename] = file.Patch
		}
		more, err := nextPage(headers, endpoint)
		if err != nil {
			return nil, false, err
		}
		if !more || len(files) == 0 {
			break
		}
	}
	return patches, len(patches) == pr.ChangedFiles, nil
}

// findMarkedReview looks on GitHub for a review carrying this key's marker and
// returns it with the intent digest the marker records ("" for a marker
// written before intents were recorded).
func (t *repositoryTool) findMarkedReview(ctx context.Context, p repositoryProfile, prNumber int, keyDigest string) (*githubReview, string, error) {
	needle := reviewMarkerPrefix + keyDigest
	endpoint := repoPath(p) + "/pulls/" + strconv.Itoa(prNumber) + "/reviews"
	for page := 1; ; page++ {
		var reviews []githubReview
		headers, err := t.githubFor(p).Do(ctx, http.MethodGet, endpoint, url.Values{"per_page": {"100"}, "page": {strconv.Itoa(page)}}, nil, &reviews)
		if err != nil {
			return nil, "", err
		}
		for i := range reviews {
			at := strings.Index(reviews[i].Body, needle)
			if at < 0 {
				continue
			}
			rest := reviews[i].Body[at+len(needle):]
			intent := ""
			if strings.HasPrefix(rest, ":") && len(rest) > 32 {
				intent = rest[1:33]
			}
			return &reviews[i], intent, nil
		}
		more, err := nextPage(headers, endpoint)
		if err != nil {
			return nil, "", err
		}
		if !more || len(reviews) == 0 {
			return nil, "", nil
		}
	}
}

// reviewConflict reports a review_key reused for a different review.
func reviewConflict() *operationError {
	return localError(409, "IDEMPOTENCY_CONFLICT", "review_key already belongs to a different review of this pull request (another commit, decision, body or comments); use a new review_key for a new review")
}

// reviewLookAgainSeconds is the pause suggested before looking for an
// unconfirmed review again. It is guidance for the caller, not a release timer.
const reviewLookAgainSeconds = 15

// reviewUnconfirmed reports an attempt whose outcome is unknown. Such an
// attempt has no expiry: no amount of waiting proves GitHub did not create the
// review, so this key only ever looks from here on and never sends again.
func reviewUnconfirmed() *operationError {
	problem := localError(409, "REVIEW_OUTCOME_UNKNOWN", fmt.Sprintf("An attempt to post this review was not confirmed by GitHub, and this review_key will not send it again. Call again with the same review_key and identical content in about %d seconds to look for it: if GitHub holds the review it is returned. Retain that key for recovery.", reviewLookAgainSeconds))
	problem.Problem.Details = map[string]string{"retry_after": strconv.Itoa(reviewLookAgainSeconds)}
	return problem
}

// reviewUnverifiable reports a review on GitHub that carries this key's marker
// but cannot be shown to be the review now requested.
func reviewUnverifiable() *operationError {
	return localError(409, "REVIEW_KEY_UNVERIFIABLE", "A review posted under this review_key exists on GitHub, but its marker does not verify this request. Keep the original key and inspect the existing review before taking further action.")
}

func reviewJournalFailure(err error, message string) *operationError {
	var local *operationError
	if errors.As(err, &local) {
		return local
	}
	problem := localError(503, "REVIEW_JOURNAL_UNAVAILABLE", message)
	problem.cause = err
	return problem
}

func (t *repositoryTool) createPullRequestReview(ctx context.Context, request createReviewRequest) (any, error) {
	p, err := t.profile(request.ProfileID)
	if err != nil {
		return nil, err
	}
	if err = t.validateReviewRequest(request, p); err != nil {
		return nil, err
	}
	if t.reviews == nil {
		return nil, localError(503, "REVIEW_JOURNAL_UNAVAILABLE", "A verified durable journal is required before a review can be posted")
	}
	keyDigest, intent := reviewKeyDigest(p, request.PRNumber, request.ReviewKey), reviewIntent(p, request)
	lock, _ := reviewLocks.LoadOrStore(keyDigest, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()

	result := createReviewResult{identityResult: profileIdentity(p), PRNumber: request.PRNumber, HeadSHA: request.HeadSHA, Event: request.Event, CommentCount: len(request.Comments), DryRun: request.DryRun, PositionsVerified: true}
	// existing fills the result from the review GitHub holds, not from this
	// request: a replay reports the commit and state of what was actually posted.
	existing := func(review githubReview, event string, comments int) any {
		result.Disposition, result.Replayed = "existing", true
		result.ReviewID, result.URL, result.State = review.ID, review.URL, review.State
		result.Event, result.CommentCount = event, comments
		if review.CommitID != "" {
			result.HeadSHA = review.CommitID
		}
		return result
	}

	// The journal is consulted before anything else. A key that already has a
	// completed review answers from the record even if the pull request has
	// since moved on or closed.
	record, err := t.reviews.LoadReview(ctx, keyDigest)
	if err != nil {
		return nil, reviewJournalFailure(err, "Could not read the durable review journal. Retry the identical request with the same review_key to check for an earlier post.")
	}
	if record != nil && record.Intent != intent {
		return nil, reviewConflict()
	}
	if record != nil && record.PosterID != "" && record.PosterID != request.PosterID {
		return nil, reviewConflict()
	}
	if record != nil && record.State == reviewCompleted {
		return existing(githubReview{ID: record.ReviewID, URL: record.URL, State: record.ReviewState, CommitID: record.ReviewCommit}, record.Event, record.CommentCount), nil
	}
	if err = t.checkIdentity(ctx, p); err != nil {
		return nil, err
	}
	if record != nil {
		// An earlier attempt has no confirmed outcome. Look; do not resend.
		found, foundIntent, err := t.findMarkedReview(ctx, p, request.PRNumber, keyDigest)
		if err != nil {
			return nil, err
		}
		if found == nil {
			// Absence proves nothing, however long it lasts.
			return nil, reviewUnconfirmed()
		}
		if foundIntent != record.Intent {
			return nil, reviewUnverifiable()
		}
		if err := t.reviews.CompleteReview(ctx, keyDigest, *found); err != nil {
			t.logWarn(ctx, "Review journal record could not be completed", map[string]any{"operation": "create_pull_request_review", "error_type": "journal_error"})
		}
		return existing(*found, record.Event, record.CommentCount), nil
	}

	pr, err := t.getPR(ctx, p, request.PRNumber)
	if err != nil {
		return nil, err
	}
	if pr.State != "open" {
		return nil, localError(409, "PR_NOT_OPEN", "the pull request is "+pr.State+"; reviews are posted only on open pull requests")
	}
	if pr.Base.Ref != p.BaseBranch {
		return nil, localError(409, "PR_BASE_MISMATCH", "the pull request does not target this profile's base branch")
	}
	if pr.Head.SHA != request.HeadSHA {
		problem := localError(409, "STALE_HEAD", "head_commit_sha is not the pull request's current head; read the changes again before reviewing")
		problem.Problem.Details = map[string]string{"field": "head_commit_sha", "received": request.HeadSHA, "current": pr.Head.SHA}
		return nil, problem
	}
	if len(request.Comments) > 0 {
		patches, complete, err := t.changedFilePatches(ctx, p, pr)
		if err != nil {
			return nil, err
		}
		for i, comment := range request.Comments {
			patch, changed := patches[comment.Path]
			if !changed {
				if !complete {
					result.PositionsVerified = false
					continue
				}
				return nil, invalidPosition(i, comment.Path+" is not changed by this pull request")
			}
			if patch == nil {
				// GitHub omits the patch of large or binary files.
				result.PositionsVerified = false
				continue
			}
			left, right := commentableLines(*patch)
			spans := right
			if comment.Side == "LEFT" {
				spans = left
			}
			if !within(spans, comment.Line) || (comment.StartLine != 0 && !within(spans, comment.StartLine)) {
				return nil, invalidPosition(i, fmt.Sprintf("line %d of %s is outside the diff on that side", comment.Line, comment.Path))
			}
		}
	}

	{
		// No journal record, but GitHub may still hold this review, for example
		// after the journal was lost. Only a marker that carries this exact
		// intent identifies it; a marker without one is not taken on trust.
		found, foundIntent, err := t.findMarkedReview(ctx, p, request.PRNumber, keyDigest)
		if err != nil {
			return nil, err
		}
		if found != nil {
			if foundIntent == "" {
				return nil, reviewUnverifiable()
			}
			if foundIntent != intent {
				return nil, reviewConflict()
			}
			if !request.DryRun {
				adopted := reviewRecord{Intent: intent, AttemptedAt: time.Now(), HeadSHA: request.HeadSHA, Event: request.Event, CommentCount: len(request.Comments)}
				if began, err := t.reviews.BeginReview(ctx, keyDigest, adopted, t.config.Ext.ReviewRecords); err == nil && began {
					_ = t.reviews.CompleteReview(ctx, keyDigest, *found)
				}
			}
			return existing(*found, request.Event, len(request.Comments)), nil
		}
	}
	if request.DryRun {
		result.Disposition = "dry_run"
		return result, nil
	}

	// Record the attempt durably before sending, so a cancelled or timed-out
	// call still leaves a trace that stops a blind resend.
	began, err := t.reviews.BeginReview(ctx, keyDigest, reviewRecord{PublicReplyRoots: publicReplyRoots(request), PosterID: request.PosterID, Intent: intent, AttemptedAt: time.Now(), HeadSHA: request.HeadSHA, Event: request.Event, CommentCount: len(request.Comments), BodyHash: hashBytes([]byte(request.Body))}, t.config.Ext.ReviewRecords)
	if err != nil {
		return nil, reviewJournalFailure(err, "This call stopped before sending the review to GitHub. Retry the identical request with the same review_key.")
	}
	if !began {
		// Another call recorded an attempt for this key first.
		return nil, reviewUnconfirmed()
	}

	type postedComment struct {
		Path      string `json:"path"`
		Body      string `json:"body"`
		Line      int    `json:"line"`
		Side      string `json:"side"`
		StartLine int    `json:"start_line,omitempty"`
		StartSide string `json:"start_side,omitempty"`
	}
	payload := struct {
		CommitID string          `json:"commit_id"`
		Body     string          `json:"body"`
		Event    string          `json:"event"`
		Comments []postedComment `json:"comments,omitempty"`
	}{CommitID: request.HeadSHA, Body: request.Body + "\n\n" + reviewMarker(keyDigest, intent), Event: request.Event}
	for _, comment := range request.Comments {
		side := comment.Side
		if side == "" {
			side = "RIGHT"
		}
		posted := postedComment{Path: comment.Path, Body: comment.Body, Line: comment.Line, Side: side}
		if comment.StartLine != 0 && comment.StartLine != comment.Line {
			posted.StartLine, posted.StartSide = comment.StartLine, side
		}
		payload.Comments = append(payload.Comments, posted)
	}
	var review githubReview
	_, err = t.github.Do(ctx, http.MethodPost, repoPath(p)+"/pulls/"+strconv.Itoa(request.PRNumber)+"/reviews", nil, payload, &review)
	// The journal update after the send must not be lost to a caller that has
	// already gone away. Its deadline starts only now, so a slow POST cannot
	// use it up.
	journal, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err != nil {
		if reviewNotSent(err) {
			// The write stopped before dispatch or GitHub refused it, so a
			// subsequent call may use the same key.
			if abandonErr := t.reviews.AbandonReview(journal, keyDigest, 1); abandonErr != nil {
				t.logWarn(ctx, "Review journal record could not be removed", map[string]any{"operation": "create_pull_request_review", "error_type": "journal_error"})
			}
			var upstream *githubError
			if errors.As(err, &upstream) && upstream.Status == http.StatusUnprocessableEntity {
				message := "GitHub rejected the review"
				if upstream.Message != "" {
					message += ": " + upstream.Message
				}
				return nil, localError(422, "REVIEW_REJECTED", message)
			}
			return nil, err
		}
		// No answer, a server error or a cancelled call: the review may exist.
		// The journal record stays, and later calls look instead of resending.
		return nil, reviewUnconfirmed()
	}
	if review.ID <= 0 {
		return nil, reviewUnconfirmed()
	}
	review.posterConfirmed = true
	if err := t.reviews.CompleteReview(journal, keyDigest, review); err != nil {
		// The review exists; the next call finds its marker and completes the record.
		t.logWarn(ctx, "Review journal record could not be completed", map[string]any{"operation": "create_pull_request_review", "error_type": "journal_error"})
	}
	result.Disposition = "created"
	result.ReviewID, result.URL, result.State = review.ID, review.URL, review.State
	return result, nil
}

// reviewNotSent reports whether a failed POST certainly created nothing: GitHub
// refused it with a client-error status, or the tool stopped before sending.
func reviewNotSent(err error) bool {
	var unsent *githubWriteNotSent
	if errors.As(err, &unsent) {
		return true
	}
	var upstream *githubError
	if errors.As(err, &upstream) {
		// Only explicit precondition/auth/validation/rate refusals prove no
		// effect. A 408 or a proxy-specific 4xx can follow an uncertain write.
		switch upstream.Status {
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusGone, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity, http.StatusTooManyRequests:
			return true
		default:
			return false
		}
	}
	var local *operationError
	if errors.As(err, &local) {
		return local.Problem.Code == "UPSTREAM_REQUEST_BUDGET" || local.Problem.Code == "UPSTREAM_REQUEST_TOO_LARGE"
	}
	return false
}

func invalidPosition(index int, reason string) *operationError {
	problem := localError(422, "INVALID_COMMENT_POSITION", fmt.Sprintf("comments[%d]: %s", index, reason))
	problem.Problem.Details = map[string]string{"field": fmt.Sprintf("comments[%d]", index)}
	return problem
}
