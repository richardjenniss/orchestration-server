// The tree of machines at the left, with the VMs and containers on each of them,
// and the line above a page with what can be done with the selected one.
import { h, svg, api, toast, sentence, duration, confirmBox } from './ui.js';
import { icons } from './icons.js';
import { isHost, machineOf, kindOf, nameIn, machineLink, newVMLink } from './machines.js';
import { popup } from './drawers.js';
import { clientLamp, clientState, runningVM, vmActions, vmOf, partOf, act } from './client.js';
import { vmAddress } from './hypervisor.js';
import { clientPower, serverPower, wake, isUp, starts } from './power.js';
import { ctLive, ctAct, startCT } from './containers.js';
import { openConsole } from './console.js';
import { setupRuns } from './deploy.js';
import { sendClients, vmMachine, ctMachine } from './glpi.js';
import { serviceLook, serviceAct } from './services.js';
import { awayControls, placeText } from './vmaway.js';

// ---- what a part is and does ----

// look says how a part of the tree appears: its icon, a dot for its state, and that in words.
function look(p) {
  if (p.kind === 'server') return { icon: 'server', dot: p.s.applyError ? 'err' : 'run', state: p.s.applyError ? 'Needs attention' : 'On', name: 'Server' };
  if (p.kind === 'client') return { icon: 'pc', dot: clientLamp(p.c), state: clientState(p.c), name: `${p.c.id} (${p.c.name})` };
  if (p.kind === 'svc') { const [dot, state] = serviceLook(p.x); return { icon: 'ct', dot, state, name: p.x.name }; }
  const ready = p.c.online && p.c.mode === 'hypervisor', off = ready ? 'Stopped' : p.c.online || isHost(p.c) ? 'Not available now' : 'Client is offline';
  if (p.kind === 'vm') {
    const r = runningVM(p.c, p.v.id);
    if (p.v.away) return { icon: 'vm', dot: '', state: placeText(p.v), name: p.v.name };
    return { icon: 'vm', dot: r ? r.state === 'paused' ? 'pause' : 'run' : '', state: r ? r.state === 'paused' ? 'Paused' : `Running for ${duration(r.uptimeSec)}` : off, name: p.v.name };
  }
  const l = ctLive(p.c, p.x.id), on = !!l && l.state !== 'stopped';
  return { icon: 'ct', dot: l?.state === 'running' ? 'run' : on ? 'pause' : l?.error ? 'err' : '', state: l?.state === 'running' ? `Running for ${duration(l.uptimeSec)}` : on ? l.state === 'starting' ? 'Starting' : 'Stopping' : off, name: p.x.name };
}

const to = a => { location.hash = a; };
async function restartVM(c, v, refresh) {
  if (!await confirmBox(`Restart ${v.name}`, 'The VM is shut down properly and started again. Work in it that is not saved can be lost.', 'Restart')) return;
  try { await api('POST', `/clients/${c.id}/action`, { action: 'restart', orderly: true, vm: v.id }); toast(`${v.name} restarts`); } catch (e) { toast(e.message, true); }
  refresh();
}

