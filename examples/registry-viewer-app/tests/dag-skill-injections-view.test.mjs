// Exercise the actual canvas builder; only the browser/Cytoscape host is stubbed.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import cytoscape from '../static/js/vendor/cytoscape.js';

const elements = new Map();
function element() {
    return {
        _html: '', style: {}, dataset: {}, children: [],
        get innerHTML() { return this._html; }, set innerHTML(v) { this._html = v; },
        set textContent(v) { this._html = String(v).replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;'); },
        classList: { add() {}, remove() {}, toggle() {}, contains() { return false; } },
        querySelector() { return null; }, querySelectorAll() { return []; },
        appendChild(child) { this.children.push(child); }, addEventListener() {},
    };
}
globalThis.document = {
    getElementById(id) { if (!elements.has(id)) elements.set(id, element()); return elements.get(id); },
    createElement: element, querySelector() { return null; }, querySelectorAll() { return []; },
};
globalThis.sessionStorage = { getItem() { return 'grouped'; } };
let canvas;
globalThis.cytoscape = config => {
    canvas = config;
    return { nodes: () => [], edges: () => [], on() {}, destroyed: () => false };
};
const moduleURL = new URL('../static/js/views/dag.js', import.meta.url);
let source = await readFile(moduleURL, 'utf8');
source = source.replace(/from '(\.\.[^']+)'/g, (_, path) => `from '${new URL(path, moduleURL).href}'`);
source += '\nexport { collectDAGLegendEntries, initCytoscape }; export function testInstall(data, mode = "full", source = null) { selected = data; viewMode = mode; skillPlacementContexts.set(data, { execution: data, source }); }';
const view = await import(`data:text/javascript;base64,${Buffer.from(source).toString('base64')}`);

const ref = { ref: { namespace: 'code-review', name: 'pr-review-investigation' }, version: 1, manifest_hash: 'sha256:fixture' };
const plan = { type: 'plan_generation', phase_number: 1, timestamp: '2026-11-13T12:00:02Z', duration_ms: 100 };
const fixture = {
    request_id: 'reviewer', agent_name: 'reviewer', success: true,
    plan: { steps: [{ step_id: 'step-1', agent_name: 'tool', metadata: { capability: 'read' } }] },
    result: { steps: [{ step_id: 'step-1', success: true }] },
    llm_interactions: [plan],
    skills: {
        activations: [{ skill: ref, activation: 'always', selector: 'always', decision: 'selected', admission: 'admitted', phase_number: 1, boundary: 'initial_planning' }],
        projections: [{ boundary: 'initial_planning', phase_number: 1, prompt_kind: 'planning', outcome: 'compiled', skill_refs: [ref], main_instruction_tokens: 902, resource_tokens: 0, total_tokens: 902 }],
    },
};
const build = (data, mode, source = null) => { view.testInstall(data, mode, source); view.initCytoscape(); return canvas.elements; };
let graph = build(fixture);
let injection = graph.nodes.find(n => n.data.nodeType === 'skill_injection').data;
const consumer = graph.nodes.find(n => n.data.llmType === 'plan_generation').data;
assert.match(injection.label, /Always/);
assert.ok(graph.edges.some(e => e.data.source === 'orchestrator' && e.data.target === injection.id));
assert.ok(graph.edges.some(e => e.data.source === injection.id && e.data.target === consumer.id && e.data.edgeType === 'skill_injection'));
assert.ok(!graph.nodes.some(n => n.data.nodeType === 'skill_llm'), 'always activation does not invent a selector call');

// Actual selector calls remain visible and precede the recorded injection.
const selector = { type: 'skill_activation_selection', phase_number: 1, timestamp: '2026-11-13T12:00:01Z', duration_ms: 100 };
graph = build({ ...fixture, llm_interactions: [selector, plan] });
injection = graph.nodes.find(n => n.data.nodeType === 'skill_injection').data;
const selectorNode = graph.nodes.find(n => n.data.nodeType === 'skill_llm').data;
assert.ok(graph.edges.some(e => e.data.source === selectorNode.id && e.data.target === injection.id));

