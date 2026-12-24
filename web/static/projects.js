// Projects page: what each project's agents may lease together, whether they may use subagents, and who
// is working where. Changes apply at once; sessions see new numbers in their next lease answer.
import { h, clear, state, agentById, act, load, changed, toast, icon, harnessMark } from './lib.js';

const THREADS = 'cpu.threads';
// the counted resources a cap can be put on, with what agents may use of them (threads first)
const counted = () => Object.entries(state.config?.resources || {}).filter(([, r]) => r.kind === 'counted')
  .map(([name, r]) => ({ name, unit: r.unit || '', total: Math.max(0, r.total - (r.reserved || 0)) }))
  .sort((a, b) => (b.name === THREADS) - (a.name === THREADS) || a.name.localeCompare(b.name));

async function set(p, params, okMsg) {
  const r = await act('project.set', { name: p.name, ...params }, okMsg);
  if (r) await Promise.all([load.projects(), load.config()]);
  changed(); // after a refusal this puts the old value back
  return r;
}

const toggle = (on, label, title, onclick) => h('span', { class: 'switch ptoggle' + (on ? ' on' : ''), role: 'switch', tabindex: 0, 'aria-checked': String(!!on), title,
  onclick, onkeydown: e => { if (e.key === ' ' || e.key === 'Enter') { e.preventDefault(); onclick(); } } }, h('span', { class: 'lab' }, label), h('span', { class: 'track' }));

// one resource of a project: what is leased, against the cap, and the cap to change
function limit(p, r) {
  const used = p.used?.[r.name] || 0, cap = p.caps?.[r.name] || 0, over = cap ? Math.max(0, used - cap) : 0;
  const capIn = h('input', { type: 'number', min: 0, value: cap || '', placeholder: 'no cap', 'aria-label': `${p.name}: cap on ${r.name}`,
    onchange: e => {
      const v = e.target.value.trim(), n = v === '' ? 0 : Number(v);
      e.target.blur();
      if (!Number.isInteger(n) || n < 0) { toast('A cap is a whole number, or empty for none', true); return changed(); }
      if (n !== cap) set(p, { caps: { [r.name]: n } }, n ? `${p.name}: ${r.name} capped at ${n}` : `${p.name}: no cap on ${r.name}`);
    } });
  return h('div', { class: 'plimit' },
    h('div', { class: 'lab' }, h('span', { class: 'mono nm' }, r.name), h('span', { class: 'n' }, cap ? `${used}/${cap}` : used)),
    h('div', { class: 'bar' + (cap && used >= cap ? ' full' : '') }, h('i', { class: 'used', style: { width: Math.min(100, used / (cap || r.total || 1) * 100) + '%' } })),
    h('label', { class: 'pcap' }, 'Cap', capIn, h('span', { class: 'sub' }, `of ${r.total}${r.unit ? ' ' + r.unit : ''}`)),
    over > 0 && h('div', { class: 'pover' }, `${over} over. Nothing is taken away: its sessions are told in their next lease answer and give back what they can.`));
}

function agentChip(id, p) {
  const a = agentById(id) || { id, state: 'idle' };
  const held = {};
  for (const l of state.leases) if (l.owner === id && l.project === p.name) held[l.resource] = (held[l.resource] || 0) + l.amount;
  const what = Object.entries(held).map(([res, n]) => {
    const r = state.config?.resources?.[res];
    return r?.kind === 'counted' ? `${n} ${r.unit || res}` : res;
  }).join(', ');
  return h('span', { class: 'agent-chip', title: [a.id, a.name, a.state, a.role && 'role: ' + a.role, a.cwd, what ? 'leases ' + what : 'leases nothing'].filter(Boolean).join('\n') },
    harnessMark(a.harness), h('span', { class: 'mono' }, a.id), h('span', { class: 'dot ' + a.state }), what && h('b', null, what));
}

function card(p, res) {
  const flip = () => set(p, { delegate: !p.delegate }, `${p.name} ${p.delegate ? 'can no longer' : 'can now'} use subagents`);
  return h('div', { class: 'panel proj' },
    h('div', { class: 'row sp' },
      h('div', { class: 'proj-h' }, h('b', { class: 'pname' }, p.name), h('span', { class: 'mono dim' }, p.dir)),
      h('div', { class: 'row' },
        toggle(p.delegate, 'Can use subagents', 'Off = its sessions and workers cannot delegate. You still can.', flip),
        h('button', { class: 'small', title: 'Name, folder, remove', 'aria-label': `Edit ${p.name}`, onclick: () => projectDialog(p) }, icon('cog', 14)))),
    h('div', { class: 'plimits' }, res.map(r => limit(p, r))),
    h('div', { class: 'row pagents' }, p.agents.length ? p.agents.map(id => agentChip(id, p)) : h('span', { class: 'sub' }, 'Nobody is working on it right now')));
}

