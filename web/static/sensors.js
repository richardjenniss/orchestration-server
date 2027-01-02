// The pages "Sensors" and "Rooms": doors, motion, buttons and badges, what follows from them, and who is where.
import { me, h, api, toast, sentence, when, button, panel, table, field, text, number, select, check, form, modal, confirmBox } from './ui.js';
import { targetPicker } from './groups.js';

const kinds = [['door', 'Door'], ['window', 'Window'], ['motion', 'Motion'], ['presence', 'Presence (also of somebody who sits still)'], ['button', 'Button'], ['badge', 'Reader for badges'], ['measure', 'Only measured values']];
const kindName = { door: 'Door', window: 'Window', motion: 'Motion', presence: 'Presence', button: 'Button', badge: 'Badge reader', measure: 'Measured values' };
const modes = { reader: 'It types the number of a card, like a keyboard', button: 'Each key is a button, like a keyboard or foot switch', serial: 'It sends lines of text at a serial port', pins: 'A switch is connected to the pins of a serial adapter (DTR to CTS or DSR)' };
const fits = { reader: ['badge'], button: ['button'], serial: ['badge', 'button', 'door', 'window', 'motion', 'presence'], pins: ['door', 'window', 'motion', 'presence', 'button'] };
const bauds = [1200, 2400, 4800, 9600, 19200, 38400, 57600, 115200, 230400];
const words = { door: ['Open', 'Closed'], window: ['Open', 'Closed'], motion: ['Motion', 'No motion'], presence: ['Somebody is there', 'Nobody'] };
const starts = { door: [['on', 'It opens'], ['stay', 'It stays open'], ['off', 'It closes']], window: [['on', 'It opens'], ['stay', 'It stays open'], ['off', 'It closes']], motion: [['on', 'Motion begins'], ['stay', 'Motion goes on'], ['off', 'Motion ends']],
  presence: [['on', 'Somebody is there'], ['stay', 'Somebody stays'], ['off', 'Nobody is there any more']], button: [['press', 'It is pressed']], badge: [['unknown', 'An unknown badge is read'], ['badge', 'A known badge is read']], measure: [] };
const dayNames = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'], week = [1, 2, 3, 4, 5, 6, 0];
const machine = (s, id) => id === 0 ? 'the server' : s.clients.find(c => c.id === id)?.name || 'a deleted client';
const sameUSB = (a, b) => a.from === b.from && a.kind === b.kind && (a.serial || '') === (b.serial || '') && (!!a.serial || a.port === b.port);
const roomName = (v, id) => v.rooms.find(r => r.id === id)?.name || '';
const try2 = async (f, done) => { try { await f(); toast(done); } catch (e) { toast(e.message, true); } };

// poll asks the server for a page's own data every 2 seconds, and draws when the first answer is there.
function poll(path, draw) {
  let closed = false, timer, s = null, v = null, error = '';
  const show = () => { if (s && !closed && (v || error)) draw(s, v, error); };
  const load = async () => {
    clearTimeout(timer);
    try { v = await path(); error = ''; } catch (e) { error = e.message; }
    if (closed) return;
    show(); timer = setTimeout(load, 2000);
  };
  load();
  return { load, page: { update(x) { s = x; show(); }, close() { closed = true; clearTimeout(timer); } } };
}

// ---- what happens ----

const startText = (kind, r) => { const w = starts[kind]?.find(x => x[0] === r.when)?.[1] || ''; return r.when === 'stay' ? `${w} for ${r.after} min` : w; };
function ruleText(kind, r) {
  const does = [r.notice && 'notice', r.ticket && 'GLPI ticket', r.wake && 'turn on PCs', r.sound && 'sound', r.topic && 'MQTT message'].filter(Boolean).join(', ');
  const only = [r.from && `${r.from} to ${r.to}`, r.days?.length && week.filter(d => r.days.includes(d)).map(d => dayNames[d]).join(', '), r.alone && 'while nobody with a badge or tag is there'].filter(Boolean).join(', ');
  return `${startText(kind, r)}: ${does}${only ? ` (${only})` : ''}`;
}

