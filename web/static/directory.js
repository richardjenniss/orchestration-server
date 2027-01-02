// Users and groups of the LDAP server, and who signs in to this server.
import { h, api, toast, sentence, button, panel, table, field, text, form, modal, confirmBox, check } from './ui.js';

const secret = (attrs = {}) => h('input', { type: 'password', autocomplete: 'new-password', ...attrs });
const full = p => `${p.first} ${p.last}`.trim();

const ticks = (names, on, label = x => x) => {
  const l = names.map(n => [n, check(label(n), on.includes(n))]);
  return { el: h('div', { class: 'picks' }, l.map(x => x[1])), get value() { return l.filter(x => x[1].input.checked).map(x => x[0]); } };
};
const titleOf = (d, n) => { const g = d.groups.find(x => x.name === n); return g?.title && g.title.toLowerCase() !== n ? `${g.title} (${n})` : n; };

function editPerson(d, p, done) {
  const isNew = !p;
  p ||= { user: '', first: '', last: '', mail: '', groups: ['users'] };
  const user = text(p.user, { required: true, disabled: !isNew }), first = text(p.first), last = text(p.last, { required: true }), mail = text(p.mail, { type: 'email' }), pw = secret({ required: isNew, minlength: d.minPassword }), pw2 = secret({ required: isNew }), groups = ticks(d.groups.map(g => g.name), p.groups, n => titleOf(d, n));
  const w = modal(isNew ? 'Add a user' : `User ${p.user}`, form([
    field('User name', user, isNew ? 'Small letters, digits, dots and dashes. It can\'t be changed later.' : ''), field('First name', first), field('Last name', last), field('Email', mail, 'Optional. GLPI uses it for its notifications.'),
    field(isNew ? 'Password' : 'New password', pw, `At least ${d.minPassword} characters, with letters and digits or signs.${isNew ? '' : ' Leave it empty to keep the old one.'}`), field('Password again', pw2),
    field('Groups', groups.el, 'Administrators can do everything, on this server and with sudo in the containers. Technicians can only fill in the forms of the maintenance here. Read only can look at this server.')], async () => {
    if (pw.value !== pw2.value) throw new Error('the two passwords are different');
    await api('PUT', `/directory/people/${encodeURIComponent(user.value.trim().toLowerCase())}`, { first: first.value, last: last.value, mail: mail.value, password: pw.value, groups: groups.value, new: isNew });
    w.close(); toast('User saved'); done();
  }, 'Save', [button('Cancel', () => w.close())]));
}

function editGroup(d, g, done) {
  const isNew = !g;
  g ||= { name: '', title: '', members: [] };
  const name = text(g.name, { required: true, disabled: !isNew }), title = text(g.title), people = ticks(d.people.map(p => p.user), g.members, u => { const p = d.people.find(x => x.user === u); return `${full(p)} (${u})`; });
  const w = modal(isNew ? 'Add a group' : `Group ${titleOf(d, g.name)}`, form([field('Name', name, isNew ? 'Small letters, digits and dashes. It can\'t be changed later.' : ''), field('Description', title), field('Members', people.el)], async () => {
    await api('PUT', `/directory/groups/${encodeURIComponent(name.value.trim().toLowerCase())}`, { title: title.value, members: people.value, new: isNew });
    w.close(); toast('Group saved'); done();
  }, 'Save', [button('Cancel', () => w.close())]));
}

function signInWindow(done) {
  const user = text('', { required: true }), pw = h('input', { type: 'password', autocomplete: 'off', required: true });
  const w = modal('Sign in to this server with LDAP', form([h('p', { class: 'lead' }, 'Test it with an account of the group Administrators. Only when that works, this server asks for LDAP accounts from then on. The box "Local login" at the sign-in still takes the password of this server.'), field('User name', user), field('Password', pw)], async () => {
    await api('PUT', '/directory/sign-in', { on: true, user: user.value, password: pw.value }); w.close(); toast('People sign in with LDAP from now on'); done();
  }, 'Test and turn on', [button('Cancel', () => w.close())]));
}

