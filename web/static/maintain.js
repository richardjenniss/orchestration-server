// Maintenance: what there is to do, the equipment with its logbook and graphs, and the routines. The form itself
// is in fillin.js. People of the group Technicians see the same pages in a small frame of their own, see technician.js.
import { h, api, toast, sentence, button, panel, table, field, text, number, select, check, form, modal, confirmBox, when } from './ui.js';
import { timeChart } from './chart.js';
import { reportButtons } from './paper.js';
import { fillForm, shown, day, answer, limits, read, reference, percent, MEASURES } from './fillin.js';
import { waiting, flush, drop, newID } from './outbox.js';

const KINDS = { generator: 'Generator', ups: 'UPS', battery: 'Batteries', cooling: 'Cooling', server: 'Server or PC', safety: 'Safety', other: 'Other' };
const LEVELS = { bad: ['err', 'Needs attention'], warn: ['pause', 'Watch'], '': ['run', 'All right'] };
const UNITS = { day: 'day', week: 'week', month: 'month', year: 'year' };
const go = to => { location.hash = 'server/maintenance' + (to ? '/' + to : ''); };
const plural = (n, one, many = one + 's') => `${n.toLocaleString()} ${n === 1 ? one : many}`;
const state = (level, known = true) => { const [dot, word] = known ? LEVELS[level || ''] : ['', 'Nothing yet']; return h('span', { class: 'st' + (level === 'bad' ? ' fail' : '') }, h('span', { class: 'dot ' + dot }), word); };
const often = r => [r.every ? (r.every === 1 ? `Every ${UNITS[r.unit]}` : `Every ${r.every} ${UNITS[r.unit]}s`) : '', r.hours ? `${r.every ? 'or ' : 'Every '}${plural(r.hours, 'running hour')}` : ''].filter(Boolean).join(' ') || 'When it is needed';
const inDays = (from, to) => Math.round((Date.parse(to) - Date.parse(from)) / 864e5);
const attempt = async (f, good) => { try { const r = await f(); if (good) toast(good); return r ?? true; } catch (e) { toast(e.message, true); return null; } };

// due says when a routine has its turn.
function due(r, today) {
  if (r.state === 'off') return 'Turned off';
  const d = r.job?.due || r.due;
  if (r.job) { const n = inDays(today, d); return n < 0 ? `${plural(-n, 'day')} late` : r.job.byHour ? 'Due by running hours' : n === 0 ? 'Today' : `Due ${day(d)}`; }
  const l = [];
  if (d) { const n = inDays(today, d); l.push(n <= 0 ? 'Today' : n === 1 ? 'Tomorrow' : n < 15 ? `In ${n} days` : day(d)); }
  if (r.hoursLeft != null) l.push(`in ${plural(Math.max(0, Math.round(r.hoursLeft)), 'running hour')}`);
  return l.join(' or ') || (r.hours ? 'Not known until its running hours are entered' : 'When it is needed');
}

// ---- data ----

let data = null, lost = false;
// load asks the server, and sends what waits on this device.
async function load() {
  try { data = await api('GET', '/maintenance'); lost = false; } catch (e) { if (!e.offline || !data) throw e; lost = true; return data; }
  if (data.may.fill && await flush(data.account)) data = await api('GET', '/maintenance').catch(() => data);
  return data;
}
const find = id => data.equipment.find(e => e.id === id);
const routines = id => data.routines.filter(r => r.equipment === id);
const entriesOf = new Map(); // of equipment that was opened, also for when the connection is gone
async function entries(id) {
  try { const l = await api('GET', `/maintenance/equipment/${id}/entries`); entriesOf.set(id, l); return l; } catch (e) { if (entriesOf.has(id) && e.offline) return entriesOf.get(id); throw e; }
}

// ---- windows ----

function editEquipment(e, done, kind = '') {
  const name = text(e?.name, { required: true, maxlength: 60 }), k = select(e?.kind || kind || 'generator', Object.entries(KINDS)), room = select(e?.room || '', [['', 'No room'], ...data.rooms.map(r => [r.id, r.name])]),
    model = text(e?.model, { maxlength: 200 }), ups = select(e?.ups || '', [['', 'None'], ...data.ups.map(u => [u.id, u.name])]), notes = h('textarea', { rows: 3, maxlength: 4000, class: 'words' });
  notes.value = e?.notes || '';
  const strings = h('div'), add = s => {
    const row = { id: s.id || '', name: text(s.name, { 'aria-label': 'Name of the string', maxlength: 60 }), count: number(s.count, { min: 1, max: 500, 'aria-label': 'How many batteries' }), model: text(s.model, { placeholder: 'Battery model', 'aria-label': 'Battery model' }), since: h('input', { type: 'date', value: s.since || '', 'aria-label': 'Installed on' }), maker: text(s.maker ?? '', { inputmode: 'decimal', placeholder: 'From the maker', 'aria-label': 'Value of a new battery' }) };
    const el = h('div', { class: 'stringrow' }, h('label', {}, 'String', row.name), h('label', {}, 'Batteries', row.count), h('label', {}, 'Model', row.model), h('label', {}, 'Installed', row.since), h('label', {}, 'New value', row.maker), button('Remove', async () => { if (row.id && !await confirmBox('Remove the string', 'Its values stay in the logbook, but are not shown with the equipment any more.', 'Remove', true)) return; el.remove(); }, 'danger'));
    el.row = row; strings.append(el);
  };
  (e?.strings || []).forEach(add);
  const upsRow = field('UPS', ups, data.ups.length ? 'This server can then start its battery test.' : 'Add the UPS under Monitoring, Power first. This server can then start its battery test.');
  const sync = () => { upsRow.hidden = !['ups', 'battery'].includes(k.value); bat.hidden = !['ups', 'battery', 'generator', 'other'].includes(k.value) && !strings.childElementCount; };
  const bat = h('fieldset', {}, h('legend', {}, 'Batteries'), h('p', { class: 'hint' }, 'Only for batteries that are measured one by one. A string is a row of batteries in series. New value is what the maker says for a new battery, in siemens or milliohms. Without it, each battery is compared with its own first value.'), strings,
    button('Add string', () => add({ name: 'String ' + String.fromCharCode(65 + strings.childElementCount % 26), count: 4 })));
  k.addEventListener('change', sync); sync();
  const d = modal(e ? `Change ${e.name}` : 'Add equipment', form([field('Name', name), field('Kind', k), field('Room', room, data.rooms.length ? '' : 'Rooms are under Monitoring, Rooms.'), field('Model', model), upsRow, field('Notes', notes), bat], async () => {
    const l = [...strings.children].map(({ row }) => { const maker = read(row.maker.value); if (Number.isNaN(maker)) throw new Error('the value of a new battery is not a number'); return { id: row.id, name: row.name.value, count: Number(row.count.value), model: row.model.value, since: row.since.value, ...(maker === null ? {} : { maker }) }; });
    const r = await api(e ? 'PUT' : 'POST', '/maintenance/equipment' + (e ? '/' + e.id : ''), { name: name.value, kind: k.value, room: room.value, model: model.value, notes: notes.value, ups: ['ups', 'battery'].includes(k.value) ? ups.value : '', strings: l });
    d.close(); toast('Saved'); await load(); done(r.id);
  }, 'Save', [button('Cancel', () => d.close())]));
  d.classList.add('wide');
}

