// The Schedules tab of the server: what runs regularly, and how it went.
import { h, api, toast, sentence, bytes, duration, when, button, panel, list, table, meter, field, text, number, select, check, form, modal, confirmBox } from './ui.js';
import { targetPicker, count } from './groups.js';
import { clockPanel } from './mail.js';
import { jobOf } from './client.js';
import { reportButtons } from './paper.js';

const kinds = { drives: 'Back up drives of clients', settings: 'Back up the settings of this server', images: 'Back up root images and container templates', services: 'Back up the services of this server', scan: 'Virus scan of clients', test: 'Test backups: restore, start and delete again', servers: 'Compare Windows Servers with their templates', vulns: 'Check all machines for known vulnerabilities and ends of support' };
const creates = { drives: 'New drive backup', settings: 'New settings backup', images: 'New image and template backup', services: 'New service backup', scan: 'New virus scan', test: 'New backup test', servers: 'New server comparison', vulns: 'New vulnerability check' };
const methods = { '': 'Automatic: VHDX for Windows, partclone for everything else', 'qemu-img': 'qemu-img: one VHDX file, for Hyper-V and Windows', partclone: 'partclone: fast and small, one file per partition', dd: 'dd: exact copy of every byte, compressed' };
const days = ['Sunday', 'Monday', 'Tuesday', 'Wednesday', 'Thursday', 'Friday', 'Saturday'], week = [1, 2, 3, 4, 5, 6, 0];
const states = { waiting: 'Waiting', running: 'Running', passed: 'OK', failed: 'Failed', canceled: 'Canceled', skipped: 'Skipped' };
const grid = (heads, rows, empty) => table(heads, rows.map(r => h('tr', {}, r.map(x => h('td', {}, x)))), empty);
const inZone = (s, t) => new Date(t).toLocaleString([], { timeZone: s.timeZone || 'UTC', dateStyle: 'medium', timeStyle: 'short' });
const word = x => h('span', { class: x.state === 'failed' ? 'fail' : x.state === 'passed' ? 'ok' : '' }, states[x.state] || x.state);

export const often = w => ({ day: 'Every day', week: `Every ${week.filter(d => w.days.includes(d)).map(d => days[d]).join(', ')}`, month: `Every month on day ${w.day}` })[w.every] + ` at ${w.at}`;
function targetText(s, x) {
  if (x.kind === 'test') return `${x.count ? count(x.count, 'backup') + ' each time' : 'All backups'} on ${s.storages.find(t => t.id === x.storage)?.name || 'a storage that is gone'}, by ${s.clients.find(c => c.id === x.tester)?.name || 'a client that is gone'}`;
  const t = x.targets;
  return [...(t.groups || []).map(id => s.groups.find(g => g.id === id)?.name).filter(Boolean), ...(t.clients || []).map(id => s.clients.find(c => c.id === id)?.name).filter(Boolean)].join(', ') || 'No clients';
}

export function whenFields(w) {
  const every = select(w.every, [['day', 'Every day'], ['week', 'Every week'], ['month', 'Every month']]), at = h('input', { type: 'time', value: w.at, required: true });
  const boxes = week.map(d => { const c = check(days[d], w.days?.includes(d)); c.day0 = d; return c; }), day = number(w.day || 1, { min: 1, max: 31 });
  const onDays = field('On', h('div', { class: 'grid' }, boxes)), onDay = field('Day of the month', day, 'In shorter months it runs on the last day.');
  const show = () => { onDays.hidden = every.value !== 'week'; onDay.hidden = every.value !== 'month'; };
  every.addEventListener('change', show); show();
  return { rows: [field('How often', every), onDays, onDay, field('Time', at)],
    get value() { return { every: every.value, days: boxes.filter(b => b.input.checked).map(b => b.day0), day: Number(day.value), at: at.value.slice(0, 5) }; } };
}

