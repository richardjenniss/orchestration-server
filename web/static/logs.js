// The syslog server's own pages: search in the messages, who sends, and how to set a device up. See syslog.go. The container itself is in services.js.
import { h, swap, api, me, toast, sentence, when, bytes, button, panel, table, field, text, number, select, check, form, modal, confirmBox } from './ui.js';

const levels = [[7, 'All messages'], [5, 'Notices and worse'], [4, 'Warnings and worse'], [3, 'Errors and worse'], [2, 'Critical ones']];
const levelNames = { emerg: 'Emergency', alert: 'Alert', crit: 'Critical', err: 'Error', warning: 'Warning', notice: 'Notice', info: 'Info', debug: 'Debug' };
const ranges = [[3600, 'Last hour'], [86400, 'Last 24 hours'], [7 * 86400, 'Last 7 days'], [30 * 86400, 'Last 30 days'], [-1, 'Everything'], [0, 'From and to']];
const local = t => { const d = new Date(t); return new Date(d - d.getTimezoneOffset() * 60e3).toISOString().slice(0, 19); };
const mono = t => h('span', { class: 'mono' }, t);

// ---- settings, for the deployment and Edit ----

export function logSettings(l) {
  const days = number(l.days, { min: 1, max: 3650 }), gb = number(l.gb, { min: 1, max: 4000 }), silent = number(l.silent, { min: 0, max: 2160 }), nets = text((l.nets || []).join(', '), { placeholder: 'All networks of this server' });
  return { rows: [field('Keep messages for (days)', days), field('Use at most (GB)', gb, 'The oldest days are deleted first. Leave 10 GB of the disk free.'),
    field('Tell me when a device sends nothing for (hours)', silent, '0 turns that off. Single devices can be left out on the page Devices. Who is told is under Notifications.'),
    field('Networks that may send', nets, 'Separated by commas, such as 10.80.0.0/24. Messages from elsewhere are dropped.')],
  get value() { return { days: Number(days.value), gb: Number(gb.value), silent: Number(silent.value), nets: nets.value.split(/[\s,]+/).filter(Boolean) }; } };
}
export const newLogSettings = { days: 90, gb: 40, silent: 24, nets: [] };
export const logSettingsList = l => [['Messages are kept', `For ${l.days} days, with at most ${l.gb} GB`], ['Silent devices', l.silent ? `Reported after ${l.silent} hours without a message` : 'Not reported'], ['May send', l.open.join(', ')], ['Wazuh', l.wazuh ? 'Gets the messages of all devices. Services with the Wazuh agent report there by themselves' : 'Gets the messages as soon as there is a Wazuh on this server']];

// ---- search ----

const unescape = s => s.replace(/\\([\\=|])/g, '$1');
// readable takes out what the table shows already, and reads the CEF format.
function readable(t) {
  const cef = t.match(/CEF:\d+\|((?:[^|\\]|\\.)*)\|((?:[^|\\]|\\.)*)\|(?:[^|\\]|\\.)*\|(.*)$/);
  if (cef) {
    const msg = cef[3].match(/(?:^|[\s|])msg=(.*?)(?=\s[A-Za-z][\w.]*=|$)/), head = cef[3].split(/(?<!\\)\|/), name = head.length > 3 ? head[1] : head[0];
    return [h('span', { class: 'tag' }, unescape(cef[1] === 'Ubiquiti' ? cef[2] : cef[1])), ' ', h('strong', {}, unescape(name)), msg ? ` ${unescape(msg[1])}` : ''];
  }
  return [t.replace(/^(?:1 )?(?:[A-Z][a-z]{2} [ \d]\d \d\d:\d\d:\d\d|\d{4}-\d\d-\d\dT[\d:.]+(?:Z|[+-]\d\d:\d\d)) \S+ /, '')];
}

