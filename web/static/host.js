// The server's own machine: the Summary and Hardware pages.
import { machinesOf } from './machines.js';
import { h, api, toast, sentence, bytes, speed, pct, duration, when, button, panel, list, table, meter } from './ui.js';
import { runningVMs } from './client.js';
import { guestsPanel } from './guests.js';
import { drivesPanel, jobsPanel, lastPanel } from './drives.js';
import { bitLockerPanel } from './bitlocker.js';
import { machineUSB } from './usb.js';
import { chart } from './chart.js';
import { reachRows } from './reach.js';
import { sendServer } from './glpi.js';
import { labelButton, printLabels } from './labels.js';
import { pictureButton, takePictures } from './pictures.js';
import { machinePanel, processorPanel, devicePanels } from './machine.js';
import { reportButtons } from './paper.js';
import { diagButton } from './diag.js';

const speedText = m => m > 0 ? m >= 1000 ? `${m / 1000} Gb/s` : `${m} Mb/s` : '';
const glpiButton = (s, refresh) => button('Send to GLPI', () => sendServer(s, refresh), '', { disabled: !s.host.inventory, 'data-k': 'host-glpi' });
const hostLabel = (s, refresh) => labelButton(s, () => printLabels({ clients: [0] }, () => sendServer(s, refresh, true)), { 'data-k': 'host-label' });
const hostPicture = (s, refresh) => pictureButton(s, () => takePictures({ client: 0 }, () => sendServer(s, refresh)));
const refreshButton = refresh => button('Refresh hardware', async e => {
  const b = e.currentTarget;
  b.disabled = true; b.textContent = 'Looking...';
  try { await api('POST', '/server/refresh'); toast('Hardware is up to date'); } catch (x) { toast(x.message, true); }
  b.disabled = false; b.textContent = 'Refresh hardware';
  refresh();
}, '', { 'data-k': 'host-refresh' });

const note = (level, text, link) => h('div', { class: 'note ' + level, role: 'alert' }, h('span', {}, text), link ? button('Show', () => { location.hash = link.replace('#', ''); }) : null);
const notes = s => [
  s.applyError ? note('bad', 'The network services have a problem: ' + s.applyError) : null,
  ...(s.host.notices || []).map(n => note(n.level, n.text, n.link))];

const serviceState = { active: ['run', 'Running'], activating: ['pause', 'Starting'], inactive: ['', 'Not running'], failed: ['err', 'Failed'] };
const role = (s, mac) => mac === s.settings.interface ? 'Clients' : mac === s.settings.uplink.interface ? 'Second network' : '';
const space = (label, total, free) => total ? meter(label, `${bytes(total - free)} of ${bytes(total)}, ${bytes(free)} free`, 1 - free / total) : null;

