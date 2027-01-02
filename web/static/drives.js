// The drives of a machine on its Hardware page, with what can be done with each: back up, restore, scan, test, share
// and BitLocker. The server itself is a client here too, with the number -1, see internal/server/hostdrives.go.
import { h, api, toast, sentence, bytes, duration, when, button, panel, table, meter, field, text, select, check, form, modal, confirmBox } from './ui.js';
import { jobOf, runsOn, hasDrive, runningVM, nameOfVM, testPanel, cancelButton, lost, result } from './client.js';
import { isHost, kindOf, nameIn } from './machines.js';
import { driveType, partitionText } from './machine.js';
import { usageOf, usageCell, openPartitions } from './partitions.js';
import { winOnly } from './winagent.js';
import { jobPanel, saveForm, restoreForm, vmDrives, driveLabel } from './backup.js';
import { bitLockerButton, keysMissing, missingNote } from './bitlocker.js';
import { makeImage } from './images.js';
import { edit as editSchedule } from './schedule.js';

const nameOf = nameIn;
const shareFS = ['ntfs', 'vfat', 'exfat', 'ext2', 'ext3', 'ext4', 'xfs', 'btrfs', 'BitLocker'];
const viaName = { iscsi: 'iSCSI', nvme: 'NVMe over TCP', nbd: 'NBD' };
const copy = t => navigator.clipboard.writeText(t).then(() => toast('Copied'), () => toast('The browser did not allow copying', true));
const copyLine = t => h('div', { class: 'line', style: 'margin:0;align-items:center' }, h('code', { class: 'mono', style: 'overflow-wrap:anywhere' }, t), button('Copy', () => copy(t)));

// What the server uses its own drive for.
const own = (s, d) => s.host.drives?.find(x => x.device === d.name);
const storesOn = (s, d) => (own(s, d)?.parts || []).map(p => s.storages.find(t => t.id === p.storageId)?.name).filter(Boolean);
const thinOn = (s, d) => (own(s, d)?.parts || []).some(p => p.poolId);

// whyNot says for each action why it is not possible now: [text, link]. An empty answer means it is possible.
function whyNot(s, c, d) {
  const host = isHost(c), why = {}, set = (l, t, to) => l.forEach(k => { why[k] ||= [t, to]; }), all = ['backup', 'restore', 'scan', 'test', 'share'];
  const on = runsOn(c, d);
  if (!host && d.bootDrive) set(all, 'This client starts from it');
  if (host && thinOn(s, d)) set(['backup', 'restore'], 'A thin storage is on it', '#server/storage');
  if (host && d.bootDrive) {
    set(['backup', 'restore'], own(s, d)?.system || d.name === s.host.drive?.name ? 'The server runs from it' : own(s, d)?.blocked || 'The server runs from it');
    if (!sharable(s, c, d).length) set(['share'], 'The server runs from it');
  }
  if (host && storesOn(s, d).length) set(['restore'], `The storage ${storesOn(s, d).join(', ')} is on it`, '#server/storage');
  if (!c.online && winOnly(c)) set(['test', 'share'], 'The PC runs its own system now');
  else if (!c.online) set(all, 'The client is offline');
  else if (c.mode !== 'hypervisor') set(all, c.mode === 'storage' ? 'The client runs as iSCSI storage' : 'The client does not run the hypervisor', `#client/${c.id}/boot`);
  if (on) set(all, `${nameOfVM(c, on.vmId || '')} runs and uses it`, `#client/${c.id}/vm/${on.vmId || 'first'}`);
  if (jobOf(c)) set(all, 'A test, scan, backup or restore is running');
  return why;
}

// sharable lists the partitions whose files can be shared.
function sharable(s, c, d) {
  const mine = isHost(c) ? own(s, d) : null;
  return d.partitions.filter(p => shareFS.includes(p.fsType) && p.path && (!isHost(c) || (() => {
    const x = mine?.parts.find(y => y.device === p.name);
    return x && !x.system && !x.poolId && !mine.blocked && (!mine.system || x.storageId);
  })()));
}

