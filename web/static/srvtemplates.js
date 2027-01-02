// Templates of Windows Server: the settings of one server, for others like it.
import { h, api, toast, when, button, panel, table, field, text, select, check, form, modal, confirmBox } from './ui.js';
import { count } from './groups.js';
import { domainFields, secretFields } from './winserver.js';
import { systemsOf, systemName, systemPage, ofVM } from './winagent.js';

const order = ['hardware', 'windows', 'features', 'domain', 'accounts', 'shares', 'dns', 'dhcp', 'web', 'tasks', 'firewall', 'print', 'radius', 'programs'];
const names = { hardware: 'Hardware', windows: 'Windows', features: 'Roles and features', domain: 'Active Directory', accounts: 'Accounts', shares: 'Shared folders', dns: 'DNS', dhcp: 'DHCP', web: 'Websites', tasks: 'Tasks', firewall: 'Firewall rules', print: 'Printers', radius: 'RADIUS clients', programs: 'Programs' };
const what = t => order.filter(p => t.counts[p] && p !== 'programs' && p !== 'hardware').map(p => `${names[p]} (${t.counts[p]})`).join(', ') || 'Nothing is ticked';
const run = (f, done, refresh) => async () => { try { await f(); toast(done); } catch (e) { toast(e.message, true); } refresh(); };
const note = (...x) => h('div', { class: 'note' }, h('span', {}, ...x));
const warn = (...x) => h('div', { class: 'note warn' }, h('span', {}, ...x));
// where names a server: its PC, or its VM and the PC.
const where = c => c.inVM ? `${c.inVM.name} on ${c.name}` : c.name;
const from = (t, c) => t.system === c.windows.id;
const left = 'Passwords, private keys, the files in shared folders and websites, and most settings of installed programs are not in a template.';

// ---- looking at a template ----

async function review(s, t, refresh) {
  let d;
  try { d = await api('GET', `/windows/templates/${t.id}`); } catch (e) { return toast(e.message, true); }
  const off = new Set(d.items.filter(i => !i.on).map(i => i.key));
  const name = text(t.name, { required: true, maxlength: 60 }), about = h('textarea', { rows: 2, maxlength: 2000 }, t.note);
  const parts = d.parts.map(p => {
    const l = d.items.filter(i => i.part === p.id), listed = l.every(i => i.listed);
    if (!l.length) return null;
    const num = h('span', { class: 'muted' }), boxes = [];
    const show = () => { num.textContent = listed ? ` (${l.length}, only listed)` : ` (${l.filter(i => !off.has(i.key)).length} of ${l.length})`; };
    const rows = l.map(i => {
      const facts = i.facts.length ? h('div', { class: 'facts muted' }, i.facts.map(f => h('div', {}, `${f.name}: ${f.value}`))) : null;
      const alarm = i.warning ? h('div', { class: 'caution' }, i.warning) : null;
      if (listed) return h('div', { class: 'tplitem' }, i.title, facts);
      const c = check(i.title, i.on);
      c.input.addEventListener('change', () => { if (c.input.checked) off.delete(i.key); else off.add(i.key); show(); });
      boxes.push([c.input, i.key]);
      return h('div', { class: 'tplitem' }, c, h('div', { class: 'in-check' }, alarm, facts));
    });
    const all = on => () => { for (const [b, k] of boxes) { b.checked = on; if (on) off.delete(k); else off.add(k); } show(); };
    show();
    return h('details', { class: 'tplpart' }, h('summary', {}, h('b', {}, p.name), num), listed ? h('p', { class: 'muted' }, p.id === 'hardware' ? 'The hardware of the server that was read, for your inventory. A new server keeps its own.' : 'A new server doesn\'t get these. Install them with a package list.') : h('div', { class: 'chips' }, button('All', all(true)), button('None', all(false))), rows);
  });
  const w = modal(`Template ${t.name}`, form([
    h('p', { class: 'muted' }, `${t.source.os}, from ${t.source.host}, read ${when(t.updated)}. A new server gets what is ticked. ${left}`),
    d.notes.length ? h('details', {}, h('summary', {}, `${count(d.notes.length, 'note')} about what was not read`), h('ul', {}, d.notes.map(n => h('li', {}, n)))) : null,
    field('Name', name), field('Note', about), parts], async () => {
    await api('PUT', `/windows/templates/${t.id}`, { name: name.value, note: about.value, off: [...off] });
    w.close(); toast('Template saved'); refresh();
  }, 'Save', [button('Cancel', () => w.close())]));
  w.classList.add('wide');
}

// ---- comparing ----

