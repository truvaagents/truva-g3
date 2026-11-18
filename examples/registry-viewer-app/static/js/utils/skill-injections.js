import { escapeHtml } from './format.js';

const rows = value => Array.isArray(value) ? value.filter(item => item && typeof item === 'object' && !Array.isArray(item)) : [];
const phase = value => Number.isSafeInteger(value) && value > 0 ? value : null;
const key = ref => ref?.ref?.namespace && ref.ref.name && Number.isSafeInteger(ref.version) && ref.version > 0
    ? JSON.stringify([ref.ref.namespace, ref.ref.name, ref.version, ref.manifest_hash || '']) : null;
const same = (a, b) => key(a) !== null && key(a) === key(b);
const identity = ref => `${[ref?.ref?.namespace, ref?.ref?.name].filter(Boolean).join('/') || 'Unknown skill'}${ref?.version ? `@v${ref.version}` : ''}`;

const sources = {
    always: 'Binding policy', trusted: 'Trusted host request',
    custom_policy: 'Developer policy / resolver', default_ai: 'AI selection',
};
const modes = {
    always: ['Always', '#3ed6ba'], auto: ['Automatic', '#c9a2ff'],
    explicit: ['Explicit', '#ffbf69'], mixed: ['Mixed activation', '#93c9ed'],
    unknown: ['Activation unrecorded', '#a0a8b4'],
};
const boundaryTypes = {
    initial_planning: ['plan_generation'],
    continuation: ['continuation_plan_generation'],
    regeneration: ['plan_regeneration_fallback', 'continuation_plan_regeneration'],
    synthesis: ['synthesis', 'synthesis_streaming'],
};
const promptKinds = { initial_planning: 'planning', continuation: 'continuation', regeneration: 'regeneration', synthesis: 'synthesis' };
const boundaryLabels = { initial_planning: 'Planning', continuation: 'Continuation', regeneration: 'Regeneration', synthesis: 'Synthesis', resume: 'Resume' };

// A different family/root ID also occurs for ordinary delegated calls. Require
// the recorded HITL resume identity and coherent checkpoint facts instead.
export function skillResumeSourceRequestID(execution) {
    const hitl = execution?.hitl_lifecycle;
    const checkpoint = execution?.metadata?.resume_checkpoint_id;
    if (typeof checkpoint !== 'string' || !checkpoint || hitl?.is_resume !== true) return '';

    const numberedCheckpoint = execution.resume_step_numbering?.checkpoint_id;
    if (numberedCheckpoint && numberedCheckpoint !== checkpoint) return '';

    // A resume can stop at a second checkpoint. Its snapshot must identify
    // that successor while resume numbering still identifies the first one.
    const observedCheckpoint = hitl.checkpoint_id;
    const stoppedAtSuccessor = execution.interrupted === true && numberedCheckpoint === checkpoint &&
        typeof observedCheckpoint === 'string' && observedCheckpoint !== '' &&
        hitl.snapshot_checkpoint?.checkpoint_id === observedCheckpoint;
    if (observedCheckpoint !== checkpoint && !stoppedAtSuccessor) return '';

    const initialRequestID = hitl.initial_request_id;
    if (hitl.current_request_id !== execution.request_id || typeof initialRequestID !== 'string' || !initialRequestID ||
        initialRequestID === execution.request_id || initialRequestID !== execution.original_request_id) return '';
    return initialRequestID;
}

const canonical = value => JSON.stringify(value, function (_key, item) {
    return item && typeof item === 'object' && !Array.isArray(item)
        ? Object.fromEntries(Object.keys(item).sort().map(k => [k, item[k]])) : item;
});

function activationFor(ref, records, requireAdmission = true) {
    const evidence = records.filter(a => same(a.skill, ref));
    const selected = evidence.filter(a => !requireAdmission || a.decision === 'selected' && a.admission === 'admitted');
    const signatures = new Set(selected.map(a => JSON.stringify([a.activation, a.selector])));
    const mode = signatures.size > 1 ? 'mixed' : selected.length && modes[selected[0].activation] ? selected[0].activation : 'unknown';
    const selector = signatures.size === 1 ? selected[0].selector : '';
    const label = mode === 'auto' && selector ? `Automatic · ${sources[selector] || 'source unrecorded'}`
        : mode === 'explicit' && selector === 'trusted' ? 'Explicit · trusted request' : modes[mode][0];
    return { ref, mode, selector, label, evidence };
}

