// PCs that run Windows with our agent: state, software, updates and commands.
import { isHost, machinesOf } from './machines.js';
import { labelButton, printLabels } from './labels.js';
import { pictureButton, takePictures } from './pictures.js';
import { h, api, toast, sentence, bytes, pct, duration, when, button, panel, list, table, meter, field, text, number, select, check, form, modal, confirmBox } from './ui.js';
import { chart } from './chart.js';
import { bootNotes } from './boot.js';
import { pickFile } from './storage.js';
import { groupButtons } from './groups.js';
import { installsPanel } from './deploy.js';
import { editShell, words } from './linux.js';
import { diagButton } from './diag.js';

// A system with our agent runs on the PC itself or in one of its VMs. inVM gives the client as it is for the system of a VM:
// windows is that of the VM, and inVM the VM. So what follows works for both.
export const inVM = (c, v) => ({ ...c, windows: v.windows, inVM: v });
export const systemsOf = s => machinesOf(s).flatMap(c => [c, ...c.vms.map(v => inVM(c, v))]).filter(x => x.windows);
export const systemName = x => x.inVM ? isHost(x) ? `${x.inVM.name} on this server` : `${x.inVM.name} on ${x.id} (${x.name})` : `${x.id} (${x.name})`;
// ofVM goes behind an address of the API that is about one system.
export const ofVM = x => x.inVM ? '?vm=' + x.inVM.id : '';
// deployed is the system that the last installation made, and hasDeploy tells whether that is this one.
export const deployed = c => c.deploy?.vm ? c.vms.find(v => v.id === c.deploy.vm.id)?.windows : c.windows;
export const hasDeploy = x => !!x.deploy && (x.deploy.vm?.id ?? null) === (x.inVM ? x.inVM.id : null);

export const osOf = x => x.windows?.linux ? 'Linux' : 'Windows';
export const systemPage = x => `client/${x.id}/${x.inVM ? `vm/${x.inVM.id || 'first'}/` : ''}system`; // where its agent is shown
const go = to => () => { location.hash = to; };

// winOnly: the machine itself runs Windows, or Linux with our agent.
export const winOnly = c => !c.online && !!c.windows?.online;
// ownSystem: the PC runs the system on its own drive, or that is what it starts.
export const ownSystem = c => winOnly(c) || !c.online && c.boot.local;
export const osPlace = x => x.inVM ? 'OS in this VM' : 'OS on this PC';
const openJob = c => c.windows?.jobs.find(j => j.state === 'running');
const doing = { software: 'Installing software', updates: 'Installing updates', command: 'Running a command' };
export const usersOf = c => c.windows?.status?.users || [];

export function windowsState(c) {
  if (!winOnly(c)) return null;
  if (hasDeploy(c) && c.deploy.stage === 'starting' || c.windows.status?.setup) return `${osOf(c)} is finishing its setup`;
  const j = openJob(c);
  if (!j && hasDeploy(c) && c.deploy.stage === 'finishing') return `${osOf(c)} gets its updates and software`;
  return j ? doing[j.kind] : `${osOf(c)} running`;
}

export async function windowsPower(c, restart, refresh) {
  const users = usersOf(c), j = openJob(c), what = restart ? 'Restart' : 'Shut down';
  const msg = h('div', {}, h('p', { style: 'margin-top:0' }, users.length ? `${users.join(', ')} ${users.length > 1 ? 'are' : 'is'} signed in. ${osOf(c)} shows a warning and ${restart ? 'restarts' : 'shuts down'} after one minute. Work that is not saved is lost.` : 'Nobody is signed in.'),
    j ? h('p', {}, `This is still running and will be interrupted: ${j.name}.`) : null);
  if (!await confirmBox(`${what} ${c.inVM ? `${osOf(c)} in ${c.inVM.name} on ` : ''}${c.name}`, msg, what, true)) return;
  try { await api('POST', `/clients/${c.id}/action`, { action: !restart ? 'poweroff' : c.inVM ? 'system-restart' : 'reboot', force: true, vm: c.inVM?.id }); toast(`${what} requested`); } catch (e) { toast(e.message, true); }
  refresh();
}

let last = null; // the newest state, for the dialogs

// ---- dialogs ----

const offlineNote = (s, linux) => s.settings.router ? null
  : h('div', { class: 'note warn' }, h('span', {}, linux ? 'No router is set, so the clients have no internet. Packages and updates are downloaded from it, unless the PCs use a package source on this network.' : 'No router is set, so the clients have no internet. winget packages and Windows updates are downloaded from the internet. Files from a storage work without it.'), button('Set a router', e => { e.target.closest('dialog')?.close(); location.hash = 'server/network'; }));

const withAgent = (s, linux) => systemsOf(s).filter(x => !!x.windows.linux === !!linux);

// clientPicker lists the systems. chosen and ids are the IDs that the server gives them.
function clientPicker(s, chosen, linux) {
  const l = withAgent(s, linux);
  const boxes = l.map(c => check(h('span', {}, systemName(c), c.windows.online ? null : h('span', { class: 'muted' }, ', offline: waits until it starts')), chosen.includes(c.windows.id) || l.length === 1, { 'data-id': c.id }));
  const box = h('div', {}, boxes.length ? boxes : h('div', { class: 'muted plain' }, `No client has the ${linux ? 'Linux' : 'Windows'} agent yet.`));
  if (boxes.length > 2) box.prepend(groupButtons(s, boxes));
  return { box, ids: () => l.filter((_, i) => boxes[i].input.checked).map(c => c.windows.id) };
}

