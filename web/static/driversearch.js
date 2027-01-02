// Search for drivers: what the client's own Linux can find for devices without
// one, and where to look for Windows.
import { h, api, toast, sentence, button, modal, table } from './ui.js';
import { osOf, inVM, systemPage } from './winagent.js';

const states = { loaded: ['run', 'Works now'], failed: ['err', 'Did not work'], later: ['pause', 'Not tried'], left: ['', 'Not in the client\'s system'], none: ['', 'None found'] };
// Microsoft lists every driver for Windows by the name that Windows gives a device.
const catalog = id => `https://www.catalog.update.microsoft.com/Search.aspx?q=${encodeURIComponent(id)}`;

export const driverButton = (s, c, refresh) => button('Search for drivers', () => driverWindow(s, c, refresh), '', { 'data-k': 'search-drivers' });

function driverWindow(s, c, refresh) {
  const out = h('div', { role: 'status' });
  const again = button('Search again', () => search(), '', { hidden: true });
  const search = async () => {
    again.hidden = true;
    out.replaceChildren(h('p', { class: 'muted' }, 'Searching. This can take a minute.'));
    try {
      const l = await api('POST', `/clients/${c.id}/drivers`), now = l.filter(d => d.state === 'loaded').length;
      out.replaceChildren(...[l.length ? h('p', {}, now ? `${now} of ${l.length} devices without a driver ${now === 1 ? 'works' : 'work'} now.` : `No driver was added. ${l.length} ${l.length === 1 ? 'device has' : 'devices have'} none.`) : h('p', {}, 'Every device that needs a driver has one.'),
        l.length ? table(['Device', 'Driver', 'Result', 'For Windows'], l.map(d => h('tr', {}, h('td', {}, h('div', {}, d.name || 'Unknown'), h('div', { class: 'hint' }, `${d.class || 'Other'}, ${d.id}`)), h('td', {}, d.driver || h('span', { class: 'muted' }, 'None')),
          h('td', {}, h('span', { class: 'st' }, h('span', { class: 'dot ' + states[d.state]?.[0] }), states[d.state]?.[1] || d.state), d.detail ? h('div', { class: 'hint' }, d.detail) : null),
          h('td', {}, d.windows ? h('a', { href: catalog(d.windows), target: '_blank', rel: 'noopener noreferrer', title: d.windows }, 'Microsoft\'s catalog') : ''))), '') : null].filter(Boolean));
      if (now) refresh();
    } catch (e) { out.replaceChildren(h('p', { class: 'err' }, sentence(e.message))); }
    again.hidden = false;
  };
  const wins = [c, ...c.vms.map(v => inVM(c, v))].filter(x => x.windows && !x.windows.linux);
  const windows = wins.length ? [h('h3', {}, 'In Windows'), h('p', { class: 'muted' }, 'Windows needs drivers of its own. This asks Windows Update which ones it has for the devices there, and installs nothing.'),
    wins.map(x => h('p', { class: 'line' }, button(`Ask Windows Update in ${x.inVM ? x.inVM.name : 'Windows on this PC'}`, async () => {
      try {
        await api('POST', '/windows/jobs', { clients: [x.windows.id], kind: 'updates', updates: { checkOnly: true, onlyDrivers: true, drivers: true, optional: false, restart: 'wait' } });
        d.close(); toast(`Requested. The result is under Jobs of ${osOf(x)}`); refresh(); location.hash = systemPage(x);
      } catch (e) { toast(e.message, true); }
    }, '', { disabled: !x.windows.online }), x.windows.online ? null : h('span', { class: 'muted' }, 'It is off, or its agent does not answer.')))] : null;
  const d = modal('Search for drivers', h('div', {},
    h('p', { style: 'margin-top:0' }, 'Looks for a driver for each device of this client that has none, in the client\'s system and on this server, and loads what it finds. The client\'s own Linux uses these drivers. A VM uses the drivers of the system in it.'),
    c.online ? [out, h('div', { class: 'actions', style: 'justify-content:flex-start' }, again)] : h('p', {}, 'The client\'s own Linux is not running, so it can\'t search now. Start the QEMU hypervisor on it first.'), windows));
  d.classList.add('wide');
  if (c.online) search();
}
