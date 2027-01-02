// The drives of a client's VM: the list on the VM's Hardware page and its dialogs.
import { isHost, kindOf } from './machines.js';
import { h, api, toast, sentence, bytes, button, panel, field, text, number, select, form, modal, table, confirmBox } from './ui.js';
import { runningVM } from './client.js';
import { pickFile, uploadButton } from './storage.js';
import { cloneFields, readyImages } from './images.js';
import { openPartitions } from './partitions.js';

const GB = 2 ** 30, MB = 2 ** 20;
const diskTypes = ['.qcow2', '.vhdx', '.raw', '.img'];
const formatOf = f => ({ qcow2: 'qcow2', vhdx: 'vhdx' }[f.split('.').pop().toLowerCase()] || 'raw');
const formats = [['qcow2', 'QCOW2 (grows as it fills)'], ['raw', 'Raw (fastest)'], ['vhdx', 'VHDX (for Hyper-V)']];
const usableFS = ['vfat', 'exfat', 'ntfs', 'ext4', 'ext3', 'ext2', 'xfs', 'btrfs']; // the same list is in internal/server/storage.go
export const localParts = inv => (inv?.disks || []).filter(d => !d.bootDrive).flatMap(d => d.partitions.filter(p => usableFS.includes(p.fsType)).map(p => [p.path, `${p.label || p.name} on ${d.model || d.name}, ${bytes(p.sizeBytes)} ${p.fsType}`]));
const vmOn = (c, id) => !!c && !!runningVM(c, id);

// diskText names a disk, also one that is not saved yet. In a VM profile there is no client.
export function diskText(s, c, d) {
  const inv = c?.inventory;
  if (!d.kind) return 'Empty';
  if (d.kind === 'lent') return c?.vms.map(v => v.diskNames[d.id]).find(Boolean) || 'A drive of another client';
  if (d.kind === 'drive') { const x = inv?.disks.find(y => y.path === d.path); return x ? `${x.model || x.name}, ${bytes(x.sizeBytes)}` : `Missing: ${d.path}`; }
  if (d.kind === 'file') return `${d.file} on ${s.storages.find(t => t.id === d.storage)?.name || 'a missing storage'}`;
  if (d.kind === 'local') return `${d.file} on ${inv && localParts(inv).find(p => p[0] === d.path)?.[1].split(',')[0] || 'a missing drive'}`;
  if (d.kind === 'clone') return `Copy of ${s.images.find(x => x.id === d.image)?.name || 'a missing root image'}`;
  return s.connections.find(x => x.id === d.connection)?.name || 'Missing connection';
}
const kinds = { drive: 'Whole drive of this machine', file: 'File on a storage', local: 'File on this client', san: 'NAS or SAN', clone: 'Copy of a root image', lent: 'Drive of another client' };
export const diskKind = d => d.cdrom ? 'CD/DVD' : kinds[d.kind];

// pickLocal lets the administrator choose a file on one of the client's own drives.
function pickLocal(c, accept, title) {
  return new Promise(resolve => {
    const parts = localParts(c.inventory);
    if (!parts.length) { toast('This client has no drive with files that can be used', true); resolve(null); return; }
    let chosen = null, folder = '', turn = 0;
    const part = select(parts[0][0], parts, { 'aria-label': 'Drive', onchange: () => { folder = ''; load(); } }), body = h('div', { class: 'files' });
    const open = f => () => { folder = f; load(); };
    async function load() {
      const mine = ++turn;
      const crumbs = h('div', { class: 'crumbs' }, button('Top folder', open(''), 'link'), folder ? folder.split('/').map((n, i, a) => [' / ', button(n, open(a.slice(0, i + 1).join('/')), 'link')]) : null);
      body.replaceChildren(crumbs, h('p', { class: 'muted' }, 'Reading the folder.'));
      try {
        const { entries } = await api('GET', `/clients/${c.id}/local-files?device=${encodeURIComponent(part.value)}&path=${encodeURIComponent(folder)}`);
        if (mine !== turn) return;
        const l = entries.filter(e => e.dir || accept.some(x => e.name.toLowerCase().endsWith(x))), at = n => folder ? `${folder}/${n}` : n;
        body.replaceChildren(crumbs, table(['Name', '#Size', ''], l.map(e => h('tr', {}, h('td', {}, e.dir ? button(e.name + '/', open(at(e.name)), 'link') : e.name), h('td', { class: 'num' }, e.dir ? '' : bytes(e.size)),
          h('td', { class: 'num' }, e.dir ? null : button('Choose', () => { chosen = { path: part.value, file: at(e.name) }; d.close(); }, 'primary')))), `No files of type ${accept.join(', ')} here.`));
      } catch (e) { if (mine === turn) body.replaceChildren(crumbs, h('p', { class: 'err' }, sentence(e.message))); }
    }
    const d = modal(title, [h('div', { class: 'line' }, part), body, h('div', { class: 'actions' }, button('Cancel', () => d.close()))]);
    d.classList.add('wide');
    d.addEventListener('close', () => resolve(chosen));
    load();
  });
}

