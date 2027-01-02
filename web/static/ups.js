// The page Power: the UPSs, what they say, and what happens in a long power cut. See ups.go and powercut.go.
import { h, swap, api, toast, sentence, when, button, panel, list, meter, field, text, number, select, check, form, modal, confirmBox } from './ui.js';
import { snmpFields } from './snmpform.js';
import { historyCharts, spans, keepState } from './readings.js';

// swap keeps panels that look the same, so the buttons look at the latest state.
let latest = null;
const fresh = u => latest.power.ups.find(x => x.id === u.id) || u;
const num = (v, k) => v.vars[k] === undefined ? null : Number(v.vars[k]);
const machine = (s, id) => !id ? 'this server' : s.clients.find(c => c.id === id)?.name || 'a client that was deleted';
const ago = t => { const n = Math.max(0, Math.round((Date.now() - new Date(t)) / 1000)); return n < 60 ? `${n} s` : n < 3600 ? `${Math.floor(n / 60)} min ${n % 60} s` : `${Math.floor(n / 3600)} h ${Math.floor(n % 3600 / 60)} min`; };
const flags = { OL: 'On mains', OB: 'On battery', CHRG: 'charging', LB: 'battery nearly empty', RB: 'battery has to be replaced', OVER: 'overloaded', BYPASS: 'in bypass', OFF: 'output off', BOOST: 'raises a low voltage', TRIM: 'lowers a high voltage', CAL: 'tests its battery' };
const stateText = v => v.status.split(/\s+/).map(f => flags[f]).filter(Boolean).join(', ') || v.status;

// planText says in words what happens in a long power cut.
function planText(s, u) {
  const p = u.plan;
  if (!p.on) return 'Nothing is shut down.';
  const when = [p.minutes ? `after ${p.minutes} minutes on battery` : '', p.charge ? `at ${p.charge}% charge` : '', p.left ? `when ${p.left} minutes are left` : ''].filter(Boolean).join(', or ');
  const l = p.clients.map(id => machine(s, id)), all = l.length > 1 ? `${l.slice(0, -1).join(', ')} and ${l.at(-1)}` : l[0];
  const who = all ? `${all} shut${l.length > 1 ? '' : 's'} down${p.server ? ', and then this server' : ''}` : 'this server shuts down';
  return `${when.charAt(0).toUpperCase()}${when.slice(1)}: ${who}.${p.cut ? ' Then the UPS turns its output off.' : ''}${p.wake && p.clients.length ? ` When the power is back${p.wakeCharge ? ` and the battery has ${p.wakeCharge}%` : ''}, the clients start again.` : ''}`;
}

function planFields(s, u, from) {
  const p = u.plan, on = check('Shut down in order before the battery is empty', p.on), boxes = s.clients.map(c => [c.id, check(`${c.name} (${c.id})`, p.clients?.includes(c.id))]), server = check('This server too, as the last one', p.server);
  const minutes = number(p.minutes || '', { min: 0, max: 1440, placeholder: 'Never' }), charge = number(p.charge || '', { min: 0, max: 95, placeholder: 'Never' }), left = number(p.left || '', { min: 0, max: 1440, placeholder: 'Never' });
  const wake = check('Start the clients again when the power is back', p.wake), wakeCharge = number(p.wakeCharge ?? 30, { min: 0, max: 100 }), cut = check('Let the UPS turn its output off after this server, and on again with the power', p.cut);
  const cutRow = h('div', {}, cut, h('p', { class: 'hint' }, 'Without this, a server that has shut down stays off when the power comes back before the battery is empty. Everything on this UPS loses its power, about 2 minutes after this server began to shut down. Turn on "Restore on AC power loss" in the BIOS of the server.'));
  const lasts = s.readings.find(x => x.key === `ups:${u.id}/battery.runtime`)?.value, short = lasts > 0 && lasts < 12 ? h('p', { class: 'fail' }, `This UPS says that its battery lasts only ${Math.round(lasts)} minutes at the present load. Plug less into it, or shut down after 1 or 2 minutes.`) : null;
  const box = h('div', {}, h('div', { class: 'lab' }, 'What is plugged into this UPS'), h('div', { class: 'grid' }, boxes.map(b => b[1])), server, h('h3', { style: 'margin-top:14px' }, 'When'), h('p', { class: 'hint' }, 'What comes first counts. A PC that is on two UPSs shuts down only when both of them say so. Shutting down can take 8 minutes: up to 6 for the clients with their VMs, and then this server.'), short,
    field('Minutes on battery', minutes), field('Battery charge (%)', charge), field('Minutes left, as the UPS says', left), h('h3', {}, 'Afterwards'), wake, field('Wait for a charge of (%)', wakeCharge, 'Otherwise the next power cut finds an empty battery.'), cutRow);
  const sync = () => { box.style.display = on.input.checked ? '' : 'none'; cutRow.style.display = server.input.checked && from() === 0 ? '' : 'none'; };
  for (const c of [on, server]) c.input.addEventListener('change', sync);
  sync();
  return { el: h('div', {}, h('h3', {}, 'In a long power cut'), on, box), sync, get value() {
    return { on: on.input.checked, clients: boxes.filter(b => b[1].input.checked).map(b => b[0]), server: server.input.checked, minutes: Number(minutes.value) || 0, charge: Number(charge.value) || 0, left: Number(left.value) || 0, wake: wake.input.checked, wakeCharge: Number(wakeCharge.value) || 0, cut: cut.input.checked && server.input.checked && from() === 0 };
  } };
}

