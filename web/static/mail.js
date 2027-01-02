// The form for the mail server, and the clock. Who is told about what is in notify.js.
import { h, api, toast, button, panel, list, field, text, number, select, check, form, modal, confirmBox } from './ui.js';

const ports = { starttls: 587, tls: 465, none: 25 };
export const browserZone = () => Intl.DateTimeFormat().resolvedOptions().timeZone;

export function mailForm(s, refresh, dirty) {
  const m = s.mail || { server: '', port: 587, security: 'starttls', anyCert: false, user: '', from: '', to: [], events: ['backup', 'virus'], storageLimit: 90 };
  const server = text(m.server, { placeholder: 'smtp.example.com', required: true }), port = number(m.port, { min: 1, max: 65535 });
  const security = select(m.security, [['starttls', 'STARTTLS'], ['tls', 'TLS from the start'], ['none', 'None']]), any = check('Accept any certificate', m.anyCert);
  const user = text(m.user), pass = h('input', { type: 'password', autocomplete: 'new-password', placeholder: m.hasPassword ? 'Unchanged' : '' });
  const from = text(m.from, { placeholder: 'orchestration@example.com', required: true }), to = text(m.to.join(', '), { placeholder: 'you@example.com', required: true });
  security.addEventListener('change', () => { if (Object.values(ports).includes(Number(port.value))) port.value = ports[security.value]; });
  const body = () => ({ server: server.value.trim(), port: Number(port.value), security: security.value, anyCert: any.input.checked, user: user.value.trim(), password: pass.value,
    from: from.value.trim(), to: to.value.split(/[\s,;]+/).filter(Boolean), events: m.events, storageLimit: m.storageLimit });
  const f = form([
    panel('Email', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'This server can send you an email when something needs your attention. It needs a way to your mail server: a router, or a second network adapter, both under ', h('a', { href: '#server/network' }, 'Network'), '.'),
      field('Server', server), field('Encryption', h('div', {}, security, any), 'Accept any certificate only for a mail server of your own.'), field('Port', port),
      field('User', user, 'Leave it empty if the mail server needs no sign-in.'), field('Password', pass, 'Many mail services want an app password here.'),
      field('Sender', from), field('Recipients', to, 'Separated by commas.')))], async () => {
    await api('PUT', '/mail', body());
    dirty(false); toast('Email saved'); refresh();
  }, 'Save email', [button('Send test email', async e => {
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

// timeServers chooses whom this server asks for the time. The machines here ask this server.
function timeServers(s, refresh) {
  const l = h('textarea', { rows: 3, spellcheck: 'false', placeholder: s.clock.usual }, s.clock.servers.join('\n'));
  const d = modal('Time servers', form([h('p', { class: 'lead' }, `This server asks these for the time and gives it to the client network. DHCP tells the machines about it. Linux, printers, cameras and switches use that. Windows asks Microsoft instead, until ${s.serverIp} is entered as its time server.`),
    field('Ask', l, 'One on each line. Empty for the usual ones on the internet. Without internet, enter a device that knows the time, such as a router with GPS, or set the clock by hand.')], async () => {
    await api('PUT', '/clock', { zone: s.timeZone || browserZone(), time: 0, servers: l.value.split(/[\s,]+/).filter(Boolean) }); d.close(); toast('Saved'); refresh();
  }, 'Save', [button('Cancel', () => d.close())]));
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
    list([['Time', new Date(s.host.time).toLocaleString([], { timeZone: s.timeZone || 'UTC' })], ['Time zone', s.timeZone || 'UTC, none was chosen yet'], ['Set by', s.clock.unsure ? h('span', { class: 'fail' }, 'No time server answers now') : 'A time server']])),
  wrong ? button('Set the clock from this computer', () => set(true), 'primary') : null,
  s.timeZone !== mine ? button(`Use ${mine}`, () => set(false), wrong ? '' : 'primary') : null,
  button('Time servers', () => timeServers(s, refresh)));
}