const ANSWERS = { number: 'Number', yes: 'Yes or no', choice: 'Choice', date: 'Date', text: 'Text' };

// fieldEditor is one line of the form builder.
function fieldEditor(f, move) {
  const name = text(f.name, { placeholder: 'What to enter', maxlength: 60, 'aria-label': 'Name of the field' }), kind = select(f.kind || 'number', Object.entries(ANSWERS), { 'aria-label': 'Kind of answer' });
  const unit = text(f.unit, { placeholder: 'Unit', maxlength: 12, 'aria-label': 'Unit', list: 'units' }), low = text(f.low ?? '', { inputmode: 'text', placeholder: 'Lowest', 'aria-label': 'Lowest good value' }), high = text(f.high ?? '', { inputmode: 'text', placeholder: 'Highest', 'aria-label': 'Highest good value' });
  const choices = text((f.choices || []).join(', '), { placeholder: 'Good, Low, Empty', 'aria-label': 'Answers, with commas' }), bad = h('div', { class: 'picks' }), hint = text(f.hint, { placeholder: 'Hint for whoever fills it in', maxlength: 300, 'aria-label': 'Hint' });
  const optional = check('Can stay empty', f.optional), hours = check('Counter of the running hours', f.hours);
  let marked = new Set(f.bad || []);
  const numbers = h('div', { class: 'line' }, unit, low, high), words = h('div', { class: 'line' }, choices), badRow = h('div', {}, h('div', { class: 'hint' }, 'These answers need attention:'), bad);
  const sync = () => {
    numbers.hidden = hours.hidden = kind.value !== 'number'; words.hidden = kind.value !== 'choice'; badRow.hidden = !['choice', 'yes'].includes(kind.value);
    const l = kind.value === 'yes' ? [['yes', 'Yes'], ['no', 'No']] : choices.value.split(',').map(x => x.trim()).filter(Boolean).map(x => [x, x]);
    marked = new Set([...marked].filter(x => l.some(y => y[0] === x)));
    bad.replaceChildren(...l.map(([v, t]) => check(t, marked.has(v), { onchange: e => { e.target.checked ? marked.add(v) : marked.delete(v); } })));
  };
  kind.addEventListener('change', sync); choices.addEventListener('change', sync); sync();
  const el = h('div', { class: 'fieldrow' }, h('div', { class: 'line' }, name, kind, button('Up', () => move(el, -1), 'small'), button('Down', () => move(el, 1), 'small'), button('Remove', () => el.remove(), 'small danger')), numbers, words, badRow, h('div', { class: 'line' }, hint), h('div', { class: 'picks' }, optional, hours));
  el.get = () => {
    const lo = read(low.value), hi = read(high.value), n = kind.value === 'number';
    if (n && (Number.isNaN(lo) || Number.isNaN(hi))) throw new Error(`${name.value || 'A field'}: a limit is not a number`);
    return { id: f.id || '', name: name.value, kind: kind.value, hint: hint.value, optional: optional.input.checked, ...(n ? { unit: unit.value, hours: hours.input.checked, ...(lo === null ? {} : { low: lo }), ...(hi === null ? {} : { high: hi }) } : {}), ...(kind.value === 'choice' ? { choices: choices.value.split(',').map(x => x.trim()).filter(Boolean) } : {}), ...(['choice', 'yes'].includes(kind.value) ? { bad: [...marked] } : {}) };
  };
  return el;
}

