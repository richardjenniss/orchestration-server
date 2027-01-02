// Linux: installing it on a client, and the ISOs it is installed from.
import { h, api, toast, sentence, bytes, when, button, panel, list, table, meter, field, text, select, check, form, modal, confirmBox } from './ui.js';
import { agentDialog, agentPanels, shellDialog, updatesDialog, packagesDialog, setupDialog, jobCell, usersOf } from './winagent.js';
import { stagesPart, notesPart, stepButtons, finishing, confirmErase, confirmEraseVM, driveName, diskName, targetsOf, noTarget, installsPanel } from './deploy.js';
import { uploadButton } from './storage.js';

const MIN_DRIVE = 20e9;
const USER = /^[a-z][a-z0-9_-]{0,31}$/, HOST = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/;
const active = c => !!c.deploy?.linux && ['waiting', 'installing'].includes(c.deploy.stage);
const key = i => JSON.stringify([i.storage, i.path]);

const helpFor = (c, d) => ({
  waiting: d.vm ? c.online ? 'The client gets ready.' : 'Turn the client on, or restart it. The installation then starts by itself.' : c.online || c.windows?.online ? 'The client restarts now and then loads the installer from this server.' : 'Turn the client on, or restart it. The installation then starts by itself.',
  installing: 'This usually takes 10 to 30 minutes. Keep the client turned on, and press nothing on it.',
  starting: d.vm ? 'The VM starts Linux from its drive. This page shows that it is ready when its agent has connected.' : d.linux.agent ? 'The client restarts into Linux. This page shows that it is ready when its agent has connected.' : 'The client restarts into Linux.',
  finishing: 'Linux can be used already. It restarts by itself when updates need it.',
  ready: d.vm ? `Linux runs in the VM ${d.vm.name}, which starts together with the client. Open the console, or sign in as ${d.linux.user} with ssh ${d.linux.user}@${d.linux.address || c.windows?.ip || d.linux.hostname}.` : `Linux runs on the client itself and starts each time, until you choose something else in the boot menu. Sign in as ${d.linux.user} with ssh ${d.linux.user}@${d.linux.address || c.windows?.ip || c.name}. Before it starts a changed boot entry, the boot loader asks for the user "root" and the boot loader password.`,
  failed: againText(d), canceled: againText(d),
}[d.stage]);
const againText = d => d.linux.profile ? '"Install again" uses the same answers. You can change them below first.' : '"Install again" uses the same answers. Enter the passwords below first, because they are not kept.';

