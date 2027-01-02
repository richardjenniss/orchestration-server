// The window "Connect shared USB": the USB devices of all machines, and who uses them. It is the same in the console and
// on the Hardware pages of VMs, containers, clients and the server.
import { isHost, machineOf as machine } from './machines.js';
import { h, api, toast, sentence, button, table, select, check, field, modal, confirmBox } from './ui.js';
import { runningVM } from './client.js';
import { same, ref, nameOf, usedBy, usersOf } from './usb.js';

export const OWN = 'own'; // the machine's own Linux, as the server calls it
const listOf = (s, t) => t.user === OWN ? machine(s, t.client)?.usb || [] : usersOf(machine(s, t.client)).find(v => v.owner === t.user)?.config.usb || [];
const isDrive = d => /Storage/.test(d.class);
const same2 = (t, d) => d.client === t.client && (d.user || '') === t.user;

const runs = (s, t) => {
  const c = machine(s, t.client);
  if (t.user === OWN) return !!c?.online && c.mode === 'hypervisor';
  return t.user.startsWith('ct:') ? !!c?.online && c.status?.containers?.find(x => 'ct:' + x.id === t.user)?.state === 'running' : !!c && !!runningVM(c, t.user);
};

// targetsOf lists who on a client can have a device. What doesn't come from a profile can keep it.
export const targetsOf = c => [{ client: c.id, user: OWN, name: isHost(c) ? 'The server itself, only for drives' : 'The client\'s own Linux, only for drives' },
  ...usersOf(c).map(v => ({ client: c.id, user: v.owner, name: v.ct ? `Container ${v.name}` : v.name === 'VM' ? 'VM' : `VM ${v.name}`, profile: v.profile }))];

// whyNot says why a device can't go to somebody.
function whyNot(s, t, d) {
  if (d.printer) return `It is shared as the printer ${s.printers.find(p => p.id === d.printer)?.name || ''}. Stop sharing it first`;
  if (d.sensor) return `It is the sensor ${d.sensor}. Remove that under Monitoring, Sensors first`;
  if (t.user === OWN && !isDrive(d)) return t.client === -1 ? 'The server itself can use only drives. Printers are set up under Settings, Printer' : 'The client itself can use only drives. Choose a VM or container';
  if (t.user === OWN && (d.from || -1) === t.client) return 'It is plugged into this machine already';
  if (t.user.startsWith('ct:') && isDrive(d)) return 'Drives work only in VMs';
  return '';
}

// takeAway disconnects a device from whoever has it, t. It reports whether that worked.
export async function takeAway(s, d, t) {
  const from = t.user === OWN ? nameOf(s, t.client) : `${usersOf(machine(s, t.client)).find(v => v.owner === t.user)?.name || 'the VM'} on ${nameOf(s, t.client)}`;
  if (!await confirmBox(`Disconnect ${d.name}`, `This is like pulling the plug on ${from === 'The server' ? 'the server' : from}. Close programs there that use the device first. It also doesn't connect at the next start.`, 'Disconnect', true)) return false;
  try { await api('POST', '/usb/disconnect', { device: ref(d), client: t.client, user: t.user }); toast('USB device disconnected'); return true; } catch (e) { toast(e.message, true); return false; }
}