// drivesPanel lists the drives. latest returns [state, client] as they are when a button is pressed. used says what has the
// drive, as the page that shows it knows.
export function drivesPanel(s, c, latest, refresh, used) {
  const act = (d, f) => () => { const [s2, c2] = latest(), x = c2.inventory?.disks.find(y => y.path === d.path); if (x) f(s2, c2, x, refresh); };
  const usage = usageOf(c.id, c.inventory.disks, refresh).drives;
  const rows = c.inventory.disks.flatMap(d => {
    const why = whyNot(s, c, d), shares = c.shares.filter(x => x.drive === d.path), last = c.backups?.[d.path], key = k => `dr-${k}-${d.name}`;
    const b = (id, label, f, cls = '') => button(label, act(d, f), cls, { disabled: !!why[id], title: why[id] ? sentence(why[id][0]) : null, 'data-k': key(id) });
    const reasons = [...new Map(Object.values(why).map(x => [x[0], x])).values()], off = !isHost(c) && d.bootDrive;
    return [h('tr', { class: 'drive' }, h('td', {}, h('strong', {}, d.name)), h('td', {}, d.model || 'Unknown', d.serial ? h('div', { class: 'mono muted' }, d.serial) : null), h('td', {}, driveType(d)), h('td', { class: 'num' }, bytes(d.sizeBytes)),
      h('td', {}, usageCell(d, usage[d.path])), h('td', {}, partitionText(d)), h('td', {}, used(d), shares.map(x => h('div', {}, 'Shared: ', x.what === 'files' ? x.name : viaName[x.via])))),
    h('tr', { class: 'driveacts' }, h('td', {}), h('td', { colspan: 6 }, h('div', { class: 'actions tight', style: 'flex-wrap:wrap;justify-content:flex-start' },
      button('Partitions', act(d, (s2, c2, x) => openPartitions(c2, x.path, `Partitions of ${driveLabel(x)}`)), '', { 'data-k': key('parts') }),
      off ? null : [b('backup', 'Back up', openBackup), b('restore', 'Restore', openRestore), b('scan', 'Virus scan', openScan), b('test', 'Test', openTest), b('share', 'Share', openShare),
      bitLockerButton(c, d, () => latest()[1], refresh),
      h('span', { class: 'muted' }, last ? `Last backup ${when(last.at)} on ${last.target}` : 'No backup yet')]),
    reasons.length && !off ? h('div', { class: 'hint' }, 'Greyed out: ', reasons.map((x, i) => [i ? ', ' : '', x[1] ? h('a', { href: x[1] }, x[0]) : x[0]])) : null))];
  });
  return [panel('Drives', table(['Name', 'Model and serial number', 'Type', '#Size', 'Used', 'Partitions', 'Used by'], rows, 'No drives found.')), sharesPanel(s, c, latest, refresh)];
}

// jobsPanel shows what runs on the drives now and how the last of each ended.
export function jobsPanel(c, refresh) {
  const run = [c.test, c.backup, c.restore, c.scan].filter(j => j && (j.state === 'running' || j.state === 'waiting'));
  return run.map(j => j.kind === 'test' ? testPanel(c, j, refresh) : j.kind === 'scan' ? scanPanel(c, j, refresh) : jobPanel(c, j, refresh));
}