async function send(body, d, refresh) {
  if (!body.clients.length) throw new Error('choose at least one client');
  await api('POST', '/windows/jobs', body);
  d.close(); toast('Requested'); refresh();
}

// The agent of Wazuh is offered like a package once Wazuh runs on this server.
const packagesOf = s => s.wazuhAgent ? [...s.software.packages, { id: s.wazuhAgent.windows, name: s.wazuhAgent.name, version: s.wazuhAgent.version, wazuh: true }] : s.software.packages;

export function agentDialog(s, chosen, refresh, linux) {
  const a = s.wazuhAgent, pick = clientPicker(s, chosen, linux);
  const d = modal(`Install the ${a.name} on ${linux ? 'Linux' : 'Windows'}`, form([h('p', { style: 'margin-top:0' }, `The agent ${a.version} comes from this server, so the computer needs no internet. It knows your Wazuh already and joins it by itself.${linux ? ' It needs Debian, Ubuntu or a system based on them.' : ''}`),
    a.running ? null : h('div', { class: 'note warn' }, h('span', {}, 'Wazuh is not running. The installation waits until it does.')), field('On', pick.box)],
  () => send({ linux, clients: pick.ids(), kind: 'software', packages: [linux ? a.linux : a.windows] }, d, refresh), 'Install', [button('Cancel', () => d.close())]));
}

export async function removeAgent(s, id, refresh) {
  const c = systemsOf(s).find(x => x.windows.id === id);
  if (!c || !await confirmBox('Remove the Wazuh agent', `Wazuh then no longer watches ${systemName(c)}. What it has found so far stays in Wazuh.`, 'Remove', true)) return;
  try { await api('POST', '/windows/jobs', { clients: [id], linux: !!c.windows?.linux, kind: 'command', builtin: 'wazuh-remove' }); toast('Requested'); } catch (e) { toast(e.message, true); }
  refresh();
}

// chosen are systems, preset is a list or a package to start with.
export function installDialog(s, chosen, refresh, preset = {}) {
  const sw = { ...s.software, packages: packagesOf(s) };
  if (!sw.packages.length) {
    const d = modal('Install software', [h('p', { style: 'margin-top:0' }, 'There are no packages yet. Add the ones you use on the Software page.'), h('div', { class: 'actions' }, button('Cancel', () => d.close()), button('Open Software', () => { d.close(); location.hash = 'server/software'; }, 'primary'))]);
    return;
  }
  const pick = clientPicker(s, chosen);
  const what = select(preset.list || (preset.package || !sw.lists.length ? '' : sw.lists[0].id), [...sw.lists.map(l => [l.id, `Package list ${l.name}`]), ['', 'Single packages']]);
  const boxes = sw.packages.map(p => check(p.name, p.id === preset.package, { 'data-id': p.id }));
  const grid = h('div', { class: 'grid' }, boxes), single = field('Packages', grid);
  const names = h('div', { class: 'hint' });
  const sync = () => {
    single.style.display = what.value ? 'none' : '';
    names.textContent = what.value ? sw.lists.find(l => l.id === what.value).packages.map(id => sw.packages.find(p => p.id === id)?.name || id).join(', ') : '';
  };
  what.addEventListener('change', sync); sync();
  const d = modal('Install software', [offlineNote(s), form([field('Install', h('div', {}, what, names)), single, field('On', pick.box)],
    () => send({ clients: pick.ids(), kind: 'software', list: what.value, packages: what.value ? [] : boxes.filter(b => b.input.checked).map(b => b.input.dataset.id) }, d, refresh),
    'Install', [button('Cancel', () => d.close())])]);
}

export function updatesDialog(s, chosen, refresh, linux = false) {
  const pick = clientPicker(s, chosen, linux);
  const optional = check('Optional updates', false), drivers = check('Drivers', false);
  const restart = select('auto', [['auto', 'Restart if nobody is signed in, otherwise wait for me'], ['always', 'Restart, with one minute\'s warning'], ['at', 'Restart at this time'], ['wait', 'Don\'t restart, wait for me']]);
  const at = h('input', { type: 'time', value: '03:00', 'aria-label': 'Time', style: 'max-width:140px;margin-top:6px' });
  const sync = () => { at.style.display = restart.value === 'at' ? '' : 'none'; };
  restart.addEventListener('change', sync); sync();
  const body = checkOnly => ({ linux, clients: pick.ids(), kind: 'updates', updates: { checkOnly, optional: optional.input.checked, drivers: drivers.input.checked, restart: restart.value, at: at.value } });
  const only = button('Only look', async () => { try { await send(body(true), d, refresh); } catch (e) { toast(e.message, true); } });
  const d = modal(linux ? 'Updates' : 'Windows updates', [offlineNote(s, linux), form([linux ? h('p', { style: 'margin-top:0' }, 'Installs all updates of the packages on the PC, with apt. Nothing is removed.') : field('Also install', h('div', {}, optional, drivers)),
    field('If a restart is needed', h('div', {}, restart, at), 'The time is by the PC\'s own clock. After a restart by itself, the PC looks for more updates until there are none.'), field('On', pick.box)],
  () => send(body(false), d, refresh), 'Install updates', [button('Cancel', () => d.close()), only])]);
}

