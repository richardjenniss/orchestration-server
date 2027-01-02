// NetFlow of a client: which adapters it watches, and who gets the reports. The NetFlow server is in services.js.
import { h, api, toast, sentence, bytes, button, panel, table, field, text, number, select, check, form } from './ui.js';

const versions = [[9, 'NetFlow 9'], [10, 'IPFIX'], [5, 'NetFlow 5']];
const count = n => n.toLocaleString();
const stateOf = (dot, t) => h('span', { class: 'st' }, h('span', { class: 'dot ' + dot }), h('span', {}, t));

// adapters lists what can be watched: the client's own ones first, then those of its VMs.
function adapters(c) {
  const used = new Set(c.vms.flatMap(v => (v.config.nics || []).map(n => n.adapter)));
  return [...(c.inventory?.nics || []).filter(n => n.mac).map(n => ({ key: n.mac, mac: n.mac, name: `${n.name}, ${n.model || 'network adapter'}`, about: n.mac === c.bootMac ? 'Everything between this client with its VMs and the network' : used.has(n.mac) ? 'Used by a VM' : '', free: n.mac !== c.bootMac && !used.has(n.mac) })),
    ...c.vms.flatMap(v => (v.config.nics || []).map((n, i) => ({ key: `vm ${v.id} ${n.mac}`, vm: v.id, guest: n.mac, name: `${v.name}, adapter ${i + 1}`, about: 'Only this VM, also what it sends to other VMs' })))];
}

function settings(s, c, saved) {
  const f = c.netFlow || { on: false, sources: [], here: true, targets: [], version: 9, sampling: 1 }, server = s.services.find(x => x.kind === 'netflow');
  const on = check('Report the traffic of this client', f.on), l = adapters(c).map(a => {
    const was = (f.sources || []).find(x => (x.guest ? `vm ${x.vm || ''} ${x.guest}` : x.mac) === a.key) || (!c.netFlow && a.mac && a.mac === c.bootMac), box = check(h('span', {}, a.name, a.about ? h('span', { class: 'hint' }, ` ${a.about}`) : null), !!was);
    const listen = a.free ? check(h('span', {}, 'Only listens, at a mirror port of the switch', h('span', { class: 'hint' }, ' It then sees what the switch copies there, such as everything that goes to the router.')), !!was?.listen) : null;
    if (listen) { listen.style.marginLeft = '24px'; const sync = () => { listen.style.display = box.input.checked ? '' : 'none'; }; box.input.addEventListener('change', sync); sync(); }
    return { a, box, listen };
  });
  const here = check(server ? `The NetFlow server of this server (${server.name})` : 'The NetFlow server of this server, as soon as there is one', f.here), others = text((f.targets || []).join(', '), { placeholder: '10.77.0.5:9995' });
  const version = select(f.version, versions), sampling = number(Math.max(1, f.sampling || 1), { min: 1, max: 10000 });
  const el = form([field('', on), field('Adapters', h('div', {}, l.map(x => [x.box, x.listen]))),
    field('Send to', h('div', {}, here, server ? null : h('div', { class: 'hint' }, 'You can deploy it under ', h('a', { href: '#server/services' }, 'Server services'), '.'))), field('Other servers', others, 'Address and port, up to four separated by commas. Without a port, 9995 is used.'),
    h('details', { class: 'settings' }, h('summary', {}, 'More settings'), field('Format', version, 'NetFlow 9 fits almost every server. NetFlow 5 leaves IPv6 out.'), field('Sampling: one of', h('div', { class: 'inline' }, sampling, h('span', {}, 'packets')), 'With 1, every packet counts. A higher number takes less processor time on very fast links, and small connections can be missed.'))], async () => {
    await api('PUT', `/clients/${c.id}/netflow`, { on: on.input.checked, here: here.input.checked, targets: others.value.split(/[\s,]+/).filter(Boolean), version: Number(version.value), sampling: Number(sampling.value),
      sources: l.filter(x => x.box.input.checked).map(x => x.a.guest ? { vm: x.a.vm, guest: x.a.guest } : { mac: x.a.mac, listen: !!x.listen?.input.checked }) });
    delete el.dataset.dirty; toast(on.input.checked ? 'Saved. The client reports its traffic' : 'Saved. The client reports nothing'); saved();
  });
  el.addEventListener('input', () => { el.dataset.dirty = 1; });
  return panel('NetFlow', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'The client counts which machines talk to each other, how much and with which protocol, and reports that to a NetFlow server. It reports addresses, ports and amounts, never the contents.'), el));
}

export const clientFlows = {
  open(el, { refresh, swap, id }) {
    const now = h('div'), set = h('div'), result = h('div');
    let made = '';
    el.append(now, set);
    return { update(s, c) {
      const f = c.netFlow, st = c.online ? c.status?.netFlow : null, names = new Map(adapters(c).map(a => [a.key, a.name])), server = s.services.find(x => x.kind === 'netflow');
      swap(now, !f?.on ? null : !st ? h('div', { class: 'note' }, h('span', {}, c.online ? 'The client gets its settings in a few seconds.' : 'The client is off or runs a system of its own, so it reports nothing now.')) : null);
      if (f?.on && st) {
        const where = a => server && a === `${server.status?.address || ''}:9995` ? server.name : a;
        const body = h('div', {}, table(['Adapter', 'State', '#Packets', '#Traffic', '#Connections now', '#Reported'], st.sources.map(x => h('tr', {}, h('td', {}, names.get(x.key) || x.key), h('td', {}, x.error ? stateOf('pause', x.error) : stateOf('run', x.dropped ? `Watched, ${count(x.dropped)} packets missed` : 'Watched')),
          h('td', { class: 'num' }, count(x.packets)), h('td', { class: 'num' }, bytes(x.bytes)), h('td', { class: 'num' }, count(x.active)), h('td', { class: 'num' }, count(x.flows)))), 'The chosen adapters are gone.'),
        table(['Server', 'State', '#Packets sent'], (st.targets || []).map(x => h('tr', {}, h('td', { class: 'mono' }, where(x.address)), h('td', {}, x.error ? stateOf('err', x.error) : stateOf('run', 'Gets the reports')), h('td', { class: 'num' }, count(x.sent)))), 'There is no NetFlow server yet, so nothing is sent.'));
        now.append(now.box ||= h('div'));
        swap(now.box, panel('Now', body, server?.url && f.here ? h('a', { class: 'btn', href: server.url, target: '_blank', rel: 'noopener' }, 'Open the NetFlow server') : null));
        if (!result.parentNode || result.parentNode !== now) now.append(result);
        if (!result.firstChild) result.append(panel('Test', h('div', { class: 'in' }, h('p', { style: 'margin:0' }, 'Sends something to every server and looks whether it arrives.'), result.out = h('div')), button('Send a test', async e => {
          const b = e.currentTarget; b.disabled = true; b.textContent = 'Testing...';
          try { const l = await api('POST', `/clients/${id}/netflow/test`); result.out.replaceChildren(table(['Server', 'Result'], l.map(x => h('tr', {}, h('td', {}, x.name), h('td', {}, stateOf({ ok: 'run', bad: 'err' }[x.state] || 'pause', sentence(x.text))))))); } catch (x) { result.out.replaceChildren(); toast(x.message, true); }
          b.disabled = false; b.textContent = 'Send a test';
        })));
      }
      const k = JSON.stringify([c.netFlow, adapters(c), !!server]);
      if (k !== made && !set.querySelector('[data-dirty]')) { made = k; set.replaceChildren(settings(s, c, () => { made = ''; refresh(); })); }
    } };
  },
};
