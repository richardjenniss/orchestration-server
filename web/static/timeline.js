// The timeline of everything that happened, and the incident reports that are made from it. See timeline.go, history.go and incidents.go.
import { h, svg, swap, me, api, toast, sentence, when, button, panel, list, table, field, text, select, check, form, modal, confirmBox } from './ui.js';
import { taskWindow } from './tasks.js';
import { reportButtons } from './paper.js';

// Kinds as in timeline.go.
const kinds = {
  power: ['Power', ['M13 3l-8 11h6l-1 7l8 -11h-6z']], climate: ['Measured values', ['M10 13.500v-8.500a2 2 0 1 1 4 0v8.500a4 4 0 1 1 -4 0z', 'M12 9v7']], smoke: ['Smoke, gas, water', ['M12 3c1 3 5 5 5 10a5 5 0 0 1 -10 0c0 -2 1 -3 2 -4c0 2 1 3 2 3c1 -3 -1 -5 1 -9z']],
  maintenance: ['Maintenance', ['M14.500 6.500a4 4 0 0 1 5 -5l-2.500 2.500l.500 2l2 .500l2.500 -2.500a4 4 0 0 1 -5 5l-9.500 9.500a2 2 0 0 1 -3 -3z']],
  door: ['Doors', ['M6 21v-17l10 -1.500v18.500', 'M4 21h16', 'M13 12h.01']], presence: ['People', ['M12 4a3.500 3.500 0 1 0 0 7a3.500 3.500 0 1 0 0 -7', 'M5 20c0 -4 3 -6 7 -6s7 2 7 6']], pc: ['PCs', ['M3 5h18v11.500h-18z', 'M8 20h8', 'M12 16.500v3.500']],
  server: ['This server', ['M4 4h16v7h-16z', 'M4 13h16v7h-16z', 'M7.500 7.500h.01', 'M7.500 16.500h.01']], alert: ['Problems', ['M12 4l9 16h-18z', 'M12 10v4', 'M12 17h.01']], note: ['Notes', ['M4 20l1 -4l11 -11l3 3l-11 11z', 'M14 7l3 3']], task: ['Tasks', ['M5 12l4.500 4.500l9.500 -10']],
};
const ended = m => m.end && !m.end.startsWith('0001');
const spell = ms => { const s = Math.round(ms / 1000); return s < 60 ? `${s} s` : s < 3600 ? `${Math.floor(s / 60)} min ${s % 60} s` : s < 86400 ? `${Math.floor(s / 3600)} h ${Math.floor(s % 3600 / 60)} min` : `${Math.floor(s / 86400)} d ${Math.floor(s % 86400 / 3600)} h`; };
const clock = t => new Date(t).toLocaleTimeString();
const local = t => { const d = new Date(t); return new Date(d - d.getTimezoneOffset() * 60e3).toISOString().slice(0, 19); };
const timeInput = (t, attrs = {}) => h('input', { type: 'datetime-local', step: 1, value: local(t), required: true, ...attrs });

// makeReport asks what the report is about and opens it.
function makeReport(from, to, title) {
  const name = text(title, { required: true, placeholder: 'Power cut in the morning' }), a = timeInput(from), b = timeInput(to), why = h('textarea', { rows: 5, placeholder: 'What you know about it. You can add this later.' }), names = check('With the names of people, such as who was in a room or started a task', false), tasks = check('With the tasks of this server and the PCs', true);
  const d = modal('Make an incident report', form([h('p', { class: 'lead' }, 'The report explains later what happened. It copies the timeline and the measured values of this time, so it stays complete when older data are deleted.'), field('Title', name), field('From', a), field('To', b), field('Explanation', why), tasks, names], async () => {
    const r = await api('POST', '/incidents', { title: name.value, from: new Date(a.value).toISOString(), to: new Date(b.value).toISOString(), text: why.value, names: names.input.checked, tasks: tasks.input.checked });
    d.close(); toast('Report made');
    if (location.hash === '#server/incidents') window.dispatchEvent(new Event('incidents'));
    else location.hash = '#server/incidents';
    openReport(r.id, () => window.dispatchEvent(new Event('incidents')));
  }, 'Make report', [button('Cancel', () => d.close())]));
}