// editRoutine changes r, or makes a new one from a ready-made one.
function editRoutine(r, equipment, done, ready) {
  const x = r || { kind: 'form', every: 1, unit: 'month', fields: [], ticket: data.glpi, lead: 0, late: 3, hours: 0, ...ready };
  const name = text(x.name, { required: true, maxlength: 60 }), e = find(equipment), steps = h('textarea', { rows: 4, maxlength: 8000, class: 'words' });
  steps.value = x.steps || '';
  const every = number(x.every || 1, { min: 1, max: 1000, style: 'width:80px', 'aria-label': 'How often' }), unit = select(x.unit || 'month', [['day', 'days'], ['week', 'weeks'], ['month', 'months'], ['year', 'years']], { 'aria-label': 'Unit' }), plan = check('Every', x.every > 0), first = h('input', { type: 'date', value: x.first || data.today });
  const byHours = check('After so many running hours', x.hours > 0), hours = number(x.hours || 250, { min: 1, max: 1e6, style: 'width:110px', 'aria-label': 'Running hours' }), lastHours = text(x.lastHours ?? '', { inputmode: 'decimal' });
  const lead = number(x.lead, { min: 0, max: 90 }), late = number(x.late, { min: 0, max: 365 }), ticket = check('Open a ticket in GLPI each time, with a link to the form', x.ticket && data.glpi, { disabled: !data.glpi }), on = check('Turned on', !x.off);
  const b = x.battery || { measure: 'conductance', warn: 80, bad: 60, warmer: 10 }, measure = select(b.measure, Object.entries(MEASURES).map(([k, [n, u]]) => [k, `${n}, ${u}${k === 'conductance' ? ' (the same as mhos)' : ''}`])), warn = number(b.warn, { min: 1, max: 100, step: 'any' }), bad = number(b.bad, { min: 1, max: 100, step: 'any' }), warmer = number(b.warmer, { min: 0, max: 50, step: 'any' }), low = text(b.low ?? '', { inputmode: 'decimal', placeholder: 'Lowest' }), high = text(b.high ?? '', { inputmode: 'decimal', placeholder: 'Highest' });
  const fields = h('div'), move = (el, by) => { const o = by < 0 ? el.previousElementSibling : el.nextElementSibling; if (o) by < 0 ? o.before(el) : o.after(el); }, add = f => fields.append(fieldEditor(f, move));
  (x.fields || []).forEach(add);
  const ups = x.kind === 'ups', firstRow = field('First time on', first), lastRow = field('Hours at the last time', lastHours, 'Empty counts from 0.');
  const sync = () => { every.disabled = unit.disabled = !plan.input.checked; firstRow.hidden = !plan.input.checked; hours.disabled = !byHours.input.checked; lastRow.hidden = !byHours.input.checked; };
  plan.input.addEventListener('change', sync); byHours.input.addEventListener('change', sync); sync();
  const d = modal(r ? `Change ${r.name}` : `New routine for ${e.name}`, form([
    field('Name', name), ups ? h('p', { class: 'plain' }, 'This server starts the short battery test of the UPS by itself, and writes the result into the logbook.') : field('What to do', steps, 'Steps and safety notes. They are shown above the form.'),
    field('How often', h('div', {}, h('div', { class: 'line', style: 'margin:0' }, plan, every, unit), ups ? null : h('div', { class: 'line', style: 'margin:0' }, byHours, hours))), firstRow, ups ? null : lastRow,
    ups ? null : field('Begin the job', lead, 'So many days before it is due.'), field('Report it', late, 'So many days after it was due, if nobody did it. The ways are under Settings, Notifications.'), ups ? null : field('Ticket', ticket, data.glpi ? 'It is solved when the form is saved. With a value outside its limits it stays open.' : 'Set up GLPI first, under Settings, GLPI.'),
    x.kind === 'battery' ? h('fieldset', {}, h('legend', {}, 'Batteries'), field('The tester shows', measure), field('Watch below', warn, 'Percent of the new battery.'), field('Replace below', bad, 'Percent of the new battery. The maker\'s own figure is better than a general one.'), field('Too warm', warmer, 'Degrees above the room. 0 turns this off.'), field('Volts of one battery', h('div', { class: 'line', style: 'margin:0' }, low, high), 'In float charge, as its maker says. Can stay empty.')) : null,
    ups ? null : h('fieldset', {}, h('legend', {}, x.kind === 'battery' ? 'Other fields of the form' : 'The form'), h('datalist', { id: 'units' }, ['%', 'V', 'A', 'Hz', 'kW', 'h', 'min', '°C', '°F', 'psi', 'bar', 'kPa', 'L', 'gal', 'mm'].map(u => h('option', { value: u }))), fields, button('Add field', () => { add({}); fields.lastElementChild.querySelector('input').focus(); })),
    r ? field('State', on) : null], async () => {
    const lh = read(lastHours.value), lo = read(low.value), hi = read(high.value);
    if ([lh, lo, hi].some(Number.isNaN)) throw new Error('a value is not a number');
    const body = { name: name.value, kind: x.kind, equipment, steps: steps.value, fields: ups ? [] : [...fields.children].map(f => f.get()), every: plan.input.checked ? Number(every.value) : 0, unit: unit.value, first: first.value, hours: !ups && byHours.input.checked ? Number(hours.value) : 0, lead: Number(lead.value), late: Number(late.value), ticket: !ups && ticket.input.checked, off: !on.input.checked };
    if (lh !== null) body.lastHours = lh;
    if (x.kind === 'battery') body.battery = { measure: measure.value, warn: Number(warn.value), bad: Number(bad.value), warmer: Number(warmer.value), ...(lo === null ? {} : { low: lo }), ...(hi === null ? {} : { high: hi }) };
    await api(r ? 'PUT' : 'POST', '/maintenance/routines' + (r ? '/' + r.id : ''), body);
    d.close(); toast('Saved'); await load(); done();
  }, 'Save', [r ? button('Delete', async () => { if (await confirmBox(`Delete ${r.name}`, 'What was filled in stays in the logbook. An open ticket is solved.', 'Delete', true) && await attempt(() => api('DELETE', '/maintenance/routines/' + r.id), 'Routine deleted')) { d.close(); await load(); done(); } }, 'danger') : null, button('Cancel', () => d.close())]));
  d.classList.add('wide');
}

