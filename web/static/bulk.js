// One command for many clients: choosing it, its summary, and the results.
import { h, api, toast, sentence, when, button, panel, table, field, number, select, check, form, modal } from './ui.js';
import { label, count } from './groups.js';

const actions = [['boot', 'Choose what they boot'], ['restart', 'Restart'], ['poweroff', 'Shut down'], ['wake', 'Turn on (Wake-on-LAN)'], ['vm-start', 'Start VM'], ['deploy', 'Deploy a VM profile'], ['vm-shutdown', 'Shut down VM'], ['vm-stop', 'Stop VM, like pulling the plug'], ['ct-start', 'Start container'], ['ct-stop', 'Stop container']];
const risky = { 'vm-stop': true, poweroff: true, restart: true };
// What every client can have. Single drives differ from client to client.
const bootChoices = s => [['local', 'Its own system, from its main local drive'], ['qemu-hypervisor', 'QEMU hypervisor'],
  ...(s.profiles || []).map(p => ['vm:' + p.id, `VM profile ${p.name}`]), ...(s.ctProfiles || []).map(p => ['ct:' + p.id, `Container profile ${p.name}`]), ...(s.desktops || []).map(d => ['rdp:' + d.id, `Remote terminal ${d.name}, without VMs`]), ['iscsi-storage', 'iSCSI storage (SAN)'], ['usb', 'USB drive'], ['', 'None: only collect the hardware and wait']];

