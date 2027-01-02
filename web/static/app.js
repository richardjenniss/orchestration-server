import { me as signedIn, h, swap, api, toast, button, form, check } from './ui.js';
import { startKiosk } from './kiosk.js';
import { findPage, showPage, drawMenu } from './menu.js';
import { serverMenu } from './server.js';
import { clientMenu, clientAddress, partOf } from './client.js';
import { servicePages } from './services.js';
import { drawTree, partBar, servicePart, serverPart } from './tree.js';
import { drawer } from './drawers.js';
import { screensPage } from './screens.js';
import { networkPage } from './network.js';
import { picturePage } from './pictures.js';
import { isHost, machineOf, hostAddress } from './machines.js';
import { technician } from './technician.js';
import { tasksPanel } from './tasks.js';
import { topBar } from './topbar.js';
import { savingWarning } from './saving.js';

// Pages over all clients, without a menu of their own.
const pages = { screens: screensPage, 'network-map': networkPage, picture: picturePage };

const app = document.getElementById('app');
let me = {}, state = null, view = null, shell = null, timer = 0;

// The address after # says what is open: #server/clients, #client/101/vm/first/hardware or #screens
function route() {
  const p = location.hash.slice(1).split('/');
  if (p[0] === 'client') return { kind: 'client', id: Number(p[1]), page: p.slice(2).join('/') };
  if (pages[p[0]]) return { kind: p[0], id: 0, page: '', sub: p.slice(1) };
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
    tree: h('nav', { class: 'tree', 'aria-label': 'Machines' }), warning: h('div', { class: 'across' }), bar: h('div', { class: 'bar' }),
    tabs: h('nav', { class: 'tabs', 'aria-label': 'Pages' }), view: h('div', { class: 'view' }), tasks: tasksPanel(),
  };
  const showMenu = on => { s.tabs.classList.toggle('show', on); s.where.setAttribute('aria-expanded', String(on)); };
  s.where = h('button', { type: 'button', class: 'where', 'aria-expanded': 'false', onclick: () => showMenu(!s.tabs.classList.contains('show')) }); // on small screens
  s.closeMenu = () => showMenu(false);
  s.top = topBar(() => s.root.classList.toggle('open'), () => s.root.classList.remove('open'), async () => { await api('POST', '/logout').catch(() => {}); start(); },
    (info.user || '') + (info.readOnly ? ' (read only)' : ''));
  const side = h('aside', { class: 'side' }, s.tree);
  drawer(side, { key: 'orch-tree', side: 'left', name: 'the machines', size: [250, 180, 0.4], closed: 52, shut: innerWidth > 760 && innerWidth <= 1000 });
  s.root = h('div', { class: 'shell' },
    s.top.node,
    side, h('main', { class: 'main' }, s.warning, s.bar, h('div', { class: 'body' }, s.where, s.tabs, s.view)), s.tasks.node);
  app.replaceChildren(s.root);
  return s;
}

// The menu of another client can look the same and then is not drawn again, so this asks which one is open.
const goHere = id => { const r = route(); go(r.kind === 'client' ? `client/${r.id}/${id}` : `server/${id}`); };
const latest = () => state;

function drawFrame() {
  const r = route(), client = r.kind === 'client' ? machineOf(state, r.id) : null;
  if (r.kind === 'client' && !client) { go('server/clients'); return; }
  const whole = pages[r.kind], address = client ? clientAddress(client, r.page) : r.page;
  // The server itself has the pages of its VMs in common with a client, and all others are its own.
  if (isHost(client) && !address.startsWith('vm/')) { location.replace('#' + hostAddress(address)); return; }
  // part is the VM, container, service or client that the page is about, and has the buttons above it. Pages like Screens have none.
  const part = client ? partOf(client, address) : r.kind === 'server' ? address.startsWith('services/') && servicePart(state, address.split('/')[1]) || serverPart(state) : null;
  const menu = whole ? [] : client ? clientMenu(state, part) : part?.x ? servicePages(part.x) : serverMenu(state), menuKind = part ? part.kind : r.kind;
  const page = whole ? { node: whole, up: [], sub: r.sub } : findPage(menu, address), entry = page.node, sub = page.sub;
  const key = [r.kind, r.id, entry.id || '', entry.vm ?? '-', ...sub].join('/'), fresh = view?.key !== key;
  swap(shell.tree, drawTree(state, part?.key || r.kind, whole ? '' : [entry.id, ...sub].join('/'), pages, { go: to => { shell.root.classList.remove('open'); go(to); }, redraw: drawFrame, latest, refresh }));
  if (fresh && !whole) { showPage(menuKind, page); shell.closeMenu(); }
  shell.tabs.hidden = shell.where.hidden = !!whole;
  shell.where.textContent = [...page.up, entry].map(n => n.name).join(', ');
  swap(shell.bar, part ? partBar(state, part, latest, refresh) : h('h2', {}, whole.name));
  swap(shell.tabs, drawMenu(menuKind, menu, page, goHere, drawFrame));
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
    me = info; signedIn.readOnly = !!info.readOnly;
    if (info.signedIn && info.technician && !info.readOnly) return technician(app, info, async () => { await api('POST', '/logout').catch(() => {}); start(); }, start);
    if (info.signedIn) return refresh();
    login(info);
  } catch (e) {
    toast(e.message, true);
    setTimeout(start, 3000);
  }
}

addEventListener('hashchange', () => { if (state && shell) drawFrame(); });
start();
