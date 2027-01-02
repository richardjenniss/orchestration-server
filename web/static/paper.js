// Reports: the Print and PDF buttons, and the Printer page of the server's settings.
import { h, api, toast, sentence, when, button, panel, table, field, text, number, select, check, form, modal, confirmBox } from './ui.js';
import { often, whenFields } from './schedule.js';
import { labelPanel } from './labels.js';
import { isPrinter, same, ref, line } from './usb.js';

// printing sends a report or a test page to a printer and says what happens.
async function printing(path, body, p) {
  await api('POST', path, body);
  toast(p.problem ? `${p.name}: ${sentence(p.problem)} The document waits in the list under Settings, Printer` : `Sent to ${p.name}`);
}

async function printReport(kind, client) {
  const { paper } = await api('GET', '/state'), go = p => printing(`/reports/${kind}/print`, { client, printer: p.id }, p);
  if (paper.printers.length === 1) return go(paper.printers[0]);
  if (!paper.printers.length) {
    const d = modal('No printer yet', [h('p', { style: 'margin-top:0' }, 'This server has no printer for reports. Set one up, or save the report as a PDF and print it on your computer.'),
      h('div', { class: 'actions' }, button('Close', () => d.close()), button('Set up a printer', () => { d.close(); location.hash = 'server/printer'; }, 'primary'))]);
    return;
  }
  const which = select(paper.rules.printer, paper.printers.map(p => [p.id, p.name]));
  const d = modal('Print', form([field('Printer', which)], async () => { await go(paper.printers.find(p => p.id === which.value)); d.close(); }, 'Print', [button('Cancel', () => d.close())]));
}

async function savePDF(kind, client) {
  const r = await fetch(`/api/reports/${kind}?client=${client}`);
  if (!r.ok) throw new Error((await r.json().catch(() => ({}))).error || 'the report could not be made');
  const url = URL.createObjectURL(await r.blob());
  h('a', { href: url, download: /filename="([^"]+)"/.exec(r.headers.get('Content-Disposition'))?.[1] || 'report.pdf' }).click();
  setTimeout(() => URL.revokeObjectURL(url), 10000);
}

// reportButtons are Print and PDF for one report. client 0 is the server.
export function reportButtons(kind, client = 0) {
  const act = f => async e => {
    const b = e.currentTarget; b.disabled = true;
    try { await f(kind, client); } catch (x) { toast(x.message, true); }
    b.disabled = false;
  };
  return [button('Print', act(printReport), '', { 'data-k': `print-${kind}`, title: 'Print this on the server\'s printer' }), button('PDF', act(savePDF), '', { 'data-k': `pdf-${kind}`, title: 'Save this as a PDF' })];
}

// ---- the page ----

const hows = { ipp: 'Network, without a driver', raw: 'Network, with a driver' };
const sizes = [['Letter', 'Letter'], ['A4', 'A4'], ['Legal', 'Legal']];

// modelPicker chooses the driver: what fits the device first, then a search in all of them.
function modelPicker(value) {
  let all = null, suggested = [], turn = 0;
  const find = h('input', { type: 'search', placeholder: 'Search, such as LaserJet P1102w', 'aria-label': 'Search for a model' }), pick = h('select', { size: 7, 'aria-label': 'Model', style: 'margin-top:6px' }), note = h('div', { class: 'hint', role: 'status' });
  const fill = () => {
    const words = find.value.toLowerCase().split(/\s+/).filter(Boolean), was = pick.value || value;
    const l = words.length ? (all || []).filter(m => words.every(w => m.name.toLowerCase().includes(w))) : suggested;
    const shown = l.slice(0, 200);
    if (value && !words.length && !shown.some(m => m.id === value)) shown.unshift(all?.find(m => m.id === value) || { id: value, name: 'The model that is set now' });
    pick.replaceChildren(...shown.map(m => h('option', { value: m.id, title: m.name }, m.name)));
    pick.value = was;
    if (pick.selectedIndex < 0 && pick.options.length) pick.selectedIndex = 0;
    note.textContent = !all ? 'Loading the list of models. This can take half a minute the first time.' : words.length ? l.length > 200 ? `${l.length} models fit. Type more of the name.` : l.length ? '' : 'No model fits. Try fewer words, or a similar model of the same series.'
      : suggested.length ? 'The first one fits best. Search to choose from all models.' : 'Type the maker or the number of the model.';
  };
  find.addEventListener('input', fill);
  return {
    el: h('div', {}, find, pick, note),
    get value() { return pick.value; },
    async suggest(device) {
      const mine = ++turn;
      fill();
      try {
        const r = await api('GET', `/printer-models?device=${encodeURIComponent(device)}${all ? '' : '&all=1'}`);
        all ||= r.all;
        if (mine !== turn) return;
        suggested = r.suggested; fill();
      } catch (e) { note.textContent = sentence(e.message); }
    },
  };
}

