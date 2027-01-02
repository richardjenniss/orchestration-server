// The on-screen keyboard. It sends the place of a key, like a real keyboard,
// so the VM's own layout decides which character comes out.
import { h, api, button } from './ui.js';

let loaded = null;
export function loadKeyboards() {
  loaded ||= api('GET', '/keyboards').then(d => {
    const can = Object.fromEntries(d.layouts.map(l => [l.id, new Set([' ', '\n', '\t', ...Object.values(l.keys).flat()])]));
    const ok = (set, x) => (set.has(x) && !/\p{Mn}/u.test(x)) || !!d.compose[x]?.every(y => set.has(y));
    // The server replaces or drops these before typing.
    const clean = t => t.replaceAll('\r\n', '\n').replaceAll('\u00a0', ' ').replace(/[^\P{Cc}\n\t]|\ufeff/gu, '');
    return { layouts: d.layouts, missing: (id, t) => [...new Set(clean(t))].filter(x => !ok(can[id], x)) };
  });
  loaded.catch(() => { loaded = null; });
  return loaded;
}

const XK = { Escape: 0xff1b, Backspace: 0xff08, Tab: 0xff09, Enter: 0xff0d, CapsLock: 0xffe5, ShiftLeft: 0xffe1, ShiftRight: 0xffe2, ControlLeft: 0xffe3, ControlRight: 0xffe4,
  AltLeft: 0xffe9, AltRight: 0xfe03, MetaLeft: 0xffeb, MetaRight: 0xffec, ContextMenu: 0xff67, Insert: 0xff63, Delete: 0xffff, Home: 0xff50, End: 0xff57, PageUp: 0xff55, PageDown: 0xff56,
  ArrowUp: 0xff52, ArrowDown: 0xff54, ArrowLeft: 0xff51, ArrowRight: 0xff53, PrintScreen: 0xff61, ScrollLock: 0xff14, Pause: 0xff13, Space: 0x20 };
for (let i = 1; i <= 12; i++) XK['F' + i] = 0xffbd + i;

const names = { Escape: 'Esc', Backspace: '⌫', Tab: 'Tab', Enter: 'Enter', CapsLock: 'Caps', ShiftLeft: 'Shift', ShiftRight: 'Shift', ControlLeft: 'Ctrl', ControlRight: 'Ctrl', AltLeft: 'Alt', AltRight: 'AltGr',
  MetaLeft: 'Win', MetaRight: 'Win', ContextMenu: 'Menu', Insert: 'Ins', Delete: 'Del', Home: 'Home', End: 'End', PageUp: 'PgUp', PageDown: 'PgDn', ArrowUp: '↑', ArrowDown: '↓', ArrowLeft: '←', ArrowRight: '→',
  PrintScreen: 'PrtSc', ScrollLock: 'ScrLk', Pause: 'Pause', Space: '' };
const spoken = { Backspace: 'Backspace', ArrowUp: 'Up', ArrowDown: 'Down', ArrowLeft: 'Left', ArrowRight: 'Right', Space: 'Space', MetaLeft: 'Windows key', MetaRight: 'Windows key' };
const sticky = ['ShiftLeft', 'ShiftRight', 'ControlLeft', 'ControlRight', 'AltLeft', 'AltRight', 'MetaLeft', 'MetaRight'];
const letters = s => [...s].map(x => 'Key' + x);
const digits = [...'1234567890'].map(x => 'Digit' + x);

// A row is a list of keys. A number behind a key is its width in units.
const rows = l => {
  const has = k => !!l.keys[k], iso = has('IntlBackslash');
  return [
    ['Escape', ...Array.from({ length: 12 }, (_, i) => 'F' + (i + 1)), 'PrintScreen', 'ScrollLock', 'Pause'],
    ['Backquote', ...digits, 'Minus', 'Equal', 'Backspace', 2, 'Insert', 'Home', 'PageUp'],
    ['Tab', 1.5, ...letters('QWERTYUIOP'), 'BracketLeft', 'BracketRight', ...(iso ? ['Enter', 1.5] : ['Backslash', 1.5]), 'Delete', 'End', 'PageDown'],
    ['CapsLock', 1.75, ...letters('ASDFGHJKL'), 'Semicolon', 'Quote', ...(iso ? ['Backslash', 2.25] : ['Enter', 2.25]), '', 3],
    ['ShiftLeft', iso ? 1.25 : 2.25, ...(iso ? ['IntlBackslash'] : []), ...letters('ZXCVBNM'), 'Comma', 'Period', 'Slash', ...(has('IntlRo') ? ['IntlRo'] : []), 'ShiftRight', has('IntlRo') ? 1.75 : 2.75, '', 1, 'ArrowUp', '', 1],
    ['ControlLeft', 1.5, 'MetaLeft', 1.25, 'AltLeft', 1.25, 'Space', 6, 'AltRight', 1.25, 'MetaRight', 1.25, 'ContextMenu', 1, 'ControlRight', 1.5, 'ArrowLeft', 'ArrowDown', 'ArrowRight']];
};

