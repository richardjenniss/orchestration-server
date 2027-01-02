// The VMs and containers on a client's Overview, each with buttons to control it.
import { isHost, kindOf, newVMLink } from './machines.js';
import { h, sentence, bytes, pct, duration, panel, button, iconButton, confirmBox } from './ui.js';
import { icons } from './icons.js';
import { vmOf, vmActions } from './client.js';
import { setupRuns } from './deploy.js';
import { vmAddress } from './hypervisor.js';
import { ctLive, ctAct, startCT } from './containers.js';

const acts = ['start', 'shutdown', 'reset', 'stop'];

// row shows one of them. act has the function for each button, can says which fit now.
const row = (key, dot, link, name, state, more, act, can, why, third) => {
  const b = (id, label, cls) => iconButton(label, icons[id], act[id], cls, { disabled: !can[id], why: id === 'start' && !can.stop ? why : null, 'data-k': `${id}-${key}` });
  return h('div', { class: 'guest', role: 'group', 'aria-label': name }, h('span', { class: 'dot ' + dot }), h('div', { class: 'what' }, h('a', { href: link }, name), h('div', { class: 'muted' }, [state, more].filter(Boolean).join(', '))),
    h('div', { class: 'icons' }, b('start', 'Start', 'go'), b('shutdown', 'Shut down'), b('reset', third), b('stop', 'Stop', 'danger')));
};

// guestsPanel lists them. latest returns the newest state of the client, because the page is drawn again only when it looks different.
export function guestsPanel(c, latest, refresh) {
  const can = c.online && c.mode === 'hypervisor', off = can ? 'Stopped' : isHost(c) ? 'Not available now' : c.online ? 'Not available in this mode' : 'Unknown';
  const setup = setupRuns(c), none = Object.fromEntries(acts.map(k => [k, false]));
  const vms = c.vms.map(v => {
    if (setup) return row('vm-' + v.id, '', `#client/${c.id}/${vmAddress(v)}/summary`, v.name, c.deploy.vm?.id === v.id ? `${c.deploy.linux ? 'Linux' : 'Windows'} is being installed` : 'Stopped', '', {}, none, `An installation is running on this ${kindOf(c)}`, 'Reset');
    const a = vmActions(c, v.id, refresh), r = a.vm, now = k => () => { if (latest().vms.some(x => x.id === v.id)) vmActions(latest(), v.id, refresh)[k](); };
    return row('vm-' + v.id, r ? r.state === 'paused' ? 'pause' : 'run' : '', `#client/${c.id}/${vmAddress(v)}/summary`, v.name, r ? r.state === 'paused' ? 'Paused' : `Running for ${duration(r.uptimeSec)}` : vmOf(c) ? 'Stopped' : off,
      r && `processor ${pct(r.cpuPercent)}, memory ${bytes(r.memTotal)}`, Object.fromEntries(acts.map(k => [k, now(k)])), a.can, a.why, 'Reset');
  });
  const cts = c.containers.map(x => {
    const l = ctLive(c, x.id), on = !!l && l.state !== 'stopped', run = l?.state === 'running', now = f => () => { const y = latest().containers.find(z => z.id === x.id); if (y) f(latest(), y); };
    const ask = (action, title, text, label) => now(async (c2, y) => { if (await confirmBox(title, text, label, true)) ctAct(c2, y, action, refresh); });
    return row('ct-' + x.id, run ? 'run' : on ? 'pause' : l?.error ? 'err' : '', `#client/${c.id}/containers/${x.id}/summary`, x.name, run ? `Running for ${duration(l.uptimeSec)}` : { starting: 'Starting', stopping: 'Stopping' }[l?.state] || off,
      run && `processor ${pct(l.cpuPercent)}, memory ${bytes(l.memory)}`, {
        start: now((c2, y) => startCT(c2, y, refresh)), shutdown: now((c2, y) => ctAct(c2, y, 'stop', refresh)),
        reset: ask('restart', `Restart ${x.name}`, 'The programs in the container are ended and it starts again. Unsaved work in it can be lost.', 'Restart'),
        stop: ask('kill', `Stop ${x.name}`, 'This is like pulling the power plug. Unsaved work in the container is lost.', 'Stop'),
      }, { start: can && !on, shutdown: run, reset: run, stop: on }, null, 'Restart');
  });
  return panel(isHost(c) ? 'Virtual machines on this server' : 'Virtual machines and containers', h('div', { class: 'in guests' }, vms, cts, vms.length + cts.length ? null : h('div', { class: 'muted plain' }, c.vmProblem ? `Not possible now: ${sentence(c.vmProblem)}` : 'None yet.')), vms.length ? null : button('Deploy new VM', () => { location.hash = newVMLink(c); }, isHost(c) ? '' : 'primary', { 'data-k': 'new-vm', disabled: !!c.vmProblem, title: c.vmProblem && sentence(c.vmProblem) }));
}
