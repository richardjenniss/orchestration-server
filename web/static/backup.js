// The Backup tab of a client: copy a drive, and write a copy back.
import { h, api, toast, sentence, bytes, speed, duration, when, button, panel, list, meter, field, text, select, check, form, confirmBox } from './ui.js';
import { jobOf, vmBusy, runningVMs, result, lost, cancelButton } from './client.js';
import { ctRunning } from './containers.js';
import { osOf, winOnly, usersOf } from './winagent.js';

const methods = {
  'qemu-img': {
    label: 'qemu-img: one VHDX file, for Hyper-V and Windows', ext: '.vhdx',
    hint: 'Empty space is left out. The file can be attached in Windows, or used for a virtual machine.',
    save: 'qemu-img convert -f raw -O vhdx -o subformat=dynamic -p {source} {target}',
  },
  partclone: {
    label: 'partclone: fast and small, one file per partition', ext: '',
    hint: 'Makes a folder. Only the used part of each partition is copied, and compressed. Partitions that partclone can\'t read, such as encrypted ones, are copied in full. Options: -level 1 to 19 sets the compression, -skip 2,3 leaves out the content of partitions.',
    save: 'drive-image save -level 3 {source} {target}',
  },
  dd: {
    label: 'dd: exact copy of every byte, compressed', ext: '.img.zst',
    hint: 'Reads the whole drive, also the empty space. For a drive with read errors, use bs=64K iflag=fullblock conv=noerror,sync in place of bs=4M.',
    save: 'dd if={source} bs=4M status=progress | zstd -q -T0 -o {target}',
  },
};
const ddOut = 'dd of={target} bs=4M iflag=fullblock conv=fsync status=progress';
function restoreCommand(b) {
  if (b.method === 'qemu-img') return 'qemu-img convert -n -f vhdx -O raw -p {source} {target}';
  if (b.method === 'partclone') return 'drive-image restore {source} {target}';
  return { zst: `zstd -q -d -c {source} | ${ddOut}`, '.gz': `gzip -d -c {source} | ${ddOut}` }[b.path.toLowerCase().slice(-3)] || `dd if={source} ${ddOut.slice(3)}`;
}
const quote = p => /^[A-Za-z0-9_@%+=:,./-]+$/.test(p) ? p : `'${p.replaceAll("'", "'\\''")}'`;
const hasWindows = d => d.partitions.some(p => p.fsType === 'ntfs' || p.fsType === 'BitLocker');
// A disk of a VM or container that is a file or block storage stands in the lists like a drive.
const vmDrives = c => (c.vmDisks || []).map(d => ({ path: d.path, name: d.container ? d.id : 'vm-' + d.id, model: d.label, vm: true, live: d.live, tpm: d.tpm, ct: d.container, sizeBytes: 0, partitions: [] }));
const sourceOf = d => d.vm ? '/dev/nbd0' : quote(d.path);
const driveLabel = d => d.vm ? d.model : `${d.name}: ${d.model || 'drive'}, ${bytes(d.sizeBytes)}`;
const targetLabel = t => t.name + (t.drive ? ' (plugged into the client)' : '');
const base = p => p.split('/').pop();

// hyperV is what an administrator has to know to use a VHDX file.
const generation = boot => ({ uefi: 'Generation 2, because this drive starts with UEFI', bios: 'Generation 1, because this drive starts with BIOS' })[boot];
function hyperV(file, boot) {
  const cmd = `fsutil sparse setflag "C:\\path\\to\\${file}" 0`;
  return h('div', { class: 'note' }, h('div', {}, h('strong', {}, 'Before you attach this file in Hyper-V or Windows'), ', run this in an administrator Command Prompt on the PC where the file is stored, with the real path:',
    h('div', { class: 'line', style: 'margin:8px 0;align-items:center' }, h('code', { class: 'mono' }, cmd),
      button('Copy', () => navigator.clipboard.writeText(cmd).then(() => toast('Copied'), () => toast('The browser did not allow copying', true)))),
    h('div', { class: 'muted' }, 'Otherwise you may get the error: "The requested operation could not be completed due to a virtual disk system limitation. Virtual hard disk files must be uncompressed and unencrypted and must not be sparse"'),
    h('div', { style: 'margin-top:8px' }, h('strong', {}, 'Hyper-V virtual machine: '), generation(boot) ? generation(boot) + '.' : 'Generation 2 if the drive starts with UEFI, Generation 1 if it starts with BIOS.')));
}