function addNote(refresh) {
  const what = text('', { required: true, maxlength: 400, placeholder: 'The electrician worked on the distribution board' }), at = timeInput(Date.now()), more = h('textarea', { rows: 3 }), room = text('', { placeholder: 'Optional' });
  const d = modal('Add a note', form([field('What happened', what), field('When', at), field('Room', room), field('Details', more)], async () => {
    await api('POST', '/timeline', { text: what.value, time: new Date(Math.min(new Date(at.value), Date.now())).toISOString(), detail: more.value, room: room.value });
    d.close(); toast('Note added'); refresh();
  }, 'Add note', [button('Cancel', () => d.close())]));
}

const ranges = [[86400, 'Last 24 hours'], [3 * 86400, 'Last 3 days'], [7 * 86400, 'Last 7 days'], [30 * 86400, 'Last 30 days'], [0, 'From and to']];

export const timelinePage = {
  open(el) {
    let state = null, data = null, at = 0, drawn = '', gone = false, busy = false, off = new Set();
    try { off = new Set(JSON.parse(localStorage.getItem('orch-timeline') || '[]')); } catch { /* private window */ }
    const range = select(86400, ranges, { 'aria-label': 'Time' }), from = timeInput(Date.now() - 86400e3, { 'aria-label': 'From' }), to = timeInput(Date.now(), { 'aria-label': 'To' }), own = h('span', { class: 'tlown' }, from, h('span', {}, 'to'), to);
    const find = h('input', { type: 'search', style: 'width:220px', placeholder: 'Search', 'aria-label': 'Search the timeline' }), chips = h('div', { class: 'tlkinds', role: 'group', 'aria-label': 'What to show' }), box = h('div'), fail = h('div');
    const span = () => Number(range.value) ? [Date.now() - range.value * 1000, Date.now()] : [new Date(from.value).getTime(), new Date(to.value).getTime()];
    own.style.display = 'none';
    const load = async () => {
      const [a, b] = span();
      if (!(a < b)) { swap(fail, h('p', { class: 'fail' }, 'The end must be after the beginning.')); return; }
      busy = true; at = Date.now();
      const shown = Object.keys(kinds).filter(k => !off.has(k));
      try {
        const d = shown.length ? await api('GET', `/timeline?${new URLSearchParams({ from: Math.round(a), to: Math.round(b), kinds: shown.join(','), q: find.value })}`) : { moments: [], more: 0 };
        if (!gone) { data = d; swap(fail); draw(); }
      } catch (e) { if (!gone) swap(fail, h('p', { class: 'fail' }, sentence(e.message))); }
      busy = false;
    };
    for (const [k, [name, icon]] of Object.entries(kinds)) chips.append(h('button', { type: 'button', class: 'chip', 'aria-pressed': String(!off.has(k)), onclick: e => {
      off.has(k) ? off.delete(k) : off.add(k);
      e.currentTarget.setAttribute('aria-pressed', String(!off.has(k)));
      try { localStorage.setItem('orch-timeline', JSON.stringify([...off])); } catch { /* private window */ }
      load();
    } }, svg(icon), name));
    range.addEventListener('change', () => { own.style.display = Number(range.value) ? 'none' : ''; load(); });
    for (const i of [from, to]) i.addEventListener('change', load);
    let wait; find.addEventListener('input', () => { clearTimeout(wait); wait = setTimeout(load, 300); });
    const row = m => {
      const where = [m.client ? state.clients.find(c => c.id === m.client)?.name || m.node : '', m.room].filter(Boolean).join(', '), long = ended(m) && new Date(m.end) - new Date(m.time) >= 1000, lasts = m.key && !ended(m);
      const extra = [m.detail ? sentence(m.detail) : '', m.person ? `Person: ${m.person}` : '', m.by && m.by !== 'System' ? `By ${m.by}` : '', m.unsure ? 'The clock was not set by a time server' : ''].filter(Boolean);
      const t0 = new Date(m.time).getTime(), t1 = ended(m) ? new Date(m.end).getTime() : m.key ? Date.now() : t0;
      return h('li', { class: `tl ${m.level || ''}` }, h('span', { class: 'at num' }, clock(m.time)), h('span', { class: 'ic', title: kinds[m.kind]?.[0] }, svg(kinds[m.kind]?.[1] || [])),
        h('div', { class: 'what' }, h('div', {}, m.task ? h('button', { type: 'button', class: 'lnk', 'data-k': m.id, 'aria-haspopup': 'dialog', onclick: () => taskWindow(m.task, state, swap) }, m.text) : m.text, where ? h('span', { class: 'muted' }, ` ${where}`) : null,
          lasts ? h('span', { class: 'tag' }, 'not over') : long ? h('span', { class: 'muted num' }, `, ${spell(new Date(m.end) - new Date(m.time))}`) : null), extra.length ? h('div', { class: 'muted more' }, extra.join(' · ')) : null),
        h('span', { class: 'act' }, !me.readOnly && (m.level === 'bad' || m.level === 'warn') && m.kind !== 'task' ? button('Report', () => makeReport(t0 - 15 * 60e3, Math.min(Date.now(), t1 + 15 * 60e3), `${m.key?.endsWith('/battery') ? 'Power cut' : m.text}, ${new Date(m.time).toLocaleDateString()}`), '', { title: 'Make an incident report about this', 'data-k': 'r' + m.id }) : null,
          !me.readOnly && m.kind === 'note' ? button('Remove', async () => { if (!await confirmBox('Remove this note', m.text, 'Remove', true)) return; try { await api('DELETE', `/timeline/${m.id}`); load(); } catch (e) { toast(e.message, true); } }, '', { 'data-k': 'x' + m.id }) : null));
    };
    const draw = () => {
      if (!data || !state) return;
      const key = JSON.stringify([data, state.clients.map(c => [c.id, c.name])]);
      if (key === drawn) return;
      drawn = key;
      const days = Map.groupBy ? Map.groupBy(data.moments, m => new Date(m.time).toDateString()) : data.moments.reduce((a, m) => { const k = new Date(m.time).toDateString(); a.set(k, [...(a.get(k) || []), m]); return a; }, new Map());
      const focus = box.contains(document.activeElement) ? document.activeElement.dataset.k : null;
      box.replaceChildren(...data.unsure ? [h('div', { class: 'note warn' }, h('span', {}, 'The clock of this server is not set by a time server now, so the times can be wrong. Give this server internet access, or enter a time server under Notifications.'))] : [],
        ...data.moments.length ? [...days].map(([, l]) => panel(new Date(l[0].time).toLocaleDateString([], { weekday: 'long', year: 'numeric', month: 'long', day: 'numeric' }), h('ol', { class: 'tls' }, l.map(row)))) : [h('p', { class: 'muted' }, 'Nothing was recorded in this time.')],
        ...data.more ? [h('p', { class: 'muted' }, `${data.more} earlier entries are not shown. Choose a shorter time or fewer kinds.`)] : []);
      if (focus) box.querySelector(`[data-k="${focus}"]`)?.focus();
    };
    el.append(h('div', { class: 'tlbar' }, range, own, find, h('span', { class: 'sp' }), me.readOnly ? null : button('Add a note', () => addNote(load)), me.readOnly ? null : button('Make a report', () => makeReport(...span(), ''), 'primary')), chips, fail, box);
    return { update(s) { state = s; if (!busy && Date.now() - at > 10000 && (Number(range.value) || !data)) load(); else draw(); }, close() { gone = true; } };
  },
};

