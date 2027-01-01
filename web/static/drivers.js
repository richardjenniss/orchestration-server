// Drivers for Windows: the VirtIO ISO, and the choice of drivers from an ISO.
import { h, api, toast, sentence, bytes, button, panel, select, check, meter, confirmBox } from './ui.js';

const key = i => i ? JSON.stringify([i.storage, i.path]) : '';
const scans = new Map(); // what each ISO holds, by key

async function scan(iso, done) {
  const k = key(iso);
  if (scans.has(k)) return;
  scans.set(k, { reading: true });
  try { scans.set(k, { drivers: await api('GET', `/windows/drivers?storage=${encodeURIComponent(iso.storage)}&path=${encodeURIComponent(iso.path)}`) }); } catch (e) { scans.set(k, { error: e.message }); }
  done();
}

const classes = { scsiadapter: 'Storage controllers', hdc: 'Storage controllers', net: 'Network', display: 'Graphics', media: 'Sound', system: 'Chipset and system', usb: 'USB', bluetooth: 'Bluetooth', hidclass: 'Input devices', mouse: 'Input devices', keyboard: 'Input devices', monitor: 'Monitors', printer: 'Printers', softwarecomponent: 'Software parts', extension: 'Extensions of other drivers', firmware: 'Firmware' };
const order = ['Storage controllers', 'Network', 'Chipset and system'];

// pickDrivers shows one ISO and the drivers on it. set is {iso, folders}, with no folders for all.
export function pickDrivers(set, isos, redraw, remove) {
  const opts = isos.map(([sid, sname, path]) => [JSON.stringify([sid, path]), `${path} (${sname})`]), cur = key(set.iso);
  if (cur && !opts.some(o => o[0] === cur)) opts.push([cur, `${set.iso.path} (not available now)`]);
  const iso = select(cur, [['', 'Choose an ISO with drivers'], ...opts], { required: true, 'aria-label': 'Driver ISO', class: 'wide' });
  iso.addEventListener('change', () => {
    const v = iso.value && JSON.parse(iso.value);
    set.iso = v ? { storage: v[0], path: v[1] } : null; set.folders = []; set.some = false;
    redraw();
  });
  if (set.iso) scan(set.iso, redraw);
  const r = scans.get(cur), some = set.some ?? set.folders.length > 0;
  let body = null;
  if (r?.reading) body = h('p', { class: 'muted', role: 'status' }, 'Looking for drivers on the ISO...');
  else if (r?.error) body = h('p', {}, h('span', { class: 'err' }, sentence(r.error)), ' ', button('Try again', () => { scans.delete(cur); redraw(); }));
  else if (r && !r.drivers.length) body = h('div', { class: 'note warn' }, h('span', {}, 'This ISO has no drivers that Setup can use. It needs .inf files for 64-bit Windows. If the maker offers an .exe, unpack it first and make an ISO from the folder.'));
  else if (r) {
    const groups = {};
    for (const d of r.drivers) (groups[classes[d.class.toLowerCase()] || d.class || 'Other'] ||= new Map()).set(d.folder, [...(groups[classes[d.class.toLowerCase()] || d.class || 'Other'].get(d.folder) || []), d]);
    const all = select(some ? 'some' : 'all', [['all', `All ${r.drivers.length} drivers`], ['some', 'Only these']], { 'aria-label': 'Which drivers' });
    all.addEventListener('change', () => { set.some = all.value === 'some'; if (!set.some) set.folders = []; redraw(); });
    const rank = n => (order.indexOf(n) + 1 || 99);
    body = [all, some ? h('div', { class: 'drivers' }, Object.entries(groups).sort((a, b) => rank(a[0]) - rank(b[0]) || a[0].localeCompare(b[0])).map(([name, folders]) => h('fieldset', { class: 'checks' }, h('legend', {}, name),
      [...folders].map(([folder, l]) => {
        const c = check([l[0].name || l[0].file, l.length > 1 ? ` and ${l.length - 1} more` : ''].join(''), set.folders.includes(folder));
        c.input.addEventListener('change', () => { set.folders = c.input.checked ? [...new Set([...set.folders, folder])] : set.folders.filter(f => f !== folder); redraw(); });
        return h('div', {}, c, h('div', { class: 'hint in-check' }, [l[0].provider, l[0].version, l[0].date].filter(Boolean).join(', '), h('br'), folder === '.' ? l[0].file : `${folder}/${l[0].file}`));
      })))) : null];
  }
  return h('div', { class: 'driverset' }, h('div', { class: 'line' }, iso, remove ? button('Remove', remove, 'danger') : null), body);
}

