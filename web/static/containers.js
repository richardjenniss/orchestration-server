// Linux containers: those of a client with their terminals and desktops, and
// the profiles and templates on the server.
import { vmDrivesPanel } from './drives.js';
import { h, api, toast, sentence, bytes, speed, pct, duration, when, button, panel, list, table, meter, field, text, number, select, check, form, modal, confirmBox } from './ui.js';
import { addDrive, diskText, diskKind } from './disks.js';
import { screenPicker, ownScreen, adapters, diskBox } from './vms.js';
import { runningVMs } from './client.js';
import { targetPicker, label, count } from './groups.js';
import { usbEditor, usbText } from './usb.js';
import { vlanPicker, vlanNote, vlanText, silentNote } from './security.js';
import { switchPreview, switchNotes, switchText } from './switchports.js';
import { send } from './storage.js';
import { sendClients, ctMachine } from './glpi.js';
import RFB from './novnc/core/rfb.js';
import { Terminal } from './xterm/xterm.mjs';
import { FitAddon } from './xterm/addon-fit.mjs';

const liveOf = (c, id) => (c.online && c.mode === 'hypervisor' && c.status?.containers || []).find(x => x.id === id);
const active = x => !!x && x.state !== 'stopped';
export const ctRunning = c => (c.containers || []).filter(x => active(liveOf(c, x.id)));
export const ctNames = c => ctRunning(c).map(x => x.name).join(', ');
export const ctFront = c => (c.status?.containers || []).find(x => x.front)?.id;
const places = s => s.storages.filter(t => t.live.online && t.use !== 'backups');
const placePick = s => select('', places(s).map(t => [t.id, `${t.name} (${bytes(t.live.free)} free)`]));
const slugOf = n => n.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '') || 'container';
const secret = () => h('input', { type: 'password', autocomplete: 'new-password', maxlength: 72 });
const MB = 2 ** 20;

// ---- the form ----

const fresh = { template: '', cores: 0, memoryMb: 1024, disk: {}, nics: [{ adapter: 'boot', mac: '' }], autoStart: false, privileged: false, noScreen: false, desktop: false, screen: '1280x800', user: 'user', packages: '' };

