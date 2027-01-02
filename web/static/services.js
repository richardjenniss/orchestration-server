// Services that run in containers on the server itself: the LDAP server, GLPI, MediaWiki, Wazuh, the NetFlow server and Zabbix.
import { swap as swapNow, h, api, toast, sentence, button, panel, table, list, meter, field, text, number, select, check, form, modal, confirmBox, bytes, duration, when } from './ui.js';
import { pickFile } from './storage.js';
import { taskWindow, taskHistory } from './tasks.js';
import { terminal } from './containers.js';
import { agentDialog, removeAgent } from './winagent.js';
import { settingsForm, settingsList, newSettings, measuredPage } from './zabbix.js';

const about = {
  ldap: ['LDAP server', 'One place for all users, groups and passwords (OpenLDAP). Everybody then signs in to this server, to GLPI and to the other services with the same account.'],
  glpi: ['GLPI', 'The inventory and help desk (GLPI 12). The deployment turns on its REST API and fills in the GLPI page of this server, so that you can send your machines to it right away.'],
  wiki: ['MediaWiki', 'A wiki for notes, guides and everything that people here should be able to look up, with a visual editor (MediaWiki 1.43 from Debian). It starts with a main page that links to the services of this server, and with templates for guides, machines and meetings.'],
  wazuh: ['Wazuh', 'Watches your machines for attacks, changed files, weak settings and known security holes (Wazuh 5). Once it runs, its agent is among the software for Windows and Linux, and already knows this Wazuh.'],
  netflow: ['NetFlow server', 'Shows which machines talk to each other, when, how much and with which protocol (nfsen-ng with nfdump). Your clients report their traffic to it, and a MikroTik router can report the whole network.'],
  zabbix: ['Zabbix', 'Keeps measurements for years and watches them (Zabbix 7.0 LTS). It asks your switches, printers and UPS over SNMP, and gets the numbers of your sensors and machines from this server, which adds all of them by itself. Its alarms go out through the notifications of this server.'],
};
const system = kind => kind === 'wazuh' ? 'Ubuntu 24.04' : 'Debian 13';
const passwordRule = kind => kind === 'wazuh' ? 'At least 14 characters, with small letters, capital letters, digits and a sign such as - or +.' : 'At least 14 characters.';
const secret = (attrs = {}) => h('input', { type: 'password', autocomplete: 'new-password', ...attrs });
const link = (url, label = url) => h('a', { href: url, target: '_blank', rel: 'noopener' }, label);
const places = s => s.storages.filter(t => t.use !== 'backups');
const backupPlaces = s => s.storages.filter(t => t.use !== 'files');
const placeName = t => `${t.name}${t.live.online ? ` (${bytes(t.live.free)} free)` : ' (not available)'}`;
const short = d => new Date(d).toLocaleDateString();

// again asks the password once more before something secret is shown.
function again(title, lead, f) {
  const pw = h('input', { type: 'password', autocomplete: 'current-password', required: true });
  const d = modal(title, form([h('p', { class: 'lead' }, lead), field('Your password', pw, 'The one you signed in to this server with.')], async () => { await f(pw.value); d.close(); }, 'Show', [button('Cancel', () => d.close())]));
}

// ---- deploy ----

// What the rights mean where the names of the program's profiles say too little.
const may = { wiki: { Reader: 'Read', Editor: 'Read and write', Administrator: 'Manage' }, netflow: { Viewer: 'See all traffic' }, zabbix: { Viewer: 'See everything', Administrator: 'Manage' } };
const openBox = on => check('Everybody in the network can read, without signing in', on);

function rightsTable(kind, rights, profiles) {
  let l = rights.map(r => ({ ...r }));
  const el = h('div');
  const draw = () => el.replaceChildren(table(['Group in LDAP', may[kind] ? 'May' : `Profile in ${about[kind][0]}`, ''], l.map((r, i) => h('tr', {}, h('td', {}, text(r.group, { 'aria-label': 'Group', required: true, oninput: e => { r.group = e.target.value.trim().toLowerCase(); } })),
    h('td', {}, select(r.profile, profiles.map(p => [p, may[kind]?.[p] || p]), { 'aria-label': 'Profile', onchange: e => { r.profile = e.target.value; } })),
    h('td', { class: 'num' }, button('Remove', () => { l.splice(i, 1); draw(); })))), 'Nobody from LDAP gets in.'), button('Add a group', () => { l.push({ group: '', profile: profiles[0] }); draw(); }));
  draw();
  return { el, get value() { return l; } };
}

