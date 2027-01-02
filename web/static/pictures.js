// Pictures from a phone's camera, and sending them to an asset in GLPI.
// pictureInput and sendPicture have nothing to do with GLPI, so that forms can use them too.
import { h, api, toast, sentence, button, panel, field, text, select, modal, confirmBox } from './ui.js';

const SIDE = 2560; // dots, as in internal/photo

// shrink turns a picture upright and makes it small enough for a slow connection.
// The server draws it once more, so nothing hidden in the file gets any further.
async function shrink(file) {
  let img;
  try { img = await createImageBitmap(file, { imageOrientation: 'from-image' }); } catch {
    if (/^image\/(jpeg|png)$/.test(file.type)) return file; // the server tries, and says what is wrong
    throw new Error(`${file.name || 'This file'} is not a picture that this browser can open. Use JPEG or PNG`);
  }
  const f = Math.min(1, SIDE / Math.max(img.width, img.height)), c = h('canvas', { width: Math.max(1, Math.round(img.width * f)), height: Math.max(1, Math.round(img.height * f)) }), x = c.getContext('2d');
  x.fillStyle = '#fff'; x.fillRect(0, 0, c.width, c.height);
  x.imageSmoothingQuality = 'high';
  x.drawImage(img, 0, 0, c.width, c.height);
  img.close();
  const b = await new Promise(done => c.toBlob(done, 'image/jpeg', 0.92));
  if (!b) throw new Error('This browser has not enough memory for the picture');
  return b;
}

// pictureInput takes pictures with the camera or from files and shows them.
//   kinds    what a picture can show. The choice is below each one, and empty at first. Without it there is none
//   max      how many there can be, 12 if not given
//   onchange is called after each change
// It returns el for the page, items() with { blob, what } for each picture, remove(item), and close(), which
// has to be called when it is not needed any more.
export function pictureInput({ kinds, max = 12, onchange = () => {} } = {}) {
  let list = [], busy = 0;
  const grid = h('div', { class: 'pics' }), err = h('p', { class: 'err', role: 'alert', hidden: true }), say = h('p', { class: 'muted', role: 'status', hidden: true }, 'Preparing the picture...');
  const draw = () => {
    grid.replaceChildren(...list.map(x => x.el));
    for (const b of [shoot, pick]) b.disabled = busy > 0 || list.length >= max;
    say.hidden = !busy;
    onchange();
  };
  const remove = x => { URL.revokeObjectURL(x.url); list = list.filter(y => y !== x); draw(); };
  async function take(e) {
    const files = [...e.target.files];
    e.target.value = ''; // so that the same file can be chosen again
    err.hidden = true; busy++; draw();
    for (const f of files) {
      if (list.length >= max) { err.textContent = `At most ${max} pictures at once.`; err.hidden = false; break; }
      try {
        const x = { blob: await shrink(f), what: '' };
        x.url = URL.createObjectURL(x.blob);
        const n = `Picture ${list.length + 1}`;
        x.el = h('figure', {}, h('img', { src: x.url, alt: n }), h('button', { type: 'button', class: 'x', 'aria-label': `Remove ${n.toLowerCase()}`, title: 'Remove', onclick: () => remove(x) }),
          kinds ? h('figcaption', {}, select('', [['', 'What it shows'], ...kinds.map(k => [k, k])], { 'aria-label': `What ${n.toLowerCase()} shows`, onchange: ev => { x.what = ev.target.value; onchange(); } })) : null);
        list.push(x);
      } catch (x) { err.textContent = sentence(x.message); err.hidden = false; }
    }
    busy--; draw();
  }
  // With capture, a phone opens its camera at once. A PC shows its files for both, so it gets only one button.
  const camera = h('input', { type: 'file', accept: 'image/*', capture: 'environment', hidden: true, onchange: take }), files = h('input', { type: 'file', accept: 'image/*', multiple: true, hidden: true, onchange: take });
  const phone = matchMedia('(pointer: coarse)').matches;
  const shoot = button('Take picture', () => camera.click(), 'primary big'), pick = button('Choose pictures', () => files.click(), phone ? 'big' : 'primary');
  shoot.hidden = !phone;
  const el = h('div', { class: 'picinput' }, h('div', { class: 'line' }, shoot, pick, camera, files), say, err, grid);
  return { el, items: () => list.map(x => x), remove, close: () => list.forEach(x => URL.revokeObjectURL(x.url)) };
}

// sendPicture sends one picture to an address of our server that takes it with readPicture.
export const sendPicture = (path, item) => api('POST', path, item.blob);

// ---- pictures of assets in GLPI ----

const KINDS = ['Front', 'Back', 'Inside', 'Nameplate', 'Cables', 'Place'];

// pictureButton is off with the reason until GLPI is set up.
export const pictureButton = (s, run, attrs = {}) => {
  const none = !s.glpi.settings;
  return button('Take picture', run, '', { 'data-k': 'take-picture', ...attrs, disabled: none || !!attrs.disabled, title: none ? 'Set up the GLPI server first, under Server > GLPI' : attrs.title || 'Add pictures to this asset in GLPI' });
};