// editContainer opens a container of client c, or a profile when there is no
// client. x is what it shows, and is new when it has no id. state returns the
// latest state.
function editContainer(state, c, x, refresh, lead) {
  const v = structuredClone(x?.config || { ...fresh, nics: [{ adapter: c ? c.bootMac : 'boot', mac: '' }] }), s = state(), isNew = !x?.id;
  const what = c ? 'container' : 'container profile';
  const name = text(x?.name, { required: true, maxlength: 40, placeholder: 'Web server' });
  const missing = v.template && !s.templates.list.some(t => t.id === v.template);
  const tmpl = select(v.template || s.templates.list[0]?.id, [...s.templates.list.map(t => [t.id, t.name]), ...(missing ? [[v.template, 'Missing template']] : [])]);
  const apt = () => !!state().templates.list.find(t => t.id === tmpl.value)?.apt;
  const cores = number(v.cores || '', { min: 1, max: c?.inventory.threads || 512, placeholder: 'No limit' }), mem = number(v.memoryMb || '', { min: 64, max: 4194304, placeholder: 'No limit' });
  const pw = secret(), auto = check('Start this container when the client starts', v.autoStart), priv = check('Privileged: root in the container is root on the client', v.privileged);

  let disk = v.disk?.kind ? v.disk : null;
  const diskBoxEl = h('div');
  const others = c ? c.containers.filter(y => y.id !== x?.id).map(y => y.config.disk).filter(d => d.kind) : [];
  const drawDisk = () => diskBoxEl.replaceChildren(h('div', { class: 'disk' }, h('div', { class: 'what' }, disk
    ? [h('div', {}, diskText(state(), c, disk)), h('div', { class: 'muted' }, [diskKind(disk), disk.format?.toUpperCase(), disk.bytes && `${bytes(disk.bytes)}, made at the first start`].filter(Boolean).join(', '))]
    : [h('div', {}, 'None, changes are kept in memory'), h('div', { class: 'muted' }, 'The container starts fresh from its template each time.')]),
  button(disk ? 'Change' : 'Choose a disk', async () => { const d = await addDrive(state(), c, others, n => c ? `container/${c.name}-${slugOf(name.value)}-disk${n}.qcow2` : `container/${slugOf(name.value)}-{id}-disk${n}.qcow2`, true); if (d) { disk = d; drawDisk(); } }),
  disk ? button('Keep in memory', () => { disk = null; drawDisk(); }) : null));
  drawDisk();

  const usb = usbEditor(c, state, () => {}, { id: x?.id || '', config: v, ct: true });
  const choices = c ? c.inventory.nics.map(n => [n.mac, n.boot || n.mac === c.bootMac ? `${n.name}: shared with the hypervisor (client network)` : `${n.name}: ${n.model || n.mac}`]) : adapters;
  const nics = h('div'), vlans = vlanNote(() => [...nics.children]);
  const nicRow = n => {
    const on = select(n.adapter, choices.some(a => a[0] === n.adapter) ? choices : [...choices, [n.adapter, `Missing: ${n.adapter}`]], { class: 'wide', 'aria-label': 'Connected to' });
    const mac = c ? text(n.mac, { placeholder: 'Automatic MAC address', 'aria-label': 'MAC address', class: 'mono' }) : null;
    const vlan = vlanPicker(s, n.vlan, n.switch, () => c && on.value, () => vlans.draw()), row = h('div', { class: 'line' }, on, vlan.els, mac, button('Remove', () => { row.remove(); vlans.draw(); }, 'danger'));
    row.vlan = vlan; on.addEventListener('change', vlan.sync);
    row.read = () => ({ adapter: on.value, mac: mac?.value || '', vlan: vlan.value, switch: vlan.follow });
    nics.append(row);
  };
  v.nics.forEach(nicRow); vlans.draw();

  const desk = check('With desktop: a light desktop (XFCE) on a screen of its own', v.desktop), size = screenPicker(v.screen, c), user = text(v.user, { maxlength: 31 });
  const pkgs = text(v.packages, { maxlength: 2000, placeholder: 'firefox-esr, nginx' }), local = check('Show it on the client\'s own monitor when no VM runs', !v.noScreen);
  const sizeRow = field('Screen size', size.el), userRow = field('User of the desktop', user, 'Is signed in by itself.');
  const only = h('p', { class: 'muted' }, 'A desktop and extra packages need a template with Debian or Ubuntu.'), pkgRow = field('Extra packages', pkgs, 'Names of packages of its distribution, installed at the start. Needs the internet, and a disk, or the installation runs again at each start.');
  const sync = () => {
    const ok = apt(), d = ok && desk.input.checked;
    only.hidden = ok; desk.input.disabled = !ok; pkgRow.style.display = ok ? '' : 'none';
    sizeRow.style.display = userRow.style.display = d ? '' : 'none';
  };
  tmpl.addEventListener('change', sync); desk.input.addEventListener('change', sync); sync();

  const d = modal(isNew ? `New ${what}` : `Edit ${what}`, form([
    lead ? h('p', { class: 'lead' }, lead) : null, field('Name', name),
    panel('System', h('div', { class: 'in' },
      field('Template', tmpl, isNew ? null : 'A container with a disk stays with the template it was made from, because the disk holds only the differences.'),
      field('Processor cores', cores, 'Leave it empty for no limit.'), field('Memory limit (MB)', mem, c ? `Used only as needed. VMs and containers share ${c.maxMemoryMb} MB of this client.` : 'Used only as needed. Leave it empty for no limit.'),
      field('Password', pw, x?.hasPassword ? 'Leave it empty to keep the saved one.' : 'For root, and for the user of the desktop. The terminal here works without one.'),
      field('Options', h('div', {}, auto, priv, h('div', { class: 'hint in-check' }, 'Leave this off unless a program needs it. A privileged container can take over the client.'))))),
    panel('Disk', h('div', { class: 'in' }, h('p', { class: 'muted', style: 'margin-top:0' }, 'The template is shared and never changes. A disk holds what this container changed.'), diskBoxEl)),
    panel('Desktop and packages', h('div', { class: 'in' }, only, field('Desktop', desk), sizeRow, userRow, pkgRow, field('Client\'s monitor', local))),
    panel('Network adapters', h('div', { class: 'in' }, nics, vlans.el, button('Add network adapter', () => nicRow({ adapter: choices[0][0], mac: '' })))), usb.el,
  ], async () => {
    if (!tmpl.value) throw new Error('add a template under Deployments, Linux, LXC containers on the server first');
    const on = desk.input.checked && apt();
    const config = { ...v, template: tmpl.value, cores: Number(cores.value), memoryMb: Number(mem.value), disk: disk || {}, nics: [...nics.children].map(r => r.read()), autoStart: auto.input.checked, privileged: priv.input.checked,
      noScreen: !local.input.checked, desktop: on, screen: size.value, usb: usb.get(), user: user.value.trim(), packages: apt() ? pkgs.value : '' };
    if (!c && disk?.kind === 'file' && !disk.file.includes('{') && !await confirmBox('One disk for all clients', `The file ${disk.file} has no {id} in its name, so all clients share it, and only one client at a time can run this container.`, 'Save anyway')) return;
    if (config.privileged && !v.privileged && !await confirmBox('Make it privileged', 'Whoever is root in this container can read and change everything on the client, its drives included.', 'Make it privileged', true)) return;
    const after = !c && isNew ? async () => {} : await switchPreview(state(), isNew ? [] : v.nics, { client: c?.id || 0, profile: !c, kind: 'ct', id: x?.id || '', new: isNew, nics: config.nics });
    if (!after) return;
    await api(isNew ? 'POST' : 'PUT', (c ? `/clients/${c.id}/containers` : '/ct-profiles') + (isNew ? '' : '/' + x.id), { name: name.value, config, password: pw.value });
    await after();
    d.close(); toast(c ? active(liveOf(c, x?.id)) ? 'Saved. The container uses it from its next start' : 'Container saved' : 'Container profile saved'); refresh();
  }, c ? 'Save container' : 'Save container profile', [button('Cancel', () => d.close())]));
  d.classList.add('wide');
  name.focus();
}