// scanFields are shared with a scan that runs once.
export function scanFields(s, x) {
  const pick = targetPicker(s, x.targets), engine = select(x.engine, [['clamav', 'ClamAV, from our Linux'], ['defender', 'Microsoft Defender, in the running Windows']]), deep = select(x.thorough ? '1' : '', [['', 'Quick: the places that viruses use'], ['1', 'Full: every file']]);
  const hint = h('div', { class: 'hint' }), wake = check('Turn on clients that are off, and turn them off again afterwards', x.wake), hours = number(x.signedHours, { min: 0, max: 72 }), par = number(x.parallel, { min: 1, max: 50 });
  const wait = field('Wait for people to sign out (hours)', hours, 'If somebody is still signed in after this time, that PC is not scanned.');
  const show = () => {
    wait.hidden = engine.value !== 'clamav';
    hint.textContent = engine.value === 'clamav' ? 'A PC restarts into our Linux for the scan and back afterwards, and a VM is shut down and started again, so a virus can\'t hide. Needs a client with at least 4 GB of memory.'
      : 'Nothing restarts, and people can keep working. Needs the Windows agent. Defender decides by itself what to do with a virus, and reports it here.';
  };
  engine.addEventListener('change', show); show();
  return { rows: [field('Clients', pick.el), field('Scanner', h('div', {}, engine, hint)), field('Files', deep), field('If a client is off', wake), wait, field('Clients at the same time', par)],
    get value() { return { targets: pick.value, engine: engine.value, thorough: !!deep.value, wake: wake.input.checked, signedHours: Number(hours.value), parallel: Number(par.value) }; } };
}

// testFields choose what is tested, and which client does it.
function testFields(s, x, storage) {
  const pcs = s.clients.filter(c => c.inventory), tester = select(x.tester || pcs[0]?.id, pcs.map(c => [c.id, `${c.id} (${c.name})`])), work = h('select'), amount = number(x.count ?? 3, { min: 0, max: 500 });
  const places = () => {
    const c = pcs.find(y => y.id === Number(tester.value)), old = work.value || x.work || '';
    work.replaceChildren(new Option('The storage with the backups, over the network', ''), ...(c?.backupTargets || []).filter(t => t.id.startsWith('drive:')).map(t => new Option(t.name, t.id)));
    work.value = [...work.options].some(o => o.value === old) ? old : '';
  };
  tester.addEventListener('change', places); places();
  const wake = check('Turn the client on if it is off, and turn it off again afterwards', x.wake), hours = number(x.signedHours, { min: 0, max: 72 });
  return { rows: [
    h('p', { class: 'muted' }, 'A client restores the newest backup of a drive into a file, reads its files, and starts a VM from it that has no network. The test is passed when the system starts and turns itself off again. Then everything is deleted. Your PCs and VMs are not touched.'),
    field('Backups on', storage, s.storages.length ? 'Drives of clients, disks of VMs and containers, services and the settings of this server. Of drives without an operating system, only the files are read. Root images and container templates are not started either.' : h('span', {}, 'Add a storage for backups under ', h('a', { href: '#server/storage' }, 'Storage'), ' first.')),
    field('Backups for each run', amount, 'Those whose last test is the oldest come first. 0 tests all of them, which can take many hours.'),
    field('Client that does it', tester, 'It needs about 3 GB of free memory and a processor that can run VMs. Its own VMs can go on.'),
    field('Restore to', work, 'A drive in the client is much faster. It needs as much free space as the largest drive has data.'),
    field('If the client is off', wake), field('Wait for people to sign out (hours)', hours, 'If the PC runs Windows or Linux, it restarts into the hypervisor for the test and back afterwards, but only while nobody is signed in.')],
  get value() { return { targets: {}, storage: storage.value, tester: Number(tester.value), work: work.value, count: Number(amount.value), wake: wake.input.checked, signedHours: Number(hours.value) }; } };
}

function showTest(s, t) {
  modal(`Test of ${t.name}`, h('div', { class: 'in' }, h('p', { class: t.state === 'failed' ? 'fail' : '' }, t.error ? sentence(t.error) : 'This backup can be restored.'),
    grid(['', ''], [['Backup', t.file], ['Made', new Date(t.made).getFullYear() > 2000 ? when(t.made) : 'Unknown'], ['Tested', when(t.at)], ['Last passed', t.lastGood ? when(t.lastGood) : 'Never']]),
    t.steps?.length ? grid(['Step', 'Result', 'Details', 'Took'], t.steps.map(x => [x.name, word(x), x.detail ? sentence(x.detail) : '', x.seconds ? duration(x.seconds) : ''])) : null,
    t.picture ? h('div', {}, h('h3', {}, 'What the VM showed'), h('img', { class: 'testpic', alt: 'The screen of the VM in the test', src: `/api/backup-tests/${t.id}/picture?${Date.parse(t.at)}` })) : null,
    t.times?.length > 1 ? grid(['Passed tests', 'Restoring took'], [...t.times].reverse().map(x => [when(x.at), duration(x.seconds)])) : null));
}

