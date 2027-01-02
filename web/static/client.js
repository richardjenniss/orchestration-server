// The views of one client: its menu, status, hardware, tests and settings. Its VMs are in hypervisor.js.
import { h, api, toast, sentence, bytes, speed, pct, duration, when, button, panel, list, table, meter, field, text, select, check, form, confirmBox } from './ui.js';
import { isHost, kindOf, pcOf, newVMLink } from './machines.js';
import { chart } from './chart.js';
import { deployWindows, windowsPC, deployState, installing } from './windows.js';
import { deployLinux, linuxPC } from './linux.js';
import { deployPage } from './deploy.js';
import { osOf, ownSystem, osPlace, inVM, winOnly, windowsState, winSummary } from './winagent.js';
import { sendClients } from './glpi.js';
import { labelButton, printLabels } from './labels.js';
import { pictureButton, takePictures } from './pictures.js';
import { bootMenu, sanTab, bootState, bootNotes, bootFacts, isStorage, waiting } from './boot.js';
import { bitLockerPanel, keysMissing } from './bitlocker.js';
import { drivesPanel, jobsPanel, lastPanel } from './drives.js';
import { windowsKeyPanel } from './windowskey.js';
import { clientHealth } from './health.js';
import { terminalOf, terminalBusy, terminalState, terminalNotes, localDialog } from './terminals.js';
import { reserved } from './disks.js';
import { containersTab, containerPages, ctRunning, ctNames } from './containers.js';
import { guestsPanel } from './guests.js';
import { vmAddress, localVM, hypervisorPage, newVMPage, vmScreen, vmSummary, vmSettings, vmBoot, vmHardware, vmBackup } from './hypervisor.js';
import { monitorName } from './vms.js';
import { machinePanel, processorPanel, devicePanels } from './machine.js';
import { clientUSB } from './usb.js';
import { consolePane, consolePreview } from './console.js';
import { taskHistory } from './tasks.js';
import { reportButtons } from './paper.js';
import { diagButton } from './diag.js';
import { clientNetwork } from './clientnet.js';
import { networkTests } from './nettest.js';
import { clientFlows } from './netflow.js';

export const jobOf = c => [c.test, c.backup, c.restore, c.backupTest, c.copy, c.scan, c.health?.job].find(j => j?.state === 'running') || waiting(c);
export const vmOf = c => c.online && c.mode === 'hypervisor' ? c.status?.vm : null;
// runningVMs lists the states of the VMs that run, and runningVM is that of one, or null.
export const runningVMs = c => !vmOf(c) ? [] : (c.status.vms?.length ? c.status.vms : [c.status.vm]).filter(v => v.state !== 'stopped');
export const runningVM = (c, id) => runningVMs(c).find(v => (v.vmId || '') === id) || null;

export const nameOfVM = (c, id) => c.vms.find(v => v.id === id)?.name || 'VM';

export function clientState(c) {
  if (waiting(c)) return `Restarting for a ${waiting(c).kind}`;
  const w = windowsState(c) || deployState(c) || bootState(c);
  if (w) return w;
  if (!c.online) return 'Offline';
  const job = jobOf(c);
  if (job) return `${{ test: 'Testing hardware', backup: 'Backing up', restore: 'Restoring a drive', copy: 'Copying a disk', scan: 'Scanning for viruses', backuptest: 'Testing a backup', firmware: 'Installing firmware' }[job.kind]}, ${Math.floor(job.percent)}%`;
  if (c.mode !== 'hypervisor') return c.needsReboot ? 'Restart needed' : 'Waiting for an orchestration';
  const vm = vmOf(c);
  if (!vm) return 'Connecting';
  if (vm.state === 'stopped' && terminalOf(c)) return terminalState(c);
  const many = runningVMs(c).length, name = c.vms.length > 1 && vm.state !== 'stopped' ? nameOfVM(c, vm.vmId || '') : 'VM';
  const n = ctRunning(c).length, cts = `${n} container${n === 1 ? '' : 's'}${terminalBusy(c) ? `, remote terminal ${terminalOf(c).name}` : ''}`, term = terminalBusy(c) ? `, remote terminal ${terminalOf(c).name}` : '';
  if (n && vm.state === 'stopped') return `${cts} running`;
  if (many > 1) return `${many} VMs running${n ? `, ${cts}` : term}`;
  return { running: `${name} running`, paused: vm.detail ? `${name} halted (${vm.detail})` : `${name} paused`, stopped: c.vms.length ? 'VM stopped' : 'No VM yet' }[vm.state] + (n ? `, ${cts}` : term);
}
// clientLamp is the kind of dot that shows the state of a client.
export function clientLamp(c) {
  const s = vmOf(c)?.state;
  return s === 'running' || winOnly(c) || terminalBusy(c) || s === 'stopped' && ctRunning(c).length ? 'run' : s === 'paused' ? 'pause' : c.online ? 'on' : '';
}
export const clientDot = c => h('span', { class: 'dot ' + clientLamp(c), title: clientState(c) });

