// What installations of Windows and Linux have in common: how far they are,
// canceling them, and the question before a drive is erased.
import { isHost, kindOf, pcOf, nameIn, machineOf, machinesOf } from './machines.js';
import { h, api, toast, sentence, bytes, button, panel, table, field, select, check, form, modal, confirmBox } from './ui.js';
import { deployed } from './winagent.js';
import { newVMForm } from './hypervisor.js';

const open = ['waiting', 'installing', 'starting', 'finishing'];
export const underWay = c => !!c.deploy && open.includes(c.deploy.stage);
export const systemOf = d => d.linux ? 'Linux' : 'Windows';
// setupRuns says that the installer runs in a temporary VM now. The server shows it as the VM whose drive gets the system, or else as SETUP.
export const SETUP = 'install';
export const setupRuns = c => c.deploy?.stage === 'installing' && (!c.deploy.linux || !!c.deploy.vm);
// deployPage is the address of the page that shows the installation.
export const deployPage = c => `client/${c.id}/${c.deploy.vm ? `vm/${c.deploy.vm.id || 'first'}/boot` : c.deploy.linux ? 'boot/linux' : 'boot/windows'}`;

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
  if (d.paused) return 'Setup waits and has not erased the drive yet. It keeps what is on it.';
  if (d.stage === 'installing') return `The drive ${d.diskName} was erased already. ${os} Setup stops, and the drive has no system until you install one.`;
  if (d.stage === 'finishing') return `The step that runs now is finished, and the others are left out. ${os} stays on the drive and can be used.`;
  return `The drive ${d.diskName} was erased, and ${os} on it is not ready yet. ` + (d.vm ? `${d.vm.name} is stopped.`
    : `This server stops waiting for it, and the client starts the hypervisor next time. If it still shows ${os}' setup then, restart it by hand.`);
}

