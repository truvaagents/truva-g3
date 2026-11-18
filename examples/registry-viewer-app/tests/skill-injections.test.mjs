import assert from 'node:assert/strict';
import { projectSkillInjections, renderSkillInjectionSummary, skillResumeSourceRequestID } from '../static/js/utils/skill-injections.js';

// Browser text-node encoding used by the shared formatter.
globalThis.document = { createElement: () => ({
    set textContent(value) { this.innerHTML = String(value).replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;'); },
}) };

const ref = (name = 'investigation', hash = 'sha256:a') => ({ ref: { namespace: 'review', name }, version: 1, manifest_hash: hash });
const activation = (skill, mode = 'always', selector = 'always') => ({ skill, activation: mode, selector, decision: 'selected', admission: 'admitted', boundary: 'initial_planning', phase_number: 1 });
const projection = (boundary, phase_number, extra = {}) => ({ boundary, phase_number, prompt_kind: ({ initial_planning: 'planning', continuation: 'continuation', regeneration: 'regeneration', synthesis: 'synthesis' })[boundary], outcome: 'compiled', skill_refs: [ref()], main_instruction_tokens: 9, resource_tokens: 0, total_tokens: 9, ...extra });
const plan = { type: 'plan_generation', phase_number: 1 };
const continued = { type: 'continuation_plan_generation', phase_number: 2 };
const synthesis = { type: 'synthesis' };
const records = {
    activations: [activation(ref())],
    content_loads: [{ boundary: 'initial_planning', phase_number: 1, content_kind: 'manifest', skill: ref(), outcome: 'verified', source: 'immutable_cache', cache_outcome: 'hit' }],
    projections: [projection('initial_planning', 1), projection('continuation', 2), projection('synthesis', 2)],
};
const original = JSON.stringify(records);
const result = projectSkillInjections(records, [plan, continued, synthesis], new Map([[synthesis, 2]]));
assert.equal(result.unplaced.length, 0);
for (const consumer of [plan, continued, synthesis]) {
    const [node] = result.beforeCall.get(consumer);
    assert.equal(node.nodeType, 'skill_injection');
    assert.equal(node.activationKind, 'always');
    assert.equal(node.modeLabel, 'Always');
    assert.equal(node.injectionState, 'injected');
    assert.doesNotMatch(node.label, /9 tokens/);
}
assert.equal(result.beforeCall.get(plan)[0].loads[0].cache_outcome, 'hit');
const summary = renderSkillInjectionSummary(result.beforeCall.get(plan)[0]);
assert.match(summary, /dag-skill-popup-summary/);
assert.match(summary, /investigation · v1/);
assert.match(summary, /Always/);
assert.match(summary, /Planning skills/);
assert.match(summary, /Phase 1/);
assert.match(summary, /<dt>Estimated skill context<\/dt>\s*<dd>/);
assert.match(summary, /9 tokens/);
assert.match(summary, /Injected/);
assert.doesNotMatch(summary, /immutable_cache|manifest|sha256|<details|<pre|Content loading|Technical/);
const many = renderSkillInjectionSummary({ ...result.beforeCall.get(plan)[0], skillRefs: Array.from({ length: 20 }, (_, i) => ref(`skill-${i}`)) });
assert.match(many, /\+17 more skills/);
assert.match(many, /skill-2/);
assert.doesNotMatch(many, /skill-3/);
assert.doesNotMatch(many, /skill-19/);
assert.equal(JSON.stringify(records), original, 'source evidence is never mutated');

for (const [mode, selector, label] of [
    ['auto', 'default_ai', 'Automatic · AI selection'],
    ['auto', 'custom_policy', 'Automatic · Developer policy / resolver'],
    ['explicit', 'trusted', 'Explicit · trusted request'],
]) {
    const p = projectSkillInjections({ activations: [activation(ref(), mode, selector)], projections: [projection('initial_planning', 1)] }, [plan]);
    assert.equal(p.beforeCall.get(plan)[0].modeLabel, label);
}
const mixed = projectSkillInjections({ activations: [activation(ref()), activation(ref('other'), 'explicit', 'trusted')], projections: [projection('initial_planning', 1, { skill_refs: [ref(), ref('other')] })] }, [plan]);
assert.equal(mixed.beforeCall.get(plan)[0].activationKind, 'mixed');
const oneResource = projectSkillInjections({ projections: [projection('initial_planning', 1, { skill_refs: [ref(), ref('other')], resource_refs: [{ skill: ref(), name: 'checklist' }] })] }, [plan]).beforeCall.get(plan)[0];
assert.match(oneResource.label, /2 skills · 1 resource$/);

// Exact immutable identities are required to carry an activation label forward.
const mismatch = projectSkillInjections({ activations: [activation(ref('investigation', 'sha256:b'))], projections: [projection('initial_planning', 1)] }, [plan]);
assert.equal(mismatch.beforeCall.get(plan)[0].activationKind, 'unknown');
assert.equal(mismatch.unplaced[0].injectionState, 'activation_only');

const resource = { skill: ref(), name: 'checklist' };
const withResources = projectSkillInjections({ ...records,
    resource_selections: [{ boundary: 'initial_planning', phase_number: 1, resource, selector: 'custom_policy', decision: 'selected', admission: 'admitted' }],
    projections: [projection('initial_planning', 1, { outcome: 'reused', resource_refs: [resource] })],
}, [plan]).beforeCall.get(plan)[0];
assert.equal(withResources.resourceSelections.length, 1);
const details = renderSkillInjectionSummary(withResources);
assert.match(details, /Reused/);
assert.match(withResources.label, /reused/);
assert.doesNotMatch(details, /Developer policy|cache|Recorded lifecycle|<ul|<details/);

// Repeated attempts cannot be paired by list order or prompt-body similarity.
for (const [projections, consumers] of [
    [[projection('initial_planning', 1)], [plan, { ...plan }]],
    [[projection('initial_planning', 1), projection('initial_planning', 1)], [plan]],
    [[projection('continuation', 3)], [continued]],
    [[projection('synthesis', 2)], [synthesis]],
    [[projection('initial_planning', 0)], [plan]],
    [[projection('initial_planning', 1, { prompt_kind: 'synthesis' })], [plan]],
    [[projection('initial_planning', 1)], [{ ...plan, phase_number: -1 }]],
    [[projection('initial_planning', 1)], []],
]) {
    const p = projectSkillInjections({ projections }, consumers);
    assert.equal(p.beforeCall.size, 0);
    assert.equal(p.unplaced.length, projections.length);
    assert.ok(p.unplaced.every(n => n.placementUnknown));
}
const invalidPhaseConsumer = { ...plan, phase_number: -1 };
assert.equal(projectSkillInjections({ projections: [projection('initial_planning', 1)] }, [invalidPhaseConsumer], new Map([[invalidPhaseConsumer, 1]])).beforeCall.size, 0);

const regen = { type: 'continuation_plan_regeneration', phase_number: 2 };
assert.equal(projectSkillInjections({ projections: [projection('regeneration', 2, { outcome: 'reused' })] }, [regen]).beforeCall.size, 1);
const resumed = projectSkillInjections({ projections: [projection('resume', 2, { prompt_kind: 'resume' })] }, [continued, synthesis], new Map([[synthesis, 2]]));
assert.equal(resumed.beforeCall.size, 0, 'resume preparation does not invent a model call');
assert.match(resumed.unplaced[0].label, /Resume/);
assert.equal(resumed.unplaced[0].placementUnknown, true);
// Retained planning belongs to the source execution. Resume preparation is
// known lifecycle context; neither implies a new model call or workflow order.
const originalPlan = projection('initial_planning', 1, { sequence: 1 });
const onResume = projection('resume', 1, { sequence: 2, prompt_kind: 'resume' });
const resumedSynthesis = projection('synthesis', 1, { sequence: 3 });
const resumeExecution = { request_id: 'resumed', original_request_id: 'original', agent_name: 'chat',
    metadata: { resume_checkpoint_id: 'cp' }, resume_step_numbering: { checkpoint_id: 'cp' },
    hitl_lifecycle: { is_resume: true, checkpoint_id: 'cp', initial_request_id: 'original', current_request_id: 'resumed' } };
const origin = { request_id: 'original', original_request_id: 'original', agent_name: 'chat', interrupted: true, checkpoint: { checkpoint_id: 'cp' },
    skills: { projections: [originalPlan] } };
const resumeSkills = { activations: records.activations, projections: [originalPlan, onResume, resumedSynthesis] };
const finalCall = { type: 'synthesis_streaming', phase_number: 1 };
const placeResume = (execution = resumeExecution, source = origin, skills = resumeSkills) =>
    projectSkillInjections(skills, [finalCall], new Map(), { execution, source });
const placedResume = placeResume();
assert.equal(skillResumeSourceRequestID(resumeExecution), 'original');
const suspendedAgain = { ...resumeExecution, interrupted: true, hitl_lifecycle: { ...resumeExecution.hitl_lifecycle, checkpoint_id: 'next-cp', snapshot_checkpoint: { checkpoint_id: 'next-cp' } } };
assert.equal(skillResumeSourceRequestID(suspendedAgain), 'original', 'a later interruption does not replace the recorded incoming resume');
assert.equal(placeResume(suspendedAgain).contextual.length, 2);
assert.equal(placeResume(resumeExecution, { ...origin, checkpoint: { checkpoint_id: 'earlier-cp' } }).contextual.length, 1,
    'a family root cannot prove that an older resume projection belongs to this checkpoint');
assert.equal(placeResume(resumeExecution, { ...origin, checkpoint: undefined }).contextual.length, 1,
    'missing checkpoint evidence does not imply current resume placement');
assert.equal(skillResumeSourceRequestID({ ...suspendedAgain, hitl_lifecycle: { ...suspendedAgain.hitl_lifecycle, snapshot_checkpoint: null } }), '');
assert.equal(skillResumeSourceRequestID({ ...resumeExecution, metadata: { resume_checkpoint_id: {} } }), '');
assert.deepEqual(placedResume.contextual.map(n => [n.boundary, n.placementKind, n.placementUnknown]),
    [['initial_planning', 'inherited', false], ['resume', 'resume', false]]);
assert.equal(placedResume.unplaced.length, 0);
assert.equal(placedResume.beforeCall.get(finalCall)[0].boundary, 'synthesis');
assert.match(placedResume.contextual[0].label, /Inherited planning skills/);
assert.match(placedResume.contextual[1].label, /Skills applied on resume/);
assert.match(renderSkillInjectionSummary(placedResume.contextual[0]), /Inherited/);
assert.match(renderSkillInjectionSummary(placedResume.contextual[0]), /Carried from the original interrupted execution/);
assert.match(renderSkillInjectionSummary(placedResume.contextual[1]), /Applied/);
assert.doesNotMatch(renderSkillInjectionSummary(placedResume.contextual[1]), /unconfirmed/);
for (const badSource of [null, { ...origin, request_id: 'wrong' }, { ...origin, agent_name: 'other' },
    { ...origin, interrupted: false }, { ...origin, original_request_id: 'other-family' },
    { ...origin, skills: { projections: [{ ...originalPlan, total_tokens: 10 }] } }]) {
    assert.equal(placeResume(resumeExecution, badSource).contextual.length, 0);
}
for (const badExecution of [{ ...resumeExecution, hitl_lifecycle: null },
    { ...resumeExecution, metadata: { resume_checkpoint_id: 'wrong' } },
    { ...resumeExecution, resume_step_numbering: { checkpoint_id: 'wrong' } },
    { ...resumeExecution, hitl_lifecycle: { ...resumeExecution.hitl_lifecycle, current_request_id: 'other' } },
    { ...resumeExecution, agent_name: '' }]) {
    assert.equal(placeResume(badExecution).contextual.length, 0);
}
const reorderedSource = { ...origin, skills: { projections: [Object.fromEntries(Object.entries(originalPlan).reverse())] } };
assert.equal(placeResume(resumeExecution, reorderedSource).contextual.length, 2, 'object property order is irrelevant');
const altered = { ...originalPlan, skill_refs: [ref('investigation', 'sha256:different')] };
assert.equal(placeResume(resumeExecution, origin, { projections: [altered, onResume] }).contextual.length, 0, 'exact immutable projection must match');
assert.equal(placeResume(resumeExecution, origin, { projections: [originalPlan, { ...onResume, sequence: 1 }] }).contextual.length, 1, 'resume must append a new observation');
assert.equal(placeResume(resumeExecution, origin, { projections: [originalPlan, onResume, { ...onResume }] }).contextual.length, 1, 'duplicate resume observations remain ambiguous');
const emptyOrigin = { ...origin, skills: { projections: [] } };
assert.equal(placeResume(resumeExecution, emptyOrigin, { projections: [{ ...onResume, sequence: 1 }] }).contextual[0].placementKind, 'resume');
const failed = projectSkillInjections({ projections: [projection('initial_planning', 1, { outcome: 'failed' })] }, [plan]);
assert.equal(failed.beforeCall.size, 0);
assert.equal(failed.unplaced[0].injectionState, 'failed');
assert.match(renderSkillInjectionSummary(failed.unplaced[0]), /Failed/);
const empty = projectSkillInjections({ projections: [projection('initial_planning', 1, { skill_refs: [], total_tokens: 0 })] }, [plan]).beforeCall.get(plan)[0];
assert.equal(empty.injectionState, 'empty');
assert.equal(empty.label, '📚 No skills injected\nPlanning');
const onlyActivation = projectSkillInjections({ activations: [activation(ref())] }, [plan]);
assert.equal(onlyActivation.beforeCall.size, 0);
const refused = projectSkillInjections({ activations: [{ ...activation(ref(), 'explicit', 'trusted'), admission: 'failed' }] }, [plan]);
assert.equal(refused.unplaced[0].activationKind, 'explicit');
assert.equal(refused.unplaced[0].injectionState, 'activation_only');
assert.match(renderSkillInjectionSummary(onlyActivation.unplaced[0]), /No prompt injection recorded/);
assert.match(renderSkillInjectionSummary(onlyActivation.unplaced[0]), /Unconfirmed/);
assert.match(renderSkillInjectionSummary(resumed.unplaced[0]), /Prompt consumer unconfirmed/);
assert.equal(projectSkillInjections({ candidates: [{ resolved: ref(), activation: 'always' }] }, [plan]).unplaced.length, 0, 'pinning alone is not injection evidence');
assert.equal(projectSkillInjections(null, []).beforeCall.size, 0);
assert.equal(projectSkillInjections({ projections: [null] }, []).unplaced.length, 0);

const maliciousRef = ref('<img src=x onerror=alert(1)>');
const malicious = projectSkillInjections({ activations: [activation(maliciousRef, 'auto', '<script>bad()</script>')], projections: [projection('initial_planning', 1, { skill_refs: [maliciousRef] })] }, [plan]).beforeCall.get(plan)[0];
const html = renderSkillInjectionSummary(malicious);
assert.doesNotMatch(html, /<img|<script>/);
assert.match(html, /&lt;img/);
const actualMix = projectSkillInjections({
    activations: [activation(ref('review'), 'auto', 'default_ai'), activation(ref('safety'))],
    projections: [projection('resume', 1, { prompt_kind: 'resume', total_tokens: 1326,
        skill_refs: [ref('review'), ref('safety')], resource_refs: [{skill: ref('review'), name: 'checklist'}] })],
}, []).unplaced[0];
const mixedHTML = renderSkillInjectionSummary(actualMix);
for (const text of ['review · v1', 'safety · v1', 'AI-selected', 'Always enabled', '1,326 tokens']) assert.ok(mixedHTML.includes(text));
assert.match(mixedHTML, /<dt>Resource<\/dt>\s*<dd class="dag-skill-popup-value">checklist<\/dd>\s*<\/div>\s*<div>\s*<dt>Estimated skill context<\/dt>/);
assert.equal((mixedHTML.match(/dag-step-status /g) || []).length, 1);
const missingTokens = renderSkillInjectionSummary({ ...actualMix, record: { ...actualMix.record, total_tokens: undefined } });
assert.doesNotMatch(missingTokens, /Estimated skill context/);
const duplicateNames = renderSkillInjectionSummary({ ...actualMix, skillRefs: [ref('same'), { ...ref('same'), ref: {namespace:'other', name:'same'} }] });
assert.match(duplicateNames, /review\/same/); assert.match(duplicateNames, /other\/same/);
const resourceLimit = renderSkillInjectionSummary({ ...actualMix, resourceRefs: Array.from({length:5}, (_,i)=>({name:`resource-${i}`})) });
assert.match(resourceLimit, /resource-1/); assert.match(resourceLimit, /\+3 more/); assert.doesNotMatch(resourceLimit, /resource-2/);
const failedActivation = renderSkillInjectionSummary({ ...refused.unplaced[0], record: { ...refused.unplaced[0].record, reason: '<img src=x onerror=alert(1)>' + 'x'.repeat(200) } });
assert.match(failedActivation, /<dt>Recorded reason<\/dt><dd[^>]*>&lt;img/); assert.doesNotMatch(failedActivation, /<img|x{161}/);
assert.match(failedActivation, /…/);
assert.doesNotMatch(renderSkillInjectionSummary({ ...actualMix, activation: [] }), /AI-selected|Always enabled/);
console.log('skill-injections.test.mjs: lifecycle placement, activation modes, resources, failures, ambiguity and escaping passed');