// connectUSB opens the window. state returns the latest state, and targets are from targetsOf. now: the device is for now unless the person wants it at every start.
export function connectUSB({ state, targets, now, refresh }) {
  let s = state(), shown = '', busy = null; // busy is the device that is on its way
  const pick = select(targets.find(t => t.user !== OWN)?.user ?? OWN, targets.map(t => [t.user, t.name])), keep = check('Connect it at every start, and not only now', !now), list = h('div'), note = h('p', { class: 'hint', style: 'margin:6px 0 10px' });
  const t = () => targets.find(x => x.user === pick.value) || targets[0];
  const act = f => async e => { e.currentTarget.disabled = true; await f(); await look(); refresh(); };
  const connect = (d, take) => act(async () => {
    const x = t(), on = runs(s, x);
    if (take && !await confirmBox(`Take over ${d.name}`, h('div', {}, 'It is used now by: ', usedBy(s, d), '. For them this is like pulling the plug, and they don\'t get it back at the next start. Close programs there that use it first.'), 'Take over', true)) return;
    busy = { d, at: Date.now() };
    try {
      await api('POST', '/usb/connect', { device: ref(d), client: x.client, user: x.user, keep: x.user === OWN || keep.input.checked, take: !!take });
      if (!on) toast(x.user === OWN ? 'It connects as soon as that machine is back' : 'It connects at the next start');
    } catch (e) { busy = null; toast(e.message, true); }
  });
  function draw() {
    const x = t(), on = runs(s, x), own = x.user === OWN, mine = listOf(s, x);
    keep.hidden = own; keep.style.display = own ? 'none' : '';
    keep.input.disabled = !!x.profile || !on;
    if (x.profile) keep.input.checked = false; else if (!on) keep.input.checked = true;
    note.textContent = own ? `The drive is then used like one that is plugged in here, for ${x.client === -1 ? 'storages, backups and shares' : 'backups, shares and VMs'}, and connects again by itself after a restart.` : x.profile ? on ? 'Its settings come from a profile. Add the device there to have it at every start.' : 'It is off. Start it first, because its settings come from a profile.' : on ? '' : 'It is off. The device connects at the next start.';
    const noteOf = d => s.usbNotes.find(n => n.client === x.client && n.vm === x.user && same(n.ref, d));
    const off = d => button('Disconnect', act(() => takeAway(s, d, { client: x.client, user: x.user })), 'danger', { 'data-k': `cu-${d.from}-${d.port}` });
    const row = d => {
      const has = same2(x, d), set = mine.some(m => same(m, d)), n = noteOf(d), no = whyNot(s, x, d), wait = busy && same(busy.d, d) && Date.now() - busy.at < 15000;
      if (has && d.up || n?.bad) busy = null;
      const b = has || set ? off(d) : d.client ? button('Take over', connect(d, true), '', { disabled: !!no, title: no || null, 'data-k': `cu-${d.from}-${d.port}` })
        : button('Connect', connect(d), 'primary', { disabled: !!no || x.profile && !on, title: no || null, 'data-k': `cu-${d.from}-${d.port}` });
      const how = has && d.up ? 'Connected' : n && on ? h('span', { class: n.bad ? 'fail' : 'muted' }, `Not connected: ${sentence(n.text)}`) : has || (wait || set) && on ? 'Connecting' : set ? 'Connects at the next start' : no ? h('span', { class: 'muted' }, no) : '';
      return h('tr', {}, h('td', {}, h('strong', {}, d.name), h('div', { class: 'muted' }, d.serial ? `Serial number ${d.serial}` : `Port ${d.port}`)), h('td', {}, d.class || 'Other'), h('td', {}, nameOf(s, d.from)), h('td', {}, usedBy(s, d), how ? h('div', { class: 'hint' }, how) : null), h('td', {}, h('div', { class: 'actions tight' }, b)));
    };
    const gone = mine.filter(m => !s.usb.some(d => same(m, d)));
    const next = table(['Device', 'Kind', 'Plugged into', 'Used by', ''], [...s.usb.map(row), ...gone.map(d => h('tr', {}, h('td', {}, h('strong', {}, d.name), h('div', { class: 'muted' }, d.serial ? `Serial number ${d.serial}` : `Port ${d.port}`)), h('td', {}), h('td', {}, nameOf(s, d.from)), h('td', { class: 'muted' }, 'Not plugged in, or that machine is off'), h('td', {}, h('div', { class: 'actions tight' }, off(d)))))],
      'No USB device was found. Plug it into the server or into a client that runs the hypervisor. It shows up within a few seconds.');
    if (next.innerHTML === shown) return;
    shown = next.innerHTML;
    const k = document.activeElement?.dataset?.k;
    list.replaceChildren(next);
    if (k) list.querySelector(`[data-k="${CSS.escape(k)}"]`)?.focus({ preventScroll: true });
  }
  async function look() { try { s = await api('GET', '/state'); } catch { s = state(); } if (d.isConnected) draw(); }
  const head = h('div', {}, targets.length > 1 ? field('Use it in', pick) : null, keep, note);
  for (const e of ['input', 'change']) head.addEventListener(e, x => x.stopPropagation()); // nothing here has to be saved
  pick.addEventListener('change', draw);
  const d = modal('Connect shared USB', [h('p', { class: 'lead' }, 'USB devices that are plugged into any client or the server. One machine at a time can use a device.'), head, list, h('div', { class: 'actions' }, button('Close', () => d.close(), 'primary'))]);
  d.classList.add('wide');
  const timer = setInterval(look, 2000);
  d.addEventListener('close', () => clearInterval(timer));
  draw();
}
