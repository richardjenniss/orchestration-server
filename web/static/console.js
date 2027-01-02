// The console: the screen of a VM, of a container or of the client itself, in a
// page or in a window of its own, with its buttons in a drawer.
import { h, api, toast, sentence, button, table, meter, field, select, check, form, modal } from './ui.js';
import { vmOf, nameOfVM, runningVM, runningVMs, vmActions } from './client.js';
import { isStorage } from './boot.js';
import { winOnly, osOf } from './winagent.js';
import { rdpBusy } from './rdp.js';
import { setupRuns } from './deploy.js';
import { mainVM } from './hypervisor.js';
import { terminal, startCT } from './containers.js';
import RFB from './novnc/core/rfb.js';
import { keyboardPanel, loadKeyboards } from './keyboard.js';
import { connectUSB, targetsOf } from './usbconnect.js';
import { dropped, sendFiles, getFiles } from './transfer.js';

const speeds = [['5', 'Slow, 5 characters per second'], ['25', 'Normal, 25 per second'], ['60', 'Fast, 60 per second']];

// symOf is the key symbol that types a character.
const symOf = x => { const n = x.codePointAt(0); return x === '\n' ? 0xff0d : x === '\t' ? 0xff09 : n > 0xff ? 0x1000000 + n : n; };

// typeHere presses the keys from this page, for screens that take any character.
async function typeHere(rfb, text) {
  for (const x of text.replaceAll('\r\n', '\n')) {
    if (rfb._rfbConnectionState !== 'connected') return;
    rfb.sendKey(symOf(x));
    await new Promise(r => setTimeout(r, 8));
  }
}

function pasteHere(put) {
  const box = h('textarea', { rows: 8, spellcheck: 'false', 'aria-label': 'Text' });
  const d = modal('Paste text', form([h('p', { style: 'margin-top:0' }, 'The text is typed where the cursor is on that screen.'), box], async () => {
    if (!box.value) throw new Error('enter a text first');
    const t = box.value;
    d.close(); put(t);
  }, 'Type it'));
  box.focus();
}

async function pasteText(c, vm, rfb) {
  let kb;
  try { kb = await loadKeyboards(); } catch (e) { return toast(e.message, true); }
  const box = h('textarea', { rows: 8, spellcheck: 'false', 'aria-label': 'Text' });
  const layout = select(c.console.layout || 'us', kb.layouts.map(l => [l.id, l.name])), speed = select('25', speeds), info = h('div', { class: 'hint', role: 'status' });
  const describe = () => {
    const chars = [...box.value.replaceAll('\r\n', '\n')], bad = kb.missing(layout.value, box.value);
    const secs = Math.ceil((chars.length - chars.filter(x => bad.includes(x)).length) / Number(speed.value));
    info.replaceChildren(chars.length ? `${chars.length} characters, about ${secs < 90 ? `${secs} s` : `${Math.round(secs / 60)} min`}.` : '',
      bad.length ? h('div', { class: 'fail' }, `This layout can't type ${bad.slice(0, 30).join(' ')}${bad.length > 30 ? ' and more' : ''}. They will be left out.`) : '');
  };
  for (const x of [box, layout, speed]) x.addEventListener('input', describe);
  const d = modal('Paste text into the VM', form([
    h('p', { style: 'margin-top:0' }, 'The text is typed into the VM as key presses, so it also works in installers and at sign-in. Click the right place on the VM\'s screen first.'),
    box, field('Keyboard layout', layout, 'Has to match the layout set inside the VM.'), field('Speed', speed, 'Choose slow if characters get lost.'), info], async () => {
    if (!box.value) throw new Error('enter a text first');
    await api('POST', `/clients/${c.id}/type?vm=${vm}`, { text: box.value, layout: layout.value, perSec: Number(speed.value), capsLock: rfb?._remoteCapsLock === true });
    d.close();
  }, 'Type it'));
  box.focus();
}

