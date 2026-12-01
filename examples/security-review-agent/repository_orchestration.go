package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/telemetry"
)

type repositoryPassKey struct{}

// One request owns the scan lease. Parallel executor callbacks and input guards
// share this mutex, so a dependent check sees only verified, saved receipts.
type repositoryPass struct {
	mu             sync.Mutex
	scan           *repositoryScan
	save           func() error
	capabilities   map[string]string
	excludedReads  map[string]string // Step ID to pinned path refused before dispatch.
	manifests      map[string]string
	checking       map[string]bool
	group          []int
	steps          []orchestration.StepResult
	pages          int
	err            error
	execution      *orchestration.ExecutionResult
	beforeProgress string
	finalized      bool
}

func runRepositoryPass(ctx context.Context, orch *orchestration.AIOrchestrator, scan *repositoryScan, save func() error) error {
	pass := &repositoryPass{scan: scan, save: save, capabilities: map[string]string{}, manifests: map[string]string{}, checking: map[string]bool{}}
	pass.beforeProgress = scan.progressDigest()
	if scan.Recovery != nil {
		for i, f := range scan.Files {
			if slices.Contains(scan.Recovery.Paths, f.Path) {
				pass.group = append(pass.group, i)
			}
		}
	}
	var pending []scanFile
	for _, f := range scan.Files {
		if f.Disposition == "pending" && len(pending) < 120 {
			pending = append(pending, f)
		}
	}
	input := map[string]any{"review_mode": "repository_scan", "repository": scan.Profile.Repository, "profile_id": scan.Profile.ID, "profile_version": scan.Profile.Version, "source_commit_sha": scan.SHA, "scope": scan.Scope, "inventory_complete": scan.InventoryDone, "inventory_cursor": scan.Cursor, "pending_paths": pending, "max_inventory_pages": scan.Limits.effective().Pages, "max_manifests": scan.Limits.effective().Manifests, "max_source_files": scan.Limits.effective().SourceFiles}
	input["previous_evidence"] = scan.Evidence
	questions := make([]reviewQuestion, 0, min(len(scan.Questions), 64))
	for _, status := range []string{"pending", "blocked", "resolved"} {
		for _, question := range scan.Questions {
			if question.Status == status && len(questions) < cap(questions) {
				questions = append(questions, question)
			}
		}
	}
	input["open_questions"] = questions
	input["existing_findings"] = scan.Findings[:min(len(scan.Findings), 100)]
	input["retained_context_truncated"] = len(scan.Questions) > 64 || len(scan.Findings) > 100
	completedManifests := make([]string, 0, len(scan.Manifests))
	for _, manifest := range scan.Manifests {
		completedManifests = append(completedManifests, manifest.Path)
	}
	input["completed_manifests"] = completedManifests
	if scan.Recovery != nil {
		recovery, err := pass.sourceInput().repositoryPrompt()
		if err != nil {
			return err
		}
		input["source_continuation"] = json.RawMessage(recovery)
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return err
	}
	ctx = context.WithValue(ctx, repositoryPassKey{}, pass)
	ctx = orchestration.WithStepCallback(ctx, func(_, _ int, plan orchestration.RoutingStep, result orchestration.StepResult) {
		pass.recordStep(ctx, plan, result)
	})
	response, execution, runErr := orch.ProcessRequestWithExecution(ctx, "Review the pinned repository in the requested scope. Plan the remaining inventory, dependency checks and source investigation using discovered capabilities and the bound skill. Return the specified structured assessment.", map[string]any{core.EnrichmentRAGContext: string(raw)})
	id, idErr := orchestration.ExecutionRequestID(response, execution)
	scan.LastRequestID = id
	if pass.err != nil {
		return pass.err
	}
	if runErr != nil {
		return runErr
	}
	if idErr != nil {
		return idErr
	}
	if !pass.finalized {
		return errors.New("repository review did not complete its verified synthesis")
	}
	return nil
}

func (p *repositoryPass) validatePlan(value any) (any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return nil, p.err
	}
	plan, ok := value.(*orchestration.RoutingPlan)
	if !ok || plan == nil {
		return nil, errors.New("missing repository review plan")
	}
	inventories := 0
	for _, step := range plan.Steps {
		capability, _ := step.Metadata["capability"].(string)
		allowed := step.AgentName == repositoryTool && repositoryReads[capability]
		allowed = allowed || (p.scan.Scope != "source" && step.AgentName == advisoryTool && capability == manifestCheck)
		if !allowed {
			return nil, errors.New("repository review dispatch is outside its read and advisory scope")
		}
		if capability == repositoryInventory {
			inventories++
		}
		p.capabilities[step.StepID] = capability
	}
	if inventories > 1 && !p.scan.InventoryDone {
		return nil, errors.New("inventory pagination requires one verified page before the next")
	}
	return plan, nil
}

func (p *repositoryPass) fileIndex(file string) int {
	return slices.IndexFunc(p.scan.Files, func(f scanFile) bool { return f.Path == file })
}