function deploy(kind, s, v, refresh) {
  const z = v.sizes[kind], ldap = kind === 'ldap', glpi = kind === 'glpi', wiki = kind === 'wiki', flow = kind === 'netflow', app = about[kind][0], stores = places(s), domain = s.settings.domain;
  const f = {
    host: text(v.hosts[kind], { required: true }), address: text(v.address, { required: true }), storage: select(stores.find(t => t.live.online)?.id, stores.map(t => [t.id, placeName(t)])),
    cores: number(z.cores, { min: 1, max: 64 }), memory: number(z.memoryMb, { min: 512, step: 256 }), disk: number(z.diskGb, { min: 5, max: 4000 }), password: secret({ placeholder: 'Made for you' }),
    user: text('', { required: true, placeholder: 'jsmith' }), first: text(''), last: text('', { required: true }), mail: text('', { type: 'email' }), pw: secret({ required: true, minlength: 14 }), pw2: secret({ required: true }),
  };
  const shown = h('div', { class: 'hint' }), name = () => { shown.textContent = `People open ${ldap ? 'ldaps' : 'https'}://${f.host.value.trim() || '...'}.${domain}. The name is added to the DNS of this server.`; };
  f.host.addEventListener('input', name); name();
  let archive = null;
  const from = h('div', { class: 'plain' }, 'The newest version, from the internet'), choose = button('Use a file instead', async () => {
    archive = await pickFile(s.storages, { title: 'Choose the archive of GLPI', accept: ['.tgz', '.gz'] });
    from.textContent = archive ? archive.path : 'The newest version, from the internet';
  });
  const rights = ldap ? null : rightsTable(kind, v.rights[kind], v.profiles[kind]), title = text('Intranet', { required: true, maxlength: 60 }), open = openBox(false), days = number(30, { min: 1, max: 3650 }), gb = number(20, { min: 1, max: 4000 }), others = check('Also watch the other services of this server', true), zab = kind === 'zabbix' ? settingsForm(newSettings, v.glpi) : null;
  const rows = [
    v.freeMb && v.freeMb < z.memoryMb ? h('div', { class: 'note warn' }, h('span', {}, `This server has only ${bytes(v.freeMb * 1048576)} of free memory. ${about[kind][0]} should have ${bytes(z.memoryMb * 1048576)}.`)) : null,
    !ldap && !v.ldap && v.services.some(x => x.kind === 'ldap') ? h('div', { class: 'note' }, h('span', {}, `The LDAP server is not finished yet. ${app} is connected to it by itself once it is.`)) : !ldap && !v.ldap ? h('div', { class: 'note' }, h('span', {}, `There is no LDAP server yet. It is better to deploy it first, so that people sign in to ${app} with their own accounts. ${app} is also connected when you deploy it later.`),
      button('Deploy the LDAP server first', () => { d.close(); deploy('ldap', s, v, refresh); })) : null,
    glpi && v.glpi ? h('div', { class: 'note warn' }, h('span', {}, 'The GLPI page of this server has the settings of another GLPI. They are replaced by those of the new one.')) : null,
    h('h3', {}, 'Network'), field('Name', h('div', {}, f.host, shown)), field('Address', f.address, 'A free address in the client network, outside of the range that DHCP hands out.'),
    ldap ? [h('h3', {}, 'Your own account'), h('p', { class: 'hint' }, 'It becomes the first account in the LDAP server and is in the group Administrators. When it works, this server asks for it at the sign-in. The password you use now stays as the local login.'),
      field('User name', f.user), field('First name', f.first), field('Last name', f.last), field('Email', f.mail, 'Optional.'), field('Password', f.pw, 'At least 14 characters, with letters and digits or signs.'), field('Password again', f.pw2)] : null,
    wiki ? [h('h3', {}, 'Wiki'), field('Title', title, 'Shown at the top of every page. You can change it later.'), field('Reading', open)] : null,
    flow ? [h('h3', {}, 'Traffic'), field('Keep it for (days)', days), field('Use at most (GB)', gb, 'The oldest reports are deleted first. Leave 8 GB of the disk below free.')] : null,
    zab ? [h('h3', {}, 'Measurements'), zab.rows] : null,
    h('h3', {}, 'Local login'), field(ldap ? 'Password of the LDAP administrator' : 'Password of the local administrator', f.password, ldap ? 'It can change everything in the directory. You only need it for other programs. Leave it empty for a random one. It is kept in the notes of this service.' : `For the user ${kind === 'wazuh' ? 'admin' : 'localadmin'} in ${app}, which also works while LDAP is down. ${kind === 'wazuh' ? passwordRule(kind) + ' ' : ''}Leave it empty for a random one. It is kept in the notes of this service.`),
    rights ? [h('h3', {}, 'Rights'), h('p', { class: 'hint' }, !v.ldap ? 'Used as soon as there is an LDAP server.' : wiki ? 'What the members of each LDAP group may do in the wiki. Somebody in several groups gets the most of them. People in none of these groups can\'t sign in.' : kind === 'wazuh' ? 'What the members of each LDAP group may do in Wazuh. Somebody in several groups has the rights of all of them. People in none of these groups can\'t sign in.' : zab ? 'What the members of each LDAP group may do in Zabbix. Somebody in several groups gets the most of them. People in none of these groups can\'t sign in.' : flow ? 'The members of these LDAP groups can sign in and see the traffic of every machine. Nobody else can.' : 'What the members of each LDAP group may do in GLPI. For somebody in several groups, the lowest row counts at the sign-in, and the others can be chosen in GLPI.'), rights.el] : null,
    kind === 'wazuh' ? [h('h3', {}, 'Agents'), field('Services', others, 'They get the Wazuh agent by themselves, also those that you deploy later. PCs get it under Software, or with a package list.')] : null,
    h('h3', {}, 'Container'), field('Storage for its disk', f.storage, stores.length ? 'The disk grows with its contents. It must not be a FAT32 drive.' : h('span', {}, 'Add a storage under ', h('a', { href: '#server/storage', onclick: () => d.close() }, 'Storage'), ' first, such as a USB drive in this server.')),
    field('Disk (GB)', f.disk), field('Memory (MB)', f.memory), field('Processor cores', f.cores), glpi ? field('Version', h('div', {}, from, choose)) : null,
    kind === 'wazuh' ? h('p', { class: 'hint' }, 'This size is for up to 25 machines and 90 days of events. Wazuh loads its rules and the list of known security holes from the internet, so it also needs the router under Network later on.') : null,
    zab ? h('p', { class: 'hint' }, 'This size is for up to about 100 devices. The more of them there are, the more memory and disk it needs.') : null,
    h('p', { class: 'hint' }, `This downloads ${system(kind)} and packages, so the server needs the internet. The address of this server moves to a bridge the first time, which can interrupt the network for a few seconds. The container follows the CIS Level 1 rules.`),
  ];
  const d = modal(`Deploy ${about[kind][0]}`, form(rows, async () => {
    if (ldap && f.pw.value !== f.pw2.value) throw new Error('the two passwords are different');
    if (!f.storage.value) throw new Error('add a storage first');
    const r = await api('POST', '/services', { kind, host: f.host.value, address: f.address.value, storage: f.storage.value, cores: Number(f.cores.value), memoryMb: Number(f.memory.value), diskGb: Number(f.disk.value), password: f.password.value,
      archive: archive ? { storage: archive.storage, file: archive.path } : null, rights: rights?.value, wiki: wiki ? { title: title.value, open: open.input.checked } : null, netflow: flow ? { days: Number(days.value), gb: Number(gb.value) } : undefined, zabbix: zab?.value, services: others.input.checked, first: ldap ? { user: f.user.value.trim().toLowerCase(), first: f.first.value, last: f.last.value, mail: f.mail.value, password: f.pw.value } : null });
    d.close(); location.hash = `server/services/${r.id}`; refresh(); taskWindow(r.task, s, swapNow);
  }, 'Deploy', [button('Cancel', () => d.close())]));
  d.classList.add('wide');
}

