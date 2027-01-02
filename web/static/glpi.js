// Everything about GLPI: the settings, sending clients and network devices, and patch panel templates.
import { machinesOf, isHost, kindOf, nameIn } from './machines.js';
import { h, api, toast, sentence, bytes, when, button, panel, list, table, meter, field, text, number, select, check, form, modal, confirmBox } from './ui.js';
import { runningVMs, runningVM } from './client.js';
import { ctRunning } from './containers.js';
import { labelButton, labelTick, portNote, printLabels } from './labels.js';
import { pictureButton, pictureLinks, takePictures } from './pictures.js';

const KEEP = '(unchanged)'; // stands for a saved application token
const secret = (saved, attrs = {}) => h('input', { type: 'password', autocomplete: 'new-password', placeholder: saved ? 'Unchanged' : '', ...attrs });
const link = (url, label) => h('a', { href: url, target: '_blank', rel: 'noopener noreferrer' }, label);
const mib = n => bytes(n * 1048576);
const show = (row, on) => { row.style.display = on ? '' : 'none'; };
const wide = d => { d.style.width = 'min(980px, calc(100vw - 32px))'; return d; };
const plural = (n, one, many = one + 's') => `${n} ${n === 1 ? one : many}`;

// suggest is a text field with a list of common answers.
function suggest(value, options, attrs) {
  const id = 'l' + Math.random().toString(36).slice(2), input = text(value, { list: id, ...attrs });
  return { input, box: h('div', {}, input, h('datalist', { id }, options.map(o => h('option', { value: o })))) };
}

// ---- settings ----

function editSettings(g, refresh) {
  g = g || { address: '', user: '', entity: -1, entityName: '', url: '', link: '', linkDns: false, caCert: '', fingerprint: '', allowHttp: false };
  let { fingerprint, allowHttp, url } = g, entities = null;
  const address = text(g.address, { placeholder: 'https://glpi.example.com', required: true }), user = text(g.user, { required: true }), pass = secret(g.hasPassword);
  const token = h('input', { type: 'password', autocomplete: 'off', value: g.hasAppToken ? KEEP : '' });
  const ca = h('textarea', { class: 'mono', rows: 4, spellcheck: 'false', placeholder: '-----BEGIN CERTIFICATE-----' }, g.caCert);
  const entity = select(String(g.entity), [['-1', 'The first one of the account'], ...(g.entity >= 0 ? [[String(g.entity), g.entityName || 'Number ' + g.entity]] : [])]);
  const name = text(g.link, { placeholder: 'https://glpi.example.com' }), dns = check('Add this name to the DNS server of this server', !!g.linkDns);
  const ownName = g.service ? null : [field('Name for people', name, 'The address with GLPI\'s name. Links, and the QR codes on asset labels, use it. Labels leave out a port. Leave it empty if the address above has the name already.'),
    field('', dns, 'For a name that no other DNS server knows. Everybody on the client network then finds GLPI by it. The address above has to be GLPI\'s IP address.')];
  const out = h('div', { role: 'status' });
  const body = () => ({ address: address.value.trim(), user: user.value.trim(), password: pass.value, appToken: token.value, caCert: ca.value, fingerprint, allowHttp, url, link: name.value.trim(), linkDns: dns.input.checked,
    entity: Number(entity.value), entityName: entity.value === '-1' ? '' : entity.selectedOptions[0].textContent });
  const say = (cls, ...kids) => { out.replaceChildren(h('div', { class: 'note ' + cls }, h('span', {}, kids[0]), kids.slice(1))); out.scrollIntoView({ block: 'nearest' }); };
  const test = async () => {
    say('', 'Connecting to GLPI...');
    try {
      const r = await api('POST', '/glpi/test', body());
      if (r.problem === 'certificate') {
        say('warn', [h('div', {}, sentence(r.text)), h('div', {}, 'Paste the certificate of your CA above, or accept exactly this certificate. Its SHA-256 fingerprint is:'), h('div', { class: 'mono' }, r.fingerprint)],
          button('Accept this certificate', () => { fingerprint = r.fingerprint; test(); }));
      } else if (r.problem === 'plain') {
        say('warn', sentence(r.text), button('Connect without encryption', () => { allowHttp = true; test(); }));
      } else {
        entities = r.entities; url = r.url;
        const was = entity.value;
        entity.replaceChildren(h('option', { value: '-1' }, 'The first one of the account'), ...entities.map(e => h('option', { value: e.id }, e.name)));
        entity.value = was;
        if (entity.selectedIndex < 0) entity.value = '-1';
        const notes = [r.unknown && `The name ${r.unknown} is not known to the DNS server. Tick the box to add it.`, r.other && `GLPI itself uses the address ${r.other}. In GLPI, under Setup > General, set "URL of the application" to ${r.shown}, so that the QR codes and emails of GLPI have the same one.`, r.lost && portNote(r.lost, r.shown)].filter(Boolean);
        say(notes.length ? 'warn' : '', [h('div', {}, `Connected. The GLPI account can use ${plural(entities.length, 'entity', 'entities')}.`), notes.map(n => h('div', {}, n))]);
        return true;
      }
    } catch (e) { say('bad', sentence(e.message)); }
    return false;
  };
  address.addEventListener('input', () => { fingerprint = ''; allowHttp = false; url = ''; });
  const f = form([
    field('Address', address, 'The address you open in the browser to use GLPI.'), field('User', user, 'A GLPI account that may add computers, network devices and their parts.'), field('Password', pass), ownName,
    field('Application token', token, 'Only needed when the API client in GLPI has one. Leave it empty otherwise.'),
    field('CA certificate', ca, 'Optional. For a GLPI server whose certificate comes from your own certificate authority, in PEM format.'),
    field('Entity', entity, 'Where new entries go. Test the connection to see the list.'),
    h('p', { class: 'hint' }, 'In GLPI, the REST API must be on, with "Enable login with credentials". Both are under Setup > General > API.'), out], async () => {
    await api('PUT', '/glpi', body());
    d.close(); toast('GLPI settings saved'); refresh();
  }, 'Save', [button('Test connection', async e => { const b = e.currentTarget; b.disabled = true; await test(); b.disabled = false; }), h('span', { class: 'sp' }), button('Cancel', () => d.close())]);
  const d = modal('GLPI server', f);
}