function editUPS(s, u, found, refresh) {
  const isNew = !u;
  u = u || { name: found?.maker ? `${found.maker.split(' ')[0] === 'Cyber' ? 'CyberPower' : found.maker.split(' ')[0]} UPS` : '', room: '', circuit: '', usb: found?.usb, plan: { on: false, clients: [], wake: true, wakeCharge: 30, minutes: 5, charge: 50, left: 8 } };
  const name = text(u.name, { required: true, placeholder: 'UPS in the rack' }), room = text(u.room, { placeholder: 'Optional' }), circuit = text(u.circuit, { placeholder: 'For example 7, or north wall' });
  const snmp = u.usb ? null : snmpFields(u.snmp, u, true);
  const plan = planFields(s, u, () => u.usb ? u.usb.from : -1);
  const d = modal(isNew ? 'Add UPS' : u.name, form([u.usb ? h('p', { class: 'lead' }, `${u.usb.name || 'UPS'}, plugged into ${machine(s, u.usb.from)} by USB.${u.usb.from ? ' It can be read while that PC runs our Linux.' : ''}`) : h('p', { class: 'lead' }, 'The UPS needs a network card, for example CyberPower\'s RMCARD. Plug the card into the same switch as this server.'),
    field('Name', name), field('Room', room), field('Circuit', circuit, 'The fuse or outlet that feeds it. With UPSs on two circuits, a report can tell a power cut of the whole building from a blown fuse.'), snmp?.el, plan.el], async () => {
    await api(isNew ? 'POST' : 'PUT', '/ups' + (isNew ? '' : '/' + u.id), { name: name.value, room: room.value, circuit: circuit.value, ...(u.usb ? { usb: u.usb } : { snmp: snmp.value }), plan: plan.value });
    d.close(); toast('UPS saved'); refresh();
  }, isNew ? 'Add UPS' : 'Save', [button('Cancel', () => d.close())]));
}

function historyWindow(s, u) {
  const keys = ['input.voltage', 'battery.charge', 'ups.load', 'input.frequency', 'battery.runtime'], items = keys.map(k => s.readings.find(x => x.key === `ups:${u.id}/${k}`)).filter(Boolean);
  const span = select(86400, spans, { 'aria-label': 'Time' }), box = h('div'), fail = h('p', { class: 'fail', role: 'alert' });
  const load = async () => {
    const to = Date.now(), from = to - span.value * 1000;
    try {
      const t = await api('GET', `/timeline?${new URLSearchParams({ from, to, kinds: 'power' })}`), battery = t.moments.filter(m => m.source === `ups:${u.id}` && m.key?.endsWith('/battery')).map(m => [new Date(m.time).getTime(), m.end ? new Date(m.end).getTime() : to]);
      const c = historyCharts(items, { battery });
      box.replaceChildren(c.el, battery.length ? h('p', { class: 'muted' }, 'The gray areas are the times on battery.') : '');
      await c.load(from, to); fail.textContent = '';
    } catch (e) { fail.textContent = sentence(e.message); }
  };
  span.addEventListener('change', load);
  const d = modal(`${u.name}, history`, items.length ? [h('div', { class: 'actions', style: 'justify-content:flex-start;margin:0 0 10px' }, span), box, fail] : h('p', {}, 'Nothing was measured yet.'));
  d.classList.add('wide');
  if (items.length) load();
}