export async function act(c, action, refresh, force, vm) {
  try { await api('POST', `/clients/${c.id}/action`, { action, force: !!force, vm }); } catch (e) { toast(e.message, true); }
  refresh();
}
// startVM asks before it starts a VM for which the memory may be too small.
export async function startVM(c, vm, refresh, force) {
  const v = c.vms.find(x => x.id === vm), locked = force ? [] : (c.inventory?.disks || []).filter(d => v && hasDrive(v, d) && keysMissing(c, d).length);
  if (locked.length && !await confirmBox('BitLocker key missing', `${locked.map(d => d.model || d.name).join(' and ')} ${locked.length > 1 ? 'are' : 'is'} locked with BitLocker, and no recovery key is saved. Windows will probably ask for it on the console. You can save the key beside the drive, on the Hardware page of the ${kindOf(c)}, and it is typed in for you.`, 'Start anyway')) return;
  try { await api('POST', `/clients/${c.id}/action`, { action: 'start', vm, force: !!force }); } catch (e) {
    if (e.data?.force && await confirmBox('Not enough memory', `${sentence(e.message)} If you start it anyway and the VMs use all of their memory, Linux ends one of them, and its unsaved work is lost.`, 'Start anyway', true)) return startVM(c, vm, refresh, true);
    if (!e.data?.force) toast(e.message, true);
  }
  return refresh();
}
export async function deleteClient(c, refresh) {
  const again = check('Also restart the machine, so that it starts fresh right away', true);
  const text = h('div', {}, h('p', { style: 'margin-top:0' }, 'Its inventory, VM hardware, settings and saved BitLocker keys are deleted from this server. The machine\'s own drives are not touched.'),
    h('div', {}, c.online ? [again, h('div', { class: 'hint' }, 'Without a restart it comes back as a new client within seconds.')] : c.windows?.online ? 'It comes back as a new client within seconds, because the agent in its system runs. To prevent that, remove the agent there first.' : 'The next time the machine starts from its iPXE drive, it appears as a new client.'),
    runningVMs(c).length ? h('p', {}, 'A VM is running on it. Restarting the machine is like pulling the VM\'s power plug.') : null,
    ctRunning(c).length ? h('p', {}, `These containers are running: ${ctNames(c)}.`) : null);
  if (!await confirmBox(`Delete ${c.id} (${c.name})`, text, 'Delete client', true)) return;
  try {
    await api('DELETE', `/clients/${c.id}${c.online && again.input.checked ? '?restart=1' : ''}`);
    toast('Client deleted'); location.hash = 'server/clients';
  } catch (e) { toast(e.message, true); }
  refresh();
}
const refreshButton = (c, refresh) => button('Refresh hardware', async e => {
  const b = e.currentTarget;
  b.disabled = true; b.textContent = 'Looking...';
  try { await api('POST', `/clients/${c.id}/action`, { action: 'refresh' }); toast('Hardware is up to date'); } catch (x) { toast(x.message, true); }
  b.disabled = false; b.textContent = 'Refresh hardware';
  refresh();
}, '', { disabled: !c.online, 'data-k': 'refresh-hw' });
const askAct = (c, action, refresh, title, msg, label, danger, vm) => async () => { if (await confirmBox(title, msg, label, danger)) act(c, action, refresh, true, vm); };
// vmActions are what can be done with one VM, and whether it can be done now. why says what is in the way of a start.
export function vmActions(c, id, refresh) {
  const all = runningVMs(c), vm = runningVM(c, id), on = !!vm, paused = vm?.state === 'paused', other = !on && !c.several && all.length > 0, job = jobOf(c), name = c.vms.length > 1 ? nameOfVM(c, id) : 'the VM';
  const v = c.vms.find(x => x.id === id);
  const why = c.vmProblem ? sentence(c.vmProblem).replace(/\.$/, '') : v?.away ? `It is on ${v.away.name}` : v?.moves ? 'Its drives are being copied to this client' : isStorage(c) ? 'This client runs as iSCSI storage, so it has no VM' : other ? `${nameOfVM(c, all[0].vmId || '')} runs now, and this client runs one VM at a time. You can change that on the Hypervisor page of the PC` : null;
  return { vm, on, paused, why,
    can: { start: !!vmOf(c) && !c.vmProblem && !v?.away && !v?.moves && !on && !other && !job, shutdown: on && !paused, reset: on, stop: on },
    start: () => startVM(c, id, refresh), shutdown: () => act(c, 'shutdown', refresh, false, id),
    reset: askAct(c, 'reset', refresh, `Reset ${name}`, 'This is like the reset button on a computer. Unsaved work in the VM is lost.', 'Reset', true, id),
    stop: askAct(c, 'stop', refresh, `Stop ${name}`, 'This is like pulling the power plug. Unsaved work in the VM is lost.', 'Stop', true, id) };
}

// ---- summary ----

const monitor = { vm: 'Shows the VM', status: 'Shows the status screen', none: 'Has no picture mode', card: 'The one at the graphics card shows the VM' };

// displayed names the VM or remote terminal on the PC's own monitor. latest returns the newest state and the client in it.
function displayed(c, latest, refresh) {
  const v = localVM(c), r = c.desktops.find(x => x.id === c.terminal), one = c.picked != null && c.picked !== v?.id && c.vms.find(x => x.id === c.picked);
  return h('span', {}, v ? h('a', { href: `#client/${c.id}/${vmAddress(v)}/summary` }, v.name) : r ? h('span', {}, 'The remote terminal ', h('a', { href: '#server/desktops' }, r.name)) : 'Nothing. The monitor shows our status screen', one ? h('span', { class: 'muted' }, ` (${one.name} was chosen there for now)`) : null, ' ',
    button('Change', () => localDialog(...latest(), refresh), '', { 'data-k': 'local-vm' }));
}

