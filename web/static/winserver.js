// Windows Server: its steps in the wizard, and roles for a server that runs.
import { ofVM, systemName } from './winagent.js';
import { h, api, toast, sentence, button, panel, field, text, number, select, check, modal } from './ui.js';
import { pick, type, flag, loadCatalog, serverSettings } from './windows.js';

const clone = x => JSON.parse(JSON.stringify(x));
const secret = attrs => h('input', { type: 'password', autocomplete: 'new-password', ...attrs });

// A list of names typed into one field.
const listOf = (o, k, attrs) => {
  const i = text(o[k].join(', '), attrs);
  i.addEventListener('input', () => { o[k] = i.value.split(/[\s,;]+/).filter(Boolean); });
  return i;
};

// rows is a small table to fill in, such as the shares.
function rows(name, hint, l, make, fresh, add, redraw) {
  return h('fieldset', { class: 'checks' }, h('legend', {}, name), hint ? h('div', { class: 'hint' }, hint) : null, l.map((x, i) => h('div', { class: 'driverset' }, make(x), h('div', {}, button('Remove', () => { l.splice(i, 1); redraw(); }, 'danger')))),
    button(add, () => { l.push(fresh()); redraw(); }));
}

// ---- Active Directory ----

const modes = [['', 'No domain'], ['forest', 'Create a new domain'], ['replica', 'Be an extra domain controller of an existing domain'], ['join', 'Be a member of an existing domain']];

// makesDC says whether the server becomes a domain controller.
const makesDC = o => o.ad && (o.ad.mode === 'forest' || o.ad.mode === 'replica');

// c.now is the domain that a running server is in, and c.dc whether it is a domain controller.
export function domainFields(o, redraw, c) {
  const a = o.ad, mode = select(a?.mode || '', c.now ? [['present', `Stay in ${c.now}`], ...(c.dc ? [] : [['replica', `Become an extra domain controller of ${c.now}`]])] : modes);
  mode.addEventListener('change', () => {
    const d = a || { domain: c.now || '', netbios: '', dns: '', user: '', ou: '' };
    if (mode.value) o.ad = { ...d, mode: mode.value }; else delete o.ad;
    redraw();
  });
  const parts = [field('This server should', mode)];
  if (!a) return parts;
  if (a.mode === 'present') return [...parts, field('Account', type(a, 'user', { placeholder: 'Administrator' }), 'A domain administrator. Only needed for a certificate authority of the domain, the DHCP server, and a network policy server that checks accounts. Its password is asked for in the last step, and is kept only until the roles are set up.')];
  const nb = a.mode === 'forest' ? type(a, 'netbios', { required: true, maxlength: 15, placeholder: 'AD', pattern: '[A-Za-z0-9\\-]{1,15}', title: 'up to 15 letters, digits and dashes' }) : null;
  const dom = type(a, 'domain', { required: true, placeholder: 'ad.example.com', pattern: '\\s*([A-Za-z0-9\\-]+\\.)+[A-Za-z0-9\\-]+\\s*', title: 'a name with a dot, such as ad.example.com' });
  if (nb) dom.addEventListener('input', () => { if (nb.dataset.own) return; a.netbios = nb.value = a.domain.trim().split('.')[0].toUpperCase().slice(0, 15); });
  nb?.addEventListener('input', () => { nb.dataset.own = 1; });
  parts.push(field('Domain', dom, a.mode === 'forest' ? `Can't be changed later. Use a name that you own, and not ${c.domain || 'the domain of this orchestration server'}.` : null));
  if (nb) parts.push(field('Short name', nb, 'For sign-ins such as AD\\anna, and for older programs.'));
  else parts.push(
    field('DNS server of the domain', type(a, 'dns', { required: true, placeholder: '10.77.0.5' }), 'Usually a domain controller. This orchestration server then sends it all questions about the domain.'),
    field('Account', type(a, 'user', { required: true, placeholder: 'Administrator' }), a.mode === 'join' ? 'One that may add computers to the domain. Its password is asked for when you install a server, and is kept only until the server is in the domain.' : 'A domain administrator. Its password is asked for when you install a server, and is kept only until the server is set up.'));
  if (a.mode === 'join') parts.push(field('Organizational unit', type(a, 'ou', { placeholder: 'OU=Servers,DC=ad,DC=example,DC=com' }), 'Optional. Without one, the domain decides.'));
  if (a.mode !== 'join') parts.push(h('div', { class: 'note' }, h('span', {}, a.mode === 'forest'
    ? 'The password of this server\'s Administrator becomes the one of the domain. A second password, for repairs, is asked for when you install the server. This orchestration server sends all questions about the domain to the new server, so every client here finds it.'
    : 'A password for repairs is asked for when you install the server.')));
  if (a.mode !== 'join' && !o.address) parts.push(h('div', { class: 'note warn' }, h('span', {}, 'A domain controller needs a fixed address.')));
  return parts;
}