function upsPanel(s, u, refresh) {
  const charge = num(u, 'battery.charge'), load = num(u, 'ups.load'), run = num(u, 'battery.runtime'), watts = num(u, 'ups.realpower') ?? (load !== null && num(u, 'ups.realpower.nominal') ? Math.round(load * num(u, 'ups.realpower.nominal') / 100) : null);
  const dot = !u.ok ? 'pause' : u.onBattery ? 'err' : u.state === 'bad' ? 'err' : u.state ? 'pause' : 'run';
  const now = !u.ok ? sentence(u.problem) : u.onBattery ? `On battery for ${ago(u.since)}` : stateText(u);
  return panel(u.name, h('div', { class: 'in' }, h('p', { style: 'margin-top:0' }, h('span', { class: 'st' }, h('span', { class: 'dot ' + dot }), h('span', {}, now))),
    u.ok ? h('div', { class: 'grid' }, charge === null ? null : meter('Battery', `${charge}%`, charge / 100), load === null ? null : meter('Load', `${load}%${watts !== null ? `, about ${watts} W` : ''}`, load / 100)) : null,
    list([u.ok && num(u, 'input.voltage') !== null && ['Supply', `${num(u, 'input.voltage')} V${num(u, 'input.frequency') ? `, ${num(u, 'input.frequency')} Hz` : ''}`], u.ok && num(u, 'output.voltage') !== null && ['Output', `${num(u, 'output.voltage')} V`], u.ok && run !== null && ['Battery lasts', `About ${Math.round(run / 60)} minutes at this load`],
      u.room && ['Room', u.room], ['Circuit', u.circuit || h('span', { class: 'muted' }, 'Not entered')], ['Read', u.usb ? `By USB on ${machine(s, u.usb.from)}` : `Over the network at ${u.snmp.address}`], (u.vars['ups.model'] || u.usb?.name) && ['Model', [u.vars['ups.mfr'], u.vars['ups.model'] || u.usb?.name].filter(Boolean).join(' ')],
      u.vars['ups.test.result'] && ['Last battery test', u.vars['ups.test.result']], ['Long power cut', planText(s, u)]])),
  button('History', () => historyWindow(latest, fresh(u)), '', { 'data-k': 'history-' + u.id }), button('Test battery', async () => {
    if (!await confirmBox(`Test the battery of ${u.name}`, 'For a few seconds, everything on this UPS runs from its battery. If the battery is bad, the power can fail. Save your work on those PCs first.', 'Start the test', true)) return;
    try { await api('POST', `/ups/${u.id}/test`); toast('The battery test has started. The result comes into the timeline'); } catch (e) { toast(e.message, true); }
  }, '', { disabled: !u.ok || !u.canTest || u.onBattery, title: u.canTest ? null : 'This UPS has no battery test that can be started from here', 'data-k': 'test-' + u.id }),
  button('Edit', () => editUPS(latest, fresh(u), null, refresh), '', { 'data-k': 'edit-' + u.id }), button('Remove', async () => {
    if (!await confirmBox(`Remove ${u.name}`, 'It is not watched anymore, and nothing shuts down in a power cut because of it. What was recorded stays in the timeline.', 'Remove', true)) return;
    try { await api('DELETE', `/ups/${u.id}`); refresh(); } catch (e) { toast(e.message, true); }
  }, 'danger', { 'data-k': 'drop-' + u.id }));
}

export const powerPage = {
  open(el, { refresh }) {
    return { update(s) {
      latest = s; keepState(s);
      const p = s.power, c = p.cut;
      const names = l => l.map(id => machine(s, id)).join(', ');
      swap(el, c ? h('div', { class: 'note warn' }, h('span', {}, c.done ? `The PCs ${names(c.clients) || '(none was on)'} were shut down because of the power cut at ${when(c.began)}. They start again once the power is back and the battery has enough charge, if the plan says so.` : `Because of the power cut, ${names(c.clients) || 'no client'}${c.server ? ' and this server' : ''} shut down now.`)) : null,
        p.found.map(f => h('div', { class: 'note' }, h('span', {}, `${f.usb.name || f.maker} is plugged into ${f.usb.from ? f.on : 'this server'} and not set up yet.`), button('Set up', () => editUPS(latest, null, f, refresh), 'primary', { 'data-k': `found-${f.usb.from}-${f.usb.port}` }))),
        p.ups.map(u => upsPanel(s, u, refresh)),
        panel(p.ups.length ? 'Another UPS' : 'No UPS yet', h('div', { class: 'in' }, h('p', { class: 'lead' }, 'Plug the USB cable of a UPS into this server or into a client, and it shows up here by itself. A UPS with a network card is added by hand. This server then records every power cut to the second, tells you about it, and can shut the PCs down in order.')), button('Add UPS with a network card', () => editUPS(latest, null, null, refresh), '', { 'data-k': 'add-ups' })));
    } };
  },
};
