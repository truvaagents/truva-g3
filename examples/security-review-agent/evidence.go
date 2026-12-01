package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

const repositoryTool = "github-repository-tool"

// This is a dispatch policy for registry entries. The tool owns the capabilities.
var repositoryReads = map[string]bool{
	"read_repository_file": true, "read_repository_file_range": true,
	"search_repository_text": true, "find_repository_files": true, "list_repository_files": true,
}

type readDiscovery struct {
	core.Discovery
	namespace string
}

func inReadNamespace(service *core.ServiceInfo, namespace string) bool {
	registered, _ := service.Metadata["namespace"].(string)
	return registered == namespace
}

func (d readDiscovery) filter(services []*core.ServiceInfo, err error) ([]*core.ServiceInfo, error) {
	var out []*core.ServiceInfo
	for _, service := range services {
		if service == nil || (service.Name != repositoryTool && service.Name != advisoryTool) || !inReadNamespace(service, d.namespace) {
			continue
		}
		copy := *service
		copy.Capabilities = nil
		for _, cap := range service.Capabilities {
			if !cap.Internal && ((service.Name == repositoryTool && repositoryReads[cap.Name]) || (service.Name == advisoryTool && cap.Name == manifestCheck)) {
				copy.Capabilities = append(copy.Capabilities, cap)
			}
		}
		if len(copy.Capabilities) > 0 {
			out = append(out, &copy)
		}
	}
	return out, err
}

func (d readDiscovery) Discover(ctx context.Context, filter core.DiscoveryFilter) ([]*core.ServiceInfo, error) {
	return d.filter(d.Discovery.Discover(ctx, filter))
}

func (d readDiscovery) FindService(ctx context.Context, name string) ([]*core.ServiceInfo, error) {
	return d.filter(d.Discovery.FindService(ctx, name))
}

func (d readDiscovery) FindByCapability(ctx context.Context, capability string) ([]*core.ServiceInfo, error) {
	return d.filter(d.Discovery.FindByCapability(ctx, capability))
}

// The executor enriches discovery entries from the provider's full HTTP catalog.
// Build the model's catalog from the provider's admitted registration schemas.
// This keeps newly advertised operations out of every phase by default.
type reviewCapabilityCatalog struct {
	discovery readDiscovery
	excluded  []string
}

func (c reviewCapabilityCatalog) GetCapabilities(ctx context.Context, _ string, _ map[string]any) (*orchestration.CapabilityResult, error) {
	names := []string{repositoryTool}
	pass, _ := ctx.Value(repositoryPassKey{}).(*repositoryPass)
	if pass != nil && pass.scan.Scope != "source" {
		names = append(names, advisoryTool)
	}
	result := &orchestration.CapabilityResult{}
	run, _ := ctx.Value(reviewContextKey{}).(*sourceReview)
	for _, name := range names {
		services, err := c.discovery.FindService(ctx, name)
		if err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		var capabilities []core.Capability
		for _, service := range services {
			for _, cap := range service.Capabilities {
				if seen[cap.Name] || slices.ContainsFunc(c.excluded, func(n string) bool { return strings.EqualFold(n, cap.Name) }) {
					continue
				}
				if pass == nil && run != nil && run.input.repositoryBatch != nil && cap.Name == repositoryInventory {
					continue
				}
				seen[cap.Name] = true
				capabilities = append(capabilities, cap)
			}
		}
		if len(capabilities) > 0 {
			raw, err := json.Marshal(capabilities)
			if err != nil {
				return nil, err
			}
			result.AgentNames = append(result.AgentNames, name)
			result.FormattedInfo += "Agent: " + name + "\nAvailable capabilities: " + string(raw) + "\n"
		}
	}
	return result, nil
}

type reviewContextKey struct{}
type sourceReview struct {
	input        reviewRequest
	capabilities map[string]string
}
type reviewScope struct{}

func (reviewScope) Name() string                 { return "pinned-security-review" }
func (reviewScope) RequireAfterPlanningSuccess() {}