// ---- roles with settings ----

const roles = [
  { id: 'ca', name: 'Certificate authority', hint: 'Issues certificates for your own servers, computers and users (AD CS).', make: o => ({ enterprise: !!o.ad, name: '', years: 10, keyBits: 4096, web: false }), fields: (r, redraw, o) => [
    field('Kind', (() => { const s = select(r.enterprise ? '1' : '', [['1', 'For the domain: computers and users get certificates by themselves'], ['', 'Stand-alone: you approve each request']]); s.addEventListener('change', () => { r.enterprise = !!s.value; redraw(); }); return s; })(), r.enterprise && !o.ad ? 'Needs a domain. Choose one under Active Directory.' : null),
    field('Name', type(r, 'name', { required: true, maxlength: 64, placeholder: 'Example Root CA' }), 'Shown in every certificate. Can\'t be changed later.'),
    field('Valid for (years)', type(r, 'years', { min: 1, max: 50, required: true }, number)),
    field('Key', (() => { const s = select(String(r.keyBits), [['4096', '4096 bits'], ['2048', '2048 bits, for old devices']]); s.addEventListener('change', () => { r.keyBits = Number(s.value); }); return s; })()),
    flag(r, 'web', 'Web pages for requests', 'Older way to ask for certificates in a browser.')] },
  { id: 'nps', name: 'Network policy server (RADIUS)', hint: 'Checks sign-ins for Wi-Fi access points, switches and VPN servers (NPS).', make: o => ({ clients: [], register: !!o.ad }), fields: (r, redraw) => [
    rows('Devices that may ask it', 'The shared secret of each device is asked for when you install the server.', r.clients, c => [field('Name', type(c, 'name', { required: true, placeholder: 'Access point 1' })), field('Address', type(c, 'address', { required: true, placeholder: '10.77.0.20 or 10.77.0.0/24' }))], () => ({ name: '', address: '' }), 'Add a device', redraw),
    flag(r, 'register', 'May check the accounts of the domain', 'Needed to let people sign in with their domain account.'),
    h('div', { class: 'note' }, h('span', {}, 'Who may connect is set afterwards in the Network Policy Server console, with its wizard for Wi-Fi or VPN. Install the Windows updates first, and check that a wrong password is refused.'))] },
  { id: 'dhcp', name: 'DHCP server', hint: 'Hands out addresses on another network. This orchestration server already does that on the client network.', make: () => ({ address: '', name: '', start: '', end: '', router: '', dns: '', domain: '', hours: 8 }), fields: r => [
    h('div', { class: 'note' }, h('span', {}, 'The server needs a second network adapter for this. You choose it when you install the server. The role is turned off on all other adapters.')),
    field('This server\'s address there', type(r, 'address', { required: true, placeholder: '192.168.50.1/24' })), field('Name of the range', type(r, 'name', { required: true, placeholder: 'Lab' })),
    field('First address', type(r, 'start', { required: true, placeholder: '192.168.50.100' })), field('Last address', type(r, 'end', { required: true, placeholder: '192.168.50.200' })),
    field('Router', type(r, 'router', { placeholder: 'None' })), field('DNS server', type(r, 'dns', { placeholder: 'None' })), field('DNS domain', type(r, 'domain', { placeholder: 'None' })),
    field('Lend addresses for (hours)', type(r, 'hours', { min: 1, max: 9999, required: true }, number))] },
  { id: 'dns', name: 'DNS server', hint: 'A domain controller has this already. Choose it here for zones and forwarders of your own.', make: () => ({ forwarders: [], zones: [] }), fields: r => [
    field('Forward other questions to', listOf(r, 'forwarders', { placeholder: 'This orchestration server' }), 'Addresses, separated by commas.'), field('New zones', listOf(r, 'zones', { placeholder: 'None' }), 'Names such as lab.example.com, separated by commas.')] },
  { id: 'files', name: 'File server', hint: 'Shared folders.', make: () => ({ shares: [], quotas: false, dedup: false }), fields: (r, redraw) => [
    rows('Shares', null, r.shares, s => [field('Name', type(s, 'name', { required: true, maxlength: 80, placeholder: 'Office' })), field('Folder', type(s, 'path', { required: true, placeholder: 'C:\\Shares\\Office' })),
      field('May change files', type(s, 'change', { placeholder: 'Everybody with an account' }), 'People or groups, separated by commas, such as AD\\Office. They must exist already.'), field('May only read', type(s, 'read', { placeholder: 'Nobody else' })), flag(s, 'encrypt', 'Encrypt the connection', 'Needs Windows 8 or newer, or a recent Linux.')],
    () => ({ name: '', path: '', change: '', read: '', encrypt: false }), 'Add a share', redraw),
    flag(r, 'quotas', 'Quotas and file rules', 'Installs the File Server Resource Manager.'), flag(r, 'dedup', 'Data deduplication', 'Stores equal parts of files only once. Not possible on the drive that Windows is on.')] },
  { id: 'iis', name: 'Web server', hint: 'Internet Information Services (IIS).', make: () => ({ name: '', path: '', host: '', port: 80, stopDefault: false, asp: false }), fields: (r, redraw) => {
    const name = type(r, 'name', { maxlength: 60, placeholder: 'Only the default website' }); name.addEventListener('change', () => { if (r.name && !r.path) r.path = `C:\\inetpub\\${r.name.trim().replace(/\s+/g, '-')}`; redraw(); });
    return [flag(r, 'asp', 'ASP.NET 4.8'), field('Website', name, 'Optional. Makes a website with a folder of its own.'), r.name ? [field('Folder', type(r, 'path', { required: true })), field('Host name', type(r, 'host', { placeholder: 'Any' }), 'Lets several websites share a port.'), field('Port', type(r, 'port', { min: 1, max: 65535, required: true }, number)), flag(r, 'stopDefault', 'Stop the default website')] : null];
  } },
  { id: 'print', name: 'Print server', hint: 'Shares network printers.', make: () => ({ printers: [] }), fields: (r, redraw) => [
    rows('Printers', 'Network printers that understand IPP, which most do since about 2010. They must be on. Others are added in Windows with the driver of their maker.', r.printers, p => [field('Name', type(p, 'name', { required: true, maxlength: 80 })), field('Address', type(p, 'address', { required: true, placeholder: '10.77.0.30' }))], () => ({ name: '', address: '' }), 'Add a printer', redraw)] },
  { id: 'hyperv', name: 'Hyper-V', hint: 'Runs virtual machines. In a VM of this orchestration server it only works if the client passes virtualization on.', make: () => ({ path: '', switch: '' }), fields: r => [
    field('Folder for virtual machines', type(r, 'path', { placeholder: 'Windows\' own folder' })), field('Virtual switch', type(r, 'switch', { maxlength: 60, placeholder: 'None' }), 'Optional. A name for a switch that connects the virtual machines to the client network.')] },
  { id: 'wsus', name: 'Update server', hint: 'Keeps Windows updates for your PCs (WSUS). Microsoft no longer develops it, but supports it. Needs internet and a lot of space.', make: () => ({ path: 'C:\\WSUS', languages: ['en'], at: '03:00' }), fields: r => [
    field('Folder for updates', type(r, 'path', { required: true })), field('Languages', listOf(r, 'languages', { required: true, placeholder: 'en, de' }), 'Short codes, separated by commas.'), field('Look for updates daily at', (() => { const i = h('input', { type: 'time', value: r.at }); i.addEventListener('input', () => { r.at = i.value; }); return i; })(), 'Leave it empty to start it by hand. Choose the products in the WSUS console afterwards.')] },
  { id: 'rds', name: 'Remote Desktop host', hint: 'Several people work on this server at the same time, for example from thin clients.', make: o => ({ mode: o.ad ? 'user' : 'device', users: '' }), fields: (r, redraw, o) => [
    makesDC(o) ? h('div', { class: 'note warn' }, h('span', {}, 'This server is also a domain controller. Microsoft advises against letting people work on one.')) : null,
    field('Licenses', pick(r, 'mode', [['user', 'Per user, needs a domain'], ['device', 'Per device']]), 'Without licenses from Microsoft it works for 120 days. Add them later with the Remote Desktop Licensing Manager.'),
    field('People', type(r, 'users', { placeholder: 'Only administrators' }), 'Users or groups that may sign in, separated by commas, such as AD\\Office. They must exist already.')] },
];

