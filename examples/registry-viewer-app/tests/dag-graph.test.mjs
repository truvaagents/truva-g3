// DAG renderer boundary tests.
//
// Run: node tests/dag-graph.test.mjs

import {
    assignAfterPlanningHooksToPhases,
    assignSkillCallsToConsumers,
    buildObservedPhases,
    buildExecutionHierarchy,
    createExecutionLineageLoader,
    executionLineageSummary,
    executionDisplayStepNumber,
    executionDisplayStepLabel,
    executionStepNumberingNote,
    filterInteractionsWithRenderedParent,
    filterRenderableEdges,
    findDelegatedExecutions,
    hasVisibleRelationOwner,
    hitlContinuationStepOffset,
    isAgentInvocation,
    isPostExecutionHook,
    isPreExecutionHook,
    pipelineHookHasDetailedInteractions,
    pipelineHookConsequence,
    projectPipelineHookWrappers,
    unplacedPipelineHooks,
    validExecutionLineageResponse,
} from '../static/js/utils/dag-graph.js';

let failed = 0;

function test(name, fn) {
    try {
        fn();
        console.log(`  ✓ ${name}`);
    } catch (error) {
        failed += 1;
        console.error(`  ✗ ${name}`);
        console.error(`    ${error.message}`);
    }
}

function assertDeepEqual(actual, expected, message) {
    const actualJSON = JSON.stringify(actual);
    const expectedJSON = JSON.stringify(expected);
    if (actualJSON !== expectedJSON) {
        throw new Error(`${message || 'expected equality'} — got ${actualJSON}, want ${expectedJSON}`);
    }
}

console.log('dag-graph.test.mjs');

const skillCall = (type, phase_number, second, extra = {}) => ({
    type, phase_number, timestamp: new Date(Date.UTC(2026, 10, 7, 12, 0, second)).toISOString(), duration_ms: 100,
    ...extra,
});

test('skill selectors precede the next observed planning or synthesis consumer in their phase', () => {
    const activation = skillCall('skill_activation_selection', 0, 1);
    const initialResources = skillCall('skill_resource_selection', 0, 2);
    const initialPlan = skillCall('plan_generation', undefined, 3);
    const continuedResources = skillCall('skill_resource_selection', 7, 10);
    const finalPlan = skillCall('continuation_plan_generation', 7, 11);
    const synthesisResources = skillCall('skill_resource_selection', 7, 20);
    const synthesis = skillCall('synthesis', undefined, 21);
    const interactions = [synthesisResources, finalPlan, initialPlan, activation, synthesis, initialResources, continuedResources];
    const original = JSON.stringify(interactions);
    const placements = assignSkillCallsToConsumers(interactions, [initialPlan, finalPlan, synthesis], new Map([[synthesis, 7]]));
    assertDeepEqual(placements.beforeCall.get(initialPlan).map(call => call === activation || call === initialResources), [true, true]);
    assertDeepEqual(placements.beforeCall.get(initialPlan).map(call => call.type), ['skill_activation_selection', 'skill_resource_selection']);
    assertDeepEqual(placements.beforeCall.get(finalPlan)[0] === continuedResources, true);
    assertDeepEqual(placements.beforeCall.get(synthesis)[0] === synthesisResources, true);
    assertDeepEqual(placements.unplacedCalls, []);
    assertDeepEqual(JSON.stringify(interactions), original, 'placement preserves original records and array order');
});

test('recorded selector failures and retries remain separate original records', () => {
    const failedSelection = skillCall('skill_resource_selection', 2, 1, { success: false, error: 'timeout' });
    const retry = skillCall('skill_resource_selection', 2, 2, { success: true });
    const plan = skillCall('continuation_plan_generation', 2, 3);
    const placements = assignSkillCallsToConsumers([retry, failedSelection, plan], [plan]);
    const calls = placements.beforeCall.get(plan);
    assertDeepEqual(calls.length, 2);
    assertDeepEqual(calls[0] === failedSelection && calls[1] === retry, true);
    assertDeepEqual(placements.unplacedCalls, []);
});

test('selectors attach to their exact subsequent regeneration consumer', () => {
    const firstSelector = skillCall('skill_resource_selection', 3, 1);
    const firstPlan = skillCall('continuation_plan_generation', 3, 2);
    const retrySelector = skillCall('skill_resource_selection', 3, 3);
    const regeneratedPlan = skillCall('continuation_plan_regeneration', 3, 4);
    const placements = assignSkillCallsToConsumers([firstPlan, retrySelector, regeneratedPlan, firstSelector], [regeneratedPlan, firstPlan]);
    assertDeepEqual(placements.beforeCall.get(firstPlan)[0] === firstSelector, true);
    assertDeepEqual(placements.beforeCall.get(regeneratedPlan)[0] === retrySelector, true);
});

test('selectors without usable timing, phase or a recorded downstream consumer stay unplaced', () => {
    const plan = skillCall('plan_generation', 1, 5);
    const calls = [
        skillCall('skill_resource_selection', 1, 1, { timestamp: undefined }),
        skillCall('skill_resource_selection', 1, 1, { timestamp: 'not a date' }),
        skillCall('skill_resource_selection', 1, 1, { timestamp: '0001-01-01T00:00:00Z' }),
        skillCall('skill_resource_selection', -1, 1),
        skillCall('skill_resource_selection', 1, 1, { duration_ms: -1 }),
        skillCall('skill_resource_selection', 1, 6),
    ];
    const placements = assignSkillCallsToConsumers(calls, [plan]);
    assertDeepEqual(placements.beforeCall.size, 0);
    assertDeepEqual(placements.unplacedCalls.length, calls.length);
    assertDeepEqual(assignSkillCallsToConsumers(calls, []).unplacedCalls.length, calls.length, 'zero-plan failures do not invent a planning call');
});

