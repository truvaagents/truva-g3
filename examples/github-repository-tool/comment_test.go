package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type commentFixture struct {
	tool          *repositoryTool
	store         *redisPublicationStore
	p             repositoryProfile
	root, source  githubReviewComment
	review        githubReview
	head          string
	posts         int
	postErr       error
	postAuthor    *githubUser
	beforeReceipt func(githubReviewComment)
	comments      []githubReviewComment
}

func newCommentFixture(t *testing.T) *commentFixture {
	t.Helper()
	store, _ := testPublicationStore(t)
	p := repositoryProfile{ID: "review", Version: "policy", Repository: "owner/repo", RepositoryID: 123, BaseBranch: "main", ReadPrefixes: []string{"."}, AllowPRReview: true}
	f := &commentFixture{store: store, p: p, head: strings.Repeat("a", 40)}
	actor := &githubUser{ID: 42, Login: "shared-human-account", Type: "User"}
	f.root = githubReviewComment{ID: 10, User: actor, Body: "Original finding", Path: "service.go", ReviewID: 50, PullRequestURL: "https://api.github.com/repos/owner/repo/pulls/1"}
	f.source = f.root
	f.source.ID, f.source.InReplyToID, f.source.Body = 11, 10, "I believe this was fixed; can you check?"
	key, intent := strings.Repeat("b", 32), strings.Repeat("c", 32)
	f.review = githubReview{posterConfirmed: true, ID: 50, User: actor, Body: "Review\n\n" + reviewMarker(key, intent), CommitID: f.head}
	if ok, err := store.BeginReview(context.Background(), key, reviewRecord{PosterID: "github-pr-review-agent", Intent: intent, AttemptedAt: time.Now()}, 100); err != nil || !ok {
		t.Fatalf("seed review: %v", err)
	}
	if err := store.CompleteReview(context.Background(), key, f.review); err != nil {
		t.Fatal(err)
	}
	f.comments = []githubReviewComment{f.root, f.source}
	f.tool = newRepositoryTool(toolConfig{Limits: defaultLimits()}, []repositoryProfile{p}, readAPIFunc(f.call), nil)
	f.tool.reviews, f.tool.comments = store, store
	return f
}

func (f *commentFixture) call(_ context.Context, method, path string, _ url.Values, input, out any) (http.Header, error) {
	if method == http.MethodPost {
		f.posts++
		if path != "/repos/owner/repo/pulls/1/comments/10/replies" {
			return nil, fmt.Errorf("wrong reply endpoint: %s", path)
		}
		if f.postErr != nil {
			return nil, f.postErr
		}
		body := input.(map[string]string)["body"]
		c := f.source
		if f.postAuthor != nil {
			c.User = f.postAuthor
		}
		c.ID, c.Body, c.URL = 100, body, "https://github.com/owner/repo/pull/1#discussion_r100"
		f.comments = append(f.comments, c)
		if f.beforeReceipt != nil {
			f.beforeReceipt(c)
		}
		return nil, readJSON(out, c)
	}
	switch path {
	case "/repos/owner/repo":
		return nil, readJSON(out, repositoryIdentity{ID: 123})
	case "/repos/owner/repo/pulls/1":
		return nil, readJSON(out, githubPR{Number: 1, State: "open", Head: prSide{SHA: f.head}, Base: prSide{Ref: "main", Repo: &repositoryIdentity{ID: 123}}})
	case "/repos/owner/repo/pulls/1/reviews/50":
		return nil, readJSON(out, f.review)
	case "/repos/owner/repo/pulls/1/reviews":
		return nil, readJSON(out, []githubReview{f.review})
	case "/repos/owner/repo/issues/1/comments":
		return nil, readJSON(out, []githubIssueComment{{ID: 70, User: f.root.User, Body: f.root.Body}})
	case "/repos/owner/repo/pulls/1/comments":
		return nil, readJSON(out, f.comments)
	}
	if strings.HasPrefix(path, "/repos/owner/repo/pulls/1/reviews/") {
		return nil, readJSON(out, f.review)
	}
	prefix := "/repos/owner/repo/pulls/comments/"
	if strings.HasPrefix(path, prefix) {
		id, _ := strconv.ParseInt(strings.TrimPrefix(path, prefix), 10, 64)
		// Source/root are independently editable to exercise canonical reads.
		if id == f.source.ID {
			return nil, readJSON(out, f.source)
		}
		if id == f.root.ID {
			return nil, readJSON(out, f.root)
		}
		for _, c := range f.comments {
			if c.ID == id {
				return nil, readJSON(out, c)
			}
		}
	}
	return nil, fmt.Errorf("unexpected GitHub path %s %s", method, path)
}