function settingsPanel(g, latest, refresh) {
  if (!g) {
    return panel('GLPI server', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'This server can add your machines, network devices and patch panels to GLPI. Nothing is sent by itself, only when you press Send.')), button('Set up GLPI', () => editSettings(null, refresh), 'primary'));
  }
  return panel('GLPI server', h('div', { class: 'in' }, list([['Address', g.url ? link(g.url, g.address) : g.address], g.link && ['Name', [link(g.link, g.link), g.linkDns ? ' (in our DNS server)' : '']], ['User', g.user], ['Entity', g.entity < 0 ? 'The first one of the account' : g.entityName || g.entity],
    ['Encryption', g.allowHttp ? 'None, the password can be read on the network' : g.fingerprint ? 'Yes, with one accepted certificate' : g.caCert ? 'Yes, checked with your CA certificate' : 'Yes']])),
  button('Test connection', async e => {
    const b = e.currentTarget;
    b.disabled = true;
    try {
      const { hasPassword, hasAppToken, ...s } = latest(), r = await api('POST', '/glpi/test', { ...s, appToken: hasAppToken ? KEEP : '' });
      if (r.problem) toast(r.text, true); else if (r.unknown) toast(`GLPI answers, but the name ${r.unknown} is not known to the DNS server`, true); else if (r.lost) toast(`GLPI answers, but the address on the labels, ${r.lost}, does not lead to it. Change shows what is missing`, true); else toast('GLPI answers and accepts the account');
    } catch (x) { toast(x.message, true); }
    b.disabled = false;
  }, '', { 'data-k': 'glpi-test' }), button('Change', () => editSettings(latest(), refresh)), button('Remove', async () => {
    if (!await confirmBox('Remove the GLPI server', 'The address and the account are deleted from this server. Nothing changes in GLPI.', 'Remove', true)) return;
    try { await api('DELETE', '/glpi'); refresh(); } catch (e) { toast(e.message, true); }
  }, 'danger'));
}

// ---- preview of clients ----

// A VM or container is sent like a client. query tells it apart from its client.
export const vmMachine = (c, v) => ({ key: `${c.id}/vm/${v.id}`, api: '/clients/' + c.id, query: '?vm=' + encodeURIComponent(v.id), title: `${v.name} on ${nameIn(c)}`, guest: 'VM', kind: 'Virtual machine' });
export const ctMachine = (c, x) => ({ key: `${c.id}/ct/${x.id}`, api: '/clients/' + c.id, query: '?ct=' + encodeURIComponent(x.id), title: `${x.name} on ${c.name}`, guest: 'container', kind: 'Linux container' });
const titleOf = c => c.title || `${c.id} (${c.name})`, apiOf = (c, what) => `${c.api || '/clients/' + c.id}/${what}${c.query || ''}`;
const details = (title, body) => h('details', {}, h('summary', {}, title), body);
const rows = l => l.map(r => h('tr', {}, r.map(x => h('td', {}, x))));
const winName = w => [w.product, w.release].filter(Boolean).join(' ') + (w.hostname ? ` (${w.hostname})` : '');