export function differences(x, same) {
  const own = x.diffs.filter(d => d.state === 'extra'), real = x.diffs.filter(d => d.state !== 'extra');
  const groups = (l, row, heads) => order.filter(p => l.some(d => d.part === p)).map(p => [h('h3', {}, names[p]), table(heads, l.filter(d => d.part === p).flatMap(row))]);
  const lines = d => d.state === 'missing' ? [h('tr', {}, h('td', {}, d.title), h('td', { colspan: 3, class: 'fail' }, 'Missing on this server'))]
    : d.changes.map((c, i) => h('tr', {}, h('td', {}, i ? '' : d.title), h('td', {}, c.name), h('td', { class: 'long' }, c.want || h('span', { class: 'muted' }, 'nothing')), h('td', { class: 'long' }, c.have || h('span', { class: 'muted' }, 'nothing'))));
  return [h('p', {}, `Settings of ${when(x.at)}. `, real.length ? h('b', { class: 'fail' }, `${count(real.length, 'difference')}.`) : h('b', { class: 'ok' }, 'Everything in the template is the same on this server.')),
    groups(real, lines, ['Setting', 'Property', 'In the template', 'On this server']),
    own.length ? h('details', { open: same }, h('summary', {}, same ? `New since the template was saved (${own.length})` : `Only on this server (${own.length})`), groups(own, d => [h('tr', {}, h('td', {}, d.title))], [''])) : null,
    x.notes.length ? h('details', {}, h('summary', {}, `${count(x.notes.length, 'note')} about what was not read`), h('ul', {}, x.notes.map(n => h('li', {}, n)))) : null];
}

async function compare(s, c, id, refresh) {
  const pick = select(id || c.windows.from?.id || s.serverTemplates.find(t => from(t, c))?.id || s.serverTemplates[0]?.id, s.serverTemplates.map(t => [t.id, t.name])), box = h('div');
  const draw = async () => {
    try { const x = await api('GET', `/clients/${c.id}/windows/template/${pick.value}${ofVM(c)}`); box.replaceChildren(...differences(x, from(s.serverTemplates.find(t => t.id === pick.value), c)).flat(9).filter(Boolean)); }
    catch (e) { box.replaceChildren(h('p', { class: 'fail' }, e.message)); }
  };
  pick.addEventListener('change', draw);
  const d = modal(`Compare ${where(c)} with a template`, [field('Template', pick), box]);
  d.classList.add('wide');
  await draw();
}

// ---- using a template ----

const letters = 'CDEFGHIJKLMNOPQRSTUVWXYZ'.split('');

// useFields asks for what a template needs on this server. options are those of
// the answer file, and null for a server that runs.
export function useFields(s, c, options = null) {
  const running = !options, now = running ? c.windows.status?.domain : '', body = h('div');
  const pick = select('', [['', running ? 'Choose a template' : 'None'], ...s.serverTemplates.map(t => [t.id, `${t.name} (${t.source.os})`])], { required: running });
  let got = () => ({});
  const load = async () => {
    const id = pick.value, t = s.serverTemplates.find(x => x.id === id);
    got = () => ({}); body.replaceChildren();
    if (!t) return;
    let d;
    try { d = await api('GET', `/windows/templates/${id}`); } catch (e) { return body.replaceChildren(h('p', { class: 'fail' }, e.message)); }
    if (pick.value !== id) return;
    const have = running ? (c.windows.status?.drives || []).map(x => x.name[0].toUpperCase()) : letters;
    const drives = d.drives.map(x => [x, select(running && have.includes(x) ? x : 'C', have.map(y => [y, `${y}:`]))]);
    const o = { ad: now ? { mode: 'present', domain: now, user: '' } : !options?.ad && t.source.dc ? { mode: 'forest', domain: t.source.domain, netbios: t.source.netbios, dns: '', user: '', ou: '' } : undefined, nps: { clients: d.radius.filter(r => !options?.nps?.clients.some(x => x.name.toLowerCase() === r[0].toLowerCase())).map(r => ({ name: r[0], address: r[1] })) } };
    const ad = h('div'), asked = h('div'), addr = text('', { placeholder: 'As it is now' });
    let secrets = { get: () => ({}) };
    const ask = () => { secrets = secretFields(o); asked.replaceChildren(...secrets.el); };
    const draw = () => { ad.replaceChildren(...[domainFields(o, draw, { domain: s.settings.domain, now, dc: running && c.windows.features?.includes('AD-Domain-Services') })].flat(9).filter(Boolean)); ask(); };
    ad.addEventListener('change', ask); // the name of the account is part of a label
    if (options?.ad) ask(); else draw();
    const nets = Object.values(d.networks), nics = running ? (c.windows.status?.nics || []).filter(n => !n.main).map(n => [n.mac, `${n.name}, ${n.mac}`]) : (c.inventory?.nics || []).filter(n => n.mac !== c.bootMac && !n.boot).map(n => [n.mac, `${n.name}: ${n.model || n.mac}`]);
    const nic = select('', [['', 'None yet: it hands out no addresses'], ...nics]), at = text('', { placeholder: '192.168.50.1/24' }), atRow = field('This server\'s address there', at, `The template has ranges for ${nets.join(', ')}.`);
    const shown = () => { atRow.hidden = !nic.value; at.required = !!nic.value; }; nic.addEventListener('change', shown); shown();
    const off = d.items.filter(i => !i.on && !i.listed).length;
    body.replaceChildren(...[
      h('p', { class: 'muted' }, what(t) + (off ? `. ${count(off, 'item')} ${off === 1 ? 'is' : 'are'} not ticked in the template and left out.` : '.')),
      running ? field('Address of this server', addr, 'On the client network. Empty leaves it as it is now.') : null,
      drives.map(([x, i]) => field(`Folders of drive ${x}: go to`, i)),
      options?.ad ? null : ad,
      nets.length ? [field('Adapter for the DHCP role', nic, 'The adapter on the client network can\'t be used, because this orchestration server hands out the addresses there. Ranges for that network have to be unticked in the template.'), atRow] : null,
      asked].flat(9).filter(Boolean));
    got = () => ({ address: addr.value.trim(), adapter: nic.value, secrets: secrets.get(), template: { id, drives: Object.fromEntries(drives.map(([x, i]) => [x, i.value])), dhcpAddress: nic.value ? at.value.trim() : '', ...(options?.ad || !o.ad ? {} : { ad: o.ad }) } });
  };
  pick.addEventListener('change', load);
  return { el: [field('Template', pick, running ? null : 'Optional. This server then also gets the settings of another one that you saved as a template.'), body], get: () => got(), set(id) { pick.value = id; return load(); } };
}

