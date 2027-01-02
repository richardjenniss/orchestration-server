// The Network page of a client: the address it has, where that comes from, and its DNS servers.
//
// Other parts of this section add a panel of their own to `sections`: a function
// (el, ctx) => ({ update(state, client), close() }), like a page.
import { h, api, toast, button, panel, list, table, field, text, select, check, form } from './ui.js';
import { runningVMs } from './client.js';
import { ctRunning } from './containers.js';

export const sections = [];

const at = t => t && !t.startsWith('0001') ? new Date(t).toLocaleString([], { dateStyle: 'medium', timeStyle: 'short' }) : 'Unknown';
const maskOf = bits => [0, 1, 2, 3].map(i => 256 - 2 ** (8 - Math.max(0, Math.min(8, bits - 8 * i)))).join('.');
const host = a => (a || '').split('/')[0];
const mono = x => h('span', { class: 'mono' }, x);

// checksTable shows what a test found.
export const checksTable = l => table(['', 'What', 'Result', '#Time'], l.map(x => h('tr', {}, h('td', {}, h('span', { class: 'st' }, h('span', { class: 'dot ' + (x.ok ? 'run' : x.warn ? 'pause' : 'err'), title: x.ok ? 'Works' : x.warn ? 'Uncertain' : 'Doesn\'t work' }))),
  h('td', {}, x.name), h('td', {}, x.text), h('td', { class: 'num' }, x.ok && x.ms ? `${x.ms.toFixed(1)} ms` : ''))), 'Nothing was tested.');

// testButton runs a test and puts its result into box.
export const testButton = (label, path, box, attrs = {}) => button(label, async e => {
  const b = e.currentTarget;
  b.disabled = true; b.textContent = 'Testing...';
  try { box.replaceChildren(checksTable(await api('POST', path))); } catch (x) { box.replaceChildren(); toast(x.message, true); }
  b.disabled = false; b.textContent = label;
}, '', attrs);

function addressPanel(c, net, refresh) {
  const n = c.online ? c.status?.net : null, l = n?.lease, nic = c.inventory?.nics.find(x => x.mac === (n?.adapter || c.bootMac));
  const adapter = [nic ? `${nic.name}, ${nic.model || 'network adapter'}` : null, h('span', { class: 'mono' }, n?.adapter || c.bootMac), nic?.speedMb > 0 ? `${nic.speedMb >= 1000 ? nic.speedMb / 1000 + ' Gbps' : nic.speedMb + ' Mbps'}` : null].filter(Boolean).flatMap((x, i) => i ? [', ', x] : [x]);
  const renew = button('Renew now', async e => {
    const b = e.currentTarget;
    b.disabled = true; b.textContent = 'Asking DHCP...';
    try { await api('POST', `/clients/${c.id}/network/renew`); toast('The address was renewed'); } catch (x) { toast(x.message, true); }
    refresh();
  }, '', { disabled: !n || n.mode !== 'dhcp', title: !n ? 'The client has to be connected and run our Linux' : n.mode !== 'dhcp' ? 'A static address is not renewed' : null });
  if (!n) { // off, or a system of its own: only the DHCP server knows something
    const own = net?.own.filter(x => x.given) || [];
    return panel('Address', h('div', { class: 'in' }, h('p', { class: 'lead' }, c.online ? 'This client runs an older version and doesn\'t tell its address. Restart it to load the current one.' : c.windows?.online ? 'This PC runs its own system. This is what the DHCP server gave it.' : 'The client is off. This is what the DHCP server gave it last.'),
      net?.error ? h('p', { class: 'fail' }, net.error) : list([['Adapter', adapter], ...(own.length ? own.flatMap(x => [['Address', mono(x.address)], ['Given out or renewed', at(x.given)], ['Expires', at(x.expires)]]) : [['Address', c.ip ? [mono(c.ip), ' when it was last connected'] : 'None yet']])])), renew);
  }
  const [ip, bits] = n.address.split('/');
  const rows = [['How', n.fallback ? 'Automatic (DHCP), because the static address didn\'t work at the start' : n.mode === 'static' ? 'Static' : 'Automatic (DHCP)'], ['Adapter', adapter],
    ['Address', ip ? mono(ip) : 'None yet'], ip ? ['Subnet mask', [mono(maskOf(bits)), ` (/${bits})`]] : null, ['Gateway', n.gateway ? mono(n.gateway) : 'None, so only this network can be reached'],
    ['DNS servers', n.dns?.length ? mono(n.dns.join(', ')) : 'None'], ['Search domain', n.search || 'None'], net?.name ? ['Network', `${net.name} (${net.network}), through a DHCP relay`] : null];
  if (l) rows.push(['DHCP server', mono(l.server || 'Unknown')], ['Start server', l.bootServer ? mono(l.bootServer) : 'None'], l.mtu ? ['MTU', l.mtu] : null, ['Given out or renewed', at(l.given)], ['Renews at', at(l.renew)], ['Expires', at(l.expires)]);
  return panel('Address', h('div', { class: 'in' }, list(rows)), renew);
}

