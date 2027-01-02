// The Screens page: a small live picture of every client, in one window.
import { h, button, select, text } from './ui.js';
import { clientDot, clientState, nameOfVM, runningVMs } from './client.js';
import { bulkDialog } from './bulk.js';
import { ctRunning, ctFront } from './containers.js';
import { openConsole } from './console.js';
import { label, count, groupSelect, shownClients } from './groups.js';

const EVERY = 3000, AFTER_ERROR = 10000, AT_ONCE = 6;
const sizes = [['220', 'Small'], ['320', 'Medium'], ['480', 'Large'], ['800', 'Very large']];
const turns = [['0', 'Pages change by hand'], ['10', 'Next page every 10 s'], ['30', 'Next page every 30 s'], ['60', 'Next page every minute']];
const states = {
  '': ['Every state', () => true], vm: ['VM running', c => c.screen === 'vm'], ct: ['Container running', c => ctRunning(c).length > 0], own: ['On their own system', c => !c.online && c.windows?.online],
  idle: ['On, but without a VM or container', c => c.online && c.screen !== 'vm' && !ctRunning(c).length], off: ['Off', c => !c.online && !c.windows?.online],
};
// The choices stay in this browser, for a screen on the wall.
const saved = () => { try { return JSON.parse(localStorage.getItem('screens')) || {}; } catch { return {}; } };

function card(c) {
  const w = c.windows?.online && !c.online ? c.windows : null, users = w?.status?.users || [];
  return [h('b', {}, clientState(c)), w ? h('span', {}, w.os.split(',')[0]) : null,
    w ? h('span', {}, users.length ? `Signed in: ${users.join(', ')}` : 'Nobody is signed in') : null,
    w && !w.linux ? h('span', { class: 'hint' }, 'A group can allow pictures of this screen') : null];
}

