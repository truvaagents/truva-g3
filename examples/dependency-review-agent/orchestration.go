package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
)

type passKey struct{}
type verifiedManifest struct{ text, blob, digest string }
type dependencyPass struct {
	mu               sync.Mutex
	scan             *repositoryScan
	save             func() error
	before           string
	capabilities     map[string]string
	reads            map[string]verifiedManifest
	checking         map[string]bool
	predecessors     map[string][]string
	readSteps        map[string]string
	readReservations map[string]bool
	refusedReads     map[string]string // Step ID to pinned revision/path rejected before dispatch.
	excludedFailures map[string]bool   // Confirmed refusals and skips caused solely by them.
	pages            int
	err              error
	finalized        bool
	snapshot         []byte
	snapshotSteps    map[string]bool
	snapshotStep     string
	projected        bool
	deferred         bool
}

func newDependencyPass(scan *repositoryScan, save func() error) *dependencyPass {
	return &dependencyPass{scan: scan, save: save, before: scan.progress(), refusedReads: map[string]string{}, excludedFailures: map[string]bool{}, capabilities: map[string]string{}, reads: map[string]verifiedManifest{}, checking: map[string]bool{}, predecessors: map[string][]string{}, readSteps: map[string]string{}, readReservations: map[string]bool{}}
}
func (p *dependencyPass) planningContext() []byte {
	const previewLimit = 120
	revisions := []map[string]any{}
	for _, r := range p.scan.Revisions {
		pending := []scanFile{}
		for _, f := range r.Files {
			if f.Disposition == "pending" && len(pending) < previewLimit {
				pending = append(pending, f)
			}
		}
		revisions = append(revisions, map[string]any{"source_commit_sha": r.SHA, "inventory_complete": r.Done, "cursor": r.Cursor, "pending_manifests": pending})
	}
	input := map[string]any{
		"repository": p.scan.Profile.Repository, "profile_id": p.scan.Profile.ID,
		"revisions": revisions, "target_path": p.scan.Path,
		"max_inventory_pages": p.scan.Limits.effective().Pages, "max_manifests": p.scan.Limits.effective().Manifests,
		"deferred": p.deferred, "retry_at": p.scan.RetryAt, "previous_manifests": len(p.scan.Manifests),
	}
	if scope := p.scan.PRScope; scope != nil {
		paths := slices.Sorted(maps.Keys(scope.Paths))
		dirs := slices.Sorted(maps.Keys(scope.Companions))
		companions := make(map[string][]string, min(len(dirs), previewLimit))
		for _, dir := range dirs[:min(len(dirs), previewLimit)] {
			formats := slices.Clone(scope.Companions[dir])
			slices.Sort(formats)
			companions[dir] = slices.Compact(formats)
		}
		input["pr_artifact_scope"] = map[string]any{
			"changed_paths": paths[:min(len(paths), previewLimit)], "companion_formats_by_directory": companions,
			"preview_truncated": len(paths) > previewLimit || len(dirs) > previewLimit,
		}
	}
	raw, _ := json.Marshal(input)
	return raw
}

func (p *dependencyPass) run(ctx context.Context, orch *orchestration.AIOrchestrator) error {
	raw := p.planningContext()
	ctx = context.WithValue(ctx, passKey{}, p)
	ctx = orchestration.WithStepCallback(ctx, func(_, _ int, plan orchestration.RoutingStep, result orchestration.StepResult) {
		p.recordStep(plan, result)
	})
	response, execution, err := orch.ProcessRequestWithExecution(ctx, "Review the remaining dependency evidence at the pinned revisions. Follow the bound skill and return the dependency assessment.", map[string]any{core.EnrichmentRAGContext: string(raw)})
	id, idErr := orchestration.ExecutionRequestID(response, execution)
	p.scan.RequestID = id
	if p.err != nil {
		return p.err
	}
	if err != nil {
		if p.finalized && ctx.Err() == nil {
			if !p.deferred {
				p.scan.SummaryError = "generation_failed"
			}
			return nil
		}
		return err
	}
	if idErr != nil {
		return idErr
	}
	if !p.finalized {
		return errors.New("dependency synthesis did not produce a verified report")
	}
	return nil
}

type reviewScope struct{}