// ---- incident reports ----

async function openReport(id, changed) {
  let x;
  try { x = await api('GET', `/incidents/${id}`); } catch (e) { toast(e.message, true); return; }
  const name = text(x.title, { required: true }), why = h('textarea', { rows: 6 }, x.text);
  const d = modal(x.title, [list([['Time', `${when(x.from)} to ${when(x.to)}`], ['Made', `${when(x.at)} by ${x.by}`], x.names && ['Names', 'Has the names of people, so only administrators can open it']]),
    h('h3', { style: 'margin-top:14px' }, 'What was recorded'), h('div', { class: 'facts' }, list(x.facts.map(([k, v]) => [k, h('span', { style: 'white-space:pre-line' }, v)]))), h('p', { class: 'muted' }, `The PDF also has ${x.moments?.length || 0} entries of the timeline${x.values?.length ? ` and ${x.values.length} measured values with their charts` : ''}.`),
    h('div', { class: 'actions', style: 'justify-content:flex-start' }, reportButtons(`incident-${id}`), me.readOnly ? null : button('Send to GLPI', async e => {
      const b = e.currentTarget; b.disabled = true;
      try { const r = await api('POST', `/incidents/${id}/glpi`); toast(r.computers.length ? `Sent to GLPI and linked to ${r.computers.join(', ')}` : 'Sent to GLPI as a document'); } catch (er) { toast(er.message, true); }
      b.disabled = false;
    })),
    me.readOnly ? (x.text ? h('p', { style: 'white-space:pre-line' }, x.text) : null) : form([h('h3', { style: 'margin-top:16px' }, 'Explanation'), field('Title', name), field('Explanation', why, 'This text comes first in the report. What was recorded can\'t be changed.')], async () => {
      await api('PUT', `/incidents/${id}`, { title: name.value, text: why.value }); toast('Report saved'); d.close(); changed();
    }, 'Save')]);
  d.classList.add('wide');
}