func TestDiscussionMarksOnlyExactConfirmedReviewBodies(t *testing.T) {
	f := newCommentFixture(t)
	key := strings.Repeat("b", 32)
	line := 4
	f.root.OriginalLine, f.root.OriginalCommitID, f.root.Side = &line, f.head, "RIGHT"
	f.comments[0] = f.root
	roots, _ := json.Marshal([]string{replyRootDigest(f.root.Path, "RIGHT", line, f.root.Body)})
	if err := f.store.client.HSet(t.Context(), f.store.reviewKey(key), "head_sha", f.head,
		"body_hash", hashBytes([]byte("Review")), "public_reply_roots", string(roots)).Err(); err != nil {
		t.Fatal(err)
	}
	request := listCommentsRequest{PRNumber: 1, ProfileID: f.p.ID, IdentifyPoster: "github-pr-review-agent"}
	got, err := f.tool.listPullRequestComments(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	result := got.(commentsResult)
	if result.Reviews[0].ConfirmedPoster != request.IdentifyPoster ||
		result.ReviewComments[0].ConfirmedPoster != request.IdentifyPoster ||
		result.ReviewComments[1].ConfirmedPoster != "" || len(result.IssueComments) != 1 {
		t.Fatalf("wrong discussion ownership: %+v", result)
	}
	f.review.Body = strings.Replace(f.review.Body, "Review\n", "Edited review\n", 1)
	f.comments[0].Body += " after an edit"
	got, err = f.tool.listPullRequestComments(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	result = got.(commentsResult)
	if result.Reviews[0].ConfirmedPoster != "" || result.ReviewComments[0].ConfirmedPoster != "" {
		t.Fatal("edited discussion could suppress a new finding")
	}
}

func (f *commentFixture) request() commentContextRequest {
	return commentContextRequest{ProfileID: f.p.ID, PRNumber: 1, CommentID: f.source.ID, Kind: "review_comment", PosterID: "github-pr-review-agent"}
}
func (f *commentFixture) reply(t *testing.T) replyCommentRequest {
	t.Helper()
	thread, err := f.tool.commentContext(context.Background(), f.request())
	if err != nil || !thread.Eligible {
		t.Fatalf("context: %+v %v", thread, err)
	}
	return replyCommentRequest{commentContextRequest: f.request(), ProfileVersion: f.p.Version, HeadSHA: f.head, Fingerprint: thread.Fingerprint, Body: "Confirmed against current source.", ReplyKey: "one-human-reply"}
}

func TestCommentReceiptRaceOwnEditsAndSharedHumanAccount(t *testing.T) {
	f := newCommentFixture(t)
	req := f.reply(t)
	f.beforeReceipt = func(c githubReviewComment) {
		request := f.request()
		request.CommentID = c.ID
		ctx, err := f.tool.commentContext(context.Background(), request)
		if err != nil || ctx.Eligible || ctx.Origin != "pending" {
			t.Fatalf("POST-before-receipt loop guard failed: %+v %v", ctx, err)
		}
	}
	got, err := f.tool.replyToComment(context.Background(), req)
	if err != nil || got.(replyCommentResult).CommentID != 100 {
		t.Fatalf("post: %+v %v", got, err)
	}
	// Simulate a new tool replica: ownership lives in Redis, not local memory.
	replica := newRepositoryTool(f.tool.config, []repositoryProfile{f.p}, readAPIFunc(f.call), nil)
	replica.reviews = f.store
	replica.comments = &redisPublicationStore{client: f.store.client, prefix: f.store.prefix}
	request := f.request()
	request.CommentID = 100
	postedBody := f.comments[len(f.comments)-1].Body
	f.comments[len(f.comments)-1].Body = "Edited outgoing comment without a marker"
	own, err := replica.commentContext(context.Background(), request)
	if err != nil || own.Eligible || own.Origin != "automation" {
		t.Fatalf("edited own ID not ignored: %+v %v", own, err)
	}
	f.comments[len(f.comments)-1].User = &githubUser{ID: 42, Login: "renamed-human-account", Type: "User"}
	if renamed, err := replica.commentContext(context.Background(), request); err != nil || renamed.Origin != "automation" {
		t.Fatalf("login rename lost numeric identity: %+v %v", renamed, err)
	}
	f.comments[len(f.comments)-1].User = &githubUser{ID: 43, Login: "shared-human-account", Type: "User"}
	if _, err := replica.commentContext(context.Background(), request); readProblemCode(err) != "COMMENT_IDENTITY_CONFLICT" {
		t.Fatalf("changed numeric identity trusted by login: %v", err)
	}
	f.comments[len(f.comments)-1].User = f.source.User
	// Same numeric author and an exact copied outgoing body are still a human
	// request when the comment ID is new and no write is pending.
	f.source.ID, f.source.Body = 101, postedBody
	f.comments = append(f.comments, f.source)
	human, err := replica.commentContext(context.Background(), f.request())
	if err != nil || !human.Eligible || human.Origin != "external" {
		t.Fatalf("shared account human suppressed: %+v %v", human, err)
	}
	got, err = f.tool.replyToComment(context.Background(), req)
	if err != nil || got.(replyCommentResult).Disposition != "existing" || f.posts != 1 {
		t.Fatalf("replay duplicated write: %+v %v posts=%d", got, err, f.posts)
	}
}

func TestUnknownReplyBlocksThreadWithoutResendOrMarkerAdoption(t *testing.T) {
	f := newCommentFixture(t)
	req := f.reply(t)
	f.postErr = errors.New("transport disconnected after possible write")
	_, err := f.tool.replyToComment(context.Background(), req)
	if readProblemCode(err) != "REPLY_OUTCOME_UNKNOWN" {
		t.Fatal(err)
	}
	_, err = f.tool.replyToComment(context.Background(), req)
	if readProblemCode(err) != "REPLY_OUTCOME_UNKNOWN" || f.posts != 1 {
		t.Fatalf("unknown write resent: %v posts=%d", err, f.posts)
	}
	thread, err := f.tool.commentContext(context.Background(), f.request())
	if err != nil || thread.Eligible || thread.Origin != "pending" {
		t.Fatalf("unknown thread not blocked: %+v %v", thread, err)
	}
}

func TestReplyCancelledBeforeHTTPReleasesReservation(t *testing.T) {
	f := newCommentFixture(t)
	req := f.reply(t)
	client := clientFixture(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("reply reached HTTP transport while the client slot was held")
		return nil, nil
	})
	client.serial <- struct{}{}
	f.tool.github = readAPIFunc(func(ctx context.Context, method, path string, query url.Values, input, out any) (http.Header, error) {
		if method == http.MethodPost {
			wait, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
			defer cancel()
			return client.Do(wait, method, path, query, input, out)
		}
		return f.call(ctx, method, path, query, input, out)
	})
	if _, err := f.tool.replyToComment(t.Context(), req); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lost pre-send timeout: %v", err)
	}
	f.tool.github = readAPIFunc(f.call)
	thread, err := f.tool.commentContext(t.Context(), f.request())
	if err != nil || !thread.Eligible {
		t.Fatalf("pre-send timeout blocked the thread: %+v %v", thread, err)
	}
	result, err := f.tool.replyToComment(t.Context(), req)
	if err != nil || result.(replyCommentResult).Disposition != "created" || f.posts != 1 {
		t.Fatalf("same-key retry did not post once: %+v %v posts=%d", result, err, f.posts)
	}
}