func (reviewScope) Name() string                 { return "pinned-dependency-review" }
func (reviewScope) RequireAfterPlanningSuccess() {}
func (reviewScope) AfterPlanning(ctx context.Context, _ *core.PipelineContext, value any) (any, error) {
	p, _ := ctx.Value(passKey{}).(*dependencyPass)
	plan, ok := value.(*orchestration.RoutingPlan)
	if p == nil || !ok || plan == nil {
		return nil, errors.New("missing dependency review plan")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return nil, p.err
	}
	if p.deferred && len(plan.Steps) > 0 {
		return nil, errors.New("saved scan is blocked or cooling down; return its report without dispatch")
	}
	inventories := map[string]bool{}
	for _, s := range plan.Steps {
		cap, _ := s.Metadata["capability"].(string)
		allowedRead := s.AgentName == repositoryTool && repositoryReads[cap]
		allowedCheck := s.AgentName == advisoryTool && cap == manifestCheck
		if !allowedRead && !allowedCheck {
			return nil, errors.New("dependency review admits only pinned reads and advisory checks")
		}
		if cap == "find_repository_files" {
			params, _ := s.Metadata["parameters"].(map[string]any)
			sha, _ := params["source_commit_sha"].(string)
			if inventories[sha] {
				return nil, errors.New("fetch one inventory page per revision before planning its continuation")
			}
			inventories[sha] = true
		}
		delete(p.refusedReads, s.StepID)
		delete(p.excludedFailures, s.StepID)
		p.capabilities[s.StepID] = cap
		p.predecessors[s.StepID] = append(slices.Clone(s.DependsOn), s.ImplicitDeps...)
		if allowedCheck {
			// The executor interprets nested JSON text as structured data. Bind
			// the read by its digest; ProcessInput supplies the original bytes.
			params, _ := s.Metadata["parameters"].(map[string]any)
			for _, previous := range p.predecessors[s.StepID] {
				if params["manifest_text"] == "{{"+previous+".response.data.content_text}}" {
					params["manifest_text"] = "{{" + previous + ".response.data.content_sha256}}"
					break
				}
			}
		}
	}
	return plan, nil
}
func (p *dependencyPass) revision(sha string) *revisionScan {
	for i := range p.scan.Revisions {
		if p.scan.Revisions[i].SHA == sha {
			return &p.scan.Revisions[i]
		}
	}
	return nil
}
func (reviewScope) ProcessInput(ctx context.Context, params map[string]any, step orchestration.ResultProcessorContext) (map[string]any, error) {
	p, _ := ctx.Value(passKey{}).(*dependencyPass)
	if p == nil {
		return nil, errors.New("missing dependency scope")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return nil, p.err
	}
	if p.deferred {
		return nil, errors.New("scan is deferred")
	}
	out := maps.Clone(params)
	if _, wrapped := out["data"]; wrapped {
		return nil, errors.New("arguments must be unwrapped")
	}
	cap := p.capabilities[step.StepID]
	if step.AgentName == advisoryTool && cap == manifestCheck {
		file, _ := out["manifest_path"].(string)
		text, _ := out["manifest_text"].(string)
		key := ""
		for _, previous := range p.predecessors[step.StepID] {
			candidate := p.readSteps[previous]
			if _, candidatePath, ok := strings.Cut(candidate, "/"); ok && candidatePath == file {
				if key != "" && key != candidate {
					return nil, errors.New("advisory check depends on multiple revisions")
				}
				key = candidate
			}
		}
		if key == "" {
			for candidate, read := range p.reads {
				if _, candidatePath, ok := strings.Cut(candidate, "/"); ok && candidatePath == file && !p.checking[candidate] && read.text == text {
					if key != "" {
						return nil, errors.New("declare the manifest read as a dependency to distinguish equal revisions")
					}
					key = candidate
				}
			}
		}
		read, ok := p.reads[key]
		if !ok || (text != read.digest && text != read.text) || p.checking[key] || len(p.checking) >= p.scan.Limits.effective().Manifests {
			return nil, errors.New("check requires one unchecked verified manifest within this pass")
		}
		request := map[string]any{"manifest_path": file, "manifest_text": read.text, "resolve_maven": manifestType(file) == "pom.xml"}
		if p.scan.Limits.ManifestBytes > 0 {
			encoded, err := json.Marshal(request)
			if err != nil {
				return nil, err
			}
			const advisoryRequestEnvelopeBytes = 6 << 20 // Advisory tool default.
			if len(encoded)+16 > advisoryRequestEnvelopeBytes {
				sha, _, _ := strings.Cut(key, "/")
				if revision := p.revision(sha); revision != nil {
					for i := range revision.Files {
						if revision.Files[i].Path == file {
							revision.Files[i].Disposition = "partial"
							revision.Files[i].Reason = "Manifest exceeds the advisory request byte budget after JSON encoding."
						}
					}
				}
				return nil, errors.New("verified manifest exceeds advisory request envelope")
			}
		}
		p.checking[key] = true
		p.capabilities[step.StepID+"/manifest"] = key
		return request, nil
	}
	if step.AgentName != repositoryTool || !repositoryReads[cap] || out["profile_id"] != p.scan.Profile.ID {
		return nil, errors.New("read requires admitted repository profile")
	}
	sha, _ := out["source_commit_sha"].(string)
	revision := p.revision(sha)
	if revision == nil {
		return nil, errors.New("read requires an admitted immutable revision")
	}
	switch cap {
	case "find_repository_files":
		cursor, _ := out["cursor"].(string)
		prefix, _ := out["path_prefix"].(string)
		filter, _ := out["name_pattern"].(string)
		if revision.Done || cursor != revision.Cursor || (prefix != "" && prefix != ".") || filter != "" || p.pages >= p.scan.Limits.effective().Pages {
			return nil, errors.New("inventory selectors differ from remaining unfiltered inventory")
		}
		p.pages++
		delete(out, "page_size")
	case "read_repository_file":
		file, _ := out["path"].(string)
		index := slices.IndexFunc(revision.Files, func(f scanFile) bool { return f.Path == file })
		delete(p.refusedReads, step.StepID)
		if revision.Done && index >= 0 && revision.Files[index].Disposition == "outside_artifact_scope" && !p.scan.checksArtifact(file) {
			p.refusedReads[step.StepID] = receiptKey(sha, file)
		}
		if !revision.Done || index < 0 || revision.Files[index].Disposition != "pending" || !p.scan.checksArtifact(file) {
			return nil, errors.New("manifest is outside the pending pinned inventory")
		}
		key := receiptKey(sha, file)
		if !p.readReservations[key] && len(p.readReservations) >= p.scan.Limits.effective().Manifests {
			return nil, errors.New("manifest pass budget exhausted")
		}
		p.readReservations[key] = true
		out["expected_blob_sha"] = revision.Files[index].BlobSHA
		if limit := p.scan.Limits.ManifestBytes; limit > 0 {
			out["max_bytes"] = limit
		} else {
			delete(out, "max_bytes")
		}
	}
	return out, nil
}
func (p *dependencyPass) recordStep(plan orchestration.RoutingStep, result orchestration.StepResult) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return
	}
	result.Capability = p.capabilities[plan.StepID]
	p.err = p.acceptStep(plan.StepID, result)
	if p.err == nil {
		p.err = p.save()
	}
}
func (p *dependencyPass) acceptStep(id string, step orchestration.StepResult) error {
	if !step.Success || step.Skipped {
		var envelope struct{ Error *core.ToolError }
		_ = json.Unmarshal([]byte(step.Response), &envelope)
		if envelope.Error == nil && len(step.ToolError) > 0 {
			_ = json.Unmarshal(step.ToolError, &envelope.Error)
		}
		if envelope.Error != nil && envelope.Error.Category == core.CategoryRateLimit {
			receivedAt := step.EndTime
			if receivedAt.IsZero() {
				receivedAt = time.Now()
			}
			p.scan.recordThrottle(envelope.Error, receivedAt)
			p.deferred = true
			return nil
		}
		if p.isExcludedFailure(id, step) {
			p.excludedFailures[id] = true
			return nil
		}
		if !p.deferred {
			p.scan.PassError = "A dependency evidence step failed. Remaining work is retained."
		}
		return nil
	}
	data, err := orchestration.SuccessfulToolData(step)
	if err != nil {
		return err
	}
	if step.Capability == manifestCheck {
		return p.acceptAdvisory(p.capabilities[id+"/manifest"], data)
	}
	sha, _ := step.Parameters["source_commit_sha"].(string)
	revision := p.revision(sha)
	if revision == nil {
		return errors.New("unexpected revision receipt")
	}
	if step.Capability == "find_repository_files" {
		return p.acceptInventory(revision, data)
	}
	file, _ := step.Parameters["path"].(string)
	err = p.acceptRead(revision, file, data)
	if err == nil {
		p.readSteps[id] = receiptKey(sha, file)
	}
	return err
}

