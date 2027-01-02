// The form of a maintenance routine, made for a phone: the last values beside each field, a grid for batteries,
// pictures, and a draft that survives closing the page.
import { h, toast, sentence, button, panel, field, text, select, check, modal, when } from './ui.js';
import { pictureInput } from './pictures.js';
import { keep, drop, send, newID } from './outbox.js';

// read takes 12.5 and 12,5, and ignores a unit behind it. It returns null for nothing and NaN for what is not a number.
export const read = v => { v = String(v ?? '').trim().replace(/\s/g, '').replace('−', '-').replace(',', '.'); if (!v) return null; const m = v.match(/^([+-]?(\d+\.?\d*|\.\d+)(e[+-]?\d+)?)[^\d]*$/i); return m ? Number(m[1]) : NaN; };
export const shown = (v, unit = '') => `${Number(v.toFixed(3)).toLocaleString([], { maximumFractionDigits: 3 })}${unit === '%' ? '%' : unit ? ' ' + unit : ''}`;
export const day = d => new Date(/^\d{4}-\d\d-\d\d$/.test(d) ? d + 'T12:00' : d).toLocaleDateString([], { year: 'numeric', month: 'short', day: 'numeric' });
export const answer = v => v.number != null ? shown(v.number, v.unit) : v.kind === 'yes' ? (v.text === 'yes' ? 'Yes' : 'No') : v.kind === 'date' ? day(v.text) : v.text;
export const limits = f => f.low != null && f.high != null ? `${shown(f.low)} to ${shown(f.high, f.unit)}` : f.low != null ? `at least ${shown(f.low, f.unit)}` : f.high != null ? `at most ${shown(f.high, f.unit)}` : '';
export const MEASURES = { conductance: ['Conductance', 'S'], resistance: ['Resistance', 'mΩ'] };
const out = (v, f) => v !== null && !Number.isNaN(v) && (f.low != null && v < f.low || f.high != null && v > f.high);
const local = t => { const d = new Date(t); d.setMinutes(d.getMinutes() - d.getTimezoneOffset()); return d.toISOString().slice(0, 16); };
const store = (k, v) => { try { if (v === undefined) return JSON.parse(localStorage.getItem(k)); v === null ? localStorage.removeItem(k) : localStorage.setItem(k, JSON.stringify(v)); } catch { /* then there is no draft */ } return null; };

// reference is what a battery is compared with: what its maker says, or its first value since it is there. Like firstOf in maintainlog.go.
export function reference(string, n, measure, entries) {
  if (string.maker) return string.maker;
  const since = string.replaced?.[n] ? new Date(string.replaced[n]) : 0;
  for (let i = entries.length - 1; i >= 0; i--) { // the newest comes first
    const x = entries[i];
    if (x.battery?.measure !== measure || new Date(x.at) < since) continue;
    const c = x.strings?.find(s => s.id === string.id)?.cells.find(c => c.n === n);
    if (c?.value > 0) return c.value;
  }
  return null;
}
export const percent = (v, ref, measure) => Math.round((measure === 'resistance' ? ref / v : v / ref) * 1000) / 10;

// choose is a row of big buttons, of which one is pressed.
function choose(options, value, onchange) {
  let now = value;
  const el = h('div', { class: 'choose', role: 'radiogroup' });
  const draw = () => [...el.children].forEach(b => { const on = b.dataset.v === now; b.setAttribute('aria-checked', String(on)); });
  el.append(...options.map(([v, label]) => h('button', { type: 'button', role: 'radio', class: 'btn', 'data-v': v, onclick: () => { now = now === v ? '' : v; draw(); onchange(); } }, label)));
  draw();
  return { el, get: () => now || '' };
}

// ---- batteries ----

const COLUMNS = [['value', ''], ['volts', 'V'], ['temp', '°C']];