function projectionNode(record, index, skills) {
    const refs = rows(record.skill_refs), resources = rows(record.resource_refs);
    const activation = refs.map(ref => activationFor(ref, rows(skills.activations)));
    const uniqueModes = new Set(activation.map(a => a.mode));
    const mode = uniqueModes.size > 1 ? 'mixed' : activation[0]?.mode || 'unknown';
    const labels = [...new Set(activation.map(a => a.label))];
    const modeLabel = labels.length === 1 ? labels[0] : modes[mode][0];
    const successful = ['compiled', 'reused'].includes(record.outcome);
    const empty = successful && refs.length === 0 && resources.length === 0;
    const injectionState = empty ? 'empty' : successful ? 'injected' : record.outcome === 'failed' ? 'failed' : 'recorded';
    const title = { injected: record.outcome === 'reused' ? 'Skill injection · reused' : 'Skill injection', empty: 'No skills injected', failed: 'Skill injection failed', recorded: 'Skill projection recorded' }[injectionState];
    const boundary = boundaryLabels[record.boundary] || 'Unknown boundary';
    const contents = refs.length === 1 ? identity(refs[0]) : `${refs.length} skills${resources.length ? ` · ${resources.length} resource${resources.length === 1 ? '' : 's'}` : ''}`;
    return {
        id: `skill_projection_${index}`, nodeType: 'skill_injection',
        label: `📚 ${title}\n${empty ? boundary : `${modeLabel} · ${boundary}\n${contents}`}`,
        title, activationKind: mode, modeLabel, accent: injectionState === 'failed' ? '#ff6b6b' : modes[mode][1],
        phaseNumber: record.phase_number, boundary: record.boundary, injectionState,
        record, activation, skillRefs: refs, resourceRefs: resources,
        skillDetailTarget: { type: 'projection', identity: skillRecordIdentity(record) },
        resourceSelections: rows(skills.resource_selections).filter(selection => selection.boundary === record.boundary && selection.phase_number === record.phase_number
            && resources.some(ref => ref.name === selection.resource?.name && same(ref.skill, selection.resource?.skill))),
        loads: rows(skills.content_loads).filter(load => load.boundary === record.boundary && load.phase_number === record.phase_number
            && (refs.some(ref => same(ref, load.skill)) || resources.some(ref => same(ref.skill, load.resource?.skill) && ref.name === load.resource?.name))),
    };
}

/**
 * Project retained lifecycle facts, independently of selector LLM interactions.
 * An exact phase/boundary/type with one projection and one consumer establishes
 * placement. Resume context additionally requires coherent lifecycle facts and
 * an exact original projection/prefix; it never creates a model-call edge.
 * Repeated attempts without sufficient evidence remain unplaced.
 * A pin or selected activation alone never establishes prompt injection.
 */
