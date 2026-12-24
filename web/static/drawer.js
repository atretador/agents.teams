import { h, clear, state, subscribe, onEvent, rpc, act, load, changed, agentById, clock, ago, tok, usageTokens, json, toast, icon, harnessMark } from './lib.js';
import { taskDot, elapsed, postLine } from './views.js';

const $d = document.getElementById('drawer');
let cur = null; // {id, task, thread, events, seen:Set, ui, tab}
let backdrop = null;

// Drawer sections as tabs; approvals/questions stay above the tabs (they need
// an answer wherever the user is). The last tab used is kept across cards.
const TABS = [['status', 'Status'], ['prompt', 'Prompt'], ['thread', 'Thread'], ['live', 'Live log']];
let lastTab = 'status';

export const drawerTaskId = () => cur?.id;

export function openDrawer(id) {
  if (cur?.id === id) return;
  closeDrawer();
  cur = { id, task: state.tasks.find(t => t.id === id) || { id }, thread: [], events: [], seen: new Set(), pend: null };
  backdrop = h('div', { class: 'back', onclick: closeDrawer });
  document.body.append(backdrop);
  $d.hidden = false;
  build();
  refetch();
}
export function closeDrawer() {
  if (!cur) return;
  cur = null; $d.hidden = true; $d.replaceChildren(); backdrop?.remove(); backdrop = null;
}

async function refetch() {
  const c = cur; if (!c) return;
  try {
    const r = await rpc('task.get', { id: c.id });
    if (cur !== c) return;
    c.task = r.task; c.thread = r.thread || [];
    for (const e of r.events || []) addEvent(e, true);
    c.events.sort((a, b) => a.seq - b.seq);
    renderAll(); renderTranscript(true);
  } catch (e) { toast('task.get: ' + e.message, true); }
}
function addEvent(e, quiet) {
  const c = cur;
  if (c.seen.has(e.seq)) return false;
  c.seen.add(e.seq); c.events.push(e);
  return true;
}
const relevant = e => e.task === cur.id || (cur.task.agent_id && e.agent === cur.task.agent_id && e.type.startsWith('agent.'));

onEvent(e => {
  if (!cur || !relevant(e) && !(e.type === 'post' && e.data?.channel === 'task:' + cur.id)) return;
  if (e.type === 'agent.text' || e.type === 'agent.tool') { if (addEvent(e)) renderTranscript(); }
  else { clearTimeout(cur.t); cur.t = setTimeout(refetch, 200); }
});
subscribe(() => { if (!cur) return;
  const t = state.tasks.find(t => t.id === cur.id); if (t) cur.task = { ...cur.task, ...t };
  renderHead(); renderFields(); renderApproval(); renderTabs(); });