async function showScript(b, checkOnly) {
  let t;
  try {
    const res = await fetch(`/api/windows/builtin/${b.id}${checkOnly ? '?check=1' : ''}`);
    if (!res.ok) throw new Error('the command could not be loaded');
    t = await res.text();
  } catch (e) { return toast(e.message, true); }
  const d = modal(b.name, [h('pre', { class: 'out tall', style: 'margin-top:0', tabindex: 0 }, t), h('div', { class: 'actions' }, button('Close', () => d.close()))]);
  d.classList.add('wide');
}

const hardenHelp = {
  harden: ['Changes up to 270 settings of Windows 10 or 11 along the lines of CIS Level 1 for a stand-alone PC (version 5.0.1, Windows 11). Each result is listed with its old value.',
    'Left out: Secure Boot, BitLocker, TPM and Credential Guard, and what would stop this server\'s agent, winget or Windows Update. Passwords, lockout and the screen lock have their own command.',
    'Afterwards the PC can\'t reach file servers that are older than SMB 3.1.1 or don\'t sign, finds no printers by mDNS, and needs a proxy typed in if the network has one. Try it on one PC first.'],
  'harden-signin': ['Passwords need 14 characters and change once a year, 5 wrong passwords lock an account for 15 minutes, and the screen locks after 15 minutes.',
    'Passwords that exist stay valid until they are changed. Picture passwords and automatic sign-in are turned off.'],
};

export function commandDialog(s, chosen, refresh, preset) {
  const pick = clientPicker(s, chosen), saved = s.software.commands, built = s.builtinCommands;
  const which = select(preset?.id || '', [['', 'New command'], ...saved.map(c => [c.id, c.name]), ...built.map(b => [b.id, b.name])]);
  const own = () => built.find(b => b.id === which.value);
  const script = h('textarea', { rows: 8, spellcheck: 'false', required: true, class: 'mono', placeholder: 'Get-Service | Where-Object Status -eq Running' });
  const minutes = number(60, { min: 1, max: 1440 }), only = check('Only check, change nothing', false), about = h('div');
  const keep = button('Save command', async () => {
    if (!script.value.trim()) return toast('the command is empty', true);
    const cur = saved.find(c => c.id === which.value);
    editCommand(cur ? { ...cur, script: script.value } : { name: '', script: script.value }, refresh);
  });
  const typed = [field('PowerShell', script, 'Runs as the system account, so it can change everything on the PC. It can\'t show windows or ask questions.'), field('Time limit (minutes)', minutes, 'The command is stopped after this time.')];
  const fixed = field('What it does', about);
  const load = () => {
    const b = own();
    script.value = saved.find(c => c.id === which.value)?.script || '';
    for (const x of typed) x.style.display = b ? 'none' : '';
    fixed.style.display = b ? '' : 'none'; keep.hidden = !!b; script.disabled = !!b;
    if (b) about.replaceChildren(...(hardenHelp[b.id] || [b.note]).map(t => h('p', { style: 'margin-top:0' }, t)),
      h('div', { class: 'hint' }, b.check ? 'The old values are kept on the PC for the undo command. Not made or checked by the Center for Internet Security, and no proof of compliance. Not for Windows Server yet.' : 'Settings that somebody changed since then stay as they are.'),
      ...(b.check ? [only] : []), button('Show the script', () => showScript(b, b.check && only.input.checked)));
  };
  which.addEventListener('change', load); load();
  const d = modal('Run a PowerShell command', form([field('Command', which), ...typed, fixed, field('On', pick.box)],
    () => send(own() ? { clients: pick.ids(), kind: 'command', builtin: which.value, check: !!own().check && only.input.checked }
      : { clients: pick.ids(), kind: 'command', script: script.value, minutes: Number(minutes.value), name: saved.find(c => c.id === which.value && c.script === script.value)?.name || '' }, d, refresh),
    'Run', [button('Cancel', () => d.close()), keep]));
}

// packagesDialog installs Debian packages. list is one to start with.
export function packagesDialog(s, chosen, refresh, list) {
  const pick = clientPicker(s, chosen, true), lists = s.linux.software.lists;
  const what = select(list || '', [...lists.map(l => [l.id, `Package list ${l.name}`]), ['', 'These packages']]), names = h('div', { class: 'hint' });
  if (!list) what.value = '';
  const typed = h('textarea', { rows: 3, class: 'mono', spellcheck: 'false', placeholder: 'htop vim' }), row = field('Packages', typed, 'Names of packages for apt, with spaces between them. Saved lists are under Linux, Software.');
  const sync = () => { row.style.display = what.value ? 'none' : ''; typed.required = !what.value; names.textContent = lists.find(l => l.id === what.value)?.packages.join(' ') || ''; };
  what.addEventListener('change', sync); sync();
  const d = modal('Install packages', [offlineNote(s, true), form([lists.length ? field('Install', h('div', {}, what, names)) : null, row, field('On', pick.box)],
    () => send({ linux: true, clients: pick.ids(), kind: 'software', list: what.value, packages: what.value ? [] : words(typed.value) }, d, refresh), 'Install', [button('Cancel', () => d.close())])]);
}

