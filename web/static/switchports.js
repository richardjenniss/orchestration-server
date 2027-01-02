// The switch follows the VLAN of a VM or container: the box beside the VLAN, what
// saving would change, how it went, and how this server may change a switch.
import { h, api, toast, sentence, button, field, text, number, select, check, form, modal, confirmBox } from './ui.js';

const none = { logins: [], adapters: {}, uses: [], unused: [] };
const of = s => s.switches || none;
export const loginOf = (s, device) => of(s).logins.find(l => l.device === device || l.found.some(f => f.id === device));
const show = (e, on) => { e.style.display = on ? '' : 'none'; };
const kinds = { snmp: 'SNMP', mikrotik: 'MikroTik', unifi: 'UniFi controller' };

// ---- beside the VLAN ----

// switchBox has the two boxes of an adapter. adapter returns its address, or nothing in a profile.
export function switchBox(s, value, adapter, changed = () => {}) {
  const box = check('Set up the switch', !!value), way = check('Also on the way to the router', value === 'router'), at = h('span', { class: 'muted' });
  const el = h('div', { class: 'swport' }, box, at, way);
  let vlan = 0;
  const draw = id => {
    vlan = id;
    const mac = adapter(), a = mac && of(s).adapters[mac];
    const why = !of(s).logins.length ? 'No switch is added that this server may change. Add it on the Network map.' : !mac ? '' : a?.can ? '' : sentence(a?.why || 'the switch port of this adapter is not known');
    box.input.disabled = !!why && !box.input.checked;
    at.textContent = why || (mac ? a.text : 'For every client that uses this profile');
    show(el, !!vlan); show(way, box.input.checked);
  };
  box.input.addEventListener('change', () => { draw(vlan); changed(); });
  return { el, draw, get value() { return !vlan || !box.input.checked ? '' : way.input.checked ? 'router' : 'port'; } };
}

const nicKey = l => JSON.stringify((l || []).map(n => [n.adapter, n.vlan || 0, n.switch || '']));

// switchPreview shows what saving these adapters changes on switches. It returns
// what to do after saving, or nothing when somebody changed their mind.
export async function switchPreview(s, was, body) {
  const nothing = async () => {};
  if (!of(s).logins.length || nicKey(was) === nicKey(body.nics)) return nothing;
  const p = await api('POST', '/switches/preview', { ...body, nics: body.nics.map(n => ({ adapter: n.adapter, mac: n.mac || '', model: '', vlan: n.vlan, switch: n.switch || '' })) });
  if (!p.changes.length && !p.problems.length && !p.remove.length) return nothing;
  const gone = p.remove.map(x => { const c = check(`Take ${x.text}${x.whole ? ', and delete the VLAN that this server has created there' : ''}`.replace(/^Take (VLAN \d+) on /, 'Take $1 off '), false); c.id_ = x.id; return c; });
  const list = (title, l, cls) => l.length ? [h('p', { style: 'margin-bottom:4px' }, h('strong', {}, title)), h('ul', { class: cls || null, style: 'margin-top:0' }, l.map(x => h('li', {}, sentence(x))))] : null;
  const ok = await confirmBox(p.changes.length ? 'This changes the switch' : p.problems.length ? 'The switch can\'t be set up now' : 'Nobody needs this VLAN there any more', h('div', { class: 'swplan' },
    list('What changes', p.changes), p.changes.length ? h('p', { class: 'muted' }, 'This server watches for a minute whether the client and the switch still answer. If not, it takes the change back.') : null,
    list('Not possible now', p.problems), p.problems.length ? h('p', { class: 'muted' }, 'The setting is saved, and the switch is set as soon as it is possible.') : null,
    list('Good to know', p.notes), gone.length ? [h('p', { style: 'margin-bottom:4px' }, h('strong', {}, 'No longer needed')), gone.map(c => h('div', {}, c)), h('p', { class: 'muted' }, 'Leave it if something else on that port uses the VLAN. You find it again on the Network map.')] : null), p.changes.length ? 'Save and change the switch' : 'Save');
  if (!ok) return null;
  return async () => {
    const ids = gone.filter(c => c.input.checked).map(c => c.id_);
    if (ids.length) await api('POST', '/switches/unused', { ids }).catch(e => toast(e.message, true));
  };
}

const usesOf = (s, c, kind, id) => of(s).uses.filter(u => u.client === c.id && u.kind === kind && u.id === id);
export const switchText = (s, c, kind, id) => usesOf(s, c, kind, id).filter(u => u.ports).map(u => `${u.ports}: ${{ ok: `carries VLAN ${u.vlan}`, working: 'is being set', failed: 'not set' }[u.state] || 'not set yet'}`).join('; ');