const memory = mb => bytes(mb * 2 ** 20);
async function lessMemory(c, v, refresh) {
  try { await api('PATCH', '/clients/' + c.id, { vmId: v.id, vm: { ...v.config, memoryMb: c.goodMemoryMb } }); toast(`${v.name} has ${memory(c.goodMemoryMb)} now`); } catch (e) { toast(e.message, true); }
  refresh();
}

// memoryMeter shows who has the memory of the client.
function memoryMeter(c, hst) {
  const own = c.status.containers || [], both = runningVMs(c).reduce((n, v) => n + v.memHost, 0) + own.reduce((n, x) => n + x.memory, 0), guests = Math.min(both, hst.memUsed), linux = hst.memUsed - guests;
  const names = own.some(x => x.state === 'running') ? 'VMs and containers' : 'VMs', parts = [['var(--s1)', 'Client\'s own Linux', linux], ['var(--s2)', names, guests]];
  return h('div', { class: 'meter' }, h('div', { class: 'l' }, h('span', {}, 'Memory'), h('span', { class: 'num' }, `${bytes(hst.memUsed)} of ${bytes(hst.memTotal)}`)),
    h('div', { class: 't parts' }, parts.filter(x => x[2]).map(([color, name, n]) => h('div', { class: 'f', title: `${name}: ${bytes(n)}`, style: `width:${n / hst.memTotal * 100}%;background:${color}` }))),
    h('div', { class: 'legend' }, parts.map(([color, name, n]) => h('span', {}, h('i', { style: `background:${color}` }), `${name} `, h('span', { class: 'num' }, bytes(n)))), h('span', {}, h('i', { class: 'free' }), 'Free ', h('span', { class: 'num' }, bytes(hst.memTotal - hst.memUsed)))));
}

// hardwareOf leaves out what has no effect on a running VM.
const hardwareOf = vm => JSON.stringify({ ...vm, autoStart: null, usb: null });

