// Network tests of a client: with another client or with this server, or of its own cable. See nettests.go.
import { h, api, toast, sentence, when, duration, pct, button, panel, list, table, field, text, number, select, check, form, modal, confirmBox } from './ui.js';
import { lineChart } from './chart.js';
import { reportButtons } from './paper.js';

const SERVER = -1;
// Each kind: its name, what it is for, and whether another machine has to answer.
const kinds = {
  quick: ['Quick test', 'Speed in both directions, delay and lost frames in about 20 seconds. A good first look.', true],
  rfc2544: ['RFC 2544', 'The classic acceptance test of a line: the highest speed without loss, delay, loss at each load and the longest burst, for every frame size.', true],
  y1564: ['Y.1564 (EtherSAM)', 'Checks the services that a line is meant to carry. Each one is raised to its agreed speed, then all of them run together for a while.', true],
  bert: ['Bit errors (EtherBERT)', 'Sends a known bit pattern for as long as you want and counts what doesn\'t arrive the same. It finds bad cables, plugs and fiber modules. Network cards throw damaged frames away, so most errors show up as lost frames.', true],
  loop: ['Smart loopback', 'The client sends back what a tester sends to it, such as an EXFO. It is the far end of a test that you start on that tester.', false],
  link: ['Cable check', 'The speed of the link, what the card can do, its error counters and, if the card can measure it, each pair of the cable.', false],
  path: ['Path check', 'The way to an address, step by step, and the largest packet that gets through.', false],
};
const ways = [['each', 'One direction after the other'], ['both', 'Both directions at the same time'], ['out', 'Only from this client'], ['back', 'Only to this client']];
const parts = [['throughput', 'Throughput'], ['latency', 'Delay'], ['loss', 'Frame loss'], ['burst', 'Back-to-back']];
const times = [[10, '10 seconds'], [60, '1 minute'], [600, '10 minutes'], [3600, '1 hour'], [14400, '4 hours'], [43200, '12 hours'], [86400, '24 hours']];
const mbps = v => !v ? '0' : v >= 1000 ? `${(v / 1000).toFixed(2)} Gbit/s` : `${v >= 100 ? Math.round(v) : v.toFixed(1)} Mbit/s`;
const ms = v => !v ? '0' : v < 0.1 ? `${Math.round(v * 1000)} µs` : `${v.toFixed(v < 10 ? 2 : 1)} ms`;
const title = t => `${kinds[t.spec.kind][0]}${t.peer_name ? ` with ${t.peer_name}` : t.spec.target ? ` to ${t.spec.target}` : ''}`;

// look is how a test ended: the dot, and the word beside it.
function look(t) {
  const out = t.outcome ?? t.result?.state;
  if (t.state === 'running') return ['pause', 'Running'];
  if (t.state === 'canceled') return ['', 'Stopped'];
  if (t.state === 'failed') return ['err', 'Not finished'];
  return out === 'passed' ? ['run', 'Passed'] : out === 'failed' ? ['err', 'Failed'] : ['on', 'Measured'];
}
const mark = ([dot, word]) => h('span', { class: 'st' }, h('span', { class: 'dot ' + dot }), h('span', {}, word));
const rowMark = s => s ? mark(s === 'passed' ? ['run', 'Pass'] : ['err', 'Fail']) : '';

const linux = c => c.online && ['hypervisor', 'storage', 'inventory'].includes(c.mode);
const nicName = n => `${n.name}, ${n.model || 'network adapter'}${n.carrier ? n.speedMb > 0 ? `, ${n.speedMb >= 1000 ? n.speedMb / 1000 + ' Gbps' : n.speedMb + ' Mbps'}` : '' : ', no cable'}`;
const nicPick = (nics, main, label) => { const l = nics.filter(n => n.mac); return select(main, l.map(n => [n.mac, nicName(n)]), { 'aria-label': label }); };

