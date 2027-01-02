// The frame for people of the group Technicians. They see the maintenance and nothing else of this server.
import { h, swap, button } from './ui.js';
import { maintenancePage } from './maintain.js';

export function technician(app, info, leave, start) {
  const view = h('main', { class: 'view' });
  let page = null, open = null;
  const route = () => {
    const p = location.hash.slice(1).split('/'), sub = p[0] === 'server' && p[1] === 'maintenance' ? p.slice(2) : [], key = sub.join('/');
    if (key === open) return;
    open = key; page?.close(); view.replaceChildren(); view.scrollTop = 0;
    back.hidden = !sub.length;
    page = maintenancePage.open(view, { swap, sub, onerror: e => { if (e.status === 401) { stop(); start(); } } });
  };
  const back = h('a', { class: 'btn', href: '#server/maintenance' }, 'All equipment');
  const stop = () => { removeEventListener('hashchange', route); page?.close(); };
  app.replaceChildren(h('div', { class: 'tech' }, h('header', { class: 'top' }, h('img', { src: 'icon.svg', alt: '' }), h('strong', {}, 'Maintenance'), back, h('span', { class: 'sp' }), h('span', { class: 'who' }, info.name || info.user), button('Sign out', () => { stop(); leave(); })), view));
  addEventListener('hashchange', route);
  route();
}
