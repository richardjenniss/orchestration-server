// Notifications: who is told about which problem, and by which way. The mail server's form is in mail.js.
import { h, api, toast, when, button, iconButton, panel, list, table, field, text, number, select, check, form, sentence } from './ui.js';
import { mailForm, clockPanel } from './mail.js';

const kinds = [
  ['backup', 'A scheduled backup failed'], ['virus', 'A virus scan found something'], ['drive', 'A drive is failing'],
  ['firmware', 'The firmware or hardware of a machine needs attention'], ['storage', 'A storage is nearly full'], ['network', 'A network link is at its limit for several minutes'],
  ['internet', 'The internet or DNS stops working for three minutes'], ['power', 'A power cut, or a UPS needs attention'],
  ['smoke', 'A sensor detects smoke, gas or water'], ['climate', 'A temperature or another measured value is outside its limits'],
  ['server', 'A Windows Server differs from its template'],
  ['vulns', 'A machine has an urgent vulnerability, or its support ends'],
  ['zabbix', 'Zabbix finds a problem, or can\'t be reached'],
  ['door', 'A sensor at a door or window asks for a notice'], ['motion', 'A motion or presence sensor asks for a notice'], ['button', 'A button asks for a notice'], ['badge', 'A reader for badges asks for a notice'], ['sensor', 'A sensor is gone, or its battery is low'], ['maintenance', 'Maintenance is late, or found something that needs attention'], ['logs', 'A device stopped sending to the syslog server'],
];
const ways = [['text', 'Text'], ['telegram', 'Telegram'], ['teams', 'Teams'], ['webhook', 'Webhook']];
const wayNames = { text: 'Text message', telegram: 'Telegram', teams: 'Teams', webhook: 'Webhook', email: 'Email' };
const isOn = (n, way) => way === 'text' ? n.modem.on || n.twilio.on : n[way].on;
const up = ['M12 19V5', 'M6 11l6-6 6 6'], down = ['M12 5v14', 'M6 13l6 6 6-6'], cross = ['M6 6l12 12', 'M18 6L6 18'];

// settings is what the server takes. Secrets that it has already stay out.
const settings = n => ({ modem: n.modem, twilio: n.twilio, telegram: n.telegram, teams: n.teams, webhook: n.webhook, people: n.people, rules: n.rules, names: n.names,
  quiet: n.quiet, escalate: n.escalate, maxTexts: n.maxTexts, guard: n.guard, storageLimit: n.storageLimit });

const test = (way, person, label) => button(label, async e => {
  const b = e.currentTarget; b.disabled = true;
  try { const r = await api('POST', '/notify/test', { way, person }); toast(r.via ? `Test sent by ${r.via === 'modem' ? 'the modem' : r.via}` : 'Test sent'); } catch (x) { toast(x.message, true); }
  b.disabled = false;
});

// ---- alerts ----

function toldText(a, n) {
  const last = new Map();
  for (const t of a.told) if (t.what === 'problem' && t.state !== 'canceled') last.set(t.way + t.person, t);
  return [...last.values()].map(t => {
    const who = n.people.find(p => p.id === t.person)?.name, name = wayNames[t.way] + (who ? ` to ${who}` : '') + (t.via ? ` (${t.via})` : '');
    return h('div', {}, t.state === 'sent' ? `${name}, ${when(t.at)}` : [h('span', { class: t.error ? 'failed' : 'muted' }, t.state === 'failed' ? `${name} failed` : t.tries ? `${name} failed, is tried again` : `${name} is on its way`), t.error ? h('div', { class: 'hint' }, sentence(t.error)) : null]);
  });
}

