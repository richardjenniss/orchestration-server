// A graphics card of the client for a VM. Experimental.
import { isHost } from './machines.js';
import { h, panel, field, select, check, confirmBox } from './ui.js';

const ANY = 'any';

export function gpuText(c, g) {
  const name = g.name || (c?.inventory?.cards || []).find(x => x.id === g.id)?.name || 'The first one that a VM can have';
  return [name, '(experimental)', g.noSound && 'without its sound', g.only && 'no second screen'].filter(Boolean).join(', ').replace(', (', ' (');
}

// gpuFields is the panel with the setting. fw is the select with the firmware, c the client or nothing for a profile.
export function gpuFields(v, fw, c, mark) {
  if (isHost(c)) return { el: null, get: () => undefined };
  const cards = c?.inventory?.cards || [], now = v.gpu, gone = now?.id && !cards.some(x => x.id === now.id && (!now.kind || x.kind === now.kind));
  const at = now ? (gone ? 'gone' : now.id || ANY) : '';
  const pick = select(at, [['', 'None'], ...(!c || at === ANY ? [[ANY, 'The first card of each client that a VM can have']] : []), ...(gone ? [['gone', `Missing: ${now.name || now.id}`]] : []), ...cards.map(x => [x.id, x.name + (x.problem ? ' (not possible)' : '')])], { 'aria-label': 'Graphics card' });
  for (const x of cards) if (x.problem && x.id !== at) pick.querySelector(`[value="${CSS.escape(x.id)}"]`).disabled = true;
  const sound = check('Also give it the sound of the card, for a monitor or TV with speakers', !now?.noSound), web = check('Second screen for the web console', !now?.only);
  const hint = h('div', { class: 'hint' }), more = h('div'), webHint = h('div', { class: 'hint in-check' });
  more.append(field('Options', h('div', {}, sound, h('div', { class: 'hint in-check' }, 'Turn this off if the card does not work again after the VM has stopped. The client\'s normal sound output works either way.'), web, webHint)));
  const sync = () => {
    const off = fw.value !== 'uefi', x = cards.find(y => y.id === pick.value);
    pick.disabled = off;
    if (off) pick.value = '';
    more.hidden = !pick.value;
    hint.replaceChildren(...(off ? ['Needs UEFI firmware.'] : [
      x?.main ? 'This client shows its own screen on this card. That screen and the menu go dark when the VM starts, and usually stay dark until the client restarts.'
        : pick.value ? 'Connect a monitor to this card. Restart the client once after you save, so that it keeps the card free for the VM.' : 'Experimental. The VM gets a real graphics card for itself, for games and 3D programs. For everyday use, Windows installed directly on the PC is the better choice.',
      ...cards.filter(y => y.problem).map(y => h('div', {}, `${y.name}: ${y.problem}`)),
      c && !cards.length ? h('div', {}, 'No graphics card of this client is known yet. Restart the client once.') : '']));
    webHint.textContent = web.input.checked ? 'The system in the VM sees two monitors. The console shows the simple one, which also helps until the card\'s driver is installed.' : 'The console in the web interface stays black, and a BitLocker key is not typed in by itself. Install the card\'s driver and remote access in the VM first.';
  };
  pick.addEventListener('change', () => { sync(); mark?.(); });
  web.input.addEventListener('change', sync); fw.addEventListener('change', sync); sync();
  return {
    el: panel('Graphics card (experimental)', h('div', { class: 'in' }, field('Graphics card', h('div', {}, pick, hint)), more)),
    get() {
      if (!pick.value) return undefined;
      const x = cards.find(y => y.id === pick.value), id = pick.value === 'gone' ? { id: now.id, kind: now.kind, name: now.name } : x ? { id: x.id, kind: x.kind, name: x.name } : {};
      return { ...id, noSound: !sound.input.checked, only: !web.input.checked };
    },
  };
}

// gpuWarning asks before a VM gets a card that it did not have. It returns false to stop.
export async function gpuWarning(c, was, next) {
  if (!next.gpu || was?.gpu && (was.gpu.id || '') === (next.gpu.id || '')) return true;
  const main = (c?.inventory?.cards || []).find(x => x.id === next.gpu.id)?.main;
  return confirmBox('Give the VM a graphics card', h('div', {}, h('p', { style: 'margin-top:0' }, 'This is experimental. Depending on the card:'), h('ul', {},
    h('li', {}, 'It may not work again after the VM has stopped or restarted, until you restart the client.'),
    h('li', {}, 'The whole client can freeze, with everything else that runs on it. Shut the VM down from inside, and don\'t use Stop or Reset if you can avoid it.'),
    h('li', {}, 'The maker\'s driver in the VM may refuse to work.'),
    main || !c ? h('li', {}, c ? 'The client\'s own screen and menu go dark when the VM starts, and usually stay dark until the client restarts.' : 'On a client with one card, its own screen and menu go dark when the VM starts, and usually stay dark until the client restarts.') : null),
  h('p', {}, 'Save your work in other VMs and containers of this client before the first try.')), 'Use the card');
}