export const directoryPage = {
  open(el, { swap }) {
    let d = null, busy = false, gone = false, at = 0;
    const act = (f, text) => async () => { try { await f(); toast(text); } catch (e) { toast(e.message, true); } load(true); };
    const load = async fresh => {
      if (busy || !fresh && Date.now() - at < 5000) return;
      busy = true;
      try { d = await api('GET', '/directory'); at = Date.now(); if (!gone) draw(); } catch (e) { if (!d) swap(el, h('p', { class: 'err' }, sentence(e.message))); } finally { busy = false; }
    };
    const again = () => load(true);
    function draw() {
      if (!d.ready && d.service) return swap(el, panel('Users and groups', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'The LDAP server is not finished yet. The users and groups are here once it is.')), button('Open the LDAP server', () => { location.hash = `server/services/${d.service}`; }, 'primary')));
      if (!d.ready) return swap(el, panel('Users and groups', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'With an LDAP server, everybody has one account for this server, GLPI and the other services. There is none yet.')), button('Deploy the LDAP server', () => { location.hash = 'server/services'; }, 'primary')));
      const person = u => d.people.find(p => p.user === u);
      swap(el,
        d.error ? h('div', { class: 'note bad', role: 'alert' }, h('span', {}, sentence(d.error)), button('Open the LDAP server', () => { location.hash = `server/services/${d.service}`; })) : null,
        panel('Users', table(['User name', 'Name', 'Email', 'Groups', 'State', ''], d.people.map(p => h('tr', {}, h('td', {}, h('strong', {}, p.user)), h('td', {}, full(p)), h('td', {}, p.mail), h('td', {}, p.groups.map(g => titleOf(d, g)).join(', ')),
          h('td', { class: p.off || p.locked ? 'fail' : '' }, p.off ? 'Locked by an administrator' : p.locked ? 'Locked after too many wrong passwords' : 'Active'),
          h('td', { class: 'num' }, h('div', { class: 'chips', style: 'justify-content:flex-end' }, button('Edit', () => editPerson(d, person(p.user), again), '', { 'data-k': 'e' + p.user }),
            button(p.off || p.locked ? 'Unlock' : 'Lock', act(() => api('PUT', `/directory/people/${p.user}/off`, { off: !(p.off || p.locked) }), p.off || p.locked ? 'Unlocked' : 'Locked'), '', { 'data-k': 'l' + p.user }),
            button('Delete', async () => { if (await confirmBox(`Delete ${p.user}`, `${full(p)} can't sign in anywhere any more. What they made in GLPI stays there.`, 'Delete user', true)) act(() => api('DELETE', `/directory/people/${p.user}`), 'User deleted')(); }, 'danger', { 'data-k': 'd' + p.user }))))), 'There are no users.'),
        button('Add a user', () => editPerson(d, null, again), 'primary', { disabled: !!d.error, 'data-k': 'adduser' })),
        panel('Groups', table(['Group', 'Members', ''], d.groups.map(g => h('tr', {}, h('td', {}, h('strong', {}, titleOf(d, g.name))), h('td', {}, g.members.join(', ') || '-'),
          h('td', { class: 'num' }, h('div', { class: 'chips', style: 'justify-content:flex-end' }, button('Edit', () => editGroup(d, d.groups.find(x => x.name === g.name), again), '', { 'data-k': 'ge' + g.name }),
            g.fixed ? null : button('Delete', async () => { if (await confirmBox(`Delete the group ${g.name}`, 'Its members stay. Rights that were given to this group are lost.', 'Delete group', true)) act(() => api('DELETE', `/directory/groups/${g.name}`), 'Group deleted')(); }, 'danger', { 'data-k': 'gd' + g.name }))))), 'There are no groups.'),
        button('Add a group', () => editGroup(d, null, again), '', { disabled: !!d.error, 'data-k': 'addgroup' })),
        panel('Sign-in to this server', h('div', { class: 'in' }, h('p', { class: 'lead' }, d.signIn ? 'People sign in here with their LDAP accounts. Members of Administrators can change everything, those of Technicians only see the maintenance and fill in its forms, and those of Read only can only look. Others don\'t get in. With the box "Local login", the first administrator signs in with the password of this server, also while LDAP is down.'
          : 'Everybody signs in with the one password of this server.')),
        d.signIn ? button('Use only the local login', async () => { if (await confirmBox('Use only the local login', 'People with LDAP accounts can\'t sign in to this server any more. GLPI and the containers are not affected.', 'Use only the local login', true)) act(() => api('PUT', '/directory/sign-in', { on: false }), 'Only the local login works now')(); }, '', { 'data-k': 'off' })
          : button('Sign in with LDAP', () => signInWindow(again), 'primary', { 'data-k': 'on' })),
        panel('For other programs', h('div', { class: 'in' }, h('p', { class: 'hint', style: 'margin:0' }, 'Address: ', h('span', { class: 'mono' }, `ldaps://${d.fqdn}`), ', base: ', h('span', { class: 'mono' }, d.base), '. Users are below ', h('span', { class: 'mono' }, `ou=people,${d.base}`), ' and groups below ', h('span', { class: 'mono' }, `ou=groups,${d.base}`), '.'))));
    }
    load(true);
    return { update() { load(); }, close() { gone = true; } };
  },
};
