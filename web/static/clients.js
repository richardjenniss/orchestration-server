// The list of clients and the groups.
import { h, bytes, button, panel, table } from './ui.js';
import { clientDot, clientState, deleteClient } from './client.js';
import { bulkDialog, bulkPanel } from './bulk.js';
import { label, count, groupsOf, groupSelect, shownClients, editGroup, deleteGroup } from './groups.js';

export const clientsPage = {
  open(el, { refresh, swap }) {
    const box = h('div'), chosen = new Set();
    let group = '', s = null;
    const open = id => { location.hash = `client/${id}/summary`; };
    const draw = () => {
      if (group && group !== '-' && !s.groups.some(g => g.id === group)) group = '';
      const list = shownClients(s, group);
      for (const id of chosen) if (!list.some(c => c.id === id)) chosen.delete(id); // nothing hidden stays chosen
      const pick = (c, on) => { if (on) chosen.add(c.id); else chosen.delete(c.id); draw(); };
      const all = list.length > 0 && list.every(c => chosen.has(c.id));
      // The number of ticks is part of the markup, so that swap notices a change.
      const tick = (on, name, f, k) => h('input', { type: 'checkbox', checked: on, 'data-on': on ? 1 : null, 'aria-label': name, 'data-k': k, onclick: e => e.stopPropagation(), onchange: e => f(e.target.checked) });
      const bar = h('div', { class: 'in listbar' }, s.groups.length ? groupSelect(s, group, v => { group = v; chosen.clear(); draw(); }) : null,
        h('span', { class: 'muted' }, chosen.size ? `${count(chosen.size, 'client')} chosen` : ''), h('span', { class: 'sp' }),
        button('Command', () => bulkDialog(s, [...chosen], refresh), 'primary', { 'data-k': 'command', disabled: !chosen.size, title: chosen.size ? null : 'Tick clients first' }),
        button('New group', () => editGroup(s, null, refresh, [...chosen]), '', { 'data-k': 'new-group', title: chosen.size ? 'Starts with the chosen clients' : null }));
      const head = h('tr', {}, h('th', { class: 'tick' }, tick(all, 'Choose all', on => { list.forEach(c => (on ? chosen.add(c.id) : chosen.delete(c.id))); draw(); }, 'all')),
        ['Client', 'State', 'Boots', 'Address', 'Machine', '#Processors', '#Memory', ''].map(x => h('th', { class: x.startsWith('#') ? 'num' : '' }, x.replace('#', ''))));
      const rows = list.map(c => h('tr', { class: 'go', onclick: () => open(c.id) },
        h('td', { class: 'tick', onclick: e => e.stopPropagation() }, tick(chosen.has(c.id), `Choose ${label(c)}`, on => pick(c, on), 'c' + c.id)),
        h('td', {}, h('a', { href: `#client/${c.id}/summary` }, label(c)), h('div', { class: 'hint' }, groupsOf(s, c).map(g => g.name).join(', '))), h('td', {}, h('span', { class: 'st' }, clientDot(c), clientState(c))),
        h('td', {}, c.boot.name), h('td', { class: 'num' }, c.ip), h('td', {}, c.inventory ? `${c.inventory.vendor} ${c.inventory.product}` : ''),
        h('td', { class: 'num' }, c.inventory?.threads ?? ''), h('td', { class: 'num' }, c.inventory ? bytes(c.inventory.memoryBytes) : ''),
        h('td', {}, button('Delete', e => { e.stopPropagation(); deleteClient(c, refresh); }, 'danger', { 'data-k': 'del' + c.id }))));
      swap(box, bulkPanel(s, refresh), panel('Clients', [bar, h('div', { class: 'scroll' }, h('table', {}, h('thead', {}, head), h('tbody', {}, rows.length ? rows
        : h('tr', {}, h('td', { colspan: 9, class: 'muted' }, s.clients.length ? 'No client in this group.' : 'No clients yet. Start a machine from the network or from an iPXE drive, and it appears here by itself.')))))]),
      s.groups.length ? panel('Groups', table(['Group', 'Clients', ''], s.groups.map(g => h('tr', {}, h('td', {}, g.name),
        h('td', {}, g.clients.map(id => s.clients.find(c => c.id === id)).filter(Boolean).map(label).join(', ') || h('span', { class: 'muted' }, 'None')),
        h('td', { class: 'num' }, button('Command', () => bulkDialog(s, g.clients, refresh), '', { 'data-k': 'b' + g.id, disabled: !g.clients.length }), ' ', button('Edit', () => editGroup(s, g, refresh), '', { 'data-k': 'e' + g.id }), ' ', button('Delete', () => deleteGroup(g, refresh), 'danger', { 'data-k': 'd' + g.id })))), '')) : null);
    };
    el.append(box);
    return { update(next) { s = next; draw(); } };
  },
};
