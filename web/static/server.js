// The views of the server itself: summary, clients, storage, network, backup.
import { h, api, toast, bytes, pct, duration, when, button, panel, list, table, meter, field, text, number, select, check, form, modal, confirmBox } from './ui.js';
import { windowsPage } from './windows.js';
import { softwarePage } from './winagent.js';
import { glpiPage } from './glpi.js';
import { clientDot, clientState, deleteClient } from './client.js';

const live = draw => ({
  open(el, ctx) { return { update: s => ctx.swap(el, draw(s, ctx)) }; },
});
const nicText = n => `${n.name}, ${n.mac}${n.driver ? `, ${n.driver}` : ''}${n.carrier ? '' : ' (no cable)'}`;

const problem = s => s.applyError ? h('div', { class: 'note bad', role: 'alert' }, h('span', {}, 'The network services have a problem: ' + s.applyError)) : null;

const summary = live(s => {
  const x = s.host, run = s.clients.filter(c => c.status && c.status.vm.state === 'running').length;
  return [problem(s), x.noSave ? h('div', { class: 'note warn', role: 'alert' }, h('span', {}, 'This server started from a medium it can\'t write to, so it forgets all settings at a restart. Write the ISO file to a USB drive to keep them.')) : null, h('div', { class: 'cols' },
    panel('Status', h('div', { class: 'in' },
      meter('Memory', `${bytes(x.memUsed)} of ${bytes(x.memTotal)}`, x.memUsed / x.memTotal),
      meter('Processor load', `${x.load.toFixed(2)} on ${x.threads} threads`, x.load / x.threads),
      x.noSave ? null : meter('Save area on the boot USB', `${bytes(x.saveSize - x.saveFree)} of ${bytes(x.saveSize)}`, (x.saveSize - x.saveFree) / x.saveSize))),
    panel('Overview', h('div', { class: 'in' }, list([
      ['Clients', `${s.clients.length} known, ${s.clients.filter(c => c.online || c.windows?.online).length} connected`], ['Virtual machines', `${run} running`],
      ['Storage', `${s.storages.filter(t => t.live.online).length} of ${s.storages.length} available`], ['Running for', duration(x.uptime)],
      ['Web interface', 'https://' + s.serverIp]]))),
    panel('Machine', h('div', { class: 'in' }, list([
      ['Model', `${x.vendor} ${x.product}`.trim() || 'Unknown'], ['Processor', x.cpu], ['Kernel', x.kernel], ['Version', x.version],
      ['Network adapters', x.nics.map(n => h('div', {}, nicText(n)))]]))))];
});

const clients = live((s, { refresh }) => [panel('Clients', table(['Client', 'State', 'Boots', 'Address', 'Machine', '#Processors', '#Memory', ''], s.clients.map(c =>
  h('tr', { class: 'go', onclick: () => { location.hash = `client/${c.id}/summary`; } },
    h('td', {}, h('a', { href: `#client/${c.id}/summary` }, `${c.id} (${c.name})`)), h('td', {}, h('span', { class: 'st' }, clientDot(c), clientState(c))),
    h('td', {}, c.boot.name), h('td', { class: 'num' }, c.ip), h('td', {}, c.inventory ? `${c.inventory.vendor} ${c.inventory.product}` : ''),
    h('td', { class: 'num' }, c.inventory?.threads ?? ''), h('td', { class: 'num' }, c.inventory ? bytes(c.inventory.memoryBytes) : ''),
    h('td', {}, button('Delete', e => { e.stopPropagation(); deleteClient(c, refresh); }, 'danger')))),
  'No clients yet. Start a machine from the network or from an iPXE drive, and it appears here by itself.'))]);

// ---- storage ----

const kinds = { usb: 'USB drive', nfs: 'NFS share', cifs: 'Windows share' };

