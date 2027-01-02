// The Virus scan tab of the server: what was found, and what to do with it.
import { h, api, toast, sentence, bytes, when, button, panel, list, table, field, select, check, form, modal, confirmBox } from './ui.js';
import { count } from './groups.js';
import { scanFields, runPanel, showRun } from './schedule.js';
import { reportButtons } from './paper.js';

const states = { found: 'Still there', quarantined: 'In quarantine', deleted: 'Deleted', restored: 'Restored, trusted', dismissed: 'Trusted' };
const actions = {
  quarantine: { label: 'Quarantine', from: ['found'], text: 'The files move to a folder on the same drive, where nobody can run them. You can restore them.' },
  delete: { label: 'Delete', from: ['found'], danger: true, text: 'The files are gone for good.' },
  dismiss: { label: 'Trust', from: ['found'], now: true },
  reopen: { label: 'Don\'t trust', from: ['dismissed', 'restored'], now: true },
  restore: { label: 'Restore', from: ['quarantined'], text: 'The files go back to their place, and later scans ignore them.' },
  purge: { label: 'Delete', from: ['quarantined'], danger: true, text: 'The files are deleted from quarantine for good.' },
};
const visit = ' For this, the clients start our Linux if they don\'t run it already, a running VM is shut down and started again, and a PC restarts once nobody is signed in.';
const canAct = (f, a) => a.from.includes(f.state) && (a.now || f.engine === 'clamav');

async function act(id, l, refresh) {
  const a = actions[id], system = l.some(f => f.system) && (id === 'delete' || id === 'quarantine');
  if (!a.now && !await confirmBox(`${a.label}: ${count(l.length, 'file')}`, [h('p', {}, a.text + visit),
    system ? h('p', { class: 'fail' }, 'The system may need at least one of these files to start. Without it the client may not start any more. Make a backup first.') : null,
    h('ul', {}, l.slice(0, 8).map(f => h('li', {}, `${f.clientName}: ${f.path}`)), l.length > 8 ? h('li', {}, `and ${l.length - 8} more`) : null)], a.label, a.danger || system)) return;
  try { await api('POST', '/findings', { ids: l.map(f => f.id), action: id }); toast(a.now ? 'Saved' : 'Started'); } catch (e) { toast(e.message, true); }
  refresh();
}

function scanNow(s, refresh) {
  const f = scanFields(s, { targets: {}, engine: 'clamav', thorough: false, wake: true, signedHours: 6, parallel: 2 });
  const d = modal('Scan for viruses', form(f.rows, async () => { await api('POST', '/scan', f.value); d.close(); toast('Scan started'); refresh(); }, 'Start scan', [button('Cancel', () => d.close())]));
}

async function upload(e, refresh) {
  for (const f of e.target.files) {
    toast(`Uploading ${f.name}`);
    const r = await fetch('/api/clamav/' + encodeURIComponent(f.name.toLowerCase()), { method: 'PUT', body: f }).catch(() => null);
    const b = await r?.json().catch(() => null);
    if (!r?.ok) { toast(`${f.name}: ${sentence(b?.error || 'the upload failed')}`, true); break; }
    toast(`${f.name} uploaded`);
  }
  e.target.value = ''; refresh();
}

function definitions(s, refresh) {
  const d = s.virus.definitions, old = (Date.now() - new Date(d.date)) / 864e5, none = d.date.startsWith('0001');
  const file = h('input', { type: 'file', accept: '.cvd', multiple: true, hidden: true, onchange: e => upload(e, refresh) });
  return panel('ClamAV\'s virus definitions', h('div', { class: 'in' },
    d.error ? h('div', { class: 'note warn' }, h('span', {}, sentence(d.error))) : !d.missing && old > 7 ? h('div', { class: 'note warn' }, h('span', {}, 'The definitions are more than a week old, so new viruses are missed.')) : null,
    list([['Date', none ? 'None yet. The first scan loads them' : new Date(d.date).toLocaleDateString()], !d.checked.startsWith('0001') && ['Last update', when(d.checked)]]),
    h('p', { class: 'muted plain' }, 'This server loads them from database.clamav.net each day while a scan is scheduled, and gives them to the clients. Without a way to the internet, download main.cvd, daily.cvd and bytecode.cvd from there on another computer and upload them.'), file),
  button('Upload', () => file.click(), '', { 'data-k': 'clam-up' }), button(d.busy ? 'Updating' : 'Update now', async () => { await api('POST', '/clamav/update').catch(e => toast(e.message, true)); setTimeout(refresh, 300); }, '', { disabled: d.busy, 'data-k': 'clam-now' }));
}