func (reviewScope) AfterPlanning(ctx context.Context, _ *core.PipelineContext, value any) (any, error) {
	if pass, _ := ctx.Value(repositoryPassKey{}).(*repositoryPass); pass != nil {
		return pass.validatePlan(value)
	}
	plan, ok := value.(*orchestration.RoutingPlan)
	run, _ := ctx.Value(reviewContextKey{}).(*sourceReview)
	if !ok || run == nil {
		return nil, errors.New("missing security review plan")
	}
	for _, step := range plan.Steps {
		capability, _ := step.Metadata["capability"].(string)
		if step.AgentName != repositoryTool || !repositoryReads[capability] {
			return nil, errors.New("security review may only dispatch repository reads")
		}
		if run.input.repositoryBatch != nil && capability == repositoryInventory {
			return nil, errors.New("repository inventory is already pinned for this review")
		}
		run.capabilities[step.StepID] = capability
	}
	return plan, nil
}

func (reviewScope) ProcessInput(ctx context.Context, params map[string]any, step orchestration.ResultProcessorContext) (map[string]any, error) {
	if pass, _ := ctx.Value(repositoryPassKey{}).(*repositoryPass); pass != nil {
		return pass.prepareInput(params, step)
	}
	run, _ := ctx.Value(reviewContextKey{}).(*sourceReview)
	if run == nil || step.AgentName != repositoryTool || !repositoryReads[run.capabilities[step.StepID]] {
		return nil, errors.New("repository read is outside security review scope")
	}
	revision, _ := params["source_commit_sha"].(string)
	if _, wrapped := params["data"]; wrapped || params["profile_id"] != run.input.ProfileID ||
		!run.input.admitsRevision(revision) {
		return nil, errors.New("repository read requires an admitted profile and pinned revision")
	}
	params = maps.Clone(params)
	filePath, _ := params["path"].(string)
	if blob, ok := run.input.repositoryBatch[filePath]; ok &&
		(run.capabilities[step.StepID] == "read_repository_file" || run.capabilities[step.StepID] == "read_repository_file_range") {
		params["expected_blob_sha"] = blob
	}
	switch run.capabilities[step.StepID] {
	case "read_repository_file":
		params["max_bytes"] = maxSourceBytes
	case "read_repository_file_range":
		params["max_lines"] = boundedPositive(params["max_lines"], 120)
	case "search_repository_text":
		params["max_results"] = boundedPositive(params["max_results"], 30)
	default:
		params["page_size"] = boundedPositive(params["page_size"], 50)
	}
	return params, nil
}

func boundedPositive(value any, ceiling int) int {
	raw, err := json.Marshal(value)
	var n int
	if err == nil && json.Unmarshal(raw, &n) == nil && n > 0 {
		return min(n, ceiling)
	}
	return ceiling
}

type finding struct {
	SecuritySeverity  string  `json:"security_severity,omitempty"`
	SeverityRationale string  `json:"severity_rationale,omitempty"`
	OriginRequestID   string  `json:"origin_request_id,omitempty"`
	Sensitive         bool    `json:"sensitive,omitempty"`
	EvidenceLineHash  string  `json:"evidence_line_sha256,omitempty"`
	Severity          string  `json:"severity"`
	Path              string  `json:"path"`
	Line              int     `json:"line"`
	Side              string  `json:"side,omitempty"`
	Claim             string  `json:"claim"`
	Evidence          string  `json:"evidence"`
	Suggestion        string  `json:"suggestion"`
	Confidence        float64 `json:"confidence"`
}

type gap struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type reviewResult struct {
	TargetFileComplete *bool     `json:"target_file_complete,omitempty"`
	Repository         string    `json:"repository,omitempty"`
	Branch             string    `json:"branch,omitempty"`
	Path               string    `json:"path,omitempty"`
	SourceCommitSHA    string    `json:"source_commit_sha,omitempty"`
	RequestID          string    `json:"request_id"`
	HeadSHA            string    `json:"head_sha,omitempty"`
	MergeBaseSHA       string    `json:"merge_base_sha,omitempty"`
	Coverage           string    `json:"coverage"`
	Gaps               []gap     `json:"gaps"`
	Findings           []finding `json:"findings"`
	rateLimited        bool
	retryAfter         int
	recovery           *sourceRecovery
	questions          []reviewQuestion
	resolutions        []questionResolution
	evidence           []sourceEvidence
}

