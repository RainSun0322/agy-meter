import { API_COST, WEIGHTED, apiCost, el, factor, fmt, none, pct, svg, table, unpriced, usd, weightedCost } from './ui.js';

// Whatever the bars are divided by keeps its colour, no matter what is filtered. The server tells
// those of the models. Everything else takes a free colour and keeps it in this browser until it
// clashes; beyond twelve they share grey.
const GREY = 13, ORDER = [1, 2, 3, 4, 5, 6, 12, 10, 11, 7, 9, 8];
function slots(u) {
  if (u.stack === 'model') return s => s.slot || GREY;
  const id = s => `${u.stack}:${s.key}`, all = u.series.map(id), used = new Set();
  let kept = {};
  try { kept = JSON.parse(localStorage.getItem('colours') || '{}'); } catch { /* private mode */ }
  const claim = (k, c) => c && !used.has(c) && used.add(c) && (kept[k] = c);
  for (const k of all.filter(k => !claim(k, kept[k]))) claim(k, ORDER.find(i => !used.has(i))) || delete kept[k];
  try { localStorage.setItem('colours', JSON.stringify(kept)); } catch { /* private mode */ }
  return s => kept[id(s)] || GREY;
}

// colourOf is what to paint with. One that somebody has chosen is made lighter or darker where it would
// hardly show on the page.
const colourOf = ({ slot, colour: c }) => c ? `light-dark(oklch(from ${c} min(l,.8) c h),oklch(from ${c} max(l,.5) c h))` : `var(--s${slot})`;

// usual is the colour that a model has unless another one was chosen.
export const usual = slot => getComputedStyle(document.documentElement).getPropertyValue(`--s${slot || GREY}`).trim();

// What bars stand for: their weighted cost, tokens or calls. Each says so in "kind".
const KINDS = ['cost', 'tokens', 'calls'];
const show = (v, kind) => kind === 'cost' ? usd(v) : fmt(v);

// bins sums up long periods by week or by month, so that the columns stay wide enough. A day or
// little more comes as hours, and less as quarters. It also returns how long a column is, and what the
// times are.
function bins(u, daily) {
  if (daily[0]?.hour) {
    const several = u.bar === 'hour' && daily[0].day !== daily.at(-1).day, date = d => d.day.slice(5).split('-').map(Number).join('/');
    return [daily.map(d => ({ ...d, name: several ? `${date(d)} ${d.hour}` : d.hour, tick: several && d.hour === '00:00' ? date(d) : d.hour })), u.bar === 'quarter' ? '每 15 分钟' : '每小时', '时间'];
  }
  const by = daily.length > 800 ? 'month' : daily.length > 120 ? 'week' : 'day', years = new Set(daily.map(d => d.day.slice(0, 4))).size > 1, out = [];
  for (const d of daily) {
    const [y, m, day] = d.day.split('-').map(Number), monday = new Date(Date.UTC(y, m - 1, day)).getUTCDay() === 1;
    if (!out.length || by === 'day' || by === 'week' && monday || by === 'month' && day === 1) {
      out.push({ name: (years ? `${y}/` : '') + (by === 'month' ? m : `${m}/${day}`), usd: 0, tokens: {}, calls: {}, cost: {} });
    }
    const b = out.at(-1);
    b.usd += d.usd;
    for (const k of KINDS) for (const [s, v] of Object.entries(d[k])) b[k][s] = (b[k][s] || 0) + v;
  }
  return [out, ...{ day: ['每日', '日期'], week: ['每周', '开始日期'], month: ['每月', '月份'] }[by]];
}

const add = parts => Object.values(parts).reduce((a, b) => a + b, 0);

// together makes one part of those that share grey. The tooltip still lists each of them.
function together(parts) {
  const rest = parts.filter(p => p.slot === GREY);
  return rest.length < 2 ? parts : [...parts.filter(p => p.slot !== GREY), { name: `其他（${rest.length}）`, colour: rest[0].colour, v: add(rest.map(p => p.v)) }];
}

// divided splits bars up in the order of the colours.
function divided(u, bars, kind) {
  const slot = slots(u), series = u.series.filter(s => bars.some(b => b[kind][s.key] > 0)).map(s => ({ ...s, slot: slot(s) }));
  series.sort((a, b) => a.slot - b.slot || a.name.localeCompare(b.name));
  return bars.map(b => ({ ...b, kind, total: add(b.tokens), weighted: add(b.cost), called: add(b.calls), sum: add(b[kind]),
    parts: series.map(s => ({ ...s, colour: colourOf(s), v: b[kind][s.key] || 0 })) }));
}

const key = colour => el('i', { class: 'key', style: `background:${colour}` });

// legend names the colours if there are several, and can say how much each of them is in all.
function legend(bars, sums) {
  const names = together(bars[0].parts.map((p, i) => ({ ...p, v: add(bars.map(b => b.parts[i].v)) })));
  return names.length > 1 && el('div', { class: 'legend sm' }, names.map(p => el('span', {}, key(p.colour), p.name, factor(p), sums && [' ', el('strong', {}, show(p.v, bars[0].kind))])));
}