export const virusPage = {
  open(el, { refresh, swap }) {
    let now, all = false;
    const chosen = new Set(), draw = () => update(now);
    function update(s) {
      now = s;
      const runs = [...s.runs].reverse().filter(r => r.kind === 'scan' || r.kind === 'act'), open = f => f.state === 'found' || f.state === 'quarantined';
      const shown = [...s.findings].reverse().filter(f => all || open(f));
      for (const id of chosen) if (!shown.some(f => f.id === id)) chosen.delete(id);
      const picked = shown.filter(f => chosen.has(f.id));
      const tools = Object.entries(actions).map(([id, a]) => { const l = picked.filter(f => canAct(f, a)); return l.length ? button(`${a.label} (${l.length})`, () => act(id, now.findings.filter(f => chosen.has(f.id) && canAct(f, a)), refresh), a.danger ? 'danger' : '', { 'data-k': 'act-' + id }) : null; }).filter(Boolean);
      const rule = select(s.virus.action, [['report', 'Only report it'], ['quarantine', 'Put the file into quarantine'], ['delete', 'Delete the file']], { 'data-k': 'rule', 'aria-label': 'When ClamAV finds a virus', onchange: async e => {
        try { await api('PUT', '/virus', { action: e.target.value }); toast('Saved'); } catch (x) { toast(x.message, true); }
        refresh();
      } });
      rule.querySelectorAll('option').forEach(o => o.toggleAttribute('selected', o.value === s.virus.action));
      const tick = f => { const c = check('', false, { 'data-k': 'f' + f.id, 'aria-label': f.path, onchange: e => { e.target.checked ? chosen.add(f.id) : chosen.delete(f.id); draw(); } }); c.input.toggleAttribute('checked', chosen.has(f.id)); return c; };
      swap(el,
        runs.filter(r => r.state === 'running').map(r => runPanel(s, r, refresh)),
        panel('Infected files', h('div', {}, tools.length ? h('div', { class: 'in' }, h('div', { class: 'chips', style: 'margin:0' }, tools)) : null,
          table(['', 'Client', 'File', 'Virus', 'State', 'Found'], shown.map(f => h('tr', {}, h('td', {}, tick(f)), h('td', {}, f.client < 0 ? h('a', { href: '#server/hardware' }, 'This server') : h('a', { href: `#client/${f.client}/summary` }, `${f.client} (${f.clientName})`)),
            h('td', { style: 'overflow-wrap:anywhere' }, f.path, h('div', { class: 'muted' }, [f.volumeName, f.size ? bytes(f.size) : '', f.system ? 'belongs to the system' : ''].filter(Boolean).join(', '))),
            h('td', { style: 'overflow-wrap:anywhere' }, f.virus), h('td', {}, h('span', { class: f.state === 'found' ? 'fail' : '' }, states[f.state] || f.state), f.detail ? h('div', { class: 'muted' }, sentence(f.detail)) : null), h('td', {}, when(f.seen)))),
          s.findings.length ? 'Nothing is open.' : 'No virus was found so far.')),
        ...reportButtons('virus'), button(all ? 'Show open ones' : 'Show all', () => { all = !all; draw(); }, '', { 'data-k': 'all' }), button('Scan now', () => scanNow(now, refresh), 'primary', { 'data-k': 'scan' })),
        h('div', { class: 'cols' },
          panel('When ClamAV finds a virus', h('div', { class: 'in' }, field('Each client', rule, 'Files that the system may need to start, and files that are only suspicious, are never removed by themselves. Microsoft Defender follows its own rules.'),
            h('p', { class: 'muted plain' }, 'Set up regular scans under ', h('a', { href: '#server/schedules' }, 'Schedules'), ', and email under ', h('a', { href: '#server/mail' }, 'Notifications'), '.'))),
          definitions(s, refresh)),
        panel('Last scans', table(['Started', 'Name', 'Result', 'Details', ''], runs.filter(r => r.state !== 'running').slice(0, 15).map(r => h('tr', {}, h('td', {}, when(r.started)), h('td', {}, r.name), h('td', { class: r.state === 'failed' ? 'fail' : '' }, { passed: 'Finished', failed: 'Failed', canceled: 'Canceled' }[r.state]),
          h('td', {}, r.error ? sentence(r.error) : r.kind === 'scan' ? count(r.items.reduce((n, i) => n + (i.found?.length || 0), 0), 'infected file') : count(r.items.length, 'file')), h('td', {}, button('Details', () => showRun(now, r), '', { 'data-k': 'show' + r.id })))), 'No scan has run yet.')));
    }
    return { update };
  },
};
