// Known vulnerabilities and ends of support: the page of the server, and the one of each machine. See vulncheck.go.
import { h, api, toast, sentence, bytes, when, button, panel, list, table, field, text, select, check, form, modal, confirmBox } from './ui.js';
import { count } from './groups.js';
import { runPanel } from './schedule.js';
import { reportButtons } from './paper.js';

const kindNames = { server: 'This server', pc: 'PC', vm: 'VM', container: 'Container', service: 'Service', device: 'Network device' };
const note = (...x) => h('div', { class: 'note' }, h('span', {}, ...x)), warn = (...x) => h('div', { class: 'note warn' }, h('span', {}, ...x));
const past = t => t && !t.startsWith('0001');
const today = () => new Date().toISOString().slice(0, 10);
const num = (n, bad) => h('td', { class: `num ${n ? bad : 'muted'}` }, n || '0');
const cve = id => h('a', { href: `https://nvd.nist.gov/vuln/detail/${id}`, target: '_blank', rel: 'noopener noreferrer' }, id);

// end says until when something is supported.
const end = (date, over) => over ? h('span', { class: 'fail' }, date ? `Over since ${date}` : 'Over') : date ? h('span', { class: date < new Date(Date.now() + 180 * 864e5).toISOString().slice(0, 10) ? 'warning' : '' }, `Until ${date}`) : h('span', { class: 'muted' }, 'Unknown');
const life = l => !l ? h('span', { class: 'muted' }, 'Not for VMs') : l.source && l.date ? end(l.date, l.ended) : h('span', { class: 'muted' }, 'Unknown');
const act = (f, done, refresh) => async () => { try { await f(); if (done) toast(done); } catch (e) { toast(e.message, true); } refresh?.(); };

async function checkNow(machines, refresh) {
  try { await api('POST', '/vulns/check', { machines }); toast('The check has started'); } catch (e) { toast(e.message, true); }
  refresh();
}

// ---- one machine ----

function finding(f, several) {
  const c = f.counts, rest = c.medium + c.low + c.unrated, total = c.critical + c.high + rest;
  const head = h('summary', {}, h('b', {}, f.name), ` ${f.version}`, several && f.system ? h('span', { class: 'muted' }, ` in ${f.system}`) : null,
    h('div', { class: 'vline' },
      c.exploited ? h('span', { class: 'vtag bad' }, `${c.exploited} used in attacks`) : null, c.critical ? h('span', { class: 'vtag bad' }, `${c.critical} critical`) : null, c.high ? h('span', { class: 'vtag high' }, `${c.high} high`) : null, rest ? h('span', { class: 'vtag' }, `${rest} other`) : null,
      h('span', { class: 'muted' }, f.sure ? 'Confirmed' : 'Possible: please check'), h('span', {}, f.fixed ? `Update to ${f.fixed} or later` : c.unfixed === total ? 'There is no fix yet' : 'See the maker\'s notice for the fix')));
  return h('details', { class: 'vuln', 'data-k': `f-${f.system || ''}-${f.name}-${f.version}` }, head,
    table(['Number', 'Score', 'What', 'Fixed in'], f.vulns.map(v => h('tr', {}, h('td', { class: 'nowrap' }, /^CVE-/.test(v.id) ? cve(v.id) : v.id, v.exploited ? h('div', { class: 'fail' }, v.ransom ? 'Used by ransomware' : 'Used in attacks') : v.code ? h('div', { class: 'muted' }, 'Attack code exists') : null),
      h('td', { class: `num ${v.score >= 9 ? 'fail' : ''}` }, v.score ? v.score.toFixed(1) : 'None yet'), h('td', {}, v.text || '', v.maybe ? h('div', { class: 'muted' }, 'Only some models or settings have it.') : null), h('td', {}, v.fixed || h('span', { class: 'muted' }, f.kind === 'package' ? 'No fix yet' : 'Not stated'))))),
    total > f.vulns.length ? h('p', { class: 'muted' }, `The ${f.vulns.length} worst of ${total} are listed.`) : null);
}

