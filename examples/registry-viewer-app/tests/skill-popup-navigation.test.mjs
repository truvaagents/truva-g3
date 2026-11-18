// Skill popup links resolve exact retained records and honor async view ownership.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';

const elements = new Map(), cards = new Map();
const focusEvents = [], scrollEvents = [];
let detailHTML = '';
function element(id = '') {
    let html = '', text = '';
    return {
        id, style: {}, dataset: {}, value: '', disabled: false,
        get innerHTML() { return id === 'dagDetailContent' ? detailHTML : html; },
        set innerHTML(value) {
            html = String(value);
            if (id === 'dagDetailContent') {
                detailHTML = html;
                cards.clear();
                for (const [, cardID] of html.matchAll(/id="(dag-skill-(?:projection|activation)-\d+)"/g)) cards.set(cardID, element(cardID));
            }
        },
        get textContent() { return text; },
        set textContent(value) { text = String(value); html = text.replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;'); },
        classList: { add() {}, remove() {}, toggle() {}, contains() { return false; } },
        querySelector() { return null; }, querySelectorAll() { return []; },
        prepend(child) { detailHTML = child.innerHTML + detailHTML; },
        appendChild() {}, insertAdjacentHTML() {}, addEventListener() {}, removeEventListener() {},
        setAttribute() {}, removeAttribute() {}, remove() {},
        focus(options) { focusEvents.push({ id, options }); },
        scrollIntoView(options) { scrollEvents.push({ id, options }); },
    };
}
globalThis.document = {
    getElementById(id) {
        if (id.startsWith('dag-skill-')) return cards.get(id) || null;
        if (!elements.has(id)) elements.set(id, element(id));
        return elements.get(id);
    },
    createElement: () => element(), querySelector() { return null; }, querySelectorAll() { return []; },
};
globalThis.sessionStorage = { getItem() { return null; }, setItem() {} };
globalThis.requestAnimationFrame = () => {};
const originalSetTimeout = globalThis.setTimeout;
globalThis.setTimeout = (callback, delay, ...args) => delay === 50 ? 0 : originalSetTimeout(callback, delay, ...args);

const moduleURL = new URL('../static/js/views/dag.js', import.meta.url);
let source = await readFile(moduleURL, 'utf8');
source = source.replace(/from '(\.\.[^']+)'/g, (_, path) => `from '${new URL(path, moduleURL).href}'`);
source += `
export { openSkillDetails, skillRecordIdentity, setDagDetailTab, selectExecution };
export function testSeed(execution) {
    destroy(); selected = execution;
    selectedOverview = { ...execution, skills: undefined };
    selectedSection = 'flow'; activeTab = 'dag-viz';
}
export function testSnapshot() { return { selected, selectedSection, activeTab, selectionVersion }; }
`;
const view = await import(`data:text/javascript;base64,${Buffer.from(source).toString('base64')}`);

const projection = (sequence = 1) => ({sequence, boundary:'initial_planning', phase_number:1, prompt_kind:'planning', outcome:'compiled', total_tokens:12});
const record = (id, skills = {}) => ({request_id:id, original_request_id:id, agent_name:'test-agent', original_request:'Test',
    created_at:'2026-11-15T12:00:00Z', lifecycle:{state:'completed'}, plan:{steps:[]}, result:{steps:[]}, llm_interactions:[], skills,
    available_sections:['overview','flow','skills','steps','post']});
let evidence, responseStatus, gate;
const requests = [];
globalThis.fetch = async endpoint => {
    const url = new URL(endpoint, 'http://viewer.local'); requests.push(url);
    if(url.pathname === '/api/services')return {ok:true,status:200,headers:new Headers(),json:async()=>({services:[]})};
    assert.ok(url.pathname.endsWith('/unified'));
    const section=url.searchParams.get('section'), id=decodeURIComponent(url.pathname.split('/')[3]);
    const skills=structuredClone(evidence), status=responseStatus;
    if(section==='skills' && gate){gate.started();await gate.promise;}
    return status===200 ? {ok:true,status,headers:new Headers(),json:async()=>({...record(id, skills),detail_level:section,payloads_deferred:section==='overview'})}
        : {ok:false,status,headers:new Headers(),text:async()=>'evidence unavailable'};
};
function setup(skills = {projections:[projection(1),projection(2)]}) {
    evidence=skills;responseStatus=200;gate=null;requests.length=0;focusEvents.length=0;scrollEvents.length=0;
    view.testSeed(record('one', structuredClone(skills)));
}
function target(type='projection', index=1) {
    const snapshot=view.testSnapshot(), value=snapshot.selected.skills[type==='projection'?'projections':'activations'][index];
    return {data:{type,identity:view.skillRecordIdentity(value)},id:snapshot.selected.request_id,version:snapshot.selectionVersion};
}
const open=t=>view.openSkillDetails(t.data,t.id,t.version);
try {
    setup(); const t=target(); evidence={projections:[projection(2),projection(1)]};
    assert.equal(await open(t),true);assert.equal(focusEvents.at(-1).id,'dag-skill-projection-0');assert.equal(scrollEvents.at(-1).id,'dag-skill-projection-0');
    assert.equal(requests.length,1);assert.equal(requests[0].searchParams.get('section'),'skills');
    assert.match(detailHTML,/id="dag-skill-projection-0" tabindex="-1"/);
    for(const mode of ['missing','duplicate','changed']) {
        setup();const t=target();evidence={projections:mode==='missing'?[projection(1)]:mode==='duplicate'?[projection(2),projection(2)]:[{...projection(2),total_tokens:99}]};
        assert.equal(await open(t),false);assert.equal(focusEvents.length,0);
        assert.match(detailHTML,mode==='duplicate'?/cannot be distinguished/:/unavailable in the latest retained evidence/);
    }
    setup({activations:[{sequence:1,boundary:'initial_planning',phase_number:1,decision:'skipped',reason:'not relevant'}]});
    assert.equal(await open(target('activation',0)),true);assert.equal(focusEvents.at(-1).id,'dag-skill-activation-0');
    for(const change of ['new-selection','different-tab','destroy']) {
        setup();const t=target();let started,release;
        const start=new Promise(r=>{started=r;});gate={started,promise:new Promise(r=>{release=r;})};
        const pending=open(t);await start;gate=null;
        if(change==='new-selection')await view.selectExecution('two');
        else if(change==='different-tab')await view.setDagDetailTab('dag-post');
        else view.destroy();
        release();assert.equal(await pending,false);assert.equal(focusEvents.length,0);
    }
    for(const status of [401,403,404,500]) {
        setup();const t=target();responseStatus=status;
        assert.equal(await open(t),false);assert.equal(focusEvents.length,0);
        if(status===401||status===403)assert.equal(view.testSnapshot().selected,null);
    }
    setup();const stale=target();view.testSeed(record('two'));assert.equal(await open(stale),false);assert.equal(requests.length,0);
    console.log('Skill popup exact-card navigation, missing/ambiguous evidence, access and stale-view checks passed.');
} finally { view.destroy(); globalThis.setTimeout=originalSetTimeout; }