export function consoleSettings(c, refresh) {
  loadKeyboards().then(kb => {
    const local = check('Show a VM on the client\'s own monitor', !c.console.noScreen), sound = check('Play the VM\'s sound on the client', !c.console.noSound);
    const layout = select(c.console.layout || 'us', kb.layouts.map(l => [l.id, l.name]));
    const d = modal('Console settings', form([
      field('At the client', h('div', {}, local, h('div', { class: 'hint in-check' }, 'The keyboard and mouse there work in the VM. Ctrl+Alt+F12 switches between the VM and the status screen.'), sound, h('div', { class: 'hint in-check' }, 'A change to the sound takes effect at the VM\'s next start.'))),
      field('Keyboard layout', layout, 'The layout set inside the VM. For pasted text and the on-screen keyboard.')], async () => {
      await api('PUT', `/clients/${c.id}/console`, { noScreen: !local.input.checked, noSound: !sound.input.checked, layout: layout.value });
      d.close(); toast('Console settings saved'); refresh();
    }));
  }).catch(e => toast(e.message, true));
}

// shownVM is the VM of the console "main". An installer runs in a temporary VM with the ID of the first one.
const shownVM = c => setupRuns(c) ? '' : mainVM(c).id;

// resolve tells what a console shows now. target is "main" for the main VM, and the client's
// own screen while that is off, "own" for that screen alone, "vm/first", "vm/<id>", "ct/<id>/screen" or "ct/<id>/shell".
// The answer changes its key when another screen has to be opened, and has a note instead when there is none.
// stopped is the ID of a VM or container that only has to be started for it.
export function resolve(s, c, target) {
  const [kind, id, what] = target.split('/');
  if (kind === 'ct') {
    const x = c.containers.find(y => y.id === id), name = x?.name || 'Container', shell = what === 'shell';
    const live = c.online && c.mode === 'hypervisor' ? (c.status?.containers || []).find(y => y.id === id) : null;
    const no = note => ({ kind: 'none', name, note });
    if (x && c.online && c.mode !== 'hypervisor') return no('This client is not running the QEMU hypervisor.');
    if (!x) return no('That container does not exist any more.');
    if (live?.state !== 'running') return !c.online ? no('The client is offline.') : live && live.state !== 'stopped' ? no('The container is starting or stopping.') : { ...no(`${name} is stopped.`), stopped: { ct: id } };
    if (!shell && !live.desktop) return no(live.setup === 'running' ? `${sentence(live.setupStep || 'The desktop is being installed')} This can take several minutes.` : live.setup === 'failed' ? 'The desktop could not be installed: ' + sentence(live.setupError) : 'The desktop is starting.');
    return { kind: shell ? 'shell' : 'ct', key: target, name, files: 'ct:' + id, url: `/api/clients/${c.id}/containers/${id}/${shell ? 'shell' : 'screen'}` };
  }
  const own = { kind: 'own', key: 'own', name: `Screen of ${c.name}`, url: `/api/clients/${c.id}/console?own=1` }, busy = 'Somebody uses a remote desktop on this client. What they see is not shown here.';
  if (target === 'own') return c.online && !rdpBusy(c) ? own : { kind: 'none', name: c.name, note: c.online ? busy : 'The client is offline.' };
  const main = target === 'main', vm = main ? shownVM(c) : id === 'first' ? '' : id, name = main && setupRuns(c) ? 'the installation' : nameOfVM(c, vm), run = runningVM(c, vm);
  const no = (note, stopped) => ({ kind: 'none', name: main ? c.name : name, note, stopped });
  if (run) return { kind: 'vm', key: 'vm/' + vm, vm, run, name, files: 'vm:' + vm, url: `/api/clients/${c.id}/console?vm=${vm}` };
  if (!main) {
    const first = c.several ? null : runningVMs(c)[0];
    const away = c.vms.find(x => x.id === vm)?.away;
    if (away) return no(`${name} is on ${away.name} now.`);
    return no(!c.online ? 'The client is offline.' : isStorage(c) ? 'This client runs as iSCSI storage, so it has no VM.' : c.mode !== 'hypervisor' ? 'This client is not running the QEMU hypervisor.' : !vmOf(c) ? 'Waiting for the client.' : first ? `${name} is stopped. ${nameOfVM(c, first.vmId || '')} runs now, and this client runs one VM at a time.` : `${name} is stopped.`, !!vmOf(c) && { vm });
  }
  if (winOnly(c)) return c.screen === 'agent' ? { kind: 'pc', key: 'pc', name: osOf(c), files: 'pc' }
    : { ...no(c.windows.linux ? `${osOf(c)} runs directly on this PC. Pictures of its screen are not available.` : `${osOf(c)} runs directly on this PC. Pictures of its screen are off. They can be turned on for a group of clients.`), files: 'pc' };
  if (!c.online) return no('The client is offline.');
  return rdpBusy(c) ? no(busy) : own;
}