// switchNotes tell about what didn't work, or is still to do by hand.
export function switchNotes(s, c, kind, id, refresh) {
  const again = async () => { try { await api('POST', '/switches/retry', {}); } catch (e) { toast(e.message, true); } refresh(); };
  return usesOf(s, c, kind, id).flatMap(u => [
    u.state === 'failed' ? h('div', { class: 'note bad' }, h('span', {}, `The switch is not set for VLAN ${u.vlan}: ${u.error}. The task list has the details.`), button('Try again', again, '', { 'data-k': `sw-${id}-${u.vlan}` })) : null,
    u.state === 'waiting' ? h('div', { class: 'note warn' }, h('span', {}, `The switch is not set for VLAN ${u.vlan} yet: ${u.error}.`)) : null,
    u.state === 'working' ? h('div', { class: 'note' }, h('span', { role: 'status' }, `The switch is being set for VLAN ${u.vlan}. This server watches for a minute whether everything still answers.`)) : null,
    ...u.hand.map(x => h('div', { class: 'note warn' }, h('span', {}, x + '.')))].filter(Boolean));
}

// ---- how this server may change a switch ----

const secret = has => h('input', { type: 'password', autocomplete: 'new-password', placeholder: has ? 'Saved. Leave empty to keep it' : '' });

