// The views of the server itself: its menu, network and administration.
import { sensorsPage, roomsPage } from './sensors.js';
import { h, api, toast, button, panel, table, field, text, number, select, form, confirmBox } from './ui.js';
import { windowsPage, windowsServerPage } from './windows.js';
import { serverTemplatesPage } from './srvtemplates.js';
import { softwarePage, windowsPCsPage } from './winagent.js';
import { linuxPCsPage, linuxSystemPage, linuxSoftwarePage } from './linux.js';
import { glpiPage } from './glpi.js';
import { storagePage } from './storage.js';
import { profilesPage } from './vms.js';
import { desktopsPage } from './terminals.js';
import { containersPage } from './containers.js';
import { usbPage } from './usb.js';
import { imagesPage } from './images.js';
import { notifyPage, waysPage } from './notify.js';
import { printerPage } from './paper.js';
import { schedulePage } from './schedule.js';
import { virusPage } from './virus.js';
import { serverHealth } from './health.js';
import { clientsPage } from './clients.js';
import { hostSummary, hostHardware } from './host.js';
import { hypervisorPage, newVMPage } from './hypervisor.js';
import { updatePanel, screenPanel } from './system.js';
import { lampsPage } from './topbar.js';
import { vlanPanel } from './security.js';
import { servicesPage } from './services.js';
import { serverPower } from './power.js';
import { taskHistory } from './tasks.js';
import { directoryPage } from './directory.js';
import { downloadBackup } from './saving.js';
import { subnetsPanel } from './subnets.js';
import { powerPage } from './ups.js';
import { readingsPage } from './readings.js';
import { timelinePage, incidentsPage } from './timeline.js';
import { maintenancePage } from './maintain.js';
import { reachState, checkButton, leasesWindow } from './reach.js';

const nicText = n => `${n.name}, ${n.mac}${n.driver ? `, ${n.driver}` : ''}${n.carrier ? '' : ' (no cable)'}`;

// ---- network ----

const words = v => v.split(/[\s,]+/).filter(Boolean);

const ipNumber = a => a.split('.').reduce((n, x) => n * 256 + Number(x), 0);
// Whether an address is in the network of another one, written as 10.77.0.1/24.
const inNetwork = (cidr, ip) => {
  const [a, bits] = cidr.split('/'), size = 2 ** (32 - Number(bits));
  return Math.floor(ipNumber(a) / size) === Math.floor(ipNumber(ip) / size);
};

// domainsPanel lists the Windows domains that our DNS server asks others about.
function domainsPanel(s, refresh) {
  const d = text('', { required: true, placeholder: 'ad.example.com' }), a = text('', { required: true, placeholder: '10.77.0.5' });
  const where = x => x.client ? s.clients.find(c => c.id === x.client)?.name || 'A client' : 'Entered by hand';
  return panel('Windows domains', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'This server sends DNS questions about these domains to their own DNS server, so that every client finds the domain. Domain controllers that you install from here are added by themselves.'),
    s.domains?.length ? table(['Domain', 'DNS server', 'Added by', ''], s.domains.map(x => h('tr', {}, h('td', {}, x.domain), h('td', { class: 'num' }, x.address), h('td', {}, where(x)), h('td', {}, button('Remove', async () => {
      if (!await confirmBox(`Remove ${x.domain}`, `Clients here then no longer find the domain through ${x.address}.`, 'Remove', true)) return;
      try { await api('DELETE', `/windows/domains/${encodeURIComponent(x.domain)}/${x.address}`); refresh(); } catch (e) { toast(e.message, true); }
    }, 'danger'))))) : null,
    form([field('Domain', d), field('DNS server', a, 'Usually a domain controller.')], async () => { await api('POST', '/windows/domains', { domain: d.value, address: a.value }); toast('Domain added'); refresh(); }, 'Add domain')));
}