export function roleFields(o, redraw, c) {
  return [h('p', { class: 'lead' }, 'These roles are installed and set up. Choose any others in the next step, and set them up in Windows.'),
    roles.map(r => {
      const on = check(r.name, !!o[r.id]), no = r.id === 'rds' && c.core;
      on.input.disabled = no;
      on.input.addEventListener('change', () => { if (on.input.checked) o[r.id] = r.make(o); else delete o[r.id]; redraw(); });
      return h('div', { class: 'role' }, on, h('div', { class: 'hint in-check' }, no ? 'Not possible on Server Core.' : r.hint), o[r.id] ? h('div', { class: 'indent rolebox' }, r.fields(o[r.id], redraw, o)) : null);
    })];
}

// What each role with settings installs.
const behind = o => [...(makesDC(o) ? ['AD-Domain-Services', 'DNS'] : []), ...(o.ca ? ['ADCS-Cert-Authority', ...(o.ca.web ? ['ADCS-Web-Enrollment'] : [])] : []), ...(o.nps ? ['NPAS'] : []), ...(o.dhcp ? ['DHCP'] : []), ...(o.dns ? ['DNS'] : []),
  ...(o.files ? ['FS-FileServer', ...(o.files.quotas ? ['FS-Resource-Manager'] : []), ...(o.files.dedup ? ['FS-Data-Deduplication'] : [])] : []), ...(o.iis ? ['Web-Server', ...(o.iis.asp ? ['Web-Asp-Net45'] : [])] : []), ...(o.print ? ['Print-Server'] : []), ...(o.hyperv ? ['Hyper-V'] : []), ...(o.wsus ? ['UpdateServices'] : []), ...(o.rds ? ['RDS-RD-Server', 'RDS-Licensing'] : [])];

