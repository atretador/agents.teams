// Activity feed shared by the board strip and the Channels page.
// Three kinds of line, each with its own colour you can change: ops (broker + agents on #ops),
// lobby (agent chatter on #lobby) and yours.
import { h, clear, state, agentById, act, load, changed, ago, clock, icon, harnessMark } from './lib.js';

export const PALETTE = ['#3fc8ea', '#8c9bff', '#4fd6a0', '#ffb454', '#ff6b72', '#f08ab5', '#c08cff', '#e0a96d', '#9ad94f', '#7b86a8'];
const KINDS = [['ops', 'Ops'], ['lobby', 'Lobby'], ['you', 'You']];
const DEFAULTS = { ops: '#3fc8ea', lobby: '#8c9bff', you: '#4fd6a0' };

const prefs = { colors: { ...DEFAULTS }, open: false, filter: 'all' };
try { Object.assign(prefs, JSON.parse(localStorage.getItem('at.feed') || '{}')); prefs.colors = { ...DEFAULTS, ...prefs.colors }; } catch { /* keep defaults */ }
const save = () => { try { localStorage.setItem('at.feed', JSON.stringify(prefs)); } catch { /* storage unavailable */ } };

const ui = { paused: false, frozen: null, showColors: false, expanded: new Set(), scroll: {} };

const keyOf = p => `${p.channel}:${p.id ?? p.ts + p.author}`;
export const kindOf = p => (p.author === 'user' || p.author === 'you') ? 'you' : p.channel === 'lobby' ? 'lobby' : 'ops';
const colorOf = p => prefs.colors[kindOf(p)];

function allPosts() {
  return [...(state.channels.ops || []), ...(state.channels.lobby || [])].sort((a, b) => Date.parse(a.ts) - Date.parse(b.ts));
}
function visible() {
  let list = allPosts();
  const pending = ui.paused && ui.frozen ? list.filter(p => !ui.frozen.has(keyOf(p))).length : 0;
  if (ui.paused && ui.frozen) list = list.filter(p => ui.frozen.has(keyOf(p)));
  const shown = prefs.filter === 'all' ? list : list.filter(p => kindOf(p) === prefs.filter);
  return { list, shown, pending };
}
function setPaused(on) {
  ui.paused = on;
  ui.frozen = on ? new Set(allPosts().map(keyOf)) : null;
  changed();
}

// ---- one line of the feed --------------------------------------------------
function who(p) {
  const a = agentById(p.author);
  return harnessMark(a ? a.harness : p.author);
}
function line(p) {
  const k = keyOf(p), open = ui.expanded.has(k), kind = kindOf(p);
  return h('div', { class: 'fl' + (open ? ' open' : '') + ' k-' + kind, style: `--fc:${colorOf(p)}`, tabindex: 0, role: 'button', 'aria-expanded': String(open),
      onclick: () => { open ? ui.expanded.delete(k) : ui.expanded.add(k); changed(); },
      onkeydown: e => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); e.currentTarget.click(); } } },
    h('span', { class: 'fl-ts mono', title: p.ts }, clock(p.ts)),
    who(p), h('span', { class: 'fl-au mono' }, p.author), p.project && h('span', { class: 'tag' }, p.project),
    h('span', { class: 'fl-tx' }, p.text),
    open && h('span', { class: 'fl-meta' }, `#${p.channel} · ${ago(p.ts)}`));
}

// ---- controls: filter chips, pause, colours ---------------------------------
function controls(pending) {
  const chips = [['all', 'All'], ...KINDS].map(([k, l]) => h('button', { class: 'chip' + (prefs.filter === k ? ' on' : ''), 'aria-pressed': String(prefs.filter === k),
    style: k !== 'all' ? `--fc:${prefs.colors[k]}` : null, onclick: () => { prefs.filter = k; save(); changed(); } }, k !== 'all' && h('i', { class: 'cd' }), l));
  const picker = ui.showColors && h('div', { class: 'colorpanel' }, KINDS.map(([k, l]) => h('div', { class: 'cp-row' },
    h('span', { class: 'cp-l' }, h('i', { class: 'cd', style: `--fc:${prefs.colors[k]}` }), l),
    h('div', { class: 'swatches' }, PALETTE.map(c => h('button', { class: 'sw' + (prefs.colors[k].toLowerCase() === c ? ' on' : ''), style: `--c:${c}`, title: c, 'aria-label': `${l} colour ${c}`,
      onclick: () => { prefs.colors[k] = c; save(); changed(); } })),
      h('input', { type: 'color', value: prefs.colors[k], title: 'Custom colour', onchange: e => { prefs.colors[k] = e.target.value; save(); changed(); } })))),
    h('button', { class: 'ghost small', onclick: () => { prefs.colors = { ...DEFAULTS }; save(); changed(); } }, 'Reset colours'));
  return h('div', { class: 'feedctl' },
    h('div', { class: 'row' }, h('div', { class: 'chips' }, chips), h('span', { style: { flex: 1 } }),
      h('button', { class: 'small' + (ui.paused ? ' paused-on' : ''), onclick: () => setPaused(!ui.paused), title: ui.paused ? 'Show new posts again' : 'Freeze the feed so it stops moving' },
        icon(ui.paused ? 'play' : 'pause', 13), ui.paused ? (pending ? `Resume · ${pending} new` : 'Resume') : 'Pause'),
      h('button', { class: 'small', 'aria-expanded': String(ui.showColors), onclick: () => { ui.showColors = !ui.showColors; changed(); } }, icon('palette', 13), 'Colours')),
    picker);
}

