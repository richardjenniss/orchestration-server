// Linux: installing it on a client, and the ISOs it is installed from.
import { h, api, toast, sentence, bytes, when, button, panel, list, table, meter, field, text, select, check, form, confirmBox } from './ui.js';
import { agentPanels, shellDialog, usersOf, jobCell } from './winagent.js';
import { uploadButton } from './storage.js';

const MIN_DRIVE = 20e9;
const USER = /^[a-z][a-z0-9_-]{0,31}$/, HOST = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/;
const stages = [['waiting', 'Start the client with the installer'], ['installing', 'Install Linux on the drive'], ['starting', 'Start Linux from the drive'], ['ready', 'Linux is ready']];
const active = c => !!c.deploy?.linux && ['waiting', 'installing'].includes(c.deploy.stage);
const key = i => JSON.stringify([i.storage, i.path]);

const helpFor = (c, d) => ({
  waiting: c.online || c.windows?.online ? 'The client restarts now and then loads the installer from this server.' : 'Turn the client on, or restart it. The installation then starts by itself.',
  installing: 'This usually takes 10 to 30 minutes. Keep the client turned on, and press nothing on it.',
  starting: d.linux.agent ? 'The client restarts into Linux. This page shows that it is ready when its agent has connected.' : 'The client restarts into Linux.',
  ready: `Linux runs on the client itself and starts each time, until you choose something else in the boot menu. Sign in as ${d.linux.user} with ssh ${d.linux.user}@${c.windows?.ip || c.name}. Before it starts a changed boot entry, the boot loader asks for the user "root" and the boot loader password.`,
  failed: 'You can start the installation again.',
}[d.stage]);

function progress(c, refresh) {
  const d = c.deploy;
  if (!d?.linux) return null;
  const l = d.linux, at = d.stage === 'failed' ? -1 : stages.findIndex(s => s[0] === d.stage);
  return panel('Installation', h('div', { class: 'in' },
    d.stage === 'failed' ? h('div', { class: 'note bad', role: 'alert' }, h('span', {}, 'The installation did not finish: ' + sentence(d.error)))
      : h('ol', { class: 'stages' }, stages.map(([, name], i) => h('li', { class: i < at || d.stage === 'ready' ? 'done' : i === at ? 'now' : '', 'aria-current': i === at ? 'step' : null }, name))),
    d.stage === 'installing' ? meter(l.step || 'Starting the installer', `${l.percent || 0}%`, (l.percent || 0) / 100) : null,
    h('p', {}, helpFor(c, d)),
    d.stage === 'failed' && l.log ? h('details', {}, h('summary', {}, 'Last lines of the installer'), h('pre', { class: 'out' }, l.log)) : null,
    list([['System', d.name], ['Computer name', l.hostname], ['Administrator', l.user], ['Drive', d.diskName], ['Requested', when(d.started)], ['Last change', when(d.changed)]]),
    d.stage === 'waiting' ? h('div', { class: 'actions' }, button('Cancel installation', async () => {
      try { await api('DELETE', `/clients/${c.id}/linux`); refresh(); } catch (e) { toast(e.message, true); }
    }, 'danger', { 'data-k': 'cancel' })) : null));
}

const files = s => s.storages.filter(t => t.live.online && t.use !== 'backups');
const isosFor = (s, x) => {
  const re = new RegExp(x.file);
  return s.storages.flatMap(t => t.live.isos.filter(i => re.test(i.path.split('/').pop())).map(i => ({ storage: t.id, path: i.path, label: `${i.path.split('/').pop()} (${t.name})` })));
};

// source is the panel that gets the ISO onto a storage of the server.
function source(s, x, refresh) {
  const d = s.linux.download?.system === x.id ? s.linux.download : null, l = files(s), have = isosFor(s, x);
  const web = h('a', { href: `https://github.com/${x.repo}/releases/latest`, target: '_blank', rel: 'noreferrer' }, 'GitHub');
  if (!l.length) return panel('Installer', h('div', { class: 'in' }, h('div', { class: 'note' }, h('span', {}, 'The installer is an ISO of about 800 MB. Add a storage for it first.'), button('Open Storage', () => { location.hash = 'server/storage'; }, 'primary'))));
  const place = l.length > 1 ? select(l[0].id, l.map(t => [t.id, `${t.name} (${bytes(t.live.free)} free)`]), { 'aria-label': 'Storage', 'data-k': 'place', style: 'max-width:280px' }) : null;
  const run = d?.state === 'running';
  return panel('Installer', h('div', { class: 'in' },
    have.length ? list([['On this server', have.map(i => h('div', {}, i.label))]]) : h('p', { style: 'margin-top:0' }, 'The ISO is not on this server yet. Download the newest release, or get it from ', web, ' yourself and upload it here.'),
    run ? meter(d.total ? `Downloading ${d.version}` : 'Looking for the newest release', d.total ? `${bytes(d.done)} of ${bytes(d.total)}` : '', d.total ? d.done / d.total : 0) : null,
    d?.state === 'failed' ? h('div', { class: 'note bad', role: 'alert' }, h('span', {}, 'The download did not finish: ' + sentence(d.error))) : null,
    d?.state === 'done' ? h('p', { class: 'muted' }, `${d.version} was downloaded ${when(d.at)}. ${d.note}`) : null,
    s.settings.router || run ? null : h('p', { class: 'muted' }, 'The download needs the internet. No router is set under Network, so it only works when this server has another connection.'),
    place && !run ? field('Save on', place) : null),
  run ? button('Cancel download', async () => { await api('DELETE', '/linux/download'); refresh(); }, 'danger', { 'data-k': 'stop' })
    : [uploadButton('Upload ISO', s.storages, { accept: ['.iso'], folder: 'linux', one: true, done: async () => { await api('POST', '/storages/rescan'); refresh(); } }),
      button(have.length ? 'Download newest' : 'Download', async () => {
        try { await api('POST', `/linux/${x.id}/download`, { storage: place ? place.value : l[0].id }); } catch (e) { toast(e.message, true); }
        refresh();
      }, have.length ? '' : 'primary', { 'data-k': 'get' })].flat());
}