// shellDialog runs a command on Linux. preset is a saved one to start with.
export function shellDialog(s, chosen, refresh, preset) {
  const saved = s.linux.software.commands, which = select(preset?.id || '', [['', 'New command'], ...saved.map(c => [c.id, c.name])]);
  const pick = clientPicker(s, chosen, true), minutes = number(60, { min: 1, max: 1440 });
  const script = h('textarea', { rows: 8, spellcheck: 'false', required: true, class: 'mono', placeholder: 'systemctl --failed' });
  const load = () => { script.value = saved.find(c => c.id === which.value)?.script || ''; };
  which.addEventListener('change', load); load();
  const keep = button('Save command', () => {
    if (!script.value.trim()) return toast('the command is empty', true);
    const cur = saved.find(c => c.id === which.value);
    editShell(s, cur ? { ...cur, script: script.value } : { name: '', script: script.value }, refresh);
  });
  const d = modal('Run a command', form([saved.length ? field('Command', which) : null, field('Shell script', script, 'Runs in bash as root, so it can change everything on the computer. It can\'t ask questions.'),
    field('Time limit (minutes)', minutes, 'The command is stopped after this time.'), field('On', pick.box)],
  () => send({ linux: true, clients: pick.ids(), kind: 'command', script: script.value, minutes: Number(minutes.value), name: saved.find(c => c.id === which.value && c.script === script.value)?.name || '' }, d, refresh), 'Run', [button('Cancel', () => d.close()), keep]));
}

// ---- the server's pages ----

const saveSoftware = async (change, refresh) => {
  const next = structuredClone(last.software);
  change(next);
  await api('PUT', '/windows/software', next);
  refresh();
};
const remove = async (title, msg, change, refresh) => {
  if (!await confirmBox(title, msg, 'Remove', true)) return;
  try { await saveSoftware(change, refresh); } catch (e) { toast(e.message, true); }
};

const fileName = path => path.split('/').pop();
const fileKind = path => path.toLowerCase().match(/\.(msu|cab|msi|exe)$/)?.[1] || '';
export const isUpdate = p => !!p.files?.length && ['msu', 'cab'].includes(fileKind(p.files[0].path));
const kindName = p => p.wazuh ? 'From the Wazuh of this server' : !p.files?.length ? 'winget' : isUpdate(p) ? 'Windows update file' : 'Installer file';

function editPackage(p, refresh) {
  const isFile = !!p?.files?.length;
  const type = select(isFile ? 'file' : 'winget', [['winget', 'winget, from the internet'], ['file', 'File from storage']], { disabled: !!p });
  const id = text(isFile ? '' : p?.id, { required: true, class: 'mono', placeholder: '7zip.7zip', maxlength: 128 }), name = text(p?.name, { maxlength: 80 }), version = text(p?.version, { placeholder: 'Newest' });
  const args = text(p?.args, { class: 'mono', maxlength: 2000 });
  let files = structuredClone(p?.files || []);
  const box = h('div'), argHint = h('span');
  const storageName = f => last.storages.find(t => t.id === f.storage)?.name || 'a storage that was removed';
  const add = async () => {
    const some = files.length > 0;
    const f = await pickFile(last.storages, { title: 'Choose a file', accept: some ? ['.msu', '.cab'] : ['.msu', '.cab', '.msi', '.exe'], storage: files.at(-1)?.storage,
      note: some ? 'Updates for Windows: .msu or .cab' : 'Updates for Windows (.msu, .cab) and installers (.msi, .exe)' });
    if (!f) return;
    if (files.some(x => x.storage === f.storage && x.path === f.path)) return toast('this file is in the package already', true);
    files.push({ storage: f.storage, path: f.path });
    if (!name.value.trim()) name.value = (fileName(f.path).match(/kb\d{6,}/i)?.[0].toUpperCase() || fileName(f.path).replace(/\.[^.]+$/, '')).slice(0, 80);
    draw();
  };
  const move = (i, by) => { [files[i], files[i + by]] = [files[i + by], files[i]]; draw(); };
  const draw = () => {
    const kind = files.length ? fileKind(files[0].path) : '', updates = ['msu', 'cab'].includes(kind);
    box.replaceChildren(...[files.length ? h('ol', { class: 'filelist' }, files.map((f, i) => h('li', {}, h('div', { class: 'line' }, h('span', { class: 'grow' }, fileName(f.path), h('span', { class: 'muted' }, ` on ${storageName(f)}`)),
      files.length > 1 ? [button('Up', () => move(i, -1), '', { disabled: i === 0, 'aria-label': `Move ${fileName(f.path)} up` }), button('Down', () => move(i, 1), '', { disabled: i === files.length - 1, 'aria-label': `Move ${fileName(f.path)} down` })] : null,
      button('Remove', () => { files.splice(i, 1); draw(); }, '', { 'aria-label': `Remove ${fileName(f.path)}` }))))) : null,
    !files.length || updates ? button(files.length ? 'Add another update' : 'Choose a file', add, files.length ? '' : 'primary') : null,
    updates ? h('div', { class: 'hint' }, 'Some updates need an older one first. Microsoft\'s update catalog then offers several files under Download. Put them all here, the oldest first. They are installed in this order, and the PC restarts once in the end.') : null].filter(Boolean));
    argRow.style.display = type.value === 'file' && (kind === 'msi' || kind === 'exe') ? '' : 'none';
    args.placeholder = kind === 'exe' ? '/S' : 'INSTALLDIR="C:\\App"';
    argHint.textContent = kind === 'exe' ? 'What makes this installer run without windows and questions. It depends on the installer, often /S, /silent or /quiet. Without it the installation can hang.'
      : 'Optional. The installer already runs silently, for all users and without a restart.';
  };
  const argRow = field('Options', args, argHint), fileRow = field('File', box);
  const rows = { winget: [field('winget ID', id, h('span', {}, 'Find it on any Windows PC with ', h('span', { class: 'mono' }, 'winget search name'), '.')), field('Version', version, 'Leave it empty for the newest one.')], file: [fileRow] };
  const sync = () => {
    const file = type.value === 'file';
    for (const x of rows.winget) x.style.display = file ? 'none' : '';
    fileRow.style.display = file ? '' : 'none';
    id.disabled = file;
    name.placeholder = file ? 'KB5143579' : '7-Zip';
    draw();
  };
  type.addEventListener('change', sync); sync();
  const d = modal(p ? 'Change package' : 'Add package', form([field('Type', type, 'A file from a storage needs no internet on the PC, so a big update is downloaded only once.'), rows.winget[0], ...rows.file, argRow, field('Name', name, 'Shown on this server.'), rows.winget[1]], async () => {
    const file = type.value === 'file';
    if (file && !files.length) throw new Error('choose a file');
    await saveSoftware(s => {
      const x = file ? { id: p?.id || '', name: name.value.trim(), files, args: argRow.style.display ? '' : args.value.trim() } : { id: id.value.trim(), name: name.value.trim(), version: version.value.trim() };
      if (!p) { s.packages.push(x); return; }
      s.packages[s.packages.findIndex(y => y.id === p.id)] = x;
      for (const l of s.lists) l.packages = l.packages.map(y => y === p.id ? x.id : y);
    }, refresh);
    d.close(); toast('Package saved');
  }, 'Save', [button('Cancel', () => d.close())]));
}

