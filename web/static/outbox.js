// What was filled in waits here until the server has it, also when the page is closed in between.
// A phone in a cellar often has no connection. Each entry has its own number, so that sending it twice does no harm.
import { api } from './ui.js';

let db = null, memory = new Map();
const open = () => db ||= new Promise(done => {
  try {
    const r = indexedDB.open('orch-logbook', 1);
    r.onupgradeneeded = () => r.result.createObjectStore('outbox', { keyPath: 'id' });
    r.onsuccess = () => done(r.result);
    r.onerror = () => done(null); // in a private window of some browsers. Then it is only kept while the page is open
  } catch { done(null); }
});
const run = async (mode, f) => {
  const d = await open();
  if (!d) return null;
  return new Promise((done, fail) => { const t = d.transaction('outbox', mode), r = f(t.objectStore('outbox')); t.oncomplete = () => done(r.result); t.onerror = t.onabort = () => fail(t.error || new Error('this browser can\'t save it')); });
};

export async function waiting() {
  const all = new Map((await run('readonly', s => s.getAll()).catch(() => null) || []).map(x => [x.id, x]));
  for (const [k, x] of memory) all.set(k, x);
  return [...all.values()].sort((a, b) => a.at - b.at);
}
export async function keep(x) { memory.set(x.id, x); if (await open()) { await run('readwrite', s => s.put(x)); memory.delete(x.id); } }
export async function drop(id) { memory.delete(id); await run('readwrite', s => s.delete(id)); }

export const newID = (bytes = 8) => [...crypto.getRandomValues(new Uint8Array(bytes))].map(b => b.toString(16).padStart(2, '0')).join('');

// send gives one entry to the server, and then its pictures. What has arrived is taken out, so that a second try goes on from there.
export async function send(x) {
  if (!x.sent) { await api(x.method, x.path, x.body); x.sent = true; if (x.pictures.length) await keep(x); }
  while (x.pictures.length) {
    const p = x.pictures[0], q = new URLSearchParams({ key: p.key, what: p.what, by: x.body.by || '' });
    await api('POST', `/maintenance/entries/${x.entry}/pictures?${q}`, p.blob);
    x.pictures.shift(); await keep(x);
  }
  await drop(x.id);
}

let busy = false;
// flush sends what waits for this account. It returns how many arrived.
export async function flush(account) {
  if (busy) return 0;
  busy = true;
  let n = 0;
  try {
    for (const x of await waiting()) {
      if (x.account !== account) continue;
      try { await send(x); n++; } catch (e) {
        if (e.offline || e.status === 401 || e.status >= 500) break;
        if (x.error !== e.message) { x.error = e.message; await keep(x); }
      }
    }
  } finally { busy = false; }
  return n;
}