function jobPanel(c, j, refresh) {
  const isBackup = j.kind === 'backup', run = j.state === 'running', what = isBackup ? 'backup' : 'restore';
  if (j.state === 'waiting') {
    return panel(isBackup ? 'Backup waits for the restart' : 'Restore waits for the restart', h('div', { class: 'in' },
      h('p', { style: 'margin-top:0' }, `The PC restarts into the hypervisor, and then the ${what} starts by itself. People who are signed in have one minute to save their work.${c.boot.returning ? ` Afterwards the PC goes back to ${c.boot.back}.` : ''}`),
      list([['Drive', j.drive], [isBackup ? 'Written to' : 'Backup', `${j.target}, ${j.file}`], ['Requested', when(j.at)]])),
    cancelButton(c, refresh, what, ' If the PC is restarting already, it goes back to what it ran before.'));
  }
  const back = run ? c.boot.returning && ['Afterwards', `The PC restarts into ${c.boot.back}`] : !isBackup && c.boot.stays && ['Afterwards', 'The client stays in the hypervisor, because the drive may hold only part of the backup'];
  const pace = [j.rate && speed(j.rate), j.left && `about ${duration(j.left)} left`].filter(Boolean).join(', ');
  return panel(run ? (isBackup ? 'Backup in progress' : 'Restore in progress') : `Last ${what}`, h('div', { class: 'in' },
    run ? [meter(`${j.step || 'Starting'}, running for ${duration(j.seconds)}`, `${j.percent.toFixed(1)}%`, j.percent / 100), pace && h('div', { class: 'num muted' }, pace), lost(c)]
      : h('div', {}, result(j.state, j.state === 'passed' ? 'Finished' : j.state === 'failed' ? sentence(j.error) : isBackup || j.untouched ? 'Canceled' : 'Canceled. The drive may hold only part of the backup.')),
    h('div', { style: 'margin-top:12px' }, list(isBackup
      ? [['Drive', j.drive], ['Written to', `${j.target}, ${j.file}`], j.method && ['Method', j.method], ['Started', when(j.at)], !run && ['Took', duration(j.seconds)], j.bytes && ['Backup size', bytes(j.bytes)], back]
      : [['Backup', `${j.target}, ${j.file}`], ['Written to', j.drive], ['Method', j.method], ['Started', when(j.at)], !run && ['Took', duration(j.seconds)], back])),
    isBackup && j.state === 'passed' && /\.vhdx$/i.test(j.file) ? h('div', { style: 'margin-top:12px' }, hyperV(j.file, j.boot)) : null,
    j.output ? h('pre', { class: 'out' }, j.output) : null),
  run && c.online ? cancelButton(c, refresh, what, isBackup ? '' : ' The drive then holds only part of the backup, and can\'t be used until you restore again.') : null);
}

// A PC that runs Windows with our agent restarts for the job, and back.
const restarts = (c, what) => `This PC runs ${osOf(c)} now. It restarts into the hypervisor for the ${what}${c.boot.back ? `, and goes back to ${c.boot.back} afterwards` : ' and stays there'}.`;
const restartNote = (c, what) => winOnly(c) ? h('div', { class: 'note' }, h('div', {}, restarts(c, what), h('div', { class: 'muted' }, `The drives are listed as of ${when(c.inventoryAt)}, when the hypervisor last ran.`),
  c.windows.status?.restartNeeded ? h('div', {}, `${osOf(c)} still has updates to finish. Restart it first, so that they are complete.`) : null)) : null;