function alarmsPanel(n, refresh) {
  const rows = n.alarms.map(a => {
    const open = !a.taken && !a.over, subjects = a.items.slice(0, 3).map(i => h('div', {}, i.subject));
    const state = a.over ? `Over since ${when(a.over)}` : a.taken ? `${a.takenBy === 'system' ? 'Somebody' : a.takenBy} takes care of it, ${when(a.taken)}` : !a.sent ? `Is sent ${when(a.send)}` : 'Open';
    return h('tr', {}, h('td', {}, when(a.items[0].at)), h('td', {}, subjects, a.items.length > 3 ? h('div', { class: 'muted' }, `and ${a.items.length - 3} more`) : null, a.urgent ? h('div', { class: 'hint' }, 'Urgent') : null),
      h('td', {}, toldText(a, n)), h('td', {}, state),
      h('td', {}, open ? button('I\'ve got it', async () => { try { await api('POST', `/notify/alarms/${a.id}/take`); toast('Nobody else will be told'); } catch (x) { toast(x.message, true); } refresh(); }) : null));
  });
  return panel('Last alerts', table(['When', 'What', 'Who was told', 'State', ''], rows, 'No alerts yet. What goes only by email or to the printer is in the task history.'));
}

// ---- who is told about what ----

function rulesForm(s, refresh, dirty) {
  const n = s.notify, printer = s.paper.printers.length > 0;
  const box = (label, on, off) => check('', on, { 'aria-label': label, disabled: !!off, title: off || null });
  const rows = kinds.map(([id, label]) => {
    const r = n.rules[id] || { urgent: false, ways: [] };
    return { id, label, urgent: box(`Urgent: ${label}`, r.urgent), ways: ways.map(([w, name]) => [w, box(`${name}: ${label}`, r.ways.includes(w), isOn(n, w) ? '' : `${name} is not set up`)]),
      mail: box(`Email: ${label}`, s.mail?.events.includes(id), s.mail ? '' : 'Email is not set up'), print: box(`Print: ${label}`, s.paper.rules.events.includes(id), printer ? '' : 'No printer is set up') };
  });
  const limit = number(n.storageLimit, { min: 50, max: 99 });

  // People, in the order in which they are told.
  let people = n.people.map(p => ({ ...p }));
  const list0 = h('div'), selects = [];
  const chats = (p, l) => { const o = [['', 'None'], ...l.map(c => [c.id, c.name || c.id])]; if (p.chat && !l.some(c => c.id === p.chat)) o.push([p.chat, 'Connected']); return o; };
  let found = n.chats;
  const changed = () => { dirty(true); draw(); };
  const draw = () => {
    selects.length = 0;
    list0.replaceChildren(people.length ? table(['', 'Name', 'Mobile number', ...(n.telegram.on ? ['Telegram chat'] : []), ''], people.map((p, i) => {
      const chat = select(p.chat, chats(p, found), { 'aria-label': `Telegram chat of person ${i + 1}`, onchange: e => { p.chat = e.target.value; } });
      selects.push([p, chat]);
      const move = d => () => { [people[i], people[i + d]] = [people[i + d], people[i]]; changed(); };
      return h('tr', {}, h('td', { class: 'num' }, `${i + 1}.`), h('td', {}, text(p.name, { 'aria-label': `Name of person ${i + 1}`, required: true, oninput: e => { p.name = e.target.value; } })),
        h('td', {}, text(p.phone, { type: 'tel', 'aria-label': `Mobile number of person ${i + 1}`, placeholder: '604 555 0123', oninput: e => { p.phone = e.target.value; } })),
        n.telegram.on ? h('td', {}, chat) : null,
        h('td', {}, h('div', { class: 'actions tight' }, iconButton('Move up', up, move(-1), '', { disabled: i === 0 }), iconButton('Move down', down, move(1), '', { disabled: i === people.length - 1 }), iconButton('Remove', cross, () => { people.splice(i, 1); changed(); }),
          p.id && isOn(n, 'text') && p.phone ? test('text', p.id, 'Test text') : null, p.id && n.telegram.on && p.chat ? test('telegram', p.id, 'Test Telegram') : null)));
    })) : h('p', { class: 'muted plain in' }, 'Nobody yet. Text messages and Telegram need at least one person.'));
  };
  draw();

  const escalate = number(n.escalate, { min: 0, max: 1440 }), names = check('Put names of machines and storages into the messages', n.names);
  const quiet = check('Hold back what is not urgent', n.quiet.on), from = h('input', { type: 'time', value: n.quiet.from, 'aria-label': 'From' }), to = h('input', { type: 'time', value: n.quiet.to, 'aria-label': 'To' });
  const max = number(n.maxTexts, { min: 1, max: 1000 });
  const guard = select(String(n.guard.client), [['0', 'None'], ...s.clients.map(c => [String(c.id), `${c.id} (${c.name})`])]), minutes = number(n.guard.minutes, { min: 5, max: 1440 });
  const online = n.telegram.on || n.twilio.on || n.teams.on || n.webhook.on;
  const link = (l, t) => h('a', { href: '#server/' + l }, t);

  const f = form([
    panel('Who is told about what', [
      h('div', { class: 'in' }, h('p', { class: 'lead' }, 'A way can be ticked once it is set up under ', link('mail/ways', 'Ways to send'), ', and printing once there is a ', link('printer', 'Printer'), '. When a way fails, another one is used.')),
      table(['What happened', 'Urgent', ...ways.map(w => w[1]), 'Email', 'Print'], rows.map(r => h('tr', {}, h('td', {}, r.label), h('td', {}, r.urgent), r.ways.map(w => h('td', {}, w[1])), h('td', {}, r.mail), h('td', {}, r.print)))),
      h('div', { class: 'in' }, field('Nearly full means (percent)', limit))]),
    panel('People', list0, button('Add person', () => { people.push({ id: '', name: '', phone: '', chat: '' }); changed(); })),
    panel('When', h('div', { class: 'in' },
      field('Tell the next person after', h('div', { class: 'actions tight' }, escalate, 'minutes'), 'The first person on the list is told at once. If an alert is urgent and nobody answers that they\'ve got it, the next one follows. With 0, everybody is told at once.'),
      field('Quiet hours', h('div', {}, quiet, h('div', { class: 'actions tight' }, from, 'to', to)), `Then it is sent when the quiet hours end. This doesn't change email and printing. Time zone: ${s.timeZone || 'UTC, choose yours below'}.`),
      field('Most text messages in 24 hours', max, `Keeps a fault from using up your plan. Sent in the last 24 hours: ${n.textsToday}.`),
      field('Names', names, 'These messages pass through other companies. Without names they say, for example, "A drive has a problem (client 101)".'))),
    panel('If this server fails', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'A server that is dead can\'t send anything. One client can watch it and tell everybody on the list. It has to run our Linux and reach the internet, and the modem doesn\'t help here because it is plugged into this server.'),
      field('Client that watches', guard, n.guard.client ? !online ? 'Nothing can be sent. Set up Twilio, Telegram, Teams or a webhook.' : n.guarding ? 'It is watching now.' : 'It is not watching now, because it is off, runs something else, or has no one to tell.' : online ? null : 'This needs Twilio, Telegram, Teams or a webhook.'),
      field('Tell after', h('div', { class: 'actions tight' }, minutes, 'minutes without this server')))),
  ], async () => {
    const rules = Object.fromEntries(rows.map(r => [r.id, { urgent: r.urgent.input.checked, ways: r.ways.filter(w => w[1].input.checked).map(w => w[0]) }]));
    await api('PUT', '/notify', { ...settings(n), rules, people, escalate: Number(escalate.value), names: names.input.checked, quiet: { on: quiet.input.checked, from: from.value, to: to.value }, maxTexts: Number(max.value),
      guard: { client: Number(guard.value), minutes: Number(minutes.value) }, storageLimit: Number(limit.value) });
    const { hasPassword, ...mail } = s.mail || {};
    const ticked = k => rows.filter(r => r[k].input.checked).map(r => r.id);
    if (s.mail && ticked('mail').join() !== kinds.map(k => k[0]).filter(k => s.mail.events.includes(k)).join()) await api('PUT', '/mail', { ...mail, events: ticked('mail') });
    if (printer && ticked('print').join() !== kinds.map(k => k[0]).filter(k => s.paper.rules.events.includes(k)).join()) await api('PUT', '/paper-rules', { ...s.paper.rules, events: ticked('print') });
    dirty(false); toast('Notifications saved'); refresh();
  });
  for (const t of ['input', 'change']) f.addEventListener(t, () => dirty(true));
  // A chat that has just written to the bot can be chosen without leaving the form.
  f.found = l => {
    if (JSON.stringify(l) === JSON.stringify(found)) return;
    found = l;
    for (const [p, e] of selects) { e.replaceChildren(...chats(p, l).map(([v, t]) => h('option', { value: v }, t))); e.value = p.chat; }
  };
  return f;
}

