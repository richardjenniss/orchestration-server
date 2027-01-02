// Remote terminals: the saved connections on the server, and what a client does with them.
// The server still calls them desktops and rdp, as when RDP was the only kind.
import { h, api, toast, button, panel, table, field, text, select, check, form, modal, confirmBox, duration, sentence } from './ui.js';
import { loadKeyboards } from './keyboard.js';
import { targetPicker, label, count } from './groups.js';

// terminalOf is the remote terminal that a client shows now.
export const terminalOf = c => c.online && c.mode === 'hypervisor' ? c.status?.rdp : null;
export const terminalBusy = c => !!terminalOf(c) && terminalOf(c).state !== 'waiting';

export function terminalState(c) {
  const r = terminalOf(c);
  if (!r) return null;
  return { connected: `Remote terminal ${r.name}`, connecting: `Connecting to ${r.name}`, waiting: `Sign-in for ${r.name}` }[r.state];
}

const endSession = (c, refresh) => button('Disconnect', async () => {
  if (!await confirmBox('Disconnect the remote terminal', 'If a password is saved, the client can connect again. Otherwise the person there sees the sign-in. Programs on the other computer keep running, unless it is set up to end them.', 'Disconnect', true)) return;
  try { await api('POST', `/clients/${c.id}/action`, { action: 'rdp-end' }); toast('The remote terminal is disconnected'); } catch (e) { toast(e.message, true); }
  refresh();
}, '', { 'data-k': 'rdp-end' });

export function terminalNotes(c, refresh) {
  const r = terminalOf(c);
  if (!r) return [];
  if (r.state === 'waiting') {
    if (!r.lastError) return [];
    const saved = c.desktops.find(x => x.id === r.id)?.saved;
    return [h('div', { class: 'note bad' }, h('span', {}, `The remote terminal ${r.name} is not connected: ${sentence(r.lastError)} `, saved ? '' : 'The person at the client can try again in the sign-in form.'), saved ? button('Try again now', async () => {
      try { await api('POST', `/clients/${c.id}/action`, { action: 'rdp-retry' }); toast('The client connects again'); } catch (e) { toast(e.message, true); }
      refresh();
    }, '', { 'data-k': 'rdp-retry' }) : null)];
  }
  const who = r.user ? ` as ${r.user}` : '';
  return [h('div', { class: 'note' }, h('span', {}, r.state === 'connected' ? `This client shows the remote terminal ${r.name} on ${r.host}${who}, for ${duration(r.seconds || 0)}.` : `This client connects to ${r.host}${who}.`), endSession(c, refresh))];
}

// displayPanel has the settings of one client, in its boot menu.
export function displayPanel(c, refresh) {
  const simple = check('Simple picture', c.display.simple), rev = check('The first monitor is on the right', c.display.reversed);
  const f = form([h('p', { style: 'margin-top:0' }, 'The client shows remote terminals with the driver of its graphics chip. Intel and AMD have one. Others use the simple picture by themselves.'),
    field('Graphics', h('div', {}, simple, h('div', { class: 'hint in-check' }, 'If the monitor stays black. It uses one monitor only, in the size that the PC started with.'))),
    field('Monitors', h('div', {}, rev, h('div', { class: 'hint in-check' }, 'With several monitors, if the mouse leaves them on the wrong side.')))], async () => {
    await api('PUT', `/clients/${c.id}/display`, { simple: simple.input.checked, reversed: rev.input.checked });
    delete f.dataset.dirty; toast('Saved for the next connection'); refresh();
  }, 'Save');
  f.addEventListener('input', () => { f.dataset.dirty = 1; });
  return panel('Picture of remote terminals', h('div', { class: 'in' }, f));
}

// ---- kinds ----

