// The Boot menu of the main VM: which VM starts with the client, a new one, or a system that is installed on its drive.
import { h, api, toast, button, panel, list, select, check, form, confirmBox } from './ui.js';
import { vmOf, runningVMs, startVM, notes, nameOfVM } from './client.js';
import { deployLine, inVM } from './deploy.js';
import { windowsInstall, windowsKeys, windowsProgress } from './windows.js';
import { linuxInstall, linuxKeys, linuxProgress } from './linux.js';
import { newVMForm } from './hypervisor.js';

// startChosen starts a VM, and shuts down the one that runs when this client runs only one. It resolves to whether it was started.
async function startChosen(c, choice, name, refresh) {
  const id = choice === c.vms[0].choice ? '' : choice.slice(3), all = runningVMs(c), other = !c.several && all.find(r => (r.vmId || '') !== id);
  if (all.some(r => (r.vmId || '') === id)) { toast(`${name} runs already`); return true; }
  if (other && !await confirmBox(`Start ${name}`, `${nameOfVM(c, other.vmId || '')} runs now. It is shut down first. If it does not shut down within 3 minutes, it keeps running and ${name} is not started.`, 'Shut down and start')) return false;
  if (!other) { await startVM(c, id, refresh); return true; }
  await api('POST', '/bulk', { groups: [], clients: [c.id], action: 'vm-start', choice: 'vm:' + id });
  toast(`${name} starts when the other VM is off. The task list at the bottom shows how it goes`);
  return true;
}

const radio = (name, value, label, hint, on) => h('label', { class: 'check' }, h('input', { type: 'radio', name, value, checked: on }), h('span', {}, label, hint ? h('div', { class: 'hint' }, hint) : null));
const group = (title, ...kids) => h('fieldset', { class: 'choices' }, h('legend', {}, title), kids);