// ---- states ----

export function serviceLook(x) {
  const run = x.status?.state === 'running';
  if (x.busy) return ['pause', x.busy.what];
  if (x.state === 'failed') return ['err', 'The deployment failed'];
  if (x.state === 'deploying') return ['pause', 'Being deployed'];
  return run ? ['run', 'Running'] : x.on ? ['err', 'Not running'] : ['', 'Stopped'];
}
const stateEl = x => { const [dot, t] = serviceLook(x); return h('span', { class: 'st' }, h('span', { class: 'dot ' + dot }), h('span', {}, t)); };

// act asks the server for something that runs as a task.
const act = (s, refresh, method, path, body) => async () => {
  try { const r = await api(method, path, body); if (r.task) taskWindow(r.task, s(), swapNow); } catch (e) { toast(e.message, true); }
  refresh();
};

// serviceAct starts, stops or restarts a service, and asks before others lose it.
export async function serviceAct(s, x, action, refresh) {
  const away = x.kind === 'ldap' ? 'Nobody can sign in with an LDAP account meanwhile. Use the local logins.' : 'Nobody can use it meanwhile.';
  if (action === 'stop' && !await confirmBox(`Shut down ${x.name}`, `It stays off until you start it again. ${away}`, 'Shut down', true)) return;
  if (action === 'restart' && !await confirmBox(`Restart ${x.name}`, `It is shut down and started again, which usually takes less than a minute. ${away}`, 'Restart')) return;
  await act(() => s, refresh, 'POST', `/services/${x.id}/${action}`)();
}

const warnings = (x, tools) => [
  x.state === 'failed' ? h('div', { class: 'note bad', role: 'alert' }, h('span', {}, `The deployment failed: ${sentence(x.error || 'unknown reason')} "Try again" starts over with the same settings.`), tools) : null,
  x.waiting && !x.busy && x.state === 'ready' ? h('div', { class: 'note warn' }, h('span', {}, `${x.status?.state === 'running' ? 'The newest settings are not in the container yet' : 'It could not be started'}: ${sentence(x.waiting)} This server tries again by itself.`)) : null,
];

// ---- the list ----

function listPage(el, { swap }) {
  return (s, v, backups, refresh, now) => {
    const row = x => h('tr', { class: 'go', onclick: () => { location.hash = `server/services/${x.id}`; } }, h('td', {}, h('button', { type: 'button', class: 'lnk', 'data-k': x.id }, x.name)), h('td', {}, stateEl(x)),
      h('td', {}, x.fqdn), h('td', {}, x.address), h('td', {}, x.version), h('td', { class: 'num' }, x.status?.state === 'running' ? bytes(x.status.memory) : ''));
    const left = Object.keys(about).filter(k => !v.services.some(x => x.kind === k));
    swap(el,
      v.problem ? h('div', { class: 'note bad' }, h('span', {}, sentence(v.problem))) : null,
      panel('Server services', table(['Service', 'State', 'Name', 'Address', 'Version', '#Memory'], v.services.map(row), 'Nothing runs on this server yet. Deploy something below.')),
      left.map(k => panel(about[k][0], h('div', { class: 'in' }, h('p', { class: 'lead' }, about[k][1])), button('Deploy', () => deploy(k, now().s, now().v, refresh), 'primary', { disabled: !!v.problem, 'data-k': 'deploy-' + k }))),
      backupPanel(s, v, backups, null, refresh, now),
      v.services.length ? panel('Certificate authority', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'This server signs the certificates of its services. Browsers and phones trust them once you have installed this certificate on them. Or give a service with a web page its own certificate, in its settings.')),
        h('a', { class: 'btn', href: 'api/services/ca', download: '' }, 'Download the certificate')) : null);
  };
}