const kinds = {
  rdp: ['RDP', 'Windows, and Linux with xrdp'], vnc: ['VNC', 'Macs, Linux and KVM switches'], spice: ['SPICE', 'VMs on Proxmox and other servers with QEMU'], x11: ['X11', 'Desktops and programs of Linux and Unix'],
  x2go: ['X2Go', 'Linux desktops, also over a slow line'], ssh: ['SSH', 'A text terminal'], web: ['Web page', 'One page on the whole screen, like a dashboard'],
};
export const kindName = x => kinds[x.kind]?.[0] || x.kind;
const ports = { rdp: 3389, vnc: 5900, spice: 5900, x11: 22, x2go: 22, ssh: 22 };
// wants says whether a terminal needs a user name and a password.
const wants = x => ({ web: [false, false], x11: [!x.xdmcp, !x.xdmcp], vnc: [false, !x.open], spice: [!!x.vm, !!x.vm || !x.open] }[x.kind] || [true, true]);

// secrecy warns about a connection that others in the network could listen to.
function secrecy(x) {
  if (x.kind === 'vnc' && !x.ssh) return 'Many VNC servers don\'t encrypt the picture and the keys, so others in the network could read them. Turn on SSH if the computer has it.';
  if (x.kind === 'x11' && x.xdmcp) return 'XDMCP encrypts nothing, not even passwords. Use it only in a network that you trust.';
  if (x.kind === 'spice' && !x.vm) return 'A direct SPICE connection is not encrypted. Use it only in a network that you trust.';
  if (x.kind === 'web' && /^http:/i.test(x.url || '')) return 'This page is not encrypted, so others in the network could read what people type into it.';
  return '';
}

// ---- does it answer, and does the sign-in work ----

let checks = {};
// watchChecks asks the server again and again which terminals answer, and returns how to stop that.
function watchChecks(draw) {
  let over = false, timer = 0;
  const go = async () => {
    try { checks = await api('GET', '/desktops/checks'); if (!over) draw(); } catch { /* the next time */ }
    if (!over) timer = setTimeout(go, 30000);
  };
  go();
  return () => { over = true; clearTimeout(timer); };
}
function answers(x) {
  const k = checks[x.id];
  if (!k) return h('span', { class: 'muted' }, !x.host && x.kind !== 'web' ? 'Depends on the address' : 'Checking...');
  return h('div', {}, h('span', { class: 'st', title: `Checked at ${new Date(k.at).toLocaleTimeString()}` }, h('span', { class: 'dot ' + (k.up ? 'run' : '') }), k.up ? 'Answers' : 'No answer'), k.up ? null : h('div', { class: 'muted' }, k.no));
}

// testSignIn signs in once with x. It asks for what is not saved, and does not keep that.
function testSignIn(x, id) {
  const [user, pass] = wants(x), web = x.kind === 'web', secret = () => h('input', { type: 'password', autocomplete: 'new-password', required: true });
  const miss = { host: !web && !x.host && text('', { required: true }), user: user && !x.user && text('', { required: true }), password: pass && !x.password && !x.hasPassword && secret(),
    gatewayUser: x.kind === 'vnc' && x.ssh && !x.gatewayUser && text('', { required: true }), gatewayPassword: x.kind === 'vnc' && x.ssh && !x.gatewayPassword && !x.hasGatewayPassword && secret() };
  const names = { host: 'Computer', user: 'User name', password: 'Password', gatewayUser: 'User name for SSH', gatewayPassword: 'Password for SSH' }, ask = Object.entries(miss).filter(e => e[1]);
  const result = h('div', { role: 'status' });
  const run = async () => {
    result.replaceChildren(h('div', { class: 'note' }, 'Signing in once, please wait...'));
    try {
      const r = await api('POST', `/desktops/test${id ? `?id=${id}` : ''}`, { ...x, ...Object.fromEntries(ask.map(([k, e]) => [k, e.value])), askHost: false, name: x.name || 'Test' });
      result.replaceChildren(h('div', { class: 'note ' + (r.ok ? 'good' : 'bad') }, h('span', { class: 'st' }, h('span', { class: 'dot ' + (r.ok ? 'run' : 'err') }), h('span', {}, r.ok ? r.note || 'The sign-in works.' : sentence(r.note)))));
    } catch (e) { result.replaceChildren(h('div', { class: 'note bad' }, sentence(e.message))); }
  };
  const text1 = h('p', { style: 'margin-top:0' }, `This server connects to ${web ? x.url : x.host || 'the computer'} once${user || pass ? ' and signs in' : ''}. Nobody who works there is disturbed.`);
  const d = modal(`Test ${x.name || 'the sign-in'}`, ask.length ? form([text1, ...ask.map(([k, e]) => field(names[k], e)), h('p', { class: 'muted' }, 'This is only for the test and is not saved.'), result], run, 'Test', [button('Close', () => d.close())])
    : [text1, result, h('div', { class: 'actions' }, button('Test again', run), button('Close', () => d.close(), 'primary'))]);
  if (!ask.length) run();
}

