// Storage: the page of the server, browsing files and uploading them.
import { h, api, toast, bytes, when, button, panel, table, field, text, number, select, check, form, modal, confirmBox, sentence, meter } from './ui.js';
import { connectionsPanel } from './connections.js';

const usable = l => l.filter(t => t.live.online && t.use !== 'backups');
const join = (folder, name) => folder ? `${folder}/${name}` : name;
const fits = (name, accept) => !accept || accept.some(x => name.toLowerCase().endsWith(x));

// ---- upload ----

// XMLHttpRequest, because fetch can't tell how much was sent.
export function send(url, file, progress) {
  const x = new XMLHttpRequest();
  const done = new Promise((resolve, reject) => {
    x.upload.onprogress = e => progress(e.loaded);
    x.onload = () => {
      let d = {};
      try { d = JSON.parse(x.responseText); } catch { /* not ours */ }
      if (x.status === 200) resolve(d); else reject(new Error(d.error || `error ${x.status}`));
    };
    x.onerror = () => reject(new Error('the connection to the server was lost'));
    x.onabort = () => reject(Object.assign(new Error('canceled'), { canceled: true }));
    x.open('PUT', url);
    x.setRequestHeader('Content-Type', 'application/octet-stream');
    x.send(file);
  });
  return { done, abort: () => x.abort() };
}

// uploadDialog asks for files and where they go, and sends them. It resolves
// to the uploaded files as [{ storage, path, size }].
//   storage, folder: preselected. accept: ['.iso', '.msu'], or nothing for any file
//   one: a single file
export function uploadDialog(storages, { storage, folder = '', accept, one, title = 'Upload files', given } = {}) {
  return new Promise(resolve => {
    const out = [], places = usable(storages);
    let job = null, stopped = false, busy = false;
    if (!places.length) { toast('No storage for files is available. Add one on the server, under Storage and devices', true); resolve(out); return; }
    const file = h('input', { type: 'file', multiple: !one, required: true, accept: accept?.join(',') });
    const place = select(places.some(t => t.id === storage) ? storage : places[0].id, places.map(t => [t.id, `${t.name} (${bytes(t.live.free)} free)`]));
    const dir = text(folder, { maxlength: 200, placeholder: 'Top folder' });
    const bar = h('div', { class: 'f' }), what = h('span', {}), num = h('span', { class: 'num' });
    const meter = h('div', { class: 'meter', hidden: true, style: 'margin-top:14px' }, h('div', { class: 'l' }, what, num), h('div', { class: 't' }, bar));
    const warn = e => e.preventDefault();
    const cancel = button('Cancel', () => { stopped = true; if (job) job.abort(); else d.close(); });
    const f = form([given ? field('Files', h('div', { style: 'padding-top:6px' }, given.length > 3 ? `${given.length} files` : given.map(x => x.name).join(', '))) : field(one ? 'File' : 'Files', file, accept ? `Files of type ${accept.join(', ')}` : null), field('Storage', place), field('Folder', dir, 'Optional. A new folder is made when it does not exist.'), meter], async () => {
      const files = given || [...file.files], target = dir.value.trim().replaceAll('\\', '/').replace(/^\/+|\/+$/g, '');
      const wrong = files.find(x => !fits(x.name, accept));
      if (wrong) throw new Error(`"${wrong.name}" is not a file of type ${accept.join(', ')}`);
      stopped = false; busy = true;
      window.addEventListener('beforeunload', warn);
      for (const i of [file, place, dir]) i.disabled = true;
      try {
        for (const [n, x] of files.entries()) {
          const path = join(target, x.name), base = `/storages/${place.value}`;
          const { exists } = await api('POST', base + '/upload-check', { path, size: x.size });
          if (stopped) { d.close(); return; }
          if (exists && !await confirmBox('Replace the file', `"${path}" is already on this storage.`, 'Replace', true)) continue;
          const began = Date.now();
          what.textContent = files.length > 1 ? `${x.name} (${n + 1} of ${files.length})` : x.name;
          const show = sent => {
            const s = (Date.now() - began) / 1000, rate = sent / s;
            bar.style.width = `${x.size ? sent / x.size * 100 : 100}%`;
            num.textContent = sent >= x.size ? 'Finishing' : `${bytes(sent)} of ${bytes(x.size)}` + (s > 2 ? `, ${bytes(rate)}/s` : '');
          };
          show(0); meter.hidden = false;
          job = send(`/api${base}/files?path=${encodeURIComponent(path)}${exists ? '&replace=1' : ''}`, x, show);
          const r = await job.done;
          job = null;
          out.push({ storage: place.value, path: r.path, size: x.size });
        }
        toast(out.length === 1 ? `${out[0].path} uploaded` : `${out.length} files uploaded`);
        d.close();
      } catch (e) {
        if (!e.canceled) throw e;
        d.close();
      } finally {
        job = null; busy = false; meter.hidden = true;
        window.removeEventListener('beforeunload', warn);
        for (const i of [file, place, dir]) i.disabled = false;
      }
    }, 'Upload', [cancel]);
    const d = modal(title, f);
    d.addEventListener('cancel', e => { if (busy) e.preventDefault(); }); // the Esc key
    d.addEventListener('close', () => resolve(out));
  });
}