function recordView(r, w, c) {
  const size = d => d.mib ? mib(d.mib) : 'size unknown';
  const x = r.hardware, system = w?.linux || c.guest === 'container' ? 'Linux' : c.guest && !w ? 'System' : 'Windows', drive = d => [d.bus, d.kind].filter(Boolean).join(' ');
  const sum = x.memory.reduce((n, m) => n + m.mib, 0);
  const parts = [...x.cpus.map(p => ['Processor', p.name, c.guest ? plural(p.cores, 'core') : `${p.cores} cores, ${p.threads} threads`, '']), ...x.memory.map(m => ['Memory', [m.vendor, m.part].filter(Boolean).join(' ') || m.type, `${mib(m.mib)} ${m.type}${m.mts ? `, ${m.mts} MT/s` : ''}`, m.serial]),
    ...x.disks.map(d => ['Drive', d.model, [size(d), drive(d), d.place].filter(Boolean).join(', '), d.serial]), x.board.model && ['Mainboard', x.board.model, x.board.vendor, x.board.serial], x.bios.version && ['Firmware', x.bios.version, `${x.bios.vendor} ${x.bios.date}`, ''],
    ...[['Graphics', x.gpus], ['Sound', x.sound], ['Network card', x.netCards], ['Controller', x.controllers]].flatMap(([k, l]) => l.map(c => [k, c.name, c.vendor, c.mac || '']))].filter(Boolean);
  return [
    list([['Machine', `${x.manufacturer} ${x.model}`.trim() || 'Unknown'], c.guest ? ['Type', c.kind] : ['Serial number', x.serial || 'None'], c.guest && ['UUID', h('span', { class: 'mono' }, x.uuid)], ['Processor', x.cpus.map(p => p.name).join(', ')], ['Memory', sum ? mib(sum) : c.guest ? 'No limit' : 'Unknown'],
      ['Drives', x.disks.length ? x.disks.map(d => h('div', {}, d.place?.endsWith(size(d)) ? d.place : `${d.place || d.model}, ${size(d)}`)) : 'None'], !c.hardwareOnly && [system, w ? winName(w) : r.drivesRead ? 'None found' : 'Not read'], w && ['Software', plural(w.software.length, w.linux ? 'package' : 'program')]]),
    details('All hardware', table(['Kind', 'Name', 'Details', 'Serial number'], rows(parts), 'Nothing found')),
    x.ports.length ? details('Network ports', table(['Name', 'MAC address', 'Addresses'], rows(x.ports.map(p => [p.name, p.mac, p.ips.join(', ')])))) : null,
    r.volumes.length ? details('Volumes', table(['Partition', 'Use', 'Label', 'File system', 'Size', 'Free'], rows(r.volumes.map(v => [v.path, v.role, v.label, v.fsType, mib(v.mib), v.freeMib ? mib(v.freeMib) : ''])))) : null,
    w?.software.length ? details('Software', table(['Name', 'Version', 'Publisher'], rows(w.software.map(s => [s.name, s.version, s.publisher])))) : null];
}