function backupPanel(s, v, backups, x, refresh, now) {
  const l = backups.filter(b => !x || b.kind === x.kind);
  if (!x && !l.length) return null;
  const key = b => `${b.storage}/${b.file}`;
  return panel('Backups', h('div', {}, table(['Made', 'Service', 'Version', 'Storage', '#Size', ''], l.map(b => h('tr', {}, h('td', { style: 'white-space:nowrap' }, when(b.made)), h('td', {}, `${b.name} (${b.host})`), h('td', {}, b.version), h('td', {}, b.storageName), h('td', { class: 'num' }, bytes(b.size)),
    h('td', { class: 'num' }, button('Restore', () => restore(now().s, now().v, b, refresh), '', { 'data-k': 'res' + key(b) }), ' ', button('Delete', async () => {
      if (!await confirmBox('Delete this backup', `The backup of ${b.name} from ${when(b.made)} is deleted from ${b.storageName}.`, 'Delete', true)) return;
      try { await api('POST', '/service-backups/delete', { storage: b.storage, file: b.file }); toast('Backup deleted'); } catch (e) { toast(e.message, true); }
      refresh(true);
    }, 'danger', { 'data-k': 'del' + key(b) })))), 'There is no backup yet.'),
  h('p', { class: 'hint in' }, 'A backup holds all data of the service, and it is not encrypted. No saved login is in it. Regular backups are under ', h('a', { href: '#server/schedules' }, 'Schedules'), '.')),
  x ? button('Back up now', () => {
    const stores = backupPlaces(now().s), to = select(stores[0]?.id, stores.map(t => [t.id, placeName(t)]));
    const d = modal(`Back up ${x.name}`, form([field('Write to', to, 'Choose another drive than the one the service is on, if you have one.'), h('p', { class: 'hint' }, 'The service stops while its disk is copied, usually for a few minutes, and starts again by itself.')], async () => {
      const r = await api('POST', `/services/${x.id}/backup`, { storage: to.value }); d.close(); taskWindow(r.task, now().s, swapNow); refresh();
    }, 'Back up', [button('Cancel', () => d.close())]));
  }, '', { disabled: x.state !== 'ready' || !!x.busy, 'data-k': 'backup' }) : null);
}

function restore(s, v, b, refresh) {
  const old = v.services.find(x => x.kind === b.kind), stores = places(s);
  const host = text(b.host, { required: true }), address = text(b.address, { required: true }), place = select(stores[0]?.id, stores.map(t => [t.id, placeName(t)]));
  const d = modal(`Restore ${b.name}`, form(old ? [h('p', { class: 'lead' }, `Everything in ${old.name} is replaced by the state of ${when(b.made)}. What was added since then is lost. Its name, address and saved logins stay as they are now.`)]
    : [h('p', { class: 'lead' }, `${b.name} is made again with the data of ${when(b.made)}. It gets new saved logins, which are in its notes afterwards.`), field('Name', host), field('Address', address), field('Storage for its disk', place)], async () => {
    const r = await api('POST', '/service-backups/restore', { storage: b.storage, file: b.file, host: host.value, address: address.value, place: place.value });
    d.close(); location.hash = `server/services/${r.id}`; taskWindow(r.task, s, swapNow); refresh();
  }, 'Restore', [button('Cancel', () => d.close())]));
  if (old) d.querySelector('button[type=submit]').classList.replace('primary', 'danger');
}

// ---- one service ----

function updateWindow(x, now, refresh) {
  const stores = backupPlaces(now().s), to = select(stores[0]?.id || '', [...stores.map(t => [t.id, placeName(t)]), ['', 'Don\'t back it up']]);
  let archive = null;
  const from = h('div', { class: 'plain' }, 'The newest version, if there is one'), choose = button('Use a file instead', async () => {
    archive = await pickFile(now().s.storages, { title: 'Choose the archive of GLPI', accept: ['.tgz', '.gz'] });
    from.textContent = archive ? archive.path : 'The newest version, if there is one';
  });
  const d = modal(`Update ${x.name}`, form([h('p', { class: 'lead' }, `This installs the updates of ${system(x.kind)}${x.kind === 'glpi' ? ' and a newer GLPI 12' : x.kind === 'wiki' ? ', which include MediaWiki' : x.kind === 'zabbix' ? ', which include Zabbix 7.0' : x.kind === 'wazuh' ? ' and a newer Wazuh 5' : ''}, and restarts the container once.${x.kind === 'wazuh' ? ' Machines with the agent from here then get the new one, too.' : ''}`), x.kind === 'glpi' ? field('GLPI', h('div', {}, from, choose)) : null,
    field('Back up first to', to, 'With a backup you can go back if something does not work afterwards.')], async () => {
    const r = await api('POST', `/services/${x.id}/update`, { storage: to.value, archive: archive ? { storage: archive.storage, file: archive.path } : null }); d.close(); taskWindow(r.task, now().s, swapNow); refresh();
  }, 'Update', [button('Cancel', () => d.close())]));
}

