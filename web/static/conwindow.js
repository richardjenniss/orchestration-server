// The window with nothing but one console, see openConsole in console.js. Its
// address says which: console.html#101/main
import { machineOf, nameIn } from './machines.js';
import { h, api, button } from './ui.js';
import { consolePane } from './console.js';

const app = document.getElementById('app'), [id, ...rest] = location.hash.slice(1).split('/'), target = rest.join('/') || 'main';
let pane = null, timer = 0, sized = null;

// swap replaces content only when it changed, so that focus survives.
function swap(el, ...kids) {
  const next = h('div', {}, kids);
  if (el.innerHTML !== next.innerHTML) el.replaceChildren(...next.childNodes);
}

function say(...x) {
  pane?.close(); pane = null;
  app.replaceChildren(h('div', { class: 'conwrap' }, h('div', { class: 'screen' }, h('p', {}, x))));
}

// fitWindow gives the window the size of the picture, until somebody gives it another one.
function fitWindow(w, ht) {
  if (document.fullscreenElement || !opener && history.length > 1) return;
  if (sized && (Math.abs(innerWidth - sized[0]) > 4 || Math.abs(innerHeight - sized[1]) > 4)) return;
  const edgeX = outerWidth - innerWidth, edgeY = outerHeight - innerHeight, k = Math.min(1, (screen.availWidth - edgeX) / w, (screen.availHeight - edgeY) / ht);
  const nw = Math.max(640, Math.round(w * k)), nh = Math.max(400, Math.round(ht * k));
  sized = [nw, nh];
  try {
    moveTo(Math.max(0, Math.min(screenX, screen.availWidth - nw - edgeX)), Math.max(0, Math.min(screenY, screen.availHeight - nh - edgeY)));
    resizeTo(nw + edgeX, nh + edgeY);
  } catch { /* it was opened as a tab */ }
}

async function refresh() {
  clearTimeout(timer);
  try {
    const s = await api('GET', '/state'), c = machineOf(s, Number(id));
    if (!c) say('This client does not exist any more.');
    else {
      if (!pane) { app.replaceChildren(); pane = consolePane(app, { id: c.id, target, refresh, swap, windowed: true, onSize: fitWindow }); }
      const now = pane.update(s, c);
      document.title = now.name === c.name || now.kind === 'own' ? now.name : `${now.name} on ${nameIn(c)}`;
    }
  } catch (e) {
    if (e.status === 401) { say('You are signed out. Sign in on the main page, then ', button('try again', refresh)); return; }
    if (!e.offline && !e.status) throw e;
  }
  timer = setTimeout(refresh, 2000);
}
refresh();