// ---- a window of its own ----

const windows = new Map();
const kiosk = () => document.documentElement.classList.contains('kiosk');

// openConsole shows a console in a window without the browser's tabs and menus. Where
// that is not possible, page opens in this one.
export function openConsole(c, target, page) {
  const key = `${c.id}/${target}`, old = windows.get(key);
  if (old && !old.closed) { old.focus(); return; }
  const run = target.startsWith('ct') || target === 'own' ? null : runningVM(c, target === 'main' ? shownVM(c) : target.slice(3).replace(/^first$/, ''));
  const w = Math.min(run?.width || 1100, screen.availWidth - 20), ht = Math.min(run?.height || 700, screen.availHeight - 80);
  const win = kiosk() ? null : open(`console.html#${key}`, `orch-${key.replace(/\W/g, '-')}`, `popup,width=${w},height=${ht},left=${Math.max(0, (screen.availWidth - w) / 2)},top=${Math.max(0, (screen.availHeight - ht) / 2 - 20)}`);
  if (win) { windows.set(key, win); return; }
  if (!kiosk()) toast('The browser blocked the new window, so the console opens here. Allow windows for this page to change that', true);
  location.hash = page;
}

// ---- the drawer ----

const EDGES = ['top', 'right', 'bottom', 'left'];

// drawer has a small handle at an edge of the screen. Pressing it shows the buttons, and dragging it moves it.
function drawer(buttons) {
  let pos = { edge: 'top', at: 0.5 };
  try { const p = JSON.parse(localStorage.getItem('console-drawer')); if (EDGES.includes(p?.edge) && p.at >= 0 && p.at <= 1) pos = p; } catch { /* nothing saved */ }
  const handle = h('button', { type: 'button', class: 'congrip', 'aria-expanded': 'false', 'aria-label': 'Buttons', title: 'Buttons. Drag to move.' }, h('i'));
  const el = h('div', { class: 'condrawer', role: 'toolbar', 'aria-label': 'Console' }, h('div', { class: 'inner' }, buttons), handle);
  const draw = () => { el.dataset.edge = pos.edge; el.style.setProperty('--at', pos.at); fit(); };
  const save = () => { try { localStorage.setItem('console-drawer', JSON.stringify(pos)); } catch { /* private window */ } };
  const show = on => { el.classList.toggle('open', on); handle.setAttribute('aria-expanded', String(on)); fit(); };
  // fit keeps the whole drawer on the screen, also near a corner.
  function fit() {
    const box = el.parentElement, across = pos.edge === 'top' || pos.edge === 'bottom';
    if (!box) return;
    const room = across ? box.clientWidth : box.clientHeight, size = across ? el.offsetWidth : el.offsetHeight;
    el.style.setProperty('--shift', `${Math.max(0, Math.min(room - size, pos.at * room - size / 2))}px`);
    el.style.setProperty('--grip', `${Math.max(22, Math.min(size - 22, pos.at * room - Math.max(0, Math.min(room - size, pos.at * room - size / 2))))}px`);
  }
  let from = null, moved = false;
  handle.addEventListener('pointerdown', e => { from = [e.clientX, e.clientY]; moved = false; handle.setPointerCapture(e.pointerId); });
  handle.addEventListener('pointermove', e => {
    if (!from || !moved && Math.hypot(e.clientX - from[0], e.clientY - from[1]) < 6) return;
    moved = true;
    const r = el.parentElement.getBoundingClientRect(), x = Math.max(0, Math.min(1, (e.clientX - r.left) / r.width)), y = Math.max(0, Math.min(1, (e.clientY - r.top) / r.height));
    const far = { top: y * r.height, bottom: (1 - y) * r.height, left: x * r.width, right: (1 - x) * r.width };
    const edge = EDGES.reduce((a, b) => (far[b] < far[a] ? b : a));
    pos = { edge, at: edge === 'top' || edge === 'bottom' ? x : y };
    draw();
  });
  const end = () => { from = null; if (moved) save(); };
  handle.addEventListener('pointerup', end); handle.addEventListener('pointercancel', end);
  handle.addEventListener('click', () => { if (!moved) show(!el.classList.contains('open')); moved = false; });
  handle.addEventListener('keydown', e => {
    const step = { ArrowLeft: -0.05, ArrowUp: -0.05, ArrowRight: 0.05, ArrowDown: 0.05 }[e.key];
    if (!step) return;
    e.preventDefault(); pos.at = Math.max(0, Math.min(1, pos.at + step)); draw(); save();
  });
  return { el, draw, show, fit };
}