// uploadButton is for other pages. done gets each uploaded file.
export const uploadButton = (label, storages, { done, ...opt } = {}) =>
  button(label, async () => { for (const f of await uploadDialog(storages, opt)) await done?.(f); });

// ---- browse ----

// browse shows the folders of a storage in el. pick makes files selectable.
function browser(storages, { storage, accept, pick, remove, note }) {
  const el = h('div', {}), places = usable(storages);
  let id = places.some(t => t.id === storage) ? storage : places[0]?.id, folder = '', turn = 0;
  const place = places.length > 1 ? select(id, places.map(t => [t.id, t.name]), { 'aria-label': 'Storage', onchange: () => { id = place.value; folder = ''; load(); } }) : null;
  const body = h('div', { class: 'files' });
  const open = f => () => { folder = f; load(); };
  const crumbs = () => h('div', { class: 'crumbs' }, button('Top folder', open(''), 'link'),
    folder ? folder.split('/').map((n, i, a) => [' / ', button(n, open(a.slice(0, i + 1).join('/')), 'link')]) : null);
  async function load() {
    const mine = ++turn;
    try {
      const { entries } = await api('GET', `/storages/${id}/files?path=${encodeURIComponent(folder)}`);
      if (mine !== turn) return;
      const l = entries.filter(e => e.dir || fits(e.name, accept));
      body.replaceChildren(crumbs(), table(['Name', 'Changed', '#Size', ''], l.map(e => h('tr', {},
        h('td', {}, e.dir ? button(e.name + '/', open(join(folder, e.name)), 'link') : e.name), h('td', { class: 'muted' }, e.dir ? '' : when(e.modified)),
        h('td', { class: 'num' }, e.dir ? '' : bytes(e.size)),
        h('td', { class: 'num' }, !e.dir && pick ? button('Choose', () => pick({ storage: id, path: join(folder, e.name), size: e.size }), 'primary') : null,
          remove ? button('Delete', () => remove(id, join(folder, e.name), load), 'danger') : null))), accept ? `No files of type ${accept.join(', ')} here.` : 'This folder is empty.'));
    } catch (e) {
      if (mine === turn) body.replaceChildren(crumbs(), h('p', { class: 'err' }, sentence(e.message)));
    }
  }
  el.append(...[note && h('p', { class: 'lead' }, note), place && h('div', { class: 'line' }, place), body].filter(Boolean));
  if (id) load(); else body.append(h('p', { class: 'muted' }, 'No storage for files is available. Add one on the server, under Storage and devices.'));
  return { el, load, at: () => ({ storage: id, folder }) };
}

