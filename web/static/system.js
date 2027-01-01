// The server's own system: updates, when it is installed on a local drive, and its own screen.
import { h, api, toast, sentence, bytes, button, check, panel, list, meter, modal, confirmBox } from './ui.js';
import { send } from './storage.js';

const post = (path, refresh, done) => async () => {
  try { await api('POST', '/server/' + path); if (done) toast(done); } catch (e) { toast(e.message, true); }
  refresh();
};
const restart = refresh => async () => {
  if (await confirmBox('Restart the server', 'Clients keep running, but you can\'t manage them until the server is back in a few minutes. Restart clients afterwards, so that they get the new version too.', 'Restart server')) post('reboot', refresh, 'The server restarts')();
};

function uploadISO(refresh) {
  const file = h('input', { type: 'file', accept: '.iso', 'aria-label': 'ISO file' }), bar = h('div', { class: 'f' }), num = h('span', { class: 'num' }), err = h('p', { class: 'err', role: 'alert', hidden: true });
  const shown = h('div', { class: 'meter', hidden: true, style: 'margin-top:14px' }, h('div', { class: 'l' }, h('span', {}, 'Uploading'), num), h('div', { class: 't' }, bar));
  let job = null;
  const go = button('Upload', async () => {
    const f = file.files[0];
    if (!f) { err.textContent = 'Choose the file first.'; err.hidden = false; return; }
    go.disabled = file.disabled = true; err.hidden = true; shown.hidden = false;
    job = send('/api/server/update', f, sent => { bar.style.width = `${sent / f.size * 100}%`; num.textContent = `${bytes(sent)} of ${bytes(f.size)}`; });
    try { await job.done; d.close(); toast('Uploaded. The server is preparing the update'); refresh(); }
    catch (e) { if (!e.canceled) { err.textContent = sentence(e.message); err.hidden = false; } }
    job = null; go.disabled = file.disabled = false; shown.hidden = true;
  }, 'primary');
  const d = modal('Update from an ISO file', [h('p', { style: 'margin-top:0' }, 'Choose orchestration-server.iso from the release you want. Nothing changes until you restart the server.'), file, shown, err, h('div', { class: 'actions' }, button('Cancel', () => d.close()), go)]);
  d.addEventListener('close', () => job?.abort());
}

const notesDialog = r => { const d = modal(r.version, [h('pre', { class: 'out', style: 'margin:0;max-height:50vh' }, r.notes || 'This release has no description.'), h('div', { class: 'actions' }, button('Close', () => d.close()))]); };

// updatePanel is shown under Administration.
export function updatePanel(s, refresh) {
  const x = s.host.system, t = x.task, r = x.release, busy = t.state === 'running', k = name => ({ 'data-k': 'up-' + name });
  const look = button('Look for a new version', async e => {
    const b = e.currentTarget;
    b.disabled = true;
    try { const n = await api('POST', '/server/update-check'); toast(n.newer ? `${n.version} is available` : `${s.host.version} is up to date`); } catch (y) { toast(y.message, true); }
    b.disabled = false; refresh();
  }, '', { disabled: busy, ...k('look') });
  const facts = list([['This version', s.host.version], ['Runs from', x.installed ? 'The local drive' : 'A USB drive or disc'], x.previous && ['Version before', x.previous],
    r && ['Newest release', h('span', {}, `${r.version}${r.newer ? ', newer than this one' : ''} `, button('Show description', () => notesDialog(r), '', k('notes')))]]);
  if (!x.installed) {
    return panel('Version', h('div', { class: 'in' }, facts, h('p', { class: 'muted', style: 'margin-bottom:0' }, 'To update, write the new ISO file to the USB drive. The settings stay. If you install the server on a local drive, you can update it here. To install it, choose "Install on a local drive" in the menu on the server\'s own screen.')), look);
  }
  return panel('Version', h('div', { class: 'in' },
    x.trying ? h('div', { class: 'note' }, h('span', {}, `${s.host.version} just started. If it runs without problems for a minute, the server keeps it.`)) : null,
    x.failed ? h('div', { class: 'note warn' }, h('span', {}, `${x.failed} did not start properly, so the server went back to ${s.host.version}. The settings are those from before the update.`)) : null,
    x.pending && !busy ? h('div', { class: 'note' }, h('span', {}, `${x.pending} is ready. It starts when you restart the server. If it doesn't start properly, the server goes back to ${s.host.version} by itself.`), button('Restart server', restart(refresh), 'primary', k('restart'))) : null,
    busy ? meter(t.step, `${Math.floor(t.percent)}%`, t.percent / 100) : null, t.state === 'failed' ? h('p', { class: 'err', style: 'margin-top:0' }, `${t.what} failed: ${sentence(t.error)}`) : null, facts,
    h('div', { class: 'actions' }, r?.newer && !busy ? button(`Download ${r.version} (${bytes(r.size)})`, post('update-download', refresh), 'primary', k('get')) : null,
      button('Upload an ISO file', () => uploadISO(refresh), '', { disabled: busy || x.trying, ...k('upload') }),
      busy ? button('Cancel', post('update-cancel', refresh), '', k('cancel')) : null,
      x.previous && !busy && !x.pending ? button(`Go back to ${x.previous}`, async () => {
        if (await confirmBox('Go back to the version before', `The next start uses ${x.previous}. Settings that only ${s.host.version} knows can get lost, so download a backup first.`, 'Go back')) post('update-back', refresh, 'Restart the server to go back')();
      }, '', { disabled: x.trying, ...k('back') }) : null)), look);
}

export function screenPanel(s, refresh) {
  const c = check('Open the web interface on the server\'s own screen at each start', s.host.startGui, { 'data-k': 'gui', onchange: async () => {
    try { await api('PUT', '/server/screen', { startGui: c.input.checked }); toast('Saved'); } catch (e) { toast(e.message, true); }
    refresh();
  } });
  return panel('The server\'s own screen', h('div', { class: 'in' }, c, h('p', { class: 'muted', style: 'margin:4px 0 0 23px' }, 'It still asks for the password, and signs out after 10 minutes without use. Otherwise the server shows its text menu, where you can open the web interface too.')));
}
