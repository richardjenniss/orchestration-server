// The views of one client: status, console, VM hardware, orchestration.
import { h, api, toast, sentence, bytes, speed, pct, duration, when, button, panel, list, table, meter, field, text, number, select, check, form, confirmBox } from './ui.js';
import { chart } from './chart.js';
import { clientWindows, deployState, installing } from './windows.js';
import RFB from './novnc/core/rfb.js';

const HYP = 'qemu-hypervisor';
export const orchName = o => ({ [HYP]: 'QEMU hypervisor', windows: 'Windows on its own drive' })[o] || 'None';
const vmOf = c => c.online && c.mode === 'hypervisor' ? c.status?.vm : null;

export function clientState(c) {
  const w = deployState(c);
  if (w) return w;
  if (!c.online) return 'Offline';
  if (c.mode !== 'hypervisor') return c.orchestration ? 'Restart needed' : 'Waiting for an orchestration';
  const vm = vmOf(c);
  if (!vm) return 'Connecting';
  return { running: 'VM running', paused: vm.detail ? `VM halted (${vm.detail})` : 'VM paused', stopped: 'VM stopped' }[vm.state];
}
export function clientDot(c) {
  const s = vmOf(c)?.state;
  return h('span', { class: 'dot ' + (s === 'running' ? 'run' : s === 'paused' ? 'pause' : c.online ? 'on' : ''), title: clientState(c) });
}

async function act(c, action, refresh, force) {
  try { await api('POST', `/clients/${c.id}/action`, { action, force: !!force }); } catch (e) { toast(e.message, true); }
  refresh();
}
const askAct = (c, action, refresh, title, msg, label, danger) => async () => { if (await confirmBox(title, msg, label, danger)) act(c, action, refresh, true); };

export function clientBar(c, refresh) {
  const vm = vmOf(c), on = vm && vm.state !== 'stopped', paused = vm?.state === 'paused';
  const b = (label, action, enabled, cls = '') => button(label, () => act(c, action, refresh), cls, { disabled: !enabled, 'data-k': 'act-' + action });
  return [h('h2', {}, `${c.id} (${c.name})`), h('span', { class: 'st muted' }, clientDot(c), clientState(c)), h('span', { class: 'sp' }),
    b('Start', 'start', vm && !on, 'primary'), b('Shut down', 'shutdown', on && !paused), paused ? b('Resume', 'resume', true) : b('Pause', 'pause', on),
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
          list([['Connection', c.online ? 'Connected' : 'Offline'], ['Address', c.ip || 'None'], hst && ['Running for', duration(hst.uptimeSec)], c.online && ['Kernel', c.kernel], ['Orchestration', orchName(c.orchestration)]])))),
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

const hardware = {
  open(el, { refresh }) {
    let shown = '';
    return {
      update(s, c) {
        const inv = c.inventory;
        const isos = s.storages.map(t => [t.id, t.name, t.live.isos.map(i => i.path), t.live.online]);
        const key = JSON.stringify([c.vm, isos, inv?.disks, inv?.nics.map(n => [n.mac, n.name])]);
        if (key === shown || (shown && el.querySelector('form')?.dataset.dirty)) return;
        shown = key;
        if (!inv) { el.replaceChildren(h('div', { class: 'note' }, 'Hardware becomes available after the client\'s first start.')); return; }
        const v = structuredClone(c.vm);
        const cores = number(v.cores, { min: 1, max: inv.threads }), mem = number(v.memoryMb, { min: 128, max: c.maxMemoryMb, step: 1 });
        const fw = select(v.firmware, [['bios', 'BIOS'], ['uefi', 'UEFI']]), boot = select(v.boot, [['disk', 'Local drive'], ['iso', 'ISO file']]);
        const isoVal = v.iso ? JSON.stringify([v.iso.storage, v.iso.path]) : '';
        const isoOpts = [['', 'None'], ...isos.flatMap(([sid, n, l]) => l.map(p => [JSON.stringify([sid, p]), `${p} (${n})`]))];
        if (isoVal && !isoOpts.some(o => o[0] === isoVal)) isoOpts.push([isoVal, `${v.iso.path} (not available now)`]);
        const iso = select(isoVal, isoOpts);
        const auto = check('Start the VM when this client starts', v.autoStart), local = check('Clock in local time (for Windows)', v.localTime);

        const usable = inv.disks.filter(d => !d.bootDrive);
        const disks = h('div'), nics = h('div');
        const mark = () => { frm.dataset.dirty = 1; };
        const diskRow = d => {
          const row = h('div', { class: 'line' }, select(d.path, usable.map(x => [x.path, `${x.name}: ${x.model || 'drive'}, ${bytes(x.sizeBytes)}`]).concat(usable.some(x => x.path === d.path) ? [] : [[d.path, `Missing: ${d.path}`]]), { class: 'wide', 'aria-label': 'Drive' }),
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
            usable.length ? button('Attach drive', () => { const used = read(disks, x => x[0]); const d = usable.find(x => !used.includes(x.path)); if (!d) return toast('All drives of this client are attached', true); diskRow({ path: d.path, bus: 'sata' }); mark(); }) : h('span', { class: 'muted' }, 'This client has no local drives.'))),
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
        el.replaceChildren(frm);
      },
    };
  },
};

// ---- inventory, orchestration, DNS ----