function editList(l, refresh) {
  const name = text(l?.name, { required: true, placeholder: 'Office PC', maxlength: 80 });
  const boxes = packagesOf(last).map(p => check(p.name, l?.packages.includes(p.id), { 'data-id': p.id }));
  const d = modal(l ? 'Change package list' : 'New package list', form([field('Name', name), field('Packages', h('div', { class: 'grid' }, boxes))], async () => {
    const packages = boxes.filter(b => b.input.checked).map(b => b.input.dataset.id);
    await saveSoftware(s => {
      const x = { id: l?.id || '', name: name.value, packages };
      if (l) s.lists[s.lists.findIndex(y => y.id === l.id)] = x; else s.lists.push(x);
    }, refresh);
    d.close(); toast('Package list saved');
  }, 'Save', [button('Cancel', () => d.close())]));
}

function editCommand(c, refresh) {
  const name = text(c?.name, { required: true, maxlength: 80, placeholder: 'Turn off sleep' }), script = h('textarea', { rows: 8, spellcheck: 'false', required: true, class: 'mono' });
  script.value = c?.script || '';
  const d = modal(c?.id ? 'Change command' : 'Save a command', form([field('Name', name), field('PowerShell', script)], async () => {
    await saveSoftware(s => {
      const x = { id: c?.id || '', name: name.value, script: script.value };
      if (c?.id) s.commands[s.commands.findIndex(y => y.id === c.id)] = x; else s.commands.push(x);
    }, refresh);
    d.close(); toast('Command saved');
  }, 'Save', [button('Cancel', () => d.close())]));
}

export async function setupDialog(linux) {
  let info;
  try { info = await api('GET', linux ? '/linux/agent' : '/windows/agent'); } catch (e) { return toast(e.message, true); }
  const cmd = h('pre', { class: 'out', tabindex: 0 }, info.command);
  const copy = button('Copy command', async () => {
    try { await navigator.clipboard.writeText(info.command); toast('Copied'); } catch { getSelection().selectAllChildren(cmd); toast('Press Ctrl+C to copy the marked text'); }
  }, 'primary');
  if (linux) {
    const d = modal('Set up the agent on a Linux PC', [
      h('p', { style: 'margin-top:0' }, 'Linux that this server installs already has the agent. For another PC or VM on the client network, sign in to it with an account that may use ', h('b', {}, 'sudo'), ' and run this:'), cmd,
      h('div', { class: 'actions', style: 'justify-content:flex-start' }, copy),
      h('p', {}, 'It needs a 64-bit Linux for Intel or AMD with systemd. Updates and packages from here need one with apt, such as Debian or Ubuntu. Commands work on all of them.'),
      h('p', { class: 'muted' }, 'The PC then appears in the list of clients. The agent lets this server run anything on that PC. To remove it there, run ', h('span', { class: 'mono' }, 'sudo orch-linux-agent uninstall'), '.'),
      h('div', { class: 'actions' }, button('Close', () => d.close()))]);
    return;
  }
  const d = modal('Set up the agent on a Windows PC', [
    h('p', { style: 'margin-top:0' }, 'Windows that this server installs already has the agent. For another PC on the client network, open ', h('b', {}, 'PowerShell as administrator'), ' on it and run this:'), cmd,
    h('div', { class: 'actions', style: 'justify-content:flex-start' }, copy),
    h('p', {}, 'Or download the program, copy it to the PC and open it. Windows warns that it does not know the publisher.'),
    h('p', { class: 'muted' }, 'The PC then appears in the list of clients. The agent lets this server run anything on that PC. You can remove it there under Apps in the Windows settings.'),
    h('div', { class: 'actions' }, h('a', { class: 'btn', href: '/api/windows/agent/orch-agent.exe', download: 'orch-agent.exe' }, 'Download program'), button('Close', () => d.close()))]);
}