// A skipped step has no dispatched parameters. Use the executor's complete
// set of failed predecessors so a real failure alongside a refusal stays visible.
func (p *dependencyPass) isExcludedFailure(id string, step orchestration.StepResult) bool {
	if step.Success || step.DispatchCount != 0 || len(step.Dispatches) != 0 {
		return false
	}
	if step.Skipped {
		failed, _ := step.Metadata["all_failed_dependencies"].([]string)
		return len(failed) > 0 && !slices.ContainsFunc(failed, func(id string) bool { return !p.excludedFailures[id] })
	}
	key, refused := p.refusedReads[id]
	sha, _ := step.Parameters["source_commit_sha"].(string)
	file, _ := step.Parameters["path"].(string)
	return refused && step.AgentName == repositoryTool && step.Capability == "read_repository_file" &&
		step.Parameters["profile_id"] == p.scan.Profile.ID && key == receiptKey(sha, file)
}

func (p *dependencyPass) acceptInventory(revision *revisionScan, data []byte) error {
	var page struct {
		profileIdentity
		SHA      string     `json:"source_commit_sha"`
		Prefix   string     `json:"path_prefix"`
		Filter   string     `json:"name_pattern"`
		Offset   int        `json:"returned_offset"`
		Count    int        `json:"returned_count"`
		Total    int        `json:"total_matches"`
		More     bool       `json:"has_more"`
		Next     string     `json:"next_cursor"`
		Files    []scanFile `json:"entries"`
		Filtered bool       `json:"scope_filtered"`
	}
	if json.Unmarshal(data, &page) != nil || page.profileIdentity != p.scan.Profile || page.SHA != revision.SHA || page.Prefix != "." || page.Filter != "" || page.Offset != len(revision.Files) || page.Count != len(page.Files) || page.Count > 1000 || page.Files == nil || page.Total < page.Offset+page.Count || (page.Offset > 0 && page.Total != revision.Total) || page.More != (page.Offset+page.Count < page.Total) || page.More != (page.Next != "") || (page.More && (page.Count == 0 || page.Next == revision.Cursor)) {
		return errors.New("invalid pinned inventory receipt")
	}
	previous := ""
	if len(revision.Files) > 0 {
		previous = revision.Files[len(revision.Files)-1].Path
	}
	for i := range page.Files {
		f := &page.Files[i]
		if !validPath(f.Path) || f.Path <= previous || !commitSHA.MatchString(f.BlobSHA) {
			return errors.New("invalid inventory entry")
		}
		previous = f.Path
		f.NPMNames = nil
		f.NPMRequirements = "" // Derived only from a verified read.
		f.Disposition = "outside_artifact_scope"
		f.Reason = "Outside dependency artifact scope"
		if p.scan.checksArtifact(f.Path) {
			f.Disposition, f.Reason = "partial", "Dependency artifact is not a regular file; its contents were not checked."
			if regularFile(f.Mode) {
				f.Disposition, f.Reason = "pending", ""
			}
		}
	}
	remaining := max(0, p.scan.Limits.effective().InventoryFiles-len(revision.Files))
	if len(page.Files) > remaining {
		revision.Files = append(revision.Files, page.Files[:remaining]...)
		revision.Done, revision.Limited = true, true
		p.scan.admitNPMCompanions()
		return nil
	}
	revision.Files = append(revision.Files, page.Files...)
	revision.Total, revision.Cursor, revision.Done = page.Total, page.Next, !page.More
	revision.Limited = revision.Limited || page.Filtered
	if revision.Done {
		p.scan.admitNPMCompanions()
	}
	return nil
}
func (p *dependencyPass) acceptRead(revision *revisionScan, file string, data []byte) error {
	index := slices.IndexFunc(revision.Files, func(f scanFile) bool { return f.Path == file })
	if index < 0 {
		return errors.New("unadmitted manifest")
	}
	var r struct {
		profileIdentity
		SHA    string  `json:"source_commit_sha"`
		Path   string  `json:"path"`
		Blob   string  `json:"blob_sha"`
		Digest string  `json:"content_sha256"`
		Text   *string `json:"content_text"`
		Size   *int    `json:"size_bytes"`
	}
	maxRaw, maxEnvelope := p.scan.Limits.ManifestBytes, 2<<20
	if maxRaw > 0 {
		// JSON escaping can expand one byte to six. The extra bytes bound
		// hashes, path and admitted repository metadata around the text.
		maxEnvelope = maxRaw*6 + (16 << 10)
	}
	if len(data) > maxEnvelope {
		revision.Files[index].Disposition, revision.Files[index].Reason = "partial", "Manifest read receipt exceeds the encoded byte budget."
		return nil
	}
	if json.Unmarshal(data, &r) != nil || r.profileIdentity != p.scan.Profile || r.SHA != revision.SHA || r.Path != file || r.Blob != revision.Files[index].BlobSHA || r.Text == nil || r.Size == nil || *r.Size != len(*r.Text) {
		return errors.New("invalid manifest read receipt")
	}
	if maxRaw > 0 && *r.Size > maxRaw {
		revision.Files[index].Disposition, revision.Files[index].Reason = "partial", "Manifest exceeds the requested read byte limit."
		return nil
	}
	hash := sha256.Sum256([]byte(*r.Text))
	if r.Digest != hex.EncodeToString(hash[:]) {
		return errors.New("manifest digest mismatch")
	}
	if p.scan.needsNPMDeclaration(file) {
		revision.Files[index].NPMRequirements, revision.Files[index].NPMNames = npmDeclarationEvidence(*r.Text)
		revision.Files[index].Disposition, revision.Files[index].Reason = "declaration_read", ""
		return nil
	}
	p.reads[receiptKey(revision.SHA, file)] = verifiedManifest{*r.Text, r.Blob, r.Digest}
	return nil
}

