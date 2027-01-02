// Zabbix: its own settings, what it measures, and its problems. The service itself is in services.js.
import { h, api, toast, sentence, button, panel, table, field, text, number, select, check, modal, confirmBox, bytes, duration, when } from './ui.js';
import { timeChart } from './chart.js';

const severities = { 2: 'Warning', 3: 'Average', 4: 'High', 5: 'Disaster' };

// settingsForm has the fields of the two windows for the service.
export function settingsForm(z, glpi) {
  const days = number(z.days, { min: 2, max: 366, required: true }), years = number(z.years, { min: 1, max: 20, required: true }), machines = check('Also record the processor, memory and network of your clients and of this server', z.machines),
    severity = select(String(z.severity), [...Object.entries(severities).map(([n, t]) => [n, n === '5' ? t : `${t} or worse`]), ['0', 'Never']]), tickets = check('Open a ticket in GLPI for each of these problems', z.tickets), ports = check('A port that loses its link is a problem', z.ports);
  return {
    rows: [field('Every value is kept for (days)', days), field('Hourly values are kept for (years)', years, 'The lowest, average and highest value of each hour. They need much less space.'), field('Machines', machines),
      field('Alarm from severity', severity, h('span', {}, 'Who hears of it, and how, is under ', h('a', { href: '#server/mail' }, 'Notifications'), '.')), field('Tickets', h('div', {}, tickets, glpi ? null : h('div', { class: 'hint' }, 'Used as soon as this server knows a GLPI.'))),
      field('Switch ports', ports, 'Leave it off when PCs are connected to the switches, because they lose their link each time they are turned off.')],
    get value() { return { days: Number(days.value), years: Number(years.value), machines: machines.input.checked, severity: Number(severity.value), tickets: tickets.input.checked, ports: ports.input.checked }; },
  };
}
export const newSettings = { days: 31, years: 5, machines: true, severity: 3, tickets: false, ports: false };

export const settingsList = z => [['Every value is kept', `For ${z.days} days`], ['Hourly values are kept', z.years === 1 ? 'For one year' : `For ${z.years} years`], ['Clients and this server', z.machines ? 'Recorded' : 'Not recorded'],
  ['Alarms', z.severity ? `For problems of the severity ${severities[z.severity]}${z.severity < 5 ? ' or worse' : ''}${z.tickets ? ', with a ticket in GLPI' : ''}` : 'Never'], ['Switch ports', z.ports ? 'A port that loses its link is a problem' : 'A port that loses its link is no problem']];

// show writes a value with its unit, as Zabbix does.
export function show(v, unit) {
  const n = Number(v), a = Math.abs(n);
  if (v === '' || Number.isNaN(n)) return String(v);
  const round = x => String(Number(x.toFixed(Math.abs(x) >= 100 ? 0 : Math.abs(x) >= 10 ? 1 : 2)));
  if (unit === 'B') return bytes(n);
  if (unit === 'Bps') return bytes(n) + '/s';
  if (unit === 'bps') return a >= 1e9 ? round(n / 1e9) + ' Gbit/s' : a >= 1e6 ? round(n / 1e6) + ' Mbit/s' : a >= 1e3 ? round(n / 1e3) + ' kbit/s' : round(n) + ' bit/s';
  if (unit === 'uptime' || unit === 's' && a >= 60) return duration(n);
  if (unit === 's' && a && a < 1) return round(n * 1000) + ' ms';
  if (unit === 'unixtime') return n ? when(n * 1000) : '';
  return unit === '%' ? round(n) + '%' : `${a >= 1e6 ? n.toLocaleString() : round(n)}${unit ? ' ' + unit : ''}`;
}

const spans = [[1, '1 hour'], [24, '1 day'], [168, '1 week'], [744, '1 month'], [8760, '1 year']];

// valuesWindow lists the newest values of a machine. A click shows the history of one.
export async function valuesWindow(source, name) {
  const box = h('div', {}, h('p', { class: 'muted' }, 'Reading the values...')), graph = h('div'), rows = h('div'), find = text('', { type: 'search', placeholder: 'Find a value', 'aria-label': 'Find a value' });
  const d = modal(`Values of ${name}`, box), path = '/zabbix/' + encodeURIComponent(source);
  d.classList.add('wide');
  let l;
  try { l = (await api('GET', path)).values; } catch (e) { box.replaceChildren(h('p', { class: 'err' }, sentence(e.message))); return; }
  let hours = 24, now = null, turn = 0;
  const open = async x => {
    now = x;
    const my = ++turn, c = timeChart(x.name, { format: v => show(v, x.unit) });
    try {
      const p = await api('GET', `${path}/${x.id}?hours=${hours}`);
      if (my !== turn) return;
      graph.replaceChildren(h('div', { class: 'actions', role: 'group', 'aria-label': 'Time', style: 'margin-bottom:8px' }, spans.map(([n, t]) => button(t, () => { hours = n; open(now); }, '', { 'aria-pressed': String(n === hours) }))), c.el);
      c.update(p, Date.now() - hours * 3600e3, Date.now());
      graph.scrollIntoView({ block: 'nearest' });
    } catch (e) { toast(e.message, true); }
  };
  const draw = () => {
    const f = find.value.trim().toLowerCase(), some = l.filter(x => x.name.toLowerCase().includes(f));
    rows.replaceChildren(table(['Value', '#Now', 'Measured'], some.slice(0, 300).map(x => h('tr', {}, h('td', { style: 'width:55%' }, x.number ? h('button', { type: 'button', class: 'lnk', onclick: () => open(x) }, x.name) : x.name), h('td', { class: 'num' }, x.text || (x.number ? show(x.value, x.unit) : h('span', { title: x.value }, x.value.length > 40 ? x.value.slice(0, 40) + '…' : x.value))), h('td', { style: 'white-space:nowrap' }, when(x.at)))),
      l.length ? 'No value has this in its name.' : 'Zabbix has no values yet. The first ones appear within a few minutes.'), some.length > 300 ? h('p', { class: 'hint' }, `${some.length - 300} more. Type a part of the name to find them.`) : '');
  };
  find.addEventListener('input', draw); draw();
  box.replaceChildren(h('p', { class: 'hint', style: 'margin-top:0' }, 'Click a name to see its history.'), graph, l.length > 12 ? h('div', { style: 'margin-bottom:8px' }, find) : '', rows);
  if (l.length === 1 && l[0].number) open(l[0]);
}