async function editStorage(st, refresh) {
  const isNew = !st;
  st = st || { name: '', kind: 'usb', relay: false };
  const drives = await api('GET', '/usb-drives').catch(() => []);
  if (st.fsUuid && !drives.some(d => d.fsUuid === st.fsUuid)) drives.push({ fsUuid: st.fsUuid, label: 'Current drive', model: 'not plugged in', size: 0, fsType: '' });
  const name = text(st.name, { required: true, maxlength: 60 });
  const kind = select(st.kind, Object.entries(kinds), { disabled: !isNew });
  const drive = drives.length ? select(st.fsUuid, drives.map(d => [d.fsUuid, `${d.label || d.device}, ${d.model || 'drive'}, ${bytes(d.size)} ${d.fsType}${d.usb ? '' : ' (internal)'}`]))
    : h('div', { class: 'muted' }, 'No drive found. Plug a USB drive into the server and open this dialog again.');
  const server = text(st.server, { placeholder: '10.77.0.5' }), share = text(st.share);
  const user = text(st.user), pass = h('input', { type: 'password', autocomplete: 'new-password', placeholder: st.hasPassword ? 'Unchanged' : '' }), domain = text(st.domain);
  const vers = select(st.smbVersion || '', [['', 'Automatic'], ['3.1.1', 'SMB 3.1.1'], ['3.0', 'SMB 3.0'], ['2.1', 'SMB 2.1'], ['2.0', 'SMB 2.0'], ['1.0', 'SMB 1.0 (old devices)']]);
  const relay = check('Relay through this server', st.relay);
  const shareRow = field('Share', share);
  const rows = { drive: field('Drive', drive, 'It is only read, except while a client writes a backup to it.'), server: field('Server', server), share: shareRow, user: field('User', user, 'Leave empty for guest access.'), pass: field('Password', pass), domain: field('Domain', domain), vers: field('Protocol', vers) };
  const relayRow = field('Access', h('div', {}, relay, h('div', { class: 'hint' }, 'Use this when clients can\'t reach the share themselves, for example a NAS on another network that only this server is connected to.')));
  const sync = () => {
    const k = kind.value;
    rows.drive.hidden = k !== 'usb'; rows.server.hidden = rows.share.hidden = k === 'usb'; relayRow.hidden = k === 'usb';
    for (const n of ['user', 'pass', 'domain', 'vers']) rows[n].hidden = k !== 'cifs';
    for (const r of [...Object.values(rows), relayRow]) r.style.display = r.hidden ? 'none' : '';
    share.placeholder = k === 'nfs' ? '/volume1/iso' : 'iso';
  };
  kind.addEventListener('change', sync); sync();
  const d = modal(isNew ? 'Add storage' : 'Edit storage', form(
    [field('Name', name), field('Type', kind), ...Object.values(rows), relayRow], async () => {
      const k = kind.value, body = { name: name.value, kind: k, relay: k !== 'usb' && relay.input.checked };
      if (k === 'usb') body.fsUuid = drive.value || ''; else Object.assign(body, { server: server.value.trim(), share: share.value.trim() });
      if (k === 'cifs') Object.assign(body, { user: user.value, password: pass.value, domain: domain.value, smbVersion: vers.value });
      await api(isNew ? 'POST' : 'PUT', '/storages' + (isNew ? '' : '/' + st.id), body);
      d.close(); toast('Storage saved'); refresh();
    }, isNew ? 'Add storage' : 'Save', [button('Cancel', () => d.close())]));
}

const storage = live((s, { refresh }) => [
  panel('Storage for ISO files and backups', table(['Name', 'Type', 'Location', 'State', 'Clients read it', '#ISOs', ''], s.storages.map(t => h('tr', {},
    h('td', {}, t.name), h('td', {}, kinds[t.kind]), h('td', {}, t.kind === 'usb' ? `${bytes(t.live.free)} free of ${bytes(t.live.total)}` : t.kind === 'nfs' ? `${t.server}:${t.share}` : `\\\\${t.server}\\${t.share.replaceAll('/', '\\')}`),
    h('td', {}, h('span', { class: 'st' }, h('span', { class: 'dot ' + (t.live.online ? 'run' : 'err') }), t.live.online ? 'Available' : t.live.error || 'Checking')),
    h('td', {}, t.live.viaServer ? 'Relayed by this server' : t.kind === 'usb' ? 'NFS from this server' : 'Directly'), h('td', { class: 'num' }, t.live.isos.length),
    h('td', {}, h('div', { class: 'actions', style: 'margin:0' }, button('Edit', () => editStorage(t, refresh)), button('Remove', async () => {
      if (!await confirmBox('Remove storage', `"${t.name}" is removed from this list. The files on it are not touched.`, 'Remove', true)) return;
      try { await api('DELETE', '/storages/' + t.id); refresh(); } catch (e) { toast(e.message, true); }
    }, 'danger'))))), 'No storage yet. Plug a USB drive into the server, or add a NAS or Windows share.'),
    button('Look for new files', async () => { await api('POST', '/storages/rescan'); toast('Checking all storages'); }), button('Add storage', () => editStorage(null, refresh), 'primary')),
  panel('ISO files', table(['File', 'Storage', '#Size'], s.storages.flatMap(t => t.live.isos.map(i => h('tr', {}, h('td', {}, i.path), h('td', {}, t.name), h('td', { class: 'num' }, bytes(i.size))))), 'No ISO files found.'))]);

