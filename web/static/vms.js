// The form for the hardware of a VM, the VMs of a client, and the VM profiles that many clients share.
import { h, api, toast, bytes, button, panel, list, table, field, text, number, select, check, form, modal, confirmBox } from './ui.js';
import { diskEditor, diskText, diskKind } from './disks.js';
import { usbEditor } from './usb.js';
import { targetPicker, label, count } from './groups.js';

// The same list is in internal/proto.
const screenSizes = ['640x480', '800x600', '1024x768', '1280x720', '1280x768', '1280x800', '1280x1024', '1366x768', '1440x900', '1400x1050', '1680x1050', '1920x1080'];
const nice = s => s.replace('x', ' x ');

// screenSlider has one stop for each size.
export function screenSlider(value) {
  const at = h('output', { class: 'size' }), i = h('input', { type: 'range', min: 0, max: screenSizes.length - 1, step: 1, 'aria-label': 'Screen size', value: Math.max(0, screenSizes.indexOf(value)) });
  const show = () => { at.textContent = nice(screenSizes[i.value]); i.setAttribute('aria-valuetext', at.textContent); };
  i.addEventListener('input', show); show();
  const ticks = h('div', { class: 'ticks', 'aria-hidden': 'true' }, screenSizes.map(() => h('i')));
  return { el: h('div', { class: 'slider' }, h('div', { class: 'track' }, i, ticks), at), get value() { return screenSizes[i.value]; } };
}

const nicModels = [['e1000e', 'Intel e1000e'], ['virtio', 'VirtIO (faster, needs driver)']];

// vmFields are the fields for one VM configuration v. o has: adapters, the choices for a
// network adapter; disks, from diskEditor; usb, from usbEditor; auto and mac, whether those can be set here; and hints.
export function vmFields(v, o) {
  const cores = number(v.cores, { min: 1, max: o.maxCores || 512 }), mem = number(v.memoryMb, { min: 128, max: o.maxMemory || 4194304, step: 1 });
  const fw = select(v.firmware, [['bios', 'BIOS'], ['uefi', 'UEFI']]), size = screenSlider(v.screen);
  const auto = o.auto ? check('Start this VM when the client starts', v.autoStart) : null, local = check('Clock in local time (for Windows)', v.localTime);
  const nics = h('div');
  const nicRow = n => {
    const known = o.adapters.some(a => a[0] === n.adapter), mac = o.mac ? text(n.mac, { placeholder: 'Automatic MAC address', 'aria-label': 'MAC address', class: 'mono' }) : null;
    const on = select(n.adapter, known ? o.adapters : [...o.adapters, [n.adapter, `Missing: ${n.adapter}`]], { class: 'wide', 'aria-label': 'Connected to' }), model = select(n.model, nicModels, { 'aria-label': 'Model' });
    const row = h('div', { class: 'line' }, on, model, mac, button('Remove', () => { row.remove(); o.mark(); }, 'danger'));
    row.read = () => ({ adapter: on.value, model: model.value, mac: mac?.value || '' });
    nics.append(row);
  };
  v.nics.forEach(nicRow);
  return {
    els: [
      panel('System', h('div', { class: 'in' }, field('Processor cores', cores, o.coresHint), field('Memory (MB)', mem, o.memoryHint), field('Firmware', fw, 'Use the type that the installed system expects. Newer systems use UEFI.'), field('Options', h('div', {}, auto, local)))),
      panel('Screen', h('div', { class: 'in' }, field('Screen size', size.el, [h('div', {}, 'For the console and the client\'s own monitor. Both scale the picture to fit. A new size is used from the VM\'s next start, a restart inside the VM is not enough. The system in the VM can still choose another size.'), o.inUse]))),
      o.disks.el, o.identity, o.usb.el,
      panel('Network adapters', h('div', { class: 'in' }, nics, button('Add network adapter', () => { nicRow({ adapter: o.adapters[0][0], model: 'e1000e', mac: '' }); o.mark(); })))],
    get: () => ({ uuid: v.uuid, cores: Number(cores.value), memoryMb: Number(mem.value), firmware: fw.value, autoStart: auto ? auto.input.checked : v.autoStart, localTime: local.input.checked, screen: size.value, disks: o.disks.get(), usb: o.usb.get(), nics: [...nics.children].map(r => r.read()) }),
  };
}

// ---- the VMs of one client ----

export const diskBox = files => files ? check('Also delete its disk files on the storages and its copies of root images. This can\'t be undone.', false) : null;
const hasFiles = v => v.disks.some(d => (d.kind === 'file' || d.kind === 'clone') && !d.cdrom);

