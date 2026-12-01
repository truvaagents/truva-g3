package main

import "encoding/json"

type ReviewPRInput struct {
	Owner       string `json:"owner"`
	Repo        string `json:"repo"`
	PullNumber  int    `json:"pull_number"`
	ProfileID   string `json:"profile_id,omitempty"`
	HeadSHA     string `json:"head_sha,omitempty"`
	PostReview  bool   `json:"post_review"`
	ReviewDepth string `json:"review_depth,omitempty"`
	ReviewFocus string `json:"review_focus,omitempty"`
	RequestKey  string `json:"request_key,omitempty"`
}

type ReviewFinding struct {
	EvidenceStatus   string        `json:"evidence_status,omitempty"`
	Origin           string        `json:"origin,omitempty"`
	BaseEvidence     string        `json:"base_evidence,omitempty"`
	Sensitive        bool          `json:"sensitive,omitempty"`
	EvidenceLineHash string        `json:"evidence_line_sha256,omitempty"`
	Severity         string        `json:"severity"`
	Path             string        `json:"path"`
	Line             int           `json:"line"`
	Side             string        `json:"side"`
	Claim            string        `json:"claim"`
	Evidence         string        `json:"evidence"`
	Suggestion       string        `json:"suggestion"`
	Confidence       float64       `json:"confidence"`
	Inline           bool          `json:"inline"`
	RelatedAnchor    *ReviewAnchor `json:"related_anchor,omitempty"`
}

// ReviewAnchor identifies a related changed line without replacing the finding's location.
type ReviewAnchor struct {
	Path      string `json:"path"`
	Line      int    `json:"line"`
	Side      string `json:"side"`
	Evidence  string `json:"evidence"`
	Rationale string `json:"rationale,omitempty"`
}

// FindingRejection identifies one rejected candidate. Accepted findings retain their verification status.
type FindingRejection struct {
	Path   string `json:"path"`
	Line   int    `json:"line,omitempty"`
	Side   string `json:"side,omitempty"`
	Reason string `json:"reason"`
}

type SkippedFile struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// ReviewTaskResult describes review coverage and GitHub publication. The
// enclosing task tracks execution. A completed task can have Status "partial"
// and PostStatus "skipped". A PostStatus of "unknown" calls for publication
// reconciliation.
type ReviewTaskResult struct {
	SecurityReviewID           string             `json:"security_review_id,omitempty"`
	OrchestrationIDs           []string           `json:"orchestration_ids,omitempty"`
	ModelCalls                 int                `json:"model_calls,omitempty"`
	Status                     string             `json:"status"`
	Owner                      string             `json:"owner"`
	Repo                       string             `json:"repo"`
	PullNumber                 int                `json:"pull_number"`
	HeadSHA                    string             `json:"head_sha"`
	Decision                   string             `json:"decision"`
	Summary                    string             `json:"summary"`
	SummaryStatus              string             `json:"summary_status,omitempty"`
	SummaryError               string             `json:"summary_error,omitempty"`
	PostStatus                 string             `json:"post_status"`
	PostError                  string             `json:"post_error,omitempty"`
	Findings                   []ReviewFinding    `json:"findings"`
	PreviouslyReportedFindings int                `json:"previously_reported_findings,omitempty"`
	RejectedFindings           []FindingRejection `json:"rejected_findings,omitempty"`
	SkippedFiles               []SkippedFile      `json:"skipped_files,omitempty"`
	GitHubReviewURL            string             `json:"github_review_url,omitempty"`
	ReviewID                   int64              `json:"review_id,omitempty"`
	// Payload is rendered once, retained before sending, and reused unchanged on publish/reconcile.
	Payload           CreatePRReviewRequest `json:"publication_payload"`
	DependencyReports []DependencyReport    `json:"dependency_reports,omitempty"`
}

type RepositoryProfile struct {
	RepositoryID  int64  `json:"repository_id"`
	ID            string `json:"profile_id"`
	Version       string `json:"profile_version"`
	Repository    string `json:"repository"`
	ReviewEnabled bool   `json:"pr_review_enabled"`
}

type PRBundleManifest struct {
	InventoryIncomplete bool
	ObservedSources     []observedSource
	Profile             RepositoryProfile
	Owner               string
	Repo                string
	PullNumber          int
	BaseSHA             string
	HeadSHA             string
	MergeBaseSHA        string
	Title               string
	Body                string
	State               string
	ChangedFiles        []ChangedFileEntry
	Comments            []ExistingComment
	DirectHeadParent    string
	ContextFiles        []ChangedFileEntry
	Gaps                []SkippedFile
}

type ChangedFileEntry struct {
	Path          string  `json:"path"`
	PreviousPath  string  `json:"previous_path"`
	Status        string  `json:"status"`
	Additions     int     `json:"additions"`
	Deletions     int     `json:"deletions"`
	Patch         *string `json:"patch"`
	PatchComplete bool    `json:"patch_complete"`
	BlobSHA       string  `json:"blob_sha"`
	IsGenerated   bool
	IsLockfile    bool
	RiskHints     []string
	Source        string
	Before        string
	SourceRead    bool
	BeforeRead    bool
}

type ExistingComment struct {
	Path            string `json:"path"`
	Line            int    `json:"line"`
	Body            string `json:"body"`
	ID              int64  `json:"id"`
	ReviewID        int64  `json:"review_id"`
	OriginalLine    int    `json:"original_line"`
	OriginalCommit  string `json:"original_commit_sha"`
	Commit          string `json:"commit_sha"`
	Side            string `json:"side"`
	ConfirmedPoster string `json:"confirmed_poster"`
}

type ReviewShard struct {
	Description   string
	Files         []ChangedFileEntry
	TokenEstimate int
	Context       string
	StartLine     int
	EndLine       int
}

type DependencyReport struct {
	Path        string             `json:"path"`
	Head        json.RawMessage    `json:"head,omitempty"`
	Base        json.RawMessage    `json:"merge_base,omitempty"`
	Limitations []string           `json:"limitations,omitempty"`
	HeadScope   string             `json:"head_scope,omitempty"`
	BaseScope   string             `json:"base_scope,omitempty"`
	Changes     []DependencyChange `json:"changes,omitempty"`
	Counts      map[string]int     `json:"counts,omitempty"`
}