func TestHTTPTimeoutAndAmbiguousRefusalsKeepLoopGuard(t *testing.T) {
	for _, status := range []int{408, 409, 499, 500, 502, 503} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			f := newCommentFixture(t)
			req := f.reply(t)
			f.postErr = &githubError{Status: status, Write: true}
			if _, err := f.tool.replyToComment(context.Background(), req); readProblemCode(err) != "REPLY_OUTCOME_UNKNOWN" {
				t.Fatalf("ambiguous HTTP status released write: %v", err)
			}
			if _, err := f.tool.replyToComment(context.Background(), req); readProblemCode(err) != "REPLY_OUTCOME_UNKNOWN" || f.posts != 1 {
				t.Fatalf("ambiguous write resent: %v posts=%d", err, f.posts)
			}
			thread, err := f.tool.commentContext(context.Background(), f.request())
			if err != nil || thread.Origin != "pending" || thread.Eligible {
				t.Fatalf("ambiguous write lost loop guard: %+v %v", thread, err)
			}
		})
	}
}

func TestCommentScopeStalenessAndForgedOwnership(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*commentFixture)
		code   string
	}{
		{"wrong PR", func(f *commentFixture) { f.source.PullRequestURL = "https://api.github.com/repos/owner/repo/pulls/2" }, "COMMENT_SCOPE_MISMATCH"},
		{"stale head", func(f *commentFixture) { f.head = strings.Repeat("d", 40) }, "STALE_HEAD"},
		{"edited question", func(f *commentFixture) { f.source.Body = "Changed the question" }, "STALE_COMMENT"},
		{"copied review marker", func(f *commentFixture) { f.review.ID = 51; f.root.ReviewID = 51 }, "COMMENT_NOT_ELIGIBLE"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newCommentFixture(t)
			req := f.reply(t)
			test.change(f)
			_, err := f.tool.replyToComment(context.Background(), req)
			if readProblemCode(err) != test.code || f.posts != 0 {
				t.Fatalf("guard failed: %v posts=%d", err, f.posts)
			}
		})
	}
}

