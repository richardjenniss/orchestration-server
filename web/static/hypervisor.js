// The Hypervisor page of a client, and the pages of each VM: summary, console, hardware, boot menu, options and backup.
import { isHost, kindOf, pcOf, nameIn, nicsFor, newVMLink, machineOf } from './machines.js';
import { h, api, toast, sentence, bytes, speed, pct, duration, button, panel, list, table, meter, field, text, number, select, check, form, modal, confirmBox } from './ui.js';
import { chart } from './chart.js';
import { vmDrivesPanel } from './drives.js';
import { vmOf, runningVM, runningVMs, startVM, notes, lastHour, nameOfVM } from './client.js';
import { virtioKnown, virtioWarning } from './drivers.js';
import { consoleTab, consoleSettings, consolePreview } from './console.js';
import { ctRunning, ctNames } from './containers.js';
import { sendClients, vmMachine } from './glpi.js';
import { diskEditor, discDialog, localParts, diskKind, diskText, storageIdentity } from './disks.js';
import { usbEditor } from './usb.js';
import { readyImages, cloneFields } from './images.js';
import { count } from './groups.js';
import { securityFields, securityText, tpmWarning, wantsTPM, vlanPicker, vlanNote, vlanText, silentNote } from './security.js';
import { gpuText, gpuWarning } from './gpu.js';
import { switchPreview, switchNotes, switchText } from './switchports.js';
import { vmBootPage } from './vmboot.js';
import { awayNote, placeText } from './vmaway.js';
import { terminalBusy } from './terminals.js';
import { vmFields, screenPicker, deleteVM, profileFrom, editProfile, profileNote } from './vms.js';

// The VM that was the only one of a client once has an empty ID.
export const vmAddress = v => 'vm/' + (v.id || 'first');
// A remote terminal takes the place of the VM.
export const localVM = c => c.terminal ? undefined : c.vms.find(v => v.local);

const goTo = (c, to) => { location.hash = to === 'new-vm' ? newVMLink(c) : `client/${c.id}/${to}`; };
const hardwareText = v => `${count(v.cores, 'core')}, ${bytes(v.memoryMb * 2 ** 20)}, ${v.firmware.toUpperCase()}`;
const vmState = (c, v) => { const r = runningVM(c, v.id); return r ? { running: 'Running', paused: 'Paused' }[r.state] : v.away ? placeText(v) : v.moves ? 'Being copied here' : vmOf(c) ? 'Stopped' : c.online || isHost(c) ? 'Not available now' : 'Client is offline'; };
const stateCell = (c, v) => h('span', { class: 'st' }, h('span', { class: 'dot ' + ({ running: 'run', paused: 'pause' }[runningVM(c, v.id)?.state] || '') }), vmState(c, v));
const attempt = async (f, refresh) => { try { await f(); } catch (e) { toast(e.message, true); } refresh(); };

const vmOptions = (c, v, body, done, refresh) => attempt(async () => { await api('PUT', `/clients/${c.id}/vm-options`, { vm: v.id, ...body }); toast(done); }, refresh);

// displayLocally puts a VM on the PC's own monitor, or takes it away. Only one can be there.
export async function displayLocally(c, v, on, refresh) {
  const now = localVM(c), r = c.desktops.find(x => x.id === c.terminal);
  if (on && r && !await confirmBox(`Display ${v.name} locally`, `The remote terminal ${r.name} is displayed on the monitor of ${c.name} now. ${v.name} takes its place${terminalBusy(c) ? ', and the remote terminal is disconnected. Programs on the other computer keep running' : ''}.`, `Display ${v.name}`)) return;
  if (on && now && now !== v && !await confirmBox(`Display ${v.name} locally`, `${now.name} is displayed on the monitor of ${c.name} now, and only one VM can be. ${now.name} keeps running, but the monitor, keyboard, mouse and sound there then belong to ${v.name}.`, `Display ${v.name}`)) return;
  await vmOptions(c, v, { local: on }, on ? `${v.name} is displayed locally` : `The monitor of ${c.name} shows our status screen`, refresh);
}
// startWithPC sets whether a VM starts with the PC. Where one VM runs at a time, only one can.
export async function startWithPC(c, v, on, refresh) {
  const now = c.vms.find(x => x.config.autoStart && x !== v);
  if (on && now && !c.several && !await confirmBox(`Start ${v.name} with the PC`, `${now.name} starts with the PC now. This client runs one VM at a time, so ${v.name} then starts in its place. To start both, turn on several VMs at the same time on the Hypervisor page.`, `Start ${v.name}`)) return;
  await vmOptions(c, v, { autoStart: on }, on ? `${v.name} starts with the ${pcOf(c)}` : `${v.name} waits until somebody starts it`, refresh);
}
// bootsNote says when Start with the PC has no effect now.
const bootsNote = c => isHost(c) || c.orchestration === 'qemu-hypervisor' ? null : `It counts when the PC boots the QEMU hypervisor. At every start it boots ${c.boot.name} now.`;

const setSeveral = (c, on, done, refresh) => attempt(async () => { await api('PUT', `/clients/${c.id}/several`, { on }); toast(done); }, refresh);

