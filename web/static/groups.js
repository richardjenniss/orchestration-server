// Groups of clients, and choosing clients. This file imports no other page, so
// that every page can use it.
import { h, api, toast, button, field, text, select, check, form, modal, confirmBox } from './ui.js';

export const label = c => c.id === -1 ? 'This server' : `${c.id} (${c.name})`;
export const count = (n, one, many = one + 's') => `${n} ${n === 1 ? one : many}`;
export const groupsOf = (s, c) => s.groups.filter(g => g.clients.includes(c.id));

// groupButtons tick boxes that have a client's number in data-id.
export function groupButtons(s, boxes) {
  const set = f => () => boxes.forEach(b => { b.input.checked = f(Number(b.input.dataset.id)); b.input.dispatchEvent(new Event('input', { bubbles: true })); });
  return h('div', { class: 'chips' }, button('All', set(() => true)), button('None', set(() => false)),
    s.groups.filter(g => boxes.some(b => g.clients.includes(Number(b.input.dataset.id)))).map(g => button(g.name, set(id => g.clients.includes(id)), '', { title: `Only the group ${g.name}` })));
}

const clientBoxes = (l, chosen) => l.map(c => check(label(c), chosen.includes(c.id), { 'data-id': c.id }));
const ticked = boxes => boxes.filter(b => b.input.checked).map(b => Number(b.input.dataset.id));

// targetPicker is for settings that are kept: whoever joins a chosen group
// later is included. Its value has the form of Targets in the server. Clients
// that usable refuses are not offered, but can come with a group.
export function targetPicker(s, value = {}, usable = () => true) {
  const groups = s.groups.map(g => check(h('span', {}, g.name, h('span', { class: 'muted' }, `, ${count(g.clients.length, 'client')}`)), value.groups?.includes(g.id), { 'data-g': g.id }));
  const boxes = clientBoxes(s.clients.filter(c => usable(c) || value.clients?.includes(c.id)), value.clients || []);
  const el = h('div', {}, groups.length ? [h('div', { class: 'lab' }, 'Groups'), h('div', { class: 'grid' }, groups), h('div', { class: 'lab' }, 'Single clients')] : null,
    boxes.length ? h('div', { class: 'grid' }, boxes) : h('div', { class: 'muted plain' }, 'No client can be chosen yet.'));
  const get = () => ({ groups: groups.filter(g => g.input.checked).map(g => g.input.dataset.g), clients: ticked(boxes) });
  return {
    el, get value() { return get(); },
    get clients() { const v = get(); return s.clients.filter(c => v.clients.includes(c.id) || s.groups.some(g => v.groups.includes(g.id) && g.clients.includes(c.id))); },
  };
}

export function editGroup(s, g, refresh, chosen = []) {
  const name = text(g?.name, { maxlength: 60, required: true, placeholder: 'Classroom 1' }), boxes = clientBoxes(s.clients, g?.clients || chosen);
  const screens = check('Show the screens of its PCs that run Windows directly', g?.agentScreens);
  const d = modal(g ? `Group ${g.name}` : 'New group', form([field('Name', name),
    field('Clients', h('div', {}, boxes.length > 2 ? groupButtons(s, boxes) : null, boxes.length ? h('div', { class: 'grid' }, boxes) : h('div', { class: 'muted plain' }, 'There are no clients yet.')), 'A client can be in several groups.'),
    field('Screens page', screens, 'Off by default. Whoever sits at such a PC sees a notice at the top of the screen while you look. VMs are always shown.')], async () => {
    await api(g ? 'PUT' : 'POST', '/groups' + (g ? '/' + g.id : ''), { name: name.value, clients: ticked(boxes), agentScreens: screens.input.checked });
    d.close(); toast('Group saved'); refresh();
  }, 'Save group', [button('Cancel', () => d.close())]));
  name.focus();
}

export async function deleteGroup(g, refresh) {
  if (!await confirmBox(`Delete the group ${g.name}`, 'Its clients stay as they are. Where the group was chosen, for example in a schedule, its clients are no longer included.', 'Delete group', true)) return;
  try { await api('DELETE', '/groups/' + g.id); toast('Group deleted'); } catch (e) { toast(e.message, true); }
  refresh();
}

const inGroup = (s, c, id) => !id || (id === '-' ? !groupsOf(s, c).length : s.groups.some(g => g.id === id && g.clients.includes(c.id)));

// groupSelect filters a list of clients.
export function groupSelect(s, value, onchange) {
  return select(value, [['', 'All clients'], ...s.groups.map(g => [g.id, g.name]), ['-', 'In no group']], { class: 'filter', 'aria-label': 'Show group', 'data-k': 'group', onchange: e => onchange(e.target.value) });
}
export const shownClients = (s, id) => s.clients.filter(c => inGroup(s, c, id));
