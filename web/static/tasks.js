// The task list below every page, and the window with what a task did.
import { swap, h, api, toast, sentence, button, modal, table, list, when, duration, select, check, number, field, form } from './ui.js';
import { drawer } from './drawers.js';

const words = { running: 'Running', passed: 'OK', failed: 'Failed', canceled: 'Canceled', skipped: 'Skipped', waiting: 'Waiting' };
const mark = state => h('i', { class: 'mark ' + state, role: 'img', 'aria-label': words[state] || state });
const ended = t => t && !t.startsWith('0001');
const took = (a, b) => { const s = (new Date(b) - new Date(a)) / 1000; return s < 10 ? `${s.toFixed(1)} s` : s < 60 ? `${Math.round(s)} s` : s < 3600 ? `${Math.floor(s / 60)} min ${Math.round(s % 60)} s` : duration(s); };
const nodeName = (t, state) => {
  if (!t.client) return 'Server';
  const name = state?.clients.find(c => c.id === t.client)?.name || t.node;
  return name ? `${t.client} (${name})` : String(t.client);
};
const result = t => t.state === 'failed' ? 'Failed: ' + sentence(t.error || 'unknown reason') : words[t.state] || t.state;
const progress = t => h('div', { class: 'going' },
  t.percent ? h('span', { class: 'num' }, `${Math.floor(t.percent)}%`) : null,
  h('span', { class: 't', role: 'progressbar', 'aria-valuenow': t.percent ? Math.floor(t.percent) : undefined, 'aria-label': 'Progress' }, h('span', { class: 'f' + (t.percent ? '' : ' any'), style: t.percent ? `width:${t.percent}%` : '' })),
  t.step ? h('span', { class: 'at', title: t.step }, t.step) : null);

const store = { get: k => { try { return localStorage.getItem(k); } catch { return null; } }, set: (k, v) => { try { localStorage.setItem(k, v); } catch { /* private window */ } } };

const columns = [
  ['Start time', t => t.start, true], ['End time', t => ended(t.end) ? t.end : '~', true], ['Node', t => t.client], ['User name', t => t.user.toLowerCase()],
  ['Description', t => t.what.toLowerCase()], ['Result', t => ['running', 'failed', 'canceled', 'passed'].indexOf(t.state)],
];

// taskHistory is the page with the tasks of a client, or of one VM, container or service: guest is 'vm:' and its ID, 'ct:...' or 'svc:...'.
// Client 0 is the server.
export const taskHistory = (client, guest) => ({
  open(el) {
    let state = null, older = [], more = null, first = null, busy = false, gone = false;
    const q = before => `/tasks?${new URLSearchParams({ client: Math.max(0, client), ...(guest ? { guest } : {}), ...(before ? { before } : {}) })}`;
    const draw = () => {
      if (!first || !state) return;
      const ids = new Set(first.tasks.map(t => t.id)), l = [...first.tasks, ...older.filter(t => !ids.has(t.id))], name = guest?.startsWith('vm:') ? 'VM' : guest?.startsWith('ct:') ? 'container' : guest ? 'service' : '';
      swap(el, h('section', { class: 'panel' }, h('header', {}, h('h3', {}, 'Task history')), h('div', { class: 'scroll' }, h('table', {}, h('thead', {}, h('tr', {}, ['Start time', 'Description', 'User name', 'Took', 'Result'].map(x => h('th', {}, x)))),
        h('tbody', {}, l.length ? l.map(t => h('tr', { class: 'go', onclick: () => taskWindow(t.id, state, swap) }, h('td', { style: 'white-space:nowrap' }, when(t.start)), h('td', {}, h('button', { type: 'button', class: 'lnk', 'data-k': t.id, 'aria-haspopup': 'dialog' }, t.what)), h('td', {}, t.user),
          h('td', { style: 'white-space:nowrap' }, t.state === 'running' ? progress(t) : took(t.start, t.end)), h('td', {}, h('span', { class: 'st' + (t.state === 'failed' ? ' fail' : '') }, mark(t.state), h('span', { class: 'why' }, result(t))))))
          : h('tr', {}, h('td', { colspan: 5, class: 'muted' }, guest ? `Nothing was done with this ${name} yet.` : 'Nothing has been done yet.')))))),
      more ?? first.more ? button('Load older tasks', async () => {
        try { const d = await api('GET', q(l.filter(t => t.state !== 'running').at(-1)?.id)); older = [...l, ...d.tasks]; more = d.more; draw(); } catch (e) { toast(e.message, true); }
      }, '', { 'data-k': 'older' }) : null,
      guest ? h('p', { class: 'muted' }, `Tasks from before version 1.14 don't say which ${name} they were for. They are in the history of ${client > 0 ? 'the PC' : 'the server'}.`) : null);
    };
    return {
      async update(s) {
        state = s; draw();
        if (busy) return;
        busy = true;
        try { const d = await api('GET', q()); if (!gone) { first = d; draw(); } } catch (e) { if (!first && !gone) swap(el, h('p', { class: 'fail' }, sentence(e.message))); }
        busy = false;
      },
      close() { gone = true; },
    };
  },
});