// editPrinter sets a printer up. device is a USB printer to start with.
export function editPrinter(s, p, device, refresh) {
  const usb = s.usb.filter(isPrinter), missing = p?.usb && !usb.some(x => same(x, p.usb)), start = p?.usb || device;
  const places = [...usb.map((d, i) => [`usb${i}`, `USB: ${line(s, d)}`]), ...(missing ? [['gone', `USB: ${line(s, p.usb)} (not plugged in)`]] : []), ['net', 'In the network']];
  const at = start ? usb.findIndex(x => same(x, start)) : -1;
  const place = select(missing ? 'gone' : p?.via ? 'net' : at >= 0 ? `usb${at}` : places[0][0], places, { class: 'wide' });
  const dev = () => place.value === 'net' ? null : place.value === 'gone' ? p.usb : ref(usb[Number(place.value.slice(3))]);
  const name = text(p?.name, { required: true, maxlength: 60, placeholder: 'Office printer' }), host = text(p?.host, { placeholder: '192.168.1.50' });
  const via = select(p?.via || 'ipp', [['ipp', 'Without a driver: most network printers since about 2012'], ['raw', 'With a driver: older network printers']]), port = number(p?.port || 631, { min: 1, max: 65535 });
  const model = modelPicker(p?.model), paper = select(p?.paper || 'Letter', sizes);
  const rows = { host: field('Address', host, 'The printer\'s name or IPv4 address. Give it an address that stays the same.'), via: field('Prints', via), port: field('Port', port), model: field('Model', model.el) };
  let asked = null, named = p?.name || '';
  const show = () => {
    const d = dev(), net = !d, driver = !net || via.value === 'raw';
    rows.host.hidden = rows.via.hidden = rows.port.hidden = !net; rows.model.hidden = !driver; host.required = net;
    const want = d?.name || '';
    if (driver && asked !== want) { asked = want; model.suggest(want); }
    if (!p && (!name.value || name.value === named)) name.value = named = want.slice(0, 60);
  };
  place.addEventListener('change', show);
  via.addEventListener('change', () => { if (['631', '9100'].includes(port.value)) port.value = via.value === 'ipp' ? 631 : 9100; show(); });
  const d = modal(p ? `Change ${p.name}` : 'Add a printer', form([
    usb.length || p ? null : h('p', { class: 'lead' }, 'No USB printer is plugged into this server or a connected client. An HP LaserJet that shows up as a CD drive needs a moment after it is plugged in.'),
    field('Printer', place), rows.host, rows.via, rows.port, rows.model, field('Name', name), field('Paper', paper)], async () => {
    const r = await api(p ? 'PUT' : 'POST', '/report-printers' + (p ? '/' + p.id : ''), { name: name.value, usb: dev(), via: dev() ? '' : via.value, host: host.value, port: Number(port.value), model: rows.model.hidden ? '' : model.value, paper: paper.value });
    d.close(); refresh();
    if (p) { toast('Printer saved'); return; }
    if (await confirmBox('Printer added', 'Print a test page to see whether it works?', 'Print test page')) {
      try { await printing(`/report-printers/${r.id}/test`, {}, { name: name.value }); } catch (e) { toast(e.message, true); }
      refresh();
    }
  }, p ? 'Save' : 'Add printer', [button('Cancel', () => d.close())]));
  show();
}

const states = { waiting: 'Waiting', running: 'Printing', passed: 'Printed', failed: 'Failed', canceled: 'Canceled' };
const dots = { waiting: 'pause', running: 'pause', passed: 'run', failed: 'err' };

function editSummary(s, refresh) {
  const r = s.paper.rules, on = check('Print a summary regularly', !!r.summary), w = whenFields(r.summary || { every: 'week', days: [1], day: 1, at: '07:00' });
  const box = h('div', {}, w.rows), show = () => { box.hidden = !on.input.checked; };
  on.input.addEventListener('change', show); show();
  const d = modal('Regular summary', form([h('p', { class: 'lead' }, 'One document about the server and all clients: what needs attention, the last backups, virus findings and storage.'), on, box], async () => {
    await api('PUT', '/paper-rules', { ...s.paper.rules, summary: on.input.checked ? w.value : null });
    d.close(); toast('Saved'); refresh();
  }, 'Save', [button('Cancel', () => d.close())]));
}