const jobText = j => ({ waiting: j.afterStart ? 'Waits for the restart' : 'Waiting', running: j.step || 'Running', passed: 'Finished', failed: sentence(j.error || 'Failed'), canceled: 'Canceled' })[j.state];
const jobDot = j => ({ running: 'pause', passed: 'run', failed: 'err' })[j.state] || '';
export const jobCell = j => h('span', { class: 'st ' + (j.state === 'failed' ? 'fail' : '') }, h('span', { class: 'dot ' + jobDot(j) }), jobText(j));

const row = (...b) => h('td', {}, h('div', { class: 'actions tight', style: 'justify-content:flex-end' }, b));

export const windowsPCsPage = {
  open(el, { refresh, swap }) {
    return {
      update(s) {
        last = s;
        const pcs = withAgent(s), any = !pcs.length;
        swap(el, pcs.length ? offlineNote(s) : null, installsPanel(s, false, refresh),
          panel('Windows PCs', table(['Client', 'Windows', 'Signed in', 'Last job', ''], pcs.map(c => h('tr', {},
            h('td', {}, h('a', { href: '#' + systemPage(c) }, systemName(c))), h('td', {}, h('span', { class: 'st' }, h('span', { class: 'dot ' + (c.windows.online ? 'run' : '') }), c.windows.online ? c.windows.os : 'Offline')),
            h('td', {}, usersOf(c).join(', ')), h('td', {}, c.windows.jobs[0] ? [h('div', {}, c.windows.jobs[0].name), jobCell(c.windows.jobs[0])] : ''),
            row(button('Show', go(systemPage(c)))))), 'No PC has the agent yet. Windows that this server installs gets it by itself.'),
          button('Set up another PC', () => setupDialog(false)), button('Windows updates', () => updatesDialog(last, [], refresh), '', { disabled: any }), button('Run command', () => commandDialog(last, [], refresh), '', { disabled: any }), button('Install software', () => installDialog(last, [], refresh), 'primary', { disabled: any })));
      },
    };
  },
};

export const softwarePage = {
  open(el, { refresh, swap }) {
    return {
      update(s) {
        last = s;
        const sw = { ...s.software, packages: packagesOf(s) }, any = !withAgent(s).length;
        swap(el, sw.packages.length ? offlineNote(s) : null,
          panel('Packages', table(['Name', 'Type', 'Package', ''], sw.packages.map(p => h('tr', {}, h('td', {}, p.name), h('td', {}, kindName(p)),
            h('td', { class: 'mono' }, p.files?.length ? p.files.map(f => h('div', {}, fileName(f.path))) : p.id + (p.version ? ` ${p.version}` : '')),
            row(p.wazuh ? button('Install', () => agentDialog(last, [], refresh, false), '', { disabled: any, 'data-k': 'wazuh' }) : button('Install', () => installDialog(last, [], refresh, { package: p.id }), '', { disabled: any }), p.wazuh ? button('Show Wazuh', go('server/services')) : button('Edit', () => editPackage(p, refresh)), p.wazuh ? null : button('Remove', () => remove('Remove the package', `${p.name} is removed from this server and its package lists. PCs that have it keep it.`, x => {
              x.packages = x.packages.filter(y => y.id !== p.id);
              for (const l of x.lists) l.packages = l.packages.filter(y => y !== p.id);
              x.lists = x.lists.filter(l => l.packages.length);
            }, refresh), 'danger')))), 'No packages yet. Add winget packages such as 7zip.7zip, or files from a storage, such as a downloaded Windows update.'), button('Add package', () => editPackage(null, refresh), 'primary')),
          panel('Package lists', table(['Name', 'Packages', ''], sw.lists.map(l => h('tr', {}, h('td', {}, l.name), h('td', {}, l.packages.map(id => sw.packages.find(p => p.id === id)?.name || id).join(', ')),
            row(button('Install', () => installDialog(last, [], refresh, { list: l.id }), '', { disabled: any }), button('Edit', () => editList(l, refresh)), button('Remove', () => remove('Remove the package list', `"${l.name}" is removed. Its packages stay on this server.`, x => { x.lists = x.lists.filter(y => y.id !== l.id); }, refresh), 'danger')))),
          'No package lists yet. A list installs several packages at once, also at the end of a Windows installation.'), button('New package list', () => editList(null, refresh), 'primary', { disabled: !sw.packages.length })),
          panel('Saved commands', table(['Name', 'PowerShell', ''], [...sw.commands.map(c => h('tr', {}, h('td', {}, c.name), h('td', { class: 'mono' }, c.script.trim().split('\n')[0].slice(0, 90)),
            row(button('Run', () => commandDialog(last, [], refresh, c), '', { disabled: any }), button('Edit', () => editCommand(c, refresh)), button('Remove', () => remove('Remove the command', `"${c.name}" is removed from this server.`, x => { x.commands = x.commands.filter(y => y.id !== c.id); }, refresh), 'danger')))),
            ...s.builtinCommands.map(b => h('tr', {}, h('td', {}, b.name), h('td', { class: 'muted' }, b.note),
              row(button('Run', () => commandDialog(last, [], refresh, b), '', { disabled: any, 'data-k': 'run-' + b.id }), button('Show', () => showScript(b)))))]), button('New command', () => editCommand(null, refresh), 'primary')));
      },
    };
  },
};

// ---- one PC ----