test('ambiguous consumer timestamps and phase mismatches do not create skill edges', () => {
    const selection = skillCall('skill_activation_selection', 2, 1);
    const nextPhase = skillCall('continuation_plan_generation', 3, 2);
    const laterMatchingPhase = skillCall('continuation_plan_regeneration', 2, 3);
    const unknownTiming = skillCall('continuation_plan_generation', 2, 4, { timestamp: undefined });
    const tiedConsumer = skillCall('continuation_plan_regeneration', 2, 3);
    for (const consumers of [[nextPhase, laterMatchingPhase], [unknownTiming, laterMatchingPhase], [laterMatchingPhase, tiedConsumer]]) {
        const placements = assignSkillCallsToConsumers([selection], consumers);
        assertDeepEqual(placements.beforeCall.size, 0);
        assertDeepEqual(placements.unplacedCalls[0] === selection, true);
    }
});

test('overlapping selectors and consumer calls remain visible without invented serial order', () => {
    const plan = skillCall('plan_generation', 1, 10);
    const longSelection = skillCall('skill_activation_selection', 1, 1, { duration_ms: 5000 });
    const second = skillCall('skill_resource_selection', 1, 2);
    const third = skillCall('skill_resource_selection', 1, 3);
    const placements = assignSkillCallsToConsumers([longSelection, second, third], [plan]);
    assertDeepEqual(placements.beforeCall.size, 0);
    assertDeepEqual(placements.unplacedCalls.length, 3, 'a long interval also overlaps nonadjacent selections');
    const startsWithPlan = skillCall('skill_resource_selection', 1, 10);
    const spansPlan = skillCall('skill_resource_selection', 1, 9, { duration_ms: 2000 });
    for (const call of [startsWithPlan, spansPlan]) {
        assertDeepEqual(assignSkillCallsToConsumers([call], [plan]).unplacedCalls[0] === call, true);
    }
});

test('synthesis phase mapping fills omission without overriding explicit recorded phase', () => {
    const selection = skillCall('skill_resource_selection', 7, 1);
    const synthesis = skillCall('synthesis', undefined, 2);
    assertDeepEqual(assignSkillCallsToConsumers([selection], [synthesis]).unplacedCalls[0] === selection, true);
    assertDeepEqual(assignSkillCallsToConsumers([selection], [synthesis], new Map([[synthesis, 7]])).beforeCall.get(synthesis)[0] === selection, true);
    const explicit = skillCall('synthesis', 7, 2);
    assertDeepEqual(assignSkillCallsToConsumers([selection], [explicit], new Map([[explicit, 8]])).beforeCall.get(explicit)[0] === selection, true);
});

test('selectors do not move past intervening capability execution', () => {
    const selection = skillCall('skill_resource_selection', 1, 1);
    const synthesis = skillCall('synthesis', 1, 10);
    const steps = [{ start_time: new Date(Date.UTC(2026, 10, 7, 12, 0, 3)).toISOString(), end_time: new Date(Date.UTC(2026, 10, 7, 12, 0, 8)).toISOString() }];
    const p = assignSkillCallsToConsumers([selection], [synthesis], new Map(), steps);
    assertDeepEqual(p.beforeCall.size, 0);
    assertDeepEqual(p.unplacedCalls[0] === selection, true);
    const afterSteps = skillCall('skill_resource_selection', 1, 9);
    assertDeepEqual(assignSkillCallsToConsumers([afterSteps], [synthesis], new Map(), steps).beforeCall.get(synthesis)[0] === afterSteps, true);
});

test('explicit parents preserve three levels and concurrent reviewers without requiring root results', () => {
    const records = [
        { request_id: 'root', lifecycle: { state: 'failed' }, step_count: 0 },
        { request_id: 'translator', original_request_id: 'root', parent_request_id: 'root', parent_step_id: 'step-1' },
        { request_id: 'review-b', original_request_id: 'root', parent_request_id: 'translator', parent_step_id: 'step-18' },
        { request_id: 'review-a', original_request_id: 'root', parent_request_id: 'translator', parent_step_id: 'step-17' },
    ];
    const hierarchy = buildExecutionHierarchy(records);
    assertDeepEqual(hierarchy.ordered.map(entry => [entry.execution.request_id, entry.depth]), [
        ['root', 0], ['translator', 1], ['review-a', 2], ['review-b', 2],
    ]);
    assertDeepEqual(records[0].lifecycle.state, 'failed', 'children do not relabel a failed parent');
    assertDeepEqual(hierarchy.byRequest.size, 4);
});