function restartText(c, what) {
  const users = usersOf(c);
  return h('div', {}, h('p', {}, restarts(c, what)), h('p', {}, users.length ? `${users.join(', ')} ${users.length > 1 ? 'are' : 'is'} signed in. ${osOf(c)} shows a warning and restarts after one minute. Work that is not saved is lost.` : 'Nobody is signed in.'));
}

// The disk of a container only needs that container to be stopped.
const blockedCT = (c, job, d) => !c.online ? 'The client is offline.' : job ? '' : ctRunning(c).some(x => x.id === d.ct) ? 'Stop this container first, and start it again afterwards.' : '';
// A VM disk needs only its own VM to be off, a drive of the client all of them.
const blocked = (c, job, d, verb) => winOnly(c) ? '' : !c.online ? 'The client is offline.' : (d?.vm ? d.live : vmBusy(c)) ? `Shut ${!d?.vm && runningVMs(c).length > 1 ? 'the VMs' : 'the VM'} down first. ${verb}` : job && job.kind === 'test' ? 'A hardware test is running on this client.' : '';

function saveForm(c, job, drives, refresh) {
  const plan = c.backupPlan || {}, now = new Date(), two = n => String(n).padStart(2, '0');
  const tmpls = { ...(plan.command ? { 'qemu-img': plan.command } : {}), ...plan.commands };
  const drive = select(plan.drive, drives.map(d => [d.path, driveLabel(d)]));
  const method = select('', Object.entries(methods).map(([id, m]) => [id, m.label])), methodHint = h('div', { class: 'hint' });
  const target = h('select'), hint = h('div', { class: 'hint' }), file = text('', { class: 'mono' }), cmd = h('textarea', { class: 'mono', rows: 3, spellcheck: 'false' }), note = h('div');
  const stamp = `${now.getFullYear()}-${two(now.getMonth() + 1)}-${two(now.getDate())}-${two(now.getHours())}${two(now.getMinutes())}`;
  const pickedDrive = () => drives.find(d => d.path === drive.value), pickedTarget = () => c.backupTargets.find(t => t.id === target.value);
  const paths = () => ({ source: sourceOf(pickedDrive()), target: `${pickedTarget()?.dir || '/mnt/target'}/${file.value}` });
  const fill = () => {
    const p = paths(), t = pickedTarget(), d = pickedDrive(), m = method.value;
    cmd.value = (tmpls[m] || methods[m].save).replaceAll('{source}', p.source).replaceAll('{target}', p.target);
    methodHint.textContent = methods[m].hint;
    note.replaceChildren(m === 'qemu-img' && !d.ct ? hyperV(file.value || 'file.vhdx') : '');
    hint.replaceChildren(...[!t ? h('span', {}, 'Add a share under ', h('a', { href: '#server/storage' }, 'Storage'), ', or plug a drive into the client.') : null,
      t?.problem ? sentence('Not available: ' + t.problem) : t?.free ? `${bytes(t.free)} free. ` : t?.drive ? `${bytes(t.size)} in total. ` : null,
      t && !t.problem && !d.vm ? `The drive to back up has ${bytes(d.sizeBytes)}.` : null, t?.fsType === 'vfat' ? ' FAT32 can\'t hold files over 4 GB.' : null].filter(Boolean));
  };
  const targets = () => {
    const was = target.value || plan.target;
    target.replaceChildren(...c.backupTargets.filter(t => t.drive !== drive.value).map(t => h('option', { value: t.id }, targetLabel(t))));
    target.value = was;
    if (target.selectedIndex < 0) target.selectedIndex = 0;
  };
  const nameFile = () => { file.value = `${c.name}-${pickedDrive().name}-${stamp}${methods[method.value].ext}`; };
  const pickMethod = () => {
    const d = pickedDrive();
    // partclone needs partitions. Everything else about the choice is only a suggestion.
    method.value = plan.drive === d.path && methods[plan.method] ? plan.method : hasWindows(d) || !d.partitions.length ? 'qemu-img' : 'partclone';
  };
  pickMethod(); nameFile(); targets(); fill();
  drive.addEventListener('change', () => { pickMethod(); nameFile(); targets(); fill(); allow(); });
  method.addEventListener('change', () => { file.value = file.value.replace(/\.(vhdx|img(\.zst|\.gz)?)$/i, '') + methods[method.value].ext; fill(); });
  target.addEventListener('change', fill); file.addEventListener('input', fill);
  // An edited command keeps following the choices above it.
  cmd.addEventListener('input', () => { const p = paths(); tmpls[method.value] = cmd.value.replaceAll(p.target, '{target}').replaceAll(p.source, '{source}'); });
  const whyBox = h('p', { class: 'muted' }), win = winOnly(c);
  const allow = () => {
    const ct = pickedDrive().ct, vm = pickedDrive().live, why = vm ? '' : ct ? blockedCT(c, job, pickedDrive()) : blocked(c, job, pickedDrive(), 'A copy of a drive that is in use would be damaged.');
    whyBox.textContent = why || (ct ? 'A container can only be used with its template, so back that up too, with a schedule for root images and container templates.' : vm ? 'The VM keeps running. The copy shows the disk as it was when the backup began, as after a power cut.' : '');
    whyBox.hidden = !whyBox.textContent;
    f.querySelector('button[type=submit]').disabled = !!why || !!job;
  };
  const f = form([restartNote(c, 'backup'), field('Drive to back up', drive), field('Method', h('div', {}, method, methodHint)), field('Write to', h('div', {}, target, hint)), field('Name', file),
    field('Command', cmd, 'Runs as root on the client. Change it if you want other options.'), note, whyBox], async () => {
    if (win && !await confirmBox(`Restart ${c.name} for the backup`, restartText(c, 'backup'), 'Restart and back up')) return;
    await api('POST', `/clients/${c.id}/backup`, { drive: drive.value, target: target.value, file: file.value.trim(), method: method.value, command: cmd.value });
    delete f.dataset.dirty; toast(win ? 'The PC restarts, then the backup starts' : 'Backup started'); refresh();
  }, win ? 'Restart and back up' : 'Start backup', [button('Use the standard command', () => { delete tmpls[method.value]; fill(); })]);
  allow();
  return f;
}