export function linuxProgress(c, refresh, again) {
  const d = c.deploy;
  if (!d?.linux) return null;
  const l = d.linux;
  return panel('Installation', h('div', { class: 'in' }, stagesPart(c),
    d.stage === 'installing' ? meter(l.step || 'Starting the installer', `${l.percent || 0}%`, (l.percent || 0) / 100) : finishing(c),
    h('p', {}, helpFor(c, d)), notesPart(d),
    d.stage === 'failed' && l.log ? h('details', {}, h('summary', {}, 'Last lines of the installer'), h('pre', { class: 'out' }, l.log)) : null,
    list([['System', d.name], ['Computer name', l.hostname], ['Administrator', l.user], ['Address', l.address || 'By DHCP'], ['Drive', d.diskName], ['Requested', when(d.started)], ['Last change', when(d.changed)]]),
    stepButtons(c, refresh, again, d.vm && d.stage === 'installing' ? button('Open console', () => { location.hash = `client/${c.id}/screen`; }, '', { 'data-k': 'console' }) : null)));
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
export const words = t => [...new Set(t.toLowerCase().split(/[\s,;]+/).filter(Boolean))];

// choiceFields are the answers that a profile can hold. v are the values to
// start with. With kept, passwords that stay empty are not changed.
function choiceFields(v = {}, { kept = false, changed } = {}) {
  const secret = () => h('input', { type: 'password', autocomplete: 'new-password', required: !kept, maxlength: 128, placeholder: kept ? 'Stays as it is' : null });
  const user = text(v.user, { required: true, maxlength: 32, placeholder: 'For example: sysadm' }), pass = secret(), pass2 = secret(), boot = secret(), boot2 = secret();
  const net = select(v.fixed ? 'fixed' : '', [['', 'By DHCP, from this server'], ['fixed', 'A fixed address, entered for each client']]);
  const dns = text((v.dns || []).join(', '), { placeholder: 'As set on this server', maxlength: 200 });
  const agent = check('Install the agent', v.agent ?? true), updates = check('Install updates after the installation', v.updates ?? false);
  const packages = h('textarea', { rows: 3, class: 'mono', spellcheck: 'false', placeholder: 'htop vim chrony' });
  packages.value = (v.packages || []).join(' ');
  const more = [field('Updates', updates, 'The computer restarts by itself if they need it.'), field('Packages', packages, 'Optional. Names of Debian packages, with spaces between them. The agent installs them in the end. This and the updates need the internet, or a package source on this network.')];
  const sync = () => { for (const x of more) x.style.display = agent.input.checked ? '' : 'none'; changed?.(net.value === 'fixed'); };
  agent.input.addEventListener('change', sync); net.addEventListener('change', sync); sync();
  return {
    fixed: () => net.value === 'fixed',
    rows: [
      field('Administrator', user, 'The name you sign in with. "admin" and "root" are reserved. There is no password for root, this account uses sudo.'),
      field('Password', pass, 'At least 14 characters, with three of these: small letters, capital letters, digits, other characters. The hardening asks for this.'), field('Repeat password', pass2),
      field('Boot loader password', boot, 'At least 14 characters. Asked only when somebody changes a boot entry at the computer. A normal start does not ask.'), field('Repeat it', boot2),
      field('Network', net), field('DNS servers', dns, 'Leave it empty to use the ones of this network. Otherwise up to three addresses.'),
      field('Agent', agent, 'Restart, shut down, usage, updates, packages and commands from this server. It only connects out to this server and opens no port.'), ...more],
    get() {
      const who = user.value.trim();
      if (!USER.test(who)) throw new Error('the administrator\'s name must start with a small letter, and can use small letters, digits, dashes and underscores');
      if (['admin', 'root'].includes(who)) throw new Error(`"${who}" is reserved by Debian. Choose another name`);
      const bad = kept && !pass.value ? '' : passwordProblem(pass.value);
      if (bad) throw new Error(bad);
      if (pass.value !== pass2.value) throw new Error('the two passwords are not the same');
      if (boot.value !== boot2.value) throw new Error('the two boot loader passwords are not the same');
      const on = agent.input.checked;
      return { user: who, password: pass.value, grubPassword: boot.value, agent: on, fixed: net.value === 'fixed', dns: dns.value.split(/[\s,;]+/).filter(Boolean), updates: on && updates.input.checked, packages: on ? words(packages.value) : [] };
    },
    clear() { for (const i of [pass, pass2, boot, boot2]) i.value = ''; },
  };
}

// profileText says what a profile holds, in one line.
const profileText = p => [`administrator ${p.user}`, p.fixed ? 'fixed address' : 'address by DHCP', p.dns?.length ? 'DNS ' + p.dns.join(', ') : '', p.agent ? 'agent' : 'no agent', p.updates ? 'updates' : '', p.packages?.length ? 'packages ' + p.packages.join(', ') : ''].filter(Boolean).join('; ');
const profilesOf = (s, x) => s.linux.profiles.filter(p => p.system === x.id);

// linuxKeys changes when the installation form has to be drawn again.
export const linuxKeys = (s, c) => [s.linux.systems.map(x => isosFor(s, x)), s.linux.profiles, c.inventory?.disks, active(c), c.deploy?.id, c.deploy?.stage === 'canceled', c.online, !!c.windows?.online];

// linuxInstall is the form that installs Linux, or what has to be done before.
// With v, it goes on a drive of that VM.
export function linuxInstall(s, c, x, refresh, v = null) {
  const inv = c.inventory, disks = (inv?.disks || []).filter(d => !d.bootDrive), isos = isosFor(s, x).sort((a, b) => b.path.localeCompare(a.path)), profiles = profilesOf(s, x);
  if (!inv) return h('div', { class: 'note' }, 'Installing Linux from here becomes possible after the client has started once from the network or its iPXE drive.');
  if (!isos.length) return h('div', { class: 'note' }, h('span', {}, 'The ISO with the installer is not on this server yet.'), button(`Open ${x.short}`, () => { location.hash = 'server/debian'; }, 'primary'));
  if (v && !targetsOf(v).length) return noTarget(c, v);
  const old = ['canceled', 'failed'].includes(c.deploy?.stage) && (c.deploy.vm?.id ?? null) === (v ? v.id : null) && c.deploy.linux?.system === x.id ? c.deploy : null, l = old?.linux || {};
  const iso = select(key(l.iso ? { storage: l.iso.storage, path: l.iso.path } : isos[0]), isos.map(i => [key(i), i.label]));
  const host = text(l.hostname || (HOST.test(c.name.toLowerCase()) ? c.name.toLowerCase() : ''), { required: true, maxlength: 63 });
  const usable = disks.filter(d => d.sizeBytes >= MIN_DRIVE && d.transport !== 'usb');
  const disk = v ? select(old?.vm.disk || targetsOf(v)[0].id, targetsOf(v).map(d => [d.id, diskName(v, d)])) : select(old?.disk || '', [['', 'Choose a drive'], ...usable.map(d => [d.path, driveName(d)])], { required: true });
  const profile = select(old ? l.profile || '' : profiles[0]?.id || '', [...profiles.map(p => [p.id, p.name]), ['', 'None: enter everything here']]);
  const addr = text(l.address, { placeholder: 'For example: 10.77.0.20', maxlength: 15 });
  const addrRow = field('Fixed address', addr, `On the client network, outside of ${s.settings.dhcpStart} to ${s.settings.dhcpEnd}, which this server hands out.`);
  const about = h('div'), own = h('div');
  const needs = on => { addrRow.style.display = on ? '' : 'none'; addr.required = on; };
  let fields = null;
  const sync = () => {
    const p = profiles.find(y => y.id === profile.value);
    about.textContent = p ? sentence(profileText(p)) : profiles.length ? '' : 'A profile keeps these answers for the next installation. Make one on the server, under Linux.';
    if (p) { fields = null; own.replaceChildren(); needs(!!p.fixed); return; }
    if (!fields) { fields = choiceFields(old && !l.profile ? l : {}, { changed: needs }); own.replaceChildren(...fields.rows); }
    needs(fields.fixed());
  };
  profile.addEventListener('change', sync); sync();
  return form([
    isos.length > 1 ? field('Installer', iso) : null,
    field('Profile', profile, about),
    field('Computer name', host, 'Small letters, digits and dashes.'),
    field('Drive', disk, !v && disks.some(d => d.transport === 'usb') ? 'Everything on it is erased. It needs at least 20 GB. USB drives are left out, because the hardening turns them off.' : 'Everything on it is erased. It needs at least 20 GB.'),
    own, addrRow], async () => {
    const d = disks.find(y => y.path === disk.value), name = host.value.trim().toLowerCase();
    if (!HOST.test(name)) throw new Error('the computer name can use small letters, digits and dashes');
    const choices = fields ? fields.get() : { profile: profile.value };
    if (v ? !await confirmEraseVM(c, v, disk.value, x.name, 'Linux') : !await confirmErase(c, d, x.name, 'Linux', h('p', {}, c.online || c.windows?.online ? 'The client restarts right away.' : 'The client is offline. The installation starts the next time it starts from the network or its iPXE drive.'))) return;
    const [storage, path] = JSON.parse(iso.value);
    await api('POST', `/clients/${c.id}/linux`, { system: x.id, iso: { storage, path }, ...(v ? { vm: { id: v.id, disk: disk.value } } : { disk: d.path, bytes: d.sizeBytes }), hostname: name, address: addrRow.style.display ? '' : addr.value.trim(), ...choices });
    fields?.clear();
    toast('Installation requested'); refresh();
  }, 'Install Linux');
}

// linuxPC is the page of a client whose own Linux has our agent.
export const linuxPC = {
  open(el, { refresh, swap }) {
    return { update(s, c) { swap(el, agentPanels(s, c, refresh), ['ready', 'canceled'].includes(c.deploy?.stage) ? null : linuxProgress(c, refresh)); } };
  },
};

// ---- the server's pages ----

const cells = (...b) => h('td', {}, h('div', { class: 'actions tight', style: 'justify-content:flex-end' }, b));

export const linuxPCsPage = {
  open(el, { refresh, swap }) {
    let last = null;
    return {
      update(s) {
        last = s;
        const pcs = s.clients.filter(c => c.windows?.linux), none = { disabled: !pcs.length };
        swap(el, installsPanel(s, true, refresh), panel('Linux PCs', table(['Client', 'Linux', 'Signed in', 'Last job', ''], pcs.map(c => h('tr', {}, h('td', {}, h('a', { href: `#client/${c.id}/system` }, `${c.id} (${c.name})`)),
          h('td', {}, h('span', { class: 'st' }, h('span', { class: 'dot ' + (c.windows.online ? 'run' : '') }), c.windows.online ? c.windows.os : 'Offline')), h('td', {}, usersOf(c).join(', ')),
          h('td', {}, c.windows.jobs[0] ? [h('div', {}, c.windows.jobs[0].name), jobCell(c.windows.jobs[0])] : ''), cells(button('Show', () => { location.hash = `client/${c.id}/system`; }, '', { 'data-k': 'pc-' + c.id })))),
        'No PC has the Linux agent yet. Linux that this server installs gets it by itself.'), button('Set up another PC', () => setupDialog(true), '', { 'data-k': 'setup' }), button('Updates', () => updatesDialog(last, [], refresh, true), '', { ...none, 'data-k': 'updates' }),
        button('Run command', () => shellDialog(last, [], refresh), '', { ...none, 'data-k': 'run' }), button('Install packages', () => packagesDialog(last, [], refresh), 'primary', { ...none, 'data-k': 'install' })));
      },
    };
  },
};

// editSoftware changes the saved package lists and commands for Linux.
async function editSoftware(s, kind, change, refresh) {
  const next = { lists: s.linux.software.lists, commands: s.linux.software.commands };
  next[kind] = change(structuredClone(next[kind]));
  await api('PUT', '/linux/software', next);
  refresh();
}
const put = (l, x) => x.id ? l.map(y => y.id === x.id ? x : y) : [...l, x];

function editList(s, l, refresh) {
  const name = text(l?.name, { required: true, placeholder: 'Web server', maxlength: 80 }), packages = h('textarea', { rows: 4, class: 'mono', spellcheck: 'false', required: true, placeholder: 'nginx certbot' });
  packages.value = (l?.packages || []).join(' ');
  const d = modal(l ? 'Change package list' : 'New package list', form([field('Name', name), field('Packages', packages, 'Names of packages for apt, with spaces between them.')], async () => {
    await editSoftware(s, 'lists', x => put(x, { id: l?.id || '', name: name.value, packages: words(packages.value) }), refresh);
    d.close(); toast('Package list saved');
  }, 'Save', [button('Cancel', () => d.close())]));
}

export function editShell(s, c, refresh) {
  const name = text(c?.name, { required: true, maxlength: 80, placeholder: 'Free space' }), script = h('textarea', { rows: 8, spellcheck: 'false', required: true, class: 'mono', placeholder: 'df -h' });
  script.value = c?.script || '';
  const d = modal(c?.id ? 'Change command' : 'Save a command', form([field('Name', name), field('Shell script', script, 'Runs in bash as root.')], async () => {
    await editSoftware(s, 'commands', x => put(x, { id: c?.id || '', name: name.value, script: script.value }), refresh);
    d.close(); toast('Command saved');
  }, 'Save', [button('Cancel', () => d.close())]));
}

export const linuxSoftwarePage = {
  open(el, { refresh, swap }) {
    let last = null;
    const remove = async (kind, x, msg) => {
      if (!await confirmBox('Remove', `"${x.name}" is removed from this server. ${msg}`, 'Remove', true)) return;
      try { await editSoftware(last, kind, l => l.filter(y => y.id !== x.id), refresh); } catch (e) { toast(e.message, true); }
    };
    return {
      update(s) {
        last = s;
        const sw = s.linux.software, none = { disabled: !s.clients.some(c => c.windows?.linux) };
        const a = s.wazuhAgent;
        swap(el, a ? panel('Packages from this server', h('div', {}, table(['Name', 'Version', ''], [h('tr', {}, h('td', {}, a.name), h('td', {}, a.version), cells(button('Install', () => agentDialog(last, [], refresh, true), '', { ...none, 'data-k': 'wazuh' }), button('Show Wazuh', () => { location.hash = 'server/services'; })))]),
          h('p', { class: 'hint in' }, 'For a package list or a profile, its name is ', h('span', { class: 'mono' }, a.linux), '. It then comes from here, too.'))) : null, panel('Package lists', table(['Name', 'Packages', ''], sw.lists.map(l => h('tr', {}, h('td', {}, l.name), h('td', { class: 'mono' }, l.packages.join(' ')),
          cells(button('Install', () => packagesDialog(last, [], refresh, l.id), '', none), button('Edit', () => editList(last, l, refresh)), button('Remove', () => remove('lists', l, 'PCs that have the packages keep them.'), 'danger')))),
        'No package lists yet. A list installs several packages with apt at once.'), button('New package list', () => editList(last, null, refresh), 'primary', { 'data-k': 'list' })),
        panel('Saved commands', table(['Name', 'Shell script', ''], sw.commands.map(c => h('tr', {}, h('td', {}, c.name), h('td', { class: 'mono' }, c.script.trim().split('\n')[0].slice(0, 90)),
          cells(button('Run', () => shellDialog(last, [], refresh, c), '', none), button('Edit', () => editShell(last, c, refresh)), button('Remove', () => remove('commands', c, ''), 'danger')))),
        'No saved commands yet.'), button('New command', () => editShell(last, null, refresh), 'primary', { 'data-k': 'command' })));
      },
    };
  },
};

// editProfile makes a profile, changes one, or copies one.
function editProfile(x, p, copy, refresh) {
  const name = text(p ? copy ? `Copy of ${p.name}`.slice(0, 80) : p.name : '', { required: true, maxlength: 80, placeholder: 'Office computers' });
  const f = choiceFields(p || {}, { kept: !!p });
  const d = modal(p && !copy ? 'Change profile' : 'New profile', form([field('Name', name, 'You choose the profile by this name when you install a client.'), ...f.rows], async () => {
    const body = { name: name.value, system: x.id, ...f.get(), from: copy ? p.id : '' };
    await api(p && !copy ? 'PUT' : 'POST', '/linux/profiles' + (p && !copy ? '/' + p.id : ''), body);
    f.clear(); d.close(); toast('Profile saved'); refresh();
  }, 'Save profile', [button('Cancel', () => d.close())]));
  d.classList.add('wide');
}

export const linuxSystemPage = {
  open(el, { refresh, swap }) {
    const remove = async p => {
      if (!await confirmBox('Remove the profile', `"${p.name}" is deleted. Clients that were installed with it are not affected.`, 'Remove', true)) return;
      try { await api('DELETE', '/linux/profiles/' + p.id); } catch (e) { toast(e.message, true); }
      refresh();
    };
    return {
      update(s) {
        swap(el, s.linux.systems.map(x => [panel(`Profiles for ${x.short}`, table(['Name', 'Answers', 'Changed', ''], profilesOf(s, x).map(p => h('tr', {}, h('td', {}, p.name), h('td', {}, sentence(profileText(p))), h('td', { class: 'num' }, when(p.updated)),
          cells(button('Edit', () => editProfile(x, p, false, refresh), '', { 'data-k': 'edit-' + p.id }), button('Copy', () => editProfile(x, p, true, refresh), '', { 'data-k': 'copy-' + p.id }), button('Remove', () => remove(p), 'danger', { 'data-k': 'rm-' + p.id })))),
        'No profiles yet. A profile holds the administrator, the passwords, the network, the packages and the agent. For each client you then only enter its name and choose its drive.'), button('New profile', () => editProfile(x, null, false, refresh), 'primary', { 'data-k': 'new' })),
        source(s, x, refresh), h('p', { class: 'muted' }, `${x.name}: ${x.about} To install it, open the Boot menu of a client, under Settings, and choose Linux under Deployments.`)]));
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
        const systems = s.linux.systems, x = systems.find(y => y.id === system) || systems[0], busy = active(c);
        swap(top, linuxProgress(c, refresh, c.deploy?.vm ? null : () => bottom.querySelector('form')?.requestSubmit()));
        const choose = () => h('select', { 'aria-label': 'System', onchange: e => { system = e.target.value; refresh(); } }, systems.map(y => h('option', { value: y.id, selected: y.id === x.id }, y.name)));
        swap(pick, busy ? null : panel('Linux systems', h('div', { class: 'in' }, systems.length > 1 ? choose() : h('b', {}, x.name), h('p', { class: 'muted', style: 'margin-bottom:0' }, x.about + ' Installed on the client\'s own drive, without the hypervisor.'))));
        swap(src, busy || isosFor(s, x).length ? null : source(s, x, refresh));
        const old = bottom.querySelector('form'), k = JSON.stringify([x.id, linuxKeys(s, c)]);
        if (k === shown || (old?.dataset.dirty && !busy && old.dataset.for === x.id + (c.deploy?.id || ''))) return;
        shown = k;
        if (busy || !isosFor(s, x).length) return bottom.replaceChildren();
        const f = linuxInstall(s, c, x, refresh);
        f.dataset.for = x.id + (c.deploy?.id || '');
        f.addEventListener('input', () => { f.dataset.dirty = 1; });
        bottom.replaceChildren(f.tagName !== 'FORM' ? f : panel(`Install ${x.short}`, h('div', { class: 'in' }, f)));
      },
    };
  },
};