// serviceRows are the services of Y.1564.
function serviceRows() {
  let l = [{ name: 'Data', cir: 100, eir: 0, size: 1518, vlan: '', priority: 0, max_loss: 0.1, max_delay: 10, max_var: 2, police: false }];
  const el = h('div'), set = (r, k, num) => e => { r[k] = num ? Number(e.target.value) || 0 : e.target.value; };
  const cell = (r, k, label, attrs) => field(label, number(r[k], { oninput: set(r, k, true), 'aria-label': label, ...attrs }));
  const draw = () => el.replaceChildren(...l.map((r, i) => h('div', { class: 'svcbox' },
    h('div', { class: 'svchead' }, text(r.name, { 'aria-label': 'Name of the service', oninput: set(r, 'name') }), l.length > 1 ? button('Remove', () => { l.splice(i, 1); draw(); }) : null),
    h('div', { class: 'svcgrid' }, cell(r, 'cir', 'Agreed speed (Mbit/s)', { min: 0.1, step: 'any' }), cell(r, 'eir', 'May go over by (Mbit/s)', { min: 0, step: 'any' }), cell(r, 'size', 'Frame size (bytes)', { min: 64, max: 9018 }), cell(r, 'vlan', 'VLAN', { min: 1, max: 4094, placeholder: 'None' }),
      cell(r, 'priority', 'Priority (0 to 7)', { min: 0, max: 7 }), cell(r, 'max_loss', 'Allowed loss (%)', { min: 0, step: 'any' }), cell(r, 'max_delay', 'Longest delay (ms)', { min: 0, step: 'any' }), cell(r, 'max_var', 'Delay variation (ms)', { min: 0, step: 'any' })),
    check('More than that must be held back by the network', r.police, { onchange: e => { r.police = e.target.checked; } }))),
  l.length < 4 ? button('Add a service', () => { l.push({ ...l[l.length - 1], name: ['Data', 'Voice', 'Video', 'Management'][l.length], priority: [0, 5, 4, 2][l.length] }); draw(); }) : '');
  draw();
  return { el, get value() { return l.map(r => ({ ...r, vlan: Number(r.vlan) || 0 })); }, set(v) { l = v.map(r => ({ ...r, vlan: r.vlan || '', eir: r.eir || 0, priority: r.priority || 0, police: !!r.police })); draw(); } };
}

// start sends a test to the server, and asks when something else runs on the machines.
async function start(id, body, force) {
  try { return await api('POST', `/clients/${id}/nettest`, { ...body, force: !!force }); } catch (e) {
    if (!e.data?.force) throw e;
    if (!await confirmBox('The test disturbs what runs', h('div', {}, h('p', { style: 'margin-top:0' }, sentence(e.message)), h('p', {}, 'The test fills the network, so that gets slow meanwhile, and the result is worse than the network really is. A speed limit keeps some room free.')), 'Test anyway', true)) return null;
    return start(id, body, true);
  }
}