// ruleEditor edits one rule of a sensor. get throws nothing, the server checks.
function ruleEditor(s, kind, r, remove) {
  const on = select(r.when, starts[kind]), after = number(r.after || 10, { min: 1, max: 1440 });
  const some = check('Only at certain times', !!r.from || !!r.days?.length), from = h('input', { type: 'time', value: r.from || '', 'aria-label': 'From' }), to = h('input', { type: 'time', value: r.to || '', 'aria-label': 'To' });
  const days = week.map(d => { const c = check(dayNames[d], !r.days?.length || r.days.includes(d)); c.day0 = d; return c; });
  const alone = check('Only while nobody with a badge or tag is in the room', r.alone), pause = number(r.pause ?? 1, { min: 0, max: 1440 });
  const notice = check('Send a notice', r.notice), ticket = check('Open a ticket in GLPI', r.ticket, { disabled: !s.glpi?.settings && !r.ticket });
  const wake = check('Turn on PCs', !!r.wake), sound = check('Play a sound on clients', !!r.sound), mq = check('Send an MQTT message', !!r.topic);
  const wakes = targetPicker(s, r.wake || {}), sounds = targetPicker(s, r.sound || {}), topic = text(r.topic, { maxlength: 200, placeholder: 'home/bell/ring' }), msg = text(r.text, { maxlength: 1000, placeholder: 'on' });
  const more = (c, ...rows) => { const b = h('div', { class: 'below' }, rows), show = () => { b.hidden = !c.input.checked; }; c.input.addEventListener('change', show); show(); return b; };
  const stay = field('For how many minutes', after), showStay = () => { stay.hidden = on.value !== 'stay'; };
  on.addEventListener('change', showStay); showStay();
  const el = h('fieldset', { class: 'rule' }, field('When', on), stay,
    field('What happens', h('div', {}, notice, h('div', { class: 'hint' }, 'Who gets it, and how, is under ', h('a', { href: '#server/mail' }, 'Settings, Notifications'), '.'),
      ticket, s.glpi?.settings ? null : h('div', { class: 'hint' }, 'GLPI is not set up.'), wake, more(wake, wakes.el), sound, more(sound, sounds.el, h('div', { class: 'hint' }, 'Two tones, from the sound card of a client that runs our hypervisor.')), mq, more(mq, field('Topic', topic), field('Message', msg)))),
    field('Limits', h('div', {}, some, more(some, h('div', { class: 'actions tight' }, from, ' to ', to), h('div', { class: 'hint' }, 'Empty for the whole day. It can go over midnight.'), h('div', { class: 'chips' }, days)), alone)),
    field('Pause in minutes', pause, 'After it has worked, this rule waits so long before it works again.'),
    h('div', { class: 'actions' }, button('Remove this', remove, 'danger')));
  return { el, get: () => ({ id: r.id || '', when: on.value, after: on.value === 'stay' ? Number(after.value) : 0, from: some.input.checked ? from.value : '', to: some.input.checked ? to.value : '', days: some.input.checked && !days.every(d => d.input.checked) ? days.filter(d => d.input.checked).map(d => d.day0) : [],
    alone: alone.input.checked, pause: Number(pause.value), notice: notice.input.checked, ticket: ticket.input.checked, wake: wake.input.checked ? wakes.value : null, sound: sound.input.checked ? sounds.value : null, topic: mq.input.checked ? topic.value : '', text: mq.input.checked ? msg.value : '' }) };
}

// ---- a sensor ----

const sourceText = (s, x) => x.usb ? `USB, ${x.usb.name || 'device'} on ${machine(s, x.usb.from)}` : x.topic ? `MQTT, ${x.topic}` : x.source || `MQTT, ${x.device.replace(/^[a-z]+:/, '')}`;

