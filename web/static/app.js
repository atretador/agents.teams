import { h, clear, state, subscribe, loadAll, connect, act, load, tok, usageTokens, setToken, getToken, toast, icon, harnessMark } from './lib.js';
import { board, approvals, channels, leases } from './views.js';
import { settings } from './settings.js';
import { openDrawer, closeDrawer, drawerTaskId } from './drawer.js';

const $header = document.getElementById('header');
const $nav = document.getElementById('nav');
const $main = document.getElementById('main');
const $brand = document.getElementById('brand');
const $controls = document.getElementById('controls');

const ROUTES = [
  ['board', 'Board', board],
  ['approvals', 'Approvals', approvals],
  ['channels', 'Channels', channels],
  ['leases', 'Leases', leases],
  ['settings', 'Settings', settings],
];

function route() {
  const parts = location.hash.replace(/^#\/?/, '').split('/');
  return { name: ROUTES.some(r => r[0] === parts[0]) ? parts[0] : 'board', arg: parts[1] };
}

// ---- brand + global controls (left rail) ----------------------------------
function renderBrand() {
  const mark = document.createElement('span');
  mark.innerHTML = '<svg width="28" height="28" viewBox="0 0 32 32" aria-hidden="true"><rect width="32" height="32" rx="9" fill="var(--accent)"/><path d="M9 22 16 10l7 12" fill="none" stroke="var(--accent-ink)" stroke-width="2.4" stroke-linejoin="round" stroke-linecap="round"/><circle cx="16" cy="10" r="3" fill="var(--accent-ink)"/><circle cx="9" cy="22" r="3" fill="var(--accent-ink)"/><circle cx="23" cy="22" r="3" fill="var(--accent-ink)"/></svg>';
  clear($brand, mark.firstChild, h('span', { class: 'wordmark' }, 'agents', h('span', null, '.teams')));
}
function renderControls() {
  const connLabel = { live: 'Connected', connecting: 'Connecting', reconnecting: 'Reconnecting', unauthorized: 'Bad token', error: 'Connection error' }[state.conn] || state.conn;
  const bad = state.conn !== 'live';
  clear($controls,
    h('div', { class: 'conn', title: 'Live connection to the broker' }, h('span', { class: 'dot ' + (bad ? 'bad' : 'done') }), connLabel),
    h('div', { class: 'switch' + (state.master ? ' on' : ''), role: 'switch', tabindex: 0, 'aria-checked': String(!!state.master),
      title: 'Off = nobody can delegate work',
      onclick: toggleMaster, onkeydown: e => { if (e.key === ' ' || e.key === 'Enter') { e.preventDefault(); toggleMaster(); } } },
      h('span', { class: 'lab' }, 'Delegation', h('span', { class: 'sub' }, state.master ? 'On' : 'Off')),
      h('span', { class: 'track' })),
    h('button', { class: state.paused ? 'paused-on' : '', title: 'Stops new spawns and aborts running workers',
      onclick: async () => { await act('pause.set', { paused: !state.paused }); await load.status(); renderControls(); } },
      icon(state.paused ? 'play' : 'pause', 14), state.paused ? 'Resume workers' : 'Pause all workers'));
}
async function toggleMaster() {
  const on = !state.master; state.master = on; renderControls();
  await act('master.set', { on }); await load.status(); renderControls();
}

// ---- live strip (top) -------------------------------------------------------
const SUBS = {
  board: () => { const n = state.tasks.filter(t => t.state !== 'done').length; return n === 1 ? '1 open task' : `${n} open tasks`; },
  approvals: () => state.approvals.length ? `${state.approvals.length} waiting for you` : 'Nothing waiting',
  channels: () => 'What agents and the broker are saying',
  leases: () => `${state.leases.length} held`,
  settings: () => 'Policy, roles, limits and guidance',
};
// Header layout prefs: whether the agent row and the idle pools are expanded.
const hprefs = { agentsOpen: false, idleOpen: false };
try { Object.assign(hprefs, JSON.parse(localStorage.getItem('at.header') || '{}')); } catch { /* defaults */ }
const saveH = () => { try { localStorage.setItem('at.header', JSON.stringify(hprefs)); } catch { /* storage unavailable */ } };
const STATE_ORDER = { working: 0, waiting_user: 1, waiting_peer: 1, queued: 2, idle: 3 };

function renderHeader() {
  const cur = route().name, def = ROUTES.find(r => r[0] === cur);
  // busy agents first, so the ones that matter stay on the single row
  const live = state.agents.filter(a => a.state !== 'exited')
    .sort((a, b) => (STATE_ORDER[a.state] ?? 3) - (STATE_ORDER[b.state] ?? 3) || a.id.localeCompare(b.id, undefined, { numeric: true }));
  const busy = live.filter(a => a.state === 'working').length;
  const more = h('button', { class: 'ghost small agents-more', hidden: true, 'aria-expanded': String(hprefs.agentsOpen),
    onclick: () => { hprefs.agentsOpen = !hprefs.agentsOpen; saveH(); renderHeader(); } });
  const row = h('div', { class: 'agents' + (hprefs.agentsOpen ? ' open' : '') }, live.length ? live.map(agentChip) : h('span', { class: 'none' }, 'No agents connected'));
  const res = [...state.resources].sort((a, b) => a.name.localeCompare(b.name));
  const isIdle = r => !(r.used ?? 0) && !r.reserved && !state.leases.some(l => l.resource === r.name);
  const idle = res.filter(isIdle), shown = hprefs.idleOpen ? res : res.filter(r => !isIdle(r));
  clear($header,
    h('div', { class: 'hrow' },
      h('div', { class: 'pagehead' }, h('h1', null, def[1]), h('div', { class: 'sub' }, SUBS[cur]())),
      h('div', { class: 'agentbar' },
        live.length > 1 && h('span', { class: 'agents-n', title: `${live.length} agents, ${busy} working` }, `${live.length} agents · ${busy} working`),
        row, more)),
    state.modelsDown.length ? h('div', { class: 'models-down' }, state.modelsDown.map(downChip)) : null,
    res.length ? h('div', { class: 'leasebars' }, shown.map(leaseBar),
      idle.length ? h('button', { class: 'ghost small idle-toggle', title: hprefs.idleOpen ? 'Hide pools nobody is using' : 'Idle: ' + idle.map(r => r.name).join(', '),
        onclick: () => { hprefs.idleOpen = !hprefs.idleOpen; saveH(); renderHeader(); } },
        hprefs.idleOpen ? 'Hide idle' : `+${idle.length} idle`) : null) : null);
  fitAgents(row, more);
}
// The agent row is one line: count the chips that wrapped out of sight and offer them behind "+N".
function fitAgents(row, more) {
  requestAnimationFrame(() => {
    const chips = [...row.querySelectorAll('.agent-chip')];
    if (hprefs.agentsOpen) {
      more.hidden = chips.length < 2 || row.scrollHeight <= 34;
      more.textContent = 'Show fewer';
      return;
    }
    const top = row.getBoundingClientRect().top;
    const hidden = chips.filter(c => c.getBoundingClientRect().top - top > 8).length;
    more.hidden = hidden === 0;
    more.textContent = `+${hidden} more`;
  });
}
window.addEventListener('resize', () => renderHeader());
function agentChip(a) {
  const tip = [`${a.id} (${a.kind})`, `state: ${a.state}`, a.role && `role: ${a.role}`, a.cwd, `tokens: ${tok(usageTokens(a))}`, a.task_id && 'task ' + a.task_id].filter(Boolean).join('\n');
  return h('span', { class: 'agent-chip' + (a.task_id ? ' link' : ''), title: tip, onclick: () => a.task_id && openDrawer(a.task_id) },
    harnessMark(a.harness), h('span', { class: 'mono' }, a.id), h('span', { class: 'dot ' + a.state }),
    a.model && h('span', { class: 'm mono' }, a.model.split('/').pop()));
}
// a model out of the rotation after a provider error: probed every few minutes until it answers
function downChip(d) {
  const at = s => s && !s.startsWith('0001') ? new Date(s).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }) : '';
  const tip = [`${d.label}: out of the rotation since ${at(d.since)}`, `${d.kind}: ${d.reason}`,
    d.last_probe && !d.last_probe.startsWith('0001') ? `last probe ${at(d.last_probe)}: ${d.probe_note || ''}` : 'not probed yet',
    `next probe ${at(d.next_probe)}`].join('\n');
  return h('span', { class: 'down-chip', title: tip },
    h('span', { class: 'dot bad' }), h('span', { class: 'mono' }, d.label), h('span', { class: 'k' }, d.kind.replace('_', ' ')),
    h('button', { class: 'ghost small', title: 'Probe it now', onclick: () => act('models.probe', { entry: d.entry }, 'Probing ' + d.label) }, 'Probe'),
    h('button', { class: 'ghost small', title: 'Put it back in the rotation without a probe', onclick: async () => { await act('models.probe', { entry: d.entry, clear: true }); await load.status(); renderHeader(); } }, 'Clear'));
}
function leaseBar(r) {
  const total = r.total || 1;
  const held = state.leases.filter(l => l.resource === r.name);
  const pct = v => Math.min(100, (v / total) * 100) + '%';
  const used = r.used ?? held.reduce((s, l) => s + (l.amount || 0), 0);
  const full = used + (r.reserved || 0) >= total;
  const tip = [`${r.name}: ${used} used, ${r.reserved || 0} reserved of ${total}`,
    ...held.map(l => `  ${l.owner}${l.worker ? ' via ' + l.worker : ''}: ${l.amount}${l.exclusive ? ' (exclusive)' : ''} - ${l.reason || ''}`)].join('\n');
  return h('div', { class: 'lbar', title: tip },
    h('div', { class: 'lab' }, h('span', { class: 'mono nm' }, r.name), h('span', { class: 'n' }, `${used}${r.reserved ? '+' + r.reserved : ''}/${total}`)),
    h('div', { class: 'bar' + (full ? ' full' : '') }, h('i', { class: 'used', style: { width: pct(used) } }), h('i', { class: 'res', style: { width: pct(r.reserved || 0) } })));
}