// passwordProblem says what the hardened system would refuse. The server checks again.
function passwordProblem(p) {
  const kinds = [/[a-z]/, /[A-Z]/, /[0-9]/, /[^a-zA-Z0-9]/].filter(r => r.test(p)).length;
  return p.length < 14 ? 'the password needs at least 14 characters' : kinds < 3 ? 'the password needs three of these: small letters, capital letters, digits, other characters' : '';
}
const secret = () => h('input', { type: 'password', autocomplete: 'new-password', required: true, maxlength: 128 });

function installForm(s, c, x, disks, refresh) {
  const isos = isosFor(s, x).sort((a, b) => b.path.localeCompare(a.path));
  const what = d => `${d.name}: ${d.model || 'drive'}, ${bytes(d.sizeBytes)}`;
  const iso = select(key(isos[0]), isos.map(i => [key(i), i.label]));
  const host = text(HOST.test(c.name) ? c.name : '', { required: true, maxlength: 63 }), user = text('', { required: true, maxlength: 32, placeholder: 'For example: sysadm' });
  const pass = secret(), pass2 = secret(), boot = secret(), boot2 = secret();
  const can = disks.filter(d => d.sizeBytes >= MIN_DRIVE && d.transport !== 'usb');
  const disk = select('', [['', 'Choose a drive'], ...can.map(d => [d.path, what(d)])], { required: true });
  const agent = check('Install the agent', true);
  return form([
    isos.length > 1 ? field('Installer', iso) : null,
    field('Computer name', host, 'Small letters, digits and dashes.'),
    field('Administrator', user, 'The name you sign in with. "admin" and "root" are reserved. There is no password for root, this account uses sudo.'),
    field('Password', pass, 'At least 14 characters, with three of these: small letters, capital letters, digits, other characters. The hardening asks for this.'), field('Repeat password', pass2),
    field('Boot loader password', boot, 'At least 14 characters. Asked only when somebody changes a boot entry at the computer. A normal start does not ask.'), field('Repeat it', boot2),
    field('Drive', disk, disks.some(d => d.transport === 'usb') ? 'Everything on it is erased. It needs at least 20 GB. USB drives are left out, because the hardening turns them off.' : 'Everything on it is erased. It needs at least 20 GB.'),
    field('Agent', h('div', {}, agent), 'Restart, shut down, usage and commands from this server. It only connects out to this server and opens no port.')], async () => {
    const d = disks.find(y => y.path === disk.value), name = host.value.trim().toLowerCase(), who = user.value.trim();
    if (!HOST.test(name)) throw new Error('the computer name can use small letters, digits and dashes');
    if (!USER.test(who)) throw new Error('the administrator\'s name must start with a small letter, and can use small letters, digits, dashes and underscores');
    if (['admin', 'root'].includes(who)) throw new Error(`"${who}" is reserved by Debian. Choose another name`);
    const bad = passwordProblem(pass.value);
    if (bad) throw new Error(bad);
    if (pass.value !== pass2.value) throw new Error('the two passwords are not the same');
    if (boot.value !== boot2.value) throw new Error('the two boot loader passwords are not the same');
    const parts = d.partitions || [];
    if (!await confirmBox('Erase the drive and install Linux', h('div', {}, h('p', {}, `${x.name} will be installed on ${c.name}. Everything on this drive will be erased:`),
      h('ul', {}, h('li', {}, h('b', {}, what(d)), d.serial ? `, serial number ${d.serial}` : '')),
      parts.length ? [h('p', {}, 'It has these partitions now:'), h('ul', {}, parts.map(p => h('li', {}, [p.name, bytes(p.sizeBytes), p.fsType, p.label && `"${p.label}"`].filter(Boolean).join(', '))))] : h('p', {}, 'It has no partitions now.'),
      c.online || c.windows?.online ? h('p', {}, 'The client restarts right away.') : h('p', {}, 'The client is offline. The installation starts the next time it starts from the network or its iPXE drive.')), 'Erase and install', true)) return;
    const [storage, path] = JSON.parse(iso.value);
    await api('POST', `/clients/${c.id}/linux`, { system: x.id, iso: { storage, path }, disk: d.path, bytes: d.sizeBytes, hostname: name, user: who, password: pass.value, grubPassword: boot.value, agent: agent.input.checked });
    for (const i of [pass, pass2, boot, boot2]) i.value = '';
    toast('Installation requested'); refresh();
  }, 'Install Linux');
}

