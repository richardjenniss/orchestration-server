// Root images: the page on the server, making one from a VM, and the wizard
// that gives many clients a copy of one.
import { machineOf, machinesOf, machineLink } from './machines.js';
import { h, api, toast, sentence, bytes, when, button, panel, table, field, text, number, select, check, form, modal, confirmBox, meter } from './ui.js';
import { runningVM } from './client.js';
import { targetPicker, label, count } from './groups.js';

const newest = x => [...x.versions].reverse().find(v => v.state === 'ready');
export const readyImages = s => s.images.filter(newest);

// Places for disks that the server makes. san adds block storage where only full copies can go.
export const places = (s, san) => [
  ...s.storages.filter(t => t.live.online && t.use !== 'backups').map(t => [t.id, `${t.name}: QCOW2 files, ${bytes(t.live.free)} free`]),
  ...s.pools.filter(p => p.live.online).map(p => [p.id, `${p.name}: LVM thin storage, ${Math.round(p.live.percent)}% of ${bytes(p.live.total)} used`]),
  ...s.connections.filter(x => san || x.kind === 'ceph').map(x => [x.id, `${x.name}: ${x.kind === 'ceph' ? 'Ceph' : 'NAS or SAN'}`])];
export const placeName = (s, id) => (s.storages.find(t => t.id === id) || s.pools.find(p => p.id === id) || s.connections.find(x => x.id === id))?.name || 'a missing place';

// cloneFields are the questions about a copy of a root image.
export function cloneFields(s, d = {}) {
  const images = readyImages(s), image = select(d.image || images[0]?.id, images.map(x => [x.id, x.name]));
  const ver = () => newest(s.images.find(x => x.id === image.value));
  const place = select(d.place || '', [['', ''], ...places(s, true)]), hint = h('div', { class: 'hint' });
  const via = select(d.via || 'iscsi', [['iscsi', 'iSCSI'], ['nvme', 'NVMe over TCP']]);
  const answer = select(d.answer || '', [['', 'None: Windows asks its questions at the first start'], ...s.answers.map(a => [a.id, a.name])]);
  const computer = text(d.computer || 'PC-{client}', { maxlength: 40, class: 'mono' });
  const rows = { via: field('Connection', via), answer: field('Windows answers', answer, 'Accounts, language and the other choices of the saved Windows answers. What belongs to the installation itself is skipped. Make them on the server, under Deployments, Windows.'), computer: field('Computer name', computer, 'Up to 15 characters. {client} is the client\'s number, {name} its name, {serial} its serial number.') };
  const sync = () => {
    const v = ver();
    if (!v) return;
    place.options[0].textContent = `With the image, on ${placeName(s, v.place)}`;
    const at = place.value || v.place, thin = s.pools.some(p => p.id === at), san = s.connections.find(x => x.id === at);
    hint.textContent = at !== v.place ? `The whole image is copied there by each client, ${bytes(v.bytes)}, before the VM starts for the first time.${san && san.kind !== 'ceph' ? ' The disk has to exist on the NAS or SAN already, and everything on it is overwritten.' : ''}`
      : 'Copies are ready at once and hold only what differs from the image.';
    rows.via.style.display = thin ? '' : 'none';
    rows.answer.style.display = rows.computer.style.display = v.sysprep ? '' : 'none';
  };
  image.addEventListener('change', sync); place.addEventListener('change', sync);
  if (images.length) sync();
  return {
    els: [field('Root image', image), field('Copies go to', h('div', {}, place, hint)), rows.via, rows.answer, rows.computer], version: ver, image,
    get: () => ({ kind: 'clone', image: image.value, ...(place.value ? { place: place.value } : {}), ...(rows.via.style.display ? {} : { via: via.value }), ...(ver().sysprep ? { answer: answer.value, computer: computer.value.trim() } : {}) }),
  };
}

const command = 'C:\\Windows\\System32\\Sysprep\\sysprep.exe /generalize /oobe /shutdown';