// ---- the screen with everything around it ----

let actual = false; // show the screen without scaling, kept while the page is open

// consolePane shows target in el. windowed: this is all there is in the window.
export function consolePane(el, { id, target, refresh, swap, windowed, head, page, onSize }) {
  const status = h('span', { class: 'muted' }), msg = h('p', {}, 'Connecting...'), stage = h('div', { class: 'screen' }, msg), typing = h('div'), keys = h('div', { hidden: true }), box = h('div'), hint = h('div', { class: 'drophint', hidden: true }, h('b', {}, 'Drop to send'));
  let s = null, c = null, now = { kind: 'none' }, conn = null, connected = false, wait = 0, closed = false, kb = null, kbLayout = '', stopped = false;
  const rfb = () => conn?.rfb, focus = () => conn?.focus?.();
  const send = (sym, code, down) => { rfb()?.sendKey(sym, code, down); };

  const b = {
    cad: button('Ctrl+Alt+Del', () => { rfb()?.sendCtrlAltDel(); focus(); }),
    keys: button('Keyboard', () => { keys.hidden = !keys.hidden; b.keys.setAttribute('aria-pressed', String(!keys.hidden)); showKeys(); }, '', { 'aria-pressed': 'false' }),
    paste: button('Paste text', () => (now.kind === 'vm' ? pasteText(c, now.vm, rfb()) : pasteHere(t => (now.kind === 'shell' ? conn?.paste(t) : rfb() && typeHere(rfb(), t))))),
    usb: button('Connect shared USB', () => openUSB()),
    send: button('Send file', () => sendFiles({ s, c, at: now.files, name: now.name, refresh })),
    get: button('Get file', () => getFiles({ c, at: now.files, name: now.name })),
    unlock: button('Type BitLocker key', async () => { try { await api('POST', `/clients/${id}/action`, { action: 'unlock', vm: now.vm }); } catch (e) { toast(e.message, true); } refresh(); }),
    size: button('Actual size', () => {
      actual = !actual; b.size.setAttribute('aria-pressed', String(actual));
      if (rfb()) rfb().scaleViewport = !actual;
      focus(); info();
    }, '', { 'aria-pressed': String(actual), title: 'Shows the screen without scaling. Scroll to see the rest.' }),
    settings: button('Settings', () => consoleSettings(c, refresh)),
    pop: button('Own window', () => openConsole(c, target, page), '', { title: 'Opens this console in a window of its own' }),
    full: button('Full screen', () => (document.fullscreenElement ? document.exitFullscreen() : wrap.requestFullscreen?.())),
  };
  b.unlock.hidden = true; b.pop.hidden = windowed || kiosk();
  // In a page, the buttons are above the screen. Alone in a window and in full screen, they are in the drawer.
  const row = h('span', { class: 'conbuttons' }, Object.values(b)), bar = h('div', { class: 'conbar' }, head, h('span', { class: 'sp' }), status);
  const pull = drawer([]), inner = pull.el.querySelector('.inner'), wrap = h('div', { class: 'conwrap' }, bar, typing, stage, keys);
  const place = () => {
    const inDrawer = windowed || document.fullscreenElement === wrap;
    bar.hidden = inDrawer; pull.el.hidden = !inDrawer;
    if (inDrawer) inner.replaceChildren(row, status); else bar.replaceChildren(...[head, row, h('span', { class: 'sp' }), status].filter(Boolean));
    b.full.textContent = document.fullscreenElement ? 'Leave full screen' : 'Full screen';
    // Windows of this page have to be inside of what is in full screen.
    const toasts = document.getElementById('toasts');
    (document.fullscreenElement === wrap ? wrap : document.body).append(toasts);
    pull.draw();
  };
  stage.append(pull.el, hint);
  el.append(wrap);
  const look = new ResizeObserver(() => pull.fit());
  look.observe(stage); look.observe(inner);
  document.addEventListener('fullscreenchange', place);
  place();

  const fill = x => stage.replaceChildren(x, pull.el, hint);
  // The message is made again only when it says something else, so that its button can be pressed.
  let said = '';
  const show = (t, more, key = '') => { if (said !== t + key || !msg.isConnected) { said = t + key; msg.replaceChildren(t, ...(more ? [' ', more] : [])); } if (!msg.isConnected) fill(msg); };
  const start = button('Start now', async () => {
    const { vm, ct } = now.stopped || {}, x = ct && c.containers.find(y => y.id === ct);
    start.disabled = true;
    try { if (x) await startCT(c, x, refresh); else if (vm !== undefined) await vmActions(c, vm, refresh).start(); } finally { start.disabled = false; }
  }, 'primary big');
  const startable = () => {
    const { vm } = now.stopped, a = vm === undefined ? null : vmActions(c, vm, refresh), setup = setupRuns(c);
    start.disabled = !!a && (setup || !a.can.start);
    start.title = !start.disabled ? '' : setup ? 'An installation is running on this client' : a.why || 'A test, scan, backup or restore is running';
    return start;
  };
  const again = button('Connect again', () => { stopped = false; update(s, c); });

  let was = ''; // the size that the window was told
  function info() {
    const cv = connected && box.querySelector('canvas'), full = cv && parseFloat(cv.style.width) / cv.width;
    if (cv?.width > 1 && was !== `${cv.width} ${cv.height}`) { was = `${cv.width} ${cv.height}`; onSize?.(cv.width, cv.height); }
    // noVNC draws the whole picture into its canvas and scales that.
    status.textContent = cv?.width > 1 && full && rfb() ? `${cv.width} x ${cv.height}${Math.abs(full - 1) < 0.005 ? '' : `, shown at ${Math.round(full * 100)}%`}` : '';
  }
  async function showKeys() {
    const layout = c?.console.layout || 'us';
    if (!keys.hidden && layout !== kbLayout) {
      try { kb = await loadKeyboards(); } catch (e) { toast(e.message, true); return; }
      kbLayout = layout; keys.replaceChildren(keyboardPanel(kb.layouts.find(l => l.id === layout) || kb.layouts[0], send));
    }
  }

  const openUSB = () => {
    const user = now.kind === 'vm' ? now.vm : 'ct:' + target.split('/')[1];
    connectUSB({ state: () => s, targets: targetsOf(c).filter(t => t.user === user), now: true, refresh });
  };

  // ---- connections ----

  function vnc(url) {
    const r = new RFB(box, url, { shared: true, wsProtocols: ['binary'] });
    r.scaleViewport = !actual; r.background = '#1c1c1c';
    const me = { rfb: r, key: now.key, focus: () => r.focus(), close() { me.gone = true; r.disconnect(); } };
    r.addEventListener('connect', () => {
      connected = true; me.ok = true; was = ''; buttons(); info(); r.focus();
    });
    r.addEventListener('disconnect', () => { if (!me.gone) ended(me, me.ok ? 300 : 1500); });
    return me;
  }
  function shell(url) {
    const t = terminal(url, box, () => { if (!me.gone) { stopped = true; ended(me, 0); } });
    const me = { key: now.key, focus: t.focus, paste: t.paste, close() { me.gone = true; t.close(); } };
    connected = true;
    return me;
  }
  // A PC with its own system sends a picture now and then.
  function pictures() {
    const img = h('img', { alt: `Screen of ${c.name}` }), text = h('p', {}, 'Loading the picture...'), stop = new AbortController();
    box.replaceChildren(h('div', { class: 'still' }, img, text)); img.hidden = true;
    let url = '';
    const load = async () => {
      try {
        const p = await picture(id, 960, stop.signal);
        if (p.url) { img.src = p.url; img.hidden = false; if (url) URL.revokeObjectURL(url); url = p.url; }
        else img.hidden = true;
        text.textContent = p.note || ''; text.hidden = !p.note;
      } catch { /* the next one */ }
    };
    load();
    const timer = setInterval(() => { if (!document.hidden) load(); }, 2000);
    return { key: now.key, close() { stop.abort(); clearInterval(timer); if (url) URL.revokeObjectURL(url); } };
  }
  function ended(me, pause) {
    if (conn !== me) return;
    conn = null; connected = false; status.textContent = ''; wait = Date.now() + pause; buttons();
    if (closed) return;
    if (stopped) show('The terminal has ended.', again); else show(me.ok ? 'Connecting again...' : 'The console is disconnected.');
    if (!stopped) setTimeout(() => { if (!closed && !conn && s) update(s, c); }, pause + 50);
  }
  function drop() { const x = conn; conn = null; connected = false; status.textContent = ''; x?.close(); }

  function connect() {
    box.className = now.kind === 'shell' ? 'term' : '';
    box.replaceChildren(); fill(box);
    status.textContent = 'Connecting...';
    const url = `wss://${location.host}${now.url}`;
    conn = now.kind === 'pc' ? pictures() : now.kind === 'shell' ? shell(url) : vnc(url);
    if (now.kind === 'pc' || now.kind === 'shell') status.textContent = '';
  }

  function buttons() {
    const k = now.kind, on = connected && !!rfb();
    const set = (x, ok, why) => { x.disabled = !ok; x.title = ok ? '' : why || ''; };
    const own = k === 'own' ? 'Only for a running VM. This is the client\'s own screen' : k === 'ct' || k === 'shell' ? 'Only for VMs' : '';
    set(b.cad, on && k === 'vm', own); set(b.usb, k === 'vm' || k === 'ct' || k === 'shell', k === 'own' ? own : '');
    set(b.keys, on); set(b.paste, on || k === 'shell' && !!conn);
    set(b.send, !!now.files || k === 'own'); set(b.get, !!now.files, k === 'own' ? 'The client itself keeps no files. Those of the server are under Storage' : '');
    set(b.size, on); set(b.settings, k !== 'pc' && !!c?.online);
    b.send.hidden = b.get.hidden = kiosk();
    if (!on && !keys.hidden) { keys.hidden = true; b.keys.setAttribute('aria-pressed', 'false'); }
  }

  // ---- files ----

  let over = 0;
  const hasFiles = e => [...(e.dataTransfer?.types || [])].includes('Files');
  const point = e => {
    const r = (box.querySelector('canvas') || box.querySelector('.still img') || stage).getBoundingClientRect(), x = (e.clientX - r.left) / r.width, y = (e.clientY - r.top) / r.height;
    return x >= 0 && x <= 1 && y >= 0 && y <= 1 ? { x, y } : null;
  };
  stage.addEventListener('dragenter', e => { if (hasFiles(e)) { over++; hint.hidden = false; hint.classList.toggle('no', b.send.disabled); hint.firstChild.textContent = b.send.disabled ? 'Files can\'t be sent here now' : `Drop to send to ${now.kind === 'own' ? 'the server\'s storage' : now.name}`; } });
  stage.addEventListener('dragleave', e => { if (hasFiles(e) && --over <= 0) { over = 0; hint.hidden = true; } });
  stage.addEventListener('dragover', e => { if (hasFiles(e)) { e.preventDefault(); e.dataTransfer.dropEffect = b.send.disabled ? 'none' : 'copy'; } });
  stage.addEventListener('drop', e => {
    if (!hasFiles(e)) return;
    e.preventDefault(); over = 0; hint.hidden = true;
    if (b.send.disabled) return;
    const at = now.files, p = now.kind === 'shell' ? null : point(e), name = now.name;
    dropped(e.dataTransfer).then(items => sendFiles({ s, c, at, name, refresh, items, point: p })).catch(x => toast(x.message, true));
  });

  function update(state, next) {
    s = state; c = next;
    now = resolve(s, c, target);
    if (conn && conn.key !== now.key) { drop(); wait = 0; stopped = false; }
    if (now.kind === 'none') { stopped = false; if (now.stopped) show(now.note, startable(), 'start'); else show(now.note); } else if (!conn && !stopped && Date.now() > wait) connect();
    buttons();
    const vm = now.run, u = vm?.unlock, parts = (c.inventory?.disks || []).filter(d => vm?.config?.disks?.some(x => x.path === d.path)).flatMap(d => d.partitions).flatMap(p => p.bitLocker?.keyIds || []);
    b.unlock.hidden = !vm || !c.bitLockerKeys.some(k => k.keyIds.some(i => parts.includes(i)));
    b.unlock.disabled = !!vm?.typing;
    const t = vm?.typing;
    swap(typing, t ? h('div', { class: 'typing' }, h('div', { style: 'flex:1' }, meter(u?.state === 'typing' ? 'Typing the BitLocker recovery key' : 'Typing', `${t.done} of ${t.total} characters`, t.done / t.total)),
      button('Stop', async () => { try { await api('DELETE', `/clients/${id}/type?vm=${now.vm}`); } catch (e) { toast(e.message, true); } refresh(); }, 'danger', { 'data-k': 'stop-typing' }))
      : vm && (u?.state === 'refused' || u?.state === 'failed') ? h('div', { class: 'typing fail' }, `BitLocker: ${sentence(u.error)}`) : null);
    showKeys(); if (connected) info();
    return now;
  }
  return {
    update,
    close() {
      closed = true; look.disconnect(); document.removeEventListener('fullscreenchange', place);
      document.body.append(document.getElementById('toasts'));
      drop();
    },
  };
}