// ---- the form ----

const desktops = { x2go: [['startxfce4', 'Xfce'], ['mate-session', 'MATE'], ['startlxde', 'LXDE'], ['startlxqt', 'LXQt'], ['startplasma-x11', 'KDE Plasma'], ['cinnamon-session', 'Cinnamon'], ['openbox-session', 'Openbox']], x11: [['startxfce4', 'Xfce'], ['mate-session', 'MATE'], ['xterm', 'A text window'], ['firefox', 'Firefox']] };

// edit resolves to the ID of the connection, or null if it was not saved. A new one is for client, if given.
async function edit(s, x, refresh, client) {
  const isNew = !x, kb = await loadKeyboards();
  x = x || { kind: 'rdp', sound: true, groups: [], clients: client ? [client] : [] };
  let id = null;
  const secret = had => h('input', { type: 'password', autocomplete: 'new-password', placeholder: had ? 'Unchanged' : '' });
  const box = (t, on, hint) => { const b = check(t, on); return { b, on: () => b.input.checked, el: h('div', {}, b, hint ? h('div', { class: 'hint in-check' }, hint) : null) }; };
  const name = text(x.name, { required: true, maxlength: 40, placeholder: 'Office server' }), kind = select(x.kind, Object.entries(kinds).map(([k, [n, what]]) => [k, `${n}: ${what}`]), { 'data-k': 'kind' });
  const from = select(x.vm ? 'proxmox' : 'direct', [['direct', 'A SPICE server'], ['proxmox', 'A VM on a Proxmox server']]), vm = text(x.vm, { inputmode: 'numeric', placeholder: '101' });
  const way = select(x.xdmcp ? 'xdmcp' : 'ssh', [['ssh', 'Over SSH, with the account entered here'], ['xdmcp', 'Its own login screen (XDMCP)']]);
  const host = text(x.host, { 'aria-label': 'Computer' }), own = check('The person at the client can enter another address', x.askHost), url = text(x.url, { type: 'url', placeholder: 'https://home.example.com:8123/dashboard' });
  const user = text(x.user, { 'aria-label': 'User name' }), how = select(x.hasPassword ? 'saved' : x.open ? 'none' : 'ask', []), pass = secret(x.hasPassword);
  const ssh = check('Through SSH, which encrypts it', x.ssh), sshHost = text(x.kind === 'vnc' ? x.gateway : ''), sshUser = text(x.kind === 'vnc' ? x.gatewayUser : ''), sshHow = select(x.kind === 'vnc' && x.hasGatewayPassword ? 'saved' : 'ask', [['ask', 'Ask at the client each time'], ['saved', 'Save it here']]), sshPass = secret(x.kind === 'vnc' && x.hasGatewayPassword);
  const rdp = x.kind === 'rdp', gw = text(rdp ? x.gateway : '', { placeholder: 'gateway.example.com' }), gwOwn = check('The gateway needs another account', rdp && !!x.gatewayUser), gwUser = text(rdp ? x.gatewayUser : '', { placeholder: 'User name', 'aria-label': 'User name for the gateway' }), gwPass = secret(rdp && x.hasGatewayPassword);
  if (!gwPass.placeholder) gwPass.placeholder = 'Password';
  const suggest = h('datalist', { id: 'terminal-commands' }), command = text(x.command, { list: 'terminal-commands', maxlength: 250, 'aria-label': 'Start there' }), whole = check('It is a whole desktop with its own windows', x.desktop);
  const layout = select(x.layout || '', [['', 'As in the client\'s console settings'], ...kb.layouts.map(l => [l.id, l.name])]), zoom = select(String(x.zoom || 100), [75, 100, 125, 150, 200, 300].map(n => [String(n), `${n}%`]));
  const sound = box('Play its sound at the client', x.sound), mic = box('Use the client\'s microphone', x.microphone), mons = box('Use all monitors of the client', x.monitors), view = box('Only show it, without the keyboard and mouse', x.viewOnly);
  const usb = box('Show USB drives of the client', x.usbDrives, 'They appear under This PC there. Somebody can copy files to and from them.'), prn = box('Use USB printers of the client', x.printers), old = box('Allow old kinds of encryption', x.oldSsh, 'For switches and other devices that know nothing newer.');
  const driver = text(x.printerDriver, { placeholder: 'MS Publisher Imagesetter' }), who = targetPicker(s, x), warn = h('div', { class: 'note warn' }), place = h('div', { class: 'hint' }), userHint = h('div', { class: 'hint' }), what = h('div', { class: 'hint' });
  const rows = {
    from: field('Connect to', from), vm: field('Number of the VM', vm, 'As it is listed on the Proxmox server. Its display must be SPICE (qxl).'), way: field('How', way),
    host: field('Computer', h('div', {}, host, own, place)), url: field('Address of the page', url, 'People can follow links from there. Saved sign-ins are forgotten when the client restarts or the page is closed.'),
    command: field('Start there', h('div', {}, command, suggest, whole, what)),
    user: field('User name', h('div', {}, user, userHint)), how: field('Password', how), pass: field('Password to save', pass, 'Every client that may use this connection gets it. It is part of a settings backup only if the backup has a password.'),
    ssh: field('Encryption', ssh), sshHost: field('SSH server', sshHost, 'Leave it empty if the computer itself is the SSH server. Otherwise, the connection goes on from there without encryption.'), sshUser: field('User name for SSH', sshUser, 'Leave it empty to ask for it each time.'), sshHow: field('Password for SSH', sshHow), sshPass: field('SSH password to save', sshPass),
    gw: field('Remote Desktop Gateway', gw, 'Only for computers that are behind one.'), gwOwn: field('Gateway account', h('div', {}, gwOwn, h('div', { class: 'line' }, gwUser, gwPass))),
    layout: field('Keyboard layout', layout), zoom: field('Size of the text', zoom), here: field('At the client', h('div', {}, sound.el, mic.el, mons.el, view.el, usb.el, prn.el, old.el)),
    driver: field('Printer driver', driver, 'The name of a driver that is installed on the remote computer. Left empty, it is one for PostScript printers that Windows has already. Other printers need their own.') };
  const show = (e, on) => { e.style.display = on ? '' : 'none'; };
  const value = () => {
    const k = kind.value, v = { kind: k, name: name.value, layout: layout.value, url: url.value, zoom: Number(zoom.value), host: host.value, vm: k === 'spice' && from.value === 'proxmox' ? vm.value.trim() || '0' : '', xdmcp: k === 'x11' && way.value === 'xdmcp',
      user: user.value, open: how.value === 'none', ssh: ssh.input.checked, command: command.value, desktop: whole.input.checked, sound: sound.on(), microphone: mic.on(), monitors: mons.on(), viewOnly: view.on(), usbDrives: usb.on(), printers: prn.on(), oldSsh: old.on(), printerDriver: driver.value };
    v.askHost = own.input.checked && !v.vm && k !== 'web';
    const saved = how.value === 'saved';
    Object.assign(v, { password: saved ? pass.value : '', noPassword: !saved });
    if (k === 'vnc') Object.assign(v, { gateway: sshHost.value, gatewayUser: sshUser.value, gatewayPassword: sshHow.value === 'saved' ? sshPass.value : '', noGatewayPassword: sshHow.value !== 'saved' });
    else if (k === 'rdp') { const o = gw.value.trim() && gwOwn.input.checked; Object.assign(v, { gateway: gw.value, gatewayUser: o ? gwUser.value : '', gatewayPassword: o ? gwPass.value : '' }); }
    return v;
  };
  let lastKind = '';
  const sync = () => {
    const k = kind.value, v = value(), [needUser, needPass] = wants({ ...v, open: false }), any = v.askHost, over = k === 'vnc' && ssh.input.checked;
    const opts = [['ask', 'Ask at the client each time'], ['saved', 'Save it here'], ...(k === 'vnc' || k === 'spice' && !v.vm ? [['none', 'It has no password']] : [])], now = any && how.value === 'saved' ? 'ask' : how.value || (x.hasPassword ? 'saved' : x.open ? 'none' : 'ask');
    how.replaceChildren(...opts.map(([o, l]) => h('option', { value: o, disabled: any && o === 'saved' }, l)));
    how.value = opts.some(o => o[0] === now) ? now : 'ask';
    if (any && sshHow.value === 'saved') sshHow.value = 'ask';
    sshHow.options[1].disabled = any;
    show(rows.from, k === 'spice'); show(rows.vm, !!v.vm); show(rows.way, k === 'x11'); show(rows.host, k !== 'web'); show(own, !v.vm); show(rows.url, k === 'web'); url.required = k === 'web';
    show(rows.command, k === 'x2go' || k === 'x11' && !v.xdmcp); show(whole, k === 'x11');
    show(rows.user, needUser); show(rows.how, needPass); show(rows.pass, needPass && how.value === 'saved');
    show(rows.ssh, k === 'vnc'); for (const r of ['sshHost', 'sshUser', 'sshHow']) show(rows[r], over); show(rows.sshPass, over && sshHow.value === 'saved');
    show(rows.gw, k === 'rdp'); show(rows.gwOwn, k === 'rdp' && !!gw.value.trim()); show(gwUser, gwOwn.input.checked); show(gwPass, gwOwn.input.checked);
    show(rows.zoom, k === 'web' || k === 'ssh');
    const has = { rdp: [sound, mic, mons, usb, prn], vnc: [mons, view], spice: [sound], ssh: [old], x11: v.xdmcp ? [] : [old] }[k] || [];
    for (const b of [sound, mic, mons, view, usb, prn, old]) show(b.el, has.includes(b));
    show(rows.here, has.length > 0); show(rows.driver, k === 'rdp' && prn.on());
    host.placeholder = v.vm ? 'pve.example.com' : k === 'vnc' ? 'mac.example.com' : 'pc7.example.com';
    place.textContent = `Name or IPv4 address, with :port if it is not ${v.vm ? 8006 : v.xdmcp ? 177 : ports[k]}.${k === 'vnc' ? ' A small number like :1 means the screen with that number.' : ''} Clients reach other networks through the router that is set under Network.`;
    user.placeholder = { rdp: 'DOMAIN\\name' }[k] || (v.vm ? 'name@pve' : '');
    userHint.textContent = v.vm ? 'Leave it empty to ask for it each time. An API token works too, like root@pam!terminal with its secret as the password.' : 'Leave it empty to ask for it each time.';
    what.textContent = k === 'x2go' ? 'The command of the desktop that is installed there. The computer needs the package x2goserver. A session goes on there when the client disconnects.' : 'A program, or the command of a desktop. The SSH server there has to allow X11 forwarding.';
    if (k !== lastKind) { suggest.replaceChildren(...(desktops[k] || []).map(([c, n]) => h('option', { value: c }, n))); if (k === 'x2go' && !command.value) command.value = 'startxfce4'; lastKind = k; }
    warn.textContent = secrecy(v); show(warn, !!warn.textContent);
  };
  const f = form([field('Name', name, 'It appears in the boot menu and on the client\'s monitor.'), field('Type', kind), rows.from, rows.way, rows.host, rows.vm, rows.url, rows.command, rows.user, rows.how, rows.pass, rows.ssh, rows.sshHost, rows.sshUser, rows.sshHow, rows.sshPass, warn,
    rows.gw, rows.gwOwn, rows.layout, rows.zoom, rows.here, rows.driver,
    field('Who can use it', who.el, 'It appears in the boot menu of these clients, and in the menu on their own monitor if that is on.')], async () => {
    ({ id } = await api(isNew ? 'POST' : 'PUT', '/desktops' + (isNew ? '' : '/' + x.id), { ...value(), ...who.value }));
    d.close(); toast('Remote terminal saved'); refresh();
  }, 'Save', [button('Cancel', () => d.close()), button('Test', () => {
    const v = value(), same = !isNew && v.kind === x.kind && v.host === x.host && v.user === x.user;
    testSignIn({ ...v, noPassword: false, noGatewayPassword: false, hasPassword: same && x.hasPassword && how.value === 'saved', hasGatewayPassword: same && x.hasGatewayPassword && v.gateway === x.gateway && v.gatewayUser === x.gatewayUser && (v.kind !== 'vnc' || sshHow.value === 'saved') }, x.id);
  }, '', { 'data-k': 'test', title: 'Signs in once with what is entered here' })]);
  f.addEventListener('input', sync); f.addEventListener('change', sync); sync();
  const d = modal(isNew ? 'Add remote terminal' : `Remote terminal ${x.name}`, f);
  d.classList.add('wide');
  name.focus();
  return new Promise(resolve => d.addEventListener('close', () => resolve(id)));
}