// memoryUse compares the memory of the VMs that start together with what the client has.
function memoryUse(c) {
  const mine = c.vms.filter(v => v.config.autoStart || runningVM(c, v.id)), want = mine.reduce((n, v) => n + v.config.memoryMb, 0);
  return want > c.maxMemoryMb ? h('div', { class: 'note warn' }, h('span', {}, `${mine.map(v => v.name).join(' and ')} want ${bytes(want * MB)} together, and this ${kindOf(c)} has ${bytes(c.maxMemoryMb * MB)} for VMs. Those that don't fit are not started by themselves. Give them less memory on their Hardware pages.`)) : null;
}

// ---- all VMs of the client ----

export const hypervisorPage = {
  open(el, { refresh, swap }) {
    let client = null, state = null;
    // The page is drawn again only when it looks different, so a button asks for the latest client.
    const withVM = (id, f) => e => { const v = client.vms.find(x => x.id === id); if (v) f(v, e); };
    const addProfile = id => () => attempt(async () => {
      const p = state.profiles.find(x => x.id === id);
      await api('PUT', `/profiles/${id}/clients`, { clients: [...p.clients, client.id], disks: false }); toast(`${p.name} added to this ${kindOf(client)}`);
    }, refresh);
    return {
      update(s, c) {
        client = c; state = s;
        if (!c.inventory) { swap(el, h('div', { class: 'note' }, 'VMs become available after the client\'s first start.')); return; }
        const several = check('Run several VMs at the same time', c.several, { 'data-k': 'several', 'data-on': c.several ? 1 : null, onchange: e => { const on = e.target.checked; e.target.checked = !on; setSeveral(client, on, on ? 'Several VMs can run at the same time now' : 'One VM runs at a time now', refresh); } });
        const free = s.profiles.filter(p => !p.clients.includes(c.id));
        // A tick that changes only when the server has saved it.
        const tick = (v, k, on, label, f, off) => h('input', { type: 'checkbox', checked: on, 'data-on': on ? 1 : null, disabled: off, 'aria-label': label, 'data-k': `${k}-${v.id}`, onchange: withVM(v.id, (x, e) => { const to = e.target.checked; e.target.checked = !to; f(client, x, to, refresh); }) });
        const host = isHost(c);
        swap(el, notes(c, refresh), host && c.vmProblem && !c.vms.length ? h('div', { class: 'note' }, h('span', {}, `This server can't run VMs now: ${sentence(c.vmProblem)}`)) : null,
          panel('Virtual machines', table(['Name', 'State', 'Hardware', 'Drives', ...(host ? [] : ['Display locally']), `Start with the ${pcOf(c)}`, ''], c.vms.map(v => h('tr', {},
            h('td', {}, h('a', { href: `#client/${c.id}/${vmAddress(v)}/summary` }, v.name), h('div', { class: 'muted' }, [v.profile ? 'From a VM profile' : '', v.home ? placeText(v) : ''].filter(Boolean).join(', '))),
            h('td', {}, stateCell(c, v)), h('td', {}, hardwareText(v.config)), h('td', {}, v.config.disks.filter(d => d.kind).map(d => h('div', {}, v.diskNames[d.id] || diskText(s, c, d)))),
            host ? null : h('td', {}, tick(v, 'local', v === localVM(c), `Display ${v.name} locally`, displayLocally, !!v.away)), h('td', {}, tick(v, 'auto', v.config.autoStart, `Start ${v.name} with the ${pcOf(c)}`, startWithPC, !!v.home || !!v.away)),
            h('td', {}, h('div', { class: 'actions tight' }, button('Console', () => goTo(client, `${vmAddress(v)}/console`), '', { 'data-k': 'con-' + v.id }), button('Options', () => goTo(client, `${vmAddress(v)}/settings`), '', { 'data-k': 'set-' + v.id }),
              !v.home && !v.away ? button(v.profile ? `Take off this ${kindOf(c)}` : 'Delete', withVM(v.id, x => deleteVM(client, x, refresh, () => {})), 'danger', { 'data-k': 'del-' + v.id }) : null)))), `This ${kindOf(c)} has no VM yet.`),
          button('Deploy new VM', () => goTo(client, 'new-vm'), 'primary', { 'data-k': 'new-vm', disabled: !!c.vmProblem, title: c.vmProblem && sentence(c.vmProblem) })),
          host ? [h('p', { class: 'muted' }, 'They run on the server itself, and go on while its web interface restarts. Their screens are in the console of this web interface, not on the server\'s own monitor. A restart of the server shuts them down first.'), reservePanel(s, refresh), memoryUse(c)] : [
          h('p', { class: 'muted' }, [c.terminal ? `The PC\'s own monitor shows the remote terminal ${c.desktops.find(x => x.id === c.terminal)?.name || ''}, and the VMs run in the background.` : 'One VM can be displayed on the PC\'s own monitor, with the keyboard and mouse there. Without one, the monitor shows our status screen. It can show a remote terminal too.', c.vms.some(v => v.config.autoStart) ? bootsNote(c) : ''].filter(Boolean).join(' ')),
          panel('At the same time', h('div', { class: 'in' }, several, h('div', { class: 'hint in-check' }, c.several ? 'Each running VM needs its own memory, and a drive of the client belongs to one running VM. VMs that run already are not stopped when you turn this off.' : 'Off: this client runs one VM at a time, so only one can start with the PC.'))),
          c.several ? memoryUse(c) : null],
          panel(`VM profiles for this ${kindOf(c)}`, table(['Name', 'Hardware', ''], s.profiles.map(p => h('tr', {}, h('td', {}, p.name), h('td', {}, hardwareText(p.config)),
            h('td', { class: 'num' }, free.includes(p) ? button(`Add to this ${kindOf(c)}`, addProfile(p.id), '', { 'data-k': 'padd-' + p.id, disabled: !!c.vmProblem }) : `On this ${kindOf(c)}`))), 'There are no VM profiles yet. They are VMs that many clients can have.'), button('Manage', () => { location.hash = 'server/profiles'; }, '', { 'data-k': 'profiles' })),
          host ? null : panel('Containers', h('div', { class: 'in' }, c.containers.length ? `${count(c.containers.length, 'container')}, ${ctRunning(c).length ? `running: ${ctNames(c)}` : 'none of them is running'}.` : 'This client has no Linux containers yet.'), button('Show', () => goTo(client, 'containers'), '', { 'data-k': 'cts' })));
      },
    };
  },
};