test('verified HITL continuation inherits depth without adding a delegation edge', () => {
    const root = { request_id: 'root', original_request_id: 'root', agent_name: 'chat', interrupted: true, hitl_checkpoint_id: 'approval' };
    const resumed = { request_id: 'resumed', original_request_id: 'root', agent_name: 'chat', metadata: { resume_checkpoint_id: 'approval' } };
    const child = { request_id: 'reviewer', original_request_id: 'root', parent_request_id: 'resumed' };
    const hierarchy = buildExecutionHierarchy([resumed, child, root]);
    assertDeepEqual(hierarchy.ordered.map(e => [e.execution.request_id, e.depth, e.depthKnown]), [
        ['root', 0, true], ['resumed', 0, true], ['reviewer', 1, true],
    ]);
    assertDeepEqual(hierarchy.childrenByRequest.has('root'), false, 'resume is not another invocation');
    assertDeepEqual(hierarchy.byRequest.get('resumed').parent_request_id, undefined, 'stored history is unchanged');
    assertDeepEqual(executionLineageSummary(root).hitl_checkpoint_id, 'approval');

    for (const records of [
        [resumed, child],
        [{ ...root, hitl_checkpoint_id: 'other' }, resumed, child],
        [{ ...root, agent_name: 'other' }, resumed, child],
        [{ ...root, interrupted: false }, resumed, child],
        [root, { ...resumed, original_request_id: 'other' }, { ...child, original_request_id: 'other' }],
        [root, { ...root, request_id: 'ambiguous' }, resumed, child],
    ]) {
        const entries = buildExecutionHierarchy(records).ordered;
        assertDeepEqual(entries.find(e => e.execution.request_id === 'resumed').depthKnown, false);
        assertDeepEqual(entries.find(e => e.execution.request_id === 'reviewer').depthKnown, false);
    }

    const nested = buildExecutionHierarchy([
        { request_id: 'top', original_request_id: 'top' },
        { ...root, original_request_id: 'top', parent_request_id: 'top' },
        { ...resumed, original_request_id: 'top' },
        { ...child, original_request_id: 'top' },
    ]);
    assertDeepEqual(nested.ordered.map(e => [e.depth, e.depthKnown, e.branchRoot]), [
        [0, true, true], [1, true, false], [1, true, true], [2, true, false],
    ]);
});

test('six-execution failed-root fixture and resumed child preserve recorded links without fabricated steps', () => {
    const records = [
        { request_id: 'review-a', parent_request_id: 'child-a', parent_step_id: 'step-1' },
        { request_id: 'review-b', parent_request_id: 'child-b', parent_step_id: 'step-1' },
        { request_id: 'child-c', parent_request_id: 'failed-root', parent_step_id: 'step-3', metadata: { resume_checkpoint_id: 'checkpoint' } },
        { request_id: 'child-a', parent_request_id: 'failed-root', parent_step_id: 'step-1' },
        { request_id: 'child-b', parent_request_id: 'failed-root', parent_step_id: 'step-2' },
        { request_id: 'failed-root', step_count: 0, lifecycle: { state: 'failed' } },
    ];
    const hierarchy = buildExecutionHierarchy(records);
    assertDeepEqual(hierarchy.ordered.map(entry => [entry.execution.request_id, entry.depth]), [
        ['failed-root', 0], ['child-a', 1], ['review-a', 2], ['child-b', 1], ['review-b', 2], ['child-c', 1],
    ]);
    assertDeepEqual(hierarchy.byRequest.get('failed-root').step_count, 0);
    assertDeepEqual(hierarchy.byRequest.get('child-c').metadata.resume_checkpoint_id, 'checkpoint');
});

test('contradictory roots and a step without a parent are unresolved while cross-conversation parents remain valid', () => {
    const hierarchy = buildExecutionHierarchy([
        { request_id: 'root', original_request_id: 'root', conversation_id: 'a' },
        { request_id: 'valid', original_request_id: 'root', parent_request_id: 'root', conversation_id: 'b' },
        { request_id: 'conflict', original_request_id: 'other', parent_request_id: 'root' },
        { request_id: 'step-only', parent_step_id: 'step-1' },
    ]);
    assertDeepEqual(hierarchy.childrenByRequest.get('root').map(item => item.request_id), ['valid']);
    assertDeepEqual(hierarchy.ordered.find(entry => entry.execution.request_id === 'conflict').reason, 'root_conflict');
    assertDeepEqual(hierarchy.ordered.find(entry => entry.execution.request_id === 'step-only').reason, 'parent_request_missing');
});

test('same-step children require both the parent execution and its exact step identity', () => {
    const records = [
        { request_id: 'a', parent_request_id: 'root', parent_step_id: 'step-1' },
        { request_id: 'b', parent_request_id: 'root', parent_step_id: 'step-1' },
        { request_id: 'c', parent_request_id: 'other', parent_step_id: 'step-1' },
        { request_id: 'd', parent_request_id: 'root' },
    ];
    assertDeepEqual(findDelegatedExecutions(records, 'root', 'step-1').map(item => item.request_id), ['a', 'b']);
    assertDeepEqual(findDelegatedExecutions(records, '', 'step-1'), []);
    assertDeepEqual(findDelegatedExecutions(records, 'root', ''), []);
});

test('absolute depth requires a recorded root and stays unknown through incomplete ancestry', () => {
    const known = buildExecutionHierarchy([
        { request_id: 'root', original_request_id: 'root' },
        { request_id: 'child', original_request_id: 'root', parent_request_id: 'root' },
        { request_id: 'grandchild', original_request_id: 'root', parent_request_id: 'child' },
        { request_id: 'great-grandchild', original_request_id: 'root', parent_request_id: 'grandchild' },
        { request_id: 'level-four', original_request_id: 'root', parent_request_id: 'great-grandchild' },
    ]);
    assertDeepEqual(known.ordered.map(entry => [entry.depth, entry.depthKnown]), [[0, true], [1, true], [2, true], [3, true], [4, true]]);

    for (const ancestor of [
        { request_id: 'partial', original_request_id: 'expired-root', parent_request_id: 'expired-parent' },
        { request_id: 'partial', original_request_id: 'legacy-root' },
        { request_id: 'partial' },
    ]) {
        const records = [ancestor, { request_id: 'descendant', parent_request_id: 'partial' }, { request_id: 'deep-descendant', parent_request_id: 'descendant' }];
        const hierarchy = buildExecutionHierarchy(records);
        assertDeepEqual(hierarchy.ordered.map(entry => entry.depthKnown), [false, false, false], 'an incomplete prefix affects the whole visible branch');
        assertDeepEqual(hierarchy.ordered.map(entry => entry.depth), [0, 1, 2], 'known relative edges remain navigable');
        assertDeepEqual(new Set(hierarchy.ordered.map(entry => entry.execution.request_id)).size, 3);
    }
});

