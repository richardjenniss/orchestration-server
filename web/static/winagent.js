// PCs that run Windows with our agent: state, software, updates and commands.
import { h, api, toast, sentence, bytes, pct, duration, when, button, panel, list, table, meter, field, text, number, select, check, form, modal, confirmBox } from './ui.js';
import { chart } from './chart.js';
import { bootNotes } from './boot.js';

export const osOf = c => c.windows?.linux ? 'Linux' : 'Windows';
const page = c => `client/${c.id}/${c.windows?.linux ? 'linux' : 'windows'}`; // where its agent is shown
const go = to => () => { location.hash = to; };

// winOnly: the machine itself runs Windows, or Linux with our agent, and not in the client's VM.
export const winOnly = c => !c.online && !!c.windows?.online;
const openJob = c => c.windows?.jobs.find(j => j.state === 'running');
const doing = { software: 'Installing software', updates: 'Windows updates', command: 'Running a command' };
export const usersOf = c => c.windows?.status?.users || [];

export function windowsState(c) {
  if (!winOnly(c)) return null;
  if (c.deploy?.stage === 'starting' || c.windows.status?.setup) return `${osOf(c)} is finishing its setup`;
  const j = openJob(c);
  return j ? doing[j.kind] : `${osOf(c)} running`;
}

export async function windowsPower(c, restart, refresh) {
  const users = usersOf(c), j = openJob(c), what = restart ? 'Restart' : 'Shut down';
  const msg = h('div', {}, h('p', { style: 'margin-top:0' }, users.length ? `${users.join(', ')} ${users.length > 1 ? 'are' : 'is'} signed in. ${osOf(c)} shows a warning and ${restart ? 'restarts' : 'shuts down'} after one minute. Work that is not saved is lost.` : 'Nobody is signed in.'),
    j ? h('p', {}, `This is still running and will be interrupted: ${j.name}.`) : null);
  if (!await confirmBox(`${what} ${c.name}`, msg, what, true)) return;
  try { await api('POST', `/clients/${c.id}/action`, { action: restart ? 'reboot' : 'poweroff', force: true }); toast(`${what} requested`); } catch (e) { toast(e.message, true); }
  refresh();
}

let last = null; // the newest state, for the dialogs
export const windowsBar = (c, refresh) => [
  button('Restart', () => windowsPower(c, true, refresh), '', { 'data-k': 'win-restart' }), button('Shut down', () => windowsPower(c, false, refresh), 'danger', { 'data-k': 'win-off' })];

// ---- dialogs ----

const offlineNote = s => s.settings.router ? null
  : h('div', { class: 'note warn' }, h('span', {}, 'No router is set, so the clients have no internet. Software and Windows updates are downloaded from the internet.'), button('Set a router', e => { e.target.closest('dialog')?.close(); location.hash = 'server/network'; }));

const withAgent = (s, linux) => s.clients.filter(c => c.windows && !!c.windows.linux === !!linux);

function clientPicker(s, chosen, linux) {
  const l = withAgent(s, linux);
  const boxes = l.map(c => check(h('span', {}, `${c.id} (${c.name})`, c.windows.online ? null : h('span', { class: 'muted' }, ', offline: waits until it starts')), chosen.includes(c.id) || l.length === 1, { 'data-id': c.id }));
  const box = h('div', {}, boxes.length ? boxes : h('div', { class: 'muted plain' }, `No client has the ${linux ? 'Linux' : 'Windows'} agent yet.`));
  if (boxes.length > 2) box.prepend(button('Check all', () => boxes.forEach(b => { b.input.checked = true; })));
  return { box, ids: () => boxes.filter(b => b.input.checked).map(b => Number(b.input.dataset.id)) };
}

async function send(body, d, refresh) {
  if (!body.clients.length) throw new Error('choose at least one client');
  await api('POST', '/windows/jobs', body);
  d.close(); toast('Requested'); refresh();
}

