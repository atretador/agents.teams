// Small helpers: DOM builder, formatting, API client, store.

export function h(tag, attrs, ...kids) {
  const el = document.createElement(tag);
  if (attrs) for (const [k, v] of Object.entries(attrs)) {
    if (v == null || v === false) continue;
    if (k === 'class') el.className = v;
    else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else if (k === 'value') el.value = v;
    else if (k === 'checked' || k === 'disabled' || k === 'selected' || k === 'hidden') el[k] = v;
    else if (k === 'style' && typeof v === 'object') Object.assign(el.style, v);
    else el.setAttribute(k, v === true ? '' : v);
  }
  add(el, kids);
  return el;
}
function add(el, kids) {
  for (const k of kids.flat(Infinity)) {
    if (k == null || k === false) continue;
    el.append(k.nodeType ? k : document.createTextNode(String(k)));
  }
}
export function clear(el, ...kids) { el.replaceChildren(); add(el, kids); return el; }

const ICONS = {
  board: '<rect x="2.5" y="3" width="4" height="10" rx="1.2"/><rect x="9.5" y="3" width="4" height="6" rx="1.2"/>',
  approvals: '<path d="M8 2 3 4v4c0 3 2.2 5 5 6 2.8-1 5-3 5-6V4L8 2Z"/><path d="m5.8 8 1.6 1.6L10.4 6.6"/>',
  channels: '<path d="M6 2.5 4.8 13.5M11.2 2.5 10 13.5M3 6h10.5M2.5 10H13"/>',
  leases: '<path d="M2.5 11a5.5 5.5 0 1 1 11 0"/><path d="m8 11 2.6-3.6"/>',
  projects: '<path d="M2.5 12.5v-9h3.8l1.5 1.8h5.7v7.2Z"/>',
  settings: '<path d="M3 4.5h6M12 4.5h1M3 11.5h1M7 11.5h6"/><circle cx="10.5" cy="4.5" r="1.5"/><circle cx="5.5" cy="11.5" r="1.5"/>',
  close: '<path d="m4 4 8 8M12 4l-8 8"/>',
  plus: '<path d="M8 3v10M3 8h10"/>',
  check: '<path d="m3.5 8.5 3 3 6-7"/>',
  right: '<path d="m6 4 4 4-4 4"/>',
  palette: '<circle cx="8" cy="8" r="5.5"/><circle cx="5.8" cy="7" r=".6" fill="currentColor"/><circle cx="8.4" cy="5.4" r=".6" fill="currentColor"/><circle cx="10.6" cy="7.6" r=".6" fill="currentColor"/>',
  up: '<path d="m4 10 4-4 4 4"/>',
  down: '<path d="m4 6 4 4 4-4"/>',
  pause: '<path d="M5.5 3.5v9M10.5 3.5v9"/>',
  lock: '<rect x="3.5" y="7" width="9" height="6.5" rx="1.5"/><path d="M5.5 7V5.2a2.5 2.5 0 0 1 5 0V7"/>',
  cog: '<circle cx="8" cy="8" r="2.2"/><path d="M8 1.8v1.9M8 12.3v1.9M1.8 8h1.9M12.3 8h1.9M3.6 3.6l1.3 1.3M11.1 11.1l1.3 1.3M12.4 3.6l-1.3 1.3M4.9 11.1l-1.3 1.3"/>',
  play: '<path d="M5 3.5v9l7-4.5-7-4.5Z"/>',
};
export function icon(name, size = 16) {
  const s = document.createElement('span');
  s.className = 'ico';
  s.innerHTML = `<svg width="${size}" height="${size}" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">${ICONS[name] || ''}</svg>`;
  return s;
}
const HARNESS = { claude: ['C', 'claude'], pi: ['π', 'pi'], opencode: ['O', 'opencode'], codex: ['X', 'codex'] };
export function harnessMark(name) {
  const [g, cls] = HARNESS[name] || [(name || '?').slice(0, 1).toUpperCase(), 'other'];
  const s = document.createElement('span');
  s.className = 'hm hm-' + cls; s.title = name || ''; s.textContent = g;
  return s;
}

