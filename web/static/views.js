import { h, clear, state, agentById, act, load, changed, ago, dur, tok, usageTokens, clock, toast, rpc, icon, harnessMark } from './lib.js';
import { openDrawer } from './drawer.js';
import { feedStrip, feedPage } from './feed.js';

const COLS = [
  ['backlog', 'Backlog'], ['queued', 'Queued'], ['pending_approval', 'Pending approval'],
  ['working', 'Working'], ['needs_user', 'Needs you'], ['done', 'Done'],
];
const isFailed = t => t.state === 'done' && /fail|error|abort|exceed|timeout/i.test(t.outcome || '');
export const taskDot = t => isFailed(t) ? 'failed' : t.state === 'done' ? 'done' : t.state === 'working' ? 'working' : (t.state === 'needs_user' || t.state === 'pending_approval') ? 'needs_user' : 'idle';

export function elapsed(t) {
  const start = Date.parse(t.created_at);
  const end = t.state === 'done' ? Date.parse(t.updated_at) : Date.now();
  return isNaN(start) ? '' : dur((end - start) / 1000);
}

function card(t) {
  const a = agentById(t.agent_id);
  return h('div', { class: 'card' + (isFailed(t) ? ' failed' : '') + (t.state === 'working' ? ' working' : ''), tabindex: 0, role: 'button',
      onclick: () => openDrawer(t.id), onkeydown: e => { if (e.key === 'Enter') openDrawer(t.id); } },
    h('div', { class: 'top' }, h('span', { class: 'id' }, t.id), t.role && h('span', { class: 'tag accent', title: t.role }, t.role)),
    t.project && state.projects.length > 1 && h('div', { class: 'prj', title: t.project_dir }, t.project),
    h('div', { class: 't' }, t.title || '(untitled)'),
    t.state === 'done' && t.result && h('div', { class: 'res' }, t.result),
    h('div', { class: 'foot' },
      a && a.state !== 'exited' ? h('span', { class: 'who', title: `${a.id} is ${a.state}` }, harnessMark(a.harness), h('span', { class: 'mono' }, a.model ? a.model.split('/').pop() : a.id), h('span', { class: 'dot ' + a.state }))
        : t.agent_id ? h('span', { class: 'unassigned', title: `${t.agent_id} is gone` }, `${t.agent_id} (gone)`)
        : h('span', { class: 'unassigned' }, 'No agent yet'),
      h('span', { class: 'stats' }, a ? tok(usageTokens(a)) + ' tok · ' : '', elapsed(t))));
}

let doneAll = false;
export function board(root) {
  const byState = Object.fromEntries(COLS.map(([k]) => [k, []]));
  for (const t of state.tasks) (byState[t.state] || byState.backlog).push(t);
  byState.done.sort((a, b) => Date.parse(b.updated_at) - Date.parse(a.updated_at));
  for (const k of Object.keys(byState)) if (k !== 'done') byState[k].sort((a, b) => Date.parse(a.created_at) - Date.parse(b.created_at));
  const scroll = [...root.querySelectorAll('.cards')].map(c => c.scrollTop);
  clear(root,
    h('div', { class: 'toolbar' }, h('button', { class: 'primary', onclick: newTaskDialog }, icon('plus', 14), 'New task')),
    feedStrip(),
    h('div', { class: 'board' }, COLS.map(([k, label]) => {
      let list = byState[k], more = 0;
      if (k === 'done' && !doneAll && list.length > 20) { more = list.length - 20; list = list.slice(0, 20); }
      return h('div', { class: 'col', 'data-s': k },
        h('h3', null, h('span', { class: 'cdot' }), h('span', { class: 'lbl', title: label }, label), h('span', { class: 'tag' }, byState[k].length)),
        h('div', { class: 'cards' },
          list.length ? list.map(card) : h('div', { class: 'none' }, { backlog: 'No tasks waiting', queued: 'Nothing queued', pending_approval: 'No approvals pending', working: 'No one is working', needs_user: 'Nothing needs you', done: 'Nothing finished yet' }[k]),
          more > 0 && h('button', { class: 'ghost', onclick: () => { doneAll = true; changed(); } }, `Show ${more} older`),
          k === 'done' && doneAll && byState.done.length > 20 && h('button', { class: 'ghost', onclick: () => { doneAll = false; changed(); } }, 'Show fewer')));
    })));
  root.querySelectorAll('.cards').forEach((c, i) => { c.scrollTop = scroll[i] || 0; });
}

function newTaskDialog() {
  const f = {
    title: h('input', { type: 'text', placeholder: 'Short title' }),
    body: h('textarea', { rows: 5, placeholder: 'What should be done?' }),
    dir: h('input', { type: 'text', placeholder: '/path/to/project (optional)', list: 'at-projects' }),
    role: h('select', null, h('option', { value: '' }, '(no role)'), Object.keys(state.config?.roles || {}).map(r => h('option', { value: r }, r))),
  };
  const dlg = h('dialog', null,
    h('h2', null, 'New task'),
    h('datalist', { id: 'at-projects' }, state.projects.map(p => h('option', { value: p.dir }, p.name))),
    h('div', { class: 'field' }, h('label', null, 'Title'), f.title),
    h('div', { class: 'field' }, h('label', null, 'Body'), f.body),
    h('div', { class: 'field' }, h('label', null, 'Project dir'), f.dir),
    h('div', { class: 'field' }, h('label', null, 'Role'), f.role),
    h('div', { class: 'row', style: { justifyContent: 'flex-end', marginTop: '10px' } },
      h('button', { onclick: () => dlg.close() }, 'Cancel'),
      h('button', { class: 'primary', onclick: async () => {
        if (!f.title.value.trim()) return toast('Title required', true);
        const p = { title: f.title.value.trim() };
        if (f.body.value.trim()) p.body = f.body.value;
        if (f.dir.value.trim()) p.project_dir = f.dir.value.trim();
        if (f.role.value) p.role = f.role.value;
        const t = await act('task.create', p, 'Task created');
        if (t) { dlg.close(); await load.tasks(); changed(); }
      } }, 'Create')));
  dlg.addEventListener('close', () => dlg.remove());
  document.body.append(dlg); dlg.showModal(); f.title.focus();
}