// pickFile lets the administrator choose a file on a storage, or upload one.
// It resolves to { storage, path, size }, or null.
export function pickFile(storages, { title = 'Choose a file', accept, storage, note } = {}) {
  return new Promise(resolve => {
    let chosen = null;
    const take = f => { chosen = f; d.close(); };
    const b = browser(storages, { storage, accept, note, pick: take });
    const d = modal(title, [b.el, h('div', { class: 'actions' }, button('Upload a file', async () => {
      const [f] = await uploadDialog(storages, { ...b.at(), accept, one: true });
      if (f) take(f);
    }), button('Cancel', () => d.close()))]);
    d.classList.add('wide');
    d.addEventListener('close', () => resolve(chosen));
  });
}

function showFiles(storages, t, refresh) {
  const remove = async (id, path, load) => {
    if (!await confirmBox('Delete', `"${path}" is deleted from ${t.name}. This can't be undone.`, 'Delete', true)) return;
    try { await api('DELETE', `/storages/${id}/files?path=${encodeURIComponent(path)}`); toast(`${path} deleted`); refresh(); } catch (e) { toast(e.message, true); }
    load();
  };
  const b = browser([t], { remove });
  const d = modal(`Files on ${t.name}`, [b.el, h('div', { class: 'actions' }, button('Upload', async () => {
    await uploadDialog(storages, b.at()); b.load(); refresh();
  }), button('Close', () => d.close()))]);
  d.classList.add('wide');
}

// ---- the page ----

const uses = { '': 'Files and backups', files: 'Files only', backups: 'Backups only' };
const kinds = { usb: 'Drive in this server', nfs: 'NFS share', cifs: 'Windows share' };

// preset fills in the dialog for a new storage.
async function editStorage(st, refresh, preset) {
  const isNew = !st;
  st = st || { name: '', kind: 'usb', relay: false, ...preset };
  const drives = await api('GET', '/usb-drives').catch(() => []);
  if (st.fsUuid && !drives.some(d => d.fsUuid === st.fsUuid)) drives.push({ fsUuid: st.fsUuid, label: 'Current drive', model: 'not plugged in', size: 0, fsType: '' });
  const name = text(st.name, { required: true, maxlength: 60 });
  const kind = select(st.kind, Object.entries(kinds), { disabled: !isNew });
  const drive = drives.length ? select(st.fsUuid, drives.map(d => [d.fsUuid, `${d.label || d.device}, ${d.model || 'drive'}, ${bytes(d.size)} ${d.fsType}${d.usb ? '' : ' (internal)'}`]))
    : h('div', { class: 'muted' }, 'No drive found. Plug a USB drive into the server and open this dialog again.');
  const server = text(st.server, { placeholder: '10.77.0.5' }), share = text(st.share);
  const user = text(st.user), pass = h('input', { type: 'password', autocomplete: 'new-password', placeholder: st.hasPassword ? 'Unchanged' : '' }), domain = text(st.domain);
  const vers = select(st.smbVersion || '', [['', 'Automatic'], ['3.1.1', 'SMB 3.1.1'], ['3.0', 'SMB 3.0'], ['2.1', 'SMB 2.1'], ['2.0', 'SMB 2.0'], ['1.0', 'SMB 1.0 (old devices)']]);
  const relay = check('Relay through this server', st.relay);
  const use = select(st.use || '', [['', 'Files (ISOs, packages) and backups'], ['files', 'Only files: ISOs and packages'], ['backups', 'Only backups']]);
  const shareRow = field('Share', share);
  const rows = { drive: field('Drive', drive, 'It is only read, except during an upload or a backup.'), server: field('Server', server), share: shareRow, user: field('User', user, 'Leave empty for guest access.'), pass: field('Password', pass), domain: field('Domain', domain), vers: field('Protocol', vers) };
  const relayRow = field('Access', h('div', {}, relay, h('div', { class: 'hint' }, 'Use this when clients can\'t reach the share themselves, for example a NAS on another network that only this server is connected to.')));
  const sync = () => {
    const k = kind.value;
    rows.drive.hidden = k !== 'usb'; rows.server.hidden = rows.share.hidden = k === 'usb'; relayRow.hidden = k === 'usb';
    for (const n of ['user', 'pass', 'domain', 'vers']) rows[n].hidden = k !== 'cifs';
    for (const r of [...Object.values(rows), relayRow]) r.style.display = r.hidden ? 'none' : '';
    share.placeholder = k === 'nfs' ? '/volume1/iso' : 'iso';
  };
  kind.addEventListener('change', sync); sync();
  const d = modal(isNew ? 'Add storage' : 'Edit storage', form(
    [field('Name', name), field('Type', kind), ...Object.values(rows), relayRow, field('Used for', use)], async () => {
      const k = kind.value, body = { name: name.value, kind: k, use: use.value, relay: k !== 'usb' && relay.input.checked };
      if (k === 'usb') body.fsUuid = drive.value || ''; else Object.assign(body, { server: server.value.trim(), share: share.value.trim() });
      if (k === 'cifs') Object.assign(body, { user: user.value, password: pass.value, domain: domain.value, smbVersion: vers.value });
      await api(isNew ? 'POST' : 'PUT', '/storages' + (isNew ? '' : '/' + st.id), body);
      d.close(); toast('Storage saved'); refresh();
    }, isNew ? 'Add storage' : 'Save', [button('Cancel', () => d.close())]));
}

