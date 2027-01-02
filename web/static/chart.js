// Line charts with one axis, a crosshair and a tooltip: over the last hour, and over the time of a test.
import { h } from './ui.js';

const NS = 'http://www.w3.org/2000/svg';
const s = (tag, attrs, text) => {
  const e = document.createElementNS(NS, tag);
  for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v);
  if (text !== undefined) e.textContent = text;
  return e;
};
const SPAN = 3600e3, GAP = 20e3;

function niceMax(v, base) {
  if (v <= 0) return base === 1024 ? 1024 : 1;
  const unit = Math.pow(base, Math.floor(Math.log(v) / Math.log(base)));
  for (const m of [1, 2, 4, 5, 8, 10, 20, 40, 50, 80, 100, 200, 400, 500, 800, 1000, 1024]) if (m * unit >= v) return m * unit;
  return v;
}

// series: [{key, name, color}], opts: {format, max?, base?}
export function chart(title, series, opts) {
  const svg = s('svg', { role: 'img', 'aria-label': `${title}, last hour` });
  const tip = h('div', { class: 'tip', hidden: true });
  const now = series.map(() => h('span', { class: 'num' }));
  const legend = h('div', { class: 'legend' }, series.map((x, i) =>
    h('span', {}, h('i', { style: `background:${x.color}` }), x.name + ' ', now[i])));
  const box = h('div', { class: 'chart' }, svg, tip);
  const el = h('section', { class: 'panel' }, h('header', {}, h('h3', {}, title), h('span', { class: 'sp' }), legend), box);
  let data = [], hover = null;

  function draw() {
    const W = box.clientWidth - 20, H = 170, L = 62, R = 10, T = 8, B = 20;
    if (W <= 0) return;
    svg.setAttribute('viewBox', `0 0 ${W} ${H}`);
    svg.replaceChildren();
    const end = data.length ? data[data.length - 1].t : Date.now(), start = end - SPAN;
    const top = opts.max ?? niceMax(Math.max(0, ...data.flatMap(d => series.map(x => d[x.key]))), opts.base || 1024);
    const x = t => L + (t - start) / SPAN * (W - L - R), y = v => T + (1 - Math.min(v, top) / top) * (H - T - B);
    for (let i = 0; i <= 4; i++) {
      const v = top * i / 4;
      svg.append(s('line', { x1: L, x2: W - R, y1: y(v), y2: y(v), stroke: 'var(--line-soft)' }));
      if (i % 2 === 0) svg.append(s('text', { x: L - 6, y: y(v) + 4, 'text-anchor': 'end' }, opts.format(v)));
    }
    for (const m of [60, 45, 30, 15, 0]) {
      svg.append(s('text', { x: x(end - m * 60e3), y: H - 5, 'text-anchor': m === 60 ? 'start' : m === 0 ? 'end' : 'middle' }, m ? `-${m} min` : 'now'));
    }
    for (const q of series) {
      let path = '', prev = -Infinity;
      for (const d of data) {
        if (d.t < start) continue;
        path += `${d.t - prev > GAP ? 'M' : 'L'}${x(d.t).toFixed(1)} ${y(d[q.key]).toFixed(1)}`;
        prev = d.t;
      }
      svg.append(s('path', { d: path, fill: 'none', stroke: q.color, 'stroke-width': 2, 'stroke-linejoin': 'round', 'stroke-linecap': 'round' }));
    }
    const last = data[data.length - 1];
    now.forEach((n, i) => { n.textContent = last ? opts.format(last[series[i].key]) : ''; });
    tip.hidden = true;
    if (hover === null || !data.length) return;
    const want = start + (hover - L) / (W - L - R) * SPAN;
    const d = data.reduce((a, b) => Math.abs(b.t - want) < Math.abs(a.t - want) ? b : a);
    if (d.t < start) return;
    svg.append(s('line', { x1: x(d.t), x2: x(d.t), y1: T, y2: H - B, stroke: 'var(--muted)' }));
    for (const q of series) svg.append(s('circle', { cx: x(d.t), cy: y(d[q.key]), r: 4, fill: q.color, stroke: 'var(--panel)', 'stroke-width': 2 }));
    tip.replaceChildren(h('div', { class: 'muted' }, new Date(d.t).toLocaleTimeString()),
      ...series.map(q => h('div', {}, h('i', { style: `background:${q.color}` }), `${q.name} `, h('b', { class: 'num' }, opts.format(d[q.key])))));
    tip.hidden = false;
    const left = x(d.t) + 22;
    tip.style.top = '14px';
    tip.style.left = (left + tip.offsetWidth > W ? x(d.t) - tip.offsetWidth - 2 : left) + 'px';
  }
  svg.addEventListener('pointermove', e => { hover = e.clientX - svg.getBoundingClientRect().left; draw(); });
  svg.addEventListener('pointerleave', () => { hover = null; draw(); });
  new ResizeObserver(draw).observe(box);
  return { el, update(d) { data = d; draw(); } };
}