function startPanel(s, c, began) {
  const others = s.clients.filter(x => x.id !== c.id && linux(x)), pick = select('quick', Object.entries(kinds).map(([k, v]) => [k, v[0]])), lead = h('p', { class: 'hint' });
  const near = nicPick(c.inventory?.nics || [], c.bootMac, 'Adapter of this client');
  const peer = select(SERVER, [[SERVER, 'This server'], ...others.map(x => [x.id, `${x.id} (${x.name})`])]), farBox = h('div');
  let far = null;
  const fillFar = () => {
    const x = Number(peer.value) === SERVER ? s.host?.inventory : others.find(y => y.id === Number(peer.value))?.inventory, main = Number(peer.value) === SERVER ? s.settings.interface : others.find(y => y.id === Number(peer.value))?.bootMac;
    far = x?.nics?.length > 1 ? nicPick(x.nics, main, 'Adapter of the far end') : null;
    farBox.replaceChildren(...far ? [far] : []);
  };
  peer.addEventListener('change', fillFar); fillFar();
  const f = {
    way: select('each', ways), limit: number('', { min: 0, placeholder: 'None' }), note: text('', { maxlength: 200, placeholder: 'For example: new cable in room 12' }), vlan: number('', { min: 1, max: 4094, placeholder: 'None' }), priority: number(0, { min: 0, max: 7 }),
    sizes: [64, 128, 256, 512, 1024, 1280, 1518, 9018].map(n => check(n === 9018 ? '9018 (jumbo)' : String(n), n !== 9018)), parts: parts.map(([k, v]) => check(v, true)),
    trial: number(10, { min: 1, max: 300 }), loss: number(0, { min: 0, max: 10, step: 'any' }), step: number(10, { min: 1, max: 300 }), perform: select(900, [[0, 'Leave it out'], [60, '1 minute'], [300, '5 minutes'], [900, '15 minutes'], [3600, '1 hour'], [7200, '2 hours'], [86400, '24 hours']]),
    time: select(60, times), pattern: select(31, [9, 11, 15, 20, 23, 31].map(n => [n, `PRBS${n}`])), percent: number(100, { min: 0.1, max: 100, step: 'any' }), size: number(1518, { min: 64, max: 9018 }),
    stay: select(3600, [[600, '10 minutes'], [3600, '1 hour'], [14400, '4 hours'], [43200, '12 hours'], [86400, '24 hours']]), from: text('', { placeholder: 'Any' }), target: text('', { placeholder: 'This server' }),
  };
  const services = serviceRows();
  const boxes = l => h('div', { class: 'inline' }, l);
  const row = (on, el) => { el.dataset.on = on; return el; };
  const all = 'quick rfc2544 y1564 bert', rows = [
    row(all, field('Far end', h('div', {}, peer, farBox), 'A machine that runs our Linux and is connected now.')),
    row(all + ' loop link', field('Adapter', near)),
    row('rfc2544', field('Frame sizes', boxes(f.sizes), 'In bytes. Jumbo frames only work when every switch in between allows them.')),
    row('rfc2544', field('Parts', boxes(f.parts))),
    row('rfc2544', field('Time of one trial', f.trial, 'In seconds. The standard says 60. With 10, all sizes take much less time.')),
    row('rfc2544', field('Loss that counts as none (%)', f.loss, '0 is what the standard says. PCs sometimes lose a single frame, so 0.01 can make sense.')),
    row('y1564', field('Services', services.el)),
    row('y1564', field('Time of one step', f.step, 'In seconds. Each service is raised in four steps.')),
    row('y1564', field('All services together', f.perform)),
    row('bert', field('Time', f.time)), row('bert', field('Bit pattern', f.pattern, 'PRBS31 is usual for fast links.')),
    row('bert', field('Speed (%)', f.percent, 'Of the slower link.')), row('bert', field('Frame size', f.size)),
    row('loop', field('Stop after', f.stay)), row('loop', field('Only from', f.from, 'MAC or IP address of the tester. Empty: from anything that sends a test frame.')),
    row('path', field('To', f.target, 'A name or an address.')),
  ];
  const more = h('details', { class: 'settings' }, h('summary', {}, 'More settings'), row('rfc2544 y1564 bert', field('Directions', f.way)), row(all, field('Speed limit (Mbit/s)', f.limit, 'The test never sends faster. Useful while others work on the network.')),
    row('rfc2544 bert', field('VLAN', f.vlan)), row('rfc2544 bert', field('Priority', f.priority, '0 to 7, in the VLAN tag and as DSCP class.')), field('Note', f.note, 'Shown with the result and in the report.'));
  const how = row('loop', h('div', { class: 'note' }, h('span', {}, 'On the tester, enter as far end the MAC address of the chosen adapter, and its IP address if the tester wants one. Addresses and ports are swapped in every frame. Then start the test there. The connection of the client to this server goes on meanwhile.')));
  const sync = () => {
    lead.textContent = kinds[pick.value][1];
    for (const r of [...rows, how, ...more.children]) if (r.dataset.on) r.style.display = r.dataset.on.split(' ').includes(pick.value) ? '' : 'none';
  };
  pick.addEventListener('change', sync); sync();
  const el = form([field('Test', h('div', {}, pick, lead)), rows, how, more], async () => {
    const k = pick.value, n = x => Number(x.value) || 0, b = { kind: k, nic: near.value, note: f.note.value.trim() };
    if (kinds[k][2]) Object.assign(b, { peer_id: Number(peer.value), peer_nic: far?.value || '', limit_mb: n(f.limit), way: f.way.value });
    if (k === 'rfc2544' || k === 'bert') Object.assign(b, { vlan: n(f.vlan), priority: n(f.priority) });
    if (k === 'rfc2544') {
      const on = (l, v) => v.filter((_, i) => l[i].input.checked);
      Object.assign(b, { sizes: on(f.sizes, [64, 128, 256, 512, 1024, 1280, 1518, 9018]), parts: on(f.parts, parts.map(x => x[0])), seconds: n(f.trial), max_loss: n(f.loss) });
      if (!b.sizes.length || !b.parts.length) throw new Error('choose at least one frame size and one part');
    }
    if (k === 'y1564') Object.assign(b, { services: services.value, seconds: n(f.step), perform: n(f.perform) });
    if (k === 'bert') Object.assign(b, { seconds: n(f.time), pattern: n(f.pattern), percent: n(f.percent), sizes: [n(f.size)] });
    if (k === 'loop') Object.assign(b, { seconds: n(f.stay), from: f.from.value.trim() });
    if (k === 'path') { b.target = f.target.value.trim() || s.serverIp; delete b.nic; }
    const r = await start(c.id, b);
    if (r) { delete el.dataset.dirty; began(r.id); }
  }, 'Start test');
  el.addEventListener('input', () => { el.dataset.dirty = 1; });
  return panel('New test', h('div', { class: 'in' }, el));
}

