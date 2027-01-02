// The network map: switches, and a line with the traffic to everything behind them.
import { h, api, toast, sentence, button, list, table, field, number, select, form, modal, confirmBox } from './ui.js';
import { chart } from './chart.js';
import { editDevice } from './glpi.js';
import { pictureButton, takePictures } from './pictures.js';
import { label, count } from './groups.js';
import { reportButtons } from './paper.js';
import { editSwitch, loginOf, unusedNote } from './switchports.js';

const NS = 'http://www.w3.org/2000/svg';
const svg = (tag, attrs) => { const e = document.createElementNS(NS, tag); for (const k in attrs) e.setAttribute(k, attrs[k]); return e; };
const mb = ps => ps * 8 / 1e6;
const num = v => (v >= 100 ? v.toFixed(0) : v >= 0.05 ? v.toFixed(1) : '0');
const mbps = ps => `${num(mb(ps))} Mbps`;
const speed = n => (!n ? 'unknown speed' : n >= 1000 ? `${n / 1000} Gbps` : `${n} Mbps`);
const levels = { ok: 'Normal', amber: 'Busy', red: 'Nearly full', down: 'Off', nodata: 'No data' };
const sources = { server: 'This server', client: 'The client itself', agent: 'The agent on the PC', switch: 'The switch' };
const CARD = 196, GAP = 46, HIGH = 62, ROW = 14, BAR = 46;

const arrows = l => [h('span', { class: 'num' }, '↓ ', num(mb(l.toPs))), h('span', { class: 'num' }, '↑ ', num(mb(l.fromPs))), h('span', { class: 'muted' }, 'Mbps')];