function editWindow(x, now, refresh) {
  const { s, v } = now(), host = text(x.host, { required: true }), address = text(x.address, { required: true }), cores = number(x.cores, { min: 1, max: 64 }), memory = number(x.memoryMb, { min: 512, step: 256 });
  const rights = x.kind === 'ldap' ? null : rightsTable(x.kind, x.rights || [], v.profiles[x.kind]), wiki = x.wiki, title = text(wiki?.title || '', { required: true, maxlength: 60 }), open = openBox(!!wiki?.open), flow = x.netflow, days = number(flow?.days, { min: 1, max: 3650 }), gb = number(flow?.gb, { min: 1, max: 4000 }), others = check('Also watch the other services of this server', x.agents?.services), zab = x.zabbix ? settingsForm(x.zabbix, v.glpi) : null;
  const d = modal(`Settings of ${x.name}`, form([field('Name', host, `In the domain ${s.settings.domain}. DNS and the certificate follow.${x.kind === 'glpi' ? ' QR codes on labels hold the name, so they stop working when you change it.' : x.kind === 'wazuh' ? ' The agents look for this name, so they have to be installed again when you change it.' : ''}`), field('Address', address),
    wiki ? [field('Title', title), field('Reading', open)] : null, flow ? [field('Keep the traffic for (days)', days), field('Use at most (GB)', gb, 'The oldest reports are deleted first.')] : null, zab?.rows,
    field('Memory (MB)', memory), field('Processor cores', cores, 'Memory and cores are used from the next start on.'), rights ? field('Rights by LDAP group', rights.el) : null, x.agents ? field('Agents', others) : null], async () => {
    await api('PUT', `/services/${x.id}`, { host: host.value, address: address.value, cores: Number(cores.value), memoryMb: Number(memory.value), rights: rights?.value || [], wiki: wiki ? { title: title.value, open: open.input.checked } : null, netflow: flow ? { days: Number(days.value), gb: Number(gb.value) } : undefined, zabbix: zab?.value, services: x.agents ? others.input.checked : undefined });
    d.close(); toast('Settings saved'); refresh();
  }, 'Save', [button('Cancel', () => d.close())]));
  d.classList.add('wide');
}

function certWindow(x, refresh) {
  const cert = h('textarea', { class: 'mono', rows: 6, spellcheck: 'false', required: true, placeholder: '-----BEGIN CERTIFICATE-----' }), key = h('textarea', { class: 'mono', rows: 6, spellcheck: 'false', required: true, placeholder: '-----BEGIN PRIVATE KEY-----' });
  const d = modal(`Certificate of ${x.name}`, form([h('p', { class: 'lead' }, `It must be for the name ${x.fqdn}. You have to replace it yourself before it runs out.`), field('Certificate', cert, 'In PEM format, followed by the certificates of the authorities in between.'), field('Key', key, 'In PEM format, without a password.')], async () => {
    await api('PUT', `/services/${x.id}/certificate`, { cert: cert.value, key: key.value }); d.close(); toast('Certificate saved'); refresh();
  }, 'Use this certificate', [button('Cancel', () => d.close())]));
}

// The saved logins and notes. They are only on the page while they are shown.
function notesPanel(x, now, refresh) {
  let open = null, hide = 0;
  const el = h('div');
  const close = () => { open = null; clearTimeout(hide); draw(); };
  const show = () => again('Show the saved logins and notes', 'This is recorded in the task list.', async pw => {
    open = await api('POST', `/services/${x.id}/notes`, { password: pw });
    clearTimeout(hide); hide = setTimeout(close, 5 * 60000); draw();
  });
  const change = (which, title, hint) => {
    const own = secret({ placeholder: 'Made for you' });
    const d = modal(title, form([h('p', { class: 'lead' }, hint), field('New password', own, `${passwordRule(which === 'app' ? x.kind : '')} Leave it empty for a random one.`)], async () => {
      const r = await api('PUT', `/services/${x.id}/password`, { which, password: own.value }); d.close(); close(); taskWindow(r.task, now().s, swapNow); refresh();
    }, 'Change password', [button('Cancel', () => d.close())]));
  };
  const app = x.kind === 'ldap' ? 'LDAP administrator' : `${x.name}, local administrator`;
  function draw() {
    const login = (name, l, which, hint) => h('tr', {}, h('td', {}, name), h('td', { class: 'mono' }, l ? l.user : ''), h('td', { class: 'mono' }, l ? l.password : '••••••••'), h('td', { class: 'num' }, button('Change password', () => change(which, `Change the password: ${name}`, hint), '', { disabled: x.state !== 'ready' })));
    const area = open ? h('textarea', { rows: 5, 'aria-label': 'Notes' }, open.text) : null;
    el.replaceChildren(panel('Logins and notes', h('div', {}, table(['Login', 'User', 'Password', ''], [
      login('Linux login of the container', open?.linux, 'linux', 'The password is changed in the container and here together. The login works over SSH and with sudo, also while LDAP is down.'),
      login(app, open?.app, 'app', 'The password is changed in the program and here together.')]),
    h('div', { class: 'in' }, open ? form([field('Own notes', area)], async () => { await api('PUT', `/services/${x.id}/notes`, { text: area.value }); open.text = area.value; toast('Notes saved'); }, 'Save notes')
      : h('p', { class: 'hint', style: 'margin:0' }, 'The saved logins and your own notes are encrypted and hidden. To see them, enter your password again.'))),
    open ? button('Hide', close) : button('Show', show, 'primary')));
  }
  draw();
  return { el, close, set(y) { const was = x.state; x = y; if (was !== y.state) draw(); } };
}