// merge puts the fields of an installation and those of its template together.
export const merge = (a, b) => b.template ? { ...a, template: b.template, adapter: a.adapter || b.adapter, secrets: { ...b.secrets, ...a.secrets } } : a;

function setUp(s, c, refresh, id) {
  const u = useFields(s, c);
  const d = modal(`Set up ${where(c)} from a template`, form([u.el,
    warn('What is on this server already stays as it is, also where it differs from the template. Only single values are changed, such as the time zone, the firewall profiles and the DNS forwarders. New accounts are turned off until you give them a password. The server can restart several times.')], async () => {
    await api('POST', `/clients/${c.id}/windows/roles${ofVM(c)}`, { options: { features: [] }, ...u.get() });
    d.close(); toast('Requested'); refresh();
  }, 'Set up this server', [button('Cancel', () => d.close())]));
  d.classList.add('wide');
  if (id) u.set(id);
}

export function saveAs(s, c, refresh) {
  const name = text(c.windows.hostname, { required: true, maxlength: 60 }), about = h('textarea', { rows: 2, maxlength: 2000, placeholder: 'What this server does' });
  const d = modal(`Save ${where(c)} as a template`, form([
    h('p', {}, 'The agent reads the settings of this server. It changes nothing and restarts nothing. That usually takes a few minutes, and you can look at everything afterwards.'), h('p', { class: 'muted' }, left),
    field('Name', name), field('Note', about)], async () => {
    await api('POST', `/clients/${c.id}/windows/template${ofVM(c)}`, { name: name.value, note: about.value });
    d.close(); toast('The settings are being read. See Jobs'); refresh();
  }, 'Save as template', [button('Cancel', () => d.close())]));
}

// templatePanel is for the Windows page of a server.
export function templatePanel(s, c, refresh) {
  const w = c.windows;
  if (!w?.server) return null;
  const l = s.serverTemplates, mine = l.filter(t => from(t, c)), read = w.readAt && !w.readAt.startsWith('0001');
  return panel('Template', h('div', { class: 'in' },
    h('p', {}, mine.length ? `Saved as ${mine.map(t => t.name).join(', ')}. ` : '', w.from ? `Set up from ${w.from.name}. ` : '', !mine.length && !w.from ? 'Save what this server is set up to do, and set up another server the same way.' : ''),
    read ? h('p', { class: 'muted' }, `Its settings were read ${when(w.readAt)}.`) : null),
  button('Save as template', () => saveAs(s, c, refresh), 'primary', { 'data-k': 'tpl-save', disabled: w.setup }),
  button('Set up from a template', () => setUp(s, c, refresh), '', { 'data-k': 'tpl-use', disabled: w.setup || !l.length }),
  button('Read the settings now', run(() => api('POST', `/clients/${c.id}/windows/template${ofVM(c)}`, {}), 'Requested. See Jobs', refresh), '', { 'data-k': 'tpl-read', disabled: w.setup || !w.online }),
  button('Compare', () => compare(s, c, '', refresh), '', { 'data-k': 'tpl-compare', disabled: !l.length || !read }));
}

