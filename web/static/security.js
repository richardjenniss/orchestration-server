// TPM and Secure Boot of a VM, and the VLANs of network adapters.
import { isHost, kindOf, machinesOf, nameIn } from './machines.js';
import { h, api, toast, button, panel, table, field, text, number, select, check, form, modal, confirmBox } from './ui.js';
import { switchBox } from './switchports.js';

// ---- TPM and Secure Boot ----

const tpmNames = { virtual: 'Virtual TPM 2.0', host: 'The client\'s own TPM (experimental)' };
export const securityText = v => [v.tpm && tpmNames[v.tpm], v.secureBoot && 'Secure Boot'].filter(Boolean).join(', ') || 'No TPM, no Secure Boot';

// whyNoHostTPM tells why a VM of this client can't have its TPM. The server checks the same.
function whyNoHostTPM(c) {
  if (!c || isHost(c)) return '';
  if (!(c.inventory?.devices || []).some(d => d.bus === 'other' && d.id === 'tpm0')) return 'This client has no TPM of its own, or it is turned off in its BIOS setup.';
  const open = (c.inventory.disks || []).flatMap(d => d.partitions.filter(p => p.bitLocker && !p.bitLocker.clearKey && !c.bitLockerKeys.some(k => k.keyIds.some(i => p.bitLocker.keyIds.includes(i)))).map(p => p.name));
  return open.length ? `To use the client's own TPM, first save the BitLocker recovery key of ${open.join(', ')} under Hardware of the client.` : '';
}

const needsBoth = /win(dows)?[-_ .]*(11|20(19|22|25)|server|srv|svr)|server[-_ .]*20(19|22|25)|(^|[^a-z])26\d{3}[._].*(client|server)/i;
export const wantsTPM = file => needsBoth.test((file || '').split('/').pop());

// securityFields has the two settings. fw is the select with the firmware, c the client or nothing for a profile.
export function securityFields(v, fw, c) {
  const why = whyNoHostTPM(c), tpm = select(v.tpm || '', [['', 'None'], ['virtual', tpmNames.virtual], ...(isHost(c) ? [] : [['host', tpmNames.host]])]), secure = check('Secure Boot in this VM', !!v.secureBoot);
  const hint = h('div', { class: 'hint' }), bootHint = h('div', { class: 'hint in-check' });
  const host = tpm.querySelector('[value=host]');
  if (host) host.disabled = !!why && v.tpm !== 'host';
  let wish = { tpm: tpm.value, secureBoot: secure.input.checked }, note = '';
  const sync = () => {
    const off = fw.value !== 'uefi';
    tpm.disabled = secure.input.disabled = off;
    tpm.value = off ? '' : wish.tpm; secure.input.checked = !off && wish.secureBoot;
    hint.textContent = off ? 'Needs UEFI firmware.'
      : { virtual: 'Belongs to this VM alone. Its contents are saved encrypted on this server, and in backups of the VM\'s drive.',
        host: 'One running VM at a time can have it. The VM can clear it, and then the systems on the client\'s own drives ask for their BitLocker recovery key. Programs in the VM may refuse it, because it measured the client\'s start and not the VM\'s.' }[tpm.value] || 'Windows 11 needs a TPM and Secure Boot.';
    if (!off && why) hint.textContent += ' ' + why;
    if (!off && note) hint.textContent = note + ' ' + hint.textContent;
    bootHint.textContent = off ? 'Needs UEFI firmware.' : 'The VM starts only systems that Microsoft has signed, such as Windows, Debian and Ubuntu. Secure Boot of the ' + kindOf(c) + ' itself stays off.';
  };
  const keep = () => { wish = { tpm: tpm.value, secureBoot: secure.input.checked }; note = ''; sync(); };
  tpm.addEventListener('change', keep); secure.input.addEventListener('change', keep); fw.addEventListener('change', sync); sync();
  return {
    els: [field('TPM', h('div', {}, tpm, hint)), field('Secure Boot', h('div', {}, secure, bootHint))],
    set(x, why = '') { wish = { tpm: x.tpm === 'host' && (!host || host.disabled) ? '' : x.tpm || '', secureBoot: !!x.secureBoot }; note = why; sync(); },
    get: () => ({ tpm: tpm.value, secureBoot: secure.input.checked }),
  };
}

// tpmWarning asks before a Windows that was installed on the real PC meets another TPM. It returns false to stop.
export async function tpmWarning(c, was, next) {
  const real = x => x.disks.filter(d => d.kind === 'drive').map(d => d.path), had = was.tpm ? real(was) : [];
  const met = c.inventory.disks.filter(d => real(next).includes(d.path) && !(had.includes(d.path) && was.tpm === next.tpm) && d.partitions.some(p => p.fsType === 'ntfs' || p.fsType === 'BitLocker'));
  if (!next.tpm || !met.length) return true;
  return confirmBox('This Windows knows the TPM of the real PC', h('div', {}, h('p', { style: 'margin-top:0' }, `The VM uses a drive of the ${kindOf(c)} with Windows on it: ${met.map(d => d.model || d.name).join(', ')}. With ${next.tpm === 'host' ? 'a TPM' : 'a new TPM'} in the VM, BitLocker asks for the recovery key, and the PIN and fingerprint for signing in may have to be set again. This can happen once more when the PC starts this Windows itself.`),
    h('p', {}, 'Without a TPM in the VM, this Windows is easier to use both ways.')), 'Use the TPM');
}