// lastPanel has links to the last results, because they are long.
export function lastPanel(c, refresh) {
  const names = { test: 'Hardware test', backup: 'Backup', restore: 'Restore', scan: 'Virus scan' }, l = [c.test, c.backup, c.restore, c.scan].filter(j => j && j.state !== 'running' && j.state !== 'waiting');
  const show = j => () => { const d = modal(names[j.kind], j.kind === 'test' ? testPanel(c, j, refresh) : j.kind === 'scan' ? scanPanel(c, j, refresh) : jobPanel(c, j, refresh)); d.classList.add('wide'); };
  return l.length ? panel('Last results', table(['What', 'Drive', 'Result', 'Started', ''], l.sort((a, b) => new Date(b.at) - new Date(a.at)).map(j => h('tr', {}, h('td', {}, names[j.kind]), h('td', {}, j.drive || drivesText(c, j)),
    h('td', {}, result(j.state, j.kind === 'scan' && j.state === 'passed' ? scanText(j) : '')), h('td', {}, when(j.at)), h('td', {}, button('Details', show(j), '', { 'data-k': 'last-' + j.kind })))), '')) : null;
}
const drivesText = (c, j) => (j.drives || []).map(p => c.inventory?.disks.find(d => d.path === p)?.name || 'a drive that is gone').join(', ') || 'The whole machine';
const scanText = j => { const n = j.scan?.findings?.length || 0; return n ? `${n}${j.scan.more ? '+' : ''} infected file${n > 1 ? 's' : ''} found` : 'No viruses found'; };

function scanPanel(c, j, refresh) {
  const run = j.state === 'running', r = j.scan;
  return panel(run ? 'Virus scan in progress' : 'Last virus scan', h('div', { class: 'in' },
    run ? [meter(`${j.step || 'Starting'}, running for ${duration(j.seconds)}`, `${Math.floor(j.percent)}%`, j.percent / 100), lost(c)] : result(j.state, j.state === 'passed' ? scanText(j) : j.state === 'failed' ? sentence(j.error) : 'Canceled'),
    h('p', { class: 'muted', style: 'margin:8px 0 0' }, `${drivesText(c, j)}, started ${when(j.at)}`, r ? `. ${r.files} files, ${bytes(r.bytes)}, definitions of ${r.definitions}` : ''),
    (r?.notes || []).map(n => h('div', { class: 'muted' }, sentence(n))), r?.findings?.length ? h('p', {}, h('a', { href: '#server/virus' }, 'Show the files and decide what to do with them')) : null),
  run && c.online ? cancelButton(c, refresh, 'virus scan') : null);
}

// ---- windows ----

const regular = (s, c, kind, d, refresh) => isHost(c) ? null : button('Do this regularly', () => { d.close(); editSchedule(s, null, kind, refresh, [c.id]); });

function openBackup(s, c, d, refresh) {
  const f = saveForm(c, jobOf(c), [d], refresh, () => m.close());
  const m = modal(`Back up ${driveLabel(d)}`, [f]);
  m.classList.add('wide');
  f.querySelector('.actions').prepend(regular(s, c, 'drives', m, refresh) || '');
}
function openRestore(s, c, d, refresh) {
  const m = modal(`Restore to ${driveLabel(d)}`, restoreForm(c, jobOf(c), [d], refresh, () => m.close()));
  m.classList.add('wide');
}

const quickFull = [['', 'Quick: the places that viruses use'], ['1', 'Full: every file']];
function openScan(s, c, d, refresh) {
  const deep = select(d.transport === 'usb' ? '1' : '', quickFull), win = winOnly(c), def = s.virus.definitions;
  const m = modal(`Scan ${driveLabel(d)} for viruses`, form([
    h('p', { class: 'lead' }, win ? 'This PC restarts into our Linux for the scan once nobody is signed in, and back afterwards.' : 'The drive can\'t be used by a VM until the scan is finished. VMs on other drives go on. Nothing is changed: you decide later what happens to infected files.'),
    def.missing ? h('p', {}, 'The server has no virus definitions yet and loads them first. That needs the internet.') : null,
    missingNote(c, d, 'Locked partitions are left out of the scan', () => m.close(), refresh), field('Files', deep)], async () => {
    await api('POST', `/clients/${c.id}/scan`, { drives: [d.path], thorough: !!deep.value });
    m.close(); toast('Virus scan started'); refresh();
  }, 'Start scan', [regular(s, c, 'scan', { close: () => m.close() }, refresh), button('Cancel', () => m.close())].filter(Boolean)));
}

