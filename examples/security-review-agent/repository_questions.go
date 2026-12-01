package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
)

// Questions survive a pass boundary independently of file-read coverage. A
// completed read is evidence, not proof that an open security question is solved.
type reviewQuestion struct {
	ID       string          `json:"id"`
	Path     string          `json:"path"`
	Question string          `json:"question"`
	Status   string          `json:"status"`
	Attempts int             `json:"attempts"`
	Answer   string          `json:"answer,omitempty"`
	Evidence *sourceEvidence `json:"evidence,omitempty"`
}

type sourceEvidence struct {
	Path      string `json:"path"`
	BlobSHA   string `json:"blob_sha"`
	Start     int    `json:"start_line"`
	End       int    `json:"end_line"`
	Total     int    `json:"total_lines"`
	RequestID string `json:"request_id"`
}

type questionResolution struct {
	ID       string `json:"id"`
	Answer   string `json:"answer"`
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Quote    string `json:"evidence"`
	verified *sourceEvidence
}

func repositoryQuestions(input reviewRequest, limitations []json.RawMessage) ([]reviewQuestion, []gap) {
	var questions []reviewQuestion
	var gaps []gap
	for _, raw := range limitations {
		var item struct {
			ID       string `json:"id"`
			Blocked  bool   `json:"blocked"`
			Kind     string `json:"kind"`
			Path     string `json:"path"`
			Question string `json:"question"`
		}
		if json.Unmarshal(raw, &item) == nil {
			if (item.Kind == "static_review" || item.Kind == "pr_scope") && item.Path == "" && item.Question == "" {
				continue
			}
			if item.Kind == "missing_evidence" && validPath(item.Path) && strings.TrimSpace(item.Question) != "" && len(item.Question) <= 1500 {
				question := publicationText(strings.TrimSpace(item.Question))
				hash := sha256.Sum256([]byte(item.Path + "\n" + strings.ToLower(question)))
				q := reviewQuestion{ID: hex.EncodeToString(hash[:16]), Path: item.Path, Question: question, Status: "pending"}
				if item.ID != "" {
					index := slices.IndexFunc(input.questions, func(existing reviewQuestion) bool {
						return existing.ID == item.ID && existing.Path == item.Path
					})
					if index >= 0 {
						existing := input.questions[index]
						if existing.Status != "pending" {
							continue // A restatement cannot reopen a terminal question.
						}
						q.ID = existing.ID
					}
					// A novel question gets its own host ID, even if the model
					// supplied an unfamiliar ID. It cannot modify another question.
				}
				if item.Blocked {
					q.Status = "blocked"
				}
				if _, exists := input.repositoryInventory[item.Path]; !exists {
					q.Status = "blocked"
				}
				questions = append(questions, q)
				continue
			}
		}
		gaps = append(gaps, gap{"(assessment)", "A limitation did not identify a valid path and bounded security question."})
	}
	return questions, gaps
}

func evidenceReferences(windows []window, id string) []sourceEvidence {
	refs := make([]sourceEvidence, 0, len(windows))
	for _, w := range windows {
		refs = append(refs, sourceEvidence{w.Path, w.BlobSHA, w.Start, w.End, w.Total, id})
	}
	return refs
}

func verifiedResolutions(input reviewRequest, resolutions []questionResolution, windows []window) []questionResolution {
	var accepted []questionResolution
	for _, r := range resolutions {
		if !slices.ContainsFunc(input.questions, func(q reviewQuestion) bool { return q.ID == r.ID && q.Status == "pending" }) || strings.TrimSpace(r.Answer) == "" || len(r.Answer) > 1500 || len(r.Quote) > 1500 {
			continue
		}
		for _, w := range windows {
			if w.Path == r.Path && w.Revision == input.HeadSHA && r.Line >= w.Start && r.Line <= w.End && quoteStartsOnLine(strings.Split(w.Text, "\n"), r.Line-w.Start, r.Quote) {
				r.Answer, r.Quote = publicationText(r.Answer), "" // Retain the reference, never secret-bearing source.
				r.verified = &sourceEvidence{w.Path, w.BlobSHA, r.Line, r.Line, w.Total, ""}
				accepted = append(accepted, r)
				break
			}
		}
	}
	return accepted
}