func (p *repositoryPass) prepareInput(params map[string]any, step orchestration.ResultProcessorContext) (map[string]any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return nil, p.err
	}
	capability := p.capabilities[step.StepID]
	delete(p.excludedReads, step.StepID)
	out := maps.Clone(params)
	if _, wrapped := out["data"]; wrapped {
		return nil, errors.New("repository arguments must be unwrapped")
	}
	if step.AgentName == advisoryTool && capability == manifestCheck {
		file, _ := out["manifest_path"].(string)
		text, verified := p.manifests[file]
		if !verified || p.checking[file] || len(p.checking) >= p.scan.Limits.effective().Manifests {
			return nil, errors.New("advisory check requires an unchecked verified complete manifest within the pass budget")
		}
		p.checking[file] = true
		// Exact bytes come from the verified read, even when a model or template
		// supplied a modified copy. The provider records these actual dispatched bytes.
		return map[string]any{"manifest_path": file, "manifest_text": text, "resolve_maven": strings.EqualFold(path.Base(file), "pom.xml")}, nil
	}
	if step.AgentName != repositoryTool || !repositoryReads[capability] || out["profile_id"] != p.scan.Profile.ID || out["source_commit_sha"] != p.scan.SHA {
		return nil, errors.New("repository read requires the admitted profile and pinned commit")
	}
	if capability == repositoryInventory && !p.scan.InventoryDone {
		cursor, _ := out["cursor"].(string)
		prefix, _ := out["path_prefix"].(string)
		filter, _ := out["name_pattern"].(string)
		if cursor != p.scan.Cursor || (prefix != "" && prefix != ".") || filter != "" || p.pages >= p.scan.Limits.effective().Pages {
			return nil, errors.New("inventory selectors differ from the saved unfiltered page")
		}
		p.pages++
		// The provider chooses its configured default on the first page and
		// retains that size in the cursor. A model-selected size can exceed
		// its configured maximum or conflict with a resumed cursor.
		delete(out, "page_size")
		return out, nil
	}
	if !p.scan.InventoryDone {
		return nil, errors.New("complete the bounded inventory before selecting files")
	}
	file, _ := out["path"].(string)
	index := p.fileIndex(file)
	switch capability {
	case repositoryInventory:
		// Once inventory is pinned, filename searches are source navigation.
		// They never replace the saved inventory or authorize additional paths.
		if p.pages >= p.scan.Limits.effective().Pages {
			return nil, errors.New("repository filename search budget exhausted")
		}
		p.pages++
		delete(out, "page_size")
	case "read_repository_file", "read_repository_file_range":
		if index < 0 {
			return nil, errors.New("file is outside the verified inventory")
		}
		f := p.scan.Files[index]
		if f.Disposition == "skipped" {
			if p.excludedReads == nil {
				p.excludedReads = make(map[string]string)
			}
			p.excludedReads[step.StepID] = file
			return nil, errors.New("file is outside the requested review scope")
		}
		out["expected_blob_sha"] = f.BlobSHA
		if capability == "read_repository_file" {
			delete(out, "max_bytes")
			if f.Kind != "manifest" {
				out["max_bytes"] = maxSourceBytes
			}
		} else {
			out["max_lines"] = boundedPositive(out["max_lines"], 120)
		}
		isSource := p.scan.Scope != "dependencies" && (f.Kind == "source" || isBuildManifest(file))
		if isSource && f.Disposition == "pending" && !slices.Contains(p.group, index) && len(p.group) < p.scan.Limits.effective().SourceFiles && p.scan.Recovery == nil {
			p.group = append(p.group, index)
		}
	case "search_repository_text":
		out["max_results"] = boundedPositive(out["max_results"], 30)
	default:
		out["page_size"] = boundedPositive(out["page_size"], 50)
	}
	return out, nil
}

func (p *repositoryPass) recordStep(ctx context.Context, plan orchestration.RoutingStep, result orchestration.StepResult) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return
	}
	capability, _ := plan.Metadata["capability"].(string)
	result.Capability = capability
	if capability != repositoryInventory || p.scan.InventoryDone {
		p.steps = append(p.steps, result)
	}
	p.err = p.acceptStep(result)
	if p.err == nil {
		p.err = p.save()
	}
}

