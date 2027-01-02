import { h, api, toast, button, form, check } from './ui.js';
import { startKiosk } from './kiosk.js';
import { findPage, showPage, drawMenu } from './menu.js';
import { serverMenu } from './server.js';
import { clientMenu, clientAddress, clientBar, clientDot } from './client.js';
import { screensPage } from './screens.js';
import { networkPage } from './network.js';
import { tasksPanel } from './tasks.js';
import { topBar } from './topbar.js';
import { savingWarning } from './saving.js';

// Pages over all clients, without a menu of their own.
const pages = { screens: screensPage, 'network-map': networkPage };

const app = document.getElementById('app');
let me = {}, state = null, view = null, shell = null, timer = 0;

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
  // With an LDAP server people have their own accounts. The box is for the first administrator, and ticks itself while LDAP is down.
  const user = h('input', { type: 'text', id: 'user', autocomplete: 'username', autocapitalize: 'none', spellcheck: 'false' });
  const who = h('div', {}, h('label', { for: 'user' }, 'User name'), user), label = h('label', { for: 'pw' });
  const local = check('Local login', !!info.ldapDown, { onchange: () => { mode(); (local.input.checked ? pw : user).focus(); } });
  const down = h('p', { class: 'hint', hidden: !info.ldapDown }, 'The LDAP server does not answer, so use the password of this server.');
  const mode = () => { const ldap = info.ldap && !local.input.checked; who.hidden = !ldap; user.required = ldap; label.textContent = ldap ? 'Password' : 'Administrator password'; };
  local.hidden = !info.ldap; mode();
  const body = info.setupDone
    ? form([who, label, pw, local, down], async () => {
      const ldap = info.ldap && !local.input.checked;
      await api('POST', '/login', ldap ? { user: user.value, password: pw.value } : { password: pw.value, local: true });
      start();
    }, 'Sign in')
    : h('p', {}, 'Choose the administrator password on the server\'s own screen first. Then reload this page.');
  app.replaceChildren(h('main', { class: 'login' }, h('section', { class: 'panel' },
    h('header', {}, h('img', { src: 'icon.svg', alt: '' }), h('h2', {}, 'Orchestration Server')), h('div', { class: 'in' }, body))));
  (who.hidden ? pw : user).focus();
}

function buildShell(info) {
  const s = {
    tree: h('nav', { class: 'tree', 'aria-label': 'Clients' }), warning: h('div', { class: 'across' }), bar: h('div', { class: 'bar' }),
    tabs: h('nav', { class: 'tabs', 'aria-label': 'Pages' }), view: h('div', { class: 'view' }), tasks: tasksPanel(swap),
  };
  const showMenu = on => { s.tabs.classList.toggle('show', on); s.where.setAttribute('aria-expanded', String(on)); };
  s.where = h('button', { type: 'button', class: 'where', 'aria-expanded': 'false', onclick: () => showMenu(!s.tabs.classList.contains('show')) }); // on small screens
  s.closeMenu = () => showMenu(false);
  s.top = topBar(() => s.root.classList.toggle('open'), () => s.root.classList.remove('open'), async () => { await api('POST', '/logout').catch(() => {}); start(); },
    (info.user || '') + (info.readOnly ? ' (read only)' : ''));
  s.root = h('div', { class: 'shell' },
    s.top.node,
    s.tree, h('main', { class: 'main' }, s.warning, s.bar, h('div', { class: 'body' }, s.where, s.tabs, s.view)), s.tasks.node);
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
  swap(shell.warning, savingWarning(state, me, refresh));
  shell.tasks.update(state);
  shell.top.update(state);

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
    if (!shell) shell = buildShell(me);
    shell.lost?.remove(); shell.lost = null;
    drawFrame();
  } catch (e) {
    if (e.status === 401) return start();
    if (!e.offline) { console.error(e); if (!e.status) throw e; }
    if (shell && !shell.lost) {
      shell.top.lost();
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
    me = info;
    if (info.signedIn) return refresh();
    login(info);
  } catch (e) {
    toast(e.message, true);
    setTimeout(start, 3000);
  }
}

addEventListener('hashchange', () => { if (state && shell) drawFrame(); });
start();