// ---- the containers of a client ----

// reservedMB is the memory that the running VM and containers may use. Without
// a limit, what a container uses now counts.
function reservedMB(c) {
  return ctRunning(c).reduce((n, x) => { const l = liveOf(c, x.id); return n + (l.config?.memoryMb || l.memory / MB); }, runningVMs(c).reduce((n, v) => n + (v.config?.memoryMb || 0), 0));
}

const states = { starting: 'Starting', running: 'Running', stopping: 'Stopping', stopped: 'Stopped' };
const dot = l => h('span', { class: 'dot ' + (l?.state === 'running' ? 'run' : active(l) ? 'pause' : l?.error ? 'err' : '') });
const act = (c, x, action, refresh) => async () => {
  try { await api('POST', `/clients/${c.id}/containers/${x}/action`, { action }); } catch (e) { toast(e.message, true); }
  refresh();
};

async function start(c, x, refresh) {
  const have = reservedMB(c), more = x.config.memoryMb;
  if (have + more > c.maxMemoryMb && !await confirmBox('Not enough memory', `The running VM and containers may already use ${bytes(have * MB)}. With ${x.name} that would be ${bytes((have + more) * MB)}, and this client has ${bytes(c.maxMemoryMb * MB)} for them. If all of them really use that much, Linux ends a program to free memory, which can be the VM.`, 'Start anyway')) return;
  await act(c, x.id, 'start', refresh)();
}

// screenDialog lets this client differ from the screen size of a container profile.
function screenDialog(c, x, p, refresh) {
  const d = modal(`Screen of ${x.name}`, [ownScreen(c, `containers/${x.id}`, x.ownScreen, p?.config.screen || '1280x1024', () => { d.close(); refresh(); }), h('div', { class: 'actions' }, button('Cancel', () => d.close()))]);
}

async function remove(c, x, refresh) {
  const box = diskBox(x.config.disk.kind === 'file');
  if (!await confirmBox(x.profile ? `Take ${x.name} off this client` : `Delete the container ${x.name}`, h('div', {}, h('p', { style: 'margin-top:0' }, x.profile ? 'The container profile itself and the other clients that have it stay as they are.' : 'Its settings are deleted. The template stays.'), box), x.profile ? 'Take off' : 'Delete container', true)) return;
  try { await api('DELETE', `/clients/${c.id}/containers/${x.id}${box?.input.checked ? '?disks=1' : ''}`); toast(x.profile ? 'Taken off this client' : 'Container deleted'); } catch (e) { toast(e.message, true); }
  refresh();
}

function saveAs(s, c, x, refresh) {
  const name = text(`${x.name} template`, { required: true, maxlength: 60 }), place = placePick(s);
  const d = modal('Save as template', form([h('p', { class: 'lead' }, 'Makes a new template of everything in this container, for other containers and profiles. Its host name, the network settings and keys that must be unique are left out. Passwords of its users stay in it.'), field('Name', name), field('Storage', place)], async () => {
    await api('POST', `/clients/${c.id}/containers/${x.id}/template`, { name: name.value, storage: place.value });
    d.close(); toast('The template is being made. Its progress is shown on this page'); refresh();
  }, 'Make template', [button('Cancel', () => d.close())]));
  name.focus();
}

// profileOf makes a container fit for other clients.
const profileOf = (c, x) => ({ name: x.name + ' profile', config: { ...structuredClone(x.config), disk: {}, nics: x.config.nics.map(n => ({ adapter: n.adapter === c.bootMac ? 'boot' : 'other', mac: '', vlan: n.vlan, switch: n.switch })) } });

const hardwareOf = v => JSON.stringify({ ...v, nics: v.nics.map(n => [n.adapter, n.mac]), autoStart: null, password: null, noScreen: null, usb: null });