func TestReplyJournalReplicaClaimsPersistenceAndLargeIDs(t *testing.T) {
	store, client := testPublicationStore(t)
	ctx := context.Background()
	seed := replyRecord{Key: "one", Intent: "intent", Thread: "thread", PosterID: "agent"}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, err := store.BeginReply(ctx, seed, 100); err != nil {
				t.Error(err)
			} else if ok {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("replica winners=%d", wins.Load())
	}
	seed.CommentID, seed.AuthorID = 9007199254740993, 9007199254740995
	if err := store.CompleteReply(ctx, seed); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteReply(ctx, seed); err != nil {
		t.Fatal(err)
	}
	got, err := store.OutgoingReply(ctx, seed.Thread, seed.CommentID)
	if err != nil || got.CommentID != seed.CommentID || got.AuthorID != seed.AuthorID {
		t.Fatalf("opaque IDs rounded: %+v %v", got, err)
	}
	wrong := seed
	wrong.CommentID++
	if err := store.CompleteReply(ctx, wrong); err == nil {
		t.Fatal("conflicting receipt replaced original ID")
	}
	for _, key := range []string{store.replyKey(seed.Key), store.replyOutgoing(seed.Thread, seed.CommentID)} {
		if ttl, err := client.TTL(ctx, key).Result(); err != nil || ttl != -1 {
			t.Fatalf("identity expiry: %s %v", ttl, err)
		}
	}
	if pending, err := store.PendingReply(ctx, seed.Thread); err != nil || pending != nil {
		t.Fatalf("confirmed reply stayed pending: %+v %v", pending, err)
	}
}