// agentsPanel lists the machines that Wazuh watches because of this server.
function agentsPanel(s, x, now, refresh) {
  const a = x.agents, run = x.status?.state === 'running', others = now().v.services.filter(y => y.kind !== 'wazuh' && y.state === 'ready');
  return panel('Agents', h('div', {}, a.missing ? h('div', { class: 'note warn' }, h('span', {}, 'The installers of the agent are not here. Update Wazuh to load them again.')) : null,
    table(['Machine', 'System', 'Agent', ''], [
      ...a.on.map(m => h('tr', {}, h('td', {}, h('a', { href: `#client/${m.client}/system` }, `${m.client} (${m.name})`)), h('td', {}, m.system), h('td', {}, m.version), h('td', { class: 'num' }, button('Remove', () => removeAgent(now().s, m.client, refresh), '', { 'data-k': 'agent-' + m.client })))),
      ...a.services ? others.map(y => h('tr', {}, h('td', {}, h('a', { href: `#server/services/${y.id}` }, y.name)), h('td', {}, 'Service of this server'), h('td', {}, 'By itself'), h('td', {}))) : []],
    'No machine has the agent yet.'), h('p', { class: 'hint in' }, 'What Wazuh finds is on its own web page. Agents that you install by hand are only listed there.')),
  button('Install on Windows', () => agentDialog(now().s, [], refresh, false), '', { disabled: !run || a.missing, 'data-k': 'agent-win' }), button('Install on Linux', () => agentDialog(now().s, [], refresh, true), '', { disabled: !run || a.missing, 'data-k': 'agent-lin' }));
}

// A copy of the wiki that people can read without it.
const copyPanel = (x, run, busy, go) => panel('Readable copy', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'All pages as plain web pages with their files, in one ZIP file. It opens in any browser, also when this server is down. It can\'t be put back into a wiki, a backup can.'),
  x.wiki.copied ? h('p', { style: 'margin:0' }, `The last one is from ${when(x.wiki.copied)}. `, run ? h('a', { href: `api/services/${x.id}/copy`, download: '' }, 'Download it') : 'Start the wiki to download it.') : null),
button('Make a readable copy', go('copy'), '', { disabled: busy || !run, 'data-k': 'copy' }));

// sendersPanel lists who reports to the NetFlow server.
function sendersPanel(x, run, refresh) {
  const f = x.netflow, turn = (r, on) => {
    const go = async login => { await api('PUT', `/services/${x.id}/router`, { login, on }); toast(on ? `${r.name} reports its traffic now` : `${r.name} reports nothing to this server any more`); refresh(); };
    return confirmBox(on ? `Let ${r.name} report` : `Stop the reports of ${r.name}`, on ? 'This turns on "Traffic Flow" in the router for all its adapters, and adds this NetFlow server as a target. What goes through its switch chip from port to port isn\'t counted, only what it routes.' : 'This server is removed from the targets in the router. When no other one is left, "Traffic Flow" is turned off.', on ? 'Turn on' : 'Turn off')
      .then(ok => ok && go(r.id)).catch(e => toast(e.message, true));
  };
  return [
    panel('Clients', table(['Client', ''], f.senders.map(c => h('tr', {}, h('td', {}, h('a', { href: `#client/${c.id}/network/netflow` }, `${c.id} (${c.name})`)), h('td', {}, 'Reports to this server'))), 'No client reports its traffic yet. Turn it on in the menu of a client, under Network, NetFlow.')),
    panel('Routers', h('div', {}, table(['Router', 'State', ''], f.known.map(r => h('tr', {}, h('td', {}, r.name), h('td', {}, h('span', { class: 'st' }, h('span', { class: 'dot ' + (r.on ? 'run' : '') }), h('span', {}, r.on ? 'Reports to this server' : 'Off'))), h('td', { class: 'num' }, button(r.on ? 'Turn off' : 'Turn on', () => turn(r, !r.on), '', { disabled: !run, 'data-k': 'router-' + r.id })))),
      'This server has no login for a MikroTik router yet. You add one on the network map.'), h('p', { class: 'hint in' }, `Any other router or switch with NetFlow 5, 9 or IPFIX can report, too. Enter ${x.address} and port ${f.port} (UDP) there.`))),
    panel('See the whole network', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'A client only sees its own traffic. To count everything, use a switch that can mirror a port:'),
      h('ol', { style: 'margin:0;padding-left:20px' }, h('li', {}, 'Connect a second network adapter of one client to a free port of the switch.'), h('li', {}, 'In the switch, mirror the port to the router to that free port. UniFi calls it "Mirroring", MikroTik "Mirror" in the menu of the switch.'),
        h('li', {}, 'In the menu of that client, under Network, NetFlow, tick the adapter and "Only listens".')))),
  ];
}