function card(s, c, x, refresh, latest) {
  const l = liveOf(c, x.id), on = active(l), run = l?.state === 'running', can = c.online && c.mode === 'hypervisor', key = k => ({ 'data-k': `${k}-${x.id}` });
  const open = kind => button(kind === 'shell' ? 'Terminal' : 'Desktop', () => { location.hash = `client/${c.id}/containers/${x.id}/${kind}`; }, '', { disabled: kind === 'shell' ? !run : !l?.desktop, ...key(kind) });
  const t = s.templates.list.find(y => y.id === x.config.template), now = f => () => { const y = latest().client.containers.find(z => z.id === x.id); if (y) f(latest().client, y); };
  const limit = (l?.config || x.config).memoryMb;
  const setup = l?.setup === 'running' ? h('div', { class: 'note' }, h('span', { role: 'status' }, sentence(l.setupStep || 'Installing the desktop and packages') + ' This can take several minutes.'))
    : l?.setup === 'failed' ? h('div', { class: 'note bad', role: 'alert' }, h('span', {}, 'The desktop or a package could not be installed: ' + sentence(l.setupError)), button('Try again', act(c, x.id, 'setup', refresh), '', key('setup'))) : null;
  return panel(h('span', { class: 'st' }, dot(l), x.name), h('div', { class: 'in' },
    l?.error ? h('div', { class: 'note bad' }, h('span', {}, 'The last start failed: ' + sentence(l.error))) : null, setup,
    silentNote(s, on && l.silentVlans), switchNotes(s, c, 'ct', x.id, refresh),
    on && l.config && hardwareOf(l.config) !== hardwareOf(x.config) ? h('div', { class: 'note warn' }, h('span', {}, 'The settings were changed after this container started. Stop it and start it again to use them.')) : null,
    on ? [meter('Processor', `${pct(l.cpuPercent)} of the client`, l.cpuPercent / 100),
      meter('Memory', limit ? `${bytes(l.memory)} of ${bytes(limit * MB)}` : bytes(l.memory), l.memory / ((limit || c.maxMemoryMb) * MB)),
      l.diskSize ? meter(x.config.disk.kind ? 'Disk' : 'Changes in memory', `${bytes(l.diskUsed)} of ${bytes(l.diskSize)}`, l.diskUsed / l.diskSize) : null] : null,
    list([['State', (states[l?.state] || (c.online ? 'Stopped' : 'Unknown')) + (run ? `, for ${duration(l.uptimeSec)}` : '')],
      on && ['Address', l.address ? h('span', { class: 'mono' }, l.address) : 'None yet'], on && ['Network', `${speed(l.netRxPs)} received, ${speed(l.netTxPs)} sent`],
      x.config.nics.some(n => n.vlan) && ['VLAN', x.config.nics.map(n => vlanText(s, n.vlan) || 'None').join('; ')], switchText(s, c, 'ct', x.id) && ['Switch', switchText(s, c, 'ct', x.id)],
      ['Template', t?.name || h('span', { class: 'fail' }, 'Missing')], ['Disk', x.config.disk.kind ? x.diskName : 'None, changes are lost at the stop'], ['Name on the network', x.host],
      (x.config.usb || []).length && ['USB devices', x.config.usb.map(d => h('div', {}, d.name, h('div', { class: 'hint' }, usbText(s, c, 'ct:' + x.id, d, run, 'container'))))], x.config.autoStart && ['Starts', 'With the client'], x.config.privileged && ['Privileged', 'Yes'], x.profile && ['Comes from', h('a', { href: '#server/containers' }, 'A container profile')]]),
    h('div', { class: 'actions', style: 'flex-wrap:wrap' },
      x.profile && x.config.desktop ? button('Screen size', now((c2, y) => screenDialog(c2, y, latest().state.ctProfiles.find(p => p.id === y.id), refresh)), '', key('size')) : null,
      x.profile ? null : button('Edit', now((c2, y) => editContainer(() => latest().state, c2, y, refresh)), '', key('edit')),
      run && !x.config.noScreen ? button(l.front ? 'On the client\'s monitor' : 'Show on the client\'s monitor', act(c, x.id, 'front', refresh), '', { disabled: l.front, ...key('front') }) : null,
      button('Send to GLPI', now((c2, y) => sendClients([ctMachine(c2, y)], latest().state, refresh)), '', { disabled: !c.online, ...key('glpi') }),
      on ? null : button('Save as template', now((c2, y) => saveAs(latest().state, c2, y, refresh)), '', { disabled: !can || !x.config.disk.kind, title: x.config.disk.kind ? null : 'Without a disk, a stopped container has nothing to save', ...key('save') }),
      x.config.disk.kind ? button('Backups', now((c2, y) => { const m = modal(`Backups of ${y.name}`, vmDrivesPanel(s, c2, { ...y, ct: true }, () => [latest().state, latest().client], refresh) || 'Its disk is not known yet.'); m.classList.add('wide'); }), '', key('bak')) : null,
      x.profile ? null : button('Save as profile', now((c2, y) => editContainer(() => latest().state, null, profileOf(c2, y), refresh, 'Many clients can have a container profile. Choose a disk with {id} in its name, so that each of them gets a disk of its own.')), '', key('prof')),
      on ? null : button(x.profile ? 'Take off this client' : 'Delete', now((c2, y) => remove(c2, y, refresh)), 'danger', key('del')))),
  on ? button('Stop', act(c, x.id, 'stop', refresh), '', { disabled: !run, ...key('stop') }) : button('Start', now((c2, y) => start(c2, y, refresh)), 'primary', { disabled: !can, ...key('start') }),
  on ? button('Stop at once', async () => { if (await confirmBox(`Stop ${x.name} at once`, 'This is like pulling the power plug. Unsaved work in the container is lost.', 'Stop at once', true)) act(c, x.id, 'kill', refresh)(); }, 'danger', key('kill')) : null,
  open('shell'), x.config.desktop ? open('screen') : null);
}