// linuxPC is the page of a client whose own Linux has our agent.
export const linuxPC = {
  open(el, { refresh, swap }) {
    return { update(s, c) { swap(el, agentPanels(s, c, refresh), c.deploy?.stage === 'ready' ? null : progress(c, refresh)); } };
  },
};

// ---- the server's pages ----

export const linuxPCsPage = {
  open(el, { refresh, swap }) {
    let last = null;
    return {
      update(s) {
        last = s;
        const pcs = s.clients.filter(c => c.windows?.linux);
        swap(el, panel('Linux PCs', table(['Client', 'Linux', 'Signed in', 'Last job', ''], pcs.map(c => h('tr', {}, h('td', {}, h('a', { href: `#client/${c.id}/system` }, `${c.id} (${c.name})`)),
          h('td', {}, h('span', { class: 'st' }, h('span', { class: 'dot ' + (c.windows.online ? 'run' : '') }), c.windows.online ? c.windows.os : 'Offline')), h('td', {}, usersOf(c).join(', ')),
          h('td', {}, c.windows.jobs[0] ? [h('div', {}, c.windows.jobs[0].name), jobCell(c.windows.jobs[0])] : ''), h('td', { class: 'num' }, button('Show', () => { location.hash = `client/${c.id}/system`; }, '', { 'data-k': 'pc-' + c.id })))),
        'No PC has the Linux agent yet. Linux that this server installs gets it by itself.'), button('Run command', () => shellDialog(last, [], refresh), 'primary', { disabled: !pcs.length, 'data-k': 'run' })));
      },
    };
  },
};

export const linuxSystemPage = {
  open(el, { refresh, swap }) {
    return {
      update(s) {
        swap(el, s.linux.systems.map(x => [panel(x.name, h('div', { class: 'in' }, h('p', { style: 'margin:0' }, x.about), h('p', { class: 'muted', style: 'margin-bottom:0' }, 'To install it, open the Boot menu of a client, under Settings, and press Install Linux.'))), source(s, x, refresh)]));
      },
    };
  },
};

// deployLinux installs Linux on a drive of the client and shows how that goes.
export const deployLinux = {
  open(el, { refresh, swap }) {
    const top = h('div'), pick = h('div'), src = h('div'), bottom = h('div');
    el.append(top, pick, src, bottom);
    let shown = '', system = '';
    return {
      update(s, c) {
        const systems = s.linux.systems, x = systems.find(y => y.id === system) || systems[0], inv = c.inventory;
        swap(top, progress(c, refresh));
        const busy = active(c);
        const choose = () => h('select', { 'aria-label': 'System', onchange: e => { system = e.target.value; refresh(); } }, systems.map(y => h('option', { value: y.id, selected: y.id === x.id }, y.name)));
        swap(pick, busy ? null : panel('Linux systems', h('div', { class: 'in' }, systems.length > 1 ? choose() : h('b', {}, x.name), h('p', { class: 'muted', style: 'margin-bottom:0' }, x.about + ' Installed on the client\'s own drive, without the hypervisor.'))));
        swap(src, busy ? null : source(s, x, refresh));
        const disks = (inv?.disks || []).filter(d => !d.bootDrive), isos = isosFor(s, x);
        const k = JSON.stringify([x.id, disks, isos, busy, c.deploy?.id, c.deploy?.stage, c.online, !!c.windows?.online]);
        if (k === shown || (shown && !busy && isos.length && bottom.querySelector('form')?.dataset.dirty && !bottom.querySelector('form').dataset.sent)) return;
        shown = k;
        if (busy || !isos.length) return bottom.replaceChildren();
        if (!inv) return bottom.replaceChildren(h('div', { class: 'note' }, 'Installing Linux from here becomes possible after the client has started once from the network or its iPXE drive.'));
        const f = installForm(s, c, x, disks, () => { f.dataset.sent = 1; refresh(); });
        f.addEventListener('input', () => { f.dataset.dirty = 1; });
        bottom.replaceChildren(panel(`Install ${x.short}`, h('div', { class: 'in' }, f)));
      },
    };
  },
};
