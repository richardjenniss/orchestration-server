// The top bar, which slides away, with the lamps that say how the server is
// doing, and the page with their rules.
import { h, svg, api, toast, button, panel, field, number, form, sentence, when } from './ui.js';

const kinds = [
  ['internet', 'Internet', ['M3 12a9 9 0 1 0 18 0a9 9 0 1 0 -18 0', 'M3.5 9h17', 'M3.5 15h17', 'M12 3c-5 5.5 -5 12.500 0 18', 'M12 3c5 5.5 5 12.500 0 18']],
  ['dns', 'DNS', ['M4 4h16v6h-16z', 'M4 14h16v6h-16z', 'M7.500 7h.01', 'M7.500 17h.01', 'M12 7h5', 'M12 17h5']],
  ['saving', 'Settings saved', ['M5 4h11l4 4v12h-16v-15a1 1 0 0 1 1 -1z', 'M8 4v5h7v-5', 'M8 20v-6h8v6']],
  ['power', 'Power', ['M13 3l-8 11h6l-1 7l8 -11h-6z']],
  ['storage', 'Storage', ['M4 6c0 -1.700 3.600 -3 8 -3s8 1.300 8 3s-3.600 3 -8 3s-8 -1.300 -8 -3', 'M4 6v12c0 1.700 3.600 3 8 3s8 -1.300 8 -3v-12', 'M4 12c0 1.700 3.600 3 8 3s8 -1.300 8 -3']],
];
const words = { green: 'Works', yellow: 'Needs attention', red: 'Does not work', grey: 'Not set up' };
const mbps = n => { const x = n * 8 / 1e6; return x >= 99.95 ? String(Math.round(x)) : x.toFixed(1); };
const key = 'orch-top';