// clientCard reads one machine and shows what would be sent. c.api is where it
// is found, for a client by its number.
function clientCard(c, changed, state, wantLabel) {
  const body = h('div'), el = panel(titleOf(c), h('div', { class: 'in' }, body));
  const card = { el, state: 'reading', send: null };
  const set = state => { card.state = state; changed(); };
  const read = async key => {
    set('reading');
    body.replaceChildren(h('p', { class: 'muted' }, c.hardwareOnly ? 'Reading the hardware...' : c.guest ? `Reading the ${c.guest}. Looking into its disks takes up to a few minutes on slow drives...` : 'Reading the hardware and Windows. This takes up to a few minutes on slow drives...'));
    try { ready(await api('POST', apiOf(c, 'record'), { key: key || '' })); }
    catch (e) { body.replaceChildren(h('p', { class: 'err' }, sentence(e.message)), button('Try again', () => read(key))); set('failed'); }
  };
  const ready = ({ id, record: r, match, host, name: usual }) => {
    const locked = r.volumes.filter(v => v.locked && !v.suspended), info = h('div');
    const what = select(match ? 'update' : 'add', match ? [['update', 'Update this computer in GLPI'], ['skip', 'Skip it']] : [['add', 'Add it to GLPI'], ['skip', 'Skip it']]);
    const win = select('0', [...r.windows.map((w, i) => [i, w.volume ? `${winName(w)} on ${w.volume}` : winName(w)]), ['-1', 'None, send the hardware only']]);
    const name = text(''), key = h('select'), prune = check('Also remove parts, volumes and software from GLPI that the computer no longer has', false);
    const tick = c.guest ? null : labelTick(state, !match, wantLabel);
    const keyRow = field('Product key', key), pick = () => r.windows[Number(win.value)];
    const winRow = field(r.windows.some(w => w.linux) ? 'Linux' : 'Windows', win), nameRow = field('Name', name), pruneRow = field('Old entries', prune);
    const fill = () => {
      const w = pick(), keys = w?.keys || [];
      name.value = w?.hostname || match?.name || usual || c.name;
      key.replaceChildren(...keys.map(k => h('option', { value: k.key }, `${k.key}, ${k.source}${k.generic ? ' (generic key of this edition)' : ''}`)), h('option', { value: '' }, 'None'));
      info.replaceChildren(...recordView(r, w, c).filter(Boolean));
      sync();
    };
    const sync = () => {
      const on = what.value !== 'skip';
      for (const x of [nameRow, info, tick].filter(Boolean)) show(x, on);
      show(winRow, on && r.windows.length); show(keyRow, on && pick()?.keys.length); show(pruneRow, what.value === 'update');
      set(on ? 'ready' : 'skipped');
    };
    win.addEventListener('change', fill); what.addEventListener('change', sync);
    const bl = text('', { class: 'mono', placeholder: '48 digits' });
    body.replaceChildren(h('form', { onsubmit: e => e.preventDefault() },
      match ? h('div', { class: 'note' }, h('span', {}, 'GLPI already has this computer, found by its ', match.by, ': ', link(match.url, match.name || 'without a name'))) : null,
      c.guest ? h('p', { class: 'hint', style: 'margin-top:0' }, host ? ['It is also listed in the tab "Virtualization" of its client in GLPI, ', link(host.url, host.name || 'without a name'), '.']
        : c.along ? 'Its client is sent along, and lists this in its tab "Virtualization" in GLPI.' : 'Its client is not in GLPI yet. Send that one too, and this is listed in its tab "Virtualization".') : null,
      r.notes.map(n => h('div', { class: 'note warn' }, h('span', {}, n))),
      locked.length ? h('div', { class: 'note warn' }, h('span', {}, `${locked.map(v => v.path).join(' and ')} ${locked.length > 1 ? 'are' : 'is'} locked with BitLocker, so Windows was not read from there. The recovery key only unlocks the drive for reading. It is not saved and not sent to GLPI. ${c.guest ? '' : 'To use it every time, save it on the client\'s Hardware page.'}`,
        locked.some(v => v.keyIds?.length) ? h('div', {}, 'Key ID: ', h('span', { class: 'mono' }, locked.flatMap(v => v.keyIds || []).join(', ').toUpperCase())) : null,
        h('div', { class: 'line', style: 'margin:8px 0 0' }, bl, button('Unlock and read again', () => { if (bl.value.trim()) read(bl.value.trim()); })))) : null,
      field('What to do', what), nameRow, winRow, keyRow, pruneRow, tick, info));
    bl.setAttribute('aria-label', 'BitLocker recovery key');
    fill();
    card.send = () => api('POST', apiOf(c, 'glpi'), { record: id, name: name.value, windows: Number(win.value), key: pick() ? key.value : '', old: match?.id || 0, prune: !!match && prune.input.checked, label: !!tick?.input.checked });
    card.failed = e => { body.prepend(h('p', { class: 'err' }, sentence(e.message))); };
  };
  read();
  return card;
}

