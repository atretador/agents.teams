import { h, clear, state, rpc, load, changed, toast, icon, harnessMark } from './lib.js';

let selCaller = '', selRole = '';
let draft = null, base = '', tab = 'grants', error = '', root = null, body = null, bar = null, rawText = null;
const PROFILES = ['read-only', 'read-web', 'shell', 'edit-worktree', 'full'];
const CLASSES = ['local', 'cloud', 'claude'];
const VERBS = ['delegate', 'create_task', 'message', 'ask_user'];
const SAVE_PATHS = ['policy.ask_timeout', 'policy.max_depth', 'policy.max_hops', 'policy.rules', 'classes', 'limits', 'harnesses', 'providers', 'brokers', 'models', 'roles', 'grants',
  'guidance', 'resources', 'retention', 'notify', 'messaging', 'workers'];
const get = (o, p) => p.split('.').reduce((a, k) => a?.[k], o);

function normalize(c) {
  const o = structuredClone(c);
  for (const g of Object.values(o.grants || {})) for (const [k, v] of Object.entries(g.when || {})) if (!v) delete g.when[k];
  for (const g of Object.values(o.grants || {})) { g.roles ||= []; }
  for (const r of o.policy?.rules || []) for (const k of ['max_concurrent', 'max_per_hour']) if (!r[k]) delete r[k];
  for (const r of Object.values(o.roles || {})) r.models = (r.models || []).map(x => typeof x === 'string' ? { model: x } : { ...x })
    .map(x => { x.model = (x.model || '').trim(); x.priority = x.priority || 0; if (!x.harness) delete x.harness; return x; }).filter(x => x.model);
  for (const m of Object.values(o.models || {})) {
    for (const k of ['type', 'attached', 'note']) if (!m[k]) delete m[k];
    if (!m.limit) delete m.limit;
    m.harness = Object.fromEntries(Object.entries(m.harness || {}).filter(([, v]) => v && v.trim()));
    if (m.uses) for (const [r, v] of Object.entries(m.uses)) if (!(v > 0)) delete m.uses[r];
    if (!m.uses || !Object.keys(m.uses).length) delete m.uses;
    if (m.auto_lease !== false) delete m.auto_lease; // on is the default; only "off" is stored
    if (m.managed && !m.managed.runtime) delete m.managed.runtime; // empty = the model's own name
  }
  if (!Object.keys(o.brokers || {}).length) delete o.brokers;
  for (const b of Object.values(o.brokers || {})) { if (!b.url) delete b.url; if (!b.idle_stop) delete b.idle_stop; } // empty = the CLI's own address / 2m
  for (const p of Object.values(o.providers || {})) {
    for (const k of ['type', 'note']) if (!p[k]) delete p[k];
    if (!p.limit) delete p.limit;
    if (!p.one_at_a_time) delete p.one_at_a_time;
    if (!p.blocked_by?.length) delete p.blocked_by;
    if (p.uses) for (const [r, v] of Object.entries(p.uses)) if (!(v > 0)) delete p.uses[r];
    if (!p.uses || !Object.keys(p.uses).length) delete p.uses;
  }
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
    h('div', { class: 'tabs' }, [['grants', 'Grants'], ['policy', 'Policy rules'], ['roles', 'Roles'], ['models', 'Models'], ['brokers', 'Brokers'], ['limits', 'Limits & resources'], ['guidance', 'Guidance'], ['raw', 'Raw TOML']]
      .map(([k, l]) => h('button', { class: tab === k ? 'on' : '', onclick: () => { tab = k; error = ''; render(); } }, l))),
    body = h('div'),
    bar = h('div', { class: 'savebar' }));
  render();
}