type unavailableReplyReceipts struct{ commentJournal }

func (unavailableReplyReceipts) CompleteReply(context.Context, replyRecord) error {
	return errors.New("offline")
}

func TestReplyRefusalReleasesThreadAndRecoveryRequiresKnownID(t *testing.T) {
	f := newCommentFixture(t)
	req := f.reply(t)
	f.postErr = &githubError{Status: 422, Write: true}
	if _, err := f.tool.replyToComment(context.Background(), req); err == nil {
		t.Fatal("GitHub refusal lost")
	}
	thread, err := f.tool.commentContext(context.Background(), f.request())
	if err != nil || !thread.Eligible {
		t.Fatalf("definite refusal blocked thread: %+v %v", thread, err)
	}
	// GitHub created the comment, then the transport lost its receipt.
	f.postErr = nil
	f.beforeReceipt = func(githubReviewComment) { f.postErr = errors.New("lost receipt") }
	// Simulate this at the journal layer without inventing marker ownership.
	encoded, _ := json.Marshal(req)
	key := hashBytes([]byte("123/1/github-pr-review-agent/" + req.ReplyKey))
	r := replyRecord{Key: key, Intent: hashBytes(encoded), PosterID: req.PosterID, Kind: req.Kind, Thread: thread.ThreadKey, RepositoryID: 123, PRNumber: 1, SourceID: 11, RootID: 10, ExpectedAuthorID: 42, Body: "Exact pending outgoing body", Marker: "nonce"}
	if began, err := f.store.BeginReply(context.Background(), r, 100); err != nil || !began {
		t.Fatal(err)
	}
	c := f.source
	c.ID, c.Body, c.URL = 100, r.Body, "https://github.com/owner/repo/pull/1#discussion_r100"
	f.comments = append(f.comments, c)
	stillBlocked, err := f.tool.commentContext(context.Background(), f.request())
	if err != nil || stillBlocked.Origin != "pending" {
		t.Fatal("body search auto-adopted an unconfirmed comment")
	}
	recovery := reconcileReplyRequest{ProfileID: f.p.ID, PRNumber: 1, PosterID: req.PosterID, ReplyKey: req.ReplyKey, ConfirmedCommentID: 11}
	if _, err := f.tool.reconcileCommentReply(context.Background(), recovery); readProblemCode(err) != "COMMENT_IDENTITY_CONFLICT" {
		t.Fatalf("wrong recovery ID accepted: %v", err)
	}
	recovery.ConfirmedCommentID = 100
	f.tool.comments = unavailableReplyReceipts{f.store}
	_, err = f.tool.reconcileCommentReply(t.Context(), recovery)
	var problem *operationError
	if !errors.As(err, &problem) || problem.Problem.Code != "REVIEW_JOURNAL_UNAVAILABLE" || problem.Problem.Details["confirmed_comment_id"] != "100" || !strings.Contains(problem.Problem.Message, "GitHub confirmed") {
		t.Fatalf("confirmed reply lost during journal outage: %v", err)
	}
	f.tool.comments = f.store
	if _, err := f.tool.reconcileCommentReply(context.Background(), recovery); err != nil {
		t.Fatal(err)
	}
	request := f.request()
	request.CommentID = 100
	own, err := f.tool.commentContext(context.Background(), request)
	if err != nil || own.Origin != "automation" || own.Eligible {
		t.Fatalf("recovered outgoing ID not ignored: %+v %v", own, err)
	}
	if f.posts != 1 {
		t.Fatal("reconciliation sent a GitHub write")
	}
}