export function addVM(c, refresh, done) {
  const name = text('', { required: true, maxlength: 40, placeholder: 'Linux' }), from = select('-', [['-', 'New hardware, without a drive'], ...c.vms.map(v => [v.id, `A copy of ${v.name}, with the same drives`])]);
  const d = modal('Add a VM', form([h('p', { class: 'lead' }, 'The client runs one of its VMs at a time. Each has its own hardware and its own line in the boot menu.'), field('Name', name), field('Start with', from)], async () => {
    const r = await api('POST', `/clients/${c.id}/vms`, { name: name.value, from: from.value });
    d.close(); toast('VM added'); done(r.id); refresh();
  }, 'Add VM', [button('Cancel', () => d.close())]));
  name.focus();
}

export function renameVM(c, v, refresh) {
  const name = text(v.name, { required: true, maxlength: 40 });
  const d = modal('Rename the VM', form([field('Name', name)], async () => {
    await api('PUT', `/clients/${c.id}/vms/${v.id}`, { name: name.value });
    d.close(); toast('Name saved'); refresh();
  }, 'Save', [button('Cancel', () => d.close())]));
  name.focus();
}

export async function deleteVM(c, v, refresh, done) {
  const box = diskBox(hasFiles(v.config));
  if (!await confirmBox(v.profile ? `Take ${v.name} off this client` : `Delete the VM ${v.name}`, h('div', {}, h('p', { style: 'margin-top:0' }, v.profile ? 'The VM profile itself and the other clients that have it stay as they are.' : 'Its hardware settings are deleted. Whole drives of the client are not touched.'), box), v.profile ? 'Take off' : 'Delete VM', true)) return;
  try { await api('DELETE', `/clients/${c.id}/vms/${v.id}${box?.input.checked ? '?disks=1' : ''}`); toast(v.profile ? 'Taken off this client' : 'VM deleted'); done(''); } catch (e) { toast(e.message, true); }
  refresh();
}

// ---- VM profiles ----

export const adapters = [['boot', 'The client network'], ['other', 'Another adapter, if the client has one']];
const fresh = { cores: 4, memoryMb: 4096, firmware: 'uefi', screen: '1280x800', localTime: false, autoStart: false, disks: [{ id: 'cd0', cdrom: true }], nics: [{ adapter: 'boot', model: 'e1000e' }] };

// profileFrom makes a VM of a client fit for others. Its own drives stay out.
export function profileFrom(c, v) {
  const x = structuredClone(v.config), left = x.disks.filter(d => d.kind === 'drive' || d.kind === 'local').length;
  x.disks = x.disks.filter(d => d.kind !== 'drive' && d.kind !== 'local');
  x.nics = x.nics.map(n => ({ adapter: n.adapter === c.bootMac ? 'boot' : 'other', model: n.model }));
  return { profile: { name: v.name + ' profile', config: x }, left };
}

// editProfile opens a profile, or a new one. state returns the latest state.
export function editProfile(state, p, refresh, lead) {
  const v = structuredClone(p?.config || fresh), name = text(p?.name, { required: true, maxlength: 40, placeholder: 'Classroom PC' });
  const slug = () => (name.value.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '') || 'vm');
  const mark = () => {};
  const usb = usbEditor(null, state, mark, { config: v });
  const disks = diskEditor(null, state, mark, refresh, { config: v, usb, fileName: n => `vm/${slug()}-{id}-disk${n}.qcow2` });
  const f = vmFields(v, { adapters, disks, usb, mark, coresHint: 'A client with fewer threads gets as many as it has.', memoryHint: 'A client with less memory gets as much as it can give.' });
  const shared = () => f.get().disks.filter(d => !d.cdrom && d.kind === 'file' && !d.file.includes('{'));
  const d = modal(p?.id ? 'Edit VM profile' : 'New VM profile', form([lead ? h('p', { class: 'lead' }, lead) : null, field('Name', name), ...f.els], async () => {
    const l = shared();
    if (l.length && !await confirmBox('One disk for all clients', h('div', {}, h('p', { style: 'margin-top:0' }, 'These files have no {id} in their name, so all clients share them, and only one client at a time can run this VM:'), h('ul', {}, l.map(x => h('li', { class: 'mono' }, x.file)))), 'Save anyway')) return;
    await api(p?.id ? 'PUT' : 'POST', '/profiles' + (p?.id ? '/' + p.id : ''), { name: name.value, config: f.get() });
    d.close(); toast('VM profile saved'); refresh();
  }, 'Save VM profile', [button('Cancel', () => d.close())]));
  d.classList.add('wide');
  name.focus();
}