export function notes(c, refresh) {
  const vm = vmOf(c), out = [];
  const inv = c.inventory;
  if (installing(c)) {
    if (c.deploy.vm && c.deploy.stage === 'installing' && !c.deploy.paused) return [h('div', { class: 'note' }, h('span', {}, `${c.deploy.linux ? 'Linux' : 'Windows'} is being installed on the drive of ${c.deploy.vm.name}, in a temporary VM.`), button('Show installation', () => { location.hash = deployPage(c); }, 'primary'))];
    if (c.deploy.linux) return [h('div', { class: 'note' }, h('span', {}, c.deploy.vm ? 'A Linux installation waits for this client.' : 'A Linux installation waits for this client to restart.'), button('Show installation', () => { location.hash = deployPage(c); }, 'primary'))];
    return [h('div', { class: 'note' }, h('span', {}, c.deploy.stage === 'waiting' ? 'A Windows installation waits for this client.' : c.deploy.paused ? 'Windows Setup is paused before it erases the drive. You can choose drivers now.' : 'Windows Setup is running in a temporary VM and copies Windows to the client\'s drive.'), button('Show installation', () => { location.hash = deployPage(c); }, 'primary'))];
  }
  if (!isHost(c)) out.push(...terminalNotes(c, refresh), ...bootNotes(c, refresh));
  if (c.vmProblem && c.vms.length) out.push(h('div', { class: 'note warn' }, h('span', {}, `VMs can't run on this server now: ${sentence(c.vmProblem)}`)));
  const restart = () => button('Restart client', runningVMs(c).length ? askAct(c, 'reboot', refresh, 'Restart the client', 'A VM on this client is still running. Restarting is like pulling its power plug.', 'Restart client', true) : () => act(c, 'reboot', refresh), 'primary');
  const res = reserved(c, refresh);
  if (res) out.push(res);
  if (isHost(c)) ; // what follows is about its own start
  else if (c.needsReboot && !c.boot.hasNext && !c.boot.fallback) out.push(h('div', { class: 'note warn' }, h('span', {}, c.orchestration ? `Restart this client so that it starts ${c.boot.name}.` : 'Restart this client so that it starts without an orchestration.'), restart()));
  else if (c.oldVersion) out.push(h('div', { class: 'note warn' }, h('span', {}, `This client still runs ${c.version}. Restart it, so that it gets the version of this server.`), restart()));
  const job = jobOf(c);
  if (job && job.state === 'running') out.push(h('div', { class: 'note' }, h('span', {}, { test: 'A hardware test is running.', backup: `A backup of ${job.drive} is running.`, restore: `A backup is being restored to ${job.drive}.`, scan: 'A virus scan is running.', backuptest: `The backup ${job.file} is being tested.`, firmware: 'Firmware is being installed. Don\'t turn the client off.', copy: 'A disk is being copied.' }[job.kind] || '', ` ${c.boot?.returning ? `The PC then restarts into ${c.boot.back}.` : job.drives?.length || job.kind === 'backuptest' ? 'VMs on other drives can run meanwhile.' : 'The VM can start when it is finished.'} ${Math.floor(job.percent)}% done.`),
    button('Show', () => { location.hash = job.kind === 'scan' && !job.drives?.length ? 'server/virus' : job.kind === 'backuptest' ? 'server/schedules' : `client/${c.id}/${{ test: 'hardware/tests', firmware: 'hardware/health' }[job.kind] || 'hardware'}`; })));
  if (!isHost(c) && !c.orchestration && !c.needsReboot) out.push(h('div', { class: 'note' }, h('span', {}, c.online ? 'The hardware inventory is saved and the client is waiting. Choose what to boot to continue.' : 'No orchestration is assigned to this client.'), button('Open the boot menu', () => { location.hash = `client/${c.id}/boot`; }, 'primary')));
  if (isStorage(c)) out.push(h('div', { class: 'note' }, h('span', {}, 'This client runs as iSCSI storage. It has no VM, so Start, Shut down, Pause, Reset and Stop are off.'), button('Show targets', () => { location.hash = `client/${c.id}/boot/iscsi`; })));
  const of = id => c.vms.length > 1 ? ` of ${nameOfVM(c, id)}` : '';
  for (const r of vm ? (c.status.vms || [vm]) : []) {
    const id = r.vmId || '', v = c.vms.find(x => x.id === id), u = r.unlock;
    if (!v) continue;
    if (r.lastError) out.push(h('div', { class: 'note bad' }, h('span', {}, `The last start${of(id)} failed: ${sentence(r.lastError)}`)));
    if (r.state === 'stopped') continue;
    if (r.config && hardwareOf(r.config) !== hardwareOf(v.config)) out.push(h('div', { class: 'note warn' }, h('span', {}, `The hardware${of(id) || ' of the VM'} was changed after it started. Shut it down and start it again to use the new settings.`)));
    if (u && (u.state === 'refused' || u.state === 'failed')) out.push(h('div', { class: 'note warn' }, h('span', {}, `BitLocker${of(id)}: ${sentence(u.error)}`), button('Open console', () => { location.hash = `client/${c.id}/${vmAddress({ id })}/console`; })));
  }
  for (const v of c.vms) if (c.goodMemoryMb && v.config.memoryMb > c.goodMemoryMb && !v.profile && !v.home) out.push(h('div', { class: 'note warn' }, h('span', {}, `${v.name} is set to ${memory(v.config.memoryMb)}, which leaves ${isHost(c) ? 'the server and its services' : 'the client\'s own Linux'} too little memory. Up to ${memory(c.goodMemoryMb)} is fine on this ${kindOf(c)}.${runningVM(c, v.id) ? ' The change counts after the VM was shut down and started again.' : ''}`),
    button(`Set to ${memory(c.goodMemoryMb)}`, () => lessMemory(c, v, refresh), 'primary', { 'data-k': 'less-memory-' + v.id })));
  const mem = c.online && c.status?.host;
  if (c.several && runningVMs(c).length > 1 && mem?.memTotal && mem.memUsed / mem.memTotal > 0.92) out.push(h('div', { class: 'note warn' }, h('span', {}, `The memory of this ${kindOf(c)} is almost full: ${bytes(mem.memUsed)} of ${bytes(mem.memTotal)} are in use. Shut down a VM, or Linux ends one when nothing is left.`)));
  if (c.mode === 'hypervisor' && inv && !inv.kvm && !c.vmProblem) out.push(h('div', { class: 'note warn' }, h('span', {}, 'Hardware virtualization is off, so the VM will be very slow. Turn on VT-x or AMD-V in this machine\'s BIOS setup.')));
  return out;
}

// lastHour shows the measurements of the last hour as graphs, or as a table with cols: [heading, text of one measurement].
// With vm, they are those of one VM.
export function lastHour(id, charts, cols, vm) {
  const grid = h('div', { class: 'charts' }, charts.map(x => x.el)), tab = h('div', { hidden: true });
  let hist = [], asTable = false, at = 0, closed = false;
  const fillTable = () => tab.replaceChildren(panel('Last hour, newest first', table(['Time', ...cols.map(x => x[0])],
    [...hist].reverse().filter((_, i) => i % 12 === 0).map(d => h('tr', {}, h('td', { class: 'num' }, new Date(d.t).toLocaleTimeString()), cols.map(x => h('td', { class: 'num' }, x[1](d))))), 'No measurements yet.')));
  const toggle = button('Show as table', () => {
    asTable = !asTable; grid.style.display = asTable ? 'none' : ''; tab.hidden = !asTable;
    toggle.textContent = asTable ? 'Show as graphs' : 'Show as table'; fillTable();
  });
  const el = h('div', {}, h('div', { class: 'actions', style: 'margin:0 0 10px;justify-content:space-between' }, h('h2', {}, 'Last hour'), toggle), grid, tab);
  return {
    el, close() { closed = true; },
    update(show) {
      el.style.display = show || hist.length ? '' : 'none';
      if (Date.now() - at < 4500) return;
      at = Date.now();
      api('GET', `/clients/${id}/history${vm === undefined ? '' : `?vm=${vm}`}`).then(d => { if (closed) return; hist = d; charts.forEach(x => x.update(d)); if (asTable) fillTable(); }).catch(() => {});
    },
  };
}