const open = (...a) => edit(...a).catch(e => { toast(e.message, true); return null; });
export const terminalText = x => `${x.name}: ${kindName(x)}, ${x.where || 'address entered at the client'}`;
export const addDesktop = (s, client, refresh) => open(s, null, refresh, client);

// desktopChoice is the line of the boot menu for remote terminals. It lists all
// connections of the server, because choosing one allows it for the client.
export function desktopChoice(s, c, refresh, radio, changed) {
  const now = [c.orchestration].find(x => x.startsWith('rdp:'))?.slice(4) || '';
  const pick = select('', [], { 'aria-label': 'Connection' }), hint = h('div', { class: 'hint' });
  let wanted = now || c.desktops[0]?.id || '', known = '';
  const line = radio('choice', 'rdp', 'Remote terminal only', 'A thin client without VMs. To keep VMs running behind it, boot the QEMU hypervisor and choose the remote terminal under Display locally on the Overview page.', !!now), on = line.querySelector('input');
  const say = () => {
    const x = s.desktops.find(y => y.id === pick.value);
    hint.textContent = !x ? '' : !x.asks ? 'The client connects by itself, and keeps trying if the computer can\'t be reached.' : 'Somebody at the client has to sign in, because the account is not saved.';
  };
  const fill = state => {
    s = state;
    const k = JSON.stringify(s.desktops.map(x => [x.id, x.name, x.kind, x.where, x.asks]));
    if (k === known) return;
    known = k;
    const keep = s.desktops.some(x => x.id === wanted) ? wanted : pick.value;
    pick.replaceChildren(...s.desktops.map(x => h('option', { value: x.id }, terminalText(x))));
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
    fill, node: h('div', { class: 'beside' }, line, h('div', { class: 'rdppick' }, h('div', { class: 'actions tight' }, pick, button('Add remote terminal', async () => { if (await add()) { on.checked = true; changed(); } })), hint)),
    // value is the boot choice. With nothing saved yet, it asks for a connection first.
    value: async () => { const id = pick.value || await add(); return id ? 'rdp:' + id : ''; },
  };
}