func (r reviewRequest) admitsRevision(revision string) bool {
	return revision != "" && (revision == r.HeadSHA || revision == r.MergeBaseSHA)
}

type window struct {
	BlobSHA        string `json:"blob_sha"`
	ProfileID      string `json:"profile_id"`
	ProfileVersion string `json:"profile_version"`
	Repository     string `json:"repository"`
	RepositoryID   int64  `json:"repository_id"`
	Revision       string `json:"source_commit_sha"`
	Path           string `json:"path"`
	Start          int    `json:"start_line"`
	End            int    `json:"end_line"`
	Total          int    `json:"total_lines"`
	Size           int    `json:"size_bytes"`
	Text           string `json:"content_text"`
}

func sourceWindow(input reviewRequest, step orchestration.StepResult) (window, error) {
	var w window
	data, err := orchestration.SuccessfulToolData(step)
	if err != nil {
		return w, err
	}
	// Missing fields must not masquerade as a successful read of an empty file.
	required := struct {
		Content *string `json:"content_text"`
		Size    *int    `json:"size_bytes"`
		Total   *int    `json:"total_lines"`
		End     *int    `json:"end_line"`
	}{}
	if err := json.Unmarshal(data, &required); err != nil || required.Content == nil ||
		(step.Capability == "read_repository_file" && required.Size == nil) ||
		(step.Capability == "read_repository_file_range" && (required.Total == nil || required.End == nil)) {
		return w, errors.New("repository source receipt is incomplete")
	}
	if json.Unmarshal(data, &w) != nil || w.ProfileID != input.ProfileID || w.ProfileVersion != input.ProfileVersion ||
		!strings.EqualFold(w.Repository, input.Owner+"/"+input.Repo) ||
		(input.repositoryID != 0 && w.RepositoryID != input.repositoryID) ||
		!input.admitsRevision(w.Revision) ||
		w.Revision != step.Parameters["source_commit_sha"] || w.Path != step.Parameters["path"] ||
		!validPath(w.Path) || len(w.Text) > maxSourceBytes {
		return w, errors.New("repository source receipt differs from its admitted read")
	}
	if blob, ok := input.repositoryBatch[w.Path]; ok && w.BlobSHA != blob {
		return w, errors.New("repository source receipt differs from the admitted inventory")
	}
	if input.repositoryInventory != nil && input.repositoryInventory[w.Path] != w.BlobSHA {
		return w, errors.New("supporting source receipt differs from the pinned inventory")
	}
	lineCount := len(strings.Split(strings.TrimSuffix(w.Text, "\n"), "\n"))
	if w.Text == "" {
		lineCount = 0
	}
	if step.Capability == "read_repository_file" {
		if w.Size != len(w.Text) {
			return w, errors.New("repository source size does not match")
		}
		w.Start, w.End, w.Total = 1, lineCount, lineCount
	} else {
		start := 1
		if raw, present := step.Parameters["start_line"]; present {
			start = boundedPositive(raw, 1<<30)
		}
		if start < 1 || w.Start != start || w.End != w.Start+lineCount-1 || w.Total < w.End {
			return w, errors.New("repository source line range does not match")
		}
	}
	return w, nil
}

