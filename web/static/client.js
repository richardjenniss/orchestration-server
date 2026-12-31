// The views of one client: status, console, hardware, tests, backup, orchestration.
import { h, api, toast, sentence, bytes, speed, pct, duration, when, button, panel, list, table, meter, field, text, number, select, check, form, confirmBox } from './ui.js';
import { chart } from './chart.js';
import { clientWindows, deployState, installing } from './windows.js';
import { winOnly, windowsState, windowsBar, winSummary } from './winagent.js';
import { bitLockerPanel } from './bitlocker.js';
import RFB from './novnc/core/rfb.js';

const HYP = 'qemu-hypervisor';
const orchestrations = [ // id, name, explanation
  [HYP, 'QEMU hypervisor', 'Debian 13 with kernel 7'],
  ['windows', 'Windows on its own drive', 'installed under Windows, without the hypervisor'],
  ['', 'None', 'only collect the hardware and wait'],
];
export const orchName = o => orchestrations.find(x => x[0] === o)?.[1] || o;
export const jobOf = c => [c.test, c.backup].find(j => j?.state === 'running');
const vmOf = c => c.online && c.mode === 'hypervisor' ? c.status?.vm : null;

export function clientState(c) {
  const win = windowsState(c);
  if (win) return win;
  const w = deployState(c);
  if (w) return w;
  if (!c.online) return 'Offline';
  const job = jobOf(c);
  if (job) return `${job.kind === 'test' ? 'Testing hardware' : 'Backing up'}, ${Math.floor(job.percent)}%`;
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
    h('div', {}, c.online ? [again, h('div', { class: 'hint' }, 'Without a restart it comes back as a new client within seconds.')] : c.windows?.online ? 'It comes back as a new client within seconds, because the agent in its Windows runs. To prevent that, remove the agent in Windows first.' : 'The next time the machine starts from its iPXE drive, it appears as a new client.'),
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
  const b = (label, action, enabled, cls = '') => button(label, () => act(c, action, refresh), cls, { disabled: !enabled, 'data-k': 'act-' + action });
  const head = [h('h2', {}, `${c.id} (${c.name})`), h('span', { class: 'st muted' }, clientDot(c), clientState(c)), h('span', { class: 'sp' })];
  if (winOnly(c)) return [...head, windowsBar(c, refresh)];
  return [...head,
    b('Start', 'start', vm && !on && !job, 'primary'), b('Shut down', 'shutdown', on && !paused), paused ? b('Resume', 'resume', true) : b('Pause', 'pause', on),
    button('Reset', askAct(c, 'reset', refresh, 'Reset the VM', 'This is like the reset button on a computer. Unsaved work in the VM is lost.', 'Reset', true), '', { disabled: !on }),
    button('Stop', askAct(c, 'stop', refresh, 'Stop the VM', 'This is like pulling the power plug. Unsaved work in the VM is lost.', 'Stop', true), 'danger', { disabled: !on }),
    button('Console', () => { location.hash = `client/${c.id}/console`; }, '', { disabled: !on })];
}

// ---- summary ----

