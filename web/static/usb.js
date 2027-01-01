// USB devices that VMs on other clients use, and shared printers.
import { h, api, toast, sentence, bytes, when, button, panel, field, text, select, form, modal, table, confirmBox } from './ui.js';

const nameOf = (s, id) => id === 0 ? 'The server' : s.clients.find(c => c.id === id)?.name || 'A deleted client';
// The same rule is in internal/proto.
const same = (a, b) => a.from === b.from && a.kind === b.kind && (a.serial || '') === (b.serial || '') && (!!a.serial || a.port === b.port);
const ref = d => ({ from: d.from, kind: d.kind, serial: d.serial || '', port: d.port, name: d.name });
const isPrinter = d => /Printer/.test(d.class);
const line = (s, d) => `${d.name}, ${d.from === 0 ? 'on the server' : `on ${nameOf(s, d.from)}`}${d.serial ? '' : ` (port ${d.port})`}`;

// pickUSB offers the devices of all machines. It resolves to one, or to null.
function pickUSB(s, used) {
  return new Promise(resolve => {
    let out = null;
    const free = s.usb.filter(d => !d.printer && !used.some(u => same(u, d)));
    const pick = select('', free.map((d, i) => [String(i), `${line(s, d)}${d.client ? `, used on ${nameOf(s, d.client)} now` : ''}`]), { class: 'wide' });
    const d = modal('Add USB device', free.length ? form([h('p', { class: 'lead' }, 'The VM gets the device whenever it runs and the device is plugged in, on this client, another one or the server. One VM can use it at a time.'), field('Device', pick)], async () => {
      out = ref(free[Number(pick.value)]); d.close();
    }, 'Add device', [button('Cancel', () => d.close())]) : [h('p', {}, 'No free USB device was found. Plug it into the server or into a client that runs the hypervisor. It shows up within a few seconds.'), h('div', { class: 'actions' }, button('Close', () => d.close()))]);
    d.addEventListener('close', () => resolve(out));
  });
}

// usbText says how a device of a VM is doing. on tells that this VM runs now.
function usbText(s, c, vmId, d, on) {
  const at = s.usb.find(x => same(x, d)), note = c && s.usbNotes.find(n => n.client === c.id && n.vm === vmId && same(n.ref, d));
  if (on && at?.up && at.client === c.id) return 'Connected to the running VM';
  if (on && note) return h('span', { class: note.bad ? 'fail' : '' }, `Not connected: ${sentence(note.text)}`);
  if (on) return 'Connecting';
  return at ? 'Plugged in' : 'Not plugged in, or that machine is off. The VM starts without it';
}

// usbEditor is the list of USB devices of a VM in a form. get returns it, add asks for a new one.
// Without a client c, it is for a VM profile. With fixed, nothing can be changed.
export function usbEditor(c, state, mark, vm) {
  let list = structuredClone(vm.config.usb || []);
  const saved = JSON.stringify(list), box = h('div', { class: 'disks' });
  const on = () => { const x = state().clients.find(y => y.id === c?.id); return !!x?.online && x.status?.vm && x.status.vm.state !== 'stopped' && (x.status.vm.vmId || '') === vm.id; };
  let shown = '';
  const draw = () => {
    const s = state(), dirty = JSON.stringify(list) !== saved;
    const next = h('div', {}, list.length ? list.map((d, i) => h('div', { class: 'disk' },
      h('div', { class: 'what' }, h('div', {}, line(s, d)), h('div', { class: 'muted' }, !c ? 'For one client at a time' : dirty ? 'Used after you save' : usbText(s, c, vm.id, d, on()))),
      vm.fixed ? null : button('Remove', () => { list.splice(i, 1); mark(); draw(); }, 'danger', { 'data-k': 'usb-rm-' + i }))) : h('p', { class: 'muted', style: 'margin:0' }, 'None'));
    if (next.innerHTML === shown) return;
    shown = next.innerHTML;
    box.replaceChildren(...next.childNodes);
  };
  draw();
  const add = async () => { const d = await pickUSB(state(), list); if (d) { list.push(d); mark(); draw(); } };
  return {
    el: panel('USB devices', h('div', { class: 'in' }, h('p', { class: 'muted', style: 'margin-top:0' }, c ? 'They can be plugged into this client, another client or the server. Changes work at once, also while the VM runs.' : 'They can be plugged into any client or the server. The first client that runs this VM gets the device, the others wait for it.'), box, vm.fixed ? null : button('Add USB device', add))),
    add, draw, get: () => list,
  };
}

// ---- the page ----

