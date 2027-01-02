// Files between this computer and a client: dropped on a screen or chosen with
// a button, and back with "Get file".
import { h, api, toast, sentence, bytes, when, button, table, meter, field, text, check, form, modal, confirmBox } from './ui.js';
import { send, uploadDialog } from './storage.js';
import { count } from './groups.js';

const MAX_DRIVE_FILE = 2 ** 32 - 1; // of the file system on the extra drive

// dropped lists what was dropped, with the contents of folders: [{ path, file }], and { path } for an empty folder.
// It looks at the drop before it waits for anything, because that is gone afterwards.
export function dropped(data) {
  const entries = [...data.items].filter(x => x.kind === 'file').map(x => x.webkitGetAsEntry?.() || x.getAsFile()).filter(Boolean);
  const walk = async (e, at) => {
    if (e instanceof File) return [{ path: e.name, file: e }];
    const path = at + e.name;
    if (e.isFile) {
      try { return [{ path, file: await new Promise((ok, no) => e.file(ok, no)) }]; } catch { throw new Error(`${path} can't be read`); }
    }
    const reader = e.createReader(), kids = [];
    for (;;) {
      const part = await new Promise((ok, no) => reader.readEntries(ok, no)); // a hundred at a time
      if (!part.length) break;
      kids.push(...part);
    }
    const out = [];
    for (const k of kids) out.push(...await walk(k, path + '/'));
    return out.length ? out : [{ path }];
  };
  return Promise.all(entries.map(e => walk(e, ''))).then(l => l.flat());
}

// choose asks for files with the browser's own dialog.
const choose = () => new Promise(resolve => {
  const i = h('input', { type: 'file', multiple: true });
  i.addEventListener('change', () => resolve([...i.files].map(f => ({ path: f.name, file: f }))));
  i.addEventListener('cancel', () => resolve([]));
  i.click();
});

const q = o => new URLSearchParams(Object.entries(o).filter(([, v]) => v !== undefined)).toString();
const url = (c, path, o) => `/clients/${c.id}/${path}?${q(o)}`;
const top = p => p.split('/')[0];
const tops = items => [...new Set(items.map(x => top(x.path)))];
const totalOf = items => items.reduce((n, x) => n + (x.file?.size || 0), 0);
const describe = items => { const t = tops(items); return `${t.length === 1 ? t[0] : count(t.length, 'item')} (${bytes(totalOf(items))})`; };

// ---- folders ----

// folderView shows the folders of a system, to choose one or to get files from.
// pick(path) is called with every folder that is opened, row(entry, path) makes the buttons of a row.
function folderView(c, at, places, { pick, row, files }) {
  const path = text('', { 'aria-label': 'Folder', spellcheck: 'false' }), list = h('div', { class: 'scroll folders' }), err = h('p', { class: 'err', role: 'alert', hidden: true });
  let now = null, turn = 0;
  async function open(dir) {
    const mine = ++turn;
    err.hidden = true;
    try {
      const a = await api('GET', url(c, 'files/list', { at, dir }));
      if (mine !== turn) return;
      now = a; path.value = a.path; pick?.(a.path);
      const rows = a.entries.filter(x => x.dir || files), join = name => (a.path === '' ? name : /[\\/]$/.test(a.path) ? a.path + name : a.path + (a.path.includes('\\') ? '\\' : '/') + name);
      list.replaceChildren(table(files ? ['Name', '#Size', 'Changed', ''] : ['Name'], [
        a.parent !== undefined ? h('tr', { class: 'go', onclick: () => open(a.parent) }, h('td', { colspan: 4 }, h('button', { type: 'button', class: 'link' }, 'Up one folder'))) : null,
        ...rows.map(x => h('tr', { class: x.dir ? 'go' : '', onclick: x.dir ? e => { if (!e.target.closest('.btn')) open(join(x.name)); } : null },
          h('td', {}, x.dir ? h('button', { type: 'button', class: 'link folder' }, x.name) : x.name),
          files ? [h('td', { class: 'num' }, x.dir ? '' : bytes(x.size)), h('td', {}, a.path === '' ? '' : when(x.time)), h('td', { class: 'num' }, a.path === '' ? null : row(x, a.path))] : null)),
        a.more ? h('tr', {}, h('td', { colspan: 4, class: 'muted' }, 'There are more. Type the path of a folder above to get there.')) : null].filter(Boolean), files ? 'This folder is empty.' : 'No folders in here.'));
    } catch (e) { if (mine === turn) { err.textContent = sentence(e.message); err.hidden = false; } }
  }
  path.addEventListener('keydown', e => { if (e.key === 'Enter') { e.preventDefault(); open(path.value.trim()); } });
  const el = h('div', { class: 'folderview' }, h('div', { class: 'chips' }, places.map(p => button(p.name, () => open(p.path)))), h('div', { class: 'line' }, h('span', { class: 'wide' }, path), button('Open', () => open(path.value.trim()))), err, list);
  return { el, open, get path() { return path.value.trim(); }, reload: () => open(now?.path ?? places[0].path) };
}