const settingState = { passed: 'Right', failed: 'Failed', skipped: 'Left out', differs: 'Differs' };
const itemState = { waiting: 'Waiting', running: 'Running', passed: 'Installed', failed: 'Failed', skipped: 'Not installed', canceled: 'Canceled' };

// settingsList shows what a hardening command did, the important ones first.
function settingsList(items, looked) {
  const changed = i => i.state === 'passed' && !!i.detail;
  const groups = [['Failed', items.filter(i => i.state === 'failed')], ['Differ from the list', items.filter(i => i.state === 'differs')], ['Changed', looked ? [] : items.filter(changed)],
    ['Left out', items.filter(i => i.state === 'skipped')], ['Were right already', items.filter(i => i.state === 'passed' && (looked || !changed(i)))]].filter(g => g[1].length);
  return groups.map(([name, l], n) => h('details', { class: 'settings', open: n === 0 || name === 'Failed' }, h('summary', {}, `${name}: ${l.length}`),
    h('ul', { class: 'items' }, l.map(i => h('li', {}, h('div', {}, i.name), i.detail ? h('div', { class: 'muted' }, sentence(i.detail)) : null)))));
}

function jobDialog(c, id, refresh) {
  const box = h('div'), d = modal('Job', box);
  d.classList.add('wide');
  let timer = 0, shown = '';
  const openOut = new Set();
  const draw = async () => {
    let r;
    try { r = await api('GET', `/clients/${c.id}/windows/jobs/${id}`); } catch (e) { box.replaceChildren(h('p', {}, sentence(e.message))); return; }
    if (!d.isConnected) return;
    const s = r.status, key = JSON.stringify({ ...r, status: { ...s, seconds: 0 } });
    if (key !== shown) {
      shown = key;
      const items = s.items || [], done = items.filter(i => !['waiting', 'running'].includes(i.state)).length, looked = r.job.updates?.checkOnly;
      box.replaceChildren(...[h('h3', {}, r.name), h('p', {}, jobCell({ state: s.state, step: s.step, error: s.error, afterStart: r.afterStart })),
        s.state === 'running' && items.length && !r.job.settings ? meter(r.job.kind === 'updates' ? 'Updates' : 'Packages', `${done} of ${items.length}`, done / items.length) : null,
        s.restart ? h('p', {}, { started: 'The PC restarted to finish.', needed: 'The PC still needs a restart to finish.', scheduled: `The PC restarts at ${r.job.updates?.at}.` }[s.restart]) : null,
        r.job.kind === 'updates' && s.state === 'passed' && !items.length ? h('p', {}, `No updates were found. ${osOf(c)} is up to date.`) : null,
        r.job.settings && items.length ? settingsList(items, r.job.checkOnly) : items.length ? h('ul', { class: 'items' }, items.map(i => {
          const out = i.output ? h('details', { open: openOut.has(i.id) }, h('summary', {}, 'Output'), h('pre', { class: 'out' }, i.output)) : null;
          out?.addEventListener('toggle', () => { out.open ? openOut.add(i.id) : openOut.delete(i.id); });
          return h('li', {}, h('div', { class: 'line' }, h('b', { class: 'grow' }, i.name, i.bytes ? h('span', { class: 'muted' }, `, up to ${bytes(i.bytes)}`) : null), h('span', { class: 'st ' + (i.state === 'failed' ? 'fail' : '') }, h('span', { class: 'dot ' + jobDot(i) }), looked ? 'Available' : itemState[i.state])),
            i.detail && i.detail !== itemState[i.state] ? h('div', { class: 'muted' }, sentence(i.detail)) : null, out);
        })) : null,
        r.job.script && !r.job.builtin ? [h('div', { class: 'muted' }, 'Command'), h('pre', { class: 'out' }, r.job.script)] : null,
        r.job.kind === 'command' && s.state !== 'waiting' && (!r.job.settings || s.output) ? [h('div', { class: 'muted', style: 'margin-top:12px' }, s.exitCode === undefined ? 'Output' : `Output, exit code ${s.exitCode}`), h('pre', { class: 'out tall' }, s.output || 'Nothing yet.')] : null,
        h('p', { class: 'muted' }, `Requested ${when(r.created)}${s.state !== 'waiting' && s.state !== 'running' && s.seconds ? `, took ${duration(s.seconds)}` : ''}`),
        h('div', { class: 'actions' }, ['waiting', 'running'].includes(s.state) ? button('Cancel job', async () => {
          try { await api('DELETE', `/clients/${c.id}/windows/jobs/${id}`); toast('Cancel requested'); refresh(); } catch (e) { toast(e.message, true); }
        }, 'danger') : null, button('Close', () => d.close()))].flat(9).filter(Boolean));
      const o = box.querySelector('pre.tall'); if (o) o.scrollTop = o.scrollHeight;
    }
    if (['waiting', 'running'].includes(s.state)) timer = setTimeout(draw, 2000);
  };
  d.addEventListener('close', () => clearTimeout(timer));
  draw();
}

// A Linux agent reports its kernel behind the name of the distribution.
const systemRows = w => { const [os, kernel] = w.linux ? w.os.split(', kernel ') : [w.os]; return [[w.linux ? 'Distribution' : 'Windows', os], kernel && ['Kernel', kernel]]; };