// ---- the list of everything ----

// needed is what Windows adds by itself: parents and what a feature depends on.
function needed(all, chosen) {
  const by = new Map(all.map(f => [f.name, f])), out = new Set(), todo = [...chosen];
  while (todo.length) {
    const f = by.get(todo.pop());
    if (!f) continue;
    for (const n of [f.parent, ...(f.needs || [])]) if (n && !out.has(n) && !chosen.has(n)) { out.add(n); todo.push(n); }
  }
  return out;
}

// featureList shows roles and features as a tree with a search field. v is
// {search, open}, kept by the caller. have is what a running server has.
export function featureList(features, o, v, { core = false, have = null, remove = null } = {}) {
  const box = h('div', { class: 'features', tabindex: 0, role: 'group', 'aria-label': 'Roles and features' }), count = h('p', { class: 'muted', role: 'status' });
  const kids = new Map();
  for (const f of features) kids.set(f.parent || '', [...(kids.get(f.parent || '') || []), f]);
  const draw = () => {
    const fixed = new Set(behind(o)), has = new Set(have || []), chosen = new Set([...o.features, ...fixed]), auto = needed(features, chosen), q = v.search.trim().toLowerCase();
    const hit = f => !q || f.title.toLowerCase().includes(q) || f.name.toLowerCase().includes(q) || (f.text || '').toLowerCase().includes(q);
    const line = f => {
      const sub = kids.get(f.name) || [], under = sub.map(line).filter(Boolean), me = hit(f);
      if (!me && !under.length) return null;
      const gone = remove?.includes(f.name), on = has.has(f.name) && !gone, no = core && f.gui;
      const note = no ? 'not in Server Core' : gone ? 'will be removed' : on ? 'installed' : fixed.has(f.name) ? 'from the role settings' : auto.has(f.name) ? 'needed by your choice' : '';
      const c = check(h('span', {}, f.title, note ? h('span', { class: 'muted' }, `, ${note}`) : null), on || chosen.has(f.name) || auto.has(f.name), { disabled: no || !on && (fixed.has(f.name) || auto.has(f.name)) || on && !remove, title: f.text || null, 'data-k': 'f-' + f.name });
      c.input.addEventListener('change', () => {
        if (on) remove.push(f.name);
        else if (gone) remove.splice(remove.indexOf(f.name), 1);
        else o.features = c.input.checked ? [...o.features, f.name] : o.features.filter(n => n !== f.name);
        draw();
      });
      if (!sub.length) return h('div', { class: 'leaf' }, c);
      const d = h('details', { open: !!q || v.open.has(f.name) || sub.some(s => o.features.includes(s.name)) }, h('summary', {}, c), h('div', { class: 'indent' }, under));
      d.addEventListener('toggle', () => { if (d.open) v.open.add(f.name); else v.open.delete(f.name); });
      return d;
    };
    const top = (kids.get('') || []), part = (name, l) => { const x = l.map(line).filter(Boolean); return x.length ? [h('h4', {}, name), x] : null; };
    const at = document.activeElement?.dataset?.k, y = box.scrollTop;
    box.replaceChildren(...[part('Roles', top.filter(f => f.kind === 'role')), part('Features', top.filter(f => f.kind !== 'role'))].flat(9).filter(Boolean));
    if (!box.childNodes.length) box.append(h('p', { class: 'muted' }, 'Nothing has this in its name or description.'));
    if (at?.startsWith('f-')) box.querySelector(`[data-k="${CSS.escape(at)}"]`)?.focus({ preventScroll: true });
    box.scrollTop = y;
    const extra = [...auto].filter(n => !has.has(n)).length;
    count.textContent = `${o.features.length + [...fixed].filter(n => !o.features.includes(n)).length} chosen${extra ? `, and ${extra} more that they need` : ''}${remove?.length ? `, ${remove.length} to remove` : ''}`;
  };
  const search = h('input', { type: 'search', value: v.search, placeholder: 'Search roles and features', 'aria-label': 'Search roles and features' });
  search.addEventListener('input', () => { v.search = search.value; draw(); });
  draw();
  return [search, box, count, flag(o, 'tools', 'Also install the management tools', 'The consoles and PowerShell commands of each role.')];
}