const hardwareRows = x => [['Mainboard', `${x.board.vendor} ${x.board.model}`], ['Firmware', `${x.bios.vendor} ${x.bios.version} ${x.bios.date}`], ['Processor', (x.cpus || []).map(c => `${c.name}, ${c.cores} cores, ${c.threads} threads`)],
  ['Memory', (x.memory || []).map(m => `${m.slot}: ${bytes(m.mib * 1048576)} ${m.type} ${m.vendor} ${m.part}`)], ['Drives', (x.disks || []).map(d => `${d.model} ${bytes(d.mib * 1048576)} ${d.kind} ${d.serial}`)],
  ['Graphics', (x.gpus || []).map(g => `${g.vendor} ${g.name}`)], ['Network', (x.ports || []).map(p => `${p.name} ${p.mac}`)]]
  .map(([k, v]) => [k, [v].flat().map(t => t.replace(/\s+/g, ' ').trim()).filter(Boolean)]).filter(([, v]) => v.length).map(([k, v]) => [k, v.map(t => h('div', {}, t))]);

// details shows everything about a machine.
function details(a) {
  const r = a.result, first = a.history?.[0], last = a.history?.at(-1), several = (a.systems || []).length > 1, hw = a.hardware, d = a.device;
  const model = d ? `${d.maker} ${d.model}` : hw ? `${hw.manufacturer} ${hw.model}` : '';
  return [
    a.missed ? warn(`It could not be read the last time: ${sentence(a.missed)} This is what was found on ${when(a.read)}.`) : null,
    panel('Summary', h('div', { class: 'in' }, list([
      ['Fix now', a.urgent ? h('span', { class: 'fail' }, `${count(a.urgent, 'program')} with urgent flaws`) : r ? h('span', { class: 'ok' }, 'Nothing') : 'Not compared yet'],
      r && ['All known flaws', `${a.counts.critical} critical, ${a.counts.high} high, ${a.counts.medium + a.counts.low + a.counts.unrated} other, ${a.counts.exploited} used in attacks`],
      first && last && first.day !== last.day && [`Urgent on ${first.day}`, `${count(first.urgent, 'program')}, now ${last.urgent}`],
      model.trim() && ['Model', model], a.life && ['Hardware support', [life(a.life), a.life.source ? h('div', { class: 'muted' }, `From: ${a.life.source}. ${a.life.note || ''}`) : h('div', { class: 'muted' }, 'No list has a date for this model. You can enter one on the page Vulnerabilities of the server.')]],
      ['Software read', when(a.read)], past(a.checked) && ['Compared', `${when(a.checked)}, with the lists of ${new Date(a.data).toLocaleDateString()}`], r && ['Programs', `${r.programs}, of them ${r.unknown.length} in no list`],
      a.ticketUrl && ['Ticket', h('a', { href: a.ticketUrl, target: '_blank', rel: 'noopener noreferrer' }, `Number ${a.ticket} in GLPI`)]]))),
    r ? panel('Known vulnerabilities', h('div', { class: 'in' }, h('p', { class: 'muted', style: 'margin:0' }, 'Only versions were compared, and nothing was tried out. Urgent is what is used in attacks, or is critical and has a fix. Most of it goes away with the normal updates.'),
      r.findings.length ? r.findings.map(f => finding(f, several)) : h('p', {}, 'None were found.'))) : null,
    r ? panel('Support of the software', table(['What', 'Updates', 'Paid updates', 'Newest version', 'Source'], r.ends.map(e => h('tr', {}, h('td', {}, e.what), h('td', {}, end(e.date, e.ended)), h('td', {}, e.paid ? `Until ${e.paid}` : ''), h('td', {}, e.latest || ''), h('td', { class: 'muted' }, e.source))), 'No dates are known.')) : null,
    hw && !hw.virtual ? panel('Hardware', h('div', { class: 'in' }, list(hardwareRows(hw)))) : null,
    (a.notes || []).length || r?.notes.length || r?.unknown.length ? panel('Notes', h('div', { class: 'in' }, h('ul', {}, [...a.notes || [], ...r?.notes || []].map(t => h('li', {}, t))),
      r?.unknown.length ? h('details', { 'data-k': 'unknown' }, h('summary', {}, `${count(r.unknown.length, 'program')} that no list knows`), h('p', { class: 'muted' }, 'Nothing is known about them here. That does not mean that they are safe.'), h('ul', {}, r.unknown.map(t => h('li', {}, t)))) : null)) : null,
  ];
}