test('snapshot ordering is deterministic, missing times last, latest revisions win without mutating inputs', () => {
    const records = [
        { request_id: 'root' },
        { request_id: 'b', parent_request_id: 'root', created_at: '2026-11-01T14:00:00Z', record_revision: 2 },
        { request_id: 'a', parent_request_id: 'root', created_at: '2026-11-01T14:00:00Z' },
        { request_id: 'b', parent_request_id: 'root', created_at: '2026-11-01T15:00:00Z', record_revision: 1 },
        { request_id: 'z', parent_request_id: 'root', created_at: 'invalid' },
        { request_id: 'y', parent_request_id: 'root' },
        { request_id: 'go-zero', parent_request_id: 'root', created_at: '0001-01-01T00:00:00Z' },
    ];
    const before = JSON.stringify(records);
    assertDeepEqual(buildExecutionHierarchy(records).ordered.map(entry => entry.execution.request_id), ['root', 'a', 'b', 'go-zero', 'y', 'z']);
    assertDeepEqual(JSON.stringify(records), before);
    const later = [...records, { request_id: 'a', parent_request_id: 'root', record_revision: 3, created_at: '2026-11-01T16:00:00Z' }];
    assertDeepEqual(buildExecutionHierarchy(later).ordered.map(entry => entry.execution.request_id), ['root', 'b', 'a', 'go-zero', 'y', 'z']);
});

test('legacy, self links, cycles, expired and unknown parents remain visible exactly once', () => {
    const records = [
        { request_id: 'root', trace_id: 'shared' },
        { request_id: 'legacy', original_request_id: 'root', trace_id: 'shared' },
        { request_id: 'self', parent_request_id: 'self' },
        { request_id: 'cycle-a', parent_request_id: 'cycle-b' },
        { request_id: 'cycle-b', parent_request_id: 'cycle-a' },
        { request_id: 'after-cycle', parent_request_id: 'cycle-a' },
        { request_id: 'expired', parent_request_id: 'gone' },
        { request_id: 'unknown', parent_request_id: 'outside-page' },
    ];
    const hierarchy = buildExecutionHierarchy(records, { parent_lookups: [
        { request_id: 'expired', parent_request_id: 'gone', status: 'unavailable' },
    ] });
    assertDeepEqual(hierarchy.ordered.length, records.length);
    assertDeepEqual(new Set(hierarchy.ordered.map(entry => entry.execution.request_id)).size, records.length);
    assertDeepEqual(hierarchy.legacy.map(item => item.request_id), ['legacy']);
    assertDeepEqual(hierarchy.ordered.find(entry => entry.execution.request_id === 'expired').reason, 'parent_unavailable');
    assertDeepEqual(hierarchy.ordered.find(entry => entry.execution.request_id === 'unknown').reason, 'parent_unknown');
    assertDeepEqual(hierarchy.ordered.filter(entry => entry.reason === 'cycle').length, 3);
    assertDeepEqual(hierarchy.childrenByRequest.has('root'), false, 'root and trace alone create no edges');
});

test('deep hierarchy traversal remains iterative and cross-conversation identity is left unchanged', () => {
    const records = Array.from({ length: 12000 }, (_, index) => ({
        request_id: `r-${index}`, parent_request_id: index ? `r-${index - 1}` : '',
        conversation_id: index % 2 ? 'other' : 'current',
    }));
    const hierarchy = buildExecutionHierarchy(records);
    assertDeepEqual(hierarchy.ordered.length, records.length);
    assertDeepEqual(hierarchy.ordered.at(-1).depth, records.length - 1);
    assertDeepEqual(hierarchy.byRequest.get('r-1').conversation_id, 'other');
});

test('summary cache omits raw/LLM payloads and old-backend raw fallback is rejected', () => {
    const raw = { request_id: 'child', parent_request_id: 'parent', llm_interactions: [{ prompt: 'private' }],
        result: { steps: [] }, plan: { steps: [] }, metadata: { resume_checkpoint_id: 'checkpoint', secret: 'unused' } };
    assertDeepEqual(executionLineageSummary(raw), {
        request_id: 'child', parent_request_id: 'parent', metadata: { resume_checkpoint_id: 'checkpoint' },
    });
    assertDeepEqual(validExecutionLineageResponse(raw, 'child'), false);
    assertDeepEqual(validExecutionLineageResponse({ request_id: 'child', executions: [], partial: false, index_incomplete: false }, 'child'), false);
});

test('agent invocation styling uses registered type and capability, not a name heuristic', () => {
    const services = [
        { name: 'reviewer', type: 'agent', capabilities: [{ name: 'review' }] },
        { name: 'pretend-agent', type: 'tool', capabilities: [{ name: 'inspect' }] },
    ];
    assertDeepEqual(isAgentInvocation('reviewer', 'review', services), true);
    assertDeepEqual(isAgentInvocation('reviewer', 'other', services), false);
    assertDeepEqual(isAgentInvocation('pretend-agent', 'inspect', services), false);
    assertDeepEqual(isAgentInvocation('missing-agent', 'review', services), false);
});

