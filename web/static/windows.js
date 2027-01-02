// Windows: the wizard for answer files, and the installation on a client.
import { h, api, toast, sentence, bytes, when, button, panel, list, table, field, text, number, select, check, form, modal, confirmBox } from './ui.js';

import { agentPanels, isUpdate } from './winagent.js';
import { stagesPart, notesPart, stepButtons, finishing, confirmErase, confirmEraseVM, driveName, diskName, targetsOf, noTarget, inVM } from './deploy.js';
import { pickDrivers, cleanDrivers, virtioBox, virtioPanel, virtioPC, pausePanel } from './drivers.js';
import { stepServerNetwork, stepDomain, stepRoles, stepFeatures, serverReview, askFor, serverPanel } from './winserver.js';
import { useFields, merge, templatePanel } from './srvtemplates.js';

let catalog = null;
export const loadCatalog = async () => (catalog ||= await api('GET', '/windows/catalog'));

// Wizards that were started here and not finished. They stay while the
// administrator looks at other pages, and the list of answer files shows them.
const unfinished = [];
let showNext = null; // the one to show when its page opens
const content = d => JSON.stringify([d.name, d.options]);
const touched = d => content(d) !== d.base;

const isoKey = i => i ? JSON.stringify([i.storage, i.path]) : '';
const nameIn = (l, id) => l.find(x => x.id === id)?.name ?? id;
const langName = id => nameIn(catalog.languages, id);
const MIN_DRIVE = 32 * 1024 ** 3;

// ---- wizard steps ----
// Every step is drawn from the draft's options and writes back to them.

export const pick = (o, k, options, after) => {
  const s = select(o[k], options);
  s.addEventListener('change', () => { o[k] = s.value; after?.(); });
  return s;
};
export const type = (o, k, attrs, make = text) => {
  const i = make(o[k], attrs);
  i.addEventListener('input', () => { o[k] = i.type === 'number' ? Number(i.value) : i.value; });
  return i;
};
const secret = (v, attrs) => h('input', { type: 'password', autocomplete: 'new-password', value: v ?? '', ...attrs });
export const flag = (o, k, label, hint, after) => {
  const c = check(label, o[k]);
  c.input.addEventListener('change', () => { o[k] = c.input.checked; after?.(); });
  return hint ? h('div', {}, c, h('div', { class: 'hint in-check' }, hint)) : c;
};
// member is a check box for one entry of a list such as tweaks or apps.
const member = (o, k, x) => {
  const c = check(x.name, o[k].includes(x.id));
  c.input.addEventListener('change', () => { o[k] = c.input.checked ? [...o[k], x.id] : o[k].filter(i => i !== x.id); });
  return x.hint ? h('div', {}, c, h('div', { class: 'hint in-check' }, x.hint)) : c;
};
const checks = (label, kids) => h('fieldset', { class: 'checks' }, h('legend', {}, label), kids);
const tweakSet = (o, group, label) => checks(label, catalog.tweaks.filter(t => t.group === group).map(t => member(o, 'tweaks', t)));