// askPlace lets the person choose the folder. It resolves to { path, name } or null.
function askPlace(c, at, info, items, why) {
  return new Promise(resolve => {
    const places = info.places, ready = places.filter((p, i) => i < places.length - 1 || places.length === 1);
    let out = null;
    const name = 'place' + Math.random();
    const radio = (value, label, hint, on) => h('label', { class: 'check' }, h('input', { type: 'radio', name, value, checked: on }), h('span', {}, label, hint ? h('div', { class: 'hint' }, hint) : null));
    const view = folderView(c, at, places, {}), box = h('div', { hidden: true }, view.el);
    const choices = [...ready.map((p, i) => radio(String(i), p.name, p.path, i === 0)), radio('-', 'Another folder', null, false)];
    const d = modal(`Send ${describe(items)}`, [why ? h('p', { class: 'fail', style: 'margin-top:0' }, sentence(why)) : null, form([
      h('div', { role: 'radiogroup', 'aria-label': 'Where to', onchange: e => { const other = e.target.value === '-'; box.hidden = !other; if (other && !view.path) view.open(ready[0].path); } }, h('p', { style: 'margin:0 0 4px' }, info.user ? `Where should it go? It will belong to ${info.user}.` : 'Where should it go?'), choices), box], async () => {
      const v = d.querySelector('input[type=radio]:checked').value;
      if (v === '-') { if (!view.path) throw new Error('choose a folder first'); out = { path: view.path, name: view.path }; } else out = ready[v];
      d.close();
    }, 'Send')], { question: true });
    d.addEventListener('close', () => resolve(out));
  });
}

// ---- sending ----

// progress is a small box that stays while files travel, so that the screen can still be used.
function progress(title, cancel) {
  const body = h('div', { class: 'in' }), stop = button('Cancel', cancel, 'danger');
  const el = h('section', { class: 'panel xfer', role: 'status' }, h('header', {}, h('h3', {}, title), h('span', { class: 'sp' }), stop), body);
  const home = document.getElementById('toasts');
  home.prepend(el);
  return { set: (...x) => body.replaceChildren(...x.filter(Boolean)), busy: on => { stop.disabled = on; }, close: () => el.remove() };
}

// replaceOrSkip asks what to do with what exists already. of is how many there are to send.
async function replaceOrSkip(exist, place, of) {
  return new Promise(resolve => {
    let out = null;
    const pick = v => { out = v; d.close(); }, one = exist.length === 1, folders = exist.some(x => x.dir);
    const d = modal(one ? `${exist[0].name} exists already` : `${exist.length} of these exist already`, [h('p', { style: 'margin-top:0' }, one ? `In ${place} there is already ${exist[0].dir ? 'a folder' : 'a file'} with this name${exist[0].dir ? '' : `, ${bytes(exist[0].size)}, changed ${when(exist[0].time)}`}.` : `In ${place}:`),
      one ? null : h('ul', {}, exist.slice(0, 8).map(x => h('li', {}, x.name)), exist.length > 8 ? h('li', {}, `and ${exist.length - 8} more`) : null),
      folders ? h('p', {}, 'In a folder, files with the same name are replaced. The others in there stay.') : null,
      h('div', { class: 'actions' }, button('Cancel', () => d.close()), exist.length < of ? button('Send only the others', () => pick('skip')) : null, button('Replace', () => pick('replace'), 'danger'))], { question: true });
    d.addEventListener('close', () => resolve(out));
  });
}