async function certificates(x, refresh) {
  const text = h('div', {}, h('p', { style: 'margin-top:0' }, 'The certificate or SSH key that a computer shows at the first connection is saved here. Later, clients refuse to connect if it shows another one, because that can be somebody who wants the passwords. Forget them if the computer was set up again.'), h('ul', {}, x.certificates.map(c => h('li', { class: 'mono' }, c))));
  if (!await confirmBox('Saved certificates and keys', text, 'Forget them', true)) return;
  try { await api('DELETE', `/desktops/${x.id}/certificates`); toast('Certificates forgotten'); } catch (e) { toast(e.message, true); }
  refresh();
}

const signInText = x => {
  const [user, pass] = wants(x), over = x.kind === 'vnc' && x.ssh ? `. SSH: ${x.gatewayUser || 'asks for the name'}, ${x.hasGatewayPassword ? 'password saved' : 'asks for the password'}` : '';
  const main = !user && !pass ? x.kind === 'web' ? 'None, or on the page' : x.xdmcp ? 'On its login screen' : 'No password' : !user ? x.hasPassword ? 'Password saved' : 'Asks for the password'
    : x.hasPassword ? `${x.user}, password saved` : x.user ? `${x.user}, asks for the password` : 'Asks for name and password';
  return main + over;
};

