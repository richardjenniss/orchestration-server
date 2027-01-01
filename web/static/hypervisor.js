// The Hypervisor section of a client: its VMs, each with its console, summary, settings, boot menu and hardware.
import { h, api, toast, bytes, speed, pct, duration, button, panel, list, table, meter, field, text, select, check, form, confirmBox } from './ui.js';
import { chart } from './chart.js';
import { vmOf, clientState, notes, lastHour, nameOfVM } from './client.js';
import { virtioKnown, virtioWarning } from './drivers.js';
import { consoleTab, consoleSettings } from './console.js';
import { ctRunning, ctNames } from './containers.js';
import { diskEditor, diskKind, diskText, storageIdentity } from './disks.js';
import { usbEditor } from './usb.js';
import { makeImage, readyImages } from './images.js';
import { count } from './groups.js';
import { vmFields, deleteVM, profileFrom, editProfile, profileNote } from './vms.js';

// The first VM of a client has an empty ID.
export const vmAddress = v => 'vm/' + (v.id || 'first');
// mainVM is the one that the client starts by itself, unless something else was chosen.
export const mainVM = c => c.vms.find(v => v.choice === c.orchestration) || c.vms[0];
// runningVM is the state of a VM while it runs, or null.
export const runningVM = (c, id) => { const r = vmOf(c); return r && r.state !== 'stopped' && (r.vmId || '') === id ? r : null; };

const goTo = (c, to) => { location.hash = `client/${c.id}/${to}`; };
const hardwareText = v => `${count(v.cores, 'core')}, ${bytes(v.memoryMb * 2 ** 20)}, ${v.firmware.toUpperCase()}`;
const vmState = (c, v) => { const r = runningVM(c, v.id); return r ? { running: 'Running', paused: 'Paused' }[r.state] : vmOf(c) ? 'Stopped' : c.online ? 'Not available now' : 'Client is offline'; };
const stateCell = (c, v) => h('span', { class: 'st' }, h('span', { class: 'dot ' + ({ running: 'run', paused: 'pause' }[runningVM(c, v.id)?.state] || '') }), vmState(c, v));
const attempt = async (f, refresh) => { try { await f(); } catch (e) { toast(e.message, true); } refresh(); };

// makeMain sets what the client boots, because that is what starts the main VM.
async function makeMain(c, v, refresh) {
  const vmNow = c.vms.some(x => x.choice === c.orchestration);
  if (!vmNow && !await confirmBox(`Make ${v.name} the main VM`, `${c.name} boots ${c.boot.name} now. With a main VM, it boots the hypervisor at every start instead.`, 'Make it the main VM')) return;
  await attempt(async () => { await api('POST', `/clients/${c.id}/boot`, { choice: v.choice }); toast(`${v.name} is the main VM`); }, refresh);
}
const setAutoStart = (c, v, on, refresh) => attempt(async () => { await api('POST', `/clients/${c.id}/boot`, { choice: c.orchestration, autoStarts: { [v.choice]: on } }); toast(on ? `${v.name} starts with the client` : `${v.name} waits until somebody starts it`); }, refresh);

// ---- all VMs of the client ----

