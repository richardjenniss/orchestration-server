// Remote desktops: the connections on the server, and what a client does with them.
import { h, api, toast, button, panel, table, field, text, select, check, form, modal, confirmBox, duration } from './ui.js';
import { loadKeyboards } from './keyboard.js';
import { targetPicker, label, count } from './groups.js';

// rdpOf is the remote desktop that a client shows now.
export const rdpOf = c => c.online && c.mode === 'hypervisor' ? c.status?.rdp : null;
export const rdpBusy = c => !!rdpOf(c) && rdpOf(c).state !== 'waiting';

export function rdpState(c) {
  const r = rdpOf(c);
  if (!r) return null;
  return { connected: `Remote desktop ${r.name}`, connecting: `Connecting to ${r.name}`, waiting: `Sign-in for ${r.name}` }[r.state];
}

const endSession = (c, refresh) => button('Disconnect', async () => {
  if (!await confirmBox('Disconnect the remote desktop', 'The person at the client sees the sign-in again. Programs on the other computer keep running, unless it is set up to end them.', 'Disconnect', true)) return;
  try { await api('POST', `/clients/${c.id}/action`, { action: 'rdp-end' }); toast('The remote desktop is disconnected'); } catch (e) { toast(e.message, true); }
  refresh();
}, '', { 'data-k': 'rdp-end' });

export function rdpNotes(c, refresh) {
  const r = rdpOf(c);
  if (!r) return [];
  if (r.state === 'waiting') {
    if (!r.lastError) return [];
    const saved = c.desktops.find(x => x.id === r.id)?.saved;
    return [h('div', { class: 'note bad' }, h('span', {}, `The remote desktop ${r.name} is not connected: ${r.lastError}. `, saved ? '' : 'The person at the client can try again in the sign-in form.'), saved ? button('Try again now', async () => {
      try { await api('POST', `/clients/${c.id}/action`, { action: 'rdp-retry' }); toast('The client connects again'); } catch (e) { toast(e.message, true); }
      refresh();
    }, '', { 'data-k': 'rdp-retry' }) : null)];
  }
  const who = r.user ? ` as ${r.user}` : '';
  return [h('div', { class: 'note' }, h('span', {}, r.state === 'connected' ? `This client shows the remote desktop of ${r.host}${who}, for ${duration(r.seconds || 0)}.` : `This client connects to ${r.host}${who}.`), endSession(c, refresh))];
}

// displayPanel has the settings of one client, in its boot menu.
export function displayPanel(c, refresh) {
  const simple = check('Simple picture', c.display.simple), rev = check('The first monitor is on the right', c.display.reversed);
  const f = form([h('p', { style: 'margin-top:0' }, 'The client shows remote desktops with the driver of its graphics chip. Intel and AMD have one. Others use the simple picture by themselves.'),
    field('Graphics', h('div', {}, simple, h('div', { class: 'hint in-check' }, 'If the monitor stays black. It uses one monitor only, in the size that the PC started with.'))),
    field('Monitors', h('div', {}, rev, h('div', { class: 'hint in-check' }, 'With several monitors, if the mouse leaves them on the wrong side.')))], async () => {
    await api('PUT', `/clients/${c.id}/display`, { simple: simple.input.checked, reversed: rev.input.checked });
    delete f.dataset.dirty; toast('Saved for the next connection'); refresh();
  }, 'Save');
  f.addEventListener('input', () => { f.dataset.dirty = 1; });
  return panel('Picture of remote desktops', h('div', { class: 'in' }, f));
}

