// Everything that is measured: the last values, their history and limits, and what is read over SNMP. See readings.go, limits.go and probes.go.
import { h, swap, api, toast, sentence, when, button, panel, table, field, text, number, select, check, form, modal, confirmBox } from './ui.js';
import { timeChart } from './chart.js';
import { snmpFields } from './snmpform.js';

// The same names as whatNames in limits.go.
export const names = {
  temperature: 'Temperature', humidity: 'Humidity', voltage: 'Voltage', current: 'Current', power: 'Power', energy: 'Energy', frequency: 'Frequency', battery: 'Battery', load: 'Load', runtime: 'Time left on battery', pressure: 'Pressure',
  atmospheric_pressure: 'Air pressure', carbon_dioxide: 'Carbon dioxide', illuminance: 'Light', pm25: 'Fine dust', sound_pressure: 'Noise', speed: 'Speed', smoke: 'Smoke', gas: 'Gas', carbon_monoxide: 'Carbon monoxide', moisture: 'Water', heat: 'Heat', tamper: 'Tampering', problem: 'Problem', value: 'Value',
};
export const whatName = w => names[w] || w.charAt(0).toUpperCase() + w.slice(1).replaceAll('_', ' ');
export const shown = (x, v) => {
  if (x.yesNo) return v >= 0.5 ? 'Yes' : 'No';
  const a = Math.abs(v), d = a >= 1000 || v === Math.trunc(v) ? 0 : a < 1 ? 2 : 1;
  return `${v.toFixed(d)}${x.unit === '%' ? '' : ' '}${x.unit}`.trim();
};
// swap keeps rows that look the same, so what they do looks at the latest state and not at the one they were drawn with.
let latest = null;
export const keepState = s => { latest = s; };
const dots = { bad: 'err', warn: 'pause' };
export const spans = [[3600, 'Last hour'], [86400, 'Last 24 hours'], [7 * 86400, 'Last 7 days'], [30 * 86400, 'Last 30 days'], [365 * 86400, 'Last year']];

// historyCharts shows values over a time, one below the other.
export function historyCharts(items, { battery = [] } = {}) {
  const charts = items.map(x => [x, timeChart(`${x.name}, ${whatName(x.what).toLowerCase()}`, { format: v => shown(x, v), zero: ['voltage', 'power', 'runtime', 'load'].includes(x.what) && x.value >= 0 && !(x.what === 'voltage' && x.value < 50), full: x.unit === '%' })]);
  return { el: h('div', {}, charts.map(c => c[1].el)), async load(from, to) {
    const q = new URLSearchParams({ from, to });
    for (const x of items) q.append('key', x.key);
    const d = await api('GET', `/measure/history?${q}`);
    for (const [x, c] of charts) c.update(d[x.key] || [], from, to, { battery, limits: x.limit ? [x.limit.low, x.limit.high].filter(v => v !== null) : [] });
  } };
}

// valueWindow shows the history of a value and lets its limits be set.
export function valueWindow(x, refresh) {
  const span = select(86400, spans, { 'aria-label': 'Time' }), charts = historyCharts([x]), fail = h('p', { class: 'fail', role: 'alert' });
  const load = async () => { try { await charts.load(Date.now() - span.value * 1000, Date.now()); fail.textContent = ''; } catch (e) { fail.textContent = sentence(e.message); } };
  span.addEventListener('change', load);
  const l = x.limit || { low: null, high: null, minutes: 2 }, low = number(l.low ?? '', { step: 'any', placeholder: 'None' }), high = number(l.high ?? '', { step: 'any', placeholder: 'None' }), minutes = number(l.minutes, { min: 0, max: 1440 });
  const unit = x.unit ? ` (${x.unit})` : '', num = i => i.value === '' ? null : Number(i.value);
  const save = async limit => { await api('PUT', '/measure/limit', { key: x.key, limit }); toast(limit ? 'Limits saved' : 'Limits removed'); d.close(); refresh(); };
  const d = modal(`${x.name}, ${whatName(x.what).toLowerCase()}`, [h('div', { class: 'actions', style: 'justify-content:flex-start;margin:0 0 10px' }, span), charts.el, fail,
    x.yesNo ? h('p', { class: 'lead' }, 'This one is reported as soon as it says yes. It needs no limits.') : form([h('h3', {}, 'Tell me when it is outside'), field(`Below${unit}`, low), field(`Above${unit}`, high), field('For at least (minutes)', minutes, 'A short peak is then not reported. How you are told is set under Notifications.')],
      async () => { if (num(low) === null && num(high) === null) return save(null); await save({ low: num(low), high: num(high), minutes: Number(minutes.value) }); }, 'Save limits', [x.limit ? button('Remove limits', () => save(null).catch(e => toast(e.message, true))) : null])]);
  d.classList.add('wide');
  load();
}

