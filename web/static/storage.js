// Storage: the page of the server, browsing files and uploading them.
import { h, api, toast, bytes, when, button, panel, table, field, text, select, check, form, modal, confirmBox, sentence } from './ui.js';

const usable = l => l.filter(t => t.live.online && t.use !== 'backups');
const join = (folder, name) => folder ? `${folder}/${name}` : name;
const fits = (name, accept) => !accept || accept.some(x => name.toLowerCase().endsWith(x));

// ---- upload ----

// XMLHttpRequest, because fetch can't tell how much was sent.
function send(url, file, progress) {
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
export function uploadDialog(storages, { storage, folder = '', accept, one, title = 'Upload files' } = {}) {
  return new Promise(resolve => {
    const out = [], places = usable(storages);
    let job = null, stopped = false, busy = false;
    if (!places.length) { toast('No storage for files is available. Add one under Server, Storage', true); resolve(out); return; }
    const file = h('input', { type: 'file', multiple: !one, required: true, accept: accept?.join(',') });
    const place = select(places.some(t => t.id === storage) ? storage : places[0].id, places.map(t => [t.id, `${t.name} (${bytes(t.live.free)} free)`]));
    const dir = text(folder, { maxlength: 200, placeholder: 'Top folder' });
    const bar = h('div', { class: 'f' }), what = h('span', {}), num = h('span', { class: 'num' });
    const meter = h('div', { class: 'meter', hidden: true, style: 'margin-top:14px' }, h('div', { class: 'l' }, what, num), h('div', { class: 't' }, bar));
    const warn = e => e.preventDefault();
    const cancel = button('Cancel', () => { stopped = true; if (job) job.abort(); else d.close(); });
    const f = form([field(one ? 'File' : 'Files', file, accept ? `Files of type ${accept.join(', ')}` : null), field('Storage', place), field('Folder', dir, 'Optional. A new folder is made when it does not exist.'), meter], async () => {
      const files = [...file.files], target = dir.value.trim().replaceAll('\\', '/').replace(/^\/+|\/+$/g, '');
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
  if (id) load(); else body.append(h('p', { class: 'muted' }, 'No storage for files is available. Add one under Server, Storage.'));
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

async function editStorage(st, refresh) {
  const isNew = !st;
  st = st || { name: '', kind: 'usb', relay: false };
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

const draw = (s, { refresh }) => [
  panel('Storage for ISO files and backups', table(['Name', 'Type', 'Location', 'Used for', 'State', 'Clients read it', '#ISOs', ''], s.storages.map(t => h('tr', {},
    h('td', {}, t.name), h('td', {}, kinds[t.kind]), h('td', {}, t.kind === 'usb' ? `${bytes(t.live.free)} free of ${bytes(t.live.total)}` : t.kind === 'nfs' ? `${t.server}:${t.share}` : `\\\\${t.server}\\${t.share.replaceAll('/', '\\')}`),
    h('td', {}, uses[t.use || '']), h('td', {}, h('span', { class: 'st' }, h('span', { class: 'dot ' + (t.live.online ? 'run' : 'err') }), t.live.online ? 'Available' : t.live.error || 'Checking')),
    h('td', {}, t.live.viaServer ? 'Relayed by this server' : t.kind === 'usb' ? 'NFS from this server' : 'Directly'), h('td', { class: 'num' }, t.live.isos.length),
    h('td', {}, h('div', { class: 'actions', style: 'margin:0' }, usable([t]).length ? button('Files', () => showFiles(s.storages, t, refresh)) : null, button('Edit', () => editStorage(t, refresh)), button('Remove', async () => {
      if (!await confirmBox('Remove storage', `"${t.name}" is removed from this list. The files on it are not touched.`, 'Remove', true)) return;
      try { await api('DELETE', '/storages/' + t.id); refresh(); } catch (e) { toast(e.message, true); }
    }, 'danger'))))), 'No storage yet. Plug a USB drive into the server, or add a NAS or Windows share.'),
    button('Look for new files', async () => { await api('POST', '/storages/rescan'); toast('Checking all storages'); }), button('Upload', async () => { if ((await uploadDialog(s.storages)).length) refresh(); }), button('Add storage', () => editStorage(null, refresh), 'primary')),
  panel('ISO files', table(['File', 'Storage', '#Size'], s.storages.flatMap(t => t.live.isos.map(i => h('tr', {}, h('td', {}, i.path), h('td', {}, t.name), h('td', { class: 'num' }, bytes(i.size))))), 'No ISO files found.'))];

export const storagePage = {
  open(el, ctx) { return { update: s => ctx.swap(el, draw(s, ctx)) }; },
};