// editSensor opens the window for a sensor. x without an ID is a new one.
export function editSensor(s, v, x, done) {
  const isNew = !x.id, byHand = !x.usb && !x.device;
  const name = text(x.name, { required: true, maxlength: 60, placeholder: 'Front door' });
  const mode = x.usb && select(x.mode, Object.entries(modes), { class: 'wide' }), baud = select(String(x.baud || 9600), bauds.map(b => [String(b), String(b)]));
  const kindBox = h('div'), roomPick = select(x.room || '', [['', 'None'], ...v.rooms.map(r => [r.id, r.name]), ['+', 'A new room']]), roomNew = text('', { maxlength: 60, placeholder: 'Name of the new room' });
  const topic = text(x.topic, { maxlength: 200, required: byHand, placeholder: 'workshop/door/state' }), path = text(x.field, { maxlength: 200, placeholder: 'contact' });
  const onText = text(x.onText, { maxlength: 200 }), offText = text(x.offText, { maxlength: 200 });
  const invert = check('The other way around', x.invert), tap = select(x.tap || 'toggle', [['toggle', 'Comes in, or leaves when already there'], ['in', 'Comes in'], ['out', 'Leaves']]);
  const silent = number(x.silent ?? 0, { min: 0, max: 1440 });
  let kind, rules = [], drawn = '';
  const rulesBox = h('div'), add = button('Add', () => { rules.push(blank()); drawRules(); });
  const blank = () => ({ when: starts[kind.value][0][0], notice: true, pause: 1, days: [] });
  const drawRules = (list = rules.map(r => r.get ? r.get() : r)) => {
    rules = starts[kind.value].length ? list.map(r => { const e = ruleEditor(s, kind.value, starts[kind.value].some(w => w[0] === r.when) ? r : { ...r, when: starts[kind.value][0][0] }, () => { rules = rules.filter(y => y !== e); drawRules(); }); return e; }) : [];
    rulesBox.replaceChildren(...rules.map(r => r.el), starts[kind.value].length ? add : h('p', { class: 'muted plain' }, 'Limits for measured values are under ', h('a', { href: '#server/values' }, 'Measured values'), '.'));
    drawn = kind.value;
  };
  const rows = { baud: field('Speed (baud)', baud), on: field('Text for on', onText), off: field('Text for off', offText, 'Large and small letters don\'t matter.'), invert: field('State', invert, 'Tick this when open and closed, or motion and no motion, are mixed up.'), tap: field('Somebody with a badge', tap), newRoom: field('New room', roomNew) };
  const drawKinds = () => {
    const ok = mode ? fits[mode.value] : byHand ? kinds.map(k => k[0]).filter(k => k !== 'measure') : kinds.map(k => k[0]), old = kind?.value || x.kind;
    kind = select(ok.includes(old) ? old : ok[0], kinds.filter(k => ok.includes(k[0])), { onchange: show });
    kindBox.replaceChildren(field('Kind', kind));
  };
  const show = () => {
    const two = !!words[kind.value], texts = two && (byHand || mode?.value === 'serial');
    rows.baud.hidden = mode?.value !== 'serial'; rows.on.hidden = rows.off.hidden = !texts; onText.required = texts;
    if (two) { rows.on.querySelector('label').textContent = `Text for "${words[kind.value][0]}"`; rows.off.querySelector('label').textContent = `Text for "${words[kind.value][1]}"`; }
    rows.invert.hidden = !two; rows.tap.hidden = kind.value !== 'badge'; rows.newRoom.hidden = roomPick.value !== '+'; roomNew.required = roomPick.value === '+';
    if (drawn !== kind.value) drawRules();
  };
  drawKinds(); drawRules(x.rules || []);
  mode?.addEventListener('change', () => { drawKinds(); show(); }); roomPick.addEventListener('change', show); show();
  const d = modal(isNew ? 'New sensor' : `Sensor ${x.name}`, form([
    h('p', { class: 'lead' }, byHand ? 'For a device that sends MQTT messages, but does not announce itself.' : sourceText(s, x) + '.', x.usb ? ' As long as it is a sensor, no VM and no other program can use this device.' : ''),
    field('Name', name), mode && field('How it reports', mode), rows.baud, byHand && field('Topic', topic), byHand && field('Field', path, 'Only for messages in JSON. For {"door":{"state":"open"}} it is door.state.'), kindBox, rows.on, rows.off, rows.invert, field('Room', roomPick), rows.newRoom, rows.tap,
    field('Report it as broken after hours', silent, '0 for never. Some devices report only when something happens, others about every hour. A device that says itself that it is gone is reported at once.'),
    h('h3', {}, 'What happens'), rulesBox], async () => {
    let room = roomPick.value;
    if (room === '+') {
      room = (await api('POST', '/rooms', { name: roomNew.value, hold: 5 })).id;
      roomPick.append(h('option', { value: room }, roomNew.value)); roomPick.value = room; show(); // not twice, when the sensor is refused
    }
    const texts = !rows.on.hidden;
    await api(isNew ? 'POST' : 'PUT', '/sensors' + (isNew ? '' : '/' + x.id), { name: name.value, kind: kind.value, room, usb: x.usb, mode: mode?.value, baud: mode?.value === 'serial' ? Number(baud.value) : 0, device: x.device, topic: byHand ? topic.value : '', field: byHand ? path.value : '',
      onText: texts ? onText.value : '', offText: texts ? offText.value : '', invert: !rows.invert.hidden && invert.input.checked, tap: kind.value === 'badge' ? tap.value : '', silent: Number(silent.value), rules: rules.map(r => r.get()) });
    d.close(); toast('Sensor saved'); done();
  }, 'Save', [button('Cancel', () => d.close())]));
  d.classList.add('wide');
  name.focus();
}