function listView(el, { refresh, swap }) {
  const top = h('div'), box = h('div');
  let state = null, client = null;
  const latest = () => ({ state, client });
  el.append(top, box);
  return {
    update(s, c) {
      state = s; client = c;
      if (!c.inventory) { swap(top, h('div', { class: 'note' }, 'Containers become available after the client\'s first start.')); swap(box); return; }
      const have = reservedMB(c), vmOn = runningVMs(c).length > 0, none = !s.templates.list.length;
      swap(top, h('div', { class: 'sechead first' }, h('h2', { class: 'sec' }, 'Linux containers'), h('span', { class: 'sp' }),
        vmOn && ctFront(c) ? button('Show the VM on the client\'s monitor', act(c, 'vm', 'front', refresh), '', { 'data-k': 'vmfront' }) : null,
        button('Add container', () => editContainer(() => state, client, null, refresh), 'primary', { 'data-k': 'add', disabled: none })),
      h('p', { class: 'muted', style: 'margin-top:0' }, 'A container is a small Linux system that shares the kernel of the client. Several can run at the same time, also beside the VM.'),
      none ? h('div', { class: 'note' }, h('span', {}, 'Containers are made from a template. Download or upload one first.'), button('Open templates', () => { location.hash = 'server/containers'; }, 'primary')) : null,
      c.online && c.mode !== 'hypervisor' && c.containers.length ? h('div', { class: 'note' }, h('span', {}, 'This client is not running the QEMU hypervisor, which also runs containers.'), button('Boot menu', () => { location.hash = `client/${c.id}/boot`; })) : null,
      c.online && ctRunning(c).length && have > c.maxMemoryMb ? h('div', { class: 'note warn' }, h('span', {}, `The running ${vmOn ? 'VM and ' : ''}containers may use ${bytes(have * MB)} together, but this client has ${bytes(c.maxMemoryMb * MB)} for them. Lower their limits, or stop one.`)) : null,
      jobNote(s, refresh));
      swap(box, h('div', { class: 'cols' }, c.containers.map(x => card(s, c, x, refresh, latest))), c.containers.length || none ? null : h('p', { class: 'muted' }, 'This client has no containers yet.'));
    },
  };
}

// ---- terminal and desktop ----

// frames packs terminal input, see internal/proto/container.go.
function frames(kind, data) {
  const out = [];
  for (let i = 0; i < data.length || !i; i += 16384) {
    const part = data.subarray(i, i + 16384), f = new Uint8Array(3 + part.length);
    f[0] = kind; f[1] = part.length >> 8; f[2] = part.length & 255; f.set(part, 3);
    out.push(f);
  }
  return out;
}

function terminal(url, box, ended) {
  const t = new Terminal({ cursorBlink: true, fontSize: 14, fontFamily: 'ui-monospace, Consolas, "DejaVu Sans Mono", monospace', scrollback: 5000, theme: { background: '#1c1c1c' } }), fit = new FitAddon();
  const ws = new WebSocket(url, ['binary']), enc = new TextEncoder();
  ws.binaryType = 'arraybuffer';
  t.loadAddon(fit); t.open(box);
  const put = (kind, data) => { if (ws.readyState === 1) frames(kind, data).forEach(f => ws.send(f)); };
  const size = () => put(1, Uint8Array.of(t.cols >> 8, t.cols & 255, t.rows >> 8, t.rows & 255));
  const look = new ResizeObserver(() => { if (box.clientWidth && box.clientHeight) fit.fit(); });
  look.observe(box);
  t.onData(d => put(0, enc.encode(d)));
  t.onBinary(d => put(0, Uint8Array.from(d, x => x.charCodeAt(0))));
  t.onResize(size);
  ws.onopen = () => { fit.fit(); size(); t.focus(); };
  ws.onmessage = e => t.write(new Uint8Array(e.data));
  ws.onclose = () => { look.disconnect(); ended(); };
  return { close() { ws.onclose = null; look.disconnect(); ws.close(); t.dispose(); }, focus: () => t.focus() };
}

function desktop(url, box, ended) {
  const rfb = new RFB(box, url, { shared: true, wsProtocols: ['binary'] });
  let quiet = false;
  rfb.scaleViewport = true; rfb.background = '#1c1c1c';
  rfb.addEventListener('connect', () => rfb.focus());
  rfb.addEventListener('disconnect', () => { if (!quiet) ended(); });
  return { close() { quiet = true; rfb.disconnect(); }, focus: () => rfb.focus() };
}

