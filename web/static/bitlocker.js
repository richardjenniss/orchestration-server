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

const showKey = (id, drive) => attempt(async () => {
  const { key } = await api('GET', '/bitlocker/' + id);
  const d = modal('BitLocker recovery key', [h('p', { style: 'margin-top:0' }, drive), h('p', { class: 'mono' }, key), h('div', { class: 'actions' }, button('Close', () => d.close(), 'primary'))]);
});

const deleteKey = (id, drive, refresh) => attempt(async () => {
  if (!await confirmBox('Delete the saved key', `The server forgets the recovery key of ${drive}. The drive itself is not changed. Make sure that you have the key somewhere else.`, 'Delete key', true)) return;
  await api('DELETE', '/bitlocker/' + id); toast('Key deleted'); refresh();
});

export function bitLockerPanel(c, refresh) {
  const parts = c.inventory.disks.flatMap(d => d.partitions.filter(p => p.bitLocker).map(p => [d, p]));
  const gone = c.bitLockerKeys.filter(k => !k.here);
  if (!parts.length && !gone.length) return null;
  const saved = k => [`Saved ${when(k.at)}`, h('span', { class: 'line', style: 'margin:4px 0 0' }, button('Show key', () => showKey(k.keyIds[0], k.drive)), button('Delete key', () => deleteKey(k.keyIds[0], k.drive, refresh), 'danger'))];
  return panel('BitLocker', [h('div', { class: 'in' }, 'Windows asks for the recovery key when one of these drives starts in the VM. Keys that you save here are tested on the drive first. The server\'s boot USB holds the saved keys in readable form, so keep it somewhere safe.'),
    table(['Partition', 'Key ID', 'Recovery key'], [...parts.map(([d, p]) => {
      const ids = p.bitLocker.keyIds, k = c.bitLockerKeys.find(x => x.keyIds.some(i => ids.includes(i)));
      return h('tr', {}, h('td', {}, `${p.name} on ${d.model || d.name}`), h('td', { class: 'mono' }, ids.map(i => h('div', {}, i.toUpperCase()))),
        h('td', {}, k ? saved(k) : p.bitLocker.clearKey ? 'Not needed, the protection is suspended' : !ids.length ? 'This drive has no recovery key' : button('Enter key', () => enterKey(c, d, p, refresh), 'primary', { disabled: !c.online })));
    }), ...gone.map(k => h('tr', {}, h('td', {}, k.drive, h('div', { class: 'muted' }, 'Not in this client now')), h('td', { class: 'mono' }, k.keyIds.map(i => h('div', {}, i.toUpperCase()))), h('td', {}, saved(k))))], '')]);
}