const summary = {
  open(el, { refresh, swap, id }) {
    const top = h('div'), s1 = 'var(--s1)';
    const graphs = lastHour(id, [chart('Processor', [{ key: 'hostCpu', name: 'Client', color: s1 }], { format: v => `${Math.round(v)}%`, max: 100 }), chart('Memory', [{ key: 'hostMem', name: 'Client', color: s1 }], { format: v => bytes(v, 1) })],
      [['#Processor', d => pct(d.hostCpu)], ['#Memory', d => bytes(d.hostMem)]]);
    let newest = null;
    el.append(top, graphs.el);
    return {
      close: graphs.close,
      update(state, c) {
        newest = [state, c];
        const st = c.status, hst = c.online ? st?.host : null;
        swap(top, notes(c, refresh), h('div', { class: 'cols' },
          panel('Client', h('div', { class: 'in' }, hst ? [
            meter('Processor', `${pct(hst.cpuPercent)} of ${c.inventory.threads} threads`, hst.cpuPercent / 100),
            memoryMeter(c, hst),
            hst.swapTotal ? meter('Swap (compressed memory)', `${bytes(hst.swapUsed)} of ${bytes(hst.swapTotal)}`, hst.swapUsed / hst.swapTotal) : null] : null,
          list([['State', clientState(c)], ['Connection', c.online ? 'Connected' : 'Offline'], ['Address', c.ip || 'None'], hst && ['Running for', duration(hst.uptimeSec)], c.inventory && ['Displayed locally', displayed(c, () => newest, refresh)], c.online && ['Version', c.oldVersion ? `${c.version}, this server has ${state.host.version}` : c.version], c.online && ['Kernel', c.kernel], ...bootFacts(c),
            c.test && ['Hardware test', h('a', { href: `#client/${c.id}/hardware/tests` }, `${results[c.test.state]}, ${when(c.test.at)}`)], ...[['Last backup', c.backup], ['Last restore', c.restore]].map(([n, j]) => j && [n, h('a', { href: `#client/${c.id}/hardware` }, `${j.state === 'passed' ? 'Finished' : results[j.state]}, ${when(j.at)}`)])])),
          diagButton(state, c, 'client'), refreshButton(c, refresh), button('Send to GLPI', () => sendClients([c], state, refresh), '', { disabled: !c.online }), labelButton(state, () => printLabels({ clients: [c.id] }, () => c.online ? sendClients([c], state, refresh, true) : toast('Turn the client on first, so that its hardware can be read', true)), { 'data-k': 'print-label' }),
          pictureButton(state, () => takePictures({ client: c.id }, () => c.online ? sendClients([c], state, refresh) : toast('Turn the client on first, so that its hardware can be read', true))), button('Delete client', () => deleteClient(c, refresh), 'danger')),
          guestsPanel(c, () => client, refresh)),
        hst ? panel('Client network adapters', table(['Adapter', 'Address', 'Cable', '#Receiving', '#Sending'], hst.nics.map(n => h('tr', {}, h('td', {}, n.name, n.mac === c.bootMac ? h('span', { class: 'muted' }, ' (boot adapter)') : null),
          h('td', { class: 'mono' }, n.mac), h('td', {}, n.up ? 'Connected' : 'No cable'), h('td', { class: 'num' }, speed(n.rxPs)), h('td', { class: 'num' }, speed(n.txPs)))), 'None')) : null);
        graphs.update(!!st);
      },
    };
  },
};

// ---- hardware ----

// usedBy links to the VMs that have a drive or an adapter of the client, at the place where it can be taken away.
const usedBy = (c, other, has) => {
  const l = [other, ...c.vms.filter(has).map(v => h('a', { href: `#client/${c.id}/${vmAddress(v)}/hardware` }, v.name))].filter(Boolean);
  return l.length ? l.map(x => h('div', {}, x)) : h('span', { class: 'muted' }, 'Nothing');
};
// runsOn finds the running VM that has a drive of the client, or a file on it.
export const runsOn = (c, d) => runningVMs(c).find(v => hasDrive({ config: v.config || c.vms.find(x => x.id === (v.vmId || ''))?.config || { disks: [] } }, d));
export const hasDrive = (v, d) => v.config.disks.some(x => x.path && (x.path === d.path || d.partitions.some(p => p.path === x.path)));