export function messagesPage() {
  const el = h('div');
  let x = null, lines = [], more = false, until = '', gone = false, asked = 0, busy = false, at = 0, devKey = '';
  const range = select(86400, ranges, { 'aria-label': 'Time' }), from = h('input', { type: 'datetime-local', step: 1, value: local(Date.now() - 86400e3), 'aria-label': 'From' }), to = h('input', { type: 'datetime-local', step: 1, value: local(Date.now()), 'aria-label': 'To' }), own = h('span', { class: 'tlown', style: 'display:none' }, from, h('span', {}, 'to'), to);
  const device = h('select', { 'aria-label': 'Device', style: 'max-width:190px' }, h('option', { value: '' }, 'All devices')), level = select(7, levels, { 'aria-label': 'Severity' }), find = h('input', { type: 'search', style: 'width:180px', placeholder: 'Words in the message', 'aria-label': 'Search the messages' });
  const live = check('Show new ones', true), box = h('div'), info = h('div');
  const query = () => {
    const q = { text: find.value, level: level.value, device: device.value }, r = Number(range.value);
    if (r > 0) q.from = new Date(Date.now() - r * 1000).toISOString();
    if (!r) { q.from = new Date(from.value).toISOString(); q.to = new Date(to.value).toISOString(); }
    return q;
  };
  const names = () => new Map(x.syslog.senders.map(d => [d.address, d.name]));
  const draw = () => {
    const n = names(), dot = l => ['emerg', 'alert', 'crit', 'err'].includes(l) ? 'err' : l === 'warning' ? 'pause' : '';
    const top = box.scrollTop;
    box.replaceChildren(panel('Messages', h('div', { class: 'logs' }, table(['Time', 'Device', 'Severity', 'Message'], lines.map(l => h('tr', {}, h('td', {}, when(l.at)), h('td', { title: l.device }, n.get(l.device) || l.device), h('td', {}, h('span', { class: 'st' }, h('span', { class: 'dot ' + dot(l.level) }), h('span', {}, levelNames[l.level] || l.level))),
      h('td', { class: 'msg' }, h('details', {}, h('summary', {}, readable(l.text)), h('div', { class: 'mono' }, l.text))))), until ? 'Nothing was found yet.' : 'No message fits.'),
    until ? h('p', { class: 'muted in', style: 'margin:0' }, `The search took long, so it stopped at ${until}. Choose a shorter time, or one device.`) : null), more ? button('Show older ones', () => load(true), '', { 'data-k': 'older' }) : null));
    box.scrollTop = top;
  };
  const load = async older => {
    const mine = ++asked; busy = true; at = Date.now();
    try {
      const q = query();
      if (older && lines.length) { const last = lines[lines.length - 1].at; q.to = last; q.skip = lines.filter(l => l.at === last).length; live.input.checked = false; }
      const r = await api('GET', `/services/${x.id}/logs?${new URLSearchParams(q)}`);
      if (gone || mine !== asked) return;
      const same = !older && lines.length === r.lines.length && lines[0]?.at === r.lines[0]?.at && lines[0]?.text === r.lines[0]?.text;
      lines = older ? [...lines, ...r.lines] : r.lines; more = r.more; until = r.until;
      swap(info);
      if (!same || !box.firstChild || !lines.length) draw();
    } catch (e) { if (!gone && mine === asked) { swap(info, h('p', { class: 'fail' }, sentence(e.message))); } } finally { if (mine === asked) busy = false; }
  };
  const again = () => load(false);
  range.addEventListener('change', () => { own.style.display = Number(range.value) ? 'none' : ''; again(); });
  for (const i of [from, to, device, level]) i.addEventListener('change', again);
  let wait; find.addEventListener('input', () => { clearTimeout(wait); wait = setTimeout(again, 400); });
  live.input.addEventListener('change', () => live.input.checked && again());
  const save = h('a', { class: 'btn', download: '' }, 'Download');
  const aim = () => { save.href = `api/services/${x.id}/logs?${new URLSearchParams({ ...query(), file: 1 })}`; };
  for (const e of ['mousedown', 'keydown', 'focus']) save.addEventListener(e, aim);
  save.title = 'The messages that fit, up to 100,000 of them, as a text file';
  el.append(h('div', { class: 'tlbar' }, range, own, device, level, find, h('span', { class: 'sp' }), live, save), info, box);
  return { el, close() { gone = true; }, set(y) {
    x = y; aim();
    const k = JSON.stringify(y.syslog.senders.map(d => [d.address, d.name]));
    if (k !== devKey) { const was = device.value; devKey = k; device.replaceChildren(h('option', { value: '' }, 'All devices'), ...y.syslog.senders.map(d => h('option', { value: d.address }, d.name ? `${d.name} (${d.address})` : d.address))); device.value = was; if (device.value !== was) device.value = ''; if (lines.length) draw(); }
    if (y.status?.state !== 'running' && !box.firstChild) { swap(info, h('p', { class: 'muted' }, 'The syslog server is not running. Start it to search in the messages.')); return; }
    if (info.firstChild?.className === 'muted') swap(info);
    if (!busy && y.status?.state === 'running' && (!box.firstChild && !info.firstChild || live.input.checked && Number(range.value) && !box.querySelector('details[open]') && Date.now() - at > 10000)) again();
  } };
}

// ---- who sends ----

const state = (dot, t) => h('span', { class: 'st' }, h('span', { class: 'dot ' + dot }), h('span', {}, t));