export const hostSummary = {
  open(el, { refresh, swap }) {
    const top = h('div'), s1 = 'var(--s1)', s2 = 'var(--s2)';
    const charts = [
      chart('Processor', [{ key: 'cpu', name: 'Server', color: s1 }], { format: v => `${Math.round(v)}%`, max: 100 }),
      chart('Memory', [{ key: 'mem', name: 'Memory', color: s1 }, { key: 'swap', name: 'Swap', color: s2 }], { format: v => bytes(v, 1) }),
      chart('Network traffic', [{ key: 'rx', name: 'Received', color: s1 }, { key: 'tx', name: 'Sent', color: s2 }], { format: speed }),
      chart('System drive traffic', [{ key: 'read', name: 'Read', color: s1 }, { key: 'write', name: 'Written', color: s2 }], { format: speed })];
    const grid = h('div', { class: 'charts' }, charts.map(c => c.el)), tab = h('div', { hidden: true });
    let hist = [], asTable = false;
    const fillTable = () => tab.replaceChildren(panel('Last hour, newest first', table(['Time', '#Processor', '#Memory', '#Swap', '#Received', '#Sent', '#Read', '#Written'],
      [...hist].reverse().filter((_, i) => i % 12 === 0).map(d => h('tr', {}, h('td', { class: 'num' }, new Date(d.t).toLocaleTimeString()),
        [pct(d.cpu), bytes(d.mem), bytes(d.swap), speed(d.rx), speed(d.tx), speed(d.read), speed(d.write)].map(x => h('td', { class: 'num' }, x)))), 'No measurements yet.')));
    const toggle = button('Show as table', () => {
      asTable = !asTable; grid.style.display = asTable ? 'none' : ''; tab.hidden = !asTable;
      toggle.textContent = asTable ? 'Show as graphs' : 'Show as table'; fillTable();
    });
    el.append(top, h('div', { class: 'actions', style: 'margin:0 0 10px;justify-content:space-between' }, h('h2', {}, 'Last hour'), toggle), grid, tab);
    let at = 0, closed = false, latest = null;
    return {
      close() { closed = true; },
      update(s) {
        latest = s;
        const x = s.host, now = x.status, d = x.drive, run = machinesOf(s).reduce((n, c) => n + runningVMs(c).filter(v => v.state === 'running').length, 0);
        const nics = Object.fromEntries((x.inventory?.nics || []).map(n => [n.mac, n]));
        swap(top, notes(s), h('div', { class: 'cols' },
          panel('Server', h('div', { class: 'in' },
            meter('Processor', `${pct(now.cpuPercent)} of ${x.threads} threads`, now.cpuPercent / 100),
            meter('Memory', `${bytes(x.memUsed)} of ${bytes(x.memTotal)}, ${bytes(x.memTotal - x.memUsed)} available`, x.memUsed / x.memTotal),
            now.swapTotal ? meter('Swap (compressed memory)', `${bytes(now.swapUsed)} of ${bytes(now.swapTotal)}`, now.swapUsed / now.swapTotal) : null,
            list([now.swapTotal ? null : ['Swap', 'None'], ['Model', `${x.vendor} ${x.product}`.trim() || 'Unknown'], ['Processor', x.cpu], ['Running for', duration(x.uptime)], ['Version', x.version], ['Kernel', x.kernel]])),
          diagButton(s, null, 'server'), refreshButton(refresh), glpiButton(s, refresh), hostLabel(s, refresh), hostPicture(s, refresh)),
          panel('System drive', h('div', { class: 'in' },
            x.noSave ? null : space('Save area for settings', x.saveSize, x.saveFree),
            list([['Drive', d ? d.disc ? 'Disc' : `${d.model || 'Unknown model'} (${d.name})` : 'Unknown'], d && !d.disc && ['Connected by', (d.kind || 'unknown').toUpperCase()], d && ['Size', bytes(d.size)], d && ['Traffic', `${speed(d.readPs)} read, ${speed(d.writePs)} written`],
              ['Settings', x.noSave ? 'Not saved' : 'Saved on this server']]))),
          panel('Overview', h('div', { class: 'in' }, list([['Web interface', 'https://' + s.serverIp], ['Clients', `${s.clients.length} known, ${s.clients.filter(c => c.online || c.windows?.online).length} connected`], ['Virtual machines', `${run} running`],
            ...(x.services || []).map(v => { const [dot, text] = serviceState[v.state] || ['', v.state]; return [v.name, h('span', { class: 'st' }, h('span', { class: 'dot ' + dot }), text)]; }), ...reachRows(s.reach)]))),
          guestsPanel(x.own, () => latest.host.own, refresh)),
        panel('Network adapters', table(['Adapter', 'Model', 'Used for', 'Cable', '#Speed', '#Receiving', '#Sending'], now.nics.map(n => h('tr', {}, h('td', {}, n.name, h('div', { class: 'mono muted' }, n.mac)), h('td', {}, nics[n.mac]?.model || 'Unknown'),
          h('td', {}, role(s, n.mac) || h('span', { class: 'muted' }, 'Nothing')), h('td', {}, n.up ? 'Connected' : 'No cable'), h('td', { class: 'num' }, n.up ? speedText(x.nics.find(y => y.mac === n.mac)?.speedMb) : ''), h('td', { class: 'num' }, speed(n.rxPs)), h('td', { class: 'num' }, speed(n.txPs)))), 'None')),
        s.storages.length ? panel('Storage', h('div', { class: 'in' }, s.storages.map(t => t.live.online && t.live.total ? space(t.name, t.live.total, t.live.free) : meter(t.name, 'Not available', 0))), button('Manage', () => { location.hash = 'server/storage'; }, '', { 'data-k': 'host-storage' })) : null);
        if (Date.now() - at > 4500) {
          at = Date.now();
          api('GET', '/server/history').then(l => { if (closed) return; hist = l; charts.forEach(c => c.update(l)); if (asTable) fillTable(); }).catch(() => {});
        }
      },
    };
  },
};

export const hostHardware = {
  open(el, { refresh, swap }) {
    let last = null;
    const latest = () => [last, last.host.own];
    const usedBy = (s, d) => {
      const own = s.host.drives?.find(x => x.device === d.name), names = (own?.parts || []).map(p => s.storages.find(t => t.id === p.storageId)?.name).filter(Boolean);
      const l = [d.name === s.host.drive?.name || own?.system ? 'This server\'s system' : own?.blocked ? sentence(own.blocked) : '', ...names.map(n => h('a', { href: '#server/storage' }, `Storage ${n}`))].filter(Boolean);
      return l.length ? l.map(x => h('div', {}, x)) : h('span', { class: 'muted' }, 'Nothing');
    };
    return {
      update(s) {
        last = s;
        const c = s.host.own, i = s.host.inventory;
        swap(el, h('div', { class: 'sechead first' }, h('h2', { class: 'sec' }, 'Everything found in this server'), i ? h('span', { class: 'muted' }, `Updated ${when(s.host.inventoryAt)}`) : null, h('span', { class: 'sp' }), i ? reportButtons('hardware') : null, refreshButton(refresh), glpiButton(s, refresh), hostLabel(s, refresh), hostPicture(s, refresh)),
          !i ? h('p', { class: 'muted' }, 'Looking at the hardware...') : [
            jobsPanel(c, refresh),
            h('p', { class: 'muted', style: 'margin-top:0' }, 'Devices that are plugged in or pulled show up here by themselves.'),
            h('div', { class: 'cols' }, machinePanel(i), processorPanel(i)),
            c.inventory ? drivesPanel(s, c, latest, refresh, d => usedBy(s, d)) : null, lastPanel(c, refresh), bitLockerPanel(c, refresh),
            panel('Network adapters', table(['Name', 'Model', 'MAC address', 'Driver', 'Cable', '#Speed', 'Used for'], i.nics.map(n => h('tr', {}, h('td', {}, n.name), h('td', {}, n.model || 'Unknown'), h('td', { class: 'mono' }, n.mac), h('td', {}, n.driver), h('td', {}, n.carrier ? 'Connected' : 'No cable'), h('td', { class: 'num' }, n.carrier ? speedText(n.speedMb) : ''),
              h('td', {}, role(s, n.mac) || h('span', { class: 'muted' }, 'Nothing')))), 'None')),
            devicePanels(i, machineUSB(0, i, () => last, refresh))]);
      },
    };
  },
};