test('agent invocation replicas must agree and unavailable metadata stays unclassified', () => {
    const agent = { name: 'reviewer', type: 'agent', capabilities: [{ name: 'review' }] };
    assertDeepEqual(isAgentInvocation('reviewer', 'review', [agent, { ...agent }]), true);
    assertDeepEqual(isAgentInvocation('reviewer', 'review', [agent, { ...agent, type: 'tool' }]), false);
    assertDeepEqual(isAgentInvocation('reviewer', 'review', [agent, { ...agent, type: 'unknown' }]), false);
    assertDeepEqual(isAgentInvocation('', 'review', [agent]), false);
    assertDeepEqual(isAgentInvocation('reviewer', '', [agent]), false);
    assertDeepEqual(isAgentInvocation('reviewer', 'review', null), false);
    assertDeepEqual(isAgentInvocation('reviewer', 'review'), false);
});

test('omits a HITL resume provenance edge whose parent step is outside the graph', () => {
    const nodes = [
        { data: { id: 'step-10-governed-execute' } },
        { data: { id: 'step-10-governed-verify' } },
        { data: { id: 'step-10-governed-notify' } },
    ];
    const validDependency = {
        data: {
            source: 'step-10-governed-execute',
            target: 'step-10-governed-verify',
            edgeType: 'dependency',
        },
    };
    const crossExecutionProvenance = {
        data: {
            source: 'step-10',
            target: 'step-10-governed-execute',
            edgeType: 'implicit_dependency',
        },
    };

    const result = filterRenderableEdges(
        nodes,
        [validDependency, crossExecutionProvenance]
    );

    assertDeepEqual(result.renderable, [validDependency]);
    assertDeepEqual(result.omitted, [crossExecutionProvenance]);
});

test('preserves edges when both endpoints are rendered', () => {
    const nodes = [
        { data: { id: 'a' } },
        { data: { id: 'b' } },
    ];
    const edge = { data: { source: 'a', target: 'b' } };

    const result = filterRenderableEdges(nodes, [edge]);

    assertDeepEqual(result.renderable, [edge]);
    assertDeepEqual(result.omitted, []);
});

test('omits carried step-scoped LLM calls whose parent belongs to another execution', () => {
    const interactions = [
        { type: 'micro_resolution', step_id: 'step-10-governed-notify' },
        { type: 'result_distillation', step_id: 'step-4' },
        { type: 'synthesis' },
    ];

    const result = filterInteractionsWithRenderedParent(
        interactions,
        new Set([
            'step-10-governed-execute',
            'step-10-governed-verify',
            'step-10-governed-notify',
        ])
    );

    assertDeepEqual(result, [interactions[0]]);
});

test('renders a relationship branch only when the owner is visible', () => {
    assertDeepEqual(hasVisibleRelationOwner({}, false), true);
    assertDeepEqual(
        hasVisibleRelationOwner({ relation_status: 'owner_unavailable' }, true),
        false
    );
    assertDeepEqual(
        hasVisibleRelationOwner({ relation_status: 'owner_unknown' }, true),
        false
    );
    assertDeepEqual(hasVisibleRelationOwner({}, true), false);
});

test('uses unique numbers when normal-execution step IDs share a numeric prefix', () => {
    const steps = [
        { step_id: 'step-10-governed-execute' },
        { step_id: 'step-10-governed-verify' },
        { step_id: 'step-10-governed-notify' },
    ];

    assertDeepEqual(
        steps.map((_, index) => executionDisplayStepNumber(index, {})),
        [1, 2, 3]
    );
    assertDeepEqual(executionDisplayStepNumber(-1, {}), null);
});

test('continues HITL resume numbering after distinct completed steps', () => {
    const execution = {
        hitl_lifecycle: {
            is_resume: true,
            current_checkpoint: {
                completed_steps: [
                    { step_id: 'step-1' },
                    { step_id: 'step-2' },
                    { step_id: 'step-2' },
                    { step_id: 'step-3' },
                ],
            },
        },
    };

    assertDeepEqual(hitlContinuationStepOffset(execution), 3);
    assertDeepEqual(
        [0, 1, 2].map(index => executionDisplayStepNumber(index, execution)),
        [4, 5, 6]
    );
});

test('resumed plan does not count its restored completed steps twice', () => {
    const steps = ['step-a', 'step-b', 'step-c'].map(step_id => ({ step_id }));
    for (const execution of [
        { plan: { steps }, resume_step_numbering: { checkpoint_id: 'cp-origin', completed_step_count: 1, display_step_offset: 0 } },
        { plan: { steps }, hitl_lifecycle: { is_resume: true, current_checkpoint: { completed_steps: [{ step_id: 'step-a' }, { step_id: 'step-a' }] } } },
    ]) {
        assertDeepEqual(hitlContinuationStepOffset(execution), 0);
        assertDeepEqual(steps.map((_, index) => executionDisplayStepNumber(index, execution)), [1, 2, 3]);
    }
});