export const hypervisorPage = {
  open(el, { refresh, swap }) {
    let client = null, state = null;
    // The page is drawn again only when it looks different, so a button asks for the latest client.
    const withVM = (id, f) => e => { const v = client.vms.find(x => x.id === id); if (v) f(v, e); };
    const addProfile = id => () => attempt(async () => {
      const p = state.profiles.find(x => x.id === id);
      await api('PUT', `/profiles/${id}/clients`, { clients: [...p.clients, client.id], disks: false }); toast(`${p.name} added to this client`);
    }, refresh);
    return {
      update(s, c) {
        client = c; state = s;
        if (!c.inventory) { swap(el, h('div', { class: 'note' }, 'VMs become available after the client\'s first start.')); return; }
        const main = mainVM(c), usual = main.choice === c.orchestration;
        const pick = select(usual ? main.id : '-', [...(usual ? [] : [['-', `None: the client boots ${c.boot.name}`]]), ...c.vms.map(v => [v.id, v.name])], { 'data-k': 'main-vm', 'data-at': usual ? main.id : '-', onchange: e => { const id = e.target.value; e.target.value = e.target.dataset.at; withVM(id, v => makeMain(client, v, refresh))(); } });
        const free = s.profiles.filter(p => !p.clients.includes(c.id));
        swap(el, notes(c, refresh),
          panel('Main VM', h('div', { class: 'in' }, h('form', { onsubmit: e => e.preventDefault() }, field('Main VM', pick, 'The client boots the hypervisor with this VM. It starts by itself when Starts with the client is ticked below.')))),
          panel('VMs on this client', table(['Name', 'State', 'Hardware', 'Drives', 'Starts with the client', ''], c.vms.map(v => h('tr', {},
            h('td', {}, h('a', { href: `#client/${c.id}/${vmAddress(v)}` }, v.name), h('div', { class: 'muted' }, [v === main && usual ? 'Main VM' : '', v.profile ? 'From a VM profile' : ''].filter(Boolean).join(', '))),
            h('td', {}, stateCell(c, v)), h('td', {}, hardwareText(v.config)), h('td', {}, v.config.disks.filter(d => d.kind).map(d => h('div', {}, v.diskNames[d.id] || diskText(s, c, d)))),
            h('td', {}, h('input', { type: 'checkbox', checked: v.config.autoStart, 'data-on': v.config.autoStart ? 1 : null, 'aria-label': `Start ${v.name} with the client`, 'data-k': 'auto-' + v.id, onchange: withVM(v.id, (x, e) => { const on = e.target.checked; e.target.checked = !on; setAutoStart(client, x, on, refresh); }) })),
            h('td', {}, h('div', { class: 'actions tight' }, button('Console', () => goTo(client, vmAddress(v)), '', { disabled: !runningVM(c, v.id), 'data-k': 'con-' + v.id }), button('Settings', () => goTo(client, `${vmAddress(v)}/settings`), '', { 'data-k': 'set-' + v.id }),
              v.id ? button(v.profile ? 'Take off this client' : 'Delete', withVM(v.id, x => deleteVM(client, x, refresh, () => {})), 'danger', { 'data-k': 'del-' + v.id }) : null)))), ''),
          button('Deploy new VM', () => goTo(client, 'new-vm'), 'primary', { 'data-k': 'new-vm' })),
          h('p', { class: 'muted' }, 'A client can have several VMs, and runs one of them at a time. Only its main VM can start together with the client.'),
          panel('VM profiles for this client', table(['Name', 'Hardware', ''], s.profiles.map(p => h('tr', {}, h('td', {}, p.name), h('td', {}, hardwareText(p.config)),
            h('td', { class: 'num' }, free.includes(p) ? button('Add to this client', addProfile(p.id), '', { 'data-k': 'padd-' + p.id }) : 'On this client'))), 'There are no VM profiles yet. They are VMs that many clients can have.'), button('Manage', () => { location.hash = 'server/profiles'; }, '', { 'data-k': 'profiles' })),
          panel('Containers', h('div', { class: 'in' }, c.containers.length ? `${count(c.containers.length, 'container')}, ${ctRunning(c).length ? `running: ${ctNames(c)}` : 'none of them is running'}.` : 'This client has no Linux containers yet.'), button('Show', () => goTo(client, 'containers'), '', { 'data-k': 'cts' })));
      },
    };
  },
};

// ---- a new VM ----

export const newVMPage = {
  open(el, { refresh }) {
    let shown = '';
    return {
      update(s, c) {
        const key = JSON.stringify([c.vms.map(v => [v.id, v.name]), !!c.inventory]);
        if (key === shown || (shown && el.querySelector('form')?.dataset.dirty)) return;
        shown = key;
        if (!c.inventory) { el.replaceChildren(h('div', { class: 'note' }, 'VMs become available after the client\'s first start.')); return; }
        const name = text('', { required: true, maxlength: 40, placeholder: 'Linux' }), from = select('-', [['-', 'New hardware, without a drive'], ...c.vms.map(v => [v.id, `A copy of ${v.name}, with the same drives`])]);
        const f = form([field('Name', name), field('Start with', from, 'You choose its processor, memory, drives and network on the next page.')], async () => {
          const r = await api('POST', `/clients/${c.id}/vms`, { name: name.value, from: from.value });
          delete f.dataset.dirty; toast('VM added'); await refresh(); goTo(c, `vm/${r.id}/hardware`);
        }, 'Add VM');
        f.addEventListener('input', () => { f.dataset.dirty = 1; });
        el.replaceChildren(panel('Deploy new VM', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'Each VM has its own hardware and its own line in the boot menu. A VM that other clients have too comes from a VM profile, which you can add on the ', h('a', { href: `#client/${c.id}/hypervisor` }, 'Hypervisor'), ' page.'), f)));
      },
    };
  },
};

// ---- one VM ----