// machinePage is for a client, a VM or a container. keyOf makes its key from what the page gets.
export const machinePage = keyOf => ({
  open(el, ctx) {
    const { refresh, swap } = ctx, key = keyOf(ctx);
    let seen, a, error = '', state;
    const draw = () => {
      const run = state.runs.find(r => r.kind === 'vulns' && r.state === 'running');
      swap(el, run ? note('A check for vulnerabilities is running. ', h('a', { href: '#server/vulns' }, 'Show it')) : null,
        h('div', { class: 'sechead first' }, h('h2', { class: 'sec' }, 'Vulnerabilities'), h('span', { class: 'sp' }), a ? reportButtons(`vulnerabilities-${key}`) : null, button('Check now', () => checkNow([key], refresh), 'primary', { disabled: !!run, 'data-k': 'check' })),
        a ? details(a) : h('p', { class: 'lead' }, error || 'Loading'));
    };
    return {
      async update(s) {
        state = s;
        if (seen === s.vulns.rev) return draw();
        seen = s.vulns.rev;
        try { a = await api('GET', `/vulns/machines/${key}`); } catch (e) { a = null; error = `${sentence(e.message)} The check compares the system and the programs with the public lists of known vulnerabilities, and tells when their support ends.`; }
        draw();
      },
    };
  },
});

// ---- the page of the server ----

async function showMachine(m, refresh) {
  let a;
  try { a = await api('GET', `/vulns/machines/${m.key}`); } catch (e) { return toast(e.message, true); }
  const d = modal(m.name, h('div', {}, h('div', { class: 'actions' }, reportButtons(`vulnerabilities-${m.key}`), button('Check now', () => { d.close(); checkNow([m.key], refresh); })), details(a)));
  d.classList.add('wide');
}

async function upload(e, refresh) {
  // The changes are newer than the files of the years.
  for (const f of [...e.target.files].sort((a, b) => a.name.includes('modified') - b.name.includes('modified'))) {
    toast(`Uploading ${f.name}`);
    const r = await fetch('/api/vulns/files/' + encodeURIComponent(f.name), { method: 'PUT', body: f }).catch(() => null), b = await r?.json().catch(() => null);
    if (!r?.ok) { toast(`${f.name}: ${sentence(b?.error || 'the upload failed')}`, true); break; }
    toast(`${b.what}: loaded`);
  }
  e.target.value = ''; refresh();
}

function fromStorage(s, refresh) {
  const on = s.storages.filter(x => x.live?.online !== false);
  if (!on.length) return toast('Add a storage first, such as a USB drive that is plugged into this server.', true);
  const where = select(on[0].id, on.map(x => [x.id, x.name])), path = text('', { placeholder: 'vulnerability-data', maxlength: 400 });
  const d = modal('Load from a storage', form([h('p', { class: 'lead' }, 'For a network without a way to the internet. Bring the folder that the script made, or the file that another orchestration server saved. Other files in the folder are left alone.'), field('Storage', where), field('Folder or file', path, 'Empty is the top of the storage.')], async () => {
    const r = await api('POST', '/vulns/load', { storage: where.value, path: path.value.trim().replaceAll('\\', '/') });
    d.close(); toast(`Loaded: ${count(r.done.length, 'list')}`); refresh();
  }, 'Load', [button('Cancel', () => d.close())]));
}

