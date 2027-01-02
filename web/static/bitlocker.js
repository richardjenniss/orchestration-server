// Saved BitLocker recovery keys on a client's hardware page.
import { h, api, toast, button, panel, table, field, form, modal, confirmBox, text, when } from './ui.js';

const attempt = async f => { try { await f(); } catch (e) { toast(e.message, true); } };

function enterKey(c, drive, part, refresh) {
  const key = text('', { class: 'mono', inputmode: 'numeric', placeholder: '000000-000000-000000-000000-000000-000000-000000-000000', required: true });
  const d = modal('BitLocker recovery key', form([
    field('Drive', h('div', { class: 'plain' }, `${drive.model || drive.name}, ${part.name}`)),
    field('Key ID', h('div', { class: 'plain mono' }, part.bitLocker.keyIds.map(x => h('div', {}, x.toUpperCase()))), 'Shown next to the key in your Microsoft account, in Active Directory or on the printout.'),
    field('Recovery key', key, '48 digits. The client tests it on the drive before it is saved.')], async () => {
    await api('PUT', `/clients/${c.id}/bitlocker`, { keyId: part.bitLocker.keyIds[0], key: key.value });
    d.close(); toast('The key opens the drive and is saved'); refresh();
  }, 'Test and save'));
  key.focus();
}

// showKey asks for the administrator's password again, because whoever finds a signed-in browser must not get the keys.
function showKey(id, drive) {
  const pass = h('input', { type: 'password', autocomplete: 'current-password', required: true });
  const d = modal('Show the BitLocker recovery key', form([h('p', { class: 'lead' }, `${drive}. The log notes that the key was shown.`), field('Your password', pass, 'The password of this web interface.')], async () => {
    const { key } = await api('POST', `/bitlocker/${id}/show`, { password: pass.value });
    d.close();
    const k = modal('BitLocker recovery key', [h('p', { style: 'margin-top:0' }, drive), h('p', { class: 'mono' }, key), h('div', { class: 'actions' }, button('Close', () => k.close(), 'primary'))]);
  }, 'Show key', [button('Cancel', () => d.close())]));
  pass.focus();
}

const deleteKey = (id, drive, refresh) => attempt(async () => {
  if (!await confirmBox('Delete the saved key', `The server forgets the recovery key of ${drive}. The drive itself is not changed. Make sure that you have the key somewhere else.`, 'Delete key', true)) return;
  await api('DELETE', '/bitlocker/' + id); toast('Key deleted'); refresh();
});

const keyOf = (c, p) => c.bitLockerKeys.find(k => k.keyIds.some(i => p.bitLocker.keyIds.includes(i)));
const needsKey = (c, p) => p.bitLocker && !p.bitLocker.clearKey && p.bitLocker.keyIds.length && !keyOf(c, p);
// keysMissing lists the locked partitions of a drive without a saved key.
export const keysMissing = (c, d) => d.partitions.filter(p => needsKey(c, p));

// missingNote offers to enter the missing keys of a drive in another window, which close closes first.
export function missingNote(c, d, text, close, refresh) {
  const l = keysMissing(c, d);
  return !l.length ? null : h('div', { class: 'note warn' }, h('span', {}, `${l.map(p => p.name).join(' and ')} ${l.length > 1 ? 'are' : 'is'} locked with BitLocker, and no recovery key is saved. ${text}.`), button('Enter key', () => { close(); enterKey(c, d, l[0], refresh); }, '', { disabled: !c.online }));
}

// bitLockerButton is in the row of a drive that has BitLocker. latest returns the client as it is when it is pressed.
export function bitLockerButton(c, d, latest, refresh) {
  const parts = d.partitions.filter(p => p.bitLocker);
  if (!parts.length) return null;
  const miss = keysMissing(c, d).length;
  return button(miss ? 'BitLocker: key missing' : parts.some(p => keyOf(c, p)) ? 'BitLocker: key saved' : 'BitLocker', () => {
    const c2 = latest(), d2 = c2.inventory.disks.find(x => x.path === d.path);
    if (d2) keysWindow(c2, d2, refresh);
  }, miss ? 'attention' : '', { 'data-k': 'dr-bl-' + d.name });
}

function keysWindow(c, d, refresh) {
  const m = modal(`BitLocker on ${d.model || d.name}`, [h('p', { class: 'lead' }, 'Windows asks for the recovery key when this drive starts in a VM. A saved key is typed in for you, and virus scans, shared folders and GLPI can read the drive with it. The server\'s drive holds the saved keys in readable form, so keep it somewhere safe.'),
    table(['Partition', 'Key ID', 'Recovery key'], d.partitions.filter(p => p.bitLocker).map(p => {
      const k = keyOf(c, p), ids = p.bitLocker.keyIds;
      return h('tr', {}, h('td', {}, p.name), h('td', { class: 'mono' }, ids.map(i => h('div', {}, i.toUpperCase()))),
        h('td', {}, k ? saved(k, refresh, () => m.close()) : p.bitLocker.clearKey ? 'Not needed, the protection is suspended' : !ids.length ? 'This drive has no recovery key' : button('Enter key', () => { m.close(); enterKey(c, d, p, refresh); }, 'primary', { disabled: !c.online })));
    }), ''), h('div', { class: 'actions' }, button('Close', () => m.close()))]);
  m.classList.add('wide');
}

const saved = (k, refresh, close = () => {}) => [`Saved ${when(k.at)}`, h('span', { class: 'line', style: 'margin:4px 0 0' }, button('Show key', () => { close(); showKey(k.keyIds[0], k.drive); }), button('Delete key', () => { close(); deleteKey(k.keyIds[0], k.drive, refresh); }, 'danger'))];

// bitLockerPanel has the saved keys of drives that are not in the machine now. The others are beside their drives.
export function bitLockerPanel(c, refresh) {
  const gone = c.bitLockerKeys.filter(k => !k.here);
  return !gone.length ? null : panel('BitLocker keys of drives that are not here now', table(['Drive', 'Key ID', 'Recovery key'], gone.map(k => h('tr', {}, h('td', {}, k.drive), h('td', { class: 'mono' }, k.keyIds.map(i => h('div', {}, i.toUpperCase()))), h('td', {}, saved(k, refresh)))), ''));
}
