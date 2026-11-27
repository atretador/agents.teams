import { h, clear, state, rpc, load, changed, toast, icon, harnessMark } from './lib.js';

let selCaller = '', selRole = '';
let draft = null, base = '', tab = 'grants', error = '', root = null, body = null, bar = null, rawText = null;
const PROFILES = ['read-only', 'read-web', 'shell', 'edit-worktree', 'full'];
const CLASSES = ['local', 'cloud', 'claude'];
const VERBS = ['delegate', 'create_task', 'message', 'ask_user'];
const SAVE_PATHS = ['policy.ask_timeout', 'policy.max_depth', 'policy.max_hops', 'policy.rules', 'classes', 'limits', 'roles', 'grants',
  'guidance', 'resources', 'retention', 'notify', 'workers'];
const get = (o, p) => p.split('.').reduce((a, k) => a?.[k], o);

function normalize(c) {
  const o = structuredClone(c);
  for (const g of Object.values(o.grants || {})) for (const [k, v] of Object.entries(g.when || {})) if (!v) delete g.when[k];
  for (const g of Object.values(o.grants || {})) { g.roles ||= []; }
  for (const r of o.policy?.rules || []) for (const k of ['max_concurrent', 'max_per_hour']) if (!r[k]) delete r[k];
  for (const r of Object.values(o.roles || {})) r.models = (r.models || []).map(s => s.trim()).filter(Boolean);
  return o;
}
// canonical string for comparisons: ignores null / empty / zero so UI defaults don't count as edits
const canon = o => JSON.stringify(o, (k, v) => (v == null || v === '' || v === 0 || (Array.isArray(v) && !v.length) ||
  (typeof v === 'object' && !Array.isArray(v) && !Object.keys(v).length)) ? undefined : v);
const dirty = () => draft && canon(normalize(draft)) !== base;
function reset() { draft = structuredClone(state.config); base = canon(normalize(draft)); error = ''; }

export function settings(r, same) {
  root = r;
  if (!state.config) { clear(r, h('div', { class: 'empty' }, 'Config not loaded.')); return; }
  if (!draft) reset();
  else if (!dirty() && canon(normalize(state.config)) !== base) { reset(); same = false; }
  if (same && body && root.contains(body)) { updateBar(); return; }
  clear(r,
    h('div', { class: 'tabs' }, [['grants', 'Grants'], ['policy', 'Policy rules'], ['roles', 'Roles'], ['limits', 'Limits & resources'], ['guidance', 'Guidance'], ['raw', 'Raw TOML']]
      .map(([k, l]) => h('button', { class: tab === k ? 'on' : '', onclick: () => { tab = k; error = ''; render(); } }, l))),
    body = h('div'),
    bar = h('div', { class: 'savebar' }));
  render();
}

function render() {
  if (!root) return;
  root.querySelectorAll('.tabs button').forEach((b, i) => b.classList.toggle('on', ['grants', 'policy', 'roles', 'limits', 'guidance', 'raw'][i] === tab));
  const views = { grants, policy, roles, limits, guidance, raw };
  const sc = root.scrollTop;
  clear(body, views[tab]());
  updateBar();
  root.scrollTop = sc;
}
function updateBar() {
  if (!bar) return;
  if (tab === 'raw') return clear(bar, error && h('span', { class: 'err' }, error));
  const d = dirty();
  clear(bar,
    h('button', { class: 'primary', disabled: !d, onclick: save }, 'Save changes'),
    h('button', { disabled: !d, onclick: () => { reset(); render(); } }, 'Discard'),
    h('span', { class: 'dim' }, d ? 'Unsaved changes' : 'Saved'),
    error && h('span', { class: 'err' }, error));
}

async function save() {
  const nd = normalize(draft), nb = normalize(state.config);
  error = '';
  for (const p of SAVE_PATHS) {
    if (canon(get(nd, p)) === canon(get(nb, p))) continue;
    try {
      const r = await rpc('config.set', { path: p, value: get(nd, p) });
      state.config = r.config
    } catch (e) { error = `${p}: ${e.message}`; updateBar(); return; }
  }
  await load.config(); reset(); toast('Config saved'); render(); changed();
}