const advisoryCoverageGap = "Advisory result reports incomplete dependency coverage"

func (p *dependencyPass) acceptAdvisory(key string, data []byte) error {
	read, ok := p.reads[key]
	if !ok || !p.checking[key] {
		return errors.New("unadmitted advisory receipt")
	}
	sha, file, ok := strings.Cut(key, "/")
	if !ok {
		return errors.New("invalid manifest binding")
	}
	var r advisoryReceipt
	if json.Unmarshal(data, &r) != nil || r.Path != file || r.Source == "" || r.Checked == nil || *r.Checked < 0 || r.Findings == nil || r.Count < len(r.Findings) || (!r.Truncated && r.Count != len(r.Findings)) {
		return errors.New("invalid advisory receipt")
	}
	if r.CheckedComponents != nil && (len(r.CheckedComponents) > *r.Checked || (!r.CheckedComponentsTruncated && len(r.CheckedComponents) != *r.Checked)) {
		return errors.New("component ledger count differs from the advisory receipt")
	}
	for _, check := range r.CheckedComponents {
		if check.Component == "" || check.Ecosystem == "" || check.Version == "" || check.AdvisoryIDs == nil || slices.Contains(check.AdvisoryIDs, "") {
			return errors.New("invalid checked component")
		}
	}
	if len(r.Graph) > 0 {
		var graph struct {
			Digest   string `json:"content_sha256"`
			Resolved bool   `json:"resolved"`
		}
		if json.Unmarshal(r.Graph, &graph) != nil || graph.Digest != read.digest || graph.Resolved != r.Transitive {
			return errors.New("advisory graph evidence differs from the verified artifact")
		}
	}
	p.scan.Manifests = append(p.scan.Manifests, manifestReceipt{advisoryReceipt: r, SHA: sha, Blob: read.blob, Digest: read.digest})
	p.scan.RawReceipts[key] = slices.Clone(data)
	revision := p.revision(sha)
	for i := range revision.Files {
		f := &revision.Files[i]
		if f.Path == file {
			if manifestType(file) == "package-lock.json" && (p.scan.Operation == comparisonCapability || p.scan.PRScope != nil) {
				f.NPMRequirements = checkedNPMRoot(read.text, r)
			}
			f.Disposition = "reviewed"
			if !r.Complete || r.Truncated {
				f.Disposition, f.Reason = "partial", advisoryCoverageGap
			}
		}
	}
	return nil
}