func TestLegacyAndMarkerRecoveredReviewsDoNotEstablishPosterIdentity(t *testing.T) {
	for _, legacy := range []bool{true, false} {
		f := newCommentFixture(t)
		key := strings.Repeat("b", 32)
		if legacy {
			_ = f.store.client.HDel(context.Background(), f.store.reviewKey(key), "poster_id").Err()
		} else {
			_ = f.store.client.HDel(context.Background(), f.store.reviewKey(key), "author_id").Err()
			found := f.review
			found.posterConfirmed = false
			if err := f.store.CompleteReview(context.Background(), key, found); err != nil {
				t.Fatal(err)
			}
		}
		thread, err := f.tool.commentContext(context.Background(), f.request())
		if err != nil || thread.Eligible {
			t.Fatalf("unconfirmed ownership admitted: legacy=%v %+v %v", legacy, thread, err)
		}
	}
}

func TestConversationCommandUsesCanonicalPRAndExactAddressing(t *testing.T) {
	for _, body := range []string{"/pr-review please explain", "ordinary conversation", "> /pr-review copied command", "/pr-reviewer"} {
		f := newCommentFixture(t)
		original := f.tool.github
		f.tool.github = readAPIFunc(func(ctx context.Context, method, path string, q url.Values, input, out any) (http.Header, error) {
			c := githubIssueComment{ID: 20, User: &githubUser{ID: 42, Login: "shared-human-account", Type: "User"}, Body: body, IssueURL: "https://api.github.com/repos/owner/repo/issues/1"}
			if path == "/repos/owner/repo/issues/comments/20" {
				return nil, readJSON(out, c)
			}
			if path == "/repos/owner/repo/issues/1/comments" {
				return nil, readJSON(out, []githubIssueComment{c})
			}
			return original.Do(ctx, method, path, q, input, out)
		})
		request := f.request()
		request.Kind, request.CommentID = "issue_comment", 20
		thread, err := f.tool.commentContext(context.Background(), request)
		if err != nil || thread.Eligible != (body == "/pr-review please explain") {
			t.Fatalf("canonical conversation addressing: %q %+v %v", body, thread, err)
		}
	}
}

func TestCommentCapabilitiesExposeRequiredFieldsAndThreadBudget(t *testing.T) {
	f := newCommentFixture(t)
	schema := f.tool.schemas["/api/capabilities/reply_to_pull_request_comment/schema"]
	properties := schema["properties"].(map[string]any)
	for _, name := range []string{"profile_id", "pull_request_number", "comment_id", "comment_kind", "poster_id", "profile_version", "head_commit_sha", "source_fingerprint", "body", "reply_key"} {
		if properties[name] == nil {
			t.Fatalf("missing embedded schema field %s", name)
		}
	}
	f.tool.config.Ext.CommentThreadBytes = 1
	thread, err := f.tool.commentContext(context.Background(), f.request())
	if err != nil || thread.Eligible || thread.Complete || thread.Reason != "thread_context_limit" {
		t.Fatalf("thread budget silently truncated: %+v %v", thread, err)
	}
}

func TestReplyCapabilityDecodesAdvertisedFlatRequest(t *testing.T) {
	f := newCommentFixture(t)
	payload, err := json.Marshal(f.reply(t))
	if err != nil {
		t.Fatal(err)
	}
	const path = "/api/capabilities/reply_to_pull_request_comment"
	handler := serveCapability(f.tool, "reply_to_pull_request_comment", f.tool.replyToComment)
	cases := []struct {
		name, disposition string
		payload           []byte
		status            int
	}{
		{"unknown field", "", bytes.Replace(payload, []byte(`"profile_id"`), []byte(`"extra_profile_id"`), 1), http.StatusBadRequest},
		{"wrong case", "", bytes.Replace(payload, []byte(`"profile_id"`), []byte(`"Profile_id"`), 1), http.StatusBadRequest},
		{"posted", "created", payload, http.StatusOK},
		{"replay", "existing", payload, http.StatusOK},
	}
	for _, check := range cases {
		t.Run(check.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewReader(check.payload)))
			if recorder.Code != check.status {
				t.Fatalf("reply HTTP %d, want %d: %s", recorder.Code, check.status, recorder.Body.String())
			}
			if check.disposition == "" {
				return
			}
			var result struct {
				Success bool
				Data    replyCommentResult
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil || !result.Success || result.Data.CommentID != 100 ||
				result.Data.Disposition != check.disposition || f.posts != 1 {
				t.Fatalf("unexpected reply receipt or POST count: %+v posts=%d err=%v", result, f.posts, err)
			}
		})
	}
}