// ---- bound inputs -------------------------------------------------------
const bump = () => updateBar();
function text(o, k, attrs = {}) { return h('input', { type: 'text', value: o[k] ?? '', ...attrs, oninput: e => { o[k] = e.target.value; bump(); } }); }
function num(o, k, attrs = {}) {
  return h('input', { type: 'number', min: 0, value: o[k] || '', ...attrs, oninput: e => { const v = e.target.value; o[k] = v === '' ? 0 : parseInt(v, 10); bump(); } });
}
function sel(o, k, opts, attrs = {}) {
  return h('select', { ...attrs, onchange: e => { o[k] = e.target.value; bump(); } },
    opts.map(v => h('option', { value: v, selected: (o[k] ?? '') === v }, v === '' ? '(any)' : v)));
}
function area(o, k, rows = 3) { return h('textarea', { rows, value: o[k] ?? '', oninput: e => { o[k] = e.target.value; bump(); } }); }
function field(label, el, sub) { return h('div', { class: 'field' }, h('label', null, label), h('div', null, el, sub && h('div', { class: 'sub' }, sub))); }
const btn = (label, fn, cls = '') => h('button', { class: 'small ' + cls, onclick: fn }, label);

// ---- shared bits --------------------------------------------------------
const PALETTE = ['#8c9bff', '#3fc8ea', '#4fd6a0', '#ffb454', '#ff6b72', '#f08ab5', '#c08cff', '#e0a96d', '#9ad94f', '#7b86a8'];
const hash = s => [...s].reduce((a, c) => (a * 31 + c.charCodeAt(0)) >>> 0, 7);
const roleColor = n => draft.roles?.[n]?.color || PALETTE[hash(n) % PALETTE.length];
const selL = (o, k, opts, attrs = {}) => h('select', { ...attrs, onchange: e => { o[k] = e.target.value; bump(); } },
  opts.map(([v, l]) => h('option', { value: v, selected: (o[k] ?? '') === v }, l)));
const lf = (label, el, sub) => h('label', { class: 'lf' }, h('span', { class: 'lt' }, label), el, sub && h('span', { class: 'sub' }, sub));

function callerInfo(c) {
  const base = c.split(':')[0];
  const names = { user: 'You', claude: 'Claude Code', pi: 'pi sessions', opencode: 'opencode sessions', spawned: 'Spawned workers' };
  return { title: c === 'claude' ? 'Claude Code' : (names[base] && (c.includes(':') || base === 'user') ? names[base] : c), base };
}

// ---- grants: pick who, then switch roles on or off ----------------------
function grants() {
  const callers = Object.keys(draft.grants);
  if (!callers.includes(selCaller)) selCaller = callers.find(c => c !== 'user') || callers[0] || '';
  const roleNames = Object.keys(draft.roles || {});
  const g = draft.grants[selCaller];
  const locked = selCaller === 'user';
  if (g) { g.roles ||= []; g.when ||= {}; }
  const all = !!g && (locked || g.roles.includes('*'));
  const count = c => { const x = draft.grants[c]; return c === 'user' || x.roles?.includes('*') ? 'All roles' : `${(x.roles || []).filter(r => r in draft.roles).length} of ${roleNames.length} roles`; };
  const toggle = r => {
    if (!g || locked) return;
    g.roles = g.roles.includes(r) ? g.roles.filter(x => x !== r) : [...g.roles, r];
    if (!g.roles.includes(r)) delete g.when[r];
    render();
  };
  const roleCard = (name, desc, color, on, implied, click) => h('button', {
    class: 'rolecard pick' + (on ? ' on' : '') + (implied ? ' implied' : ''), style: `--rc:${color}`, 'aria-pressed': String(on), onclick: implied ? null : click },
    h('span', { class: 'rc-check' }, on ? icon('check', 14) : null),
    h('span', { class: 'rc-name' }, name), h('span', { class: 'rc-desc' }, desc || 'No description yet. Add one on the Roles tab.'));
  const addIn = h('input', { type: 'text', placeholder: 'e.g. pi:* or claude-2', style: { width: '200px' } });
  return h('div', null,
    h('p', { class: 'lede' }, 'Choose who is asking, then switch on the roles they can see and delegate to. What each role does lives on the Roles tab.'),
    h('div', { class: 'cardgrid callers' }, callers.map(c => {
      const i = callerInfo(c);
      return h('button', { class: 'callercard' + (c === selCaller ? ' on' : ''), 'aria-pressed': String(c === selCaller), onclick: () => { selCaller = c; render(); } },
        harnessMark(i.base), h('span', { class: 'cc-t' }, i.title), h('span', { class: 'cc-s' }, count(c)), h('span', { class: 'cc-p mono' }, c));
    })),
    g ? h('div', null,
      h('div', { class: 'sechead' }, h('h2', null, `Roles for ${callerInfo(selCaller).title}`),
        locked ? h('span', { class: 'sub' }, 'You can always use every role.') : h('span', { class: 'sub' }, 'Click a card to switch it on or off.')),
      h('div', { class: 'cardgrid roles' },
        roleCard('All roles', 'Every role, including any you add later.', 'var(--accent)', all, locked, () => toggle('*')),
        roleNames.map(n => roleCard(n, draft.roles[n].description, roleColor(n), all || g.roles.includes(n), all, () => toggle(n)))),
      !roleNames.length && h('div', { class: 'empty' }, 'No roles yet. Create one on the Roles tab.')) :
      h('div', { class: 'empty' }, 'No callers yet. Add one below.'),
    h('div', { class: 'row addrow' }, addIn, h('button', { onclick: () => {
      const k = addIn.value.trim(); if (!k) return;
      if (draft.grants[k]) return toast('That caller already exists', true);
      draft.grants[k] = { roles: [], when: {} }; selCaller = k; render(); } }, 'Add caller'),
      g && !locked && h('button', { class: 'danger', style: { marginLeft: 'auto' }, onclick: () => {
        if (confirm(`Remove all grants for ${selCaller}?`)) { delete draft.grants[selCaller]; render(); } } }, `Remove ${selCaller}`)));
}