// controls lists what can be done with a part: main has the buttons, more the rest. A PC and the server have only the menu.
function controls(s, p, refresh) {
  const c = p.c, x = p.x, i = (id, label, run, can, why, cls) => ({ id, label, run, off: !can, why: can ? null : why, cls, icon: { restart: 'reset' }[id] || id });
  if (p.kind === 'server') return { main: [], more: [i('restart', 'Restart', () => serverPower(s, true), true), i('shutdown', 'Shut down', () => serverPower(s, false), true), null,
    i('new-vm', 'Deploy new VM', () => to(newVMLink(s.host.own)), !s.host.vms.problem, s.host.vms.problem && sentence(s.host.vms.problem))] };
  if (p.kind === 'client') {
    const on = isUp(c);
    return { main: [], more: [i('start', 'Start', () => wake(c, refresh), !on, 'It is on already'), i('restart', 'Restart', () => clientPower(c, true, refresh), on, 'It is off'), i('shutdown', 'Shut down', () => clientPower(c, false, refresh), on, 'It is off'), null,
      i('console', 'Console', () => openConsole(c, 'main', `client/${c.id}/screen`), on, 'It is off'), i('new-vm', 'Deploy new VM', () => to(`client/${c.id}/new-vm`), !!c.inventory, 'The PC has to start from this server once first')] };
  }
  if (p.kind === 'svc') {
    const run = x.status?.state === 'running', ready = x.state === 'ready' && !x.busy, why = x.busy ? `${x.busy.what} is running` : x.state !== 'ready' ? 'The deployment is not finished' : run ? 'It runs already' : 'It is not running', go = a => () => serviceAct(s, x, a, refresh);
    return { main: [i('start', 'Start', go('start'), ready && !run, why), i('restart', 'Restart', go('restart'), ready && run, why), i('shutdown', 'Shut down', go('stop'), ready && run, why), i('console', 'Console', () => to(`server/services/${x.id}/terminal`), run, why)],
      more: x.url ? [i('web', 'Open its web page', () => open(x.url, '_blank', 'noopener'), run, why)] : [] };
  }
  if (p.kind === 'ct') {
    const l = ctLive(c, x.id), ready = c.online && c.mode === 'hypervisor', on = !!l && l.state !== 'stopped', run = l?.state === 'running', why = !c.online ? 'The client is offline' : !ready ? 'The client does not run the hypervisor' : on ? 'It runs already' : 'It is not running';
    const ask = (action, title, text, label) => async () => { if (await confirmBox(title, text, label, true)) ctAct(c, x, action, refresh); }, page = k => `client/${c.id}/containers/${x.id}/${k}`;
    return { main: [i('start', 'Start', () => startCT(c, x, refresh), ready && !on, why), i('restart', 'Restart', ask('restart', `Restart ${x.name}`, 'The programs in the container are ended and it starts again. Unsaved work in it can be lost.', 'Restart'), run, why), i('shutdown', 'Shut down', () => ctAct(c, x, 'stop', refresh), run, why),
      i('console', 'Console', () => run ? openConsole(c, `ct/${x.id}/shell`, page('shell')) : to(page('shell')), true)],
    more: [x.config.desktop ? i('desktop', 'Desktop', () => openConsole(c, `ct/${x.id}/screen`, page('screen')), !!l?.desktop, 'Its desktop is not running') : null,
      x.config.noScreen ? null : i('front', 'Show on the client\'s monitor', () => ctAct(c, x, 'front', refresh), run && !l.front, run ? 'It is shown there' : why), i('glpi', 'Send to GLPI', () => sendClients([ctMachine(c, x)], s, refresh), c.online, 'The client is offline'), null,
      i('stop', 'Stop at once', ask('kill', `Stop ${x.name} at once`, 'This is like pulling the power plug. Unsaved work in the container is lost.', 'Stop at once'), on, why, 'danger')] };
  }
  {
    const v = p.v, a = vmActions(c, v.id, refresh), { on, paused } = a, setup = setupRuns(c), can = setup ? {} : a.can, page = `client/${c.id}/${vmAddress(v)}/console`;
    const no = setup ? `An installation is running on this ${kindOf(c)}` : a.why || (!c.online ? `The ${kindOf(c)} is offline` : !vmOf(c) ? `The ${kindOf(c)} does not run the hypervisor` : on ? paused ? 'It is paused' : 'It runs already' : 'It is not running');
    return { main: [i('start', 'Start', a.start, can.start, a.can.start || on || a.why || setup || !vmOf(c) ? no : 'A test, scan, backup or restore is running'), i('restart', 'Restart', () => restartVM(c, v, refresh), can.shutdown, no), i('shutdown', 'Shut down', a.shutdown, can.shutdown, no), i('console', 'Console', () => on ? openConsole(c, vmAddress(v), page) : to(page), true)],
      more: [paused ? i('resume', 'Resume', () => act(c, 'resume', refresh, false, v.id), !setup, no) : i('pause', 'Pause', () => act(c, 'pause', refresh, false, v.id), on && !setup, no),
        i('glpi', 'Send to GLPI', () => sendClients([vmMachine(c, v)], s, refresh), c.online, `The ${kindOf(c)} is offline`), null, ...awayControls(s, c, v, i, refresh), null, i('reset', 'Reset', a.reset, can.reset, no), i('stop', 'Stop', a.stop, can.stop, no, 'danger')] };
  }
}

