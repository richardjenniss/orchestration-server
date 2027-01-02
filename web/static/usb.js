// USB devices that VMs and containers on other clients use, and shared printers.
import { h, api, toast, sentence, bytes, when, button, panel, field, text, select, form, modal, table, confirmBox } from './ui.js';
import { runningVM } from './client.js';
import { openShare, shareRows, shareHeads } from './drives.js';
import { senseUSB, sensable } from './sensors.js';
import { connectUSB, targetsOf, takeAway, OWN } from './usbconnect.js';

export const nameOf = (s, id) => id === 0 || id === -1 ? 'The server' : s.clients.find(c => c.id === id)?.name || 'A deleted client';
// The same rule is in internal/proto.
export const same = (a, b) => a.from === b.from && a.kind === b.kind && (a.serial || '') === (b.serial || '') && (!!a.serial || a.port === b.port);
export const ref = d => ({ from: d.from, kind: d.kind, serial: d.serial || '', port: d.port, name: d.name });
export const isPrinter = d => /Printer/.test(d.class);
export const line = (s, d) => `${d.name}, ${d.from === 0 ? 'on the server' : `on ${nameOf(s, d.from)}`}${d.serial ? '' : ` (port ${d.port})`}`;

// pickUSB offers the devices of all machines, for a VM or container that is not saved yet. It resolves to one, or to null.
function pickUSB(s, used, what) {
  return new Promise(resolve => {
    let out = null;
    const free = s.usb.filter(d => !d.printer && !d.sensor && !used.some(u => same(u, d)));
    const pick = select('', free.map((d, i) => [String(i), `${line(s, d)}${d.client ? `, used on ${nameOf(s, d.client)} now` : ''}`]), { class: 'wide' });
    const d = modal('Connect shared USB', free.length ? form([h('p', { class: 'lead' }, `The ${what} gets the device whenever it runs and the device is plugged in, on this client, another one or the server. One VM or container can use it at a time.${what === 'container' ? ' Drives and network adapters work only in VMs.' : ''}`), field('Device', pick)], async () => {
      out = ref(free[Number(pick.value)]); d.close();
    }, 'Connect', [button('Cancel', () => d.close())]) : [h('p', {}, 'No free USB device was found. Plug it into the server or into a client that runs the hypervisor. It shows up within a few seconds.'), h('div', { class: 'actions' }, button('Close', () => d.close()))]);
    d.addEventListener('close', () => resolve(out));
  });
}

// usbText says how a device of a VM or container is doing. on tells that this one runs now.
export function usbText(s, c, vmId, d, on, what = 'VM') {
  const at = s.usb.find(x => same(x, d)), note = c && s.usbNotes.find(n => n.client === c.id && n.vm === vmId && same(n.ref, d));
  if (on && at?.up && at.client === c.id) return `Connected to the running ${what}`;
  if (on && note) return h('span', { class: note.bad ? 'fail' : '' }, `Not connected: ${sentence(note.text)}`);
  if (on) return 'Connecting';
  return at ? 'Plugged in' : 'Not plugged in, or that machine is off. It starts without the device';
}