// The reason why an address can't change while the client runs, as far as it is known here.
const inTheWay = c => !c.online ? 'The client isn\'t connected, so it begins at the next start.' : runningVMs(c).length ? 'A VM runs, so it begins at the next start. To change it right away, shut the VM down first.' : ctRunning(c).length ? 'A container runs, so it begins at the next start. To change it right away, stop it first.' : '';

function choicePanel(c, net, s, refresh, saved) {
  const own = net?.own.find(x => x.given || x.reserved), now = c.status?.net, was = c.static;
  const here = host(now?.address) || own?.address || c.ip;
  const mode = select(was ? 'static' : 'dhcp', [['dhcp', 'Automatic (DHCP)'], ['static', 'Static address']]);
  const keep = check(h('span', {}, 'Always give this client the same address', h('span', { class: 'hint' }, here ? ` It is ${here} now. The client still asks DHCP for it.` : ' It has none yet.')), !!own?.reserved && !own?.static, { disabled: !own?.given });
  const addr = text(was?.address || (here && net ? `${here}/${net.prefix}` : ''), { placeholder: `10.77.0.20/${net?.prefix || 24}` }), gw = text(was ? was.gateway : net?.router, { placeholder: 'None' });
  const way = inTheWay(c), when = select(way ? 'next' : 'now', [...(way ? [] : [['now', 'Right away']]), ['next', 'From the next start on']]);
  const kept = field('', keep), fixed = [field('Address', addr, 'With the length of the network, such as /24.'), field('Gateway', gw, 'The router in the client\'s network. Needed when this server is in another network.'),
    h('p', { class: 'hint' }, 'The machine still asks DHCP when it starts, because its network boot can\'t do without. This server keeps the address for it, so it gets the same one then.')];
  const changes = () => mode.value !== (was ? 'static' : 'dhcp') || mode.value === 'static' && (addr.value.trim() !== was?.address || gw.value.trim() !== (was?.gateway || ''));
  const begin = field('When', when, way || 'The client tries the new address for a minute. If it can\'t reach this server with it, it goes back to the old one.');
  const sync = () => { kept.style.display = mode.value === 'dhcp' && !was ? '' : 'none'; fixed.forEach(x => { x.style.display = mode.value === 'static' ? '' : 'none'; }); begin.style.display = changes() ? '' : 'none'; };
  const f = form([field('How', mode), kept, fixed, begin], async () => {
    if (changes()) {
      const r = await api('PUT', `/clients/${c.id}/network`, { static: mode.value === 'static' ? { address: addr.value.trim(), gateway: gw.value.trim() } : null, now: when.value === 'now' });
      toast(r.trying ? 'The client tries the new address now' : 'Saved. It begins at the next start');
    } else if (mode.value === 'dhcp' && own && keep.input.checked !== (own.reserved && !own.static)) {
      await api(keep.input.checked ? 'PUT' : 'DELETE', '/network/reservations/' + own.mac, keep.input.checked ? { address: own.address } : undefined);
      toast(keep.input.checked ? `This client always gets ${own.address}` : 'The address is no longer kept for this client');
    } else toast('Nothing was changed');
    delete f.dataset.dirty; saved(); refresh();
  });
  f.addEventListener('input', () => { f.dataset.dirty = 1; sync(); });
  sync();
  return panel('Automatic or static', h('div', { class: 'in' }, f));
}