// reservePanel shows who has the memory of the server, and sets how much VMs leave for the server itself.
function reservePanel(s, refresh) {
  const m = s.host.vms, total = Math.round(s.host.memTotal / MB), own = runningVMs(s.host.own).reduce((n, v) => n + (v.config?.memoryMb || 0), 0), size = n => bytes(n * MB);
  return panel('Memory', h('div', { class: 'in' }, list([['This server has', size(total)], ['Kept for the server itself', `${size(m.ownMb)}${m.keepMb ? ', set by hand' : ''}`], ['Kept for its services', m.servicesMb ? size(m.servicesMb) : 'None yet'], ['For its VMs', `${size(m.roomMb)}, ${size(own)} in use by VMs that run`]]),
    h('p', { class: 'hint', style: 'margin:8px 0 0' }, 'A VM that does not fit into its part is not started. So the server, DHCP, DNS and the services always have enough.')),
  button('Change', () => {
    const auto = check('Automatic', !m.keepMb), mb = number(m.ownMb, { min: 1024, max: total, step: 256 }), sync = () => { mb.disabled = auto.input.checked; };
    auto.input.addEventListener('change', sync); sync();
    const d = modal('Memory for the server itself', form([field('Amount', auto, 'An eighth of the memory, at least 2 GB and at most 4 GB.'), field('Memory (MB)', mb, 'For the web interface, boot files, storages and backups. What its services get comes on top.')], async () => {
      await api('PUT', '/server/reserve', { keepMb: auto.input.checked ? 0 : Number(mb.value) }); d.close(); toast('Memory for the server saved'); refresh();
    }, 'Save', [button('Cancel', () => d.close())]));
  }, '', { 'data-k': 'reserve' }));
}

// ---- a new VM ----

const GB = 2 ** 30, MB = 2 ** 20;
const sources = [['iso', 'An ISO file, to install a system'], ['image', 'A root image: the VM gets its own copy of it'], ['profile', 'A VM profile'], ['copy', 'A copy of a VM that is here already, with the same drives'], ['none', 'Nothing yet: only the hardware']];