export const vmBootPage = {
  open(el, { refresh, swap }) {
    const top = h('div'), box = h('div'), keep = {};
    let state = null, client = null, vm = null, shown = '', again = null;
    el.append(top, box);
    const latest = () => state.clients.find(x => x.id === client.id) || client;

    function draw(s, c, v) {
      const usual = v.choice === c.orchestration, free = s.profiles.filter(p => !p.clients.includes(c.id)), names = Object.fromEntries([...c.vms.map(x => [x.choice, x.name]), ...free.map(p => ['vm:' + p.id, p.name])]);
      const which = select(v.choice, [...c.vms.filter(x => x === v || !x.home && !x.away).map(x => [x.choice, x.name + (x === v ? ' (this VM)' : x.profile ? ' (VM profile)' : '')]), ...free.map(p => ['vm:' + p.id, `${p.name} (VM profile, new on this client)`])], { 'aria-label': 'VM' });
      const auto = check('Start it when this client starts', v.config.autoStart), about = h('div', { class: 'hint' }), install = h('div');
      const sync = () => {
        const x = c.vms.find(y => y.choice === which.value);
        auto.input.checked = x && x === v ? x.config.autoStart : true;
        about.textContent = !x ? 'The client gets this VM, with drives of its own where the profile has them.' : x === v ? '' : `${v.name} stays as it is, with its drives. Choose it here to go back.`;
      };
      const pickVM = h('div', { class: 'under' }, which, about, auto);
      const when = h('div', {}, group('When', radio('when', 'every', 'Every start of this client', 'This VM is then the main VM.', true), radio('when', 'next', 'Next start of this client only', 'After that, the usual one starts again.')));
      const ready = () => !!vmOf(latest());
      let now = false;
      const f = form([group('VM', radio('boot', 'vm', 'A VM of this client or a VM profile', '', true), pickVM, radio('boot', 'new', 'A new VM', 'You choose its hardware below. It is the main VM and starts when you save.')),
        group('Deployments', radio('boot', 'windows', 'Windows', `Installs Windows 10, 11 or Server on a virtual drive of ${v.name}.`), radio('boot', 'linux', 'Linux', `Installs Debian 13 CIS Level 1 on a virtual drive of ${v.name}.`)), when,
        usual ? null : h('p', { class: 'muted' }, `The client boots ${c.boot.name} now. When you save, it boots the hypervisor with this VM instead.`)], async () => {
        const choice = which.value, once = f.elements.when.value === 'next', go = now, p = free.find(x => 'vm:' + x.id === choice), x = c.vms.find(y => y.choice === choice);
        now = false;
        if (p) await api('PUT', `/profiles/${p.id}/clients`, { clients: [...p.clients, c.id], disks: false });
        await api('POST', `/clients/${c.id}/boot`, { choice, once, ...(x?.config.autoStart === auto.input.checked ? {} : { autoStarts: { [choice]: auto.input.checked } }) });
        delete f.dataset.dirty; shown = '';
        if (!go) toast(once ? `${names[choice]} is set for the next start` : 'Boot choice saved'); else await startChosen(latest(), choice, names[choice], refresh);
        await refresh();
        if (!once && choice !== v.choice) location.hash = `client/${c.id}/vm/main/boot`;
      }, 'Save', ready() ? [button('Save and start now', () => { now = true; f.requestSubmit(); }, '', { 'data-k': 'save-start' })] : []);
      const pick = () => {
        const what = f.elements.boot.value, own = what === 'vm';
        pickVM.hidden = !own;
        for (const x of [when, ...f.querySelectorAll(':scope > .actions, :scope > p.muted')]) x.hidden = !own;
        const done = () => { delete f.dataset.dirty; shown = ''; refresh(); };
        const on = runningVMs(latest());
        if (own) install.replaceChildren();
        else if (what === 'new') install.replaceChildren(h('div', { class: 'sechead' }, h('h2', { class: 'sec' }, 'New VM')), newVMForm(() => state, latest(), refresh, { main: async id => { done(); await startAfter(id); } }));
        else {
          const g = what === 'windows' ? windowsInstall(state, latest(), done, keep, vm) : linuxInstall(state, latest(), state.linux.systems[0], done, vm);
          install.replaceChildren(panel(what === 'windows' ? 'Install Windows' : 'Install Linux', h('div', { class: 'in' }, h('p', { class: 'lead' }, `The installation starts at once. When it is done, ${v.name} starts from this drive by itself, and it is the main VM.`),
            on.length ? h('div', { class: 'note warn' }, h('span', {}, `${nameOfVM(c, on[0].vmId || '')} runs now. Shut it down before you install.`)) : null, g)));
        }
      };
      // startAfter makes the new VM the main one and starts it.
      const startAfter = async id => {
        const choice = 'vm:' + id, c2 = latest();
        await api('POST', `/clients/${c.id}/boot`, { choice, autoStarts: { [choice]: true } });
        if (ready()) await startChosen(c2, choice, 'The new VM', refresh); else toast('Saved. The VM starts with the client');
        await refresh();
        location.hash = `client/${c.id}/vm/${id}/summary`;
      };
      f.addEventListener('input', () => { f.dataset.dirty = 1; });
      f.addEventListener('change', e => { if (e.target.name === 'boot') pick(); });
      which.addEventListener('change', () => { f.elements.boot.value = 'vm'; sync(); });
      sync(); pick();
      // again fills in the form of the last installation and sends it.
      again = () => { f.elements.boot.value = client.deploy.linux ? 'linux' : 'windows'; pick(); install.querySelector('form')?.requestSubmit(); };
      box.replaceChildren(panel('What to boot', h('div', { class: 'in' }, f)), install);
    }

    return {
      update(s, c, v) {
        state = s; client = c; vm = v;
        const b = c.boot, d = c.deploy, first = v.config.disks.find(x => x.kind), busy = ['waiting', 'installing'].includes(d?.stage);
        swap(top, d?.vm && busy ? null : notes(c, refresh), d?.vm && d.stage !== 'ready' ? (d.linux ? linuxProgress : windowsProgress)(c, refresh, () => again?.()) : null,
          panel('Now', h('div', { class: 'in' }, list([deployLine(c) && !d.vm && inVM(d) && ['Deployment', deployLine(c)], ['Every start', v.choice === c.orchestration ? v.name : b.name],
            ['Next start only', b.hasNext ? h('span', {}, b.next, ' ', button('Remove', async () => {
              try { await api('DELETE', `/clients/${c.id}/boot/next`); } catch (e) { toast(e.message, true); }
              refresh();
            }, '', { 'data-k': 'unset' })) : 'Not set'],
            [`${v.name} boots from`, h('span', {}, first ? v.diskNames[first.id] : 'Nothing, it has no drive', ' (', h('a', { href: `#client/${c.id}/vm/${v.id || 'first'}/hardware` }, 'change the order'), ')')]]))));
        const key = JSON.stringify([v.id, v.choice === c.orchestration, b.name, c.vms.map(x => [x.choice, x.name, x.config.autoStart]), v.config.disks, s.profiles.map(p => [p.id, p.name, p.clients.includes(c.id)]), !!vmOf(c), busy, d?.id, d?.stage === 'canceled' || d?.stage === 'failed', !!c.inventory, windowsKeys(s, c)[0].map(a => [a.id, a.name]), linuxKeys(s, c).slice(0, 2)]);
        if (key === shown || (shown && !busy && box.querySelector('[data-dirty]'))) return;
        shown = key;
        if (!c.inventory) return box.replaceChildren(h('div', { class: 'note' }, 'The boot menu becomes available after the client\'s first start.'));
        if (busy) { again = null; return box.replaceChildren(d.vm ? '' : h('div', { class: 'note' }, 'An installation is under way on this client, so the boot choice can\'t be changed now.')); }
        draw(s, c, v);
      },
    };
  },
};