func TestCanonicalCommentParentScope(t *testing.T) {
	p := repositoryProfile{Repository: "Owner/Repo"}
	for _, test := range []struct {
		url string
		ok  bool
	}{
		{"https://api.github.com/repos/owner/repo/pulls/1", true},
		{"https://api.github.com/repos/other/repo/pulls/1", false},
		{"https://api.github.com/repos/owner/repo/pulls/2", false},
		{"https://attacker@api.github.com/repos/owner/repo/pulls/1", false},
		{"https://api.github.com.attacker/repos/owner/repo/pulls/1", false},
		{"https://api.github.com/repos/owner/repo/pulls/1?other=2", false},
	} {
		if got := validCommentParent(test.url, p, 1, "pulls"); got != test.ok {
			t.Fatalf("parent %s: %v", test.url, got)
		}
	}
}

func TestOriginSnapshotNeverMissesPendingAndConfirmedIdentity(t *testing.T) {
	store, _ := testPublicationStore(t)
	ctx := context.Background()
	record := replyRecord{Key: "atomic-origin", Intent: "one-intent", Thread: "one-thread", PosterID: "github-pr-review-agent"}
	if ok, err := store.BeginReply(ctx, record, 100); err != nil || !ok {
		t.Fatal(err)
	}
	record.CommentID, record.AuthorID = 100, 42
	var readers sync.WaitGroup
	for range 8 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for range 50 {
				outgoing, pending, err := store.ReadCommentOrigin(ctx, record.Thread, record.CommentID)
				if err != nil {
					t.Error(err)
					return
				}
				if outgoing == nil && pending == nil {
					t.Error("origin read crossed the completion boundary and lost both guards")
					return
				}
			}
		}()
	}
	if err := store.CompleteReply(ctx, record); err != nil {
		t.Fatal(err)
	}
	readers.Wait()
	outgoing, pending, err := store.ReadCommentOrigin(ctx, record.Thread, record.CommentID)
	if err != nil || outgoing == nil || outgoing.CommentID != record.CommentID || pending != nil {
		t.Fatalf("completed snapshot: %+v %+v %v", outgoing, pending, err)
	}
}