async function checkDrive(t, refresh) {
  if (!await confirmBox('Check the drive', `This repairs ${t.name} after a power cut or after it was unplugged during a backup or an upload. Nobody can use the drive until the check is done. It takes from seconds to several minutes.`, 'Check')) return;
  toast(`Checking ${t.name}`);
  try { await api('POST', `/storages/${t.id}/check`); toast(`${t.name} is fine now`); } catch (e) { toast(e.message, true); }
  refresh();
}

// ---- drives in the server ----

const fsNames = { ntfs: 'NTFS', vfat: 'FAT32', ext4: 'ext4', ext3: 'ext3', ext2: 'ext2', exfat: 'exFAT', xfs: 'XFS', btrfs: 'Btrfs', iso9660: 'ISO image', BitLocker: 'BitLocker', swap: 'Linux swap', crypto_LUKS: 'encrypted (LUKS)', LVM2_member: 'LVM' };
const content = p => [p.label && `"${p.label}"`, p.fsType ? fsNames[p.fsType] || p.fsType : 'Unknown or not formatted'].filter(Boolean).join(', ');
const driveName = d => `${d.model || 'Drive'}, ${bytes(d.size)}`;

// what: 'drive' for all of it, 'partition' or 'free'. x is the partition or the free space.
function formatDialog(d, what, x, refresh) {
  const room = what === 'drive' ? d.size - 2 * 2 ** 20 : x.size, GB = 2 ** 30;
  const size = what === 'partition' ? null : number('', { min: 0.1, step: 'any', max: Math.floor(room / GB * 100) / 100, placeholder: `All ${bytes(room)}` });
  const fs = select('ntfs', [['ntfs', 'NTFS'], ['ext4', 'ext4'], ['vfat', 'FAT32'], ['lvm', 'LVM thin storage, for root images']]), hint = h('div', { class: 'hint' });
  const hints = { ntfs: 'Windows PCs can read the drive too.', ext4: 'For a drive that stays in this server. Windows can\'t read it.', vfat: 'Everything can read it, but a file can\'t be larger than 4 GB. That rules out Windows ISOs and most drive backups.',
    lvm: 'Only for root images and the VMs that start from copies of them. Clients reach it over iSCSI or NVMe over TCP. It can\'t hold files or backups.' };
  const name = text('', { required: true, maxlength: 60, placeholder: 'For example ISO drive' });
  const use = select('', [['', 'Files (ISOs, packages) and backups'], ['files', 'Only files: ISOs and packages'], ['backups', 'Only backups']]), useRow = field('Used for', use);
  const sync = () => { hint.textContent = hints[fs.value]; useRow.style.display = fs.value === 'lvm' ? 'none' : ''; };
  fs.addEventListener('change', sync); sync();
  const lost = what === 'drive' ? d.parts : what === 'partition' ? [x] : [];
  const sure = what === 'free' ? null : check(what === 'drive' ? `Erase everything on ${driveName(d)}` : `Erase everything on ${x.device}, ${bytes(x.size)}`, false, { required: true });
  const warning = what === 'free' ? h('p', { class: 'lead' }, `The new partition goes into free space on ${driveName(d)}. The other partitions stay as they are.`)
    : h('div', { class: 'note warn' }, h('span', {}, h('strong', {}, what === 'drive' ? `${driveName(d)} is erased` : `${x.device} on ${driveName(d)} is erased`), d.serial ? ` (serial number ${d.serial}). ` : '. ',
      lost.some(p => p.fsType) ? `It holds now: ${lost.filter(p => p.fsType).map(p => `${content(p)}, ${bytes(p.size)}`).join('; ')}.` : 'No files that this server can recognize were found on it.'));
  const dlg = modal(what === 'free' ? 'New partition' : 'Erase and format', form([warning,
    field('Format', h('div', {}, fs, hint)), size && field('Size in GB', size, 'Leave it empty to use all the space. What is left can become another partition.'),
    field('Storage name', name), useRow, sure], async () => {
    toast(`Formatting ${driveName(d)}`);
    await api('POST', '/drives/format', { what, device: d.device, model: d.model, serial: d.serial, size: d.size, partition: what === 'partition' ? x.device : '', fsUuid: what === 'partition' ? x.fsUuid : '',
      start: what === 'free' ? x.start : 0, bytes: size?.value ? Math.round(Number(size.value) * GB) : 0, fsType: fs.value, name: name.value, use: use.value });
    dlg.close(); toast(`${name.value} is ready`); refresh();
  }, what === 'free' ? 'Make partition' : 'Erase and format', [button('Cancel', () => dlg.close())]));
}