// tasksPanel is the drawer at the bottom with the list. Closed, it is one line with the latest task.
export function tasksPanel() {
  let state = null, sort = { by: 0, down: true }, found = null, older = [], more = null, asked = 0, known = '', timer = 0;
  const search = h('input', { type: 'search', placeholder: 'Search', 'aria-label': 'Search the tasks', oninput: () => { clearTimeout(timer); timer = setTimeout(filter, 250); } });
  const who = h('select', { 'aria-label': 'Node', onchange: () => filter() });
  const how = select('', [['', 'Any result'], ['running', 'Running'], ['failed', 'Failed'], ['passed', 'OK'], ['canceled', 'Canceled']], { 'aria-label': 'Result', onchange: () => filter() });
  const people = check('Hide what the server does by itself', false, { onchange: () => filter() });
  const rows = h('div', { class: 'rows', tabindex: 0, 'aria-label': 'Task list' });
  const brief = h('div', { class: 'brief' });
  const root = h('section', { class: 'log', 'aria-label': 'Tasks' }, brief,
    h('div', { class: 'logbar' }, h('h2', {}, 'Tasks'), search, who, how, people, h('span', { class: 'sp' }), button('Keep for...', () => limits(state), 'small')), rows);
  const pull = drawer(root, { key: 'orch-log', side: 'bottom', name: 'the task list', size: [190, 110, 0.75], closed: 32, shut: innerWidth <= 760, changed: () => { short(); draw(); } });
  // short draws the line of the closed drawer. A task that failed stays there, in red, until somebody opens the drawer.
  function short() {
    if (!state) return;
    const last = state.tasks.reduce((a, t) => ended(t.end) && t.end > a ? t.end : a, ''), seen = store.get('orch-log-seen');
    if (!pull.shut || seen === null) store.set('orch-log-seen', last);
    const run = state.tasks.filter(t => t.state === 'running' && !t.parent), bad = pull.shut && seen !== null && state.tasks.find(t => t.state === 'failed' && ended(t.end) && t.end > seen), t = bad || run[0] || state.tasks[0];
    root.classList.toggle('alarm', !!bad);
    swap(brief, t ? [h('button', { type: 'button', class: 'latest', 'data-k': 'latest', title: 'Show this task', onclick: () => taskWindow(t.id, state, swap) }, mark(t.state), h('span', { class: 'what' }, t.what, t.client ? h('span', { class: 'far' }, ` on ${nodeName(t, state)}`) : null), h('b', {}, t.state === 'running' ? t.percent ? `${Math.floor(t.percent)}%` : 'Running' : result(t))),
      run.length > (t.state === 'running' ? 1 : 0) ? h('span', { class: 'far' }, `${run.length} tasks are running`) : null, h('span', { class: 'when far' }, when(t.start))] : h('span', {}, 'Nothing has been done yet'));
  }

  const query = () => {
    const q = new URLSearchParams();
    if (search.value.trim()) q.set('q', search.value.trim());
    if (who.value) q.set('client', who.value);
    if (how.value) q.set('state', how.value);
    if (people.input.checked) q.set('people', '1');
    return q;
  };
  async function load() {
    const q = query(), n = ++asked;
    if (![...q].length) { found = null; return; }
    const d = await api('GET', '/tasks?' + q).catch(() => null);
    if (d && n === asked) { found = d; draw(); }
  }
  function filter() { older = []; more = null; found = null; load(); draw(); }
  async function loadOlder() {
    const l = all().filter(t => t.state !== 'running'), q = query();
    const last = l.reduce((a, t) => !a || t.start < a.start ? t : a, null);
    if (last) q.set('before', last.id);
    try {
      const d = await api('GET', '/tasks?' + q);
      older = [...older, ...d.tasks]; more = d.more; draw();
    } catch (e) { toast(e.message, true); }
  }
  const first = () => [...query()].length ? found?.tasks || [] : state.tasks;
  // A new task pushes the last one off the first page, so it is kept with the older ones.
  let page = [];
  function all() {
    const now = first(), ids = new Set(now.map(t => t.id));
    if (older.length) older = [...page.filter(t => !ids.has(t.id) && !older.some(o => o.id === t.id) && t.state !== 'running'), ...older];
    page = now;
    return [...now, ...older.filter(t => !ids.has(t.id))];
  }
  const sortBy = i => { sort = { by: i, down: sort.by === i ? !sort.down : !!columns[i][2] }; draw(); };

  function draw() {
    if (!state) return;
    let l = all();
    const key = columns[sort.by][1];
    if (sort.by || !sort.down) l = l.toSorted((a, b) => { const x = key(a), y = key(b); return (x < y ? -1 : x > y ? 1 : a.start < b.start ? 1 : -1) * (sort.down ? -1 : 1); });
    const rest = more ?? ([...query()].length ? !!found?.more : first().filter(t => t.state !== 'running').length >= 100);
    swap(rows, h('table', {}, h('thead', {}, h('tr', {}, columns.map(([name], i) => h('th', { 'aria-sort': sort.by === i ? (sort.down ? 'descending' : 'ascending') : undefined },
      h('button', { type: 'button', class: 'sort', 'data-k': 'sort' + i, onclick: () => sortBy(i) }, name, sort.by === i ? h('span', { 'aria-hidden': 'true' }, sort.down ? ' ▾' : ' ▴') : null))))),
    h('tbody', {}, l.length ? l.map(t => h('tr', { class: 'go', onclick: () => taskWindow(t.id, state, swap) },
      h('td', { class: 'num' }, when(t.start)), h('td', { class: 'num' }, t.state === 'running' ? progress(t) : when(t.end)), h('td', { class: 'node' }, nodeName(t, state)), h('td', {}, t.user),
      h('td', {}, h('button', { type: 'button', class: 'lnk', 'data-k': t.id, 'aria-haspopup': 'dialog' }, t.what)),
      h('td', { class: t.state === 'failed' ? 'fail' : '' }, h('span', { class: 'st' + (t.state === 'failed' ? ' fail' : '') }, mark(t.state), h('span', { class: 'why' }, result(t))))))
      : h('tr', {}, h('td', { colspan: 6, class: 'muted' }, [...query()].length ? (found ? 'No task matches.' : 'Searching...') : 'Nothing has been done yet.')))),
    rest && l.length ? h('div', { class: 'older' }, button('Load older tasks', loadOlder, 'small', { 'data-k': 'older' })) : null);
  }
  return {
    node: root,
    update(s) {
      state = s;
      const names = JSON.stringify(s.clients.map(c => [c.id, c.name]));
      if (names !== known) {
        const v = who.value;
        known = names;
        who.replaceChildren(h('option', { value: '' }, 'All nodes'), h('option', { value: '0' }, 'Server'), ...s.clients.map(c => h('option', { value: c.id }, `${c.id} (${c.name})`)));
        who.value = v;
        if (who.selectedIndex < 0) who.value = '';
      }
      short();
      if (pull.shut) return;
      if ([...query()].length) load();
      draw();
    },
  };
}

