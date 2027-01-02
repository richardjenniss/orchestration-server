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

// niceStep is a round distance between the lines of an axis.
function niceStep(v) {
  if (v <= 0) return 1;
  const unit = Math.pow(10, Math.floor(Math.log10(v)));
  for (const m of [1, 2, 5, 10]) if (v <= m * unit * 1.0001) return m * unit;
  return 10 * unit;
}

// timeChart shows one value over any length of time: a line for the average, a light band from the lowest to the
// highest value, and gray areas for the times on battery. Points are {t, min, avg, max}. zero begins the axis at 0, or by itself when
// it is left out, and full ends it at 100. join is for values that people enter now and then: a dot for each, and no gaps.
export function timeChart(title, { format, zero, full, join }) {
  const svg = s('svg', { role: 'img', 'aria-label': title }), tip = h('div', { class: 'tip', hidden: true }), box = h('div', { class: 'chart' }, svg, tip), note = h('span', { class: 'muted' });
  const el = h('section', { class: 'panel' }, h('header', {}, h('h3', {}, title), h('span', { class: 'sp' }), note), box);
  let data = [], from = 0, to = 1, bands = [], lines = [], hover = null;
  function draw() {
    const W = box.clientWidth - 20, H = 170, L = 76, R = 14, T = 8, B = 20;
    if (W <= 0) return;
    svg.setAttribute('viewBox', `0 0 ${W} ${H}`);
    svg.replaceChildren();
    tip.hidden = true;
    if (!data.length) { svg.append(s('text', { x: W / 2, y: H / 2, 'text-anchor': 'middle' }, 'Nothing was measured in this time.')); return; }
    let lo = Math.min(...data.map(d => d.min), ...lines), hi = Math.max(...data.map(d => d.max), ...lines);
    if (full) { lo = 0; hi = 100; } else if (zero ?? (lo >= 0 && lo < hi * .7)) lo = Math.min(lo, 0);
    const step = niceStep((hi - lo) / 4);
    lo = Math.floor(lo / step) * step; hi = Math.ceil(hi / step) * step;
    if (hi === lo) { lo -= step; hi += step; }
    const x = t => L + (Math.min(Math.max(t, from), to) - from) / (to - from) * (W - L - R), y = v => T + (hi - v) / (hi - lo) * (H - T - B);
    for (const b of bands) if (b[1] > from && b[0] < to) svg.append(s('rect', { x: x(b[0]), y: T, width: Math.max(2, x(b[1]) - x(b[0])), height: H - T - B, fill: 'var(--muted)', 'fill-opacity': .22 }));
    for (let v = lo; v <= hi + step / 2; v += step) {
      svg.append(s('line', { x1: L, x2: W - R, y1: y(v), y2: y(v), stroke: 'var(--line-soft)' }));
      svg.append(s('text', { x: L - 6, y: y(v) + 4, 'text-anchor': 'end' }, format(Math.round(v * 1e6) / 1e6)));
    }
    const day = to - from > 36 * 3600e3, at = t => new Date(t).toLocaleString([], day ? { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' } : { hour: '2-digit', minute: '2-digit', ...(to - from < 600e3 ? { second: '2-digit' } : {}) });
    const n = W < 520 ? 2 : 4;
    for (let i = 0; i <= n; i++) { const t = from + (to - from) * i / n; svg.append(s('text', { x: x(t), y: H - 5, 'text-anchor': i === 0 ? 'start' : i === n ? 'end' : 'middle' }, at(t))); }
    for (const v of lines) svg.append(s('line', { x1: L, x2: W - R, y1: y(v), y2: y(v), stroke: 'var(--bad)', 'stroke-width': 1, 'stroke-dasharray': '5 4' }));
    // Where nothing was measured for a while the line has a gap.
    const steps = data.slice(1).map((d, i) => d.t - data[i].t).sort((a, b) => a - b), gap = Math.max(3 * (steps[steps.length >> 1] || 0), 601e3);
    for (let i = 0; i < data.length;) {
      let j = i + 1;
      while (j < data.length && (join || data[j].t - data[j - 1].t <= gap)) j++;
      const part = data.slice(i, j), p = (k, l) => l.map(d => `${x(d.t).toFixed(1)} ${y(d[k]).toFixed(1)}`);
      svg.append(s('path', { d: `M${p('max', part).join('L')}L${p('min', part.slice().reverse()).join('L')}Z`, fill: 'var(--s1)', 'fill-opacity': .22 }));
      const line = p('avg', part);
      svg.append(s('path', { d: `M${line.join('L')}${part.length === 1 ? 'L' + line[0] : ''}`, fill: 'none', stroke: 'var(--s1)', 'stroke-width': 2, 'stroke-linejoin': 'round', 'stroke-linecap': 'round' }));
      if (join) for (const d of part) svg.append(s('circle', { cx: x(d.t), cy: y(d.avg), r: 3, fill: 'var(--s1)' }));
      i = j;
    }
    if (hover === null) return;
    const want = from + (hover - L) / (W - L - R) * (to - from), d = data.reduce((a, b) => Math.abs(b.t - want) < Math.abs(a.t - want) ? b : a);
    svg.append(s('line', { x1: x(d.t), x2: x(d.t), y1: T, y2: H - B, stroke: 'var(--muted)' }), s('circle', { cx: x(d.t), cy: y(d.avg), r: 4, fill: 'var(--s1)', stroke: 'var(--panel)', 'stroke-width': 2 }));
    tip.replaceChildren(h('div', { class: 'muted' }, new Date(d.t).toLocaleString()), h('div', {}, h('b', { class: 'num' }, format(d.avg))), d.max > d.min ? h('div', { class: 'num' }, `${format(d.min)} to ${format(d.max)}`) : '');
    tip.hidden = false;
    const left = x(d.t) + 22;
    tip.style.top = '14px';
    tip.style.left = (left + tip.offsetWidth > W ? x(d.t) - tip.offsetWidth - 2 : left) + 'px';
  }
  svg.addEventListener('pointermove', e => { hover = e.clientX - svg.getBoundingClientRect().left; draw(); });
  svg.addEventListener('pointerleave', () => { hover = null; draw(); });
  new ResizeObserver(draw).observe(box);
  return { el, update(points, a, b, { battery = [], limits = [] } = {}) {
    data = points; from = a; to = b; bands = battery; lines = limits;
    note.textContent = data.length ? `Lowest ${format(Math.min(...data.map(d => d.min)))}, highest ${format(Math.max(...data.map(d => d.max)))}` : '';
    draw();
  } };
}