export const esc = s => String(s ?? '');
export function ago(ts) {
  if (!ts) return '';
  const s = Math.max(0, (Date.now() - Date.parse(ts)) / 1000);
  return dur(s) + ' ago';
}
export function dur(s) {
  s = Math.round(s);
  if (s < 60) return s + 's';
  if (s < 3600) return Math.floor(s / 60) + 'm' + (s % 60 ? String(s % 60).padStart(2, '0') + 's' : '');
  if (s < 86400) return Math.floor(s / 3600) + 'h' + String(Math.floor((s % 3600) / 60)).padStart(2, '0') + 'm';
  return Math.floor(s / 86400) + 'd';
}
export function clock(ts) {
  const d = new Date(ts);
  return isNaN(d) ? '' : d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false });
}
export function tok(n) {
  n = n || 0;
  return n >= 1e6 ? (n / 1e6).toFixed(1) + 'M' : n >= 1e3 ? (n / 1e3).toFixed(n >= 1e4 ? 0 : 1) + 'k' : String(n);
}
export function usageTokens(a) { const u = a?.usage; return u ? (u.input_tokens || 0) + (u.output_tokens || 0) : 0; }
export function json(v) { try { return typeof v === 'string' ? v : JSON.stringify(v, null, 1); } catch { return String(v); } }

export function toast(msg, err) {
  const t = h('div', { class: 'toast' + (err ? ' err' : '') }, msg);
  document.getElementById('toasts').append(t);
  setTimeout(() => t.remove(), err ? 7000 : 3000);
}

// ---- API -----------------------------------------------------------------

let token = '';
try {
  const u = new URL(location.href);
  const q = u.searchParams.get('token');
  if (q) {
    localStorage.setItem('at.token', q);
    u.searchParams.delete('token');
    history.replaceState(null, '', u.pathname + (u.search || '') + u.hash);
  }
  token = localStorage.getItem('at.token') || '';
} catch { /* storage unavailable */ }
export const getToken = () => token;
export function setToken(t) { token = t; try { localStorage.setItem('at.token', t); } catch {} }

export class RpcError extends Error {
  constructor(code, message) { super(message); this.code = code; }
}
export async function rpc(method, params = {}) {
  let res;
  try {
    res = await fetch('/rpc', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', ...(token ? { Authorization: 'Bearer ' + token } : {}) },
      body: JSON.stringify({ method, params }),
    });
  } catch (e) { throw new RpcError('network', 'cannot reach broker: ' + e.message); }
  if (res.status === 401) throw new RpcError('unauthorized', 'bad or missing token');
  const body = await res.json();
  if (body.error) throw new RpcError(body.error.code, body.error.message);
  return body.result;
}
// call + toast on failure; returns result or undefined
export async function act(method, params, okMsg) {
  try { const r = await rpc(method, params); if (okMsg) toast(okMsg); return r ?? {}; }
  catch (e) { toast(`${method}: ${e.message}`, true); return undefined; }
}

// ---- Store ---------------------------------------------------------------

export const state = {
  conn: 'connecting', authFailed: false,
  agents: [], tasks: [], approvals: [], leases: [], resources: [], projects: [], unregistered: [],
  paused: false, modelsDown: [],
  channels: { ops: [], lobby: [] },
  config: null, toml: '',
  lastSeq: 0,
};
const listeners = new Set(), eventListeners = new Set();
export const subscribe = f => { listeners.add(f); return () => listeners.delete(f); };
export const onEvent = f => { eventListeners.add(f); return () => eventListeners.delete(f); };
let queued = false;
export function changed() {
  if (queued) return;
  queued = true;
  requestAnimationFrame(() => { queued = false; listeners.forEach(f => f()); });
}

const debounced = {};
function later(key, fn, ms = 150) {
  clearTimeout(debounced[key]);
  debounced[key] = setTimeout(async () => { try { await fn(); } catch (e) { handleErr(e); } changed(); }, ms);
}
function handleErr(e) {
  if (e.code === 'unauthorized') { state.authFailed = true; state.conn = 'unauthorized'; }
}