function drivesPanel(s, drives, refresh) {
  const row = (d, x, free) => h('tr', { class: 'sub' }, h('td', {}, free ? 'Free space' : x.number ? `Partition ${x.number}` : 'Whole drive'), h('td', {}, free ? '' : x.system ? 'Part of the installed server' : content(x)), h('td', { class: 'num' }, bytes(x.size)),
    h('td', {}, free ? '' : s.storages.find(t => t.id === x.storageId)?.name || (x.poolId ? `${s.pools.find(t => t.id === x.poolId)?.name || 'Unknown'} (thin)` : '')),
    h('td', {}, d.blocked || x.storageId || x.poolId || x.system ? null : h('div', { class: 'actions tight' }, free ? button('New partition', () => formatDialog(d, 'free', x, refresh)) : [
      x.usable ? button('Use as storage', () => editStorage(null, refresh, { fsUuid: x.fsUuid, name: x.label }), 'primary') : null, x.number ? button('Format', () => formatDialog(d, 'partition', x, refresh)) : null])));
  return panel('Drives in this server', table(['Drive', 'Content', '#Size', 'Storage', ''], (drives || []).flatMap(d => [
    h('tr', {}, h('td', {}, h('strong', {}, d.model || 'Drive'), h('div', { class: 'muted' }, [d.device, d.usb ? 'USB' : 'internal', d.serial].filter(Boolean).join(', '))),
      h('td', {}, d.blocked ? sentence(d.blocked) : d.system ? 'The server is installed on this drive' : d.parts.length ? '' : 'Empty'), h('td', { class: 'num' }, bytes(d.size)), h('td', {}),
      h('td', {}, d.blocked || d.system ? null : h('div', { class: 'actions tight' }, button('Erase and format', () => formatDialog(d, 'drive', null, refresh), 'danger', { disabled: d.parts.some(p => p.storageId || p.poolId) })))),
    d.blocked ? [] : [...d.parts.map(p => row(d, p)), ...d.free.map(f => row(d, f, true))]])
  , drives ? 'No drive found.' : 'Looking for drives.'));
}

