// The form for the hardware of a VM, the VMs of a client, and the VM profiles that many clients share.
import { isHost, kindOf, machineOf, machinesOf } from './machines.js';
import { h, api, toast, bytes, button, panel, list, table, field, text, number, select, check, form, modal, confirmBox } from './ui.js';
import { runningVM } from './client.js';
import { diskEditor, diskText } from './disks.js';
import { usbEditor } from './usb.js';
import { targetPicker, label, count } from './groups.js';
import { gpuFields, gpuWarning, gpuText } from './gpu.js';
import { securityFields, securityText, vlanPicker, vlanNote, vlanText } from './security.js';
import { switchPreview } from './switchports.js';

// The same list is in internal/proto.
export const screenSizes = ['640x480', '800x600', '1024x768', '1280x720', '1280x768', '1280x800', '1280x1024', '1366x768', '1440x900', '1400x1050', '1680x1050', '1920x1080', '1920x1200', '2560x1080', '2560x1440', '3440x1440', '3840x2160'];
const nice = s => ({ auto: 'Automatic', full: 'Automatic (full 4K)' })[s] || s.replace('x', ' x ');
export const monitorName = m => [m.name || 'Monitor', m.inches ? `${m.inches} inch` : ''].filter(Boolean).join(', ');

// screenSlider has one stop for each size.
function screenSlider(value) {
  const at = h('output', { class: 'size' }), i = h('input', { type: 'range', min: 0, max: screenSizes.length - 1, step: 1, 'aria-label': 'Screen size', value: Math.max(0, screenSizes.indexOf(value)) });
  const show = () => { at.textContent = nice(screenSizes[i.value]); i.setAttribute('aria-valuetext', at.textContent); };
  i.addEventListener('input', show); show();
  const ticks = h('div', { class: 'ticks', 'aria-hidden': 'true' }, screenSizes.map(() => h('i')));
  return { el: h('div', { class: 'slider' }, h('div', { class: 'track' }, i, ticks), at), get value() { return screenSizes[i.value]; } };
}

// automatic is the size that a VM gets on a client. The same rule is in internal/proto.
function automatic(mode, monitor) {
  let [w, y] = (monitor || '').split('x').map(Number);
  if (!(w >= 640 && y >= 480)) return '1280x1024';
  for (let n = 1; ; n++) { const a = Math.floor(w / n), b = Math.floor(y / n); if (a <= 5120 && b <= 2160 && (mode === 'full' || Math.min(a, b) < 2160)) return `${a}x${b}`; }
}

// screenPicker chooses between a size that follows the monitor and a fixed one. c is the client, if it is for one.
// With profile, the size of the VM profile, that is the first choice.
export function screenPicker(value, c, profile) {
  const fixed = /^\d/.test(value), slide = screenSlider(fixed ? value : profile && /^\d/.test(profile) ? profile : '1280x1024'), now = h('div', { class: 'hint' });
  const mode = select(profile && !value ? 'profile' : fixed ? 'fixed' : value || 'auto', [...(profile ? [['profile', `As in the profile: ${nice(profile)}`]] : []), ['auto', 'Automatic (1920 x 1080 scaled up on 4K)'], ['full', 'Automatic (full 4K)'], ['fixed', 'Fixed size']], { 'aria-label': 'Screen size' });
  const sync = () => {
    slide.el.style.display = mode.value === 'fixed' ? '' : 'none';
    const at = mode.value === 'profile' ? profile : mode.value, m = c?.inventory?.monitors?.[0], set = c?.own?.size;
    now.textContent = at !== 'auto' && at !== 'full' ? '' : isHost(c) ? 'On the server that is 1280 x 1024, because its VMs have no monitor.' : !c ? 'Each client uses the size of its own monitor. Without one, it is the size of the last monitor, or 1280 x 1024.'
      : `On this client that is ${nice(automatic(at, set || c.lastMonitor))}. ${set ? `The size of its monitor is set by hand to ${nice(set)}, under Boot menu.` : m ? `Its monitor: ${monitorName(m)}, ${m.width} x ${m.height}.` : c.lastMonitor ? 'No monitor is connected now, so the last one counts.' : 'The size of its monitor is not known yet.'}`;
  };
  mode.addEventListener('change', sync); sync();
  return { el: h('div', { class: 'screensize' }, mode, slide.el, now), get value() { return { profile: '', fixed: slide.value }[mode.value] ?? mode.value; } };
}