// addRoutine offers the ready-made ones first.
function addRoutine(equipment, done) {
  const e = find(equipment), fits = r => (r.kind !== 'battery' || e.strings?.length) && (r.kind !== 'ups' || e.ups), other = h('div', { class: 'readylist' });
  const item = r => h('button', { type: 'button', class: 'ready', disabled: !fits(r), onclick: () => { d.close(); editRoutine(null, equipment, done, { ...r, first: data.today }); } }, h('strong', {}, r.name), h('span', { class: 'muted' }, often(r)), h('span', { class: 'hint' }, !fits(r) ? r.kind === 'ups' ? 'Choose the UPS in the equipment first.' : 'Enter the strings of batteries in the equipment first.' : r.kind === 'battery' ? 'Each battery, compared with when it was new.' : r.kind === 'ups' ? 'This server starts it by itself.' : r.fields.map(f => f.name).join(', ')));
  const near = { ups: ['ups', 'battery'], battery: ['battery', 'ups'] }[e.kind] || [e.kind], own = data.ready.filter(r => near.includes(r.for)), rest = data.ready.filter(r => !near.includes(r.for));
  other.append(...rest.map(item));
  const d = modal(`New routine for ${e.name}`, h('div', {}, own.length ? h('div', { class: 'readylist' }, own.map(item)) : null, h('div', { class: 'line', style: 'margin-top:12px' }, button('Make my own form', () => { d.close(); editRoutine(null, equipment, done, { first: data.today, fields: [{}] }); }, 'primary'), e.strings?.length ? button('Measure the batteries', () => { d.close(); editRoutine(null, equipment, done, { ...data.ready.find(r => r.kind === 'battery'), first: data.today }); }) : null), rest.length ? h('details', {}, h('summary', {}, 'For other kinds of equipment'), other) : null));
}

async function printLabels(ids) {
  const box = h('div', {}, h('p', { class: 'muted', role: 'status' }, 'Looking at the label printer...')), d = modal('Print label', box);
  let r;
  try { r = await api('POST', '/maintenance/labels', { equipment: ids, copies: 1, print: false }); } catch (e) { box.replaceChildren(h('p', { class: 'err', role: 'alert' }, sentence(e.message))); return; }
  const copies = number(1, { min: 1, max: 20 });
  box.replaceChildren(...[r.problem ? h('div', { class: 'note warn' }, h('span', {}, sentence(r.problem), ' You can print anyway. The label waits until the printer is ready.')) : null,
    form([h('div', { class: 'labels' }, r.labels.map(l => h('figure', {}, h('img', { src: l.image, alt: `Label with the QR code of ${l.name}` }), h('figcaption', { class: 'mono' }, l.url)))), h('p', { class: 'hint' }, 'A phone that scans the code opens this equipment here. It has to use this server for DNS, such as on the network of this server.'), field('Copies', copies, ids.length > 1 ? 'Of each label.' : '')], async () => {
      await api('POST', '/maintenance/labels', { equipment: ids, copies: Number(copies.value), print: true }); d.close(); toast(r.problem ? 'The label waits for the printer' : 'Sent to the label printer');
    }, 'Print', [button('Cancel', () => d.close())])].filter(Boolean));
}

function replaceBatteries(e, s, done) {
  const which = text('', { placeholder: `1 to ${s.count}, or 3, 7, 9-12`, required: true }), model = text('', { placeholder: s.model || '' }), at = h('input', { type: 'date', value: data.today, max: data.today }), note = text('', { maxlength: 2000 }), by = data.account ? null : text(localStorage.getItem('orch-person')?.replace(/^"|"$/g, '') || '', { required: true, maxlength: 60 }), id = newID();
  const d = modal(`Batteries replaced in ${s.name}`, form([field('Which ones', which, h('span', {}, 'Numbers with commas. ', button('All of them', () => { which.value = `1-${s.count}`; }, 'link'))), field('Date', at), field('New model', model, 'Only kept when the whole string was replaced.'), field('Note', note), by ? field('Your name', by) : null], async () => {
    const cells = [];
    for (const p of which.value.split(',').map(x => x.trim()).filter(Boolean)) { const m = p.match(/^(\d+)(?:\s*(?:-|to)\s*(\d+))?$/); if (!m) throw new Error(`"${p}" is not a number of a battery`); for (let n = Number(m[1]); n <= Math.min(Number(m[2] || m[1]), s.count + 1); n++) cells.push(n); }
    await api('POST', `/maintenance/equipment/${e.id}/strings/${s.id}/replace`, { id, cells, model: model.value, note: note.value, by: by?.value || '', at: at.value === data.today ? new Date().toISOString() : new Date(at.value + 'T12:00').toISOString() });
    d.close(); toast('Saved. These batteries start a new history'); await load(); done();
  }, 'Save', [button('Cancel', () => d.close())]));
}

// ---- pages ----

const fact = (v, level) => h('span', { class: 'val ' + (level || '') }, v);
const noteLost = () => lost ? h('div', { class: 'note warn', role: 'status' }, h('span', {}, 'The server can\'t be reached. You can go on filling in forms. They are kept on this device and sent later. Keep this page open, because it can\'t be loaded without the server.')) : null;