// newVMForm asks for the hardware of a VM and for what to install on it. state returns the latest state.
// With deploy, an installation of os asks for a VM with an empty drive, and deploy gets its ID.
export function newVMForm(state, c, refresh, { deploy, os } = {}) {
  const s = state(), inv = c.inventory, images = readyImages(s), free = s.profiles.filter(p => !p.clients.includes(c.id));
  const stores = s.storages.filter(t => t.live.online && t.use !== 'backups'), parts = isHost(c) ? [] : localParts(inv), drives = inv.disks.filter(d => !d.bootDrive);
  const newFile = v => stores.some(t => t.id === v) ? { kind: 'file', storage: v } : parts.some(p => p[0] === v) ? { kind: 'local', path: v } : null;
  const possible = deploy ? [['drive', '']] : sources.filter(([k]) => ({ image: images.length, profile: free.length, copy: c.vms.length }[k] ?? true));
  const name = text('', { required: true, maxlength: 40, placeholder: os || 'Linux' }), from = select('iso', possible);
  const cores = number(Math.min(4, inv.threads || 1), { min: 1, max: inv.threads || 1 }), mem = number(Math.min(4096, c.goodMemoryMb), { min: 128, max: c.maxMemoryMb });
  const fw = select('uefi', [['uefi', 'UEFI'], ['bios', 'BIOS']]), clock = check('Clock in local time (for Windows)', os === 'Windows'), size = screenPicker('auto', c), sec = securityFields(os === 'Windows' ? { tpm: 'virtual', secureBoot: true } : {}, fw, c);
  const nic = select(c.bootMac, [['', 'None'], ...nicsFor(s, c)]);
  const vlan = vlanPicker(s, 0, '', () => nic.value, () => vlans.draw()), vlans = vlanNote(() => [{ vlan }]);
  nic.addEventListener('change', vlan.sync);

  let disc = null;
  const have = h('span', { class: 'muted' }, 'None chosen');
  const iso = h('div', { class: 'line' }, have, button('Choose ISO', async () => { const d = await discDialog(state(), c, 'Choose an ISO file'); if (d) { disc = d; have.textContent = d.file; have.className = ''; if (wantsTPM(d.file) && fw.value === 'uefi') sec.set({ tpm: 'virtual', secureBoot: true }, 'Turned on, because this looks like a Windows that needs it.'); }  }));
  const place = select(stores[0]?.id || parts[0]?.[0] || '', [...stores.map(t => [t.id, `New disk on ${t.name}, ${bytes(t.live.free)} free`]), ...parts.map(([p, n]) => [p, `New disk on this client: ${n}`]), ...drives.map(d => [d.path, `Whole drive of this ${kindOf(c)}: ${d.name}, ${d.model || 'drive'}, ${bytes(d.sizeBytes)}`]), ...(deploy ? [] : [['', 'No drive']])]);
  const gb = number(64, { min: 1, max: 65536 }), sizeRow = field('Size in GB', gb, 'The file starts small and grows as it fills.');
  const clone = cloneFields(s), prof = select(free[0]?.id, free.map(p => [p.id, p.name])), same = check('Keep it like the profile: changes to the profile count here too', true);
  const old = select(c.vms[0]?.id, c.vms.map(v => [v.id, v.name])), save = check('Also save it as a VM profile, for other clients', false), start = check('Start it now', true), shows = check('Display locally', !isHost(c) && !localVM(c) && !c.terminal);
  const drive = [field('Drive', place), sizeRow];
  const rows = { iso: [field('ISO file', iso), deploy ? null : drive], drive: deploy ? drive : [], image: clone.els, profile: [field('VM profile', prof), field('Hardware', same)], copy: [field('VM', old, 'Both use the same drives, so only one of them can run at a time.')], none: [] };
  const groups = Object.fromEntries(Object.entries(rows).map(([k, l]) => [k, h('div', {}, l)]));
  const hardware = h('div', {}, field('Processor cores', cores, `This ${kindOf(c)} has ${inv.threads} threads.`), field('Memory (MB)', mem, `Up to ${c.goodMemoryMb} MB for all VMs that run at the same time. The rest is for ${isHost(c) ? 'the server and its services' : 'the client\'s own Linux'}.`), field('Firmware', fw, 'Newer systems use UEFI.'), ...sec.els, field('Options', clock), field('Screen size', size.el), field('Network adapter', h('div', { class: 'line' }, nic, vlan.els), isHost(c) ? 'The shared one is in the client network. Another adapter belongs to the VM alone.' : null), vlans.el);
  const note = h('p', { class: 'muted', style: 'margin-top:0' }), startNote = h('div', { class: 'hint in-check' });

  const chosenProfile = () => state().profiles.find(p => p.id === prof.value);
  const fill = x => { cores.value = Math.min(x.cores || 4, inv.threads || 1); mem.value = Math.min(x.memoryMb || 4096, c.goodMemoryMb); fw.value = x.firmware || 'uefi'; clock.input.checked = !!x.localTime; sec.set(x); };
  const follows = () => from.value === 'profile' && same.input.checked;
  const sync = () => {
    const k = from.value;
    for (const [g, e] of Object.entries(groups)) e.style.display = g === k ? '' : 'none';
    const given = follows() || k === 'copy', x = k === 'copy' ? c.vms.find(v => v.id === old.value)?.config : chosenProfile()?.config;
    hardware.style.display = given ? 'none' : '';
    note.textContent = given && x ? `${hardwareText(x)}. It comes from ${k === 'copy' ? 'that VM, and you can change it afterwards' : 'the profile'}.` : 'More drives, adapters and USB devices can be added later on its Hardware page.';
    name.disabled = follows(); name.required = !follows();
    if (follows()) name.value = chosenProfile()?.name || '';
    sizeRow.style.display = newFile(place.value) ? '' : 'none';
    save.parentElement.style.display = k === 'copy' || follows() ? 'none' : '';
    const now = machineOf(state(), c.id) || c, other = !now.several && runningVMs(now)[0], can = vmOf(now) && !now.vmProblem && !other && k !== 'none' && k !== 'copy';
    start.parentElement.style.display = deploy || k === 'none' || k === 'copy' ? 'none' : '';
    start.input.disabled = !can;
    if (!can) start.input.checked = false;
    startNote.textContent = can || deploy ? '' : other ? `${nameOfVM(now, other.vmId || '')} runs now. Turn on several VMs at the same time on the Hypervisor page to run both.` : c.vmProblem ? sentence(c.vmProblem) : 'The client has to run the QEMU hypervisor for that.';
  };
  from.addEventListener('change', () => { if (from.value === 'image') fill(clone.version()); if (from.value === 'profile') fill(chosenProfile().config); start.input.checked = true; sync(); });
  clone.image.addEventListener('change', () => fill(clone.version()));
  prof.addEventListener('change', () => { fill(chosenProfile().config); sync(); });
  for (const e of [same, old, place]) e.addEventListener('change', sync);

  const slug = () => name.value.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '') || 'vm';
  const config = () => {
    const disks = [], k = from.value, p = chosenProfile()?.config;
    if (k === 'iso' || k === 'drive') {
      if (k === 'iso' && !disc) throw new Error('choose an ISO file first');
      if (newFile(place.value)) disks.push({ ...newFile(place.value), bus: os === 'Linux' ? 'virtio' : 'sata', file: `vm/${save.input.checked ? '{id}' : '{client}'}-${slug()}-${Date.now().toString(36)}.qcow2`, format: 'qcow2', bytes: Number(gb.value) * GB });
      else if (place.value) disks.push({ kind: 'drive', bus: 'sata', path: place.value });
      else if (deploy) throw new Error('add a storage on the server first, for the drive of the VM');
      disks.push({ cdrom: true, ...disc });
    }
    if (k === 'image') disks.push({ ...clone.get(), bus: clone.version().bus || 'sata' });
    if (k === 'profile') disks.push(...structuredClone(p.disks).map(({ id, ...d }) => d));
    return { cores: Number(cores.value), memoryMb: Number(mem.value), firmware: fw.value, localTime: clock.input.checked, ...sec.get(), screen: size.value, disks, usb: k === 'profile' ? p.usb : undefined, gpu: k === 'profile' && !isHost(c) && fw.value === 'uefi' ? p.gpu : undefined,
      nics: nic.value ? [{ adapter: nic.value, model: k === 'profile' && p.nics[0]?.model || 'e1000e', vlan: vlan.value, switch: vlan.follow }] : [] };
  };
  const f = form([
    panel(deploy ? 'VM' : 'What to deploy', h('div', { class: 'in' }, field('Name', name), deploy ? null : field('Start with', from), Object.values(groups))),
    panel('Hardware', h('div', { class: 'in' }, note, hardware)),
    panel('Afterwards', h('div', { class: 'in' }, field('Options', h('div', {}, h('div', {}, start, startNote), deploy || isHost(c) || localVM(c) || c.terminal ? null : h('div', {}, shows, h('div', { class: 'hint in-check' }, 'On the PC\'s own monitor, with the keyboard and mouse there. No VM is displayed there yet.')), h('div', {}, save)))))], async () => {
    const k = from.value, wants = start.input.checked && k !== 'none' && k !== 'copy';
    let id, after = async () => {};
    const give = async p => { await api('PUT', `/profiles/${p.id}/clients`, { clients: [...p.clients, c.id], disks: false }); return p.id; };
    if (follows()) id = await give(chosenProfile());
    else if (k === 'copy') id = (await api('POST', `/clients/${c.id}/vms`, { name: name.value, from: old.value })).id;
    else {
      const x = config(), whole = x.disks.find(d => d.kind === 'drive');
      if (whole && !await confirmBox('Attach a local drive', `The VM will be able to change or erase everything on ${drives.find(d => d.path === whole.path)?.model || whole.path}.`, 'Attach')) return;
      after = await switchPreview(state(), [], { client: c.id, kind: 'vm', id: '', new: true, nics: x.nics });
      if (!after) return;
      if (save.input.checked) {
        if (x.disks.some(d => d.kind === 'drive' || d.kind === 'local')) throw new Error('a VM profile can\'t use the drives of one machine. Choose a disk and an ISO file on a storage, or don\'t save it as a profile');
        x.nics = x.nics.map(n => ({ ...n, adapter: n.adapter === c.bootMac ? 'boot' : 'other' }));
        const made = await api('POST', '/profiles', { name: name.value, config: x });
        try { id = await give({ id: made.id, clients: [] }); } catch (e) { await api('DELETE', `/profiles/${made.id}`).catch(() => {}); throw e; }
      } else id = (await api('POST', `/clients/${c.id}/vms`, { name: name.value, config: x })).id;
    }
    await after();
    delete f.dataset.dirty;
    if (deploy) return deploy(id);
    if (shows.input.checked && !localVM(c) && !c.terminal) await api('PUT', `/clients/${c.id}/vm-options`, { vm: id, local: true });
    toast('VM added');
    if (wants) await startVM(c, id, refresh); else await refresh();
    goTo(c, `${vmAddress({ id })}${wants ? '' : k === 'none' ? '/hardware' : '/summary'}`);
  }, deploy ? 'Save VM' : 'Deploy VM');
  sync();
  return f;
}