// batteryGrid is for fast typing: Enter goes down, and a block that was copied from a spreadsheet can be pasted.
function batteryGrid(equipment, check, entries, old, onchange) {
  const [what, unit] = MEASURES[check.measure], grids = [];
  const box = h('div');
  for (const s of equipment.strings || []) {
    const had = old?.find(x => x.id === s.id), cells = new Map(had?.cells.map(c => [c.n, c])), before = entries.find(x => x.strings?.some(y => y.id === s.id))?.strings.find(y => y.id === s.id), was = new Map(before?.cells.map(c => [c.n, c]));
    const one = (label, k, hint) => { const i = text(had?.[k] ?? '', { inputmode: 'decimal', 'aria-label': `${s.name}: ${label}`, oninput: onchange }); return { i, k, el: h('label', {}, h('span', {}, label), i, h('span', { class: 'hint' }, hint)) }; };
    const head = [one('String, V', 'volts', before?.volts != null ? `Last ${shown(before.volts)}` : ' '), one('Float current, A', 'amps', before?.amps != null ? `Last ${shown(before.amps)}` : ' '), one('Room, °C', 'room', before?.room != null ? `Last ${shown(before.room)}` : ' ')];
    const rows = [];
    for (let n = 1; n <= s.count; n++) {
      const ref = reference(s, n, check.measure, entries), c = cells.get(n), l = was.get(n), say = h('td', { class: 'num say' });
      const inputs = COLUMNS.map(([k, u], col) => text(c?.[k] ?? '', { inputmode: 'decimal', autocomplete: 'off', 'aria-label': `${s.name}, battery ${n}, ${k === 'value' ? what : k === 'volts' ? 'voltage' : 'temperature'}`, placeholder: l?.[k] != null ? shown(l[k]) : '', 'data-n': n, 'data-c': col, oninput: () => { judge(); onchange(); } }));
      const judge = () => {
        const v = read(inputs[0].value), bad = inputs.some(i => Number.isNaN(read(i.value)));
        let level = bad ? 'bad' : '', t = bad ? 'Not a number' : '';
        if (!bad && v > 0) {
          const p = ref ? percent(v, ref, check.measure) : null;
          t = p === null ? 'First value' : `${shown(p)}%`; level = p === null ? '' : p < check.bad ? 'bad' : p < check.warn ? 'warn' : '';
        }
        const o = out(read(inputs[1].value), check);
        if (o) { level = 'bad'; t = t ? t + ', voltage' : 'Voltage'; }
        say.textContent = t; say.className = 'num say ' + level;
      };
      judge();
      rows.push({ n, inputs, judge, el: h('tr', {}, h('th', { scope: 'row' }, n), inputs.map(i => h('td', {}, i)), say) });
    }
    const put = (r, c, v) => { const x = rows[r]?.inputs[c]; if (x) { x.value = v; rows[r].judge(); } };
    const tab = h('table', { class: 'cells' }, h('thead', {}, h('tr', {}, h('th', {}, 'No.'), h('th', {}, `${what}, ${unit}`), h('th', {}, 'Volts'), h('th', {}, '°C'), h('th', { class: 'num' }, 'Of new'))), h('tbody', {}, rows.map(r => r.el)));
    tab.addEventListener('keydown', e => {
      const n = Number(e.target.dataset.n), c = Number(e.target.dataset.c), to = { Enter: 1, ArrowDown: 1, ArrowUp: -1 }[e.key];
      if (!to || !n) return;
      e.preventDefault();
      // At the end of a column, Enter goes on at the top of the next one that is used.
      const next = rows[n - 1 + to]?.inputs[c] || (e.key === 'Enter' ? rows[0].inputs[c + 1] : null);
      next?.focus(); next?.select();
    });
    tab.addEventListener('paste', e => {
      const t = e.clipboardData.getData('text'), lines = t.replace(/\r/g, '').replace(/\n$/, '').split('\n');
      if (!e.target.dataset.n || lines.length === 1 && !t.includes('\t')) return;
      e.preventDefault();
      lines.forEach((l, i) => l.split('\t').forEach((v, k) => put(Number(e.target.dataset.n) - 1 + i, Number(e.target.dataset.c) + k, v.trim())));
      onchange();
    });
    const count = h('span', { class: 'muted' }), d = h('details', { open: equipment.strings.length === 1 || !!had }, h('summary', {}, h('strong', {}, s.name), ' ', count), h('div', { class: 'stringhead' }, head.map(x => x.el)), h('div', { class: 'scroll' }, tab));
    box.append(d);
    grids.push({ s, d, rows, put, head,
      sync() { const n = rows.filter(r => r.inputs.some(i => i.value.trim())).length; count.textContent = `${n} of ${s.count} batteries`; },
      get() {
        const c = [];
        for (const r of rows) {
          const v = r.inputs.map(i => read(i.value));
          if (v.some(Number.isNaN)) { d.open = true; r.inputs.find(i => Number.isNaN(read(i.value))).focus(); throw new Error(`${s.name}, battery ${r.n}: that is not a number`); }
          if (v.some(x => x !== null)) c.push({ n: r.n, ...Object.fromEntries(COLUMNS.map(([k], i) => [k, v[i]]).filter(x => x[1] !== null)) });
        }
        const o = { id: s.id, cells: c };
        for (const x of head) { const v = read(x.i.value); if (Number.isNaN(v)) { d.open = true; x.i.focus(); throw new Error(`${s.name}: that is not a number`); } if (v !== null) o[x.k] = v; }
        return c.length ? o : null;
      },
      raw: () => ({ head: head.map(x => x.i.value), cells: rows.map(r => r.inputs.map(i => i.value)) }),
      fill(r) { head.forEach((x, i) => { x.i.value = r.head[i] ?? ''; }); r.cells.forEach((l, i) => l.forEach((v, k) => put(i, k, v))); if (r.cells.some(l => l.some(Boolean))) d.open = true; } });
  }
  const sync = () => grids.forEach(g => g.sync());
  sync();
  return { el: h('div', {}, h('div', { class: 'line' }, button('Import a file from the tester', () => importFile(equipment, check, grids, () => { sync(); onchange(); }))), box), sync,
    get: () => grids.map(g => g.get()).filter(Boolean), raw: () => grids.map(g => [g.s.id, g.raw()]), fill: l => { for (const [id, r] of l || []) grids.find(g => g.s.id === id)?.fill(r); sync(); } };
}

