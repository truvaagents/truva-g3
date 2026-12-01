package main

import (
	"context"
	"strings"
)

// readReviewSources gathers both pinned revisions and records any omitted source.
func (a *PRReviewAgent) readReviewSources(ctx context.Context, bundle *PRBundleManifest) ([]SkippedFile, error) {
	skipped := append([]SkippedFile{}, bundle.Gaps...)
	sourceBytes := 0
	var err error
	for index := range bundle.ChangedFiles {
		file := &bundle.ChangedFiles[index]
		if sourceBytes >= a.Config.MaxSourceBytes {
			skipped = append(skipped, SkippedFile{file.Path, "aggregate source byte limit reached"})
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		file.IsLockfile = file.hasManifest()
		if file.Status != "removed" {
			file.Source, err = a.ToolClient.ReadFile(ctx, bundle.Profile.ID, bundle.HeadSHA, file.Path)
			file.SourceRead = err == nil
			if err != nil {
				skipped = append(skipped, SkippedFile{file.Path, "head source: " + err.Error()})
			}
		}
		if file.Status != "added" {
			path := file.Path
			if file.PreviousPath != "" {
				path = file.PreviousPath
			}
			file.Before, err = a.ToolClient.ReadFile(ctx, bundle.Profile.ID, bundle.MergeBaseSHA, path)
			file.BeforeRead = err == nil
			if err != nil {
				skipped = append(skipped, SkippedFile{path, "merge-base source: " + err.Error()})
			}
		}
		sourceBytes += len(file.Source) + len(file.Before)
		if sourceBytes > a.Config.MaxSourceBytes {
			file.Source = ""
			file.Before = ""
			file.SourceRead = false
			file.BeforeRead = false
			skipped = append(skipped, SkippedFile{file.Path, "aggregate source byte limit reached"})
			continue
		}
		file.IsGenerated = strings.Contains(file.Source, "Code generated") && strings.Contains(file.Source, "DO NOT EDIT")
	}
	return skipped, nil
}

// Check an explicit pre-existing claim on an unchanged supporting path when
// the investigation proved the head location but omitted the base read.
func (a *PRReviewAgent) readSupportingBaseEvidence(ctx context.Context, bundle *PRBundleManifest, findings []ReviewFinding) {
	if bundle.InventoryIncomplete || bundle.HeadSHA == "" || bundle.MergeBaseSHA == "" {
		return
	}
	changed := make(map[string]bool, len(bundle.ChangedFiles)*2)
	for _, file := range bundle.ChangedFiles {
		changed[file.Path] = true
		changed[file.PreviousPath] = true
	}
	type excerptLocation struct {
		path        string
		line, lines int
	}
	attempted := make(map[excerptLocation]bool)
	for _, finding := range findings {
		if ctx.Err() != nil || len(attempted) >= a.Config.MaxInvestigationSteps {
			return
		}
		quote := strings.TrimSpace(finding.Evidence)
		baseQuote := strings.TrimSpace(finding.BaseEvidence)
		if finding.Origin != "pre_existing" || finding.Side != "RIGHT" || changed[finding.Path] || quote == "" ||
			(baseQuote != "" && baseQuote != quote) || verifiedFindingOrigin(*bundle, finding, false) == "pre_existing" {
			continue
		}
		for _, source := range bundle.ObservedSources {
			if source.Ref != bundle.HeadSHA || source.Path != finding.Path ||
				!findingQuoteOnLine(source.Text, finding.Line-source.StartLine, quote) {
				continue
			}
			location := excerptLocation{finding.Path, finding.Line, strings.Count(quote, "\n") + 1}
			if !attempted[location] {
				attempted[location] = true
				finding.Evidence = quote
				base, ok := a.readPinnedEvidence(ctx, bundle.Profile, bundle.MergeBaseSHA, finding)
				if ok && findingQuoteOnLine(base, 0, quote) {
					bundle.ObservedSources = append(bundle.ObservedSources, observedSource{
						Path: finding.Path, Ref: bundle.MergeBaseSHA, StartLine: finding.Line, Text: base,
					})
				}
			}
			break
		}
	}
}
