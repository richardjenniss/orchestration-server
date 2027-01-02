// The Boot menu of a VM: start it with the PC, or install a system on its drive.
import { isHost, pcOf, kindOf } from './machines.js';
import { h, api, toast, button, panel, list, form, confirmBox } from './ui.js';
import { vmOf, runningVM, runningVMs, startVM, notes, nameOfVM } from './client.js';
import { deployLine } from './deploy.js';
import { windowsInstall, windowsKeys, windowsProgress } from './windows.js';
import { linuxInstall, linuxKeys, linuxProgress } from './linux.js';

// startNow starts a VM, and shuts down the one that runs when this client runs only one.
async function startNow(c, v, refresh) {
  const other = !c.several && runningVMs(c).find(r => (r.vmId || '') !== v.id);
  if (runningVM(c, v.id)) return toast(`${v.name} runs already`);
  if (!other) return startVM(c, v.id, refresh);
  if (!await confirmBox(`Start ${v.name}`, `${nameOfVM(c, other.vmId || '')} runs now. It is shut down first. If it does not shut down within 3 minutes, it keeps running and ${v.name} is not started.`, 'Shut down and start')) return;
  await api('POST', '/bulk', { groups: [], clients: [c.id], action: 'vm-start', choice: v.choice });
  toast(`${v.name} starts when the other VM is off. The task list at the bottom shows how it goes`);
}

const radio = (name, value, label, hint, on) => h('label', { class: 'check' }, h('input', { type: 'radio', name, value, checked: on }), h('span', {}, label, hint ? h('div', { class: 'hint' }, hint) : null));
const group = (title, ...kids) => h('fieldset', { class: 'choices' }, h('legend', {}, title), kids);

export const vmBootPage = {
  open(el, { refresh, swap }) {
    const top = h('div'), box = h('div'), keep = {};
    let state = null, client = null, vm = null, shown = '', again = null;
    el.append(top, box);

    function draw(c, v) {
      const host = isHost(c), install = h('div'), every = c.orchestration === 'qemu-hypervisor' && v.config.autoStart, now = c.vms.find(x => x.config.autoStart && x !== v), ready = !!vmOf(c);
      const when = group('When', radio('when', 'every', 'Every start of this PC', [host || c.orchestration === 'qemu-hypervisor' ? '' : `The PC boots ${c.boot.name} now, and then the hypervisor instead.`, now && !c.several ? `This VM then starts in place of ${now.name}.` : ''].filter(Boolean).join(' '), true), radio('when', 'next', 'Next start of this PC only', 'After that, it starts as usual again.'));
      let go = false;
      const f = form([host ? null : group('What to boot', radio('boot', 'vm', `${v.name}, as it is`, `With what is on its drives.${every ? ' It starts with the PC already.' : ''}`, true)),
        group('Deployments', radio('boot', 'windows', 'Windows', `Installs Windows 10, 11 or Server on a drive of ${v.name}.`), radio('boot', 'linux', 'Linux', `Installs Debian 13 CIS Level 1 on a drive of ${v.name}.`)), when], async () => {
        const once = f.elements.when.value === 'next', start = go;
        go = false;
        await api('POST', `/clients/${c.id}/boot`, { choice: v.choice, once });
        delete f.dataset.dirty; shown = '';
        toast(once ? `${v.name} is set for the next start` : `${v.name} starts with the PC`);
        if (start) await startNow(client, vm, refresh);
        refresh();
      }, 'Save', ready ? [button('Save and start now', () => { go = true; f.requestSubmit(); }, '', { 'data-k': 'save-start' })] : []);
      const pick = () => {
        const what = f.elements.boot.value, own = what === 'vm';
        for (const x of [when, f.lastElementChild]) x.hidden = !own;
        if (own || !what) { install.replaceChildren(); return; }
        const done = () => { delete f.dataset.dirty; shown = ''; refresh(); }, on = runningVMs(client)[0];
        const lead = [h('p', { class: 'lead' }, `The installation starts at once. When it is done, ${v.name} starts from this drive, now and every time the ${pcOf(c)} starts.`),
          on ? h('div', { class: 'note warn' }, h('span', {}, `${nameOfVM(c, on.vmId || '')} runs now. Shut it down before you install.`)) : null];
        install.replaceChildren(what === 'windows' ? windowsInstall(state, client, done, { keep, v: vm, lead }) : linuxInstall(state, client, state.linux.systems[0], done, { v: vm, lead }));
      };
      f.addEventListener('input', () => { f.dataset.dirty = 1; });
      f.addEventListener('change', e => { if (e.target.name === 'boot') pick(); });
      // again fills in the form of the last installation and sends it.
      again = () => { f.elements.boot.value = client.deploy.linux ? 'linux' : 'windows'; pick(); install.querySelector('form')?.requestSubmit(); };
      if (host) pick();
      box.replaceChildren(panel(host ? 'Install a system' : 'Boot menu', h('div', { class: 'in' }, f)), install);
    }

    return {
      update(s, c, v) {
        state = s; client = c; vm = v;
        const b = c.boot, d = c.deploy, mine = d?.vm?.id === v.id, first = v.config.disks.find(x => x.kind), busy = ['waiting', 'installing'].includes(d?.stage);
        swap(top, mine && busy ? null : notes(c, refresh), mine && d.stage !== 'ready' ? (d.linux ? linuxProgress : windowsProgress)(c, refresh, () => again?.()) : null,
          panel('Now', h('div', { class: 'in' }, list([deployLine(c) && !mine && ['Deployment', deployLine(c)], [`Starts with the ${pcOf(c)}`, v.config.autoStart ? isHost(c) || c.orchestration === 'qemu-hypervisor' ? 'Yes' : `Yes, when the PC boots the hypervisor. It boots ${b.name} now` : 'No'],
            !isHost(c) && ['Next start only', b.hasNext ? h('span', {}, b.next, ' ', button('Remove', async () => {
              try { await api('DELETE', `/clients/${c.id}/boot/next`); } catch (e) { toast(e.message, true); }
              refresh();
            }, '', { 'data-k': 'unset' })) : 'Not set'],
            [`${v.name} boots from`, h('span', {}, first ? v.diskNames[first.id] : 'Nothing, it has no drive', ' (', h('a', { href: `#client/${c.id}/vm/${v.id || 'first'}/hardware` }, 'change the order'), ')')]]))));
        const key = JSON.stringify([v.id, c.orchestration, b.name, c.several, c.vms.map(x => [x.id, x.name, x.config.autoStart, x.local]), v.config.disks, !!vmOf(c), busy, d?.id, d?.stage === 'canceled' || d?.stage === 'failed', !!c.inventory, windowsKeys(s, c)[0].map(a => [a.id, a.name]), linuxKeys(s, c).slice(0, 2)]);
        if (key === shown || (shown && !busy && box.querySelector('[data-dirty]'))) return;
        shown = key;
        if (!c.inventory) return box.replaceChildren(h('div', { class: 'note' }, 'The boot menu becomes available after the client\'s first start.'));
        if (busy) { again = null; return box.replaceChildren(mine ? '' : h('div', { class: 'note' }, `An installation is under way on this ${kindOf(c)}. Wait until it is done, or cancel it there.`)); }
        draw(c, v);
      },
    };
  },
};