function listsPanel(s, v, refresh) {
  const st = s.vulns, old = (Date.now() - new Date(st.date)) / 864e5;
  const file = h('input', { type: 'file', accept: '.zip,.gz,.json', multiple: true, hidden: true, onchange: e => upload(e, refresh) });
  return panel('Lists of known vulnerabilities', h('div', {}, h('div', { class: 'in' },
    st.busy ? note(`${st.busy}.`) : st.error ? warn(...st.error.split('\n').map(t => h('div', {}, sentence(t)))) : st.have && old > 7 ? warn('The lists are more than a week old, so new flaws are missed.') : null,
    h('p', { class: 'muted', style: 'margin:0' }, v.settings.manual ? 'The lists are only loaded when you ask for it.' : 'This server loads what is new each day, once a machine was checked. ', 'The comparison happens here. Nothing about your machines is sent to anybody.', v.bytes ? ` The lists use ${bytes(v.bytes)}.` : ''), file),
  table(['List', 'From', 'Entries', 'Newest entry', 'Last update'], v.sources.map(x => h('tr', {}, h('td', {}, x.name), h('td', { class: 'muted' }, x.by), h('td', { class: 'num' }, x.count ? x.count.toLocaleString() : 'None'), h('td', {}, past(x.date) ? new Date(x.date).toLocaleDateString() : ''), h('td', {}, past(x.checked) ? when(x.checked) : 'Never')))),
  h('div', { class: 'in' }, h('p', { class: 'muted', style: 'margin:0' }, 'This product uses data from the NVD API but is not endorsed or certified by the NVD. Packages: OSV.dev with the data of each distribution. Ends of support: endoflife.date.'),
    h('details', { 'data-k': 'offline' }, h('summary', {}, 'Without a way to the internet'), h('p', {}, 'Load the lists on any Windows PC with this script, copy its folder to a USB drive and load it here. Or save the lists of another orchestration server that has internet, and upload that file.'),
      h('div', { class: 'actions', style: 'margin:0' }, button('Save the script', () => { location.href = '/api/vulns/script'; }, '', { 'data-k': 'script' }), button('From a storage', () => fromStorage(s, refresh), '', { 'data-k': 'usb' }), button('Save for another server', () => { location.href = '/api/vulns/export'; }, '', { disabled: !st.have, 'data-k': 'export' }))))),
  button('Upload', () => file.click(), '', { 'data-k': 'up' }), button(st.busy ? 'Loading' : 'Update now', act(() => api('POST', '/vulns/update'), '', () => setTimeout(refresh, 300)), '', { disabled: !!st.busy, 'data-k': 'now' }));
}

function addLives(v, refresh) {
  const maker = text('', { required: true, maxlength: 100, placeholder: 'Cisco Meraki' }), box = h('textarea', { rows: 9, required: true, placeholder: 'Product\tEnd of sale\tEnd of support\nMR33\tJul 14, 2021\tJul 21, 2026' });
  const file = h('input', { type: 'file', accept: '.csv,.txt,.tsv', onchange: async e => { if (e.target.files[0]) box.value = await e.target.files[0].text(); } });
  const d = modal('Add ends of support', form([h('p', { class: 'lead' }, 'Copy the table from the page of the maker, or choose a CSV file. The first line has to say what the columns are. A model can have a * for anything, such as 2530-24*.'), field('Maker', maker, 'As the device calls it, for example Dell, HP or Cisco Meraki.'), field('Table', box), field('Or a file', file)], async () => {
    const r = await api('POST', '/vulns/lives/read', { maker: maker.value, text: box.value });
    if (!r.lives.length) throw new Error('no line with a model and a date was found');
    const same = (a, b) => a.maker.toLowerCase() === b.maker.toLowerCase() && a.model.toLowerCase() === b.model.toLowerCase();
    d.close();
    if (!await confirmBox(`Add ${count(r.lives.length, 'model')}`, [table(['Model', 'End of sale', 'Fixes until', 'Support until'], r.lives.slice(0, 30).map(x => h('tr', {}, h('td', {}, x.model), h('td', {}, x.sale || ''), h('td', {}, x.fixes || ''), h('td', {}, x.support || '')))),
      r.lives.length > 30 ? h('p', { class: 'muted' }, `and ${r.lives.length - 30} more`) : null, r.skipped.length ? h('p', { class: 'muted' }, `${count(r.skipped.length, 'line')} without a model or a date: ${r.skipped.slice(0, 3).join('; ')}`) : null], 'Add')) return;
    await api('PUT', '/vulns/lives', { lives: [...v.settings.lives.filter(x => !r.lives.some(y => same(x, y))), ...r.lives] });
    toast('Saved'); refresh();
  }, 'Read', [button('Cancel', () => d.close())]));
}