function deviceWindow(x, d, refresh) {
  const name = text(d.own ? d.name : '', { maxlength: 60, placeholder: d.name || d.address }), quiet = check('It may be silent for a long time', d.quiet);
  const w = modal(d.name || d.address, form([d.service ? null : field('Name', name, 'Shown here and in Wazuh. Machines that this server knows already have their name.'), field('Alert', quiet, x.syslog.silent ? 'Then nobody is told when it stops sending.' : 'The alert is turned off for all devices, under Options.')], async () => {
    await api('PUT', `/services/${x.id}/senders/${d.address}`, { name: d.service ? '' : name.value, quiet: quiet.input.checked }); w.close(); toast('Saved'); refresh();
  }, 'Save', [button('Cancel', () => w.close())]));
}

export function logDevicesPanel(x, run, refresh) {
  const l = x.syslog, turn = (r, on) => confirmBox(on ? `Let ${r.name} send its log` : `Stop the log of ${r.name}`, on ? `This adds ${x.name} to the router, under System, Logging, as the action "orchestration". The router then sends its messages except for the debug ones, in the CEF format if its version has it. What it logs now stays as it is.` : 'This removes the action "orchestration" and its rules from the router.', on ? 'Turn on' : 'Turn off')
    .then(async ok => { if (!ok) return; await api('PUT', `/services/${x.id}/router`, { login: r.id, on }); toast(on ? `${r.name} sends its log now` : `${r.name} sends no log to this server any more`); refresh(); }).catch(e => toast(e.message, true));
  return [
    panel('Who sends', h('div', {}, table(['Device', 'Address', 'Last message', 'State', '#On the disk', ''], l.senders.map(d => h('tr', {}, h('td', {}, d.service ? h('a', { href: `#server/services/${d.service}` }, d.name) : d.name || h('span', { class: 'muted' }, 'No name')), h('td', { class: 'mono' }, d.address), h('td', {}, when(d.at)),
      h('td', {}, d.silent ? state('err', 'Silent') : d.quiet ? state('', 'May be silent') : state('run', 'Sends')), h('td', { class: 'num' }, bytes(d.bytes)), h('td', { class: 'num' }, me.readOnly ? null : button('Change', () => deviceWindow(x, d, refresh), '', { 'data-k': 'dev-' + d.address })))),
    l.looked ? 'Nothing has arrived yet. The services of this server connect by themselves.' : 'The devices are listed here in a minute.'), h('p', { class: 'muted in', style: 'margin:0' }, 'The services of this server send their logs here by themselves. While this container is off they keep them, and send them afterwards.'))),
    panel('MikroTik routers', h('div', {}, table(['Router', 'State', ''], l.known.map(r => h('tr', {}, h('td', {}, r.name), h('td', {}, state(r.on ? 'run' : '', r.on ? 'Sends its log to this server' : 'Off')), h('td', { class: 'num' }, button(r.on ? 'Turn off' : 'Turn on', () => turn(r, !r.on), '', { disabled: !run, 'data-k': 'router-' + r.id })))), 'This server has no login for a MikroTik router yet. You add one on the network map, or set the router up by hand as below.'))),
    panel('UniFi', h('div', { class: 'in' }, h('ol', { style: 'margin:0;padding-left:20px' }, h('li', {}, 'In UniFi Network, open Settings, Control Plane, Integrations. Older versions have it under Settings, System.'), h('li', {}, 'Under Activity Logging, choose SIEM Server and the kinds of messages that you want.'), h('li', {}, 'Enter ', mono(x.address), ' as the server and ', mono(l.port), ' as the port, and save.')), h('p', { class: 'hint' }, 'UniFi then sends the CEF format, which Wazuh gets a decoder for from this server.'))),
    panel('MikroTik by hand', h('div', { class: 'in' }, h('p', { style: 'margin-top:0' }, 'In the terminal of the router:'), h('pre', { class: 'mono', style: 'white-space:pre-wrap;margin:0' }, `/system/logging/action/add name=orchestration target=remote remote=${x.address} remote-port=${l.port} remote-protocol=tcp remote-log-format=cef\n${['info', 'warning', 'error', 'critical'].map(t => `/system/logging/add action=orchestration topics=${t}`).join('\n')}`),
      h('p', { class: 'hint' }, 'With an older RouterOS that does not know these words, leave out remote-protocol, and write bsd-syslog=yes in place of remote-log-format=cef. Wazuh then gets no details of the messages.'))),
    panel('Other devices', h('div', { class: 'in' }, h('p', { style: 'margin:0' }, 'Switches, printers, cameras and NAS devices usually have a field for a syslog server. Enter ', mono(x.address), ', port ', mono(l.port), ' with UDP or TCP. If the device can encrypt, use TCP with TLS and port ', mono(l.tlsPort), `. It then needs the certificate of this server, which you can download under Server services.`), h('p', { class: 'hint' }, `Only these networks may send: ${l.open.join(', ')}. You change that under Options.`))),
  ];
}
