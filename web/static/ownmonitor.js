// What a client shows on its own monitor besides the VM, so that whoever sits there only sees the system in the VM.
import { h, api, toast, button, panel, field, select, check, form, confirmBox } from './ui.js';
import { screenSizes } from './vms.js';

export const ownKey = c => JSON.stringify([c.own, c.inventory?.monitors, c.inventory?.graphicsProblem]);

export function ownMonitor(c, refresh) {
  const o = c.own, m = c.inventory?.monitors?.[0];
  const hide = check('Hide the start and this client\'s own text', !o.showStart), off = check('Turn this client off when the system in its VM is shut down there', o.powerOff);
  const fill = check('Fill the whole monitor, even if the picture gets a little wider or higher', o.fill);
  const size = select(o.size, [['', m ? `As found: ${m.width} x ${m.height}` : 'As found'], ...screenSizes.map(x => [x, x.replace('x', ' x ')])]);
  const shot = h('div');
  const show = () => {
    const file = h('input', { type: 'file', accept: 'image/png,image/jpeg,image/gif', hidden: true, 'aria-label': 'Start picture', onchange: async e => {
      const f = e.target.files[0];
      if (!f) return;
      try { await api('PUT', '/start-picture', f); toast('Start picture saved'); has = true; } catch (x) { toast(x.message, true); }
      show(); refresh();
    } });
    shot.replaceChildren(has ? h('img', { src: `/api/start-picture?${Date.now()}`, alt: 'The start picture', style: 'display:block;max-width:240px;max-height:135px;margin-bottom:8px;border:1px solid var(--line)' }) : '', file,
      button(has ? 'Other picture' : 'Choose picture', () => file.click()), ' ', has ? button('Remove', async () => {
        if (!await confirmBox('Remove the start picture', 'All clients then show a black screen until their VM starts.', 'Remove', true)) return;
        try { await api('DELETE', '/start-picture'); has = false; toast('Start picture removed'); } catch (x) { toast(x.message, true); }
        show(); refresh();
      }) : '');
  };
  let has = !!o.picture;
  if (o.showStart) fetch('/api/start-picture', { method: 'HEAD' }).then(r => { has = r.ok; show(); }, () => {});
  show();
  const f = form([c.inventory?.graphicsProblem ? h('div', { class: 'note warn' }, h('span', {}, c.inventory.graphicsProblem)) : null, hide,
    h('p', { class: 'muted' }, 'The monitor then stays black, or shows the start picture, until the VM starts. F12 shows the client\'s text and menu while no VM runs. Text also appears when the server can\'t be reached. The logo of the PC\'s own BIOS and a line or two after it can\'t be hidden from here. The boot menu of the VM\'s firmware (Esc) is only there when this is off.'),
    field('Start picture', shot, 'The same for all clients that hide their start. PNG, JPEG or GIF, best 1920 x 1080.'), off,
    h('p', { class: 'muted' }, 'Only after a shutdown inside the VM, and only when nothing else runs on the client. Shut down and Stop on this website leave the client on.'),
    fill, field('Size of the monitor', size, 'Choose it only if the size that was found is wrong. VMs with an automatic screen size use it from their next start.')].filter(Boolean), async () => {
    await api('PUT', `/clients/${c.id}/own`, { showStart: !hide.input.checked, powerOff: off.input.checked, fill: fill.input.checked, size: size.value });
    delete f.dataset.dirty; toast('Settings saved'); refresh();
  });
  f.addEventListener('input', e => { if (e.target.type !== 'file') f.dataset.dirty = 1; });
  return panel('The client\'s own monitor', h('div', { class: 'in' }, f));
}