// makeImage asks how to make a root image from a drive of a VM. v is an entry of c.vms, and id that of the drive.
export function makeImage(s, c, v, refresh, id) {
  const lvm = s.pools.length > 0, where = [...places(s), ...(lvm ? [] : [['lvm', 'LVM thin storage: not set up yet']])];
  if (!places(s).length) { toast('Add a storage on the server first, under Storage and devices', true); return; }
  const runs = !!runningVM(c, v.id);
  const agent = runs && [v, ...s.clients.filter(x => x.uuid === v.config.uuid)].find(x => x.windows?.online && !x.windows.linux);
  const image = select('', [['', 'A new root image'], ...s.images.map(x => [x.id, `New version of ${x.name}`])]), name = text('', { maxlength: 60, placeholder: 'Windows 11 Office' });
  const place = select(where[0][0], where);
  if (!lvm) place.options[where.length - 1].disabled = true;
  const how = select(agent ? 'agent' : runs ? 'wait' : 'done', [...(agent ? [['agent', 'Run sysprep now, through the Windows agent']] : []), ...(runs ? [['wait', 'I run sysprep in the VM myself']] : [['done', 'Sysprep has run in it, and the VM is shut down']]), ['none', 'It is not Windows']]);
  const nameRow = field('Name', name), hint = h('div', { class: 'hint' });
  const sync = () => {
    nameRow.style.display = image.value ? 'none' : ''; name.required = !image.value;
    hint.replaceChildren(...({
      agent: ['Windows is prepared, shuts down, and then its disk is copied. This takes several minutes.'],
      wait: ['Open a command prompt as administrator in the VM and run ', h('span', { class: 'mono' }, command), '. When the VM has shut down, its disk is copied.'],
      done: ['This is checked before the disk is copied.'],
      none: [runs ? 'The disk is copied once the VM has shut down. ' : '', 'Every copy is exactly the same, with the same name and the same keys. Change those in each copy yourself.'],
    }[how.value]));
  };
  image.addEventListener('change', sync); how.addEventListener('change', sync); sync();
  const d = modal('Make a root image', form([
    h('p', { class: 'lead' }, `The drive ${v.diskNames[id] || id} of ${v.name} is copied, and VMs on many clients can start from copies of it. Sysprep removes what makes this Windows unique. The VM itself stays, and asks the first questions of Windows again at its next start.`),
    field('Root image', image), nameRow, field('Windows', h('div', {}, how, hint)), field('Keep it on', place, ['A file on a storage works everywhere. Copies in the same place need the least space and are ready at once. For many clients, LVM thin storage on a fast SSD in this server is quicker.', lvm ? null : [' ', h('a', { href: '#server/storage', onclick: () => d.close() }, 'Set up'), ' LVM thin storage first to choose it.']])], async () => {
    await api('POST', '/images', { image: image.value, name: name.value, client: c.id, vm: v.id, disk: id, place: place.value, sysprep: how.value !== 'none', run: how.value === 'agent' });
    d.close(); toast('The progress is on the server, under Deployments, Windows, Root images'); refresh();
  }, 'Make root image', [button('Cancel', () => d.close())]));
  if (!image.value) name.focus();
}

// deployWizard makes a VM profile with a copy of a root image, and starts it on the chosen clients.
function deployWizard(s, x, refresh) {
  if (!readyImages(s).length) { toast('Make a root image first', true); return; }
  const fields = cloneFields(s, { image: x?.id }), v = fields.version();
  const name = text((x || readyImages(s)[0]).name.slice(0, 40), { required: true, maxlength: 40 });
  const cores = number(v.cores || 4, { min: 1, max: 512 }), mem = number(v.memoryMb || 4096, { min: 128, max: 4194304 });
  const pick = targetPicker(s, {}, c => !!c.inventory), start = check('Start the VM on all of them now', true), wake = check('Turn on clients that are off (Wake-on-LAN)', true), gap = number(5, { min: 0, max: 600 });
  const more = check('Every new client gets this VM too, and starts it', false);
  const steps = [
    ['The VM', [...fields.els, field('Name of the VM profile', name, 'The settings are saved as a VM profile. Change the hardware there later.'), field('Processor cores', cores), field('Memory (MB)', mem, 'A client with less gets as much as it can give.')]],
    ['The clients', [pick.el]],
    ['The start', []],
  ];
  const body = h('div'), lead = h('p', { class: 'lead' });
  let at = 0;
  const show = () => {
    const last = at === steps.length - 1, n = pick.clients.length;
    lead.textContent = `Step ${at + 1} of ${steps.length}: ${steps[at][0]}`;
    if (last) {
      steps[at][1] = [h('p', {}, `${n ? count(n, 'client') : 'No client'} ${n === 1 ? 'gets' : 'get'} the VM ${name.value}. From then on, ${n === 1 ? 'it starts' : 'they start'} with this VM. Drives of the clients themselves are not touched.`),
        field('Now', start), field('If off', wake), field('Pause between clients', gap, 'In seconds. Keeps many clients from loading the disk of the server at the same moment.'), field('New clients', more)];
    }
    const f = form([lead, ...steps[at][1]], async () => {
      if (!last) { at++; show(); return; }
      const cfg = { cores: Number(cores.value), memoryMb: Number(mem.value), firmware: fields.version().firmware || 'uefi', localTime: fields.version().localTime, tpm: fields.version().tpm, secureBoot: fields.version().secureBoot, disks: [{ ...fields.get(), bus: fields.version().bus || 'sata' }], nics: [{ adapter: 'boot', model: 'e1000e' }] };
      const { id } = await api('POST', '/profiles', { name: name.value, config: cfg });
      if (more.input.checked) await api('PUT', '/new-clients', { profile: id });
      const ids = pick.clients.map(c => c.id);
      if (ids.length && start.input.checked) await api('POST', '/bulk', { groups: [], clients: ids, action: 'deploy', choice: 'vm:' + id, wake: wake.input.checked, gap: Number(gap.value) });
      else if (ids.length) await api('POST', '/bulk', { groups: [], clients: ids, action: 'boot', choice: 'vm:' + id, every: true, startVm: true });
      d.close(); toast(ids.length ? 'Started. The results are on the Clients page' : 'VM profile saved'); refresh();
    }, last ? 'Deploy' : 'Next', [at ? button('Back', () => { at--; show(); }) : button('Cancel', () => d.close())]);
    body.replaceChildren(f);
  };
  const d = modal('Deploy to clients', body);
  d.classList.add('wide');
  show();
}