// clean takes out what only this page needs, and refuses an unfinished choice.
export function cleanDrivers(l) {
  return l.map(s => {
    if (!s.iso) throw new Error('choose the ISO with the drivers, or remove the entry');
    if (s.some && !s.folders.length) throw new Error(`tick the drivers to take from ${s.iso.path}`);
    return { iso: s.iso, folders: s.folders };
  });
}

// virtioPanel shows whether the server has the VirtIO drivers, and gets them.
export function virtioBox(v, storages, router, refresh) {
  const d = v.download, run = d?.state === 'running', places = storages.filter(t => t.live.online && t.use !== 'backups');
  const place = select(places[0]?.id, places.map(t => [t.id, `${t.name}, ${bytes(t.live.free)} free`]), { 'aria-label': 'Storage for the drivers', 'data-k': 'virtio-place' });
  return h('div', {},
    v.iso ? h('p', {}, `Version ${v.version || 'unknown'} is on the server: ${v.iso.path}`) : h('p', {}, 'This server doesn\'t have the VirtIO drivers yet.'),
    run ? [meter('Downloading', d.total > 0 ? `${bytes(d.done)} of ${bytes(d.total)}` : bytes(d.done), d.total > 0 ? d.done / d.total : 0), button('Cancel download', async () => { await api('DELETE', '/windows/virtio/download'); refresh(); }, 'danger', { 'data-k': 'virtio-stop' })]
      : [d?.state === 'failed' ? h('div', { class: 'note bad', role: 'alert' }, h('span', {}, 'The download did not finish: ' + sentence(d.error))) : null,
        places.length ? h('div', { class: 'line' }, place, button(v.iso ? 'Download the current version' : 'Download', async () => {
          try { await api('POST', '/windows/virtio/download', { storage: place.value }); } catch (e) { toast(e.message, true); }
          refresh();
        }, v.iso ? '' : 'primary', { 'data-k': 'virtio-get' })) : h('p', { class: 'muted' }, 'Add a storage for files first, under ', h('a', { href: '#server/storage' }, 'Storage'), '.'),
        h('p', { class: 'hint' }, 'About 750 MB from fedorapeople.org, where the makers of the drivers publish them.', router ? '' : ' No router is set under Network, so this only works when the server has another connection.', ' Or upload virtio-win.iso to a storage yourself.')]);
}
export const virtioPanel = (s, refresh) => panel('VirtIO drivers', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'With these, Windows in a VM can use VirtIO for its drive and network, which is faster than SATA and the Intel adapter. Answer files add them during the installation.'), virtioBox(s.virtio, s.storages, s.settings.router, refresh)));

// pausePanel is there while Setup waits before it erases the drive.
export function pausePanel(refresh) {
  const sets = [], el = h('div');
  let isos = [], id = null;
  const draw = () => {
    const err = h('p', { class: 'err', role: 'alert', hidden: true });
    const go = button(sets.length ? 'Add these drivers and continue' : 'Continue without more drivers', async () => {
      err.hidden = true; go.disabled = true;
      try { await api('POST', `/clients/${id}/windows/continue`, { drivers: cleanDrivers(sets) }); toast('Setup continues'); sets.length = 0; refresh(); } catch (e) { err.textContent = sentence(e.message); err.hidden = false; }
      go.disabled = false;
    }, 'primary');
    el.replaceChildren(panel('Setup waits for you', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'Nothing has been erased yet. Choose more drivers, or continue. The drivers are added to the new Windows before it starts for the first time.'),
      sets.map((x, i) => pickDrivers(x, isos, draw, () => { sets.splice(i, 1); draw(); })),
      sets.length < 5 ? button(sets.length ? 'Add another ISO' : 'Add drivers from an ISO', () => { sets.push({ iso: null, folders: [] }); draw(); }) : null,
      h('p', { class: 'hint' }, 'Put the ISO on a storage first. Shift+F10 in the console opens a command prompt in Setup. To end the installation, stop the VM.'), err, h('div', { class: 'actions' }, button('Open console', () => { location.hash = `client/${id}/console`; }), go))));
  };
  return {
    update(s, c) {
      const on = c.deploy?.stage === 'installing' && c.deploy.paused && c.online, l = s.storages.flatMap(t => t.live.isos.map(i => [t.id, t.name, i.path]));
      if (!on) { el.replaceChildren(); id = null; return; }
      if (id !== c.id || JSON.stringify(l) !== JSON.stringify(isos)) { id = c.id; isos = l; draw(); }
    },
    el,
  };
}

