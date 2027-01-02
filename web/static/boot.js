// What a client boots: the boot menu, Wake-on-LAN and iSCSI storage.
import { h, api, toast, sentence, bytes, speed, when, button, panel, list, table, field, number, select, check, form, modal, confirmBox } from './ui.js';
import { winOnly, windowsPower } from './winagent.js';
import { deployLine, deployPage } from './deploy.js';
import { windowsInstall } from './windows.js';
import { linuxInstall } from './linux.js';
import { displayPanel, desktopChoice, terminalBusy } from './terminals.js';
import { ctRunning, ctNames } from './containers.js';
import { ownMonitor, ownKey } from './ownmonitor.js';

export const bootsLocally = c => c.boot.local;
export const isStorage = c => c.online && c.mode === 'storage';
const own = l => !!l && ['drive:', 'efi:', 'usb'].some(x => l.choice.startsWith(x));
const connected = c => (c.status?.san?.targets || []).reduce((n, t) => n + t.computers.length, 0);
const up = c => c.online || winOnly(c); // it can be restarted from here
const vmOn = c => c.online && c.mode === 'hypervisor' && (c.status?.vms?.length ? c.status.vms : [c.status?.vm]).some(v => v && v.state !== 'stopped');

// bootState describes a client that runs something other than the hypervisor.
export function bootState(c) {
  if (isStorage(c)) { const n = connected(c); return n ? `iSCSI storage, ${n} connected` : 'iSCSI storage'; }
  const l = c.boot.last;
  if (up(c) || !own(l) || l.failed) return null;
  return 'Started its own system';
}

export const wakeButton = (c, refresh, cls = '') => button('Turn on', async () => {
  try { await api('POST', `/clients/${c.id}/wake`); toast('Wake-on-LAN sent. The client appears here when it has started'); } catch (e) { toast(e.message, true); }
  refresh();
}, cls, { 'data-k': 'wake', title: 'Sends a Wake-on-LAN signal' });

async function restart(c, refresh) {
  if (winOnly(c)) return windowsPower(c, true, refresh);
  const why = terminalBusy(c) ? `Somebody uses a remote terminal on this client. It is disconnected, but programs on the other computer keep running.${vmOn(c) ? ' A VM runs on this client too. Restarting is like pulling its power plug.' : ''}`
    : vmOn(c) ? 'The VM on this client is still running. Restarting is like pulling its power plug.'
    : connected(c) ? 'Other computers still use this client\'s drives over iSCSI. They lose them, and data they have not written yet is lost.' : ctRunning(c).length ? `Containers are still running and will be shut down: ${ctNames(c)}.` : '';
  if (why && !await confirmBox('Restart the client', why, 'Restart client', true)) return;
  try { await api('POST', `/clients/${c.id}/action`, { action: 'reboot', force: !!why }); toast('The client restarts'); } catch (e) { toast(e.message, true); }
  refresh();
}

// waiting is the backup or restore that a PC with Windows restarts for.
export const waiting = c => [c.backup, c.restore].find(j => j?.state === 'waiting');

export function bootNotes(c, refresh) {
  const b = c.boot, out = [], w = waiting(c);
  if (w) return [h('div', { class: 'note' }, h('span', {}, `This PC restarts into the hypervisor for a ${w.kind}.${b.returning ? ` After that it goes back to ${b.back}.` : ''}`), button('Show', () => { location.hash = `client/${c.id}/hardware`; }))];
  if (c.online && b.fallback) out.push(h('div', { class: 'note bad' }, h('span', {}, `Nothing could be started from ${b.last?.failed ? b.last.name : 'the chosen drive'}, so the QEMU hypervisor started instead. Check the boot menu, or restart the client to try again.`), button('Boot menu', () => { location.hash = `client/${c.id}/boot`; })));
  if (c.online && b.stays) out.push(h('div', { class: 'note warn' }, h('span', {}, `This client stays in the hypervisor, because a restore was not finished and its drive may not start. Restore again. After that it goes back to ${b.back}.`), button('Show', () => { location.hash = `client/${c.id}/hardware`; })));
  else if (b.hasNext) out.push(h('div', { class: 'note' }, h('span', {}, `Next start only: ${b.next}. After that: ${b.name}.`), up(c) ? button('Restart now', () => restart(c, refresh), 'primary') : null));
  else if (c.online && b.once && !b.returning) out.push(h('div', { class: 'note' }, h('span', {}, `This was chosen for one start. The next start is ${b.name} again.`)));
  return out;
}