// editSwitch opens the access of a switch. l is the saved one, or has its kind
// only. device is the one on the map that it is for, if there is one.
export function editSwitch(l, device, refresh) {
  const isNew = !l.id, kind = l.kind, v3 = device?.version === '3', a = l.snmp || {};
  const address = text(l.address || device?.address, { required: true, placeholder: '10.77.0.2', disabled: kind === 'snmp' }), port = number(l.port || '', { min: 1, max: 65535, placeholder: 'Automatic' });
  const user = text(l.user ?? (isNew ? '' : a.user)), pw = secret(l.hasPassword), key = secret(l.hasKey), site = text(l.site || 'default', { required: true });
  const by = select(!isNew && !l.hasKey ? 'user' : 'key', [['key', 'API key (UniFi OS)'], ['user', 'User name and password']]);
  const tls = select(isNew || l.plain ? 'plain' : 'tls', [['plain', 'API without encryption'], ['tls', 'API-SSL, encrypted']]), renew = check('Trust its certificate anew, because it was renewed', false);
  const community = secret(!isNew), auth = select(a.authProto || 'SHA', [['', 'None'], ...['SHA', 'SHA-256', 'SHA-512', 'MD5'].map(p => [p, p])]), authKey = secret(!isNew);
  const priv = select(a.privProto || 'AES-128', [['', 'None'], ...['AES-128', 'AES-256', 'AES-256 (Blumenthal)', 'DES'].map(p => [p, p])]), privKey = secret(!isNew);
  if (kind === 'snmp') user.value = a.user || '';
  const result = h('div', { role: 'status' });

  const rowKey = field('API key', key, 'In UniFi: Settings > Control Plane > Integrations. The names differ between versions.'), rowUser = field('User name', user, 'A local administrator of UniFi, not an account of ui.com.'), rowPw = field('Password', pw), rowRenew = field('Certificate', renew);
  const code = t => h('div', { class: 'mono', style: 'overflow-wrap:anywhere' }, t);
  const rows = {
    snmp: () => [h('p', { class: 'lead' }, 'To change the VLANs of ports, this server needs write access over SNMP. Many switches have a second community or user for that.'), field('Address', address),
      v3 ? [field('User', user, 'Empty: the same as for reading.'), field('Authentication', auth), field('Authentication password', authKey), field('Encryption', priv), field('Encryption password', privKey)]
        : field('Community for writing', community, 'Empty: the same as for reading. Anyone who knows it can change the switch, and SNMP v1 and v2c send it without encryption.'),
      h('p', { class: 'muted' }, 'This works with switches that have the standard VLAN table, also for writing. A change over SNMP may be gone after a restart of the switch. This server then sets it again.')],
    mikrotik: () => [h('p', { class: 'lead' }, 'MikroTik allows no changes of VLANs over SNMP, so this server uses the router\'s own API.'), field('Address', address), field('User name', user), rowPw,
      field('Connection', tls, 'API-SSL needs a certificate on the router, see IP > Services. Without encryption, the password can be read by whoever listens on the network between this server and the router.'), field('Port', port), isNew ? null : rowRenew,
      h('div', { class: 'note' }, h('div', {}, 'Better than the admin account is a user of its own. In the router\'s terminal:', code('/user group add name=orchestration policy=read,write,api'), code('/user add name=orchestration group=orchestration password=...')))],
    unifi: () => [h('p', { class: 'lead' }, 'The controller is in charge of all UniFi switches. They appear on the map by themselves.'), field('Address', address, 'Of the UniFi console or the computer with UniFi Network, not of a switch.'), field('Port', port), field('Sign in with', by), rowKey, rowUser, rowPw,
      field('Site', site, 'Its ID, as it stands in the address of UniFi\'s web page. The first one is called "default".'), isNew ? null : rowRenew,
      h('div', { class: 'note warn' }, h('span', {}, 'UniFi has no official way for other programs to set VLANs on ports. This server uses the same interface as UniFi\'s own web page. An update of UniFi can change it, and then this stops working until this server is updated too.'))],
  }[kind]();
  const sync = () => {
    if (kind === 'unifi') { show(rowKey, by.value === 'key'); show(rowUser, by.value === 'user'); show(rowPw, by.value === 'user'); }
    if (kind === 'mikrotik') show(rowRenew, tls.value === 'tls');
  };
  by.addEventListener('change', sync); tls.addEventListener('change', sync); sync();

  const body = more => {
    const b = { kind, device: kind === 'unifi' ? '' : device?.id || l.device || '', newCert: renew.input.checked, ...more };
    if (kind === 'snmp') return { ...b, snmp: v3 ? { address: '', port: 0, version: '3', user: user.value.trim(), authProto: auth.value, authKey: authKey.value, privProto: auth.value && priv.value, privKey: privKey.value } : { address: '', port: 0, version: device.version, community: community.value } };
    Object.assign(b, { address: address.value.trim(), port: Number(port.value) || 0 });
    if (kind === 'mikrotik') return { ...b, user: user.value, password: pw.value, plain: tls.value === 'plain' };
    return { ...b, site: site.value.trim(), ...(by.value === 'key' ? { apiKey: key.value } : { user: user.value, password: pw.value }) };
  };
  const send = more => api(isNew ? 'POST' : 'PUT', '/switches' + (isNew ? '' : '/' + l.id), body(more));
  const test = button('Test', async () => {
    test.disabled = true; result.replaceChildren(h('p', { class: 'muted' }, 'Asking...'));
    try {
      const r = await send({ test: true });
      result.replaceChildren(h('div', { class: 'note' + (r.note ? ' warn' : '') }, h('span', {}, `It answers: ${r.found.map(f => [f.name, f.model].filter(Boolean).join(', ')).join('; ') || 'no switch yet'}. ${r.ports} ports. ${r.note || 'It may change VLANs.'} Nothing was changed.`)));
    } catch (e) { result.replaceChildren(h('p', { class: 'err', role: 'alert' }, sentence(e.message))); }
    test.disabled = false;
  });
  const d = modal(isNew ? `${device ? 'Allow changes over' : 'Add'} ${kinds[kind]}` : `Access to ${l.address}`, form([rows, result], async () => {
    const r = await send();
    d.close(); toast(r.note || (kind === 'unifi' ? `Saved. ${r.found.length} UniFi switch${r.found.length === 1 ? '' : 'es'} found` : 'Access saved')); refresh();
  }, 'Save', [isNew ? null : button('Remove access', async () => {
    if (!await confirmBox('Remove the access', 'This server can\'t change this switch any more. What it has set there stays, and it forgets what that was.', 'Remove', true)) return;
    try { await api('DELETE', '/switches/' + l.id); d.close(); } catch (e) { toast(e.message, true); }
    refresh();
  }, 'danger'), button('Cancel', () => d.close()), test]));
}

// unusedNote offers to take off what no VM or container needs any more.
export function unusedNote(s, refresh) {
  const l = of(s).unused;
  if (!l.length) return null;
  return h('div', { class: 'note' }, h('span', {}, `No VM or container needs this any more: ${l.slice(0, 3).map(x => x.text).join('; ')}${l.length > 3 ? ` and ${l.length - 3} more` : ''}.`), button('Take off', () => {
    const boxes = l.map(x => { const c = check(x.text + (x.whole ? ' (the VLAN was created by this server and is deleted there)' : ''), true); c.id_ = x.id; return c; });
    const d = modal('Take unused VLANs off the switch', form([h('p', { class: 'lead' }, 'This server has set these VLANs. Keep those that something else uses by now.'), boxes.map(b => h('div', {}, b))], async () => {
      await api('POST', '/switches/unused', { ids: boxes.filter(b => b.input.checked).map(b => b.id_) });
      d.close(); toast('The switch is being changed. See the task list'); refresh();
    }, 'Take off', [button('Cancel', () => d.close())]));
  }, '', { 'data-k': 'unused' }));
}
