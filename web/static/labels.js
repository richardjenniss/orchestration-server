// Asset labels: a QR code with the address of an asset in GLPI, and its name.
import { h, api, toast, sentence, button, panel, field, number, select, check, form, modal } from './ui.js';

const plural = (n, one) => `${n} ${one}${n === 1 ? '' : 's'}`;

// labelButton is "Print label". It is off with the reason as long as GLPI has no name.
// run gets what the button is for when it is pressed.
export const labelButton = (s, run, attrs = {}, label = 'Print label') =>
  button(label, run, '', { ...attrs, disabled: !!s.labels.problem || !!attrs.disabled, title: s.labels.problem ? sentence(s.labels.problem) : attrs.title || 'Print the QR code of this asset in GLPI, and its name' });

// labelTick is the box in the windows that send something to GLPI, or null when there can't be labels.
// isNew says that GLPI doesn't have it yet.
export const labelTick = (s, isNew, want) => !s.labels.problem && (s.labels.printer || want) ? check('Print a label for it', want || s.labels.auto && isNew) : null;

// portNote says what is missing when the address on the labels doesn't lead to GLPI, whose own address has a port.
export const portNote = (lost, shown) => {
  const path = new URL(shown).pathname.replace(/\/$/, ''), https = lost.startsWith('https:');
  return [h('div', {}, `Labels leave out the port, so that they stay right when GLPI moves. But ${lost} does not lead to ${shown} yet. GLPI's web server has to send people on from port ${https ? 443 : 80}. With Apache, this line in the site of that port does it:`),
    h('div', { class: 'mono' }, `Redirect temp ${path || '/'} ${shown.replace(/\/$/, '')}${path ? '' : '/'}`)];
};

// printLabels shows the labels and prints them. what has clients, by number with 0 for the server, and devices.
// send is called with what GLPI doesn't have yet.
export async function printLabels(what, send) {
  const box = h('div', {}, h('p', { class: 'muted', role: 'status' }, 'Looking in GLPI and at the label printer...'));
  const d = modal('Print label', box);
  let r;
  try { r = await api('POST', '/labels/preview', { clients: what.clients || [], devices: what.devices || [] }); } catch (e) {
    box.replaceChildren(h('p', { class: 'err', role: 'alert' }, sentence(e.message)), h('div', { class: 'actions' }, button('Close', () => d.close())));
    return;
  }
  if (!d.open) return;
  const { labels, missing, tape } = r, drawn = labels.filter(l => l.image);
  const copies = number(1, { min: 1, max: 20, style: 'width:90px' });
  const add = send && missing.length ? button('Send to GLPI first', () => { d.close(); send(missing); }, labels.length ? '' : 'primary') : null;
  box.replaceChildren(...[
    missing.length ? h('div', { class: 'note' }, h('span', {}, missing.length === 1 ? `${missing[0].name} is not in GLPI yet, so there is no address for its label.` : `These are not in GLPI yet, so there is no address for their labels: ${missing.map(m => m.name).join(', ')}.`)) : null,
    labels.length && r.problem ? h('div', { class: 'note warn' }, h('span', {}, sentence(r.problem), drawn.length ? ' You can print anyway. The label waits until the printer is ready.' : '')) : null,
    drawn.length && r.lost ? h('div', { class: 'note warn' }, h('span', {}, portNote(r.lost, r.shown))) : null,
    drawn.length ? form([
      h('div', { class: 'labels' }, drawn.map(l => h('figure', {}, h('img', { src: l.image, alt: `Label with the QR code of ${l.name} and its name` }), h('figcaption', { class: 'mono' }, l.url)))),
      h('p', { class: 'hint' }, `${plural(drawn.length, 'label')} on a tape of ${tape} mm.${tape < 18 ? ' On this tape, the QR code is small. A tape of 24 mm is easier to scan.' : ''}`),
      field('Copies', copies, drawn.length > 1 ? 'Of each label.' : '')], async () => {
      await api('POST', '/labels/print', { labels: drawn.map(l => ({ name: l.name, url: l.url })), copies: Number(copies.value) });
      d.close(); toast(r.problem ? 'The label waits for the printer. The list is under Settings, Printer' : 'Sent to the label printer');
    }, drawn.length > 1 ? `Print ${drawn.length} labels` : 'Print', [button('Cancel', () => d.close()), add]) : h('div', { class: 'actions' }, button('Close', () => d.close()), add)].filter(Boolean));
  if (drawn.length) box.querySelector('button[type=submit]').focus();
}

// labelPanel is the part of the Printer page about the label printer.
export function labelPanel(s, refresh) {
  const l = s.labels;
  const change = () => {
    const tape = select(String(l.tape), [['0', 'The printer says it'], ...l.widths.map(w => [String(w), `${w} mm`])]), auto = check('Tick "Print a label for it" by itself for what is new in GLPI', l.auto);
    const d = modal('Asset labels', form([field('Tape', tape, 'Choose a width only if the printer does not say which tape is in it. 24 mm is best for phones.'), auto], async () => {
      await api('PUT', '/label-settings', { tape: Number(tape.value), auto: auto.input.checked });
      d.close(); toast('Saved'); refresh();
    }, 'Save', [button('Cancel', () => d.close())]));
  };
  return panel('Label printer', h('div', { class: 'in' },
    h('p', { class: 'plain' }, h('strong', {}, 'Printer: '), l.printer ? `${l.printer}, ready to use` : 'none. Plug a Brother PT-E550W into a USB port of this server and turn it on. It needs no setup.'),
    h('p', { class: 'plain' }, h('strong', {}, 'Tape: '), l.last ? `${l.last} mm, when it was last used` : l.tape ? `${l.tape} mm` : 'the printer says it when something is printed'),
    h('p', { class: 'plain' }, h('strong', {}, 'Address on the labels: '), l.problem ? h('span', { class: 'fail' }, sentence(l.problem)) : h('span', { class: 'mono' }, l.base), ' ', h('a', { href: '#server/glpi' }, 'Open the GLPI page')),
    h('p', { class: 'muted' }, 'A label has the QR code of an asset in GLPI, followed by its name. Print label is on the Summary page of each client and of the server, and on the GLPI page.')),
  button('Print test label', async () => { try { await api('POST', '/labels/test'); toast(l.printer ? 'Sent to the label printer' : 'The label waits until the printer is plugged in'); } catch (e) { toast(e.message, true); } refresh(); }, '', { 'data-k': 'label-test' }), button('Change', change, '', { 'data-k': 'label-change' }));
}