export const incidentsPage = {
  open(el) {
    let gone = false, last = '';
    const load = async () => {
      let l;
      try { l = await api('GET', '/incidents'); } catch (e) { if (!gone) swap(el, h('p', { class: 'fail' }, sentence(e.message))); return; }
      const key = JSON.stringify(l);
      if (gone || key === last) return;
      last = key;
      el.replaceChildren(panel('Incident reports', h('div', {}, h('div', { class: 'in' }, h('p', { class: 'lead' }, 'A report explains later why something went wrong, for example that the power provider had an interruption. It has the entries of the timeline, the measured values and your explanation, as a PDF, on paper or in GLPI.')),
        table(['Title', 'From', 'To', 'Made by', 'Made', ''], l.map(x => h('tr', { class: 'go', onclick: e => { if (!e.target.closest('.btn')) openReport(x.id, load); } }, h('td', {}, h('button', { type: 'button', class: 'lnk', 'aria-haspopup': 'dialog' }, x.title)), h('td', {}, when(x.from)), h('td', {}, when(x.to)), h('td', {}, x.by), h('td', {}, when(x.at)), h('td', {}, me.readOnly ? null : button('Delete', async () => {
          if (!await confirmBox(`Delete ${x.title}`, 'The report with everything that it has recorded is deleted for good.', 'Delete', true)) return;
          try { await api('DELETE', `/incidents/${x.id}`); load(); } catch (e) { toast(e.message, true); }
        }, 'danger')))), 'No report was made yet.')), me.readOnly ? null : button('Make a report', () => makeReport(Date.now() - 3600e3, Date.now(), ''), 'primary')));
    };
    window.addEventListener('incidents', load);
    load();
    return { update() {}, close() { gone = true; window.removeEventListener('incidents', load); } };
  },
};