// sendClients previews one or more clients and sends them.
// label ticks the label.
export function sendClients(clients, state, refresh, label) {
  if (!state.glpi.settings) { toast('Set up the GLPI server first', true); location.hash = 'server/glpi'; return; }
  let cards = [];
  const go = button('Send to GLPI', async () => {
    go.disabled = true;
    const sent = [];
    for (const c of cards.filter(x => x.state === 'ready')) {
      try { await c.send(); sent.push(c); } catch (e) { c.failed(e); }
    }
    for (const c of sent) c.el.remove();
    cards = cards.filter(c => !sent.includes(c));
    if (sent.length) toast(`Sending ${plural(sent.length, 'computer')} to GLPI`);
    if (!cards.some(c => c.state === 'ready')) { d.close(); location.hash = 'server/glpi'; }
    refresh(); changed();
  }, 'primary', { disabled: true });
  const changed = () => {
    const n = cards.filter(c => c.state === 'ready').length;
    go.disabled = !n || cards.some(c => c.state === 'reading');
    go.textContent = n > 1 ? `Send ${n} computers to GLPI` : 'Send to GLPI';
  };
  const box = h('div');
  const d = wide(modal(clients.length > 1 ? `Send ${plural(clients.length, 'machine')} to GLPI` : `Send ${titleOf(clients[0])} to GLPI`, [box, h('div', { class: 'actions' }, button('Cancel', () => d.close()), go)]));
  cards = clients.map(c => clientCard({ ...c, along: !!c.guest && clients.some(x => !x.guest && apiOf(x, '') === `${c.api}/`) }, changed, state, label));
  box.replaceChildren(...cards.map(c => c.el));
}

// sendServer does the same for this server's own machine.
export const sendServer = (state, refresh, label) => sendClients([{ api: '/server', title: 'this server', name: 'orchestration-server', hardwareOnly: true }], state, refresh, label);

// ---- network devices ----

// editDevice also serves the network map, which does something else with a new device.
export function editDevice(x, ready, refresh, added, label) {
  const isNew = !x;
  x = x || { address: '', port: 161, version: '2c' };
  const address = text(x.address, { required: true, placeholder: '10.77.0.20' }), port = number(x.port, { min: 1, max: 65535 });
  const version = select(x.version, [['2c', 'SNMP v2c'], ['3', 'SNMP v3'], ['1', 'SNMP v1 (old devices)']]), community = secret(x.hasCommunity), user = text(x.user);
  const auth = select(x.authProto || (isNew ? 'SHA' : ''), [['', 'None'], ...['SHA', 'SHA-256', 'SHA-512', 'MD5'].map(p => [p, p])]), authKey = secret(x.hasAuthKey);
  const priv = select(x.privProto || (isNew ? 'AES-128' : ''), [['', 'None'], ...['AES-128', 'AES-256', 'AES-256 (Blumenthal)', 'DES'].map(p => [p, p])]), privKey = secret(x.hasPrivKey);
  const r = { community: field('Community', community, 'Read access is enough. Many devices use "public".'), user: field('User', user), auth: field('Authentication', auth), authKey: field('Authentication password', authKey), priv: field('Encryption', priv), privKey: field('Encryption password', privKey) };
  const sync = () => {
    const v3 = version.value === '3';
    show(r.community, !v3); show(r.user, v3); show(r.auth, v3); show(r.authKey, v3 && auth.value); show(r.priv, v3 && auth.value); show(r.privKey, v3 && auth.value && priv.value);
  };
  for (const s of [version, auth, priv]) s.addEventListener('change', sync);
  sync();
  const d = modal(isNew ? 'Add network device' : 'Edit network device', form([field('Address', address, 'This server must be able to reach it.'), field('Port', port), field('Version', version), ...Object.values(r)], async () => {
    const v3 = version.value === '3', body = { address: address.value.trim(), port: Number(port.value), version: version.value };
    if (v3) Object.assign(body, { user: user.value, authProto: auth.value, authKey: authKey.value, privProto: auth.value && priv.value, privKey: privKey.value });
    else body.community = community.value;
    const saved = await api(isNew ? 'POST' : 'PUT', '/net-devices' + (isNew ? '' : '/' + x.id), body);
    d.close(); toast('Network device saved'); refresh();
    if (isNew && added) added(saved.id);
    else if (isNew) scanDevice({ ...x, ...body, id: saved.id }, ready, refresh, label);
  }, isNew ? (added ? 'Add to the map' : 'Add and scan') : 'Save', [button('Cancel', () => d.close())]));
}

const speedText = m => !m ? '' : m >= 1000 ? `${m / 1000} Gb/s` : `${m} Mb/s`;
const roles = { ethernet: 'Ethernet', fibrechannel: 'Fibre Channel', wifi: 'Wi-Fi', lag: 'Aggregate', virtual: 'Virtual', loopback: 'Loopback' };
function vlanText(v) {
  const of = tagged => Object.keys(v || {}).filter(n => v[n] === tagged).join(', ');
  return [of(false), of(true) && 'tagged ' + of(true)].filter(Boolean).join('; ');
}