const inventory = {
  open(el, { swap }) {
    return {
      update(_, c) {
        const i = c.inventory;
        if (!i) return swap(el, h('div', { class: 'note' }, 'No inventory yet.'));
        swap(el, h('div', { class: 'cols' }, panel('Machine', h('div', { class: 'in' }, list([['Model', `${i.vendor} ${i.product}`.trim() || 'Unknown'], ['Serial number', i.serial || 'None'], ['UUID', h('span', { class: 'mono' }, c.uuid || 'None')], ['Firmware', `${i.firmware.toUpperCase()}, ${i.bios}`], ['Collected', when(c.inventoryAt)]]))),
          panel('Processor and memory', h('div', { class: 'in' }, list([['Processor', i.cpu], ['Layout', `${i.sockets} socket${i.sockets > 1 ? 's' : ''}, ${i.cores} cores, ${i.threads} threads`], ['Virtualization', i.kvm ? 'Available' : 'Not available. Check the BIOS setup.'], ['Memory', bytes(i.memoryBytes)], ['Graphics', i.gpus.length ? i.gpus.map(g => h('div', {}, g)) : 'None found']])))),
        panel('Drives', table(['Name', 'Model', 'Serial number', 'Type', '#Size', 'Partitions'], i.disks.map(d => h('tr', {}, h('td', {}, d.name), h('td', {}, d.model || 'Unknown', d.bootDrive ? h('span', { class: 'muted' }, ' (iPXE drive)') : null), h('td', { class: 'mono' }, d.serial), h('td', {}, `${(d.transport || '').toUpperCase()} ${d.rotational ? 'hard disk' : 'solid state'}`), h('td', { class: 'num' }, bytes(d.sizeBytes)), h('td', {}, d.partitions.map(p => `${p.name}${p.fsType ? ' ' + p.fsType : ''}${p.label ? ` "${p.label}"` : ''}`).join(', ') || 'None'))), 'No drives found.')),
        panel('Network adapters', table(['Name', 'Model', 'MAC address', 'Driver', 'Cable', '#Speed'], i.nics.map(n => h('tr', {}, h('td', {}, n.name, n.boot ? h('span', { class: 'muted' }, ' (boot adapter)') : null), h('td', {}, n.model || 'Unknown'), h('td', { class: 'mono' }, n.mac), h('td', {}, n.driver), h('td', {}, n.carrier ? 'Connected' : 'No cable'), h('td', { class: 'num' }, n.speedMb > 0 ? `${n.speedMb} Mb/s` : ''))), 'None')));
      },
    };
  },
};

const settings = {
  open(el, { refresh }) {
    let shown = '';
    return {
      update(s, c) {
        const key = JSON.stringify([c.name, c.orchestration, c.dns, c.bootFiles, !!c.inventory, c.deploy?.stage]);
        if (key === shown || (shown && el.querySelector('[data-dirty]'))) return;
        shown = key;
        const patch = async (f, body, msg) => { await api('PATCH', '/clients/' + c.id, body); delete f.dataset.dirty; shown = ''; toast(msg); refresh(); };
        const orch = select(c.orchestration, [['', 'None: wait for the administrator'], [HYP, 'QEMU hypervisor (Debian 13, kernel 7)'], ...c.orchestration === 'windows' || ['starting', 'ready'].includes(c.deploy?.stage) ? [['windows', 'Windows on its own drive']] : []], { disabled: !c.inventory });
        const name = text(c.name), search = text(c.dns.search, { placeholder: s.settings.domain }), servers = text((c.dns.servers || []).join(', '), { placeholder: s.serverIp });
        const f1 = form([field('What to boot', orch, c.inventory ? 'Takes effect the next time the client starts.' : 'Available once the hardware inventory is saved.'), field('Boot file', h('div', { class: 'mono' }, c.bootFiles.map(b => h('div', {}, 'tftp://' + s.serverIp + '/clients/' + b))))], () => patch(f1, { orchestration: orch.value }, 'Orchestration saved'));
        const f2 = form([field('Name', name, `Also its DNS name: ${c.name}.${s.settings.domain}`)], () => patch(f2, { name: name.value }, 'Name saved'));
        const f3 = form([field('Search domain', search), field('DNS servers', servers, 'Up to three, separated by commas. Used by the client and by VM adapters on the client network. Leave empty to use this server.')], () => patch(f3, { dns: { search: search.value, servers: servers.value.split(/[\s,]+/).filter(Boolean) } }, 'DNS saved'));
        for (const f of [f1, f2, f3]) f.addEventListener('input', () => { f.dataset.dirty = 1; });
        el.replaceChildren(panel('Orchestration', h('div', { class: 'in' }, f1)), panel('Name', h('div', { class: 'in' }, f2)), panel('DNS', h('div', { class: 'in' }, f3)),
          panel('Client machine', h('div', { class: 'in actions', style: 'margin:0' },
            button('Restart client', askAct(c, 'reboot', refresh, 'Restart the client', 'The physical machine restarts. If its VM is running, that is like pulling the VM\'s power plug.', 'Restart client', true)),
            button('Power off client', askAct(c, 'poweroff', refresh, 'Power off the client', 'The physical machine turns off. If its VM is running, that is like pulling the VM\'s power plug.', 'Power off client', true)),
            button('Remove from list', async () => {
              if (!await confirmBox('Remove the client', 'Its inventory, VM hardware and settings are deleted from this server. If the machine is on, or starts from its iPXE drive again, it appears as a new client.', 'Remove', true)) return;
              try { await api('DELETE', '/clients/' + c.id); location.hash = 'server/clients'; refresh(); } catch (e) { toast(e.message, true); }
            }, 'danger'))));
      },
    };
  },
};

export const clientTabs = [
  { id: 'summary', name: 'Summary', ...summary }, { id: 'console', name: 'Console', ...consoleTab }, { id: 'hardware', name: 'Hardware', ...hardware },
  { id: 'orchestration', name: 'Orchestration', ...settings }, { id: 'windows', name: 'Windows', ...clientWindows }, { id: 'inventory', name: 'Inventory', ...inventory },
];