function testsPanel(s) {
  const l = [...s.backupTests].reverse().sort((a, b) => (b.state === 'failed') - (a.state === 'failed'));
  return l.length ? panel('Tested backups', grid(['Backup of', 'Storage', 'Last test', 'Result', 'Restoring took', ''], l.map(t => [t.name, s.storages.find(x => x.id === t.storage)?.name || '', when(t.at),
    h('div', {}, word(t), t.error ? h('div', { class: 'muted' }, sentence(t.error)) : null), t.state === 'passed' && t.times?.length ? duration(t.times.at(-1).seconds) : '', button('Details', () => showTest(s, t), '', { 'data-k': 'test' + t.id })]))) : null;
}

// edit makes a schedule when x is empty, at first for these clients.
export function edit(s, x, kind, refresh, clients) {
  const isNew = !x;
  x ||= { kind, name: { settings: 'Settings', images: 'Root images', services: 'Server services', scan: 'Virus scan', test: 'Backup test', servers: 'Server settings', vulns: 'Vulnerabilities' }[kind] || '', engine: 'clamav', thorough: false, when: { every: { settings: 'day', test: 'month' }[kind] || 'week', days: [6], day: 1, at: '02:00' }, targets: clients ? { clients } : {}, drives: 'all', wake: true, signedHours: 6, parallel: 2, method: '', keep: 4, storage: '' };
  const name = text(x.name, { maxlength: 60, required: true, placeholder: 'Weekly backup' }), on = check('Runs by itself', !x.off), w = whenFields(x.when);
  const stores = s.storages.filter(t => t.use !== 'files');
  const storage = select(x.storage || stores[0]?.id, stores.map(t => [t.id, t.name])), keep = number(x.keep, { min: 1, max: 1000 });
  const rows = [field('Name', name)];
  let body = () => ({});
  if (x.kind === 'drives') {
    const pick = targetPicker(s, x.targets), drives = select(x.drives, [['all', 'All internal drives'], ['system', 'Only the drives with an operating system'], ['none', 'None, only disks of VMs and containers']]), method = select(x.method, Object.entries(methods));
    const vms = check('Also back up the disks of VMs and containers that are files or on a NAS or SAN', x.vmDisks);
    const wake = check('Turn on clients that are off, and turn them off again afterwards', x.wake), hours = number(x.signedHours, { min: 0, max: 72 }), par = number(x.parallel, { min: 1, max: 50 });
    rows.push(field('Clients', pick.el), field('Drives', drives, 'USB drives are never included. A VM on the client is shut down while its drives are copied, and started again.'), field('Disks of VMs and containers', vms, 'A container is stopped while its disk is copied, and started again right after it. Back up the container templates too, with a schedule of their own. The VM that runs is shut down only while disks of the client\'s other VMs are copied. The copy of a running VM shows the disk as it was when the backup began, as after a power cut. The automatic method makes a VHDX file of it.'), field('Method', method), field('If a client is off', wake),
      field('Wait for people to sign out (hours)', hours, 'A PC that runs Windows or Linux restarts into the hypervisor for the backup and back afterwards, but only while nobody is signed in. If somebody still is after this time, the backup of that PC fails.'),
      field('Clients at the same time', par));
    body = () => ({ targets: pick.value, drives: drives.value, vmDisks: vms.input.checked, method: method.value, wake: wake.input.checked, signedHours: Number(hours.value), parallel: Number(par.value) });
  } else if (x.kind === 'scan') {
    const sc = scanFields(s, x);
    rows.push(...sc.rows); body = () => sc.value;
  } else if (x.kind === 'test') {
    const t = testFields(s, x, storage);
    rows.push(...t.rows); body = () => t.value;
  } else if (x.kind === 'images') {
    rows.push(h('p', { class: 'muted' }, 'All finished root images and all container templates are included, also those you make later. They never change, so each is copied once. Later runs read that copy again and check it. Disks that VMs made from a root image are not in it: back those up with the clients.'));
  } else if (x.kind === 'servers') {
    rows.push(h('p', { class: 'muted' }, 'Each server that was saved as a template or set up from one tells its settings. That only reads, and nothing restarts. You get a notification when something differs, and the next one only when that changes.'));
  } else if (x.kind === 'vulns') {
    rows.push(h('p', { class: 'muted' }, 'Every client, VM, container and network device that can be read, and this server. Nothing restarts, and machines that are off keep their last result. You get a notification when something urgent is new.'));
  } else if (x.kind === 'services') {
    rows.push(h('p', { class: 'muted' }, 'All services of this server are included, such as the LDAP server, GLPI and the wiki. Each stops while its disk is copied, usually for a few minutes, and starts again by itself. The backups are not encrypted.'));
  } else {
    const pass = h('input', { type: 'password', autocomplete: 'new-password', placeholder: x.hasPassword ? 'Unchanged' : '' }), none = x.hasPassword ? check('Save without a password from now on', false) : null;
    rows.push(field('Password of the backup', h('div', {}, pass, none), 'With a password the file is encrypted, and it includes the saved BitLocker keys and the passwords of remote terminals. Without one it leaves them out.'));
    body = () => ({ targets: {}, password: none?.input.checked ? '' : pass.value || (x.hasPassword ? '(unchanged)' : '') });
  }
  if (!['scan', 'test', 'servers', 'vulns'].includes(x.kind)) rows.push(field('Write to', storage, stores.length ? '' : h('span', {}, 'Add a storage for backups under ', h('a', { href: '#server/storage' }, 'Storage'), ' first.')),
    field('Backups to keep', keep, x.kind === 'drives' ? 'For each drive. The oldest is deleted only after a new one was written and checked.' : x.kind === 'images' ? 'The newest copy of a root image or template that still exists always stays. Only copies of deleted ones count as old. Write to another drive than the one they are on.' : 'The oldest is deleted only after a new one was written and checked.'));
  rows.push(...w.rows, field('Active', on));
  const d = modal(isNew ? kinds[x.kind] : `Schedule ${x.name}`, form(rows, async () => {
    await api(isNew ? 'POST' : 'PUT', '/schedules' + (isNew ? '' : '/' + x.id), { kind: x.kind, name: name.value, off: !on.input.checked, when: w.value, ...(['scan', 'test', 'servers', 'vulns'].includes(x.kind) ? {} : { storage: storage.value, keep: Number(keep.value) }), ...body() });
    d.close(); toast('Schedule saved'); refresh();
  }, 'Save schedule', [button('Cancel', () => d.close())]));
  name.focus();
}