function render() {
  if (!root) return;
  root.querySelectorAll('.tabs button').forEach((b, i) => b.classList.toggle('on', ['grants', 'policy', 'roles', 'models', 'brokers', 'limits', 'guidance', 'raw'][i] === tab));
  const views = { grants, policy, roles, models, brokers, limits, guidance, raw };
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
  // a model can only name a broker that exists: brokers go first, unless one is being removed
  // (then the models that used it must be saved first)
  const removing = Object.keys(nb.brokers || {}).some(n => !nd.brokers?.[n]);
  const order = removing ? SAVE_PATHS.filter(p => p !== 'brokers').flatMap(p => p === 'models' ? ['models', 'brokers'] : [p]) : SAVE_PATHS;
  for (const p of order) {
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
  const names = { user: 'You', claude: 'Claude Code', pi: 'pi sessions', opencode: 'opencode sessions', codex: 'Codex sessions', spawned: 'Spawned workers' };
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
    draft.roles[n] = { description: '', profile: 'read-only', models: Object.keys(draft.models || {}).slice(0, 1).map(m => ({ model: m, priority: 0 })), guidance: '', budget: {} };
    selRole = n; render();
  };
  let editor = h('div', { class: 'empty' }, 'No roles yet. Create the first one.');
  if (r) {
    r.budget ||= {};
    const color = roleColor(selRole);
    const nameIn = h('input', { type: 'text', value: selRole, style: { maxWidth: '260px' }, onchange: e => { if (renameRole(selRole, e.target.value)) render(); else e.target.value = selRole; } });
    const models = roleModels(r);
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
      field('Models', models, 'Lower priority is tried first; when a model is full the next one is used. Each model runs on the first of its harnesses by harness priority (Models tab), unless you pin one.'),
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

// ---- model registry -----------------------------------------------------
const HARNESSES = ['pi', 'opencode', 'claude', 'codex'];
const installed = h => !state.config?.installed || !!state.config.installed[h];
const harnessCfg = () => { const hs = draft.harnesses ||= {}; HARNESSES.forEach((x, i) => { hs[x] ||= { priority: i }; }); return hs; };
function harnessOrder(all = false) {
  const hs = harnessCfg();
  return HARNESSES.filter(x => all || (!hs[x].disabled && installed(x)))
    .sort((a, b) => (hs[a].priority - hs[b].priority) || (HARNESSES.indexOf(a) - HARNESSES.indexOf(b)));
}
// harness columns: installed ones, plus any a model already uses
const harnessCols = () => harnessOrder(true).filter(x => installed(x) || Object.values(draft.models || {}).some(m => m.harness?.[x]));
const resOf = n => state.resources?.find(r => r.name === n);
const rolesUsing = key => Object.entries(draft.roles || {}).filter(([, r]) => (r.models || []).some(x => (x.model ?? x) === key)).map(([n]) => n);
const usage = (res, total) => res ? h('span', { class: 'tag' + (res.used >= (total || res.total) ? ' warn' : '') }, `${res.used}/${total || res.total}`) : null;

function harnessPanel() {
  const hs = harnessCfg(), order = harnessOrder(true);
  const move = (x, d) => { const o = harnessOrder(true), i = o.indexOf(x), j = i + d; if (j < 0 || j >= o.length) return; [o[i], o[j]] = [o[j], o[i]]; o.forEach((y, k) => { hs[y].priority = k; }); render(); };
  return h('div', { class: 'panel' },
    h('div', { class: 'row sp' }, h('b', null, 'Harnesses'), h('span', { class: 'sub' }, 'Tried in this order when a model is on more than one. Not installed or switched off = never used.')),
    h('div', { class: 'harnessrow' }, order.map((x, i) => h('div', { class: 'harness' + (hs[x].disabled || !installed(x) ? ' off' : '') },
      h('span', { class: 'hn' }, `${i + 1}. ${x}`),
      installed(x) ? null : h('span', { class: 'tag warn' }, 'not installed'),
      h('label', { class: 'row' }, h('input', { type: 'checkbox', checked: !hs[x].disabled, onchange: e => { hs[x].disabled = !e.target.checked; render(); } }), 'on'),
      h('span', { class: 'row' }, btn('↑', () => move(x, -1)), btn('↓', () => move(x, 1)))))));
}

// ---- auto-lease: hardware a busy worker on a model reserves by itself -------
const countedRes = () => Object.entries(draft.resources || {}).filter(([, r]) => r.kind === 'counted');
const leaseOn = m => m.auto_lease !== false;
function leaseCell(key, m) {
  const on = leaseOn(m), uses = Object.entries(m.uses || {}).filter(([, v]) => v > 0);
  const toggle = h('span', { class: 'switch lease-toggle' + (on ? ' on' : ''), role: 'switch', 'aria-checked': String(on), title: on ? 'Auto-lease is on: a busy worker on this model reserves this hardware' : 'Auto-lease is off',
    onclick: () => {
      m.auto_lease = !on;
      if (m.auto_lease && !uses.length) { render(); leaseDialog(key, m); } else render();
    } }, icon('lock', 14), h('span', { class: 'track' }));
  const cog = h('button', { class: 'small', title: on ? 'Choose the hardware to reserve' : 'Turn auto-lease on to edit', disabled: !on,
    onclick: () => leaseDialog(key, m) }, icon('cog', 14));
  return h('div', { class: 'row', style: { flexWrap: 'nowrap', gap: '6px' } }, toggle, cog,
    on ? (uses.length ? uses.map(([r, v]) => h('span', { class: 'tag' }, `${r} ${v}`)) : h('span', { class: 'dim' }, 'nothing chosen')) : null);
}
function leaseDialog(key, m, prov) {
  const res = countedRes(), pick = { ...(m.uses || {}) };
  const rows = res.map(([name, r]) => {
    const avail = r.total - (r.reserved || 0), on = pick[name] > 0;
    const amt = h('input', { type: 'number', min: 1, max: avail, value: pick[name] || 1, disabled: !on, style: { width: '80px' },
      oninput: e => { pick[name] = Math.max(1, Math.min(avail, parseInt(e.target.value, 10) || 1)); } });
    return h('div', { class: 'row', style: { gap: '10px', padding: '6px 0' } },
      h('input', { type: 'checkbox', checked: on, onchange: e => { if (e.target.checked) pick[name] = parseInt(amt.value, 10) || 1; else delete pick[name]; amt.disabled = !e.target.checked; } }),
      h('span', { class: 'mono', style: { minWidth: '120px' } }, name), amt,
      h('span', { class: 'sub' }, `of ${avail}${r.unit ? ' ' + r.unit : ''}${r.note ? ' · ' + r.note : ''}`));
  });
  const dlg = h('dialog', null,
    h('h2', null, (prov ? 'Provider hardware: ' : 'Auto-lease: ') + key),
    h('p', { class: 'lede' }, prov
      ? 'The engine behind this provider\'s models. While a worker on any of them is busy, the broker holds this hardware once, however many of its models are in use at the same time. Nothing is reserved while all are idle.'
      : 'While a worker on this model is busy, the broker holds this hardware for it automatically. Nothing is reserved while it is idle. Models on a cloud provider usually need none.'),
    rows.length ? rows : h('div', { class: 'empty' }, 'No counted resources yet. Add one (e.g. cpu.threads, gpu.vram) in Limits & resources.'),
    h('div', { class: 'row', style: { justifyContent: 'flex-end', marginTop: '12px' } },
      h('button', { onclick: () => dlg.close() }, 'Cancel'),
      h('button', { class: 'primary', onclick: () => {
        m.uses = Object.fromEntries(Object.entries(pick).filter(([, v]) => v > 0));
        if (!prov && !Object.keys(m.uses).length) m.auto_lease = false;
        dlg.close(); render();
      } }, 'Save')));
  dlg.addEventListener('close', () => dlg.remove());
  document.body.append(dlg); dlg.showModal();
}

// ---- broker-managed local models: the broker stops the runtime when nothing uses it any more
// (the model server starts it on the first request). Only local models can be managed.
function brokerCell(key, m) {
  const names = Object.keys(draft.brokers || {}), on = !!m.managed;
  if (!on && !names.length) return h('span', { class: 'dim', title: 'Add a broker on the Brokers tab first' }, 'none defined');
  const dflt = key.slice(key.indexOf(':') + 1);
  const toggle = h('span', { class: 'switch lease-toggle' + (on ? ' on' : ''), role: 'switch', 'aria-checked': String(on),
    title: on ? 'Managed: stopped when idle (the model server starts it on demand)' : 'Not managed',
    onclick: () => { if (on) { delete m.managed; bump(); render(); } else { m.managed = { broker: names[0] }; bump(); render(); managedDialog(key, m); } } },
    icon('lock', 14), h('span', { class: 'track' }));
  const cog = h('button', { class: 'small', title: on ? 'Broker and runtime' : 'Turn on to edit', disabled: !on, onclick: () => managedDialog(key, m) }, icon('cog', 14));
  return h('div', { class: 'row', style: { flexWrap: 'nowrap', gap: '6px' } }, toggle, cog,
    on && h('span', { class: 'dim mono' }, m.managed.broker + ' · ' + (m.managed.runtime || dflt)));
}
// broker and runtime for one model; the runtime is picked from the broker's own list
function managedDialog(key, m) {
  const dflt = key.slice(key.indexOf(':') + 1), names = Object.keys(draft.brokers || {});
  const list = h('div', { class: 'rtlist' }), out = h('div', { class: 'sub' });
  const row = (label, val, status) => h('label', { class: 'row', style: { gap: '8px', padding: '3px 0' } },
    h('input', { type: 'radio', name: 'rt', checked: (m.managed.runtime || '') === val, onchange: () => { m.managed.runtime = val; bump(); } }),
    h('span', { class: 'mono' }, label), status && h('span', { class: 'dim' }, status));
  const loadList = () => {
    clear(list, row('default (' + dflt + ')', '', '')); out.textContent = 'loading runtimes…';
    rpc('brokers.runtimes', { name: m.managed.broker, broker: draft.brokers?.[m.managed.broker] }).then(r => {
      out.textContent = r.runtimes.length ? '' : 'The broker lists no runtimes.';
      const cur = m.managed.runtime;
      if (cur && !r.runtimes.some(x => x.name === cur)) list.append(row(cur, cur, 'not on the broker'));
      for (const x of r.runtimes) list.append(row(x.name, x.name, x.status));
    }, e => { out.textContent = e.message; });
  };
  const brokerSel = h('select', { onchange: e => { m.managed.broker = e.target.value; m.managed.runtime = ''; bump(); loadList(); } },
    names.map(n => h('option', { value: n, selected: m.managed.broker === n }, n)),
    !names.includes(m.managed.broker) && h('option', { value: m.managed.broker, selected: true }, m.managed.broker + ' (missing)'));
  const dlg = h('dialog', null,
    h('h2', null, 'Broker-managed: ' + key),
    h('p', { class: 'lede' }, 'The model server starts this runtime when a request reaches it. The broker stops it once the last worker is gone and nothing is in flight or queued.'),
    field('Broker', brokerSel), field('Runtime', list, 'Default = a runtime named like the model.'), out,
    h('div', { class: 'row', style: { justifyContent: 'flex-end', marginTop: '12px' } }, h('button', { class: 'primary', onclick: () => dlg.close() }, 'Done')));
  dlg.addEventListener('close', () => { dlg.remove(); render(); });
  document.body.append(dlg); dlg.showModal(); loadList();
}

function modelRow(key, m, cols, provType) {
  const name = key.slice(key.indexOf(':') + 1), prov = key.slice(0, key.indexOf(':'));
  m.harness ||= {};
  const cell = x => {
    const on = !!m.harness[x];
    const nameIn = h('input', { type: 'text', value: m.harness[x] || '', placeholder: `${prov}/${name}`, disabled: !on, style: { width: '170px' },
      oninput: e => { m.harness[x] = e.target.value; bump(); } });
    return h('td', null, h('div', { class: 'row', style: { flexWrap: 'nowrap', gap: '6px' } },
      h('input', { type: 'checkbox', checked: on, title: `${x} can run it`, onchange: e => { if (e.target.checked) m.harness[x] = `${prov}/${name}`; else delete m.harness[x]; render(); } }), nameIn));
  };
  const used = rolesUsing(key);
  return h('tr', null,
    h('td', { class: 'mono' }, name),
    h('td', null, selL(m, 'type', [['', 'provider\'s'], ['local', 'local'], ['cloud', 'cloud']])),
    h('td', null, num(m, 'limit', { style: { width: '64px' }, placeholder: '∞' })),
    cols.map(cell),
    h('td', null, leaseCell(key, m)),
    h('td', null, (m.type || provType) === 'local' ? brokerCell(key, m) : h('span', { class: 'dim' }, '—')),
    h('td', null, usage(resOf('model:' + key)) || h('span', { class: 'dim' }, m.limit ? '0/' + m.limit : '—')),
    h('td', { class: 'dim' }, used.join(', ') || '—'),
    h('td', null, btn('✕', () => {
      if (used.length && !confirm(`${key} is used by ${used.join(', ')}. Delete it anyway? Those roles will need another model.`)) return;
      delete draft.models[key]; render();
    }, 'danger')));
}

function providerCard(p, keys, cols) {
  const pv = (draft.providers ||= {})[p] ||= {};
  const addIn = h('input', { type: 'text', placeholder: 'model name, e.g. qwen3.6-35b', style: { width: '240px' } });
  const sw = resOf('provider:' + p + ':serving'), pool = resOf('provider:' + p);
  const status = [pool && h('span', null, 'total ', usage(pool)), pv.one_at_a_time && sw && h('span', { class: 'tag' + (sw.used ? ' accent' : '') }, sw.used ? 'serving ' + sw.key : 'idle')].filter(Boolean);
  return h('div', { class: 'panel provcard' },
    h('div', { class: 'row sp' },
      h('div', { class: 'row' }, h('b', { class: 'mono pname' }, p), ...status),
      btn('Delete provider', () => {
        const used = keys.flatMap(rolesUsing);
        if (!confirm(`Delete provider ${p} and its ${keys.length} model(s)?` + (used.length ? ` Roles using them: ${[...new Set(used)].join(', ')}.` : ''))) return;
        keys.forEach(k => delete draft.models[k]); delete draft.providers[p]; render();
      }, 'danger')),
    h('div', { class: 'row', style: { margin: '8px 0 10px' } },
      lf('Type', selL(pv, 'type', [['', '—'], ['local', 'local'], ['cloud', 'cloud']])),
      lf('Limit', num(pv, 'limit', { style: { width: '64px' }, placeholder: '∞' }), 'requests at once, all models'),
      h('label', { class: 'row' }, h('input', { type: 'checkbox', checked: !!pv.one_at_a_time, onchange: e => { pv.one_at_a_time = e.target.checked; bump(); } }), 'serves one model at a time'),
      lf('Paused by', h('input', { type: 'text', value: (pv.blocked_by || []).join(', '), placeholder: 'none', style: { width: '90px' },
        oninput: e => { pv.blocked_by = e.target.value.split(',').map(x => x.trim()).filter(Boolean); bump(); } }), 'exclusive leases, e.g. gpu'),
      lf('Hardware', h('div', { class: 'row', style: { flexWrap: 'nowrap', gap: '6px' } },
        h('button', { class: 'small', title: 'Choose the hardware the provider holds once while any of its models is busy', onclick: () => leaseDialog(p, pv, true) }, icon('cog', 14)),
        Object.entries(pv.uses || {}).filter(([, v]) => v > 0).map(([r, v]) => h('span', { class: 'tag' }, `${r} ${v}`))),
        'held once for all its models')),
    keys.length ? h('div', { class: 'tablewrap' }, h('table', { class: 'rules' },
      h('thead', null, h('tr', null, ['model', 'type', 'limit', ...cols.map(x => x + ' (name it uses)'), 'auto-lease', 'broker', 'now', 'roles', ''].map(x => h('th', null, x)))),
      h('tbody', null, keys.map(k => modelRow(k, draft.models[k], cols, pv.type))))) : h('div', { class: 'empty' }, 'No models yet.'),
    h('div', { class: 'row', style: { marginTop: '8px' } }, addIn, h('button', { onclick: () => {
      const n = addIn.value.trim(), k = p + ':' + n; if (!n || draft.models[k]) return;
      const first = harnessOrder()[0] || 'pi';
      draft.models[k] = { harness: { [first]: `${p}/${n}` } }; render();
    } }, 'Add model')));
}

// ---- brokers tab: servers that load and unload local models. Address is saved with the Save bar;
// the key is write-only and saved on its own (never sent back, only whether one is stored)
let brokerKeys = null;
function loadBrokerKeys() {
  rpc('brokers.get').then(r => { brokerKeys = Object.fromEntries(r.brokers.map(x => [x.name, x.key_set])); render(); }, () => { brokerKeys = {}; render(); });
}
function brokerDialog(name) {
  const br = draft.brokers[name];
  const keyIn = h('input', { type: 'password', autocomplete: 'off', style: { width: '240px' },
    placeholder: brokerKeys[name] ? 'stored: type to replace' : 'API key (empty = the CLI\'s own)' });
  const out = h('span', { class: 'sub' });
  const setKey = async key => {
    try { await rpc('brokers.key.set', { name, key }); toast(key ? 'Key saved' : 'Key removed'); loadBrokerKeys(); dlg.close(); }
    catch (e) { out.textContent = e.message; }
  };
  const saveKey = h('button', { class: 'small', disabled: true, onclick: () => setKey(keyIn.value.trim()) }, 'Save key');
  keyIn.oninput = () => { saveKey.disabled = !keyIn.value.trim(); };
  const dlg = h('dialog', null,
    h('h2', null, 'Broker: ' + name),
    field('Type', sel(br, 'type', BROKER_TYPES)),
    field('Address', text(br, 'url', { placeholder: 'empty = the CLI\'s default address', style: { width: '300px' } }), 'Saved with Save changes on the page; Test uses what is typed here.'),
    field('Stop when idle', text(br, 'idle_stop', { placeholder: '2m', style: { width: '90px' } }),
      'A runtime is stopped once nothing uses it (no worker, no request, nothing queued) for this long. Checked, waited, checked again; busy at either check starts over. e.g. 30s, 2m, 10m.'),
    field('API key', h('div', { class: 'row', style: { gap: '6px' } }, keyIn, saveKey,
      brokerKeys[name] ? h('button', { class: 'small danger', onclick: () => { if (confirm('Remove the stored key for ' + name + '?')) setKey(''); } }, 'Remove key') : null),
      brokerKeys[name] ? 'A key is stored in the config folder (mode 0600) and never shown. Saved at once.' : 'No key stored.'),
    h('div', { class: 'row', style: { gap: '10px', marginTop: '8px' } },
      h('button', { onclick: async () => {
        out.textContent = 'testing…';
        try { const r = await rpc('brokers.test', { name, broker: br }); out.textContent = r.output.replace(/\s+/g, ' ') || 'ok'; }
        catch (e) { out.textContent = e.message; }
      } }, 'Test connection'), out),
    h('div', { class: 'row', style: { justifyContent: 'flex-end', marginTop: '12px' } }, h('button', { class: 'primary', onclick: () => dlg.close() }, 'Done')));
  dlg.addEventListener('close', () => { dlg.remove(); render(); });
  document.body.append(dlg); dlg.showModal();
}
const BROKER_TYPES = ['unswarm'];
function brokers() {
  if (!brokerKeys) { brokerKeys = {}; loadBrokerKeys(); }
  const bs = draft.brokers ||= {}, addIn = h('input', { type: 'text', placeholder: 'name, e.g. gpu-box' });
  const usedBy = n => Object.keys(draft.models).filter(k => draft.models[k].managed?.broker === n);
  return h('div', null,
    h('p', { class: 'lede' }, 'A broker is a server that loads and unloads local models. On the Models tab, switch a local model to managed and pick a broker: its runtime is stopped when the last worker is done and the server is idle. Starting is left to the model server, which loads a runtime on the first request.'),
    Object.keys(bs).length ? h('div', { class: 'tablewrap' }, h('table', { class: 'rules' },
      h('thead', null, h('tr', null, ['name', 'type', 'address', 'stop when idle', 'key', 'models', ''].map(x => h('th', null, x)))),
      h('tbody', null, Object.keys(bs).sort().map(n => {
        const u = usedBy(n);
        return h('tr', null,
          h('td', { class: 'mono' }, n), h('td', null, bs[n].type), h('td', { class: 'dim mono' }, bs[n].url || 'CLI default'), h('td', { class: 'dim' }, bs[n].idle_stop || '2m'),
          h('td', null, brokerKeys[n] ? h('span', { class: 'tag' }, 'key stored') : h('span', { class: 'dim' }, '—')),
          h('td', { class: 'dim' }, u.join(', ') || '—'),
          h('td', null, h('div', { class: 'row', style: { gap: '4px', flexWrap: 'nowrap' } },
            h('button', { class: 'small', title: 'Edit', onclick: () => brokerDialog(n) }, icon('cog', 14)),
            btn('✕', () => {
              if (u.length && !confirm(n + ' manages ' + u.join(', ') + '. Removing it switches them back to unmanaged.')) return;
              for (const k of u) delete draft.models[k].managed;
              delete bs[n]; bump(); render();
            }, 'danger'))));
      })))) : h('div', { class: 'empty' }, 'No brokers yet.'),
    h('div', { class: 'row', style: { marginTop: '8px' } }, addIn, h('button', { onclick: () => {
      const n = addIn.value.trim();
      if (!n || bs[n]) return;
      if (!/^[A-Za-z0-9][A-Za-z0-9._-]*$/.test(n)) { toast('Name: letters, digits, . _ - only'); return; }
      bs[n] = { type: BROKER_TYPES[0] }; bump(); render(); brokerDialog(n);
    } }, 'Add broker')));
}

function models() {
  const ms = draft.models ||= {}, ps = draft.providers ||= {}, cols = harnessCols();
  const provs = [...new Set([...Object.keys(ps), ...Object.keys(ms).map(k => k.slice(0, k.indexOf(':')))])].sort();
  const addP = h('input', { type: 'text', placeholder: 'provider, e.g. unswarm', style: { width: '200px' } });
  return h('div', null,
    h('p', { class: 'lede' }, 'Each model belongs to a provider. ', h('b', null, 'Limit'), ' is how many requests it takes at once (empty = unlimited); the provider\'s limit is shared by all its models, and a provider that ',
      h('b', null, 'serves one model at a time'), ' makes other models wait until it is idle. Tick the harnesses that can run a model and give the name each one uses for it. When a model is full, roles fall back to their next model, or agents are told busy.'),
    harnessPanel(),
    provs.map(p => providerCard(p, Object.keys(ms).filter(k => k.startsWith(p + ':')).sort(), cols)),
    h('div', { class: 'row' }, addP, h('button', { onclick: () => { const k = addP.value.trim(); if (k && !ps[k] && !k.includes(':')) { ps[k] = {}; render(); } } }, 'Add provider')));
}

// role editor: models with priority and an optional harness pin
function roleModels(r) {
  r.models = (r.models || []).map(x => typeof x === 'string' ? { model: x, priority: 0 } : x);
  const keys = Object.keys(draft.models || {}).sort();
  const order = harnessOrder();
  const tries = [...r.models].map((x, i) => [x, i]).sort((a, b) => ((a[0].priority || 0) - (b[0].priority || 0)) || (a[1] - b[1]))
    .flatMap(([x]) => { const m = draft.models?.[x.model]; if (!m) return x.model.includes(':') ? [x.model + ' (raw)'] : [];
      return (x.harness ? [x.harness] : order).filter(hh => m.harness?.[hh] && order.includes(hh)).map(hh => `${x.model} (${hh})`); });
  return h('div', null,
    h('table', { class: 'rules rolemodels' },
      h('thead', null, h('tr', null, ['priority', 'model', 'harness', ''].map(x => h('th', null, x)))),
      h('tbody', null, r.models.map((x, i) => {
        const m = draft.models?.[x.model];
        const opts = [...new Set([...keys, x.model].filter(Boolean))];
        return h('tr', null,
          h('td', null, h('input', { type: 'number', value: x.priority || 0, style: { width: '64px' }, oninput: e => { x.priority = parseInt(e.target.value, 10) || 0; render(); } })),
          h('td', null, h('select', { onchange: e => { x.model = e.target.value; delete x.harness; render(); } },
            opts.map(k => h('option', { value: k, selected: k === x.model }, draft.models?.[k] ? k : k + ' (not in registry)')))),
          h('td', null, h('select', { disabled: !m, onchange: e => { if (e.target.value) x.harness = e.target.value; else delete x.harness; render(); } },
            [h('option', { value: '' }, 'by harness priority'), ...Object.keys(m?.harness || {}).map(hh => h('option', { value: hh, selected: x.harness === hh }, hh))])),
          h('td', null, btn('✕', () => { r.models.splice(i, 1); render(); }, 'danger')));
      }))),
    h('div', { class: 'row', style: { marginTop: '6px' } },
      h('button', { class: 'small', disabled: !keys.length, onclick: () => { r.models.push({ model: keys[0], priority: Math.max(-1, ...r.models.map(x => x.priority || 0)) + 1 }); render(); } }, 'Add model'),
      h('span', { class: 'sub' }, tries.length ? 'Tries: ' + tries.join(' → ') : 'Nothing can run: no model is on an installed, enabled harness.')));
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
      h('div', { class: 'sub' }, 'Optional extra cap on busy spawned workers per model class; leave empty for none. Per-server capacity belongs in the Models tab.'),
      field('When full', selL(draft.limits, 'when_full', [['reject', 'tell agents busy'], ['queue', 'queue agents\' delegations']]),
        'What an agent\'s delegation gets when no model in the role has room. Yours always queue.')),
    h('h2', null, 'Resources'),
    Object.keys(res).length ? h('div', { class: 'tablewrap' }, h('table', { class: 'rules' },
      h('thead', null, h('tr', null, ['name', 'kind', 'total', 'reserved', 'unit', 'note', ''].map(x => h('th', null, x)))),
      h('tbody', null, Object.entries(res).map(([n, r]) => h('tr', null, h('td', { class: 'mono' }, n),
        h('td', null, sel(r, 'kind', ['counted', 'exclusive', 'switched'])), h('td', null, num(r, 'total', { style: { width: '70px' } })),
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
    h('h2', null, 'Messages to your sessions'),
    h('div', { class: 'panel' },
      field('Terminals', h('label', { class: 'row' }, h('input', { type: 'checkbox', checked: !!draft.messaging?.type_into_terminals, onchange: e => { (draft.messaging ||= {}).type_into_terminals = e.target.checked; bump(); } }), 'wake Claude Code and Codex sessions by typing into their tmux pane'),
        'Types “call at_inbox” when mail arrives and the prompt is empty. opencode and pi sessions are always woken, without this.')),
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
    mapEditor(g, 'harness', 'Per harness', 'harness (claude, pi, opencode, codex)'), mapEditor(g, 'project', 'Per project', 'project dir glob, e.g. /home/me/game/*'));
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