// bulkDialog asks what the chosen clients should do, and shows what that means
// for each of them before anything happens.
export function bulkDialog(s, ids, refresh, action = 'boot') {
  const cts = s.ctProfiles.map(p => ['ct:' + p.id, p.name]);
  const what = select(action, actions.filter(a => cts.length || !a[0].startsWith('ct-'))), ct = select('', cts), choice = select('local', bootChoices(s)), time = select('next', [['next', 'Next start only'], ['every', 'Every start']]);
  const vm = check('Also start the VM each time the client starts', true), restart = check('Restart the clients now', true), wake = check('Turn on clients that are off (Wake-on-LAN)', true);
  const force = check('Stop a VM that does not shut down within 3 minutes', false), gap = number(2, { min: 0, max: 600 });
  const profiles = (s.profiles || []).map(p => ['vm:' + p.id, `VM profile ${p.name}`]), which = select('', [['', 'The usual VM of each client'], ...profiles]);
  const profile = select('', profiles), fresh = check('New copies of its root image. Everything in the old ones is lost', false);
  const rows = { ct: field('Container', ct, 'From a container profile. Clients that don\'t have it yet get it when it starts.'), which: field('VM to start', which, 'A client without the chosen profile gets it. What the client boots stays as it is.'), profile: field('VM profile', profile, 'From then on, the clients start with this VM. Another VM that runs shuts down first.'), fresh: field('Start fresh', fresh), choice: field('Boot', choice), time: field('When', time), vm: field('VM', vm), now: field('Now', restart), off: field('If off', wake), force: field('Running VMs', force, 'Like pulling the plug: unsaved work is lost. Without this, such a client is left alone and you can try again.') };
  const sync = () => {
    const a = what.value, boot = a === 'boot', deploy = a === 'deploy', starts = a === 'restart' || deploy || (boot && restart.input.checked);
    const swap = a === 'vm-start' && which.value;
    const on = { ct: a.startsWith('ct-'), which: a === 'vm-start' && profiles.length, profile: deploy, fresh: deploy && s.profiles.find(p => 'vm:' + p.id === profile.value)?.config.disks.some(x => x.kind === 'clone'), choice: boot, time: boot, vm: boot && /^(qemu-hypervisor$|vm:)/.test(choice.value), now: boot, off: starts, force: starts || swap || a === 'poweroff' || a === 'vm-shutdown' };
    for (const k in rows) rows[k].style.display = on[k] ? '' : 'none';
  };
  for (const x of [what, which, choice, profile, restart.input]) x.addEventListener('change', sync);
  sync();
  const body = () => ({ groups: [], clients: ids, action: what.value, choice: { boot: choice.value, 'vm-start': which.value, deploy: profile.value, 'ct-start': ct.value, 'ct-stop': ct.value }[what.value] || '', fresh: what.value === 'deploy' && rows.fresh.style.display !== 'none' && fresh.input.checked, every: time.value === 'every', startVm: rows.vm.style.display !== 'none' && vm.input.checked,
    restart: restart.input.checked, wake: wake.input.checked, force: rows.force.style.display !== 'none' && force.input.checked, gap: Number(gap.value) });
  const ask = form([field('Command', what), rows.ct, rows.which, rows.profile, rows.fresh, rows.choice, rows.time, rows.vm, rows.now, rows.off, rows.force, field('Pause between clients', gap, 'In seconds. Keeps many clients from loading everything at the same moment.')], async () => {
    const b = body(), plan = await api('POST', '/bulk/plan', b), can = plan.items.filter(i => !i.error), no = plan.items.length - can.length;
    b.clients = can.map(i => i.client);
    const back = button('Back', () => d.querySelector('.in').replaceChildren(ask));
    const go = form([h('p', { style: 'margin-top:0' }, h('b', {}, plan.what), `, on ${count(can.length, 'client')}.`, no ? ` ${no === 1 ? 'One can\'t do it and is' : `${no} can't do it and are`} left out.` : ''),
      h('div', { class: 'planlist' }, table(['Client', 'What happens'], plan.items.map(i => h('tr', {}, h('td', {}, `${i.client} (${i.name})`), h('td', { class: i.error ? 'fail' : '' }, sentence(i.error || i.step)))), ''))], async () => {
      if (!can.length) throw new Error('no chosen client can do this');
      await api('POST', '/bulk', b);
      d.close(); toast('The command was sent. The results are on the Clients page'); refresh();
    }, count(can.length, 'client').replace(/^/, 'Send to '), [back]);
    const send = go.querySelector('button[type=submit]');
    send.disabled = !can.length;
    if (risky[b.action] || b.fresh || b.restart && b.action === 'boot') send.className = 'btn danger';
    d.querySelector('.in').replaceChildren(go);
  }, 'Next', [button('Cancel', () => d.close())]);
  const d = modal(ids.length === 1 ? `Command for ${label(s.clients.find(c => c.id === ids[0]))}` : `Command for ${ids.length} clients`, ask);
  d.classList.add('wide');
}

const names = { waiting: 'Waiting', running: 'Working', passed: 'Done', failed: 'Failed', canceled: 'Canceled' }, dots = { running: 'pause', passed: 'run', failed: 'err' };
const order = ['failed', 'running', 'waiting', 'canceled', 'passed'];

// bulkPanel shows the newest commands until they are put away.
export function bulkPanel(s, refresh) {
  const call = (method, path) => async () => { try { await api(method, path); } catch (e) { toast(e.message, true); } refresh(); };
  return s.bulk.slice(0, 3).map(r => {
    const n = st => r.items.filter(i => i.state === st).length, bad = n('failed') + n('canceled');
    const text = [r.running ? `${n('passed') + bad} of ${r.items.length} done` : `Done on ${n('passed')} of ${count(r.items.length, 'client')}`, n('failed') ? `${n('failed')} failed` : ''].filter(Boolean).join(', ');
    return panel(r.what, [h('div', { class: 'in listbar' }, h('span', { class: n('failed') ? 'fail' : '', role: 'status' }, text), h('span', { class: 'muted' }, when(r.at))),
      h('div', { class: 'planlist' }, table(['Client', 'State', 'Details'], [...r.items].sort((a, b) => order.indexOf(a.state) - order.indexOf(b.state) || a.client - b.client).map(i => h('tr', {},
        h('td', {}, h('a', { href: `#client/${i.client}` }, `${i.client} (${i.name})`)), h('td', {}, h('span', { class: 'st' }, h('span', { class: 'dot ' + (dots[i.state] || '') }), names[i.state])),
        h('td', { class: i.error ? 'fail' : '' }, i.error ? sentence(i.error) : i.step))), ''))],
    !r.running && bad ? button('Retry failed', call('POST', `/bulk/${r.id}/retry`), 'primary', { 'data-k': 'retry' + r.id }) : null,
    button(r.running ? 'Cancel' : 'Close', call('DELETE', `/bulk/${r.id}`), r.running ? 'danger' : '', { 'data-k': 'end' + r.id, title: r.running ? 'Clients that restart already keep doing so' : null }));
  });
}