async function run(c, at, name, place, items, replace) {
  const files = items.filter(x => x.file), empty = items.filter(x => !x.file), total = totalOf(items);
  const t = await api('POST', url(c, 'transfers', { at }), { dir: place.path, place: place.name, names: tops(items).slice(0, 200), count: files.length, replace });
  let job = null, canceled = false, done = 0, began = Date.now(), failed = null;
  const box = progress(`Sending to ${name}`, () => { canceled = true; job?.abort(); });
  const leave = e => { e.preventDefault(); };
  addEventListener('beforeunload', leave);
  try {
    for (const x of empty) { if (canceled) break; await api('POST', `/clients/${c.id}/transfers/${t.id}/folder`, { name: x.path }); }
    for (const [i, x] of files.entries()) {
      if (canceled) break;
      const draw = n => {
        const all = done + n, secs = (Date.now() - began) / 1000, left = secs > 3 && all > total / 50 ? (total - all) * secs / all : 0;
        box.set(meter(x.path, files.length > 1 ? `${i + 1} of ${files.length}` : '', total ? all / total : 1), h('div', { class: 'muted' }, `${bytes(all)} of ${bytes(total)}${left > 5 ? `, about ${left < 90 ? `${Math.ceil(left)} s` : `${Math.round(left / 60)} min`} left` : n && n === x.file.size ? ', checking' : ''}`));
      };
      draw(0);
      job = send(`/api/clients/${c.id}/transfers/${t.id}?${q({ name: x.path, time: x.file.lastModified })}`, x.file, draw);
      await job.done;
      done += x.file.size;
    }
  } catch (e) { if (!e.canceled) failed = e; }
  box.busy(true); box.set(h('div', {}, at.startsWith('vm:') && place.path === '/' ? 'Putting the drive into the VM...' : 'Finishing...'));
  try { await api('POST', `/clients/${c.id}/transfers/${t.id}/end`, { canceled: canceled && !failed }); } catch (e) { failed ||= e; }
  removeEventListener('beforeunload', leave);
  box.close();
  if (failed) throw failed;
  return !canceled;
}

// sendFiles does everything from the question where to put it to the last message. items is what
// was dropped, or nothing to ask for files. point is where on the screen, as parts of its size.
export async function sendFiles({ s, c, at, name, refresh, items, point }) {
  try {
    if (!at) { // the client's own screen: it has no files of its own
      const files = items?.filter(x => x.file).map(x => x.file);
      if (files && !files.length) return;
      if (files?.length && items.some(x => x.path.includes('/'))) toast('The folder itself is left out here, only its files are sent');
      await uploadDialog(s.storages, { title: 'Upload to the server\'s storage', given: files }); refresh(); return;
    }
    items ||= await choose();
    if (!items.length) return;
    const info = await api('GET', url(c, 'files', { at, x: point?.x, y: point?.y }));
    if (info.kind === 'drive') { await toDrive(c, at, name, items); return; }
    let place = info.under, why = '';
    for (;;) {
      place ||= await askPlace(c, at, info, items, why);
      if (!place) return;
      let found;
      try { found = await api('POST', url(c, 'files/check', { at }), { dir: place.path, names: tops(items).slice(0, 2000) }); } catch (e) { why = `${place.name}: ${e.message}`; place = null; continue; }
      if (found.free && found.free < totalOf(items)) { why = `${place.name} has only ${bytes(found.free)} free`; place = null; continue; }
      let replace = false, go = items;
      if (found.exist.length) {
        const a = await replaceOrSkip(found.exist, place.name, tops(items).length);
        if (!a) return;
        if (a === 'replace') replace = true; else { const not = new Set(found.exist.map(x => x.name)); go = items.filter(x => !not.has(top(x.path))); }
        if (!go.length) return;
      }
      if (await run(c, at, name, place, go, replace)) toast(`Sent to ${place.name}: ${describe(go)}`);
      refresh();
      return;
    }
  } catch (e) { toast(e.message, true); refresh(); }
}