// discDialog chooses what goes into a CD/DVD drive. It resolves to the disc, or null.
export function discDialog(s, c, title) {
  return new Promise(resolve => {
    let out = null;
    const take = x => { if (x) { out = x; d.close(); } };
    const isos = s.storages.flatMap(t => t.live.isos.map(i => [JSON.stringify([t.id, i.path]), `${i.path} (${t.name})`]));
    const iso = isos.length ? select(isos[0][0], isos, { class: 'wide', 'aria-label': 'ISO file' }) : h('span', { class: 'muted' }, 'No ISO files were found on the storages.');
    const d = modal(title, [h('div', { class: 'line' }, iso, isos.length ? button('Insert', () => { const [storage, file] = JSON.parse(iso.value); take({ kind: 'file', storage, file }); }, 'primary') : null),
      h('div', { class: 'actions' }, button('Look in folders', async () => { const f = await pickFile(s.storages, { title: 'Choose an ISO file', accept: ['.iso'] }); take(f && { kind: 'file', storage: f.storage, file: f.path }); }),
        uploadButton('Upload an ISO', s.storages, { accept: ['.iso'], one: true, done: f => take({ kind: 'file', storage: f.storage, file: f.path }) }),
        c?.online && !isHost(c) ? button('On this client', async () => take(await pickLocal(c, ['.iso'], 'Choose an ISO file on this client').then(f => f && { kind: 'local', ...f }))) : null,
        button('Cancel', () => d.close()))]);
    d.addEventListener('close', () => resolve(out));
  });
}