// vmPage opens a page for the VM in its address. update gets the VM as its third argument.
const vmPage = page => ({
  ...page,
  open(el, ctx) {
    const p = page.open(el, ctx);
    return { ...p, update(s, c) { const v = c.vms.find(x => x.id === ctx.vm); if (v) p.update(s, c, v); } };
  },
});

export const vmScreen = consoleTab;

const monitor = { vm: 'Shows the VM', status: 'Shows the status screen', none: 'Has no picture mode' };

export const vmSummary = vmPage({
  open(el, { refresh, swap, id, vm: vmId }) {
    const top = h('div'), rest = h('div'), s1 = 'var(--s1)', s2 = 'var(--s2)';
    const graphs = lastHour(id, [
      chart('Processor', [{ key: 'vmCpu', name: 'VM', color: s1 }], { format: v => `${Math.round(v)}%`, max: 100 }), chart('Memory', [{ key: 'vmMem', name: 'VM', color: s1 }], { format: v => bytes(v, 1) }),
      chart('Network traffic', [{ key: 'rx', name: 'Received', color: s1 }, { key: 'tx', name: 'Sent', color: s2 }], { format: speed }), chart('Disk traffic', [{ key: 'read', name: 'Read', color: s1 }, { key: 'write', name: 'Written', color: s2 }], { format: speed })],
    [['#Processor', d => pct(d.vmCpu)], ['#Memory', d => bytes(d.vmMem)], ['#Received', d => speed(d.rx)], ['#Sent', d => speed(d.tx)], ['#Read', d => speed(d.read)], ['#Written', d => speed(d.write)]]);
    el.append(top, rest);
    return {
      close: graphs.close,
      update(s, c, v) {
        const vm = runningVM(c, vmId), cfg = vm?.config || v.config, first = v.config.disks.find(d => d.kind);
        const names = Object.fromEntries((c.inventory?.disks || []).map(d => [d.path, d.model || d.name]));
        swap(top, notes(c, refresh), h('div', { class: 'cols' }, panel(v.name, h('div', { class: 'in' }, vm ? [
          meter('Processor', `${pct(vm.cpuPercent)} of ${count(cfg.cores, 'core')}`, vm.cpuPercent / 100),
          vm.guestInfo ? meter('Memory', `${bytes(vm.guestTotal - vm.guestAvail)} of ${bytes(vm.guestTotal)}, ${bytes(vm.guestAvail)} available`, 1 - vm.guestAvail / vm.guestTotal)
            : meter('Memory held on the client', `${bytes(Math.min(vm.memHost, vm.memTotal))} of ${bytes(vm.memTotal)}`, vm.memHost / vm.memTotal)] : null,
        list([['State', vm ? clientState(c) : vmState(c, v)], vm && ['Running for', duration(vm.uptimeSec)], ['Hardware', hardwareText(cfg)], ['Boots from', first ? v.diskNames[first.id] : 'Nothing, it has no disk'],
          vm?.guestInfo && ['Swap in the VM', `${bytes(vm.swapIn)} read, ${bytes(vm.swapOut)} written`], vm && ['Network', `${speed(vm.netRxPs)} received, ${speed(vm.netTxPs)} sent`],
          vm?.width && ['Screen size', `${vm.width} x ${vm.height}`], vm && ['Client\'s monitor', c.console.noScreen ? 'Turned off' : monitor[vm.screen] || 'Not in use'], vm && ['Sound', vm.sound ? `Plays on ${vm.sound}` : 'None']])))),
        vm?.disks.length ? panel('Drives', table(['Drive', 'Type', '#Size', '#Reading', '#Writing', '#Read in total', '#Written in total'], vm.disks.map(d => h('tr', {},
          h('td', {}, names[d.name] || d.name || 'Empty', d.id === cfg.disks.find(x => x.kind)?.id ? h('span', { class: 'muted' }, ' (starts first)') : null), h('td', {}, diskKind(cfg.disks.find(x => x.id === d.id) || d)),
          [d.size ? bytes(d.size) : '', speed(d.readPs), speed(d.writePs), bytes(d.readTotal), bytes(d.writeTotal)].map(x => h('td', { class: 'num' }, x)))), '')) : null);
        // The measurements are those of whichever VM ran.
        if (vm) { if (!graphs.el.isConnected) rest.replaceChildren(graphs.el); graphs.update(true); } else rest.replaceChildren();
      },
    };
  },
});