function livesPanel(v, refresh) {
  const l = v.settings.lives;
  const drop = x => async () => { if (await confirmBox(`Remove ${x.model}`, `${x.maker} ${x.model} then has no known end of support.`, 'Remove', true)) await act(() => api('PUT', '/vulns/lives', { lives: l.filter(y => y !== x) }), 'Removed', refresh)(); };
  return panel('End of support of hardware', h('div', {}, h('div', { class: 'in' }, h('p', { class: 'muted', style: 'margin:0' }, 'No public list covers all makers, so a model without a date here or at Cisco is shown as unknown. Enter the dates from the page of the maker once, and all machines of that model have them.')),
    l.length ? h('details', { 'data-k': 'lives', open: l.length <= 10 }, h('summary', { class: 'in' }, count(l.length, 'model')), table(['Maker', 'Model', 'End of sale', 'Fixes until', 'Support until', ''], l.slice(0, 300).map((x, i) => h('tr', {}, h('td', {}, x.maker), h('td', {}, x.model), h('td', {}, x.sale || ''), h('td', {}, x.fixes || ''), h('td', { class: (x.fixes || x.support) < today() ? 'fail' : '' }, x.support || ''), h('td', {}, button('Remove', drop(x), 'danger', { 'data-k': 'life-' + i })))))) : null),
  button('Add', () => addLives(v, refresh), '', { 'data-k': 'addlife' }));
}

function settings(v, refresh) {
  const c = v.settings, auto = check('Load what is new each day', !c.manual), ticket = check('Keep a ticket in GLPI for each machine with an urgent flaw', c.ticket, { disabled: !v.glpi });
  const id = text(c.ciscoId, { maxlength: 200 }), secret = h('input', { type: 'password', autocomplete: 'new-password', maxlength: 500, placeholder: v.hasSecret ? 'Saved' : '' });
  const d = modal('Settings', form([field('Lists', auto), field('Tickets', ticket, v.glpi ? 'It is opened with the first urgent flaw, gets a note when that changes, and is solved when nothing urgent is left.' : 'Set up GLPI first.'),
    h('h3', {}, 'Cisco'), h('p', { class: 'muted' }, 'Cisco gives the ends of support of its devices to customers with a support contract. Register an application for the "Cisco Support API" (EoX) at apiconsole.cisco.com and enter its two keys here. Only the numbers of your Cisco models are sent there. Leave them empty to enter dates by hand.'), field('Key (client ID)', id), field('Client secret', secret)], async () => {
    await api('PUT', '/vulns/settings', { manual: !auto.input.checked, ticket: ticket.input.checked, ciscoId: id.value, ciscoSecret: secret.value });
    d.close(); toast('Saved'); refresh();
  }, 'Save', [button('Cancel', () => d.close())]));
}