// addDrive asks for a new hard disk and resolves to it, or to null.
// fileName suggests the name of the new disk number n. For a container, ct is
// true: it can't have a whole drive.
export function addDrive(s, c, used, fileName, ct) {
  return new Promise(resolve => {
    let out = null;
    const inv = c?.inventory, parts = isHost(c) ? [] : localParts(inv), places = s.storages.filter(t => t.live.online && t.use !== 'backups');
    const drives = (inv?.disks || []).filter(d => !d.bootDrive && !used.some(x => x.kind === 'drive' && x.path === d.path));
    const opts = [!ct && drives.length && ['drive', `Whole drive of this ${kindOf(c)}`], places.length && ['file', 'File on a storage of the server or a NAS share'], parts.length && ['local', 'File on a drive of this client'], s.connections.length && ['san', 'NAS or SAN, through a saved connection'], !ct && readyImages(s).length && ['clone', kinds.clone]].filter(Boolean);
    const where = select(opts.find(o => o[0] === 'file')?.[0] || opts[0]?.[0], opts);
    const drive = select('', drives.map(d => [d.path, `${d.name}: ${d.model || 'drive'}, ${bytes(d.sizeBytes)}`]));
    const place = select('', places.map(t => [t.id, `${t.name} (${bytes(t.live.free)} free)`])), part = select('', parts);
    const mode = select('new', [['new', 'Make a new disk'], ['old', 'Use a file that exists']]);
    let n = 0;
    const nameFor = () => { while (used.some(x => x.file?.includes(`disk${n}.`))) n++; return fileName(n); };
    const name = text(nameFor(), { maxlength: 200 }), format = select('qcow2', formats), size = number(ct ? 16 : 64, { min: 1, max: 65536, step: 'any' });
    const have = h('span', { class: 'muted' }, 'None chosen'), conn = select('', s.connections.map(x => [x.id, x.name]));
    let file = null;
    const choose = button('Choose file', async () => {
      if (where.value === 'local') file = await pickLocal(c, diskTypes, 'Choose a disk file') || file;
      else { const f = await pickFile(s.storages, { title: 'Choose a disk file', accept: diskTypes, storage: place.value }); if (f) file = { storage: f.storage, file: f.path }; }
      if (file) { have.textContent = file.file; have.className = ''; }
    });
    format.addEventListener('change', () => { name.value = name.value.replace(/\.[a-z0-9]+$/i, '') + '.' + format.value; });
    const bus = select('sata', [['sata', 'SATA'], ['virtio', 'VirtIO (faster, needs driver)']]);
    const clone = cloneFields(s);
    const rows = {
      drive: field('Drive', drive, 'The VM gets the whole physical drive and can change or erase everything on it.'),
      place: field('Storage', place, 'For a drive in the server, the ext4 format is the best choice.'), part: field('Drive', part), mode: field('Disk', mode),
      name: field('File name', name, `With {id} in the name, a ${ct ? 'container' : 'VM'} that several clients use gets a disk of its own for each of them. It is made at the first start.`), format: field('Format', format), size: field('Size in GB', size, 'It can\'t be larger than what the storage can hold in the end.'),
      old: field('File', h('div', { class: 'line' }, have, choose)), conn: field('Connection', conn, 'Saved on the server\'s Storage page. The disk itself is made on the NAS or SAN.'), clone: h('div', {}, clone.els),
    };
    const sync = () => {
      const k = where.value, f = k === 'file' || k === 'local', fresh = f && mode.value === 'new';
      const show = { drive: k === 'drive', place: k === 'file' && fresh, part: k === 'local' && fresh, mode: f, name: fresh, format: fresh, size: fresh, old: f && !fresh, conn: k === 'san', clone: k === 'clone' };
      for (const [r, on] of Object.entries(show)) rows[r].style.display = on ? '' : 'none';
      name.required = size.required = fresh;
    };
    where.addEventListener('change', () => { file = null; have.textContent = 'None chosen'; have.className = 'muted'; sync(); });
    mode.addEventListener('change', sync); sync();
    const d = modal(ct ? 'Choose a disk' : 'Add drive', opts.length ? form([field('Where', where), ...Object.values(rows), ct ? null : field('Connected as', bus)], async () => {
      const k = where.value, base = { kind: k, bus: bus.value };
      if (k === 'drive') out = { ...base, path: drive.value };
      else if (k === 'clone') out = { ...base, ...clone.get() };
      else if (k === 'san') out = { ...base, connection: conn.value };
      else if (mode.value === 'old') {
        if (!file) throw new Error('choose a file first');
        out = { ...base, ...file, format: formatOf(file.file) };
      } else {
        const b = Math.round(Number(size.value) * GB / MB) * MB, p = name.value.trim(), later = p.includes('{'), at = k === 'file' ? { storage: place.value } : { path: part.value };
        if (!later) await api('POST', k === 'file' ? `/storages/${place.value}/disk` : `/clients/${c.id}/local-disk`, { device: part.value, path: p, format: format.value, bytes: b });
        out = { ...base, ...at, file: p, format: format.value, ...(later ? { bytes: b } : {}) };
      }
      d.close();
    }, ct ? 'Use this disk' : 'Add drive', [button('Cancel', () => d.close())]) : [h('p', {}, (c ? `This ${kindOf(c)} has no drive that can be used, and no` : 'No') + ' storage or connection is set up. Add one on the server, under Storage and devices.'), h('div', { class: 'actions' }, button('Close', () => d.close()))]);
    d.addEventListener('close', () => resolve(out));
  });
}