// hardware is the real machine: everything Linux sees on the client, usable by a VM or not.
const hardware = {
  open(el, { refresh, swap }) {
    let state = null;
    return {
      update(s, c) {
        const i = c.inventory;
        state = s;
        if (!i) { swap(el, h('div', { class: 'note' }, 'Hardware becomes available after the client\'s first start.')); return; }
        swap(el, h('div', { class: 'sechead first' }, h('h2', { class: 'sec' }, 'Hardware of this client'), h('span', { class: 'muted' }, `Updated ${when(c.inventoryAt)}${c.online ? `. The client runs ${c.version}` : ''}`), h('span', { class: 'sp' }), reportButtons('hardware', c.id), refreshButton(c, refresh)), jobsPanel(c, refresh),
          h('p', { class: 'muted', style: 'margin-top:0' }, 'Devices that are plugged in or pulled show up here by themselves. VMs can use the drives, the wired network adapters and the USB devices. Follow a link under Used by to change that.'),
          h('div', { class: 'cols' }, machinePanel(i, [['UUID', h('span', { class: 'mono' }, c.uuid || 'None')]]), processorPanel(i, [['Virtualization', i.kvm ? 'Available' : 'Not available. Check the BIOS setup.']])),
          drivesPanel(s, c, () => [state, state.clients.find(x => x.id === c.id)], refresh, d => usedBy(c, d.bootDrive ? 'iPXE start' : c.san?.drives.includes(d.path) ? h('a', { href: `#client/${c.id}/boot/iscsi` }, 'iSCSI storage') : null, v => hasDrive(v, d))),
          lastPanel(c, refresh),
          panel('Monitors', [i.graphicsProblem ? h('div', { class: 'in' }, h('div', { class: 'note warn', style: 'margin:0' }, h('span', {}, i.graphicsProblem), button('Set the size', () => { location.hash = `client/${c.id}/boot`; }))) : null, table(['Name', 'Best size', 'Connector'], (i.monitors || []).map(m => h('tr', {}, h('td', {}, monitorName(m)), h('td', {}, `${m.width} x ${m.height}`), h('td', {}, m.port || 'Unknown'))), 'No monitor was found, or its size is not known. VMs with an automatic screen size use the size of the last one.')]),
          windowsKeyPanel(c), bitLockerPanel(c, refresh),
          panel('Network adapters', table(['Name', 'Model', 'MAC address', 'Driver', 'Cable', '#Speed', 'Used by'], i.nics.map(n => h('tr', {}, h('td', {}, n.name), h('td', {}, n.model || 'Unknown'), h('td', { class: 'mono' }, n.mac), h('td', {}, n.driver), h('td', {}, n.carrier ? 'Connected' : 'No cable'), h('td', { class: 'num' }, n.speedMb > 0 ? `${n.speedMb} Mb/s` : ''),
            h('td', {}, usedBy(c, n.boot || n.mac === c.bootMac ? 'Hypervisor' : null, v => v.config.nics.some(x => x.adapter === n.mac))))), 'None')),
          devicePanels(i, clientUSB(c, () => state, refresh)));
      },
    };
  },
};

// ---- hardware tests ----

const results = { waiting: 'Waiting', running: 'Running', passed: 'Passed', failed: 'Failed', skipped: 'Skipped', canceled: 'Canceled' };
const dots = { running: 'pause', passed: 'run', failed: 'err' };
export const result = (state, label) => h('span', { class: 'st ' + (state === 'failed' ? 'fail' : '') }, h('span', { class: 'dot ' + (dots[state] || '') }), label || results[state]);
export const lost = c => c.online ? null : h('p', { class: 'fail', style: 'margin:8px 0 0' }, 'The client does not answer. If it crashed or restarted, this is marked as failed as soon as it is back.');
export const vmBusy = c => runningVMs(c).length > 0;
export const cancelButton = (c, refresh, what, more = '') => button('Cancel', async () => {
  if (!await confirmBox(`Cancel the ${what}`, `The ${what} stops.${more}`, `Cancel the ${what}`, true)) return;
  try { await api('POST', `/clients/${c.id}/cancel`); } catch (e) { toast(e.message, true); }
  refresh();
}, 'danger');

export const testPanel = (c, t, refresh) => panel(t.state === 'running' ? 'Hardware test in progress' : 'Results', [
  h('div', { class: 'in' }, t.state === 'running' ? [meter(`Running for ${duration(t.seconds)}`, `${Math.floor(t.percent)}%`, t.percent / 100), lost(c)]
    : h('div', {}, result(t.state, { passed: 'All tests passed', failed: sentence(t.error || 'Failed'), canceled: 'Canceled' }[t.state])),
  h('div', { class: 'muted', style: 'margin-top:6px' }, `${t.thorough ? 'Thorough' : 'Quick'} test, started ${when(t.at)}`)),
  table(['Test', 'Result', 'Details', '#Time'], (t.tests || []).map(x => h('tr', {}, h('td', {}, x.name), h('td', {}, result(x.state, x.state === 'running' ? `Running, ${Math.floor(x.percent)}%` : '')), h('td', {}, x.detail ? sentence(x.detail) : ''), h('td', { class: 'num' }, x.seconds ? duration(x.seconds) : ''))), 'No results were received.'),
], ...(t.state !== 'running' ? reportButtons('tests', c.id) : c.online ? [cancelButton(c, refresh, 'test')] : []));