// ---- policy: one card per rule, read top to bottom ----------------------
const VERB_TEXT = { delegate: 'delegating', create_task: 'creating a task', message: 'messaging', ask_user: 'asking you' };
function ruleSummary(r) {
  const who = r.from && r.from !== '*' ? r.from : 'Anyone';
  const what = VERB_TEXT[r.verb] || 'doing anything';
  const to = r.to ? ` to ${r.to}` : r.to_class ? ` to ${r.to_class} workers` : '';
  const prof = r.profile ? ` with ${r.profile} access` : '';
  return h('span', null, h('b', null, who), ` ${what}${to}${prof}`);
}
function ruleCard(r, i, rules, mv) {
  const act = r.action || 'allow';
  const seg = h('div', { class: 'seg', role: 'group', 'aria-label': 'Decision' }, [['allow', 'Allow'], ['ask', 'Ask me'], ['deny', 'Deny']].map(([v, l]) =>
    h('button', { class: v + (act === v ? ' on' : ''), 'aria-pressed': String(act === v), onclick: () => { r.action = v; render(); } }, l)));
  return h('div', { class: 'rule ' + act },
    h('div', { class: 'rule-h' }, h('span', { class: 'rule-n', title: 'Rules are checked in this order' }, i + 1),
      h('div', { class: 'rule-sum' }, ruleSummary(r)), seg,
      h('div', { class: 'rule-tools' },
        h('button', { class: 'ghost small', title: 'Move up', 'aria-label': 'Move up', disabled: i === 0, onclick: () => mv(i, -1) }, icon('up', 14)),
        h('button', { class: 'ghost small', title: 'Move down', 'aria-label': 'Move down', disabled: i === rules.length - 1, onclick: () => mv(i, 1) }, icon('down', 14)),
        h('button', { class: 'ghost small danger', title: 'Delete rule', 'aria-label': 'Delete rule', onclick: () => { rules.splice(i, 1); render(); } }, icon('close', 14)))),
    h('div', { class: 'rule-grid' },
      lf('Who asks', text(r, 'from', { placeholder: 'anyone' })),
      lf('Action', selL(r, 'verb', [['', 'Any'], ['delegate', 'Delegate'], ['create_task', 'Create task'], ['message', 'Message'], ['ask_user', 'Ask you']])),
      lf('Delegating to', text(r, 'to', { placeholder: 'any role or agent' })),
      lf('Model class', selL(r, 'to_class', [['', 'Any'], ...CLASSES.map(c => [c, c])])),
      lf('Access profile', selL(r, 'profile', [['', 'Any'], ...PROFILES.map(c => [c, c])])),
      lf('Project folder', text(r, 'project', { placeholder: 'any' })),
      lf('Max at once', num(r, 'max_concurrent', { placeholder: 'no limit' })),
      lf('Max per hour', num(r, 'max_per_hour', { placeholder: 'no limit' })),
      lf('If denied', selL(r, 'fallback', [['', 'Do nothing'], ['create_task', 'Make it a backlog task']]))),
    lf('Note', text(r, 'note', { placeholder: 'Why this rule exists (optional)' })));
}
function policy() {
  const rules = draft.policy.rules ||= [];
  const mv = (i, d) => { const j = i + d; if (j < 0 || j >= rules.length) return; [rules[i], rules[j]] = [rules[j], rules[i]]; render(); };
  return h('div', null,
    h('div', { class: 'panel limitrow' },
      lf('Ask timeout', text(draft.policy, 'ask_timeout', { style: { width: '90px' } }), 'An unanswered request is denied after this long'),
      lf('Max depth', num(draft.policy, 'max_depth', { style: { width: '90px' } }), 'How deep workers can spawn workers'),
      lf('Max hops', num(draft.policy, 'max_hops', { style: { width: '90px' } }), 'How far a request can be passed along')),
    h('p', { class: 'lede' }, 'The first rule that matches a request decides it. Leave a field empty to match anything, and use ', h('code', null, '*'), ' as a wildcard (', h('code', null, 'pi:*'), ' matches every pi session). An allow that goes over its limits queues the request.'),
    rules.length ? h('div', { class: 'rules-list' }, rules.map((r, i) => ruleCard(r, i, rules, mv))) :
      h('div', { class: 'empty' }, 'No rules. Everything falls through to the broker default.'),
    h('div', { class: 'row', style: { marginTop: '12px' } }, h('button', { onclick: () => { rules.push({ from: '*', to: '', action: 'ask' }); render(); } }, icon('plus', 14), 'Add rule')));
}