type reviewCapabilityCatalog struct {
	discovery readDiscovery
	excluded  []string
}

func (c reviewCapabilityCatalog) GetCapabilities(ctx context.Context, _ string, _ map[string]any) (*orchestration.CapabilityResult, error) {
	result := &orchestration.CapabilityResult{}
	p, _ := ctx.Value(passKey{}).(*dependencyPass)
	if p != nil {
		p.mu.Lock()
		deferred := p.deferred
		p.mu.Unlock()
		if deferred {
			return result, nil
		}
	}
	for _, name := range []string{repositoryTool, advisoryTool} {
		services, err := c.discovery.FindService(ctx, name)
		if err != nil {
			return nil, err
		}
		caps := []core.Capability{}
		seen := map[string]bool{}
		for _, service := range services {
			for _, cap := range service.Capabilities {
				if !seen[cap.Name] && !slices.Contains(c.excluded, cap.Name) {
					seen[cap.Name] = true
					caps = append(caps, cap)
				}
			}
		}
		if len(caps) > 0 {
			raw, _ := json.Marshal(caps)
			result.AgentNames = append(result.AgentNames, name)
			result.FormattedInfo += "Agent: " + name + "\nAvailable capabilities: " + string(raw) + "\n"
		}
	}
	return result, nil
}