test('completed steps absent from displayed phases still precede resume numbering', () => {
    const execution = {
        phase_plans: [{ steps: [{ step_id: 'step-a' }, { step_id: 'step-b' }] }, { steps: [{ step_id: 'step-c' }] }],
        hitl_lifecycle: { is_resume: true, current_checkpoint: { completed_steps: [{ step_id: 'earlier-phase' }, { step_id: 'step-a' }, { step_id: 'step-a' }] } },
    };
    assertDeepEqual(hitlContinuationStepOffset(execution), 1);
    assertDeepEqual([0, 1, 2].map(index => executionDisplayStepNumber(index, execution)), [2, 3, 4]);
});

test('lazy resume numbering distinguishes unknown offset from an observed zero', () => {
    for (const execution of [
        { resume_step_numbering: { checkpoint_id: 'cp-origin', completed_step_count: null } },
        { resume_step_numbering: { checkpoint_id: 'cp-origin', completed_step_count: -1 } },
        { resume_step_numbering: { checkpoint_id: 'cp-origin', completed_step_count: '3' } },
        { resume_step_numbering: { checkpoint_id: 'cp-origin', completed_step_count: Number.MAX_SAFE_INTEGER + 1 } },
        { resume_step_numbering: { checkpoint_id: 'cp-origin', completed_step_count: 3, display_step_offset: null } },
        { resume_step_numbering: { checkpoint_id: 'cp-origin', completed_step_count: 3, display_step_offset: -1 } },
        { resume_step_numbering: { checkpoint_id: 'cp-origin', completed_step_count: 3, display_step_offset: 4 } },
        { plan: { steps: [{ step_id: 'step-a' }] }, resume_step_numbering: { checkpoint_id: 'cp-origin', completed_step_count: 1 } },
        { hitl_lifecycle: { is_resume: true } },
        { metadata: { resume_checkpoint_id: 'cp-origin' } },
    ]) {
        assertDeepEqual(hitlContinuationStepOffset(execution), null);
        assertDeepEqual(executionDisplayStepNumber(0, execution), 1);
        assertDeepEqual(executionDisplayStepLabel(0, execution), 'Resume step 1');
        assertDeepEqual(executionStepNumberingNote(execution).includes('within this execution'), true);
    }
    for (const [count, expected] of [[0, 'Step 1'], [3, 'Step 4']]) {
        const execution = { resume_step_numbering: { checkpoint_id: 'cp-origin', completed_step_count: count, source: 'agent_checkpoint_api' } };
        assertDeepEqual(hitlContinuationStepOffset(execution), count);
        assertDeepEqual(executionDisplayStepLabel(0, execution), expected);
        assertDeepEqual(executionStepNumberingNote(execution), '');
    }
    assertDeepEqual(executionDisplayStepLabel(0, {}), 'Step 1');
    assertDeepEqual(executionStepNumberingNote({}), '');
    assertDeepEqual(executionDisplayStepLabel(-1, {}), '');
});

test('classifies stored hooks into pre- and post-execution stages', () => {
    assertDeepEqual(isPreExecutionHook({ phase: 'before_planning' }), true);
    assertDeepEqual(isPreExecutionHook({ phase: 'after_planning' }), true);
    assertDeepEqual(isPostExecutionHook({ phase: 'after_execution' }), true);
    assertDeepEqual(isPostExecutionHook({ phase: 'after_synthesis' }), true);
    assertDeepEqual(isPostExecutionHook({ phase: 'after_planning' }), false);
});

test('suppresses only stored hook wrappers with richer Full Flow interaction nodes', () => {
    const interactions = [
        { type: 'user_memory_recall_identity' },
        { type: 'user_memory_extraction' },
    ];

    assertDeepEqual(
        pipelineHookHasDetailedInteractions(
            { hook_name: 'user-memory-enrichment', phase: 'before_planning' },
            interactions
        ),
        true
    );
    assertDeepEqual(
        pipelineHookHasDetailedInteractions(
            { hook_name: 'governed-order-response' },
            interactions
        ),
        false
    );
});

test('stored decisions distinguish failure, continuation, skipped callbacks and early answers', () => {
    const cases = [
        [{ status: 'failed', decision: { action: 'continue', failure_policy: 'fail_open', reason: 'hook_error' } }, 'Hook failed · request continued'],
        [{ status: 'failed', decision: { action: 'terminate', failure_policy: 'fail_closed', reason: 'hook_error' } }, 'Hook failed · request stopped'],
        [{ status: 'skipped', decision: { action: 'terminate', reason: 'clone_failed' } }, 'Hook could not run · request stopped'],
        [{ status: 'skipped', decision: { action: 'continue', reason: 'clone_failed' } }, 'Hook could not run · request continued'],
        [{ status: 'failed', decision: { action: 'continue', reason: 'invalid_plan' } }, 'Plan change rejected · request continued'],
        [{ decision: { action: 'continue', reason: 'cache_dimension_mismatch' } }, 'Cached answer not used · request continued'],
        [{ decision: { action: 'short_circuit', reason: 'authoritative' } }, 'Early answer selected · planning skipped'],
        [{ status: 'succeeded', decision: { action: 'continue', reason: 'completed' } }, 'Request continued'],
        [{ decision: { action: 'propagate_panic', reason: 'panic' } }, 'Panic propagated · request stopped'],
        [{ status: 'failed', effects: [{ status: 'succeeded' }] }, 'Pipeline consequence not recorded'],
        [{ status: 'succeeded', effects: [{ status: 'failed' }] }, 'Pipeline consequence not recorded'],
        [{ decision: { action: 'future_action' } }, 'Pipeline consequence not recognized'],
        [{ decision: { action: 'constructor' } }, 'Pipeline consequence not recognized'],
    ];
    cases.forEach(([hook, expected]) => assertDeepEqual(pipelineHookConsequence(hook).summary, expected));
});

