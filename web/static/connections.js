// Saved connections to block storage, on the Storage page.
import { machineOf, machinesOf, nameIn } from './machines.js';
import { h, api, toast, bytes, button, panel, table, field, text, number, select, check, form, modal, confirmBox } from './ui.js';
import { vmOf, runningVMs } from './client.js';
import { label as machineLabel } from './groups.js';

const names = { iscsi: 'iSCSI', nvme: 'NVMe over TCP', ceph: 'Ceph RBD' };
const help = '{id}, {client}, {name}, {mac}, {uuid} and {serial} stand for a client\'s own values. {id} is the best choice: every client has one and it never changes.';

const same = (s, l) => l.map(id => { const c = machineOf(s, id); return c ? nameIn(c) : id; }).join(', ');
const previewTable = (s, l, tools) => table(['Client', 'Disk', 'Name of the client (initiator)', ...(tools ? [''] : [])], l.map(p => {
  const c = machineOf(s, p.client);
  return h('tr', {}, h('td', {}, c ? machineLabel(c) : p.client, p.exception ? h('div', { class: 'muted' }, 'Exception') : null),
    h('td', {}, p.error ? h('span', { class: 'fail' }, p.error) : h('span', { class: 'mono' }, p.place), p.same.length ? h('div', { class: 'fail' }, `The same disk as ${same(s, p.same)}. Only one of them can use it at a time.`) : null),
    h('td', { class: 'mono' }, p.initiator), tools ? h('td', {}, h('div', { class: 'actions tight' }, tools(c, p))) : null);
}), 'No clients yet.');

function editConnection(s, x, refresh) {
  const isNew = !x;
  x = x || { kind: 'iscsi', lun: 0, exceptions: {} };
  const pw = had => h('input', { type: 'password', autocomplete: 'new-password', placeholder: had ? 'Unchanged' : '' });
  const name = text(x.name, { required: true, maxlength: 60 }), kind = select(x.kind, Object.entries(names), { disabled: !isNew });
  const hosts = text(x.hosts, { required: true }), target = text(x.target, { class: 'mono' }), lun = number(x.lun, { min: 0 }), initiator = text(x.initiator, { class: 'mono' });
  const user = text(x.user), pass = pw(x.hasPassword), pool = text(x.pool), ns = text(x.namespace), image = text(x.image, { class: 'mono' });
  const clearPw = check('No password', !isNew && !x.hasPassword);
  const rows = { target: field('Target', target, help), lun: field('LUN', lun), pool: field('Pool', pool), ns: field('Namespace', ns, 'Optional.'), image: field('Image', image, help),
    initiator: field('Name of the client', initiator, 'Called initiator or host on the storage. Each client gets its own. Leave it empty for the default.'), user: field('User', user), pass: field('Password', h('div', {}, pass, isNew ? null : clearPw)) };
  const label = (r, t) => { rows[r].querySelector('.lab').textContent = t; };
  const sync = () => {
    const k = kind.value;
    const show = { target: k !== 'ceph', lun: k !== 'ceph', pool: k === 'ceph', ns: k === 'ceph', image: k === 'ceph', initiator: k !== 'ceph', user: k !== 'nvme', pass: true };
    for (const [r, on] of Object.entries(show)) rows[r].style.display = on ? '' : 'none';
    hosts.placeholder = k === 'ceph' ? '10.77.0.5, 10.77.0.6' : '10.77.0.5';
    target.placeholder = k === 'nvme' ? 'nqn.2011-06.com.truenas:{id}' : 'iqn.2005-10.org.freenas.ctl:{id}';
    image.placeholder = 'vm-{id}';
    label('lun', k === 'nvme' ? 'Namespace' : 'LUN'); label('user', k === 'ceph' ? 'User' : 'CHAP user'); label('pass', k === 'ceph' ? 'Key' : k === 'nvme' ? 'DH-HMAC-CHAP key' : 'CHAP password');
    if (isNew) lun.value = k === 'nvme' ? 1 : 0;
  };
  kind.addEventListener('change', sync); sync();

  const exBox = h('div');
  const exRow = (id, e) => {
    const k = kind.value, who = select(String(id || ''), machinesOf(s).map(c => [String(c.id), machineLabel(c)])), t = text(k === 'ceph' ? e.image : e.target, { class: 'mono', placeholder: k === 'ceph' ? 'Image' : 'Target' });
    const l = number(e.lun ?? '', { min: 0, placeholder: k === 'nvme' ? 'Namespace' : 'LUN', style: 'max-width:110px' }), i = text(e.initiator, { class: 'mono', placeholder: 'Name of the client' }), u = text(e.user, { placeholder: 'User' }), p = pw(false);
    p.placeholder = 'Password';
    const row = h('div', { class: 'line' }, who, t, k === 'ceph' ? null : [l, i], k === 'nvme' ? null : u, p, button('Remove', () => row.remove(), 'danger'));
    row.read = () => [who.value, { target: k === 'ceph' ? '' : t.value, image: k === 'ceph' ? t.value : '', lun: l.value === '' ? null : Number(l.value), initiator: i.value, user: u.value, password: p.value }];
    exBox.append(row);
  };
  for (const [id, e] of Object.entries(x.exceptions || {})) exRow(id, e);
  const body = () => ({ name: name.value, kind: kind.value, hosts: hosts.value, target: target.value, lun: Number(lun.value || 0), initiator: initiator.value, user: user.value, password: clearPw.input.checked ? '' : pass.value, noPassword: clearPw.input.checked,
    pool: pool.value, namespace: ns.value, image: image.value, exceptions: Object.fromEntries([...exBox.children].map(r => r.read())) });
  const shown = h('div');
  const preview = button('Show what each client gets', async () => {
    try { shown.replaceChildren(previewTable(s, await api('POST', '/connections/preview', body()))); } catch (e) { shown.replaceChildren(h('p', { class: 'err' }, e.message)); }
  });
  const d = modal(isNew ? 'Add connection' : 'Edit connection', form([field('Name', name), field('Type', kind), field('Address', hosts, 'Name or IPv4 address, with :port if it is not the usual one.'), ...Object.values(rows),
    field('Clients that differ', h('div', {}, exBox, button('Add exception', () => { exRow('', {}); }), h('div', { class: 'hint' }, 'What you leave empty is the same as above.'))), shown], async () => {
    await api(isNew ? 'POST' : 'PUT', '/connections' + (isNew ? '' : '/' + x.id), body());
    d.close(); toast('Connection saved'); refresh();
  }, 'Save', [preview, button('Cancel', () => d.close())]));
  d.classList.add('wide');
}