export const bootFacts = c => [['Boots', c.boot.name], c.boot.hasNext && ['Next start only', c.boot.next],
  own(c.boot.last) && ['Last own system started', `${c.boot.last.name}, ${when(c.boot.last.at)}${c.boot.last.failed ? ' (failed)' : ''}`]];

// ---- boot menu ----

// mainDrive is what a command for many clients means by "its own system".
function mainDrive(c, refresh) {
  const l = c.boot.choices.filter(x => /^(drive|efi):/.test(x.id)), pick = select(c.boot.mainDrive, [['', 'Automatic'], ...l.map(x => [x.id, x.name])]);
  const d = modal('Main local drive', form([h('p', { style: 'margin-top:0' }, 'A command for many clients, such as "restart and boot your own system", starts this one. Automatic takes the drive that the client starts anyway, or the only one with a system.'), field('Drive', pick)], async () => {
    await api('PATCH', '/clients/' + c.id, { mainDrive: pick.value });
    d.close(); toast('Main local drive saved'); refresh();
  }, 'Save', [button('Cancel', () => d.close())]));
}

// localMenu is the setting for the menu that the client shows on its own monitor.
function localMenu(c, refresh) {
  const on = check('Show a menu on the client\'s own monitor', c.menu.on), secs = number(c.menu.seconds || 15, { min: 3, max: 600, style: 'max-width:110px' });
  const late = check('Only after F12 was pressed there, so that nobody sees it by chance', c.menu.afterF12);
  const f = form([on, late, field('Countdown in seconds', secs, 'Then the usual VM or remote terminal starts, unless somebody at the client has pressed a key.'),
    h('p', { class: 'muted' }, 'When the client starts the QEMU hypervisor, whoever sits there can choose one of its VMs that has a drive, a container, a remote terminal, its own system, a restart or turning it off. The menu comes back when the VM or the remote terminal has ended, and Ctrl+Alt+F12 shows it meanwhile. With the menu on, the countdown starts the VM in place of Start with the PC.')], async () => {
    await api('PUT', `/clients/${c.id}/menu`, { on: on.input.checked, afterF12: late.input.checked, seconds: Number(secs.value) });
    delete f.dataset.dirty; toast('Menu saved'); refresh();
  }, 'Save');
  f.addEventListener('input', () => { f.dataset.dirty = 1; });
  return panel('Menu on the client\'s own monitor', h('div', { class: 'in' }, f));
}