function scrolled(el, key, stick) {
  el.addEventListener('scroll', () => { ui.scroll[key] = { top: el.scrollTop, atEnd: el.scrollHeight - el.scrollTop - el.clientHeight < 40 }; });
  requestAnimationFrame(() => {
    const s = ui.scroll[key];
    if (stick === 'bottom' && (!s || s.atEnd) && !ui.paused) el.scrollTop = el.scrollHeight;
    else if (s) el.scrollTop = s.top;
  });
}

// ---- board strip --------------------------------------------------------------
export function feedStrip() {
  const { shown, pending, list } = visible();
  const newest = shown[shown.length - 1];
  const head = h('div', { class: 'strip-h' },
    h('button', { class: 'ghost small strip-t', 'aria-expanded': String(prefs.open), onclick: () => { prefs.open = !prefs.open; save(); changed(); } },
      icon(prefs.open ? 'down' : 'right', 14), h('span', { class: 'strip-title' }, 'Activity')),
    !prefs.open && (newest
      ? h('div', { class: 'strip-now fl k-' + kindOf(newest), style: `--fc:${colorOf(newest)}`, onclick: () => { prefs.open = true; ui.expanded.add(keyOf(newest)); save(); changed(); } },
          h('span', { class: 'fl-ts mono' }, clock(newest.ts)), who(newest), h('span', { class: 'fl-au mono' }, newest.author), h('span', { class: 'fl-tx' }, newest.text))
      : h('span', { class: 'sub' }, 'Nothing yet')),
    h('span', { class: 'sub strip-n' }, list.length ? `${list.length} posts` : ''),
    !prefs.open && h('button', { class: 'ghost small' + (ui.paused ? ' paused-on' : ''), onclick: () => setPaused(!ui.paused), title: ui.paused ? 'Resume' : 'Pause' }, icon(ui.paused ? 'play' : 'pause', 13)));
  if (!prefs.open) return h('section', { class: 'strip' }, head);
  const rows = [...shown].reverse();
  const box = h('div', { class: 'feedlist strip-list' }, rows.length ? rows.map(line) : h('div', { class: 'none' }, 'No activity yet. Lease grants, new workers and agent notes show up here.'));
  scrolled(box, 'strip');
  return h('section', { class: 'strip open' }, head, controls(pending), box);
}

// ---- channels page -------------------------------------------------------------
let page = null;
export function feedPage(root) {
  const { shown, pending } = visible();
  const box = h('div', { class: 'feedlist page-list' }, shown.length ? shown.map(line)
    : h('div', { class: 'empty' }, 'Nothing has been posted yet. Agents write here with at_post, and the broker logs lease grants and spawns to #ops.'));
  scrolled(box, 'page', 'bottom');
  if (!page) {
    const input = h('input', { type: 'text', placeholder: 'Post a note for the agents' });
    const chan = h('select', { 'aria-label': 'Channel' }, h('option', { value: 'lobby' }, '#lobby'), h('option', { value: 'ops' }, '#ops'));
    const send = async () => {
      const text = input.value.trim(); if (!text) return;
      input.value = '';
      if (await act('post', { channel: chan.value, text })) { await load.channel(chan.value); changed(); }
    };
    input.addEventListener('keydown', e => { if (e.key === 'Enter') send(); });
    page = { input, el: h('div', { class: 'feedpage' }), slot: h('div', { class: 'feedslot' }), composer: h('div', { class: 'composer' }, chan, input, h('button', { class: 'primary', onclick: send }, 'Post')) };
  }
  clear(page.slot, controls(pending), box);
  clear(page.el, page.slot, page.composer);
  if (!root.contains(page.el)) clear(root, page.el);
}