// sheet reads a text with columns, as testers and spreadsheets write it.
export function sheet(t) {
  t = t.replace(/^\ufeff/, '');
  const first = t.split(/\r?\n/).slice(0, 20).join('\n'), count = c => first.split(c).length, sep = ['\t', ';', ','].reduce((a, b) => count(b) > count(a) ? b : a);
  const rows = [[]];
  let cell = '', quoted = false;
  for (let i = 0; i < t.length; i++) {
    const c = t[i];
    if (quoted) { if (c !== '"') cell += c; else if (t[i + 1] === '"') { cell += c; i++; } else quoted = false; }
    else if (c === '"' && !cell) quoted = true;
    else if (c === sep) { rows.at(-1).push(cell.trim()); cell = ''; }
    else if (c === '\n') { rows.at(-1).push(cell.trim()); cell = ''; rows.push([]); }
    else if (c !== '\r') cell += c;
  }
  rows.at(-1).push(cell.trim());
  return rows.filter(r => r.some(Boolean));
}

const GUESS = { n: /^(no|nr|#|n|cell|battery|batt|jar|unit|id)\b|number|cell ?(no|#|id)/i, string: /string|strg|bank/i, value: /conduct|siemens|mhos?|\bS\b|resist|imped|ohm|Ω/i, volts: /volt|\bV(dc)?\b/i, temp: /temp|°|\b[CF]\b/i };

// guessColumns finds the line with the names of the columns, and which column is what.
export function guessColumns(rows) {
  let head = -1, best = 0, map = {};
  rows.slice(0, 40).forEach((r, i) => {
    const m = {}, used = new Set();
    for (const k of ['string', 'value', 'volts', 'temp', 'n']) { const c = r.findIndex((v, j) => !used.has(j) && Number.isNaN(read(v) ?? NaN) && GUESS[k].test(v)); if (c >= 0) { m[k] = c; used.add(c); } }
    if (Object.keys(m).length > best && ('value' in m || 'volts' in m)) { best = Object.keys(m).length; head = i; map = m; }
  });
  if (head < 0 && rows.length && rows[0].length > 1) map = { n: 0, value: 1, ...(rows[0].length > 2 ? { volts: 2 } : {}) };
  return { head, map };
}

function importFile(equipment, check, grids, done) {
  const pick = h('input', { type: 'file', accept: '.csv,.txt,.tsv,text/*', hidden: true, onchange: async () => {
    const f = pick.files[0];
    if (!f) return;
    const b = new Uint8Array(await f.arrayBuffer()), utf16 = b[0] === 0xff && b[1] === 0xfe;
    let t;
    try { t = new TextDecoder(utf16 ? 'utf-16le' : 'utf-8', { fatal: true }).decode(b); } catch { t = new TextDecoder('windows-1252').decode(b); }
    if (/[\0]/.test(t)) { toast('This is not a text file. Export the values from the tester\'s program as CSV', true); return; }
    const rows = sheet(t), { head, map } = guessColumns(rows), wide = Math.max(0, ...rows.map(r => r.length)), names = rows[head] || [];
    const columns = [['', 'Not in the file'], ...Array.from({ length: wide }, (_, i) => [String(i), names[i] || `Column ${i + 1}`])], sel = k => select(map[k] === undefined ? '' : String(map[k]), columns, { onchange: () => look() });
    const c = { n: sel('n'), string: sel('string'), value: sel('value'), volts: sel('volts'), temp: sel('temp') }, which = select(grids[0].s.id, grids.map(g => [g.s.id, g.s.name])), F = select('C', [['C', '°C'], ['F', '°F']], { onchange: () => look() });
    const box = h('div', { class: 'scroll' }), note = h('p', { class: 'hint' });
    let found = [];
    const look = () => {
      const at = k => c[k].value === '' ? -1 : Number(c[k].value);
      let count = new Map();
      found = rows.slice(head + 1).map(r => {
        const g = at('string') >= 0 ? grids.find(x => x.s.name.toLowerCase() === (r[at('string')] || '').toLowerCase()) || grids[(read(r[at('string')]) || 0) - 1] : grids.find(x => x.s.id === which.value);
        const v = k => { const n = at(k) >= 0 ? read(r[at(k)]) : null; return Number.isNaN(n) ? null : n; };
        if (!g || v('value') === null && v('volts') === null) return null;
        const n = at('n') >= 0 ? Number((r[at('n')] || '').match(/\d+/)?.[0]) : (count.get(g) || 0) + 1;
        count.set(g, n);
        const temp = v('temp');
        return n >= 1 && n <= g.s.count ? { g, n, value: v('value'), volts: v('volts'), temp: temp === null ? null : F.value === 'F' ? Math.round((temp - 32) / .18) / 10 : temp } : null;
      }).filter(Boolean);
      which.closest('.row').hidden = at('string') >= 0;
      box.replaceChildren(h('table', {}, h('thead', {}, h('tr', {}, ['String', 'No.', MEASURES[check.measure][0], 'Volts', '°C'].map(x => h('th', {}, x)))), h('tbody', {}, found.slice(0, 6).map(x => h('tr', {}, h('td', {}, x.g.s.name), h('td', {}, x.n), h('td', {}, x.value ?? ''), h('td', {}, x.volts ?? ''), h('td', {}, x.temp ?? ''))))));
      note.textContent = found.length ? `${found.length} batteries found.${found.length > 6 ? ' These are the first 6.' : ''}` : 'No batteries found. Choose the columns above.';
      go.disabled = !found.length;
    };
    const go = button('Use these values', () => {
      for (const x of found) { [x.value, x.volts, x.temp].forEach((v, k) => { if (v !== null) x.g.put(x.n - 1, k, String(v)); }); x.g.d.open = true; }
      d.close(); toast(`${found.length} batteries filled in. Look through them, then save`); done();
    }, 'primary');
    const whichRow = field('String', which);
    which.onchange = look;
    const d = modal(f.name, h('form', { onsubmit: e => e.preventDefault() }, field('Battery number', c.n), field('String column', c.string), whichRow, field(MEASURES[check.measure][0], c.value, `In ${MEASURES[check.measure][1]}.`), field('Voltage', c.volts), field('Temperature', h('div', { class: 'line', style: 'margin:0' }, c.temp, F)), box, note, h('div', { class: 'actions' }, button('Cancel', () => d.close()), go)));
    look();
  } });
  pick.click();
}

// ---- the form ----

// fillForm makes the page. entry is there when something is corrected, and routine is null for a note.
// done gets what was saved, or null when it waits for the server.
export function fillForm({ data, equipment, routine, entries, entry, done, cancel }) {
  const key = `orch-draft:${data.account}:${entry?.id || routine?.id || 'note-' + equipment.id}`, draft = store(key) || {};
  const last = data.equipment.find(e => e.id === equipment.id)?.values || [], started = Date.now(), values = new Map();
  let fields = routine?.fields || [];
  if (entry) { // as it was then, and what came to the form later
    const own = (entry.values || []).map(v => ({ id: v.field, ...v }));
    fields = [...own, ...fields.filter(f => !own.some(o => o.id === f.id)).map(f => ({ ...f, optional: true }))];
  }
  let timer = 0;
  const changed = () => { clearTimeout(timer); timer = setTimeout(save, 400); };
  const save = () => store(key, { at: started, values: Object.fromEntries([...values].map(([k, v]) => [k, v.raw()])), note: note.value, batteries: batteries?.raw() });

  const rows = fields.map(f => {
    const old = entry?.values?.find(v => v.field === f.id), was = !entry && last.find(v => v.routine === routine.id && v.field === f.id), start = draft.values?.[f.id] ?? (old ? old.number ?? old.text : '');
    const warn = h('div', { class: 'outside', role: 'status' });
    let el, raw, get;
    if (f.kind === 'number') {
      const i = text(start, { inputmode: f.low < 0 || f.high < 0 ? 'text' : 'decimal', oninput: () => { look(); changed(); } });
      const look = () => { const v = read(i.value); warn.textContent = Number.isNaN(v) ? 'That is not a number.' : out(v, f) ? `Outside the limits: ${limits(f)}.` : ''; };
      look(); el = h('div', { class: 'withunit' }, i, h('span', {}, f.unit || '')); raw = () => i.value;
      get = () => { const v = read(i.value); if (Number.isNaN(v)) { i.focus(); throw new Error(`${f.name}: that is not a number`); } return v === null ? null : { number: v }; };
    } else if (f.kind === 'yes' || f.kind === 'choice' && f.choices.length <= 4) {
      const look = () => { warn.textContent = (f.bad || []).includes(c.get()) ? 'This needs attention. Say more in the note.' : ''; };
      const c = choose(f.kind === 'yes' ? [['yes', 'Yes'], ['no', 'No']] : f.choices.map(x => [x, x]), start, () => { look(); changed(); });
      el = c.el; el.setAttribute('aria-label', f.name); raw = c.get; get = () => c.get() ? { text: c.get() } : null; look();
    } else {
      const i = f.kind === 'choice' ? select(start, [['', 'Choose'], ...f.choices.map(x => [x, x])], { onchange: changed }) : f.kind === 'date' ? h('input', { type: 'date', value: start, oninput: changed }) : h('textarea', { rows: 2, maxlength: 2000, class: 'words', oninput: changed });
      if (f.kind === 'text') i.value = start;
      el = f.kind === 'date' ? h('div', { class: 'line', style: 'margin:0' }, i, button('Today', () => { i.value = local(Date.now()).slice(0, 10); changed(); })) : i; raw = () => i.value; get = () => i.value.trim() ? { text: i.value.trim() } : null;
    }
    values.set(f.id, { raw, get: () => { const v = get(); if (!v && !f.optional) { (el.querySelector?.('input,button') || el).focus(); throw new Error(`${f.name} is missing`); } return v && { field: f.id, ...v }; } });
    const input = el.querySelector?.('input,select,textarea') || (el.matches('select,textarea') ? el : null);
    if (input) input.id = 'v-' + f.id;
    return h('div', { class: 'ask' }, h(input ? 'label' : 'div', { class: 'q', for: input?.id }, f.name, f.optional ? h('span', { class: 'muted' }, ' (optional)') : null), el, warn,
      h('div', { class: 'hint' }, [was && `Last: ${answer(was)}, ${day(was.at)}`, f.kind === 'number' && limits(f) && `Should be ${limits(f)}`, f.hint].filter(Boolean).map(t => h('div', {}, t))));
  });

  const note = h('textarea', { rows: 3, maxlength: 4000, class: 'words', 'aria-label': 'Note', oninput: changed });
  note.value = draft.note ?? entry?.note ?? '';
  const battery = entry ? entry.battery : routine?.battery, batteries = battery ? batteryGrid(equipment, battery, entries.filter(x => x.id !== entry?.id && (!entry || x.at < entry.at)), entry?.strings, () => { batteries.sync(); changed(); }) : null;
  if (draft.batteries) batteries?.fill(draft.batteries);
  const other = check(entry ? 'Change the time' : 'It was done at another time', false, { onchange: () => { at.hidden = !other.input.checked; } }), at = h('input', { type: 'datetime-local', value: local(entry ? entry.at : Date.now()), max: local(Date.now() + 864e5), hidden: true, 'aria-label': 'When it was done' });
  const by = data.account ? null : text(store('orch-person') || '', { maxlength: 60, autocomplete: 'name', required: true, spellcheck: 'false' }), why = entry ? text('', { maxlength: 500, required: true }) : null;
  const pics = entry ? null : pictureInput({ max: 8, onchange: () => {} });
  const err = h('p', { class: 'err', role: 'alert', hidden: true }), go = h('button', { type: 'submit', class: 'btn primary big' }, entry ? 'Save the correction' : 'Save');
  const id = newID();

  async function submit(e) {
    e.preventDefault();
    err.hidden = true;
    let body, x;
    try {
      body = { id: entry?.id || id, equipment: equipment.id, routine: entry ? entry.routine || '' : routine?.id || '', at: new Date(other.input.checked ? at.value : entry ? entry.at : Date.now()).toISOString(), by: by?.value.trim() || '', note: note.value.trim(), values: [...values.values()].map(v => v.get()).filter(Boolean), strings: batteries ? batteries.get() : [] };
      if (why) body.why = why.value.trim();
    } catch (x) { err.textContent = sentence(x.message === 'Invalid time value' ? 'Enter when it was done' : x.message); err.hidden = false; return; }
    if (by) store('orch-person', by.value.trim());
    go.disabled = true; go.textContent = 'Saving...';
    x = { id: entry ? newID() : id, entry: body.id, account: data.account, at: Date.now(), title: `${equipment.name}: ${routine?.name || entry?.name || 'Note'}`, method: entry ? 'PUT' : 'POST', path: entry ? `/maintenance/entries/${entry.id}` : '/maintenance/entries', body, pictures: (pics?.items() || []).map(p => ({ key: newID(4), what: p.what, blob: p.blob })) };
    try {
      await keep(x).catch(() => {}); // from here on it survives whatever happens to this page
      try { await send(x); } catch (f) {
        if (!x.sent && !(f.offline || f.status === 401 || f.status >= 500)) { await drop(x.id); throw f; } // something in the form is wrong
        store(key, null); clearTimeout(timer);
        toast(f.offline ? 'Saved on this device. It is sent when the server can be reached' : 'Saved on this device. ' + sentence(f.message), !f.offline);
        done(false); return;
      }
      store(key, null); clearTimeout(timer);
      toast(entry ? 'Correction saved' : 'Saved'); done(true);
    } catch (f) { err.textContent = sentence(f.message); err.hidden = false; }
    go.disabled = false; go.textContent = entry ? 'Save the correction' : 'Save';
  }
  const title = routine?.name || entry?.name || 'Note';
  const el = h('form', { class: 'fillin', novalidate: true, onsubmit: submit },
    draft.at ? h('div', { class: 'note' }, h('span', {}, `This is a draft from ${when(draft.at)}.`), button('Start anew', () => { store(key, null); clearTimeout(timer); done(null); })) : null,
    routine?.steps && !entry ? panel('What to do', h('div', { class: 'in steps-text' }, routine.steps)) : null,
    panel(entry ? `Correct: ${title}, ${when(entry.at)}` : title, h('div', { class: 'in' },
      why ? h('div', { class: 'ask' }, h('label', { class: 'q', for: 'v-why' }, 'Why is it corrected?'), Object.assign(why, { id: 'v-why' }), h('div', { class: 'hint' }, 'The values from before stay in the logbook.')) : null,
      rows, batteries?.el,
      h('div', { class: 'ask' }, h('div', { class: 'q' }, 'Note', routine || entry ? h('span', { class: 'muted' }, ' (optional)') : null), note),
      pics ? h('div', { class: 'ask' }, h('div', { class: 'q' }, 'Pictures', h('span', { class: 'muted' }, ' (optional)')), pics.el) : null,
      h('div', { class: 'ask' }, other, at),
      by ? h('div', { class: 'ask' }, h('label', { class: 'q', for: 'v-by' }, 'Your name'), Object.assign(by, { id: 'v-by' })) : h('p', { class: 'muted' }, `Saved with the name ${data.name}.`),
      err, h('div', { class: 'actions' }, button('Cancel', cancel, 'big'), go))));
  return { el, close() { clearTimeout(timer); pics?.close(); } };
}
