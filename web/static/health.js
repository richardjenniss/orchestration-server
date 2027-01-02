// The Health pages: firmware, drives, memory and heat of the server and of each client.
import { h, api, toast, sentence, bytes, when, button, panel, list, table, meter, confirmBox } from './ui.js';
import { count } from './groups.js';
import { reportButtons } from './paper.js';

const levels = { good: ['run', 'Good'], warn: ['pause', 'Needs attention'], bad: ['err', 'Act now'], info: ['', 'Good to know'] };
const mark = l => h('span', { class: 'st', style: 'white-space:nowrap' }, h('span', { class: 'dot ' + (levels[l]?.[0] || '') }), h('span', { class: l === 'bad' ? 'fail' : '' }, levels[l]?.[1] || 'Not checked yet'));
const foot = t => h('div', { class: 'muted', style: 'padding:10px 14px' }, t);
const never = t => !t || t.startsWith('0001');

async function again(id, refresh) {
  try { const r = await api('POST', `/health/${id}/check`); toast(r.later ? 'The client does not run our Linux now. It is checked when it starts it the next time' : 'The check takes a minute or two'); } catch (e) { toast(e.message, true); }
  setTimeout(refresh, 300);
}

async function install(id, name, f, refresh) {
  const ask = await confirmBox(`Install firmware ${f.version}`, [
    h('p', {}, `${f.name} of ${name} has version ${f.current} now.`),
    h('p', {}, h('b', {}, 'Don\'t turn the machine off while this runs.'), ' If the power fails, it may not start any more. A new BIOS is often written during the next restart, which then takes some minutes and can reset settings in the BIOS setup.'),
    h('p', {}, 'If Windows on this machine uses BitLocker, have the recovery key ready. Windows may ask for it after a BIOS update.'),
    f.summary ? h('details', {}, h('summary', {}, 'What the manufacturer says'), h('p', {}, f.summary)) : null], 'Install', true);
  if (!ask) return;
  toast('Loading the firmware');
  try { await api('POST', `/health/${id}/install`, { device: f.device, sha256: f.sha256 }); toast('Installation started'); } catch (e) { toast(e.message, true); }
  refresh();
}

const passed = j => ({ passed: 'Installed. Restart the machine, and it is checked again at the start', failed: 'Failed', canceled: 'Canceled' })[j.state];

// one is all about one machine.
function one(id, name, v, s, refresh, online) {
  const j = v.job, run = j?.state === 'running', l = s.lvfs, problems = v.items;
  return [
    panel('Firmware and hardware', h('div', { class: 'in' },
      h('p', { style: 'margin-top:0;font-size:16px' }, v.busy ? 'Checking now.' : mark(v.level)),
      list([['BIOS', `${v.bios || 'Unknown'}${v.biosDate ? `, of ${v.biosDate}` : ''}`], ['Mainboard', v.board || 'Unknown'], ['Firmware checked', never(v.checked) ? 'Not yet' : when(v.checked)], ['Drives, memory and heat checked', never(v.time) ? 'Not yet' : when(v.time)],
        ['List of updates', never(l.date) ? l.error ? sentence(l.error) : 'Not loaded yet' : `From fwupd.org, loaded ${when(l.date)}${l.error ? `. ${sentence(l.error)}` : ''}`]])),
    ...(never(v.checked) ? [] : reportButtons('health', id)), button(v.busy ? 'Checking' : 'Check again', () => again(id, refresh), 'primary', { disabled: v.busy, 'data-k': 'again' })),
    never(v.checked) ? null : panel('What was found', table(['', 'What', 'Details'], problems.map(x => h('tr', {}, h('td', {}, mark(x.level)), h('td', {}, x.title),
      h('td', { style: 'overflow-wrap:anywhere' }, sentence(x.text), x.url ? [' ', h('a', { href: x.url, target: '_blank', rel: 'noreferrer' }, 'Explanation')] : null))), 'Nothing to do.')),
    v.fixes.length || j ? panel('Firmware updates', h('div', {},
      j ? h('div', { style: 'padding:12px 14px' }, run ? meter(`${j.drive}: ${j.step || 'Installing'}`, `${Math.floor(j.percent)}%`, j.percent / 100) : h('div', { class: j.state === 'failed' ? 'fail' : '' }, `${j.drive} ${j.file}, ${when(j.at)}: ${j.error ? sentence(j.error) : sentence(passed(j))}`)) : null,
      v.fixes.length ? table(['Device', 'Installed', 'Available', 'Fixes', ''], v.fixes.map(f => h('tr', {}, h('td', {}, f.name), h('td', {}, f.current), h('td', {}, f.version, h('div', { class: 'muted' }, [f.released, f.size ? bytes(f.size) : '', f.urgency && f.urgency !== 'unknown' ? { critical: 'critical', high: 'important', medium: 'recommended', low: 'optional' }[f.urgency] : ''].filter(Boolean).join(', '))),
        h('td', { style: 'overflow-wrap:anywhere' }, f.issues.slice(0, 8).join(', ') + (f.issues.length > 8 ? ` and ${f.issues.length - 8} more` : ''), f.summary ? h('details', {}, h('summary', {}, 'Notes'), f.summary) : null),
        h('td', {}, f.install ? button('Install', () => install(id, name, f, refresh), '', { disabled: run || !online, 'data-k': 'fw' + f.device }) : h('span', { class: 'muted' }, 'Only with the manufacturer\'s own tool'))))) : null,
      foot('Updates are never installed by themselves.'))) : null,
    v.passed.length ? panel('Passed', h('div', { class: 'in' }, v.passed.join(', ') + '.')) : null,
    h('p', { class: 'muted plain' }, 'This finds known flaws and weak settings. It can\'t prove that a machine is clean.')];
}

export const clientHealth = {
  open(el, { refresh, swap }) {
    return { update(s, c) { swap(el, c.online || !never(c.health.checked) ? null : h('div', { class: 'note' }, h('span', {}, 'The firmware is checked when the client starts our Linux.')), one(c.id, c.name, c.health, s, refresh, c.online)); } };
  },
};

export const serverHealth = {
  open(el, { refresh, swap }) {
    return { update(s) {
      const rank = { bad: 0, warn: 1, '': 2, good: 3 }, l = [...s.clients].sort((a, b) => rank[a.health.level] - rank[b.health.level] || a.id - b.id);
      swap(el, h('h2', {}, 'This server'), one(0, 'this server', s.health, s, refresh, true),
        panel('Clients', h('div', {}, table(['Client', 'State', 'What was found', 'Updates', 'Firmware checked', ''], l.map(c => { const v = c.health, x = v.items.filter(i => i.level !== 'info'); return h('tr', {},
          h('td', {}, h('a', { href: `#client/${c.id}/hardware/health` }, `${c.id} (${c.name})`)), h('td', {}, v.busy ? 'Checking' : mark(v.level)),
          h('td', {}, x.slice(0, 3).map(i => h('div', {}, `${i.title}`)), x.length > 3 ? h('div', { class: 'muted' }, `and ${x.length - 3} more`) : null),
          h('td', {}, v.fixes.length ? count(v.fixes.length, 'update') : ''), h('td', {}, never(v.checked) ? '' : when(v.checked)),
          h('td', {}, button('Check again', () => again(c.id, refresh), '', { disabled: v.busy, 'data-k': 'again' + c.id }))); }), 'No clients yet.'),
        foot('A client is checked at its first start, and again when its BIOS or mainboard changes. Drives, memory errors and heat are checked at each start and every day.'))));
    } };
  },
};
