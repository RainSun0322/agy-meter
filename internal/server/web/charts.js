import { card, el, fmt, none, seg, svg, table, usd } from './ui.js';

// A model keeps its colour whatever is filtered. Models without a fixed one take a free
// colour and keep it in this browser until it clashes; beyond six they share grey.
const FIXED = {
  'gemini-4-helium': 1, 'gemini-helium': 1, 'gemini-4-neon': 2, 'gemini-4-carbon': 3,
  'claude-opus-5-5': 4, 'gemini-4-hydrogen': 5, 'claude-sonnet-5-5': 6,
};
export function slots(models) {
  let kept = {};
  try { kept = JSON.parse(localStorage.getItem('colours') || '{}'); } catch { /* private mode */ }
  const used = new Set(models.map(m => FIXED[m]));
  const claim = (m, c) => c && !used.has(c) && used.add(c) && (kept[m] = c);
  const open = models.filter(m => !FIXED[m]).sort().filter(m => !claim(m, kept[m]));
  for (const m of open) claim(m, [1, 2, 3, 4, 5, 6].find(i => !used.has(i))) || delete kept[m];
  try { localStorage.setItem('colours', JSON.stringify(kept)); } catch { /* private mode */ }
  return m => FIXED[m] || kept[m] || 7;
}

let asTable = false;

// bins sums up long periods by week or by month, so that the columns stay wide enough.
function bins(daily) {
  const by = daily.length > 800 ? 'month' : daily.length > 120 ? 'week' : 'day', years = new Set(daily.map(d => d.day.slice(0, 4))).size > 1, out = [];
  for (const d of daily) {
    const [y, m, day] = d.day.split('-').map(Number), monday = new Date(Date.UTC(y, m - 1, day)).getUTCDay() === 1;
    if (!out.length || by === 'day' || by === 'week' && monday || by === 'month' && day === 1) {
      out.push({ name: (years ? `${y}/` : '') + (by === 'month' ? m : `${m}/${day}`), usd: 0, tokens: {} });
    }
    const b = out.at(-1);
    b.usd += d.usd;
    for (const [k, v] of Object.entries(d.tokens)) b.tokens[k] = (b.tokens[k] || 0) + v;
  }
  return [{ day: '每日 token', week: '每周 token', month: '每月 token' }[by], out];
}

// view shows days as columns, each divided by model in the order of the colours, or as a
// table, whichever was chosen last.
function view(u, daily) {
  const slot = slots(Object.keys(u.models)), [title, list] = bins(daily), used = new Set(daily.flatMap(d => Object.keys(d.tokens)));
  const order = [...used].sort((a, b) => slot(a) - slot(b) || a.localeCompare(b));
  const series = order.map(m => ({ name: u.models[m], colour: `var(--s${slot(m)})` }));
  const days = list.map(d => {
    const by = order.map(m => d.tokens[m] || 0);
    return { name: d.name, usd: d.usd, by, sum: by.reduce((a, b) => a + b, 0) };
  });
  const box = el('div', { class: 'view' });
  box.fill = () => box.replaceChildren(...asTable ? [sheet(days, series, title)] : [
    series.length > 1 && el('div', { class: 'legend sm' }, series.map(s => el('span', {}, el('i', { class: 'key', style: `background:${s.colour}` }), s.name))),
    plot(days, series)].filter(Boolean));
  if (series.length) box.fill();
  return [title, series.length > 0 && box];
}

export function daily(u) {
  const [title, box] = view(u, u.daily);
  if (!box) return card(title, null, none('没有用量'));
  return card(title, seg([[false, '图表'], [true, '表格']], asTable, v => {
    asTable = v;
    document.querySelectorAll('.view').forEach(x => x.fill());
  }, '显示方式'), box);
}

// dailyOf shows the same for one row of the usage.
export const dailyOf = (u, row) => view(u, row.daily)[1];

const sheet = (days, series, title) => table([...days].reverse(), [
  [title.startsWith('每月') ? '月份' : title.startsWith('每周') ? '开始日期' : '日期', d => d.name], ['成本', d => usd(d.usd), 'num'], ['合计', d => fmt(d.sum), 'num'],
  ...series.map((s, i) => [s.name, d => d.by[i] ? fmt(d.by[i]) : '–', 'num']),
]);