const network = {
  open(el, { refresh, swap }) {
    let shown = '', known = '', others = '', last = null;
    const internet = h('div'), servers = h('div'), dns = h('div');
    // They belong to the saved settings, also while others are being entered.
    const showReach = s => {
      swap(internet, reachState(s.reach.internet));
      swap(servers, !s.reach.servers.length ? 'None' : s.reach.servers.map(x => h('div', { class: 'reach' }, h('span', { class: 'mono' }, x.address), reachState(x))));
      swap(dns, reachState(s.reach.dns));
    };
    const main = h('div'), more = h('div', { style: 'margin-top:16px' }), vlans = h('div'), subnets = h('div', { style: 'margin-top:16px' });
    el.append(main, subnets, more, vlans);
    return {
      update(s) {
        last = s;
        showReach(s);
        swap(vlans, vlanPanel(s, refresh));
        const nets = JSON.stringify([s.settings.subnets, s.settings.router, s.serverIp, s.clients.map(c => c.ip)]);
        if (nets !== others) { others = nets; subnets.replaceChildren(subnetsPanel(s, refresh)); }
        const dom = JSON.stringify(s.domains);
        if (dom !== known) { known = dom; more.replaceChildren(domainsPanel(s, refresh)); }
        const key = JSON.stringify([s.settings, s.host.nics.map(n => [n.mac, n.carrier])]);
        if (key === shown || (shown && main.querySelector('form')?.dataset.dirty)) return;
        shown = key;
        const c = s.settings, u = c.uplink;
        const nics = s.host.nics.map(n => [n.mac, nicText(n)]);
        if (!nics.some(n => n[0] === c.interface)) nics.unshift([c.interface, `Missing: ${c.interface}`]);
        const f = {
          iface: select(c.interface, nics), address: text(c.address), a: text(c.dhcpStart), b: text(c.dhcpEnd), lease: number(Math.round(c.leaseSeconds / 60), { min: 2 }), dns2: text(c.dnsSecondary, { placeholder: 'None' }),
          domain: text(c.domain), router: text(c.router, { placeholder: 'None: clients have no internet' }), dns: text(c.upstreamDns.join(', '), { placeholder: 'The router, when one is set' }),
          up: select(u.interface, [['', 'Not used'], ...nics]), mode: select(u.mode || 'dhcp', [['dhcp', 'Automatic (DHCP)'], ['static', 'Static address']]),
          upa: text(u.address, { placeholder: '192.168.1.5/24' }), upg: text(u.gateway, { placeholder: '192.168.1.1' }),
        };
        const rows = [field('Mode', f.mode), field('Address', f.upa), field('Gateway', f.upg)];
        const sync = () => rows.forEach((r, i) => { r.style.display = f.up.value && (i === 0 || f.mode.value === 'static') ? '' : 'none'; });
        f.up.addEventListener('change', sync); f.mode.addEventListener('change', sync); sync();
        // What the two DNS fields mean with the other fields as they are now.
        const own = h('div', { class: 'plain num' }), far = h('div', { class: 'note warn', hidden: true }, h('span', {}, 'The secondary DNS server is outside the client network, and no router is set. Clients can\'t reach it until you enter a router above.'));
        const dnsHints = () => {
          own.textContent = f.address.value.trim().split('/')[0];
          far.hidden = !f.dns2.value.trim() || !!f.router.value.trim() || inNetwork(f.address.value.trim(), f.dns2.value.trim());
          far.style.display = far.hidden ? 'none' : '';
        };
        for (const i of [f.address, f.router, f.dns2]) i.addEventListener('input', dnsHints);
        dnsHints();
        const frm = form([
          panel('Client network', h('div', { class: 'in' }, field('Adapter', f.iface), field('Server address', f.address, 'Clients that are running must be restarted after you change it.'),
            field('Router', f.router, 'Optional. Clients use it as their gateway to the internet.'), field('Internet', internet, 'Checked through the router, right after you save and then every minute.')), checkButton(refresh)),
          panel('DHCP', h('div', { class: 'in' }, field('First address', f.a), field('Last address', f.b), field('Lease time (minutes)', f.lease),
            field('DNS Primary', own, 'This server. It follows the server address above.'), field('DNS Server Secondary', f.dns2, 'Optional. Clients that are running get it when they renew their address or restart. It doesn\'t know the names of your clients.'), far), button('Show leases', () => leasesWindow(() => last))),
          panel('DNS', h('div', { class: 'in' }, field('Domain', f.domain, 'Clients get names in it, for example client-100.' + c.domain + '.'), field('Forward to', f.dns, 'DNS servers for outside names, separated by commas.'), field('State of these servers', servers), field('DNS for clients', dns, 'Asked at this server, the way a client does.')), checkButton(refresh)),
          panel('Second adapter', h('div', { class: 'in' }, field('Adapter', f.up, 'Optional. Connects this server to another network, for example the one your NAS is on.'), rows))], async () => {
          const next = {
            interface: f.iface.value, address: f.address.value.trim(), dhcpStart: f.a.value.trim(), dhcpEnd: f.b.value.trim(), leaseSeconds: Math.round(Number(f.lease.value) * 60), dnsSecondary: f.dns2.value.trim(),
            domain: f.domain.value, router: f.router.value.trim(), upstreamDns: words(f.dns.value), uplink: { interface: f.up.value, mode: f.mode.value, address: f.upa.value.trim(), gateway: f.upg.value.trim() },
          };
          const ip = next.address.split('/')[0];
          if (ip !== s.serverIp && !await confirmBox('Change the server address', `The web interface moves to https://${ip}. Restart running clients afterwards so that they find the server again.`, 'Change address')) return;
          await api('PUT', '/settings', next);
          delete frm.dataset.dirty; toast('Network settings saved'); refresh();
        }, 'Save network settings');
        frm.addEventListener('input', () => { frm.dataset.dirty = 1; });
        main.replaceChildren(frm);
      },
    };
  },
};