export const bootMenu = {
  open(el, { refresh, swap }) {
    const top = h('div'), box = h('div'), local = h('div'), monitor = h('div'), display = h('div');
    let desk = null, shown = '', menuShown = '', ownShown = '', displayShown = '', latest = null, state = null;
    el.append(top, box, local, monitor, display);
    return {
      update(s, c) {
        latest = c; state = s;
        const b = c.boot, choices = b.choices.filter(x => !x.id.startsWith('rdp:'));
        desk?.fill(s);
        const mk = JSON.stringify(c.menu);
        if (c.inventory && mk !== menuShown && !(menuShown && local.querySelector('form')?.dataset.dirty)) { menuShown = mk; local.replaceChildren(localMenu(c, refresh)); }
        const ok = ownKey(c);
        if (c.inventory && ok !== ownShown && !(ownShown && monitor.querySelector('form')?.dataset.dirty)) { ownShown = ok; monitor.replaceChildren(ownMonitor(c, refresh)); }
        const dk = c.desktops.length ? JSON.stringify(c.display) : '';
        if (dk !== displayShown && !(dk && displayShown && display.querySelector('form')?.dataset.dirty)) { displayShown = dk; display.replaceChildren(...(dk ? [displayPanel(c, refresh)] : [])); }
        swap(top, bootNotes(c, refresh), panel('Now', h('div', { class: 'in' }, list([deployLine(c) && ['Deployment', h('div', {}, deployLine(c), button('Show', () => { location.hash = deployPage(c); }, '', { 'data-k': 'deploy' }))], ['Every start', b.name], ['Next start only', b.hasNext ? h('span', {}, b.next, ' ', button('Remove', async () => {
          try { await api('DELETE', `/clients/${c.id}/boot/next`); } catch (e) { toast(e.message, true); }
          refresh();
        }, '', { 'data-k': 'unset' })) : 'Not set'], ...bootFacts(c).slice(2),
        ['Main local drive', h('span', {}, b.main || h('span', { class: 'muted' }, `Not known: ${b.mainError}`), b.mainDrive ? '' : b.main ? h('span', { class: 'muted' }, ' (found automatically)') : null, ' ',
          button('Change', () => mainDrive(c, refresh), '', { 'data-k': 'main' }))],
        ['Boot file', h('div', { class: 'mono' }, c.bootFiles.map(f => h('div', {}, 'tftp://' + s.serverIp + '/clients/' + f)))]])),
        up(c) ? button('Restart client', () => restart(c, refresh), '', { 'data-k': 'restart' }) : wakeButton(c, refresh)));
        const key = JSON.stringify([choices, c.orchestration, c.vms.map(v => [v.name, v.config.autoStart]), !!c.san, up(c), !!c.inventory, c.deploy?.id, c.deploy?.stage]);
        if (key === shown || (shown && box.querySelector('form')?.dataset.dirty)) return;
        shown = key;
        if (!c.inventory) return box.replaceChildren(h('div', { class: 'note' }, 'The boot menu becomes available after the client\'s first start.'));
        if (['waiting', 'installing'].includes(c.deploy?.stage)) return box.replaceChildren(h('div', { class: 'note' }, h('span', {}, 'An installation is under way, so the boot choice can\'t be changed now. Cancel the installation first if you want another one.')));
        const radio = (name, value, label, hint, on) => h('label', { class: 'check' }, h('input', { type: 'radio', name, value, checked: on }), h('span', {}, label, hint ? h('div', { class: 'hint' }, hint) : null));
        // The hypervisor line says which VMs then start.
        const starts = c.vms.filter(v => v.config.autoStart).map(v => v.name), about = x => x.id === 'qemu-hypervisor' ? `${x.hint ? x.hint + ' ' : ''}${starts.length ? `${starts.join(', ')} ${starts.length > 1 ? 'start' : 'starts'} with it.` : 'No VM starts with it. Turn on Start with the PC in the Options of a VM.'}` : x.hint;
        const row = x => { const r = radio('choice', x.id, x.name, about(x), x.id === c.orchestration); return x.id === 'iscsi-storage' ? h('div', { class: 'beside' }, r, h('div', { class: 'actions tight' }, button('Setup iSCSI', () => iscsiDialog(latest, refresh)), c.san ? button('Show targets', () => { location.hash = `client/${c.id}/boot/iscsi`; }) : null)) : r; };
        desk = desktopChoice(s, c, refresh, radio, () => { const f = box.querySelector('form'); f.dataset.dirty = 1; f.elements.choice.value = 'rdp'; pick(); });
        const groups = [...new Set(choices.map(x => x.group))].map(g => h('fieldset', { class: 'choices' }, h('legend', {}, g),
          choices.filter(x => x.group === g).flatMap(x => x.id === 'iscsi-storage' ? [row(x), desk.node] : [row(x)])));
        // Deployments install a system on a drive. They have a form of their own, below this one.
        const at = choices.findLastIndex(x => x.group === 'Orchestrations'), deploys = h('fieldset', { class: 'choices' }, h('legend', {}, 'Deployments'),
          radio('choice', 'deploy:windows', 'Windows', 'Installs Windows 10, 11 or Server, on the PC itself or in a VM.'), radio('choice', 'deploy:linux', 'Linux', 'Installs Debian 13 CIS Level 1, on the PC itself or in a VM.'));
        groups.splice([...new Set(choices.slice(0, at + 1).map(x => x.group))].indexOf('Orchestrations') + 1, 0, deploys);
        const hours = h('fieldset', { class: 'choices' }, h('legend', {}, 'When'), radio('when', 'every', 'Every start', '', true), radio('when', 'next', 'Next start only', 'The start after that is the usual one again.'));
        let now = false;
        const after = h('p', { class: 'muted' }, 'If a drive can\'t be started, the client starts the hypervisor, so that you can still reach it. The client\'s BIOS must start from the network or the iPXE drive first.'), install = h('div');
        const f = form([groups, hours, after], async () => {
          let choice = f.elements.choice.value;
          const once = f.elements.when.value === 'next', go = now;
          now = false;
          if (choice === 'iscsi-storage' && !latest.san && !await iscsiDialog(latest, refresh, true)) return; // the choice from before stays
          if (choice === 'rdp' && !(choice = await desk.value())) return;
          await api('POST', `/clients/${c.id}/boot`, { choice, once });
          delete f.dataset.dirty; shown = ''; toast(once ? 'Saved for the next start' : 'Boot choice saved');
          if (go) await restart(c, refresh); else refresh();
        }, 'Save', up(c) ? [button('Save and restart client', () => { now = true; f.requestSubmit(); })] : []);
        const pick = () => {
          const what = f.elements.choice.value, on = what.startsWith('deploy:');
          for (const x of [hours, after, ...f.querySelectorAll(':scope > .actions')]) x.hidden = on;
          if (!on) return install.replaceChildren();
          const go = () => { delete f.dataset.dirty; shown = ''; if (location.hash === `#client/${c.id}/boot`) location.hash = `client/${c.id}/boot/${what.slice(7)}`; refresh(); }, lead = h('p', { class: 'lead' }, 'The installation starts at once. When the system is on its drive, the boot setting changes by itself, so that the installation goes on.');
          install.replaceChildren(what === 'deploy:windows' ? windowsInstall(state, latest, go, { lead }) : linuxInstall(state, latest, state.linux.systems[0], go, { lead }));
        };
        f.addEventListener('input', () => { f.dataset.dirty = 1; });
        f.addEventListener('change', e => { if (e.target.name === 'choice') pick(); });
        box.replaceChildren(panel('What to boot', h('div', { class: 'in' }, f)), install);
      },
    };
  },
};