const canSense = d => !d.printer && !d.sensor && !d.client && !/Storage|Hub/i.test(d.class);
const newUSB = d => ({ name: '', kind: /Human|Keyboard|Input/i.test(d.class) ? 'badge' : 'door', mode: /Human|Keyboard|Input/i.test(d.class) ? 'reader' : 'serial', usb: { from: d.from, kind: d.kind, serial: d.serial || '', port: d.port, name: d.name } });

// senseUSB makes a sensor of a USB device, from the pages that list these.
export async function senseUSB(s, d, done) {
  let v;
  try { v = await api('GET', '/sensors'); } catch (e) { toast(e.message, true); return; }
  editSensor(s, v, newUSB(d), done);
}
export const sensable = canSense;

function addUSB(s, v, done) {
  const l = s.usb.filter(canSense), pick = select('0', l.map((d, i) => [String(i), `${d.name}, on ${machine(s, d.from)}${d.serial ? '' : ` (port ${d.port})`}`]), { class: 'wide' });
  const d = modal('Use a USB device as a sensor', l.length ? form([h('p', { class: 'lead' }, 'Readers for cards, buttons and serial devices can be plugged into the server or into any client that runs our hypervisor.'), field('Device', pick)], async () => { d.close(); editSensor(s, v, newUSB(l[Number(pick.value)]), done); }, 'Continue', [button('Cancel', () => d.close())])
    : [h('p', {}, 'No USB device is free. Plug one into the server or into a client that runs our hypervisor. It shows up within a few seconds.'), h('div', { class: 'actions' }, button('Close', () => d.close()))]);
}

function stateOf(x) {
  const l = x.live, w = words[x.kind];
  if (l.error) return [h('span', { class: 'fail' }, sentence(l.error))];
  if (x.isSilent) return [h('span', { class: 'fail' }, 'It has not reported anything for too long.')];
  if (w) return l.known ? [h('strong', {}, w[l.on ? 0 : 1]), h('div', { class: 'hint' }, `Since ${when(l.since)}`)] : [h('span', { class: 'muted' }, 'Not known yet')];
  if (x.kind === 'measure') return l.seen ? [] : [h('span', { class: 'muted' }, 'Not known yet')];
  return l.lastAt ? [x.kind === 'badge' ? l.last : `Pressed${l.last ? `: ${l.last}` : ''}`, h('div', { class: 'hint' }, when(l.lastAt))] : [h('span', { class: 'muted' }, x.kind === 'badge' ? 'No badge yet' : 'Not pressed yet')];
}

const brokerNote = v => !v.broker ? h('div', { class: 'note' }, h('span', {}, 'Zigbee, WiFi and Bluetooth sensors need an MQTT broker. Deploy one under ', h('a', { href: '#server/services' }, 'Server services'), '. USB sensors work without it.'))
  : v.problem ? h('div', { class: 'note bad' }, h('span', {}, `The MQTT broker can't be reached: ${sentence(v.problem)}`)) : null;