// outbox shows what this device has not sent yet.
function outbox(l, redraw) {
  const mine = l.filter(x => x.account === data.account), others = l.length - mine.length;
  if (!l.length) return null;
  return panel('Not sent yet', h('div', { class: 'in' }, mine.map(x => h('div', { class: 'waits' }, h('div', { class: 'what' }, h('strong', {}, x.title), h('div', { class: x.error ? 'fail' : 'muted' }, x.error ? sentence(x.error) : `From ${when(x.at)}. ${x.sent ? `${plural(x.pictures.length, 'picture')} left.` : 'It is sent when the server can be reached.'}`)),
    button('Discard', async () => { if (await confirmBox('Discard this entry', `${x.title} was not sent. What was entered is lost.`, 'Discard', true)) { await drop(x.id); redraw(); } }, 'danger small', { 'data-k': 'drop-' + x.id }))), others ? h('p', { class: 'muted' }, `${plural(others, 'entry', 'entries')} of somebody else. It is sent when that person signs in here.`) : null),
  button('Send now', async () => { await flush(data.account); await load().catch(() => {}); redraw(); }, '', { 'data-k': 'send-now' }));
}

function overview(ctx) {
  const { el, swap } = ctx;
  let all = [];
  const jobs = r => { const e = find(r.equipment); return h('div', { class: 'job' + (r.state === 'late' ? ' late' : '') }, h('div', { class: 'what' }, h('a', { href: `#server/maintenance/equipment/${e.id}` }, h('strong', {}, e.name)), `: ${r.name}`, h('div', { class: 'muted' }, [e.place, r.job?.ticket ? h('a', { href: r.job.link, target: '_blank', rel: 'noopener noreferrer' }, `Ticket ${r.job.ticket}`) : null].filter(Boolean).flatMap((x, i) => i ? [', ', x] : [x])), r.job?.error ? h('div', { class: 'hint fail' }, `${r.kind === 'ups' ? '' : 'No ticket yet: '}${sentence(r.job.error)}`) : null),
    h('span', { class: r.state === 'late' ? 'fail' : '' }, due(r, data.today)), r.kind === 'ups' ? h('span', { class: 'muted' }, 'Runs by itself') : data.may.fill ? button('Fill in', () => go(`fill/${r.id}`), 'primary', { 'data-k': 'fill-' + r.id }) : null); };
  const card = e => {
    const known = e.entries > 0, nums = [...e.values].sort((a, b) => (b.level ? 1 : 0) - (a.level ? 1 : 0)).slice(0, 5);
    return h('a', { class: 'eq ' + (e.level || ''), href: `#server/maintenance/equipment/${e.id}` }, h('div', { class: 'top1' }, h('strong', {}, e.name), state(e.level, known)), h('div', { class: 'muted' }, [KINDS[e.kind], e.place].filter(Boolean).join(', ')),
      nums.length ? h('dl', {}, nums.map(v => [h('dt', {}, v.name), h('dd', {}, fact(answer(v), v.level))])) : null, e.weakest.map(w => h('div', { class: 'weak' }, `${w.string}: weakest battery ${w.n}, `, fact(`${shown(w.percent)}%`, w.level))),
      h('div', { class: 'hint' }, known ? `Last entry ${day(e.last)}` : 'Nothing was entered yet'));
  };
  function draw() {
    const eq = data.equipment.filter(e => !e.gone), open = data.routines.filter(r => r.job).sort((a, b) => a.job.due < b.job.due ? -1 : 1), soon = data.routines.filter(r => !r.job && (r.due && inDays(data.today, r.due) <= 31 || r.hoursLeft != null && r.hoursLeft < 50)).sort((a, b) => (a.due || '9') < (b.due || '9') ? -1 : 1), gone = data.equipment.filter(e => e.gone);
    const add = () => editEquipment(null, id => go('equipment/' + id));
    if (!eq.length && !gone.length) {
      swap(el, noteLost(), panel('Maintenance', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'Keep a logbook of generators, UPSs, batteries, cooling and whatever else somebody has to look at. Each has routines: this server says when one is due, opens a ticket in GLPI, and keeps the values that were entered, with graphs.'), data.may.edit ? button('Add the first equipment', add, 'primary') : h('p', {}, 'There is no equipment yet. An administrator can add it.'))));
      return;
    }
    const places = [...new Set(eq.map(e => e.place))].sort((a, b) => (!a) - (!b) || a.localeCompare(b));
    swap(el, noteLost(), data.waiting ? h('div', { class: 'note warn' }, h('span', {}, `GLPI has not heard of everything yet. This server tries again. ${sentence(data.waiting)}`)) : null, outbox(all, refresh),
      panel('To do', open.length ? h('div', { class: 'in jobs' }, open.map(jobs)) : h('div', { class: 'in muted' }, 'Nothing is due now.')),
      ...places.map(p => [places.length > 1 || p ? h('h3', { class: 'place' }, p || 'No room') : null, h('div', { class: 'eqs' }, eq.filter(e => e.place === p).map(card))]),
      soon.length ? panel('Coming up', table(['When', 'What', 'Equipment'], soon.map(r => h('tr', {}, h('td', {}, due(r, data.today)), h('td', {}, data.may.fill && r.kind !== 'ups' ? h('a', { href: `#server/maintenance/fill/${r.id}` }, r.name) : r.name), h('td', {}, [find(r.equipment).name, find(r.equipment).place].filter(Boolean).join(', '))))))  : null,
      h('div', { class: 'line' }, data.may.edit ? [button('Add equipment', add, '', { 'data-k': 'eq-add' }), button('Print labels', () => printLabels(data.equipment.filter(e => !e.gone).map(e => e.id)), '', { 'data-k': 'eq-labels', title: 'For all equipment' })] : null),
      gone.length ? h('details', {}, h('summary', {}, 'Removed equipment'), h('ul', {}, gone.map(e => h('li', {}, h('a', { href: `#server/maintenance/equipment/${e.id}` }, e.name))))) : null);
  }
  const refresh = async () => { all = await waiting(); draw(); };
  return { async tick() { await load(); await refresh(); } };
}

