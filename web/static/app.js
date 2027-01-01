import { h, api, toast, sentence, button, form } from './ui.js';
import { startKiosk } from './kiosk.js';
import { findPage, showPage, drawMenu } from './menu.js';
import { serverMenu } from './server.js';
import { clientMenu, clientAddress, clientBar, clientDot } from './client.js';
import { screensPage } from './screens.js';
import { networkPage } from './network.js';

// Pages over all clients, without a menu of their own.
const pages = { screens: screensPage, 'network-map': networkPage };

const app = document.getElementById('app');
let state = null, view = null, shell = null, timer = 0;

// The address after # says what is open: #server/clients, #client/101/vm/first/hardware or #screens
function route() {
  const p = location.hash.slice(1).split('/');
  if (p[0] === 'client') return { kind: 'client', id: Number(p[1]), page: p.slice(2).join('/') };
  if (pages[p[0]]) return { kind: p[0], id: 0, page: '' };
  return { kind: 'server', id: 0, page: p.slice(1).join('/') };
}
export const go = to => { location.hash = to; };

function login(info) {
  clearTimeout(timer);
  view?.close?.(); view = shell = null;
  const pw = h('input', { type: 'password', id: 'pw', autocomplete: 'current-password', required: true });
  const body = info.setupDone
    ? form([h('label', { for: 'pw' }, 'Administrator password'), pw], async () => {
      await api('POST', '/login', { password: pw.value });
      start();
    }, 'Sign in')
    : h('p', {}, 'Choose the administrator password on the server\'s own screen first. Then reload this page.');
  app.replaceChildren(h('main', { class: 'login' }, h('section', { class: 'panel' },
    h('header', {}, h('img', { src: 'icon.svg', alt: '' }), h('h2', {}, 'Orchestration Server')), h('div', { class: 'in' }, body))));
  pw.focus();
}

function buildShell() {
  const s = {
    tree: h('nav', { class: 'tree', 'aria-label': 'Clients' }), bar: h('div', { class: 'bar' }),
    tabs: h('nav', { class: 'tabs', 'aria-label': 'Pages' }), view: h('div', { class: 'view' }), log: h('div', { class: 'log', tabindex: 0, 'aria-label': 'Task log' }),
  };
  const showMenu = on => { s.tabs.classList.toggle('show', on); s.where.setAttribute('aria-expanded', String(on)); };
  s.where = h('button', { type: 'button', class: 'where', 'aria-expanded': 'false', onclick: () => showMenu(!s.tabs.classList.contains('show')) }); // on small screens
  s.closeMenu = () => showMenu(false);
  s.root = h('div', { class: 'shell' },
    h('header', { class: 'top' }, button('Menu', () => s.root.classList.toggle('open'), 'menu'), h('img', { src: 'icon.svg', alt: '' }),
      h('h1', {}, 'Orchestration Server'), h('span', { class: 'sp' }),
      button('Sign out', async () => { await api('POST', '/logout').catch(() => {}); start(); })),
    s.tree, h('main', { class: 'main' }, s.bar, h('div', { class: 'body' }, s.where, s.tabs, s.view)), s.log);
  app.replaceChildren(s.root);
  return s;
}

// swap replaces content only when it changed, so focus and scroll survive.
function swap(el, ...kids) {
  const next = h('div', {}, kids);
  if (el.innerHTML === next.innerHTML) return;
  const id = el.contains(document.activeElement) ? document.activeElement.dataset.k : null, top = el.scrollTop;
  el.replaceChildren(...next.childNodes);
  el.scrollTop = top;
  if (id) el.querySelector(`[data-k="${id}"]`)?.focus();
}

// samePage is where a click on another client leads. VMs have other IDs there.
const samePage = page => page.replace(/^vm\/[^/]+/, 'vm/main') || 'summary';

// The menu of another client can look the same and then is not drawn again, so this asks which one is open.
const goHere = id => { const r = route(); go(r.kind === 'client' ? `client/${r.id}/${id}` : `server/${id}`); };

