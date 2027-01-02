// The Notifications tab of the server: email about problems, and the clock.
import { h, api, toast, when, button, panel, list, table, field, text, number, select, check, form, confirmBox } from './ui.js';

const kinds = [
  ['backup', 'A scheduled backup failed'], ['virus', 'A virus scan found something'], ['drive', 'A drive is failing'],
  ['firmware', 'The firmware or hardware of a machine needs attention'], ['storage', 'A storage is nearly full'], ['network', 'A network link is at its limit for several minutes'],
  ['internet', 'The internet or DNS stops working for three minutes, and when it works again'],
];
const ports = { starttls: 587, tls: 465, none: 25 };
export const browserZone = () => Intl.DateTimeFormat().resolvedOptions().timeZone;

function mailForm(s, refresh, dirty, prints, printHint) {
  const m = s.mail || { server: '', port: 587, security: 'starttls', anyCert: false, user: '', from: '', to: [], events: ['backup', 'virus'], storageLimit: 90 };
  const server = text(m.server, { placeholder: 'smtp.example.com', required: true }), port = number(m.port, { min: 1, max: 65535 });
  const security = select(m.security, [['starttls', 'STARTTLS'], ['tls', 'TLS from the start'], ['none', 'None']]), any = check('Accept any certificate', m.anyCert);
  const user = text(m.user), pass = h('input', { type: 'password', autocomplete: 'new-password', placeholder: m.hasPassword ? 'Unchanged' : '' });
  const from = text(m.from, { placeholder: 'orchestration@example.com', required: true }), to = text(m.to.join(', '), { placeholder: 'you@example.com', required: true });
  const events = kinds.map(([id, label]) => { const c = check('', m.events.includes(id), { 'aria-label': `Email: ${label}` }); c.id0 = id; return c; });
  const limit = number(m.storageLimit, { min: 50, max: 99 });
  security.addEventListener('change', () => { if (Object.values(ports).includes(Number(port.value))) port.value = ports[security.value]; });
  const body = () => ({ server: server.value.trim(), port: Number(port.value), security: security.value, anyCert: any.input.checked, user: user.value.trim(), password: pass.value,
    from: from.value.trim(), to: to.value.split(/[\s,;]+/).filter(Boolean), events: events.filter(e => e.input.checked).map(e => e.id0), storageLimit: Number(limit.value) });
  const f = form([
    panel('Mail server', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'This server can send you an email when something needs your attention. It needs a way to your mail server: a router, or a second network adapter, both under ', h('a', { href: '#server/network' }, 'Network'), '.'),
      field('Server', server), field('Encryption', h('div', {}, security, any), 'Accept any certificate only for a mail server of your own.'), field('Port', port),
      field('User', user, 'Leave it empty if the mail server needs no sign-in.'), field('Password', pass, 'Many mail services want an app password here.'),
      field('Sender', from), field('Recipients', to, 'Separated by commas.'))),
    panel('Tell me when', [table(['What happened', 'Email', 'Print'], kinds.map(([id, label], i) => h('tr', {}, h('td', {}, label), h('td', {}, events[i]), h('td', {}, prints[id])))),
      h('div', { class: 'in' }, printHint, field('Nearly full means (percent)', limit))])], async () => {
    await api('PUT', '/mail', body());
    dirty(false); toast('Notifications saved'); refresh();
  }, 'Save', [button('Send test email', async e => {
    const b = e.currentTarget; b.disabled = true;
    try { await api('POST', '/mail/test', body()); toast('Test email sent'); } catch (x) { toast(x.message, true); }
    b.disabled = false;
  }), s.mail && button('Turn off email', async () => {
    if (!await confirmBox('Turn off email', 'The mail server, the account and the recipients are deleted from this server.', 'Turn off', true)) return;
    try { await api('DELETE', '/mail'); dirty(false); refresh(); } catch (x) { toast(x.message, true); }
  }, 'danger')]);
  f.addEventListener('input', () => dirty(true));
  return f;
}

// clockPanel also belongs to the schedules, which follow this clock.
export function clockPanel(s, refresh) {
  const mine = browserZone(), off = Math.round((new Date(s.host.time) - Date.now()) / 1000), wrong = Math.abs(off) > 90;
  const set = async time => {
    try { await api('PUT', '/clock', { zone: mine, time: time ? Date.now() : 0 }); toast('Saved'); } catch (e) { toast(e.message, true); }
    refresh();
  };
  return panel('Clock of this server', h('div', { class: 'in' },
    wrong ? h('div', { class: 'note warn' }, h('span', {}, 'The server\'s clock differs from your computer\'s. Schedules would run at the wrong time.')) : null,
    list([['Time', new Date(s.host.time).toLocaleString([], { timeZone: s.timeZone || 'UTC' })], ['Time zone', s.timeZone || 'UTC, none was chosen yet']])),
  wrong ? button('Set the clock from this computer', () => set(true), 'primary') : null,
  s.timeZone !== mine ? button(`Use ${mine}`, () => set(false), wrong ? '' : 'primary') : null);
}

export const mailPage = {
  open(el, { refresh, swap }) {
    let shown = '', edited = false;
    const box = h('div'), clock = h('div');
    el.append(box, clock);
    // What is printed needs no mail server, so these are saved at once.
    let rules = null;
    const printHint = h('p', { class: 'muted plain' });
    const prints = Object.fromEntries(kinds.map(([id, label]) => [id, check('', false, { 'aria-label': `Print: ${label}`, onchange: async e => {
      const on = e.target.checked, events = rules.events.filter(x => x !== id);
      rules = { ...rules, events: on ? [...events, id] : events };
      try { await api('PUT', '/paper-rules', rules); toast('Saved'); } catch (x) { toast(x.message, true); }
      refresh();
    } })]));
    for (const c of Object.values(prints)) c.addEventListener('input', e => e.stopPropagation());
    return {
      update(s) {
        swap(clock, clockPanel({ ...s, host: { ...s.host, time: new Date(Math.floor(new Date(s.host.time) / 60000) * 60000) } }, refresh));
        const has = s.paper.printers.length > 0;
        rules = s.paper.rules;
        for (const [id] of kinds) Object.assign(prints[id].input, { checked: rules.events.includes(id), disabled: !has });
        swap(printHint, has ? 'What is printed is saved as soon as you tick it, and works without email. Problems that come within two minutes share a page.' : ['To print too, set up a printer under ', h('a', { href: '#server/printer' }, 'Printer'), '.']);
        const key = JSON.stringify(s.mail);
        if (key === shown || edited) return;
        shown = key;
        box.replaceChildren(mailForm(s, refresh, x => { edited = x; }, prints, printHint));
      },
    };
  },
};