// ownScreen lets one client differ from the screen size of a profile. at is the address of its VM or container.
export function ownScreen(c, at, own, profile, refresh) {
  const size = screenPicker(own, c, profile);
  return panel(`Screen on this ${kindOf(c)}`, h('div', { class: 'in' }, form([field('Screen size', size.el, `Only this ${kindOf(c)} uses what you choose here. It counts from the next start.`)], async () => {
    await api('PUT', `/clients/${c.id}/${at}/screen`, { screen: size.value }); toast('Screen size saved'); refresh();
  })));
}

const nicModels = [['e1000e', 'Intel e1000e'], ['virtio', 'VirtIO (faster, needs driver)']];

// vmFields are the fields for one VM configuration v. o has: adapters, the choices for a
// network adapter; state, which returns the latest state; disks, from diskEditor; usb, from usbEditor; mac, whether that can be set here; and hints.
export function vmFields(v, o) {
  const cores = number(v.cores, { min: 1, max: o.maxCores || 512 }), mem = number(v.memoryMb, { min: 128, max: o.maxMemory || 4194304, step: 1 });
  const fw = select(v.firmware, [['bios', 'BIOS'], ['uefi', 'UEFI']]), size = screenPicker(v.screen, o.client);
  const local = check('Clock in local time (for Windows)', v.localTime);
  const nics = h('div'), rows = () => [...nics.children], vlans = vlanNote(rows), sec = securityFields(v, fw, o.client), gpu = gpuFields(v, fw, o.client, o.mark);
  const nicRow = n => {
    const known = o.adapters.some(a => a[0] === n.adapter), mac = o.mac ? text(n.mac, { placeholder: 'Automatic MAC address', 'aria-label': 'MAC address', class: 'mono' }) : null;
    const on = select(n.adapter, known ? o.adapters : [...o.adapters, [n.adapter, `Missing: ${n.adapter}`]], { class: 'wide', 'aria-label': 'Connected to' }), model = select(n.model, nicModels, { 'aria-label': 'Model' });
    const vlan = vlanPicker(o.state(), n.vlan, n.switch, () => o.client && on.value, () => vlans.draw()), row = h('div', { class: 'line' }, on, model, vlan.els, mac, button('Remove', () => { row.remove(); vlans.draw(); o.mark(); }, 'danger'));
    row.vlan = vlan; on.addEventListener('change', vlan.sync);
    row.read = () => ({ adapter: on.value, model: model.value, mac: mac?.value || '', vlan: vlan.value, switch: vlan.follow });
    nics.append(row);
  };
  v.nics.forEach(nicRow); vlans.draw();
  return {
    els: [
      panel('System', h('div', { class: 'in' }, field('Processor cores', cores, o.coresHint), field('Memory (MB)', mem, o.memoryHint), field('Firmware', fw, 'Use the type that the installed system expects. Newer systems use UEFI.'), field('Options', local))),
      panel('Security', h('div', { class: 'in' }, sec.els)),
      panel('Screen', h('div', { class: 'in' }, field('Screen size', size.el, [h('div', {}, isHost(o.client) ? 'For the console, which scales the picture to fit. A new size is used from the VM\'s next start, a restart inside the VM is not enough. The system in the VM can still choose another size.' : 'For the console and the client\'s own monitor. Both scale the picture to fit. With several monitors, the largest one counts. A new size is used from the VM\'s next start, a restart inside the VM is not enough. The system in the VM can still choose another size.'), o.inUse]))),
      gpu.el, o.disks.el, o.identity, o.usb.el,
      panel('Network adapters', h('div', { class: 'in' }, nics, vlans.el, button('Add network adapter', () => { nicRow({ adapter: o.adapters[0][0], model: 'e1000e', mac: '' }); o.mark(); }), h('div', { class: 'hint' }, 'A new VLAN is used at once, also while the VM runs. Other changes count from its next start.')))],
    get: () => ({ uuid: v.uuid, cores: Number(cores.value), memoryMb: Number(mem.value), firmware: fw.value, autoStart: v.autoStart, localTime: local.input.checked, ...sec.get(), gpu: gpu.get(), screen: size.value, disks: o.disks.get(), usb: o.usb.get(), nics: rows().map(r => r.read()) }),
  };
}

// ---- the VMs of one client ----

export const diskBox = files => files ? check('Also delete its disk files on the storages and its copies of root images. This can\'t be undone.', false) : null;
const hasFiles = v => v.disks.some(d => (d.kind === 'file' || d.kind === 'clone') && !d.cdrom);