export const sensorsPage = {
  open(el, { swap }) {
    let last = null;
    const p = poll(() => api('GET', '/sensors'), (s, v, error) => {
      if (!v) { swap(el, h('div', { class: 'note bad' }, h('span', {}, sentence(error)))); return; }
      last = [s, v];
      const row = (id, f) => () => { const x = last[1].sensors.find(y => y.id === id); if (x) f(x); };
      swap(el, h('p', { class: 'muted', style: 'margin-top:0' }, 'Doors, motion, buttons and readers for badges, and what happens when they notice something. Don\'t use them as the only alarm against burglars or fire.'), brokerNote(v),
        panel('Sensors', table(['Sensor', 'Kind', 'State', 'Values', 'What happens', ''], v.sensors.map(x => h('tr', {},
          h('td', {}, h('strong', {}, x.name), h('div', { class: 'hint' }, [roomName(v, x.room), sourceText(s, x)].filter(Boolean).join('. '))), h('td', {}, kindName[x.kind]), h('td', {}, stateOf(x)),
          h('td', {}, (x.live.values || []).map(y => h('div', {}, `${y.what.replaceAll('_', ' ')}: ${y.value} ${y.unit}`)), x.live.battery != null ? h('div', { class: x.live.battery <= 15 ? 'fail' : 'hint' }, `Battery ${x.live.battery}%`) : x.live.low ? h('div', { class: 'fail' }, 'Battery low') : null),
          h('td', {}, x.rules.length ? x.rules.map(r => h('div', {}, ruleText(x.kind, r))) : h('span', { class: 'muted' }, 'Nothing')),
          h('td', {}, me.readOnly ? null : h('div', { class: 'actions tight' }, button('Change', row(x.id, y => editSensor(last[0], last[1], y, p.load)), '', { 'data-k': 'sc-' + x.id }), button('Remove', row(x.id, async y => {
            if (!await confirmBox(`Remove ${y.name}`, y.usb ? 'The USB device is free for VMs again. Its entries in the timeline stay.' : 'The device itself is not changed, and can be added again. Its entries in the timeline stay.', 'Remove', true)) return;
            await try2(() => api('DELETE', '/sensors/' + y.id), 'Sensor removed'); p.load();
          }), 'danger', { 'data-k': 'sr-' + x.id })))))
          , 'There are no sensors yet.'),
          ...me.readOnly ? [] : [button('Use a USB device', () => addUSB(last[0], last[1], p.load), '', { 'data-k': 's-usb' }), button('Enter an MQTT topic', () => editSensor(last[0], last[1], { kind: 'door', rules: [] }, p.load), '', { 'data-k': 's-topic' })]),
        v.broker || v.found.length ? panel('Found devices', table(['Device', 'Through', 'Reports', ''], v.found.map(d => h('tr', {}, h('td', {}, h('strong', {}, d.name), h('div', { class: 'hint' }, d.model)), h('td', {}, d.via), h('td', {}, d.what.join(', ')),
          h('td', {}, me.readOnly ? null : button('Add', () => editSensor(last[0], last[1], { name: d.name.slice(0, 60), kind: d.kind, device: d.key, source: `${d.via}, ${d.name}`, room: last[1].rooms.find(r => r.name.toLowerCase() === (d.room || '').toLowerCase())?.id, rules: [] }, p.load), 'primary', { 'data-k': 'sa-' + d.key })))),
        'No new device. Those of Zigbee2MQTT, and those that announce themselves for Home Assistant (such as ESPHome, Shelly and Tasmota), show up here by themselves.')) : null);
    });
    return p.page;
  },
};

// ---- rooms ----

function editRoom(r, done) {
  const name = text(r?.name, { required: true, maxlength: 60, placeholder: 'Workshop' }), hold = number(r?.hold || 5, { min: 1, max: 240 }), station = text(r?.station, { maxlength: 100 });
  const d = modal(r ? `Room ${r.name}` : 'New room', form([field('Name', name), field('Minutes after the last motion', hold, 'So long somebody still counts as being there.'),
    field('Name of its Bluetooth receiver', station, 'Only when an ESPresense receiver in this room uses another name than the room.')], async () => {
    await api(r ? 'PUT' : 'POST', '/rooms' + (r ? '/' + r.id : ''), { name: name.value, hold: Number(hold.value), station: station.value });
    d.close(); toast('Room saved'); done();
  }, 'Save', [button('Cancel', () => d.close())]));
  name.focus();
}