function scanDevice(x, ready, refresh, label) {
  const box = h('div');
  const d = wide(modal(`Scan ${x.name || x.address}`, box));
  const wait = t => box.replaceChildren(h('p', { class: 'muted', role: 'status' }, t));
  const failed = (e, again) => box.replaceChildren(h('p', { class: 'err', role: 'alert' }, sentence(e.message)), h('div', { class: 'actions' }, button('Close', () => d.close()), button('Try again', again, 'primary')));
  const scan = async () => {
    wait('Reading the ports, sockets and VLANs. A large device takes a minute or two...');
    try { draw(await api('POST', `/net-devices/${x.id}/scan`)); refresh(); } catch (e) { failed(e, scan); }
  };
  const lookup = async (id, model) => {
    wait('Looking up the sockets...');
    try { x.as = model; draw(await api('POST', `/net-devices/${x.id}/lookup`, { scan: id, model })); } catch (e) { failed(e, () => lookup(id, model)); }
  };
  const draw = ({ id, device: v, match }) => {
    const what = select(match ? 'update' : 'add', match ? [['update', 'Update this device in GLPI']] : [['add', 'Add it to GLPI']]);
    const kind = suggest(x.kind || (v.bridge ? 'Switch' : 'Router'), ['Switch', 'Router', 'Firewall', 'Access point', 'Storage']);
    const model = suggest(x.as || v.model, v.suggested || []), physical = v.ports.filter(p => (p.role === 'ethernet' || p.role === 'fibrechannel') && p.lane <= 1), known = physical.filter(p => p.socket).length;
    const names = Object.entries(v.vlans || {}), tick = ready && label ? label(!match) : null;
    box.replaceChildren(h('form', { onsubmit: e => e.preventDefault() },
      match ? h('div', { class: 'note' }, h('span', {}, 'GLPI already has this device, found by its ', match.by, ': ', link(match.url, match.name || 'without a name'))) : null,
      (v.notes || []).map(n => h('div', { class: 'note warn' }, h('span', {}, n))),
      list([['Name', v.name || 'None'], ['Model', `${v.manufacturer} ${v.model}`.trim() || 'Unknown'], ['Serial number', v.serial || 'None'], ['Software', v.software || 'Unknown'], v.location && ['Location', v.location],
        ['Ports', `${plural(physical.length, 'socket')}, type known for ${known}`], ['VLANs', names.length ? names.map(([n, l]) => l && l !== n ? `${n} (${l})` : n).join(', ') : 'None found']]),
      h('div', { style: 'height:14px' }),
      field('Sockets like', h('div', {}, h('div', { class: 'line', style: 'margin:0' }, h('div', { style: 'flex:3 1 200px' }, model.box), button('Look up', () => lookup(id, model.input.value.trim()))),
        h('div', { class: 'hint' }, v.reference?.length ? 'The socket types come from the NetBox device type library.' : 'This model was not found in the NetBox device type library.', v.suggested?.length ? ` Similar models: ${v.suggested.slice(0, 8).join(', ')}.` : ''))),
      field('Type in GLPI', kind.box), match ? field('What to do', what) : null, tick),
    details('All ports', table(['Port', 'Description', 'Type', 'Socket', 'Speed', 'State', 'VLANs', 'MAC address'], rows(v.ports.map(p => [p.name, p.alias, roles[p.role], p.socket, speedText(p.mbit), p.admin !== 1 ? 'Off' : p.oper === 1 ? 'Up' : 'Down', vlanText(p.vlans), p.mac])), 'No ports')),
    h('div', { class: 'actions' }, button('Close', () => d.close()), button('Scan again', scan), button(match ? 'Update in GLPI' : 'Send to GLPI', async e => {
      const b = e.currentTarget;
      b.disabled = true;
      try { await api('POST', `/net-devices/${x.id}/send`, { scan: id, kind: kind.input.value, old: match?.id || 0, label: !!tick?.input.checked }); d.close(); toast('Sending the device to GLPI'); refresh(); } catch (y) { toast(y.message, true); b.disabled = false; }
    }, 'primary', { disabled: !ready, title: ready ? null : 'Set up the GLPI server first' })));
  };
  scan();
}

// ---- patch panels ----