// batteries shows each battery of a string with what is left of it, and how that changed.
function batteryPanel(e, s, entries, done) {
  const last = entries.find(x => x.strings?.some(y => y.id === s.id)), cells = last?.strings.find(y => y.id === s.id).cells || [], m = last?.battery?.measure || 'conductance', [what, unit] = MEASURES[m];
  const tools = data.may.fill && !e.gone ? [button('Batteries replaced', () => replaceBatteries(e, s, done), '', { 'data-k': 'replace-' + s.id })] : [], of = `${plural(s.count, 'battery', 'batteries')}${s.model ? `, ${s.model}` : ''}${s.since ? `, since ${day(s.since)}` : ''}`;
  if (!last) return panel(s.name, h('div', { class: 'in' }, h('p', { class: 'muted', style: 'margin:0' }, `${of}. Nothing was measured yet.`)), ...tools);
  const points = n => entries.filter(x => x.battery?.measure === m).map(x => ({ t: Date.parse(x.at), c: x.strings?.find(y => y.id === s.id)?.cells.find(c => c.n === n) })).filter(p => p.c).reverse();
  const open = n => {
    const body = h('div'), d = modal(`${s.name}, battery ${n}`, body), p = points(n), since = s.replaced?.[n];
    d.classList.add('wide');
    for (const [k, t, u] of [['value', what, unit], ['percent', 'Percent of the new battery', '%'], ['volts', 'Voltage', 'V'], ['temp', 'Temperature', '°C']]) {
      const l = p.filter(x => x.c[k] != null).map(x => ({ t: x.t, min: x.c[k], avg: x.c[k], max: x.c[k] }));
      if (l.length < 2) continue;
      const c = timeChart(t, { format: v => shown(v, u), join: true }); body.append(c.el);
      requestAnimationFrame(() => c.update(l, l[0].t, l.at(-1).t, { limits: k === 'percent' ? [last.battery.warn, last.battery.bad] : [] }));
    }
    body.append(since ? h('p', { class: 'muted' }, `Replaced on ${day(since)}.`) : '', table(['When', what, 'Of new', 'Volts', '°C'], p.slice().reverse().map(x => h('tr', {}, h('td', {}, when(x.t)), h('td', {}, x.c.value != null ? shown(x.c.value, unit) : ''), h('td', {}, x.c.percent != null ? `${shown(x.c.percent)}%` : ''), h('td', {}, x.c.volts ?? ''), h('td', {}, x.c.temp ?? ''))), ''));
  };
  const at = last.strings.find(y => y.id === s.id);
  return panel(s.name, h('div', { class: 'in' }, h('p', { class: 'muted', style: 'margin-top:0' }, `${of}. Measured ${day(last.at)} by ${last.by}.`, [at.volts != null && ` String ${shown(at.volts, 'V')}.`, at.amps != null && ` Float current ${shown(at.amps, 'A')}.`, at.room != null && ` Room ${shown(at.room, '°C')}.`].filter(Boolean).join('')),
    h('div', { class: 'cellmap' }, Array.from({ length: s.count }, (_, i) => i + 1).map(n => { const c = cells.find(x => x.n === n), fresh = s.replaced?.[n] && new Date(s.replaced[n]) > new Date(last.at); return h('button', { type: 'button', class: 'cell ' + (fresh ? '' : c?.level || ''), 'data-k': `cell-${s.id}-${n}`, onclick: () => open(n), title: `Battery ${n}${c?.value != null ? `: ${shown(c.value, unit)}` : ''}${c?.volts != null ? `, ${shown(c.volts, 'V')}` : ''}${c?.temp != null ? `, ${shown(c.temp, '°C')}` : ''}` }, h('small', {}, n), h('b', {}, fresh ? 'New' : c?.percent != null ? `${Math.round(c.percent)}%` : c?.volts != null ? `${shown(c.volts)} V` : '')); })),
    h('p', { class: 'hint' }, last.battery ? `${what} in percent of the new battery. Watch below ${last.battery.warn}%, replace below ${last.battery.bad}%. Press a battery for its history.` : '')), ...tools);
}