function openTest(s, c, d, refresh) {
  const len = select('quick', [['quick', 'Quick: health, self-test and samples'], ['thorough', 'Thorough: every sector is read, can take hours']]);
  const slow = h('p', { class: 'note warn' }, h('span', {}, isHost(c) && d.bootDrive ? 'The server runs from this drive. A thorough test slows the web interface and all clients down until it is finished.' : isHost(c) && storesOn(s, d).length ? 'Storages on this drive are slow until a thorough test is finished.' : 'The drive is slow until a thorough test is finished, and VMs can\'t use it.'));
  const show = () => { slow.hidden = len.value !== 'thorough'; slow.style.display = slow.hidden ? 'none' : ''; };
  len.addEventListener('change', show); show();
  const m = modal(`Test ${driveLabel(d)}`, form([h('p', { class: 'lead' }, 'Nothing is written to the drive.'), field('Length', len), slow], async () => {
    await api('POST', `/clients/${c.id}/test`, { tests: ['disk:' + d.path], thorough: len.value === 'thorough' });
    m.close(); toast('Test started'); refresh();
  }, 'Start test', [button('Cancel', () => m.close())]));
}

// ---- sharing ----

// openShare makes a share, or changes x.
export function openShare(s, c, d, refresh, x) {
  const parts = sharable(s, c, d), isNew = !x, whole = isHost(c) && (d.bootDrive || storesOn(s, d).length || thinOn(s, d)) ? `Not possible while ${storesOn(s, d).length && !d.bootDrive ? `the storage ${storesOn(s, d).join(', ')} is on it. Remove it under Storage first` : 'the server uses this drive'}.` : '';
  const others = c.shares.filter(y => y.drive === d.path && y.id !== x?.id);
  const noFiles = !parts.length ? 'This drive has no partition with files that Linux can read.' : others.some(y => y.what === 'drive') ? 'The whole drive is shared already.' : '', noWhole = whole || (others.length ? 'Files on this drive are shared already. Stop that first.' : '');
  if (isNew && noFiles && noWhole) { modal(`Share ${driveLabel(d)}`, [h('p', {}, noFiles), h('p', {}, noWhole)]); return; }
  const what = select(x?.what || (noFiles ? 'drive' : 'files'), [...(noFiles ? [] : [['files', 'Files: a partition or a folder on it']]), ...(noWhole ? [] : [['drive', 'The whole drive, for one computer that uses it as its own']])], { disabled: !isNew });
  // Files.
  const label = p => `${p.label ? `"${p.label}", ` : ''}${p.name}, ${bytes(p.sizeBytes)} ${p.fsType}`, big = parts.reduce((a, p) => (!a || p.sizeBytes > a.sizeBytes ? p : a), null);
  const part = select(x?.partition || big?.path, parts.map(p => [p.path, label(p)])), folder = text(x?.folder, { placeholder: 'Empty: everything on the partition' });
  const clean = t => t.replace(/[^A-Za-z0-9_-]+/g, '-').replace(/^[-_]+|-+$/g, '').slice(0, 32);
  const name = text(x?.name || clean(big?.label || `${d.name}-${nameOf(c).replace(/^this /, '')}`), { maxlength: 32 });
  const smb = check('Windows share (SMB), for Windows, Linux and macOS', x ? x.smb : true), nfs = check('NFS, for Linux, ESXi and NAS devices', x?.nfs);
  // The whole drive.
  const via = select(x?.via || 'iscsi', [['iscsi', 'iSCSI: Windows, Linux and hypervisors can use it without more software'], ['nvme', 'NVMe over TCP: fastest, for Linux and ESXi'], ['nbd', 'NBD: simple, for Linux and QEMU']]);
  // Both.
  const mode = select(x?.write ? '1' : '', [['', 'Read only'], ['1', 'Read and write']]), auth = check('Needs a password', x ? !!x.user : true), user = text(x?.user && x.what === 'files' ? x.user : 'share', { maxlength: 20 }), pass = text('', { placeholder: x?.password ? 'Unchanged' : 'Empty: make one', maxlength: 64 });
  const allow = text((x?.allow || []).join(', '), { placeholder: '10.77.0.50, 10.77.0.0/24' });
  const writeHint = h('div', { class: 'hint' }), passRow = field('Password', pass), userRow = field('User', user), authRow = field('Protection', auth), allowRow = field('Allowed addresses', allow, 'Computers or networks that may connect, separated by commas.');
  const fileRows = [field('Partition', part), field('Folder', folder), field('Name', name, 'Other computers see this name.'), field('For', h('div', {}, smb, nfs))], driveRows = [field('Protocol', via)], key = h('div');
  const show = () => {
    const files = what.value === 'files', lists = files ? nfs.input.checked : via.value === 'nbd', secret = files ? smb.input.checked : via.value !== 'nbd';
    fileRows.forEach(r => { r.hidden = !files; }); driveRows.forEach(r => { r.hidden = files; });
    allowRow.hidden = !lists; authRow.hidden = !secret; userRow.hidden = !(files && secret && auth.input.checked); passRow.hidden = !secret || !auth.input.checked || !files && via.value === 'nvme';
    writeHint.textContent = !mode.value ? 'Other computers can\'t change anything.' : files ? 'Everybody who can connect can change and delete files.' : 'The computer that connects can erase the drive. Let only one computer write at a time, or its files are damaged.';
    const p = parts.find(y => y.path === part.value);
    key.replaceChildren(files && p && keysMissing(c, { partitions: [p] }).length ? missingNote(c, { ...d, partitions: [p] }, 'This partition can be shared after its key is saved', () => m.close(), refresh) : '');
  };
  for (const e of [what, part, via, mode, auth.input, smb.input, nfs.input]) e.addEventListener('change', show);
  const m = modal(isNew ? `Share ${driveLabel(d)}` : 'Change the share', form([
    isNew ? h('p', { class: 'lead' }, `Other computers reach it at the address of ${nameOf(c)}${isHost(c) ? '' : ' while it runs the hypervisor'}. The share comes back after a restart. A VM can't use the drive meanwhile.`) : null,
    field('Share', h('div', {}, what, noWhole && !noFiles ? h('div', { class: 'hint' }, 'The whole drive: ' + noWhole) : null)), ...fileRows, ...driveRows, key, field('Access', h('div', {}, mode, writeHint)), authRow, userRow, passRow, allowRow], async () => {
    const r = await api('POST', `/clients/${c.id}/shares`, { id: x?.id || '', drive: d.path, what: what.value, partition: part.value, folder: folder.value, name: name.value, smb: smb.input.checked, nfs: nfs.input.checked, via: via.value, write: !!mode.value, auth: auth.input.checked, user: user.value, password: pass.value, allow: allow.value.split(/[\s,]+/).filter(Boolean) });
    m.close(); toast(isNew ? 'Shared' : 'Share changed'); await refresh();
    const now = await api('GET', '/state'), c2 = isHost(c) ? now.host.own : now.clients.find(y => y.id === c.id), y = c2?.shares.find(z => z.id === r.id);
    if (y) howTo(now, c2, y);
  }, isNew ? 'Share' : 'Save', [button('Cancel', () => m.close())]));
  m.classList.add('wide'); show();
}