function editPerson(v, w, m, done, badge = '') {
  const name = text(m?.name, { required: true, maxlength: 60 }), badges = h('textarea', { rows: 3, spellcheck: 'false' }), tags = h('textarea', { rows: 2, spellcheck: 'false' });
  badges.value = [...(m?.badgeSecrets || []), badge].filter(Boolean).join('\n'); tags.value = (m?.tags || []).join('\n');
  const use = (box, label, x) => button(label, () => { const l = box.value.split('\n').filter(Boolean); if (!l.includes(x)) box.value = [...l, x].join('\n'); });
  const lines = b => b.value.split('\n').map(x => x.trim()).filter(Boolean);
  const d = modal(m ? `Change ${m.name}` : 'New person', form([field('Name', name),
    field('Badges', h('div', {}, badges, w.unknown.length ? h('div', { class: 'chips', style: 'margin-top:6px' }, w.unknown.slice(0, 5).map(u => use(badges, `${u.number}, ${when(u.at)}`, u.number))) : null), 'One number in each line. Hold a new badge to a reader, open this window again, and press its number here.'),
    field('Bluetooth tags', h('div', {}, tags, w.tags.length ? h('div', { class: 'chips', style: 'margin-top:6px' }, w.tags.slice(0, 8).map(t => use(tags, t.name || t.id, t.id))) : null), 'The ID that ESPresense shows, one in each line.')], async () => {
    await api(m ? 'PUT' : 'POST', '/presence/people' + (m ? '/' + m.id : ''), { name: name.value, badgeSecrets: lines(badges), tags: lines(tags) });
    d.close(); toast('Person saved'); done();
  }, 'Save', [button('Cancel', () => d.close())]));
  name.focus();
}

function movePerson(v, m, here, done) {
  const pick = select(here?.room || '', [['', 'Has left'], ...v.rooms.map(r => [r.id, r.name])]);
  const d = modal(`Where is ${m.name}?`, form([h('p', { class: 'lead' }, 'For when a badge was forgotten.'), field('Room', pick)], async () => { await api('PUT', `/presence/people/${m.id}/room`, { room: pick.value }); d.close(); done(); }, 'Save', [button('Cancel', () => d.close())]));
}

function presenceRules(w, done) {
  const keep = number(w.rules.keepDays, { min: 1, max: 365 }), hours = number(w.rules.hours, { min: 1, max: 72 });
  const d = modal('Settings', form([field('Delete names after days', keep, 'The timeline keeps when a room was occupied, without names.'), field('A badge counts for hours', hours, 'Whoever leaves without the badge counts as gone after this time.')], async () => {
    await api('PUT', '/presence', { keepDays: Number(keep.value), hours: Number(hours.value) }); d.close(); toast('Saved'); done();
  }, 'Save', [button('Cancel', () => d.close())]));
}

