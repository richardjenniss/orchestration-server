// Other networks whose machines start from this server through a DHCP relay.
import { h, api, toast, button, panel, table, field, text, form, modal, confirmBox } from './ui.js';
import { testButton } from './clientnet.js';

const PORTS = [['DHCP', 'UDP 67 and 68, between the relay and this server'], ['Start files', 'UDP 69. The answer comes from another port, so the firewall needs its TFTP helper, or a rule for all UDP from this server'], ['Start files and ISO files', 'TCP 80'], ['Agent, consoles and this web interface', 'TCP 443'],
  ['DNS', 'UDP and TCP 53'], ['Storage of this server', 'TCP 2049 (NFS) and TCP 445 (SMB)']];

const parts = net => { const [a, b] = net.split('/'); return { n: a.split('.').reduce((x, y) => x * 256 + Number(y), 0), size: 2 ** (32 - Number(b)) }; };
const ip = n => [24, 16, 8, 0].map(s => Math.floor(n / 2 ** s) % 256).join('.');
const isNet = v => /^\d+\.\d+\.\d+\.\d+\/\d+$/.test(v);

// example has the commands for MikroTik, whose relay needs three values of this network.
const example = (n, s) => h('details', {}, h('summary', {}, 'How to set up the relay'), h('div', { class: 'in' },
  h('p', { style: 'margin-top:0' }, `On the router in ${n.network}, turn on the DHCP relay, also called DHCP helper, for that network and send the requests to ${s.serverIp}. Turn off any other DHCP server there. The router also needs a way back to the client network here.`),
  h('p', {}, 'MikroTik, with the name of its own interface in place of INTERFACE:'), h('pre', { class: 'mono', style: 'white-space:pre-wrap' }, `/ip dhcp-relay add name=orchestration interface=INTERFACE dhcp-server=${s.serverIp} local-address=${n.relay || n.router} disabled=no`),
  h('p', {}, 'Cisco and many other switches, at the interface of that network:'), h('pre', { class: 'mono', style: 'white-space:pre-wrap' }, `ip helper-address ${s.serverIp}`),
  h('p', {}, 'OPNsense: Services, DHCRelay. Add this server as the destination, then a relay for the interface.'),
  h('p', {}, 'A firewall between the two networks has to allow, from there to this server:'), h('ul', {}, PORTS.map(([a, b]) => h('li', {}, `${a}: ${b}`)))));

function subnetWindow(s, n, refresh) {
  const f = { name: text(n?.name, { required: true, placeholder: 'Second floor' }), network: text(n?.network, { required: true, placeholder: '10.80.0.0/24' }), router: text(n?.router, { required: true, placeholder: '10.80.0.1' }),
    a: text(n?.dhcpStart, { required: true, placeholder: '10.80.0.100' }), b: text(n?.dhcpEnd, { required: true, placeholder: '10.80.0.250' }), via: text(n?.via, { placeholder: s.settings.router || '10.77.0.254', required: !s.settings.router }), relay: text(n?.relay, { placeholder: 'The router\'s address' }) };
  f.network.addEventListener('change', () => { // suggest the usual addresses
    if (!isNet(f.network.value.trim())) return;
    const { n: base, size } = parts(f.network.value.trim()), start = base - base % size;
    if (size < 8) return;
    f.router.value ||= ip(start + 1);
    if (!f.a.value && !f.b.value) { f.a.value = ip(start + (size === 256 ? 100 : Math.max(2, Math.min(Math.floor(size * 0.4), 1000)))); f.b.value = ip(start + Math.min(size - 2, size === 256 ? 250 : size - 2)); }
  });
  const d = modal(n ? `Change ${n.name}` : 'Add another network', form([field('Name', f.name), field('Network', f.network), field('Router there', f.router, 'The gateway of the machines in that network.'),
    field('First address', f.a, 'What DHCP gives out there.'), field('Last address', f.b), field('Way to it', f.via, `The router in the client network that leads there.${s.settings.router ? ' Leave empty when it is the usual router.' : ''}`),
    field('Relay address', f.relay, 'Only when the relay has an address outside of that network.')], async () => {
    await api(n ? 'PUT' : 'POST', '/network/subnets' + (n ? '/' + n.id : ''), { name: f.name.value.trim(), network: f.network.value.trim(), router: f.router.value.trim(), dhcpStart: f.a.value.trim(), dhcpEnd: f.b.value.trim(), via: f.via.value.trim(), relay: f.relay.value.trim() });
    d.close(); toast(n ? 'Network changed' : 'Network added'); refresh();
  }, n ? 'Save' : 'Add network'));
}

const inNet = (net, a) => { if (!a) return false; const { n, size } = parts(net), x = a.split('.').reduce((p, y) => p * 256 + Number(y), 0); return Math.floor(n / size) === Math.floor(x / size); };

export function subnetsPanel(s, refresh) {
  const l = s.settings.subnets || [];
  const remove = async n => {
    const there = s.clients.filter(c => inNet(n.network, c.ip)).length;
    if (!await confirmBox(`Remove ${n.name}`, `Machines in ${n.network} get no address from this server any more and can't start from it.${there ? ` ${there} client${there > 1 ? 's were' : ' was'} last connected from there.` : ''}`, 'Remove', true)) return;
    try { await api('DELETE', '/network/subnets/' + n.id); toast('Network removed'); } catch (e) { toast(e.message, true); }
    refresh();
  };
  const test = n => { const box = h('div'), d = modal(`Test ${n.name}`, [h('p', { class: 'lead' }, 'Checks the way to that network, whether its relay works, and which services of this server a client there can reach.'), box, h('div', { class: 'actions' }, testButton('Start test', `/network/subnets/${n.id}/test`, box), button('Close', () => d.close()))], { question: true }); };
  return panel('Other networks', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'Clients in another network or VLAN can start from this server too. The router there passes their DHCP requests on to it, which is called a DHCP relay. Use this only for your own networks.'),
    l.length ? table(['Name', 'Network', 'DHCP gives out', 'Way to it', '#Clients', ''], l.map(n => h('tr', {}, h('td', {}, n.name), h('td', { class: 'mono', style: 'white-space:nowrap' }, n.network), h('td', { class: 'mono', style: 'white-space:nowrap' }, `${n.dhcpStart} -`, h('br'), n.dhcpEnd), h('td', { class: 'mono', style: 'white-space:nowrap' }, n.via || s.settings.router),
      h('td', { class: 'num' }, s.clients.filter(c => inNet(n.network, c.ip)).length), h('td', {}, h('div', { class: 'actions', style: 'margin:0' }, button('Test', () => test(n)), button('Change', () => subnetWindow(s, n, refresh)), button('Remove', () => remove(n), 'danger')))))) : null,
    l.map(n => h('div', { style: 'margin-top:10px' }, l.length > 1 ? h('strong', {}, n.name) : null, example(n, s)))), button('Add network', () => subnetWindow(s, null, refresh)));
}