func (scan *repositoryScan) acceptQuestions(result reviewResult, group []int) {
	for _, evidence := range result.evidence {
		scan.Evidence = slices.DeleteFunc(scan.Evidence, func(old sourceEvidence) bool {
			return old.Path == evidence.Path && old.Start == evidence.Start && old.End == evidence.End
		})
		scan.Evidence = append(scan.Evidence, evidence)
	}
	if len(scan.Evidence) > 256 {
		scan.Evidence = slices.Clone(scan.Evidence[len(scan.Evidence)-256:])
	}
	for _, q := range result.questions {
		index := slices.IndexFunc(scan.Questions, func(old reviewQuestion) bool { return old.ID == q.ID })
		if index >= 0 && scan.Questions[index].Status == "pending" {
			scan.Questions[index].Question = q.Question
			if q.Status == "blocked" {
				scan.Questions[index].Status = "blocked"
			}
		} else if index < 0 && len(scan.Questions) < 256 {
			scan.Questions = append(scan.Questions, q)
		}
	}
	if len(scan.Questions) >= 256 && len(result.questions) > 0 {
		scan.Gaps = append(scan.Gaps, gap{"(questions)", "The persisted security question limit was reached; additional investigation may remain."})
	}
	for i := range scan.Questions {
		q := &scan.Questions[i]
		if q.Status != "pending" {
			continue
		}
		for _, resolved := range result.resolutions {
			if resolved.ID == q.ID && resolved.verified != nil {
				q.Status, q.Answer, q.Evidence = "resolved", resolved.Answer, resolved.verified
				q.Evidence.RequestID = result.RequestID
			}
		}
		if q.Status != "pending" {
			continue
		}
		if slices.ContainsFunc(group, func(i int) bool { return scan.Files[i].Path == q.Path }) {
			q.Attempts++
		}
		index := slices.IndexFunc(scan.Files, func(f scanFile) bool { return f.Path == q.Path })
		if index < 0 || scan.Files[index].Disposition == "skipped" || q.Attempts >= 2 {
			q.Status = "blocked"
			continue
		}
		// Revisit a question's actual file, never mark every file in the batch partial.
		scan.Files[index].Disposition, scan.Files[index].Reason = "pending", "An unresolved security question needs another bounded investigation."
	}
}

// Progress excludes counters and execution IDs: repeating the same read under
// a new request must not keep a stalled scan alive forever.
func (scan *repositoryScan) progressDigest() string {
	type evidenceRange struct {
		Path, Blob string
		Start, End int
	}
	var evidence []evidenceRange
	for _, e := range scan.Evidence {
		evidence = append(evidence, evidenceRange{e.Path, e.BlobSHA, e.Start, e.End})
	}
	slices.SortFunc(evidence, func(a, b evidenceRange) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Blob, b.Blob), cmp.Compare(a.Start, b.Start), cmp.Compare(a.End, b.End))
	})
	raw, _ := json.Marshal(struct {
		Files     []scanFile
		Cursor    string
		Done      bool
		Findings  []finding
		Manifests []scanManifest
		Evidence  []evidenceRange
		Recovery  *sourceRecovery
	}{scan.Files, scan.Cursor, scan.InventoryDone, scan.Findings, scan.Manifests, evidence, scan.Recovery})
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:])
}

func (scan *repositoryScan) finishPass(before string) {
	scan.ReportRevision++
	if scan.progressDigest() == before {
		scan.NoProgressPasses++
	} else {
		scan.NoProgressPasses = 0
	}
}