function showClients(s, x) {
  const ready = c => c?.online && c.mode === 'hypervisor' && !!vmOf(c) && !runningVMs(c).length;
  const d = modal(`Clients of ${x.name}`, [h('p', { class: 'lead' }, 'The test opens the disk from that client for a moment and changes nothing. Its VMs have to be off.'), previewTable(s, x.preview, (c, p) => button('Test', async e => {
    const b = e.currentTarget, cell = b.closest('td');
    b.disabled = true; b.textContent = 'Testing';
    try { const r = await api('POST', `/connections/${x.id}/test/${p.client}`); cell.replaceChildren(h('span', { class: 'st' }, h('span', { class: 'dot run' }), `Works, ${bytes(r.bytes)}`)); } catch (err) { cell.replaceChildren(h('span', { class: 'fail' }, err.message), ' ', b); b.disabled = false; b.textContent = 'Test again'; }
  }, '', { disabled: !ready(c) || !!p.error, title: ready(c) ? '' : 'The client has to run the QEMU hypervisor, with its VMs off' })), h('div', { class: 'actions' }, button('Close', () => d.close()))]);
  d.classList.add('wide');
}

export function connectionsPanel(s, refresh) {
  const warn = x => x.usedBy.length > 1 && x.preview.some(p => x.usedBy.includes(p.client) && p.same.some(id => x.usedBy.includes(id)));
  return panel('NAS and SAN connections for VM drives', table(['Name', 'Type', 'Disk', 'Used by', ''], s.connections.map(x => h('tr', {},
    h('td', {}, h('strong', {}, x.name), h('div', { class: 'muted' }, x.hosts)), h('td', {}, names[x.kind]),
    h('td', { class: 'mono' }, x.kind === 'ceph' ? `${x.pool}/${x.namespace ? x.namespace + '/' : ''}${x.image}` : `${x.target}, ${x.kind === 'nvme' ? 'namespace' : 'LUN'} ${x.lun}`),
    h('td', {}, x.usedBy.length ? same(s, x.usedBy) : h('span', { class: 'muted' }, 'Nobody'), warn(x) ? h('div', { class: 'fail' }, 'Some share the same disk') : null),
    h('td', {}, h('div', { class: 'actions', style: 'margin:0' }, button('Clients and test', () => showClients(s, x)), button('Edit', () => editConnection(s, x, refresh)), button('Remove', async () => {
      if (!await confirmBox('Remove connection', `"${x.name}" is removed from this list. The disks on the storage are not touched.`, 'Remove', true)) return;
      try { await api('DELETE', '/connections/' + x.id); refresh(); } catch (e) { toast(e.message, true); }
    }, 'danger'))))), 'None yet. The clients connect to iSCSI, NVMe or Ceph storage directly, with settings that are saved here.'),
  button('Add connection', () => editConnection(s, null, refresh), 'primary'));
}