// Every receipt has already been bound to the same repository and profile.
func coversFile(windows []window, path, revision string) bool {
	var reads []window
	for _, w := range windows {
		if w.Path == path && w.Revision == revision {
			reads = append(reads, w)
		}
	}
	if len(reads) == 0 {
		return false
	}
	slices.SortFunc(reads, func(a, b window) int { return cmp.Compare(a.Start, b.Start) })
	total, through := reads[0].Total, 0
	var blob string
	for _, w := range reads {
		if w.BlobSHA != "" {
			if blob != "" && blob != w.BlobSHA {
				return false
			}
			blob = w.BlobSHA
		}
		if w.Total != total || w.Start > through+1 {
			return false
		}
		through = max(through, w.End)
	}
	return through == total
}

// Scope notes describe every static PR review. Only a concrete unresolved
// question or a missing repository receipt makes source coverage partial.
func assessmentGaps(files []changedFile, limitations []json.RawMessage, includeQuestion bool) ([]gap, error) {
	var gaps []gap
	for _, raw := range limitations {
		if len(raw) > 0 && raw[0] == '"' {
			// Older published skills returned unclassified strings. Preserve their
			// conservative outcome without copying model text into a public review.
			gaps = append(gaps, gap{"(investigation)", "the security investigation reported incomplete evidence"})
			continue
		}
		var item struct {
			Kind     string `json:"kind"`
			Path     string `json:"path"`
			Question string `json:"question"`
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&item); err != nil {
			return nil, errors.New("invalid assessment limitation")
		}
		switch item.Kind {
		case "static_review", "pr_scope":
			if item.Path != "" || item.Question != "" {
				return nil, errors.New("scope note contains an unresolved question or path")
			}
		case "missing_evidence":
			if strings.TrimSpace(item.Question) == "" || item.Path == "" || !slices.ContainsFunc(files, func(f changedFile) bool {
				return item.Path == f.Path || item.Path == f.PreviousPath
			}) {
				return nil, errors.New("missing evidence requires an affected changed file and question")
			}
			reason := "source evidence was insufficient to resolve a security question"
			if question := strings.Join(strings.Fields(item.Question), " "); includeQuestion && len(question) <= 1500 && !privateFinding(question, "", "") {
				reason = publicationText(question)
			}
			gaps = append(gaps, gap{item.Path, reason})
		default:
			return nil, errors.New("unknown assessment limitation")
		}
	}
	return gaps, nil
}