// ---- steps of the wizard ----

const view = d => (d.featureView ||= { search: '', open: new Set() });
export const stepServerNetwork = (d, redraw) => {
  const o = d.options;
  const pw = secret({ value: o.adminPassword || '', required: true, minlength: 8 });
  pw.addEventListener('input', () => { o.adminPassword = pw.value; });
  const show = check('Show it', false); show.input.addEventListener('change', () => { pw.type = show.input.checked ? 'text' : 'password'; });
  return [field('Administrator password', h('div', {}, pw, show), 'At least 8 characters, with three of these: capitals, small letters, digits, other characters.'),
    field('Fixed address', type(o.server, 'address', { placeholder: 'None: by DHCP' }), `On the client network, outside of ${d.settings.dhcpStart} to ${d.settings.dhcpEnd}, which this server hands out. You can enter another one for each installation. The router and the DNS server are the ones of this network.`),
    flag({ get on() { return o.tweaks.includes('remoteDesktop'); }, set on(x) { o.tweaks = x ? [...o.tweaks, 'remoteDesktop'] : o.tweaks.filter(t => t !== 'remoteDesktop'); } }, 'on', 'Turn on Remote Desktop', 'For administration. Two people can be connected at the same time.', redraw), serverSettings(o)];
};
export const stepDomain = (d, redraw) => [h('p', { class: 'lead' }, 'Optional. A domain manages accounts and computers in one place.'), domainFields(d.options.server, redraw, { domain: d.settings.domain })];
export const stepRoles = (d, redraw) => roleFields(d.options.server, redraw, { core: d.options.image.core });
export const stepFeatures = d => [h('p', { class: 'lead' }, 'Optional. Everything that Windows Server 2025 offers.'), ...featureList(d.features, d.options.server, view(d), { core: d.options.image.core })];