function consoleView(el, { id, refresh, swap, sub: [ct, kind] }) {
  const msg = h('p', {}, 'Connecting...'), again = button('Connect again', () => { stopped = false; draw(); }), screen = h('div', { class: 'screen' }), box = h('div', { class: kind === 'shell' ? 'term' : '' });
  const head = h('div', { class: 'conbar' }), full = button('Full screen', () => (document.fullscreenElement ? document.exitFullscreen() : wrap.requestFullscreen?.()));
  const info = h('span', { class: 'st' }), tools = h('span', { class: 'chips', style: 'margin:0' });
  const back = button('All containers', () => { location.hash = `client/${id}/containers`; });
  head.append(back, info, h('span', { class: 'sp' }), kind === 'shell' ? h('span', { class: 'muted' }, 'You are root here. Copy with Ctrl+Insert, paste with Shift+Insert.') : '', tools, full);
  const wrap = h('div', { class: 'conwrap' }, head, screen);
  el.append(wrap);
  let conn = null, stopped = false, client = null;
  const show = (t, retry) => { msg.textContent = t; screen.replaceChildren(h('p', {}, msg, retry ? again : null)); };
  function draw() {
    const x = client?.containers.find(y => y.id === ct), l = x && liveOf(client, ct), run = l?.state === 'running';
    swap(info, x ? [dot(l), h('strong', {}, x.name), h('span', { class: 'muted' }, l?.address || '')] : null);
    swap(tools, x && !active(l) ? button('Start', () => start(client, x, refresh), 'primary', { 'data-k': 'start' }) : null,
      x?.config.desktop ? button(kind === 'shell' ? 'Desktop' : 'Terminal', () => { location.hash = `client/${id}/containers/${ct}/${kind === 'shell' ? 'screen' : 'shell'}`; }, '', { 'data-k': 'other' }) : null);
    if (conn) return;
    if (!x) return show('That container does not exist any more.');
    if (!run) { stopped = false; return show(!client.online ? 'The client is offline.' : active(l) ? 'The container is starting or stopping.' : 'The container is stopped. Start it first.'); }
    if (kind !== 'shell' && !l.desktop) return show(l.setup === 'running' ? `${sentence(l.setupStep || 'The desktop is being installed')} This can take several minutes.` : l.setup === 'failed' ? 'The desktop could not be installed: ' + sentence(l.setupError) : 'The desktop is starting.');
    if (stopped) return show(kind === 'shell' ? 'The terminal has ended. ' : 'The desktop is disconnected. ', true);
    box.replaceChildren(); screen.replaceChildren(box);
    conn = (kind === 'shell' ? terminal : desktop)(`wss://${location.host}/api/clients/${id}/containers/${ct}/${kind}`, box, () => { conn?.close?.(); conn = null; stopped = true; draw(); });
  }
  return { close() { conn?.close(); conn = null; }, update(_, c) { client = c; draw(); } };
}

export const containersTab = {
  flush: sub => sub.length > 1,
  open: (el, ctx) => (ctx.sub.length > 1 ? consoleView : listView)(el, ctx),
};

// ---- templates ----

function jobNote(s, refresh) {
  const j = s.templates.job;
  if (!j || j.state === 'done') return null;
  if (j.state === 'failed') return h('div', { class: 'note bad', role: 'alert' }, h('span', {}, `The template ${j.file} could not be made: ` + sentence(j.error)));
  return panel(`Template ${j.file}`, h('div', { class: 'in' }, meter(j.total && j.done >= j.total ? 'Packing it' : 'Working', j.total ? `${bytes(j.done)} of ${bytes(j.total)}` : bytes(j.done), j.total ? j.done / j.total : 0)),
    button('Cancel', async () => { try { await api('DELETE', '/templates/job'); } catch (e) { toast(e.message, true); } refresh(); }, 'danger', { 'data-k': 'stopjob' }));
}

const sources = [['linuxcontainers', 'linuxcontainers.org: nearly every distribution'], ['proxmox', 'Proxmox: system templates']];
const SHOWN = 100;

function downloadDialog(state, refresh) {
  const from = select('linuxcontainers', sources), place = placePick(state()), find = text('', { type: 'search', placeholder: 'debian, alpine, ubuntu' }), box = h('div', { class: 'planlist' });
  let all = [], turn = 0;
  const get = async e => {
    let name = e.name;
    for (let n = 2; state().templates.list.some(t => t.name.toLowerCase() === name.toLowerCase()); n++) name = `${e.name} ${n}`;
    try { await api('POST', '/templates/download', { source: from.value, id: e.id, storage: place.value, name }); d.close(); toast('The download has started'); } catch (x) { toast(x.message, true); }
    refresh();
  };
  const draw = () => {
    const words = find.value.toLowerCase().split(/\s+/).filter(Boolean), l = all.filter(e => words.every(w => `${e.name} ${e.about}`.toLowerCase().includes(w)));
    box.replaceChildren(table(['Template', 'Can have a desktop', '#Size', ''], l.slice(0, SHOWN).map(e => h('tr', {}, h('td', {}, h('div', {}, e.name), e.about ? h('div', { class: 'muted' }, e.about) : null), h('td', {}, e.apt ? 'Yes' : ''), h('td', { class: 'num' }, e.size ? bytes(e.size) : ''),
      h('td', { class: 'num' }, button('Download', () => get(e))))), 'No template fits.'), l.length > SHOWN ? h('p', { class: 'muted' }, `${l.length - SHOWN} more. Type a name to find them.`) : '');
  };
  async function load() {
    const mine = ++turn;
    all = []; box.replaceChildren(h('p', { class: 'muted' }, 'Getting the list.'));
    try { const l = await api('GET', '/templates/catalog/' + from.value); if (mine !== turn) return; all = l; draw(); } catch (e) { if (mine === turn) box.replaceChildren(h('p', { class: 'err', role: 'alert' }, sentence(e.message), state().settings.router ? '' : ' No router is set under Network, so the server may have no internet.')); }
  }
  from.addEventListener('change', load); find.addEventListener('input', draw);
  const d = modal('Download a template', h('div', {}, h('form', { onsubmit: e => e.preventDefault() }, field('From', from), field('Save on', place), field('Find', find)), box, h('div', { class: 'actions' }, button('Close', () => d.close()))));
  d.classList.add('wide');
  load(); find.focus();
}