// keyOf is what a form depends on, without what changes by itself.
const keyOf = s => JSON.stringify([settings(s.notify), s.notify.guarding, s.mail, s.paper.rules, s.paper.printers.length, s.timeZone, s.clients.map(c => [c.id, c.name])]);

export const notifyPage = {
  open(el, { refresh, swap }) {
    let shown = '', edited = false, f = null;
    const alarms = h('div'), box = h('div'), clock = h('div');
    el.append(alarms, box, clock);
    return {
      update(s) {
        swap(alarms, alarmsPanel(s.notify, refresh));
        swap(clock, clockPanel({ ...s, host: { ...s.host, time: new Date(Math.floor(new Date(s.host.time) / 60000) * 60000) } }, refresh));
        f?.found(s.notify.chats);
        const key = keyOf(s);
        if (key === shown || edited) return;
        shown = key;
        f = rulesForm(s, refresh, x => { edited = x; });
        box.replaceChildren(f);
      },
    };
  },
};

// ---- the ways ----

const secret = (has, attrs = {}) => h('input', { type: 'password', autocomplete: 'new-password', placeholder: has ? 'Unchanged' : '', ...attrs });
const steps = (...l) => h('ol', { class: 'howto' }, l.map(x => h('li', {}, x)));
const out = (url, t) => h('a', { href: url, target: '_blank', rel: 'noreferrer' }, t);