// edit resolves to the ID of the connection, or null if it was not saved. A new one is for client, if given.
async function edit(s, x, refresh, client) {
  const isNew = !x, kb = await loadKeyboards();
  x = x || { sound: true, groups: [], clients: client ? [client] : [] };
  let id = null;
  const secret = had => h('input', { type: 'password', autocomplete: 'new-password', placeholder: had ? 'Unchanged' : '' });
  const name = text(x.name, { required: true, maxlength: 40, placeholder: 'Office server' }), host = text(x.host, { placeholder: 'pc7.example.com' });
  const own = check('The person at the client can enter another address', x.askHost), user = text(x.user, { placeholder: 'DOMAIN\\name' });
  const how = select(x.hasPassword ? 'saved' : 'ask', [['ask', 'Ask at the client each time'], ['saved', 'Save it here']]), pass = secret(x.hasPassword);
  const gw = text(x.gateway, { placeholder: 'gateway.example.com' }), gwOwn = check('The gateway needs another account', !!x.gatewayUser), gwUser = text(x.gatewayUser, { placeholder: 'User name' }), gwPass = secret(x.hasGatewayPassword);
  if (!x.hasGatewayPassword) gwPass.placeholder = 'Password';
  const layout = select(x.layout || '', [['', 'As in the client\'s console settings'], ...kb.layouts.map(l => [l.id, l.name])]);
  const box = (t, on, hint) => { const b = check(t, on); return { b, el: h('div', {}, b, hint ? h('div', { class: 'hint in-check' }, hint) : null) }; };
  const sound = box('Play its sound at the client', x.sound), mic = box('Use the client\'s microphone', x.microphone), mons = box('Use all monitors of the client', x.monitors);
  const usb = box('Show USB drives of the client', x.usbDrives, 'They appear under This PC there. Somebody can copy files to and from them.'), prn = box('Use USB printers of the client', x.printers);
  const driver = text(x.printerDriver, { placeholder: 'MS Publisher Imagesetter' }), who = targetPicker(s, x);
  const rows = { pass: field('Password to save', pass, 'Every client that may use this connection gets it. It is part of a settings backup only if the backup has a password.'), gwOwn: field('Gateway account', h('div', {}, gwOwn, h('div', { class: 'line' }, gwUser, gwPass))),
    driver: field('Printer driver', driver, 'The name of a driver that is installed on the remote computer. Left empty, it is one for PostScript printers that Windows has already. Other printers need their own.') };
  const sync = () => {
    if (own.input.checked) how.value = 'ask';
    how.disabled = own.input.checked;
    rows.pass.style.display = how.value === 'saved' ? '' : 'none';
    rows.gwOwn.style.display = gw.value.trim() ? '' : 'none';
    gwUser.style.display = gwPass.style.display = gwOwn.input.checked ? '' : 'none';
    rows.driver.style.display = prn.b.input.checked ? '' : 'none';
  };
  const f = form([field('Name', name, 'It appears in the boot menu and on the client\'s monitor.'),
    field('Computer', h('div', {}, host, own), 'Name or IPv4 address, with :port if it is not 3389. Clients reach other networks through the router that is set under Network.'),
    field('User name', user, 'Leave it empty to ask for it each time.'), field('Password', how), rows.pass,
    field('Remote Desktop Gateway', gw, 'Only for computers that are behind one.'), rows.gwOwn,
    field('Keyboard layout', layout), field('At the client', h('div', {}, sound.el, mic.el, mons.el, usb.el, prn.el)), rows.driver,
    field('Who can use it', who.el, 'It appears in the boot menu of these clients, and in the menu on their own monitor if that is on.')], async () => {
    const o = gw.value.trim() && gwOwn.input.checked;
    ({ id } = await api(isNew ? 'POST' : 'PUT', '/desktops' + (isNew ? '' : '/' + x.id), { name: name.value, host: host.value, askHost: own.input.checked, user: user.value, password: how.value === 'saved' ? pass.value : '', noPassword: how.value !== 'saved',
      gateway: gw.value, gatewayUser: o ? gwUser.value : '', gatewayPassword: o ? gwPass.value : '', layout: layout.value, sound: sound.b.input.checked, microphone: mic.b.input.checked, monitors: mons.b.input.checked, usbDrives: usb.b.input.checked, printers: prn.b.input.checked, printerDriver: driver.value, ...who.value }));
    d.close(); toast('Remote desktop saved'); refresh();
  }, 'Save', [button('Cancel', () => d.close())]);
  f.addEventListener('input', sync); f.addEventListener('change', sync); sync();
  const d = modal(isNew ? 'Add remote desktop' : `Remote desktop ${x.name}`, f);
  d.classList.add('wide');
  name.focus();
  return new Promise(resolve => d.addEventListener('close', () => resolve(id)));
}

const open = (...a) => edit(...a).catch(e => { toast(e.message, true); return null; });
export const addDesktop = (s, client, refresh) => open(s, null, refresh, client);