function stepWindows(d, redraw) {
  const o = d.options, cur = isoKey(o.iso);
  const isos = d.isos.map(([sid, sname, path]) => [JSON.stringify([sid, path]), `${path} (${sname})`]);
  if (cur && !isos.some(x => x[0] === cur)) isos.push([cur, `${o.iso.path} (not available now)`]);
  const iso = select(cur, [['', 'Choose an ISO'], ...isos], { required: true });
  iso.addEventListener('change', () => {
    const v = iso.value && JSON.parse(iso.value);
    o.iso = v ? { storage: v[0], path: v[1] } : null;
    o.image = { index: 0, name: '', languages: [] };
    d.images = null; d.imagesError = '';
    if (v) readImages(d, redraw);
    redraw();
  });
  const fits = i => !!o.server === i.edition.startsWith('Server');
  const images = d.images?.filter(fits) || (o.image.index ? [o.image] : []);
  const edition = select(String(o.image.index || ''), [['', 'Choose an edition'], ...images.map(i => [String(i.index), `${i.name}${i.arch !== 'x64' ? ` (${i.arch}, can't be used)` : ''}`])], { required: true });
  edition.addEventListener('change', () => {
    o.image = images.find(i => String(i.index) === edition.value) || { index: 0, name: '', languages: [] };
    if (o.image.index && !o.image.languages.includes(o.language)) o.language = o.image.languages[0] || 'en-US';
    redraw();
  });
  const langs = o.image.languages?.length ? o.image.languages : [o.language];
  const kind = select(o.server ? 'server' : '', [['', 'Windows 10 or 11'], ['server', 'Windows Server']]);
  kind.addEventListener('change', () => switchKind(d, kind.value === 'server', redraw));
  return [
    d.id && !d.draft ? null : field('For', kind),
    field('Name', type(d, 'name', { required: true, maxlength: 60, placeholder: 'Office computers' }), 'You choose the answer file by this name when you install a client.'),
    field('Windows ISO', iso, isos.length ? o.server ? 'A Windows Server 2025 ISO. Microsoft offers a trial for 180 days.' : 'A Windows 10 or 11 ISO for 64-bit Intel and AMD computers.' : h('span', {}, 'Add a storage with a Windows ISO first, under ', h('a', { href: '#server/storage' }, 'Storage'), '. What you entered here stays. Continue it in the list of answer files.')),
    d.reading ? field('Edition', h('div', { class: 'muted plain', role: 'status' }, 'Reading the editions from the ISO...'))
      : d.imagesError ? field('Edition', h('div', { class: 'err' }, sentence(d.imagesError)), button('Try again', () => { readImages(d, redraw); redraw(); }))
        : d.images && !images.length ? field('Edition', h('div', { class: 'err' }, o.server ? 'This ISO has no Windows Server. Choose Windows 10 or 11 above, or another ISO.' : 'This ISO is a Windows Server. Choose Windows Server above, or another ISO.'))
          : o.iso ? field('Edition', edition, [o.image.build ? `Windows build ${o.image.build}. ` : null, o.server ? 'Editions without "Desktop Experience" are Server Core: smaller, and only with a command line.' : null]) : null,
    o.image.index ? field('Display language', pick(o, 'language', langs.map(l => [l, langName(l)])), langs.length > 1 ? null : 'This ISO contains only this language.') : null,
    field('Product key', pick(o, 'keyMode', [...(o.server ? [] : [['firmware', 'Use this PC\'s built-in key']]), ['own', 'Use this key'], ['none', 'Enter it later in Windows']], redraw), o.server ? 'The trial needs none. Other editions ask for activation until you enter one.' : 'Many PCs sold with Windows have a key built in, which a client shows on its Hardware page. It only fits the edition it was made for, such as Home or Pro. If a PC has none, Windows asks for one later.'),
    o.keyMode === 'own' ? field('Key', type(o, 'key', { required: true, class: 'mono', placeholder: 'XXXXX-XXXXX-XXXXX-XXXXX-XXXXX', pattern: '\\s*([A-Za-z0-9]{5}-){4}[A-Za-z0-9]{5}\\s*', title: 'five groups of five letters and digits' })) : null];
}

// switchKind turns the wizard into the other one. What both of them ask in the
// beginning is kept.
async function switchKind(d, server, redraw) {
  const o = d.options;
  if (d.seen > 0 && !await confirmBox('Change to ' + (server ? 'Windows Server' : 'Windows 10 or 11'), 'The name, ISO, language and region stay. What you chose in the later steps starts again.', 'Change')) return redraw();
  const next = structuredClone(server ? catalog.serverDefaults : catalog.defaults);
  for (const k of ['iso', 'language', 'locales', 'country', 'timeZone']) next[k] = o[k];
  d.options = tidy(next); d.seen = 0; d.featureView = null;
  showNext = d; // it goes on, on the page of its new kind
  location.hash = server ? 'server/windows-server' : 'server/windows';
}

// tidy adds the lists that older answer files do not have.
function tidy(o) { o.drivers ||= []; o.updateFiles ||= []; return o; }

async function readImages(d, redraw) {
  const iso = d.options.iso, key = isoKey(iso);
  d.reading = true; d.imagesError = '';
  let images = null, error = '';
  try { images = await api('GET', `/windows/images?storage=${encodeURIComponent(iso.storage)}&path=${encodeURIComponent(iso.path)}`); } catch (e) { error = e.message; }
  if (isoKey(d.options.iso) !== key) return; // another ISO was chosen meanwhile
  d.reading = false; d.images = images; d.imagesError = error;
  if (images && !d.options.image.index) {
    const usable = images.filter(i => i.arch === 'x64' && !!d.options.server === i.edition.startsWith('Server'));
    const best = usable.find(i => i.edition === 'Professional') || (usable.length === 1 ? usable[0] : null);
    if (best) { d.options.image = best; if (!best.languages.includes(d.options.language)) d.options.language = best.languages[0] || 'en-US'; }
  }
  if (d.shown && d.step === 0) redraw();
}

function stepRegion(d, redraw) {
  const o = d.options, formats = catalog.locales.filter(l => l.keyboard).map(l => [l.id, l.name]), boards = catalog.keyboards.map(k => [k.id, k.name]);
  const rows = o.locales.map((l, i) => {
    const f = pick(l, 'locale', formats, () => {
      const x = catalog.locales.find(y => y.id === l.locale);
      l.keyboard = x.keyboard;
      if (i === 0 && x.geo) o.country = x.geo;
      redraw();
    });
    f.setAttribute('aria-label', 'Language and format');
    const k = pick(l, 'keyboard', boards);
    k.setAttribute('aria-label', 'Keyboard');
    return h('div', { class: 'line' }, f, k, o.locales.length > 1 ? button('Remove', () => { o.locales.splice(i, 1); redraw(); }, 'danger') : null);
  });
  return [
    field('Formats and keyboards', h('div', {}, rows, o.locales.length < 3 ? button('Add another', () => { o.locales.push({ locale: 'en-US', keyboard: '00000409' }); redraw(); }) : null), 'The first one sets how dates and numbers look. People can switch between the keyboards.'),
    field('Country', pick(o, 'country', [...catalog.countries].sort((a, b) => a.name.localeCompare(b.name)).map(c => [c.id, c.name]))),
    field('Time zone', pick(o, 'timeZone', [['', 'Let Windows choose from the country'], ...catalog.timeZones.map(t => [t.id, t.name])]))];
}

function stepComputer(d, redraw) {
  const o = d.options;
  return [
    field('Computer name', pick(o, 'nameMode', [['client', 'Same as the client\'s name on this server'], ['random', 'Let Windows make one up'], ['custom', 'Use this name']], redraw)),
    o.nameMode === 'custom' ? field('Name', type(o, 'computerName', { required: true, maxlength: 15, pattern: '\\s*[A-Za-z0-9\\-]{1,15}\\s*', title: 'up to 15 letters, digits and dashes' }), 'Every client installed with this answer file gets this same name.') : null,
    field('Recovery partition', h('div', {}, flag({ get on() { return o.recoveryMb > 0; }, set on(v) { o.recoveryMb = v ? 1000 : 0; } }, 'on', 'Create a recovery partition', null, redraw), o.recoveryMb > 0 ? type(o, 'recoveryMb', { min: 500, max: 100000, 'aria-label': 'Size in MB', required: true }, number) : null),
      'Holds the repair tools that start when Windows does not. The size is in MB. The rest of the drive becomes drive C.'),
    field('Options', h('div', {}, flag(o, 'compact', 'Compress the system files', 'Saves a few GB on small drives. Reading gets a little slower.'),
      o.server ? null : flag(o, 'skipNetCheck', 'Allow setup without internet', 'Without this, Windows 11 stops at a page that wants a network connection.')))];
}

function stepDrivers(d, redraw) {
  const o = d.options;
  o.drivers ||= [];
  return [h('p', { class: 'lead' }, 'Drivers are added to Windows before it starts for the first time.'),
    checks('VirtIO', [flag(o, 'virtio', 'Include the VirtIO drivers', 'For Windows that also runs in a VM on the client. Its drive and network can then be set to VirtIO.', redraw), o.virtio && !d.virtio.iso ? h('div', { class: 'indent' }, virtioBox(d.virtio, d.storages, d.router, d.refresh)) : null]),
    checks('Other drivers', [h('div', { class: 'hint' }, 'From an ISO on a storage, such as the driver pack of the PC\'s maker. Needed when Windows has no driver for the storage controller or the network adapter.'), o.drivers.map((x, i) => pickDrivers(x, d.isos, redraw, () => { o.drivers.splice(i, 1); redraw(); })),
      o.drivers.length < 5 ? button('Add drivers from an ISO', () => { o.drivers.push({ iso: null, folders: [] }); redraw(); }) : null]),
    checks('Pause', [flag(o, 'pauseForDrivers', 'Wait before the drive is erased', 'Setup then waits until you press Continue on the client\'s page for the installation. There you can choose more drivers.')])];
}

function stepAccounts(d, redraw) {
  const o = d.options, show = d.showSecrets ? { type: 'text' } : {};
  const pw = (x, k, label) => type(x, k, { 'aria-label': label, placeholder: 'No password', ...show }, secret);
  const acc = o.accounts.map((a, i) => h('div', { class: 'line' },
    type(a, 'name', { required: true, maxlength: 20, placeholder: 'User name', 'aria-label': 'User name' }), type(a, 'display', { placeholder: 'Full name (optional)', 'aria-label': 'Full name' }), pw(a, 'password', 'Password'),
    (s => { s.setAttribute('aria-label', 'Rights'); return s; })(pick({ get r() { return a.admin ? '1' : ''; }, set r(v) { a.admin = !!v; } }, 'r', [['1', 'Administrator'], ['', 'Standard user']])),
    button('Remove', () => { o.accounts.splice(i, 1); redraw(); }, 'danger')));
  const local = o.accountMode === 'local';
  const expiry = { get m() { return o.passwordDays < 0 ? 'default' : o.passwordDays ? 'days' : 'never'; }, set m(v) { o.passwordDays = { default: -1, never: 0, days: 90 }[v]; } };
  return [
    field('Accounts', pick(o, 'accountMode', [['local', 'Create these local accounts'], ['askLocal', 'Ask for a local account at the computer'], ['askMicrosoft', 'Ask for a Microsoft account at the computer']], () => { if (o.accountMode === 'local' && !o.accounts.length) { o.accounts.push({ name: 'Admin', display: '', password: '', admin: true }); o.logon = 'first'; } redraw(); }),
      local ? null : 'Windows waits for somebody at the computer to finish the setup.'),
    local ? field('Local accounts', h('div', {}, acc, o.accounts.length < 15 ? button('Add account', () => { o.accounts.push({ name: '', display: '', password: '', admin: false }); redraw(); }) : null)) : null,
    local ? field('First sign-in', pick(o, 'logon', [['first', 'Sign in by itself, once, as the first administrator above'], ['administrator', 'Sign in by itself, once, as the built-in Administrator'], ['none', 'Wait for somebody to sign in']], redraw),
      'Signing in once finishes the setup, and this server then shows that Windows is ready.') : null,
    local && o.logon === 'administrator' ? field('Administrator password', pw(o, 'adminPassword', 'Administrator password')) : null,
    local ? field('', flag({ get s() { return d.showSecrets; }, set s(v) { d.showSecrets = v; } }, 's', 'Show passwords', null, redraw)) : null,
    field('Passwords expire', h('div', {}, pick(expiry, 'm', [['never', 'Never'], ['default', 'After 42 days (Windows\' default)'], ['days', 'After this many days']], redraw), o.passwordDays > 0 ? type(o, 'passwordDays', { min: 1, max: 999, required: true, 'aria-label': 'Days' }, number) : null)),
    field('Lock accounts', pick(o, 'lockoutMode', [['default', 'After 10 wrong passwords, for 10 minutes (Windows\' default)'], ['custom', 'With these limits'], ['off', 'Never']], redraw), o.lockoutMode === 'off' ? 'Anybody on the network can then try passwords without limit.' : null),
    o.lockoutMode === 'custom' ? field('Wrong passwords', type(o, 'lockoutTries', { min: 1, max: 999, required: true }, number)) : null,
    o.lockoutMode === 'custom' ? field('Minutes locked', type(o, 'lockoutMinutes', { min: 1, max: 99999, required: true }, number)) : null];
}

function stepNetwork(d, redraw) {
  const o = d.options, w = o.wifi;
  return [
    field('Wi-Fi', pick(w, 'mode', [['skip', 'Don\'t set up Wi-Fi'], ['profile', 'Connect to this network'], ['ask', 'Ask at the computer']], redraw), 'A network cable always works without a setting here.'),
    ...w.mode === 'profile' ? [
      field('Network name', type(w, 'ssid', { required: true, maxlength: 32 })),
      field('', flag(w, 'hidden', 'The network does not show its name')),
      field('Security', pick(w, 'security', [['wpa2', 'WPA2 password'], ['wpa3', 'WPA3 password'], ['open', 'None']], redraw)),
      w.security === 'open' ? null : field('Password', type(w, 'password', { required: true, minlength: 8, maxlength: 63, ...d.showSecrets ? { type: 'text' } : {} }, secret)),
      w.security === 'open' ? null : field('', flag({ get s() { return d.showSecrets; }, set s(v) { d.showSecrets = v; } }, 's', 'Show password', null, redraw))] : [],
    field('Privacy questions', pick(o, 'privacy', [['off', 'Answer all with no'], ['on', 'Answer all with yes'], ['ask', 'Ask at the computer']]), 'Location, diagnostic data, advertising ID and similar.')];
}

function stepLook(d, redraw) {
  const o = d.options, t = o.theme;
  const colour = (x, k, label) => type(x, k, { type: 'color', 'aria-label': label });
  const own = (k, all) => ({ get v() { return o[k] !== null; }, set v(on) { o[k] = on ? all : null; } });
  const wall = { get v() { return o.wallpaper ? '1' : ''; }, set v(x) { o.wallpaper = x ? '#1c5f85' : ''; } };
  const mode = k => pick({ get v() { return t[k] ? '1' : ''; }, set v(x) { t[k] = !!x; } }, 'v', [['', 'Light'], ['1', 'Dark']]);
  return [
    field('Colors', pick({ get v() { return t.custom ? '1' : ''; }, set v(x) { t.custom = !!x; } }, 'v', [['', 'Windows\' default'], ['1', 'Choose']], redraw)),
    ...t.custom ? [field('Taskbar and Start', mode('systemDark')), field('Apps', mode('appsDark')), field('Accent color', colour(t, 'accent', 'Accent color')),
      field('', h('div', {}, flag(t, 'accentStart', 'Use it on the taskbar and Start menu'), flag(t, 'accentBorders', 'Use it on title bars and borders'), flag(t, 'transparency', 'Transparency')))] : [],
    field('Desktop background', h('div', {}, pick(wall, 'v', [['', 'Windows\' own picture'], ['1', 'One color']], redraw), o.wallpaper ? colour(o, 'wallpaper', 'Background color') : null)),
    field('Visual effects', pick(o, 'effects', [['default', 'Let Windows choose'], ['appearance', 'Best appearance'], ['performance', 'Best performance']])),
    field('Hidden files', pick(o, 'hiddenFiles', [['hide', 'Hide'], ['show', 'Show'], ['showSystem', 'Show, also system files']])),
    field('Taskbar search', pick(o, 'search', [['box', 'Search box'], ['label', 'Icon and label'], ['icon', 'Icon'], ['hide', 'Hidden']])),
    field('Desktop icons', h('div', {}, flag(own('desktopIcons', ['RecycleBin']), 'v', 'Choose them', null, redraw), o.desktopIcons ? h('div', { class: 'grid' }, catalog.desktopIcons.map(x => member(o, 'desktopIcons', x))) : null)),
    field('Folders in Start', h('div', {}, flag(own('startFolders', []), 'v', 'Choose them', 'Windows 11. These appear next to the power button.', redraw), o.startFolders ? h('div', { class: 'grid' }, catalog.startFolders.map(x => member(o, 'startFolders', x))) : null)),
    tweakSet(o, 'desktop', 'Desktop and File Explorer'), tweakSet(o, 'taskbar', 'Taskbar and Start menu')];
}

export const serverSettings = o => checks('Settings', catalog.tweaks.filter(t => catalog.serverTweaks.includes(t.id) && t.id !== 'remoteDesktop').map(t => member(o, 'tweaks', t)));

function stepSystem(d) {
  const o = d.options;
  return [
    field('Num Lock at start', pick(o, 'numLock', [['default', 'Windows\' default'], ['on', 'On'], ['off', 'Off']])),
    field('Caps Lock key', pick(o, 'capsLock', [['default', 'Works as usual'], ['ignore', 'Does nothing']])),
    tweakSet(o, 'system', 'System'),
    checks('Security', [flag(o, 'noDefender', 'Turn off Microsoft Defender', 'Lowers security. Do this only when another virus scanner is installed.'), catalog.tweaks.filter(t => t.group === 'security').map(t => member(o, 'tweaks', t))]),
    tweakSet(o, 'edge', 'Microsoft Edge')];
}

function stepApps(d, redraw) {
  const o = d.options;
  return [h('p', { class: 'lead' }, 'The apps you check here are removed. Which of them are in Windows depends on the edition.'),
    h('div', { class: 'actions tight' }, button('Check all', () => { o.remove = catalog.apps.map(a => a.id); redraw(); }), button('Uncheck all', () => { o.remove = []; redraw(); })),
    h('div', { class: 'grid' }, catalog.apps.map(a => member(o, 'remove', a)))];
}

function stepSoftware(d, redraw) {
  const o = d.options, lists = d.software.lists, u = o.updates, files = d.software.packages.filter(isUpdate);
  o.updateFiles ||= [];
  const software = h('a', { href: '#server/software' }, 'Software');
  return [h('p', { class: 'lead' }, 'Optional. This server starts all of this as soon as Windows is ready, in this order. The computer restarts by itself in between.'),
    checks('1. Update files from a storage', [files.length ? files.map(p => member(o, 'updateFiles', p)) : h('div', { class: 'muted plain' }, 'There are none yet. Add a downloaded update under ', software, ' as a package of the type "File from storage". What you entered here stays. Continue it in the list of answer files.'),
      h('div', { class: 'hint' }, 'They come from this server\'s network, so Windows Update does not download them again.')]),
    checks('2. Windows Update', [flag(u, 'install', 'Install Windows updates', 'Looks for updates, installs them, restarts and looks again until there are none.', redraw),
      u.install ? h('div', { class: 'indent' }, flag(u, 'optional', 'Optional updates'), flag(u, 'drivers', 'Drivers')) : null]),
    checks('3. Software', [field('Package list', pick(o, 'software', [['', 'None'], ...lists.map(l => [l.id, l.name])]), lists.length ? 'The list is taken as it is when Windows is ready. Update files in it are installed in the first step.' : h('span', {}, 'There are no package lists yet. Make one under ', h('a', { href: '#server/software' }, 'Software'), '. What you entered here stays. Continue it in the list of answer files.'))]),
    h('p', { class: 'muted' }, 'If something can\'t be installed, the client\'s page says so and the rest still goes on.'),
    d.router ? null : h('div', { class: 'note warn' }, h('span', {}, 'No router is set, so the clients have no internet. Windows Update and winget packages need it. Set one under ', h('a', { href: '#server/network' }, 'Network'), '.'))];
}

const phases = [['system', 'Before the first sign-in, as the system'], ['firstLogon', 'At the first sign-in, as an administrator'], ['userOnce', 'Once for every new user, as that user'], ['defaultUser', 'On the default user\'s registry (HKU\\DefaultUser)']];
const types = [['ps1', 'PowerShell (.ps1)'], ['cmd', 'Batch file (.cmd)'], ['reg', 'Registry file (.reg)'], ['vbs', 'VBScript (.vbs)']];

function stepScripts(d, redraw) {
  const o = d.options;
  return [h('p', { class: 'lead' }, 'Optional. Your own scripts run after everything else in this wizard.'),
    o.scripts.map((s, i) => h('fieldset', { class: 'script' }, h('legend', {}, `Script ${i + 1}`),
      field('Runs', pick(s, 'phase', phases)), field('Type', pick(s, 'type', types)),
      type(s, 'text', { rows: 8, required: true, class: 'mono', spellcheck: 'false', 'aria-label': 'Script text' }, (v, a) => h('textarea', a, v)),
      button('Remove script', () => { o.scripts.splice(i, 1); redraw(); }, 'danger'))),
    o.scripts.length < 20 ? button('Add script', () => { o.scripts.push({ phase: 'system', type: 'ps1', text: '' }); redraw(); }) : null];
}

function stepReview(d) {
  const o = d.options, names = (all, ids) => ids.length ? ids.map(i => nameIn(all, i)).join(', ') : 'None';
  const pickName = { client: 'The client\'s name', random: 'Made up by Windows', custom: o.computerName };
  return [list([
    ['Name', d.name || h('span', { class: 'err' }, 'Missing')],
    ['Windows', o.image.name ? `${o.image.name}, ${langName(o.language)}` : h('span', { class: 'err' }, 'No edition chosen')], ['ISO', o.iso?.path || h('span', { class: 'err' }, 'None chosen')],
    ['Product key', { firmware: 'Built into the PC, if any', none: 'Later', own: o.key }[o.keyMode]],
    ['Region', o.locales.map(l => `${nameIn(catalog.locales, l.locale)}, ${nameIn(catalog.keyboards, l.keyboard)} keyboard`).map(t => h('div', {}, t))],
    ['Country', `${nameIn(catalog.countries, o.country)}, ${o.timeZone ? nameIn(catalog.timeZones, o.timeZone) : 'time zone chosen by Windows'}`],
    ['Computer name', pickName[o.nameMode]],
    ['Drivers', [o.virtio && 'VirtIO', ...(o.drivers || []).map(x => x.iso ? `${x.iso.path} (${x.folders.length ? x.folders.length + ' folders' : 'all'})` : null), o.pauseForDrivers && 'pause to choose more'].filter(Boolean).join(', ') || 'Only what Windows has'],
    ...(o.server ? serverReview(o, d.features) : []), !o.server && ['Accounts', o.accountMode === 'local' ? o.accounts.map(a => h('div', {}, `${a.name || '(no name)'}, ${a.admin ? 'administrator' : 'standard user'}${a.password ? '' : ', no password'}`)) : 'Asked at the computer'],
    !o.server && ['Wi-Fi', { skip: 'None', ask: 'Asked at the computer', profile: o.wifi.ssid }[o.wifi.mode]],
    ['Settings', names(catalog.tweaks, o.tweaks)], !o.server && ['Defender', o.noDefender ? 'Turned off' : 'On'], !o.server && ['Removed apps', names(catalog.apps, o.remove)], ['Update files', names(d.software.packages, o.updateFiles || [])], ['Windows updates', o.updates.install ? ['Yes', o.updates.optional && 'with optional updates', o.updates.drivers && 'with drivers'].filter(Boolean).join(', ') : 'No'], ['Package list', o.software ? nameIn(d.software.lists, o.software) : 'None'], ['Own scripts', String(o.scripts.length)]]),
  h('p', { class: 'muted' }, 'The answer file contains the passwords and the product key. Windows can\'t use them in protected form, so handle a downloaded copy with care.')];
}

const clientSteps = [['Windows', stepWindows], ['Region and keyboard', stepRegion], ['Computer and drive', stepComputer], ['Drivers', stepDrivers], ['Accounts', stepAccounts], ['Network and privacy', stepNetwork],
  ['Desktop', stepLook], ['System and security', stepSystem], ['Apps', stepApps], ['Updates and software', stepSoftware], ['Scripts', stepScripts], ['Check and save', stepReview]];
const serverSteps = [['Windows Server', stepWindows], ['Region and keyboard', stepRegion], ['Computer and drive', stepComputer], ['Drivers', stepDrivers], ['Administrator and network', stepServerNetwork], ['Active Directory', stepDomain],
  ['Roles', stepRoles], ['Other roles and features', stepFeatures], ['Updates and software', stepSoftware], ['Scripts', stepScripts], ['Check and save', stepReview]];
const stepsOf = o => o.server ? serverSteps : clientSteps;

// wizard shows d in el. close goes back to the list.
function wizard(el, d, refresh, close) {
  const nav = h('ol', { class: 'steps' }), title = h('h3'), body = h('div'), err = h('p', { class: 'err', role: 'alert', hidden: true }), finished = d.id && !d.draft;
  let steps = stepsOf(d.options);
  const back = button('Back', () => go(d.step - 1)), next = h('button', { type: 'submit', class: 'btn primary' });
  const end = () => { unfinished.splice(unfinished.indexOf(d), 1); close(); refresh(); };
  const fail = e => { err.textContent = sentence(e.message); err.hidden = false; };
  async function cancel() {
    if (!touched(d)) return end();
    if (finished) {
      if (await confirmBox('Close the wizard', 'Your changes are not saved. The answer file stays as it was.', 'Close without saving', true)) end();
      return;
    }
    const m = modal('Close the wizard', [h('p', { style: 'margin-top:0' }, 'This answer file is not finished. You can keep what you entered as a draft and go on later.'), h('div', { class: 'actions' },
      button('Back to the wizard', () => m.close()), button('Discard', () => { m.close(); end(); }, 'danger'), button('Save as draft', () => { m.close(); saveDraft(); }, 'primary'))], { question: true });
  }
  const frm = h('form', { class: 'wide-form', onsubmit: e => { e.preventDefault(); d.step === steps.length - 1 ? save() : go(d.step + 1); } }, body, err,
    h('div', { class: 'actions' }, button('Cancel', cancel), finished ? null : button('Save as draft', saveDraft), h('span', { class: 'sp' }), back, next));
  // A step is left only when it is filled in properly, but going back always works.
  function go(n) {
    if (n > d.step && !frm.reportValidity()) return;
    d.step = n; d.seen = Math.max(d.seen, n);
    err.hidden = true;
    draw();
    title.scrollIntoView({ block: 'nearest' }); title.focus();
  }
  function draw() {
    steps = stepsOf(d.options);
    const [name, build] = steps[d.step], last = d.step === steps.length - 1;
    const at = [...body.querySelectorAll('input,select,textarea,button')].indexOf(document.activeElement);
    title.textContent = name; title.tabIndex = -1;
    body.replaceChildren(...[build(d, draw)].flat(9).filter(Boolean));
    if (at >= 0) body.querySelectorAll('input,select,textarea,button')[at]?.focus(); // a choice showed or hid other fields
    back.disabled = d.step === 0;
    next.textContent = last ? 'Save answer file' : 'Next';
    nav.replaceChildren(...steps.map(([n], i) => h('li', {}, h('button', { type: 'button', 'aria-current': i === d.step ? 'step' : null, disabled: i > d.seen, onclick: () => go(i) }, h('span', { class: 'n' }, String(i + 1)), n))));
  }
  const put = draft => api(d.id ? 'PUT' : 'POST', '/windows/answers' + (d.id ? '/' + d.id : ''), { name: d.name, draft, options: { ...d.options, drivers: draft ? d.options.drivers : cleanDrivers(d.options.drivers || []) } });
  async function save() {
    err.hidden = true; next.disabled = true;
    try { await put(false); toast('Answer file saved'); end(); } catch (e) { fail(e); }
    next.disabled = false;
  }
  async function saveDraft() {
    err.hidden = true;
    try { await put(true); toast('Draft saved'); end(); } catch (e) { fail(e); }
  }
  el.replaceChildren(h('div', { class: 'wizard' }, nav, h('section', { class: 'panel' }, h('header', {}, title, h('span', { class: 'sp' }), h('span', { class: 'muted' }, finished ? 'Change an answer file' : 'New answer file'), button('Cancel', cancel, '', { 'data-k': 'wizard-cancel' })), h('div', { class: 'in' }, frm))));
  d.shown = true;
  draw();
  if (d.options.iso && !d.images && !d.reading) readImages(d, draw);
  const live = () => JSON.stringify([d.isos, d.virtio, d.storages.map(t => [t.id, t.live.online])]);
  let seen = live();
  return { d, update() { const k = live(); if (k === seen) return; seen = k; if (d.step === 0 || steps[d.step][1] === stepDrivers) draw(); } };
}

// ---- the server's pages for answer files ----

const allIsos = s => s.storages.flatMap(t => t.live.isos.map(i => [t.id, t.name, i.path]));

// answersPage is the page of one kind: for Windows Server, or for Windows 10 and 11.
const answersPage = server => ({
  open(el, { refresh, swap }) {
    let wiz = null, state = null;
    const system = server ? 'Windows Server' : 'Windows 10 and 11', fits = o => !!o.server === server;
    const live = () => ({ isos: allIsos(state), virtio: state.virtio, storages: state.storages, software: state.software, router: state.settings.router, settings: state.settings });
    const start = async (src, copy) => {
      try {
        await loadCatalog();
        const a = src ? await api('GET', '/windows/answers/' + src.id) : { name: '', options: structuredClone(server ? catalog.serverDefaults : catalog.defaults) };
        const d = { id: copy ? undefined : a.id, draft: !copy && a.draft, name: copy ? `Copy of ${a.name}`.slice(0, 60) : a.name, options: tidy(a.options), step: 0, seen: src && !a.draft ? stepsOf(a.options).length - 1 : 0, refresh, features: catalog.features, ...live() };
        d.base = copy ? '' : content(d);
        unfinished.push(d);
        show(d);
      } catch (e) { toast(e.message, true); }
    };
    const show = d => { wiz = wizard(el, d, refresh, list); };
    const list = () => { if (wiz) wiz.d.shown = false; wiz = null; el.replaceChildren(); draw(); };
    const remove = async a => {
      if (!await confirmBox(a.draft ? 'Remove the draft' : 'Remove the answer file', `"${a.name}" is deleted.` + (a.draft ? '' : ' Clients that were installed with it are not affected.'), 'Remove', true)) return;
      try { await api('DELETE', '/windows/answers/' + a.id); refresh(); } catch (e) { toast(e.message, true); }
    };
    const discard = async d => {
      if (!await confirmBox('Discard the changes', `What you entered in "${d.name || 'the unfinished answer file'}" is deleted.`, 'Discard', true)) return;
      unfinished.splice(unfinished.indexOf(d), 1); draw();
    };
    const tag = t => h('span', { class: 'muted' }, ` (${t})`);
    const isoCell = iso => h('td', {}, iso ? iso.path : '', !iso || state.storages.some(t => t.id === iso.storage && t.live.isos.some(i => i.path === iso.path)) ? null : tag('not available now'));
    const row = (name, edition, iso, at, ...b) => h('tr', {}, h('td', {}, name), h('td', {}, edition), isoCell(iso), h('td', { class: 'num' }, at), h('td', {}, h('div', { class: 'actions tight' }, b)));
    const draw = () => {
      const mine = unfinished.filter(d => fits(d.options)), rows = [
        ...mine.map((d, i) => row([d.name || 'No name yet', tag(d.id && !d.draft ? 'changes not saved' : 'not finished')], d.options.image?.name || system, d.options.iso, 'In this browser', button('Continue', () => show(d), 'primary', { 'data-k': 'go-' + i }), button('Discard', () => discard(d), 'danger', { 'data-k': 'no-' + i }))),
        ...state.answers.filter(a => fits(a) && !mine.some(d => d.id === a.id)).map(a => a.draft ? row([a.name, tag('draft')], a.edition || system, a.iso, when(a.updated), button('Continue', () => start(a), 'primary', { 'data-k': 'edit-' + a.id }), button('Remove', () => remove(a), 'danger', { 'data-k': 'rm-' + a.id }))
          : row(a.name, a.edition, a.iso, when(a.updated), button('Edit', () => start(a), '', { 'data-k': 'edit-' + a.id }), button('Copy', () => start(a, true), '', { 'data-k': 'copy-' + a.id }),
            h('a', { class: 'btn', href: `/api/windows/answers/${a.id}/autounattend.xml`, download: 'autounattend.xml' }, 'Download'), button('Remove', () => remove(a), 'danger', { 'data-k': 'rm-' + a.id })))];
      swap(el, panel(`Answer files for ${system}`, table(['Name', 'Windows', 'ISO', 'Changed', ''], rows, 'No answer files yet. The wizard asks what Windows Setup would ask, and more. Then Windows installs without questions.'),
        button('New answer file', () => start(), 'primary', { 'data-k': 'new' })), virtioPanel(state, refresh),
      h('p', { class: 'muted' }, 'To install Windows, open the Boot menu of a client, under Settings, and choose Windows under Deployments. A downloaded autounattend.xml also works on a USB drive made from the same ISO. That copy asks which drive to erase, and does not install drivers, the agent, updates or software.'));
    };
    return {
      close() { if (wiz && wiz.d !== showNext) { wiz.d.shown = false; if (!touched(wiz.d)) unfinished.splice(unfinished.indexOf(wiz.d), 1); } },
      update(s) {
        state = s;
        for (const d of unfinished) Object.assign(d, live());
        if (showNext && fits(showNext.options)) { const d = showNext; showNext = null; show(d); }
        if (wiz) wiz.update(); else draw();
      },
    };
  },
});
export const windowsPage = answersPage(false), windowsServerPage = answersPage(true);

// ---- Windows on a client ----

export const installing = c => !!c.deploy && ['waiting', 'installing'].includes(c.deploy.stage);

// deployState is the client's state in a few words, or null when Windows has no part in it.
export function deployState(c) {
  const d = c.deploy, os = d?.linux ? 'Linux' : 'Windows';
  if (d?.linux && d.stage === 'installing') return `Installing Linux, ${d.linux.percent || 0}%`;
  if (d?.stage === 'waiting') return c.online ? `${os} installation starts` : `Offline, ${os} installation waits`;
  if (d?.stage === 'installing' && c.online) return 'Installing Windows';
  if (d?.stage === 'starting' && c.orchestration === 'drive:' + d.disk && !c.online) return d.linux ? 'Starting Linux' : 'Windows is finishing its setup';
  return null;
}

const helpFor = (c, d) => ({
  waiting: c.online ? 'The client gets ready.' : 'Turn the client on, or restart it. The installation then starts by itself.',
  installing: d.paused ? 'Setup waits before it erases the drive.' : 'This usually takes 5 to 20 minutes. Keep the client turned on.',
  starting: inVM(d) ? 'The VM restarts a few times. Open the console to watch it. When its setup is done, it goes on with the roles, updates and software you chose.' : 'The client restarts a few times and shows its progress on its own screen. When its setup is done, it goes on with the updates and software you chose.',
  finishing: 'Windows can be used already. It restarts by itself when updates need it. You can cancel a step under Jobs, or all of them here.',
  ready: inVM(d) ? 'Windows runs in this client\'s VM. Open the console to use it.' : 'Windows runs on the client itself, so this server shows no console for it. The client starts Windows each time until you choose something else in its boot menu.',
  failed: '"Install again" uses the same answers. You can change them below first.', canceled: '"Install again" uses the same answers. You can change them below first.',
}[d.stage]);

export function windowsProgress(c, refresh, again) {
  const d = c.deploy;
  if (!d || d.linux) return null;
  return panel('Installation', h('div', { class: 'in' }, stagesPart(c), finishing(c), h('p', {}, helpFor(c, d)), notesPart(d),
    list([['Windows', d.edition], ['Answer file', d.name], ['Drive', d.diskName], d.drivers && ['Added drivers', String(d.drivers)], ['Requested', when(d.started)], ['Last change', when(d.changed)]]),
    stepButtons(c, refresh, again, d.stage === 'installing' ? button('Open console', () => { location.hash = `client/${c.id}/screen`; }, '', { 'data-k': 'console' }) : null)));
}

// windowsKeys changes when the form below has to be drawn again.
export const windowsKeys = (s, c) => [s.answers, c.windowsKey, c.inventory?.disks, installing(c), c.deploy?.id, c.deploy?.stage === 'canceled'];

// windowsInstall is the form that installs Windows, or what has to be done
// before. It remembers in keep what was chosen. With v, it goes on a drive of that VM.
export function windowsInstall(s, c, refresh, keep = {}, v = null) {
  const inv = c.inventory, disks = (inv?.disks || []).filter(d => !d.bootDrive && !d.borrowed), d0 = c.deploy && !c.deploy.linux && (c.deploy.vm?.id ?? null) === (v ? v.id : null) ? c.deploy : null, answers = s.answers.filter(a => !a.draft);
  if (!inv) return h('div', { class: 'note' }, 'Installing Windows from here becomes possible after the client has started once from its iPXE drive.');
  if (!answers.length) return h('div', { class: 'note' }, h('span', {}, 'Windows is installed with an answer file. The wizard makes one.'), button('Open the wizard', () => { location.hash = 'server/windows'; }, 'primary'));
  if (v && !targetsOf(v).length) return noTarget(c, v);
  const again = d0 && ['canceled', 'failed'].includes(d0.stage);
  const ans = select(keep.answer ?? d0?.answer, [['', 'Choose an answer file'], ...answers.map(a => [a.id, `${a.name} (${a.edition})`])], { required: true });
  const disk = v ? select(keep.disk ?? (again ? d0.vm.disk : targetsOf(v)[0].id), targetsOf(v).map(d => [d.id, diskName(v, d)])) : select(keep.disk ?? (again ? d0.disk : ''), [['', 'Choose a drive'], ...disks.filter(d => d.sizeBytes >= MIN_DRIVE).map(d => [d.path, driveName(d)])], { required: true });
  const productKey = h('div'), extra = h('div'), where = select(keep.where ?? (again && d0.inVm ? 'vm' : ''), [['', 'On the machine itself, without the hypervisor'], ['vm', 'In this client\'s VM, with a console in this web interface']]);
  let more = null;
  const about = () => {
    const a = answers.find(x => x.id === ans.value);
    more = a?.server ? askFor(a.server, c) : null;
    if (more && s.serverTemplates.length) {
      const first = more, use = useFields(s, c, a.server);
      more = { el: [first.el, use.el], get: () => merge(first.get(), use.get()) };
    }
    extra.replaceChildren(...(more ? [more.el].flat(9).filter(Boolean) : []));
    productKey.textContent = a?.keyMode !== 'firmware' ? '' : !c.windowsKey ? 'This PC has no built-in product key, so Windows asks for one later.'
      : c.windowsKey.generic ? 'This PC\'s built-in product key is a generic one that does not activate Windows.'
        : `This PC's built-in product key is used. It only fits the edition it was made for, such as Home or Pro. This answer file installs ${a.edition}.`;
  };
  ans.addEventListener('change', about); about();
  const f = form([
    field('Answer file', ans, [h('span', {}, 'Made with the wizards on the server, for ', h('a', { href: '#server/windows' }, 'Windows 11'), ' and ', h('a', { href: '#server/windows-server' }, 'Server'), '.'), productKey]),
    field('Drive', disk, 'Everything on this drive is erased. It needs at least 32 GB.'),
    v ? null : field('Windows then runs', where, 'For the VM, its hardware is set up for this drive, and it starts together with the client. You can change that later.'), extra], async () => {
    const d = disks.find(x => x.path === disk.value), a = answers.find(x => x.id === ans.value);
    if (v ? !await confirmEraseVM(c, v, disk.value, a.edition, 'Windows') : !await confirmErase(c, d, a.edition, 'Windows', c.online ? null : h('p', {}, 'The client is offline. The installation starts the next time it starts from its iPXE drive.'))) return;
    await api('POST', `/clients/${c.id}/windows`, { answer: ans.value, ...(v ? { vm: { id: v.id, disk: disk.value } } : { disk: disk.value, inVm: where.value === 'vm' }), ...more?.get() });
    for (const k of Object.keys(keep)) delete keep[k];
    toast('Installation requested'); refresh();
  }, 'Install Windows');
  f.addEventListener('change', () => Object.assign(keep, { answer: ans.value, disk: disk.value, where: where.value }));
  return f;
}

// windowsPC is the page of a PC or VM whose Windows has our agent.
export const windowsPC = {
  open(el, { refresh, swap }) {
    return { update(s, c) { swap(el, agentPanels(s, c, refresh) || h('div', { class: 'note' }, 'No agent has connected from this client yet.'), serverPanel(s, c, refresh), templatePanel(s, c, refresh), virtioPC(s, c, refresh), ['ready', 'canceled'].includes(c.deploy?.stage) ? null : windowsProgress(c, refresh)); } };
  },
};

// deployWindows installs Windows on a drive of the client and shows how that goes.
export const deployWindows = {
  open(el, { refresh, swap }) {
    const top = h('div'), bottom = h('div'), pause = pausePanel(refresh), keep = {};
    el.append(pause.el, top, bottom);
    let shown = '';
    return {
      update(s, c) {
        pause.update(s, c);
        swap(top, windowsProgress(c, refresh, c.deploy?.vm ? null : () => bottom.querySelector('form')?.requestSubmit()));
        const key = JSON.stringify(windowsKeys(s, c));
        if (key === shown) return;
        shown = key;
        if (installing(c)) return bottom.replaceChildren(c.deploy.linux ? h('div', { class: 'note' }, 'Linux is being installed on this client.') : '');
        const f = windowsInstall(s, c, refresh, keep);
        bottom.replaceChildren(f.tagName !== 'FORM' ? f : panel('Install Windows', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'Windows is installed on one of the client\'s own drives.'), f)));
      },
    };
  },
};