func verifyAssessment(input reviewRequest, id, modelOutput string, execution *orchestration.ExecutionResult) (reviewResult, error) {
	result := reviewResult{RequestID: id, HeadSHA: input.HeadSHA, MergeBaseSHA: input.MergeBaseSHA, Coverage: "complete", Findings: []finding{}, Gaps: []gap{}}
	var output struct {
		Findings    []finding            `json:"findings"`
		Limitations []json.RawMessage    `json:"limitations"`
		Resolved    []questionResolution `json:"resolved_questions"`
	}
	if err := json.Unmarshal([]byte(modelOutput), &output); err != nil ||
		output.Findings == nil || output.Limitations == nil || len(output.Findings) > 100 {
		return result, errors.New("invalid security review assessment")
	}
	files := input.ChangedFiles
	if input.file != nil {
		result.Repository, result.Branch, result.Path = input.Owner+"/"+input.Repo, input.file.Branch, input.file.Path
		result.SourceCommitSHA, result.HeadSHA = input.HeadSHA, ""
		files = []changedFile{{Path: input.file.Path}}
	}
	var modelGaps []gap
	if input.repositoryInventory != nil {
		result.questions, modelGaps = repositoryQuestions(input, output.Limitations)
	} else if input.PullNumber == 0 || input.file != nil {
		var err error
		modelGaps, err = assessmentGaps(files, output.Limitations, input.file != nil)
		if err != nil {
			if input.repositoryBatch == nil {
				return result, err
			}
			modelGaps = repositoryAssessmentGaps(files, output.Limitations)
		}
	}
	result.Gaps = append(result.Gaps, modelGaps...)
	var windows []window
	var blockedPaths []string
	navigation := make(navigationHistory)
	hadAccountedFailure, hadOtherFailure := false, false
	if input.InventoryIncomplete {
		result.Gaps = append(result.Gaps, gap{"(inventory)", "changed-file inventory was incomplete"})
	}
	for _, step := range execution.Steps {
		if step.AgentName != repositoryTool || !repositoryReads[step.Capability] {
			hadOtherFailure = hadOtherFailure || !step.Success || step.Skipped
			continue
		}
		isRead := step.Capability == "read_repository_file" || step.Capability == "read_repository_file_range"
		if !step.Success || step.Skipped {
			// The scope guard already checked this path against the pinned inventory.
			// Its refusal is visible in the execution, but adds no missing source.
			path, excluded := input.excludedReads[step.StepID]
			if excluded && isRead && !step.Skipped && step.DispatchCount == 0 && len(step.Dispatches) == 0 &&
				step.Parameters["path"] == path && step.Parameters["source_commit_sha"] == input.HeadSHA &&
				step.Parameters["profile_id"] == input.ProfileID {
				hadAccountedFailure = true
				continue
			}
			if input.repositoryBatch != nil {
				raw := step.Response
				if n := len(step.Dispatches); n > 0 {
					raw = step.Dispatches[n-1].Response
				}
				var envelope struct{ Error *core.ToolError }
				_ = json.Unmarshal([]byte(raw), &envelope)
				if envelope.Error == nil && len(step.ToolError) > 0 {
					_ = json.Unmarshal(step.ToolError, &envelope.Error)
				}
				if envelope.Error != nil && step.Capability == "read_repository_file_range" {
					file, _ := step.Parameters["path"].(string)
					if _, ok := input.repositoryBatch[file]; ok && step.Parameters["source_commit_sha"] == input.HeadSHA {
						switch envelope.Error.Code {
						case "UNSUPPORTED_TEXT", "UNSUPPORTED_GIT_MODE", "FILE_TOO_LARGE", "LINE_TOO_LARGE":
							blockedPaths = append(blockedPaths, file)
							result.Gaps = append(result.Gaps, gap{file, "The pinned file cannot be read within the repository tool's text or range limits."})
							continue
						}
					}
				}
				if envelope.Error != nil && envelope.Error.Code == "GITHUB_RATE_LIMITED" {
					result.rateLimited = true
					if seconds, err := strconv.ParseUint(envelope.Error.Details["retry_after"], 10, 31); err == nil {
						result.retryAfter = max(result.retryAfter, int(seconds))
					}
				}
			}
			if isRead {
				result.Gaps = append(result.Gaps, gap{readGapPath(step), "a source investigation step was unsuccessful"})
			} else if !navigation.expect(input, step) {
				result.Gaps = append(result.Gaps, gap{navigationGapPath, "A repository search or listing failed."})
			} else {
				hadAccountedFailure = true
			}
			continue
		}
		if !isRead {
			if err := navigation.record(input, step); err != nil && !navigation.expect(input, step) {
				result.Gaps = append(result.Gaps, gap{navigationGapPath, "A repository search or listing receipt failed verification."})
			}
			continue
		}
		observed, err := sourceWindow(input, step)
		if err != nil {
			result.Gaps = append(result.Gaps, gap{readGapPath(step), "a source read receipt failed verification"})
			continue
		}
		windows = append(windows, observed)
	}
	navigation.clearReadSkips(windows)
	if input.PullNumber > 0 && input.file == nil && input.repositoryInventory == nil {
		// Check each limitation independently. An out-of-scope question or
		// malformed note cannot invalidate independently verifiable findings.
		result.Gaps = append(result.Gaps, prAssessmentGaps(files, output.Limitations, navigation.excludedPaths())...)
	}
	if input.repositoryBatch != nil {
		result.recovery = checkpointSource(input, windows, navigation, blockedPaths...)
		result.evidence = evidenceReferences(windows, id)
		result.resolutions = verifiedResolutions(input, output.Resolved, windows)
	}
	if input.repositoryBatch == nil && !navigation.complete() {
		result.Gaps = append(result.Gaps, navigation.missingPaths()...)
		if navigation.hasUnreadPages() {
			result.Gaps = append(result.Gaps, gap{navigationGapPath, "Repository search or listing has unexamined results."})
		}
	}
	if forced, _ := execution.Metadata[orchestration.MetadataKeyForcedTerminal].(bool); forced {
		result.Gaps = append(result.Gaps, gap{"(investigation)", "the security investigation reached its execution limit"})
	}
	if !execution.Success && len(result.Gaps) == 0 && (!hadAccountedFailure || hadOtherFailure) {
		result.Gaps = append(result.Gaps, gap{"(investigation)", "the managed security execution was incomplete"})
	}
	if input.file != nil {
		complete := coversFile(windows, input.file.Path, input.HeadSHA)
		result.TargetFileComplete = &complete
		if !complete {
			result.Gaps = append(result.Gaps, gap{input.file.Path, "incomplete source coverage at " + input.HeadSHA})
		}
	}
	for _, file := range input.ChangedFiles {
		before := file.Path
		if file.PreviousPath != "" {
			before = file.PreviousPath
		}
		for _, required := range []struct{ path, rev, absentStatus string }{
			{file.Path, input.HeadSHA, "removed"}, {before, input.MergeBaseSHA, "added"},
		} {
			if file.Status == required.absentStatus {
				continue
			}
			if input.repositoryBatch == nil && !coversFile(windows, required.path, required.rev) {
				result.Gaps = append(result.Gaps, gap{required.path, "incomplete source coverage at " + required.rev})
			}
		}
	}
	for _, f := range output.Findings {
		verified, ok := verifiedFinding(input, windows, f)
		if !ok {
			location := "(investigation)"
			if validPath(f.Path) {
				location = f.Path
			}
			result.Gaps = append(result.Gaps, gap{location, "a finding lacked verified evidence at its claimed revision and line"})
			continue
		}
		result.Findings = append(result.Findings, verified)
	}
	if len(result.Gaps) != 0 || result.recovery != nil {
		result.Coverage = "partial"
	}
	return result, nil
}