const HEIGHT = 220, TOP = 8, BOTTOM = 22, LEFT = 44;

function plot(days, series) {
  const max = Math.max(1, ...days.map(d => d.sum)), size = 10 ** Math.floor(Math.log10(max / 3));
  const step = [1, 2, 2.5, 5, 10].map(x => x * size).find(x => max / x <= 4) || max, top = Math.ceil(max / step) * step;
  const y = v => TOP + (HEIGHT - TOP - BOTTOM) * (1 - v / top);
  const tick = v => v ? fmt(v).replace(/\.0+(?=[KMB])/, '').replace(/(\.\d)0(?=[KMB])/, '$1') : '0';
  const box = el('div', { class: 'plot' });

  function column(d, i, slotWidth, width, tip) {
    const bar = Math.min(24, Math.max(2, slotWidth * .62)), x = LEFT + slotWidth * i + (slotWidth - bar) / 2;
    const g = svg('g', { class: 'col', tabindex: 0, 'aria-label': `${d.name} ${fmt(d.sum)}` },
      svg('rect', { class: 'hit', x: LEFT + slotWidth * i, y: TOP, width: slotWidth, height: HEIGHT - TOP - BOTTOM, rx: 4 }));
    const parts = series.map((s, j) => ({ ...s, v: d.by[j] })).filter(p => p.v > 0);
    let below = 0;
    parts.forEach((p, n) => {
      const gap = n ? Math.max(0, Math.min(2, y(below) - y(below + p.v) - .5)) : 0, from = y(below) - gap;
      const h = Math.max(.5, from - y(below + p.v)), r = n === parts.length - 1 ? Math.min(4, h, bar / 2) : 0, to = from - h;
      g.append(svg('path', { fill: p.colour, d: `M${x},${from}V${to + r}Q${x},${to} ${x + r},${to}H${x + bar - r}Q${x + bar},${to} ${x + bar},${to + r}V${from}Z` }));
      below += p.v;
    });
    const show = () => {
      tip.replaceChildren(el('div', {}, el('strong', {}, d.name), el('strong', {}, fmt(d.sum))),
        ...[...parts].reverse().map(p => el('div', {}, el('span', { style: `--c:${p.colour}` }, p.name), el('strong', {}, fmt(p.v)))),
        el('div', { class: 'mute' }, '成本', el('strong', {}, usd(d.usd))));
      tip.hidden = false;
      tip.style.top = Math.min(4, HEIGHT - tip.offsetHeight) + 'px'; // a long list grows upwards
      const right = x + bar + 8, w = tip.offsetWidth;
      tip.style.left = Math.max(0, right + w > width ? x - w - 8 : right) + 'px';
    };
    const hide = () => tip.hidden = true;
    for (const [k, f] of [['pointerenter', show], ['focus', show], ['pointerleave', hide], ['blur', hide]]) g.addEventListener(k, f);
    return [g, x + bar / 2];
  }

  let painted = 0;
  function paint() {
    const width = box.clientWidth;
    if (!width || width === painted) return;
    painted = width;
    const slotWidth = (width - LEFT) / days.length, every = Math.ceil(days.length / (width < 480 ? 5 : 8));
    const g = svg('svg', { role: 'img', 'aria-label': 'token 用量' }), tip = el('div', { class: 'tip', hidden: true });
    for (let v = 0; v <= top * 1.001; v += step) {
      g.append(svg('line', { x1: LEFT, x2: width, y1: y(v), y2: y(v), stroke: 'var(--bd)' }), svg('text', { x: LEFT - 6, y: y(v) + 4, 'text-anchor': 'end' }, tick(v)));
    }
    days.forEach((d, i) => {
      const [col, middle] = column(d, i, slotWidth, width, tip);
      g.append(col);
      const room = width - d.name.length * 3.2; // keeps the last date inside
      if ((days.length - 1 - i) % every === 0) g.append(svg('text', { x: Math.min(middle, room), y: HEIGHT - 6, 'text-anchor': 'middle' }, d.name));
    });
    box.replaceChildren(g, tip);
  }
  new ResizeObserver(paint).observe(box);
  box.paint = paint;
  return box;
}

// paint draws the charts below an element that has just appeared. Otherwise they would come
// a moment later than the rest.
export const paint = parent => parent.querySelectorAll('.plot').forEach(box => box.paint());