// A VM without our agent gets the files on a small drive.
async function toDrive(c, at, name, items) {
  const big = items.find(x => x.file?.size > MAX_DRIVE_FILE);
  if (big) throw new Error(`${big.path} is larger than 4 GB, and the extra drive can't hold such a file. Put it on a storage of the server instead`);
  if (!await confirmBox(`Send ${describe(items)}`, h('div', {}, h('p', { style: 'margin-top:0' }, `Our agent does not run in ${name}, so the files are put on a small extra drive named FILES. It appears in the VM like a USB drive, also during a Windows installation.`),
    h('p', {}, 'The drive goes away when the VM is shut down. Copy the files from it to where you want to keep them.')), 'Send')) return;
  const drive = `/clients/${c.id}/files/drive?${q({ at })}`;
  await api('POST', drive, { in: false, need: totalOf(items) });
  let done = false;
  try {
    const found = await api('POST', url(c, 'files/check', { at }), { dir: '/', names: tops(items).slice(0, 2000) });
    let go = items, replace = false;
    if (found.exist.length) {
      const a = await replaceOrSkip(found.exist, 'the drive', tops(items).length);
      if (a === 'replace') replace = true; else go = a ? items.filter(x => !found.exist.some(y => y.name === top(x.path))) : [];
    }
    if (go.length) { done = true; if (await run(c, at, name, { path: '/', name: 'the extra drive' }, go, replace)) toast(`Sent to the drive FILES in the VM: ${describe(go)}`); }
  } finally { if (!done) await api('POST', drive, { in: true }); }
}

// ---- getting ----

function download(c, at, dir, name) {
  const a = h('a', { href: `/api/clients/${c.id}/files/get?${q({ at, dir, name })}`, download: '' });
  document.body.append(a); a.click(); a.remove();
}
const getRow = (c, at) => (x, dir) => button(x.dir ? 'Get as ZIP' : 'Get', () => { download(c, at, dir, x.name); toast(`The browser saves ${x.name}${x.dir ? '.zip' : ''}`); }, '', { 'aria-label': `Get ${x.name}` });

export async function getFiles({ c, at, name }) {
  try {
    const info = await api('GET', url(c, 'files', { at }));
    if (info.kind === 'drive') return fromDrive(c, at, name);
    const view = folderView(c, at, info.places, { files: true, row: getRow(c, at) });
    const d = modal(`Get files from ${name}`, [h('p', { style: 'margin-top:0' }, `The files are saved where your browser puts downloads.${info.user ? ` You see what ${info.user} can see.` : ''}`), view.el, h('div', { class: 'actions' }, button('Close', () => d.close(), 'primary'))], { question: true });
    d.classList.add('wide');
    view.open(info.places[0].path);
  } catch (e) { toast(e.message, true); }
}

function fromDrive(c, at, name) {
  const drive = `/clients/${c.id}/files/drive?${q({ at })}`, body = h('div');
  let out = false;
  const step = async (b, f) => { b.disabled = true; try { await f(); } catch (e) { toast(e.message, true); } b.disabled = false; };
  const d = modal(`Get files from ${name}`, body, { question: true });
  d.classList.add('wide');
  const first = () => body.replaceChildren(h('p', { style: 'margin-top:0' }, `Our agent does not run in ${name}, so files come out on a small extra drive named FILES, which works like a USB drive.`),
    h('ol', {}, h('li', {}, 'Put the drive into the VM, if it is not there yet. ', button('Put it in', e => step(e.currentTarget, async () => { await api('POST', drive, { in: true }); toast('The drive FILES is in the VM'); }))),
      h('li', {}, 'In the VM, copy your files onto the drive FILES. Then eject it there, so that everything is written.'),
      h('li', {}, 'Take the drive out and choose the files. ', button('Show the files', e => step(e.currentTarget, async () => { await api('POST', drive, { in: false }); out = true; second(); }), 'primary'))),
    h('div', { class: 'actions' }, button('Close', () => d.close())));
  const second = () => {
    const view = folderView(c, at, [{ name: 'Top of the drive', path: '/' }], { files: true, row: getRow(c, at) });
    body.replaceChildren(h('p', { style: 'margin-top:0' }, 'The files are saved where your browser puts downloads. Close this window when they have arrived. The drive then goes back into the VM.'), view.el,
      h('div', { class: 'actions' }, button('Put the drive back and close', e => step(e.currentTarget, async () => { await api('POST', drive, { in: true }); out = false; d.close(); }), 'primary')));
    view.open('/');
  };
  d.addEventListener('close', () => { if (out) api('POST', drive, { in: true }).catch(e => toast(e.message, true)); });
  first();
}