func readGapPath(step orchestration.StepResult) string {
	file, _ := step.Parameters["path"].(string)
	if !validPath(file) || publicationText(file) != file {
		return "(investigation)"
	}
	return file
}

// The model may attach extra prose to a static scope note. Keep that prose out
// of the report and verify each remaining limitation independently.
func repositoryAssessmentGaps(files []changedFile, limitations []json.RawMessage) []gap {
	var gaps []gap
	for _, raw := range limitations {
		var scope struct {
			Kind     string `json:"kind"`
			Path     string `json:"path"`
			Question string `json:"question"`
		}
		if json.Unmarshal(raw, &scope) == nil && scope.Kind == "static_review" && scope.Path == "" && scope.Question == "" {
			continue
		}
		valid, err := assessmentGaps(files, []json.RawMessage{raw}, false)
		if err != nil {
			gaps = append(gaps, gap{"(investigation)", "a reported limitation could not be attributed to the current review group"})
			continue
		}
		gaps = append(gaps, valid...)
	}
	return gaps
}

func prAssessmentGaps(files []changedFile, limitations []json.RawMessage, exclusions map[string]bool) []gap {
	var relevant []json.RawMessage
	for _, raw := range limitations {
		var item struct {
			Kind, Path string
		}
		if json.Unmarshal(raw, &item) == nil && item.Kind == "missing_evidence" && exclusions[item.Path] {
			continue
		}
		relevant = append(relevant, raw)
	}
	return repositoryAssessmentGaps(files, relevant)
}

