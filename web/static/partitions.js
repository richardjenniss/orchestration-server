// What is on a drive and how full it is: the bar in a drive's row and the Partitions window.
import { h, api, toast, sentence, bytes, when, button, table, modal } from './ui.js';

const systems = { ntfs: 'NTFS', vfat: 'FAT', exfat: 'exFAT', swap: 'Swap', xfs: 'XFS', btrfs: 'Btrfs', LVM2_member: 'LVM', crypto_LUKS: 'LUKS' };
const big = 2 ** 30; // small partitions, such as the one to start from, are nearly full by design
const share = p => p.used / p.total;
// Yellow over 85%, red over 95%. The words next to it say the same.
const level = f => f > 0.95 ? 'bad' : f > 0.85 ? 'warn' : '';
const percent = f => `${f > 0 && f < 0.01 ? '<1' : Math.round(f * 100)}%`;
const nameOf = p => p.letter || (p.label ? `"${p.label}"` : p.role || (p.number ? `partition ${p.number}` : 'the drive'));

// bar is a meter of how full something is.
const bar = (f, label, small) => h('div', { class: 'fill', role: 'img', 'aria-label': label, title: label }, h('div', { class: small ? '' : level(f), style: `width:${Math.min(100, f * 100).toFixed(1)}%` }));

// ---- the numbers of the drives, as a page needs them ----

const known = new Map(); // by client: { drives, error, at, busy }

// usageOf returns what is known about the drives of a client now, asks for more when that is a minute old or a drive is new, and then calls refresh.
export function usageOf(id, disks, refresh) {
  const k = known.get(id) || { drives: {}, at: 0 };
  known.set(id, k);
  const age = Date.now() - k.at;
  if (!k.busy && (age > 60000 || age > 5000 && disks.some(d => !k.drives[d.path] && !k.asked?.has(d.path)))) {
    k.asked = new Set(disks.map(d => d.path));
    k.busy = true;
    const take = a => { k.drives = a.drives; k.error = a.error; refresh(); };
    (async () => {
      try {
        if (!k.at) take(await api('GET', `/clients/${id}/usage?saved=1`)); // reading the drives can take a while
        take(await api('GET', `/clients/${id}/usage`));
      } catch { /* the next minute tries again */ }
      k.at = Date.now(); k.busy = false;
    })();
  }
  return k;
}

// usageCell is how full a drive is, for its row.
export function usageCell(d, v) {
  const l = (v?.parts || []).filter(p => p.total), used = l.reduce((n, p) => n + p.used, 0), full = l.filter(p => p.size >= big && share(p) > 0.85);
  if (!l.length) return h('span', { class: 'muted' }, v && !v.plan && !v.error && !v.parts.some(p => !p.free) ? 'Empty' : 'Not known');
  const rest = v.parts.some(p => p.note), f = used / d.sizeBytes;
  return h('div', { class: 'usage' }, bar(f, `${percent(f)} of the drive is used`), h('div', { class: 'num' }, `${rest ? 'At least ' : ''}${bytes(used)} of ${bytes(d.sizeBytes)}`),
    full.map(p => h('div', { class: 'level ' + level(share(p)) }, `${share(p) > 0.95 ? 'Almost full' : 'Filling up'}: ${nameOf(p)}, ${percent(share(p))}`)));
}

// ---- the window ----

function picture(v) {
  // Small partitions stay visible, so the widths are only nearly to scale.
  return h('div', { class: 'parts', role: 'img', 'aria-label': 'The drive from its start to its end' }, v.parts.map((p, i) => h('div', { class: 'part' + (p.free ? ' free' : ''), 'data-i': i, style: `flex:${Math.max(p.size / (v.size || 1) * 1000, 1).toFixed(2)} 1 0`, title: tip(p) },
    p.total ? h('div', { class: 'used ' + (p.size >= big ? level(share(p)) : ''), style: `width:${Math.min(100, p.used / p.size * 100).toFixed(1)}%` }) : null, h('span', {}, p.free ? 'Free' : nameOf(p).replaceAll('"', '')))));
}
const tip = p => p.free ? `Free space, ${bytes(p.size)}` : [`${p.number ? `Partition ${p.number}` : 'Whole drive'}${p.letter || p.label ? `, ${nameOf(p)}` : ''}`, bytes(p.size), p.total ? `${bytes(p.used)} used, ${bytes(p.total - p.used)} free` : p.note && sentence(p.note)].filter(Boolean).join('\n');

const growth = p => {
  if (!p.since) return null;
  const n = p.used - p.before, day = new Date(p.since + 'T12:00').toLocaleDateString();
  return h('div', { class: 'hint' }, Math.abs(n) < 50 * 2 ** 20 ? `About the same as on ${day}` : `${bytes(Math.abs(n))} ${n > 0 ? 'more' : 'less'} than on ${day}`);
};

const volumes = p => (p.volumes || []).map(x => h('tr', { class: 'sub' }, h('td', {}), h('td', {}, x.what ? sentence(x.what).slice(0, -1) : x.name, x.what ? h('div', { class: 'hint mono' }, x.name) : null),
  h('td', {}, x.pool ? 'Thin storage' : x.thin ? 'Thin volume' : 'Volume'), h('td', { class: 'num' }, bytes(x.size)), h('td', {}, x.size ? [bar(x.used / x.size, `${percent(x.used / x.size)} used`), h('div', { class: 'num' }, `${bytes(x.used)} written, ${percent(x.used / x.size)}`)] : ''), h('td', {})));

