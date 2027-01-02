// What installations of Windows and Linux have in common: how far they are,
// canceling them, and the question before a drive is erased.
import { h, api, toast, sentence, bytes, button, panel, table, check, form, modal, confirmBox } from './ui.js';

const open = ['waiting', 'installing', 'starting', 'finishing'];
export const underWay = c => !!c.deploy && open.includes(c.deploy.stage);
export const systemOf = d => d.linux ? 'Linux' : 'Windows';
// inVM says that the new system runs in a VM. It is on that VM's own drive when there is d.vm.
export const inVM = d => !!(d.inVm || d.vm);
// setupRuns says that the installer runs in a temporary VM now, which has the ID of the first one.
export const setupRuns = c => c.deploy?.stage === 'installing' && (!c.deploy.linux || !!c.deploy.vm);
// deployPage is the address of the page that shows the installation.
export const deployPage = c => `client/${c.id}/${c.deploy.vm ? 'vm/main/boot' : c.deploy.linux ? 'boot/linux' : 'boot/windows'}`;

const steps = {
  windows: [['waiting', 'Start the client as a hypervisor'], ['installing', 'Copy Windows to the drive'], ['starting', 'Start Windows from the drive and finish the setup'], ['finishing', 'Install updates and software'], ['ready', 'Windows is ready']],
  linux: [['waiting', 'Start the client with the installer'], ['installing', 'Install Linux on the drive'], ['starting', 'Start Linux from the drive'], ['finishing', 'Install updates and packages'], ['ready', 'Linux is ready']],
};
// stepsOf leaves out what this installation does not have.
const stepsOf = d => steps[d.linux ? 'linux' : 'windows'].filter(([id]) => id !== 'finishing' || !d.linux || d.linux.updates || d.linux.packages?.length || d.stage === id)
  .map(([id, name]) => [id, id !== 'waiting' || !d.linux || !d.vm ? name : 'Start the client as a hypervisor']);
const stepName = d => stepsOf(d).find(x => x[0] === d.stage)?.[1] || '';

// loss says what canceling means now.
function loss(c) {
  const d = c.deploy, os = systemOf(d);
  if (d.stage === 'waiting') return `Nothing was erased yet. ${d.vm ? 'The VM' : 'The client'} keeps what is on its drive.`;
  if (d.paused) return 'Setup waits and has not erased the drive yet. The client keeps what is on it.';
  if (d.stage === 'installing') return `The drive ${d.diskName} was erased already. ${os} Setup stops, and the drive has no system until you install one.`;
  if (d.stage === 'finishing') return `The step that runs now is finished, and the others are left out. ${os} stays on the drive and can be used.`;
  return `The drive ${d.diskName} was erased, and ${os} on it is not ready yet. ` + (inVM(d) ? 'Its VM is stopped.'
    : `This server stops waiting for it, and the client starts the hypervisor next time. If it still shows ${os}' setup then, restart it by hand.`);
}

// canceledText is the same afterwards.
function canceledText(c) {
  const d = c.deploy, os = systemOf(d);
  if (d.at === 'finishing') return `Canceled. ${os} is on the drive and can be used. Updates and programs that had not started were left out.`;
  if (!d.erased) return `Canceled before the drive was erased. ${d.vm ? 'The VM' : 'The client'} keeps what is on it.`;
  if (d.at === 'installing') return `Canceled. The drive ${d.diskName} was erased, so it has no system now.`;
  return `Canceled before ${os} was ready. The drive ${d.diskName} was erased, and the system on it is not complete.` + (inVM(d) ? '' : ` The client starts the hypervisor next time. If it still shows ${os}' setup, restart it by hand.`);
}

async function cancelAll(l, refresh) {
  const bad = [];
  for (const c of l) {
    try { await api('DELETE', `/clients/${c.id}/deploy?stage=${c.deploy.stage}`); } catch (e) { bad.push(`${c.name}: ${e.message}`); }
  }
  toast(bad.length ? bad.join('. ') : l.length > 1 ? `${l.length} installations canceled` : 'Installation canceled', !!bad.length);
  refresh();
}