export async function deleteVM(c, v, refresh, done) {
  const box = diskBox(hasFiles(v.config));
  if (!await confirmBox(v.profile ? `Take ${v.name} off this ${kindOf(c)}` : `Delete the VM ${v.name}`, h('div', {}, h('p', { style: 'margin-top:0' }, v.profile ? 'The VM profile itself and the others that have it stay as they are.' : 'Its hardware settings are deleted. Whole drives are not touched.'), box), v.profile ? 'Take off' : 'Delete VM', true)) return;
  try { await api('DELETE', `/clients/${c.id}/vms/${v.id}${box?.input.checked ? '?disks=1' : ''}`); toast(v.profile ? `Taken off this ${kindOf(c)}` : 'VM deleted'); done(''); } catch (e) { toast(e.message, true); }
  refresh();
}

// ---- VM profiles ----

export const adapters = [['boot', 'The client network'], ['other', 'Another adapter, if the client has one']];
const fresh = { cores: 4, memoryMb: 4096, firmware: 'uefi', screen: 'auto', localTime: false, autoStart: false, disks: [{ id: 'cd0', cdrom: true }], nics: [{ adapter: 'boot', model: 'e1000e' }] };

// profileFrom makes a VM of a client fit for others. Its own drives stay out.
export function profileFrom(c, v) {
  const x = structuredClone(v.config), left = x.disks.filter(d => d.kind === 'drive' || d.kind === 'local').length;
  x.disks = x.disks.filter(d => d.kind !== 'drive' && d.kind !== 'local');
  x.nics = x.nics.map(n => ({ adapter: n.adapter === c.bootMac ? 'boot' : 'other', model: n.model, vlan: n.vlan, switch: n.switch }));
  return { profile: { name: v.name + ' profile', config: x }, left };
}

// editProfile opens a profile, or a new one. state returns the latest state.
export function editProfile(state, p, refresh, lead) {
  const v = structuredClone(p?.config || fresh), name = text(p?.name, { required: true, maxlength: 40, placeholder: 'Classroom PC' });
  const slug = () => (name.value.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '') || 'vm');
  const mark = () => {};
  const usb = usbEditor(null, state, mark, { config: v });
  const disks = diskEditor(null, state, mark, refresh, { config: v, usb, fileName: n => `vm/${slug()}-{id}-disk${n}.qcow2` });
  const f = vmFields(v, { adapters, state, disks, usb, mark, coresHint: 'A client with fewer threads gets as many as it has.', memoryHint: 'A client with less memory gets as much as it can give.' });
  const shared = () => f.get().disks.filter(d => !d.cdrom && d.kind === 'file' && !d.file.includes('{'));
  const d = modal(p?.id ? 'Edit VM profile' : 'New VM profile', form([lead ? h('p', { class: 'lead' }, lead) : null, field('Name', name), ...f.els], async () => {
    if (!await gpuWarning(null, p?.config, f.get())) return;
    const l = shared();
    if (l.length && !await confirmBox('One disk for all clients', h('div', {}, h('p', { style: 'margin-top:0' }, 'These files have no {id} in their name, so all clients share them, and only one client at a time can run this VM:'), h('ul', {}, l.map(x => h('li', { class: 'mono' }, x.file)))), 'Save anyway')) return;
    const config = f.get(), after = p?.id ? await switchPreview(state(), v.nics, { profile: true, kind: 'vm', id: p.id, nics: config.nics }) : async () => {};
    if (!after) return;
    await api(p?.id ? 'PUT' : 'POST', '/profiles' + (p?.id ? '/' + p.id : ''), { name: name.value, config });
    await after();
    d.close(); toast('VM profile saved'); refresh();
  }, 'Save VM profile', [button('Cancel', () => d.close())]));
  d.classList.add('wide');
  name.focus();
}

function assign(s, p, refresh) {
  const pick = targetPicker(s, { groups: [], clients: p.clients }, c => !!c.inventory), box = diskBox(hasFiles(p.config)), box2 = h('div');
  const d = modal(`Clients with ${p.name}`, form([h('p', { class: 'lead' }, p.clients.includes(-1) ? 'This server has the VM too. Take it off there on its own page, under VMs on this server. ' : '', 'The VM appears in the boot menu of each chosen client. Choose in the Options of the VM, or for many clients at once on the Clients page, which of them start it.'), pick.el, box2], async () => {
    const ids = [...pick.clients.map(c => c.id), ...p.clients.filter(id => id === -1)], gone = p.clients.filter(id => !ids.includes(id));
    if (gone.length && !await confirmBox('Take the VM off clients', h('div', {}, h('p', { style: 'margin-top:0' }, `${count(gone.length, 'client')} ${gone.length === 1 ? 'loses' : 'lose'} this VM: ${gone.map(id => s.clients.find(c => c.id === id)?.name || id).join(', ')}.`), box), 'Take off', true)) return;
    await api('PUT', `/profiles/${p.id}/clients`, { clients: ids, disks: !!box?.input.checked });
    d.close(); toast('Clients saved'); refresh();
  }, 'Save', [button('Cancel', () => d.close())]));
}