export function serverReview(o, features) {
  const s = o.server, m = { forest: 'New domain', replica: 'Extra domain controller for', join: 'Member of', present: 'Stays in' };
  return [['Address', s.address || 'By DHCP'], ['Active Directory', s.ad ? `${m[s.ad.mode]} ${s.ad.domain}` : 'None'], ['Roles', roles.filter(r => s[r.id]).map(r => r.name).join(', ') || 'None with settings'],
    ['Features', s.features.map(n => features.find(f => f.name === n)?.title || n).join(', ') || 'None'], ['Management tools', s.tools ? 'Yes' : 'No']];
}

// ---- what is asked for each installation ----

const label = { dsrm: 'Recovery password of Active Directory', join: a => `Password of ${a.user}` };
function secretsOf(o) {
  const l = [], a = o.ad;
  if (makesDC(o)) l.push(['dsrm', label.dsrm, 'For repairs of this domain controller (Directory Services Restore Mode). Write it down. At least 8 characters, with capitals, small letters and digits.']);
  if (a && a.mode !== 'forest' && a.user) l.push(['join', label.join(a), 'Only kept until the server has its roles.']);
  for (const c of o.nps?.clients || []) l.push(['radius:' + c.name, `RADIUS secret of ${c.name}`, 'The same one that is set in the device. At least 8 characters.']);
  return l;
}

// secretFields asks for the passwords that these options need.
export function secretFields(o) {
  const values = {};
  return { el: secretsOf(o).map(([id, name, hint]) => { const i = secret({ required: true }); i.addEventListener('input', () => { values[id] = i.value; }); return field(name, i, hint); }), get: () => values };
}

// askFor makes the fields for an installation, and returns what was entered.
export function askFor(o, c, { running = false } = {}) {
  const asked = secretFields(o), seen = running && c.windows.status?.nics?.filter(n => !n.main).map(n => [n.mac, `${n.name}, ${n.mac}`]), nics = seen || (c.inventory?.nics || []).filter(n => n.mac !== c.bootMac && !n.boot).map(n => [n.mac, `${n.name}: ${n.model || n.mac}`]);
  const adapter = select('', [['', nics.length ? 'Choose an adapter' : 'This client has no second adapter'], ...nics], { required: true });
  const addr = text(o.address, { placeholder: running ? 'As it is now' : 'By DHCP', required: !!makesDC(o) });
  const el = [field('Address of this server', addr, running ? 'On the client network. Empty leaves it as it is now.' : 'On the client network.'),
    asked.el,
    o.dhcp ? field('Adapter for the DHCP role', adapter, `For the network of ${o.dhcp.address}. The adapter on the client network can't be used.`) : null];
  return { el, get: () => ({ address: addr.value.trim(), secrets: asked.get(), adapter: o.dhcp ? adapter.value : '' }) };
}

// ---- a server that runs ----