// ---- approvals ----------------------------------------------------------
export function approvalRow(a, compact) {
  const decide = async d => { await act('approval.decide', { id: a.id, decision: d }); await Promise.all([load.approvals(), load.tasks()]); changed(); };
  return h('div', { class: 'panel appr' },
    h('div', { class: 'grow' },
      h('div', null, h('b', null, a.summary || `${a.from} wants to ${a.verb} ${a.target}`)),
      h('div', { class: 'row dim', style: { marginTop: '3px' } },
        h('span', { class: 'mono' }, a.from), h('span', null, a.verb), a.target && h('span', { class: 'mono' }, a.target),
        a.role && h('span', { class: 'tag accent' }, a.role), a.class && h('span', { class: 'tag' }, a.class),
        a.task_id && h('a', { href: '#', onclick: e => { e.preventDefault(); openDrawer(a.task_id); } }, a.task_id),
        h('span', null, ago(a.created_at)))),
    h('div', { class: 'row' },
      h('button', { class: 'ok', onclick: () => decide('allow') }, 'Allow'),
      !compact && h('button', { onclick: () => decide('always'), title: 'Allow and write a policy rule' }, 'Always allow'),
      h('button', { class: 'danger', onclick: () => decide('block') }, 'Block')));
}
export function approvals(root) {
  clear(root, state.approvals.length ? state.approvals.map(a => approvalRow(a)) :
      h('div', { class: 'empty' }, 'Nothing needs a decision. Requests your policy marks "ask" appear here and as a desktop notification.'));
}

// ---- channels -----------------------------------------------------------
export const postLine = p => h('div', { class: 'post' }, h('span', { class: 'ts' }, clock(p.ts)), h('span', { class: 'au' }, p.author), h('span', { class: 'tx' }, p.text));
export function channels(root) { feedPage(root); }

// ---- leases -------------------------------------------------------------
export function leases(root) {
  const res = state.resources;
  clear(root, h('h2', null, 'Resources'),
    res.length ? h('div', { class: 'tablewrap' }, h('table', null,
      h('thead', null, h('tr', null, ['Resource', 'Kind', 'Used', 'Reserved', 'Total', 'Free', 'Held by'].map(x => h('th', null, x)))),
      h('tbody', null, res.map(r => {
        const used = r.used ?? 0, free = Math.max(0, r.total - used - (r.reserved || 0));
        const held = state.leases.filter(l => l.resource === r.name);
        return h('tr', null, h('td', { class: 'mono' }, r.name), h('td', null, r.kind === 'switched' ? (r.used ? 'switched: ' + r.key : 'switched: idle') : r.kind), h('td', null, used), h('td', null, r.reserved || 0),
          h('td', null, r.total), h('td', { style: { color: free ? 'var(--done)' : 'var(--needs)' } }, free), h('td', { class: 'dim' }, held.map(l => l.owner + (l.worker ? ' (via ' + l.worker + ')' : '')).join(', ') || '-', (r.pending || []).map(p => h('span', { class: 'tag warn', title: p.reason || '' }, `⏳ ${p.owner} wants it exclusively`))));
      })))) : h('div', { class: 'empty' }, 'No resources yet. Add GPU or CPU resources under Settings, Limits & resources.'),
    h('h2', null, 'Active leases'),
    state.leases.length ? h('div', { class: 'tablewrap' }, h('table', null,
      h('thead', null, h('tr', null, ['ID', 'Resource', 'Amount', 'Project', 'Owner', 'Reason', 'Acquired', 'Expires', ''].map(x => h('th', null, x)))),
      h('tbody', null, state.leases.map(l => h('tr', null,
        h('td', { class: 'mono' }, l.id), h('td', { class: 'mono' }, l.resource),
        h('td', null, l.exclusive ? 'exclusive' : l.amount),
        h('td', null, l.project || h('span', { class: 'dim', title: l.auto ? 'Held for a model at work: counts for the machine, not for a project' : '' }, l.auto ? 'machine' : '—')), h('td', { class: 'mono' }, l.owner, l.worker && h('span', { class: 'dim' }, ' via ' + l.worker)), h('td', null, l.reason),
        h('td', { class: 'dim' }, ago(l.acquired_at)),
        h('td', { class: 'dim' }, expires(l.expires_at)),
        h('td', null, h('button', { class: 'danger small', onclick: async () => {
          if (!confirm(`Release lease ${l.id} (${l.resource}) held by ${l.owner}?`)) return;
          await act('lease.release', { id: l.id }, 'Released'); await load.leases(); changed();
        } }, 'Release'))))))) : h('div', { class: 'empty' }, 'No leases held. Agents take one before heavy GPU or CPU work.'));
}
const expires = ts => { const s = (Date.parse(ts) - Date.now()) / 1000; return s > 3e7 ? 'while in use' : s > 0 ? 'in ' + dur(s) : 'expired'; };