function modemState(n) {
  const m = n.modemStatus;
  if (!n.modem.on) return null;
  if (n.errors.text) return h('div', { class: 'note bad' }, h('span', {}, sentence(n.errors.text)));
  return h('div', {}, m.problem ? h('div', { class: 'note warn' }, h('span', {}, sentence(m.problem))) : null,
    m.found ? list([['Modem', m.model || 'Unknown'], ['Network', m.operator ? `${m.operator}${m.tech ? `, ${m.tech}` : ''}` : 'None'], ['Signal', `${m.signal}%`], m.ready && ['4G only', m.only4G ? 'Yes' : 'No. Texts may stop when your network turns 3G off'], m.number && ['Own number', m.number]]) : m.problem ? null : h('p', { class: 'muted plain' }, 'Looking for the modem...'));
}

function waysForm(n, refresh, dirty) {
  const part = (title, on, intro, ...rows) => {
    const c = check('Use this', on), more = h('div', { hidden: !on }, rows);
    c.input.addEventListener('change', () => { more.hidden = !c.input.checked; });
    return { on: c.input, el: panel(title, h('div', { class: 'in' }, h('p', { class: 'lead' }, intro), c, more)) };
  };
  const live = h('div'), botLive = h('div'), twilioLive = h('div');
  const pin = secret(n.hasPin, { inputmode: 'numeric' });
  const modem = part('Text messages with a modem', n.modem.on, 'A USB cellular modem with its own SIM card, plugged into this server. It works without the internet. If the modem allows it, it is kept on 4G, because 3G is being switched off.',
    live, field('PIN of the SIM card', pin, 'Leave it empty if the card has none.'));
  const sid = text(n.twilio.sid, { placeholder: 'AC...' }), token = secret(n.hasTwilio), from = text(n.twilio.from, { type: 'tel', placeholder: '+1 604 555 0123' });
  const twilio = part('Text messages with Twilio', n.twilio.on, 'An online service that needs no modem, but the internet. It costs a little for each message. With a modem too, it is used only when the modem fails.',
    twilioLive, field('Account SID', sid, [out('https://console.twilio.com', 'console.twilio.com'), ' shows it together with the auth token.']), field('Auth token', token), field('Your Twilio number', from));
  const bot = secret(n.hasBot, { placeholder: n.hasBot ? 'Unchanged' : '123456789:ABC...' });
  const telegram = part('Telegram', n.telegram.on, 'Free, and has a button to answer with. It needs the internet.',
    steps('In Telegram, write to @BotFather and send /newbot. It gives you a token.', 'Enter the token here and save.', 'Write anything to your new bot, or add it to a group and write /status there.', ['Choose that chat for a person under ', h('a', { href: '#server/mail' }, 'Notifications'), '.']),
    botLive, field('Token', bot));
  const teamsHook = secret(n.hasTeams);
  const teams = part('Teams', n.teams.on, 'Posts into a channel. It needs the internet.',
    steps('In Teams, open the menu of the channel and choose Workflows.', 'Choose the template that posts to a channel when a webhook request is received.', 'Copy the address it shows at the end.'),
    field('Address of the workflow', teamsHook, 'Keep it to yourself: whoever has it can post there.'));
  const hook = secret(n.hasWebhook, { placeholder: n.hasWebhook ? 'Unchanged' : 'https://...' }), sign = secret(n.hasSecret);
  const webhook = part('Webhook', n.webhook.on, 'For Slack, Discord, Home Assistant, Node-RED and other programs. They get each message as JSON.',
    field('Address', hook), field('Secret', sign, 'Optional. Each message is then signed with HMAC-SHA256 in the header X-Orchestration-Signature. Enter it again when you change the address.'));
  const all = [modem, twilio, telegram, teams, webhook];
  const f = form(all.map(x => x.el), async () => {
    await api('PUT', '/notify', { ...settings(n), modem: { on: modem.on.checked, simPin: pin.value.trim() }, twilio: { on: twilio.on.checked, sid: sid.value.trim(), token: token.value.trim(), from: from.value.trim() },
      telegram: { on: telegram.on.checked, token: bot.value.trim() }, teams: { on: teams.on.checked, hookSecret: teamsHook.value.trim() }, webhook: { on: webhook.on.checked, hookSecret: hook.value.trim(), secret: sign.value } });
    dirty(false); toast('Saved'); refresh();
  }, 'Save', [n.teams.on && test('teams', '', 'Test Teams'), n.webhook.on && test('webhook', '', 'Test webhook')]);
  f.querySelector('.actions').before(h('p', { class: 'muted plain' }, 'Turning a way off deletes its password or token. Texts and Telegram are tested beside each person under Notifications.'));
  for (const t of ['input', 'change']) f.addEventListener(t, () => dirty(true));
  f.live = (x, swap) => {
    swap(live, h('div', {}, modemState(x)));
    swap(twilioLive, h('div', {}, x.errors.twilio && x.twilio.on ? h('div', { class: 'note bad' }, h('span', {}, sentence(x.errors.twilio))) : null));
    swap(botLive, h('div', {}, !x.telegram.on ? null : x.errors.telegram ? h('div', { class: 'note bad' }, h('span', {}, sentence(x.errors.telegram))) : x.bot ? h('p', { class: 'plain' }, 'Your bot: ', out(`https://t.me/${x.bot}`, `@${x.bot}`), x.chats.length ? `. New chats: ${x.chats.map(c => c.name || c.id).join(', ')}.` : '.') : h('p', { class: 'muted plain' }, 'Connecting...')));
  };
  return f;
}

export const waysPage = {
  open(el, { refresh, swap }) {
    let shown = '', edited = false, f = null, mailShown = '', mailEdited = false;
    const box = h('div'), mail = h('div');
    el.append(box, mail);
    return {
      update(s) {
        const n = s.notify, key = JSON.stringify([settings(n), n.hasPin, n.hasTwilio, n.hasBot, n.hasTeams, n.hasWebhook, n.hasSecret]), mailKey = JSON.stringify(s.mail);
        if (key !== shown && !edited) { shown = key; f = waysForm(n, refresh, x => { edited = x; }); box.replaceChildren(f); }
        f.live(n, swap);
        if (mailKey !== mailShown && !mailEdited) { mailShown = mailKey; mail.replaceChildren(mailForm(s, refresh, x => { mailEdited = x; })); }
      },
    };
  },
};
