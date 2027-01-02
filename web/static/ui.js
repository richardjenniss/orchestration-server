// Small helpers shared by all views. Text always goes in as text nodes, so
// names reported by clients can't inject markup.

export function h(tag, attrs, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
    else if (k === 'value' || k === 'checked' || k === 'disabled') e[k] = v;
    else e.setAttribute(k, v === true ? '' : v);
  }
  e.append(...kids.flat(9).filter(k => k !== null && k !== undefined && k !== false));
  return e;
}

// svg draws an icon of lines, 24 by 24.
export const svg = paths => {
  const s = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  s.setAttribute('viewBox', '0 0 24 24');
  s.setAttribute('aria-hidden', 'true');
  for (const d of paths) { const p = document.createElementNS(s.namespaceURI, 'path'); p.setAttribute('d', d); s.append(p); }
  return s;
};

// swap replaces content only when it changed, so focus and scroll survive.
export function swap(el, ...kids) {
  const next = h('div', {}, kids);
  if (el.innerHTML === next.innerHTML) return;
  const id = el.contains(document.activeElement) ? document.activeElement.dataset.k : null, top = el.scrollTop;
  el.replaceChildren(...next.childNodes);
  el.scrollTop = top;
  if (id) el.querySelector(`[data-k="${id}"]`)?.focus();
}

// me is who is signed in, filled in by app.js.
export const me = {};

export async function api(method, path, body) {
  const opt = { method, headers: {} };
  if (body !== undefined) {
    opt.body = body instanceof Blob ? body : JSON.stringify(body);
    opt.headers['Content-Type'] = 'application/json';
  }
  let res;
  try { res = await fetch('/api' + path, opt); }
  catch { throw Object.assign(new Error('the server does not answer'), { offline: true }); }
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw Object.assign(new Error(data.error || `error ${res.status}`), { status: res.status, data });
  return data;
}

const cap = s => s.charAt(0).toUpperCase() + s.slice(1);
export const sentence = s => { s = cap(String(s)); return /[.!?]$/.test(s) ? s : s + '.'; };

export function toast(text, bad) {
  const t = h('div', { class: 'toast' + (bad ? ' bad' : '') }, sentence(text));
  document.getElementById('toasts').append(t);
  setTimeout(() => t.remove(), bad ? 9000 : 3500);
}

export function bytes(n, digits = 1) {
  const u = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return `${i === 0 ? Math.round(n) : n.toFixed(n >= 100 ? 0 : digits)} ${u[i]}`;
}
export const speed = n => bytes(n) + '/s';
export const pct = n => `${n.toFixed(n >= 10 ? 0 : 1)}%`;
export function duration(s) {
  const d = Math.floor(s / 86400), hh = Math.floor(s % 86400 / 3600), m = Math.floor(s % 3600 / 60);
  return d ? `${d} d ${hh} h` : hh ? `${hh} h ${m} min` : m ? `${m} min` : `${Math.floor(s)} s`;
}
export const when = t => new Date(t).toLocaleString();

export const button = (label, onclick, cls = '', attrs = {}) =>
  h('button', { type: 'button', class: 'btn ' + cls, onclick, ...attrs }, label);
// iconButton shows only an icon. Its name appears when the mouse is over it, with why if it can't be used.
export const iconButton = (name, icon, onclick, cls = '', { why, ...attrs } = {}) =>
  h('button', { type: 'button', class: 'icon ' + cls, 'aria-label': name, title: attrs.disabled && why ? `${name}: ${why}` : name, onclick, ...attrs }, svg(icon));
export const panel = (title, body, ...tools) =>
  h('section', { class: 'panel' }, h('header', {}, h('h3', {}, title), tools.length ? h('span', { class: 'sp' }) : null, tools), body);
export const list = pairs => h('dl', {}, pairs.filter(Boolean).map(([k, v]) => [h('dt', {}, k), h('dd', {}, v)]));
export const table = (heads, rows, empty) => h('div', { class: 'scroll' }, h('table', {},
  h('thead', {}, h('tr', {}, heads.map(x => h('th', { class: x.startsWith('#') ? 'num' : '' }, x.replace('#', ''))))),
  h('tbody', {}, rows.length ? rows : h('tr', {}, h('td', { colspan: heads.length, class: 'muted' }, empty)))));