const shortcuts = [['Ctrl+Alt+Del', 'ControlLeft', 'AltLeft', 'Delete'], ['Alt+Tab', 'AltLeft', 'Tab'], ['Alt+F4', 'AltLeft', 'F4'], ['Win', 'MetaLeft'], ['Win+R', 'MetaLeft', 'KeyR'], ['Win+X', 'MetaLeft', 'KeyX'],
  ['Win+E', 'MetaLeft', 'KeyE'], ['Win+L', 'MetaLeft', 'KeyL'], ['Ctrl+Shift+Esc', 'ControlLeft', 'ShiftLeft', 'Escape'], ['Ctrl+Alt+F2', 'ControlLeft', 'AltLeft', 'F2']];

export function keyboardPanel(layout, send) {
  const held = new Set(), caps = {};
  // A plain character has its own code as key symbol. The VM goes by the place, text screens and containers by the character.
  const sym = k => { const v = layout.keys[k]; const x = v && ((held.has('AltRight') ? v[2] : held.has('ShiftLeft') || held.has('ShiftRight') ? v[1] : 0) || v[0]).codePointAt(0); return XK[k] || (x > 0xff ? 0x1000000 + x : x) || 0; };
  const show = x => /\p{Mn}/u.test(x) ? '\u25cc' + x : x;
  const label = k => {
    const v = layout.keys[k];
    if (!v) return names[k] ?? k;
    if (/^\p{L}$/u.test(v[0]) && v[1] === v[0].toUpperCase()) return [h('b', {}, v[1]), v[2] ? h('small', {}, show(v[2])) : null];
    return [v[1] ? h('span', {}, show(v[1])) : null, h('b', {}, show(v[0])), v[2] ? h('small', {}, show(v[2])) : null];
  };
  const mark = () => { for (const k of sticky) caps[k]?.setAttribute('aria-pressed', String(held.has(k))); };
  const letGo = () => { for (const k of [...held].reverse()) send(sym(k), k, false); held.clear(); mark(); };
  const key = (k, width) => {
    if (!k) return h('span', { style: `flex:${width} 0 0` });
    const isSticky = sticky.includes(k);
    let down = false;
    const press = () => {
      if (isSticky) {
        if (held.delete(k)) send(sym(k), k, false); else { held.add(k); send(sym(k), k, true); }
        mark();
      } else if (!down) { down = true; b.classList.add('down'); send(sym(k), k, true); }
    };
    const up = () => { if (down) { down = false; b.classList.remove('down'); send(sym(k), k, false); letGo(); } };
    const b = h('button', {
      type: 'button', style: `flex:${width} 0 0`, 'aria-label': spoken[k] || (layout.keys[k] ? layout.keys[k][0] : names[k]) || k, 'aria-pressed': isSticky ? 'false' : null,
      // The screen keeps the focus, and a key that is held repeats in the VM.
      onpointerdown: e => { e.preventDefault(); try { b.setPointerCapture(e.pointerId); } catch { /* the pointer is gone already */ } press(); },
      onpointerup: up, onpointercancel: up, oncontextmenu: e => e.preventDefault(),
      onclick: e => { if (e.detail === 0) { press(); up(); } }, // pressed with the keyboard
    }, label(k));
    caps[k] = b;
    return b;
  };
  const combo = ks => { letGo(); for (const k of ks) send(sym(k), k, true); for (const k of [...ks].reverse()) send(sym(k), k, false); };
  return h('div', { class: 'osk', role: 'group', 'aria-label': 'On-screen keyboard' },
    h('div', { class: 'short' }, shortcuts.map(([n, ...ks]) => button(n, () => combo(ks)))),
    rows(layout).map(r => h('div', { class: 'r' }, r.map((k, i) => typeof k === 'number' ? null : key(k, typeof r[i + 1] === 'number' ? r[i + 1] : 1)))));
}