let titles = null; // the features by name, once the list is loaded
export function serverPanel(s, c, refresh) {
  const w = c.windows;
  if (!w?.server) return null;
  const busy = w.setup;
  if (!titles) loadCatalog().then(cat => { titles = new Map(cat.features.map(f => [f.name, f])); refresh(); }).catch(() => {});
  return panel('Roles and features', h('div', { class: 'in' },
    h('p', {}, busy ? 'This server gets its roles now. See Jobs.' : w.features?.length ? [`${w.features.length} are installed: `, h('span', { class: 'muted' }, names(w.features))] : 'This server has not told which roles it has yet.')),
  button('Read again', async () => { try { await api('POST', `/clients/${c.id}/windows/roles${ofVM(c)}`, { options: { features: [] } }); toast('Requested'); } catch (e) { toast(e.message, true); } refresh(); }, '', { 'data-k': 'roles-read', disabled: busy }),
  button('Add or remove roles', () => rolesDialog(s, c, refresh), 'primary', { 'data-k': 'roles', disabled: busy || !w.features?.length }));
}
const names = l => titles ? l.filter(n => !titles.get(n)?.parent).map(n => titles.get(n)?.title || n).join(', ') : l.slice(0, 12).join(', ') + (l.length > 12 ? ' ...' : '');

async function rolesDialog(s, c, refresh) {
  let cat;
  try { cat = await loadCatalog(); } catch (e) { return toast(e.message, true); }
  titles ||= new Map(cat.features.map(f => [f.name, f]));
  const now = c.windows.status?.domain, o = { address: '', tools: true, features: [], ...(now ? { ad: { mode: 'present', domain: now, user: '' } } : {}) }, remove = [], v = { search: '', open: new Set() }, have = c.windows.features, body = h('div'), err = h('p', { class: 'err', role: 'alert', hidden: true });
  let step = 0;
  const back = button('Back', () => { step--; draw(); }), next = h('button', { type: 'submit', class: 'btn primary' });
  let ask = null;
  const frm = h('form', { class: 'wide-form', onsubmit: async e => {
    e.preventDefault(); err.hidden = true;
    if (step < 3) { step++; draw(); return; }
    next.disabled = true;
    try {
      const x = ask.get();
      await api('POST', `/clients/${c.id}/windows/roles${ofVM(c)}`, { options: { ...clone(o), address: x.address }, remove, secrets: x.secrets, adapter: x.adapter });
      d.close(); toast('Requested'); refresh();
    } catch (e) { err.textContent = sentence(e.message); err.hidden = false; }
    next.disabled = false;
  } }, body, err, h('div', { class: 'actions' }, button('Cancel', () => d.close()), h('span', { class: 'sp' }), back, next));
  const heads = ['Roles with settings', 'Active Directory', 'Everything else', 'Check'];
  function draw() {
    const parts = [
      () => roleFields(o, draw, {}),
      () => domainFields(o, draw, { domain: s.settings.domain, now, dc: have.includes('AD-Domain-Services') }),
      () => featureList(cat.features, o, v, { have, remove }),
      () => {
        ask = askFor(o, c, { running: true });
        const add = [...new Set([...o.features, ...behind(o)])].filter(n => !have.includes(n));
        return [h('p', {}, h('b', {}, 'To add: '), add.map(n => titles.get(n)?.title || n).join(', ') || 'nothing new'), h('p', {}, h('b', {}, 'To remove: '), remove.map(n => titles.get(n)?.title || n).join(', ') || 'nothing'),
          ask.el, h('div', { class: 'note warn' }, h('span', {}, 'The server restarts by itself if a role needs it, with one minute of warning. What people are doing on it is interrupted.'))];
      },
    ];
    body.replaceChildren(h('h3', {}, `${step + 1} of 4: ${heads[step]}`), ...[parts[step]()].flat(9).filter(Boolean));
    back.disabled = step === 0; next.textContent = step === 3 ? 'Apply' : 'Next';
  }
  const d = modal(`Roles of ${systemName(c)}`, [frm]);
  d.classList.add('wide');
  draw();
}