// chosen are clients, preset is a list or a package to start with.
export function installDialog(s, chosen, refresh, preset = {}) {
  const sw = s.software;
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

export function updatesDialog(s, chosen, refresh) {
  const pick = clientPicker(s, chosen);
  const optional = check('Optional updates', false), drivers = check('Drivers', false);
  const restart = select('auto', [['auto', 'Restart if nobody is signed in, otherwise wait for me'], ['always', 'Restart, with one minute\'s warning'], ['at', 'Restart at this time'], ['wait', 'Don\'t restart, wait for me']]);
  const at = h('input', { type: 'time', value: '03:00', 'aria-label': 'Time', style: 'max-width:140px;margin-top:6px' });
  const sync = () => { at.style.display = restart.value === 'at' ? '' : 'none'; };
  restart.addEventListener('change', sync); sync();
  const body = checkOnly => ({ clients: pick.ids(), kind: 'updates', updates: { checkOnly, optional: optional.input.checked, drivers: drivers.input.checked, restart: restart.value, at: at.value } });
  const only = button('Only look', async () => { try { await send(body(true), d, refresh); } catch (e) { toast(e.message, true); } });
  const d = modal('Windows updates', [offlineNote(s), form([field('Also install', h('div', {}, optional, drivers)),
    field('If a restart is needed', h('div', {}, restart, at), 'The time is by the PC\'s own clock. After a restart by itself, the PC looks for more updates until there are none.'), field('On', pick.box)],
  () => send(body(false), d, refresh), 'Install updates', [button('Cancel', () => d.close()), only])]);
}

export function commandDialog(s, chosen, refresh, preset) {
  const pick = clientPicker(s, chosen), saved = s.software.commands;
  const which = select(preset?.id || '', [['', 'New command'], ...saved.map(c => [c.id, c.name])]);
  const script = h('textarea', { rows: 8, spellcheck: 'false', required: true, class: 'mono', placeholder: 'Get-Service | Where-Object Status -eq Running' });
  const minutes = number(60, { min: 1, max: 1440 });
  const load = () => { script.value = saved.find(c => c.id === which.value)?.script || ''; };
  which.addEventListener('change', load); load();
  const keep = button('Save command', async () => {
    if (!script.value.trim()) return toast('the command is empty', true);
    const cur = saved.find(c => c.id === which.value);
    editCommand(cur ? { ...cur, script: script.value } : { name: '', script: script.value }, refresh);
  });
  const d = modal('Run a PowerShell command', form([saved.length ? field('Command', which) : null, field('PowerShell', script, 'Runs as the system account, so it can change everything on the PC. It can\'t show windows or ask questions.'),
    field('Time limit (minutes)', minutes, 'The command is stopped after this time.'), field('On', pick.box)],
  () => send({ clients: pick.ids(), kind: 'command', script: script.value, minutes: Number(minutes.value), name: saved.find(c => c.id === which.value && c.script === script.value)?.name || '' }, d, refresh),
  'Run', [button('Cancel', () => d.close()), keep]));
}

// Commands for Linux are typed each time. The saved ones are PowerShell.
export function shellDialog(s, chosen, refresh) {
  const pick = clientPicker(s, chosen, true), minutes = number(60, { min: 1, max: 1440 });
  const script = h('textarea', { rows: 8, spellcheck: 'false', required: true, class: 'mono', placeholder: 'systemctl --failed' });
  const d = modal('Run a command', form([field('Shell script', script, 'Runs in bash as root, so it can change everything on the computer. It can\'t ask questions.'),
    field('Time limit (minutes)', minutes, 'The command is stopped after this time.'), field('On', pick.box)],
  () => send({ linux: true, clients: pick.ids(), kind: 'command', script: script.value, minutes: Number(minutes.value) }, d, refresh), 'Run', [button('Cancel', () => d.close())]));
}

// ---- the server's Software page ----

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

function editPackage(p, refresh) {
  const id = text(p?.id, { required: true, class: 'mono', placeholder: '7zip.7zip', maxlength: 128 }), name = text(p?.name, { placeholder: '7-Zip', maxlength: 80 }), version = text(p?.version, { placeholder: 'Newest' });
  const d = modal(p ? 'Change package' : 'Add package', form([
    field('winget ID', id, h('span', {}, 'Find it on any Windows PC with ', h('span', { class: 'mono' }, 'winget search name'), '.')), field('Name', name, 'Shown on this server. Leave it empty to use the ID.'), field('Version', version, 'Leave it empty for the newest one.')], async () => {
    await saveSoftware(s => {
      const x = { id: id.value.trim(), name: name.value.trim(), version: version.value.trim() };
      if (!p) { s.packages.push(x); return; }
      s.packages[s.packages.findIndex(y => y.id === p.id)] = x;
      for (const l of s.lists) l.packages = l.packages.map(y => y === p.id ? x.id : y);
    }, refresh);
    d.close(); toast('Package saved');
  }, 'Save', [button('Cancel', () => d.close())]));
}

function editList(l, refresh) {
  const name = text(l?.name, { required: true, placeholder: 'Office PC', maxlength: 80 });
  const boxes = last.software.packages.map(p => check(p.name, l?.packages.includes(p.id), { 'data-id': p.id }));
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

async function agentDialog() {
  let info;
  try { info = await api('GET', '/windows/agent'); } catch (e) { return toast(e.message, true); }
  const cmd = h('pre', { class: 'out', tabindex: 0 }, info.command);
  const copy = button('Copy command', async () => {
    try { await navigator.clipboard.writeText(info.command); toast('Copied'); } catch { getSelection().selectAllChildren(cmd); toast('Press Ctrl+C to copy the marked text'); }
  }, 'primary');
  const d = modal('Set up the agent on a Windows PC', [
    h('p', { style: 'margin-top:0' }, 'Windows that this server installs already has the agent. For another PC on the client network, open ', h('b', {}, 'PowerShell as administrator'), ' on it and run this:'), cmd,
    h('div', { class: 'actions', style: 'justify-content:flex-start' }, copy),
    h('p', {}, 'Or download the program, copy it to the PC and open it. Windows warns that it does not know the publisher.'),
    h('p', { class: 'muted' }, 'The PC then appears in the list of clients. The agent lets this server run anything on that PC. You can remove it there under Apps in the Windows settings.'),
    h('div', { class: 'actions' }, h('a', { class: 'btn', href: '/api/windows/agent/orch-agent.exe', download: 'orch-agent.exe' }, 'Download program'), button('Close', () => d.close()))]);
}

const jobText = j => ({ waiting: j.afterStart ? 'Waits for the restart' : 'Waiting', running: j.step || 'Running', passed: 'Finished', failed: sentence(j.error || 'Failed'), canceled: 'Canceled' })[j.state];
const jobDot = j => ({ running: 'pause', passed: 'run', failed: 'err' })[j.state] || '';
const jobCell = j => h('span', { class: 'st ' + (j.state === 'failed' ? 'fail' : '') }, h('span', { class: 'dot ' + jobDot(j) }), jobText(j));

export const softwarePage = {
  open(el, { refresh, swap }) {
    const row = (...b) => h('td', {}, h('div', { class: 'actions tight', style: 'justify-content:flex-end' }, b));
    return {
      update(s) {
        last = s;
        const sw = s.software, pcs = withAgent(s), any = !pcs.length;
        swap(el, pcs.length || sw.packages.length ? offlineNote(s) : null,
          panel('Windows PCs', table(['Client', 'Windows', 'Signed in', 'Last job', ''], pcs.map(c => h('tr', {},
            h('td', {}, h('a', { href: `#client/${c.id}/windows` }, `${c.id} (${c.name})`)), h('td', {}, h('span', { class: 'st' }, h('span', { class: 'dot ' + (c.windows.online ? 'run' : '') }), c.windows.online ? c.windows.os : 'Offline')),
            h('td', {}, usersOf(c).join(', ')), h('td', {}, c.windows.jobs[0] ? [h('div', {}, c.windows.jobs[0].name), jobCell(c.windows.jobs[0])] : ''),
            row(button('Show', go(`client/${c.id}/windows`))))), 'No PC has the agent yet. Windows that this server installs gets it by itself.'),
          button('Set up another PC', agentDialog), button('Windows updates', () => updatesDialog(last, [], refresh), '', { disabled: any }), button('Run command', () => commandDialog(last, [], refresh), '', { disabled: any }), button('Install software', () => installDialog(last, [], refresh), 'primary', { disabled: any })),
          panel('Packages', table(['Name', 'winget ID', 'Version', ''], sw.packages.map(p => h('tr', {}, h('td', {}, p.name), h('td', { class: 'mono' }, p.id), h('td', {}, p.version || 'Newest'),
            row(button('Install', () => installDialog(last, [], refresh, { package: p.id }), '', { disabled: any }), button('Edit', () => editPackage(p, refresh)), button('Remove', () => remove('Remove the package', `${p.name} is removed from this server and its package lists. PCs that have it keep it.`, x => {
              x.packages = x.packages.filter(y => y.id !== p.id);
              for (const l of x.lists) l.packages = l.packages.filter(y => y !== p.id);
              x.lists = x.lists.filter(l => l.packages.length);
            }, refresh), 'danger')))), 'No packages yet. Add the winget packages that you use, such as 7zip.7zip.'), button('Add package', () => editPackage(null, refresh), 'primary')),
          panel('Package lists', table(['Name', 'Packages', ''], sw.lists.map(l => h('tr', {}, h('td', {}, l.name), h('td', {}, l.packages.map(id => sw.packages.find(p => p.id === id)?.name || id).join(', ')),
            row(button('Install', () => installDialog(last, [], refresh, { list: l.id }), '', { disabled: any }), button('Edit', () => editList(l, refresh)), button('Remove', () => remove('Remove the package list', `"${l.name}" is removed. Its packages stay on this server.`, x => { x.lists = x.lists.filter(y => y.id !== l.id); }, refresh), 'danger')))),
          'No package lists yet. A list installs several packages at once, also at the end of a Windows installation.'), button('New package list', () => editList(null, refresh), 'primary', { disabled: !sw.packages.length })),
          panel('Saved commands', table(['Name', 'PowerShell', ''], sw.commands.map(c => h('tr', {}, h('td', {}, c.name), h('td', { class: 'mono' }, c.script.trim().split('\n')[0].slice(0, 90)),
            row(button('Run', () => commandDialog(last, [], refresh, c), '', { disabled: any }), button('Edit', () => editCommand(c, refresh)), button('Remove', () => remove('Remove the command', `"${c.name}" is removed from this server.`, x => { x.commands = x.commands.filter(y => y.id !== c.id); }, refresh), 'danger')))), 'No saved commands yet.'), button('New command', () => editCommand(null, refresh), 'primary')));
      },
    };
  },
};

// ---- one PC ----

const itemState = { waiting: 'Waiting', running: 'Running', passed: 'Installed', failed: 'Failed', skipped: 'Not installed', canceled: 'Canceled' };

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
        s.state === 'running' && items.length ? meter(r.job.kind === 'updates' ? 'Updates' : 'Packages', `${done} of ${items.length}`, done / items.length) : null,
        s.restart ? h('p', {}, { started: 'The PC restarted to finish.', needed: 'The PC still needs a restart to finish.', scheduled: `The PC restarts at ${r.job.updates?.at}.` }[s.restart]) : null,
        r.job.kind === 'updates' && s.state === 'passed' && !items.length ? h('p', {}, 'No updates were found. Windows is up to date.') : null,
        items.length ? h('ul', { class: 'items' }, items.map(i => {
          const out = i.output ? h('details', { open: openOut.has(i.id) }, h('summary', {}, 'Output'), h('pre', { class: 'out' }, i.output)) : null;
          out?.addEventListener('toggle', () => { out.open ? openOut.add(i.id) : openOut.delete(i.id); });
          return h('li', {}, h('div', { class: 'line' }, h('b', { class: 'grow' }, i.name, i.bytes ? h('span', { class: 'muted' }, `, up to ${bytes(i.bytes)}`) : null), h('span', { class: 'st ' + (i.state === 'failed' ? 'fail' : '') }, h('span', { class: 'dot ' + jobDot(i) }), looked ? 'Available' : itemState[i.state])),
            i.detail && i.detail !== itemState[i.state] ? h('div', { class: 'muted' }, sentence(i.detail)) : null, out);
        })) : null,
        r.job.script ? [h('div', { class: 'muted' }, 'Command'), h('pre', { class: 'out' }, r.job.script)] : null,
        r.job.kind === 'command' && s.state !== 'waiting' ? [h('div', { class: 'muted', style: 'margin-top:12px' }, s.exitCode === undefined ? 'Output' : `Output, exit code ${s.exitCode}`), h('pre', { class: 'out tall' }, s.output || 'Nothing yet.')] : null,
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

// agentPanels is the upper part of a client's Windows page.
export function agentPanels(s, c, refresh) {
  last = s;
  const w = c.windows;
  if (!w) return null;
  const st = w.status, b = (label, fn, cls) => button(label, () => fn(last, [c.id], refresh), cls, { 'data-k': 'win-' + label });
  const os = osOf(c);
  return [st?.restartNeeded && w.online ? h('div', { class: 'note warn' }, h('span', {}, `${os} needs a restart to finish installing updates.`), button('Restart', () => windowsPower(c, true, refresh), 'primary', { 'data-k': 'win-note' })) : null,
    panel(`${os} on this PC`, h('div', { class: 'in' }, list([['State', w.online ? c.online ? 'Running in this client\'s VM' : 'Running' : `Offline, last seen ${when(w.lastSeen)}`], [osOf(c), w.os], ['Computer name', w.hostname], ['Signed in', w.online ? usersOf(c).join(', ') || 'Nobody' : 'Unknown'], ['Agent', `Version ${w.version}`]])),
      w.linux ? b('Run command', shellDialog, 'primary') : [b('Windows updates', updatesDialog), b('Run command', commandDialog), b('Install software', installDialog, 'primary')]),
    panel('Jobs', table(['Job', 'Result', 'Requested', ''], w.jobs.map(j => h('tr', {}, h('td', {}, j.name), h('td', {}, jobCell(j)), h('td', { class: 'num' }, when(j.created)),
      h('td', {}, button('Details', () => jobDialog(c, j.id, refresh), '', { 'data-k': 'job-' + j.id })))), 'Nothing was requested yet. Jobs for a PC that is off wait until it starts.'))];
}

// winSummary is the Summary page while the machine runs Windows.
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
        swap(top, bootNotes(c, refresh), j ? h('div', { class: 'note' }, h('span', {}, `${j.name}. ${j.step || ''}`), button('Show', go(page(c)))) : null,
          st?.restartNeeded ? h('div', { class: 'note warn' }, h('span', {}, `${osOf(c)} needs a restart to finish installing updates.`), button('Restart', () => windowsPower(c, true, refresh), 'primary')) : null,
          h('div', { class: 'cols' }, panel(osOf(c), h('div', { class: 'in' }, st ? [meter('Processor', `${pct(st.cpuPercent)} of ${st.threads} threads`, st.cpuPercent / 100),
            meter('Memory', `${bytes(st.memUsed)} of ${bytes(st.memTotal)}, ${bytes(st.memTotal - st.memUsed)} available`, st.memUsed / st.memTotal)] : null,
          list([['State', windowsState(c)], [osOf(c), w.os], ['Computer name', w.hostname], ['Address', w.ip], ['Signed in', usersOf(c).join(', ') || 'Nobody'], st && ['Running for', duration(st.uptimeSec)]]))),
          panel('Drives', h('div', { class: 'in' }, st?.drives.length ? st.drives.map(d => meter(d.label ? `${d.name} ${d.label}` : d.name, `${bytes(d.total - d.free)} of ${bytes(d.total)}, ${bytes(d.free)} free`, (d.total - d.free) / d.total)) : 'None'))));
        if (Date.now() - at > 4500) {
          at = Date.now();
          api('GET', `/clients/${id}/history`).then(d => { if (!closed) charts.forEach(x => x.update(d)); }).catch(() => {});
        }
      },
    };
  },
};