const looks = { off: ['', 'Not measured'], asking: ['pause', 'Being added'], silent: ['err', 'Doesn\'t answer'], new: ['pause', 'Waiting for the first answer'], ok: ['run', 'Measured'], bad: ['err', 'Doesn\'t answer'] };
const dot = (look, t) => h('span', { class: 'st' }, h('span', { class: 'dot ' + look }), h('span', {}, t));

function templateWindow(d, z, refresh) {
  const own = d.template || '', pick = select(d.choice || '', [['', d.choice || !own ? 'What fits, found by asking the device' : `What fits: ${own}`], ['off', 'Don\'t measure it'], ...z.templates.filter(n => / by SNMP$/.test(n)).map(n => [n, n.replace(/ by SNMP$/, '')])]);
  const w = modal(`What Zabbix measures of ${d.name}`, h('form', { onsubmit: async e => {
    e.preventDefault();
    try { await api('PUT', `/zabbix-devices/${d.id}`, { template: pick.value }); w.close(); toast('Saved'); refresh(); } catch (x) { toast(x.message, true); }
  } }, field('Template', pick, 'A template says which values there are and when they are a problem. Values that the new template doesn\'t have are deleted with their history.'), h('div', { class: 'actions' }, button('Cancel', () => w.close()), h('button', { class: 'primary' }, 'Save'))));
}

// measuredPage is what Zabbix records.
export function measuredPage(x, run, refresh) {
  const z = x.zabbix, values = (source, name, n) => button(n ? `${n} value${n === 1 ? '' : 's'}` : 'Values', () => valuesWindow(source, name), '', { disabled: !run || !n, 'data-k': 'val-' + source });
  const drop = async y => {
    if (!await confirmBox('Delete these values', `Everything that Zabbix has recorded of ${y.name} is deleted. This can't be undone.`, 'Delete', true)) return;
    try { await api('DELETE', '/zabbix/' + encodeURIComponent(y.source)); toast('Values deleted'); } catch (e) { toast(e.message, true); }
    refresh();
  };
  const again = async e => {
    const b = e.currentTarget; b.disabled = true;
    try { await api('POST', '/zabbix-round'); toast('Everything is up to date in Zabbix'); } catch (y) { toast(y.message, true); }
    b.disabled = false; refresh();
  };
  const live = z.sources.filter(y => y.on), old = z.sources.filter(y => !y.on);
  return [
    z.error && run ? h('div', { class: 'note warn' }, h('span', {}, `Zabbix can't be reached: ${sentence(z.error)} ${z.waiting ? `${z.waiting.toLocaleString()} values wait here and are stored when it works again.` : ''}`)) : null,
    panel('Problems now', table(['Problem', 'Machine', 'Severity', 'Since'], z.problems.map(p => h('tr', {}, h('td', {}, p.name), h('td', {}, p.host), h('td', {}, severities[p.severity]), h('td', { style: 'white-space:nowrap' }, when(p.since)))), z.worked ? 'None.' : 'Not known yet.'),
      x.url ? h('a', { class: 'btn', href: x.url + '/zabbix.php?action=problem.view', target: '_blank', rel: 'noopener' }, 'Open in Zabbix') : null),
    panel('Network devices', h('div', {}, table(['Device', 'Address', 'State', 'Template', ''], z.devices.map(d => h('tr', {}, h('td', {}, d.name), h('td', { class: 'mono', style: 'white-space:nowrap' }, d.address), h('td', {}, dot(...looks[d.state]), d.error ? h('div', { class: 'hint' }, sentence(d.error)) : null), h('td', {}, d.template.replace(/ by SNMP$/, '')),
      h('td', { class: 'num' }, h('div', { class: 'actions tight' }, values(d.source, d.name, d.values), button('Change', () => templateWindow(d, z, refresh), '', { disabled: !z.templates.length, 'data-k': 'tpl-' + d.id }))))), 'There is no network device with SNMP yet.'),
    h('p', { class: 'hint in' }, 'These are the devices with SNMP from the ', h('a', { href: '#server/glpi' }, 'GLPI page'), ' and the network map. You enter each one only once. Zabbix asks it by itself, and finds its ports, temperatures and fans.')),
    button('Look again', again, '', { disabled: !run, 'data-k': 'again' })),
    panel('Machines and sensors', table(['Name', ''], live.map(y => h('tr', {}, h('td', {}, y.name), h('td', { class: 'num' }, values(y.source, y.name, y.values)))), 'The first values appear a few minutes after the deployment.')),
    old.length ? panel('Not recorded any more', table(['Name', ''], old.map(y => h('tr', {}, h('td', {}, y.name), h('td', { class: 'num' }, h('div', { class: 'actions tight' }, values(y.source, y.name, y.values), button('Delete', () => drop(y), 'danger', { disabled: !run, 'data-k': 'drop-' + y.source })))))), ) : null,
  ];
}