// resultTables draws the tables of a result. With a second one, its numbers stand beside them.
function resultTables(r, other) {
  return r.tables?.map(t => {
    const o = other?.tables?.find(x => x.title === t.title), judged = t.rows.some(x => x.state), key = x => x.cells.slice(0, t.keys).join('|');
    const head = o ? [...t.head.slice(0, t.keys), ...t.head.slice(t.keys).flatMap(x => ['#' + x, '#Other'])] : [...t.head.map((x, i) => (i < t.keys ? '' : '#') + x), ...judged ? ['Result'] : []];
    return panel(t.title, h('div', {}, t.text ? h('p', { class: 'hint in', style: 'margin:0' }, t.text) : null, table(head, t.rows.map(x => {
      const y = o?.rows.find(z => key(z) === key(x));
      return h('tr', {}, x.cells.map((v, i) => i < t.keys ? h('td', {}, v) : [h('td', { class: 'num' }, v), o ? h('td', { class: 'num muted' }, y?.cells[i] ?? '-') : null]), !o && judged ? h('td', {}, rowMark(x.state)) : null);
    }), 'Not measured yet.')));
  }) || [];
}

const facts = t => [['Started', `${when(t.at)}${t.by ? ` by ${t.by}` : ''}`], ['Took', duration(t.seconds)], ...(t.result?.facts || []), t.beside ? ['At the same time', sentence(t.beside)] : null];

// graphs show the speed and the delay during a test.
function graphs() {
  const speed = lineChart('Speed', { format: mbps, base: 10 }), delay = lineChart('Delay there and back', { format: ms, base: 0.1 }), el = h('div', { class: 'charts', style: 'margin-bottom:14px' }, speed.el, delay.el);
  return { el, update(t) {
    const l = t.result?.live || [], some = k => l.some(x => x[k] >= 0);
    el.style.display = l.length > 1 ? '' : 'none';
    speed.update(l, [some('out') ? { key: 'out', name: t.result.forward || 'Out', color: 'var(--s1)' } : null, some('back') ? { key: 'back', name: t.result.reverse || 'Back', color: 'var(--s2)' } : null].filter(Boolean));
    delay.el.style.display = some('delay') ? '' : 'none';
    delay.update(l, [{ key: 'delay', name: 'Delay', color: 'var(--s1)' }]);
  } };
}