export const screensPage = {
  name: 'Screens',
  icon: () => h('span', { class: 'ico screens' }),
  flush: true,
  open(el, { refresh, swap }) {
    const p = { group: '', state: '', size: '320', turn: '0', ...saved() }, chosen = new Set(), tiles = new Map();
    const keep = () => { try { localStorage.setItem('screens', JSON.stringify(p)); } catch { /* private window */ } };
    let s = null, find = '', page = 0, per = Infinity, closed = false, turned = Date.now(), loads = 0;
    const stop = new AbortController();
    const grid = h('div', { class: 'tiles' }), groupBox = h('span'), info = h('span', { class: 'muted', role: 'status' }), pages = h('span', { class: 'chips pages' });
    const name = text('', { type: 'search', placeholder: 'Find a name', 'aria-label': 'Find a name', class: 'filter', oninput: e => { find = e.target.value.trim().toLowerCase(); page = 0; draw(); } });
    const pick = (key, options, title) => select(p[key], options, { class: 'filter', 'aria-label': title, onchange: e => { p[key] = e.target.value; page = 0; turned = Date.now(); keep(); draw(); } });
    const turn = pick('turn', turns, 'Change of pages');
    const all = h('input', { type: 'checkbox', 'aria-label': 'Choose all', onchange: e => { shown().forEach(c => (e.target.checked ? chosen.add(c.id) : chosen.delete(c.id))); draw(); } });
    const command = button('Command', () => bulkDialog(s, [...chosen], refresh), 'primary');
    const full = button('Full screen', () => (document.fullscreenElement ? document.exitFullscreen() : wrap.requestFullscreen?.()));
    const wrap = h('div', { class: 'conwrap wall' }, h('div', { class: 'conbar' }, h('label', { class: 'check', title: 'Choose all' }, all, h('span', {}, 'All')), command, groupBox,
      pick('state', Object.entries(states).map(([k, v]) => [k, v[0]]), 'State'), name, pick('size', sizes, 'Size'), info, h('span', { class: 'sp' }), pages, turn, full), grid);
    el.append(wrap);

    const shown = () => shownClients(s, p.group).filter(c => states[p.state][1](c) && (!find || label(c).toLowerCase().includes(find)));

    const seen = new IntersectionObserver(l => l.forEach(x => { const t = tiles.get(x.target.dataset.key); if (t) t.visible = x.isIntersecting; }), { rootMargin: '100px' });
    // One tile for a client, or one for each of its VMs when several run.
    const views = l => l.flatMap(c => { const vms = c.screen === 'vm' ? runningVMs(c) : []; return vms.length > 1 ? vms.map(v => ({ key: `${c.id}/${v.vmId || ''}`, c, vm: v })) : [{ key: String(c.id), c, vm: vms[0] }]; });
    function tile(key, id) {
      const box = h('input', { type: 'checkbox', onchange: e => { if (e.target.checked) chosen.add(id); else chosen.delete(id); draw(); } });
      const t = { key, id, box, img: h('img', { alt: '' }), note: h('div', { class: 'card' }), cap: h('span', { class: 'st' }), next: 0, visible: false, loading: false, text: '' };
      t.open = h('a', { class: 'shot', onclick: e => { if (t.target && !e.ctrlKey && !e.metaKey && !e.shiftKey) { e.preventDefault(); openConsole(s.clients.find(c => c.id === id), t.target, t.open.hash.slice(1)); } } }, t.note, t.img);
      t.el = h('div', { class: 'tile', 'data-key': key }, t.open, h('label', {}, box, t.cap));
      t.img.hidden = true;
      seen.observe(t.el);
      tiles.set(key, t);
      return t;
    }
    const wipe = t => { t.img.hidden = true; if (t.url) URL.revokeObjectURL(t.url); t.url = ''; t.img.removeAttribute('src'); };
    function drop(key) { const t = tiles.get(key); seen.unobserve(t.el); wipe(t); t.el.remove(); tiles.delete(key); }

    async function load(t) {
      t.loading = true; loads++;
      const px = Math.ceil(t.el.clientWidth * (devicePixelRatio || 1));
      try {
        const r = await fetch(`/api/screens/${t.id}?width=${px}${t.vm === undefined ? '' : `&vm=${encodeURIComponent(t.vm)}`}`, { signal: stop.signal });
        if (closed) return;
        if (r.headers.get('Content-Type') === 'image/jpeg') {
          const url = URL.createObjectURL(await r.blob()), old = t.url;
          t.img.src = t.url = url;
          await t.img.decode().catch(() => {});
          if (old) URL.revokeObjectURL(old);
          t.text = '';
          t.img.hidden = !t.screen;
        } else {
          const d = await r.json().catch(() => ({}));
          t.text = d.note || (t.screen && d.error ? 'No picture: ' + d.error : '');
          wipe(t);
        }
        t.next = Date.now() + (r.ok ? EVERY : AFTER_ERROR);
      } catch { t.next = Date.now() + AFTER_ERROR; } finally { t.loading = false; loads--; }
      const x = s && tiles.has(t.key) && views(s.clients.filter(y => y.id === t.id)).find(y => y.key === t.key);
      if (x) fill(t, x);
    }
    const timer = setInterval(() => {
      if (document.hidden || !s) return;
      if (p.turn !== '0' && document.fullscreenElement === wrap && Date.now() - turned > p.turn * 1000) { page++; turned = Date.now(); draw(); }
      const due = [...tiles.values()].filter(t => t.visible && t.screen && !t.loading && t.next <= Date.now()).sort((a, b) => a.next - b.next);
      for (const t of due.slice(0, AT_ONCE - loads)) load(t);
    }, 250);

    function fill(t, { c, vm }) {
      const many = t.key !== String(c.id), what = many ? `${label(c)}: ${nameOfVM(c, vm.vmId || '')}` : label(c);
      t.screen = c.screen; t.vm = vm ? vm.vmId || '' : undefined;
      if (!c.screen) { t.text = ''; if (!t.img.hidden) wipe(t); }
      const ct = c.screen === 'container' && ctFront(c);
      t.target = c.screen === 'vm' && vm ? 'vm/' + (vm.vmId || 'first') : ct ? `ct/${ct}/screen` : c.screen === 'agent' ? 'main' : '';
      t.open.href = `#client/${c.id}/${t.target.startsWith('vm') ? t.target + '/console' : ct ? `containers/${ct}/screen` : ctRunning(c).length ? 'containers' : ''}`;
      t.open.setAttribute('aria-label', `${what}, ${clientState(c)}`);
      swap(t.note, t.text ? h('b', {}, t.text) : c.screen ? 'Loading the picture...' : card(c));
      swap(t.cap, clientDot(c), h('span', {}, what), vm?.state === 'paused' ? h('span', { class: 'muted' }, 'paused') : null);
      t.box.checked = chosen.has(c.id);
      t.box.setAttribute('aria-label', `Choose ${label(c)}`);
      t.el.classList.toggle('on', chosen.has(c.id));
    }

    function draw() {
      if (!s) return;
      if (p.group && p.group !== '-' && !s.groups.some(g => g.id === p.group)) p.group = '';
      if (!states[p.state]) p.state = '';
      const list = shown(), isFull = document.fullscreenElement === wrap;
      for (const id of chosen) if (!list.some(c => c.id === id)) chosen.delete(id);
      // In full screen nobody scrolls, so the tiles are spread over pages.
      const min = Number(p.size);
      if (isFull) {
        const W = grid.clientWidth - 16, H = grid.clientHeight - 16, cols = Math.max(1, Math.round((W + 10) / (min + 10)));
        grid.style.setProperty('--cols', cols);
        per = cols * Math.max(1, Math.floor((H + 10) / ((W + 10) / cols * 10 / 16 + 38)));
      } else per = Infinity;
      const n = Math.max(1, Math.ceil(views(list).length / per));
      page = ((page % n) + n) % n;
      const now = per === Infinity ? views(list) : views(list).slice(page * per, (page + 1) * per);
      grid.style.setProperty("--tile", min + "px");
      grid.classList.toggle('fit', isFull);
      for (const key of [...tiles.keys()]) if (!now.some(x => x.key === key)) drop(key);
      now.forEach((x, i) => {
        const t = tiles.get(x.key) || tile(x.key, x.c.id);
        fill(t, x);
        if (grid.children[i] !== t.el) grid.insertBefore(t.el, grid.children[i] || null);
      });
      grid.querySelector('.none')?.remove();
      if (!list.length) grid.append(h('p', { class: 'none muted' }, s.clients.length ? 'No client fits these filters.' : 'No clients yet. Start a machine from the network or from an iPXE drive.'));
      swap(groupBox, s.groups.length ? groupSelect(s, p.group, v => { p.group = v; page = 0; keep(); draw(); }) : null);
      all.checked = list.length > 0 && list.every(c => chosen.has(c.id));
      command.disabled = !chosen.size;
      command.title = chosen.size ? '' : 'Tick clients first';
      info.textContent = chosen.size ? `${count(chosen.size, 'client')} chosen` : count(list.length, 'client');
      turn.hidden = !isFull;
      full.textContent = isFull ? 'Leave full screen' : 'Full screen';
      const step = by => () => { page += by; turned = Date.now(); draw(); };
      swap(pages, n > 1 ? [button('Back', step(-1), '', { 'data-k': 'back' }), h('span', { class: 'muted' }, `Page ${page + 1} of ${n}`), button('Next', step(1), '', { 'data-k': 'next' })] : null);
    }
    const again = () => { draw(); };
    document.addEventListener('fullscreenchange', again);
    addEventListener('resize', again);
    return {
      update(next) { s = next; draw(); },
      close() {
        closed = true; stop.abort(); clearInterval(timer); seen.disconnect();
        document.removeEventListener('fullscreenchange', again); removeEventListener('resize', again);
        if (document.fullscreenElement === wrap) document.exitFullscreen();
        for (const key of [...tiles.keys()]) drop(key);
      },
    };
  },
};