// openPartitions shows what is on a drive. path is Disk.path of a client or of the server, or that of a VM's disk, such as vm:disk0.
export function openPartitions(c, path, title) {
  const vm = path.startsWith('vm:'), body = h('div'), state = h('p', { class: 'muted', role: 'status' });
  const again = button('Read again', () => load('&now=1'));
  const d = modal(title, [body, state, h('div', { class: 'actions' }, again, button('Close', () => d.close(), 'primary'))]);
  d.classList.add('wide', 'partwin');
  const rows = v => v.parts.flatMap((p, i) => p.free ? [h('tr', { 'data-i': i }, h('td', {}), h('td', { class: 'muted' }, 'Free space'), h('td', {}), h('td', { class: 'num' }, bytes(p.size)), h('td', {}), h('td', {}))]
    : [h('tr', { 'data-i': i }, h('td', { class: 'num' }, p.number || ''), h('td', {}, h('strong', {}, [p.letter, p.label].filter(Boolean).join(' ') || p.role || 'No name'), p.name ? h('div', { class: 'hint mono' }, p.name) : null),
      h('td', {}, systems[p.fsType] || p.fsType || h('span', { class: 'muted' }, 'No file system'), p.role && (p.letter || p.label) ? h('div', { class: 'hint' }, p.role) : null), h('td', { class: 'num' }, bytes(p.size)),
      h('td', {}, p.total ? [bar(share(p), `${percent(share(p))} used`, p.size < big), h('div', { class: 'num' }, `${bytes(p.used)} used, ${bytes(p.total - p.used)} free`), p.size >= big && level(share(p)) ? h('div', { class: 'level ' + level(share(p)) }, `${share(p) > 0.95 ? 'Almost full' : 'Filling up'}, ${percent(share(p))}`) : null, growth(p)]
        : h('span', { class: 'muted' }, p.note ? sentence(p.note) : v.plan ? 'Not known yet' : '')),
      h('td', {}, p.total && !vm && p.path && !p.volumes && !v.plan ? button('Biggest folders', () => openFolders(c, path, p), '', { disabled: !c.online || v.live, title: !c.online ? 'The client has to run our Linux for this' : v.live ? 'A VM uses this drive. Shut it down first' : null }) : null)), ...volumes(p)]);
  function draw(v, error) {
    body.replaceChildren(...(v?.parts.length ? [picture(v), table(['#', 'Name', 'Kind', '#Size', 'Used', ''], rows(v), '')] : v && !v.error ? [h('p', {}, 'Nothing is on this drive.')] : []));
    const why = error || v?.error;
    state.textContent = [v?.plan ? 'How full it is was never read.' : v ? `Read ${when(v.at)}${v.live ? ', while a VM was using the drive. What the VM had not written yet is missing' : ''}.` : '', why ? sentence(`${v && !v.plan ? 'There is nothing newer: ' : ''}${why}`) : ''].filter(Boolean).join(' ');
    // The picture and the table point to each other.
    for (const e of body.querySelectorAll('[data-i]')) for (const [ev, on] of [['mouseenter', true], ['mouseleave', false]]) e.addEventListener(ev, () => body.querySelectorAll(`[data-i="${e.dataset.i}"]`).forEach(x => x.classList.toggle('on', on)));
  }
  async function load(more) {
    again.disabled = true;
    const ask = q => api('GET', `/clients/${c.id}/usage?${vm ? `disk=${encodeURIComponent(path)}&` : ''}${q}`);
    try {
      if (!more) { const a = await ask('saved=1'); if (a.drives[path]) draw(a.drives[path]); }
      state.textContent = 'Reading the drive...';
      const a = await ask(more || '');
      if (known.has(c.id)) Object.assign(known.get(c.id), { drives: a.drives });
      draw(a.drives[path], a.error);
    } catch (e) { state.textContent = sentence(e.message); }
    again.disabled = false;
  }
  load('');
}

async function openFolders(c, drive, p) {
  const body = h('div', {}, h('p', { role: 'status' }, 'Adding up all files. This can take several minutes on a full drive. You can close this window, but then the result is lost.'));
  const d = modal(`Biggest folders of ${nameOf(p).replaceAll('"', '')}`, [body, h('div', { class: 'actions' }, button('Close', () => d.close(), 'primary'))]);
  d.classList.add('wide');
  try {
    const r = await api('POST', `/clients/${c.id}/folders`, { drive, partition: p.path });
    const most = r.folders[0]?.bytes || 1;
    body.replaceChildren(...[h('p', { style: 'margin-top:0' }, `${r.files.toLocaleString()} files take ${bytes(r.total)}. A folder counts everything that is in it, also other folders of this list.`),
      r.partial ? h('p', { class: 'fail' }, 'This took too long and was stopped, so the numbers are too low.') : null, r.skipped ? h('p', { class: 'muted' }, `${r.skipped} folders can't be read.`) : null,
      table(['Folder', '#Size', ''], r.folders.map(f => h('tr', {}, h('td', { style: 'overflow-wrap:anywhere' }, '/' + f.path.replace(/^\//, '')), h('td', { class: 'num' }, bytes(f.bytes)), h('td', { style: 'width:30%' }, h('div', { class: 'fill' }, h('div', { style: `width:${(f.bytes / most * 100).toFixed(1)}%` }))))), 'There are no folders.')].filter(Boolean));
  } catch (e) { body.replaceChildren(h('p', { class: 'fail' }, sentence(e.message))); if (!d.isConnected) toast(e.message, true); }
}