function renderNav() {
  const cur = route().name;
  clear($nav, ROUTES.map(([k, label]) =>
    h('a', { href: '#/' + k, class: cur === k ? 'on' : '', 'aria-current': cur === k ? 'page' : null },
      icon(k), h('span', { class: 'txt' }, label),
      k === 'approvals' && state.approvals.length ? h('span', { class: 'badge' }, state.approvals.length) : null)));
}

// ---- main ---------------------------------------------------------------
let lastRoute = null;
function renderMain(force) {
  if (state.authFailed) return renderAuth();
  const r = route();
  const def = ROUTES.find(x => x[0] === r.name);
  const sameView = lastRoute === r.name && !force;
  def[2]($main, sameView);
  lastRoute = r.name;
}
function renderAuth() {
  if ($main.querySelector('.need-token')) return;
  lastRoute = null;
  const inp = h('input', { type: 'text', placeholder: 'Paste token (from ~/.config/agents-teams/token)', style: { width: '100%' } });
  clear($main, h('div', { class: 'panel need-token' }, h('h2', null, 'Token required'),
    h('p', { class: 'dim' }, 'The broker rejected the request. Paste the API token, or open the dashboard with ', h('code', null, '?token=...'), '.'),
    inp, h('div', { class: 'row', style: { marginTop: '8px' } },
      h('button', { class: 'primary', onclick: () => { setToken(inp.value.trim()); location.reload(); } }, 'Save token'))));
}

function renderAll() { renderHeader(); renderNav(); renderControls(); renderMain(); }
subscribe(renderAll);
window.addEventListener('hashchange', () => { renderHeader(); renderNav(); renderMain(true); });
window.addEventListener('keydown', e => { if (e.key === 'Escape') closeDrawer(); });
setInterval(() => { renderHeader(); const r = route().name; if (r === 'board' && !drawerTaskId()) renderMain(); }, 15000); // refresh elapsed times / lease ttl

// ---- boot ---------------------------------------------------------------
renderBrand();
renderAll();
await loadAll();
if (!state.authFailed) connect();
renderAll();