// diskEditor is the list of drives of a VM in a form. get returns it, mark is called after each change.
// vm has the id and config of the VM, and can have a fileName for new disks. With fixed, only discs can be changed.
// Without a client c, it is for a VM profile. usb of vm is its usbEditor.
export function diskEditor(c, state, mark, refresh, vm) {
  const had = vm.config.disks, fileName = vm.fileName || (n => `vm/${c.name}-disk${n}.qcow2`);
  let disks = structuredClone(had);
  const box = h('div', { class: 'disks' });
  const saved = d => c && d.id && had.some(x => x.id === d.id);
  const change = f => { f(); mark(); draw(); };
  const setDisc = async (d, disc) => {
    const next = { id: d.id, cdrom: true, ...disc };
    if (!saved(d)) return change(() => { disks[disks.indexOf(d)] = next; });
    try {
      await api('PUT', `/clients/${c.id}/media/${d.id}?vm=${vm.id}`, next);
      disks[disks.indexOf(d)] = next; draw();
      toast(disc.kind ? 'Disc inserted' : 'Disc ejected');
    } catch (e) { toast(e.message, true); }
    refresh();
  };
  const draw = () => box.replaceChildren(...(disks.length ? disks.map((d, i) => h('div', { class: 'disk' },
    h('span', { class: 'num muted' }, `${i + 1}.`),
    h('div', { class: 'what' }, h('div', {}, diskText(state(), c, d)), h('div', { class: 'muted' }, [diskKind(d), d.kind !== 'lent' && d.format && d.format.toUpperCase(), d.bytes && `${bytes(d.bytes)}, made at the first start`, d.computer && `computer name ${d.computer}`].filter(Boolean).join(', '))),
    d.cdrom ? [button(d.kind ? 'Change disc' : 'Insert disc', async () => { const x = await discDialog(state(), c, 'Insert a disc'); if (x) setDisc(d, x); }), d.kind ? button('Eject', () => setDisc(d, {})) : null]
      : vm.fixed ? null : select(d.bus, [['sata', 'SATA'], ['virtio', 'VirtIO (faster, needs driver)']], { 'aria-label': 'Connected as', onchange: e => { d.bus = e.target.value; mark(); } }),
    saved(d) && !d.cdrom && d.kind !== 'lent' ? button('Partitions', () => openPartitions(c, d.kind === 'drive' ? d.path : `vm:${vm.id ? vm.id + '/' : ''}${d.id}`, `Partitions of ${diskText(state(), c, d)}`), '', { title: 'What is on it, and how full it is' }) : null,
    vm.fixed ? null : [button('Up', () => change(() => disks.splice(i - 1, 0, ...disks.splice(i, 1))), '', { disabled: i === 0, 'aria-label': 'Start from this earlier' }),
    button('Down', () => change(() => disks.splice(i + 1, 0, ...disks.splice(i, 1))), '', { disabled: i === disks.length - 1, 'aria-label': 'Start from this later' }),
    button('Remove', () => change(() => disks.splice(i, 1)), 'danger')])) : [h('p', { class: 'muted' }, 'The VM has no drives.')]));
  draw();
  const add = button('Add', () => {
    const d = modal('Add hardware', [h('div', { class: 'picks' },
      button('Hard disk', async () => { d.close(); const x = await addDrive(state(), c, [...disks, ...(c?.vms || []).flatMap(v => v.config.disks.filter(x => x.kind !== 'drive'))], fileName); if (x) change(() => disks.push(x)); }, '', { title: 'A drive, a file or block storage' }),
      button('CD/DVD drive', async () => { d.close(); const x = await discDialog(state(), c, 'Insert a disc into the new drive'); change(() => disks.push({ cdrom: true, ...x })); }),
      vm.usb ? button('Connect shared USB', () => { d.close(); vm.usb.add(); }, '', { title: 'Plugged into this client, another client or the server' }) : null),
    h('div', { class: 'actions' }, button('Cancel', () => d.close()))]);
  });
  return {
    el: panel('Drives', h('div', { class: 'in' }, h('p', { class: 'muted', style: 'margin-top:0' }, 'The VM starts from the first one that has a system on it.', vmOn(c, vm.id) ? ' Discs can be changed while it runs, other changes wait for its next start.' : ''), box, vm.fixed ? null : add)),
    get: () => disks,
    // Whole drives that the VM did not have before, for the warning.
    added: () => disks.filter(d => d.kind === 'drive' && !had.some(x => x.kind === 'drive' && x.path === d.path)),
  };
}

// storageIdentity shows what the client is called towards a NAS or SAN.
export function storageIdentity(c, refresh) {
  const edit = () => {
    const key = text(c.storageKey, { maxlength: 63, class: 'mono' });
    const d = modal('Change the storage ID', form([h('p', { class: 'lead' }, 'Give a new PC the ID of the one it replaces, and it gets that PC\'s disks. Leave it empty for the PC\'s own ID.'), field('Storage ID', key)], async () => {
      await api('PUT', `/clients/${c.id}/storage-key`, { key: key.value });
      d.close(); toast('Storage ID saved'); refresh();
    }, 'Save', [button('Cancel', () => d.close())]));
  };
  return h('p', { class: 'muted' }, `Storage ID of this ${kindOf(c)}, which {id} stands for: `, h('span', { class: 'mono' }, c.storageKey), ' ', button('Change', edit, 'link'));
}

// reserved tells about disks that stay reserved for a client that is gone.
export const reserved = (c, refresh) => c.online || !c.uses.length ? null : h('div', { class: 'note' }, h('span', {}, `This client was not shut down properly, or its connection is lost. ${c.uses.map(u => u.label).join(', ')} ${c.uses.length > 1 ? 'stay' : 'stays'} reserved for it until it is back.`),
  button('Release', async () => {
    if (!await confirmBox('Release the disks', 'Do this only when the client is turned off. If its VM or container still runs and another one uses the same disk, the data on it is destroyed.', 'Release', true)) return;
    try { await api('DELETE', `/clients/${c.id}/disk-use`); } catch (e) { toast(e.message, true); }
    refresh();
  }));