function addPanel(refresh) {
  const units = number(1, { min: 1, max: 20 }), ports = number(24, { min: 1, max: 1000 }), kind = select('RJ45 keystone', [['RJ45 keystone', 'RJ45 keystone'], ['RJ45 punch down', 'RJ45 punch down']]), name = text('');
  const auto = () => `Patch panel ${units.value}U ${ports.value}-port ${kind.value}`;
  let own = false;
  const fill = () => { if (!own) name.value = auto(); };
  name.addEventListener('input', () => { own = name.value !== '' && name.value !== auto(); });
  for (const x of [units, ports, kind]) x.addEventListener('input', fill);
  fill();
  const d = modal('Add patch panel template', form([field('Rack units', units), field('Ports', ports), field('Port type', kind), field('Name', name, 'In GLPI, choose this template when you add a panel. Every port has a front and a rear socket.')], async () => {
    await api('POST', '/glpi/panel', { units: Number(units.value), ports: Number(ports.value), kind: kind.value, name: name.value });
    d.close(); toast('Adding the template to GLPI'); refresh();
  }, 'Add template', [button('Cancel', () => d.close())]));
}

// ---- the page ----

const taskState = { waiting: 'Waiting', running: 'Running', passed: 'Done', failed: 'Failed' };
const taskDot = { running: 'pause', passed: 'run', failed: 'err' };

function tasksPanel(tasks) {
  if (!tasks.length) return null;
  return panel('Transfers', table(['Transfer', 'Started', 'State', ''], [...tasks].reverse().map(t => h('tr', {}, h('td', {}, t.what), h('td', {}, when(t.at)),
    h('td', {}, t.state === 'running' ? meter(t.step || 'Starting', `${Math.floor(t.percent)}%`, t.percent / 100) : h('span', { class: 'st ' + (t.state === 'failed' ? 'fail' : '') }, h('span', { class: 'dot ' + (taskDot[t.state] || '') }), t.error ? sentence(t.error) : t.problems.length ? 'Done, with remarks' : taskState[t.state]),
      t.problems.length ? h('ul', { class: 'hint', style: 'margin:4px 0 0;padding-left:18px' }, t.problems.map(p => h('li', {}, sentence(p)))) : null),
    h('td', {}, t.url ? link(t.url, 'Open in GLPI') : '')))));
}