// agentPanels is the upper part of the page of a client's own system.
export function agentPanels(s, c, refresh) {
  last = s;
  const w = c.windows;
  if (!w) return null;
  const st = w.status, b = (label, fn, cls) => button(label, () => fn(last, [w.id], refresh), cls, { 'data-k': 'win-' + label });
  const os = osOf(c), wz = w.wazuh ? [b('Remove Wazuh agent', (x, ids, r) => removeAgent(x, ids[0], r))] : s.wazuhAgent ? [b('Install Wazuh agent', (x, ids, r) => agentDialog(x, ids, r, w.linux))] : [];
  return [st?.restartNeeded && w.online ? h('div', { class: 'note warn' }, h('span', {}, `${os} needs a restart to finish installing updates.`), button('Restart', () => windowsPower(c, true, refresh), 'primary', { 'data-k': 'win-note' })) : null,
    w.online ? null : h('div', { class: 'note', role: 'status' }, h('span', {}, `${c.inVM ? `${os} in ${c.inVM.name}` : `${os} on this PC`} is off, or its agent does not answer. This page shows what was known last. New jobs wait until it starts.`)),
    panel(osPlace(c), h('div', { class: 'in' }, list([['State', w.online ? 'Running' : `Off, last seen ${when(w.lastSeen)}`], ...systemRows(w), ['Computer name', w.hostname], w.status?.domain && ['Domain', w.status.domain], ['Signed in', w.online ? usersOf(c).join(', ') || 'Nobody' : 'Unknown'], ['Agent', `Version ${w.version}`], w.wazuh && ['Wazuh agent', `Version ${w.wazuh}`]])),
      w.online && c.inVM ? button(`Restart ${os}`, () => windowsPower(c, true, refresh), '', { 'data-k': 'win-restart' }) : null,
      diagButton(s, c, 'system'), w.linux ? [b('Updates', (x, ids, r) => updatesDialog(x, ids, r, true)), b('Run command', shellDialog), ...wz, b('Install packages', packagesDialog, 'primary')] : [b('Windows updates', updatesDialog), b('Run command', commandDialog), ...wz, b('Install software', installDialog, 'primary')]),
    panel('Jobs', table(['Job', 'Result', 'Requested', ''], w.jobs.map(j => h('tr', {}, h('td', {}, j.name), h('td', {}, jobCell(j)), h('td', { class: 'num' }, when(j.created)),
      h('td', {}, button('Details', () => jobDialog(c, j.id, refresh), '', { 'data-k': 'job-' + j.id })))), 'Nothing was requested yet. Jobs for a PC that is off wait until it starts.'))];
}

// winSummary is the Summary page while the machine runs its own system.
export const winSummary = {
  open(el, { refresh, swap, id }) {
    const top = h('div'), charts = [
      chart('Processor', [{ key: 'hostCpu', name: 'PC', color: 'var(--s1)' }], { format: v => `${Math.round(v)}%`, max: 100 }),
      chart('Memory', [{ key: 'hostMem', name: 'PC', color: 'var(--s1)' }], { format: v => bytes(v, 1) })];
    el.append(top, h('h2', { class: 'sec' }, 'Last hour'), h('div', { class: 'charts' }, charts.map(c => c.el)));
    let at = 0, closed = false;
    return {
      close() { closed = true; },
      update(s, c) {
        last = s;
        const w = c.windows, st = w.status, j = openJob(c);
        swap(top, bootNotes(c, refresh), j ? h('div', { class: 'note' }, h('span', {}, `${j.name}. ${j.step || ''}`), button('Show', go(systemPage(c)))) : null,
          st?.restartNeeded ? h('div', { class: 'note warn' }, h('span', {}, `${osOf(c)} needs a restart to finish installing updates.`), button('Restart', () => windowsPower(c, true, refresh), 'primary')) : null,
          h('div', { class: 'cols' }, panel(osOf(c), h('div', { class: 'in' }, st ? [meter('Processor', `${pct(st.cpuPercent)} of ${st.threads} threads`, st.cpuPercent / 100),
            meter('Memory', `${bytes(st.memUsed)} of ${bytes(st.memTotal)}, ${bytes(st.memTotal - st.memUsed)} available`, st.memUsed / st.memTotal)] : null,
          list([['State', windowsState(c)], [osOf(c), w.os], ['Computer name', w.hostname], w.status?.domain && ['Domain', w.status.domain], ['Address', w.ip], ['Signed in', usersOf(c).join(', ') || 'Nobody'], st && ['Running for', duration(st.uptimeSec)]])),
            diagButton(s, c, 'system'), labelButton(s, () => printLabels({ clients: [c.id] }, () => toast('Start the QEMU hypervisor on this client once and press Send to GLPI there. Its hardware is read then', true)), { 'data-k': 'print-label' }),
            pictureButton(s, () => takePictures({ client: c.id }, () => toast('Start the QEMU hypervisor on this client once and press Send to GLPI there. Its hardware is read then', true)))),
          panel('Drives', h('div', { class: 'in' }, st?.drives.length ? st.drives.map(d => meter(d.label ? `${d.name} ${d.label}` : d.name, `${bytes(d.total - d.free)} of ${bytes(d.total)}, ${bytes(d.free)} free`, (d.total - d.free) / d.total)) : 'None'))));
        if (Date.now() - at > 4500) {
          at = Date.now();
          api('GET', `/clients/${id}/history`).then(d => { if (!closed) charts.forEach(x => x.update(d)); }).catch(() => {});
        }
      },
    };
  },
};