function cancelOne(c, refresh) {
  const m = modal('Cancel the installation', [h('div', {}, h('p', { style: 'margin-top:0' }, `${c.deploy.edition || c.deploy.name} on ${c.name}.`), h('p', {}, loss(c)), c.deploy.stage === 'installing' && !c.online && !c.deploy.linux ? h('p', {}, 'The client is not connected now. It is stopped as soon as it connects.') : null),
  h('div', { class: 'actions' }, button('Keep installing', () => m.close()), button('Cancel installation', () => { m.close(); cancelAll([c], refresh); }, 'danger'))], { question: true });
}

function cancelSeveral(l, refresh) {
  const boxes = l.map(c => check(h('span', {}, `${c.id} (${c.name}): ${stepName(c.deploy)}`, h('div', { class: 'hint' }, loss(c))), true, { 'data-id': c.id }));
  const d = modal('Cancel installations', form([boxes], async () => {
    const some = l.filter((_, i) => boxes[i].input.checked);
    if (!some.length) throw new Error('choose at least one client');
    d.close();
    await cancelAll(some, refresh);
  }, 'Cancel these installations', [button('Keep installing', () => d.close())]));
}

// stagesPart is how far it is, or how it ended.
export function stagesPart(c) {
  const d = c.deploy, l = stepsOf(d);
  if (d.stage === 'failed') return h('div', { class: 'note bad', role: 'alert' }, h('span', {}, 'The installation did not finish: ' + sentence(d.error)));
  if (d.stage === 'canceled') return h('div', { class: 'note', role: 'status' }, h('span', {}, canceledText(c)));
  const at = l.findIndex(s => s[0] === d.stage);
  return h('ol', { class: 'stages' }, l.map(([, name], i) => h('li', { class: i < at || d.stage === 'ready' ? 'done' : i === at ? 'now' : '', 'aria-current': i === at ? 'step' : null }, name)));
}

export const notesPart = d => d.notes?.length ? h('div', { class: 'note warn' }, h('div', {}, h('b', {}, 'Not everything worked. The rest went on.'), h('ul', {}, d.notes.map(n => h('li', {}, sentence(n)))))) : null;

// stepButtons: again fills in the form with the same answers and sends it.
export function stepButtons(c, refresh, again, ...more) {
  const d = c.deploy, l = [underWay(c) ? button('Cancel installation', () => cancelOne(c, refresh), 'danger', { 'data-k': 'cancel' }) : null,
    again && ['canceled', 'failed'].includes(d.stage) ? button('Install again', again, 'primary', { 'data-k': 'again' }) : null, ...more].filter(Boolean);
  return l.length ? h('div', { class: 'actions' }, l) : null;
}

// finishing says which of the updates and programs is being installed now.
export function finishing(c) {
  const jobs = (c.windows?.jobs || []).filter(j => j.deploy === c.deploy.id), now = jobs.find(j => j.state === 'running') || jobs.findLast(j => j.state === 'waiting');
  if (c.deploy.stage !== 'finishing' || !now) return null;
  return h('p', {}, h('b', {}, now.name), `: ${now.state === 'running' ? now.step || 'running' : c.windows.online ? 'starts soon' : `waits until ${systemOf(c.deploy)} is back`}`);
}