export const newVMPage = {
  open(el, { refresh }) {
    let shown = '', state = null;
    return {
      update(s, c) {
        state = s;
        const key = JSON.stringify([c.vmProblem, c.vms.map(v => [v.id, v.name]), !!c.inventory, c.several, !!vmOf(c), runningVMs(c).map(v => v.vmId), s.profiles.map(p => [p.id, p.name, p.clients]), readyImages(s).map(x => x.name), s.storages.map(t => [t.id, t.live.online])]);
        if (key === shown || (shown && el.querySelector('form')?.dataset.dirty)) return;
        shown = key;
        if (!c.inventory || c.vmProblem) { el.replaceChildren(h('div', { class: 'note' }, h('span', {}, c.vmProblem ? `This server can't run VMs now: ${sentence(c.vmProblem)}` : 'VMs become available after the client\'s first start.'))); return; }
        const f = newVMForm(() => state, c, refresh);
        f.addEventListener('input', () => { f.dataset.dirty = 1; });
        f.addEventListener('click', () => { f.dataset.dirty = 1; });
        el.replaceChildren(h('div', { class: 'sechead first' }, h('h2', { class: 'sec' }, 'Deploy new VM')), h('p', { class: 'lead' }, 'Each VM has its own hardware, its own pages and its own line in the menu at the left.'), f);
      },
    };
  },
};