// ---- skeleton -----------------------------------------------------------
function build() {
  cur.tab = lastTab;
  const ui = cur.ui = {
    head: h('div', { class: 'dh' }), appr: h('div'), q: h('div'), fields: h('div'), body: h('div'),
    thread: h('div', { class: 'posts' }), transcript: h('div', { class: 'transcript' }),
    panes: {}, tabBtns: {}, badges: {},
  };
  ui.msg = h('textarea', { rows: 2, placeholder: 'Message to the assigned agent...' });
  ui.mode = h('select', null, ['prompt', 'steer', 'follow_up'].map(m => h('option', { value: m }, m)));
  ui.send = h('button', { class: 'primary', onclick: sendMsg }, 'Send message');
  ui.comment = h('input', { type: 'text', placeholder: 'Post to the thread...' });
  ui.comment.addEventListener('keydown', e => { if (e.key === 'Enter') postComment(); });
  ui.abort = h('button', { class: 'danger', onclick: () => agentAct('abort') }, 'Abort');
  ui.close = h('button', { class: 'danger', onclick: () => agentAct('close') }, 'Close');
  ui.follow = true;
  ui.unseenLive = 0;
  ui.transcript.addEventListener('scroll', () => {
    const t = ui.transcript; ui.follow = t.scrollHeight - t.scrollTop - t.clientHeight < 30; });

  const pane = id => h('div', { class: 'dtpane', role: 'tabpanel', hidden: id !== cur.tab });
  ui.panes = { status: pane('status'), prompt: pane('prompt'), thread: pane('thread'), live: pane('live') };
  ui.panes.status.append(
    h('div', { class: 'drawer-actions' }, ui.abort, ui.close, h('span', { class: 'sp', style: { flex: 1 } })),
    ui.fields);
  ui.panes.prompt.append(ui.body,
    h('h2', null, 'Message agent'),
    h('div', { class: 'row', style: { alignItems: 'stretch' } }, h('div', { style: { flex: 1, minWidth: '200px' } }, ui.msg),
      h('div', { class: 'row', style: { flexDirection: 'column', alignItems: 'stretch' } }, ui.mode, ui.send)));
  ui.panes.thread.append(ui.thread,
    h('div', { class: 'postbox' }, ui.comment, h('button', { onclick: postComment }, 'Post')));
  ui.panes.live.append(ui.transcript);

  const tabBtns = TABS.map(([id, label]) => {
    ui.badges[id] = h('span', { class: 'badge', hidden: true });
    const btn = h('button', { class: 'dtab', role: 'tab', 'aria-selected': id === cur.tab ? 'true' : 'false', onclick: () => setTab(id) },
      label, ui.badges[id]);
    if (id === 'live') btn.prepend(ui.liveDot = h('span', { class: 'dot working', hidden: true }));
    ui.tabBtns[id] = btn;
    return btn;
  });

  $d.replaceChildren(ui.head,
    h('div', { class: 'db' },
      h('div', { class: 'dalerts' }, ui.appr, ui.q),
      h('div', { class: 'dtabs', role: 'tablist', 'aria-label': 'Task details' }, tabBtns),
      ui.panes.status, ui.panes.prompt, ui.panes.thread, ui.panes.live));
  setTab(cur.tab);
  renderAll();
}

function setTab(id) {
  if (!cur?.ui) return;
  cur.tab = id; lastTab = id;
  for (const [tid] of TABS) {
    cur.ui.panes[tid].hidden = tid !== id;
    cur.ui.tabBtns[tid].classList.toggle('on', tid === id);
    cur.ui.tabBtns[tid].setAttribute('aria-selected', tid === id ? 'true' : 'false');
  }
  if (id === 'live') {
    cur.ui.unseenLive = 0;
    if (cur.ui.follow) cur.ui.transcript.scrollTop = cur.ui.transcript.scrollHeight;
  }
  if (id === 'thread') cur.ui.thread.scrollTop = cur.ui.thread.scrollHeight;
  renderTabs();
}
function renderTabs() {
  if (!cur?.ui?.badges) return;
  const n = cur.thread.length;
  cur.ui.badges.thread.hidden = !n; cur.ui.badges.thread.textContent = n;
  const u = cur.ui.unseenLive || 0;
  cur.ui.badges.live.hidden = !u; cur.ui.badges.live.textContent = u;
  cur.ui.liveDot.hidden = !!u || !liveAgent();
}
function renderAll() { renderHead(); renderFields(); renderApproval(); renderQuestions(); renderThread(); renderActions(); renderTabs(); }