function uploadTemplate(s, refresh) {
  const file = h('input', { type: 'file', required: true, accept: '.gz,.xz,.zst,.tgz,.squashfs' }), name = text('', { required: true, maxlength: 60 }), place = placePick(s);
  const bar = h('div'); let job = null;
  file.addEventListener('change', () => { if (file.files[0] && !name.value) name.value = file.files[0].name.replace(/\.(tar\.(gz|xz|zst)|tgz|squashfs)$/, '').replace(/[^A-Za-z0-9. -]+/g, ' ').trim().slice(0, 60); });
  const d = modal('Upload a template', form([h('p', { class: 'lead' }, 'The files of a Linux system as .tar.gz, .tar.xz, .tar.zst or .squashfs, for example a system template from a Proxmox server. Use only files from a source you trust.'), field('File', file), field('Name', name), field('Storage', place), bar], async () => {
    const x = file.files[0];
    job = send(`/api/templates/upload?storage=${encodeURIComponent(place.value)}&name=${encodeURIComponent(name.value)}`, x, n => bar.replaceChildren(meter(n >= x.size ? 'Checking and packing it' : 'Uploading', `${bytes(n)} of ${bytes(x.size)}`, n / x.size)));
    try { await job.done; } catch (e) { bar.replaceChildren(); if (e.canceled) return; throw e; } finally { job = null; }
    d.close(); toast('Template uploaded'); refresh();
  }, 'Upload', [button('Cancel', () => d.close())]));
  d.addEventListener('close', () => job?.abort());
}

function renameTemplate(t, refresh) {
  const name = text(t.name, { required: true, maxlength: 60 });
  const d = modal('Rename the template', form([field('Name', name)], async () => { await api('PUT', '/templates/' + t.id, { name: name.value }); d.close(); toast('Name saved'); refresh(); }, 'Save', [button('Cancel', () => d.close())]));
  name.focus();
}

async function putBack(s, t, refresh) {
  let l;
  try { l = await api('GET', '/template-backups/' + t.id); } catch (e) { toast(e.message, true); return; }
  if (!l.length) { toast('There is no backup of it on the storages of this server. Make a schedule for root images and container templates under Schedules', true); return; }
  const pick = select('0', l.map((b, i) => [String(i), `${b.name}: ${b.file}, ${when(b.made)}`]));
  const place = select(t.storage, [[t.storage, `${s.storages.find(x => x.id === t.storage)?.name || 'The missing storage'} (as before)`], ...places(s).filter(x => x.id !== t.storage).map(x => [x.id, x.name])]);
  const d = modal(`Put back the template ${t.name}`, form([h('p', { class: 'lead' }, 'For a template whose file was lost, for example with its drive. Containers that were made from it work again. A template that is still there is not changed.'), field('Backup', pick), field('Put it on', place, 'Choose another storage only if the old one is lost for good.')], async () => {
    const b = l[Number(pick.value)];
    await api('POST', `/templates/${t.id}/put-back`, { storage: b.storage, file: b.file, place: place.value });
    d.close(); toast('Started. The task list at the bottom shows when it is done'); refresh();
  }, 'Put back', [button('Cancel', () => d.close())]));
}

async function deleteTemplate(t, refresh) {
  if (!await confirmBox(`Delete the template ${t.name}`, 'Its file is deleted from the storage. A template that a container or a profile uses can\'t be deleted.', 'Delete template', true)) return;
  try { await api('DELETE', '/templates/' + t.id); toast('Template deleted'); } catch (e) { toast(e.message, true); }
  refresh();
}

// ---- profiles ----

function assign(s, p, refresh) {
  const pick = targetPicker(s, { groups: [], clients: p.clients }, c => !!c.inventory), box = diskBox(p.config.disk.kind === 'file');
  const d = modal(`Clients with ${p.name}`, form([h('p', { class: 'lead' }, 'The container appears on the Containers page and in the boot menu of each chosen client. To start it on many clients at once, use a command on the Clients page.'), pick.el], async () => {
    const ids = pick.clients.map(c => c.id), gone = p.clients.filter(id => !ids.includes(id));
    if (gone.length && !await confirmBox('Take the container off clients', h('div', {}, h('p', { style: 'margin-top:0' }, `${count(gone.length, 'client')} ${gone.length === 1 ? 'loses' : 'lose'} this container: ${gone.map(id => s.clients.find(c => c.id === id)?.name || id).join(', ')}.`), box), 'Take off', true)) return;
    await api('PUT', `/ct-profiles/${p.id}/clients`, { clients: ids, disks: !!box?.input.checked });
    d.close(); toast('Clients saved'); refresh();
  }, 'Save', [button('Cancel', () => d.close())]));
}