// ---- backup and administration ----

const admin = {
  open(el, { refresh, swap }) {
    const version = h('div');
    const file = h('input', { type: 'file', accept: '.json,application/json', 'aria-label': 'Backup file' });
    const seal = h('input', { type: 'password', autocomplete: 'new-password' }), unseal = h('input', { type: 'password', autocomplete: 'off' });
    const cur = h('input', { type: 'password', autocomplete: 'current-password', required: true }), a = h('input', { type: 'password', autocomplete: 'new-password', required: true, minlength: 8 }), b = h('input', { type: 'password', autocomplete: 'new-password', required: true });
    let state = null;
    el.replaceChildren(version,
      panel('Backup', h('div', { class: 'in' }, h('p', { style: 'margin-top:0' }, 'The backup holds all settings, clients, VM hardware and storage. It also contains the passwords of your Windows shares, Windows answer files, GLPI account, mail account and network devices, and the keys of your Windows PCs, so keep it somewhere safe.'),
        form([field('Password', seal, 'Optional, at least 8 characters. It encrypts the backup. Without it, saved BitLocker keys, the passwords of remote terminals, the saved logins of the server services and the numbers of badges are left out.')], async () => {
          await downloadBackup(seal.value); seal.value = '';
        }, 'Download backup'))),
      panel('Restore', h('div', { class: 'in' }, form([field('Backup file', file, 'Replaces everything saved on this server. Your current password stays.'), field('Password', unseal, 'Only for a backup that was made with one.')], async () => {
        if (!file.files[0]) throw new Error('choose a backup file first');
        if (!await confirmBox('Restore this backup', 'All clients, settings and storage on this server are replaced by the ones in the backup.', 'Restore', true)) return;
        await api('POST', '/restore', unseal.value ? { password: unseal.value, backup: await file.files[0].text().then(JSON.parse).catch(() => { throw new Error('this is not a backup file'); }) } : file.files[0]);
        file.value = unseal.value = ''; toast('Backup restored'); refresh();
      }, 'Restore backup'))),
      panel('Administrator password', h('div', { class: 'in' }, h('p', { class: 'hint' }, 'The password of the first administrator. With LDAP, it belongs to the box "Local login".'), form([field('Current password', cur), field('New password', a, 'At least 8 characters.'), field('New password again', b)], async () => {
        if (a.value !== b.value) throw new Error('the two new passwords are different');
        await api('POST', '/password', { current: cur.value, new: a.value });
        toast('Password changed. Please sign in again'); refresh();
      }, 'Change password'))),
      panel('Power', h('div', { class: 'in actions', style: 'margin:0' }, button('Restart server', () => serverPower(state, true)), button('Shut down server', () => serverPower(state, false), 'danger'))));
    return { update(s) { state = s; swap(version, updatePanel(s, refresh), screenPanel(s, refresh)); } };
  },
};