function useIn(s, d, refresh) {
  const l = s.clients.flatMap(c => c.vms.filter(v => !v.profile).map(v => [`${c.id}|${v.id}`, `${c.name}: ${v.name}${v.config.usb?.some(x => same(x, d)) ? ' (has it already)' : ''}`]));
  const vm = select('', l, { class: 'wide' });
  const m = modal(`Use ${d.name}`, l.length ? form([h('p', { class: 'lead' }, 'The VM gets this device whenever both are there, until you remove it from the VM\'s hardware. For a VM profile, add it there.'), field('VM', vm)], async () => {
    const [id, vmId] = vm.value.split('|'), now = (await api('GET', '/state')).clients.find(c => c.id === Number(id)), v = now?.vms.find(x => x.id === vmId);
    if (!v) throw new Error('that VM does not exist any more');
    const usb = v.config.usb || [];
    if (!usb.some(x => same(x, d))) await api('PATCH', `/clients/${id}`, { vmId, vm: { ...v.config, usb: [...usb, ref(d)] } });
    m.close(); toast('USB device added to the VM'); refresh();
  }, 'Add to VM', [button('Cancel', () => m.close())]) : [h('p', {}, 'There is no client with a VM yet.'), h('div', { class: 'actions' }, button('Close', () => m.close()))]);
}

async function takeOff(s, d, refresh) {
  const c = s.clients.find(x => x.id === d.client), users = c?.vms.filter(v => v.config.usb?.some(x => same(x, d))) || [];
  if (users.some(v => v.profile)) { toast(`It belongs to the VM profile ${users.find(v => v.profile).name}. Remove it there`, true); return; }
  if (!await confirmBox(`Take ${d.name} away from ${c.name}`, 'For the VM this is like pulling the plug. Close programs there that use the device first.', 'Take away', true)) return;
  try {
    if (d.from === d.client) await api('POST', `/clients/${c.id}/usb`, { id: d.port, attach: false });
    for (const v of users) await api('PATCH', `/clients/${c.id}`, { vmId: v.id, vm: { ...v.config, usb: v.config.usb.filter(x => !same(x, d)) } });
    toast('USB device taken back');
  } catch (e) { toast(e.message, true); }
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
        swap(el, h('p', { class: 'muted', style: 'margin-top:0' }, 'A USB device that is plugged into one client, or into this server, can be used in the VM of another client. A printer can also be shared with everybody.'),
          panel('USB devices', table(['Device', 'Kind', 'Plugged into', 'Used by', ''], s.usb.map(d => h('tr', {},
            h('td', {}, h('strong', {}, d.name), h('div', { class: 'muted' }, d.serial ? `Serial number ${d.serial}` : `Port ${d.port}`)), h('td', {}, d.class || 'Other'), h('td', {}, nameOf(s, d.from)),
            h('td', {}, d.printer ? `Everybody, as ${s.printers.find(p => p.id === d.printer)?.name || 'a printer'}` : d.client ? `${nameOf(s, d.client)}${d.vm ? `, ${d.vm}` : ''}${d.up ? '' : ' (connecting)'}` : h('span', { class: 'muted' }, 'Nothing')),
            h('td', {}, h('div', { class: 'actions tight' }, d.printer ? null : d.client ? button('Take away', dev(d, x => takeOff(last, x, refresh)), 'danger', { 'data-k': `ut-${d.from}-${d.port}` }) : [button('Use in a VM', dev(d, x => useIn(last, x, refresh)), '', { 'data-k': `uu-${d.from}-${d.port}` }),
              isPrinter(d) ? button('Share this printer', dev(d, x => sharePrinter(last, x, null, refresh)), 'primary', { 'data-k': `up-${d.from}-${d.port}` }) : null])))), 'No USB devices are plugged in.'),
            button('Refresh', async () => { await api('POST', '/server/refresh').catch(() => {}); refresh(); }, '', { 'data-k': 'usb-refresh' })),
          off.length ? h('p', { class: 'muted' }, `Not listed, because they are off or run their own system: ${off.map(c => c.name).join(', ')}.`) : null,
          s.usbNotes.length ? panel('VMs that wait for a device', table(['VM', 'Device', 'Reason'], s.usbNotes.map(n => h('tr', {}, h('td', {}, `${nameOf(s, n.client)}, ${s.clients.find(c => c.id === n.client)?.vms.find(v => v.id === n.vm)?.name || 'VM'}`), h('td', {}, line(s, n.ref)), h('td', { class: n.bad ? 'fail' : '' }, sentence(n.text)))), '')) : null,
          panel('Shared printers', table(['Printer', 'Address', 'Plugged into', 'Last document', ''], s.printers.map(p => h('tr', {},
            h('td', {}, h('strong', {}, p.name), p.problem ? h('div', { class: 'fail' }, sentence(p.problem)) : null), h('td', { class: 'mono', style: 'white-space:nowrap' }, `${p.address}:${p.tcp}`), h('td', {}, nameOf(s, p.device.from)), h('td', {}, lastJob(p.last)),
            h('td', {}, h('div', { class: 'actions tight' }, button('How to print', prn(p, howTo), 'primary', { 'data-k': 'ph-' + p.id }), button('Change', prn(p, x => sharePrinter(last, null, x, refresh)), '', { 'data-k': 'pc-' + p.id }), button('Stop sharing', prn(p, x => unshare(x, refresh)), 'danger', { 'data-k': 'ps-' + p.id })))))
            , 'No printer is shared. Plug one in, and press Share this printer above.')));
      },
    };
  },
};