function restoreForm(c, job, drives, refresh) {
  const win = winOnly(c); // its own drives can't be searched then
  const from = select('', [['', 'Choose where the backup is'], ...c.backupTargets.filter(t => !win || !t.drive).map(t => [t.id, targetLabel(t) + (t.problem ? ', not available' : '')])]);
  const file = h('select', { disabled: true }), about = h('div'), drive = h('select'), driveHint = h('div', { class: 'hint' }), cmd = h('textarea', { class: 'mono', rows: 3, spellcheck: 'false' });
  let found = [], tmpl = '', ask = 0;
  const rest = h('div', { hidden: true }), tpm = check('Give the VM the TPM from this backup too', true), tpmHint = h('div', { class: 'hint in-check' }), tpmRow = field('TPM', h('div', {}, tpm, tpmHint));
  // Only a VM with a virtual TPM can take it, and only one VM can have the drive.
  const hasTPM = d => !!d && (d.vm ? d.tpm : c.vms.filter(v => v.config.tpm === 'virtual' && v.config.disks.some(x => x.kind === 'drive' && x.path === d.path)).length === 1);
  const showTPM = () => {
    const can = hasTPM(pickedDrive());
    tpmRow.style.display = picked()?.hasTpm && !pickedDrive()?.ct ? '' : 'none'; tpm.input.disabled = !can; tpm.input.checked = can;
    tpmHint.textContent = can ? 'BitLocker in the VM needs it to start without its recovery key. It replaces the TPM that the VM has now.' : 'For this, a VM with a virtual TPM has to have the drive that you restore to.';
  };
  const place = () => c.backupTargets.find(t => t.id === from.value), picked = () => file.value === '' ? undefined : found[Number(file.value)], pickedDrive = () => drives.find(d => d.path === drive.value);
  const paths = () => ({ source: quote(`${place().dir}/${picked().path}`), target: sourceOf(pickedDrive()) });
  const fill = () => {
    const d = pickedDrive(), b = picked();
    if (!b) return;
    showTPM();
    if (d) { const p = paths(); cmd.value = tmpl.replaceAll('{source}', p.source).replaceAll('{target}', p.target); } else cmd.value = '';
    driveHint.textContent = !d ? 'No drive is large enough. The drive must be at least as large as the one that was backed up.'
      : 'Everything on this drive is erased.' + (b.driveBytes && !d.vm && d.sizeBytes > b.driveBytes ? ` ${bytes(d.sizeBytes - b.driveBytes)} at its end stay unused until you extend a partition.` : '') + (b.driveBytes ? '' : ' The size of the original drive is not known. This one must be at least as large.');
  };
  const pick = () => {
    const b = picked(), t = place();
    rest.hidden = !b;
    if (!b) return;
    tmpl = restoreCommand(b);
    const was = drive.value;
    drive.replaceChildren(h('option', { value: '' }, 'Choose a drive'), ...drives.filter(d => d.path !== t.drive).map(d => h('option', { value: d.path, disabled: !d.vm && d.sizeBytes < b.driveBytes }, driveLabel(d) + (!d.vm && d.sizeBytes < b.driveBytes ? ' (too small)' : ''))));
    drive.value = was; if (drive.selectedIndex < 0) drive.value = '';
    about.replaceChildren(h('div', { style: 'margin-bottom:12px' }, list([['Method', b.method], ['Made', when(b.made)], b.client && ['Client', b.client], b.drive && ['Drive', b.drive], b.driveBytes && ['Drive size', bytes(b.driveBytes)], ['Backup size', bytes(b.size)],
      generation(b.boot) && ['Starts with', b.boot.toUpperCase()],
      b.parts && ['Partitions', b.parts.map(p => h('div', {}, `${p.number ? `${p.number}: ` : ''}${p.label ? `"${p.label}", ` : ''}${p.fs || 'no known file system'}, ${bytes(p.bytes)}${{ full: ', copied in full', swap: ', made anew', skipped: ', content left out' }[p.how] || ''}`))]])),
    b.method === 'qemu-img' && !b.source?.startsWith('ct:') ? hyperV(base(b.path), b.boot) : '');
    fill();
    if (!pickedDrive() && [...drive.options].some(o => o.value && !o.disabled)) driveHint.textContent = 'Everything on this drive is erased. It must be at least as large as the one that was backed up.';
  };
  const look = async () => {
    const mine = ++ask;
    found = []; file.replaceChildren(); file.disabled = true; pick();
    if (!from.value) return;
    file.append(h('option', {}, 'Looking for backups...'));
    try {
      const l = await api('GET', `/clients/${c.id}/backups?from=${encodeURIComponent(from.value)}`);
      if (mine !== ask) return;
      found = l;
      file.replaceChildren(h('option', { value: '' }, l.length ? 'Choose a backup' : 'No backups were found there'), ...l.map((b, i) => h('option', { value: i }, `${b.path} (${b.method}, ${bytes(b.size)})`)));
      file.disabled = !l.length;
    } catch (e) {
      if (mine === ask) file.replaceChildren(h('option', { value: '' }, sentence(e.message)));
    }
  };
  file.replaceChildren(h('option', { value: '' }, ''));
  from.addEventListener('change', look); file.addEventListener('change', pick); drive.addEventListener('change', () => { fill(); if (!drive.value) driveHint.textContent = 'Everything on this drive is erased.'; });
  cmd.addEventListener('input', () => { if (!pickedDrive()) return; const p = paths(); tmpl = cmd.value.replaceAll(p.source, '{source}').replaceAll(p.target, '{target}'); });
  rest.append(about, field('Restore to', h('div', {}, drive, driveHint)), tpmRow, field('Command', cmd, 'Runs as root on the client. The standard one fits the backup.'));
  const whyBox = h('p', { class: 'muted' });
  const allow = () => {
    const d = pickedDrive(), why = d?.ct ? blockedCT(c, job, d) : blocked(c, job, d, 'A restore needs the drive to itself.') || (ctRunning(c).length ? 'Stop the containers first. A restore needs the drive to itself.' : '');
    whyBox.textContent = !d && why && c.containers?.length && c.online ? why + ' The disk of a stopped container can be restored now.' : why; whyBox.hidden = !why;
    f.querySelector('button[type=submit]').disabled = !!why || !!job;
  };
  const f = form([restartNote(c, 'restore'), field('Backup is on', win ? h('div', {}, from, h('div', { class: 'hint' }, 'To use a backup on a drive in this PC, restart it into the hypervisor first, in the boot menu.')) : from), field('Backup', file, 'Backups of other clients can be restored here too, for example to copy a prepared PC.'), rest, whyBox], async () => {
    const b = picked(), d = pickedDrive();
    if (!b) throw new Error('choose a backup');
    if (!d) throw new Error('choose the drive to restore to');
    if (!await confirmBox('Erase the drive and restore the backup', h('div', {}, h('p', { style: 'margin-top:0' }, `Everything on this drive of ${c.name} will be erased:`),
      d.vm ? h('p', {}, d.model, d.ct ? h('span', { class: 'muted' }, '. The container starts with it only if it uses the same template as before.') : '') : list([['Drive', d.name], ['Model', d.model || 'Unknown'], ['Size', bytes(d.sizeBytes)], ['Serial number', d.serial || 'None'], ['Now on it', d.partitions.length ? d.partitions.map(p => `${p.label ? `"${p.label}" ` : ''}${p.fsType || 'unknown'}, ${bytes(p.sizeBytes)}`).join('; ') : 'No partitions']]),
      h('p', {}, `Then ${b.path} is written to it.`),
      h('p', { class: 'muted' }, 'The copy has the same drive and partition identifiers as the original. Don\'t start a PC with both drives in it.'), win ? restartText(c, 'restore') : null), win ? 'Restart, erase and restore' : 'Erase and restore', true)) return;
    await api('POST', `/clients/${c.id}/restore`, { from: from.value, file: b.path, method: b.method, drive: d.path, driveBytes: d.sizeBytes, driveModel: d.model, command: cmd.value, tpm: !!b.hasTpm && hasTPM(d) && tpm.input.checked });
    delete f.dataset.dirty; toast(win ? 'The PC restarts, then the restore starts' : 'Restore started'); refresh();
  }, win ? 'Restart and restore' : 'Restore', [button('Use the standard command', () => { if (picked()) { tmpl = restoreCommand(picked()); fill(); } })]);
  drive.addEventListener('change', allow); file.addEventListener('change', allow);
  allow();
  return f;
}