func TestSourceReplyPermissionSurvivesJournalReloadAndRootEdits(t *testing.T) {
	store, client := testPublicationStore(t)
	ctx := t.Context()
	request := createReviewRequest{HeadSHA: "head", Comments: []reviewComment{
		{Path: "orders.go", Line: 2, Body: "Ordinary defect", AllowSourceReply: true},
		{Path: "orders.go", Line: 3, Body: "Inspect this location privately"},
	}}
	intent := reviewIntent(repositoryProfile{}, request)
	roots := publicReplyRoots(request)
	request.Comments[0].AllowSourceReply = false
	if reviewIntent(repositoryProfile{}, request) == intent {
		t.Fatal("source disclosure permission not bound to the exact review")
	}
	seed := reviewRecord{Intent: intent, AttemptedAt: time.Now(), HeadSHA: "head", PublicReplyRoots: roots}
	if ok, err := store.BeginReview(ctx, "fixture", seed, 10); err != nil || !ok {
		t.Fatalf("journal write=%t %v", ok, err)
	}
	got, err := store.LoadReview(ctx, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	root := discussionComment{Path: "orders.go", Side: "RIGHT", OriginalLine: 2, OriginalCommitSHA: "head", Body: "Ordinary defect"}
	if !got.allowsSourceReply(root) {
		t.Fatal("lost permission after journal reload")
	}
	for _, change := range []func(*discussionComment){
		func(c *discussionComment) { c.Body = "Edited" },
		func(c *discussionComment) { c.OriginalCommitSHA = "other" },
		func(c *discussionComment) { c.OriginalLine = 3 },
		func(c *discussionComment) { c.Path = "other.go" },
	} {
		updated := root
		change(&updated)
		if got.allowsSourceReply(updated) {
			t.Fatal("changed root authorized disclosure")
		}
	}
	request.Comments[0].AllowSourceReply = true
	request.Comments[1].Line = request.Comments[0].Line
	ambiguous := reviewRecord{HeadSHA: "head", PublicReplyRoots: publicReplyRoots(request)}
	if ambiguous.allowsSourceReply(root) {
		t.Fatal("a public neighbor at the same original anchor authorized a private thread")
	}
	if err := client.HDel(ctx, store.reviewKey("fixture"), "public_reply_roots").Err(); err != nil {
		t.Fatal(err)
	}
	legacy, err := store.LoadReview(ctx, "fixture")
	if err != nil || legacy.allowsSourceReply(root) {
		t.Fatalf("legacy policy=%v err=%v", legacy, err)
	}
}

func TestCanonicalThreadReadsOriginalDisclosurePolicy(t *testing.T) {
	f := newCommentFixture(t)
	ctx := t.Context()
	line := 2
	f.root.Side, f.root.OriginalCommitID, f.root.OriginalLine = "RIGHT", f.head, &line
	key := strings.Repeat("d", 32)
	request := createReviewRequest{HeadSHA: f.head, Comments: []reviewComment{{Path: f.root.Path, Line: line, Body: f.root.Body, AllowSourceReply: true}}}
	intent := reviewIntent(f.p, request)
	seed := reviewRecord{PosterID: "github-pr-review-agent", Intent: intent, AttemptedAt: time.Now(), HeadSHA: f.head, PublicReplyRoots: publicReplyRoots(request)}
	if ok, err := f.store.BeginReview(ctx, key, seed, 100); err != nil || !ok {
		t.Fatalf("journal write=%t %v", ok, err)
	}
	f.review.Body = reviewMarker(key, intent)
	if err := f.store.CompleteReview(ctx, key, f.review); err != nil {
		t.Fatal(err)
	}
	req := commentContextRequest{ProfileID: f.p.ID, PRNumber: 1, CommentID: f.source.ID, PosterID: seed.PosterID, Kind: "review_comment"}
	original, err := f.tool.commentContext(ctx, req)
	if err != nil || !original.Eligible || !original.AllowSourceReply {
		t.Fatalf("ordinary root missing policy: %+v %v", original, err)
	}
	f.root.Body = "Updated after publication"
	edited, err := f.tool.commentContext(ctx, req)
	if err != nil || !edited.Eligible || edited.AllowSourceReply || original.Fingerprint == edited.Fingerprint {
		t.Fatalf("edited root retained source permission: %+v %v", edited, err)
	}
}

type unavailableReviewLookup struct{ reviewJournal }

func (unavailableReviewLookup) LoadReview(context.Context, string) (*reviewRecord, error) {
	return nil, errors.New("unavailable")
}

func TestReviewLookupFailureKeepsOriginalIntent(t *testing.T) {
	f := newCommentFixture(t)
	f.tool.reviews = unavailableReviewLookup{f.store}
	req := createReviewRequest{ProfileID: f.p.ID, ProfileVersion: f.p.Version, PRNumber: 1, HeadSHA: f.head, Event: "COMMENT", Body: "Review", ReviewKey: "retained"}
	_, err := f.tool.createPullRequestReview(t.Context(), req)
	if readProblemCode(err) != "REVIEW_JOURNAL_UNAVAILABLE" || !strings.Contains(err.Error(), "same review_key") || strings.Contains(err.Error(), "no review was posted") || f.posts != 0 {
		t.Fatalf("misleading recovery for unavailable journal: %v", err)
	}
	for _, failure := range []*operationError{reviewUnconfirmed(), reviewUnverifiable()} {
		if strings.Contains(failure.Error(), "new review_key") {
			t.Fatalf("ambiguous write suggested a new key: %v", failure)
		}
	}
}