test('grouped hook projection preserves exact decisions and does not deduplicate repeated names', () => {
    const hook = { hook_name: 'user-memory-extraction', phase: 'after_synthesis', sequence: 1, status: 'failed', decision: { action: 'terminate', reason: 'test' }, effects: [{ data: { exact: '<application value>' } }] };
    const inner = [{ type: 'user_memory_extraction', success: true }];
    assertDeepEqual(projectPipelineHookWrappers([hook], inner), { standalone: [], wrappers: { user_memory_after: [hook] } });
    const duplicate = { ...hook, sequence: 2 };
    assertDeepEqual(projectPipelineHookWrappers([hook, duplicate], inner), { standalone: [hook, duplicate], wrappers: {} });
    assertDeepEqual(projectPipelineHookWrappers([hook], []), { standalone: [hook], wrappers: {} });
    const wrongPhase = { ...hook, phase: 'after_planning', plan_phase: 2 };
    assertDeepEqual(projectPipelineHookWrappers([wrongPhase], inner), { standalone: [wrongPhase], wrappers: {} });
    const operationNotWrapper = { hook_name: 'memory-record', phase: 'after_execution' };
    assertDeepEqual(projectPipelineHookWrappers([operationNotWrapper], [{ type: 'event_summarization' }]), { standalone: [operationNotWrapper], wrappers: {} });
});

test('legacy hooks with missing placement remain evidence rather than guessed phase members', () => {
    const known = { phase: 'after_planning', plan_phase: 2, sequence: 1 };
    const missing = { phase: 'after_planning', sequence: 2 };
    const unknown = { phase: 'future_stage', sequence: 1 };
    const hooks = [known, missing, unknown, { phase: 'before_planning' }, { phase: 'after_synthesis' }];
    assertDeepEqual(unplacedPipelineHooks(hooks, [{ phase_number: 2 }]), [missing, unknown]);
    assertDeepEqual(assignAfterPlanningHooksToPhases([known, missing], [{ phase_number: 2 }]), [[known]]);
});

test('places AfterPlanning hooks using their stored plan phase', () => {
    const phases = [
        { phase_number: 1 },
        { phase_number: 3 },
    ];
    const hooks = [
        { hook_name: 'phase-three', plan_phase: 3 },
        { hook_name: 'phase-one', plan_phase: 1 },
        { hook_name: 'unplaced' },
    ];

    assertDeepEqual(
        assignAfterPlanningHooksToPhases(hooks, phases).map(items =>
            items.map(item => item.hook_name)
        ),
        [
            ['phase-one'],
            ['phase-three'],
        ]
    );
});

test('keeps a rejected first phase without inventing an admitted plan', () => {
    const hook = { hook_name: 'required-policy', phase: 'after_planning', plan_phase: 1, status: 'failed' };
    const execution = { plan: null, pipeline_hooks: [hook] };
    const phases = buildObservedPhases(execution, { 1: [{ type: 'plan_generation' }] });
    assertDeepEqual(phases, [{ phase_number: 1, plan: null }]);
    assertDeepEqual(assignAfterPlanningHooksToPhases([hook], phases), [[hook]]);
    assertDeepEqual(execution.plan, null);
});

test('retains the rejected second phase after the admitted first phase', () => {
    const plan = { phase_number: 1, steps: [{ step_id: 'step-1' }] };
    const hooks = [1, 2].map(n => ({ hook_name: 'required-policy', phase: 'after_planning', plan_phase: n }));
    const execution = { phase_plans: [plan], pipeline_hooks: hooks };
    const before = JSON.stringify(execution);
    const phases = buildObservedPhases(execution, { 1: [{}], 2: [{}] });
    assertDeepEqual(phases, [{ phase_number: 1, plan }, { phase_number: 2, plan: null }]);
    assertDeepEqual(assignAfterPlanningHooksToPhases(hooks, phases), [[hooks[0]], [hooks[1]]]);
    assertDeepEqual(JSON.stringify(execution), before, 'view construction must not rewrite admitted plans');
});

test('keeps rejected phases when LLM debug is disabled or expired', () => {
    const execution = { pipeline_hooks: [{ phase: 'after_planning', plan_phase: 2, status: 'failed' }] };
    assertDeepEqual(buildObservedPhases(execution), [{ phase_number: 2, plan: null }]);
});

test('keeps a planning-only phase without fabricating tools or hooks', () => {
    assertDeepEqual(buildObservedPhases({}, { 3: [{ type: 'continuation_plan_generation' }] }),
        [{ phase_number: 3, plan: null }]);
});

test('sorts and deduplicates observed phases without filling unobserved gaps', () => {
    const p3 = { phase_number: 3, steps: [] };
    const p1 = { phase_number: 1, steps: [{ step_id: 'one' }] };
    const execution = { phase_plans: [p3, p1], pipeline_hooks: [
        { phase: 'after_planning', plan_phase: 3 },
        { phase: 'after_planning', plan_phase: 5 },
    ] };
    assertDeepEqual(buildObservedPhases(execution, { 3: [{}], 5: [{}] }), [
        { phase_number: 1, plan: p1 }, { phase_number: 3, plan: p3 }, { phase_number: 5, plan: null },
    ]);
});