export const load = {
  async status() { const r = await rpc('status'); state.paused = r.paused; state.modelsDown = r.models_down || []; },
  async tasks() { state.tasks = (await rpc('task.list', { limit: 500 })).tasks || []; },
  async agents() { state.agents = (await rpc('agents.list', { all: true })).agents || []; },
  async approvals() { state.approvals = (await rpc('approval.list')).approvals || []; },
  async leases() { const r = await rpc('lease.status'); state.leases = r.leases || []; state.resources = r.resources || []; },
  async projects() { const r = await rpc('project.list'); state.projects = r.projects || []; state.unregistered = r.unregistered || []; },
  async channel(c) { state.channels[c] = (await rpc('channel.read', { channel: c, limit: 200 })).posts || []; },
  async config() { const r = await rpc('config.get'); state.config = r.config; state.toml = r.toml || ''; },
};

export async function loadAll() {
  try {
    await Promise.all([load.status(), load.tasks(), load.agents(), load.approvals(), load.leases(), load.projects(),
      load.channel('ops'), load.channel('lobby'), load.config()]);
    state.authFailed = false;
  } catch (e) { handleErr(e); if (e.code !== 'unauthorized') state.conn = 'error'; }
  changed();
}

function apply(ev) {
  state.lastSeq = Math.max(state.lastSeq, ev.seq || 0);
  const t = ev.type || '';
  if (t.startsWith('agent.')) {
    if (t === 'agent.usage' && ev.data?.usage) {
      const a = state.agents.find(x => x.id === ev.agent);
      if (a) a.usage = ev.data.usage;
    }
    if (t !== 'agent.text' && t !== 'agent.tool') later('agents', load.agents);
    if (t === 'agent.registered' || t === 'agent.exited' || t === 'agent.project') later('projects', load.projects);
    if (t === 'agent.usage') changed();
  } else if (t.startsWith('task.')) {
    later('tasks', load.tasks);
    if (t === 'task.result') later('agents', load.agents);
  } else if (t === 'post') {
    const p = ev.data;
    const ch = p?.channel;
    if (ch === 'ops' || ch === 'lobby') {
      if (p.id && !state.channels[ch].some(x => x.id === p.id)) { state.channels[ch].push(p); changed(); }
      else if (!p?.id) later('ch' + ch, () => load.channel(ch));
    }
  } else if (t.startsWith('approval.')) {
    later('approvals', load.approvals); later('tasks', load.tasks);
  } else if (t.startsWith('lease.')) {
    later('leases', load.leases); later('projects', load.projects);
  } else if (t === 'config.changed') {
    later('config', load.config); later('projects', load.projects);
  } else if (t === 'pause.changed') {
    if ('paused' in (ev.data || {})) state.paused = !!ev.data.paused;
    later('status', load.status); changed();
  } else if (t.startsWith('model.')) {
    later('status', load.status);
  } else if (t === 'question' || t === 'answer' || t === 'message') {
    later('tasks', load.tasks);
    later('agents', load.agents);
  }
  eventListeners.forEach(f => f(ev));
}

const EVENT_TYPES = ['agent.registered', 'agent.state', 'agent.exited', 'agent.project', 'agent.text', 'agent.tool', 'agent.usage',
  'message', 'question', 'answer', 'task.created', 'task.updated', 'task.result', 'post',
  'approval.requested', 'approval.decided', 'policy.denied', 'lease.granted', 'lease.released',
  'lease.expired', 'lease.resized', 'config.changed', 'pause.changed',
  'task.failover', 'model.down', 'model.probe', 'model.up'];

let es = null, backoff = 1000, hadOpen = false;
export function connect() {
  if (es) es.close();
  state.conn = 'connecting'; changed();
  es = new EventSource(`/events?since=${state.lastSeq}&token=${encodeURIComponent(token)}`);
  es.onopen = async () => {
    backoff = 1000; state.conn = 'live';
    if (hadOpen) await loadAll(); // missed events while down: resync
    hadOpen = true; changed();
  };
  for (const t of EVENT_TYPES) es.addEventListener(t, m => {
    try { apply(JSON.parse(m.data)); } catch (e) { console.error('bad event', t, e); }
  });
  es.onmessage = m => { try { apply(JSON.parse(m.data)); } catch {} };
  es.onerror = () => {
    es.close(); es = null;
    state.conn = 'reconnecting'; changed();
    setTimeout(connect, backoff);
    backoff = Math.min(backoff * 2, 15000);
  };
}

export const agentById = id => state.agents.find(a => a.id === id);