// ---- VLANs ----

export const vlanText = (s, id) => id ? `VLAN ${id}${(s.vlans || []).find(v => v.id === id) ? ` (${s.vlans.find(v => v.id === id).name})` : ''}` : '';

// vlanPicker chooses the VLAN of a network adapter: a named one, or any number,
// and whether the switch follows. adapter returns the MAC address of the client's
// adapter, or nothing in a profile.
export function vlanPicker(s, value, follow, adapter, changed = () => {}) {
  const named = s.vlans || [], known = !value || named.some(v => v.id === value);
  const pick = select(String(value || 0), [['0', 'No VLAN'], ...named.map(v => [String(v.id), `${v.id} ${v.name}`]), ...(known ? [] : [[String(value), `VLAN ${value}`]]), ['other', 'Another VLAN']], { 'aria-label': 'VLAN' });
  const id = number('', { min: 2, max: 4094, placeholder: '2 to 4094', 'aria-label': 'VLAN number', class: 'vlanid' });
  const vlan = () => Number(pick.value === 'other' ? id.value : pick.value) || 0, box = switchBox(s, follow, adapter, () => changed());
  const sync = () => { id.hidden = !(id.required = pick.value === 'other'); box.draw(vlan()); };
  pick.addEventListener('change', () => { sync(); changed(); if (!id.hidden) id.focus(); });
  id.addEventListener('input', () => { sync(); changed(); });
  sync();
  return { els: [pick, id, box.el], sync, get value() { return vlan(); }, get follow() { return box.value; } };
}

// vlanNote reminds of the switch as soon as an adapter is in a VLAN. rows returns the pickers.
export function vlanNote(rows) {
  const hand = h('span', {}, h('strong', {}, 'The switch has to know the VLAN too. '), 'Set the switch port of this machine to carry this VLAN tagged, and its normal network untagged. ');
  const el = h('div', { class: 'note', hidden: true }, h('div', {}, hand, 'The system inside sees a normal network without tags. In another VLAN, this server\'s DHCP and DNS don\'t answer, and our agent needs a router to reach this server. The console always works.'));
  const draw = () => { hand.hidden = !rows().some(r => (r.vlan.value || r.vlan.els[0].value === 'other') && !r.vlan.follow); el.hidden = !rows().some(r => r.vlan.value || r.vlan.els[0].value === 'other'); el.style.display = el.hidden ? 'none' : ''; };
  draw();
  return { el, draw };
}

// silentNote is for a running VM or container whose VLAN never answered.
export const silentNote = (s, ids) => ids?.length ? h('div', { class: 'note warn' }, h('span', {}, `Nothing has come back from ${[...new Set(ids)].map(i => vlanText(s, i)).join(' and ')} yet. Check that the switch port of this machine carries ${ids.length > 1 ? 'these VLANs' : 'this VLAN'} tagged, and that something else in it is turned on.`)) : null;

function editVLAN(v, refresh) {
  const id = number(v?.id ?? '', { min: 2, max: 4094, required: true, disabled: !!v }), name = text(v?.name, { required: true, maxlength: 40, placeholder: 'Office' });
  const d = modal(v ? `VLAN ${v.id}` : 'Name a VLAN', form([field('Number', id), field('Name', name)], async () => {
    await api('PUT', '/vlans/' + Number(id.value), { name: name.value }); d.close(); toast('VLAN saved'); refresh();
  }, 'Save', [button('Cancel', () => d.close())]));
  (v ? name : id).focus();
}

const where = (s, id) => machinesOf(s).flatMap(c => [...c.vms, ...c.containers].filter(x => x.config.nics.some(n => n.vlan === id)).map(x => `${x.name} on ${nameIn(c)}`));

export const vlanPanel = (s, refresh) => panel('VLANs', h('div', {}, h('div', { class: 'muted', style: 'padding:12px 16px 4px' }, 'Names for the VLANs on your switches. Each network adapter of a VM or container can be put into one, on its hardware page. This server itself stays in the untagged network.'),
  table(['#Number', 'Name', 'Used by', ''], s.vlans.map(v => { const l = where(s, v.id); return h('tr', {}, h('td', { class: 'num' }, v.id), h('td', {}, v.name), h('td', { title: l.join('\n') }, l.length > 3 ? `${l.slice(0, 3).join(', ')} and ${l.length - 3} more` : l.join(', ') || h('span', { class: 'muted' }, 'Nothing yet')),
    h('td', {}, h('div', { class: 'actions tight' }, button('Edit', () => editVLAN(v, refresh), '', { 'data-k': 'vlan-' + v.id }), button('Delete', async () => {
      if (!await confirmBox(`Delete the name of VLAN ${v.id}`, 'Adapters that are in this VLAN stay in it.', 'Delete name')) return;
      try { await api('DELETE', '/vlans/' + v.id); } catch (e) { toast(e.message, true); }
      refresh();
    }, 'danger', { 'data-k': 'vlandel-' + v.id })))); }), 'No VLAN has a name yet.')),
button('Name a VLAN', () => editVLAN(null, refresh), '', { 'data-k': 'vlan-add' }));
