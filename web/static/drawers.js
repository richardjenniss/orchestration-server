// The drawers at the left and at the bottom: a handle closes and opens them,
// and their edge can be dragged. Also the small menu that opens at a click.
import { h, svg } from './ui.js';
import { icons } from './icons.js';

const load = key => { try { return JSON.parse(localStorage.getItem(key)) || {}; } catch { return {}; } };
const store = (key, x) => { try { localStorage.setItem(key, JSON.stringify(x)); } catch { /* private window */ } };

// drawer makes el one. side is left or bottom, size [usual, smallest, largest as a part of the window],
// closed its size when it is shut. The size is also in the CSS variable --left or --bottom of the page.
export function drawer(el, { key, side, name, size: [usual, least, most], closed, shut, changed }) {
  const at = { shut: !!shut, size: usual, ...load(key) }, across = side === 'left';
  const room = () => Math.max(least, Math.round((across ? innerWidth : innerHeight) * most));
  const grip = h('button', { type: 'button', class: 'grip ' + side, onclick: () => flip() });
  const edge = h('div', { class: 'edge ' + side, role: 'separator', tabindex: 0, 'aria-orientation': across ? 'vertical' : 'horizontal', 'aria-label': `Size of ${name}`, title: 'Drag to change the size' });
  const draw = () => {
    const n = Math.max(least, Math.min(room(), at.size));
    el.classList.toggle('closed', at.shut);
    document.documentElement.style.setProperty('--' + side, `${at.shut ? closed : n}px`);
    edge.setAttribute('aria-valuenow', String(at.shut ? 0 : n));
    grip.title = `${at.shut ? 'Show' : 'Hide'} ${name}`;
    grip.setAttribute('aria-label', grip.title);
    grip.setAttribute('aria-expanded', String(!at.shut));
  };
  const save = () => store(key, { shut: at.shut, size: at.size });
  function flip(shutNow = !at.shut) { at.shut = shutNow; draw(); save(); changed?.(at.shut); }

  let from = null, was = false;
  edge.addEventListener('pointerdown', e => { if (e.button) return; from = across ? el.getBoundingClientRect().left : innerHeight; was = at.shut; edge.setPointerCapture(e.pointerId); document.body.classList.add('sizing'); e.preventDefault(); });
  edge.addEventListener('pointermove', e => {
    if (from === null) return;
    const n = across ? e.clientX - from : from - e.clientY;
    at.shut = n < (least + closed) / 2; // pulled nearly shut
    if (!at.shut) at.size = Math.max(least, Math.min(room(), Math.round(n)));
    draw();
  });
  const end = () => { if (from === null) return; from = null; document.body.classList.remove('sizing'); save(); if (was !== at.shut) changed?.(at.shut); };
  edge.addEventListener('pointerup', end); edge.addEventListener('pointercancel', end);
  edge.addEventListener('dblclick', () => { at.size = usual; flip(false); });
  edge.addEventListener('keydown', e => {
    const step = { ArrowLeft: across && -20, ArrowRight: across && 20, ArrowUp: !across && 20, ArrowDown: !across && -20 }[e.key];
    if (!step || at.shut) return;
    e.preventDefault(); at.size = Math.max(least, Math.min(room(), at.size + step)); draw(); save();
  });
  addEventListener('resize', draw);
  el.append(edge, grip);
  draw();
  return { flip, get shut() { return at.shut; } };
}

let now = null; // the menu that is open
// popup opens a menu at a point, or below an element. items are { label, icon, run, off, why, cls }, and null for a line between them.
// head is what stands above them.
export function popup(items, where, head) {
  now?.();
  const back = document.activeElement, el = h('div', { class: 'popup', role: 'menu' }, head ? h('div', { class: 'head' }, head) : null, items.map(i => i
    ? h('button', { type: 'button', role: 'menuitem', class: i.cls || '', 'aria-disabled': i.off ? 'true' : null, title: i.off ? i.why : null, onclick: () => { if (i.off) return; close(); i.run(); } }, h('span', { class: 'i' }, icons[i.icon] ? svg(icons[i.icon]) : null), i.label)
    : h('hr')));
  const away = e => { if (!el.contains(e.target)) close(); };
  function close() {
    now = null; el.remove();
    for (const t of ['pointerdown', 'wheel']) removeEventListener(t, away, true);
    removeEventListener('blur', close); removeEventListener('resize', close);
    if (back?.isConnected) back.focus({ preventScroll: true });
  }
  now = close;
  el.addEventListener('contextmenu', e => e.preventDefault());
  el.addEventListener('keydown', e => {
    const l = [...el.querySelectorAll('button')], n = l.indexOf(document.activeElement);
    const to = { ArrowDown: n + 1, ArrowUp: n - 1, Home: 0, End: -1 }[e.key];
    if (to !== undefined) { e.preventDefault(); l.at(to % l.length).focus(); } else if (e.key === 'Escape' || e.key === 'Tab') { e.preventDefault(); close(); }
  });
  document.body.append(el);
  const r = where.getBoundingClientRect?.(), w = el.offsetWidth, ht = el.offsetHeight, x = r ? r.right - w : where.x, y = r ? r.bottom + 4 : where.y;
  el.style.left = `${Math.max(6, Math.min(innerWidth - w - 6, x))}px`;
  el.style.top = `${Math.max(6, y + ht > innerHeight - 6 ? (r ? r.top - 4 : y) - ht : y)}px`;
  for (const t of ['pointerdown', 'wheel']) addEventListener(t, away, true);
  addEventListener('blur', close); addEventListener('resize', close);
  el.querySelector('button:not([aria-disabled])')?.focus({ preventScroll: true });
}