async function removeProfile(p, refresh) {
  const box = p.clients.length ? diskBox(p.config.disk.kind === 'file') : null;
  if (!await confirmBox(`Delete the container profile ${p.name}`, h('div', {}, h('p', { style: 'margin-top:0' }, p.clients.length ? `${count(p.clients.length, 'client')} ${p.clients.length === 1 ? 'loses' : 'lose'} this container.` : 'No client has it.'), box), 'Delete profile', true)) return;
  try { await api('DELETE', `/ct-profiles/${p.id}${box?.input.checked ? '?disks=1' : ''}`); toast('Container profile deleted'); } catch (e) { toast(e.message, true); }
  refresh();
}

export const containersPage = {
  open(el, { refresh, swap }) {
    let last = null;
    const find = (l, id, run) => () => { const x = l().find(y => y.id === id); if (x) run(x); };
    return {
      update(s) {
        last = s;
        const none = !s.templates.list.length, noPlace = !places(s).length, busy = s.templates.job?.state === 'running';
        const prof = (id, run) => find(() => last.ctProfiles, id, run), tmpl = (id, run) => find(() => last.templates.list, id, run);
        const running = p => s.clients.filter(c => active(liveOf(c, p.id))).length;
        const facts = v => [v.cores ? count(v.cores, 'core') : '', v.memoryMb ? `up to ${bytes(v.memoryMb * MB)}` : 'no memory limit', v.desktop ? 'with desktop' : '', v.privileged ? 'privileged' : ''].filter(Boolean).join(', ');
        swap(el, h('p', { class: 'muted', style: 'margin-top:0' }, 'Linux containers run on clients with the QEMU hypervisor, several at a time and also beside a VM. Add one on a client\'s Containers page, or make a profile here for many clients.'), jobNote(s, refresh),
          noPlace ? h('div', { class: 'note' }, h('span', {}, 'Templates are files on a storage. Add a storage first.'), button('Open Storage', () => { location.hash = 'server/storage'; }, 'primary')) : null,
          panel('Templates', table(['Name', 'System', 'From', 'Storage', '#Size', ''], s.templates.list.map(t => h('tr', {}, h('td', {}, h('strong', {}, t.name)), h('td', {}, t.system), h('td', { title: when(t.added) }, t.from), h('td', {}, s.storages.find(x => x.id === t.storage)?.name || h('span', { class: 'fail' }, 'Missing')), h('td', { class: 'num' }, bytes(t.size)),
            h('td', {}, h('div', { class: 'actions tight' }, button('Rename', tmpl(t.id, x => renameTemplate(x, refresh)), '', { 'data-k': 'tr-' + t.id }), button('Put back', tmpl(t.id, x => putBack(last, x, refresh)), '', { 'data-k': 'tb-' + t.id, title: 'Restore its file from a backup when it was lost' }), button('Delete', tmpl(t.id, x => deleteTemplate(x, refresh)), 'danger', { 'data-k': 'td-' + t.id }))))), 'No templates yet.'),
          button('Upload', () => uploadTemplate(last, refresh), '', { disabled: noPlace, 'data-k': 'up' }), button('Download', () => downloadDialog(() => last, refresh), none ? 'primary' : '', { disabled: noPlace || busy, 'data-k': 'down' })),
          panel('Container profiles', table(['Name', 'Template', 'Settings', 'Disk', 'Clients', ''], s.ctProfiles.map(p => h('tr', {}, h('td', {}, h('strong', {}, p.name)), h('td', {}, s.templates.list.find(t => t.id === p.config.template)?.name || h('span', { class: 'fail' }, 'Missing')), h('td', {}, facts(p.config)),
            h('td', {}, p.config.disk.kind ? diskText(s, null, p.config.disk) : 'In memory', p.shared ? h('div', { class: 'fail' }, 'All clients share it') : null),
            h('td', { title: p.clients.map(id => label(s.clients.find(c => c.id === id) || { id, name: '' })).join('\n') }, p.clients.length ? `${p.clients.length}${running(p) ? `, ${running(p)} running` : ''}` : h('span', { class: 'muted' }, 'None')),
            h('td', {}, h('div', { class: 'actions tight' }, button('Clients', prof(p.id, x => assign(last, x, refresh)), p.clients.length ? '' : 'primary', { 'data-k': 'qc-' + p.id }), button('Edit', prof(p.id, x => editContainer(() => last, null, x, refresh)), '', { 'data-k': 'qe-' + p.id }),
              button('Copy', prof(p.id, x => editContainer(() => last, null, { name: x.name + ' copy', config: x.config }, refresh)), '', { 'data-k': 'qy-' + p.id }), button('Delete', prof(p.id, x => removeProfile(x, refresh)), 'danger', { 'data-k': 'qd-' + p.id }))))), 'No container profiles yet.'),
          button('Add container profile', () => editContainer(() => last, null, null, refresh), none ? '' : 'primary', { disabled: none, 'data-k': 'qa' })));
      },
    };
  },
};