const addressOf = (s, c) => isHost(c) ? s.serverIp : c.ip;
export const shareAddress = (s, c, x) => { const a = addressOf(s, c); return x.what === 'files' ? (x.smb ? `\\\\${a}\\${x.name}` : `${a}:/share/${x.name}`) : x.via === 'nbd' ? `nbd://${a}:${x.port}/${x.target}` : `${a}:${x.via === 'iscsi' ? 3260 : x.port}`; };

// howTo explains how another computer connects.
function howTo(s, c, x) {
  const a = addressOf(s, c), q = t => `'${t}'`, rw = x.write ? 'rw' : 'ro';
  const row = (t, l) => [h('h3', {}, t), l.map(y => h('div', { style: 'margin:6px 0' }, copyLine(y)))];
  const login = x.password && x.via !== 'nvme' ? [h('h3', {}, 'Sign-in'), h('dl', {}, h('dt', {}, 'User'), h('dd', {}, copyLine(x.user)), h('dt', {}, 'Password'), h('dd', {}, copyLine(x.password)))] : null;
  const body = x.what === 'files' ? [
    x.smb ? [row('In Windows, in the address bar of the File Explorer', [`\\\\${a}\\${x.name}`]), row('In Linux and macOS, in the file manager', [`smb://${a}/${x.name}`])] : null,
    x.nfs ? row('NFS version 3, in Linux', [`mount -t nfs -o ${rw},vers=3 ${a}:/share/${x.name} /mnt`]) : null]
    : x.via === 'iscsi' ? [row('Address of the portal', [`${a}:3260`]), row('Name of the target', [x.target]), h('p', { class: 'muted' }, 'In Windows, open iSCSI Initiator, enter the address on the page Discovery and connect to the target on the page Targets. Under Advanced, turn on CHAP log on and enter the user and the password.'),
      row('In Linux', [`iscsiadm -m discovery -t sendtargets -p ${a}`, ...(x.password ? [`iscsiadm -m node -T ${x.target} -o update -n node.session.auth.authmethod -v CHAP -n node.session.auth.username -v ${x.user} -n node.session.auth.password -v ${q(x.password)}`] : []), `iscsiadm -m node -T ${x.target} -p ${a} --login`])]
      : x.via === 'nvme' ? row('In Linux', [`nvme connect -t tcp -a ${a} -s ${x.port} -n ${x.target}${x.password ? ` -q ${x.login} -S ${q(x.password)}` : ''}`])
        : row('In Linux', [`nbd-client ${a} ${x.port} /dev/nbd0 -N ${x.target}`, `qemu-img info nbd://${a}:${x.port}/${x.target}`]);
  const d = modal(x.what === 'files' ? `Connect to ${x.name}` : `Connect to ${x.driveName}`, [login, body,
    x.allow?.length ? h('p', { class: 'muted' }, `${x.what === 'files' ? 'NFS works' : 'It works'} only from ${x.allow.join(', ')}.`) : null, h('p', { class: 'muted' }, x.write ? 'It can be changed from there.' : 'It can only be read.'), h('div', { class: 'actions' }, button('Close', () => d.close(), 'primary'))]);
  d.classList.add('wide');
}