const act = (f, done, refresh) => async () => { try { await f(); toast(done); } catch (e) { toast(e.message, true); } refresh(); };

function runRows(s, r) {
  return r.items.map(i => {
    const c = s.clients.find(x => x.id === i.client), j = c && i.job && i.state === 'running' ? jobOf(c) : null;
    const live = j && j.id === i.job && j.state === 'running';
    return [i.client ? h('a', { href: `#client/${i.client}` }, `${i.client} (${i.clientName})`) : 'Server', i.name || '',
      live ? meter(j.step || 'Starting', `${j.percent.toFixed(0)}%`, j.percent / 100) : word(i),
      h('div', {}, i.error ? sentence(i.error) : i.note || i.file || i.detail || '', i.found?.length ? h('div', {}, h('a', { href: '#server/virus', class: 'fail' }, count(i.found.length, 'infected file'))) : null, (i.notes || []).map(n => h('div', { class: 'muted' }, sentence(n))), i.bytes ? h('span', { class: 'muted' }, ` ${bytes(i.bytes)}`) : null), i.seconds ? duration(i.seconds) : ''];
  });
}

const part = r => ({ scan: '', act: 'File', settings: '', images: 'Image or template', services: 'Service', test: 'Backup', servers: 'Template', vulns: 'Machine' })[r.kind] ?? 'Drive';
export function runPanel(s, r, refresh) {
  return panel(`${r.name}, running since ${when(r.started)}`, grid(['Client', part(r), 'State', 'Details', 'Took'], runRows(s, r)),
    button('Cancel', async () => {
      if (!await confirmBox(`Cancel ${r.name}`, (r.kind === 'drives' ? 'The backup that is being written is deleted. Finished ones stay. ' : '') + (r.kind === 'test' ? 'What was restored for the test is deleted. The backups stay.' : r.kind === 'images' ? 'The copy that is being written is deleted. Finished ones stay.' : r.kind === 'servers' || r.kind === 'vulns' ? 'Nothing was changed on the machines.' : 'The clients go back to what they ran before.'), 'Cancel the run', true)) return;
      act(() => api('POST', `/runs/${r.id}/cancel`), 'Canceling', refresh)();
    }, 'danger'));
}