// resultPage shows one test, while it runs and afterwards.
function resultPage(el, { swap, id, refresh }, test, compare) {
  const top = h('div'), g = graphs(), below = h('div');
  let t = null, other = null, timer = 0, closed = false, glpi = false;
  el.append(top, g.el, below);
  const note = () => {
    const x = text(t.note, { maxlength: 200 }), d = modal('Note', form([field('Note', x)], async () => { await api('PATCH', '/nettests/' + test, { note: x.value.trim() }); d.close(); load(); }, 'Save', [button('Cancel', () => d.close())]));
  };
  const draw = () => {
    const run = t.state === 'running', r = t.result, [dot, word] = look(t);
    const tools = run ? [button('Stop', async () => { try { await api('POST', `/nettests/${test}/stop`); } catch (e) { toast(e.message, true); } load(); }, 'danger', { 'data-k': 'stop' })]
      : [button('Note', note, '', { 'data-k': 'note' }), glpi && r ? button('Send to GLPI', async e => {
        const b = e.currentTarget; b.disabled = true;
        try { const x = await api('POST', `/nettests/${test}/glpi`); toast(`The report is in GLPI, at ${x.names.join(' and ')}`); } catch (err) { toast(err.message, true); }
        b.disabled = false;
      }, '', { 'data-k': 'glpi', title: 'Attach the report to the machines in GLPI' }) : null, r ? reportButtons('nettest-' + test) : null];
    swap(top, h('p', { style: 'margin-top:0' }, h('a', { href: `#client/${id}/network/tests` }, 'All network tests')),
      panel(title(t), h('div', { class: 'in' }, h('div', { style: 'font-size:16px;margin-bottom:10px' }, mark([dot, run ? t.step || 'Running' : word])),
        run ? h('div', { class: 'meter' }, h('div', { class: 'l' }, h('span', {}, duration(t.seconds)), h('span', { class: 'num' }, pct(t.percent))), h('div', { class: 't' }, h('div', { class: 'f', style: `width:${t.percent}%` }))) : null,
        r?.text ? h('p', {}, r.text) : null, t.error ? h('p', { class: 'fail' }, sentence(t.error)) : null, list(facts(t)), t.note ? h('p', {}, t.note) : null), ...tools.flat().filter(Boolean)),
      other ? h('div', { class: 'note' }, h('span', {}, `The gray numbers are from ${title(other)}, ${when(other.at)}${other.note ? ` (${other.note})` : ''}.`), h('a', { class: 'btn', href: `#client/${id}/network/tests/${test}` }, 'Only this one')) : null);
    g.update(t);
    const notes = [...(r?.notes || []), ...kinds[t.spec.kind][2] && !run ? [`${t.spec.kind === 'quick' ? 'This is a quick look, not a test by a standard.' : `Based on ${{ rfc2544: 'RFC 2544', y1564: 'ITU-T Y.1564', bert: 'the bit patterns of ITU-T O.150' }[t.spec.kind]}, but made with two PCs and not with a certified tester.`} Delays are there and back. The PCs and their cards are part of what was measured.`] : []];
    swap(below, r ? resultTables(r, other?.result) : null, notes.length ? panel('Notes', h('div', { class: 'in' }, notes.map(n => h('p', { style: 'margin:0 0 6px' }, n)))) : null);
  };
  async function load() {
    clearTimeout(timer);
    try {
      const was = t?.state;
      [t, other] = await Promise.all([api('GET', '/nettests/' + test), compare && !other ? api('GET', '/nettests/' + compare) : other]);
      if (closed) return;
      draw();
      if (was === 'running' && t.state !== 'running') refresh();
    } catch (e) { if (closed) return; if (e.status === 404) return swap(top, h('p', {}, 'This test is not here any more. ', h('a', { href: `#client/${id}/network/tests` }, 'All network tests'))); }
    if (!closed && t?.state !== 'passed' && (!t || t.state === 'running')) timer = setTimeout(load, 1500);
  }
  load();
  return { update(s) { if (glpi !== !!s.glpi?.settings) { glpi = !!s.glpi?.settings; if (t) draw(); } }, close() { closed = true; clearTimeout(timer); } };
}