async function stop(c, x, refresh) {
  const users = stateOf(c, x)?.users || [];
  const text = users.length ? [h('p', { style: 'margin-top:0' }, 'These computers are connected now and lose it at once. Files that are open there may be damaged:'), h('ul', {}, users.map(u => h('li', {}, userText(u))))] : 'Nobody is connected now. The files on the drive stay.';
  if (!await confirmBox(`Stop sharing ${x.what === 'files' ? x.name : x.driveName}`, h('div', {}, text), 'Stop sharing', true)) return;
  try { await api('DELETE', `/clients/${c.id}/shares/${x.id}`); toast('Not shared any more'); } catch (e) { toast(e.message, true); }
  refresh();
}

function useHere(c, x, refresh) {
  const use = select('files', [['files', 'ISO files'], ...(x.write ? [['backups', 'Backups'], ['', 'Both']] : [])]);
  const m = modal(`Use ${x.name} on this server`, form([h('p', { class: 'lead' }, `The server adds this folder of ${c.name} to its storages. It is available while ${c.name} runs the hypervisor.`), field('For', use, x.write ? '' : 'For backups, change the share to read and write first.')], async () => {
    await api('POST', `/clients/${c.id}/shares/${x.id}/storage`, { use: use.value });
    m.close(); toast('Added to the storages'); location.hash = 'server/storage'; refresh();
  }, 'Add storage', [button('Cancel', () => m.close())]));
}