// ---- the menu ----

// The server has these pages in common with a client.
const asClient = page => ({ open(el, ctx) { const p = page.open(el, { ...ctx, id: -1 }); return { ...p, update: s => p.update(s, s.host.own) }; } });

// serverMenu lists the pages of the server. See menu.js for what an entry can have.
export const serverMenu = () => [
  { id: 'summary', name: 'Summary', ...hostSummary },
  { id: 'hardware', name: 'Hardware', ...hostHardware },
  { id: 'clients', name: 'Clients', ...clientsPage },
  { id: 'deployments', name: 'Deployments', kids: [
    { id: 'windows-pcs', name: 'Windows', ...windowsPCsPage, kids: [
      { id: 'windows', name: 'Windows 11', ...windowsPage },
      { id: 'windows-server', name: 'Server', ...windowsServerPage },
      { id: 'server-templates', name: 'Server templates', ...serverTemplatesPage },
      { id: 'software', name: 'Software', ...softwarePage },
      { id: 'images', name: 'Root images', ...imagesPage }] },
    { id: 'linux-pcs', name: 'Linux', ...linuxPCsPage, kids: [
      { id: 'debian', name: 'Debian 13 CIS L1', ...linuxSystemPage },
      { id: 'linux-software', name: 'Software', ...linuxSoftwarePage },
      { id: 'containers', name: 'LXC containers', ...containersPage }] },
    { id: 'services', name: 'Server services', ...servicesPage }] },
  { id: 'vms', name: 'VMs and terminals', kids: [
    { id: 'own-vms', name: 'VMs on this server', ...asClient(hypervisorPage), kids: [{ id: 'own-vms/new', name: 'Deploy new VM', ...asClient(newVMPage) }] },
    { id: 'profiles', name: 'VM profiles', ...profilesPage },
    { id: 'desktops', name: 'Remote terminals', ...desktopsPage }] },
  { id: 'devices', name: 'Storage and devices', kids: [
    { id: 'storage', name: 'Storage', ...storagePage },
    { id: 'usb', name: 'USB and printers', ...usbPage }] },
  { id: 'monitoring', name: 'Monitoring', kids: [
    { id: 'timeline', name: 'Timeline', ...timelinePage },
    { id: 'incidents', name: 'Incident reports', ...incidentsPage },
    { id: 'power', name: 'Power', ...powerPage },
    { id: 'values', name: 'Measured values', ...readingsPage },
    { id: 'sensors', name: 'Sensors', ...sensorsPage },
    { id: 'rooms', name: 'Rooms', ...roomsPage }] },
  { id: 'maintenance', name: 'Maintenance', ...maintenancePage },
  { id: 'protection', name: 'Protection', kids: [
    { id: 'schedules', name: 'Schedules', ...schedulePage },
    { id: 'virus', name: 'Virus scan', ...virusPage },
    { id: 'health', name: 'Health', ...serverHealth }] },
  { id: 'settings', name: 'Settings', kids: [
    { id: 'network', name: 'Network', ...network },
    { id: 'users', name: 'Users and groups', ...directoryPage },
    { id: 'mail', name: 'Notifications', ...notifyPage, kids: [{ id: 'mail/ways', name: 'Ways to send', ...waysPage }] },
    { id: 'printer', name: 'Printer', ...printerPage },
    { id: 'lamps', name: 'Status lamps', ...lampsPage },
    { id: 'glpi', name: 'GLPI', ...glpiPage },
    { id: 'admin', name: 'Administration', ...admin }] },
  { id: 'history', name: 'Task history', ...taskHistory(0) },
];