// ---- network ----

const words = v => v.split(/[\s,]+/).filter(Boolean);

const network = {
  open(el, { refresh }) {
    let shown = '';
    return {
      update(s) {
        const key = JSON.stringify([s.settings, s.host.nics.map(n => [n.mac, n.carrier])]);
        if (key === shown || (shown && el.querySelector('form')?.dataset.dirty)) return;
        shown = key;
        const c = s.settings, u = c.uplink;
        const nics = s.host.nics.map(n => [n.mac, nicText(n)]);
        if (!nics.some(n => n[0] === c.interface)) nics.unshift([c.interface, `Missing: ${c.interface}`]);
        const f = {
          iface: select(c.interface, nics), address: text(c.address), a: text(c.dhcpStart), b: text(c.dhcpEnd), lease: number(Math.round(c.leaseSeconds / 60), { min: 2 }),
          domain: text(c.domain), router: text(c.router, { placeholder: 'None: clients have no internet' }), dns: text(c.upstreamDns.join(', '), { placeholder: 'The router, when one is set' }),
          up: select(u.interface, [['', 'Not used'], ...nics]), mode: select(u.mode || 'dhcp', [['dhcp', 'Automatic (DHCP)'], ['static', 'Static address']]),
          upa: text(u.address, { placeholder: '192.168.1.5/24' }), upg: text(u.gateway, { placeholder: '192.168.1.1' }),
        };
        const rows = [field('Mode', f.mode), field('Address', f.upa), field('Gateway', f.upg)];
        const sync = () => rows.forEach((r, i) => { r.style.display = f.up.value && (i === 0 || f.mode.value === 'static') ? '' : 'none'; });
        f.up.addEventListener('change', sync); f.mode.addEventListener('change', sync); sync();
        const frm = form([
          panel('Client network', h('div', { class: 'in' }, field('Adapter', f.iface), field('Server address', f.address, 'Clients that are running must be restarted after you change it.'),
            field('Router', f.router, 'Optional. Clients use it as their gateway to the internet.'))),
          panel('DHCP', h('div', { class: 'in' }, field('First address', f.a), field('Last address', f.b), field('Lease time (minutes)', f.lease))),
          panel('DNS', h('div', { class: 'in' }, field('Domain', f.domain, 'Clients get names in it, for example client-100.' + c.domain + '.'), field('Forward to', f.dns, 'DNS servers for outside names, separated by commas.'))),
          panel('Second adapter', h('div', { class: 'in' }, field('Adapter', f.up, 'Optional. Connects this server to another network, for example the one your NAS is on.'), rows))], async () => {
          const next = {
            interface: f.iface.value, address: f.address.value.trim(), dhcpStart: f.a.value.trim(), dhcpEnd: f.b.value.trim(), leaseSeconds: Math.round(Number(f.lease.value) * 60),
            domain: f.domain.value, router: f.router.value.trim(), upstreamDns: words(f.dns.value), uplink: { interface: f.up.value, mode: f.mode.value, address: f.upa.value.trim(), gateway: f.upg.value.trim() },
          };
          const ip = next.address.split('/')[0];
          if (ip !== s.serverIp && !await confirmBox('Change the server address', `The web interface moves to https://${ip}. Restart running clients afterwards so that they find the server again.`, 'Change address')) return;
          await api('PUT', '/settings', next);
          delete frm.dataset.dirty; toast('Network settings saved'); refresh();
        }, 'Save network settings');
        frm.addEventListener('input', () => { frm.dataset.dirty = 1; });
        el.replaceChildren(frm);
      },
    };
  },
};

