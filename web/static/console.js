// The VM's console: screen, on-screen keyboard, pasting text, USB devices.
import { h, api, toast, sentence, button, table, meter, field, select, check, form, modal } from './ui.js';
import { vmOf, nameOfVM, runningVM, runningVMs } from './client.js';
import { isStorage } from './boot.js';
import RFB from './novnc/core/rfb.js';
import { keyboardPanel, loadKeyboards } from './keyboard.js';

let actual = false; // show the screen without scaling, kept while the page is open

const speeds = [['5', 'Slow, 5 characters per second'], ['25', 'Normal, 25 per second'], ['60', 'Fast, 60 per second']];

async function pasteText(c, vm, rfb) {
  let kb;
  try { kb = await loadKeyboards(); } catch (e) { return toast(e.message, true); }
  const box = h('textarea', { rows: 8, spellcheck: 'false', 'aria-label': 'Text' });
  const layout = select(c.console.layout || 'us', kb.layouts.map(l => [l.id, l.name])), speed = select('25', speeds), info = h('div', { class: 'hint', role: 'status' });
  const describe = () => {
    const chars = [...box.value.replaceAll('\r\n', '\n')], bad = kb.missing(layout.value, box.value);
    const secs = Math.ceil((chars.length - chars.filter(x => bad.includes(x)).length) / Number(speed.value));
    info.replaceChildren(chars.length ? `${chars.length} characters, about ${secs < 90 ? `${secs} s` : `${Math.round(secs / 60)} min`}.` : '',
      bad.length ? h('div', { class: 'fail' }, `This layout can't type ${bad.slice(0, 30).join(' ')}${bad.length > 30 ? ' and more' : ''}. They will be left out.`) : '');
  };
  for (const x of [box, layout, speed]) x.addEventListener('input', describe);
  const d = modal('Paste text into the VM', form([
    h('p', { style: 'margin-top:0' }, 'The text is typed into the VM as key presses, so it also works in installers and at sign-in. Click the right place on the VM\'s screen first.'),
    box, field('Keyboard layout', layout, 'Has to match the layout set inside the VM.'), field('Speed', speed, 'Choose slow if characters get lost.'), info], async () => {
    if (!box.value) throw new Error('enter a text first');
    await api('POST', `/clients/${c.id}/type?vm=${vm}`, { text: box.value, layout: layout.value, perSec: Number(speed.value), capsLock: rfb?._remoteCapsLock === true });
    d.close();
  }, 'Type it'));
  box.focus();
}

export function consoleSettings(c, refresh) {
  loadKeyboards().then(kb => {
    const local = check('Show a VM on the client\'s own monitor', !c.console.noScreen), sound = check('Play the VM\'s sound on the client', !c.console.noSound);
    const layout = select(c.console.layout || 'us', kb.layouts.map(l => [l.id, l.name]));
    const d = modal('Console settings', form([
      field('At the client', h('div', {}, local, h('div', { class: 'hint in-check' }, 'The keyboard and mouse there work in the VM. Ctrl+Alt+F12 switches between the VM and the status screen.'), sound, h('div', { class: 'hint in-check' }, 'A change to the sound takes effect at the VM\'s next start.'))),
      field('Keyboard layout', layout, 'The layout set inside the VM. For pasted text and the on-screen keyboard.')], async () => {
      await api('PUT', `/clients/${c.id}/console`, { noScreen: !local.input.checked, noSound: !sound.input.checked, layout: layout.value });
      d.close(); toast('Console settings saved'); refresh();
    }));
  }).catch(e => toast(e.message, true));
}