export function projectSkillInjections(skills, consumers, consumerPhases = new Map(), context = {}) {
    const beforeCall = new Map(), unplaced = [], contextual = [];
    if (!skills || typeof skills !== 'object') return { beforeCall, unplaced, contextual };
    const records = rows(skills.projections);
    const nodes = records.map((record, index) => projectionNode(record, index, skills));
    const sourceID = skillResumeSourceRequestID(context.execution);
    const source = context.source;
    const verifiedSource = sourceID && source?.request_id === sourceID && source.interrupted === true &&
        context.execution.agent_name && source.agent_name === context.execution.agent_name &&
        (source.original_request_id || source.request_id) === context.execution.original_request_id && Array.isArray(source.skills?.projections);
    const original = verifiedSource ? rows(source.skills.projections) : [];
    const originalSequence = original.reduce((max, record) => Math.max(max, Number.isSafeInteger(record.sequence) ? record.sequence : 0), 0);
    const resumeSequences = nodes.filter(node => node.boundary === 'resume' && Number.isSafeInteger(node.record.sequence) && node.record.sequence > 0)
        .map(node => node.record.sequence);
    const latestResume = resumeSequences.reduce((max, sequence) => Math.max(max, sequence), 0);
    for (const node of nodes) {
        const p = phase(node.phaseNumber), types = boundaryTypes[node.boundary] || [];
        const successful = node.injectionState === 'injected' || node.injectionState === 'empty';
        if (successful && p && Number.isSafeInteger(node.record.sequence) && node.record.sequence > 0 &&
            original.some(record => canonical(record) === canonical(node.record))) {
            const title = `Inherited ${(boundaryLabels[node.boundary] || 'prompt').toLowerCase()} skills`;
            contextual.push({ ...node, title, label: node.label.replace(`📚 ${node.title}`, `📚 ${title}`),
                placementKind: 'inherited', sourceRequestID: sourceID, placementUnknown: false });
            continue;
        }
        if (sourceID && successful && p && node.boundary === 'resume' && node.record.prompt_kind === 'resume' &&
            latestResume > 0 && node.record.sequence === latestResume && resumeSequences.filter(s => s === latestResume).length === 1 &&
            verifiedSource && source.checkpoint?.checkpoint_id === context.execution.metadata.resume_checkpoint_id &&
            node.record.sequence > originalSequence && nodes.indexOf(node) === original.length &&
            original.every((record, index) => canonical(record) === canonical(nodes[index].record))) {
            const title = 'Skills applied on resume';
            contextual.push({ ...node, title, label: node.label.replace(`📚 ${node.title}`, `📚 ${title}`),
                placementKind: 'resume', placementUnknown: false });
            continue;
        }
        const matches = rows(consumers).filter(call => {
            const recorded = call.phase_number;
            const consumerPhase = recorded === undefined || recorded === 0 ? phase(consumerPhases.get(call)) : phase(recorded);
            return types.includes(call.type) && p !== null && consumerPhase === p && node.record.prompt_kind === promptKinds[node.boundary];
        });
        const peers = nodes.filter(other => other.boundary === node.boundary && other.phaseNumber === node.phaseNumber);
        if (successful && matches.length === 1 && peers.length === 1) {
            beforeCall.set(matches[0], [node]);
            continue;
        }
        unplaced.push({ ...node, placementUnknown: true });
    }
    rows(skills.activations).forEach((record, index) => {
        if (nodes.some(node => node.skillRefs.some(ref => same(ref, record.skill)))) return;
        const activation = activationFor(record.skill, [record], false);
        unplaced.push({
            id: `skill_activation_${index}`, nodeType: 'skill_activation',
            label: `📚 Skill activation\n${activation.label} · ${record.decision || 'outcome unrecorded'}\n${identity(record.skill)}`,
            title: 'Skill activation', activationKind: activation.mode, modeLabel: activation.label,
            accent: modes[activation.mode][1], phaseNumber: record.phase_number, boundary: record.boundary,
            injectionState: 'activation_only', placementUnknown: true, record, activation: [activation],
            skillDetailTarget: { type: 'activation', identity: skillRecordIdentity(record) },
            skillRefs: record.skill ? [record.skill] : [], resourceRefs: [], resourceSelections: [], loads: [],
        });
    });
    return { beforeCall, unplaced, contextual };
}

// Match exact evidence after a lazy section refresh, independent of list order.
export function skillRecordIdentity(record) {
    return record && typeof record === 'object' && !Array.isArray(record) ? canonical(record) : '';
}

// Display limits keep the first look brief; the complete records stay in Skills.
const POPUP_SKILL_LIMIT = 3, POPUP_RESOURCE_LIMIT = 2, POPUP_REASON_LIMIT = 160;
const shortText = (value, limit = POPUP_REASON_LIMIT) => {
    const text = String(value ?? '');
    return text.length > limit ? `${text.slice(0, limit)}…` : text;
};
function activationSummary(activation) {
    if (!activation) return 'Activation unrecorded';
    if (activation.mode === 'always') return 'Always enabled';
    if (activation.mode === 'auto') return activation.selector === 'default_ai' ? 'AI-selected'
        : activation.selector === 'custom_policy' ? 'Selected by developer policy' : 'Automatic · source unrecorded';
    if (activation.mode === 'explicit') return activation.selector === 'trusted' ? 'Explicit host request' : 'Explicit activation';
    return activation.mode === 'mixed' ? 'Multiple activation sources' : 'Activation unrecorded';
}