// ---- iSCSI storage ----

const exportable = c => (c.inventory?.disks || []).filter(d => !d.bootDrive);

// iscsiDialog asks which drives the client exports, and how. It resolves to whether that was saved.
// With first, the boot menu opened it because nothing was set up yet.
function iscsiDialog(c, refresh, first) {
  return new Promise(resolve => {
    let saved = false;
    const san = c.san, live = isStorage(c), drives = exportable(c);
    const inVM = d => c.vms.flatMap(v => v.config.disks).some(x => x.path && (x.path === d.path || d.partitions.some(p => p.path === x.path)));
    const picks = drives.map(d => check(h('span', {}, `${d.model || d.name}, ${bytes(d.sizeBytes)}`, h('div', { class: 'hint' }, [d.name, d.transport === 'usb' ? 'USB drive' : '', d.partitions.length ? `${d.partitions.length} partition${d.partitions.length > 1 ? 's' : ''}` : 'empty', inVM(d) ? 'used by a VM of this client' : ''].filter(Boolean).join(', '))),
      san ? san.drives.includes(d.path) : d.transport !== 'usb', { 'data-d': d.path }));
    const gone = (san?.drives || []).filter(p => !drives.some(d => d.path === p));
    const ro = check('Read only: connected computers can copy data but change nothing', san?.readOnly), auth = check('Ask for a user and password (CHAP)', san ? san.auth : true);
    const shared = check('Let several computers use the same drive at the same time', san?.shared), fresh = check('Make a new password', false);
    const d = modal('Set up iSCSI storage', drives.length ? form([h('p', { class: 'lead' }, 'The client exports these drives to other computers over the network, as a quick SAN.', first ? ' After you save, it is also what the client boots. If you cancel, the boot menu stays as it was.' : ''),
      field('Drives', h('div', {}, picks, gone.length ? h('div', { class: 'hint' }, `Not found now and removed when you save: ${gone.join(', ')}`) : null)),
      field('Access', h('div', {}, ro, auth, san?.auth ? fresh : null, shared, h('div', { class: 'hint' }, 'Two computers damage a drive if they write to it at the same time, unless they use a cluster file system such as VMFS or Hyper-V\'s CSV.')))], async () => {
      const list = picks.filter(p => p.input.checked).map(p => p.input.dataset.d);
      if (!list.length) throw new Error('choose at least one drive');
      const names = list.map(p => drives.find(x => x.path === p));
      const grow = !san || list.some(p => !san.drives.includes(p)) || (san.readOnly && !ro.input.checked), busy = live && connected(c) > 0;
      if ((grow || busy) && !await confirmBox('Export these drives', h('div', {}, busy ? h('p', { style: 'margin-top:0' }, 'Computers are connected now. Their connections end, and data they have not written yet is lost.') : null,
        h('p', { style: 'margin-top:0' }, ro.input.checked ? 'Connected computers can read everything on:' : 'Connected computers can read, change and erase everything on:'), h('ul', {}, names.map(x => h('li', {}, `${x.model || x.name}, ${bytes(x.sizeBytes)}`)))), 'Export', !ro.input.checked || busy)) return;
      await api('PUT', `/clients/${c.id}/san`, { drives: list, readOnly: ro.input.checked, auth: auth.input.checked, shared: shared.input.checked, newPassword: fresh.input.checked, force: busy });
      saved = true; d.close(); toast('iSCSI settings saved'); refresh();
    }, 'Save', [button('Cancel', () => d.close())]) : [h('p', {}, 'No local drive was found on this client.'), h('div', { class: 'actions' }, button('Close', () => d.close()))]);
    d.addEventListener('close', () => resolve(saved));
  });
}