function renderHead() {
  const t = cur.task;
  clear(cur.ui.head, h('span', { class: 'dot ' + taskDot(t), style: { marginTop: '8px' } }),
    h('h1', null, t.title || t.id, ' ', h('span', { class: 'mono dim' }, t.id)),
    h('button', { class: 'ghost', onclick: closeDrawer, title: 'Close (Esc)', 'aria-label': 'Close' }, icon('close')));
}
function renderFields() {
  const t = cur.task, a = agentById(t.agent_id);
  const rows = [
    ['State', h('span', null, t.state, t.outcome ? ` / ${t.outcome}` : '')],
    ['Role', t.role && h('span', { class: 'tag accent' }, t.role)],
    ['Agent', a ? h('span', { class: 'row', style: { gap: '7px', display: 'inline-flex' } }, harnessMark(a.harness), h('span', { class: 'dot ' + a.state }), h('span', { class: 'mono' }, `${a.id} (${a.harness}${a.model ? ' ' + a.model : ''}) ${a.state}`))
      : t.agent_id && h('span', { class: 'mono dim' }, `${t.agent_id} (gone)`)],
    ['Tokens', a && `${tok(a.usage?.input_tokens)} in / ${tok(a.usage?.output_tokens)} out` + (a.usage?.cost_usd ? ` ($${a.usage.cost_usd.toFixed(2)})` : '') + ` - ${a.turns || 0} turns`],
    ['Created', t.created_at && `${ago(t.created_at)} by ${t.created_by || '?'} - elapsed ${elapsed(t)}`],
    ['Project', t.project_dir && h('span', null, t.project && h('b', null, t.project, ' '), h('span', { class: 'mono' }, t.project_dir))],
    ['Worktree', t.worktree && h('span', { class: 'mono' }, t.worktree)],
    ['Chain', t.chain?.length && h('span', { class: 'mono' }, t.chain.join(' → '))],
    ['Budget', t.budget && Object.entries(t.budget).filter(([, v]) => v).map(([k, v]) => `${k.replace('max_', '')}: ${v}`).join(', ')],
  ].filter(r => r[1]);
  clear(cur.ui.body,
    t.body ? h('div', { class: 'panel', style: { whiteSpace: 'pre-wrap' } }, t.body)
      : h('div', { class: 'dim', style: { padding: '8px' } }, 'No prompt text on this card.'));
  clear(cur.ui.fields,
    h('dl', { class: 'kv' }, rows.map(([k, v]) => [h('dt', null, k), h('dd', null, v)])),
    t.result && h('div', null, h('h2', null, 'Result'), h('div', { class: 'result' + (/fail|error/i.test(t.outcome || '') ? ' failed' : '') }, t.result)));
}
function renderApproval() {
  const ap = state.approvals.filter(a => a.task_id === cur.id);
  clear(cur.ui.appr, ap.map(a => h('div', { class: 'panel appr' },
    h('div', { class: 'grow' }, h('b', null, 'Approval needed: '), a.summary || `${a.from} ${a.verb} ${a.target}`),
    h('div', { class: 'row' },
      h('button', { class: 'ok', onclick: () => decide(a.id, 'allow') }, 'Approve'),
      h('button', { class: 'danger', onclick: () => decide(a.id, 'block') }, 'Block')))));
}
async function decide(id, d) { await act('approval.decide', { id, decision: d }); await Promise.all([load.approvals(), load.tasks()]); changed(); refetch(); }

function renderQuestions() {
  const answered = new Set(cur.events.filter(e => e.type === 'answer').map(e => e.data?.question_id));
  const qs = cur.events.filter(e => e.type === 'question' && !answered.has(e.data?.question_id) && (!e.to || e.to === 'user'));
  clear(cur.ui.q, qs.map(e => {
    const qid = e.data?.question_id, input = h('input', { type: 'text', placeholder: 'Answer...', style: { flex: 1 } });
    const ans = async text => { if (text && await act('answer', { question_id: qid, text })) refetch(); };
    input.addEventListener('keydown', k => { if (k.key === 'Enter') ans(input.value.trim()); });
    return h('div', { class: 'panel q' },
      h('div', null, h('b', { class: 'mono' }, e.agent || 'agent'), ' asks: ', e.data?.question || e.data?.text),
      h('div', { class: 'row', style: { marginTop: '6px' } },
        (e.data?.options || []).map(o => h('button', { onclick: () => ans(o) }, o)), input,
        h('button', { class: 'primary', onclick: () => ans(input.value.trim()) }, 'Answer')));
  }));
}
function renderThread() {
  const l = cur.ui.thread, bottom = l.scrollHeight - l.scrollTop - l.clientHeight < 40;
  clear(l, cur.thread.length ? cur.thread.map(postLine) : h('div', { class: 'dim', style: { padding: '8px' } }, 'No posts on this card yet.'));
  if (bottom) l.scrollTop = l.scrollHeight;
  renderTabs();
}
const liveAgent = () => { const a = agentById(cur.task.agent_id); return a && a.state !== 'exited' ? a : null; };
function renderActions() {
  const live = !!liveAgent();
  cur.ui.send.disabled = !live;
  cur.ui.abort.disabled = !live;
  // Close stays available on an open card even when its agent is gone: it then just
  // closes the card, so an interrupted worker cannot strand it in Working forever.
  cur.ui.close.disabled = cur.task.state === 'done';
  cur.ui.close.textContent = live ? 'Close' : 'Close card';
  cur.ui.msg.placeholder = live ? `Message to ${cur.task.agent_id}...`
    : cur.task.agent_id ? `No live agent (${cur.task.agent_id} is gone)` : 'No agent assigned to this card yet';
}

