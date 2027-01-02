// Whether the internet and DNS work for the clients, and the window with the DHCP leases.
import { h, api, toast, button, table, text, modal, confirmBox } from './ui.js';

const dots = { ok: 'run', bad: 'err', off: '', waiting: 'pause' };
export const reachState = (x, short) => h('span', { class: 'st' }, h('span', { class: 'dot ' + (dots[x.state] || '') }), h('span', {}, short ? { ok: 'Works', bad: x.text, off: 'Not set up', waiting: 'Checking...' }[x.state] : x.text));

// reachRows are the lines for the Summary.
export const reachRows = r => {
  const failed = r.servers.filter(x => x.state === 'bad'), some = r.dns.state === 'ok' && failed.length;
  return [['Internet', reachState(r.internet, true)], ['DNS', some ? h('span', { class: 'st' }, h('span', { class: 'dot pause' }), h('span', {}, `Works, but not through ${failed.map(x => x.address).join(', ')}`)) : reachState(r.dns, true)]];
};

// checkButton checks now. All of its copies wait for the same check.
export const checkButton = refresh => button('Check now', async e => {
  const b = e.currentTarget;
  b.disabled = true; b.textContent = 'Checking...';
  try { await api('POST', '/network/check'); } catch (x) { toast(x.message, true); }
  b.disabled = false; b.textContent = 'Check now';
  refresh();
});

// ---- leases ----

const number = a => a.split('.').reduce((n, x) => n * 256 + Number(x), 0);
const columns = [
  ['Address', x => number(x.address)], ['Name', x => nameOf(x).toLowerCase()], ['MAC address', x => x.mac], ['Maker', x => (x.maker || '').toLowerCase()],
  ['Given out or renewed', x => (x.given ? Date.parse(x.given) : 0)], ['Expires', x => (x.expires ? Date.parse(x.expires) : 0)], ['Always this address', x => (x.reserved ? 0 : 1)],
];
const at = t => new Date(t).toLocaleString([], { dateStyle: 'short', timeStyle: 'short' });
const nameOf = x => (x.blocked ? 'Blocked' : x.name || 'Unknown device');
// Phones and VMs make up an address of their own, so no maker is known.
const madeUp = mac => '2367abef'.includes(mac[1]);

export function leasesWindow(state) {
  let data = null, by = 0, up = true, timer = 0, closed = false, drawn = '';
  const find = text('', { type: 'search', placeholder: 'Search by name, address or maker', 'aria-label': 'Search the leases' });
  const info = h('p', { class: 'lead', role: 'status' }, 'Asking the DHCP server...'), box = h('div');
  const d = modal('DHCP leases', [info, find, box, h('div', { class: 'actions' }, button('Close', () => d.close(), 'primary'))], { question: true }); // the search is no input that could be lost
  d.classList.add('leases');

  const clientName = id => { const c = state().clients.find(y => y.id === id); return c ? c.name : `client ${id}`; };
  const act = async (b, method, path, body, done) => {
    b.disabled = true;
    try { await api(method, path, body); toast(done); } catch (e) { toast(e.message, true); }
    drawn = ''; // a box that could not be changed goes back
    load();
  };
  const release = async (b, x) => {
    const text = x.blocked ? `A machine found this address already in use, so DHCP keeps it out of use for a while. Free it once the other device has another address.`
      : `Only do this when ${x.name || 'the device'} is gone. If it is still on, it keeps using ${x.address}, and another machine could get the same address.`;
    if (await confirmBox(`Release ${x.address}`, text, 'Release', true)) act(b, 'DELETE', '/network/leases/' + x.address, undefined, `${x.address} is free again`);
  };

  function row(x) {
    const link = x.client ? h('a', { href: `#client/${x.client}/summary`, onclick: () => d.close() }, x.kind === 'client' ? nameOf(x) : clientName(x.client)) : null;
    const name = x.kind === 'client' ? link : x.client ? [nameOf(x), h('div', { class: 'hint' }, x.kind === 'vm' ? 'VM of ' : 'Container of ', link)] : nameOf(x);
    const keep = h('input', { type: 'checkbox', checked: x.reserved, disabled: x.blocked, 'aria-label': `Always give ${x.address} to ${nameOf(x)}`, onchange: e => (e.target.checked
      ? act(e.target, 'PUT', '/network/reservations/' + x.mac, { address: x.address }, `${nameOf(x)} always gets ${x.address}`) : act(e.target, 'DELETE', '/network/reservations/' + x.mac, undefined, `${x.address} is no longer kept for ${nameOf(x)}`)) });
    return h('tr', {}, h('td', { class: 'mono' }, x.address, x.problem ? h('div', { class: 'hint fail' }, 'No longer fits the network settings') : x.network ? h('div', { class: 'hint' }, x.network) : null), h('td', {}, name), h('td', { class: 'mono' }, x.mac), h('td', {}, x.maker || (x.mac && !x.client && madeUp(x.mac) ? h('span', { class: 'muted' }, 'Random address') : '')),
      h('td', {}, x.given ? at(x.given) : h('span', { class: 'muted' }, 'Not in use')), h('td', {}, x.expires ? at(x.expires) : ''), h('td', {}, keep),
      h('td', { class: 'num' }, x.given ? button('Release', e => release(e.currentTarget, x), '', { disabled: x.inUse, title: x.inUse ? 'This client is connected and uses the address' : '' }) : null));
  }

  function draw() {
    if (!data) return;
    const words = find.value.toLowerCase().split(/\s+/).filter(Boolean);
    const shown = data.leases.filter(x => { const t = [x.address, nameOf(x), x.mac, x.maker, x.client && clientName(x.client)].join(' ').toLowerCase(); return words.every(w => t.includes(w)); });
    const key = columns[by][1];
    shown.sort((a, b) => { const x = key(a), y = key(b); return (x < y ? -1 : x > y ? 1 : number(a.address) - number(b.address)) * (up ? 1 : -1); });
    info.textContent = `${data.free} of ${data.total} addresses are free.`;
    // Redrawing would take the focus from a button, so only do it for news.
    const now = JSON.stringify([shown, by, up]);
    if (now === drawn) return;
    drawn = now;
    const t = table([...columns.map(c => c[0]), ''], shown.map(row), data.leases.length ? 'Nothing matches the search.' : 'No addresses are given out now.');
    [...t.querySelectorAll('th')].slice(0, columns.length).forEach((th, i) => {
      th.setAttribute('aria-sort', i !== by ? 'none' : up ? 'ascending' : 'descending');
      th.replaceChildren(h('button', { type: 'button', class: 'sort', onclick: () => { up = i === by ? !up : true; by = i; draw(); box.querySelectorAll('.sort')[i].focus(); } }, columns[i][0], h('span', { 'aria-hidden': 'true' }, i !== by ? '' : up ? ' ▲' : ' ▼')));
    });
    const top = box.firstChild?.scrollTop || 0, left = box.firstChild?.scrollLeft || 0;
    box.replaceChildren(t);
    t.scrollTop = top; t.scrollLeft = left;
  }

  async function load() {
    clearTimeout(timer);
    try { const l = await api('GET', '/network/leases'); if (closed) return; data = l; draw(); } catch (e) { if (closed) return; info.textContent = e.message[0].toUpperCase() + e.message.slice(1) + '.'; }
    timer = setTimeout(load, 5000);
  }
  find.addEventListener('input', () => draw());
  d.addEventListener('close', () => { closed = true; clearTimeout(timer); });
  load();
  return d;
}