export function showRun(s, r) {
  modal(`${r.name}, ${when(r.started)}`, h('div', { class: 'in' }, r.error ? h('p', { class: 'fail' }, sentence(r.error)) : null, r.items.length ? grid(['Client', part(r), 'State', 'Details', 'Took'], runRows(s, r)) : null));
}

export const schedulePage = {
  open(el, { refresh, swap }) {
    let now; // swap keeps old buttons while nothing visible changed
    return {
      update(s) {
        now = s;
        const runs = [...s.runs].reverse(), last = x => runs.find(r => r.schedule === x.id && r.state !== 'running'), busy = x => runs.some(r => r.schedule === x.id && r.state === 'running');
        const clock = { ...s, host: { ...s.host, time: new Date(Math.floor(new Date(s.host.time) / 60000) * 60000) } };
        swap(el,
          s.mail ? null : h('div', { class: 'note' }, h('span', {}, 'This server can email you when a backup fails. Set it up under ', h('a', { href: '#server/mail' }, 'Notifications'), '.')),
          runs.filter(r => r.state === 'running').map(r => runPanel(s, r, refresh)),
          h('div', { class: 'sechead first' }, h('h2', { class: 'sec' }, 'Backups and scans'), h('span', { class: 'sp' }), h('span', { class: 'muted' }, 'Report about the backups'), reportButtons('backups')),
          panel('Schedules', grid(['Name', 'What', 'When', 'Next time', 'Last result', ''], s.schedules.map(x => {
            const l = last(x);
            return [h('strong', {}, x.name), h('div', {}, kinds[x.kind], !['settings', 'images', 'services', 'servers', 'vulns'].includes(x.kind) ? h('div', { class: 'muted' }, targetText(s, x)) : null), often(x.when), x.off ? 'Off' : inZone(s, x.due),
              l ? h('div', {}, word(l), h('div', { class: 'muted' }, when(l.ended))) : 'Has not run yet',
              h('div', { class: 'chips' }, button('Run now', act(() => api('POST', `/schedules/${x.id}/run`), 'Started', refresh), '', { disabled: busy(x), 'data-k': 'run' + x.id }),
                button('Edit', () => edit(now, now.schedules.find(y => y.id === x.id), x.kind, refresh), '', { 'data-k': 'edit' + x.id }),
                button('Delete', async () => {
                  if (await confirmBox(`Delete the schedule ${x.name}`, x.kind === 'test' ? 'The backups and the results stay.' : 'The backups that it made stay on the storage.', 'Delete schedule', true)) act(() => api('DELETE', `/schedules/${x.id}`), 'Schedule deleted', refresh)();
                }, 'danger', { 'data-k': 'del' + x.id }))];
          }), 'Nothing runs regularly yet.'), ...Object.entries(creates).map(([k, t]) => button(t, () => edit(now, null, k, refresh), '', { 'data-k': 'new-' + k }))),
          testsPanel(s),
          panel('History', grid(['Started', 'Name', 'Result', 'Details', ''], runs.filter(r => r.state !== 'running').map(r => [when(r.started), r.name + (r.manual ? ' (by hand)' : ''), word(r),
            r.error ? sentence(r.error) : count(r.items.filter(i => i.state === 'passed').length, 'item') + ' done', r.items.length ? button('Details', () => showRun(now, r), '', { 'data-k': 'show' + r.id }) : '']), 'Nothing has run yet.')),
          clockPanel(clock, refresh));
      },
    };
  },
};