const busy = j => j.state === 'running' || j.state === 'waiting';

export const backup = {
  open(el, { refresh, swap }) {
    const out = h('div'), boxes = [h('div'), h('div')], shown = ['', ''];
    el.append(out, ...boxes);
    return {
      update(s, c) {
        const inv = c.inventory, job = jobOf(c);
        swap(out, [c.backup, c.restore].filter(Boolean).sort((a, b) => busy(b) - busy(a) || new Date(b.at) - new Date(a.at)).map(j => jobPanel(c, j, refresh)));
        const drives = [...(inv?.disks || []).filter(d => !d.bootDrive), ...vmDrives(c)];
        const key = JSON.stringify([drives, c.backupTargets.map(t => [t.id, t.name, t.dir, !t.problem]), c.online, vmBusy(c), ctRunning(c).map(x => x.id), !!job, winOnly(c), winOnly(c) && [c.boot.back, c.windows.status?.restartNeeded]]);
        [['Back up a local drive', saveForm], ['Restore a backup to a local drive', restoreForm]].forEach(([title, make], i) => {
          const box = boxes[i];
          if (key === shown[i] || (shown[i] && box.querySelector('form')?.dataset.dirty && !job)) return;
          shown[i] = key;
          if (!drives.length) return box.replaceChildren(i ? '' : h('div', { class: 'note' }, 'No local drive was found on this client.'));
          const f = make(c, job, drives, refresh);
          f.addEventListener('input', () => { f.dataset.dirty = 1; });
          box.replaceChildren(panel(title, h('div', { class: 'in' }, f)));
        });
      },
    };
  },
};