func verifiedFinding(input reviewRequest, windows []window, f finding) (finding, bool) {
	if input.repositoryBatch != nil {
		if _, ok := input.repositoryBatch[f.Path]; !ok || (f.Side != "" && f.Side != "RIGHT") {
			return finding{}, false
		}
		f.Side = "RIGHT"
	}
	if input.file != nil {
		if f.Path != input.file.Path || (f.Side != "" && f.Side != "RIGHT") {
			return finding{}, false
		}
		f.Side = "RIGHT"
	}
	rev := input.HeadSHA
	switch f.Side {
	case "LEFT":
		rev = input.MergeBaseSHA
	case "RIGHT":
	default:
		return finding{}, false
	}
	if f.Severity != "blocking" && f.Severity != "warning" && f.Severity != "info" {
		return finding{}, false
	}
	// Legacy findings may omit security_severity, but every returned prose field
	// still needs the same size and publication checks.
	if len(f.SeverityRationale) > 1000 {
		return finding{}, false
	}
	f.SeverityRationale = publicationText(f.SeverityRationale)
	if f.SecuritySeverity != "" {
		if !slices.Contains([]string{"critical", "high", "medium", "low", "informational"}, f.SecuritySeverity) || strings.TrimSpace(f.SeverityRationale) == "" {
			return finding{}, false
		}
	}
	if publicationText(f.Path) != f.Path || !validPath(f.Path) || f.Line < 1 || math.IsNaN(f.Confidence) || f.Confidence < 0 || f.Confidence > 1 {
		return finding{}, false
	}
	for _, field := range []string{f.Claim, f.Evidence, f.Suggestion} {
		if strings.TrimSpace(field) == "" || len(field) > 1500 {
			return finding{}, false
		}
	}
	line, verified := quotedFindingLine(windows, f, rev)
	if !verified && input.repositoryBatch != nil {
		// The repository report has no diff anchor. Resolve a model's line
		// numbering error only when the verified file identifies one exact line.
		if location, ok := uniqueQuotedLine(windows, f, rev); ok {
			f.Line = location
			line, verified = quotedFindingLine(windows, f, rev)
		}
	}
	if !verified {
		return finding{}, false
	}
	f.OriginRequestID = "" // Only the managed execution may supply attribution.
	f.EvidenceLineHash = ""
	if emptyPasswordAssignment.MatchString(line) && publicationText(line) == line {
		f.Sensitive = false
		f.Claim = "The password setting at this location is empty."
		f.Suggestion = "Check which deployments use this setting and require a nonempty password wherever authentication is expected."
		f.Evidence = strings.TrimSpace(line)
	} else if f.Sensitive || privateFinding(f.Claim, f.Evidence, f.Suggestion) || publicationText(line) != line {
		f.Sensitive = true
		f.EvidenceLineHash = sourceLineDigest(line)
		f.Claim, f.Evidence, f.Suggestion = privateClaim, "", privateFix
		// A sensitive explanation may repeat a credential whose spelling is
		// not recognized by the literal redactor. Keep the source private.
		f.SeverityRationale = "Potential credential exposure; impact depends on the credential's privileges and validity. Inspect the cited source privately."
	}
	if input.file != nil {
		f.Side, f.EvidenceLineHash = "", ""
	}
	return f, true
}

func quotedFindingLine(windows []window, f finding, rev string) (string, bool) {
	for _, w := range windows {
		if w.Path != f.Path || w.Revision != rev || f.Line < w.Start || f.Line > w.End {
			continue
		}
		lines := strings.Split(w.Text, "\n")
		// A quote can span lines, but its first line must match the claimed location.
		offset := f.Line - w.Start
		if quoteStartsOnLine(lines, offset, f.Evidence) {
			return lines[offset], true
		}
	}
	return "", false
}

func uniqueQuotedLine(windows []window, f finding, rev string) (int, bool) {
	quote := strings.TrimSpace(f.Evidence)
	if strings.ContainsAny(quote, "\r\n") || !coversFile(windows, f.Path, rev) {
		return 0, false
	}
	matched := 0
	for _, w := range windows {
		if w.Path != f.Path || w.Revision != rev {
			continue
		}
		for offset, line := range strings.Split(w.Text, "\n") {
			location := w.Start + offset
			if location > w.End {
				break
			}
			if strings.TrimSpace(line) != quote {
				continue
			}
			if matched != 0 && matched != location {
				return 0, false
			}
			matched = location
		}
	}
	return matched, matched != 0
}