const barsOf = u => u.rows.map(r => ({ ...r.column, row: r, name: r.name, factor: r.factor, unpriced: r.unpriced }));

// timeline has a column for each day or hour. The controls stand next to the legend.
export function timeline(u, kind, asTable, ...controls) {
  const [days, each, head] = bins(u, u.daily), bars = divided(u, days, kind);
  return [el('div', { class: 'keys' }, legend(bars) || el('span'), el('div', { class: 'opts sm mute' }, !['每日', '每小时'].includes(each) && el('span', {}, each), controls)),
    asTable ? times(bars, head) : bars[0].parts.length ? columns(bars) : none('没有数据')];
}

// times lists the days, the latest first, in about as much room as the columns take.
const times = (bars, head) => el('div', { class: 'times' }, sheet(bars.filter(b => !b.later).reverse(), head));

// comparison has a bar for each row. What more(row) returns is shown below it once it was opened, and
// name(row) can say more than its name.
export function comparison(u, kind, asTable, head, { name, isOpen, toggle, more }) {
  const bars = divided(u, barsOf(u), kind).sort((a, b) => b.sum - a.sum), all = add(bars.map(b => b.sum));
  if (asTable) return sheet(bars, head);
  const box = lanes(bars, u.by === u.stack, b => ({ name: name(b.row), share: all > 0 && !(kind === 'cost' && unpriced(b)) && pct(b.sum / all), open: isOpen(b.row), toggle: () => toggle(b.row), more: () => more(b.row) }));
  box.classList.add('folding');
  return box;
}

// ranking compares the rows by their cost.
export function ranking(u) {
  const bars = divided(u, barsOf(u), 'cost').sort((a, b) => b.sum - a.sum), alone = u.by === u.stack, box = lanes(bars, alone);
  box.classList.add('ranks');
  return [!alone && legend(bars), box];
}

// dailyOf shows the days or hours of one row, and what it is divided into.
export function dailyOf(u, row, kind) {
  const bars = divided(u, bins(u, row.daily)[0], kind);
  return bars[0].parts.length > 0 && [legend(bars, true), columns(bars, 130)];
}

const sheet = (bars, head) => table(bars, [
  [head, b => [b.name, factor(b)]], [WEIGHTED, weightedCost, 'num'], [API_COST, apiCost, 'num'], ['总 token', b => fmt(b.total), 'num'], ['调用', b => fmt(b.called), 'num'],
  ...bars[0].parts.map((s, i) => [[s.name, factor(s)], b => b.parts[i].v ? show(b.parts[i].v, b.kind) : '–', 'num']),
]);

// explain fills the tooltip of a bar.
function explain(tip, b, parts) {
  const more = [b.kind !== 'cost' && [WEIGHTED, weightedCost(b)], [API_COST, apiCost(b)], b.kind !== 'tokens' && ['总 token', fmt(b.total)], b.kind !== 'calls' && ['调用', fmt(b.called)]].filter(Boolean);
  tip.replaceChildren(el('div', {}, el('strong', {}, b.name), el('strong', {}, show(b.sum, b.kind))),
    ...parts.map(p => el('div', {}, el('span', { style: `--c:${p.colour}` }, p.name), el('strong', {}, show(p.v, b.kind)))),
    ...more.map(([name, v]) => el('div', { class: 'mute' }, name, el('strong', {}, v))));
  tip.hidden = false;
}

// lanes grow to the right, which leaves room for names of any length. If every one has a colour
// of its own, that comes before the name. Those that fold say with "about" how, and can be opened.
function lanes(bars, alone, about) {
  const most = Math.max(...bars.map(b => b.sum)), tip = el('div', { class: 'tip', hidden: true });
  const box = el('div', { class: 'lanes' }, bars.map(b => {
    const parts = b.parts.filter(p => p.v > 0), text = b.kind === 'cost' && unpriced(b) ? apiCost(b) : show(b.sum, b.kind), a = about?.(b);
    const stripe = el('div', { style: `width:calc((100% - var(--room))*${b.sum / most || 0})` }, together(parts).map(p => el('i', { style: `flex-grow:${p.v / b.sum * 100};--c:${p.colour}` })));
    const lane = el('div', { class: 'lane', ...!a && { role: 'img', tabindex: 0, 'aria-label': `${b.name} ${text}` } },
      el('span', {}, alone && key(parts[0]?.colour || `var(--s${GREY})`), a?.name || b.name, factor(b)),
      el('div', {}, stripe, a ? el('strong', {}, text) : el('span', {}, text), a?.share && el('span', { class: 'mute' }, a.share)),
      a && el('button', { type: 'button', class: 'fold', 'aria-expanded': String(a.open), 'aria-label': `${b.name} 明细` }));
    const at = x => {
      const r = lane.getBoundingClientRect(), h = tip.offsetHeight, up = r.bottom + h > innerHeight && r.top > h;
      tip.style.top = lane.offsetTop + (up ? -h : lane.offsetHeight) + 'px';
      tip.style.left = Math.max(0, Math.min(x, box.clientWidth - tip.offsetWidth)) + 'px';
    };
    const open = ev => { if (a && ev.pointerType === 'touch') return; explain(tip, b, alone ? [] : parts); at(stripe.parentElement.offsetLeft); }, hide = () => tip.hidden = true;
    lane.addEventListener('pointermove', ev => at(ev.clientX - box.getBoundingClientRect().left + 14));
    for (const [k, f] of [['pointerenter', open], !a && ['focus', open], ['pointerleave', hide], ['blur', hide]].filter(Boolean)) lane.addEventListener(k, f);
    if (a) lane.addEventListener('click', ev => { if (!ev.target.closest('.more, .pop, a') && !String(getSelection())) a.toggle(); });
    return [lane, a?.open && el('div', { class: 'below' }, a.more())];
  }), tip);
  return box;
}