function equipmentPage(ctx, id) {
  const { el, swap } = ctx, top = h('div'), charts = h('div', { class: 'charts' }), bottom = h('div'), lines = new Map();
  let list = null, seen = '', shownN = 20;
  el.append(top, charts, bottom);
  const graphs = e => {
    const want = new Map(), put = (k, title, unit, x, v, lim) => { if (!want.has(k)) want.set(k, { p: [] }); Object.assign(want.get(k), { title, unit, lim }).p.push({ t: Date.parse(x.at), min: v, avg: v, max: v }); };
    for (const x of [...list].reverse()) {
      for (const v of x.values || []) if (v.number != null) put(`${x.routine}/${v.field}`, v.name, v.unit, x, v.number, [v.low, v.high].filter(l => l != null));
      for (const s of x.strings || []) {
        if (!e.strings?.some(y => y.id === s.id)) continue;
        const l = s.cells.map(c => c.percent).filter(p => p != null);
        if (l.length) { const k = `p/${s.id}`; put(k, `${s.name}, percent of new, weakest to strongest`, '%', x, Math.min(...l), [x.battery.warn, x.battery.bad]); const p = want.get(k).p.at(-1); p.max = Math.max(...l); p.avg = Math.min(...l); }
        if (s.amps != null) put(`a/${s.id}`, `${s.name}, float current`, 'A', x, s.amps, []);
      }
    }
    for (const [k, c] of lines) if (!(want.get(k)?.p.length > 1)) { c.el.remove(); lines.delete(k); }
    for (const [k, w] of want) {
      if (w.p.length < 2) continue;
      if (!lines.has(k)) { const c = timeChart(w.title, { format: v => shown(v, w.unit), join: true }); lines.set(k, c); charts.append(c.el); }
      lines.get(k).update(w.p, w.p[0].t, w.p.at(-1).t, { limits: w.lim });
    }
  };
  function draw() {
    const e = find(id);
    if (!e) { swap(top, h('div', { class: 'note bad' }, h('span', {}, 'This equipment does not exist any more.')), h('a', { href: '#server/maintenance' }, 'All equipment')); return; }
    const own = routines(id), fresh = async () => { list = await entries(id); draw(); }, edit = f => () => f(find(id));
    const routine = r => h('tr', {}, h('td', {}, h('strong', {}, r.name), h('div', { class: 'hint' }, often(r))), h('td', { class: r.state === 'late' ? 'fail' : '' }, due(r, data.today), r.job?.ticket ? h('div', { class: 'hint' }, h('a', { href: r.job.link, target: '_blank', rel: 'noopener noreferrer' }, `Ticket ${r.job.ticket}`)) : null, r.job?.error ? h('div', { class: 'hint fail' }, sentence(r.job.error)) : null),
      h('td', {}, r.lastDone ? [state(r.lastLevel), h('div', { class: 'hint' }, day(r.lastDone), r.left ? [', ', h('a', { href: r.left.link, target: '_blank', rel: 'noopener noreferrer' }, `ticket ${r.left.ticket} is open`)] : null)] : h('span', { class: 'muted' }, 'Never done')),
      h('td', {}, h('div', { class: 'actions tight' }, r.kind !== 'ups' && data.may.fill ? button('Fill in', () => go('fill/' + r.id), 'primary', { 'data-k': 'fill-' + r.id }) : null, data.may.edit ? [!r.job && r.state !== 'off' && (r.kind === 'ups' || r.ticket) ? button(r.kind === 'ups' ? 'Test now' : 'Open job now', async () => { await attempt(() => api('POST', `/maintenance/routines/${r.id}/begin`), r.kind === 'ups' ? 'The test begins. Its result is here in a few minutes' : 'The job is open'); await load(); draw(); }, '', { 'data-k': 'begin-' + r.id }) : null, button('Change', () => editRoutine(data.routines.find(x => x.id === r.id), id, draw), '', { 'data-k': 'edit-' + r.id })] : null)));
    swap(top, noteLost(), h('div', { class: 'sechead first' }, h('h2', { class: 'sec' }, e.name), h('span', { class: 'muted' }, [KINDS[e.kind], e.place, e.model].filter(Boolean).join(', ')), h('span', { class: 'sp' }), state(e.level, e.entries > 0)),
      e.gone ? h('div', { class: 'note' }, h('span', {}, 'This equipment was removed. Its logbook stays.'), data.may.edit ? button('Put it back', async () => { if (await attempt(() => api('POST', `/maintenance/equipment/${id}/back`), 'It is back. Its routines have to be made again')) { await load(); draw(); } }) : null) : null,
      e.found.length ? h('div', { class: 'note ' + (e.level === 'bad' ? 'bad' : 'warn') }, h('ul', { class: 'found' }, e.found.map(f => h('li', {}, sentence(f))))) : null,
      e.notes ? h('p', { class: 'steps-text' }, e.notes) : null,
      h('div', { class: 'line' }, data.may.fill && !e.gone ? button('Write a note', () => go(`note/${id}`), '', { 'data-k': 'e-note' }) : null, reportButtons('maintenance-' + id).slice(data.may.edit ? 0 : 1), h('a', { class: 'btn', href: `/api/maintenance/equipment/${id}/csv`, download: '' }, 'CSV'), data.may.edit ? [button('Print label', () => printLabels([id]), '', { 'data-k': 'e-label' }), e.gone ? null : button('Change', edit(x => editEquipment(x, draw)), '', { 'data-k': 'e-edit' }), e.gone ? null : button('Remove', edit(async x => { if (await confirmBox(`Remove ${x.name}`, x.entries ? 'Its routines are deleted. The logbook stays, and you can put it back.' : 'Its routines are deleted too.', 'Remove', true) && await attempt(() => api('DELETE', '/maintenance/equipment/' + id), 'Equipment removed')) { await load(); go(''); } }), 'danger', { 'data-k': 'e-del' })] : null),
      e.gone ? null : panel('Routines', table(['What', 'Due', 'Last time', ''], own.map(routine), 'No routines yet. Add one to get a form and a date.'), ...data.may.edit ? [button('Add routine', () => addRoutine(id, draw), '', { 'data-k': 'r-add' })] : []),
      list ? (e.strings || []).map(s => batteryPanel(e, s, list, fresh)) : null);
    if (!list) return;
    graphs(e);
    swap(bottom, panel('Logbook', list.length ? h('div', { class: 'in log1' }, list.slice(0, shownN).map(x => entry(x, e))) : h('div', { class: 'in muted' }, 'Nothing was entered yet.')), list.length > shownN ? button(`Show more, ${list.length - shownN} left`, () => { shownN += 50; draw(); }, '', { 'data-k': 'more' }) : null);
  }
  return { async tick() {
    await load();
    const e = find(id), now = e ? JSON.stringify([e.entries, e.last, e.level, routines(id).map(r => r.lastDone)]) : '';
    if (!list || now !== seen || lost !== (seen === null)) { if (e) list = await entries(id); seen = now; }
    draw();
  } };
}