// how the thread caps divide the machine
function capSummary(res) {
  const r = res.find(x => x.name === THREADS);
  if (!r || !state.projects.length) return null;
  const capped = state.projects.filter(p => p.caps?.[THREADS]), open = state.projects.filter(p => !p.caps?.[THREADS]);
  const sum = capped.reduce((s, p) => s + p.caps[THREADS], 0);
  return h('p', { class: 'lede' },
    capped.length ? `Thread caps add up to ${sum}. This machine has ${r.total} threads for agents${sum > r.total ? ', so not every project can fill its cap at once' : ''}. ` : 'No project has a thread cap. ',
    open.length > 0 && capped.length > 0 && `Without a cap: ${open.map(p => p.name).join(', ')}. `,
    open.length > 0 && 'A project without one may lease whatever the machine has left.');
}

export function projects(root, same) {
  const el = document.activeElement;
  if (same && el?.tagName === 'INPUT' && root.contains(el)) return; // leave the field alone while it is being typed in
  const res = counted(), dflt = !!state.config?.policy?.new_projects_delegate;
  const scroll = root.scrollTop;
  clear(root,
    h('div', { class: 'toolbar' },
      h('button', { class: 'primary', onclick: () => projectDialog() }, icon('plus', 14), 'Add project'),
      h('span', { style: { flex: 1 } }),
      toggle(dflt, 'New projects can use subagents', 'What a project starts with when a session registers it', async () => {
        await act('config.set', { path: 'policy.new_projects_delegate', value: !dflt }); await load.config(); changed(); })),
    capSummary(res),
    state.projects.length ? state.projects.map(p => card(p, res))
      : h('div', { class: 'empty' }, 'No projects yet. A session registers its own the first time it leases, posts or delegates; you can also add one here.'),
    state.unregistered.length > 0 && h('div', null,
      h('h2', null, 'Working without a project'),
      h('div', { class: 'tablewrap' }, h('table', null,
        h('thead', null, h('tr', null, ['Folder', 'Agents', ''].map(x => h('th', null, x)))),
        h('tbody', null, state.unregistered.map(u => h('tr', null,
          h('td', { class: 'mono' }, u.dir),
          h('td', null, h('div', { class: 'row' }, u.agents.map(id => agentChip(id, { name: null })))),
          h('td', null, u.too_broad ? h('span', { class: 'sub' }, `Not one project (${u.too_broad}). Its sessions name the project they work on.`)
            : h('button', { class: 'small', onclick: () => projectDialog(null, u.dir) }, 'Add')))))))));
  root.scrollTop = scroll;
}

// add a project, or edit the name and folder of one
function projectDialog(p, dir = '') {
  const f = {
    dir: h('input', { type: 'text', value: p?.dir || dir, placeholder: '/path/to/project', list: 'at-free-dirs', style: { width: '100%' } }),
    name: h('input', { type: 'text', value: p?.name || '', placeholder: 'the folder\'s name', style: { width: '100%' } }),
  };
  const save = async () => {
    const d = f.dir.value.trim(), n = f.name.value.trim();
    if (!d) return toast('A project needs a folder', true);
    let ok;
    if (p) ok = await set(p, { rename: n, dir: d === p.dir ? '' : d }, 'Project saved');
    else {
      ok = await act('project.register', { dir: d, name: n });
      if (ok) {
        toast(ok.registered ? `Added ${ok.project.name}` : `That folder is ${ok.project.name} already`);
        await Promise.all([load.projects(), load.config()]); changed();
      }
    }
    if (ok) dlg.close();
  };
  const remove = async () => {
    if (!confirm(`Remove ${p.name}? Its sessions keep what they lease. They register it again, without caps, the next time they lease, post or delegate.`)) return;
    if (await act('project.remove', { name: p.name }, `Removed ${p.name}`)) { await Promise.all([load.projects(), load.config()]); changed(); dlg.close(); }
  };
  const dlg = h('dialog', { onkeydown: e => { if (e.key === 'Enter' && e.target.tagName === 'INPUT') { e.preventDefault(); save(); } } },
    h('h2', null, p ? `Edit ${p.name}` : 'Add project'),
    h('datalist', { id: 'at-free-dirs' }, state.unregistered.filter(u => !u.too_broad).map(u => h('option', { value: u.dir }))),
    h('div', { class: 'field' }, h('label', null, 'Folder'), h('div', null, f.dir, h('div', { class: 'sub' }, 'Everything below it belongs to the project, and so do the repository\'s worktrees.'))),
    h('div', { class: 'field' }, h('label', null, 'Name'), f.name),
    h('div', { class: 'row', style: { marginTop: '14px' } },
      p && h('button', { class: 'danger', onclick: remove }, 'Remove'),
      h('span', { style: { flex: 1 } }),
      h('button', { onclick: () => dlg.close() }, 'Cancel'),
      h('button', { class: 'primary', onclick: save }, p ? 'Save' : 'Add')));
  dlg.addEventListener('close', () => dlg.remove());
  document.body.append(dlg); dlg.showModal(); (p || dir ? f.name : f.dir).focus();
}