func (p *repositoryPass) acceptStep(step orchestration.StepResult) error {
	file, _ := step.Parameters["path"].(string)
	if step.Capability == manifestCheck {
		file, _ = step.Parameters["manifest_path"].(string)
	}
	index := p.fileIndex(file)
	if !step.Success || step.Skipped {
		var problem core.ToolError
		if len(step.ToolError) > 0 {
			_ = json.Unmarshal(step.ToolError, &problem)
		}
		if problem.Code == "" {
			var envelope struct{ Error *core.ToolError }
			_ = json.Unmarshal([]byte(step.Response), &envelope)
			if envelope.Error != nil {
				problem = *envelope.Error
			}
		}
		if problem.Category == core.CategoryRateLimit {
			return &problem
		}
		if step.Capability == repositoryInventory && !p.scan.InventoryDone && (problem.Code == "LISTING_INCOMPLETE" || problem.Code == "LIMIT_EXCEEDED" || problem.Code == "UPSTREAM_RESPONSE_TOO_LARGE") {
			p.scan.InventoryDone, p.scan.InventoryLimited = true, true
			p.scan.Gaps = append(p.scan.Gaps, gap{"(inventory)", "The repository tree exceeded a provider or tool listing limit."})
		}
		if index >= 0 && p.scan.Files[index].Kind == "manifest" && (problem.Category == core.CategoryInputError || problem.Category == core.CategoryNotFound) {
			p.scan.Files[index].Disposition, p.scan.Files[index].Reason = "partial", "manifest could not be fully read or parsed"
		}
		return nil
	}
	data, err := orchestration.SuccessfulToolData(step)
	if err != nil {
		return err
	}
	switch step.Capability {
	case repositoryInventory:
		if !p.scan.InventoryDone {
			return acceptInventory(p.scan, data)
		}
	case "read_repository_file":
		if index >= 0 && p.scan.Files[index].Kind == "manifest" && p.scan.Files[index].Disposition == "pending" && !p.checking[file] {
			if _, seen := p.manifests[file]; !seen && len(p.manifests) >= p.scan.Limits.effective().Manifests {
				return errors.New("manifest read budget exhausted")
			}
			text, err := verifiedManifest(p.scan, p.scan.Files[index], data)
			if err != nil {
				return err
			}
			p.manifests[file] = text
		}
	case manifestCheck:
		if index < 0 || !p.checking[file] {
			return errors.New("advisory receipt has no admitted manifest")
		}
		f := &p.scan.Files[index]
		if err := acceptManifest(p.scan, f, data); err != nil {
			return err
		}
		if p.scan.Scope == "combined" && isBuildManifest(file) {
			f.DependencyGap = f.Reason
			f.Kind, f.Disposition, f.Reason = "source", "pending", ""
		}
	}
	return nil
}

func (p *repositoryPass) sourceInput() reviewRequest {
	input := reviewRequest{Owner: p.scan.Owner, Repo: p.scan.Repo, ProfileID: p.scan.Profile.ID, ProfileVersion: p.scan.Profile.Version, HeadSHA: p.scan.SHA, repositoryID: p.scan.Profile.RepositoryID, namespace: p.scan.Namespace, repositoryBatch: map[string]string{}, recovery: p.scan.Recovery, repositoryInventory: map[string]string{}, questions: p.scan.Questions}
	input.excludedNavigationPaths = make(map[string]string)
	input.excludedReads = p.excludedReads
	for _, f := range p.scan.Files {
		input.repositoryInventory[f.Path] = f.BlobSHA
		if f.Disposition == "skipped" {
			input.excludedNavigationPaths[f.Path] = f.Reason
		}
	}
	for _, i := range p.group {
		f := p.scan.Files[i]
		input.ChangedFiles = append(input.ChangedFiles, changedFile{Path: f.Path, Status: "added"})
		input.repositoryBatch[f.Path] = f.BlobSHA
	}
	return input
}

func (reviewScope) AfterExecution(ctx context.Context, _ *core.PipelineContext, value any) error {
	p, _ := ctx.Value(repositoryPassKey{}).(*repositoryPass)
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.execution, _ = value.(*orchestration.ExecutionResult)
	return nil
}

// Synthesis still uses the configured AI client and bound skill. This hook
// verifies its source claims and builds the public receipt from executed steps.
func (reviewScope) AfterSynthesis(ctx context.Context, _ *core.PipelineContext, response string) (string, error) {
	p, _ := ctx.Value(repositoryPassKey{}).(*repositoryPass)
	if p == nil {
		return response, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.scan.LastRequestID = telemetry.GetBaggage(ctx)["request_id"]
	if p.err == nil {
		p.err = p.finish(response)
	}
	if p.err != nil {
		return "", p.err
	}
	p.scan.finishPass(p.beforeProgress)
	if p.err = p.save(); p.err != nil {
		return "", p.err
	}
	raw, err := json.Marshal(p.scan.report())
	p.finalized = err == nil
	return string(raw), err
}

func (p *repositoryPass) finish(response string) error {
	var analysisSteps []orchestration.StepResult
	for _, step := range p.steps {
		if step.AgentName == repositoryTool || !step.Success {
			analysisSteps = append(analysisSteps, step)
		}
	}
	if p.execution == nil {
		return errors.New("repository assessment requires a managed execution result")
	}
	input := p.sourceInput()
	verifiedExecution := *p.execution
	verifiedExecution.Steps = analysisSteps
	result, err := verifyAssessment(input, p.scan.LastRequestID, response, &verifiedExecution)
	if err != nil {
		return err
	}
	if len(p.group) > 0 {
		// A build file stays pending for advisories until its manifest receipt exists.
		var reviewedGroup []int
		for _, i := range p.group {
			if p.scan.Files[i].Kind == "source" {
				reviewedGroup = append(reviewedGroup, i)
			}
		}
		return acceptSourceGroup(p.scan, input, result, reviewedGroup)
	}
	return nil
}