export const consoleTab = {
  flush: true,
  open(el, { id, vm: vmId, refresh, swap }) {
    const status = h('span', { class: 'muted' }), msg = h('p', {}, 'Connecting...'), screen = h('div', { class: 'screen' }, msg), typing = h('div'), keys = h('div', { hidden: true });
    let rfb = null, wait = 0, closed = false, connected = false, c = null, kb = null, kbLayout = '', usbList = null;
    const need = [];
    const live = (label, f, cls = '', attrs = {}) => { const b = button(label, f, cls, { disabled: true, ...attrs }); need.push(b); return b; };
    const send = (sym, code, down) => { rfb?.sendKey(sym, code, down); };
    const showKeys = async () => {
      const layout = c?.console.layout || 'us';
      if (!keys.hidden && layout !== kbLayout) {
        try { kb = await loadKeyboards(); } catch (e) { toast(e.message, true); return; }
        kbLayout = layout; keys.replaceChildren(keyboardPanel(kb.layouts.find(l => l.id === layout) || kb.layouts[0], send));
      }
    };
    const kbButton = live('Keyboard', () => { keys.hidden = !keys.hidden; kbButton.setAttribute('aria-pressed', String(!keys.hidden)); showKeys(); }, '', { 'aria-pressed': 'false' });
    const unlock = button('Type BitLocker key', async () => { try { await api('POST', `/clients/${id}/action`, { action: 'unlock', vm: vmId }); } catch (e) { toast(e.message, true); } refresh(); });
    unlock.hidden = true;
    const box = h('div');
    const info = () => {
      const cv = connected && box.querySelector('canvas'), full = cv && parseFloat(cv.style.width) / cv.width;
      // noVNC draws the whole picture into its canvas and scales that.
      status.textContent = cv?.width > 1 && full ? `${cv.width} x ${cv.height}${Math.abs(full - 1) < 0.005 ? '' : `, shown at ${Math.round(full * 100)}%`}` : connected ? 'Connected' : '';
    };
    const sizeButton = button('Actual size', () => {
      actual = !actual; sizeButton.setAttribute('aria-pressed', String(actual));
      if (rfb) { rfb.scaleViewport = !actual; rfb.focus(); }
      info();
    }, '', { 'aria-pressed': String(actual), title: 'Shows the screen without scaling. Scroll to see the rest.' });
    const wrap = h('div', { class: 'conwrap' });
    wrap.append(h('div', { class: 'conbar' }, live('Send Ctrl+Alt+Del', () => { rfb?.sendCtrlAltDel(); rfb?.focus(); }), kbButton, live('Paste text', () => pasteText(c, vmId, rfb)), live('USB devices', () => openUSB()), unlock, sizeButton,
      button('Settings', () => consoleSettings(c, refresh)), button('Full screen', () => (document.fullscreenElement ? document.exitFullscreen() : wrap.requestFullscreen?.())), h('span', { class: 'sp' }), status), typing, screen, keys);
    el.append(wrap);
    const show = t => { msg.textContent = t; if (!msg.isConnected) screen.replaceChildren(msg); };

    function openUSB() {
      const box = h('div');
      const d = modal('USB devices', [h('p', { style: 'margin-top:0' }, 'Give devices that are plugged into the client to the running VM. The client can\'t use them in the meantime. They come back when you take them back or when the VM stops.'), box, h('div', { class: 'actions' }, button('Close', () => d.close(), 'primary'))]);
      usbList = () => {
        const has = runningVM(c, vmId)?.usb || [], devs = (c.inventory?.devices || []).filter(x => x.bus === 'usb' && !/\bHub\b/.test(x.class));
        const lost = has.filter(x => !devs.some(y => y.id === x)).map(x => ({ id: x, name: 'Unplugged device', class: '' }));
        swap(box, table(['Device', 'Kind', ''], [...devs, ...lost].map(x => h('tr', {}, h('td', {}, x.name), h('td', {}, x.class || 'Other'), h('td', { class: 'num' },
          button(has.includes(x.id) ? 'Take back' : 'Give to VM', async e => {
            e.currentTarget.disabled = true;
            try { await api('POST', `/clients/${id}/usb?vm=${vmId}`, { id: x.id, attach: !has.includes(x.id) }); } catch (err) { toast(err.message, true); }
            refresh();
          }, '', { 'data-k': 'usb-' + x.id })))), 'No USB devices are plugged into this client.'));
      };
      d.addEventListener('close', () => { usbList = null; });
      usbList();
    }

    function connect() {
      box.replaceChildren();
      screen.replaceChildren(box);
      status.textContent = 'Connecting...';
      const mine = rfb = new RFB(box, `wss://${location.host}/api/clients/${id}/console?vm=${vmId}`, { shared: true, wsProtocols: ['binary'] });
      rfb.scaleViewport = !actual; rfb.background = '#1c1c1c';
      rfb.addEventListener('connect', () => { connected = true; need.forEach(b => { b.disabled = false; }); info(); mine.focus(); });
      rfb.addEventListener('disconnect', () => {
        if (rfb !== mine) return;
        rfb = null; connected = false; need.forEach(b => { b.disabled = true; }); status.textContent = ''; wait = Date.now() + 1500;
        if (!closed) show('The console is disconnected.');
      });
    }
    return {
      close() { closed = true; rfb?.disconnect(); rfb = null; },
      update(_, next) {
        c = next;
        const vm = runningVM(c, vmId), on = !!vm, first = c.several ? null : runningVMs(c)[0], u = vm?.unlock;
        if (on && !rfb && Date.now() > wait) connect();
        else if (!on && connected) rfb.disconnect();
        else if (!on) show(!c.online ? 'The client is offline.' : isStorage(c) ? 'This client runs as iSCSI storage, so it has no VM.' : c.mode !== 'hypervisor' ? 'This client is not running the QEMU hypervisor.' : !vmOf(c) ? 'Waiting for the client.' : first ? `This VM is stopped. ${nameOfVM(c, first.vmId || '')} runs now.` : 'The VM is stopped. Start it to see its screen.');
        const parts = (c.inventory?.disks || []).filter(d => vm?.config?.disks?.some(x => x.path === d.path)).flatMap(d => d.partitions).flatMap(p => p.bitLocker?.keyIds || []);
        unlock.hidden = !on || !c.bitLockerKeys.some(k => k.keyIds.some(i => parts.includes(i)));
        unlock.disabled = !!vm?.typing;
        const t = on && vm.typing;
        swap(typing, t ? h('div', { class: 'typing' }, h('div', { style: 'flex:1' }, meter(u?.state === 'typing' ? 'Typing the BitLocker recovery key' : 'Typing', `${t.done} of ${t.total} characters`, t.done / t.total)),
          button('Stop', async () => { try { await api('DELETE', `/clients/${id}/type?vm=${vmId}`); } catch (e) { toast(e.message, true); } refresh(); }, 'danger', { 'data-k': 'stop-typing' }))
          : on && (u?.state === 'refused' || u?.state === 'failed') ? h('div', { class: 'typing fail' }, `BitLocker: ${sentence(u.error)}`) : null);
        showKeys(); usbList?.(); if (connected) info();
      },
    };
  },
};