export const roomsPage = {
  open(el, { swap }) {
    let last = null;
    // Who is where is for administrators. Others see only whether a room is occupied.
    const both = async () => { const [v, w] = await Promise.all([api('GET', '/sensors'), me.readOnly ? null : api('GET', '/presence')]); return { v, w }; };
    const p = poll(both, (s, x, error) => {
      if (!x) { swap(el, h('div', { class: 'note bad' }, h('span', {}, sentence(error)))); return; }
      last = x;
      const { v, w } = x, by = id => w?.people.find(m => m.id === id)?.name || 'Somebody';
      const room = (id, f) => () => { const r = last.v.rooms.find(y => y.id === id); if (r) f(r); }, who = (id, f) => () => { const m = last.w.people.find(y => y.id === id); if (m) f(m); };
      swap(el, h('p', { class: 'muted', style: 'margin-top:0' }, 'A room is occupied while a sensor notices somebody, or while somebody with a badge or tag is there.'),
        panel('Rooms', table(['Room', 'State', 'Who is there', 'Sensors', ''], v.rooms.map(r => h('tr', {}, h('td', {}, h('strong', {}, r.name)), h('td', {}, r.occupied ? h('strong', {}, 'Occupied') : 'Empty', r.since ? h('div', { class: 'hint' }, `Since ${when(r.since)}`) : null),
          h('td', {}, w ? w.here.filter(y => y.room === r.id).map(y => h('div', {}, by(y.member), h('span', { class: 'muted' }, `, since ${when(y.since)}`))) : r.people ? `${r.people} known` : ''), h('td', {}, v.sensors.filter(y => y.room === r.id).map(y => y.name).join(', ')),
          h('td', {}, me.readOnly ? null : h('div', { class: 'actions tight' }, button('Change', room(r.id, y => editRoom(y, p.load)), '', { 'data-k': 'rc-' + r.id }), button('Remove', room(r.id, async y => {
            if (!await confirmBox(`Remove ${y.name}`, 'Its sensors stay, but belong to no room any more.', 'Remove', true)) return;
            await try2(() => api('DELETE', '/rooms/' + y.id), 'Room removed'); p.load();
          }), 'danger', { 'data-k': 'rr-' + r.id }))))), 'There are no rooms yet.'), ...me.readOnly ? [] : [button('Add room', () => editRoom(null, p.load), '', { 'data-k': 'r-add' })]),
        w ? [panel('People', table(['Name', 'Where', 'Badges and tags', ''], w.people.map(m => { const at = w.here.find(y => y.member === m.id), n = (m.badgeSecrets || []).length, t = (m.tags || []).length; return h('tr', {}, h('td', {}, h('strong', {}, m.name)), h('td', {}, at ? roomName(v, at.room) : h('span', { class: 'muted' }, 'Not here')), h('td', {}, [n && `${n} badge${n > 1 ? 's' : ''}`, t && `${t} tag${t > 1 ? 's' : ''}`].filter(Boolean).join(', ') || 'None'),
            h('td', {}, h('div', { class: 'actions tight' }, button('Set room', who(m.id, y => movePerson(last.v, y, last.w.here.find(z => z.member === y.id), p.load)), '', { 'data-k': 'pm-' + m.id }), button('Change', who(m.id, y => editPerson(last.v, last.w, y, p.load)), '', { 'data-k': 'pc-' + m.id }), button('Remove', who(m.id, async y => {
              if (!await confirmBox(`Remove ${y.name}`, 'The badges are unknown from then on. Visits up to now keep the name until it is deleted by its age.', 'Remove', true)) return;
              await try2(() => api('DELETE', '/presence/people/' + y.id), 'Person removed'); p.load();
            }), 'danger', { 'data-k': 'pr-' + m.id })))); }), 'Nobody yet. Tell people before you record where they are.'), button('Settings', () => presenceRules(last.w, p.load), '', { 'data-k': 'p-set' }), button('Add person', () => editPerson(last.v, last.w, null, p.load), '', { 'data-k': 'p-add' })),
          w.unknown.length ? panel('Unknown badges', table(['Number', 'Reader', 'When', ''], w.unknown.map(u => h('tr', {}, h('td', { class: 'mono' }, u.number), h('td', {}, v.sensors.find(y => y.id === u.sensor)?.name || ''), h('td', {}, when(u.at)), h('td', {}, button('Give to a person', () => giveBadge(last, u.number, p.load), '', { 'data-k': 'ub-' + u.number })))), '')) : null,
          panel('Visits', table(['Who', 'Room', 'From', 'To', 'Known by'], w.visits.map(y => h('tr', {}, h('td', {}, y.person || h('span', { class: 'muted' }, 'Name deleted')), h('td', {}, y.room), h('td', {}, when(y.from)), h('td', {}, y.to ? when(y.to) : 'Still there'), h('td', {}, y.how))), 'No visits yet.'),
            h('span', { class: 'muted' }, `Names are deleted after ${w.rules.keepDays} day${w.rules.keepDays > 1 ? 's' : ''}`))]
          : h('p', { class: 'muted' }, 'Only administrators see who is there.'));
    });
    return p.page;
  },
};

function giveBadge({ v, w }, number, done) {
  if (!w.people.length) { editPerson(v, w, null, done, number); return; }
  const pick = select('', [...w.people.map(m => [m.id, m.name]), ['+', 'Somebody new']]);
  const d = modal(`Badge ${number}`, form([field('It belongs to', pick)], async () => { d.close(); editPerson(v, w, w.people.find(m => m.id === pick.value), done, number); }, 'Continue', [button('Cancel', () => d.close())]));
}