function limits(state) {
  const l = state?.taskLimits || { days: 90, mb: 200 };
  const days = number(l.days, { min: 1, max: 3650, required: true }), mb = number(l.mb, { min: 10, max: 100000, required: true });
  const d = modal('How long tasks are kept', form([
    field('Days', days), field('At most (MB)', mb, 'When the space is used up, the oldest days are deleted first. On a small drive the server keeps less, so that the settings always have room.'),
  ], async () => { await api('PUT', '/task-limits', { days: Number(days.value), mb: Number(mb.value) }); toast('Saved'); d.close(); }));
}

// Without https a browser has no clipboard for pages, so there is the old way too.
async function copy(s, near) {
  try { await navigator.clipboard.writeText(s); }
  catch {
    const t = h('textarea', { style: 'position:fixed;opacity:0' });
    t.value = s;
    near.append(t); t.select();
    const ok = document.execCommand('copy');
    t.remove();
    if (!ok) { toast('The browser did not allow copying', true); return; }
  }
  toast('Copied');
}

// taskWindow shows the details of a task, and follows one that runs.
export function taskWindow(id, state, swap) {
  const open = new Map(), parts = []; // what the user opened or closed, and one element for each step
  let data = null, timer = 0, shown = false;
  const head = h('div'), body = h('div', { class: 'did' }), kids = h('div'), foot = h('div', { class: 'actions' });
  const d = modal('Task', [head, body, kids, foot]);
  d.classList.add('task');
  d.addEventListener('close', () => clearTimeout(timer));
  const title = d.querySelector('h2');

  const fold = (key, normal) => ({ is: open.get(key) ?? normal, flip: () => { open.set(key, !(open.get(key) ?? normal)); draw(); } });
  const command = (c, i, step) => {
    const bad = c.done && c.error, k = c.id, f = fold(k, !!bad || !c.done || step.commands.length === 1);
    return h('li', { class: 'cmd' + (bad ? ' bad' : ''), 'data-cmd': k },
      h('div', { class: 'line1' }, mark(!c.done ? 'running' : bad ? 'failed' : 'passed'), h('code', {}, c.line),
        h('button', { type: 'button', class: 'btn small', 'data-k': 'copy' + k, onclick: () => copy(c.line, d) }, 'Copy')),
      h('div', { class: 'meta' }, new Date(c.at).toLocaleTimeString(), ' · ', c.where || 'Server', c.done ? ` · ${took(0, c.ms)}` : '',
        c.output ? [' · ', h('button', { type: 'button', class: 'lnk', 'data-k': 'out' + k, 'aria-expanded': String(f.is), onclick: f.flip }, f.is ? 'Hide output' : 'Show output')] : c.done && !bad ? ' · no output' : ''),
      bad ? h('div', { class: 'fail' }, sentence(c.error)) : null,
      c.output && f.is ? h('pre', { class: 'out' }, c.output) : null);
  };
  const stepBody = s => [
    s.error && s.error !== data.task.error ? h('div', { class: 'fail' }, sentence(s.error)) : null,
    s.note ? h('pre', { class: 'out' }, s.note) : null,
    s.changes?.length ? table(['Setting', 'From', 'To'], s.changes.map(c => h('tr', {}, h('td', {}, c.what.replace(/^client › /, '')), h('td', { class: 'muted' }, c.from || '-'), h('td', {}, c.to || '-')))) : null,
    s.commands?.length ? h('ol', { class: 'cmds' }, s.commands.map((c, i) => command(c, i, s))) : null,
  ];
  function step(s, i) {
    const inside = s.note || s.changes?.length || s.commands?.length || s.error, named = data.steps.filter(x => x.name).length;
    if (!s.name) return inside ? h('section', { class: 'step0' }, stepBody(s)) : h('span');
    const f = fold('step' + i, s.state === 'failed' || s.state === 'running' || named === 1);
    const n = s.commands?.length || 0;
    return h('section', { class: 'step ' + s.state },
      h('button', { type: 'button', class: 'stephead', 'data-k': 'step' + i, 'aria-expanded': inside ? String(f.is) : undefined, disabled: !inside, onclick: f.flip },
        mark(s.state), h('span', { class: 'name' }, s.name), h('span', { class: 'muted' }, n ? `${n} ${n === 1 ? 'command' : 'commands'}` : '', n && ended(s.start) && ended(s.end) ? ', ' : '',
          ended(s.start) && ended(s.end) ? took(s.start, s.end) : s.state === 'skipped' || s.state === 'waiting' ? words[s.state] : '')),
      inside && f.is ? h('div', { class: 'stepin' }, stepBody(s)) : null);
  }
  const commands = () => data.steps.flatMap(s => s.commands || []);

  function draw() {
    const t = data.task, on = t.state === 'running';
    title.textContent = t.what;
    const link = t.ref?.startsWith('deploy:') && on ? h('a', { href: `#client/${t.client}`, onclick: () => d.close() }, 'To cancel, open the client') : null;
    swap(head, list([
      ['Status', h('span', { class: 'st' + (t.state === 'failed' ? ' fail' : '') }, mark(t.state), h('span', {}, result(t)))],
      on ? ['Progress', progress(t)] : null,
      ['Node', nodeName(t, state)], ['User name', t.user], ['Started', when(t.start)], on ? ['Runs for', took(t.start, new Date())] : ['Ended', `${when(t.end)}, after ${took(t.start, t.end)}`],
      t.parent ? ['Part of', h('button', { type: 'button', class: 'lnk', 'data-k': 'parent', onclick: () => { d.close(); taskWindow(t.parent, state, swap); } }, 'Open the task that started this one')] : null,
    ]));
    if (!data.steps.some(s => s.name || s.commands?.length || s.changes?.length || s.note)) swap(body, h('p', { class: 'muted' }, on ? 'No command has run yet.' : 'This needed no commands.'));
    else {
      if (!parts.length) body.replaceChildren();
      data.steps.forEach((s, i) => {
        if (!parts[i]) body.append(parts[i] = h('div'));
        swap(parts[i], step(s, i));
      });
      while (parts.length > data.steps.length) parts.pop().remove();
    }
    swap(kids, data.children.length ? h('div', {}, h('h3', {}, 'Started by this task'), table(['Node', 'Description', 'Result'], data.children.map(c => h('tr', { class: 'go', onclick: () => { d.close(); taskWindow(c.id, state, swap); } },
      h('td', {}, nodeName(c, state)), h('td', {}, h('button', { type: 'button', class: 'lnk', 'data-k': c.id }, c.what)), h('td', {}, h('span', { class: 'st' + (c.state === 'failed' ? ' fail' : '') }, mark(c.state), h('span', {}, c.state === 'running' && c.percent ? `${Math.floor(c.percent)}%` : result(c)))))))) : null);
    const n = commands().length;
    swap(foot, link, t.canStop ? button('Stop', stop, 'danger', { 'data-k': 'stop' }) : null,
      n ? button(n === 1 ? 'Copy the command' : `Copy all ${n} commands`, () => copy(commands().map(c => c.line).join('\n') + '\n', d), '', { 'data-k': 'all' }) : null,
      h('a', { class: 'btn', href: `api/tasks/${t.id}/file`, download: `task-${t.id}.txt`, 'data-k': 'file' }, 'Save as file'));
  }
  async function stop() {
    try { await api('POST', `/tasks/${id}/stop`); toast('Stopping'); } catch (e) { toast(e.message, true); }
    load();
  }
  async function load() {
    clearTimeout(timer);
    try {
      data = await api('GET', '/tasks/' + id);
      if (!d.isConnected) return;
      draw();
      if (!shown && data.task.state === 'failed') {
        const s = data.steps.findLast(x => x.state === 'failed' && x.commands?.length) || data.steps.findLast(x => x.commands?.some(c => c.error));
        const c = s?.commands.findLast(x => x.error);
        if (c) { open.set('step' + data.steps.indexOf(s), true); draw(); d.querySelector(`[data-cmd="${c.id}"]`)?.scrollIntoView({ block: 'center' }); }
      }
      shown = true;
      if (data.task.state !== 'running' && !data.children.some(c => c.state === 'running')) return;
    } catch (e) {
      if (e.status) { swap(head, h('p', { class: 'fail' }, sentence(e.message))); return; }
    }
    if (d.isConnected) timer = setTimeout(load, 1000);
  }
  load();
}