const stateOf = (c, x) => c.status?.shares?.find(y => y.id === x.id);
const userText = u => [u.name, u.address && u.name !== u.address ? (u.name ? `(${u.address})` : u.address) : '', u.via].filter(Boolean).join(' ');
function stateText(c, x) {
  const t = stateOf(c, x);
  if (!c.online || c.mode !== 'hypervisor') return h('span', { class: 'muted' }, 'Off until the client runs the hypervisor');
  return !t ? 'Starting' : t.state === 'on' ? h('span', { class: 'st' }, h('span', { class: 'dot run' }), 'Shared') : t.state === 'paused' ? sentence(t.error || 'Paused while the drive is used') : h('span', { class: t.state === 'failed' ? 'fail' : '' }, sentence(t.error || 'Waiting for the drive'));
}

// shareRows is also for the overview of all machines.
export function shareRows(s, c, latest, refresh, where) {
  const act = (x, f) => () => { const [s2, c2] = latest(c), y = c2?.shares.find(z => z.id === x.id); if (y) f(s2, c2, y); };
  return c.shares.map(x => {
    const users = stateOf(c, x)?.users || [], k = n => ({ 'data-k': `sh-${n}-${x.id}` });
    return h('tr', {}, where ? h('td', {}, h('a', { href: isHost(c) ? '#server/hardware' : `#client/${c.id}/hardware` }, isHost(c) ? 'The server' : c.name)) : null,
      h('td', {}, h('strong', {}, x.what === 'files' ? x.name : 'Whole drive'), h('div', { class: 'muted' }, x.driveName + (x.folder ? `, ${x.folder}` : ''))),
      h('td', {}, h('div', {}, x.what === 'files' ? [x.smb && 'SMB', x.nfs && 'NFS'].filter(Boolean).join(' and ') : viaName[x.via]), h('div', { class: 'muted' }, `${x.write ? 'Read and write' : 'Read only'}${x.password ? ', password' : ''}`)),
      h('td', {}, h('div', { class: 'mono', style: 'white-space:nowrap' }, shareAddress(s, c, x)), button('Copy', act(x, (s2, c2, y) => copy(shareAddress(s2, c2, y))), '', k('copy'))),
      h('td', {}, stateText(c, x), users.length ? users.map(u => h('div', {}, userText(u))) : h('div', { class: 'muted' }, 'Nobody connected')),
      h('td', {}, h('div', { class: 'actions tight', style: 'flex-wrap:wrap' }, button('How to connect', act(x, howTo), 'primary', k('how')),
        where ? null : button('Change', act(x, (s2, c2, y) => { const d = c2.inventory.disks.find(z => z.path === y.drive); if (d) openShare(s2, c2, d, refresh, y); else toast('That drive is not in this machine now', true); }), '', k('edit')),
        x.what === 'files' && !isHost(c) ? button('Use on this server', act(x, (_, c2, y) => useHere(c2, y, refresh)), '', { ...k('use'), title: 'As a storage for ISO files or backups' }) : null,
        button('Stop sharing', act(x, (_, c2, y) => stop(c2, y, refresh)), 'danger', k('stop')))));
  });
}
export const shareHeads = ['Share', 'Kind', 'Address', 'State', ''];
const sharesPanel = (s, c, latest, refresh) => c.shares.length ? panel('Shared over the network', table(shareHeads, shareRows(s, c, latest, refresh), '')) : null;

// ---- disks of VMs and containers ----

// rootImage has the buttons of a VM's own drive: make a root image of it, or start fresh when it is a copy of one.
function rootImage(s, c, v, path, on, latest, refresh) {
  const id = path.slice(3).split('/').pop(), d = v.config.disks.find(x => x.id === id), k = s.copies.find(x => x.client === c.id && x.vm === v.id && x.disk === id);
  const fresh = async () => {
    if (!await confirmBox('Start fresh', `Everything that was changed or saved on this drive of ${v.name} is lost. At its next start, the VM gets a new copy of the newest version.`, 'Start fresh', true)) return;
    try { await api('POST', '/copies/delete', { ids: [k.id] }); toast('The VM gets a new copy at its next start'); } catch (e) { toast(e.message, true); }
    refresh();
  };
  if (d?.kind === 'clone') return { about: k ? `Copy of ${s.images.find(x => x.id === k.image)?.name || 'a deleted root image'}, version ${k.version}` : 'Gets its copy of the root image at the next start',
    act: k ? button('Start fresh', fresh, 'danger', { disabled: on, title: on ? 'Shut down the VM first' : 'Replaces it with a new copy of the newest version', 'data-k': 'vf-' + path }) : null };
  const off = !c.online || c.mode !== 'hypervisor' ? 'The client does not run the hypervisor' : '';
  return { act: button('Make root image', () => { const [s2, c2] = latest(), v2 = c2.vms.find(x => x.id === v.id); if (v2) makeImage(s2, c2, v2, refresh, id); }, '', { disabled: !!off, title: off || 'For copies of this drive on many clients', 'data-k': 'vi-' + path }) };
}