// canceledText is the same afterwards.
function canceledText(c) {
  const d = c.deploy, os = systemOf(d);
  if (d.at === 'finishing') return `Canceled. ${os} is on the drive and can be used. Updates and programs that had not started were left out.`;
  if (!d.erased) return `Canceled before the drive was erased. ${d.vm ? 'The VM' : 'The client'} keeps what is on it.`;
  if (d.at === 'installing') return `Canceled. The drive ${d.diskName} was erased, so it has no system now.`;
  return `Canceled before ${os} was ready. The drive ${d.diskName} was erased, and the system on it is not complete.` + (d.vm ? '' : ` The client starts the hypervisor next time. If it still shows ${os}' setup, restart it by hand.`);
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
  const m = modal('Cancel the installation', [h('div', {}, h('p', { style: 'margin-top:0' }, `${c.deploy.edition || c.deploy.name} on ${nameIn(c)}.`), h('p', {}, loss(c)), c.deploy.stage === 'installing' && !c.online && !c.deploy.linux ? h('p', {}, 'The client is not connected now. It is stopped as soon as it connects.') : null),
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
  const d = c.deploy, l = stepsOf(d).filter(x => !isHost(c) || x[0] !== 'waiting');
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
  const w = deployed(c), jobs = (w?.jobs || []).filter(j => j.deploy === c.deploy.id), now = jobs.find(j => j.state === 'running') || jobs.findLast(j => j.state === 'waiting');
  if (c.deploy.stage !== 'finishing' || !now) return null;
  return h('p', {}, h('b', {}, now.name), `: ${now.state === 'running' ? now.step || 'running' : w.online ? 'starts soon' : `waits until ${systemOf(c.deploy)} is back`}`);
}

// installsPanel lists the installations of all clients that are under way.
export function installsPanel(s, linux, refresh) {
  const l = machinesOf(s).filter(c => underWay(c) && !!c.deploy.linux === linux);
  if (!l.length) return null;
  return panel('Installations under way', table(['Client', 'System', 'Step', 'Drive', ''], l.map(c => h('tr', {},
    h('td', {}, h('a', { href: '#' + deployPage(c) }, `${c.id} (${c.name})`)), h('td', {}, c.deploy.edition || c.deploy.name),
    h('td', {}, stepName(c.deploy) + (linux && c.deploy.stage === 'installing' ? `, ${c.deploy.linux.percent || 0}%` : c.deploy.paused ? ', paused' : '')), h('td', {}, c.deploy.diskName),
    h('td', {}, h('div', { class: 'actions tight', style: 'justify-content:flex-end' }, button('Cancel', () => cancelOne(c, refresh), 'danger', { 'data-k': 'cancel-' + c.id, 'aria-label': `Cancel the installation on ${nameIn(c)}` }))))), ''),
  l.length > 1 ? button('Cancel several', () => cancelSeveral(l, refresh), '', { 'data-k': 'cancel-more' }) : null);
}

// deployLine tells the boot menu about an installation that is under way.
export function deployLine(c) {
  const d = c.deploy;
  if (!underWay(c)) return null;
  if (d.vm && d.stage === 'installing') return h('div', {}, `${d.edition || d.name}: ${stepName(d)}`, h('div', { class: 'hint' }, `It goes on the drive of ${d.vm.name}. That VM then starts from it by itself.`));
  return h('div', {}, `${d.edition || d.name}: ${stepName(d)}`, h('div', { class: 'hint' }, ['waiting', 'installing'].includes(d.stage)
    ? `The client boots the installation until ${systemOf(d)} is on the drive. Then this setting changes by itself to ${d.vm ? `the hypervisor, which starts ${d.vm.name}` : 'the drive ' + d.diskName}, so that the installation goes on.`
    : d.vm ? `The hypervisor starts, and the installation goes on in ${d.vm.name}.` : 'The boot setting was changed to the drive by itself, so that the installation goes on.'));
}

const driveName = d => `${d.name}: ${d.model || 'drive'}, ${bytes(d.sizeBytes)}`;

// targetsOf lists the drives of a VM that a system can be installed on. drives are those of the client.
const targetsOf = (v, drives) => v.config.disks.filter(d => !d.cdrom && (['file', 'local', 'san'].includes(d.kind) || d.kind === 'drive' && drives.some(x => x.path === d.path)));
const diskName = (v, d) => v.diskNames?.[d.id] || d.file?.split('/').pop() || d.path || d.id;

// placement asks where a new system goes: on a drive of the PC, or in a VM, which can also be made right here. With v, only
// its drive is asked for. again is the installation to repeat, and keep what was chosen before the page was left.
// It gives the fields els, get for the request, chosen for keep, confirm, and wrap, which puts the form for a new VM in
// place of the whole form until it is done. So nothing that was entered is lost. none is shown when there is no drive.
export function placement(s, c, refresh, { v, again, keep, os, least, usb = true, hint }) {
  const drives = c.inventory.disks.filter(d => !d.bootDrive && !d.borrowed), fits = drives.filter(d => d.sizeBytes >= least && (usb || d.transport !== 'usb'));
  if (v && !targetsOf(v, drives).length) return { none: h('div', { class: 'note' }, h('span', {}, 'This VM has no drive that a system can be installed on. Add one first.'), button('Hardware', () => { location.hash = `client/${c.id}/vm/${v.id || 'first'}/hardware`; }, 'primary')) };
  let client = c, state = s, making = false;
  const radio = (value, label, text) => h('label', { class: 'check' }, h('input', { type: 'radio', name: 'where', value, onchange: () => sync() }), h('span', {}, label, h('div', { class: 'hint' }, text)));
  const where = h('div', { role: 'radiogroup' }, radio('native', 'On the PC itself', `${os} gets a drive of the PC and runs without the hypervisor.`), radio('vm', 'As a VM', `${os} runs in a VM of this client, with a console in this web interface.`));
  const inVM = () => !!v || where.querySelector('input:checked')?.value === 'vm';
  const disk = select(keep.disk ?? (again && !again.vm ? again.disk : ''), [['', fits.length ? 'Choose a drive' : 'This PC has no drive that fits'], ...fits.map(d => [d.path, driveName(d)])], { 'aria-label': 'Drive of the PC' });
  const which = h('select', { 'aria-label': 'VM' }), target = h('select', { 'aria-label': 'Drive of the VM' });
  const local = check('Show this VM on the PC\'s own monitor', true), localRow = field('Display locally', local, 'Nothing is displayed locally on this PC yet. The keyboard and mouse there then work in this VM. You can change it later.');
  const rows = { native: field('Drive', disk, hint), which: field('VM', which, h('span', {}, 'A VM of this client, or a VM profile that it gets now. ', button('Make a new VM', () => make(), '', { 'data-k': 'new-vm' }))), target: field('Drive', target, hint) };
  const all = () => [...client.vms.filter(x => !x.home && !x.away), ...state.profiles.filter(p => !p.clients.includes(client.id)).map(p => ({ ...p, isNew: true }))];
  const vm = () => v || all().find(x => x.id === which.value && which.value !== '-') || (which.value === 'first' ? all().find(x => x.id === '') : null);
  const fill = now => {
    const l = all(), option = x => [x.id || 'first', `${x.name}${x.isNew ? ' (VM profile, new on this client)' : ''}${targetsOf(x, drives).length ? '' : ': has no drive yet'}`, !targetsOf(x, drives).length];
    which.replaceChildren(h('option', { value: '-' }, l.length ? 'Choose a VM' : 'There is no VM yet'), ...l.map(option).map(([value, label, off]) => h('option', { value, disabled: off }, label)));
    which.value = [...which.options].some(o => o.value === now && !o.disabled) ? now : '-';
  };
  const fillDisks = now => { const x = vm(); target.replaceChildren(...(x ? targetsOf(x, drives).map(d => h('option', { value: d.id }, diskName(x, d))) : [h('option', { value: '' }, 'Choose a VM first')])); if (now && [...target.options].some(o => o.value === now)) target.value = now; };
  const sync = () => {
    const on = inVM();
    rows.native.style.display = on ? 'none' : ''; rows.which.style.display = on && !v ? '' : 'none'; rows.target.style.display = on ? '' : 'none';
    localRow.style.display = on && !client.terminal && !client.vms.some(x => x.local) ? '' : 'none';
    disk.required = !on;
    if (on && !v && !all().length && !making) make();
  };
  const outer = h('div'), other = h('div', { hidden: true });
  // make opens the hardware of a new VM. The form stays as it is meanwhile.
  const close = () => { making = false; other.hidden = true; other.replaceChildren(); outer.firstChild.hidden = false; };
  function make() {
    making = true;
    const f = newVMForm(() => state, client, refresh, { os, deploy: async id => {
      state = await api('GET', '/state'); client = machineOf(state, c.id) || client;
      fill(id || 'first'); fillDisks(); close(); sync();
      outer.querySelector('form').dispatchEvent(new Event('input', { bubbles: true })); // it has answers that are not saved
      toast('The VM is there. Go on with the installation'); refresh();
    } });
    f.lastElementChild.prepend(button('Back to the installation', () => { close(); if (!all().length) where.querySelector('[value=native]').checked = true; sync(); }));
    other.replaceChildren(h('div', { class: 'sechead first' }, h('h2', { class: 'sec' }, `New VM for ${os}`)), h('p', { class: 'lead' }, 'Set up its hardware. After that you are back in the installation, with everything you entered there.'), f);
    other.hidden = false; outer.firstChild.hidden = true;
    other.querySelector('input')?.focus();
  }
  const was = keep.where ?? (again ? again.vm ? 'vm' : 'native' : 'native');
  where.querySelector(`[value=${was}]`).checked = true;
  if (!v) fill(keep.vm ?? (again?.vm ? again.vm.id || 'first' : all().filter(x => !x.isNew && targetsOf(x, drives).length).length === 1 ? all().find(x => targetsOf(x, drives).length).id || 'first' : '-'));
  fillDisks(keep.target ?? again?.vm?.disk);
  which.addEventListener('change', () => fillDisks());
  const els = [v ? null : field('Runs', where), rows.native, rows.which, rows.target, localRow];
  queueMicrotask(sync); // the form around it has to be there, because this can open the one for a new VM
  return {
    els, wrap: (f, lead) => { outer.replaceChildren(panel(`Install ${os}`, h('div', { class: 'in' }, lead ? [lead].flat() : null, f)), other); return outer; },
    chosen: () => ({ where: inVM() ? 'vm' : 'native', disk: disk.value, vm: which.value, target: target.value }),
    drive: () => inVM() ? null : drives.find(x => x.path === disk.value),
    get: () => inVM() ? { vm: { id: vm().id, disk: target.value, local: localRow.style.display !== 'none' && local.input.checked } } : { disk: disk.value },
    confirm(system, ...more) {
      if (!inVM()) return confirmErase(c, drives.find(x => x.path === disk.value), system, os, ...more);
      const x = vm();
      if (!x) throw new Error('choose a VM, or make a new one');
      return confirmBox(`Erase the drive and install ${os}`, h('div', {}, h('p', {}, `${system} will be installed in the VM ${x.name} of ${c.name}. Everything on this drive of the VM will be erased:`), h('ul', {}, h('li', {}, h('b', {}, target.selectedOptions[0].textContent))),
        h('p', {}, c.online ? `The installation starts at once. When it is done, ${x.name} starts from this drive, now and every time the ${pcOf(c)} starts.` : 'The client is offline. The installation starts the next time it starts.')), 'Erase and install', true);
    },
  };
}

// confirmErase is asked before every installation.
function confirmErase(c, d, system, os, ...more) {
  const parts = d.partitions || [];
  return confirmBox(`Erase the drive and install ${os}`, h('div', {}, h('p', {}, `${system} will be installed on ${c.name}. Everything on this drive will be erased:`),
    h('ul', {}, h('li', {}, h('b', {}, driveName(d)), d.serial ? `, serial number ${d.serial}` : '')),
    parts.length ? [h('p', {}, 'It has these partitions now:'), h('ul', {}, parts.map(p => h('li', {}, [p.name, bytes(p.sizeBytes), p.fsType, p.label && `"${p.label}"`].filter(Boolean).join(', '))))] : h('p', {}, 'It has no partitions now.'), more), 'Erase and install', true);
}