const states = { waiting: 'Waits until the VM has shut down', copying: 'Copying', ready: 'Ready', failed: 'Failed' }, dots = { waiting: 'pause', copying: 'pause', ready: 'run', failed: 'err' };
const stateOf = x => h('span', { class: 'st' }, h('span', { class: 'dot ' + dots[x.state] }), states[x.state]);

function progress(s, x) {
  const job = machinesOf(s).map(c => c.copy).find(j => j?.id && j.id === x.job);
  return job && x.state === 'copying' ? meter(job.step || 'Copying', `${Math.floor(job.percent)}%${job.left ? `, ${Math.ceil(job.left / 60)} min left` : ''}`, job.percent / 100) : null;
}

export const imagesPage = {
  open(el, { refresh, swap }) {
    let last = null;
    const call = (method, path, body) => async () => { try { await api(method, path, body); } catch (e) { toast(e.message, true); } refresh(); };
    const ask = (title, message, label, run) => async () => { if (await confirmBox(title, message, label, true)) await run(); };
    const rename = x => () => {
      const name = text(x.name, { required: true, maxlength: 60 });
      const d = modal('Rename the root image', form([field('Name', name)], async () => { await api('PUT', '/images/' + x.id, { name: name.value }); d.close(); refresh(); }, 'Save', [button('Cancel', () => d.close())]));
    };
    const putBack = (x, v) => async () => {
      let l;
      try { l = await api('GET', `/images/${x.id}/${v.n}/backups`); } catch (e) { toast(e.message, true); return; }
      if (!l.length) { toast('There is no backup of it on the storages of this server. Make a schedule for it under Schedules', true); return; }
      const pick = select('0', l.map((b, i) => [String(i), `${b.name}: ${b.file}, ${when(b.made)}`]));
      const place = select(v.place, [...places(last).filter(([id]) => id !== v.place), [v.place, `${placeName(last, v.place)} (as before)`]].reverse());
      const d = modal(`Put back version ${v.n} of ${x.name}`, form([h('p', { class: 'lead' }, 'For a root image whose disk was lost, for example with its drive. It gets the same content again. In the same place, VMs that were made from it work again. A root image that is still there is not changed.'), field('Backup', pick), field('Put it on', place, 'Choose another place only if the old one is lost for good.')], async () => {
        const b = l[Number(pick.value)];
        await api('POST', `/images/${x.id}/${v.n}/put-back`, { storage: b.storage, file: b.file, place: place.value });
        d.close(); toast('Started. The task list at the bottom shows when it is done'); refresh();
      }, 'Put back', [button('Cancel', () => d.close())]));
    };
    return {
      update(s) {
        last = s;
        const vmName = k => machineOf(s, k.client)?.vms.find(v => v.id === k.vm)?.name || s.profiles.find(p => p.id === k.vm)?.name || 'a VM that was deleted';
        const images = s.images.flatMap(x => [...x.versions].reverse().map((v, i) => h('tr', {},
          h('td', {}, i ? null : [h('strong', {}, x.name), ' ', button('Rename', rename(x), 'link')], h('div', { class: 'muted' }, `Version ${v.n}, ${when(v.at)}`)),
          h('td', {}, v.system || (v.state === 'ready' && !v.sysprep ? 'Not Windows' : ''), h('div', { class: 'muted' }, `From ${v.from}`)),
          h('td', {}, placeName(s, v.place), h('div', { class: 'muted' }, [v.bytes && `Disk of ${bytes(v.bytes)}`, v.stored && `${bytes(v.stored)} stored`].filter(Boolean).join(', '))),
          h('td', {}, stateOf(v), progress(s, v), v.error ? h('div', { class: 'fail' }, sentence(v.error)) : null),
          h('td', { class: 'num' }, s.copies.filter(k => k.image === x.id && k.version === v.n).length),
          h('td', {}, h('div', { class: 'actions tight' }, v.state === 'ready' && v === newest(x) ? button('Deploy to clients', () => deployWizard(last, x, refresh), 'primary', { 'data-k': 'dep-' + x.id }) : null, v.state === 'ready' ? button('Put back', putBack(x, v), '', { 'data-k': `back-${x.id}-${v.n}`, title: 'Restore it from a backup when its disk was lost' }) : null,
            v.state === 'copying' ? button('Cancel', call('POST', `/clients/${v.client}/action`, { action: 'cancel' })) : button(v.state === 'waiting' ? 'Cancel' : 'Delete', v.state === 'ready' ? ask('Delete the root image', `Version ${v.n} of ${x.name} is deleted. This can't be undone.`, 'Delete', call('DELETE', `/images/${x.id}/${v.n}`)) : call('DELETE', `/images/${x.id}/${v.n}`), 'danger'))))));
        const copies = s.copies.map(k => {
          const c = machineOf(s, k.client), x = s.images.find(y => y.id === k.image), top = x && newest(x), runs = !!c && !!runningVM(c, k.vm);
          const gone = !c || !c.vms.some(v => v.id === k.vm);
          return h('tr', {}, h('td', {}, c ? h('a', { href: machineLink(c) }, label(c)) : `${k.name} (deleted)`, h('div', { class: 'muted' }, vmName(k))),
            h('td', {}, x ? x.name : 'Deleted', h('div', { class: 'muted' }, `Version ${k.version}${top && top.n > k.version ? `, version ${top.n} is newer` : ''}`)),
            h('td', {}, placeName(s, k.place), h('div', { class: 'muted' }, k.linked ? 'Only the differences' : 'Full copy')), h('td', {}, stateOf(k), progress(s, k)), h('td', { class: 'muted' }, when(k.at)),
            h('td', {}, h('div', { class: 'actions tight' }, button(gone ? 'Delete' : 'Start fresh', ask(gone ? 'Delete the disk' : 'Start fresh', gone ? 'The disk of this VM is deleted with everything on it.' : `Everything that was changed or saved on this disk of ${k.name} is lost. At its next start, the VM gets a new copy of the newest version.`, gone ? 'Delete' : 'Start fresh', call('POST', '/copies/delete', { ids: [k.id] })), 'danger', { disabled: !!runs, title: runs ? 'Shut down the VM first' : null }))));
        });
        const auto = select(s.newClients, [['', 'Nothing: they wait for your choice'], ...s.profiles.map(p => [p.id, `The VM ${p.name}, and starts it`])], { 'aria-label': 'New clients get', onchange: () => call('PUT', '/new-clients', { profile: auto.value })() });
        swap(el, h('p', { class: 'muted', style: 'margin-top:0' }, 'Install Windows in the VM of one client, and make a root image from it. VMs on many clients then start from copies, and each copy saves only what is different. A new version is used for new copies, and the others stay on theirs until you start them fresh. Every copy of Windows needs a license.'),
          panel('Root images', table(['Name', 'System', 'Kept on', 'State', '#Copies', ''], images, 'No root images yet. Open Hypervisor on a client, then Settings and Hardware of its VM, and press Make root image beside the drive.')),
          s.copies.length ? panel('Copies', table(['Client', 'Root image', 'Kept on', 'State', 'Made', ''], copies, '')) : null,
          panel('New clients', h('div', { class: 'in' }, field('A new client gets', auto, 'For replacing many PCs quickly. It counts for every computer that starts from this server for the first time, so leave it off otherwise. Their own drives are not touched.'))));
      },
    };
  },
};
