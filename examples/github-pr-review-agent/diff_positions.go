package main

import (
	"bufio"
	"regexp"
	"strconv"
	"strings"
)

// validPosition is a single (line, side) pair that GitHub will accept as the
// target of an inline review comment.
type validPosition struct {
	Line int
	Side string // "RIGHT" (added/context lines, indexed in new file) or "LEFT" (deleted/context lines, indexed in old file)
}

// hunkHeaderRe matches unified-diff hunk headers:
//
//	@@ -oldStart,oldLen +newStart,newLen @@ optional context
//
// Both ",oldLen" and ",newLen" are optional (omitted when 1).
var hunkHeaderRe = regexp.MustCompile(`^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@`)

// parseValidPositions walks a unified-diff patch and returns the set of
// (line, side) pairs that GitHub allows inline comments on. For each hunk:
//
//   - lines starting with '+' are commentable as RIGHT (line in new file)
//   - lines starting with '-' are commentable as LEFT (line in old file)
//   - context lines starting with ' ' are commentable on either side
//   - lines starting with '\' (e.g. "\ No newline at end of file") are skipped
//
// Lines outside any hunk (the "diff --git ..." headers, "+++ b/path" lines,
// etc.) are not commentable and are excluded by the in-hunk gate.
//
// This is the agent-side equivalent of the tool's
// MapToGitHubDiffPosition helper.
func parseValidPositions(patch string) map[validPosition]bool {
	return parseDiffPositions(patch, true)
}

func parseChangedPositions(patch string) map[validPosition]bool {
	return parseDiffPositions(patch, false)
}

func parseDiffPositions(patch string, includeContext bool) map[validPosition]bool {
	out := map[validPosition]bool{}
	if patch == "" {
		return out
	}

	scanner := bufio.NewScanner(strings.NewReader(patch))
	// A single source line with macros / minified code can exceed bufio's
	// default 64 KiB token buffer; raise to 1 MiB to match
	// extractLineWindow's bounds.
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var currentNew, currentOld int
	inHunk := false

	for scanner.Scan() {
		line := scanner.Text()
		if m := hunkHeaderRe.FindStringSubmatch(line); m != nil {
			currentOld, _ = strconv.Atoi(m[1])
			currentNew, _ = strconv.Atoi(m[2])
			inHunk = true
			continue
		}
		if !inHunk {
			continue
		}
		if line == "" {
			// Blank line within a hunk — treat as context (advances both sides).
			if includeContext {
				out[validPosition{Line: currentNew, Side: "RIGHT"}] = true
				out[validPosition{Line: currentOld, Side: "LEFT"}] = true
			}
			currentNew++
			currentOld++
			continue
		}
		switch line[0] {
		case '+':
			out[validPosition{Line: currentNew, Side: "RIGHT"}] = true
			currentNew++
		case '-':
			out[validPosition{Line: currentOld, Side: "LEFT"}] = true
			currentOld++
		case ' ':
			if includeContext {
				out[validPosition{Line: currentNew, Side: "RIGHT"}] = true
				out[validPosition{Line: currentOld, Side: "LEFT"}] = true
			}
			currentNew++
			currentOld++
		case '\\':
			// "\ No newline at end of file" — annotation, no line consumed.
		default:
			// Anything else (file headers, index lines that slipped past, etc.)
			// — exit hunk mode until we see another @@ header.
			inHunk = false
		}
	}
	return out
}

// findingMappable returns true if the finding's (Path, Line, Side) is a
// position GitHub will accept for an inline review comment, given a
// pre-parsed valid-position set for that path.
func findingMappable(f ReviewFinding, valid map[validPosition]bool) bool {
	if len(valid) == 0 {
		return false
	}
	side := f.Side
	if side == "" {
		side = "RIGHT" // default convention; matches verifyEvidence's fallback
	}
	return valid[validPosition{Line: f.Line, Side: side}]
}

// Related anchors require a changed line, its exact source quote and a stated
// relationship. The model assesses that relationship; the host checks its facts.
func relatedAnchorMappable(bundle PRBundleManifest, anchor *ReviewAnchor) bool {
	if anchor == nil || anchor.Line < 1 || (anchor.Side != "LEFT" && anchor.Side != "RIGHT") ||
		strings.TrimSpace(anchor.Evidence) == "" || strings.TrimSpace(anchor.Rationale) == "" {
		return false
	}
	for _, file := range bundle.ChangedFiles {
		if file.Path != anchor.Path {
			continue
		}
		if file.Patch == nil || !parseChangedPositions(*file.Patch)[validPosition{Line: anchor.Line, Side: anchor.Side}] {
			return false
		}
		source, read, ref := file.Source, file.SourceRead, bundle.HeadSHA
		if anchor.Side == "LEFT" {
			source, read, ref = file.Before, file.BeforeRead, bundle.MergeBaseSHA
		}
		if read {
			return anchorEvidenceOnLine(source, 1, anchor)
		}
		for _, observed := range bundle.ObservedSources {
			if observed.Path == anchor.Path && observed.Ref == ref && anchorEvidenceOnLine(observed.Text, observed.StartLine, anchor) {
				return true
			}
		}
		return false
	}
	return false
}

func anchorEvidenceOnLine(source string, startLine int, anchor *ReviewAnchor) bool {
	lines := strings.Split(source, "\n")
	offset := anchor.Line - startLine
	return offset >= 0 && offset < len(lines) && strings.Contains(lines[offset], strings.TrimSpace(anchor.Evidence))
}