export const networkPage = {
  name: 'Network map',
  flush: true,
  icon: () => h('span', { class: 'ico net' }),
  open(el, { refresh }) {
    let s = null, map = null, closed = false, timer = 0, dialog = null, failed = '';
    const info = h('span', { class: 'st', role: 'status' }), board = h('div', { class: 'netmap' }), notes = h('div');
    const full = button('Full screen', () => (document.fullscreenElement ? document.exitFullscreen() : wrap.requestFullscreen?.()));
    const wrap = h('div', { class: 'conwrap wall' }, h('div', { class: 'conbar' }, info, h('span', { class: 'sp' }),
      reportButtons('network'), button('Limits', () => limits()), button('Add switch', () => addSwitch(), 'primary'), full), h('div', { class: 'netscroll' }, notes, board, h('div', { class: 'legend netkey' }, ['ok', 'amber', 'red', 'down', 'nodata'].map(k => h('span', {}, h('i', { class: 'lv-' + k }), levels[k])), h('span', {}, '↓ to the machine, ↑ from it. Click a line\'s box for its last hour, or a switch for its ports.'))));
    el.append(wrap);

    const client = id => s.clients.find(c => c.id === id);
    const device = id => map.devices.find(d => d.id === id);
    const port = (d, name) => d?.ports.find(p => p.name === name);
    const nameOf = l => ({ server: () => 'This server', client: () => label(client(l.client)), internet: () => 'Router and internet', switch: () => `${device(l.device)?.name} to ${device(l.peer)?.name}`, port: () => l.name })[l.kind]();

    async function load() {
      clearTimeout(timer);
      if (!document.hidden) {
        try { map = await api('GET', '/network/map'); failed = ''; } catch (e) { failed = e.message; }
        if (closed) return;
        draw();
      }
      timer = setTimeout(load, 5000);
    }

    // ---- dialogs ----

    function limits() {
      const amber = number(map.limits.amber, { min: 1, max: 99 }), red = number(map.limits.red, { min: 2, max: 100 });
      const d = modal('When a link changes colour', form([field('Amber from', amber, 'Percent of the speed of the link, in the busier direction.'), field('Red from', red, 'With email set up, you can also get a message when a link stays red for three minutes.')], async () => {
        await api('PUT', '/network/limits', { amber: Number(amber.value), red: Number(red.value) });
        d.close(); load();
      }, 'Save', [button('Cancel', () => d.close())]));
    }

    async function put(id, body) { await api('PUT', '/network/devices/' + id, body); refresh(); load(); }

    function addSwitch() {
      const again = () => { refresh(); load(); }, hidden = s.switches.logins.flatMap(l => l.found.filter(f => !f.onMap));
      const row = (name, what, go, label = 'Add') => h('tr', {}, h('td', {}, h('strong', {}, name), h('div', { class: 'hint' }, what)), h('td', { class: 'num' }, button(label, () => { d.close(); go(); }, 'primary', { 'aria-label': `${label}: ${name}` })));
      const d = modal('Add a switch or router', [table(['Kind', ''], [
        row('Switch or router with SNMP', 'For most managed switches. Reading is enough for the map. To let this server set VLANs, open the switch on the map afterwards.', addSNMP),
        row('MikroTik', 'Through its own API, for the map and for VLANs.', () => editSwitch({ kind: 'mikrotik' }, null, again)),
        row('UniFi', 'Through the UniFi controller. All its switches appear by themselves.', () => editSwitch({ kind: 'unifi' }, null, again)),
        ...hidden.map(f => row(f.name, `${f.model}, ${f.address}. It was removed from the map.`, () => put(f.id, { onMap: true }).catch(e => toast(e.message, true)), 'Show again'))]),
      h('p', { class: 'muted' }, 'A switch without management has no VLANs to set, and can\'t tell which client is on which port.'), h('div', { class: 'actions' }, button('Cancel', () => d.close()))]);
    }

    function addSNMP() {
      const left = s.glpi.devices.filter(x => !map.devices.some(d => d.id === x.id));
      const fresh = () => editDevice(null, false, refresh, id => put(id, { onMap: true }).catch(e => toast(e.message, true)));
      if (!left.length) return fresh();
      const d = modal('Add a switch or router', [h('p', { style: 'margin-top:0' }, 'These network devices are saved on this server already.'),
        table(['Device', 'Address', ''], left.map(x => h('tr', {}, h('td', {}, [x.name, x.model].filter(Boolean).join(', ') || 'Not scanned yet'), h('td', { class: 'mono' }, x.address),
          h('td', { class: 'num' }, button('Add to the map', async () => { try { await put(x.id, { onMap: true }); d.close(); } catch (e) { toast(e.message, true); } }))))),
        h('div', { class: 'actions' }, button('Cancel', () => d.close()), button('Add another device', () => { d.close(); fresh(); }, 'primary'))]);
      return d;
    }

    // show opens a dialog that follows the map until it is closed.
    function show(title, body, attrs) {
      dialog?.close();
      const d = modal(title, body);
      d.classList.add('wide');
      dialog = { close: () => d.close(), ...attrs };
      const mine = dialog;
      d.addEventListener('close', () => { if (dialog === mine) dialog = null; });
      dialog.update();
      return d;
    }

    function graph(key) {
      const c = chart('Traffic, last hour', [{ key: 'to', name: 'To the machine', color: 'var(--s1)' }, { key: 'from', name: 'From it', color: 'var(--s2)' }], { format: v => `${num(v)} Mbps`, base: 1000 });
      return { el: c.el, async update() { try { c.update((await api('GET', '/network/history?key=' + encodeURIComponent(key))).map(p => ({ t: p.t, to: mb(p.to), from: mb(p.from) }))); } catch { /* the next round tries again */ } } };
    }

    function openLink(key) {
      const g = graph(key), box = h('div');
      const find = () => links().find(l => l.key === key);
      const first = find();
      if (!first) return;
      show(nameOf(first), [box, g.el], { update() {
        const l = find();
        if (!l) return;
        const c = l.kind === 'client' && client(l.client), d = device(l.device), p = port(d, l.port), live = l.level !== 'down' && l.level !== 'nodata';
        box.replaceChildren(...[list([['State', h('span', { class: 'st' }, h('span', { class: 'lvdot lv-' + l.level }), levels[l.level])], live && ['Now', `${mbps(l.toPs)} to it, ${mbps(l.fromPs)} from it`],
          live && ['Load', l.speedMb ? `${l.percent}% of ${speed(l.speedMb)}` : 'The speed of the link is not known'], d && ['Switch port', `${l.port || '?'} on ${d.name}${p?.alias ? ` (${p.alias})` : ''}`], l.peer && ['Other end', `${l.peerPort || 'unknown port'} on ${device(l.peer)?.name}`],
          l.source && ['Numbers from', sources[l.source]], d && ['Damaged packets', `${l.errors} since this server watches the port`], p && l.kind !== 'switch' && p.machines && ['Seen on the port', machines(p)]]),
        l.slow ? h('div', { class: 'note warn', style: 'margin:12px 0 0' }, h('span', {}, l.slow)) : null, c ? h('p', {}, h('a', { href: `#client/${c.id}`, onclick: () => dialog?.close() }, 'Open this client')) : h('p')].filter(Boolean));
        g.update();
      } });
    }

    const machine = m => (m.vm ? `VM of ${m.client} (${m.name})` : m.client ? `${m.client} (${m.name})` : m.name || m.mac);
    const machines = (p, most = 12) => p.macs.slice(0, most).map(machine).join(', ') + (p.machines > most ? ` and ${p.machines - most} more` : '');

    function openDevice(id) {
      const d0 = device(id), box = h('div'), saved = s.glpi.devices.find(x => x.id === id), login = loginOf(s, id), again = () => { refresh(); load(); };
      const isTik = /mikrotik|routeros/i.test(`${d0.model} ${d0.name}`);
      const uplink = select(d0.uplink, [['', 'Not set'], ...d0.ports.map(p => [p.name, p.alias ? `${p.name} (${p.alias})` : p.name])], { onchange: async e => { try { await put(id, { uplink: e.target.value }); } catch (x) { toast(x.message, true); } } });
      if (d0.uplink && uplink.value !== d0.uplink) { uplink.append(h('option', { value: d0.uplink }, d0.uplink)); uplink.value = d0.uplink; }
      const tools = h('div', { class: 'actions' }, button('Remove from the map', async () => {
        if (!await confirmBox('Remove from the map', saved ? `${d0.name} is no longer asked. It stays in the list of network devices on the GLPI page.` : `${d0.name} is no longer shown, and the ports of its clients are not known any more. Add switch brings it back.`, 'Remove', true)) return;
        try { await put(id, { onMap: false }); dialog?.close(); } catch (e) { toast(e.message, true); }
      }, 'danger'), h('span', { class: 'sp' }), saved?.scanAt ? pictureButton(s, () => takePictures({ device: id }, () => { location.hash = 'server/glpi'; toast('Scan the device here and send it to GLPI first', true); })) : null, saved ? button('Change access', () => { dialog?.close(); editDevice(saved, false, again); }) : null,
        button(!login ? 'Allow changes' : saved ? 'Access for changes' : 'Change access', () => { dialog?.close(); editSwitch(login || { kind: isTik ? 'mikrotik' : 'snmp' }, login?.kind === 'unifi' ? null : saved, again); }), button('Close', () => dialog?.close(), 'primary'));
      show(d0.name, [h('form', { onsubmit: e => e.preventDefault() }, field('Port to the internet', uplink, 'The port that leads to your router or the internet. The map then shows that traffic on a line of its own.')), h('p', { class: 'muted' }, login ? 'This server may set VLANs on its ports, for VMs and containers with "Set up the switch".' : 'This server only reads. With "Allow changes" it can set the VLANs of VMs and containers on its ports.'), box, tools], { update() {
        const d = device(id);
        if (!d) return dialog.close();
        if (uplink.options.length < 2 && d.ports.length) uplink.append(...d.ports.map(p => h('option', { value: p.name }, p.name)));
        box.replaceChildren(...deviceNotes(d), table(['Port', 'State', '#To, Mbps', '#From, Mbps', '#Load', '#Damaged', '#Dropped', 'Behind it'], d.ports.map(p => {
          const load = p.up && p.speedMb ? Math.max(mb(p.inPs), mb(p.outPs)) / p.speedMb * 100 : 0, level = !p.up ? 'down' : load >= map.limits.red ? 'red' : load >= map.limits.amber ? 'amber' : 'ok';
          return h('tr', { class: 'go', onclick: () => openPort(id, p.name) }, h('td', {}, button(p.name, e => { e.stopPropagation(); openPort(id, p.name); }, 'link'), p.alias ? h('div', { class: 'hint' }, p.alias) : null),
            h('td', {}, h('span', { class: 'st' }, h('span', { class: 'lvdot lv-' + level }), p.up ? speed(p.speedMb) : p.enabled ? 'Not connected' : 'Switched off')),
            h('td', { class: 'num' }, p.up ? num(mb(p.outPs)) : ''), h('td', { class: 'num' }, p.up ? num(mb(p.inPs)) : ''), h('td', { class: 'num' }, p.up && p.speedMb ? `${load.toFixed(load < 10 ? 1 : 0)}%` : ''),
            h('td', { class: 'num' + (p.errors ? ' fail' : '') }, p.errors), h('td', { class: 'num' }, p.dropped), h('td', { class: 'behind' }, machines(p, 4)));
        }), d.state === 'reading' ? 'Reading the ports...' : 'No ports.'));
      } });
    }

    function openPort(id, name) {
      const l = links().find(x => x.device === id && x.port === name && x.kind !== 'switch');
      if (l) return openLink(l.key);
      const g = graph(`p:${id}:${name}`), box = h('div');
      show(`Port ${name}`, [box, g.el, h('div', { class: 'actions' }, button('All ports', () => openDevice(id)))], { update() {
        const d = device(id), p = port(d, name);
        if (!p) return;
        box.replaceChildren(list([['Switch', d.name], p.alias && ['Description', p.alias], ['State', p.up ? `Connected, ${speed(p.speedMb)}` : p.enabled ? 'Not connected' : 'Switched off'], ['Now', `${mbps(p.outPs)} to it, ${mbps(p.inPs)} from it`],
          ['Damaged packets', `${p.errors} since this server watches the port`], ['Dropped packets', p.dropped], ['Seen on the port', machines(p) || 'Nobody yet']]));
        g.update();
      } });
    }

    // ---- the picture ----

    // Ports with somebody behind them who is no client of this server.
    function others(d) {
      const used = new Set(map.links.flatMap(l => [l.device === d.id && l.port, l.peer === d.id && l.peerPort]).filter(Boolean));
      return d.ports.filter(p => p.up && p.machines && !used.has(p.name)).map(p => {
        const percent = p.speedMb ? Math.max(mb(p.inPs), mb(p.outPs)) / p.speedMb * 100 : 0;
        return { key: `p:${d.id}:${p.name}`, kind: 'port', device: d.id, port: p.name, name: p.machines === 1 ? machine(p.macs[0]) : count(p.machines, 'other device'), toPs: p.outPs, fromPs: p.inPs, speedMb: p.speedMb, percent: Math.round(percent * 10) / 10,
          level: percent >= map.limits.red ? 'red' : percent >= map.limits.amber ? 'amber' : 'ok', errors: p.errors, source: 'switch' };
      });
    }
    const links = () => [...map.links.filter(l => l.kind !== 'client' || client(l.client)), ...map.devices.flatMap(others)];

    function deviceNotes(d) {
      const n = (cls, t) => h('div', { class: 'note ' + cls }, h('span', {}, t));
      return [d.state === 'failed' ? n('bad', `${d.name}: ${sentence(d.error)}`) : null,
        d.state === 'ok' && d.noTable ? n('', `${d.name} does not tell which machine is on which port, so its clients are drawn without a port.`) : null,
        d.missing ? n('warn', `${d.name} leaves out part of the traffic in its counters. Some switches do that for what their chip moves by itself. The numbers of the clients and of this server are right, because they come from the machines themselves. Those of the other ports and of the internet can be too low.`) : null].filter(Boolean);
    }

    function card(l, x, y) {
      const live = l.level !== 'down' && l.level !== 'nodata';
      return h('button', { type: 'button', class: `netcard lv-${l.level}`, 'data-k': l.key, style: `left:${x}px;top:${y}px;width:${CARD}px;height:${HIGH}px`, onclick: () => openLink(l.key), title: l.slow || null },
        h('b', {}, nameOf(l)), h('span', { class: 'rates' }, live ? arrows(l) : levels[l.level]),
        h('small', {}, l.slow ? h('span', { class: 'slow' }, `Only ${speed(l.speedMb)}`) : live ? (l.speedMb ? `${Math.floor(l.percent)}% of ${speed(l.speedMb)}` : '') : '', l.port && l.kind !== 'switch' ? `${live ? ' · ' : ''}${l.port}` : ''));
    }

    function draw() {
      if (!map || !s || closed) return;
      const all = links(), width = Math.max(320, board.clientWidth), hot = all.filter(l => l.level === 'red'), busy = all.filter(l => l.level === 'amber'), slow = all.filter(l => l.slow);
      const worst = failed ? 'down' : hot.length ? 'red' : busy.length ? 'amber' : 'ok';
      info.replaceChildren(h('span', { class: 'lvdot lv-' + worst }), failed ? 'The server does not answer' : hot.length ? `Nearly full: ${hot.slice(0, 3).map(nameOf).join(', ')}${hot.length > 3 ? ` and ${hot.length - 3} more` : ''}` : busy.length ? `${count(busy.length, 'link')} busy` : 'No link is busy',
        slow.length ? h('span', { class: 'muted' }, `${count(slow.length, 'link')} slower than possible`) : '');
      full.textContent = document.fullscreenElement === wrap ? 'Leave full screen' : 'Full screen';
      const odd = s.switches.logins.filter(l => l.error && (l.device || !l.found.length));
      notes.replaceChildren(...map.devices.flatMap(deviceNotes), ...odd.map(l => h('div', { class: 'note bad' }, h('span', {}, `VLANs on ${l.address} can't be set now: ${l.error}.`), button('Change access', () => editSwitch(l, s.glpi.devices.find(x => x.id === l.device), () => { refresh(); load(); })))), unusedNote(s, refresh) || '', map.devices.length ? '' : h('p', { class: 'muted nethint' }, 'The traffic comes from the clients and from this server, so this works with every switch. A switch or router that answers SNMP adds its ports, other devices, errors and the internet traffic.'));

      // Order the switches like a tree, beginning where this server is.
      const server = all.find(l => l.kind === 'server'), cables = all.filter(l => l.kind === 'switch'), order = [], from = new Map();
      const visit = (id, parent) => { if (order.includes(id)) return; order.push(id); if (parent) from.set(id, parent); cables.filter(c => c.device === id || c.peer === id).forEach(c => visit(c.device === id ? c.peer : c.device, { id, cable: c })); };
      const start = [server?.device, ...map.devices.map(d => d.id)].filter(id => device(id));
      for (const id of start) visit(id);
      const lost = all.filter(l => l.kind === 'client' && !device(l.device));
      const parts = order.map(id => ({ id, d: device(id), kids: all.filter(l => l.device === id && (l.kind === 'client' || l.kind === 'port')) }));
      if (lost.length || !parts.length) parts.push({ id: '', d: { name: parts.length ? 'Port not known' : 'Network switch', model: parts.length ? 'These clients are off, or no switch on the map sees them' : 'Without SNMP', ports: [], state: 'ok' }, kids: lost });

      const wires = svg('svg', { width, 'aria-hidden': 'true' }), items = [], left = 24;
      const wire = (path, l, thin) => wires.append(svg('path', { d: path, class: `wire lv-${l.level}`, 'stroke-width': ({ red: 5, amber: 4 }[l.level] || 3) * (thin ? 0.5 : 1) }));
      let y = 8;
      const bars = new Map();
      parts.forEach((p, i) => {
        const up = from.get(p.id), net = all.find(l => l.kind === 'internet' && l.device === p.id), top = [];
        if (server && (server.device === p.id || i === 0 && !device(server.device))) top.push(server);
        if (net) top.push(net);
        const barY = y + (top.length ? HIGH + 34 : up ? 34 : 0), x0 = left + (up ? 30 : 0);
        top.forEach((l, k) => {
          const x = k === 0 && l.kind === 'server' ? x0 + 40 : Math.min(width - CARD - 20, x0 + 40 + CARD + 60);
          items.push(card(l, x, y));
          wire(`M${x + CARD / 2} ${y + HIGH}V${barY}`, l);
        });
        if (up) { // the cable from the switch above, along the left edge
          const a = bars.get(up.id), x = a.x - 12;
          wire(`M${a.x} ${a.y + BAR / 2}H${x}V${barY + BAR / 2}H${x0}`, up.cable);
          const c = up.cable;
          items.push(h('button', { type: 'button', class: 'btn link cable', 'data-k': c.key, style: `left:${x + 8}px;top:${barY - 26}px`, onclick: () => openLink(c.key) }, `${c.port || '?'} to ${c.peerPort || '?'}: `, arrows(c)));
        }
        bars.set(p.id, { x: x0, y: barY });
        const open = p.d.ports.filter(x => x.up).length;
        items.push(h(p.id ? 'button' : 'div', { type: p.id ? 'button' : null, class: 'netbar' + (p.d.state === 'failed' ? ' bad' : ''), 'data-k': 'd' + p.id, style: `left:${x0}px;top:${barY}px;width:${width - x0 - 12}px;height:${BAR}px`, onclick: p.id ? () => openDevice(p.id) : null },
          h('b', {}, p.d.name), h('span', {}, p.d.model || ''), h('span', { class: 'sp' }), p.id ? h('span', {}, p.d.state === 'reading' ? 'Reading the ports...' : p.d.state === 'failed' ? 'No answer' : `${open} of ${p.d.ports.length} ports in use`) : null));

        // The clients stand in rows. Their lines run down between the columns.
        const space = width - x0 - 12, cols = Math.max(1, Math.floor((space + GAP - 24) / (CARD + GAP))), rows = Math.ceil(p.kids.length / cols), step = Math.min(6, (GAP - 14) / Math.max(1, rows));
        const kidsY = barY + BAR + 26;
        p.kids.sort((a, b) => (a.kind === b.kind ? 0 : a.kind === 'client' ? -1 : 1) || (a.client || 0) - (b.client || 0) || a.port.localeCompare(b.port, 'en', { numeric: true }));
        p.kids.forEach((l, k) => {
          const c = k % cols, r = Math.floor(k / cols), x = x0 + 34 + c * (CARD + GAP), cy = kidsY + r * (HIGH + ROW);
          items.push(card(l, x, cy));
          const gx = x - 10 - r * step;
          wire(`M${gx} ${barY + BAR}V${cy + HIGH / 2}H${x}`, l, step < 5);
        });
        y = kidsY + Math.max(0, rows) * (HIGH + ROW) + 24;
        if (!p.kids.length) y = barY + BAR + 30;
      });
      wires.setAttribute('height', y);
      // Lines in trouble lie on top of the others.
      const rank = { 'lv-nodata': 0, 'lv-down': 0, 'lv-ok': 1, 'lv-amber': 2, 'lv-red': 3 };
      [...wires.children].sort((a, b) => rank[a.classList[1]] - rank[b.classList[1]]).forEach(x => wires.append(x));
      const focus = board.contains(document.activeElement) ? document.activeElement.dataset.k : null;
      board.style.height = y + 'px';
      board.replaceChildren(wires, ...items);
      if (focus) board.querySelector(`[data-k="${CSS.escape(focus)}"]`)?.focus();
      dialog?.update();
    }
    const again = () => draw(), watch = new ResizeObserver(() => { if (board.clientWidth !== watch.w) { watch.w = board.clientWidth; draw(); } });
    watch.observe(wrap);
    const wake = () => { if (!document.hidden) load(); };
    document.addEventListener('visibilitychange', wake);
    document.addEventListener('fullscreenchange', again);
    return {
      update(next) { const first = !s; s = next; if (first) load(); },
      close() {
        closed = true; clearTimeout(timer); watch.disconnect(); dialog?.close();
        document.removeEventListener('fullscreenchange', again); document.removeEventListener('visibilitychange', wake);
        if (document.fullscreenElement === wrap) document.exitFullscreen();
      },
    };
  },
};