export const glpiPage = {
  open(el, { refresh, swap }) {
    const picked = new Set();
    let now = null; // the handlers below can be older than the last update
    const settings = () => now.glpi.settings, device = id => now.glpi.devices.find(x => x.id === id);
    const clientsOf = l => l.filter(x => !x.guest).map(x => x.id), tick = want => isNew => labelTick(now, isNew, want);
    return {
      update(s) {
        const g = s.glpi, set = !!g.settings;
        now = s;
        // A client comes before its VMs and containers, so that GLPI can connect them.
        const machines = x => machinesOf(x).filter(c => c.online).flatMap(c => [...(isHost(c) ? [] : [{ ...c, key: String(c.id) }]), ...c.vms.map(v => vmMachine(c, v)), ...c.containers.map(y => ctMachine(c, y))]);
        const online = machines(s), chosen = () => machines(now).filter(x => picked.has(x.key));
        for (const k of [...picked]) if (!online.some(x => x.key === k)) picked.delete(k);
        const send = button('Preview and send', () => { sendClients(chosen(), now, refresh); picked.clear(); redraw(); }, 'primary', { disabled: !set || !picked.size, 'data-k': 'glpi-send' });
        const redraw = () => { send.disabled = !set || !picked.size; label.disabled = !!s.labels.problem || !clientsOf(chosen()).length; all.checked = online.length > 0 && picked.size === online.length; for (const b of el.querySelectorAll('input[data-c]')) b.checked = picked.has(b.dataset.c); };
        const label = labelButton(s, () => printLabels({ clients: clientsOf(chosen()) }, l => sendClients(chosen().filter(x => !x.guest && l.some(y => y.client === x.id)), now, refresh, true)), { disabled: !clientsOf(chosen()).length, 'data-k': 'glpi-label', title: 'For the ticked clients. VMs and containers get no label' }, 'Print labels');
        const all = h('input', { type: 'checkbox', 'data-k': 'glpi-all', checked: online.length > 0 && picked.size === online.length, disabled: !online.length, onchange: () => { for (const x of online) all.checked ? picked.add(x.key) : picked.delete(x.key); redraw(); } });
        const row = (c, key, label, name, machine, serial, state) => h('tr', {},
          h('td', { style: 'width:1%' }, h('input', { type: 'checkbox', 'data-c': key, 'aria-label': `Choose ${label}`, checked: picked.has(key), disabled: !c.online, onchange: e => { e.target.checked ? picked.add(key) : picked.delete(key); redraw(); } })),
          h('td', {}, name), h('td', {}, machine), h('td', { class: 'mono' }, serial), h('td', {}, state));
        const guest = (c, m, name, to, on) => row(c, m.key, m.title, h('a', { href: '#' + to, style: 'padding-left:22px' }, name), m.kind, '', !c.online ? 'Offline' : on ? 'Running' : 'Stopped');
        swap(el, settingsPanel(g.settings, settings, refresh), tasksPanel(g.tasks),
          panel('Clients, VMs and containers', table(['', 'Name', 'Machine', 'Serial number', 'State'], machinesOf(s).flatMap(c => [
            isHost(c) ? c.vms.length ? h('tr', {}, h('td', {}), h('td', { colspan: 4, class: 'muted' }, 'This server. It is sent from its own Summary page')) : null : row(c, String(c.id), c.name, `${c.id} (${c.name})`, c.inventory ? `${c.inventory.vendor} ${c.inventory.product}` : '', c.inventory?.serial || '',
              !c.online ? 'Offline' : c.mode === 'storage' ? 'iSCSI storage, only the hardware can be read' : runningVMs(c).length ? 'VM running, only the hardware can be read' : 'Ready'),
            ...c.vms.map(v => guest(c, vmMachine(c, v), v.name, `client/${c.id}/vm/${v.id || 'first'}/summary`, runningVM(c, v.id))),
            ...c.containers.map(x => guest(c, ctMachine(c, x), x.name, `client/${c.id}/containers/${x.id}/summary`, ctRunning(c).some(y => y.id === x.id)))]), 'No clients yet.'),
          h('label', { class: 'check', style: 'padding:0' }, all, h('span', {}, 'All')), label, send),
          panel('Network devices', table(['Address', 'Name', 'Model', 'Last scan', 'Last sent', ''], g.devices.map(x => h('tr', {}, h('td', { class: 'mono' }, x.address), h('td', {}, x.name), h('td', {}, x.model), h('td', {}, x.scanAt ? when(x.scanAt) : 'Never'), h('td', {}, x.sentAt ? when(x.sentAt) : 'Never'),
            h('td', {}, h('div', { class: 'actions tight', style: 'flex-wrap:wrap' }, button('Scan', () => scanDevice({ ...device(x.id) }, !!settings(), refresh, tick()), 'primary'), labelButton(s, () => printLabels({ devices: [x.id] }, () => scanDevice({ ...device(x.id) }, !!settings(), refresh, tick(true))), { disabled: !x.scanAt, title: x.scanAt ? null : 'Scan the device first', 'data-k': 'label-' + x.id }),
              pictureButton(s, () => takePictures({ device: x.id }, () => scanDevice({ ...device(x.id) }, !!settings(), refresh, tick())), { disabled: !x.scanAt, title: x.scanAt ? null : 'Scan the device first', 'data-k': 'picture-' + x.id }), button('Edit', () => editDevice(device(x.id), !!settings(), refresh)), button('Remove', async () => {
              if (!await confirmBox('Remove network device', `${x.name || x.address} is removed from this list. Nothing changes on the device or in GLPI.`, 'Remove', true)) return;
              try { await api('DELETE', '/net-devices/' + x.id); refresh(); } catch (e) { toast(e.message, true); }
            }, 'danger'))))), 'No network devices yet. Add a switch, router or access point that answers SNMP.'), button('Add network device', () => editDevice(null, !!settings(), refresh, null, tick()))),
          panel('Patch panels', h('div', { class: 'in muted' }, 'Adds a template to GLPI, with a front and a rear socket for every port.'), button('Add patch panel template', () => addPanel(refresh), '', { disabled: !set })),
          panel('Pictures', h('div', { class: 'in muted' }, 'Take picture is on the page of each client, of this server and of each network device. Pictures go to the asset in GLPI, without the place where they were taken. This button also puts a link "Take picture" on the computers, network devices and other assets in GLPI, under Links. Whoever scans an asset label with a phone gets there.'), button('Add the link to GLPI', pictureLinks, '', { disabled: !set, 'data-k': 'picture-links' })));
      },
    };
  },
};