function renderTranscript(reset) {
  const ui = cur.ui, evs = cur.events.filter(e => e.type === 'agent.text' || e.type === 'agent.tool');
  const fresh = reset || ui.shown > evs.length;
  if (fresh) { ui.transcript.replaceChildren(); ui.shown = 0; ui.unseenLive = 0; }
  if (!evs.length && !ui.shown) { clear(ui.transcript, h('div', { class: 'dim' }, 'No agent output yet. Text and tool calls stream in here live.')); ui.shown = 0; ui.empty = true; renderTabs(); return; }
  if (ui.empty) { ui.transcript.replaceChildren(); ui.empty = false; }
  const added = evs.slice(ui.shown);
  for (const e of added) ui.transcript.append(tline(e));
  ui.shown = evs.length;
  if (!fresh && cur.tab !== 'live') ui.unseenLive = (ui.unseenLive || 0) + added.length; // history on first load is not "unseen"
  if (ui.follow) ui.transcript.scrollTop = ui.transcript.scrollHeight;
  renderTabs();
}
function tline(e) {
  const d = e.data || {};
  if (e.type === 'agent.text') return h('div', { class: 'tl' }, h('span', { class: 'dim' }, clock(e.ts) + ' '), d.text ?? json(d));
  const name = d.name || d.tool || 'tool', inp = d.input ?? d.args, out = d.output ?? d.result;
  const summary = typeof inp === 'object' && inp ? (inp.command || inp.path || inp.pattern || json(inp)) : inp;
  return h('div', { class: 'tl tool' }, h('span', { class: 'dim' }, clock(e.ts) + ' '), '▸ ', h('b', null, name), ' ', h('span', { class: 'dim' }, String(summary ?? '').slice(0, 160)),
    out != null && h('details', null, h('summary', null, 'output'), json(out)));
}

// ---- actions ------------------------------------------------------------
async function sendMsg() {
  const text = cur.ui.msg.value.trim(); if (!text || !liveAgent()) return;
  const r = await act('send', { to: cur.task.agent_id, text, mode: cur.ui.mode.value, task_id: cur.id });
  if (r) { cur.ui.msg.value = ''; toast(r.delivered === false ? 'Queued (not yet delivered)' : 'Sent'); }
}
async function postComment() {
  const text = cur.ui.comment.value.trim(); if (!text) return;
  cur.ui.comment.value = '';
  if (await act('task.comment', { id: cur.id, text })) refetch();
}
async function agentAct(method) {
  const live = liveAgent();
  if (method === 'close' && !live) {
    if (!confirm('Close this card? Its agent is gone, so there is no worker to terminate.')) return;
    // Broker close on the dead agent closes its open card; if the broker has forgotten
    // the agent entirely, close the card directly.
    try { await rpc('close', { id: cur.task.agent_id }); toast('Closed'); }
    catch { await act('task.update', { id: cur.id, state: 'done', outcome: 'closed' }, 'Closed'); }
  } else {
    if (!confirm(method === 'abort' ? 'Abort the current turn?' : 'Terminate this worker and close the card?')) return;
    await act(method, { id: cur.task.agent_id }, method === 'abort' ? 'Aborted' : 'Closed');
  }
  await Promise.all([load.agents(), load.tasks()]); changed(); refetch();
}