// Thin storages hold no files, only volumes for root images and their copies.
const poolsPanel = (s, refresh) => panel('LVM thin storage', table(['Name', 'State', 'Used', '#Root images', '#Copies', ''], s.pools.map(p => {
  const l = p.live, used = l.meta > 75 ? Math.max(l.percent, l.meta) : l.percent;
  return h('tr', {}, h('td', {}, h('strong', {}, p.name)), h('td', {}, h('span', { class: 'st' }, h('span', { class: 'dot ' + (l.online ? used >= 80 ? 'pause' : 'run' : 'err') }), l.online ? used >= 90 ? 'Too full for new copies' : used >= 80 ? 'Nearly full' : 'Available' : sentence(l.error || 'Checking'))),
    h('td', {}, l.online ? meter('', `${Math.round(used)}% of ${bytes(l.total)}`, used / 100) : ''), h('td', { class: 'num' }, s.images.flatMap(x => x.versions).filter(v => v.place === p.id).length), h('td', { class: 'num' }, s.copies.filter(k => k.place === p.id).length),
    h('td', {}, h('div', { class: 'actions tight' }, button('Remove', async () => {
      if (!await confirmBox('Remove the thin storage', `"${p.name}" is removed, and its drive can be used for something else.`, 'Remove', true)) return;
      try { await api('DELETE', '/pools/' + p.id); } catch (e) { toast(e.message, true); }
      refresh();
    }, 'danger'))));
}), ''));

// Where a storage is, in a few words.
const place = t => t.kind === 'usb' ? (t.live.viaServer ? 'Drive, relayed over HTTP' : 'Drive, shared over NFS') : `${kinds[t.kind]}${t.live.viaServer ? ' through this server' : ''}, ` + (t.kind === 'nfs' ? `${t.server}:${t.share}` : `\\\\${t.server}\\${t.share.replaceAll('/', '\\')}`);

const draw = (s, drives, { refresh }) => [
  panel('Storage for files and backups', table(['Name', 'Used for', 'State', '#Free', '#ISOs', ''], s.storages.map(t => h('tr', {},
    h('td', {}, h('strong', {}, t.name), h('div', { class: 'muted' }, place(t))),
    h('td', {}, uses[t.use || '']), h('td', {}, h('span', { class: 'st fail' + (t.live.online ? ' ok' : '') }, h('span', { class: 'dot ' + (t.live.online ? 'run' : 'err') }), t.live.online ? 'Available' : t.live.error ? sentence(t.live.error) : 'Checking')),
    h('td', { class: 'num' }, t.live.online && t.live.total ? `${bytes(t.live.free)} of ${bytes(t.live.total)}` : ''), h('td', { class: 'num' }, t.live.isos.length),
    h('td', {}, h('div', { class: 'actions', style: 'margin:0' }, usable([t]).length ? button('Files', () => showFiles(s.storages, t, refresh)) : null, t.kind === 'usb' && t.live.online ? button('Check', () => checkDrive(t, refresh)) : null, button('Edit', () => editStorage(t, refresh)), button('Remove', async () => {
      if (!await confirmBox('Remove storage', `"${t.name}" is removed from this list. The files on it are not touched.`, 'Remove', true)) return;
      try { await api('DELETE', '/storages/' + t.id); refresh(); } catch (e) { toast(e.message, true); }
    }, 'danger'))))), 'No storage yet. Plug a USB drive into the server, or add a NAS or Windows share.'),
    button('Look for new files', async () => { await api('POST', '/storages/rescan'); toast('Checking all storages'); }), button('Upload', async () => { if ((await uploadDialog(s.storages)).length) refresh(); }), button('Add storage', () => editStorage(null, refresh), 'primary')),
  connectionsPanel(s, refresh),
  s.pools.length ? poolsPanel(s, refresh) : null,
  drivesPanel(s, drives, refresh),
  panel('ISO files', table(['File', 'Storage', '#Size'], s.storages.flatMap(t => t.live.isos.map(i => h('tr', {}, h('td', {}, i.path), h('td', {}, t.name), h('td', { class: 'num' }, bytes(i.size))))), 'No ISO files found.'))];

export const storagePage = {
  open(el, ctx) {
    let state = null, drives = null, last = 0;
    const show = () => ctx.swap(el, draw(state, drives, ctx));
    return {
      update(s) {
        state = s; show();
        if (Date.now() - last < 4000) return;
        last = Date.now();
        api('GET', '/drives').then(l => { drives = l; if (el.isConnected) show(); }).catch(() => {});
      },
    };
  },
};