export const desktopsPage = {
  open(el, { refresh, swap }) {
    let s = null;
    const draw = () => {
      const now = s.clients.filter(terminalBusy), extras = x => [x.ssh && 'SSH', x.sound && 'sound', x.microphone && 'microphone', x.monitors && 'all monitors', x.viewOnly && 'view only', x.usbDrives && 'USB drives', x.printers && 'printers', x.kind === 'rdp' && x.gateway && 'gateway', x.command].filter(Boolean).join(', ');
      swap(el, h('p', { class: 'lead' }, 'A client can show another computer on its own monitor and become a thin client, while its VMs run in the background. Add the connection here. Then choose it under Display locally on the client\'s page, or let the person choose it in the menu on the client\'s own monitor.'),
        panel('Remote terminals', table(['Name', 'Connects to', 'Service', 'Sign-in', 'Clients', ''], s.desktops.map(x => h('tr', {}, h('td', {}, h('strong', {}, x.name), extras(x) ? h('div', { class: 'muted' }, extras(x)) : null), 
          h('td', {}, kindName(x), h('div', { class: 'muted address' }, x.where || 'Entered at the client'), x.host && x.askHost ? h('div', { class: 'muted' }, 'or another one') : null),
          h('td', { class: 'answers' }, answers(x)), h('td', {}, signInText(x)),
          h('td', {}, x.usedBy.length ? h('span', { title: x.usedBy.map(id => label(s.clients.find(c => c.id === id))).join(', ') }, count(x.usedBy.length, 'client')) : h('span', { class: 'muted' }, 'Nobody')),
          h('td', {}, h('div', { class: 'actions', style: 'margin:0;gap:6px' }, button('Test', () => testSignIn({ ...x }, x.id), '', { 'data-k': 'test-' + x.id, title: 'Signs in once and says whether that works' }), x.certificates.length ? button('Certificates', () => certificates(x, refresh)) : null, button('Edit', () => open(s, x, refresh), '', { 'data-k': 'edit-' + x.id }), button('Delete', async () => {
            if (!await confirmBox('Delete remote terminal', `"${x.name}" is deleted. Clients that display it locally show our status screen then.`, 'Delete', true)) return;
            try { await api('DELETE', '/desktops/' + x.id); toast('Remote terminal deleted'); } catch (e) { toast(e.message, true); }
            refresh();
          }, 'danger'))))), 'None yet.'), button('Add remote terminal', () => open(s, null, refresh), 'primary', { 'data-k': 'add-terminal' })),
        s.desktops.length ? h('p', { class: 'muted' }, 'The dot is green when the service answers this server. Nobody is signed in for that, so no account can be locked. Test signs in once.') : null,
        now.length ? panel('In use now', table(['Client', 'Terminal', 'Computer', 'User', 'For', ''], now.map(c => { const r = terminalOf(c); return h('tr', {}, h('td', {}, h('a', { href: `#client/${c.id}` }, label(c))), h('td', {}, r.name), h('td', { class: 'mono' }, r.host), h('td', {}, r.user),
          h('td', {}, r.state === 'connected' ? duration(r.seconds || 0) : 'Connecting'), h('td', {}, h('div', { class: 'actions', style: 'margin:0' }, endSession(c, refresh)))); }), '')) : null);
    };
    const stop = watchChecks(() => { if (s) draw(); });
    return { close: stop, update(now) { s = now; draw(); } };
  },
};