// desktopChoice is the line of the boot menu for remote desktops. It lists all
// connections of the server, because choosing one allows it for the client.
export function desktopChoice(s, c, refresh, radio, changed) {
  const now = [c.orchestration].find(x => x.startsWith('rdp:'))?.slice(4) || '';
  const pick = select('', [], { 'aria-label': 'Connection' }), hint = h('div', { class: 'hint' });
  let wanted = now || c.desktops[0]?.id || '', known = '';
  const line = radio('choice', 'rdp', 'Remote desktop (RDP)', 'Shows the desktop of another computer on this client\'s monitor, as a thin client.', !!now), on = line.querySelector('input');
  const say = () => {
    const x = s.desktops.find(y => y.id === pick.value);
    hint.textContent = !x ? '' : x.hasPassword ? 'The client connects by itself, and keeps trying if the computer can\'t be reached.' : 'Somebody at the client has to sign in, because no password is saved.';
  };
  const fill = state => {
    s = state;
    const k = JSON.stringify(s.desktops.map(x => [x.id, x.name, x.host, x.hasPassword]));
    if (k === known) return;
    known = k;
    const keep = s.desktops.some(x => x.id === wanted) ? wanted : pick.value;
    pick.replaceChildren(...s.desktops.map(x => h('option', { value: x.id }, `${x.name}, ${x.host || 'address entered at the client'}${x.hasPassword ? ', password saved' : ''}`)));
    pick.value = keep;
    if (pick.selectedIndex < 0 && s.desktops.length) pick.selectedIndex = 0;
    pick.hidden = !s.desktops.length;
    say();
  };
  const add = async () => {
    const id = await addDesktop(s, c.id, () => {});
    if (!id) return '';
    wanted = id; known = '';
    fill(await api('GET', '/state'));
    return id;
  };
  pick.addEventListener('change', () => { wanted = pick.value; on.checked = true; say(); changed(); });
  fill(s);
  return {
    fill, node: h('div', { class: 'beside' }, line, h('div', { class: 'rdppick' }, h('div', { class: 'actions tight' }, pick, button('Add connection', async () => { if (await add()) { on.checked = true; changed(); } })), hint)),
    // value is the boot choice. With nothing saved yet, it asks for a connection first.
    value: async () => { const id = pick.value || await add(); return id ? 'rdp:' + id : ''; },
  };
}

async function certificates(x, refresh) {
  const text = h('div', {}, h('p', { style: 'margin-top:0' }, 'The certificate that a computer shows at the first connection is saved here. Later, clients refuse to connect if it shows another one, because that can be somebody who wants the passwords. Forget them if the computer was set up again.'), h('ul', {}, x.certificates.map(c => h('li', { class: 'mono' }, c))));
  if (!await confirmBox('Saved certificates', text, 'Forget them', true)) return;
  try { await api('DELETE', `/desktops/${x.id}/certificates`); toast('Certificates forgotten'); } catch (e) { toast(e.message, true); }
  refresh();
}

export const desktopsPage = {
  open(el, { refresh, swap }) {
    return {
      update(s) {
        const now = s.clients.filter(rdpBusy), extras = x => [x.sound && 'sound', x.microphone && 'microphone', x.monitors && 'all monitors', x.usbDrives && 'USB drives', x.printers && 'printers', x.gateway && 'gateway'].filter(Boolean).join(', ');
        swap(el, h('p', { class: 'lead' }, 'A client can show the desktop of another computer on its own monitor, as a thin client. Add the connection here. Then choose it in the client\'s boot menu, or let the person choose it in the menu on the client\'s own monitor.'),
          panel('Remote desktops', table(['Name', 'Computer', 'Sign-in', 'With', 'Clients', ''], s.desktops.map(x => h('tr', {}, h('td', {}, h('strong', {}, x.name)),
            h('td', {}, h('span', { class: 'mono' }, x.host || 'Entered at the client'), x.host && x.askHost ? h('div', { class: 'muted' }, 'or another one') : null),
            h('td', {}, x.hasPassword ? `${x.user}, with a saved password` : x.user ? `${x.user}, asks for the password` : 'Asks for name and password'), h('td', {}, extras(x) || h('span', { class: 'muted' }, 'Only the picture')),
            h('td', {}, x.usedBy.length ? h('span', { title: x.usedBy.map(id => label(s.clients.find(c => c.id === id))).join(', ') }, count(x.usedBy.length, 'client')) : h('span', { class: 'muted' }, 'Nobody')),
            h('td', {}, h('div', { class: 'actions', style: 'margin:0' }, x.certificates.length ? button('Certificates', () => certificates(x, refresh)) : null, button('Edit', () => open(s, x, refresh)), button('Delete', async () => {
              if (!await confirmBox('Delete remote desktop', `"${x.name}" is deleted. Clients that start it every time go back to the QEMU hypervisor.`, 'Delete', true)) return;
              try { await api('DELETE', '/desktops/' + x.id); toast('Remote desktop deleted'); } catch (e) { toast(e.message, true); }
              refresh();
            }, 'danger'))))), 'None yet.'), button('Add remote desktop', () => open(s, null, refresh), 'primary')),
          now.length ? panel('In use now', table(['Client', 'Computer', 'User', 'For', ''], now.map(c => { const r = rdpOf(c); return h('tr', {}, h('td', {}, h('a', { href: `#client/${c.id}/summary` }, label(c))), h('td', { class: 'mono' }, r.host), h('td', {}, r.user),
            h('td', {}, r.state === 'connected' ? duration(r.seconds || 0) : 'Connecting'), h('td', {}, h('div', { class: 'actions', style: 'margin:0' }, endSession(c, refresh)))); }), '')) : null);
      },
    };
  },
};
