package main

import (
	"context"
	"errors"

	"github.com/truvaagents/truva-g3/orchestration"
)

type localSkill struct{ manifest orchestration.SkillManifest }

func (s localSkill) metadata() orchestration.SkillMetadata {
	return orchestration.SkillMetadata{Ref: s.manifest.Ref.Ref, DisplayName: s.manifest.DisplayName, Description: s.manifest.Description,
		Domains: s.manifest.Domains, PublishedVersion: s.manifest.Ref.Version, Status: orchestration.SkillPublicationPublished}
}

func (s localSkill) ListMetadata(context.Context, orchestration.SkillMetadataFilter) ([]orchestration.SkillMetadata, error) {
	return []orchestration.SkillMetadata{s.metadata()}, nil
}

func (s localSkill) ResolveCandidates(_ context.Context, reqs []orchestration.SkillCandidateRequest) ([]orchestration.SkillCandidate, error) {
	var out []orchestration.SkillCandidate
	for _, req := range reqs {
		out = append(out, orchestration.SkillCandidate{Ref: req.Ref, RequestedVersion: req.RequestedVersion,
			Status: orchestration.SkillCandidateResolved, Metadata: s.metadata(), Resolved: s.manifest.Ref})
	}
	return out, nil
}

func (s localSkill) GetManifest(context.Context, orchestration.SkillVersionRef) (orchestration.SkillManifest, error) {
	return s.manifest, nil
}
func (localSkill) GetResource(context.Context, orchestration.SkillResourceRef) (orchestration.SkillResource, error) {
	return orchestration.SkillResource{}, errors.New("fixture has no resources")
}