// vmDrivesPanel has the same buttons for the drives of one VM: part 'backup' those for its backups, 'images' those for root images. Whole drives of the client are on its own Hardware page.
export function vmDrivesPanel(s, c, v, latest, refresh, part = 'backup') {
  const files = vmDrives(c).filter(d => v.ct ? d.ct === v.id : !d.ct && d.vmId === v.id), real = v.ct ? [] : (c.inventory?.disks || []).filter(d => hasDrive(v, d)), on = !v.ct && !!runningVM(c, v.id), job = jobOf(c);
  if (!files.length && !real.length) return null;
  const act = (path, f) => () => { const [s2, c2] = latest(), d = [...vmDrives(c2), ...(c2.inventory?.disks || [])].find(y => y.path === path); if (d) f(s2, c2, d, refresh); };
  const off = !c.online ? `The ${kindOf(c)} is offline` : job ? 'A test, scan, backup or restore is running' : '';
  const jobs = [c.backup, c.restore].filter(j => j?.state === 'running' && (j.vmDisk || j.container)).map(j => jobPanel(c, j, refresh));
  const buttons = (...l) => h('td', {}, h('div', { class: 'actions tight', style: 'flex-wrap:wrap' }, l));
  const whole = h('a', { href: isHost(c) ? '#server/hardware' : `#client/${c.id}/hardware` }, 'Scan, test or share');
  if (part === 'images') return panel('Drives and root images', table(['Drive', 'Root image', ''], [
    ...files.map(d => { const x = rootImage(s, c, v, d.path, on, latest, refresh); return h('tr', {}, h('td', {}, d.model), h('td', {}, x.about || h('span', { class: 'muted' }, 'None')), buttons(x.act)); }),
    ...real.map(d => h('tr', {}, h('td', {}, driveLabel(d)), h('td', { class: 'muted' }, `A whole drive of the ${kindOf(c)}`), buttons(whole)))], ''));
  const row = (d, name, backup, restore, more) => h('tr', {}, h('td', {}, name), h('td', {}, c.backups?.[d.path] ? `${when(c.backups[d.path].at)} on ${c.backups[d.path].target}` : h('span', { class: 'muted' }, 'None')),
    h('td', {}, h('div', { class: 'actions tight', style: 'flex-wrap:wrap' }, button('Back up', act(d.path, openBackup), '', { disabled: !!backup, title: backup ? sentence(backup) : null, 'data-k': 'vb-' + d.path }), button('Restore', act(d.path, openRestore), '', { disabled: !!restore, title: restore ? sentence(restore) : null, 'data-k': 'vr-' + d.path }), more),
      backup || restore ? h('div', { class: 'hint' }, `Greyed out: ${backup || restore}`) : null));
  const ctOn = v.ct && c.status?.containers?.some(x => x.id === v.id && x.state !== 'stopped') ? 'The container runs' : '';
  return [jobs, panel('Backups', table(['Drive', 'Last backup', ''], [
    ...files.map(d => row(d, d.model, off || ctOn, off || ctOn || (on ? 'The VM runs' : ''))),
    ...real.map(d => { const w = whyNot(s, c, d); return row(d, driveLabel(d), w.backup?.[0], w.restore?.[0], whole); })], ''))];
}