// sanTab shows the exported drives and who uses them.
export const sanTab = {
  open(el, { refresh, swap }) {
    let latest = null;
    return {
      update(_, c) {
        latest = c;
        const live = isStorage(c), san = c.san, st = c.status?.san;
        const setup = button('Setup iSCSI', () => iscsiDialog(latest, refresh), san ? '' : 'primary', { 'data-k': 'setup' }), menu = button('Boot menu', () => { location.hash = `client/${latest.id}/boot`; }, '', { 'data-k': 'menu' });
        const state = t => {
          const x = live && st?.targets.find(y => y.iqn === t.iqn);
          if (!x) return ['Not exported now'];
          if (x.error) return [h('span', { class: 'fail' }, sentence(x.error))];
          return [x.computers.length ? x.computers.map(n => h('div', { class: 'mono' }, n)) : 'Waiting for a connection', speed(x.readPs), speed(x.writePs)];
        };
        swap(el, !san ? h('div', { class: 'note' }, h('span', {}, 'This client can export its drives to other computers over the network, as a quick SAN. Set it up, then choose iSCSI storage in the boot menu.'), menu, setup)
          : [live ? null : h('div', { class: 'note' }, h('span', {}, c.orchestration === 'iscsi-storage' ? 'The drives are exported from the next start on.' : 'The settings are saved. The export starts when this client boots iSCSI storage.'), menu),
            panel('Targets', [h('div', { class: 'in' }, list([['Address', live ? h('span', { class: 'mono' }, `${c.ip}:3260`) : 'Known when the export runs'],
              san.auth ? ['User (CHAP)', h('span', { class: 'mono' }, san.user)] : ['Sign-in', 'None: every computer on this network can connect'], san.auth && ['Password', h('span', { class: 'mono' }, san.password)],
              ['Access', san.readOnly ? 'Read only' : 'Read and write'], live && ['Connected from', st?.peers.length ? st.peers.join(', ') : 'Nobody']])),
              table(['Drive', 'Target name', 'Connected computers', '#Reading', '#Writing'], c.sanTargets.map(t => h('tr', {}, h('td', {}, t.name), h('td', { class: 'mono' }, t.iqn), state(t).map((x, i) => h('td', { class: i ? 'num' : '' }, x)))), '')], setup)]);
      },
    };
  },
};