export const meter = (label, value, frac) => h('div', { class: 'meter' },
  h('div', { class: 'l' }, h('span', {}, label), h('span', { class: 'num' }, value)),
  h('div', { class: 't' }, h('div', { class: 'f', style: `width:${Math.max(0, Math.min(100, frac * 100 || 0))}%` })));

let ids = 0;
export function field(label, input, hint) {
  const target = input.matches?.('input,select,textarea') ? input : null;
  if (target && !target.id) target.id = 'f' + (++ids);
  return h('div', { class: 'row' }, h(target ? 'label' : 'div', { class: 'lab', for: target?.id }, label),
    h('div', {}, input, hint ? h('div', { class: 'hint' }, hint) : null));
}
export const text = (value, attrs = {}) => h('input', { type: 'text', value: value ?? '', autocomplete: 'off', spellcheck: 'false', ...attrs });
export const number = (value, attrs = {}) => h('input', { type: 'number', value, ...attrs });
export const select = (value, options, attrs = {}) => {
  const s = h('select', attrs, options.map(([v, l]) => h('option', { value: v }, l)));
  s.value = value;
  if (s.selectedIndex < 0 && options.length) s.selectedIndex = 0;
  return s;
};
export function check(label, checked, attrs = {}) {
  const i = h('input', { type: 'checkbox', checked: !!checked, ...attrs });
  const l = h('label', { class: 'check' }, i, h('span', {}, label));
  l.input = i;
  return l;
}

// form wires a save action to a form and shows its error next to the button.
export function form(rows, save, label = 'Save', extra = []) {
  const err = h('p', { class: 'err', role: 'alert', hidden: true });
  const go = h('button', { type: 'submit', class: 'btn primary' }, label);
  return h('form', {
    onsubmit: async e => {
      e.preventDefault();
      err.hidden = true; go.disabled = true;
      try { await save(); } catch (x) { err.textContent = sentence(x.message); err.hidden = false; }
      go.disabled = false;
    },
  }, rows, err, h('div', { class: 'actions' }, extra, go));
}

// modal opens a window. The X, the Escape key and, for a window that only shows
// something, a click beside it close it. What was typed is not thrown away
// without asking. The window's own buttons call close() and ask nothing.
// With question, the window asks for a decision itself.
export function modal(title, content, { question } = {}) {
  let dirty = false, outside = false;
  const leave = async () => {
    if (!dirty || question || await confirmBox('Close without saving', 'What you entered in this window is lost.', 'Close window', true)) d.close();
  };
  const d = h('dialog', { 'aria-label': title }, h('header', {}, h('h2', {}, title), h('button', { type: 'button', class: 'x', 'aria-label': 'Close', title: 'Close', onclick: leave })), h('div', { class: 'in' }, content));
  const asks = () => question || !!d.querySelector('input,select,textarea');
  for (const t of ['input', 'change']) d.addEventListener(t, e => { if (e.target.type !== 'search') dirty = true; });
  d.addEventListener('cancel', e => { if (e.target === d) { e.preventDefault(); leave(); } }); // a file input sends this event too
  // Pressing and letting go both have to be outside, so that marking text closes nothing.
  d.addEventListener('pointerdown', e => { outside = e.target === d; });
  d.addEventListener('click', e => { if (e.target === d && outside && !asks()) d.close(); });
  d.addEventListener('close', () => d.remove());
  document.body.append(d);
  d.showModal();
  // The X comes first in the window, but is not what people want to press first.
  if (document.activeElement?.classList.contains('x')) (d.querySelector('.in input, .in select, .in textarea, .in button, .in a') || d).focus();
  return d;
}

export function confirmBox(title, message, label, danger) {
  return new Promise(resolve => {
    let ok = false;
    const d = modal(title, [h('div', {}, message), h('div', { class: 'actions' },
      button('Cancel', () => d.close()),
      button(label, () => { ok = true; d.close(); }, danger ? 'danger' : 'primary'))], { question: true });
    d.addEventListener('close', () => resolve(ok));
  });
}