// ---- roles: create, edit, recolour, remove ------------------------------
function renameRole(old, nu) {
  nu = nu.trim();
  if (!nu || nu === old) return false;
  if (draft.roles[nu]) { toast('A role named ' + nu + ' already exists', true); return false; }
  draft.roles = Object.fromEntries(Object.entries(draft.roles).map(([k, v]) => [k === old ? nu : k, v]));
  for (const g of Object.values(draft.grants || {})) {
    g.roles = (g.roles || []).map(r => r === old ? nu : r);
    if (g.when && old in g.when) { g.when[nu] = g.when[old]; delete g.when[old]; }
  }
  for (const r of draft.policy.rules || []) if (r.to === 'role:' + old) r.to = 'role:' + nu;
  selRole = nu; return true;
}
function roles() {
  const names = Object.keys(draft.roles);
  if (!names.includes(selRole)) selRole = names[0] || '';
  const r = draft.roles[selRole];
  const addRole = () => {
    let n = 'new-role', i = 2; while (draft.roles[n]) n = 'new-role-' + i++;
    draft.roles[n] = { description: '', profile: 'read-only', models: ['opencode:opencode/deepseek-v4.1-flash-free'], guidance: '', budget: {} };
    selRole = n; render();
  };
  let editor = h('div', { class: 'empty' }, 'No roles yet. Create the first one.');
  if (r) {
    r.budget ||= {};
    const color = roleColor(selRole);
    const nameIn = h('input', { type: 'text', value: selRole, style: { maxWidth: '260px' }, onchange: e => { if (renameRole(selRole, e.target.value)) render(); else e.target.value = selRole; } });
    const models = h('textarea', { rows: Math.max(2, (r.models || []).length), value: (r.models || []).join('\n'), oninput: e => { r.models = e.target.value.split('\n'); bump(); } });
    const swatches = h('div', { class: 'swatches' }, PALETTE.map(c => h('button', { class: 'sw' + (c.toLowerCase() === color.toLowerCase() ? ' on' : ''), style: `--c:${c}`, title: c, 'aria-label': 'Colour ' + c,
        onclick: () => { r.color = c; render(); } })),
      h('input', { type: 'color', value: /^#[0-9a-f]{6}$/i.test(color) ? color : '#8c9bff', title: 'Custom colour', onchange: e => { r.color = e.target.value; render(); } }));
    editor = h('div', { class: 'panel roleed', style: `--rc:${color}` },
      h('div', { class: 'row sp' }, h('h2', { style: { margin: 0 } }, 'Edit role'),
        h('button', { class: 'danger small', onclick: () => {
          if (!confirm(`Delete the ${selRole} role? Callers lose access to it.`)) return;
          for (const g of Object.values(draft.grants || {})) { g.roles = (g.roles || []).filter(x => x !== selRole); if (g.when) delete g.when[selRole]; }
          delete draft.roles[selRole]; render(); } }, 'Delete role')),
      field('Name', nameIn, 'Callers see this name in at_guide() and rules use it as role:name'),
      field('Colour', swatches),
      field('When to use', area(r, 'description', 2), 'Shown to the agents that can delegate to this role'),
      field('Prompt', area(r, 'guidance', 5), 'Added to the worker\'s system prompt'),
      field('Access', sel(r, 'profile', PROFILES), 'What tools the worker may use'),
      field('Models', models, 'One per line as harness:model, tried in order. For example pi:local/fast-model or opencode:opencode/deepseek-v4.1-flash-free'),
      field('Budget', h('div', { class: 'row' }, lf('Turns', num(r.budget, 'max_turns', { style: { width: '84px' } })), lf('Minutes', num(r.budget, 'max_minutes', { style: { width: '84px' } })), lf('Tokens', num(r.budget, 'max_tokens', { style: { width: '110px' } })))));
  }
  return h('div', null,
    h('div', { class: 'cardgrid roles' },
      names.map(n => h('button', { class: 'rolecard pick' + (n === selRole ? ' on sel' : ''), style: `--rc:${roleColor(n)}`, 'aria-pressed': String(n === selRole), onclick: () => { selRole = n; render(); } },
        h('span', { class: 'rc-name' }, n), h('span', { class: 'rc-desc' }, draft.roles[n].description || 'No description yet.'),
        h('span', { class: 'rc-meta' }, h('span', { class: 'tag' }, draft.roles[n].profile), h('span', { class: 'sub' }, ((m) => m + (m === 1 ? ' model' : ' models'))((draft.roles[n].models || []).filter(Boolean).length))))),
      h('button', { class: 'rolecard newcard', onclick: addRole }, icon('plus', 18), h('span', { class: 'rc-name' }, 'New role'))),
    editor);
}

// ---- limits / resources / retention / notify -----------------------------
function retention(o, k) {
  const v = o[k] || 'forever', mode = v === 'forever' || v === 'off' ? v : 'days', n = parseInt(v, 10) || 30;
  const numEl = h('input', { type: 'number', min: 1, value: n, style: { width: '70px' }, hidden: mode !== 'days', oninput: e => { o[k] = (e.target.value || 1) + 'd'; bump(); } });
  return h('div', { class: 'row' }, h('select', { onchange: e => {
    const m = e.target.value; numEl.hidden = m !== 'days'; o[k] = m === 'days' ? (numEl.value || 30) + 'd' : m; bump(); } },
    ['forever', 'days', 'off'].map(m => h('option', { value: m, selected: m === mode }, m === 'days' ? 'keep N days' : m))), numEl);
}
function limits() {
  const lc = draft.limits.class ||= {}, res = draft.resources ||= {}, addC = h('input', { type: 'text', placeholder: 'class', style: { width: '90px' } }), addR = h('input', { type: 'text', placeholder: 'resource name, e.g. gpu', style: { width: '220px' } });
  const classNames = [...new Set([...CLASSES, ...Object.keys(lc)])];
  return h('div', null,
    h('h2', null, 'Concurrent workers'),
    h('div', { class: 'panel' }, h('div', { class: 'row' }, classNames.map(c => h('span', { class: 'row' }, h('span', { class: 'tag' }, c), num(lc, c, { style: { width: '56px' } }))),
      h('span', null, 'total'), num(draft.limits, 'max_spawned', { style: { width: '56px' } })),
      h('div', { class: 'sub' }, 'Spawned workers per model class (local shares one GPU, so keep it low).')),
    h('h2', null, 'Resources'),
    Object.keys(res).length ? h('div', { class: 'tablewrap' }, h('table', { class: 'rules' },
      h('thead', null, h('tr', null, ['name', 'kind', 'total', 'reserved', 'unit', 'note', ''].map(x => h('th', null, x)))),
      h('tbody', null, Object.entries(res).map(([n, r]) => h('tr', null, h('td', { class: 'mono' }, n),
        h('td', null, sel(r, 'kind', ['counted', 'exclusive'])), h('td', null, num(r, 'total', { style: { width: '70px' } })),
        h('td', null, num(r, 'reserved', { style: { width: '70px' } })), h('td', null, text(r, 'unit', { style: { width: '70px' } })),
        h('td', null, text(r, 'note')), h('td', null, btn('✕', () => { delete res[n]; render(); }, 'danger'))))))) : h('div', { class: 'empty' }, 'No resources.'),
    h('div', { class: 'row', style: { marginTop: '8px' } }, addR, h('button', { onclick: () => { const k = addR.value.trim(); if (k && !res[k]) { res[k] = { kind: 'counted', total: 1, reserved: 0 }; render(); } } }, 'Add resource'),
      h('span', { class: 'sub' }, 'reserved = standing reservation, e.g. VRAM held by loaded local models')),
    h('h2', null, 'Retention'),
    h('div', { class: 'panel' }, field('Audit log', retention(draft.retention, 'audit')), field('Transcripts', retention(draft.retention, 'transcripts'), 'Pruning keeps a stub (agent, card, tokens, outcome)')),
    h('h2', null, 'Notifications'),
    h('div', { class: 'panel' },
      field('Desktop', h('label', { class: 'row' }, h('input', { type: 'checkbox', checked: !!draft.notify.desktop, onchange: e => { draft.notify.desktop = e.target.checked; bump(); } }), 'notify-send on approval requests')),
      field('Agents Away', sel(draft.notify, 'agents_away', ['never', 'always']), 'Push approvals to the phone')),
    h('h2', null, 'Workers'),
    h('div', { class: 'panel' }, field('Idle timeout', text(draft.workers, 'idle_timeout', { style: { width: '90px' } })),
      field('Worktree root', text(draft.workers, 'worktree_root')), field('Claude model', text(draft.workers, 'claude_model'))));
}

// ---- guidance -----------------------------------------------------------
function mapEditor(o, k, label, ph) {
  const m = o[k] ||= {}, addIn = h('input', { type: 'text', placeholder: ph });
  return h('div', null, h('h2', null, label),
    Object.keys(m).length ? Object.keys(m).map(key => h('div', { class: 'panel' }, h('div', { class: 'row sp' }, h('b', { class: 'mono' }, key), btn('✕', () => { delete m[key]; render(); }, 'danger')), area(m, key, 3))) : h('div', { class: 'empty' }, 'None.'),
    h('div', { class: 'row' }, addIn, h('button', { onclick: () => { const v = addIn.value.trim(); if (v && !(v in m)) { m[v] = ''; render(); } } }, 'Add')));
}
function guidance() {
  const g = draft.guidance;
  return h('div', null, h('h2', null, 'Global'), h('p', { class: 'dim' }, 'Returned by at_guide() to every caller. Edits take effect on the next call; no skill files change.'), area(g, 'global', 7),
    mapEditor(g, 'harness', 'Per harness', 'harness (claude, pi, opencode)'), mapEditor(g, 'project', 'Per project', 'project dir glob, e.g. /home/me/game/*'));
}

// ---- raw toml -----------------------------------------------------------
function raw() {
  rawText = h('textarea', { rows: 28, spellcheck: false, value: state.toml || '' });
  return h('div', null,
    h('p', { class: 'dim' }, 'The full config file. Saving validates, writes and reloads it; unsaved changes in the other tabs are discarded.'),
    rawText,
    h('div', { class: 'row', style: { marginTop: '8px' } },
      h('button', { class: 'primary', onclick: async () => {
        try { const r = await rpc('config.put', { toml: rawText.value }); state.config = r.config; await load.config(); reset(); error = ''; toast('Config saved'); render(); changed(); }
        catch (e) { error = e.message; updateBar(); }
      } }, 'Save TOML'),
      h('button', { onclick: async () => { await load.config(); error = ''; render(); } }, 'Reload from broker')));
}