// ---- VirtIO for a Windows that is already there ----

// virtioKnown: as far as the server knows, the Windows in this VM of the client can start from a VirtIO drive.
export const virtioKnown = (c, v) => !!(c.windows?.virtio && c.windows.vmId === v.id || !v.id && c.deploy?.virtio && c.deploy.drivers > 0);

// virtioWarning is asked before drives that used SATA are saved with VirtIO.
export const virtioWarning = (c, drives) => confirmBox('Use VirtIO without its driver?', h('div', {},
  h('p', { style: 'margin-top:0' }, `These drives used SATA until now: ${drives.join(', ')}. A Windows without the VirtIO driver stops at its start with the error INACCESSIBLE_BOOT_DEVICE. Nothing is lost then, and changing the drive back to SATA helps.`),
  h('p', {}, 'If Windows is on it, use "Prepare for VirtIO" on the page of this Windows instead, in the menu of the client. Linux has the driver already.')), 'Use VirtIO', true);

export function virtioPC(s, c, refresh) {
  const w = c.windows, vm = c.vms.find(v => v.id === w?.vmId), sata = (vm?.config.disks || []).filter(d => !d.cdrom && d.bus !== 'virtio');
  if (!w || w.linux || !c.inventory || !sata.length) return null;
  const busy = w.jobs.some(j => j.virtio && (j.state === 'running' || j.state === 'waiting')), inVM = w.online && c.online;
  if (vm.profile) return panel('VirtIO in the VM', h('div', { class: 'in' }, h('p', { class: 'lead' }, `The VM ${vm.name} comes from a VM profile, and its drive uses SATA. To use VirtIO, prepare this Windows in a VM of the client's own, and then change the drive in the profile.`)));
  const go = button(w.virtio ? 'Use VirtIO' : 'Prepare for VirtIO', async () => {
    try { await api('POST', `/clients/${c.id}/windows/virtio`); toast(w.virtio ? 'The VM uses VirtIO from its next start' : 'Requested'); } catch (e) { toast(e.message, true); }
    refresh();
  }, 'primary', { 'data-k': 'virtio-go', disabled: busy || !w.virtio && (!inVM || !s.virtio.iso) });
  return panel('VirtIO in the VM', h('div', { class: 'in' }, h('p', { class: 'lead' }, w.virtio ? 'This Windows has the VirtIO drivers, but the drive of its VM still uses SATA. VirtIO is faster.'
    : 'The drive of this client\'s VM uses SATA. VirtIO is faster, but Windows needs the driver first. This installs the drivers, tries them with a small extra drive, and then changes the VM.'),
  busy ? h('p', { role: 'status' }, 'The preparation is running. See Jobs.') : w.virtio ? null : !s.virtio.iso ? h('p', {}, 'The server needs the VirtIO drivers first. Get them on the server\'s ', h('a', { href: '#server/windows' }, 'Windows 11 page'), '.')
    : inVM ? null : h('p', {}, 'Start this Windows in the client\'s VM first, with its drive on SATA.'),
  h('p', { class: 'hint' }, 'It counts from the next start of the VM: shut it down and start it again, a restart inside the VM is not enough. The network adapter can be changed to VirtIO under Hardware of the VM afterwards. Windows treats it as a new adapter, so a fixed address has to be entered again.'), go));
}