// ---- one VM ----

// vmPage opens a page for the VM in its address. update gets the VM as its third argument.
const vmPage = page => ({
  ...page,
  open(el, ctx) {
    let state = null;
    const note = h('div'), body = h('div'), p = page.open(body, ctx);
    el.append(note, body);
    return { ...p, update(s, c) { const v = c.vms.find(x => x.id === ctx.vm); state = s; if (v) { ctx.swap(note, awayNote(() => state, c, v, ctx.refresh)); p.update(s, c, v); } } };
  },
});

// The two files need each other, so this looks it up only when a console is opened.
export const vmScreen = { flush: true, open: (...a) => consoleTab.open(...a) };

const monitor = { vm: 'Shows the VM', status: 'Shows the status screen', none: 'Has no picture mode', card: 'The one at the graphics card shows the VM' };

export const vmSummary = vmPage({
  open(el, { refresh, swap, id, vm: vmId }) {
    const look = consolePreview(id, () => vmAddress({ id: vmId })), top = h('div'), rest = h('div'), s1 = 'var(--s1)', s2 = 'var(--s2)';
    const graphs = lastHour(id, [
      chart('Processor', [{ key: 'vmCpu', name: 'VM', color: s1 }], { format: v => `${Math.round(v)}%`, max: 100 }), chart('Memory', [{ key: 'vmMem', name: 'VM', color: s1 }], { format: v => bytes(v, 1) }),
      chart('Network traffic', [{ key: 'rx', name: 'Received', color: s1 }, { key: 'tx', name: 'Sent', color: s2 }], { format: speed }), chart('Disk traffic', [{ key: 'read', name: 'Read', color: s1 }, { key: 'write', name: 'Written', color: s2 }], { format: speed })],
    [['#Processor', d => pct(d.vmCpu)], ['#Memory', d => bytes(d.vmMem)], ['#Received', d => speed(d.rx)], ['#Sent', d => speed(d.tx)], ['#Read', d => speed(d.read)], ['#Written', d => speed(d.write)]], vmId);
    const warn = h('div');
    el.append(warn, look.el, top, rest);
    return {
      close() { graphs.close(); look.close(); },
      update(s, c, v) {
        look.update(s, c);
        const vm = runningVM(c, vmId), cfg = vm?.config || v.config, first = v.config.disks.find(d => d.kind);
        const names = Object.fromEntries((c.inventory?.disks || []).map(d => [d.path, d.model || d.name]));
        swap(warn, notes(c, refresh), silentNote(s, vm?.silentVlans), switchNotes(s, c, 'vm', v.id, refresh));
        swap(top, h('div', { class: 'cols' }, panel(v.name, h('div', { class: 'in' }, vm ? [
          meter('Processor', `${pct(vm.cpuPercent)} of ${count(cfg.cores, 'core')}`, vm.cpuPercent / 100),
          vm.guestInfo ? meter('Memory', `${bytes(vm.guestTotal - vm.guestAvail)} of ${bytes(vm.guestTotal)}, ${bytes(vm.guestAvail)} available`, 1 - vm.guestAvail / vm.guestTotal)
            : meter(`Memory held on the ${kindOf(c)}`, `${bytes(Math.min(vm.memHost, vm.memTotal))} of ${bytes(vm.memTotal)}`, vm.memHost / vm.memTotal)] : null,
        list([['State', vmState(c, v)], vm && ['Running for', duration(vm.uptimeSec)], ['Hardware', hardwareText(cfg)], ['Security', securityText(cfg)], cfg.gpu && ['Graphics card', gpuText(c, cfg.gpu)], cfg.nics.some(n => n.vlan) && ['VLAN', cfg.nics.map(n => vlanText(s, n.vlan) || 'None').join('; ')], switchText(s, c, 'vm', v.id) && ['Switch', switchText(s, c, 'vm', v.id)], ['Boots from', first ? v.diskNames[first.id] : 'Nothing, it has no disk'],
          vm?.guestInfo && ['Swap in the VM', `${bytes(vm.swapIn)} read, ${bytes(vm.swapOut)} written`], vm && ['Network', `${speed(vm.netRxPs)} received, ${speed(vm.netTxPs)} sent`],
          vm?.width && ['Screen size', `${vm.width} x ${vm.height}`], !isHost(c) && ['Displayed locally', v === localVM(c) ? `Yes${vm && vm.screen && vm.screen !== 'vm' ? `. ${monitor[vm.screen] || ''}` : ''}` : 'No'], [`Starts with the ${pcOf(c)}`, v.config.autoStart ? 'Yes' : 'No'], vm && !isHost(c) && ['Sound', vm.sound ? `Plays on ${vm.sound}` : 'None']])),
          button('Send to GLPI', () => sendClients([vmMachine(c, v)], s, refresh), '', { disabled: !c.online, 'data-k': 'vm-glpi' }))),
        vm?.disks.length ? panel('Drives', table(['Drive', 'Type', '#Size', '#Reading', '#Writing', '#Read in total', '#Written in total'], vm.disks.map(d => h('tr', {},
          h('td', {}, names[d.name] || d.name || 'Empty', d.id === cfg.disks.find(x => x.kind)?.id ? h('span', { class: 'muted' }, ' (starts first)') : null), h('td', {}, diskKind(cfg.disks.find(x => x.id === d.id) || d)),
          [d.size ? bytes(d.size) : '', speed(d.readPs), speed(d.writePs), bytes(d.readTotal), bytes(d.writeTotal)].map(x => h('td', { class: 'num' }, x)))), '')) : null);
        if (vm) { if (!graphs.el.isConnected) rest.replaceChildren(graphs.el); graphs.update(true); } else rest.replaceChildren();
      },
    };
  },
});

