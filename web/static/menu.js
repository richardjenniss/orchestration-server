// The menu beside a page: sections that open and close, and how an address finds its page.
//
// A menu is a list of entries:
//   id      the part of the address after #server/ or #client/101/, such as 'storage' or 'vm/first/hardware'
//   name    what the menu shows
//   open    makes the page: open(el, { refresh, swap, id, sub, vm }) returns { update(state, client), close() }.
//           An entry without it is only a section, and a click opens or closes it
//   kids    the entries below it
//   flush   true, or a function of sub, for a page that fills the whole area
//   hidden  the entry shows up only while its page is open, for pages that are reached from another page
//   unfold  it is open until somebody closes it, and opening its page leaves that as it is
//   vm      the ID of the VM that the page is about
// { group: 'This PC' } is a heading for the entries after it.
// What follows the id in the address is given to the page as sub.
import { h } from './ui.js';

const KEY = 'orch-menu';
let opened = {};
try { opened = JSON.parse(localStorage.getItem(KEY)) || {}; } catch { /* the menu starts closed */ }
const isOpen = (key, n) => opened[key] ?? !!n.unfold;
const remember = (key, n, on) => {
  if (isOpen(key, n) === on) return;
  if (on === !!n.unfold) delete opened[key]; else opened[key] = on;
  try { localStorage.setItem(KEY, JSON.stringify(opened)); } catch { /* only until the page is closed */ }
};

const walk = (l, f, up = []) => l.forEach(n => { if (n.group) return; f(n, up); if (n.kids) walk(n.kids, f, [...up, n]); });

// findPage returns the entry for an address, the sections it is in, and the rest of the address.
// An address that does not exist leads to the first page.
export function findPage(menu, address) {
  let best = null, first = null;
  walk(menu, (n, up) => {
    if (!n.open) return;
    first ||= { node: n, up, sub: [] };
    if (address !== n.id && !address.startsWith(n.id + '/')) return;
    if (!best || n.id.length > best.node.id.length) best = { node: n, up, sub: address.slice(n.id.length + 1).split('/').filter(Boolean) };
  });
  return best || first;
}

// showPage opens the sections around a page, so that its entry can be seen.
export const showPage = (kind, { node, up }) => [...up, node].forEach(n => { if (n.kids && !(n === node && n.unfold)) remember(`${kind}:${n.id}`, n, true); });

// drawMenu returns the entries as elements. page is from findPage, go opens an address, redraw draws the menu again.
export function drawMenu(kind, menu, page, go, redraw) {
  const entry = (n, depth) => {
    if (n.group) return h('div', { class: 'group' }, n.group);
    const here = n === page.node;
    if (n.hidden && !here) return null;
    const kids = (n.kids || []).filter(k => !k.hidden || k === page.node), key = `${kind}:${n.id}`, on = isOpen(key, n);
    const toggle = () => { remember(key, n, !on); redraw(); };
    return [h('div', { class: 'entry' + (here ? ' here' : ''), style: `--depth:${depth}` },
      kids.length ? h('button', { type: 'button', class: 'fold', 'data-k': 'fold-' + n.id, 'aria-expanded': String(on), 'aria-label': `Pages under ${n.name}`, onclick: toggle }) : h('span', { class: 'fold' }),
      h('button', { type: 'button', class: 'name', 'data-k': 'page-' + n.id, title: n.name, 'aria-current': here ? 'page' : null, 'aria-expanded': n.open ? null : String(on),
        onclick: n.open ? () => { if (kids.length && !n.unfold) remember(key, n, true); here ? redraw() : go(n.id); } : toggle }, n.name)),
    on ? kids.map(k => entry(k, depth + 1)) : null];
  };
  return menu.map(n => entry(n, 0));
}