function dnsPanel(c, s, refresh, saved) {
  const search = text(c.dns.search, { placeholder: s.settings.domain }), servers = text((c.dns.servers || []).join(', '), { placeholder: [s.serverIp, s.settings.dnsSecondary].filter(Boolean).join(', ') });
  const f = form([field('Search domain', search), field('DNS servers', servers, 'Up to three, separated by commas. Used by the client and by VM adapters on the client network. Leave empty to use this server.')], async () => {
    await api('PATCH', '/clients/' + c.id, { dns: { search: search.value, servers: servers.value.split(/[\s,]+/).filter(Boolean) } });
    delete f.dataset.dirty; toast('DNS saved'); saved(); refresh();
  });
  f.addEventListener('input', () => { f.dataset.dirty = 1; });
  return panel('DNS', h('div', { class: 'in' }, f));
}

const guestsPanel = net => panel('Addresses of its VMs and containers', table(['Name', 'Kind', 'Address', 'MAC address', 'Expires'], (net?.guests || []).map(x => h('tr', {}, h('td', {}, x.name), h('td', {}, x.kind === 'vm' ? 'VM' : 'Container'), h('td', { class: 'mono' }, x.address),
  h('td', { class: 'mono' }, x.mac), h('td', {}, x.expires ? at(x.expires) : h('span', { class: 'muted' }, 'Not in use')))), net?.error || 'None of them has an address from this server. In another VLAN, or with an address that was set inside, this server doesn\'t know it.'));

function trialNote(c) {
  const t = c.netTrial, what = t?.address || 'an address from DHCP';
  if (t?.running) return h('div', { class: 'note' }, h('span', {}, `The client tries ${what} now. It goes back to the old address if it can't reach this server within a minute.`));
  if (t) return h('div', { class: 'note bad' }, h('span', {}, `${t.failed}. It tried ${what}.`));
  const n = c.online ? c.status?.net : null;
  if (!n) return null;
  if (n.fallback) return h('div', { class: 'note warn' }, h('span', {}, `At its start the client couldn't reach this server with ${c.static?.address || 'its static address'}, or another machine had that address. So it asked DHCP. Check the address and the gateway, then restart the client.`));
  if ((c.static ? c.static.address : '') !== (n.mode === 'static' ? n.address : '')) return h('div', { class: 'note' }, h('span', {}, `From its next start on, the client uses ${c.static ? c.static.address : 'the address that DHCP gives it'}.`));
  return null;
}

export const clientNetwork = {
  open(el, ctx) {
    const { refresh, swap, id } = ctx;
    let net = null, timer = 0, closed = false, last = null, choice = '', dns = '';
    const note = h('div'), address = h('div'), pick = h('div'), names = h('div'), guests = h('div'), result = h('div'), test = h('div');
    const more = sections.map(f => { const x = h('div'); return { el: x, ...f(x, ctx) }; });
    el.append(note, address, pick, names, guests, test, ...more.map(x => x.el));
    const dirty = x => x.querySelector('[data-dirty]');
    const draw = () => {
      if (!last) return;
      const [s, c] = last;
      swap(note, trialNote(c));
      swap(address, addressPanel(c, net, refresh));
      swap(guests, guestsPanel(net));
      const own = net?.own.map(x => [x.address, x.reserved, x.static, !!x.given]), k = JSON.stringify([c.static, own, net?.prefix, net?.router, c.online, c.status?.net?.address, inTheWay(c), !!net]);
      if (net && k !== choice && !dirty(pick)) { choice = k; pick.replaceChildren(choicePanel(c, net, s, refresh, () => { choice = ''; load(); })); }
      const d = JSON.stringify([c.dns, s.settings.domain, s.settings.dnsSecondary, s.serverIp]);
      if (d !== dns && !dirty(names)) { dns = d; names.replaceChildren(dnsPanel(c, s, refresh, () => { dns = ''; })); }
      const on = c.online;
      if (test.dataset.on !== String(on)) {
        test.dataset.on = String(on);
        test.replaceChildren(panel('Connection to this server', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'The client tries every service of this server that it needs. That shows what a firewall between them blocks.'), result),
          testButton('Test connection', `/clients/${id}/network/test`, result, { disabled: !on, title: on ? null : 'The client is not connected' })));
      }
    };
    async function load() {
      clearTimeout(timer);
      try { const x = await api('GET', `/clients/${id}/network`); if (closed) return; net = x; draw(); } catch { /* tried again */ }
      if (!closed) timer = setTimeout(load, 10000);
    }
    load();
    return {
      update(s, c) { last = [s, c]; draw(); more.forEach(x => x.update?.(s, c)); },
      close() { closed = true; clearTimeout(timer); more.forEach(x => x.close?.()); },
    };
  },
};
