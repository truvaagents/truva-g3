package main

import "github.com/truvaagents/truva-g3/core"

// Output hints describe ToolResponse.data, which is where orchestration binds
// references such as {{step.response.data.resume_id}}.
func reviewOutputSummary(repository bool) *core.SchemaSummary {
	out := &core.SchemaSummary{RequiredFields: []core.FieldHint{
		{Name: "request_id", Type: "string", Description: "Managed execution that produced this assessment"},
		{Name: "coverage", Type: "string", Description: "complete or partial within the declared scope"},
		{Name: "findings", Type: "array", Description: "Verified source findings with locations, security severity and review priority"},
		{Name: "gaps", Type: "array", Description: "Specific missing evidence and affected paths"},
	}, OptionalFields: []core.FieldHint{
		{Name: "source_commit_sha", Type: "string"}, {Name: "head_sha", Type: "string"}, {Name: "merge_base_sha", Type: "string"},
		{Name: "repository", Type: "string"}, {Name: "path", Type: "string"}, {Name: "target_file_complete", Type: "boolean"},
	}}
	if repository {
		out.RequiredFields = append(out.RequiredFields,
			core.FieldHint{Name: "scan_id", Type: "string"}, core.FieldHint{Name: "report_revision", Type: "integer"},
			core.FieldHint{Name: "status", Type: "string", Description: "more_work, complete or blocked; each invocation returns a completed pass"},
			core.FieldHint{Name: "counts", Type: "object"}, core.FieldHint{Name: "paths", Type: "array"},
			core.FieldHint{Name: "manifests", Type: "array"}, core.FieldHint{Name: "questions", Type: "array"},
			core.FieldHint{Name: "findings_total", Type: "integer", Description: "Total verified findings retained for the scan"})
		out.OptionalFields = append(out.OptionalFields,
			core.FieldHint{Name: "resume_id", Type: "string", Description: "Present only when another pass can advance this scan"},
			core.FieldHint{Name: "retry_at", Type: "string"}, core.FieldHint{Name: "pass_error_code", Type: "string"},
			core.FieldHint{Name: "findings_truncated", Type: "boolean", Description: "The displayed findings list is shorter than findings_total"},
			core.FieldHint{Name: "paths_truncated", Type: "boolean", Description: "The displayed path list omits some inventoried paths"})
	}
	return out
}