// assetPictures fills el with everything about one asset. what is { client }, with 0 for this server,
// { device } or { type, id } as in GLPI. send is called when GLPI doesn't have it yet, and done after the
// last picture was sent.
function assetPictures(el, what, { send, done, buttons = [] }) {
  let closed = false, input = null;
  const fail = e => el.replaceChildren(h('p', { class: 'err', role: 'alert' }, sentence(e.message)), h('div', { class: 'actions' }, buttons, button('Try again', find, 'primary')));
  async function find() {
    el.replaceChildren(h('p', { class: 'muted', role: 'status' }, 'Looking in GLPI...'));
    let r;
    try { r = await api('POST', '/pictures/find', what); } catch (e) { if (!closed) fail(e); return; }
    if (closed) return;
    if (!r.asset) {
      el.replaceChildren(h('div', { class: 'note' }, h('span', {}, `${r.name} is not in GLPI yet, so there is nothing to add pictures to.`)), h('div', { class: 'actions' }, buttons, send ? button('Send to GLPI first', send, 'primary') : null));
      return;
    }
    show(r);
  }
  function show(r) {
    const { asset: a } = r, old = h('div', { class: 'picsold' }), note = text('', { maxlength: 500 }), err = h('p', { class: 'err', role: 'alert', hidden: true });
    const name = a.name || 'This asset', count = n => `${n} picture${n === 1 ? '' : 's'}`;
    const go = button('Send to GLPI', async () => {
      const all = input.items();
      let n = 0;
      err.hidden = true; go.disabled = true; sending = true;
      for (const x of all) {
        go.textContent = `Sending ${n + 1} of ${all.length}...`;
        const q = new URLSearchParams({ type: a.type, id: a.id, what: x.what.toLowerCase(), note: note.value.trim(), client: what.client || 0 });
        try { await sendPicture('/pictures?' + q, x); } catch (e) {
          err.textContent = `${n ? `${count(n)} sent. ` : ''}${sentence(e.message)} ${all.length - n > 1 ? 'The others are' : 'The picture is'} still here, so you can try again.`; err.hidden = false;
          break;
        }
        n++; input.remove(x);
      }
      sending = false; sync();
      if (n) { toast(`${count(n)} added to ${name}`); load(); }
      if (n === all.length) { note.value = ''; done?.(); }
    }, 'primary');
    let sending = false;
    const sync = () => {
      if (!input || sending) return;
      const n = input.items().length;
      go.disabled = !n; go.textContent = n > 1 ? `Send ${n} pictures to GLPI` : 'Send to GLPI'; more.hidden = !n;
    };
    const more = h('div', { hidden: true }, field('Note', note, 'Optional. It is saved with each of these pictures.'));
    input?.close();
    input = pictureInput({ kinds: KINDS, onchange: sync });
    const phone = r.code && !matchMedia('(pointer: coarse)').matches ? h('div', { class: 'byphone' }, h('img', { src: r.code, alt: 'QR code that opens this page on a phone', width: 132, height: 132 }),
      h('div', {}, h('strong', {}, 'With a phone'), h('p', {}, 'Scan this code with the phone\'s camera. The phone has to reach this server, and asks you to sign in.'), h('p', { class: 'hint mono' }, r.page))) : null;
    el.replaceChildren(...[h('p', { class: 'picsof' }, 'For ', h('a', { href: a.url, target: '_blank', rel: 'noopener noreferrer' }, name), ' in GLPI.'), phone, input.el, more, err, h('div', { class: 'actions' }, buttons, go), old].filter(Boolean));
    sync();
    const load = async () => {
      if (!old.firstChild) old.replaceChildren(h('p', { class: 'muted' }, 'Loading the pictures from GLPI...'));
      try {
        const l = await api('GET', `/pictures?type=${a.type}&id=${a.id}`);
        old.replaceChildren(h('h3', {}, 'In GLPI already'), l.pictures.length ? h('div', { class: 'pics' }, l.pictures.map(p => h('figure', {}, h('a', { href: p.url, target: '_blank', rel: 'noopener noreferrer' }, h('img', { src: p.image, alt: p.name })), h('figcaption', { title: p.note || null }, sentence(p.name.startsWith(`${a.name}, `) ? p.name.slice(a.name.length + 2) : p.name).replace(/\.$/, ''))))) : h('p', { class: 'muted' }, 'No pictures yet.'),
          l.more ? h('p', { class: 'muted' }, `GLPI has ${l.more} older document${l.more === 1 ? '' : 's'} of it.`) : '');
      } catch (e) { old.replaceChildren(h('p', { class: 'err' }, sentence(e.message))); }
    };
    load();
  }
  find();
  return { close() { closed = true; input?.close(); } };
}

// takePictures opens the window for a client, this server or a network device.
export function takePictures(what, send) {
  const box = h('div');
  const d = modal('Take picture', box);
  const p = assetPictures(box, what, { buttons: button('Close', () => d.close()), send: send && (() => { d.close(); send(); }), done: () => d.close() });
  d.addEventListener('close', p.close);
}

// picturePage is #picture/Computer/12, where the links in GLPI and the QR code lead to.
export const picturePage = {
  name: 'Take picture',
  hidden: true,
  open(el, { sub }) {
    const box = h('div', { class: 'in' });
    el.append(panel('Picture of an asset', box));
    return assetPictures(box, { type: sub[0] || 'none', id: Number(sub[1]) || 0 }, {});
  },
};

// pictureLinks puts "Take picture" on all assets in GLPI.
export async function pictureLinks(e) {
  const b = e.currentTarget;
  if (!await confirmBox('Add the link to GLPI', 'Each computer, network device, monitor, printer, peripheral, phone and rack in GLPI gets "Take picture" under Links. It leads to the address of this server that you use now. If that address changes, press this button again.', 'Add the link')) return;
  b.disabled = true;
  try { const r = await api('POST', '/pictures/links'); toast(r.changed ? `Added. The links lead to ${r.page}` : 'GLPI has these links already'); } catch (x) { toast(x.message, true); }
  b.disabled = false;
}
