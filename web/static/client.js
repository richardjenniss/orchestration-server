// The views of one client: status, console, hardware, tests, orchestration.
import { virtioKnown, virtioWarning } from './drivers.js';
import { h, api, toast, sentence, bytes, speed, pct, duration, when, button, panel, list, table, meter, field, text, number, select, check, form, confirmBox } from './ui.js';
import { chart } from './chart.js';
import { clientWindows, deployState, installing } from './windows.js';
import { clientLinux } from './linux.js';
import { winOnly, windowsState, windowsBar, winSummary } from './winagent.js';
import { sendClients } from './glpi.js';
import { bootMenu, sanTab, bootState, bootNotes, bootFacts, isStorage, wakeButton, waiting } from './boot.js';
import { backup } from './backup.js';
import { bitLockerPanel } from './bitlocker.js';
import { windowsKeyPanel } from './windowskey.js';
import { consoleTab } from './console.js';

export const jobOf = c => [c.test, c.backup, c.restore].find(j => j?.state === 'running') || waiting(c);
export const vmOf = c => c.online && c.mode === 'hypervisor' ? c.status?.vm : null;

export function clientState(c) {
  if (waiting(c)) return `Restarting for a ${waiting(c).kind}`;
  const w = windowsState(c) || deployState(c) || bootState(c);
  if (w) return w;
  if (!c.online) return 'Offline';
  const job = jobOf(c);
  if (job) return `${{ test: 'Testing hardware', backup: 'Backing up', restore: 'Restoring a drive' }[job.kind]}, ${Math.floor(job.percent)}%`;
  if (c.mode !== 'hypervisor') return c.needsReboot ? 'Restart needed' : 'Waiting for an orchestration';
  const vm = vmOf(c);
  if (!vm) return 'Connecting';
  return { running: 'VM running', paused: vm.detail ? `VM halted (${vm.detail})` : 'VM paused', stopped: 'VM stopped' }[vm.state];
}
export function clientDot(c) {
  const s = vmOf(c)?.state;
  return h('span', { class: 'dot ' + (s === 'running' || winOnly(c) ? 'run' : s === 'paused' ? 'pause' : c.online ? 'on' : ''), title: clientState(c) });
}

