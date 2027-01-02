// What to do when the server can't save its settings: the warning on every
// page, the backup, and the installation on a local drive.
import { h, api, toast, sentence, bytes, button, check, field, form, meter, modal } from './ui.js';

// downloadBackup saves a file with all settings, encrypted if there is a password.
export async function downloadBackup(password) {
  if (!password) { h('a', { href: '/api/backup', download: '' }).click(); return; }
  const data = await api('POST', '/backup', { password }), url = URL.createObjectURL(new Blob([JSON.stringify(data)], { type: 'application/json' }));
  h('a', { href: url, download: `orchestration-backup-${new Date().toISOString().slice(0, 10)}.json` }).click();
  setTimeout(() => URL.revokeObjectURL(url), 60000);
}

function backupDialog() {
  const pw = h('input', { type: 'password', autocomplete: 'new-password' });
  const d = modal('Download a backup', form([h('p', { style: 'margin-top:0' }, 'The file holds all settings, clients and VM hardware, and passwords of shares and accounts. After a restart you can put it back under Settings, Administration.'),
    field('Password', pw, 'Optional, at least 8 characters. It encrypts the backup. Without it, saved BitLocker keys, the passwords of remote terminals and the logins of the server services are left out.')], async () => { await downloadBackup(pw.value); d.close(); }, 'Download backup'));
}

const driveName = t => `${t.model || 'Drive'}, ${bytes(t.size)}${t.usb ? ', USB' : ''} (${t.device})`;

export function installDialog(refresh) {
  const box = h('div'), d = modal('Install on a local drive', box);
  let timer = 0;
  d.addEventListener('close', () => clearTimeout(timer));
  const fail = e => box.replaceChildren(h('p', { class: 'err', style: 'margin-top:0' }, sentence(e.message)), h('div', { class: 'actions' }, button('Close', () => d.close())));

  const choose = (targets, error) => {
    const free = targets.filter(t => !t.blocked), blocked = targets.filter(t => t.blocked);
    const others = blocked.length ? h('p', { class: 'muted' }, 'Not possible: ', blocked.map(t => `${driveName(t)}: ${t.blocked}`).join('; '), '.') : null;
    if (!free.length) {
      box.replaceChildren(h('p', { style: 'margin-top:0' }, 'No drive was found in this server that it can be installed on. It needs one of at least 18 GB. Plug one in and open this window again.'), others || '', h('div', { class: 'actions' }, button('Close', () => d.close())));
      return;
    }
    const radio = (name, value, label, on) => h('label', { class: 'check' }, h('input', { type: 'radio', name, value, checked: on }), h('span', {}, label));
    const pw = h('input', { type: 'password', autocomplete: 'current-password', required: true }), more = h('div');
    const storage = check('Use the rest of the drive as storage for ISO files and backups', true), sure = check('', false, { required: true });
    let t = null, how = null;
    const keep = () => !!t.installed && how.querySelector('input:checked').value === 'keep';
    const sync = () => {
      storage.style.display = keep() || t.rest < 2 * 2 ** 30 ? 'none' : '';
      sure.lastChild.textContent = keep() ? 'Use the settings that are on that drive. The settings of now are not taken along' : `Erase everything on ${driveName(t)}${t.parts ? `, which has ${t.parts} partition${t.parts > 1 ? 's' : ''}` : ''}`;
      sure.input.checked = false;
    };
    const pick = () => {
      t = free.find(x => x.device === list.querySelector('input:checked')?.value);
      if (!t) return;
      how = h('div', {}, radio('how', 'erase', 'Erase it and install this server with its settings of now', true), radio('how', 'keep', 'Repair it: new system files, its own settings and storage stay', false));
      how.addEventListener('change', sync);
      more.replaceChildren(t.installed ? field('It has a server', how) : '', field('Confirm', h('div', {}, storage, sure)), field('Your password', pw));
      sync();
    };
    const list = h('div', { onchange: pick }, free.map(x => radio('drive', x.device, `${driveName(x)}${x.serial ? `, serial number ${x.serial}` : ''}`, free.length === 1)));
    box.replaceChildren(error ? h('div', { class: 'note bad' }, h('span', {}, `The installation failed: ${sentence(error)} The server goes on running as before.`)) : '',
      h('p', { style: 'margin-top:0' }, 'The server moves to a drive inside this machine, with its settings, and saves them there. Somebody has to take out the USB drive or disc that it started from afterwards.'),
      form([field('Drive', list), more], async () => {
        if (!t) throw new Error('choose a drive first');
        await api('POST', '/install', { device: t.device, model: t.model, serial: t.serial, size: t.size, keep: keep(), storage: !keep() && storage.input.checked, password: pw.value });
        watch();
      }, 'Install'), others || '');
    pick();
  };

  const watch = async first => {
    let v;
    try { v = await api('GET', '/install'); } catch (e) { return fail(e); }
    if (!d.isConnected) return;
    const k = v.task;
    if (k.state === 'running') {
      box.replaceChildren(meter(k.step, `${Math.floor(k.percent)}%`, k.percent / 100), h('p', { class: 'muted' }, 'Changes that you make now can get lost. You can close this window; the task list shows the progress too.'));
      timer = setTimeout(watch, 1000);
    } else if (k.state === 'done' && k.what === 'Install') {
      box.replaceChildren(h('p', { style: 'margin-top:0' }, h('strong', {}, 'The server is installed.'), ' Take out the USB drive or disc that it was started from, or disconnect it in the remote console. Then restart the server. Nothing that you change before that is kept.'),
        h('div', { class: 'actions' }, button('Later', () => d.close()), button('It is out, restart the server', async () => {
          try { await api('POST', '/server/reboot'); toast('The server restarts'); d.close(); } catch (e) { toast(e.message, true); }
          refresh();
        }, 'primary')));
    } else choose(v.targets, k.state === 'failed' && k.what === 'Install' && first !== true ? k.error : '');
  };
  watch(true);
}

// savingWarning goes across every page while settings are not saved.
export function savingWarning(s, me, refresh) {
  const x = s.lamps.saving;
  if (x?.color !== 'red') return null;
  const can = !me.readOnly;
  return h('div', { class: 'note bad', role: 'alert' }, h('span', {}, h('strong', {}, 'Settings are not saved'), sentence(x.text), s.host.noSave ? ' Download a backup before you restart or turn off the server.' : ' Download a backup, so that nothing is lost.'),
    can && !me.onServer ? button('Download backup', backupDialog, 'primary', { 'data-k': 'warn-backup' }) : null,
    can && !s.host.system.installed ? button('Install on a local drive', () => installDialog(refresh), '', { 'data-k': 'warn-install' }) : null);
}