export const vmSettings = vmPage({
  open(el, { refresh }) {
    let shown = '';
    return {
      update(s, c, v) {
        const main = v.choice === c.orchestration, key = JSON.stringify([v.name, v.profile, v.config.autoStart, main, c.name]);
        if (key === shown || (shown && el.querySelector('form')?.dataset.dirty)) return;
        shown = key;
        const name = text(v.name, { required: true, maxlength: 40, disabled: v.profile }), auto = check('Start this VM when the client starts', v.config.autoStart);
        const f = form([field('Name', name, v.profile ? 'This VM comes from a VM profile. Its name and hardware are changed there.' : null), field('Start', auto, main ? null : 'This counts when the client boots the hypervisor with this VM.')], async () => {
          if (!v.profile && name.value.trim() !== v.name) await api('PUT', `/clients/${c.id}/vms/${v.id}`, { name: name.value });
          if (auto.input.checked !== v.config.autoStart) await api('POST', `/clients/${c.id}/boot`, { choice: c.orchestration, autoStarts: { [v.choice]: auto.input.checked } });
          delete f.dataset.dirty; shown = ''; toast('VM settings saved'); refresh();
        });
        f.addEventListener('input', () => { f.dataset.dirty = 1; });
        el.replaceChildren(panel(`Settings of ${v.name}`, h('div', { class: 'in' }, f)),
          panel('Main VM', h('div', { class: 'in' }, main ? 'This is the main VM. The client boots the hypervisor with it.' : 'Another VM or system is what this client boots.'), main ? null : button('Make this the main VM', () => makeMain(c, v, refresh))),
          panel('Console', h('div', { class: 'in' }, 'The client\'s own monitor and sound, and the keyboard layout. These count for every VM of this client.'), button('Console settings', () => consoleSettings(c, refresh))),
          v.id ? panel(v.profile ? 'Take off this client' : 'Delete this VM', h('div', { class: 'in' }, v.profile ? 'The VM profile itself and other clients that have it stay as they are.' : 'Shut it down first. Whole drives of the client are not touched.'),
            button(v.profile ? 'Take off this client' : 'Delete VM', () => deleteVM(c, v, refresh, () => goTo(c, 'hypervisor')), 'danger')) : '');
      },
    };
  },
});

// What the VM starts from, where its settings come from, and how to get it back.
export const vmBoot = vmPage({
  open(el, { refresh, swap }) {
    let state = null, client = null, vm = null, shown = '';
    const drives = h('div'), more = h('div');
    el.append(drives, more);
    const saveProfile = () => {
      const { profile, left } = profileFrom(client, vm);
      editProfile(() => state, profile, refresh, 'Many clients can have a VM profile. Put {id} into the name of a disk file, so that each of them gets a disk of its own.' + (left ? ' The drives of this client were left out, because other clients don\'t have them.' : ''));
    };
    const startFresh = async () => {
      if (!await confirmBox(`Start ${vm.name} fresh`, 'Everything that was changed or saved on its copies of root images is lost. At its next start, the VM gets a new copy of the newest version.', 'Start fresh', true)) return;
      attempt(async () => { await api('POST', '/copies/delete', { ids: state.copies.filter(k => k.client === client.id && k.vm === vm.id).map(k => k.id) }); toast('The VM gets a new copy at its next start'); }, refresh);
    };
    return {
      update(s, c, v) {
        state = s; client = c; vm = v;
        const on = !!runningVM(c, v.id), key = JSON.stringify([v.id, v.config.disks, c.inventory?.disks, on, s.storages.map(t => t.name), s.images.map(x => x.name)]);
        if (key !== shown) { shown = key; drives.replaceChildren(diskEditor(c, () => state, () => {}, refresh, { id: v.id, config: v.config, fixed: true }).el); }
        const copies = s.copies.filter(k => k.client === c.id && k.vm === v.id), hardDisk = v.config.disks.some(d => !d.cdrom);
        swap(more, h('p', { class: 'muted' }, 'To change the order or add a drive, open ', h('a', { href: `#client/${c.id}/${vmAddress(v)}/hardware` }, 'Hardware'), '.'),
          panel('VM profile', h('div', { class: 'in' }, v.profile ? `The hardware of this VM comes from the VM profile ${v.name}, which other clients can have too.` : 'This VM belongs to this client only. Save it as a VM profile to give it to other clients.'),
            v.profile ? button('Show VM profiles', () => { location.hash = 'server/profiles'; }, '', { 'data-k': 'profiles' }) : button('Save as VM profile', saveProfile, '', { 'data-k': 'save-profile' })),
          panel('Backup', h('div', { class: 'in' }, 'Saves a copy of a drive to a storage or to a drive that is plugged in, and writes it back. Disks that are files or on a SAN can be saved while the VM runs, whole drives of the client only while it is stopped.'), button('Back up or restore', () => goTo(client, 'backup'), '', { 'data-k': 'backup' })),
          panel('Re-deploy', h('div', { class: 'in' }, copies.length ? ['This VM runs from its own copy of a root image: ', copies.map(k => `${s.images.find(x => x.id === k.image)?.name || 'a deleted image'}, version ${k.version}`).join('; '), on ? '. Shut it down first to start fresh.' : '. Start fresh replaces the copy with a new one.']
            : 'Install its system again, or make a root image of this VM first and give it to many clients.'),
          copies.length ? button('Start fresh', startFresh, 'danger', { disabled: on, 'data-k': 'fresh' }) : [hardDisk ? button('Make root image', () => makeImage(state, client, vm, refresh), '', { disabled: !vmOf(c), 'data-k': 'image', title: 'For copies of its disk on many clients' }) : null, button('Install Windows', () => goTo(client, 'boot/windows'), '', { 'data-k': 'windows' })]));
      },
    };
  },
});