async function act(c, action, refresh, force) {
  try { await api('POST', `/clients/${c.id}/action`, { action, force: !!force }); } catch (e) { toast(e.message, true); }
  refresh();
}
export async function deleteClient(c, refresh) {
  const again = check('Also restart the machine, so that it starts fresh right away', true);
  const text = h('div', {}, h('p', { style: 'margin-top:0' }, 'Its inventory, VM hardware, settings and saved BitLocker keys are deleted from this server. The machine\'s own drives are not touched.'),
    h('div', {}, c.online ? [again, h('div', { class: 'hint' }, 'Without a restart it comes back as a new client within seconds.')] : c.windows?.online ? 'It comes back as a new client within seconds, because the agent in its system runs. To prevent that, remove the agent there first.' : 'The next time the machine starts from its iPXE drive, it appears as a new client.'),
    c.online && vmOf(c)?.state !== 'stopped' ? h('p', {}, 'Its VM is running. Restarting the machine is like pulling the VM\'s power plug.') : null);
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
const askAct = (c, action, refresh, title, msg, label, danger) => async () => { if (await confirmBox(title, msg, label, danger)) act(c, action, refresh, true); };

export function clientBar(c, refresh) {
  const vm = vmOf(c), on = vm && vm.state !== 'stopped', paused = vm?.state === 'paused', job = jobOf(c);
  const why = isStorage(c) ? 'This client runs as iSCSI storage, so it has no VM' : null;
  const b = (label, action, enabled, cls = '') => button(label, () => act(c, action, refresh), cls, { disabled: !enabled, title: why, 'data-k': 'act-' + action });
  const head = [h('h2', {}, `${c.id} (${c.name})`), h('span', { class: 'st muted' }, clientDot(c), clientState(c)), h('span', { class: 'sp' })];
  if (winOnly(c)) return [...head, windowsBar(c, refresh)];
  return [...head, c.online ? null : wakeButton(c, refresh),
    b('Start', 'start', vm && !on && !job, 'primary'), b('Shut down', 'shutdown', on && !paused), paused ? b('Resume', 'resume', true) : b('Pause', 'pause', on),
    button('Reset', askAct(c, 'reset', refresh, 'Reset the VM', 'This is like the reset button on a computer. Unsaved work in the VM is lost.', 'Reset', true), '', { disabled: !on, title: why }),
    button('Stop', askAct(c, 'stop', refresh, 'Stop the VM', 'This is like pulling the power plug. Unsaved work in the VM is lost.', 'Stop', true), 'danger', { disabled: !on, title: why }),
    button('Console', () => { location.hash = `client/${c.id}/console`; }, '', { disabled: !on, title: why })];
}

// ---- summary ----

const monitor = { vm: 'Shows the VM', status: 'Shows the status screen', none: 'Has no picture mode' };

// hardwareOf leaves out what has no effect on a running VM.
const hardwareOf = vm => JSON.stringify({ ...vm, autoStart: null });

function notes(c, refresh) {
  const vm = vmOf(c), out = [];
  const inv = c.inventory;
  if (installing(c)) {
    if (c.deploy.linux) return [h('div', { class: 'note' }, h('span', {}, 'A Linux installation waits for this client to restart.'), button('Show installation', () => { location.hash = `client/${c.id}/linux`; }, 'primary'))];
    return [h('div', { class: 'note' }, h('span', {}, c.deploy.stage === 'waiting' ? 'A Windows installation waits for this client.' : c.deploy.paused ? 'Windows Setup is paused before it erases the drive. You can choose drivers now.' : 'Windows Setup is running in a temporary VM and copies Windows to the client\'s drive.'), button('Show installation', () => { location.hash = `client/${c.id}/windows`; }, 'primary'))];
  }
  out.push(...bootNotes(c, refresh));
  if (c.needsReboot && !c.boot.hasNext && !c.boot.fallback) out.push(h('div', { class: 'note warn' }, h('span', {}, c.orchestration ? `Restart this client so that it starts ${c.boot.name}.` : 'Restart this client so that it starts without an orchestration.'),
    button('Restart client', vm && vm.state !== 'stopped' ? askAct(c, 'reboot', refresh, 'Restart the client', 'The VM on this client is still running. Restarting is like pulling its power plug.', 'Restart client', true) : () => act(c, 'reboot', refresh), 'primary')));
  const job = jobOf(c);
  if (job && job.state === 'running') out.push(h('div', { class: 'note' }, h('span', {}, { test: 'A hardware test is running.', backup: `A backup of ${job.drive} is running.`, restore: `A backup is being restored to ${job.drive}.` }[job.kind], ` ${c.boot.returning ? `The PC then restarts into ${c.boot.back}.` : 'The VM can start when it is finished.'} ${Math.floor(job.percent)}% done.`),
    button('Show', () => { location.hash = `client/${c.id}/${job.kind === 'test' ? 'tests' : 'backup'}`; })));
  if (!c.orchestration && !c.needsReboot) out.push(h('div', { class: 'note' }, h('span', {}, c.online ? 'The hardware inventory is saved and the client is waiting. Choose what to boot to continue.' : 'No orchestration is assigned to this client.'), button('Open the boot menu', () => { location.hash = `client/${c.id}/boot`; }, 'primary')));
  if (isStorage(c)) out.push(h('div', { class: 'note' }, h('span', {}, 'This client runs as iSCSI storage. It has no VM, so Start, Shut down, Pause, Reset, Stop and Console are off.'), button('Show targets', () => { location.hash = `client/${c.id}/san`; })));
  if (vm?.lastError) out.push(h('div', { class: 'note bad' }, h('span', {}, 'The last start failed: ' + sentence(vm.lastError))));
  if (vm && vm.state !== 'stopped' && hardwareOf(vm.config) !== hardwareOf(c.vm)) out.push(h('div', { class: 'note warn' }, h('span', {}, 'The VM hardware was changed after this VM started. Shut it down and start it again to use the new settings.')));
  const u = vm?.unlock;
  if (u && (u.state === 'refused' || u.state === 'failed')) out.push(h('div', { class: 'note warn' }, h('span', {}, `BitLocker: ${sentence(u.error)}`), button('Open console', () => { location.hash = `client/${c.id}/console`; })));
  if (c.mode === 'hypervisor' && inv && !inv.kvm) out.push(h('div', { class: 'note warn' }, h('span', {}, 'Hardware virtualization is off, so the VM will be very slow. Turn on VT-x or AMD-V in this machine\'s BIOS setup.')));
  return out;
}

const summary = {
  open(el, { refresh, swap, id }) {
    const top = h('div'), s1 = 'var(--s1)', s2 = 'var(--s2)';
    const charts = [
      chart('Processor', [{ key: 'hostCpu', name: 'Client', color: s1 }, { key: 'vmCpu', name: 'VM', color: s2 }], { format: v => `${Math.round(v)}%`, max: 100 }),
      chart('Memory', [{ key: 'hostMem', name: 'Client', color: s1 }, { key: 'vmMem', name: 'VM', color: s2 }], { format: v => bytes(v, 1) }),
      chart('VM network traffic', [{ key: 'rx', name: 'Received', color: s1 }, { key: 'tx', name: 'Sent', color: s2 }], { format: speed }),
      chart('VM disk traffic', [{ key: 'read', name: 'Read', color: s1 }, { key: 'write', name: 'Written', color: s2 }], { format: speed })];
    const grid = h('div', { class: 'charts' }, charts.map(c => c.el)), tab = h('div', { hidden: true });
    let hist = [], asTable = false;
    const fillTable = () => tab.replaceChildren(panel('Last hour, newest first', table(['Time', '#Client CPU', '#VM CPU', '#Client memory', '#VM memory', '#Received', '#Sent', '#Read', '#Written'],
      [...hist].reverse().filter((_, i) => i % 12 === 0).map(d => h('tr', {}, h('td', { class: 'num' }, new Date(d.t).toLocaleTimeString()),
        [pct(d.hostCpu), pct(d.vmCpu), bytes(d.hostMem), bytes(d.vmMem), speed(d.rx), speed(d.tx), speed(d.read), speed(d.write)].map(x => h('td', { class: 'num' }, x)))), 'No measurements yet.')));
    const toggle = button('Show as table', () => {
      asTable = !asTable; grid.hidden = asTable; grid.style.display = asTable ? 'none' : ''; tab.hidden = !asTable;
      toggle.textContent = asTable ? 'Show as graphs' : 'Show as table'; fillTable();
    });
    const graphs = h('div', {}, h('div', { class: 'actions', style: 'margin:0 0 10px;justify-content:space-between' }, h('h2', {}, 'Last hour'), toggle), grid, tab);
    el.append(top, graphs);
    let at = 0, closed = false;
    return {
      close() { closed = true; },
      update(state, c) {
        const st = c.status, vm = vmOf(c), hst = c.online ? st?.host : null, on = vm && vm.state !== 'stopped';
        graphs.style.display = st || hist.length ? '' : 'none';
        const names = Object.fromEntries((c.inventory?.disks || []).map(d => [d.path, d.model || d.name]));
        const boot = c.vm.boot === 'iso' ? (c.vm.iso ? `ISO ${c.vm.iso.path}` : 'ISO, none chosen') : c.vm.disks[0] ? `Local drive ${names[c.vm.disks[0].path] || c.vm.disks[0].path}` : 'Local drive, none attached';
        swap(top, notes(c, refresh), h('div', { class: 'cols' },
          panel('Virtual machine', h('div', { class: 'in' }, on ? [
            meter('Processor', `${pct(vm.cpuPercent)} of ${vm.config.cores} ${vm.config.cores === 1 ? "core" : "cores"}`, vm.cpuPercent / 100),
            vm.guestInfo ? meter('Memory', `${bytes(vm.guestTotal - vm.guestAvail)} of ${bytes(vm.guestTotal)}, ${bytes(vm.guestAvail)} available`, 1 - vm.guestAvail / vm.guestTotal)
              : meter('Memory held on the client', `${bytes(Math.min(vm.memHost, vm.memTotal))} of ${bytes(vm.memTotal)}`, vm.memHost / vm.memTotal)] : null,
          list([['State', on ? clientState(c) : c.online ? 'Stopped' : 'Unknown'], on && ['Running for', duration(vm.uptimeSec)], ['Boots from', boot], ['Firmware', c.vm.firmware.toUpperCase()],
            on && vm.guestInfo && ['Swap in the VM', `${bytes(vm.swapIn)} read, ${bytes(vm.swapOut)} written`],
            on && ['Network', `${speed(vm.netRxPs)} received, ${speed(vm.netTxPs)} sent`],
            on && vm.width && ['Screen size', `${vm.width} x ${vm.height}`], on && ['Client\'s monitor', c.console.noScreen ? 'Turned off' : monitor[vm.screen] || 'Not in use'], on && ['Sound', vm.sound ? `Plays on ${vm.sound}` : 'None']])),
          ),
          panel('Client', h('div', { class: 'in' }, hst ? [
            meter('Processor', `${pct(hst.cpuPercent)} of ${c.inventory.threads} threads`, hst.cpuPercent / 100),
            meter('Memory', `${bytes(hst.memUsed)} of ${bytes(hst.memTotal)}, ${bytes(hst.memTotal - hst.memUsed)} available`, hst.memUsed / hst.memTotal),
            hst.swapTotal ? meter('Swap (compressed memory)', `${bytes(hst.swapUsed)} of ${bytes(hst.swapTotal)}`, hst.swapUsed / hst.swapTotal) : null] : null,
          list([['Connection', c.online ? 'Connected' : 'Offline'], ['Address', c.ip || 'None'], hst && ['Running for', duration(hst.uptimeSec)], c.online && ['Kernel', c.kernel], ...bootFacts(c),
            c.test && ['Hardware test', h('a', { href: `#client/${c.id}/tests` }, `${results[c.test.state]}, ${when(c.test.at)}`)], ...[['Last backup', c.backup], ['Last restore', c.restore]].map(([n, j]) => j && [n, h('a', { href: `#client/${c.id}/backup` }, `${j.state === 'passed' ? 'Finished' : results[j.state]}, ${when(j.at)}`)])])),
          refreshButton(c, refresh), button('Send to GLPI', () => sendClients([c], state, refresh), '', { disabled: !c.online }), button('Delete client', () => deleteClient(c, refresh), 'danger'))),
        on && vm.disks.length ? panel('VM drives', table(['Drive', 'Type', '#Size', '#Reading', '#Writing', '#Read in total', '#Written in total'], vm.disks.map((d, i) => h('tr', {},
          h('td', {}, names[d.name] || d.name, (vm.config.boot === 'iso') === d.cdrom && (d.cdrom || i === 0) ? h('span', { class: 'muted' }, ' (boot drive)') : null), h('td', {}, d.cdrom ? 'ISO' : 'Local drive'),
          [d.size ? bytes(d.size) : '', speed(d.readPs), speed(d.writePs), bytes(d.readTotal), bytes(d.writeTotal)].map(x => h('td', { class: 'num' }, x)))), '')) : null,
        hst ? panel('Client network adapters', table(['Adapter', 'Address', 'Cable', '#Receiving', '#Sending'], hst.nics.map(n => h('tr', {}, h('td', {}, n.name, n.mac === c.bootMac ? h('span', { class: 'muted' }, ' (boot adapter)') : null),
          h('td', { class: 'mono' }, n.mac), h('td', {}, n.up ? 'Connected' : 'No cable'), h('td', { class: 'num' }, speed(n.rxPs)), h('td', { class: 'num' }, speed(n.txPs)))), 'None')) : null);
        if (Date.now() - at > 4500) {
          at = Date.now();
          api('GET', `/clients/${id}/history`).then(d => { if (closed) return; hist = d; charts.forEach(x => x.update(d)); if (asTable) fillTable(); }).catch(() => {});
        }
      },
    };
  },
};

// ---- hardware ----

// The same list is in internal/proto.
const screenSizes = ['640x480', '800x600', '1024x768', '1280x720', '1280x768', '1280x800', '1280x1024', '1366x768', '1440x900', '1400x1050', '1680x1050', '1920x1080'];
const nice = s => s.replace('x', ' x ');

// screenSlider has one stop for each size.
function screenSlider(value) {
  const at = h('output', { class: 'size' }), i = h('input', { type: 'range', min: 0, max: screenSizes.length - 1, step: 1, 'aria-label': 'Screen size', value: Math.max(0, screenSizes.indexOf(value)) });
  const show = () => { at.textContent = nice(screenSizes[i.value]); i.setAttribute('aria-valuetext', at.textContent); };
  i.addEventListener('input', show); show();
  const ticks = h('div', { class: 'ticks', 'aria-hidden': 'true' }, screenSizes.map(() => h('i')));
  return { el: h('div', { class: 'slider' }, h('div', { class: 'track' }, i, ticks), at), get value() { return screenSizes[i.value]; } };
}

// foundHardware lists everything Linux sees on the client, usable by the VM or not.
function foundHardware(c, refresh) {
  const i = c.inventory, mods = i.modules || [], devs = i.devices || [];
  const inVM = d => c.vm.disks.some(x => x.path === d.path), nicInVM = n => c.vm.nics.some(x => x.adapter === n.mac);
  const devTable = (bus, title, empty) => panel(title, table(['Kind', 'Name', 'Driver', 'Position'], devs.filter(d => d.bus === bus).map(d => h('tr', {},
    h('td', {}, d.class || 'Other'), h('td', {}, d.name || 'Unknown'), h('td', {}, d.driver || h('span', { class: 'muted' }, 'None')), h('td', { class: 'mono' }, d.id))), empty));
  return [
    h('div', { class: 'sechead' }, h('h2', { class: 'sec' }, 'Everything found on this client'), h('span', { class: 'muted' }, `Updated ${when(c.inventoryAt)}`), h('span', { class: 'sp' }), refreshButton(c, refresh)),
    h('p', { class: 'muted', style: 'margin-top:0' }, 'Devices that are plugged in or pulled show up here by themselves. The VM can use the drives and wired network adapters. The rest is listed for information.'),
    h('div', { class: 'cols' }, panel('Machine', h('div', { class: 'in' }, list([['Model', `${i.vendor} ${i.product}`.trim() || 'Unknown'], ['Mainboard', i.board || 'Unknown'], ['Serial number', i.serial || 'None'], ['UUID', h('span', { class: 'mono' }, c.uuid || 'None')], ['Firmware', `${i.firmware.toUpperCase()}, ${i.bios}`]]))),
      panel('Processor and memory', h('div', { class: 'in' }, list([['Processor', i.cpu], ['Layout', `${i.sockets} socket${i.sockets > 1 ? 's' : ''}, ${i.cores} cores, ${i.threads} threads`], ['Virtualization', i.kvm ? 'Available' : 'Not available. Check the BIOS setup.'], ['Memory', bytes(i.memoryBytes)], ['Graphics', i.gpus.length ? i.gpus.map(g => h('div', {}, g)) : 'None found']])))),
    panel('Drives', table(['Name', 'Model', 'Serial number', 'Type', '#Size', 'Partitions', 'Used by'], i.disks.map(d => h('tr', {}, h('td', {}, d.name), h('td', {}, d.model || 'Unknown'), h('td', { class: 'mono' }, d.serial), h('td', {}, d.transport === 'usb' ? 'USB drive' : `${(d.transport || '').toUpperCase()} ${d.rotational ? 'hard disk' : 'solid state'}`), h('td', { class: 'num' }, bytes(d.sizeBytes)),
      h('td', {}, d.partitions.map(p => `${p.name}${p.fsType ? ' ' + p.fsType : ''}${p.label ? ` "${p.label}"` : ''}`).join(', ') || 'None'), h('td', {}, d.bootDrive ? 'iPXE start' : inVM(d) ? 'VM' : h('span', { class: 'muted' }, 'Nothing')))), 'No drives found.')),
    windowsKeyPanel(c), bitLockerPanel(c, refresh),
    panel('Network adapters', table(['Name', 'Model', 'MAC address', 'Driver', 'Cable', '#Speed', 'Used by'], i.nics.map(n => h('tr', {}, h('td', {}, n.name), h('td', {}, n.model || 'Unknown'), h('td', { class: 'mono' }, n.mac), h('td', {}, n.driver), h('td', {}, n.carrier ? 'Connected' : 'No cable'), h('td', { class: 'num' }, n.speedMb > 0 ? `${n.speedMb} Mb/s` : ''),
      h('td', {}, [n.boot || n.mac === c.bootMac ? 'Hypervisor' : '', nicInVM(n) ? 'VM' : ''].filter(Boolean).join(' and ') || h('span', { class: 'muted' }, 'Nothing')))), 'None')),
    mods.length ? panel('Memory modules', table(['Slot', '#Size', 'Type', '#Speed', 'Maker', 'Part number'], mods.map(m => h('tr', {}, h('td', {}, m.slot), m.sizeBytes ? [h('td', { class: 'num' }, bytes(m.sizeBytes, 0)), h('td', {}, m.type), h('td', { class: 'num' }, m.speedMt ? `${m.speedMt} MT/s` : ''), h('td', {}, m.maker), h('td', { class: 'mono' }, m.part)] : h('td', { colspan: 5, class: 'muted' }, 'Empty'))), '')) : null,
    devTable('usb', 'USB devices', 'No USB devices found.'),
    devTable('pci', 'PCI devices', 'No PCI devices found.'),
    devs.some(d => d.bus === 'other') ? devTable('other', 'Other', '') : null];
}

const hardware = {
  open(el, { refresh, swap }) {
    let shown = '', inv = null; // inv is always the latest, also while the form is being edited
    const box = h('div'), found = h('div'), inUse = h('div');
    el.append(box, found);
    return {
      update(s, c) {
        inv = c.inventory;
        const vm = vmOf(c);
        inUse.textContent = vm?.width && vm.state !== 'stopped' ? `In use now: ${vm.width} x ${vm.height}` : '';
        swap(found, inv ? foundHardware(c, refresh) : null);
        const isos = s.storages.map(t => [t.id, t.name, t.live.isos.map(i => i.path), t.live.online]);
        const key = JSON.stringify([c.vm, isos, inv?.disks, inv?.nics.map(n => [n.mac, n.name])]);
        if (key === shown || (shown && box.querySelector('form')?.dataset.dirty)) return;
        shown = key;
        if (!inv) { box.replaceChildren(h('div', { class: 'note' }, 'Hardware becomes available after the client\'s first start.')); return; }
        const v = structuredClone(c.vm);
        const cores = number(v.cores, { min: 1, max: inv.threads }), mem = number(v.memoryMb, { min: 128, max: c.maxMemoryMb, step: 1 });
        const fw = select(v.firmware, [['bios', 'BIOS'], ['uefi', 'UEFI']]), boot = select(v.boot, [['disk', 'Local drive'], ['iso', 'ISO file']]);
        const isoVal = v.iso ? JSON.stringify([v.iso.storage, v.iso.path]) : '';
        const isoOpts = [['', 'None'], ...isos.flatMap(([sid, n, l]) => l.map(p => [JSON.stringify([sid, p]), `${p} (${n})`]))];
        if (isoVal && !isoOpts.some(o => o[0] === isoVal)) isoOpts.push([isoVal, `${v.iso.path} (not available now)`]);
        const iso = select(isoVal, isoOpts);
        const size = screenSlider(v.screen);
        const auto = check('Start the VM when this client starts', v.autoStart), local = check('Clock in local time (for Windows)', v.localTime);

        const usable = () => inv.disks.filter(d => !d.bootDrive);
        const disks = h('div'), nics = h('div');
        const mark = () => { frm.dataset.dirty = 1; };
        const diskRow = d => {
          const row = h('div', { class: 'line' }, select(d.path, usable().map(x => [x.path, `${x.name}: ${x.model || 'drive'}, ${bytes(x.sizeBytes)}`]).concat(usable().some(x => x.path === d.path) ? [] : [[d.path, `Missing: ${d.path}`]]), { class: 'wide', 'aria-label': 'Drive' }),
            select(d.bus, [['sata', 'SATA'], ['virtio', 'VirtIO (faster, needs driver)']], { 'aria-label': 'Connection' }), button('Remove', () => { row.remove(); mark(); }, 'danger'));
          disks.append(row);
        };
        const nicRow = n => {
          const row = h('div', { class: 'line' }, select(n.adapter, inv.nics.map(x => [x.mac, x.boot || x.mac === c.bootMac ? `${x.name}: shared with the hypervisor (client network)` : `${x.name}: ${x.model || x.mac}`]).concat(inv.nics.some(x => x.mac === n.adapter) ? [] : [[n.adapter, `Missing: ${n.adapter}`]]), { class: 'wide', 'aria-label': 'Connected to' }),
            select(n.model, [['e1000e', 'Intel e1000e'], ['virtio', 'VirtIO (faster, needs driver)']], { 'aria-label': 'Model' }), text(n.mac, { placeholder: 'Automatic MAC address', 'aria-label': 'MAC address', class: 'mono' }), button('Remove', () => { row.remove(); mark(); }, 'danger'));
          nics.append(row);
        };
        const read = (box, f) => [...box.children].map(r => f([...r.querySelectorAll('select,input')].map(x => x.value)));
        const frm = form([
          panel('System', h('div', { class: 'in' }, field('Processor cores', cores, `This client has ${inv.threads} threads.`), field('Memory (MB)', mem, `Up to ${c.maxMemoryMb} MB. The rest is kept for the hypervisor, which runs from memory.`), field('Firmware', fw, 'Use the type that the installed system expects. Newer systems use UEFI.'), field('Options', h('div', {}, auto, local)))),
          panel('Screen', h('div', { class: 'in' }, field('Screen size', size.el, [h('div', {}, 'For the console and the client\'s own monitor. Both scale the picture to fit. A new size is used from the VM\'s next start, a restart inside the VM is not enough. The system in the VM can still choose another size.'), inUse]))),
          panel('Boot', h('div', { class: 'in' }, field('Boot from', boot), field('ISO file', iso, isos.length ? 'Stays inserted as a CD when the VM boots from a local drive.' : h('span', {}, 'Add ISO storage first, under ', h('a', { href: '#server/storage' }, 'Storage'), '.')))),
          panel('Local drives', h('div', { class: 'in' }, h('p', { class: 'muted', style: 'margin-top:0' }, 'The VM gets the whole physical drive and can change or erase everything on it.'), disks,
            button('Attach drive', () => { const used = read(disks, x => x[0]); const d = usable().find(x => !used.includes(x.path)); if (!d) return toast(usable().length ? 'All drives of this client are attached' : 'This client has no local drives', true); diskRow({ path: d.path, bus: 'sata' }); mark(); }))),
          panel('Network adapters', h('div', { class: 'in' }, nics, button('Add network adapter', () => { nicRow({ adapter: c.bootMac, model: 'e1000e', mac: '' }); mark(); })))], async () => {
          const next = {
            uuid: v.uuid, cores: Number(cores.value), memoryMb: Number(mem.value), firmware: fw.value, boot: boot.value, autoStart: auto.input.checked, localTime: local.input.checked, screen: size.value,
            iso: iso.value ? (([storage, path]) => ({ storage, path }))(JSON.parse(iso.value)) : null,
            disks: read(disks, ([path, bus]) => ({ path, bus })), nics: read(nics, ([adapter, model, mac]) => ({ adapter, model, mac })),
          };
          const added = next.disks.filter(d => !v.disks.some(x => x.path === d.path));
          if (added.length && !await confirmBox('Attach local drives', h('div', {}, 'The VM will be able to change or erase everything on:', h('ul', {}, added.map(d => { const x = inv.disks.find(y => y.path === d.path); return h('li', {}, `${x.model || x.name}, ${bytes(x.sizeBytes)}`, x.partitions.length ? h('span', { class: 'muted' }, ` (has ${x.partitions.length} partition${x.partitions.length > 1 ? 's' : ''})`) : null); }))), 'Attach')) return;
          const faster = next.disks.filter(d => d.bus === 'virtio' && v.disks.some(x => x.path === d.path && x.bus !== 'virtio')).map(d => d.path);
          if (faster.length && !virtioKnown(c) && !await virtioWarning(c, faster)) return;
          await api('PATCH', '/clients/' + c.id, { vm: next });
          delete frm.dataset.dirty; shown = ''; toast('VM hardware saved'); refresh();
        }, 'Save hardware');
        v.disks.forEach(diskRow); v.nics.forEach(nicRow);
        frm.addEventListener('input', mark);
        box.replaceChildren(h('div', { class: 'sechead first' }, h('h2', { class: 'sec' }, 'Hardware of the VM'), h('span', { class: 'sp' }), button('Show everything found on this client', () => found.scrollIntoView({ behavior: 'smooth' }))), frm);
      },
    };
  },
};

// ---- hardware tests ----

const results = { waiting: 'Waiting', running: 'Running', passed: 'Passed', failed: 'Failed', skipped: 'Skipped', canceled: 'Canceled' };
const dots = { running: 'pause', passed: 'run', failed: 'err' };
export const result = (state, label) => h('span', { class: 'st ' + (state === 'failed' ? 'fail' : '') }, h('span', { class: 'dot ' + (dots[state] || '') }), label || results[state]);
export const lost = c => c.online ? null : h('p', { class: 'fail', style: 'margin:8px 0 0' }, 'The client does not answer. If it crashed or restarted, this is marked as failed as soon as it is back.');
export const vmBusy = c => { const vm = vmOf(c); return !!vm && vm.state !== 'stopped'; };
export const cancelButton = (c, refresh, what, more = '') => button('Cancel', askAct(c, 'cancel', refresh, `Cancel the ${what}`, `The ${what} stops on the client.${more}`, `Cancel the ${what}`, true), 'danger');

const tests = {
  open(el, { refresh, swap }) {
    let shown = '';
    const pick = h('div'), out = h('div');
    el.append(pick, out);
    return {
      update(_, c) {
        const inv = c.inventory, t = c.test, job = jobOf(c);
        swap(out, t ? panel('Results', [
          h('div', { class: 'in' }, t.state === 'running' ? [meter(`Running for ${duration(t.seconds)}`, `${Math.floor(t.percent)}%`, t.percent / 100), lost(c)]
            : h('div', {}, result(t.state, { passed: 'All tests passed', failed: sentence(t.error || 'Failed'), canceled: 'Canceled' }[t.state])),
          h('div', { class: 'muted', style: 'margin-top:6px' }, `${t.thorough ? 'Thorough' : 'Quick'} test, started ${when(t.at)}`)),
          table(['Test', 'Result', 'Details', '#Time'], (t.tests || []).map(x => h('tr', {}, h('td', {}, x.name), h('td', {}, result(x.state, x.state === 'running' ? `Running, ${Math.floor(x.percent)}%` : '')), h('td', {}, x.detail ? sentence(x.detail) : ''), h('td', { class: 'num' }, x.seconds ? duration(x.seconds) : ''))), 'No results were received.'),
        ], t.state === 'running' && c.online ? cancelButton(c, refresh, 'test') : null) : null);
        const key = JSON.stringify([inv?.disks.map(d => [d.path, d.name]), inv?.nics.map(n => [n.mac, n.name, n.carrier]), c.online, vmBusy(c), !!job]);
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
        const why = !c.online ? 'The client is offline.' : vmBusy(c) ? 'Shut the VM down first. The tests need the hardware for themselves.' : job && job.kind !== 'test' ? 'A backup or a restore is running on this client.' : '';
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

// ---- name, DNS, power ----

const settings = {
  open(el, { refresh }) {
    let shown = '';
    return {
      update(s, c) {
        const key = JSON.stringify([c.name, c.dns, c.online]);
        if (key === shown || (shown && el.querySelector('[data-dirty]'))) return;
        shown = key;
        const patch = async (f, body, msg) => { await api('PATCH', '/clients/' + c.id, body); delete f.dataset.dirty; shown = ''; toast(msg); refresh(); };
        const name = text(c.name), search = text(c.dns.search, { placeholder: s.settings.domain }), servers = text((c.dns.servers || []).join(', '), { placeholder: s.serverIp });
        const f2 = form([field('Name', name, `Also its DNS name: ${c.name}.${s.settings.domain}`)], () => patch(f2, { name: name.value }, 'Name saved'));
        const f3 = form([field('Search domain', search), field('DNS servers', servers, 'Up to three, separated by commas. Used by the client and by VM adapters on the client network. Leave empty to use this server.')], () => patch(f3, { dns: { search: search.value, servers: servers.value.split(/[\s,]+/).filter(Boolean) } }, 'DNS saved'));
        for (const f of [f2, f3]) f.addEventListener('input', () => { f.dataset.dirty = 1; });
        el.replaceChildren(panel('Name', h('div', { class: 'in' }, f2)), panel('DNS', h('div', { class: 'in' }, f3)),
          panel('Client machine', h('div', { class: 'in actions', style: 'margin:0' },
            wakeButton(c, refresh),
            button('Restart client', askAct(c, 'reboot', refresh, 'Restart the client', 'The physical machine restarts. If its VM is running, that is like pulling the VM\'s power plug. A running test, backup or restore ends, and so do iSCSI connections.', 'Restart client', true)),
            button('Power off client', askAct(c, 'poweroff', refresh, 'Power off the client', 'The physical machine turns off. If its VM is running, that is like pulling the VM\'s power plug.', 'Power off client', true)),
            button('Delete client', () => deleteClient(c, refresh), 'danger'))));
      },
    };
  },
};

// The machine runs either our Linux or its own Windows, and the page follows.
const summaryTab = {
  open(el, ctx) {
    let cur = null, kind = null;
    return {
      close() { cur?.close(); },
      update(s, c) {
        const k = winOnly(c) ? winSummary : summary;
        if (k !== kind) { cur?.close(); el.replaceChildren(); cur = k.open(el, ctx); kind = k; }
        cur.update(s, c);
      },
    };
  },
};

export const clientTabs = [
  { id: 'summary', name: 'Summary', ...summaryTab }, { id: 'linux', name: 'Linux', ...clientLinux }, { id: 'boot', name: 'Boot menu', ...bootMenu }, { id: 'console', name: 'Console', ...consoleTab }, { id: 'hardware', name: 'Hardware', ...hardware },
  { id: 'tests', name: 'Tests', ...tests }, { id: 'backup', name: 'Backup', ...backup }, { id: 'windows', name: 'Windows', ...clientWindows }, { id: 'san', name: 'iSCSI', ...sanTab }, { id: 'settings', name: 'Settings', ...settings },
];