export const serverPart = s => ({ kind: 'server', s, key: 'server' });
// partAt finds a part again by its address, in the newest state.
function partAt(s, key) {
  const [kind, id, ...rest] = key.split('/');
  if (key === 'server') return serverPart(s);
  if (kind === 'server') { const x = s.services.find(y => y.id === rest[0]); return x ? { kind: 'svc', x, key } : null; }
  const c = machineOf(s, Number(id)), p = c && partOf(c, rest.join('/'));
  return p?.key === key ? p : null;
}
export const servicePart = (s, id) => partAt(s, `server/services/${id}`);
// press runs one of the controls. A page is drawn again only when it looks different, so it asks for the newest state.
function press(latest, key, id, refresh) {
  const s = latest(), p = partAt(s, key);
  if (!p) return;
  const l = controls(s, p, refresh), x = [...l.main, ...l.more].find(y => y?.id === id);
  if (x && !x.off) x.run(); else refresh();
}
const pressed = (l, latest, key, refresh) => l.map(x => x && { ...x, run: () => press(latest, key, x.id, refresh) });

// openMenu opens the menu of a part: what it is, how it is, and all that can be done with it. where is as for popup.
function openMenu(latest, key, where, refresh) {
  const now = latest(), p = partAt(now, key);
  if (!p) return;
  const l = controls(now, p, refresh), a = look(p), parts = [l.main, l.more].filter(x => x.some(Boolean)), c = p.c;
  const power = p.kind === 'client' ? isUp(c) ? 'On' : starts(c) ? 'Starting' : 'Off' : '';
  popup(pressed(parts.flatMap((x, n) => n ? [null, ...x] : x), latest, key, refresh), where,
    [h('b', {}, a.name), h('span', { class: 'st muted' }, h('span', { class: 'dot ' + a.dot }), [power, power && a.state !== 'Offline' ? a.state : power ? '' : a.state].filter(Boolean).join(', '))]);
}

// partBar is the line above the page.
export function partBar(s, p, latest, refresh) {
  const a = look(p), l = controls(s, p, refresh), more = l.more.some(Boolean), own = p.kind === 'client' || p.kind === 'server';
  const where = { vm: 'VM on ', ct: 'Container on ', svc: 'Service of this server' }[p.kind];
  return [svg(icons[a.icon]), h('h2', {}, p.kind === 'server' ? `Server ${s.serverIp}` : a.name), where ? h('span', { class: 'muted' }, where, p.c ? h('a', { href: machineLink(p.c) }, isHost(p.c) ? nameIn(p.c) : `${p.c.id} (${p.c.name})`) : null) : null,
    h('span', { class: 'st muted' }, h('span', { class: 'dot ' + a.dot }), a.state),
    p.kind === 'client' && p.c.oldVersion ? h('a', { class: 'old', href: `#client/${p.c.id}`, title: 'Restart this client to update it' }, `Runs ${p.c.version}`) : null, h('span', { class: 'sp' }),
    h('span', { class: 'acts', role: 'group', 'aria-label': a.name }, l.main.map(x => h('button', { type: 'button', class: 'btn ic' + (x.id === 'start' && !x.off ? ' primary' : ''), disabled: x.off, title: x.why, 'data-k': 'do-' + x.id, onclick: () => press(latest, p.key, x.id, refresh) }, svg(icons[x.icon]), h('span', {}, x.label))),
      more ? h('button', { type: 'button', class: 'btn ic', 'aria-haspopup': 'menu', 'data-k': 'do-more', onclick: e => openMenu(latest, p.key, e.currentTarget, refresh) }, h('span', {}, own ? 'Actions' : 'More'), svg(icons.more)) : null)];
}

// ---- the tree ----

const KEY = 'orch-tree-open';
let opened = {}, last = '';
try { opened = JSON.parse(localStorage.getItem(KEY)) || {}; } catch { /* the usual */ }
const isOpen = key => opened[key] ?? key === 'server';
const setOpen = (key, on) => { opened[key] = on; try { localStorage.setItem(KEY, JSON.stringify(opened)); } catch { /* private window */ } };

const partsOn = c => [...c.vms.map(v => partOf(c, vmAddress(v))), ...c.containers.map(x => partOf(c, 'containers/' + x.id))];