function drawFrame() {
  const r = route(), client = r.kind === 'client' ? state.clients.find(c => c.id === r.id) : null;
  if (r.kind === 'client' && !client) { go('server/clients'); return; }
  const node = (to, cls, dot, name, current) => h('button', { type: 'button', class: cls, 'data-k': to, 'aria-current': String(current), onclick: () => { shell.root.classList.remove('open'); go(to); } }, dot, h('span', { class: 'name' }, name));
  swap(shell.tree,
    node('server/summary', '', h('span', { class: 'dot ' + (state.applyError ? 'err' : 'run') }), 'Server', r.kind === 'server'),
    Object.entries(pages).map(([k, x]) => node(k, '', x.icon(), x.name, r.kind === k)),
    h('div', { class: 'head' }, 'Clients'),
    state.clients.length ? state.clients.map(c => node(`client/${c.id}/${r.kind === 'client' ? samePage(r.page) : 'summary'}`, 'kid', clientDot(c), `${c.id} (${c.name})`, c === client))
      : h('div', { class: 'empty' }, 'None yet. Start a machine from the network or an iPXE drive.'));

  const whole = pages[r.kind], menu = whole ? [] : client ? clientMenu(state, client) : serverMenu(state);
  const page = whole ? { node: whole, up: [], sub: [] } : findPage(menu, client ? clientAddress(client, r.page) : r.page), entry = page.node, sub = page.sub;
  const key = [r.kind, r.id, entry.id || '', entry.vm ?? '-', ...sub].join('/'), fresh = view?.key !== key;
  if (fresh && !whole) { showPage(r.kind, page); shell.closeMenu(); }
  shell.tabs.hidden = shell.where.hidden = !!whole;
  shell.where.textContent = [...page.up, entry].map(n => n.name).join(', ');
  swap(shell.bar, client ? clientBar(client, refresh, entry.vm) : whole ? h('h2', {}, whole.name) : h('h2', {}, 'Server ' + state.serverIp));
  swap(shell.tabs, drawMenu(r.kind, menu, page, goHere, drawFrame));
  swap(shell.log, h('table', {}, h('thead', {}, h('tr', {}, ['Time', 'Client', 'Task', 'Result'].map(x => h('th', {}, x)))),
    h('tbody', {}, [...state.events].reverse().slice(0, 100).map(e => {
      const c = state.clients.find(x => x.id === e.client);
      return h('tr', {}, h('td', { class: 'num' }, new Date(e.time).toLocaleString()), h('td', {}, c ? `${c.id} (${c.name})` : e.client || 'Server'),
        h('td', {}, e.what), h('td', { class: e.error ? 'fail' : '' }, e.error ? 'Failed: ' + sentence(e.error) : 'OK'));
    }))));

  if (fresh) {
    view?.close?.();
    shell.view.replaceChildren();
    shell.view.className = 'view' + ((typeof entry.flush === 'function' ? entry.flush(sub) : entry.flush) ? ' flush' : '');
    shell.view.scrollTop = 0;
    view = { key, ...entry.open(shell.view, { refresh, swap, id: r.id, sub, vm: entry.vm }) };
  }
  view.update?.(state, client);
}

async function refresh() {
  clearTimeout(timer);
  try {
    state = await api('GET', '/state');
    if (!shell) shell = buildShell();
    shell.lost?.remove(); shell.lost = null;
    drawFrame();
  } catch (e) {
    if (e.status === 401) return start();
    if (!e.offline) { console.error(e); if (!e.status) throw e; }
    if (shell && !shell.lost) {
      shell.lost = h('div', { class: 'note bad', role: 'alert' }, h('span', {}, 'The server does not answer. This page keeps trying. If you changed the server\'s address, open the new one.'));
      shell.view.before(shell.lost);
      shell.root.querySelector('.main').prepend(shell.lost);
    }
  }
  timer = setTimeout(refresh, 2000);
}

async function start() {
  try {
    const info = await api('GET', '/session');
    startKiosk(info, start);
    if (info.signedIn) return refresh();
    login(info);
  } catch (e) {
    toast(e.message, true);
    setTimeout(start, 3000);
  }
}

addEventListener('hashchange', () => { if (state && shell) drawFrame(); });
start();
