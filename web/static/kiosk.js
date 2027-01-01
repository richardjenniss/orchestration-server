// The web interface on the server's own screen. Files can't be saved or chosen
// there, there are no other windows, and it signs out when nobody uses it.
import { h, api, toast, button } from './ui.js';

const IDLE = 10 * 60e3, STAY = ['#screens', '#network-map']; // pages that stay, view only
let on = false, timer = 0, locked = false, signIn = null;

const quiet = async path => { try { await api('POST', path); } catch { /* signed out already */ } };

async function idle() {
  if (STAY.some(p => location.hash.startsWith(p))) { await quiet('/session/view-only'); locked = true; return; }
  await quiet('/logout'); signIn();
}
function active(e) {
  if (locked) {
    if (e.type === 'pointermove') return;
    e.preventDefault(); e.stopPropagation();
    locked = false;
    quiet('/logout').then(signIn);
  }
  clearTimeout(timer); timer = setTimeout(idle, IDLE);
}
function click(e) {
  const a = e.target.closest?.('a[download], a[target=_blank], input[type=file]');
  if (!a) return;
  e.preventDefault(); e.stopPropagation();
  toast(a.matches('[target=_blank]') ? `This screen only shows the orchestration server. Open ${a.href} on another computer` : 'Files can\'t be saved or chosen on the server\'s own screen. Use the web interface on another computer for that', true);
}

// startKiosk is called with the answer of /session. start shows the sign-in page again.
export function startKiosk(info, start) {
  if (on || !info.onServer) return;
  on = true; signIn = start;
  document.documentElement.classList.add('kiosk');
  for (const t of ['pointerdown', 'pointermove', 'keydown', 'wheel']) addEventListener(t, active, { capture: true, passive: false });
  addEventListener('click', click, true);
  timer = setTimeout(idle, IDLE);
  document.body.append(h('div', { class: 'kioskbar' }, button('Text menu', () => quiet('/server/close-screen'), '', { title: 'Close the web interface on this screen (Ctrl+Alt+F1 switches to the menu too)' })));
}