// Holding a finger on a row opens its menu, as a right click does. Some browsers do that themselves, and then it opens once.
let held = 0;
function longPress(open) {
  let timer = 0, from = null;
  const stop = () => { clearTimeout(timer); timer = 0; };
  return {
    onpointerdown: e => { if (e.pointerType === 'mouse') return; from = e; stop(); const el = e.currentTarget; timer = setTimeout(() => { timer = 0; held = Date.now(); open(el, { x: from.clientX, y: from.clientY }); }, 550); },
    onpointermove: e => { if (timer && Math.hypot(e.clientX - from.clientX, e.clientY - from.clientY) > 10) stop(); },
    onpointerup: stop, onpointercancel: stop,
    oncontextmenu: e => { e.preventDefault(); stop(); if (Date.now() - held < 1000) return; const r = e.currentTarget.getBoundingClientRect(); open(e.currentTarget, e.clientX ? { x: e.clientX, y: e.clientY } : { x: r.left + 30, y: r.bottom }); },
  };
}

// drawTree returns the rows. at is the key of what is open, page its page, pages are those over all clients,
// go opens an address and redraw draws the tree again.
export function drawTree(s, at, page, pages, { go, redraw, latest, refresh }) {
  const parent = at.startsWith('client/-1/') ? 'server' : at.match(/^(server|client\/\d+)\/./)?.[1];
  if (at !== last && parent) setOpen(parent, true);
  last = at;
  // What stays open when another VM, container or client is clicked.
  const vmPage = page.match(/^vm\/[^/]+(\/.+)/)?.[1], ctPage = page.match(/^containers\/[^/]+(\/.+)/)?.[1], svcPage = page.match(/^services\/[^/]+(\/.+)/)?.[1];
  const target = p => p.kind === 'vm' ? p.key + (vmPage || '/summary') : p.kind === 'ct' ? p.key + (ctPage || '/summary') : p.kind === 'svc' ? p.key + (svcPage || '/summary')
    : p.key + (p.key === at || !at.startsWith('client/') || vmPage || ctPage ? '' : '/' + page);
  const row = (key, name, icon, { dot, state, kids, depth = 0, href, part, no, mark }) => h('div', { class: `mach${key === at ? ' here' : ''}`, style: `--depth:${depth}` },
    kids?.length ? h('button', { type: 'button', class: 'fold', 'data-k': 'open-' + key, 'aria-expanded': String(isOpen(key)), 'aria-label': `What is on ${name}`, onclick: () => { setOpen(key, !isOpen(key)); redraw(); } }) : h('span', { class: 'fold' }),
    h('button', { type: 'button', class: 'go', 'data-k': 'tree-' + key, 'aria-current': String(key === at), 'aria-label': [name, state?.replace(/ for .*/, ''), mark && 'displayed locally'].filter(Boolean).join(', '), title: [state ? `${name}: ${state.replace(/ for .*/, '')}` : name, mark && 'Displayed on the PC\'s own monitor'].filter(Boolean).join('. '), onclick: () => { if (Date.now() - held > 1000) go(href); },
      ...(part ? longPress((_, where) => openMenu(latest, key, where, refresh)) : {}) }, h('span', { class: 'mi ' + (dot === undefined ? 'bare' : dot || 'off') }, svg(icons[icon])), no ? h('small', {}, no) : null, h('span', { class: 'name' }, name), mark ? h('span', { class: 'mark' }, svg(icons.monitor)) : null));
  const partRow = (p, depth, kids) => { const a = look(p); return row(p.key, a.name, a.icon, { dot: a.dot, state: a.state, depth, kids, href: target(p), part: true, no: p.kind === 'client' && p.c.id, mark: p.v?.local && !p.c?.terminal }); };
  const own = [...partsOn(s.host.own), ...s.services.map(x => ({ kind: 'svc', x, key: `server/services/${x.id}` }))];
  return [
    row('server', 'Server', 'server', { dot: s.applyError ? 'err' : 'run', state: s.applyError ? 'Needs attention' : 'Running', kids: own, href: 'server/summary', part: true }),
    isOpen('server') ? own.map(p => partRow(p, 1)) : null,
    Object.entries(pages).filter(([, x]) => !x.hidden).map(([k, x]) => row(k, x.name, k === 'screens' ? 'screens' : 'network', { href: k })),
    h('div', { class: 'head' }, 'Clients'),
    s.clients.length ? s.clients.map(c => { const kids = partsOn(c), p = partOf(c, ''); return [partRow(p, 0, kids), isOpen(p.key) ? kids.map(k => partRow(k, 1)) : null]; })
      : h('div', { class: 'empty' }, 'None yet. Start a machine from the network or an iPXE drive.'),
  ];
}