export const vmSettings = vmPage({
  open(el, { refresh, swap }) {
    let shown = '', client = null, vm = null;
    const names = h('div'), rest = h('div');
    el.append(names, rest);
    return {
      update(s, c, v) {
        client = c; vm = v;
        const key = JSON.stringify([v.name, v.profile, v.home]);
        if (key !== shown && !(shown && names.querySelector('[data-dirty]'))) {
          shown = key;
          const name = text(v.name, { required: true, maxlength: 40, disabled: v.profile || !!v.home });
          const f = form([field('Name', name, v.home ? `It is changed on ${v.home.name}.` : v.profile ? 'This VM comes from a VM profile. Its name and hardware are changed there.' : null)], async () => {
            await api('PUT', `/clients/${c.id}/vms/${v.id}`, { name: name.value });
            delete f.dataset.dirty; shown = ''; toast('Name saved'); refresh();
          });
          if (v.profile || v.home) f.lastElementChild.remove();
          f.addEventListener('input', () => { f.dataset.dirty = 1; });
          names.replaceChildren(panel(`Options of ${v.name}`, h('div', { class: 'in' }, f)));
        }
        const now = localVM(c), starts = c.vms.find(x => x.config.autoStart && x !== v);
        const tick = (k, label, on, f, off, hint) => h('div', {}, check(label, on, { 'data-k': k, 'data-on': on ? 1 : null, disabled: off, onchange: e => { const to = e.target.checked; e.target.checked = !to; f(client, vm, to, refresh); } }), hint ? h('div', { class: 'hint in-check' }, hint) : null);
        swap(rest, panel(`On this ${pcOf(c)}`, h('div', { class: 'in' },
          isHost(c) ? null : tick('local', 'Display locally', v === now, displayLocally, !!v.away, v === now ? 'This VM is displayed on the PC\'s own monitor, and has the keyboard, mouse and sound there. Ctrl+Alt+F12 switches to our status screen and back.' : now ? `${now.name} is displayed on the PC's own monitor now. Only one VM can be.` : c.terminal ? `The remote terminal ${c.desktops.find(x => x.id === c.terminal)?.name || ''} is displayed on the PC's own monitor now.` : 'No VM is displayed on the PC\'s own monitor now. It shows our status screen.'),
          tick('auto', `Start with the ${pcOf(c)}`, v.config.autoStart, startWithPC, !!v.home || !!v.away, v.home ? 'A VM from another client is started by hand.' : [!v.config.autoStart && starts && !c.several ? `${starts.name} starts with the PC now, and this client runs one VM at a time.` : isHost(c) ? 'This VM starts by itself whenever the server starts.' : 'This VM starts by itself whenever the PC starts the hypervisor.', bootsNote(c)].filter(Boolean).join(' ')))),
        panel('Console', h('div', { class: 'in' }, isHost(c) ? 'The keyboard layout. It counts for every VM of this server.' : 'The keyboard layout, and the sound on the PC. They count for every VM of this client.'), button('Console settings', () => consoleSettings(client, refresh), '', { 'data-k': 'con-set' })),
        v.home || v.away ? null : panel(v.profile ? `Take off this ${kindOf(c)}` : 'Delete this VM', h('div', { class: 'in' }, v.profile ? 'The VM profile itself and other clients that have it stay as they are.' : 'Shut it down first. Whole drives are not touched.'),
          button(v.profile ? `Take off this ${kindOf(c)}` : 'Delete VM', () => deleteVM(client, vm, refresh, () => goTo(client, 'hypervisor')), 'danger', { 'data-k': 'del' })));
      },
    };
  },
});

export const vmBoot = vmPage({ open: (...a) => vmBootPage.open(...a) });

// vmBackup has the backups of the VM's drives.
export const vmBackup = vmPage({
  open(el, { refresh, swap }) {
    let state = null, client = null;
    return { update(s, c, v) {
      state = s; client = c;
      swap(el, c.inventory && vmDrivesPanel(s, c, v, () => [state, client], refresh, 'backup') || h('div', { class: 'note' }, h('span', {}, c.inventory ? 'This VM has no drive that can be backed up.' : 'Backups become available after the client\'s first start.'), button('Hardware', () => goTo(client, `${vmAddress({ id: v.id })}/hardware`), '', { 'data-k': 'to-hw' })),
        h('p', { class: 'muted' }, 'Regular backups are under ', h('a', { href: '#server/schedules' }, 'Schedules'), '.'));
    } };
  },
});