function listPage(el, { swap, id, refresh }) {
  const now = h('div'), make = h('div'), past = h('div');
  let l = null, last = null, made = '', timer = 0, closed = false;
  const marked = new Set(), open = (t, other) => { location.hash = `client/${id}/network/tests/${t}${other ? '/' + other : ''}`; };
  el.append(now, make, past);
  const draw = () => {
    if (!last || !l) return;
    const [s, c] = last, run = l.find(t => t.state === 'running'), answers = c.status?.netTest?.answers && c.status.netTest.state === 'running' && !run;
    swap(now, run ? h('div', { class: 'note' }, h('span', {}, `${title(run)} is running. ${run.step || ''}`), h('span', { class: 'num' }, pct(run.percent)), button('Show', () => open(run.id), 'primary', { 'data-k': 'show' })) : answers ? h('div', { class: 'note' }, h('span', {}, 'This client is the far end of a test that is running.')) : null);
    const can = linux(c), k = JSON.stringify([can, !!run, c.inventory?.nics, s.clients.filter(linux).map(x => [x.id, x.name])]);
    if (k !== made && !make.querySelector('[data-dirty]')) {
      made = k;
      make.replaceChildren(run ? '' : can ? startPanel(s, c, t => { refresh(); open(t); }) : h('div', { class: 'note' }, h('span', {}, c.online ? 'Restart the client to test its network.' : 'The client has to be on and run our Linux to test its network.')));
    }
    for (const t of marked) if (!l.some(x => x.id === t)) marked.delete(t);
    const two = [...marked].map(t => l.find(x => x.id === t)), fit = two.length === 2 && two[0].spec.kind === two[1].spec.kind;
    swap(past, panel('Earlier tests', table(['', 'Started', 'Test', 'Result', ''], l.filter(t => t.state !== 'running').map(t => h('tr', {}, h('td', {}, h('input', { type: 'checkbox', 'aria-label': 'Compare', 'data-t': t.id, ...marked.has(t.id) ? { checked: 'checked' } : {} })),
      h('td', { style: 'white-space:nowrap' }, when(t.at)), h('td', {}, h('a', { href: `#client/${id}/network/tests/${t.id}` }, t.client === id ? title(t) : `${kinds[t.spec.kind][0]}, started on ${t.name}`), t.text ? h('div', { class: 'muted' }, t.text) : null, t.note ? h('div', {}, t.note) : null), h('td', {}, mark(look(t))),
      h('td', { class: 'num' }, h('button', { type: 'button', class: 'btn danger', 'data-del': t.id, 'data-k': 'del' + t.id }, 'Delete')))), 'No network test was made with this client yet.'),
    h('button', { type: 'button', class: 'btn', 'data-k': 'compare', 'data-compare': fit ? '1' : '', disabled: !fit, title: fit ? null : 'Tick two tests of the same kind' }, 'Compare')));
    past.querySelectorAll('input[data-t]').forEach(x => { x.checked = marked.has(x.dataset.t); });
  };
  // The table is replaced often, so its buttons are heard here.
  past.addEventListener('change', e => { const t = e.target.dataset.t; if (!t) return; if (e.target.checked) marked.add(t); else marked.delete(t); draw(); });
  past.addEventListener('click', async e => {
    const b = e.target.closest('button');
    if (b?.dataset.compare) { const two = [...marked].map(t => l.find(x => x.id === t)).sort((a, c) => new Date(c.at) - new Date(a.at)); return open(two[0].id, two[1].id); }
    if (!b?.dataset.del || !await confirmBox('Delete this test', 'Its result is deleted from this server.', 'Delete', true)) return;
    try { await api('DELETE', '/nettests/' + b.dataset.del); } catch (x) { toast(x.message, true); }
    load();
  });
  async function load() {
    clearTimeout(timer);
    try { const x = await api('GET', `/nettests?client=${id}`); if (closed) return; l = x; draw(); } catch { /* tried again */ }
    if (!closed) timer = setTimeout(load, l?.some(t => t.state === 'running') ? 2000 : 10000);
  }
  load();
  return { update(s, c) { last = [s, c]; draw(); }, close() { closed = true; clearTimeout(timer); } };
}

export const networkTests = { open: (el, ctx) => ctx.sub[0] ? resultPage(el, ctx, ctx.sub[0], ctx.sub[1]) : listPage(el, ctx) };