// usbEditor is the list of USB devices of a VM in a form. get returns it, add asks for a new one.
// A VM or container that exists gets and loses devices at once, without saving the form.
// Without a client c, it is for a VM profile. With fixed, nothing can be changed. With ct, it is for a container.
export function usbEditor(c, state, mark, vm) {
  let list = structuredClone(vm.config.usb || []);
  const what = vm.ct ? 'container' : 'VM', owner = vm.ct ? 'ct:' + vm.id : vm.id;
  const live = !!c && !vm.fixed && (!vm.ct || !!vm.id), saved = JSON.stringify(list), box = h('div', { class: 'disks' });
  const on = () => { const x = state().clients.find(y => y.id === c?.id); if (vm.ct) return !!x?.online && x.status?.containers?.find(y => y.id === vm.id)?.state === 'running'; return !!x && !!runningVM(x, vm.id); };
  let shown = '';
  const draw = () => {
    const s = state();
    if (live) list = structuredClone(usersOf(s.clients.find(y => y.id === c.id)).find(v => v.owner === owner)?.config.usb || []);
    const dirty = !live && JSON.stringify(list) !== saved;
    const next = h('div', {}, list.length ? list.map((d, i) => h('div', { class: 'disk' },
      h('div', { class: 'what' }, h('div', {}, line(s, d)), h('div', { class: 'muted' }, !c ? 'For one client at a time' : dirty ? 'Used after you save' : usbText(s, c, owner, d, on(), what))),
      vm.fixed ? null : button(live ? 'Disconnect' : 'Remove', async () => { if (live) { await takeAway(s, d, { client: c.id, user: owner }); return; } list.splice(i, 1); mark(); draw(); }, 'danger', { 'data-k': 'usb-rm-' + i }))) : h('p', { class: 'muted', style: 'margin:0' }, 'None'));
    if (next.innerHTML === shown) return;
    shown = next.innerHTML;
    box.replaceChildren(...next.childNodes);
  };
  draw();
  const add = async () => {
    if (live) { connectUSB({ state, targets: targetsOf(state().clients.find(y => y.id === c.id)).filter(t => t.user === owner), refresh: () => { draw(); } }); return; }
    const d = await pickUSB(state(), list, what); if (d) { list.push(d); mark(); draw(); } };
  return {
    el: panel('USB devices', h('div', { class: 'in' }, h('p', { class: 'muted', style: 'margin-top:0' }, c ? `They can be plugged into this client, another client or the server.${live ? ` Changes work at once, also while the ${what} runs, and don't have to be saved.` : ''}` : `They can be plugged into any client or the server. The first client that runs this ${what} gets the device, the others wait for it.`), box, vm.fixed ? null : button('Connect shared USB', add))),
    add, draw, get: () => list,
  };
}

// ---- the page ----

// usersOf lists the VMs and containers of a client. owner is how the server calls them.
export const usersOf = c => [...(c?.vms || []).map(v => ({ ...v, owner: v.id })), ...(c?.containers || []).map(x => ({ ...x, owner: 'ct:' + x.id, ct: true }))];
const saveUSB = (c, v, usb) => v.ct ? api('PUT', `/clients/${c.id}/containers/${v.id}`, { name: v.name, config: { ...v.config, usb }, password: '' }) : api('PATCH', `/clients/${c.id}`, { vmId: v.id, vm: { ...v.config, usb } });

// usedBy names what has a device now, with a link to the place where it is set up.
export function usedBy(s, d) {
  if (d.printer) return h('a', { href: '#server/usb' }, `Everybody, as ${s.printers.find(p => p.id === d.printer)?.name || 'a printer'}`);
  if (d.sensor) return h('a', { href: '#server/sensors' }, `The sensor ${d.sensor}`);
  const link = (c, v) => h('a', { href: `#client/${c.id}/${v.ct ? `containers/${v.id}` : `vm/${v.id || 'first'}/hardware`}` }, `${c.name}, ${v.name}`);
  if (!d.client) {
    const l = s.clients.flatMap(c => usersOf(c).filter(v => v.config.usb?.some(x => same(x, d))).map(v => h('div', {}, link(c, v), ' (not connected now)')));
    return l.length ? l : h('span', { class: 'muted' }, 'Nothing');
  }
  if (d.user === OWN) return [h('a', { href: d.client === -1 ? '#server/hardware' : `#client/${d.client}/hardware` }, nameOf(s, d.client)), d.up ? null : ' (connecting)'];
  const c = s.clients.find(x => x.id === d.client), v = usersOf(c).find(x => x.owner === (d.user || ''));
  return [v ? link(c, v) : `${nameOf(s, d.client)}${d.vm ? `, ${d.vm}` : ''}`, d.up ? null : ' (connecting)'];
}

// clientUSB is the list of USB devices on a client's Hardware page. state returns the latest state.
export const clientUSB = (c, state, refresh) => machineUSB(c.id, c.inventory, state, refresh, c.online && c.mode === 'hypervisor' ? '' : 'Devices can be shared while the client runs the QEMU hypervisor.');

// machineUSB is the same for any machine. The server has the number 0.
export function machineUSB(from, inv, state, refresh, why) {
  const s = state(), me = from === 0 ? s.host.own : s.clients.find(c => c.id === from), t = { client: me?.id, user: OWN }, dev = (port, f) => () => { const x = state().usb.find(y => y.from === from && y.port === port); if (x) f(x); };
  return panel('USB devices', h('div', {}, table(['Device', 'Kind', 'Driver', 'Position', 'Used by', ''], inv.devices.filter(x => x.bus === 'usb').map(x => {
    const d = s.usb.find(y => y.from === from && y.port === x.id), key = k => ({ 'data-k': `${k}-${x.id}` }), p = d?.printer && s.printers.find(y => y.id === d.printer);
    return h('tr', {}, h('td', {}, x.name || 'Unknown'), h('td', {}, x.class || 'Other'), h('td', {}, x.driver || h('span', { class: 'muted' }, 'None')), h('td', { class: 'mono' }, x.id), h('td', {}, d ? usedBy(s, d) : ''),
      h('td', {}, h('div', { class: 'actions tight' }, !d ? null : p ? [button('How to print', () => howTo(p), '', key('uh')), button('Stop sharing', () => unshare(p, refresh), 'danger', key('us'))] : d.sensor ? null : d.client ? button('Take away', dev(x.id, y => takeOff(state(), y, refresh)), 'danger', key('ut'))
        : [button('Share', dev(x.id, y => shareDevice(state(), y, refresh)), '', { ...key('uu'), title: 'Use it on another machine' }), sensable(d) && !isPrinter(d) ? button('Use as a sensor', dev(x.id, y => senseUSB(state(), y, refresh)), '', { ...key('un'), title: 'A reader for cards, a button or a serial device' }) : null, isPrinter(d) ? button('Share this printer', dev(x.id, y => sharePrinter(state(), y, null, refresh)), '', { ...key('up'), title: 'Everybody on the client network can print on it' }) : null])));
  }), 'No USB devices found.'), why ? h('p', { class: 'muted', style: 'padding:0 14px' }, why) : null,
    me?.usb?.length ? h('div', { class: 'in' }, h('h3', { style: 'margin:0 0 6px' }, 'Drives of other machines'), h('div', { class: 'disks' }, me.usb.map((d, i) => h('div', { class: 'disk' }, h('div', { class: 'what' }, h('div', {}, line(s, d)), h('div', { class: 'muted' }, ownText(s, me, d))), button('Disconnect', async () => { if (await takeAway(state(), d, t)) refresh(); }, 'danger', { 'data-k': 'own-' + i }))))) : null),
  button('Connect shared USB', () => connectUSB({ state, refresh, targets: from === 0 ? [{ ...t, name: 'The server' }] : targetsOf(state().clients.find(c => c.id === from)) }), '', { 'data-k': 'uc', disabled: !!why, title: why || 'Use a USB device of another machine here' }));
}

// ownText says how a drive is doing that a machine has from another one.
function ownText(s, c, d) {
  const at = s.usb.find(x => same(x, d)), note = s.usbNotes.find(n => n.client === c.id && n.vm === OWN && same(n.ref, d));
  if (at?.up && at.client === c.id) return 'Connected. It is listed under Drives';
  if (note) return h('span', { class: note.bad ? 'fail' : '' }, `Not connected: ${sentence(note.text)}`);
  return at ? 'Connecting' : 'Not plugged in, or that machine is off';
}

// driveOf finds the drive that a USB device is, by its serial number or because there is only one.
function driveOf(s, d) {
  const c = d.from === 0 ? s.host.own : s.clients.find(x => x.id === d.from), l = (c?.inventory?.disks || []).filter(x => x.transport === 'usb');
  if (!/Storage/.test(d.class)) return null;
  const only = s.usb.filter(x => x.from === d.from && /Storage/.test(x.class)).length === 1 && l.length === 1 ? l[0] : null;
  const disk = l.find(x => d.serial && x.serial && (x.serial.includes(d.serial) || d.serial.includes(x.serial))) || only;
  return disk ? { c, disk } : null;
}

// shareDevice asks for a USB drive whether it goes over the network or to one VM.
function shareDevice(s, d, refresh) {
  const f = driveOf(s, d);
  if (!f) { useIn(s, d, refresh); return; }
  const m = modal(`Share ${d.name}`, [h('div', { class: 'picks' },
    button('Files or the whole drive, over the network', () => { m.close(); openShare(s, f.c, f.disk, refresh); }, '', { disabled: f.disk.bootDrive }),
    button('The USB device, for one VM or container', () => { m.close(); useIn(s, d, refresh); })), h('div', { class: 'actions' }, button('Cancel', () => m.close()))]);
}

function useIn(s, d, refresh) {
  const had = v => v.config.usb?.some(x => same(x, d)) ? ' (has it already)' : '';
  // The client that has the device comes first. A client without inventory can't have a VM yet.
  const l = s.clients.filter(c => c.inventory).sort((a, b) => (b.id === d.from) - (a.id === d.from)).flatMap(c => [...c.vms.filter(v => !v.profile).map(v => [`${c.id}|${v.id}`, `${c.name}: ${v.name}${had(v)}`]), ...c.containers.filter(x => !x.profile).map(x => [`${c.id}|ct:${x.id}`, `${c.name}: container ${x.name}${had(x)}`])]);
  const vm = select('', l, { class: 'wide' });
  const m = modal(`Share ${d.name}`, l.length ? form([h('p', { class: 'lead' }, 'It gets this device whenever both are there, until you remove it from its settings. For a profile, add it there.'), field('VM or container', vm)], async () => {
    const [id, owner] = vm.value.split('|'), now = (await api('GET', '/state')).clients.find(c => c.id === Number(id)), v = usersOf(now).find(x => x.owner === owner);
    if (!v) throw new Error('that VM or container does not exist any more');
    const usb = v.config.usb || [];
    if (!usb.some(x => same(x, d))) await saveUSB(now, v, [...usb, ref(d)]);
    m.close(); toast(`USB device added to ${v.name}`); refresh();
  }, 'Add device', [button('Cancel', () => m.close())]) : [h('p', {}, 'There is no client with a VM or container yet.'), h('div', { class: 'actions' }, button('Close', () => m.close()))]);
}

async function takeOff(s, d, refresh) {
  await takeAway(s, d, { client: d.client, user: d.user || '' });
  refresh();
}

function sharePrinter(s, d, p, refresh) {
  const mine = s.usb.filter(x => isPrinter(x) && (!x.printer || x.printer === p?.id));
  const name = text(p?.name || d?.name, { required: true, maxlength: 60 });
  const start = Math.max(0, mine.findIndex(x => same(x, d || p.device))), missing = p && !mine.some(x => same(x, p.device));
  const which = select(missing ? '-' : String(start), [...(missing ? [['-', `${line(s, p.device)} (not plugged in)`]] : []), ...mine.map((x, i) => [String(i), line(s, x)])], { class: 'wide' });
  const m = modal(p ? 'Change the shared printer' : 'Share this printer', form([
    h('p', { class: 'lead' }, 'Everybody on the client network can print on it: VMs, and PCs that run Windows or Linux directly. They reach it at this server\'s address, also when you plug the printer into another client later.'),
    field('Name', name), p ? field('Printer', which, 'After you moved it to another machine, choose it here again.') : null], async () => {
    const device = p ? (which.value === '-' ? p.device : ref(mine[Number(which.value)])) : ref(d);
    await api(p ? 'PUT' : 'POST', '/printers' + (p ? '/' + p.id : ''), { name: name.value, device });
    m.close(); toast(p ? 'Printer saved' : 'Printer shared'); refresh();
    if (!p) { const now = (await api('GET', '/state')).printers.find(x => x.name === name.value.trim().replace(/\s+/g, ' ')); if (now) howTo(now); }
  }, p ? 'Save' : 'Share printer', [button('Cancel', () => m.close())]));
  name.focus();
}

const quote = t => `'${t.replace(/['\u2018\u2019\u201a\u201b]/g, '$&$&')}'`;

// howTo explains how a PC gets the printer.
function howTo(p) {
  const port = `Orchestration_${p.tcp}`, driver = text('', { placeholder: 'Name of the driver, as Windows shows it' }), out = h('pre', { class: 'out' });
  const write = () => { out.textContent = `Add-PrinterPort -Name '${port}' -PrinterHostAddress '${p.address}' -PortNumber ${p.tcp}\nAdd-Printer -Name ${quote(p.name)} -PortName '${port}' -DriverName ${quote(driver.value.trim() || 'NAME OF THE DRIVER')}`; };
  driver.addEventListener('input', write); write();
  const d = modal(`Print on ${p.name}`, [
    h('p', { style: 'margin-top:0' }, 'It is a network printer at ', h('strong', { class: 'mono' }, p.address), ', port ', h('strong', { class: 'mono' }, String(p.tcp)), ', protocol ', h('strong', {}, 'Raw'), ' (also called JetDirect or AppSocket). Each PC needs the driver of the printer\'s maker.'),
    h('h3', {}, 'In Windows'),
    h('ol', {}, h('li', {}, 'Install the maker\'s driver.'), h('li', {}, 'Open Settings, Bluetooth & devices, Printers & scanners, and press Add device. Then choose Add manually, and Add a printer using an IP address or hostname.'), h('li', {}, 'Choose TCP/IP Device, enter the address, and turn off Query the printer.'), h('li', {}, `If Windows asks for the device type, choose Custom, Settings, Raw, and port ${p.tcp}.`)),
    h('details', {}, h('summary', {}, 'With a PowerShell command, also for many PCs at once'), h('p', {}, 'The driver has to be installed already. Get-PrinterDriver lists the names. The command can also be run from the Software page on PCs with our agent.'), h('div', { class: 'line' }, driver), out,
      button('Copy', async () => { try { await navigator.clipboard.writeText(out.textContent); toast('Copied'); } catch { toast('Select the text and copy it yourself', true); } })),
    h('h3', {}, 'In Linux'), h('p', { class: 'mono' }, `socket://${p.address}:${p.tcp}`),
    h('div', { class: 'actions' }, button('Close', () => d.close(), 'primary'))]);
  d.classList.add('wide');
}

async function unshare(p, refresh) {
  if (!await confirmBox(`Stop sharing ${p.name}`, 'PCs that have this printer can\'t print on it any more. A document that is printing now is finished.', 'Stop sharing', true)) return;
  try { await api('DELETE', '/printers/' + p.id); toast('Printer is not shared any more'); } catch (e) { toast(e.message, true); }
  refresh();
}

function lastJob(j) {
  if (!j) return h('span', { class: 'muted' }, 'None since the server started');
  const from = `${bytes(j.bytes)} from ${j.from}`;
  if (j.state === 'running') return `Printing ${from}`;
  if (j.state === 'waiting') return h('span', {}, `Waiting for the printer, ${from}`, h('div', { class: 'hint' }, 'Check its paper, toner and display.'));
  return j.state === 'failed' ? h('span', { class: 'fail' }, `Failed, ${from}: ${sentence(j.error)}`) : h('span', {}, from, h('div', { class: 'hint' }, when(j.started)));
}

export const usbPage = {
  open(el, { refresh, swap }) {
    let last = null;
    // The page is drawn again only when it looks different, so a button asks for the latest data.
    const dev = (d, f) => () => { const x = last.usb.find(y => y.from === d.from && y.port === d.port); if (x) f(x); };
    const prn = (p, f) => () => { const x = last.printers.find(y => y.id === p.id); if (x) f(x); };
    return {
      update(s) {
        last = s;
        const off = s.clients.filter(c => !s.usb.some(d => d.from === c.id) && !c.online);
        swap(el, h('p', { class: 'muted', style: 'margin-top:0' }, 'A USB device that is plugged into one client, or into this server, can be used in a VM or container of another client. A printer can also be shared with everybody. To print reports of this server on one, set it up under ', h('a', { href: '#server/printer' }, 'Settings, Printer'), '.'),
          panel('USB devices', table(['Device', 'Kind', 'Plugged into', 'Used by', ''], s.usb.map(d => h('tr', {},
            h('td', {}, h('strong', {}, d.name), h('div', { class: 'muted' }, d.serial ? `Serial number ${d.serial}` : `Port ${d.port}`)), h('td', {}, d.class || 'Other'), h('td', {}, nameOf(s, d.from)),
            h('td', {}, usedBy(s, d)),
            h('td', {}, h('div', { class: 'actions tight' }, d.printer || d.sensor ? null : d.client ? button('Take away', dev(d, x => takeOff(last, x, refresh)), 'danger', { 'data-k': `ut-${d.from}-${d.port}` }) : [button('Use in a VM or container', dev(d, x => useIn(last, x, refresh)), '', { 'data-k': `uu-${d.from}-${d.port}` }), sensable(d) && !isPrinter(d) ? button('Use as a sensor', dev(d, x => senseUSB(last, x, refresh)), '', { 'data-k': `un-${d.from}-${d.port}` }) : null,
              isPrinter(d) ? button('Share this printer', dev(d, x => sharePrinter(last, x, null, refresh)), 'primary', { 'data-k': `up-${d.from}-${d.port}` }) : null])))), 'No USB devices are plugged in.'),
            button('Refresh', async () => { await api('POST', '/server/refresh').catch(() => {}); refresh(); }, '', { 'data-k': 'usb-refresh' })),
          off.length ? h('p', { class: 'muted' }, `Not listed, because they are off or run their own system: ${off.map(c => c.name).join(', ')}.`) : null,
          s.usbNotes.length ? panel('Waiting for a device', table(['Who', 'Device', 'Reason'], s.usbNotes.map(n => h('tr', {}, h('td', {}, n.vm === OWN ? nameOf(s, n.client) : `${nameOf(s, n.client)}, ${usersOf(s.clients.find(c => c.id === n.client)).find(v => v.owner === n.vm)?.name || 'VM'}`), h('td', {}, line(s, n.ref)), h('td', { class: n.bad ? 'fail' : '' }, sentence(n.text)))), '')) : null,
          panel('Shared printers', table(['Printer', 'Address', 'Plugged into', 'Last document', ''], s.printers.map(p => h('tr', {},
            h('td', {}, h('strong', {}, p.name), p.problem ? h('div', { class: 'fail' }, sentence(p.problem)) : null), h('td', { class: 'mono', style: 'white-space:nowrap' }, `${p.address}:${p.tcp}`), h('td', {}, nameOf(s, p.device.from)), h('td', {}, lastJob(p.last)),
            h('td', {}, h('div', { class: 'actions tight' }, button('How to print', prn(p, howTo), 'primary', { 'data-k': 'ph-' + p.id }), button('Change', prn(p, x => sharePrinter(last, null, x, refresh)), '', { 'data-k': 'pc-' + p.id }), button('Stop sharing', prn(p, x => unshare(x, refresh)), 'danger', { 'data-k': 'ps-' + p.id })))))
            , 'No printer is shared. Plug one in, and press Share this printer above.')),
          panel('Shared drives', table(['Machine', ...shareHeads], [s.host.own, ...s.clients].flatMap(c => shareRows(s, c, x => [last, x.id === -1 ? last.host.own : last.clients.find(y => y.id === x.id)], refresh, true)), 'No drive is shared. Press Share beside a drive, on the Hardware page of the server or of a client.')));
      },
    };
  },
};