function notes(c, refresh) {
  const vm = vmOf(c), out = [];
  const inv = c.inventory;
  if (installing(c)) {
    return [h('div', { class: 'note' }, h('span', {}, c.deploy.stage === 'waiting' ? 'A Windows installation waits for this client.' : 'Windows Setup is running in a temporary VM and copies Windows to the client\'s drive.'), button('Show installation', () => { location.hash = `client/${c.id}/windows`; }, 'primary'))];
  }
  if (c.needsReboot) out.push(h('div', { class: 'note warn' }, h('span', {}, `Restart this client so that it starts ${c.orchestration ? 'the ' + orchName(c.orchestration) : 'without an orchestration'}.`),
    button('Restart client', vm && vm.state !== 'stopped' ? askAct(c, 'reboot', refresh, 'Restart the client', 'The VM on this client is still running. Restarting is like pulling its power plug.', 'Restart client', true) : () => act(c, 'reboot', refresh), 'primary')));
  const job = jobOf(c);
  if (job) out.push(h('div', { class: 'note' }, h('span', {}, job.kind === 'test' ? 'A hardware test is running.' : `A backup of ${job.drive} is running.`, ` The VM can start when it is finished. ${Math.floor(job.percent)}% done.`),
    button('Show', () => { location.hash = `client/${c.id}/${job.kind === 'test' ? 'tests' : 'backup'}`; })));
  if (!c.orchestration && !c.needsReboot) out.push(h('div', { class: 'note' }, h('span', {}, c.online ? 'The hardware inventory is saved and the client is waiting. Choose an orchestration to continue.' : 'No orchestration is assigned to this client.'), button('Choose orchestration', () => { location.hash = `client/${c.id}/orchestration`; }, 'primary')));
  if (vm?.lastError) out.push(h('div', { class: 'note bad' }, h('span', {}, 'The last start failed: ' + sentence(vm.lastError))));
  if (vm && vm.state !== 'stopped' && JSON.stringify(vm.config) !== JSON.stringify(c.vm)) out.push(h('div', { class: 'note warn' }, h('span', {}, 'The VM hardware was changed after this VM started. Shut it down and start it again to use the new settings.')));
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
      update(_, c) {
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
            on && ['Network', `${speed(vm.netRxPs)} received, ${speed(vm.netTxPs)} sent`]])),
          ),
          panel('Client', h('div', { class: 'in' }, hst ? [
            meter('Processor', `${pct(hst.cpuPercent)} of ${c.inventory.threads} threads`, hst.cpuPercent / 100),
            meter('Memory', `${bytes(hst.memUsed)} of ${bytes(hst.memTotal)}, ${bytes(hst.memTotal - hst.memUsed)} available`, hst.memUsed / hst.memTotal),
            hst.swapTotal ? meter('Swap (compressed memory)', `${bytes(hst.swapUsed)} of ${bytes(hst.swapTotal)}`, hst.swapUsed / hst.swapTotal) : null] : null,
          list([['Connection', c.online ? 'Connected' : 'Offline'], ['Address', c.ip || 'None'], hst && ['Running for', duration(hst.uptimeSec)], c.online && ['Kernel', c.kernel], ['Orchestration', orchName(c.orchestration)],
            c.test && ['Hardware test', h('a', { href: `#client/${c.id}/tests` }, `${results[c.test.state]}, ${when(c.test.at)}`)], c.backup && ['Last backup', h('a', { href: `#client/${c.id}/backup` }, `${c.backup.state === 'passed' ? 'Finished' : results[c.backup.state]}, ${when(c.backup.at)}`)]])),
          refreshButton(c, refresh), button('Delete client', () => deleteClient(c, refresh), 'danger'))),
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

// ---- console ----

const consoleTab = {
  flush: true,
  open(el, { id }) {
    const status = h('span', { class: 'muted' }), msg = h('p', {}, 'Connecting...'), screen = h('div', { class: 'screen' }, msg);
    let rfb = null, wait = 0, closed = false, connected = false;
    const cad = button('Send Ctrl+Alt+Del', () => { rfb?.sendCtrlAltDel(); rfb?.focus(); }, '', { disabled: true });
    el.append(h('div', { class: 'conbar' }, cad, button('Full screen', () => screen.requestFullscreen?.()), h('span', { class: 'sp' }), status), screen);
    const show = t => { msg.textContent = t; if (!msg.isConnected) screen.replaceChildren(msg); };
    function connect() {
      const box = h('div');
      screen.replaceChildren(box);
      status.textContent = 'Connecting...';
      const mine = rfb = new RFB(box, `wss://${location.host}/api/clients/${id}/console`, { shared: true, wsProtocols: ['binary'] });
      rfb.scaleViewport = true; rfb.background = '#1c1c1c';
      rfb.addEventListener('connect', () => { connected = true; cad.disabled = false; status.textContent = 'Connected. Click the screen to type.'; mine.focus(); });
      rfb.addEventListener('disconnect', () => {
        if (rfb !== mine) return;
        rfb = null; connected = false; cad.disabled = true; status.textContent = ''; wait = Date.now() + 1500;
        if (!closed) show('The console is disconnected.');
      });
    }
    return {
      close() { closed = true; rfb?.disconnect(); rfb = null; },
      update(_, c) {
        const vm = vmOf(c), on = vm && vm.state !== 'stopped';
        if (on && !rfb && Date.now() > wait) connect();
        else if (!on && !connected) show(!c.online ? 'The client is offline.' : c.mode !== 'hypervisor' ? 'This client is not running the QEMU hypervisor.' : 'The VM is stopped. Start it to see its screen.');
      },
    };
  },
};