async function removeProfile(p, refresh) {
  const box = diskBox(hasFiles(p.config));
  if (!await confirmBox(`Delete the VM profile ${p.name}`, h('div', {}, h('p', { style: 'margin-top:0' }, p.clients.length ? `${count(p.clients.length, 'client')} ${p.clients.length === 1 ? 'loses' : 'lose'} this VM.` : 'No client has it.'), p.clients.length ? box : null), 'Delete profile', true)) return;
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
        const running = p => machinesOf(s).filter(c => runningVM(c, p.id)).length;
        swap(el, h('p', { class: 'muted', style: 'margin-top:0' }, 'A VM profile is a VM that many clients can have. Each client gets its own copy of the settings, and with {id} in a disk\'s name also a disk of its own. A change here reaches all of them at the VM\'s next start.'),
          panel('VM profiles', table(['Name', 'Hardware', 'Drives', 'Clients', ''], s.profiles.map(p => h('tr', {},
            h('td', {}, h('strong', {}, p.name)),
            h('td', {}, `${count(p.config.cores, 'core')}, ${bytes(p.config.memoryMb * 2 ** 20)}, ${p.config.firmware.toUpperCase()}`),
            h('td', {}, p.config.disks.filter(d => d.kind).map(d => h('div', {}, diskText(s, null, d))), p.shared.length ? h('div', { class: 'fail' }, `All clients share ${p.shared.join(', ')}`) : null),
            h('td', { title: p.clients.map(id => label(machineOf(s, id) || { id, name: '' })).join('\n') }, p.clients.length ? `${p.clients.length}${running(p) ? `, ${running(p)} running` : ''}` : h('span', { class: 'muted' }, 'None')),
            h('td', {}, h('div', { class: 'actions tight' }, button('Clients', now({ id: p.id, run: x => assign(last, x, refresh) }), p.clients.length ? '' : 'primary', { 'data-k': 'pc-' + p.id }), button('Edit', now({ id: p.id, run: x => editProfile(() => last, x, refresh) }), '', { 'data-k': 'pe-' + p.id }),
              button('Copy', now({ id: p.id, run: x => editProfile(() => last, { name: x.name + ' copy', config: x.config }, refresh) })), button('Delete', now({ id: p.id, run: x => removeProfile(x, refresh) }), 'danger'))))), 'No VM profiles yet.'),
          button('Add VM profile', () => editProfile(() => last, null, refresh), 'primary')));
      },
    };
  },
};

// profileNote stands in for the form of a VM that comes from a profile or belongs to another client.
export function profileNote(state, c, v, refresh, usb) {
  const disks = diskEditor(c, state, () => {}, refresh, { id: v.id, config: v.config, fixed: true });
  const p = !v.home && state().profiles.find(x => x.id === v.id);
  return [v.home ? null : h('div', { class: 'note' }, h('span', {}, 'This VM comes from a VM profile on the server, so its hardware is changed there, for all clients that have it.'), p ? button('Edit VM profile', () => editProfile(state, p, refresh), 'primary') : null),
    panel('System', h('div', { class: 'in' }, list([['Processor cores', v.config.cores], ['Memory', `${v.config.memoryMb} MB`], ['Firmware', v.config.firmware.toUpperCase()], ['Security', securityText(v.config)], v.config.gpu && ['Graphics card', gpuText(c, v.config.gpu)],
      ['Network adapters', v.config.nics.length ? v.config.nics.map(n => h('div', {}, `${c.inventory?.nics.find(x => x.mac === n.adapter)?.name || 'Missing'}, `, h('span', { class: 'mono' }, n.mac), n.vlan ? `, ${vlanText(state(), n.vlan)}` : '')) : 'None']].filter(Boolean)))), p ? ownScreen(c, `vms/${v.id}`, v.ownScreen, p.config.screen || '1280x1024', refresh) : null, disks.el, usb.el].filter(Boolean);
}