const limitText = x => !x.limit ? '' : [x.limit.low !== null ? `from ${shown(x, x.limit.low)}` : '', x.limit.high !== null ? `up to ${shown(x, x.limit.high)}` : ''].filter(Boolean).join(' ');

// readingRows is a table of values. A click opens the history.
export const readingTable = (l, refresh, empty) => table(['Name', 'Value', '#Now', '#Allowed', 'Measured'], l.map(x => h('tr', { class: 'go', onclick: () => valueWindow(latest?.readings.find(y => y.key === x.key) || x, refresh) },
  h('td', {}, h('button', { type: 'button', class: 'lnk', 'data-k': x.key, 'aria-haspopup': 'dialog' }, x.name)), h('td', {}, whatName(x.what)),
  h('td', { class: 'num', style: 'white-space:nowrap' }, h('span', { class: 'st' }, x.state ? h('span', { class: 'dot ' + dots[x.state] }) : null, h('span', {}, shown(x, x.value)))), h('td', { class: 'num' }, x.yesNo ? 'No' : limitText(x)), h('td', { class: 'muted' }, when(x.at)))), empty);

// ---- SNMP ----

const kinds = [['temperature', '°C'], ['humidity', '%'], ['voltage', 'V'], ['current', 'A'], ['power', 'W'], ['frequency', 'Hz'], ['load', '%'], ['battery', '%'], ['speed', 'rpm'], ['pressure', 'Pa'], ['value', '']];

function editProbe(s, x, refresh) {
  const isNew = !x;
  x = x || { id: '', name: '', room: '', device: s.glpi.devices?.[0]?.id || '', values: [] };
  const name = text(x.name, { required: true, placeholder: 'Server room' }), room = text(x.room, { placeholder: 'Optional' });
  const device = select(x.snmp ? '' : x.device, [...(s.glpi.devices || []).map(d => [d.id, d.name || d.address]), ['', 'Another device']]), own = snmpFields(x.snmp, x), ownBox = h('div', {}, own.el);
  const syncDevice = () => { ownBox.style.display = device.value ? 'none' : ''; };
  device.addEventListener('change', syncDevice); syncDevice();
  const access = () => device.value ? { device: device.value } : { snmp: own.value };
  let values = structuredClone(x.values);
  const box = h('div'), status = h('p', { class: 'muted', role: 'status' });
  const draw = () => box.replaceChildren(values.length ? h('div', {}, values.map((v, i) => h('div', { class: 'svcbox' },
    h('div', { class: 'svchead' }, h('span', { class: 'mono' }, v.oid), button('Remove', () => { values.splice(i, 1); draw(); })),
    h('div', { class: 'svcgrid' }, field('Name', text(v.name, { placeholder: 'Optional', oninput: e => { v.name = e.target.value; } })),
      field('What it is', select(v.what, [...kinds.map(k => [k[0], whatName(k[0])]), ...(kinds.some(k => k[0] === v.what) ? [] : [[v.what, whatName(v.what)]])], { onchange: e => { v.what = e.target.value; v.unit = kinds.find(k => k[0] === v.what)?.[1] ?? v.unit; draw(); } })),
      field('Unit', text(v.unit, { oninput: e => { v.unit = e.target.value; } })), field('Times', number(v.scale, { step: 'any', oninput: e => { v.scale = Number(e.target.value) || 1; } })), field('Plus', number(v.offset, { step: 'any', oninput: e => { v.offset = Number(e.target.value) || 0; } }))),
    v.value === undefined ? null : h('p', { class: 'muted', style: 'margin:6px 0 0' }, `Now: ${shown({ unit: v.unit }, v.value * (v.scale || 1) + (v.offset || 0))}`)))) : h('p', { class: 'muted' }, 'No value is chosen yet.'));
  draw();
  const find = oid => async e => {
    const b = e.currentTarget, o = oid?.value.trim();
    if (oid && !o) { status.textContent = 'Enter the number first.'; return; }
    b.disabled = true; status.textContent = 'Asking the device...';
    try {
      const r = await api('POST', '/probes/find', { id: x.id, ...access(), ...(o ? { oid: o } : {}) }), fresh = r.sensors.filter(v => !values.some(y => y.oid === v.oid));
      if (oid) { values.push(...fresh.map(v => ({ ...v, name: '', unit: '' }))); oid.value = ''; status.textContent = ''; } else if (!r.sensors.length) status.textContent = 'The device answers, but it has no sensors in a place that this server knows. Enter the number (OID) of a value, which is in the manual of the device.';
      else { values.push(...fresh); status.textContent = `${r.sensors.length} found. Remove those that you don't need.`; }
      draw();
    } catch (er) { status.textContent = sentence(er.message); }
    b.disabled = false;
  };
  const oid = text('', { class: 'mono', placeholder: '1.3.6.1.4.1...', 'aria-label': 'SNMP number (OID)' });
  const d = modal(isNew ? 'Measure over SNMP' : x.name, form([h('p', { class: 'lead' }, 'This server asks the device every minute. Good for the temperature sensor on the network card of a UPS, the inside of a switch or router, or any other number that a device has.'),
    field('Name', name), field('Room', room), field('Device', device, 'The list has the network devices of the GLPI page.'), ownBox, h('h3', {}, 'Values'), box,
    h('div', { class: 'actions', style: 'justify-content:flex-start' }, button('Look for sensors', find()), oid, button('Add this number', find(oid))), status], async () => {
    await api(isNew ? 'POST' : 'PUT', '/probes' + (isNew ? '' : '/' + x.id), { name: name.value, room: room.value, ...access(), values: values.map(({ value, ...v }) => v) });
    d.close(); toast('Saved'); refresh();
  }, 'Save', [button('Cancel', () => d.close())]));
  d.classList.add('wide');
}