const tests = {
  open(el, { refresh, swap }) {
    let shown = '';
    const pick = h('div'), out = h('div');
    el.append(pick, out);
    return {
      update(_, c) {
        const inv = c.inventory, t = c.test, job = jobOf(c);
        swap(out, t ? testPanel(c, t, refresh) : null);
        const key = JSON.stringify([inv?.disks.map(d => [d.path, d.name]), inv?.nics.map(n => [n.mac, n.name, n.carrier]), c.online, vmBusy(c), ctRunning(c).length, !!job]);
        if (key === shown) return;
        shown = key;
        if (!inv) return pick.replaceChildren(h('div', { class: 'note' }, 'Tests become available after the client\'s first start.'));
        const old = Object.fromEntries([...pick.querySelectorAll('input[data-t]')].map(i => [i.dataset.t, i.checked])), oldLen = pick.querySelector('select')?.value;
        const items = [['cpu', 'Processor', 'Calculates on all cores and checks the results.'], ['memory', 'Memory', 'Fills the free memory with patterns and reads them back.'],
          ...inv.disks.map(d => ['disk:' + d.path, `Drive ${d.name}: ${d.model || 'drive'}, ${bytes(d.sizeBytes)}`, d.bootDrive ? 'The client\'s iPXE drive.' : 'Health report, the drive\'s own self-test and a read test. Nothing is written.', !d.bootDrive]),
          ...inv.nics.map(n => ['net:' + n.mac, `Network adapter ${n.name}: ${n.model || n.mac}`, n.carrier ? 'Link, self-test, damaged packets and, on the client network, speed.' : 'No cable is connected.', n.carrier]),
          ['log', 'Hardware errors since the start', 'Looks for errors that Linux logged.']];
        const boxes = items.map(([id, name, hint, on = true]) => check(h('span', {}, name, h('span', { class: 'hint' }, ' ', hint)), old[id] ?? on, { 'data-t': id }));
        const len = select(oldLen || 'quick', [['quick', 'Quick: a few minutes'], ['thorough', 'Thorough: all memory and every sector of the drives, can take hours']]);
        const why = !c.online ? 'The client is offline.' : vmBusy(c) ? 'Shut all VMs down first. The tests need the hardware for themselves.' : ctRunning(c).length ? 'Stop the containers first. The tests need the hardware for themselves.' : job && job.kind !== 'test' ? 'A backup or a restore is running on this client.' : '';
        const f = form([field('Tests', h('div', {}, boxes)), field('Length', len), why ? h('p', { class: 'muted' }, why) : null], async () => {
          const ids = boxes.filter(b => b.input.checked).map(b => b.input.dataset.t);
          if (!ids.length) throw new Error('choose at least one test');
          await api('POST', `/clients/${c.id}/test`, { tests: ids, thorough: len.value === 'thorough' });
          toast('Hardware test started'); refresh();
        }, 'Start test');
        f.querySelector('button[type=submit]').disabled = !!why || !!job;
        pick.replaceChildren(panel('Hardware test', h('div', { class: 'in' }, f)));
      },
    };
  },
};

// ---- name, power ----

const settings = {
  open(el, { refresh }) {
    let shown = '';
    return {
      update(s, c) {
        const key = JSON.stringify([c.name, c.online]);
        if (key === shown || (shown && el.querySelector('[data-dirty]'))) return;
        shown = key;
        const patch = async (f, body, msg) => { await api('PATCH', '/clients/' + c.id, body); delete f.dataset.dirty; shown = ''; toast(msg); refresh(); };
        const name = text(c.name);
        const f2 = form([field('Name', name, `Also its DNS name: ${c.name}.${s.settings.domain}`)], () => patch(f2, { name: name.value }, 'Name saved'));
        f2.addEventListener('input', () => { f2.dataset.dirty = 1; });
        el.replaceChildren(panel('Name', h('div', { class: 'in' }, f2)),
          panel('Client machine', h('div', { class: 'in actions', style: 'margin:0' },
            button('Restart at once', askAct(c, 'reboot', refresh, 'Restart the client at once', 'This does not wait for anything, so use it only when Restart in the menu of this PC does not work. The physical machine restarts. Its containers are shut down first. If a VM is running, that is like pulling its power plug. A running test, backup or restore ends, and so do iSCSI connections.', 'Restart at once', true)),
            button('Power off at once', askAct(c, 'poweroff', refresh, 'Power off the client at once', 'This does not wait for anything, so use it only when Shut down in the menu of this PC does not work. The physical machine turns off. Its containers are shut down first. If a VM is running, that is like pulling its power plug.', 'Power off at once', true)),
            button('Delete client', () => deleteClient(c, refresh), 'danger'))));
      },
    };
  },
};

// osSummary is the first page of a PC that boots its own system.
const osSummary = {
  open(el, ctx) {
    let cur = null, on = null;
    const look = consolePreview(ctx.id, () => 'main'), rest = h('div');
    el.append(look.el, rest);
    return {
      close() { look.close(); cur?.close?.(); },
      update(s, c) {
        look.update(s, c);
        if (on !== winOnly(c)) { on = winOnly(c); cur?.close?.(); rest.replaceChildren(); cur = on ? winSummary.open(rest, ctx) : null; }
        if (on) return cur.update(s, c);
        const w = c.windows;
        ctx.swap(rest, notes(c, ctx.refresh), panel(w ? osOf(c) : 'System', h('div', { class: 'in' }, list([['State', clientState(c)], ...bootFacts(c), w && [osOf(c), w.os], w && ['Computer name', w.hostname], w && ['Last seen', when(w.lastSeen)]]),
          w ? null : h('p', { class: 'muted', style: 'margin-bottom:0' }, 'When our agent runs in the system of this PC, this page shows more, and Restart and Shut down ask that system first.'))));
      },
    };
  },
};

// ---- the tree and the menu ----

// leadOf tells what a client stands for: 'own' the system on its own drive, 'storage' its drives for other computers, 'vm' its VMs.
export const leadOf = c => ownSystem(c) ? 'own' : isStorage(c) ? 'storage' : 'vm';