// installsPanel lists the installations of all clients that are under way.
export function installsPanel(s, linux, refresh) {
  const l = s.clients.filter(c => underWay(c) && !!c.deploy.linux === linux);
  if (!l.length) return null;
  return panel('Installations under way', table(['Client', 'System', 'Step', 'Drive', ''], l.map(c => h('tr', {},
    h('td', {}, h('a', { href: '#' + deployPage(c) }, `${c.id} (${c.name})`)), h('td', {}, c.deploy.edition || c.deploy.name),
    h('td', {}, stepName(c.deploy) + (linux && c.deploy.stage === 'installing' ? `, ${c.deploy.linux.percent || 0}%` : c.deploy.paused ? ', paused' : '')), h('td', {}, c.deploy.diskName),
    h('td', {}, h('div', { class: 'actions tight', style: 'justify-content:flex-end' }, button('Cancel', () => cancelOne(c, refresh), 'danger', { 'data-k': 'cancel-' + c.id, 'aria-label': `Cancel the installation on ${c.name}` }))))), ''),
  l.length > 1 ? button('Cancel several', () => cancelSeveral(l, refresh), '', { 'data-k': 'cancel-more' }) : null);
}

// deployLine tells the boot menu about an installation that is under way.
export function deployLine(c) {
  const d = c.deploy;
  if (!underWay(c)) return null;
  if (d.vm && d.stage === 'installing') return h('div', {}, `${d.edition || d.name}: ${stepName(d)}`, h('div', { class: 'hint' }, `It goes on the drive of the VM ${d.vm.name}. That VM then starts from it by itself.`));
  return h('div', {}, `${d.edition || d.name}: ${stepName(d)}`, h('div', { class: 'hint' }, ['waiting', 'installing'].includes(d.stage)
    ? `The client boots the installation until ${systemOf(d)} is on the drive. Then this setting changes by itself to ${inVM(d) ? 'the hypervisor, which starts its VM' : 'the drive ' + d.diskName}, so that the installation goes on.`
    : inVM(d) ? 'The hypervisor starts, and the installation goes on in its VM.' : 'The boot setting was changed to the drive by itself, so that the installation goes on.'));
}

export const driveName = d => `${d.name}: ${d.model || 'drive'}, ${bytes(d.sizeBytes)}`;

// targetsOf lists the drives of a VM that a system can be installed on.
export const targetsOf = v => v.config.disks.filter(d => ['file', 'local', 'san'].includes(d.kind) && !d.cdrom);
export const diskName = (v, d) => v.diskNames[d.id] || d.file || d.path || d.id;

// noTarget is shown in place of a form when the VM has no such drive.
export const noTarget = (c, v) => h('div', { class: 'note' }, h('span', {}, 'This VM has no virtual drive that a system can be installed on. Add one first. Drives of the client itself get a system from the client\'s own boot menu.'), button('Hardware', () => { location.hash = `client/${c.id}/vm/${v.id || 'first'}/hardware`; }, 'primary'));

// confirmEraseVM is the question before an installation on a VM's drive.
export const confirmEraseVM = (c, v, id, system, os) => confirmBox(`Erase the drive and install ${os}`, h('div', {}, h('p', {}, `${system} will be installed on the VM ${v.name} of ${c.name}. Everything on this drive of the VM will be erased:`),
  h('ul', {}, h('li', {}, h('b', {}, diskName(v, v.config.disks.find(d => d.id === id))))), h('p', {}, c.online ? `The installation starts at once. When it is done, ${v.name} starts from this drive.` : 'The client is offline. The installation starts the next time it starts.')), 'Erase and install', true);

// confirmErase is asked before every installation.
export function confirmErase(c, d, system, os, ...more) {
  const parts = d.partitions || [];
  return confirmBox(`Erase the drive and install ${os}`, h('div', {}, h('p', {}, `${system} will be installed on ${c.name}. Everything on this drive will be erased:`),
    h('ul', {}, h('li', {}, h('b', {}, driveName(d)), d.serial ? `, serial number ${d.serial}` : '')),
    parts.length ? [h('p', {}, 'It has these partitions now:'), h('ul', {}, parts.map(p => h('li', {}, [p.name, bytes(p.sizeBytes), p.fsType, p.label && `"${p.label}"`].filter(Boolean).join(', '))))] : h('p', {}, 'It has no partitions now.'), more), 'Erase and install', true);
}