const probesPanel = (s, refresh) => panel('Read over SNMP', h('div', { class: 'in' }, table(['Name', 'Room', 'Device', 'Values', 'State', ''], s.probes.map(p => h('tr', {}, h('td', {}, p.name), h('td', {}, p.room), h('td', {}, p.snmp?.address || s.glpi.devices?.find(d => d.id === p.device)?.name || 'A network device'), h('td', { class: 'num' }, p.values.length),
  h('td', { class: p.error ? 'fail' : '' }, p.error ? sentence(p.error) : 'Works'), h('td', {}, h('div', { class: 'actions tight' }, button('Edit', () => editProbe(latest, latest.probes.find(y => y.id === p.id), refresh), '', { 'data-k': 'edit-' + p.id }), button('Remove', async () => {
    if (!await confirmBox(`Remove ${p.name}`, 'Its values are not read anymore. What was measured until now stays in the history.', 'Remove', true)) return;
    try { await api('DELETE', `/probes/${p.id}`); refresh(); } catch (e) { toast(e.message, true); }
  }, 'danger', { 'data-k': 'drop-' + p.id }))))), 'Nothing is read over SNMP yet. A UPS belongs to the page Power.')), button('Add a device', () => editProbe(latest, null, refresh), '', { 'data-k': 'add-probe' }));

function daysPanel(s, refresh) {
  const days = number(s.measureDays, { min: 1, max: 1100 });
  return panel('History', h('div', { class: 'in' }, form([field('Keep measured values for (days)', days, 'One value for every 5 minutes, and every 10 seconds around a power cut or a value outside its limits. They take at most a tenth of the drive with the settings. Entries of the timeline are kept until the drive gets full.')], async () => { await api('PUT', '/measure', { days: Number(days.value) }); toast('Saved'); refresh(); })));
}

export const readingsPage = {
  open(el, { refresh }) {
    const warn = h('div'), values = h('div'), probes = h('div'), days = h('div');
    let kept = null;
    el.append(warn, values, probes, days);
    return { update(s) {
      keepState(s);
      swap(warn, s.readings.some(x => x.yesNo) ? h('div', { class: 'note' }, h('span', {}, 'Smoke, gas and water sensors here only give more information. They don\'t replace approved smoke alarms, a fire alarm system or the alarm of an insurer.')) : null);
      const rooms = [...new Set(s.readings.map(x => x.room || ''))].sort((a, b) => !a - !b || a.localeCompare(b));
      const draw = [s.readings.length ? rooms.map(r => panel(r || (rooms.length > 1 ? 'Without a room' : 'Measured values'), readingTable(s.readings.filter(x => (x.room || '') === r), refresh))) : panel('Measured values', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'Nothing is measured yet. Values come from a UPS, from sensors, and from devices that answer SNMP.')))];
      swap(values, draw);
      swap(probes, probesPanel(s, refresh));
      if (kept !== s.measureDays) { kept = s.measureDays; days.replaceChildren(daysPanel(s, refresh)); }
    } };
  },
};