// ---- hardware ----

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
    bitLockerPanel(c, refresh),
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
    const box = h('div'), found = h('div');
    el.append(box, found);
    return {
      update(s, c) {
        inv = c.inventory;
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
          panel('Boot', h('div', { class: 'in' }, field('Boot from', boot), field('ISO file', iso, isos.length ? 'Stays inserted as a CD when the VM boots from a local drive.' : h('span', {}, 'Add ISO storage first, under ', h('a', { href: '#server/storage' }, 'Storage'), '.')))),
          panel('Local drives', h('div', { class: 'in' }, h('p', { class: 'muted', style: 'margin-top:0' }, 'The VM gets the whole physical drive and can change or erase everything on it.'), disks,
            button('Attach drive', () => { const used = read(disks, x => x[0]); const d = usable().find(x => !used.includes(x.path)); if (!d) return toast(usable().length ? 'All drives of this client are attached' : 'This client has no local drives', true); diskRow({ path: d.path, bus: 'sata' }); mark(); }))),
          panel('Network adapters', h('div', { class: 'in' }, nics, button('Add network adapter', () => { nicRow({ adapter: c.bootMac, model: 'e1000e', mac: '' }); mark(); })))], async () => {
          const next = {
            uuid: v.uuid, cores: Number(cores.value), memoryMb: Number(mem.value), firmware: fw.value, boot: boot.value, autoStart: auto.input.checked, localTime: local.input.checked,
            iso: iso.value ? (([storage, path]) => ({ storage, path }))(JSON.parse(iso.value)) : null,
            disks: read(disks, ([path, bus]) => ({ path, bus })), nics: read(nics, ([adapter, model, mac]) => ({ adapter, model, mac })),
          };
          const added = next.disks.filter(d => !v.disks.some(x => x.path === d.path));
          if (added.length && !await confirmBox('Attach local drives', h('div', {}, 'The VM will be able to change or erase everything on:', h('ul', {}, added.map(d => { const x = inv.disks.find(y => y.path === d.path); return h('li', {}, `${x.model || x.name}, ${bytes(x.sizeBytes)}`, x.partitions.length ? h('span', { class: 'muted' }, ` (has ${x.partitions.length} partition${x.partitions.length > 1 ? 's' : ''})`) : null); }))), 'Attach')) return;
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
const result = (state, label) => h('span', { class: 'st ' + (state === 'failed' ? 'fail' : '') }, h('span', { class: 'dot ' + (dots[state] || '') }), label || results[state]);
const lost = c => c.online ? null : h('p', { class: 'fail', style: 'margin:8px 0 0' }, 'The client does not answer. If it crashed or restarted, this is marked as failed as soon as it is back.');
const vmBusy = c => { const vm = vmOf(c); return !!vm && vm.state !== 'stopped'; };
const cancelButton = (c, refresh, what) => button('Cancel', askAct(c, 'cancel', refresh, `Cancel the ${what}`, `The ${what} stops on the client.`, `Cancel the ${what}`, true), 'danger');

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
        const why = !c.online ? 'The client is offline.' : vmBusy(c) ? 'Shut the VM down first. The tests need the hardware for themselves.' : job && job.kind === 'backup' ? 'A backup is running on this client.' : '';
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

// ---- backup of a drive ----

const standard = 'qemu-img convert -f raw -O vhdx -o subformat=dynamic -p {source} {target}';
const quote = p => /^[A-Za-z0-9_@%+=:,./-]+$/.test(p) ? p : `'${p.replaceAll("'", "'\\''")}'`;

const backup = {
  open(el, { refresh, swap }) {
    let shown = '';
    const pick = h('div'), out = h('div');
    el.append(pick, out);
    return {
      update(s, c) {
        const inv = c.inventory, b = c.backup, job = jobOf(c);
        swap(out, b ? panel(b.state === 'running' ? 'Backup in progress' : 'Last backup', h('div', { class: 'in' },
          b.state === 'running' ? [meter(`${b.step || 'Starting'}, running for ${duration(b.seconds)}`, `${b.percent.toFixed(1)}%`, b.percent / 100), lost(c)] : h('div', {}, result(b.state, b.state === 'passed' ? 'Finished' : b.state === 'failed' ? sentence(b.error) : 'Canceled')),
          h('div', { style: 'margin-top:12px' }, list([['Drive', b.drive], ['Written to', `${b.target}, ${b.file}`], ['Started', when(b.at)], b.state !== 'running' && ['Took', duration(b.seconds)], b.bytes && ['File size', bytes(b.bytes)]])),
          b.output ? h('pre', { class: 'out' }, b.output) : null), b.state === 'running' && c.online ? cancelButton(c, refresh, 'backup') : null) : null);
        const key = JSON.stringify([inv?.disks.map(d => [d.path, d.name]), c.backupTargets.map(t => [t.id, t.name, t.dir, !t.problem]), c.online, vmBusy(c), !!job]);
        if (key === shown || (shown && pick.querySelector('form')?.dataset.dirty && !job)) return;
        shown = key;
        const drives = (inv?.disks || []).filter(d => !d.bootDrive);
        if (!drives.length) return pick.replaceChildren(h('div', { class: 'note' }, 'No local drive was found on this client.'));
        const plan = c.backupPlan || {}, now = new Date(), two = n => String(n).padStart(2, '0');
        let tmpl = plan.command || standard;
        const drive = select(plan.drive, drives.map(d => [d.path, `${d.name}: ${d.model || 'drive'}, ${bytes(d.sizeBytes)}`]));
        const target = h('select'), hint = h('div', { class: 'hint' }), file = text('', { class: 'mono' }), cmd = h('textarea', { class: 'mono', rows: 4, spellcheck: 'false' });
        const stamp = `${now.getFullYear()}-${two(now.getMonth() + 1)}-${two(now.getDate())}-${two(now.getHours())}${two(now.getMinutes())}`;
        const pickedDrive = () => drives.find(d => d.path === drive.value), pickedTarget = () => c.backupTargets.find(t => t.id === target.value);
        const paths = () => ({ source: quote(drive.value), target: `${pickedTarget()?.dir || '/mnt/target'}/${file.value}` });
        const fill = () => {
          const p = paths(), t = pickedTarget(), d = pickedDrive();
          cmd.value = tmpl.replaceAll('{source}', p.source).replaceAll('{target}', p.target);
          hint.replaceChildren(...[!t ? h('span', {}, 'Add a share under ', h('a', { href: '#server/storage' }, 'Storage'), ', or plug a drive into the client.') : null,
            t?.problem ? sentence('Not available: ' + t.problem) : t?.free ? `${bytes(t.free)} free. ` : t?.drive ? `${bytes(t.size)} in total. ` : null,
            t && !t.problem ? `The drive has ${bytes(d.sizeBytes)}, and a dynamic VHDX file only takes the part that holds data.` : null, t?.fsType === 'vfat' ? ' FAT32 can\'t hold files over 4 GB.' : null].filter(Boolean));
        };
        const targets = () => {
          const was = target.value || plan.target;
          target.replaceChildren(...c.backupTargets.filter(t => t.drive !== drive.value).map(t => h('option', { value: t.id }, t.name + (t.drive ? ' (plugged into the client)' : ''))));
          target.value = was;
          if (target.selectedIndex < 0) target.selectedIndex = 0;
        };
        const nameFile = () => { file.value = `${c.name}-${pickedDrive().name}-${stamp}.vhdx`; };
        nameFile(); targets(); fill();
        drive.addEventListener('change', () => { nameFile(); targets(); fill(); });
        target.addEventListener('change', fill); file.addEventListener('input', fill);
        // An edited command keeps following the choices above it.
        cmd.addEventListener('input', () => { const p = paths(); tmpl = cmd.value.replaceAll(p.target, '{target}').replaceAll(p.source, '{source}'); });
        const why = !c.online ? 'The client is offline.' : vmBusy(c) ? 'Shut the VM down first. A copy of a drive that is in use would be damaged.' : job && job.kind === 'test' ? 'A hardware test is running on this client.' : '';
        const f = form([field('Drive to back up', drive), field('Write to', h('div', {}, target, hint)), field('File name', file), field('Command', cmd, 'Runs as root on the client. Change it if you want another format or other options.'), why ? h('p', { class: 'muted' }, why) : null], async () => {
          await api('POST', `/clients/${c.id}/backup`, { drive: drive.value, target: target.value, file: file.value.trim(), command: cmd.value });
          delete f.dataset.dirty; toast('Backup started'); refresh();
        }, 'Start backup', [button('Use the standard command', () => { tmpl = standard; fill(); })]);
        f.addEventListener('input', () => { f.dataset.dirty = 1; });
        f.querySelector('button[type=submit]').disabled = !!why || !!job;
        pick.replaceChildren(panel('Back up a local drive', h('div', { class: 'in' }, f)));
      },
    };
  },
};

// ---- orchestration, name, DNS ----

const settings = {
  open(el, { refresh }) {
    let shown = '';
    return {
      update(s, c) {
        const key = JSON.stringify([c.name, c.orchestration, c.dns, c.bootFiles, !!c.inventory, c.deploy?.stage]);
        if (key === shown || (shown && el.querySelector('[data-dirty]'))) return;
        shown = key;
        const patch = async (f, body, msg) => { await api('PATCH', '/clients/' + c.id, body); delete f.dataset.dirty; shown = ''; toast(msg); refresh(); };
        const orch = select(c.orchestration, orchestrations.filter(x => x[0] !== 'windows' || c.orchestration === 'windows' || ['starting', 'ready'].includes(c.deploy?.stage)).map(([id, name, what]) => [id, `${name}: ${what}`]), { disabled: !c.inventory });
        const name = text(c.name), search = text(c.dns.search, { placeholder: s.settings.domain }), servers = text((c.dns.servers || []).join(', '), { placeholder: s.serverIp });
        const f1 = form([field('What to boot', orch, c.inventory ? 'Takes effect the next time the client starts. New clients get the QEMU hypervisor.' : 'Available once the hardware inventory is saved.'), field('Boot file', h('div', { class: 'mono' }, c.bootFiles.map(b => h('div', {}, 'tftp://' + s.serverIp + '/clients/' + b))))], () => patch(f1, { orchestration: orch.value }, 'Orchestration saved'));
        const f2 = form([field('Name', name, `Also its DNS name: ${c.name}.${s.settings.domain}`)], () => patch(f2, { name: name.value }, 'Name saved'));
        const f3 = form([field('Search domain', search), field('DNS servers', servers, 'Up to three, separated by commas. Used by the client and by VM adapters on the client network. Leave empty to use this server.')], () => patch(f3, { dns: { search: search.value, servers: servers.value.split(/[\s,]+/).filter(Boolean) } }, 'DNS saved'));
        for (const f of [f1, f2, f3]) f.addEventListener('input', () => { f.dataset.dirty = 1; });
        el.replaceChildren(panel('Orchestration', h('div', { class: 'in' }, f1)), panel('Name', h('div', { class: 'in' }, f2)), panel('DNS', h('div', { class: 'in' }, f3)),
          panel('Client machine', h('div', { class: 'in actions', style: 'margin:0' },
            button('Restart client', askAct(c, 'reboot', refresh, 'Restart the client', 'The physical machine restarts. If its VM is running, that is like pulling the VM\'s power plug. A running test or backup ends.', 'Restart client', true)),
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
  { id: 'summary', name: 'Summary', ...summaryTab }, { id: 'console', name: 'Console', ...consoleTab }, { id: 'hardware', name: 'Hardware', ...hardware },
  { id: 'tests', name: 'Tests', ...tests }, { id: 'backup', name: 'Backup', ...backup }, { id: 'windows', name: 'Windows', ...clientWindows }, { id: 'orchestration', name: 'Orchestration', ...settings },
];
