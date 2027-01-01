// The Windows product key that the PC's maker stored in its firmware.
import { h, api, toast, button, panel, modal } from './ui.js';

async function showKey(c) {
  try {
    const { key } = await api('GET', `/clients/${c.id}/windows-key`);
    const d = modal('Built-in Windows product key', [h('p', { style: 'margin-top:0' }, `${c.id} (${c.name})`), h('p', { class: 'mono' }, key), h('div', { class: 'actions' }, button('Close', () => d.close(), 'primary'))]);
  } catch (e) { toast(e.message, true); }
}

export function windowsKeyPanel(c) {
  const k = c.windowsKey;
  return panel('Windows product key', h('div', { class: 'in' }, !k ? 'This PC has no Windows product key built in. That is normal for PCs that were not sold with Windows.'
    : k.generic ? 'This PC only has a generic key built in, which is the same on many PCs and does not activate Windows.'
      : 'This PC has a Windows product key built in. The installed Windows may use another one, for example after an upgrade from Home to Pro.'),
  k ? button('Show key', () => showKey(c), '', { 'data-k': 'windows-key' }) : null);
}
