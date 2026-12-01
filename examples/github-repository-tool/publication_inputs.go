package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

type publicationInputsRequest struct {
	ProfileID      string `json:"profile_id"`
	PublicationKey string `json:"publication_key"`
	BundleID       string `json:"bundle_id,omitempty"`
}

type publicationInputsResult struct {
	identityResult
	PublicationKey        string             `json:"publication_key"`
	Fingerprint           string             `json:"publication_fingerprint"`
	BundleID              string             `json:"bundle_id"`
	Inputs                publicationRequest `json:"publication_inputs"`
	NeedsFreshView        bool               `json:"needs_fresh_repository_view"`
	ProfileMatchesCurrent bool               `json:"profile_matches_current"`
}

func publicationInputID(payload []byte) string { return "publication-inputs_" + hashBytes(payload) }

func validPublicationInputID(id string) bool {
	value, found := strings.CutPrefix(id, "publication-inputs_")
	if !found || len(value) != 64 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// Input retention does not redefine publication identity. Renewed approvals or
// freshness evidence yield another immutable bundle of the same intent.
func publicationInputPayload(request publicationRequest, maxBytes int) ([]byte, error) {
	payload, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	if len(payload) > maxBytes {
		return nil, localError(422, "PUBLICATION_INPUTS_TOO_LARGE", fmt.Sprintf("Encoded publication inputs received %d bytes; allowed %d", len(payload), maxBytes))
	}
	return payload, nil
}

func (t *repositoryTool) retainPublicationInputs(ctx context.Context, record *publicationRecord, payload []byte) error {
	id := publicationInputID(payload)
	if err := t.store.RetainInputs(ctx, record, id, payload, t.config.Limits.InputBundles); err != nil {
		return err
	}
	telemetry.AddSpanEvent(ctx, "repository.publication.inputs_retained",
		attribute.String("request_id", core.GetRequestID(ctx)),
		attribute.Int("input_bytes", len(payload)))
	return nil
}

func (t *repositoryTool) getPublicationInputs(ctx context.Context, request publicationInputsRequest) (any, error) {
	p, err := t.profile(request.ProfileID)
	if err != nil {
		return nil, err
	}
	if err := validateMetadata(request.PublicationKey, "publication_key", t.config.Limits.KeyBytes, true); err != nil {
		return nil, localError(400, "INVALID_REQUEST", err.Error())
	}
	if request.BundleID != "" && !validPublicationInputID(request.BundleID) {
		return nil, localError(400, "INVALID_REQUEST", "bundle_id must be an immutable identifier returned by this tool")
	}
	if t.store == nil {
		return nil, journalFailure(nil)
	}
	record, err := t.store.Load(ctx, request.PublicationKey)
	if err != nil {
		return nil, journalFailure(nil, err)
	}
	if record == nil {
		return nil, localError(404, "PUBLICATION_NOT_FOUND", "No recorded publication exists for this publication_key")
	}
	if record.ProfileID != p.ID || record.RepositoryID != p.RepositoryID || !strings.EqualFold(record.Repository, p.Repository) {
		return nil, localError(403, "REPOSITORY_SCOPE_DENIED", "The publication record is outside this configured repository profile")
	}
	if err := t.checkIdentity(ctx, p); err != nil {
		return nil, err
	}
	payload, id, err := t.store.LoadInputs(ctx, record, request.BundleID)
	if err != nil {
		return nil, err
	}
	if len(payload) == 0 {
		problem := localError(404, "PUBLICATION_INPUTS_UNAVAILABLE", "This publication has no retained input bundle for the requested reference; historical execution data is not reconstructed automatically")
		problem.Problem.Details = publicationArtifacts(record)
		return nil, problem
	}
	if len(payload) > t.config.Limits.RequestBytes {
		return nil, localError(422, "PUBLICATION_INPUTS_TOO_LARGE", "Retained publication inputs exceed the current configured request-byte allowance")
	}
	var inputs publicationRequest
	if err := decodeStrict(strings.NewReader(string(payload)), t.config.Limits.RequestBytes, &inputs); err != nil {
		return nil, localError(503, "PUBLICATION_INPUTS_INVALID", "The retained publication input bundle is invalid")
	}
	fingerprint, err := canonicalPublication(inputs, record.RepositoryID)
	if err != nil || fingerprint != record.Fingerprint || inputs.ProfileID != record.ProfileID || inputs.PublicationKey != record.Key {
		return nil, localError(503, "PUBLICATION_INPUTS_INVALID", "The retained inputs do not match their immutable publication identity")
	}
	for _, file := range inputs.Files {
		if !inScope(file.Path, p.ReadPrefixes) || (file.SourcePath != "" && !inScope(file.SourcePath, p.ReadPrefixes)) {
			return nil, localError(403, "REPOSITORY_SCOPE_DENIED", "Current read scope does not permit every retained candidate and source path")
		}
	}
	telemetry.AddSpanEvent(ctx, "repository.publication.inputs_retrieved",
		attribute.String("request_id", core.GetRequestID(ctx)),
		attribute.Int("input_bytes", len(payload)),
		attribute.Bool("profile_matches_current", inputs.ProfileVersion == p.Version))
	return publicationInputsResult{identityResult: profileIdentity(p), PublicationKey: record.Key, Fingerprint: fingerprint, BundleID: id, Inputs: inputs, NeedsFreshView: true, ProfileMatchesCurrent: inputs.ProfileVersion == p.Version}, nil
}

// The opaque JSON, its content identity and the latest reference commit in one
// same-record Redis operation. Lua never decodes candidate data or large IDs.
const publicationInputsScript = `
if redis.call('HGET', KEYS[1], 'fingerprint') ~= ARGV[1] then return -1 end
local field = 'inputs:' .. ARGV[2]
local existing = redis.call('HGET', KEYS[1], field)
if existing then
  if existing ~= ARGV[3] then return -2 end
  return 0
end
local count = tonumber(redis.call('HGET', KEYS[1], 'input_bundle_count') or '0')
if not count or count < 0 or count % 1 ~= 0 then return -2 end
if count >= tonumber(ARGV[4]) then return -3 end
redis.call('HSET', KEYS[1], field, ARGV[3], 'input_bundle_count', count + 1, 'latest_input_bundle', ARGV[2])
return 1
`

func (store *redisPublicationStore) RetainInputs(ctx context.Context, record *publicationRecord, id string, payload []byte, capacity int) error {
	if record == nil || record.Key == "" || record.Fingerprint == "" || capacity <= 0 || !validPublicationInputID(id) || id != publicationInputID(payload) {
		return localError(503, "PUBLICATION_INPUTS_INVALID", "Publication inputs require a valid immutable identity and capacity")
	}
	if err := store.CheckPolicy(ctx); err != nil {
		return journalFailure(record, err)
	}
	result, err := store.client.Eval(ctx, publicationInputsScript, []string{store.recordKey(record.Key)}, record.Fingerprint, id, string(payload), capacity).Int()
	if err != nil {
		return journalFailure(record, err)
	}
	switch result {
	case 0, 1:
		return nil
	case -3:
		return localError(422, "PUBLICATION_INPUTS_CAPACITY", "Retained input versions reached REPOSITORY_TOOL_MAX_PUBLICATION_INPUT_BUNDLES; existing versions remain available and unchanged")
	default:
		return localError(503, "PUBLICATION_INPUTS_INVALID", "Retained input association conflicts with its immutable publication record")
	}
}

func (store *redisPublicationStore) LoadInputs(ctx context.Context, record *publicationRecord, id string) ([]byte, string, error) {
	if record == nil || record.Key == "" || record.Fingerprint == "" || (id != "" && !validPublicationInputID(id)) {
		return nil, "", localError(503, "PUBLICATION_INPUTS_INVALID", "A scoped publication identity is required to read retained inputs")
	}
	values, err := store.client.HMGet(ctx, store.recordKey(record.Key), "fingerprint", "latest_input_bundle").Result()
	if err != nil {
		return nil, "", journalFailure(record, err)
	}
	if len(values) != 2 || values[0] != record.Fingerprint {
		return nil, "", localError(503, "PUBLICATION_INPUTS_INVALID", "Retained input ownership does not match the publication record")
	}
	if id == "" {
		if values[1] == nil {
			return nil, "", nil
		}
		var ok bool
		id, ok = values[1].(string)
		if !ok || !validPublicationInputID(id) {
			return nil, "", localError(503, "PUBLICATION_INPUTS_INVALID", "The latest retained input reference is invalid")
		}
	}
	values, err = store.client.HMGet(ctx, store.recordKey(record.Key), "inputs:"+id).Result()
	if err != nil {
		return nil, "", journalFailure(record, err)
	}
	if len(values) != 1 || values[0] == nil {
		return nil, id, nil
	}
	payload, ok := values[0].(string)
	if !ok || publicationInputID([]byte(payload)) != id {
		return nil, "", localError(503, "PUBLICATION_INPUTS_INVALID", "The retained input bytes do not match their immutable reference")
	}
	return []byte(payload), id, nil
}