const TOP = 8, BOTTOM = 22, LEFT = 44;

function tick(v, kind) {
  const short = v < 1e4 ? v.toLocaleString('en-US', { maximumFractionDigits: 4 }) : fmt(v).replace(/\.0+(?=[KMB])/, '').replace(/(\.\d)0(?=[KMB])/, '$1');
  return kind === 'cost' ? '$' + short : short;
}

function columns(bars, HEIGHT = 220) {
  const max = Math.max(...bars.map(b => b.sum)), size = 10 ** Math.floor(Math.log10(max / 3));
  const step = [1, 2, 2.5, 5, 10].map(x => x * size).find(x => max / x <= 4) || max, top = Math.ceil(max / step) * step;
  const y = v => TOP + (HEIGHT - TOP - BOTTOM) * (1 - v / top);
  const box = el('div', { class: 'plot', style: `--h:${HEIGHT}px` });

  function column(b, i, slotWidth, width, tip) {
    const bar = Math.min(24, Math.max(2, slotWidth * .62)), x = LEFT + slotWidth * i + (slotWidth - bar) / 2;
    const g = svg('g', { class: 'col', tabindex: 0, 'aria-label': `${b.name} ${show(b.sum, b.kind)}` },
      svg('rect', { class: 'hit', x: LEFT + slotWidth * i, y: TOP, width: slotWidth, height: HEIGHT - TOP - BOTTOM, rx: 4 }));
    const parts = b.parts.filter(p => p.v > 0), pieces = together(parts);
    let below = 0;
    pieces.forEach((p, n) => {
      const gap = n ? Math.max(0, Math.min(2, y(below) - y(below + p.v) - .5)) : 0, from = y(below) - gap;
      const h = Math.max(.5, from - y(below + p.v)), r = n === pieces.length - 1 ? Math.min(4, h, bar / 2) : 0, to = from - h;
      g.append(svg('path', { fill: p.colour, d: `M${x},${from}V${to + r}Q${x},${to} ${x + r},${to}H${x + bar - r}Q${x + bar},${to} ${x + bar},${to + r}V${from}Z` }));
      below += p.v;
    });
    const open = () => {
      explain(tip, b, [...parts].reverse());
      tip.style.top = Math.min(4, HEIGHT - tip.offsetHeight) + 'px'; // a long list grows upwards
      const right = x + bar + 8, w = tip.offsetWidth;
      tip.style.left = Math.max(0, right + w > width ? x - w - 8 : right) + 'px';
    };
    const hide = () => tip.hidden = true;
    for (const [k, f] of [['pointerenter', open], ['focus', open], ['pointerleave', hide], ['blur', hide]]) g.addEventListener(k, f);
    return [g, x + bar / 2];
  }

  let painted = 0;
  function paint() {
    const width = box.clientWidth;
    if (!width || width === painted) return;
    painted = width;
    const slotWidth = (width - LEFT) / bars.length, small = width < 480, hours = !!bars[0].hour, full = b => b.hour.endsWith(':00');
    const every = hours ? [1, 2, 3, 6, 12].find(n => bars.length / n <= (small ? 4.5 : 9)) : Math.ceil(bars.length / (small ? 5 : 8)); // days are counted from the last one
    const named = !hours ? i => (bars.length - 1 - i) % every === 0 : bars.every(full) ? i => parseInt(bars[i].hour) % every === 0 : i => bars.some(full) ? full(bars[i]) : !i;
    const g = svg('svg', { role: 'img', 'aria-label': '用量' }), tip = el('div', { class: 'tip', hidden: true });
    for (let v = 0; v <= top * 1.001; v += step) {
      g.append(svg('line', { x1: LEFT, x2: width, y1: y(v), y2: y(v), stroke: 'var(--bd)' }), svg('text', { x: LEFT - 6, y: y(v) + 4, 'text-anchor': 'end' }, tick(v, bars[0].kind)));
    }
    bars.forEach((b, i) => {
      const [col, middle] = column(b, i, slotWidth, width, tip);
      g.append(col);
      const text = b.tick || b.name, room = width - text.length * 3.2; // keeps the last date inside
      if (named(i)) g.append(svg('text', { x: Math.min(middle, room), y: HEIGHT - 6, 'text-anchor': 'middle' }, text));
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