// ---- the page of all templates ----

function upload(refresh) {
  const file = h('input', { type: 'file', required: true, accept: '.servertemplate,.gz' }), name = text('', { required: true, maxlength: 60 });
  file.addEventListener('change', () => { if (!name.value && file.files[0]) name.value = file.files[0].name.replace(/\.servertemplate.*$/, ''); });
  const d = modal('Add a template from a file', form([field('File', file, 'One that was downloaded from an orchestration server.'), field('Name', name)], async () => {
    await api('POST', '/windows/templates?name=' + encodeURIComponent(name.value), file.files[0]);
    d.close(); toast('Template added. Look at it before you use it'); refresh();
  }, 'Add template', [button('Cancel', () => d.close())]));
}

function choose(s, refresh) {
  const l = systemsOf(s).filter(c => c.windows.server);
  if (!l.length) return modal('New template', h('p', {}, 'No Windows Server is connected yet. Install one, or set up the agent on a server that you have: the line for that is under Deployments, Windows.'));
  const pick = select(l[0].windows.id, l.map(c => [c.windows.id, `${systemName(c)}, ${c.windows.os}`]));
  const d = modal('New template', form([field('Server', pick, 'A server that has our agent.')], async () => { d.close(); saveAs(s, l.find(c => String(c.windows.id) === pick.value), refresh); }, 'Next', [button('Cancel', () => d.close())]));
}

export const serverTemplatesPage = {
  open(el, { refresh, swap }) {
    let now;
    return {
      update(s) {
        now = s;
        const find = id => now.serverTemplates.find(t => t.id === id), plan = s.schedules.find(x => x.kind === 'servers');
        swap(el, h('p', { class: 'lead' }, 'Save the settings of a Windows Server and give them to a new one: roles, shared folders, DHCP, DNS, websites, Active Directory, tasks and firewall rules. It reads Windows Server 2016 and newer, and sets up Windows Server 2025.'),
          panel('Templates', table(['Name', 'From', 'What a new server gets', 'Read', ''], s.serverTemplates.map(t => {
            const src = systemsOf(s).find(c => from(t, c) && c.windows.server), users = systemsOf(s).filter(c => c.windows.from?.id === t.id);
            return h('tr', {}, h('td', {}, h('b', {}, t.name), t.note ? h('div', { class: 'muted' }, t.note) : null), h('td', {}, src ? h('a', { href: '#' + systemPage(src) }, where(src)) : t.source.host, h('div', { class: 'muted' }, t.source.os)),
              h('td', {}, what(t), users.length ? h('div', { class: 'muted' }, 'Set up from it: ', users.map((c, i) => [i ? ', ' : '', h('a', { href: '#' + systemPage(c) }, where(c))])) : null), h('td', {}, when(t.updated)),
              h('td', {}, h('div', { class: 'chips' }, button('Open', () => review(now, find(t.id), refresh), '', { 'data-k': 'open' + t.id }),
                src ? button('Read again', async () => { if (await confirmBox(`Read ${t.name} again`, `The template then has the settings that ${where(src)} has now. What you unticked stays unticked.`, 'Read again')) run(() => api('POST', `/clients/${src.id}/windows/template${ofVM(src)}`, { update: t.id }), 'Requested', refresh)(); }, '', { 'data-k': 'again' + t.id, disabled: !src.windows.online }) : null,
                h('a', { class: 'btn', href: `/api/windows/templates/${t.id}/file`, download: '' }, 'Download'),
                button('Delete', async () => { if (await confirmBox(`Delete the template ${t.name}`, 'Servers that were set up from it stay as they are.', 'Delete template', true)) run(() => api('DELETE', `/windows/templates/${t.id}`), 'Template deleted', refresh)(); }, 'danger', { 'data-k': 'del' + t.id }))));
          }), 'There is no template yet.'), button('New template', () => choose(now, refresh), 'primary', { 'data-k': 'new' }), button('Add from a file', () => upload(refresh), '', { 'data-k': 'file' })),
          note('To use one, choose it when you ', h('a', { href: '#server/windows-server' }, 'install Windows Server'), ' on a client, or open the Windows page of a server and press Set up from a template. ', left),
          note(plan ? [`The schedule ${plan.name} compares the servers with their templates. `] : 'A schedule can compare the servers with their templates and tell you what was changed. ', h('a', { href: '#server/schedules' }, 'Schedules')));
      },
    };
  },
};