// topBar makes the drawer. menu opens the tree on small screens, closed hides it. who is signed in.
export function topBar(menu, closed, signOut, who) {
  let worst = '';
  const lamps = kinds.map(([id, name, icon]) => {
    const led = h('span', { class: 'led' }), tip = h('span', { class: 'lamptip', 'aria-hidden': 'true' });
    const node = h('button', { type: 'button', class: 'lamp', onclick: () => { if (node.link) location.hash = node.link; } }, svg(icon), led, tip);
    return { id, name, node, led, tip };
  });
  const down = h('span', { class: 'num' }, '0.0'), up = h('span', { class: 'num' }, '0.0'), tip = h('span', { class: 'lamptip', 'aria-hidden': 'true' }, h('b', {}, 'Network traffic'), 'What this server receives and sends now. Click for the network map.');
  const net = h('button', { type: 'button', class: 'lamp net', onclick: () => { location.hash = '#network-map'; } },
    svg(['M12 3v18', 'M5 14l7 7l7 -7']), down, svg(['M12 21v-18', 'M5 10l7 -7l7 7']), up, h('span', { class: 'unit' }, 'Mbps'), tip);
  const led = h('span', { class: 'led', hidden: true });
  // The version is for screenshots, so it also shows while the bar is away.
  const version = h('span', { class: 'ver' }), small = h('span', { class: 'ver' });
  const handle = h('button', { type: 'button', class: 'handle', onclick: () => flip(!node.classList.contains('shut')) }, led, small);
  const power = h('div', { class: 'power' });
  const bar = h('header', { class: 'top' }, button('Menu', menu, 'menu'), h('img', { src: 'icon.svg', alt: '' }), h('h1', {}, 'Orchestration Server'), version, power,
    h('div', { class: 'lamps', role: 'group', 'aria-label': 'Status of the server' }, lamps.map(l => l.node), net), h('span', { class: 'sp' }), h('span', { class: 'me' }, who), button('Sign out', signOut));
  const node = h('div', { class: 'drawer' }, h('div', { class: 'slide' }, bar), handle);
  // On small screens the tree and the hints open below the bar, which has more than one line there.
  new ResizeObserver(() => document.documentElement.style.setProperty('--under', `${node.offsetHeight}px`)).observe(node);
  // The hints reach out of the bar, so it is clipped only while it moves.
  node.addEventListener('transitionend', e => { if (e.target === node) node.classList.remove('moving'); });

  function label() {
    const shut = node.classList.contains('shut');
    led.hidden = !shut || !worst;
    small.hidden = !shut;
    led.className = 'led ' + worst;
    handle.classList.toggle('alarm', shut && !!worst);
    handle.title = shut ? 'Show the top bar' : 'Hide the top bar';
    handle.setAttribute('aria-label', handle.title + (shut && worst ? '. ' + (worst === 'red' ? 'Something does not work' : 'Something needs attention') : ''));
    handle.setAttribute('aria-expanded', String(!shut));
  }
  function flip(shut) {
    node.classList.add('moving');
    node.classList.toggle('shut', shut);
    setTimeout(() => node.classList.remove('moving'), 400); // without an animation no event comes
    if (shut) closed();
    try { localStorage.setItem(key, shut ? 'shut' : ''); } catch { /* private window */ }
    label();
  }
  try { node.classList.toggle('shut', localStorage.getItem(key) === 'shut'); } catch { /* private window */ }
  label();

  return {
    node, power, // power is for the group of power.js
    lost() { node.classList.add('stale'); },
    update(s) {
      node.classList.remove('stale');
      version.textContent = small.textContent = s.host.version;
      for (const l of lamps) {
        const x = s.lamps[l.id] || { color: 'grey', text: '' };
        const since = x.since && x.color !== 'green' ? `Since ${when(x.since)}` : '';
        const now = [x.color, x.text, since].join('|');
        l.node.link = x.link;
        if (l.now === now) continue;
        l.now = now;
        l.led.className = 'led ' + x.color;
        l.tip.replaceChildren(h('b', {}, l.name), sentence(x.text || words[x.color]), since ? h('span', { class: 'muted' }, since) : '');
        l.node.setAttribute('aria-label', `${l.name}: ${words[x.color]}. ${sentence(x.text)} ${since}`);
      }
      const colors = Object.values(s.lamps).map(x => x.color);
      worst = colors.includes('red') ? 'red' : colors.includes('yellow') ? 'yellow' : '';
      label();
      const nics = s.host.status?.nics || [], sum = k => nics.reduce((n, x) => n + (x[k] || 0), 0);
      down.textContent = mbps(sum('rxPs')); up.textContent = mbps(sum('txPs'));
      net.setAttribute('aria-label', `Network traffic: ${down.textContent} Mbps received, ${up.textContent} Mbps sent. Open the network map`);
    },
  };
}

export const lampsPage = {
  open(el, { refresh }) {
    const num = attrs => number('', { required: true, ...attrs });
    const red = num({ min: 1, max: 1440 }), green = num({ min: 1, max: 1440 }), full = num({ min: 50, max: 99 }), over = num({ min: 51, max: 100 });
    let filled = false;
    const line = (color, text) => h('p', { class: 'st', style: 'display:flex;margin:0 0 6px;white-space:normal' }, h('span', { class: 'led ' + color }), h('span', {}, text));
    el.replaceChildren(panel('Status lamps in the top bar', h('div', { class: 'in' },
      line('green', 'Works.'), line('yellow', 'Worked and has just failed, or has failed not long ago. For storage also: nearly full, or the first health warning.'),
      line('red', 'Has not worked for a while, or not once since the server started. Settings that can\'t be saved, and a drive that fails or is missing, are red at once.'), line('grey', 'Not set up, such as the internet without a router.'),
      h('div', { style: 'height:12px' }),
      form([field('Red after', red, 'Minutes that a fault lasts.'), field('Green again after', green, 'Minutes without a fault.'), field('Nearly full', full, 'Percent. From there on a storage is yellow.'), field('Too full', over, 'Percent. From there on it is red.')], async () => {
        await api('PUT', '/lamp-rules', { redAfter: Number(red.value), greenAfter: Number(green.value), full: Number(full.value), tooFull: Number(over.value) });
        toast('Saved'); refresh();
      }))));
    return { update(s) { if (filled) return; filled = true; const r = s.lampRules; red.value = r.redAfter; green.value = r.greenAfter; full.value = r.full; over.value = r.tooFull; } };
  },
};