const clock = s => s < 60 ? `${Math.round(s)} s` : `${Math.floor(s / 60)}:${String(Math.round(s % 60)).padStart(2, '0')}${s < 3600 ? ' min' : ''}`;

// lineChart is over the seconds since a start, d.at. Negative values are gaps, and
// update(data, series) may bring other lines each time.
export function lineChart(title, { format, base = 10 }) {
  const svg = s('svg', { role: 'img', 'aria-label': title }), tip = h('div', { class: 'tip', hidden: true }), legend = h('div', { class: 'legend' }), box = h('div', { class: 'chart' }, svg, tip);
  const el = h('section', { class: 'panel' }, h('header', {}, h('h3', {}, title), h('span', { class: 'sp' }), legend), box);
  let data = [], series = [], hover = null;
  function draw() {
    const W = box.clientWidth - 20, H = 170, L = 76, R = 14, T = 8, B = 20;
    if (W <= 0) return;
    svg.setAttribute('viewBox', `0 0 ${W} ${H}`);
    svg.replaceChildren();
    tip.hidden = true;
    const end = Math.max(1, data.at(-1)?.at || 0), top = niceMax(Math.max(0, ...data.flatMap(d => series.map(q => d[q.key]))), base);
    const x = t => L + t / end * (W - L - R), y = v => T + (1 - Math.min(v, top) / top) * (H - T - B);
    for (let i = 0; i <= 4; i++) {
      svg.append(s('line', { x1: L, x2: W - R, y1: y(top * i / 4), y2: y(top * i / 4), stroke: 'var(--line-soft)' }));
      if (i % 2 === 0) svg.append(s('text', { x: L - 6, y: y(top * i / 4) + 4, 'text-anchor': 'end' }, format(top * i / 4)));
      svg.append(s('text', { x: x(end * i / 4), y: H - 5, 'text-anchor': i === 0 ? 'start' : i === 4 ? 'end' : 'middle' }, clock(end * i / 4)));
    }
    for (const q of series) {
      let path = '', pen = false;
      data.forEach((d, i) => {
        if (d[q.key] < 0) { pen = false; return; }
        const at = `${x(d.at).toFixed(1)} ${y(d[q.key]).toFixed(1)}`;
        path += `${pen ? 'L' : 'M'}${at}`;
        if (!pen && !(data[i + 1]?.[q.key] >= 0)) path += `L${at}`; // a dot, for a value alone
        pen = true;
      });
      svg.append(s('path', { d: path, fill: 'none', stroke: q.color, 'stroke-width': 2, 'stroke-linejoin': 'round', 'stroke-linecap': 'round' }));
    }
    if (hover === null || !data.length) return;
    const want = (hover - L) / (W - L - R) * end, d = data.reduce((a, b) => Math.abs(b.at - want) < Math.abs(a.at - want) ? b : a);
    svg.append(s('line', { x1: x(d.at), x2: x(d.at), y1: T, y2: H - B, stroke: 'var(--muted)' }));
    const some = series.filter(q => d[q.key] >= 0);
    for (const q of some) svg.append(s('circle', { cx: x(d.at), cy: y(d[q.key]), r: 4, fill: q.color, stroke: 'var(--panel)', 'stroke-width': 2 }));
    tip.replaceChildren(h('div', { class: 'muted' }, clock(d.at)), ...some.map(q => h('div', {}, h('i', { style: `background:${q.color}` }), `${q.name} `, h('b', { class: 'num' }, format(d[q.key])))),
      d.lost ? h('div', {}, `${d.lost} frames lost`) : '');
    tip.hidden = false;
    const left = x(d.at) + 22;
    tip.style.top = '14px';
    tip.style.left = (left + tip.offsetWidth > W ? x(d.at) - tip.offsetWidth - 2 : left) + 'px';
  }
  svg.addEventListener('pointermove', e => { hover = e.clientX - svg.getBoundingClientRect().left; draw(); });
  svg.addEventListener('pointerleave', () => { hover = null; draw(); });
  new ResizeObserver(draw).observe(box);
  return { el, update(d, l) {
    data = d; series = l;
    legend.replaceChildren(...l.length > 1 ? l.map(q => h('span', {}, h('i', { style: `background:${q.color}` }), q.name)) : []);
    draw();
  } };
}