export const printerPage = {
  open(el, { refresh, swap }) {
    let now; // swap keeps old buttons while nothing visible changed
    const act = (f, done) => async () => { try { await f(); if (done) toast(done); } catch (e) { toast(e.message, true); } refresh(); };
    const printer = id => now.paper.printers.find(p => p.id === id);
    const remove = id => async () => {
      const p = printer(id);
      if (!p || !await confirmBox(`Remove ${p.name}`, 'Documents that wait for it are not printed any more. Every report can be made again.', 'Remove', true)) return;
      await act(() => api('DELETE', '/report-printers/' + id), 'Printer removed')();
    };
    return {
      update(s) {
        now = s;
        const { printers, rules, jobs } = s.paper, main = printers.length > 1;
        swap(el, h('p', { class: 'muted', style: 'margin-top:0' }, 'This server prints reports and problems on these printers. To let VMs and PCs print on a USB printer, share it under ', h('a', { href: '#server/usb' }, 'USB and printers'), '. One printer can do both, and the documents take turns.'),
          panel('Printers for reports', table(['Name', 'Connected', 'Paper', 'State', ''], printers.map(p => h('tr', {},
            h('td', {}, h('strong', {}, p.name), main && rules.printer === p.id ? h('div', { class: 'muted' }, 'Default printer') : null),
            h('td', {}, p.usb ? [`USB, on ${p.on}`, h('div', { class: 'muted' }, p.usb.name)] : [hows[p.via], h('div', { class: 'muted mono', style: 'white-space:nowrap' }, `${p.host}:${p.port}`)]), h('td', {}, p.paper),
            h('td', {}, p.problem ? h('span', { class: 'fail' }, sentence(p.problem)) : p.usb ? 'Ready' : h('span', { class: 'muted' }, 'Checked when something is printed')),
            h('td', {}, h('div', { class: 'actions tight' }, button('Print test page', act(() => printing(`/report-printers/${p.id}/test`, {}, printer(p.id))), '', { 'data-k': 'pt' + p.id }),
              main && rules.printer !== p.id ? button('Make default', act(() => api('PUT', '/paper-rules', { ...now.paper.rules, printer: p.id }), 'Saved'), '', { 'data-k': 'pm' + p.id, title: 'Problems and the regular summary are printed on this one' }) : null,
              button('Change', () => editPrinter(now, printer(p.id), null, refresh), '', { 'data-k': 'pc' + p.id }), button('Remove', remove(p.id), 'danger', { 'data-k': 'pr' + p.id }))))), 'No printer is set up. Reports can still be saved as a PDF.'),
          button('Add printer', () => editPrinter(now, null, null, refresh), 'primary', { 'data-k': 'add' })),
          labelPanel(s, refresh),
          panel('Printed automatically', h('div', { class: 'in' },
            h('p', { class: 'plain' }, h('strong', {}, 'Regular summary: '), rules.summary ? `${often(rules.summary)}${rules.next ? `, next time ${when(rules.next)}` : ''}` : 'off'),
            h('p', { class: 'plain' }, h('strong', {}, 'Problems: '), rules.events.length ? rules.events.length === 1 ? 'one kind is printed. ' : `${rules.events.length} kinds are printed. ` : 'none are printed. ', h('a', { href: '#server/mail' }, 'Choose them under Notifications'), '. Problems that come within two minutes share a page.')),
          ...reportButtons('summary'), button('Change summary', () => editSummary(now, refresh), '', { disabled: !printers.length, 'data-k': 'summary' })),
          panel('Documents', table(['Document', 'Printer', 'From', 'Time', 'State', ''], jobs.map(j => h('tr', {},
            h('td', {}, j.title), h('td', {}, j.printer === 'labels' ? 'Label printer' : printer(j.printer)?.name || 'A removed printer'), h('td', {}, j.by), h('td', {}, when(j.at)),
            h('td', {}, h('span', { class: 'st' }, h('span', { class: 'dot ' + (dots[j.state] || '') }), states[j.state] || j.state), j.error ? h('div', { class: j.state === 'failed' ? 'fail' : 'muted' }, sentence(j.error)) : null),
            h('td', {}, h('div', { class: 'actions tight' }, ['failed', 'canceled'].includes(j.state) ? button('Print again', act(() => api('POST', `/paper-jobs/${j.id}/again`)), '', { 'data-k': 'ja' + j.id }) : null,
              button(['running', 'waiting'].includes(j.state) ? 'Cancel' : 'Delete', act(() => api('DELETE', '/paper-jobs/' + j.id)), 'danger', { 'data-k': 'jd' + j.id }))))), 'Nothing was printed so far.')));
      },
    };
  },
};