test('preserves legacy single plans and HITL phase identities', () => {
    const legacy = { steps: [{ step_id: 'existing' }] };
    assertDeepEqual(buildObservedPhases({ plan: legacy }), [{ phase_number: 1, plan: legacy }]);
    const resume = { phase_number: 4, steps: [{ step_id: 'resumed-step' }] };
    assertDeepEqual(buildObservedPhases({ plan: resume }), [{ phase_number: 4, plan: resume }]);
});

test('does not guess phases for unplaced hooks or for non-planning stages', () => {
    assertDeepEqual(buildObservedPhases({ pipeline_hooks: [
        { phase: 'before_planning' }, { phase: 'after_synthesis', plan_phase: 9 },
        { phase: 'after_planning' }, { phase: 'after_planning', plan_phase: -1 },
    ] }, { 1: [] }), []);
    assertDeepEqual(buildObservedPhases(null), []);
});

test('keeps a legitimate zero-step clarification plan distinct from a rejected candidate', () => {
    const plan = { phase_number: 2, steps: [], needs_user_input: true };
    assertDeepEqual(buildObservedPhases({ phase_plans: [plan] }), [{ phase_number: 2, plan }]);
});

async function asyncTest(name, fn) {
    try {
        await fn();
        console.log(`  ✓ ${name}`);
    } catch (error) {
        failed++;
        console.error(`  ✗ ${name}\n    ${error.message}`);
    }
}

function lineageResponse(requestID, relatives = []) {
    return { request_id: requestID, executions: [{ request_id: requestID }, ...relatives], partial: false, index_incomplete: false };
}

await asyncTest('cold selection coalesces discovery; known family navigation and detail refresh need no scan', async () => {
    let calls = 0, complete;
    const loader = createExecutionLineageLoader(() => {
        calls++;
        return new Promise(resolve => { complete = resolve; });
    }, () => 1000);
    loader.select('root');
    const first = loader.discover();
    const concurrent = loader.discover({ force: true });
    assertDeepEqual(first === concurrent, true);
    await Promise.resolve();
    complete(lineageResponse('root', [{ request_id: 'child', parent_request_id: 'root', llm_interactions: ['omitted'] }]));
    await first;
    assertDeepEqual(calls, 1);
    loader.select('child');
    await loader.discover();
    assertDeepEqual(calls, 1);
    loader.select('newly-listed-child', { request_id: 'newly-listed-child', parent_request_id: 'root' });
    await loader.discover();
    assertDeepEqual(calls, 1, 'a new child already linked by refreshed list summaries reuses family discovery');
    assertDeepEqual(loader.snapshot().executions.length, 2, 'fresh list revisions do not accumulate in the discovery snapshot');
    assertDeepEqual(loader.forRequest('newly-listed-child'), loader.snapshot());
    assertDeepEqual(loader.forRequest('unrelated'), null, 'another selection cannot borrow this family');
    assertDeepEqual(loader.snapshot().discoveredAt, 1000);
    assertDeepEqual(loader.snapshot().executions[1].llm_interactions, undefined);
    // The view's periodic path only reads the current snapshot and refreshes
    // unified details. Reading/reusing it cannot initiate a broad request.
    for (let index = 0; index < 10; index++) loader.snapshot();
    assertDeepEqual(calls, 1);
});

await asyncTest('late cancelled responses cannot overwrite a newly selected family', async () => {
    const requests = [];
    const loader = createExecutionLineageLoader((requestID, signal) => new Promise(resolve => {
        requests.push({ requestID, signal, resolve });
    }));
    loader.select('old');
    const old = loader.discover();
    await Promise.resolve();
    loader.select('new');
    const next = loader.discover();
    await Promise.resolve();
    assertDeepEqual(requests[0].signal.aborted, true);
    requests[1].resolve(lineageResponse('new'));
    await next;
    requests[0].resolve(lineageResponse('old'));
    await old;
    assertDeepEqual(loader.snapshot().requestID, 'new');
    loader.destroy();
    assertDeepEqual(loader.snapshot(), null);
});

await asyncTest('failed discovery is retained without automatic retries; manual refresh replaces bounded snapshot', async () => {
    let calls = 0;
    const loader = createExecutionLineageLoader(async requestID => {
        calls++;
        if (calls === 1) return { request_id: requestID, result: {}, plan: {} }; // old server fallthrough
        return lineageResponse(requestID, [{ request_id: `child-${calls}`, parent_request_id: requestID }]);
    });
    loader.select('root');
    await loader.discover();
    assertDeepEqual(loader.snapshot().state, 'unavailable');
    await loader.discover();
    assertDeepEqual(calls, 1);
    await loader.discover({ force: true });
    assertDeepEqual(loader.snapshot().executions.map(item => item.request_id), ['root', 'child-2']);
    await loader.discover({ force: true });
    assertDeepEqual(loader.snapshot().executions.map(item => item.request_id), ['root', 'child-3']);
});

await asyncTest('manual refresh failure preserves known summaries and their last discovery timestamp', async () => {
    let calls = 0;
    const loader = createExecutionLineageLoader(async requestID => {
        if (++calls > 1) throw new Error('unavailable');
        return lineageResponse(requestID, [{ request_id: 'child', parent_request_id: requestID }]);
    }, () => calls * 1000);
    loader.select('root');
    await loader.discover();
    await loader.discover({ force: true });
    assertDeepEqual(loader.snapshot().discoveredAt, 1000);
    assertDeepEqual(loader.snapshot().executions.length, 2);
    assertDeepEqual(loader.snapshot().coverage.partial, true);
});

if (failed > 0) {
    console.error(`\n${failed} test(s) failed`);
    process.exit(1);
}

console.log('\nAll tests passed.');