export const vulnsPage = {
  open(el, { refresh, swap }) {
    let v, seen = '', state;
    const choose = () => {
      const boxes = v.machines.map(m => { const c = check(`${m.client && m.kind !== 'pc' ? `${m.client}, ` : ''}${m.name}`, !past(m.checked)); c.key = m.key; return c; });
      const d = modal('Check some machines', form([h('div', { class: 'grid' }, boxes)], async () => {
        const l = boxes.filter(b => b.input.checked).map(b => b.key);
        if (!l.length) throw new Error('choose at least one machine');
        d.close(); await checkNow(l, refresh);
      }, 'Check', [button('Cancel', () => d.close())]));
    };
    const draw = () => {
      if (!v) return;
      const s = state, run = s.runs.find(r => r.kind === 'vulns' && r.state === 'running'), name = m => m.client ? `${m.client} (${s.clients.find(c => c.id === m.client)?.name || ''})${m.kind === 'pc' ? '' : `, ${m.name}`}` : m.name;
      const sys = m => m.ends.find(e => m.system.includes(e.what)) || m.ends[0];
      const plans = s.schedules.filter(x => x.kind === 'vulns' && !x.off);
      swap(el, run ? runPanel(s, run, refresh) : null,
        s.vulns.have ? null : warn('There are no lists yet. The first check loads them from the internet, about 250 MB, or you bring them on a USB drive. See below.'),
        panel('Machines', h('div', {}, table(['Machine', 'System', 'Programs to update now', 'Critical', 'High', 'Used in attacks', 'Updates', 'Hardware support', 'Read'], v.machines.map(m => h('tr', {},
          h('td', {}, past(m.read) ? h('button', { class: 'link', onclick: () => showMachine(m, refresh), 'data-k': 'm-' + m.key }, name(m)) : name(m), h('div', { class: 'muted' }, [kindNames[m.kind], m.model].filter((x, i, l) => x && x !== m.name && l.indexOf(x) === i).join(', '))),
          ...past(m.checked) ? [h('td', {}, m.system || h('span', { class: 'muted' }, 'Not found')), num(m.urgent, 'fail'), num(m.counts.critical, ''), num(m.counts.high, ''), num(m.counts.exploited, 'fail'),
            h('td', {}, m.ends.length ? [end(sys(m).date, sys(m).ended), h('div', { class: 'muted' }, sys(m).what, m.ends.length > 1 ? ` and ${m.ends.length - 1} more` : '')] : h('span', { class: 'muted' }, 'No end soon')), h('td', {}, life(m.life))]
            : [h('td', { colspan: 7, class: 'muted' }, past(m.read) ? 'Read, but not compared yet' : 'Not checked yet')],
          h('td', {}, past(m.read) ? when(m.read) : '', m.missed ? h('div', { class: 'fail' }, sentence(m.missed)) : null)))),
          h('div', { class: 'in' }, h('p', { class: 'muted', style: 'margin:0' }, 'A PC is read through our agent while its own system runs, or from its drives while it runs our Linux. Network devices are those of the ', h('a', { href: '#server/glpi' }, 'GLPI page'), ', read over SNMP. ',
            plans.length ? 'A schedule checks all of them.' : ['Set up a regular check under ', h('a', { href: '#server/schedules' }, 'Schedules'), '.'], ' Messages about urgent flaws are set under ', h('a', { href: '#server/mail' }, 'Notifications'), '.'))),
        ...reportButtons('vulnerabilities'), button('Settings', () => settings(v, refresh), '', { 'data-k': 'set' }), button('Check some', choose, '', { disabled: !!run, 'data-k': 'some' }), button('Check all now', () => checkNow([], refresh), 'primary', { disabled: !!run, 'data-k': 'all' })),
        listsPanel(s, v, refresh), livesPanel(v, refresh));
    };
    return {
      async update(s) {
        state = s;
        const key = JSON.stringify([s.vulns, s.runs.filter(r => r.kind === 'vulns').map(r => r.state), s.clients.map(c => [c.name, c.vms.length, c.containers.length])]);
        if (key !== seen) { seen = key; try { v = await api('GET', '/vulns'); } catch (e) { toast(e.message, true); } }
        draw();
      },
    };
  },
};