/** First-look evidence summary; the Skills tab owns complete lifecycle details. */
export function renderSkillInjectionSummary(data) {
    const e = value => escapeHtml(String(value ?? 'Unrecorded'));
    const record = data.record || {};
    const refs = rows(data.skillRefs), resources = rows(data.resourceRefs);
    const boundary = boundaryLabels[record.boundary] || 'Stage unrecorded';
    const stagePhase = phase(record.phase_number);
    const activationOnly = data.nodeType === 'skill_activation';
    const title = activationOnly ? 'Skill activation' : boundaryLabels[record.boundary] ? `${boundary} skills` : 'Skill injection';
    let status = 'Unconfirmed', statusClass = 'pending', note = '', recordedReason = '';
    if (data.injectionState === 'injected') {
        status = record.outcome === 'reused' ? 'Reused' : 'Injected';
        statusClass = 'completed';
        if (data.placementUnknown) { status = 'Recorded'; statusClass = 'pending'; note = 'Prompt consumer unconfirmed.'; }
    } else if (data.injectionState === 'empty') {
        status = 'None'; statusClass = 'skipped';
    } else if (data.injectionState === 'failed' || record.admission === 'failed') {
        status = 'Failed'; statusClass = 'failed';
        note = 'No successful injection recorded.';
    } else if (data.injectionState === 'activation_only') {
        if (record.decision === 'skipped') { status = 'Skipped'; statusClass = 'skipped'; }
        note = 'No prompt injection recorded.';
    }
    if (activationOnly && (status === 'Failed' || status === 'Skipped') && record.reason) {
        recordedReason = shortText(record.reason);
        note = '';
    }
    if (data.placementKind === 'inherited') {
        status = 'Inherited'; statusClass = 'completed'; note = 'Carried from the original interrupted execution.';
    }
    if (data.placementKind === 'resume') { status = 'Applied'; statusClass = 'completed'; }
    const skillName = ref => {
        const name = ref?.ref?.name;
        const ambiguous = refs.some(other => other.ref?.name === name && other.ref?.namespace !== ref?.ref?.namespace);
        return ambiguous ? [ref?.ref?.namespace, name].filter(Boolean).join('/') : name || 'Unknown skill';
    };
    const skillRows = refs.slice(0, POPUP_SKILL_LIMIT).map(ref => {
        const activation = rows(data.activation).find(item => same(item.ref, ref));
        const version = Number.isSafeInteger(ref.version) && ref.version > 0 ? ` · v${ref.version}` : '';
        return `<div class="dag-skill-popup-item">
            <div class="dag-skill-popup-identity">${e(skillName(ref))}${version}</div>
            <div class="dag-skill-popup-kind">${activationSummary(activation)}</div>
        </div>`;
    }).join('');
    const resourceNames = resources.slice(0, POPUP_RESOURCE_LIMIT).map(ref => {
        const ambiguous = resources.some(other => other.name === ref.name && !same(other.skill, ref.skill));
        return e(ambiguous ? `${identity(ref.skill)} / ${ref.name || 'Unnamed resource'}` : ref.name || 'Unnamed resource');
    });
    const tokens = Number.isSafeInteger(record.total_tokens) && record.total_tokens >= 0 ? record.total_tokens : null;
    return `<div class="dag-skill-popup-summary">
        <div class="dag-skill-popup-heading">
            <span class="dag-skill-popup-title">📚 ${title}</span>
            <span class="dag-step-status ${statusClass}">${status}</span>
        </div>
        <div class="dag-skill-popup-meta">${activationOnly ? `${e(boundary)} · ` : ''}${stagePhase ? `Phase ${stagePhase}` : 'Phase unrecorded'}</div>
        <div class="dag-skill-popup-items">
            ${skillRows || `<div class="dag-skill-popup-identity">${data.injectionState === 'empty' ? 'No skills selected' : 'No skill identities recorded'}</div>`}
            ${refs.length > POPUP_SKILL_LIMIT ? `<div class="dag-skill-popup-meta">+${refs.length - POPUP_SKILL_LIMIT} more skills</div>` : ''}
        </div>
        ${resources.length || tokens !== null || recordedReason ? `<dl class="dag-popup-fields dag-skill-popup-meta">
            ${resources.length ? `<div>
                <dt>${resources.length === 1 ? 'Resource' : 'Resources'}</dt>
                <dd class="dag-skill-popup-value">${resourceNames.join(', ')}${resources.length > POPUP_RESOURCE_LIMIT ? ` · +${resources.length - POPUP_RESOURCE_LIMIT} more` : ''}</dd>
            </div>` : ''}
            ${tokens !== null ? `<div>
                <dt>Estimated skill context</dt>
                <dd><span class="dag-popup-metric dag-popup-tokens">${tokens.toLocaleString('en-US')} tokens</span></dd>
            </div>` : ''}
            ${recordedReason ? `<div><dt>Recorded reason</dt><dd class="dag-skill-popup-value">${e(recordedReason)}</dd></div>` : ''}
        </dl>` : ''}
        ${note ? `<p class="dag-skill-popup-note">${e(note)}</p>` : ''}
    </div>`;
}