// detailPage is a page of one service. See servicePages for them.
function detailPage(el, { swap, sub: [id, page] }) {
  const top = h('div'), notes = h('div');
  let note = null;
  el.append(top, notes);
  const draw = (s, v, backups, refresh, now) => {
    const x = v.services.find(y => y.id === id);
    if (!x) return swap(top, h('p', {}, 'This service is not on this server any more. ', h('a', { href: '#server/services' }, 'All services')));
    if (page === 'logins' && !note) { note = notesPanel(x, now, refresh); notes.append(note.el); } else note?.set(x);
    const run = x.status?.state === 'running', ready = x.state === 'ready', busy = !!x.busy, go = (path, body) => act(() => now().s, refresh, 'POST', `/services/${id}/${path}`, body), st = x.status;
    const on = x.agents?.on || [], too = check(`Also remove the agent from the ${on.length === 1 ? 'computer that has' : `${on.length} computers that have`} it`, true);
    const del = async () => {
      const text2 = x.kind === 'ldap' ? 'All users, groups and passwords in it are deleted. This server and the other services then only know their local logins.' : x.kind === 'wiki' ? 'All pages, their history and all files in it are deleted.' : x.kind === 'wazuh' ? 'All events and settings in it are deleted. Its agent is no longer offered as software, and the other services of this server lose it.' : x.kind === 'netflow' ? 'All reports in it are deleted. Your clients then report their traffic only to the other servers that you entered.' : x.kind === 'zabbix' ? 'All measurements and settings in it are deleted.' : 'All of its data is deleted, and the GLPI page of this server becomes empty.';
      if (await confirmBox(`Delete ${x.name}`, h('div', {}, h('p', { style: 'margin-top:0' }, text2), on.length ? h('div', {}, too, h('p', { class: 'hint' }, 'Without that, the agents stay and look for a Wazuh that is not there any more. Computers that are off are done when they start.')) : null, h('p', {}, 'Backups stay on their storage. This can\'t be undone.')), 'Delete service', true)) { await act(() => now().s, refresh, 'DELETE', `/services/${id}${on.length && too.input.checked ? '?agents=1' : ''}`)(); location.hash = 'server/services'; }
    };
    const say = [
      warnings(x, x.state === 'failed' && !busy ? [button('Try again', go('retry'), 'primary', { 'data-k': 'retry' }), button('Delete', del, 'danger', { 'data-k': 'delfailed' })] : null),
      x.restart ? h('div', { class: 'note' }, h('span', {}, 'The new memory and cores are used after a restart.'), button('Restart', () => serviceAct(now().s, x, 'restart', refresh), '', { disabled: busy, 'data-k': 'restart2' })) : null,
      busy ? h('div', { class: 'note' }, h('span', {}, `${x.busy.what} is running.`), button('Show the steps', () => taskWindow(x.busy.task, now().s, swapNow), '', { 'data-k': 'steps' })) : null];
    if (page === 'logins') return swap(top, say);
    if (page === 'agents') return swap(top, say, x.agents && ready ? agentsPanel(s, x, now, refresh) : h('p', { class: 'muted' }, 'The agents are listed here when the deployment is finished.'));
    if (page === 'senders') return swap(top, say, x.netflow && ready ? sendersPanel(x, run, refresh) : h('p', { class: 'muted' }, 'The machines are listed here when the deployment is finished.'));
    if (page === 'measured') return swap(top, say, x.zabbix && ready ? measuredPage(x, run, refresh) : h('p', { class: 'muted' }, 'The machines are listed here when the deployment is finished.'));
    if (page === 'backup') return swap(top, say, backupPanel(s, v, backups, x, refresh, now), x.wiki && ready ? copyPanel(x, run, busy, go) : null);
    if (page !== 'settings') return swap(top, say, h('div', { class: 'cols' },
      panel(x.name, h('div', { class: 'in' }, list([
        ['State', stateEl(x)], x.url ? ['Web page', link(x.url)] : null, x.kind === 'ldap' ? ['LDAP address', h('span', { class: 'mono' }, `ldaps://${x.fqdn}`)] : null, x.base ? ['Base', h('span', { class: 'mono' }, x.base)] : null,
        ['Address', x.address], ['Version', x.version || '-'], run ? ['Running for', duration(st.uptimeSec)] : null,
        ['Sign-in', x.kind === 'ldap' ? h('span', {}, 'Local logins only. The accounts are on the page ', h('a', { href: '#server/users' }, 'Users and groups')) : x.ldap ? 'With the accounts of the LDAP server, and the local logins' : 'Local logins only, until there is an LDAP server'],
        x.updated ? ['Last update', when(x.updated)] : null])), ready ? button('Update', () => updateWindow(x, now, refresh), '', { disabled: busy || !run, title: run ? null : 'Start it first', 'data-k': 'update' }) : null),
      run ? panel('In use', h('div', { class: 'in' }, meter('Processor', `${st.cpuPercent.toFixed(1)}%`, st.cpuPercent / 100), meter('Memory', `${bytes(st.memory)} of ${bytes(x.memoryMb * 1048576)}`, st.memory / (x.memoryMb * 1048576)), meter('Disk', `${bytes(st.diskUsed)} of ${bytes(st.diskSize)}`, st.diskUsed / (st.diskSize || 1)))) : null));
    swap(top, say,
      panel('Settings', h('div', { class: 'in' }, list([['Name', x.fqdn], ['Address', x.address], ['Memory', bytes(x.memoryMb * 1048576)], ['Processor cores', x.cores], ['Disk', `Up to ${x.diskGb} GB, on ${s.storages.find(t => t.id === x.storage)?.name || 'a storage that was removed'}`],
        ['Certificate', `${x.ownCert ? 'Your own' : 'From this server'}, valid until ${short(x.certEnds)}${x.ownCert ? '' : '. It is renewed by itself'}`],
        x.rights?.length && x.ldap ? ['Rights', x.rights.map(r => `${r.group}: ${may[x.kind]?.[r.profile]?.toLowerCase() || r.profile}`).join(', ')] : null,
        x.netflow ? ['Traffic is kept', `For ${x.netflow.days} days, with at most ${x.netflow.gb} GB`] : null,
        ...x.zabbix ? settingsList(x.zabbix) : [],
        x.wiki ? ['Title', x.wiki.title] : null, x.wiki ? ['Reading', x.wiki.open ? 'Everybody in the network, without signing in' : 'Only after signing in'] : null])),
      ready ? [x.url ? button(x.ownCert ? 'Replace the certificate' : 'Use my own certificate', () => certWindow(x, refresh), '', { disabled: busy, 'data-k': 'cert' }) : null,
        x.ownCert ? button('Use one of this server again', act(() => now().s, refresh, 'PUT', `/services/${id}/certificate`, {}), '', { disabled: busy, 'data-k': 'cert0' }) : null,
        button('Edit', () => editWindow(x, now, refresh), '', { disabled: busy, 'data-k': 'edit' })] : null),
      panel('CIS Level 1 rules', h('div', {}, h('p', { class: 'in', style: 'margin:0' }, x.kind === 'wazuh' ? 'The container runs Ubuntu 24.04, because Wazuh supports no Debian. It follows the rules of the CIS Benchmark for Debian 13, Level 1, which are mostly the same for Ubuntu, except for these, which don\'t fit a container:' : 'The container follows the CIS Benchmark for Debian 13, Level 1, except for these rules, which don\'t fit a container:'), table(['Rules', 'Why they are left out'], v.leftOut.map(l => h('tr', {}, h('td', {}, l.rules), h('td', {}, l.why)))))),
      panel('Delete', h('div', { class: 'in' }, h('p', { style: 'margin:0' }, 'Deletes the container and all data in it.')), button('Delete service', del, 'danger', { disabled: busy, 'data-k': 'delete' })));
  };
  draw.close = () => note?.close();
  return draw;
}