function assign(s, p, refresh) {
  const pick = targetPicker(s, { groups: [], clients: p.clients }, c => !!c.inventory), box = diskBox(hasFiles(p.config)), box2 = h('div');
  const d = modal(`Clients with ${p.name}`, form([h('p', { class: 'lead' }, 'The VM appears in the boot menu of each chosen client. Choose there, or for many clients at once on the Clients page, which of them start it.'), pick.el, box2], async () => {
    const ids = pick.clients.map(c => c.id), gone = p.clients.filter(id => !ids.includes(id));
    if (gone.length && !await confirmBox('Take the VM off clients', h('div', {}, h('p', { style: 'margin-top:0' }, `${count(gone.length, 'client')} ${gone.length === 1 ? 'loses' : 'lose'} this VM: ${gone.map(id => s.clients.find(c => c.id === id)?.name || id).join(', ')}.`), box), 'Take off', true)) return;
    await api('PUT', `/profiles/${p.id}/clients`, { clients: ids, disks: !!box?.input.checked });
    d.close(); toast('Clients saved'); refresh();
  }, 'Save', [button('Cancel', () => d.close())]));
}

async function removeProfile(p, refresh) {
  const box = diskBox(hasFiles(p.config));
  if (!await confirmBox(`Delete the VM profile ${p.name}`, h('div', {}, h('p', { style: 'margin-top:0' }, p.clients.length ? `${count(p.clients.length, 'client')} ${p.clients.length === 1 ? 'loses' : 'lose'} this VM and ${p.clients.length === 1 ? 'starts its' : 'start their'} first VM instead.` : 'No client has it.'), p.clients.length ? box : null), 'Delete profile', true)) return;
  try { await api('DELETE', `/profiles/${p.id}${box?.input.checked ? '?disks=1' : ''}`); toast('VM profile deleted'); } catch (e) { toast(e.message, true); }
  refresh();
}

export const profilesPage = {
  open(el, { refresh, swap }) {
    let last = null;
    return {
      update(s) {
        last = s;
        // The page is drawn again only when it looks different, so a button asks for the latest profile.
        const now = ({ id, run }) => () => { const x = last.profiles.find(y => y.id === id); if (x) run(x); };
        const running = p => s.clients.filter(c => c.online && c.status?.vm?.vmId === p.id && c.status.vm.state !== 'stopped').length;
        swap(el, h('p', { class: 'muted', style: 'margin-top:0' }, 'A VM profile is a VM that many clients can have. Each client gets its own copy of the settings, and with {id} in a disk\'s name also a disk of its own. A change here reaches all of them at the VM\'s next start.'),
          panel('VM profiles', table(['Name', 'Hardware', 'Drives', 'Clients', ''], s.profiles.map(p => h('tr', {},
            h('td', {}, h('strong', {}, p.name)),
            h('td', {}, `${count(p.config.cores, 'core')}, ${bytes(p.config.memoryMb * 2 ** 20)}, ${p.config.firmware.toUpperCase()}`),
            h('td', {}, p.config.disks.filter(d => d.kind).map(d => h('div', {}, diskText(s, null, d))), p.shared.length ? h('div', { class: 'fail' }, `All clients share ${p.shared.join(', ')}`) : null),
            h('td', { title: p.clients.map(id => label(s.clients.find(c => c.id === id) || { id, name: '' })).join('\n') }, p.clients.length ? `${p.clients.length}${running(p) ? `, ${running(p)} running` : ''}` : h('span', { class: 'muted' }, 'None')),
            h('td', {}, h('div', { class: 'actions tight' }, button('Clients', now({ id: p.id, run: x => assign(last, x, refresh) }), p.clients.length ? '' : 'primary', { 'data-k': 'pc-' + p.id }), button('Edit', now({ id: p.id, run: x => editProfile(() => last, x, refresh) }), '', { 'data-k': 'pe-' + p.id }),
              button('Copy', now({ id: p.id, run: x => editProfile(() => last, { name: x.name + ' copy', config: x.config }, refresh) })), button('Delete', now({ id: p.id, run: x => removeProfile(x, refresh) }), 'danger'))))), 'No VM profiles yet.'),
          button('Add VM profile', () => editProfile(() => last, null, refresh), 'primary')));
      },
    };
  },
};

// profileNote stands in for the form of a VM that comes from a profile.
export function profileNote(state, c, v, refresh, usb) {
  const disks = diskEditor(c, state, () => {}, refresh, { id: v.id, config: v.config, fixed: true });
  const p = state().profiles.find(x => x.id === v.id);
  return [h('div', { class: 'note' }, h('span', {}, 'This VM comes from a VM profile on the server, so its hardware is changed there, for all clients that have it.'), p ? button('Edit VM profile', () => editProfile(state, p, refresh), 'primary') : null),
    panel('System', h('div', { class: 'in' }, list([['Processor cores', v.config.cores], ['Memory', `${v.config.memoryMb} MB`], ['Firmware', v.config.firmware.toUpperCase()], ['Screen size', nice(v.config.screen)],
      ['Network adapters', v.config.nics.length ? v.config.nics.map(n => h('div', {}, `${c.inventory?.nics.find(x => x.mac === n.adapter)?.name || 'Missing'}, `, h('span', { class: 'mono' }, n.mac))) : 'None']]))), disks.el, usb.el];
}