// partOf tells what an address on the client is about: one of its VMs or containers, or the PC itself.
// key is the address of that part.
export function partOf(c, address) {
  const [kind, id] = address.split('/'), at = `client/${c.id}`;
  const v = kind === 'vm' && c.vms.find(y => vmAddress(y) === `vm/${id}`), x = kind === 'containers' && c.containers.find(y => y.id === id);
  if (v) return { kind: 'vm', c, v, key: `${at}/${vmAddress(v)}` };
  if (x) return { kind: 'ct', c, x, key: `${at}/containers/${x.id}` };
  return { kind: 'client', c, key: at };
}

const systemPages = w => w?.linux ? linuxPC : windowsPC;
// vmSystem is the page of the system in a VM, which gets the client as it is for that VM.
const vmSystem = v => ({ open(el, ctx) {
  const p = systemPages(v.windows).open(el, ctx);
  return { ...p, update(s, c) { const now = c.vms.find(x => x.id === v.id); if (now) p.update(s, inVM(c, now)); } };
} });

// The pages of one VM.
const vmPages = (c, v) => {
  const at = vmAddress(v), page = (id, name, p, more) => ({ id: `${at}/${id}`, name, vm: v.id, ...p, ...more });
  // The page of the system shows only while our agent in it is connected, but links to it always work.
  return [page('summary', 'Summary', vmSummary, { unfold: true, kids: [page('system', osPlace(inVM(c, v)), vmSystem(v), { hidden: !v.windows?.online })] }), page('console', 'Console', vmScreen), page('hardware', 'Hardware', vmHardware), v.home ? null : page('boot', 'Boot menu', vmBoot), page('settings', 'Options', vmSettings), v.home ? null : page('backup', 'Backup', vmBackup), page('history', 'Task history', taskHistory(c.id, 'vm:' + v.id))].filter(Boolean);
};

// clientMenu lists the pages of a part of a client. See menu.js for what an entry can have.
export function clientMenu(s, { kind, c, v, x }) {
  if (kind === 'vm') return vmPages(c, v);
  if (kind === 'ct') return containerPages(c, x);
  const w = c.windows, lead = leadOf(c), screen = target => ({ flush: true, open: (el, ctx) => consolePane(el, { ...ctx, target, page: `client/${ctx.id}/${target === 'own' ? 'own-screen' : 'screen'}` }) });
  const system = { id: 'system', name: `Manage ${osOf(c)}`, ...systemPages(w) };
  const iscsi = { id: 'boot/iscsi', name: 'iSCSI storage', hidden: true, ...sanTab };
  return [
    ...lead === 'own' ? [{ group: 'OS on this PC' }, { id: 'os', name: 'Summary', ...osSummary }, { id: 'screen', name: 'Console', ...screen('main') }, { ...system, hidden: !w }]
      : lead === 'storage' ? [{ group: 'iSCSI storage' }, { ...iscsi, name: 'Exported drives', hidden: false }] : [],
    { group: 'This PC' },
    { id: 'summary', name: 'Overview', ...summary },
    { id: 'hypervisor', name: 'Hypervisor', ...hypervisorPage, kids: [{ id: 'containers', name: 'Containers', ...containersTab }, { id: 'new-vm', name: 'Deploy new VM', ...newVMPage }] },
    { id: 'hardware', name: 'Hardware', ...hardware, kids: [{ id: 'hardware/health', name: 'Health', ...clientHealth }, { id: 'hardware/tests', name: 'Tests', ...tests }] },
    { id: 'network', name: 'Network', ...clientNetwork, kids: [{ id: 'network/tests', name: 'Network tests', ...networkTests }, { id: 'network/netflow', name: 'NetFlow', ...clientFlows }] },
    { id: 'boot', name: 'Boot menu', ...bootMenu, kids: [
      { id: 'boot/windows', name: 'Install Windows', hidden: true, ...deployWindows },
      { id: 'boot/linux', name: 'Install Linux', hidden: true, ...deployLinux }, lead === 'storage' ? null : iscsi].filter(Boolean) },
    ...lead === 'own' ? [] : [{ id: 'own-screen', name: 'Own screen', ...screen('own') }, { id: 'screen', name: 'Console', hidden: true, ...screen('main') }, { ...system, hidden: true }],
    { id: 'settings', name: 'Settings', ...settings },
    { id: 'history', name: 'Task history', ...taskHistory(c.id) },
  ].filter(Boolean);
}

// clientAddress turns addresses from before this menu, and those that depend on the client, into the address of a page.
// One that leads nowhere opens the first page.
export function clientAddress(c, page) {
  const [first, ...rest] = page.split('/'), w = c.windows, to = a => [a, ...rest].join('/');
  const old = { backup: 'hardware', health: 'hardware/health', tests: 'hardware/tests', san: 'boot/iscsi', console: 'screen',
    windows: w && !w.linux && !installing(c) ? 'system' : 'boot/windows', linux: w?.linux && !installing(c) ? 'system' : 'boot/linux' };
  // Before every VM had a place of its own, one was called main. Links to it open the one that is displayed locally.
  if (first === 'vm' && rest[0] === 'main') { const v = localVM(c) || c.vms[0]; return v ? [vmAddress(v), ...rest.slice(1)].join('/') : 'hypervisor'; }
  if (first === 'vm' && !c.vms.some(v => vmAddress(v) === `vm/${rest[0]}`)) return 'hypervisor'; // it was deleted
  if (first === 'containers' && rest[0] && !c.containers.some(x => x.id === rest[0])) return 'containers';
  return Object.hasOwn(old, first) ? to(old[first]) : page;
}