function terminalPage(el, ctx) {
  const [id] = ctx.sub;
  const screen = h('div', { class: 'screen' }), box = h('div', { class: 'term' }), name = h('strong'), info = h('span', { class: 'muted' });
  let conn = null, over = false, why = '';
  const connect = () => {
    over = false; box.replaceChildren(); screen.replaceChildren(box);
    conn = terminal(`wss://${location.host}/api/services/${id}/terminal`, box, () => { conn = null; over = true; screen.replaceChildren(h('p', {}, 'The terminal has ended. ', button('Connect again', connect))); });
  };
  const wrap = h('div', { class: 'conwrap' }, h('div', { class: 'conbar' }, name, info, h('span', { class: 'sp' }), h('span', { class: 'muted' }, 'You are root here. Copy with Ctrl+Insert, paste with Shift+Insert.'),
    button('Full screen', () => (document.fullscreenElement ? document.exitFullscreen() : wrap.requestFullscreen?.()))), screen);
  el.append(wrap);
  const draw = (s, v) => {
    const x = v.services.find(y => y.id === id);
    name.textContent = x?.name || ''; info.textContent = x?.address || '';
    if (conn || over) return;
    if (x?.status?.state !== 'running') { if (why !== 'off') { why = 'off'; screen.replaceChildren(h('p', {}, `${x?.name || 'The service'} is not running. `, x?.state === 'ready' && !x.busy ? button('Start now', () => serviceAct(s, x, 'start', ctx.refresh), 'primary big') : null)); } return; }
    why = '';
    connect();
  };
  draw.close = () => conn?.close();
  return draw;
}

export const servicesPage = {
  flush: sub => sub[1] === 'terminal',
  open(el, ctx) {
    const draw = ctx.sub[1] === 'terminal' ? terminalPage(el, ctx) : ctx.sub[0] ? detailPage(el, ctx) : listPage(el, ctx);
    let s = null, v = null, backups = [], at = 0, busy = false, gone = false;
    const now = () => ({ s, v });
    // Backups are read from the storages, so not as often.
    const load = async fresh => {
      if (busy && !fresh) return;
      busy = true;
      try {
        const [a, b] = await Promise.all([api('GET', '/services'), fresh || Date.now() - at > 20000 ? api('GET', '/service-backups') : null]);
        if (gone) return;
        v = a;
        if (b) { backups = b; at = Date.now(); }
        if (s) draw(s, v, backups, refresh, now);
      } catch (e) { if (!v) ctx.swap(el, h('p', { class: 'err' }, sentence(e.message))); } finally { busy = false; }
    };
    const refresh = fresh => { if (fresh !== false) at = 0; load(true); ctx.refresh(); };
    return { update(x) { s = x; if (v) draw(s, v, backups, refresh, now); load(); }, close() { gone = true; draw.close?.(); } };
  },
};

// servicePages lists the pages of one service, for the menu.
export function servicePages(x) {
  const page = (id, name, more) => ({ id: `services/${x.id}/${id}`, name, flush: id === 'terminal', open: (el, ctx) => servicesPage.open(el, { ...ctx, sub: [x.id, id] }), ...more });
  return [page('summary', 'Summary'), page('terminal', 'Console'), page('logins', 'Logins and notes'), x.kind === 'wazuh' ? page('agents', 'Agents') : null, x.kind === 'netflow' ? page('senders', 'Who reports') : null, x.kind === 'zabbix' ? page('measured', 'What is measured') : null, page('settings', 'Options'), page('backup', 'Backup'), page('history', 'Task history', taskHistory(0, 'svc:' + x.id))].filter(Boolean);
}
