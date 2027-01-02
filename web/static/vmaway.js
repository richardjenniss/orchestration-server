// A VM that isn't running can start on another client. There it is a guest: its
// settings stay with its own client, until it is returned or kept.
import { h, api, toast, bytes, sentence, button, panel, field, select, check, form, modal, confirmBox } from './ui.js';
import { runningVM, runningVMs, jobOf } from './client.js';
import { localParts } from './disks.js';
import { isHost } from './machines.js';

const clientOf = (s, id) => s.clients.find(x => x.id === id);
// Where the VM is now: on the page of its own client this is another client.
const guestAt = (c, v) => v.home ? { client: c.id, vm: v.id } : { client: v.away.client, vm: v.away.vm };
const vmLink = (id, vm, text) => h('a', { href: `#client/${id}/vm/${vm || 'first'}/summary` }, text);

async function attempt(f, refresh) { try { await f(); } catch (e) { toast(sentence(e.message), true); } await refresh(); }

// placePicker asks where copies of drives go. get returns it for the server, or null where there is no place.
function placePicker(s, c) {
  const stores = s.storages.filter(t => t.live.online && t.use !== 'backups').map(t => [`s:${t.id}`, `${t.name}, a storage of the server (${bytes(t.live.free)} free)`]), parts = localParts(c?.inventory).map(([p, l]) => [`p:${p}`, l]);
  const all = [...parts, ...stores], el = select(all[0]?.[0], all, { 'aria-label': 'Place of the copies' });
  return { el: all.length ? el : h('div', { class: 'hint' }, `${c?.name || 'That client'} has no drive with room for files, and the server has no storage that is connected.`), get: () => !all.length ? null : el.value.startsWith('s:') ? { storage: el.value.slice(2) } : { path: el.value.slice(2) } };
}

// startElsewhere is the window of "Start on another client".
async function startElsewhere(s, c, v, refresh) {
  let info;
  try { info = await api('GET', `/clients/${c.id}/vm-targets?vm=${encodeURIComponent(v.id)}`); } catch (e) { toast(sentence(e.message), true); return; }
  const fit = info.targets.filter(t => !t.problem).sort((a, b) => b.online - a.online), not = info.targets.filter(t => t.problem), title = `Start ${v.name} on another client`;
  if (info.problem || !fit.length) {
    const d = modal(title, [h('p', { style: 'margin-top:0' }, info.problem ? sentence(info.problem) : info.targets.length ? 'None of the other clients can run this VM.' : 'This server has no other client yet.'), refused(info.problem ? [] : not), h('div', { class: 'actions' }, button('Close', () => d.close(), 'primary'))]);
    return;
  }
  const radio = (value, label, hint, on) => h('label', { class: 'check' }, h('input', { type: 'radio', name: 'drives', value, checked: on }), h('span', {}, label, h('div', { class: 'hint' }, hint)));
  const which = select(fit[0].id, fit.map(t => [t.id, `${t.id} (${t.name})${t.online ? '' : ', not ready now'}`])), notes = h('div'), place = h('div', { class: 'under' }), start = check('Start it there now', true), files = info.local.length > 0;
  let pick = null;
  const drives = files ? h('fieldset', { class: 'choices' }, h('legend', {}, info.local.length > 1 ? `Its drives on ${c.name}` : `Its drive on ${c.name}`), h('ul', { style: 'margin:0 0 8px' }, info.local.map(x => h('li', {}, x))),
    radio('share', 'Share', `Only the two PCs are connected, with a password that is made for this VM and used once. ${c.name} has to run our Linux while the VM runs${info.online ? '' : ', and is turned on first'}. If the network drops, the VM pauses and goes on when it is back.`, true),
    radio('move', 'Move a copy', `The VM belongs to the other client from then on, and can start when everything is copied. That can take long. The old files or drives on ${c.name} stay as they are, and you can delete them later.`), place) : null;
  const moving = () => files && f.elements.drives.value === 'move', target = () => fit.find(t => t.id === Number(which.value));
  const sync = () => {
    const t = target(), off = !t.online, l = [...t.notes, off && 'This client does not run the hypervisor now, so the VM can\'t start yet'].filter(Boolean);
    notes.replaceChildren(...(l.length ? [h('div', { class: 'note warn', style: 'margin:8px 0 14px' }, h('span', {}, l.map(x => h('div', {}, sentence(x)))))] : []));
    start.input.disabled = off; if (off) start.input.checked = false;
    pick = moving() ? placePicker(s, clientOf(s, t.id)) : null;
    place.replaceChildren(...(pick ? [h('label', {}, 'Where the copies go'), pick.el] : []));
  };
  const f = form([field('Client', which), notes, drives,
    info.discs ? h('p', { class: 'muted' }, `A disc in this VM is on ${c.name}. It is shared too, and taken out if the VM is moved.`) : null, start,
    h('p', { class: 'muted' }, 'The VM keeps its name, its network addresses and its virtual TPM. Shared USB devices follow it. It runs in one place only.'), refused(not)], async () => {
    const t = target(), move = moving();
    if (move && !pick.get()) throw new Error('There is no place for the copies');
    const r = await api('POST', `/clients/${c.id}/vm-away`, { vm: v.id, client: t.id, move, place: move ? pick.get() : {}, start: start.input.checked }).finally(refresh);
    d.close();
    toast(move ? `The drives of ${v.name} are being copied to ${t.name}` : start.input.checked ? info.online || !files && !info.discs ? `${v.name} starts on ${t.name}` : `${c.name} is turned on first, then ${v.name} starts on ${t.name}` : `${v.name} is on ${t.name} now`);
    location.hash = `client/${t.id}/vm/${r.id}/summary`;
  }, 'Continue', [button('Cancel', () => d.close())]);
  f.addEventListener('change', e => { if (e.target === which || e.target.name === 'drives') sync(); });
  sync();
  const d = modal(title, f);
}
const refused = l => l.length ? h('details', {}, h('summary', {}, `Clients that can't have it: ${l.length}`), h('ul', {}, l.map(t => h('li', {}, `${t.id} (${t.name}): ${t.problem}`)))) : null;