export const vmHardware = vmPage({
  open(el, { refresh, vm: vmId }) {
    let shown = '', state = null, usb = null; // state is always the latest, also while the form is being edited
    const inUse = h('div');
    const dirty = () => el.querySelector('form')?.dataset.dirty;
    return {
      update(s, c, v) {
        const inv = c.inventory, live = runningVM(c, vmId);
        state = s;
        inUse.textContent = live?.width ? `In use now: ${live.width} x ${live.height}` : '';
        usb?.draw();
        const key = JSON.stringify([v, c.storageKey, !!live, s.storages.map(t => t.name), s.connections.map(x => x.name), readyImages(s).map(x => x.name), inv?.disks, inv?.nics.map(n => [n.mac, n.name])]);
        if (key === shown || (shown && dirty())) return;
        shown = key;
        if (!inv) { el.replaceChildren(h('div', { class: 'note' }, 'Hardware becomes available after the client\'s first start.')); return; }
        const head = h('div', { class: 'sechead first' }, h('h2', { class: 'sec' }, `Hardware of ${v.name}`));
        if (v.profile) { usb = usbEditor(c, () => state, () => {}, { id: v.id, config: v.config, fixed: true }); el.replaceChildren(head, ...profileNote(() => state, c, v, refresh, usb)); return; }
        const mark = () => { frm.dataset.dirty = 1; };
        usb = usbEditor(c, () => state, mark, { id: v.id, config: v.config });
        const disks = diskEditor(c, () => state, mark, refresh, { id: v.id, config: v.config, usb });
        const f = vmFields(v.config, {
          disks, usb, mark, inUse, auto: true, mac: true, identity: storageIdentity(c, refresh), maxCores: inv.threads, maxMemory: c.maxMemoryMb,
          coresHint: `This client has ${inv.threads} threads.`, memoryHint: `Up to ${c.maxMemoryMb} MB. The rest is kept for the hypervisor, which runs from memory.`,
          adapters: inv.nics.map(x => [x.mac, x.boot || x.mac === c.bootMac ? `${x.name}: shared with the hypervisor (client network)` : `${x.name}: ${x.model || x.mac}`]),
        });
        const frm = form(f.els, async () => {
          const added = disks.added();
          if (added.length && !await confirmBox('Attach local drives', h('div', {}, 'The VM will be able to change or erase everything on:', h('ul', {}, added.map(d => { const x = inv.disks.find(y => y.path === d.path); return h('li', {}, `${x.model || x.name}, ${bytes(x.sizeBytes)}`, x.partitions.length ? h('span', { class: 'muted' }, ` (has ${x.partitions.length} partition${x.partitions.length > 1 ? 's' : ''})`) : null); }))), 'Attach')) return;
          const next = f.get(), faster = next.disks.filter(d => !d.cdrom && d.bus === 'virtio' && v.config.disks.some(x => x.id === d.id && x.bus !== 'virtio')).map(d => d.file || d.path || 'block storage');
          if (faster.length && !virtioKnown(c, v) && !await virtioWarning(c, faster)) return;
          await api('PATCH', '/clients/' + c.id, { vm: next, vmId: v.id });
          delete frm.dataset.dirty; shown = ''; toast('VM hardware saved'); refresh();
        }, 'Save hardware');
        frm.addEventListener('input', mark);
        el.replaceChildren(head, frm);
      },
    };
  },
});