export const consoleTab = {
  flush: true,
  open: (el, ctx) => consolePane(el, { ...ctx, target: 'vm/' + (ctx.vm || 'first'), page: `client/${ctx.id}/vm/${ctx.vm || 'first'}/console` }),
};

// ---- the small live picture on the Summary page ----

// picture loads what the console window would show: { url } or { note }.
async function picture(id, width, signal, target = 'main') {
  const r = await fetch(`/api/screens/${id}?${target === 'main' ? 'console=1' : 'vm=' + target.slice(3).replace(/^first$/, '')}&width=${width}`, { signal });
  if (r.headers.get('Content-Type') === 'image/jpeg') return { url: URL.createObjectURL(await r.blob()) };
  const d = await r.json().catch(() => ({}));
  return { note: d.note || (d.error ? sentence(d.error) : '') };
}

// consolePreview shows the screen of a client, or of one of its VMs. targetOf tells which one from the client.
export function consolePreview(id, targetOf) {
  const img = h('img', { alt: '' }), note = h('span', { class: 'note2' }), what = h('div'), how = h('p', { class: 'muted' }), stop = new AbortController();
  let c = null, next = 0, busy = false, url = '', has = false;
  let target = 'main';
  const openIt = () => openConsole(c, target, `client/${c.id}/${target === 'main' ? 'screen' : target + '/console'}`);
  const shot = h('button', { type: 'button', class: 'preview', 'aria-label': 'Open the console in its own window', onclick: openIt }, note, img);
  const el = h('section', { class: 'panel conpreview' }, h('header', {}, h('h3', {}, 'Console')), h('div', { class: 'in' }, shot, h('div', {}, what, how, button('Open console', openIt))));
  img.hidden = true;
  const wipe = () => { img.hidden = true; if (url) URL.revokeObjectURL(url); url = ''; };
  const load = async () => {
    busy = true;
    try {
      const p = await picture(id, Math.ceil(shot.clientWidth * (devicePixelRatio || 1)), stop.signal, target);
      if (p.url) {
        const old = url;
        img.src = url = p.url; await img.decode().catch(() => {});
        if (old) URL.revokeObjectURL(old);
        img.hidden = !has; note.textContent = '';
      } else { wipe(); note.textContent = p.note; }
      next = Date.now() + 3000;
    } catch { next = Date.now() + 10000; }
    busy = false;
  };
  const timer = setInterval(() => { if (has && !busy && !document.hidden && Date.now() > next) load(); }, 250);
  return {
    el,
    update(s, next) {
      c = next;
      target = targetOf(c);
      const r = resolve(s, c, target);
      has = r.kind !== 'none';
      what.textContent = { vm: `The screen of ${r.name}.`, own: 'This is the client\'s own screen. You can use it from here as if you sat at the PC.', pc: `${r.name} runs directly on this PC. You can look at it, but not use it from here.`, none: r.note }[r.kind];
      how.textContent = has ? 'Click the picture to open it in a window of its own, which can also fill the whole screen.' : r.files ? 'In the window of the console you can still send files and get some.' : '';
      if (!has) { wipe(); note.textContent = 'No picture'; } else if (img.hidden && !note.textContent) note.textContent = 'Loading the picture...';
    },
    close() { stop.abort(); clearInterval(timer); wipe(); },
  };
}