// bringBack returns a guest to its own client.
async function bringBack(s, c, v, refresh) {
  const at = guestAt(c, v), home = v.home ? v.home.name : c.name, from = v.home ? c.name : v.away.name;
  if (!await confirmBox(`Return ${v.name}`, `${v.name} goes back from ${from} to ${home}, with everything that was saved in it.`, 'Return')) return;
  await attempt(async () => {
    const r = await api('POST', `/clients/${at.client}/vm-return`, { vm: at.vm });
    toast(`${v.name} is back on ${home}`);
    if (v.home) location.hash = `client/${r.client}/vm/${r.vm || 'first'}/summary`;
  }, refresh);
}

// keepHere makes a guest a VM of the client that it is on.
async function keepHere(s, c, v, refresh) {
  const files = v.config.disks.some(d => !d.cdrom && v.lent.includes(d.id)), at = guestAt(c, v), on = v.home ? c : clientOf(s, at.client), home = v.home ? v.home.name : c.name, title = `Keep ${v.name} on ${on.name}`;
  const go = place => api('POST', `/clients/${at.client}/vm-keep`, { vm: at.vm, place });
  if (!files) {
    if (await confirmBox(title, `It is then a VM of ${on.name}, and ${home} doesn't have it any more.`, 'Keep it')) await attempt(async () => { await go({}); toast(`${v.name} stays on ${on.name}`); }, refresh);
    return;
  }
  const pick = placePicker(s, on);
  const f = form([h('p', { style: 'margin-top:0' }, `Its drives are copied from ${home} first, which can take long. The VM is then a VM of ${on.name}. The old files or drives on ${home} stay as they are, and you can delete them later.`), field('Where the copies go', pick.el)], async () => {
    if (!pick.get()) throw new Error('There is no place for the copies');
    await go(pick.get()).finally(refresh); d.close(); toast(`The drives of ${v.name} are being copied`);
  }, 'Copy and keep', [button('Cancel', () => d.close())]);
  const d = modal(title, f);
}

// guestOf returns the guest itself, also from the page of its own client.
const guest = (s, c, v) => v.home ? v : clientOf(s, v.away.client)?.vms.find(x => x.id === v.away.vm);
function why(s, c, v) {
  const at = guestAt(c, v), g = clientOf(s, at.client), x = guest(s, c, v);
  return !g || !x ? 'Its client is gone' : runningVM(g, at.vm) ? 'Shut it down first' : x.moves ? 'Its drives are being copied' : null;
}

// awayControls are the entries of the More menu. i is from controls in tree.js.
export function awayControls(s, c, v, i, refresh) {
  if (isHost(c)) return [];
  if (v.home || v.away) {
    const no = why(s, c, v), keep = v.home ? 'Keep it here' : `Keep it on ${v.away.name}`;
    return [v.away ? i('go-there', `Show it on ${v.away.name}`, () => { location.hash = `client/${v.away.client}/vm/${v.away.vm}/summary`; }, true) : null, i('return', 'Return to its own client', () => bringBack(s, c, v, refresh), !no, no), i('keep', keep, () => keepHere(s, c, v, refresh), !no, no)].filter(Boolean);
  }
  const on = !!runningVM(c, v.id);
  return [i('elsewhere', 'Start on another client', () => startElsewhere(s, c, v, refresh), !on && !jobOf(c), on ? 'Shut it down first' : 'A test, scan, backup or restore is running')];
}

// awayNote stands on top of the pages of a VM that isn't on its own client.
export function awayNote(latest, c, v, refresh) {
  const s = latest();
  if (!v.home && !v.away) return null;
  const now = f => () => { const s2 = latest(), c2 = clientOf(s2, c.id), v2 = c2?.vms.find(x => x.id === v.id); if (v2?.home || v2?.away) f(s2, c2, v2, refresh); else refresh(); };
  const no = why(s, c, v), g = guest(s, c, v), files = g?.lent.length > 0, job = v.home ? jobOf(c) : null;
  const text = v.home ? [`This VM belongs to `, vmLink(v.home.client, v.home.vm, v.home.name), v.moves ? '. Its drives are being copied to this client, then it stays here.' : files ? `, and uses its drives there over the network. ${v.home.name} has to stay on while the VM runs.` : '.', v.notes.length ? h('div', { class: 'muted' }, v.notes.map(n => sentence(n)).join(' ')) : null]
    : ['This VM is on ', vmLink(v.away.client, v.away.vm, v.away.name), g?.moves ? ' now. Its drives are being copied there, then it stays there.' : ' now. Changes that you make here count there from its next start.'];
  return h('div', { class: 'note' }, h('span', {}, text), g?.moves ? null : [button('Return to its own client', now(bringBack), 'primary', { disabled: !!no, title: no, 'data-k': 'vm-return' }), button(v.home ? 'Keep it here' : 'Keep it there', now(keepHere), '', { disabled: !!no, title: no, 'data-k': 'vm-keep' })]);
}

// placeText is for lists: where a VM is or belongs.
export const placeText = v => v.away ? `On ${v.away.name}` : v.home ? `Belongs to ${v.home.name}` : '';
