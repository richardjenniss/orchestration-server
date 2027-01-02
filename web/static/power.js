// The group in the top bar that turns the PC itself on and off, and the same for the server.
import { h, svg, api, toast, button, check, confirmBox, modal } from './ui.js';
import { icons } from './icons.js';
import { jobOf, runningVMs, nameOfVM, clientState } from './client.js';
import { ctRunning } from './containers.js';
import { winOnly, windowsPower } from './winagent.js';
import { installing } from './windows.js';
import { rdpBusy } from './rdp.js';

const and = l => l.length > 1 ? `${l.slice(0, -1).join(', ')} and ${l.at(-1)}` : l.join('');
export const isUp = c => c.online || winOnly(c);

// clientPower restarts a PC or turns it off. Its VMs and containers shut down before that.
export async function clientPower(c, restart, refresh) {
  if (winOnly(c)) return windowsPower(c, restart, refresh);
  const what = restart ? 'Restart' : 'Shut down', title = `${what} the PC ${c.id} (${c.name})`, job = jobOf(c);
  const used = (c.status?.san?.targets || []).reduce((n, t) => n + t.computers.length, 0);
  const busy = job ? `${clientState(c)}. Wait until that is finished, or cancel it first.` : installing(c) ? 'An installation is under way on this client. Wait until it is finished, or cancel it first.'
    : used ? 'Other computers use its drives over iSCSI now. Disconnect them first, or they lose data.' : '';
  if (busy) {
    const d = modal(title, [h('p', { style: 'margin-top:0' }, busy), h('p', { class: 'muted' }, 'If the PC hangs, its page Settings can restart or turn it off without waiting.'), h('div', { class: 'actions' }, button('Close', () => d.close(), 'primary'))]);
    return;
  }
  const vms = runningVMs(c), cts = ctRunning(c), paused = vms.filter(v => v.state === 'paused').map(v => nameOfVM(c, v.vmId || ''));
  const force = check(paused.length ? `Stop ${and(paused)}, which can't shut down while paused, and any VM that takes longer than 3 minutes` : 'Stop a VM that has not shut down after 3 minutes', false);
  const list = (n, one, l) => n ? h('li', {}, `${n} ${one}${n > 1 ? 's are' : ' is'} running: ${and(l)}`) : null;
  const text = h('div', {}, vms.length || cts.length ? [h('p', { style: 'margin-top:0' }, 'On this PC:'), h('ul', {}, list(vms.length, 'VM', vms.map(v => nameOfVM(c, v.vmId || ''))), list(cts.length, 'container', cts.map(x => x.name))),
    h('p', {}, `They are shut down properly first. Then the PC ${restart ? 'restarts' : 'turns off'}.`)] : h('p', { style: 'margin-top:0' }, `No VM or container is running on it. The PC ${restart ? 'restarts' : 'turns off'} at once.`),
  rdpBusy(c) ? h('p', {}, 'Somebody uses a remote desktop on it. It is disconnected, but programs on the other computer keep running.') : null,
  vms.length ? [force, h('div', { class: 'hint in-check' }, 'That is like pulling its power plug. Without the tick, the PC then stays on.')] : null);
  if (!await confirmBox(title, text, `${what} the PC`, true)) return;
  try { await api('POST', `/clients/${c.id}/action`, { action: restart ? 'reboot' : 'poweroff', orderly: true, force: vms.length > 0 && force.input.checked }); toast(vms.length ? 'The VMs are shut down first. The task list shows how it goes' : restart ? 'The PC restarts' : 'The PC turns off'); } catch (e) { toast(e.message, true); }
  refresh();
}

export async function serverPower(s, restart) {
  const what = restart ? 'Restart' : 'Shut down', on = s.services.filter(x => x.status?.state === 'running').map(x => x.name);
  const text = h('div', {}, on.length ? h('p', { style: 'margin-top:0' }, `${and(on)} on this server ${on.length > 1 ? 'are' : 'is'} not available until it is back.`) : null,
    h('p', on.length ? {} : { style: 'margin-top:0' }, 'Virtual machines on the clients keep running, but you can\'t manage them until the server is back. A VM that uses an ISO from this server\'s USB drive waits for it.'));
  if (!await confirmBox(`${what} the server`, text, `${what} server`, true)) return;
  try { await api('POST', '/server/' + (restart ? 'reboot' : 'poweroff')); toast(`${what} requested`); } catch (e) { toast(e.message, true); }
}

const woken = new Map(); // when a PC was sent the signal to turn on
const starts = c => { if (isUp(c)) woken.delete(c.id); return Date.now() - (woken.get(c.id) || 0) < 180000; };
async function wake(c, refresh) {
  try { await api('POST', `/clients/${c.id}/wake`); woken.set(c.id, Date.now()); toast('Wake-on-LAN sent. The PC appears as on when it has started'); } catch (e) { toast(e.message, true); }
  refresh();
}

// powerGroup draws the group for a client, or for the server without one. latest returns the newest state.
export function powerGroup(s, c, latest, refresh) {
  const on = !c || isUp(c), state = on ? 'On' : starts(c) ? 'Starting' : 'Off', name = c ? `${c.id} (${c.name})` : 'Server';
  const b = (id, label, icon, run, can, why) => h('button', { type: 'button', class: 'btn', disabled: !can, title: can ? `${label} ${c ? 'this PC' : 'the server'}` : why, 'data-k': 'pc-' + id, onclick: () => { const now = latest(), x = c && now.clients.find(y => y.id === c.id); if (!c || x) run(now, x); } }, svg(icons[icon]), h('span', {}, label));
  return h('div', { class: 'pcgroup', role: 'group', 'aria-label': `${c ? 'The PC' : 'The server'} ${name}, ${state}` }, h('span', { class: 'pcname', title: name }, svg(icons[c ? 'pc' : 'server']), h('b', {}, name)),
    h('span', { class: 'pcstate' }, h('span', { class: 'led ' + (on ? 'green' : state === 'Starting' ? 'yellow' : '') }), state),
    c ? b('start', 'Start', 'start', (_, x) => wake(x, refresh), !on, 'It is on already') : null,
    b('restart', 'Restart', 'reset', (n, x) => c ? clientPower(x, true, refresh) : serverPower(n, true), on, 'It is off'),
    b('off', 'Shut down', 'shutdown', (n, x) => c ? clientPower(x, false, refresh) : serverPower(n, false), on, 'It is off'));
}
