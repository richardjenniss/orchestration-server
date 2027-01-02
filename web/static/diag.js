// Diagnostics: text about the server, a client and the system on it, to copy
// and pass on to somebody who looks for a fault.
import { h, api, toast, sentence, button, check, modal } from './ui.js';
import { osOf, inVM } from './winagent.js';

// Without https a browser has no clipboard for pages, so the text is marked then.
async function copy(text, el) {
  try { await navigator.clipboard.writeText(text); toast('Copied'); } catch { getSelection().selectAllChildren(el); toast('Press Ctrl+C to copy the marked text'); }
}

function save(text, name) {
  const url = URL.createObjectURL(new Blob([text], { type: 'text/plain' }));
  h('a', { href: url, download: name }).click();
  setTimeout(() => URL.revokeObjectURL(url), 60000);
}

// diagButton opens the window. first is what is ticked: server, client or system.
export const diagButton = (s, c, first) => button('Diagnostics', () => diagWindow(s, c, first), '', { 'data-k': 'diagnostics' });

function diagWindow(s, of, first) {
  const c = of && s.clients.find(x => x.id === of.id), own = of?.inVM?.id;
  const ticks = [], tick = (kind, id, label, on, off, vm) => { const x = check(label, on, { disabled: !!off }); ticks.push({ x, kind, id, vm }); return x; };
  const ofClient = (x, on) => [x.orchestration || x.online || !x.windows ? tick('client', x.id, `${x.name}${x.online ? '' : ' (not connected, only what the server knows)'}`, on === 'client') : null,
    [x, ...x.vms.map(v => inVM(x, v))].filter(y => y.windows).map(y => tick('system', x.id, `${osOf(y)} ${y.inVM ? `in ${y.inVM.name} ` : ''}on ${x.name}${y.windows.online ? '' : ' (agent not connected, only what the server knows)'}`, y.windows.online && on === 'client' || on === 'system' && y.inVM?.id === own, false, y.inVM?.id))];
  const others = s.clients.filter(x => x.id !== c?.id);
  const short = check('Short version, for a chat', false), plain = check('Leave out names and addresses', false);
  const note = h('div', { role: 'status' }), pre = h('pre', { class: 'out tall', tabindex: 0, hidden: true, 'aria-label': 'Diagnostics' });
  let texts = null;
  const text = () => texts[(short.input.checked ? 'short' : 'full') + (plain.input.checked ? 'Plain' : '')];
  const size = h('p', { class: 'muted', hidden: true });
  const tools = h('div', { class: 'actions', hidden: true }, button('Save as file', () => save(text(), `diagnostics-${new Date().toISOString().slice(0, 16).replace(/[:T]/g, '-')}.txt`)), button('Copy', () => copy(text(), pre), 'primary'));
  const show = () => {
    if (!texts) return;
    pre.textContent = text(); pre.scrollTop = 0;
    size.textContent = `${text().length.toLocaleString()} characters. Passwords, keys and serial numbers are left out. ${plain.input.checked ? 'Names are replaced where the server knows them, so look through the text before you publish it.' : 'It contains names and addresses.'}`;
    pre.hidden = size.hidden = tools.hidden = false;
  };
  const collect = button('Collect', async () => {
    const parts = ticks.filter(t => t.x.input.checked).map(({ kind, id, vm }) => ({ kind, id, vm }));
    if (!parts.length) { note.replaceChildren(h('p', { class: 'err' }, 'Choose at least one machine.')); return; }
    collect.disabled = true;
    note.replaceChildren(h('p', { class: 'muted' }, 'Reading. Windows can take a minute.'));
    try {
      const r = await api('POST', '/diagnostics', { parts });
      texts = r.texts;
      note.replaceChildren(...r.parts.filter(p => p.error).map(p => h('p', { class: 'err' }, `${p.title}: ${sentence(p.error)}`)));
      show();
    } catch (e) { note.replaceChildren(h('p', { class: 'err' }, sentence(e.message))); }
    collect.disabled = false;
    collect.classList.toggle('primary', !texts); // Copy is next
  }, 'primary');

  const manual = h('details', {}, h('summary', {}, 'A machine without our agent'));
  manual.addEventListener('toggle', async () => {
    if (!manual.open || manual.childElementCount > 1) return;
    try {
      const x = await api('GET', '/diagnostics/commands');
      const part = (title, where, cmd) => { const p = h('pre', { class: 'out', tabindex: 0 }, cmd); return [h('p', {}, h('b', {}, title), where), p, h('div', { class: 'actions', style: 'justify-content:flex-start' }, button('Copy command', () => copy(cmd, p)))]; };
      manual.append(h('div', {}, part('Windows: ', 'run this in PowerShell as administrator. The text is copied, and saved on the desktop as diagnostics.txt.', x.windows),
        part('Linux: ', 'run this in a terminal, with an account that may use sudo. The text is saved as diagnostics.txt in the current folder.', x.linux),
        h('p', { class: 'muted' }, 'The machine must reach this server. Passwords are left out of this text, but it contains names and addresses, and the error messages can contain serial numbers.')));
    } catch (e) { toast(e.message, true); }
  });

  const box = h('div', {}, h('p', { style: 'margin-top:0' }, 'Collects versions, hardware, memory by program, drives, network, VM settings, errors and the last tasks as text. Nothing is changed or sent anywhere.'),
    c ? ofClient(c, first) : null, tick('server', 0, 'This server', first === 'server'),
    others.length ? h('details', {}, h('summary', {}, c ? 'Other clients' : 'Clients'), others.map(x => ofClient(x))) : null, manual,
    h('div', { class: 'actions', style: 'justify-content:flex-start' }, collect, short, plain), note, pre, size, tools);
  // Nothing in this window is lost when it closes, so it need not ask.
  for (const t of ['input', 'change']) box.addEventListener(t, e => e.stopPropagation());
  for (const x of [short, plain]) x.input.addEventListener('change', show);
  modal('Diagnostics', box).classList.add('wide');
}