export const vmHardware = vmPage({
  open(el, { refresh, swap, vm: vmId }) {
    let shown = '', state = null, client = null, usb = null; // state is always the latest, also while the form is being edited
    const inUse = h('div'), page = h('div'), drives = h('div');
    el.append(page, drives);
    const dirty = () => el.querySelector('form')?.dataset.dirty;
    const saveProfile = () => {
      const v = client.vms.find(x => x.id === vmId), { profile, left } = profileFrom(client, v);
      editProfile(() => state, profile, refresh, 'Many clients can have a VM profile. Put {id} into the name of a disk file, so that each of them gets a disk of its own.' + (left ? ` The drives of this ${kindOf(client)} were left out, because others don\'t have them.` : '') + (dirty() ? ' What you changed on this page and have not saved yet is not in it.' : ''));
    };
    return {
      update(s, c, v) {
        const inv = c.inventory, live = runningVM(c, vmId);
        state = s; client = c;
        swap(drives, inv ? vmDrivesPanel(s, c, v, () => [state, client], refresh, 'images') : null);
        inUse.textContent = live?.width ? `In use now: ${live.width} x ${live.height}` : '';
        usb?.draw();
        const key = JSON.stringify([v, c.lastMonitor, c.storageKey, !!live, s.storages.map(t => t.name), s.connections.map(x => x.name), s.vlans, s.switches.logins.length, inv?.nics.map(n => s.switches.adapters[n.mac]), c.bitLockerKeys.length, readyImages(s).map(x => x.name), inv?.disks, inv?.cards, inv?.nics.map(n => [n.mac, n.name])]);
        if (key === shown || (shown && dirty())) return;
        shown = key;
        if (!inv) { page.replaceChildren(h('div', { class: 'note' }, 'Hardware becomes available after the client\'s first start.')); return; }
        const head = h('div', { class: 'sechead first' }, h('h2', { class: 'sec' }, `Hardware of ${v.name}`), h('span', { class: 'sp' }), v.home ? null : v.profile ? button('Show VM profiles', () => { location.hash = 'server/profiles'; }) : button('Save as VM profile', saveProfile, '', { title: 'For other clients' }));
        if (v.profile || v.home) { usb = usbEditor(c, () => state, () => {}, { id: v.id, config: v.config, fixed: true }); page.replaceChildren(head, ...profileNote(() => state, c, v, refresh, usb)); return; }
        const mark = () => { frm.dataset.dirty = 1; };
        usb = usbEditor(c, () => state, mark, { id: v.id, config: v.config });
        const disks = diskEditor(c, () => state, mark, refresh, { id: v.id, config: v.config, usb });
        const f = vmFields(v.config, {
          client: c, state: () => state, disks, usb, mark, inUse, mac: true, identity: storageIdentity(c, refresh), maxCores: inv.threads, maxMemory: c.maxMemoryMb,
          coresHint: `This ${kindOf(c)} has ${inv.threads} threads.`, memoryHint: `Up to ${c.goodMemoryMb} MB. The rest is for ${isHost(c) ? 'the server and its services' : 'the client\'s own Linux, which runs from memory'}. More than ${c.maxMemoryMb} MB is not possible.`,
          adapters: nicsFor(s, c),
        });
        const frm = form(f.els, async () => {
          const added = disks.added();
          if (added.length && !await confirmBox('Attach local drives', h('div', {}, 'The VM will be able to change or erase everything on:', h('ul', {}, added.map(d => { const x = inv.disks.find(y => y.path === d.path); return h('li', {}, `${x.model || x.name}, ${bytes(x.sizeBytes)}`, x.partitions.length ? h('span', { class: 'muted' }, ` (has ${x.partitions.length} partition${x.partitions.length > 1 ? 's' : ''})`) : null); }))), 'Attach')) return;
          const next = { ...f.get(), autoStart: client.vms.find(x => x.id === vmId)?.config.autoStart }, faster = next.disks.filter(d => !d.cdrom && d.bus === 'virtio' && v.config.disks.some(x => x.id === d.id && x.bus !== 'virtio')).map(d => d.file || d.path || 'block storage');
          if (faster.length && !virtioKnown(c, v) && !await virtioWarning(c, faster)) return;
          if (!await tpmWarning(c, v.config, next) || !await gpuWarning(c, v.config, next)) return;
          const after = await switchPreview(state, v.config.nics, { client: c.id, kind: 'vm', id: v.id, nics: next.nics });
          if (!after) return;
          await api('PATCH', '/clients/' + c.id, { vm: next, vmId: v.id });
          await after();
          delete frm.dataset.dirty; shown = ''; toast('VM hardware saved'); refresh();
        }, 'Save hardware');
        frm.addEventListener('input', mark);
        page.replaceChildren(head, frm);
      },
    };
  },
});