// ---- Display locally ----

// localTerminal is the remote terminal for the client's own monitor, or undefined.
export const localTerminal = (s, c) => c.terminal ? s.desktops.find(x => x.id === c.terminal) : undefined;

// localDialog asks what the client's own monitor shows: a VM, a remote terminal or nothing.
export function localDialog(s, c, refresh) {
  const was = c.terminal ? 'rdp:' + c.terminal : (v => v ? 'vm:' + v.id : '')(c.vms.find(v => v.local));
  const line = (value, name, hint, dot) => h('label', { class: 'check' }, h('input', { type: 'radio', name: 'show', value, checked: value === was }), h('span', {}, dot || null, name, hint ? h('div', { class: 'hint' }, hint) : null));
  const list = h('fieldset', { class: 'choices' }), note = h('p', { class: 'muted' });
  const draw = keep => {
    const light = x => { const k = checks[x.id]; return k ? h('span', { class: 'dot inline ' + (k.up ? 'run' : ''), title: k.up ? 'The service answers' : k.no }) : null; };
    const chosen = keep ?? list.querySelector('input:checked')?.value ?? was;
    list.replaceChildren(h('legend', {}, 'VMs of this client'), ...(c.vms.length ? c.vms.map(v => line('vm:' + v.id, v.name, v.away ? `It is on ${v.away.name} now.` : '')) : [h('p', { class: 'muted' }, 'This client has no VM.')]),
      h('legend', {}, 'Remote terminals'), ...(s.desktops.length ? s.desktops.map(x => line('rdp:' + x.id, x.name, `${kindName(x)}, ${x.where || 'address entered at the client'}. ${x.asks ? 'The person at the client signs in.' : x.kind === 'web' ? 'It opens by itself.' : 'It connects by itself.'}${checks[x.id]?.up === false ? ` No answer now: ${checks[x.id].no}.` : ''}`, light(x))) : [h('p', { class: 'muted' }, 'None is saved yet.')]),
      button('Add remote terminal', async () => { const id = await addDesktop(s, c.id, () => {}); if (id) { s = await api('GET', '/state'); draw('rdp:' + id); } }, '', { 'data-k': 'add-terminal' }),
      h('legend', {}, 'Nothing'), line('', 'Our status screen', 'VMs keep running, and nobody at the client sees them.'));
    for (const i of list.querySelectorAll('input')) i.checked = i.value === chosen;
    say();
  };
  const say = () => {
    const to = list.querySelector('input:checked')?.value ?? '', r = terminalOf(c), vm = c.vms.find(v => v.local);
    note.textContent = [to.startsWith('rdp:') ? 'The client becomes a thin client. Its VMs keep running in the background, and still start with the PC.' : '', to !== was && terminalBusy(c) ? `The remote terminal ${r.name} is disconnected. Programs on the other computer keep running.` : '', to !== was && !c.terminal && vm && to ? `${vm.name} leaves the monitor and keeps running.` : ''].filter(Boolean).join(' ');
  };
  list.addEventListener('change', say);
  const d = modal('Display locally', form([h('p', { style: 'margin-top:0' }, 'This is what the PC\'s own monitor shows. The keyboard, mouse and sound there belong to it. Ctrl+Alt+F12 switches to our own screen and back.'), list, note], async () => {
    const show = list.querySelector('input:checked')?.value ?? '';
    if (show !== was) await api('PUT', `/clients/${c.id}/local`, { show });
    d.close(); toast(show ? `${(c.vms.find(v => 'vm:' + v.id === show) || s.desktops.find(x => 'rdp:' + x.id === show)).name} is displayed locally` : 'The monitor shows our status screen'); refresh();
  }, 'Save', [button('Cancel', () => d.close())]));
  d.addEventListener('close', watchChecks(() => draw()));
  draw(was);
}