// ---- backup and administration ----

const admin = {
  open(el, { refresh }) {
    const file = h('input', { type: 'file', accept: '.json,application/json', 'aria-label': 'Backup file' });
    const seal = h('input', { type: 'password', autocomplete: 'new-password' }), unseal = h('input', { type: 'password', autocomplete: 'off' });
    const cur = h('input', { type: 'password', autocomplete: 'current-password', required: true }), a = h('input', { type: 'password', autocomplete: 'new-password', required: true, minlength: 8 }), b = h('input', { type: 'password', autocomplete: 'new-password', required: true });
    const power = (action, title, label) => async () => {
      if (!await confirmBox(title, 'Virtual machines on the clients keep running, but you can\'t manage them until the server is back. A VM that uses an ISO from this server\'s USB drive waits for it.', label, true)) return;
      try { await api('POST', '/server/' + action); toast(label + ' requested'); } catch (e) { toast(e.message, true); }
    };
    el.replaceChildren(
      panel('Backup', h('div', { class: 'in' }, h('p', { style: 'margin-top:0' }, 'The backup holds all settings, clients, VM hardware and storage. It also contains the passwords of your Windows shares, Windows answer files, GLPI account and network devices, and the keys of your Windows PCs, so keep it somewhere safe.'),
        form([field('Password', seal, 'Optional, at least 8 characters. It encrypts the backup. Without it, saved BitLocker keys are left out.')], async () => {
          if (!seal.value) { h('a', { href: '/api/backup', download: '' }).click(); return; }
          const data = await api('POST', '/backup', { password: seal.value }), url = URL.createObjectURL(new Blob([JSON.stringify(data)], { type: 'application/json' }));
          h('a', { href: url, download: `orchestration-backup-${new Date().toISOString().slice(0, 10)}.json` }).click();
          setTimeout(() => URL.revokeObjectURL(url), 60000); seal.value = '';
        }, 'Download backup'))),
      panel('Restore', h('div', { class: 'in' }, form([field('Backup file', file, 'Replaces everything saved on this server. Your current password stays.'), field('Password', unseal, 'Only for a backup that was made with one.')], async () => {
        if (!file.files[0]) throw new Error('choose a backup file first');
        if (!await confirmBox('Restore this backup', 'All clients, settings and storage on this server are replaced by the ones in the backup.', 'Restore', true)) return;
        await api('POST', '/restore', unseal.value ? { password: unseal.value, backup: await file.files[0].text().then(JSON.parse).catch(() => { throw new Error('this is not a backup file'); }) } : file.files[0]);
        file.value = unseal.value = ''; toast('Backup restored'); refresh();
      }, 'Restore backup'))),
      panel('Administrator password', h('div', { class: 'in' }, form([field('Current password', cur), field('New password', a, 'At least 8 characters.'), field('New password again', b)], async () => {
        if (a.value !== b.value) throw new Error('the two new passwords are different');
        await api('POST', '/password', { current: cur.value, new: a.value });
        toast('Password changed. Please sign in again'); refresh();
      }, 'Change password'))),
      panel('Power', h('div', { class: 'in actions', style: 'margin:0' }, button('Restart server', power('reboot', 'Restart the server', 'Restart server')), button('Shut down server', power('poweroff', 'Shut down the server', 'Shut down server'), 'danger'))));
    return {};
  },
};

export const serverTabs = [
  { id: 'summary', name: 'Summary', ...summary }, { id: 'clients', name: 'Clients', ...clients }, { id: 'storage', name: 'Storage', ...storage }, { id: 'windows', name: 'Windows', ...windowsPage }, { id: 'software', name: 'Software', ...softwarePage }, { id: 'glpi', name: 'GLPI', ...glpiPage },
  { id: 'network', name: 'Network', ...network }, { id: 'admin', name: 'Administration', ...admin },
];