// entry is one entry of the logbook.
function entry(x, e) {
  const old = c => [c.values?.map(v => `${v.name} ${answer(v)}`).join(', '), c.strings?.map(s => `${s.name}: ${s.cells.map(y => `${y.n}: ${y.value ?? y.volts ?? ''}`).join(', ')}`).join('; '), c.note && `Note: ${c.note}`, new Date(c.done).getTime() !== new Date(x.at).getTime() && `Time: ${when(c.done)}`].filter(Boolean).join('. ');
  const mine = data.may.edit || data.may.fill && x.account && x.account === data.account;
  return h('article', { class: 'le ' + (x.level || '') }, h('div', { class: 'who' }, h('strong', {}, x.name), h('span', {}, `${when(x.at)}, ${x.by}`), x.level ? state(x.level) : null, x.ticket ? h('a', { href: x.link, target: '_blank', rel: 'noopener noreferrer' }, `Ticket ${x.ticket}`) : null, h('span', { class: 'sp' }), mine && ['form', 'battery', 'note'].includes(x.kind) && !e.gone ? button('Correct', () => go(`correct/${x.equipment}/${x.id}`), 'small', { 'data-k': 'c-' + x.id }) : null),
    x.found?.length ? h('ul', { class: 'found' }, x.found.map(f => h('li', {}, sentence(f)))) : null,
    x.values?.length ? h('dl', { class: 'vals' }, x.values.map(v => h('div', {}, h('dt', {}, v.name), h('dd', {}, fact(answer(v), v.level))))) : null,
    x.strings?.map(s => h('div', { class: 'muted' }, `${s.name}: ${plural(s.cells.length, 'battery', 'batteries')} measured`, (l => l.length ? `, weakest ${shown(Math.min(...l))}%` : '')(s.cells.map(c => c.percent).filter(p => p != null)))),
    x.replaced?.map(r => h('div', {}, `${r.name}: ${r.cells.length === 1 ? 'battery' : 'batteries'} ${r.cells.join(', ')}`)), x.note ? h('p', { class: 'steps-text' }, x.note) : null,
    x.pictures?.length ? h('div', { class: 'pics' }, x.pictures.map(p => h('figure', {}, h('a', { href: `/api/maintenance/pictures/${p.file}`, target: '_blank', rel: 'noopener' }, h('img', { src: `/api/maintenance/pictures/${p.file}?small`, alt: p.what || 'Picture', loading: 'lazy' }))))) : null,
    x.was?.length ? h('details', {}, h('summary', {}, `Corrected ${x.was.length === 1 ? 'once' : `${x.was.length} times`}`), x.was.slice().reverse().map(c => h('div', { class: 'hint' }, `${when(c.at)}, ${c.by}: ${sentence(c.why)} Before: ${old(c)}`))) : null);
}

// formPage opens once and is not drawn again, so that nothing that was typed gets lost.
function formPage(ctx, kind, a, b) {
  const { el } = ctx;
  let page = null, gone = false;
  const show = async () => {
    await load();
    const r = kind === 'fill' ? data.routines.find(x => x.id === a) : null, id = kind === 'fill' ? r?.equipment : a, e = find(id);
    if (!e || kind === 'fill' && !r) { el.replaceChildren(h('div', { class: 'note bad' }, h('span', {}, 'This form does not exist any more.')), h('a', { href: '#server/maintenance' }, 'All equipment')); return; }
    const list = await entries(id), x = kind === 'correct' ? list.find(y => y.id === b) : null;
    if (gone) return;
    page?.close();
    page = fillForm({ data, equipment: e, routine: r || (x && data.routines.find(y => y.id === x.routine)) || null, entries: list, entry: x, cancel: () => go('equipment/' + id), done: sent => { if (sent === null) show(); else go(sent ? 'equipment/' + id : ''); } });
    el.replaceChildren(...[noteLost(), h('div', { class: 'sechead first' }, h('h2', { class: 'sec' }, e.name), h('span', { class: 'muted' }, [KINDS[e.kind], e.place].filter(Boolean).join(', '))), page.el].filter(Boolean));
  };
  return { once: show, close() { gone = true; page?.close(); } };
}

// The pages and their addresses: nothing, equipment/<id>, fill/<routine>, note/<equipment> and correct/<equipment>/<entry>.
export const maintenancePage = {
  open(el, { swap, sub, onerror }) {
    const box = h('div', { class: 'maint' }), ctx = { el: box, swap }, [kind, a, b] = sub || [];
    el.append(box);
    const p = kind === 'equipment' ? equipmentPage(ctx, a) : ['fill', 'note', 'correct'].includes(kind) ? formPage(ctx, kind, a, b) : overview(ctx);
    let timer = 0, closed = false, shownOnce = false;
    const tick = async () => {
      clearTimeout(timer);
      try { await (p.once ? p.once() : p.tick()); shownOnce = true; } catch (e) {
        if (closed) return;
        onerror?.(e);
        if (!shownOnce) box.replaceChildren(h('div', { class: 'note bad', role: 'alert' }, h('span', {}, sentence(e.message)), button('Try again', tick)));
        else if (e.status && e.status !== 401) console.error(e);
      }
      if (!closed && !(p.once && shownOnce)) timer = setTimeout(tick, 15000);
    };
    const online = () => { if (!p.once) tick(); };
    addEventListener('online', online);
    tick();
    return { close() { closed = true; clearTimeout(timer); removeEventListener('online', online); p.close?.(); } };
  },
};