graph = build({ ...fixture, llm_interactions: [] });
injection = graph.nodes.find(n => n.data.nodeType === 'skill_injection').data;
assert.equal(injection.placementUnknown, true);
assert.ok(graph.edges.some(e => e.data.target === injection.id && e.data.edgeType === 'skill_evidence'));
assert.ok(!graph.edges.some(e => e.data.source === injection.id), 'no invented consumer edge');
assert.ok(!build({ ...fixture, skills: undefined }).nodes.some(n => n.data.nodeType?.startsWith('skill_')));
assert.ok(!build(fixture, 'steps').nodes.some(n => n.data.nodeType?.startsWith('skill_')), 'Steps Only remains unchanged');
const originalPlan = { ...fixture.skills.projections[0], sequence: 1 };
const sourceRun = { request_id: 'original', original_request_id: 'original', agent_name: 'reviewer', interrupted: true, checkpoint: { checkpoint_id: 'cp' }, skills: { projections: [originalPlan] } };
const resumedRun = { ...fixture, request_id: 'resumed', original_request_id: 'original',
    metadata: { resume_checkpoint_id: 'cp' },
    hitl_lifecycle: { is_resume: true, checkpoint_id: 'cp', initial_request_id: 'original', current_request_id: 'resumed' },
    skills: { ...fixture.skills, projections: [originalPlan,
        { ...originalPlan, sequence: 2, boundary: 'resume', prompt_kind: 'resume' },
        { ...originalPlan, sequence: 3, boundary: 'synthesis', prompt_kind: 'synthesis' }] },
    llm_interactions: [{ type: 'synthesis', phase_number: 1 }],
};
graph = build(resumedRun, 'full', sourceRun);
const resumedNodes = graph.nodes.filter(n => n.data.nodeType === 'skill_injection');
assert.deepEqual(resumedNodes.map(n => n.data.placementKind).filter(Boolean).sort(), ['inherited', 'resume']);
assert.ok(resumedNodes.every(n => !n.data.placementUnknown));
for (const [kind, edgeType] of [['inherited', 'skill_inherited'], ['resume', 'skill_resume']]) {
    const node = resumedNodes.find(n => n.data.placementKind === kind).data;
    assert.ok(graph.edges.some(e => e.data.source === 'orchestrator' && e.data.target === node.id && e.data.edgeType === edgeType));
    assert.ok(!graph.edges.some(e => e.data.source === node.id), 'context does not invent a model consumer or workflow order');
}
assert.ok(graph.edges.some(e => e.data.source === 'skill_projection_2' && e.data.edgeType === 'skill_injection'));

const paletteFixture = {
    ...fixture,
    skills: undefined,
    llm_interactions: [selector, plan],
    plan: { steps: [...fixture.plan.steps, { step_id: 'step-2', depends_on: ['step-1'], implicit_deps: ['step-1'] }] },
};
for (const mode of ['full', 'steps']) {
    build(paletteFixture, mode);
    const styled = cytoscape({ elements: canvas.elements, style: canvas.style, headless: true, styleEnabled: true });
    try {
        const connections = [...view.collectDAGLegendEntries(styled).connections.values()];
        const expected = [
            ['step_dependency', 'Step dependency', 'rgb(131,151,180)', 'solid', ''],
            ['implicit_dependency', 'Earlier-step data', 'rgb(243,187,99)', 'dotted', '1 1'],
        ];
        if (mode === 'full') {
            expected.push(
                [undefined, 'Execution flow', 'rgb(197,205,216)', 'solid', ''],
                ['skill_selection', 'Skill selection', 'rgb(244,120,232)', 'dashed', '6 3 1 3'],
            );
        }
        for (const [type, label, color, pattern, dashes] of expected) {
            const edge = styled.edges().find(item => item.data('edgeType') === type);
            assert.ok(edge, `${label} in ${mode}`);
            assert.equal(edge.style('line-color'), color);
            assert.equal(edge.style('target-arrow-color'), color);
            assert.equal(edge.style('line-style'), pattern);
            const sample = connections.find(entry => entry.label === label)?.sample;
            assert.ok(sample?.includes(`stroke="${color}"`) && sample.includes(`fill="${color}"`));
            assert.ok(sample.includes(`stroke-width="${parseFloat(edge.style('width'))}"`));
            assert.equal(sample.includes('stroke-dasharray='), Boolean(dashes));
            if (dashes) assert.ok(sample.includes(`stroke-dasharray="${dashes}"`));
            if (type === undefined) assert.equal(edge.style('width'), '2px');
            if (type === 'step_dependency') {
                assert.equal(edge.style('width'), '1px');
                assert.equal(edge.style('arrow-scale'), '0.9');
            }
            edge.select();
            assert.equal(edge.style('line-color'), color, 'selection preserves the connection color');
            if (type === 'step_dependency') assert.equal(edge.style('width'), '3px');
        }
    } finally {
        styled.destroy();
    }
}
console.log('dag-skill-injections-view.test.mjs: actual canvas composition passed');
