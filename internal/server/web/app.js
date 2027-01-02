import {
  $, API_COST, WEIGHTED, ago, apiCost, ask, button, card, closeDetails, code, copyable, date, details, detailsOpen, el, factor,
  fmt, level, link, meter, none, now, pct, seg, select, show, span, sub, swap, table, toast, total, unpriced, usd, weightedCost,
} from './ui.js';
import { comparison, dailyOf, paint, ranking, timeline, usual } from './charts.js';

const FAMILY = { gemini: 'Gemini', '3p': 'Claude/GPT' };
const WINDOW = { '5h': '5 小时', daily: '每日', weekly: '每周' };
const PLANS = { '': '未设置', free: '免费', pro: 'AI Pro', ultra5: 'AI Ultra 5x', ultra20: 'AI Ultra 20x', custom: '自定义' };
const DIMS = { model: '模型', account: '账号', pool: '额度池', device: '设备', app: '应用', user: '用户', group: '分组' };
const bucketName = (b, gap = ' ') => (FAMILY[b.family] || b.family) + gap + (WINDOW[b.window] || b.window);

/* ---------- state ---------- */
// "as" is what a sub-user is told about themselves, while an administrator looks through their
// eyes. "only" is the filter in the header: a group like g3, or a user like u5. get applies
// both, so it is only for the pages that show the filter. Without days, usage is shown from the
// first of the "hours" of the date "from" to the second one of "to"; with "cycle", like 5h, it is
// that of the running quota windows of this length instead, or of those that were as many before
// them as "back" says. "family" tells whether only those for Gemini or for Claude and GPT count;
// empty means both, and null leaves that to the server. "seen" is the usage shown last. "pick" has
// what the usage page is narrowed to, by dimension, and "picking" tells whether everything that can be
// chosen there shows. The page compares the rows of the dimension "by", with bars that stand for "what"
// and are divided by "stack", where null leaves that to the server, too. With "table" it lists the
// numbers instead. "open" has the rows with more below them, as [dimension, key]. "unfolded" has the
// devices whose trouble is shown in full.
const S = { me: null, as: null, only: '', days: 7, cycle: '', back: 0, family: null, from: '', to: '', hours: [0, 24], seen: {}, by: 'model', stack: null, what: 'cost', table: false, pick: {}, picking: false, open: [], unfolded: new Set(), user: 0, code: null, os: 'unix', auto: true };
try { S.auto = localStorage.getItem('auto') !== 'off'; } catch { /* private mode */ }
const self = () => S.as || S.me, can = () => self().can;
const admin = () => !S.as && S.me.user.admin;
const groupName = id => S.me.groups.find(g => g.id === id)?.name;
const lookAs = as => Object.assign(S, { as, only: '', family: null, pick: {}, open: [] });

// Every answer names the release of the panel it belongs to.
let release = null, outdated = false;

async function api(method, path, body, headers = { 'Content-Type': 'application/json' }) {
  let r;
  try {
    r = await fetch(path, { method, headers: body ? headers : {}, body: body instanceof Blob ? body : body && JSON.stringify(body) });
  } catch { throw new Error('无法连接服务端'); }
  const from = r.headers.get('X-Panel');
  outdated ||= !!(release && from && from !== release);
  release ||= from;
  const j = await r.json().catch(() => ({}));
  if (!r.ok) throw Object.assign(new Error(j.error || (r.status === 413 ? '文件太大，请分几段导出' : `请求失败（${r.status}）`)), { status: r.status });
  return j;
}
function get(path, query = {}) {
  const q = new URLSearchParams(query);
  if (S.as) q.set('as', S.as.user.id);
  if (S.only) q.set(S.only[0] === 'g' ? 'group' : 'user', S.only.slice(1));
  return api('GET', `${path}?${q}`);
}

// run makes a change and redraws, which also puts a control back when the change failed.
async function run(change, done = '已保存') {
  try { await change(); toast(done); } catch (e) { toast(e.message); }
  await draw();
}
const act = (change, done) => ev => { ev.currentTarget.disabled = true; return run(change, done); };
async function edit(title, fields, save, options) {
  if (await ask(title, fields, { ...options, save })) { toast('已保存'); await draw(); }
}
async function confirmed(title, text, ok, save) {
  if (await ask(title, [], { text, ok, danger: true, save })) await draw();
}
const settings = values => api('PUT', '/api/admin/settings', values);

/* ---------- period ---------- */
// The bar above the numbers is made once and stays in the page while they are replaced.
const bar = el('div', { class: 'bar' });
const DAYS = [[1, '今天'], [7, '7 天'], [30, '30 天'], [90, '90 天'], [0, '自定义']];
const CYCLES = [['5h', '当前 5h 周期'], ['weekly', '当前 7d 周期'], ['past', '历史 7d 周期']];
const period = select([['日期', DAYS], ['额度周期', CYCLES]], S.days, k => {
  if (CYCLES.some(([c]) => c === k)) {
    Object.assign(S, k === 'past' ? { cycle: 'weekly', back: 1 } : { cycle: k, back: 0 });
    return redraw();
  }
  if (k === '0' && (S.days || S.cycle)) { // goes on from what was there
    [S.from, S.to] = [from.value, to.value] = [S.seen.from, S.seen.to];
    S.hours = [...S.seen.hours || [0, 24]];
  }
  Object.assign(S, { days: +k, cycle: '', back: 0 });
  draw();
}, '时间范围'), [ofDays, ofCycles] = period.children;
const move = (text, label, to) => el('button', { type: 'button', 'aria-label': label, title: label, onclick: () => {
  if (S.seen.families?.length > 1) S.family = S.seen.family; // the same one as before
  S.back = S.seen[to];
  redraw();
} }, text);
const older = move('‹', '上一个周期', 'older'), newer = move('›', '下一个周期', 'newer'), which = el('span'), weeks = el('div', { class: 'seg' }, older, which, newer);
const from = dateInput('from', '开始日期'), to = dateInput('to', '结束日期');
const hour = (i, label) => select(Array.from({ length: 24 }, (_, h) => [h + i, `${String(h + i).padStart(2, '0')}:00`]), S.hours[i], v => { S.hours[i] = +v; draw(); }, label);
const since = hour(0, '开始时间'), until = hour(1, '结束时间'), dates = el('div', { class: 'dates' }, el('span', {}, from, since), '至', el('span', {}, to, until));

// redraw is for whenever something else is shown than before. Unless only one family was asked for,
// the server decides about them again.
function redraw() {
  S.family ||= null;
  draw();
}

// Every digit of a year that is being typed makes a complete date: 0002, 0020, 0202, 2026.
function dateInput(key, label) {
  let wait = 0, typed = 0;
  const set = () => {
    clearTimeout(wait);
    if (input.value === S[key] || input.value < '2020') return;
    S[key] = input.value;
    draw();
  };
  const input = el('input', {
    type: 'date', 'aria-label': label, onkeydown: () => typed = Date.now(),
    onchange: () => { clearTimeout(wait); wait = setTimeout(set, Date.now() - typed < 300 ? 700 : 0); },
    onblur: () => { set(); input.value = S[key]; },
  });
  return input;
}

// counted names the quota windows that were summed up, as every pool has its own, and whose usage
// belongs to none that is known. Those of the past stand between the buttons that go back and forth.
function counted({ cycles = [], outside = [], from = '', to = '', today = '', back, older: more }) {
  if (!S.cycle) return null;
  const time = (c, t) => t ? (c.about ? '约 ' : '') + t : '–', [c] = cycles, n = cycles.length;
  const day = d => d.slice(d.slice(0, 4) === today.slice(0, 4) ? 5 : 0).split('-').map(Number).join('/');
  const name = n === 1 ? time(c, c.to ? `${c.from} – ${c.to}` : `${c.from} 起`) : S.back ? `${day(from)} – ${day(to)} · ${n} 个周期` : `${n} 个周期`;
  const list = n > 0 && details(name, () => table(cycles, [
    ['额度池', c => c.pool], ['', c => FAMILY[c.family] || c.family], ['开始', c => time(c, c.from)], ['重置', c => time(c, c.to)],
  ]));
  older.disabled = !more;
  if (back === S.back) which.replaceChildren(list || '没有更早的周期'); // else it is about to change
  return [S.back ? weeks : list, without(outside, '账号')];
}

// without says what a sum leaves out: accounts, or models that nobody knows a price for.
function without(names, what) {
  if (!names?.length) return null;
  const text = `不含 ${names.length > 1 ? `${names.length} 个${what}` : names[0]}`, title = names.join('、');
  return what === '模型' && admin() ? el('a', { href: '#/settings', title }, text) : el('span', { class: 'mute', title }, text);
}

function controls() {
  if (!self().cycles) S.cycle = ''; // no longer allowed
  swap(period, [ofDays, self().cycles && ofCycles].filter(Boolean));
  period.value = S.cycle ? S.back ? 'past' : S.cycle : S.days;
  from.max = to.max = S.seen.today || '';
  [since.value, until.value] = S.hours;
  swap(bar, [period, !S.days && !S.cycle && dates, counted(S.seen), filters()].flat(2).filter(Boolean));
  return bar;
}

// chosen is the own period, whose ends may be entered in any order.
function chosen() {
  const [first, last] = [S.from, S.to].sort(), [a, b] = S.hours, wrong = first === last && a >= b;
  return [['from', `${first}T${wrong ? Math.min(a, b) : a}`], ['to', `${last}T${wrong ? Math.max(a, b + (a === b)) : b}`]];
}

async function getUsage(by, stack, pick = {}) {
  if (!self().cycles) S.cycle = '';
  const { back } = S;
  const u = await get('/api/usage', [['by', by], ['stack', stack], ...S.cycle ? [['cycle', S.cycle], ['back', back], ['family', S.family ?? 'auto']] : S.days ? [['days', S.days]] : chosen(),
    ...S.open.filter(([dim]) => dim === by).map(([, key]) => ['open', key]), ...Object.entries(pick).map(([dim, x]) => [dim, x.key])]);
  if (S.cycle && S.back === back) S.back = u.back ?? back; // there may be nothing in the place that was asked for
  return S.seen = u;
}

/* ---------- overview ---------- */
const tile = (label, value, ...more) => el('div', { class: 'tile' }, el('div', { class: 'sm mute' }, label), el('div', { class: 'value' }, value), more);
const state = (text, colour) => el('span', { class: 'state', style: `--c:${colour}` }, text);
const warning = v => { const l = level(v); return l && state(l[1], l[2]); };

function reset(g) {
  if (g.assumed) return '已重置';
  return g.reset_at ? [span(g.reset_at - now()), el('span', { class: 'long' }, '后重置')] : '未开始';
}

// mine is how much of a window the viewer has used, and how much they may.
function mine(p, g, limits = []) {
  const id = self().user.id, own = (p.people || []).filter(m => m.user === id);
  if (!own.length || !(g.capacity_usd > 0)) return null;
  const l = limits.find(l => l.pool === p.id && l.user === id && l.bucket === g.bucket);
  return el('div', { class: l?.over ? 'sm err' : 'sm' }, dotted(`我已用 ${l ? usedOf(l) : pct(usedBy(own, g) / g.capacity_usd)}`, l && `上限 ${l.limit}%`));
}

// remaining has a row for each pool, or larger figures if there is just one. Accounts that share a
// quota are one pool. One that only seems to belong to another is left out until an administrator
// has decided, because the same quota would be there twice.
function remaining(v) {
  const pools = v.pools.filter(p => !p.same_as), buckets = bucketsOf(pools), to = el('a', { href: '#/quota', class: 'sm' }, '查看');
  if (!buckets.length) return card('剩余额度', null, none('没有数据'));
  if (pools.length === 1) {
    return card(['剩余额度', unit(updated(pools[0]))], to, el('div', { class: 'tiles' }, pools[0].gauges.map(g =>
      tile(bucketName(g), [pct(g.remaining), warning(g.remaining)], meter(g.remaining, bucketName(g)), sub(reset(g)), mine(pools[0], g, v.limits)))));
  }
  const owners = p => (p.people || []).some(m => m.user === self().user.id) ? [] : new Set((p.people || []).map(m => m.owner));
  const row = (name, about, cell) => el('tr', {}, el('th', { scope: 'row' }, el('strong', {}, name), sub(dotted(...about))), buckets.map(b => el('td', {}, cell(b) || '–')));
  return card('剩余额度', to, el('table', { class: 'quota brief', style: `--n:${buckets.length}` },
    el('thead', {}, el('tr', {}, el('th'), buckets.map(b => el('th', { scope: 'col' }, bucketName(b, '\n'))))),
    pools.map(p => el('tbody', {}, row(p.name, [admin() && !p.plan && link('设置套餐', () => editPool(p)), ...owners(p), updated(p)], b => {
      const g = p.gauges.find(g => g.bucket === b.bucket);
      return g && gaugeCell(g);
    }))),
    v.counted > 1 && el('tbody', { class: 'sum' }, row('合计', [v.counted < pools.length && `${v.counted} / ${pools.length} 个额度池`], b => {
      const t = v.totals.find(t => t.bucket === b.bucket);
      return t && el('strong', {}, pct(t.have / t.units));
    }))));
}

// spent has a card for each pool with what was used of it in the running week. If nothing is known
// about the weeks, it is a single one with the last seven days. Sums are divided by family, as each
// has a quota of its own. The usage page can only be narrowed to pools of which the viewer may know
// all accounts.
function spent(u, pools = []) {
  const title = [u.cycle ? '当前 7d 周期用量' : '7 天用量', unit(WEIGHTED), u.outside.length > 0 && unit(without(u.outside, '账号'))];
  const to = (by, pick = {}) => el('a', { href: '#/usage', class: 'sm', onclick: () => Object.assign(S, { by, stack: null, cycle: u.cycle || '', back: 0, family: null, days: 7, pick }) }, '查看');
  const families = [...new Set([...bucketsOf(pools).filter(weekly).map(b => b.family), ...Object.keys(u.families)])].sort((a, b) => place(FAMILY, a) - place(FAMILY, b));
  const sum = x => [el('strong', {}, usd(x.weighted)), ' ', el('span', { class: 'mute' }, `${fmt(total(x))} token`)];
  const sums = p => {
    // Nobody knows whose the rest is, so it is not there while only some of the users are shown. Of
    // two pools that seem to have the same quota, one has it.
    const rest = !S.only && pools.find(x => x.id === p?.id && !x.same_as)?.gauges.filter(weekly) || [];
    const used = f => p.families[f] && [sum(p.families[f]), ' ', without(p.families[f].without, '模型')];
    const other = f => { const g = rest.find(g => g.family === f); return g && others(g) > 0 && el('strong', {}, usd(others(g))); };
    const lines = [p?.rows.length > 0 && ['合计', used], beyond(rest) && [theirs(), other]].filter(Boolean);
    if (!lines.length) return none('没有用量');
    return [p.rows.length > 0 && ranking(p), el('div', { class: 'totals' }, table(lines, [['', ([name]) => el('strong', {}, name)], ...families.map(f => [FAMILY[f] || f, ([, of]) => of(f) || '–'])]))];
  };
  if (u.pools.length < 2) return card(title, to(u.pools[0]?.by || 'model'), sums(u.pools[0]));
  const pick = ({ id, name }) => pools.find(p => p.id === id)?.people?.every(m => !m.key.startsWith('u')) ? { pool: { key: String(id), name } } : {};
  return [el('div', { class: 'bar' }, el('h2', {}, title), el('div', { class: 'end opts' }, families.filter(f => u.families[f]).map(f => el('span', {}, FAMILY[f] || f, ' ', sum(u.families[f]))))),
    u.pools.map(p => card(p.name, to(p.by, pick(p)), sums(p)))];
}

async function overview() {
  const p = can(), [v, u] = await Promise.all([p.quota && get('/api/pools'), p.usage && get('/api/spending')]);
  if (self().deploy && !S.only && v && !v.pools.length && !u?.total?.calls) {
    return card(null, null, el('div', { class: 'empty' }, none('没有数据'), adding()));
  }
  return [v && remaining(v), u && spent(u, v?.pools)];
}

/* ---------- usage ---------- */
// again shows what is known in another way.
function again(change) {
  change();
  keepFocus(() => document.querySelector('.usage')?.replaceWith(inAll(S.seen)));
  paint($('main'));
}

// inAll is the card with everything: the sums, which choose what the bars stand for, how that
// went on day by day, and who or what it was.
function inAll(u) {
  const t = u.total, dims = dimsOf(self()), head = DIMS[u.by];
  const metric = (what, name, value, ...more) => el('div', { class: 'metric' }, el('button', { type: 'button', 'aria-pressed': String(S.what === what), onclick: () => again(() => S.what = what) },
    el('span', {}, name), el('b', {}, value)), more.length > 0 && el('div', { class: 'sm mute' }, more));
  const parts = [['输入', t.input], ['缓存读取', t.cache_read], ['缓存写入', t.cache_write], ['输出', t.output]].map(([name, n]) => el('span', {}, `${name} ${fmt(n)}`));
  const metrics = el('div', { class: 'metrics' }, metric('cost', WEIGHTED, usd(t.weighted), dotted(el('span', {}, `${API_COST} ${usd(t.usd)}`), without(u.unpriced, '模型'))),
    metric('tokens', '总 token', fmt(total(t)), dotted(...parts)), metric('calls', '调用', fmt(t.calls)));
  if (!t.calls) return el('section', { class: 'card usage' }, metrics, none('没有用量'));
  const save = where => button('导出 CSV', () => csv(S.seen), `link sm ${where}`); // there is no room for it next to the tabs of a phone
  const form = [[false, '图表'], [true, '表格']].map(([table, name]) => el('button', { type: 'button', class: 'link', 'aria-pressed': String(S.table === table), onclick: () => again(() => S.table = table) }, name));
  return el('section', { class: 'card usage' }, metrics,
    timeline(u, S.what, S.table, dims.length > 1 && select(dims.map(([k, name]) => [k, `按${name}叠加`]), u.stack, k => { S.stack = k; draw(); }, '叠加'), el('span', { class: 'pair', role: 'group', 'aria-label': '显示方式' }, form)),
    el('div', { class: 'tabs', role: 'group', 'aria-label': '统计维度' }, dims.map(([k, name]) => el('button', { type: 'button', 'aria-pressed': String(k === u.by), onclick: () => {
      Object.assign(S, { by: k, stack: S.stack === k ? null : S.stack }); // bars of one colour each would say less
      draw();
    } }, name)), save('end')),
    comparison(u, S.what, S.table, head, { isOpen: r => isOpen(u, r), toggle: r => toggle(u, r), name: r => nameOf(u, r), more: r => [facts(r), r.daily ? dailyOf(u, r, S.what) : null] }), save('last'));
}

const figure = (name, key) => [name, r => r[key] ? fmt(r[key]) : '–', 'num'];
const figures = rows => [figure('输入', 'input'), figure('缓存读取', 'cache_read'), rows.some(r => r.cache_write) && figure('缓存写入', 'cache_write'), // few models have any
  figure('输出', 'output'), figure('调用', 'calls'), [API_COST, apiCost, 'num'], [WEIGHTED, weightedCost, 'num']];
const ID = name => ['ID', x => [el('code', {}, x.key), x.name && x.name !== name && sub(x.name)]];

// toggle shows more about a row or hides it. The server only sends the days of those that are open.
const isOpen = (u, r) => S.open.some(([dim, key]) => dim === u.by && key === r.key);
function toggle(u, r) {
  if (!isOpen(u, r)) return S.open.push([u.by, r.key]) && draw(true);
  again(() => S.open = S.open.filter(([dim, key]) => dim !== u.by || key !== r.key));
}

// nameOf leads to what a row is made of: the ids of a model, or who used it where.
function nameOf(u, r) {
  if (!r.parts) return r.name;
  const parts = u.by === 'model' ? [ID(r.name)]
    : [['用户', 'user'], ['账号', 'account'], ['设备', 'device'], ['应用', 'app']].filter(([, k]) => r.parts.some(p => p[k])).map(([name, k]) => [name, p => p[k]]);
  return details(r.name, () => table(r.parts, [...parts, ...figures(r.parts)]));
}

const facts = r => el('div', { class: 'facts sm' }, [['cost', WEIGHTED, weightedCost(r)], ['', API_COST, apiCost(r)], ['tokens', '总 token', fmt(total(r))], ['calls', '调用', fmt(r.calls)],
  ['', '输入', fmt(r.input)], ['', '缓存读取', fmt(r.cache_read)], r.cache_write > 0 && ['', '缓存写入', fmt(r.cache_write)], ['', '输出', fmt(r.output)]]
  .filter(x => x && x[0] !== S.what).map(([, name, value]) => el('span', { class: 'mute' }, name, ' ', el('strong', {}, value))));

function csv(u) {
  const byModel = u.by === 'model';
  const head = [DIMS[u.by], '调用', '输入', '缓存读取', '缓存写入', '输出', '其中思考', `${API_COST}（美元）`, byModel && '额度倍数', `${WEIGHTED}（美元）`, byModel && 'ID'];
  const rows = u.rows.map(r => [r.name, r.calls, r.input, r.cache_read, r.cache_write, r.output, r.thinking, r.usd.toFixed(4),
    byModel && r.factor, r.weighted.toFixed(4), byModel && (r.parts || [r]).map(p => p.key).join(' ')]);
  const quote = v => { // a leading = + - @ would be run as a formula
    const risky = /^[=+\-@]/.test(v);
    return risky || /[",\n]/.test(v) ? `"${risky ? "'" : ''}${v.replaceAll('"', '""')}"` : v;
  };
  const text = '﻿' + [head, ...rows].map(r => r.filter(x => x !== false).map(x => quote(String(x))).join(',')).join('\r\n');
  const time = (d, h, whole) => h === whole ? d : `${d}T${String(h).padStart(2, '0')}`, [first, last] = [time(u.from, u.hours[0], 0), time(u.to, u.hours[1], 24)];
  const a = el('a', { href: URL.createObjectURL(new Blob([text], { type: 'text/csv' })), download: `agy-meter-${u.by}-${first}-${last}.csv` });
  a.click();
  setTimeout(() => URL.revokeObjectURL(a.href), 1000);
}

const dimsOf = ({ dims, users, groups = [] }) => Object.entries(DIMS).filter(([k]) =>
  dims.includes(k) && (k !== 'user' || users.length > 1) && (k !== 'group' || groups.length > 1));

// The filters stay in the page, like the bar they are in. What the others leave nothing of
// cannot be chosen. Pools are only worth a filter if accounts share them. While they are folded, the
// bar says what was chosen.
const FILTERS = ['account', 'pool', 'device', 'app', 'model'], picks = el('div', { class: 'picks' });
const picker = Object.fromEntries(FILTERS.map(dim => [dim, select([], '', (key, ev) => {
  if (key) S.pick[dim] = { key, name: ev.target.selectedOptions[0].textContent }; else delete S.pick[dim];
  redraw();
}, DIMS[dim])]));
const families = select([['', '全部模型组'], ...Object.entries(FAMILY)], '', k => { S.family = k; draw(); }, '模型组');
const unpick = link('清除', () => { S.pick = {}; redraw(); }), picking = button('筛选', () => { S.picking = !S.picking; controls(); }, 'end');
const chip = (what, name, drop) => el('span', { class: 'chip' }, `${what} ${name}`, el('button', { type: 'button', 'aria-label': `取消筛选${what} ${name}`, onclick: drop }, '✕'));

function filters() {
  const { dims } = self(), offered = S.seen.choices || {}, family = S.cycle && S.seen.families?.length > 1 ? S.seen.family : null;
  for (const dim of FILTERS) if (!dims.includes(dim)) delete S.pick[dim];
  const shown = FILTERS.filter(dim => {
    const box = picker[dim], now = S.pick[dim], list = dims.includes(dim) && offered[dim] || [];
    const options = [{ key: '', name: `全部${DIMS[dim]}` }, ...list, ...now && !list.some(x => x.key === now.key) ? [now] : []];
    const text = JSON.stringify([options, now]);
    if (box.text !== text) box.replaceChildren(...options.map(x => el('option', { value: x.key, disabled: x.empty && x.key !== now?.key }, x.name)));
    box.text = text;
    box.value = now?.key || '';
    box.classList.toggle('on', !!now);
    return now || list.length > 1 && (dim !== 'pool' || list.length < offered.account.length);
  });
  families.value = family || '';
  families.classList.toggle('on', !!family);
  const some = Object.keys(S.pick).length > 0, all = [...shown.map(dim => picker[dim]), family !== null && families, some && unpick].filter(Boolean);
  swap(picks, all);
  picking.setAttribute('aria-expanded', String(S.picking));
  const chosen = [...Object.entries(S.pick).map(([dim, x]) => chip(DIMS[dim], x.name, () => { delete S.pick[dim]; redraw(); })), family && chip('模型组', FAMILY[family], () => { S.family = ''; draw(); })];
  return [!S.picking && chosen, all.length > 0 && picking, S.picking && all.length > 0 && picks];
}

async function usage() {
  const dims = dimsOf(self()).map(([k]) => k);
  if (!dims.includes(S.by)) S.by = 'model';
  if (!dims.includes(S.stack)) S.stack = null;
  filters(); // drops those that are no longer allowed
  const u = await getUsage(S.by, S.stack ?? 'auto', S.pick);
  return [controls(), inAll(u)];
}

/* ---------- quota ---------- */
const place = (names, x) => Object.keys(names).indexOf(x) + 1 || 99;
const inOrder = (a, b) => place(FAMILY, a.family) - place(FAMILY, b.family) || place(WINDOW, a.window) - place(WINDOW, b.window) || a.bucket.localeCompare(b.bucket);

const bucketsOf = pools => [...new Map(pools.flatMap(p => p.gauges).map(g => [g.bucket, g])).values()].sort(inOrder);
const latest = p => p.gauges.reduce((a, g) => g.at > (a?.at || 0) ? g : a, null);
const updated = p => latest(p) && `${ago(latest(p).at)}更新`;
const usedBy = (people, g, what = 'usd') => (g.members || []).filter(m => people.some(x => x.key === m.key)).reduce((a, m) => a + (m[what] || 0), 0);
const gaugeCell = g => [el('div', { class: 'left' }, el('strong', {}, pct(g.remaining)), warning(g.remaining)), meter(g.remaining, bucketName(g)), sub(reset(g))];

// beyond reports whether some windows were used by somebody who is not shown. Readings are not precise
// enough to tell very little from nothing. For sub-users it includes what they may not see.
const others = g => g.other_all_usd ?? g.other_usd; // in all of the window, also before Google has reset the quota in between
const beyond = gauges => gauges.some(g => others(g) > g.capacity_usd * .005);
const theirs = () => admin() ? '未统计' : '其他';
const dotted = (...parts) => parts.filter(Boolean).flatMap((x, i) => i ? [' · ', x] : [x]);

// What somebody used of the week. It takes more digits to see that they have just exceeded their
// limit.
function usedOf(l) {
  let digits = 1;
  while (l.over && digits < 5 && +(l.used * 100).toFixed(digits) <= l.limit) digits++;
  return `${+(l.used * 100).toFixed(digits)}%`;
}
const ofLimit = l => `${usedOf(l)} / ${l.limit}%`;

// One block of rows per pool: what is left of each window, then who used how much of it. If Google has
// reset the quota in between, that is since then, with all of the window below.
function poolRows(p, buckets, limits) {
  const at = b => p.gauges.find(g => g.bucket === b.bucket);
  const cells = make => buckets.map(b => el('td', { 'data-label': bucketName(b, '\n') }, at(b) ? make(at(b)) : '–'));
  const people = p.people || [];
  const part = (g, x, l) => {
    if (!x && !l) return '–';
    const text = !(g.capacity_usd > 0) ? l && `上限 ${l.limit}%` : l ? ofLimit(l) : pct(x / g.capacity_usd);
    return [usd(x), ' ', text && el('span', { class: l?.over ? 'err' : 'mute' }, text), l?.over && [' ', state('超出', 'var(--des)')]];
  };
  const share = (g, x, all, user) => [part(g, x, limits.find(l => l.user === user && l.bucket === g.bucket)),
    g.refilled_at > 0 && all > 0 && el('div', { class: 'mute' }, el('span', {}, '全周期'), ' ', part(g, all))];
  const of = user => people.filter(m => m.user === user), size = m => p.gauges.reduce((a, g) => a + usedBy([m], g, g.refilled_at ? 'all_usd' : 'usd'), 0);
  const several = new Set(people.map(m => m.owner)).size > 1; // whose accounts these are is only told to administrators
  const rows = people.sort((a, b) => size(b) - size(a) || (b.last || 0) - (a.last || 0)).filter(m => p.shared || m.last || limits.length).map(m => [
    [m.name, (several || m.last) && el('span', { class: 'who' }, dotted(several && el('span', {}, m.owner), m.last && el('span', { title: date(m.last) }, `${ago(m.last)}调用`)))],
    g => share(g, usedBy([m], g), usedBy([m], g, 'all_usd'), of(m.user).length === 1 && m.user)]);
  for (const l of new Map(limits.map(l => [l.user, l])).values()) { // a limit is for all accounts of somebody
    if (of(l.user).length > 1) rows.push([`${l.name} 合计`, g => share(g, usedBy(of(l.user), g), usedBy(of(l.user), g, 'all_usd'), l.user)]);
  }
  if (people.length && beyond(p.gauges)) rows.push([theirs(), g => share(g, g.other_usd, g.other_all_usd)]);
  const plan = p.plan === 'custom' ? `自定义 ${p.units}x` : p.plan && PLANS[p.plan];
  return el('tbody', {},
    el('tr', {}, el('th', { scope: 'row' }, el('strong', {}, p.name),
      el('div', { class: 'sm mute' }, plan, admin() && [plan && ' · ', link(plan ? '编辑' : '设置套餐', () => editPool(p)), people.length > 0 && p.gauges.some(weekly) && [' · ', link('上限', () => editLimits(p, limits))]]),
      !people.length && p.accounts?.length > 1 && sub(p.accounts.map(a => a.name).join('、')),
      latest(p) && sub(dotted(updated(p), latest(p).device))),
    cells(g => [gaugeCell(g), g.refilled_at > 0 && el('div', { class: 'sm mute', title: date(g.refilled_at) }, `${ago(g.refilled_at)}官方重置`)])),
    rows.map(([name, cell]) => el('tr', { class: 'part sm' }, el('th', { scope: 'row' }, name), cells(cell))));
}

function editPool(p) {
  edit('额度池', [
    { name: 'name', label: '名称', value: p.name },
    { name: 'plan', label: '套餐', type: 'select', value: p.plan, options: Object.entries(PLANS) },
    { name: 'units', label: 'AI Pro 的倍数', type: 'number', value: p.units || 1 },
  ], v => api('PUT', `/api/admin/pools/${p.id}`, v), { change: (value, field) => field('units').hidden = value('plan') !== 'custom' });
}

// A limit has no effect while nobody can say what the quota is worth.
const weekly = b => b.window === 'weekly';
function editLimits(p, limits) {
  const leave = then => () => { $('dialog').close(); then(); };
  const missing = g => p.plan ? link(g.units > 0 ? '设置基准' : '设置倍数', leave(() => { location.hash = '#/settings'; })) : link('设置套餐', leave(() => editPool(p)));
  edit(`${p.name} · 周额度上限`, [{
    name: 'limits', label: '每人最多占用（%）', type: 'grid', rows: [...new Map(p.people.map(m => [m.user, m.owner]))],
    columns: p.gauges.filter(weekly).map(g => [g.bucket, FAMILY[g.family] || g.family, !(g.capacity_usd > 0) && missing(g)]),
    value: (user, bucket) => limits.find(l => l.user === user && l.bucket === bucket)?.limit,
  }], v => api('PUT', `/api/admin/pools/${p.id}`, v));
}

async function quota() {
  const v = await get('/api/pools'), pool = id => v.pools.find(p => p.id === id)?.name;
  if (!v.pools.length) return [card('额度', null, none('没有数据'))];
  const buckets = bucketsOf(v.pools);
  const put = (id, body) => () => api('PUT', `/api/admin/pools/${id}`, body);
  const notice = (text, ...buttons) => el('div', { class: 'card notice' }, el('span', {}, text), el('div', { class: 'acts' }, buttons));
  return [
    v.pools.filter(p => p.same_as).map(p => notice(`${p.name} 和 ${pool(p.same_as)} 共用额度？`,
      el('button', { class: 'btn primary', onclick: act(put(p.id, { into: p.same_as }), '已合并') }, '共用'),
      el('button', { class: 'btn', onclick: act(put(p.id, { apart: p.same_as })) }, '不共用'))),
    card(null, null, el('table', { class: 'quota', style: `--n:${buckets.length}` },
      el('thead', {}, el('tr', {}, el('th'), buckets.map(b => el('th', { scope: 'col' }, bucketName(b))))), v.pools.map(p => poolRows(p, buckets, (v.limits || []).filter(l => l.pool === p.id))))),
  ];
}

/* ---------- banner ---------- */
// It asks administrators about accounts whose readings do not go with their pool, and about pools that
// may have been reset when others were. It also names every limit that is exceeded. Once closed, a limit
// stays away until there is another one, or the same is exceeded again: in a new week, or after it was not
// in the meantime, for example because Google has reset the quota.
let alerts = [], odd = [], resets = [], closed = {}, asking = 0;
try { closed = JSON.parse(localStorage.getItem('closed') || '{}'); } catch { /* private mode */ }
const idOf = a => `${self().user.id}|${a.pool}|${a.user}|${a.bucket}`, week = 7 * 86400 - 600; // from one start to the next
const standing = () => alerts.filter(a => {
  const [from, refilled = 0] = [closed[idOf(a)]].flat();
  return !(Math.abs(a.from - from) < week) || refilled !== (a.refilled_at || 0);
});
function keep(entries) {
  closed = Object.fromEntries(entries);
  try { localStorage.setItem('closed', JSON.stringify(closed)); } catch { /* private mode */ }
}
const hush = button('关闭', () => {
  keep([...Object.entries(closed), ...standing().map(a => [idOf(a), [a.from, a.refilled_at || 0]])]);
  banner();
}, 'small');

// steps is what was left before and after, with as many digits as it takes to see the difference.
function steps({ before, after }) {
  const write = (x, digits) => `${+(x * 100).toFixed(digits)}%`;
  let digits = 1;
  while (digits < 5 && write(before, digits) === write(after, digits)) digits++;
  return [write(before, digits), '→', write(after, digits)];
}

function banner() {
  const ids = alerts.map(idOf), over = ([id]) => ids.includes(id) || !id.startsWith(`${self().user.id}|`), list = standing();
  if (!Object.entries(closed).every(over)) keep(Object.entries(closed).filter(over));
  const answer = (a, name, body, done) => el('button', { class: 'btn small', onclick: act(() => api('PUT', `/api/admin/accounts/${a.id}`, body), done) }, name);
  const question = a => el('li', {}, el('span', {}, `${a.name} 与「${a.pool_name}」的额度不一致，移出额度池？`),
    el('span', { class: 'acts' }, answer(a, '移出', { pool: 0 }, '已移出'), answer(a, '仍共用', { shares: true })));
  const settle = (q, reset, name) => el('button', { class: 'btn small', onclick: act(() => api('PUT', '/api/admin/resets', { pool: q.pool, at: q.at, families: q.windows.map(x => x.family), reset })) }, name);
  const change = (x, i, { length }) => x.before && [length > 1 && FAMILY[x.family], ...steps(x)].filter(Boolean).join(' ');
  const overlooked = q => el('li', {}, el('span', {}, '官方', el('span', { title: date(q.at) }, ago(q.at).replace(/^\d/, ' $&')),
    `重置了「${q.seen[0]}」${q.seen.length > 1 ? `等 ${q.seen.length} 个额度池` : ''}的 ${q.windows.map(x => FAMILY[x.family] || x.family).join('、')} 额度，「${q.name}」也重置了吗？`),
    el('span', { class: 'mute' }, dotted(...q.windows.map(change))), el('span', { class: 'acts' }, settle(q, true, '已重置'), settle(q, false, '没有')));
  const limit = a => el('li', {}, state('超出周额度上限', 'var(--des)'), admin() && el('strong', {}, a.name),
    el('span', {}, a.pool_name), el('span', {}, bucketName(a)), el('strong', {}, ofLimit(a)), a.reset_at > 0 && el('span', { class: 'mute' }, reset(a)));
  $('alerts').hidden = !list.length && !odd.length && !resets.length;
  $('alerts').classList.toggle('ask', !list.length);
  swap($('alerts'), [el('ul', { class: 'low' }, odd.map(question), resets.map(overlooked), list.map(limit)), list.length > 0 && hush].filter(Boolean));
}
async function warn() {
  const mine = ++asking, questions = path => admin() ? api('GET', path) : [];
  const all = await Promise.all([api('GET', '/api/alerts' + (S.as ? `?as=${S.as.user.id}` : '')), questions('/api/admin/odd'), questions('/api/admin/resets')]);
  if (mine !== asking || !S.me) return;
  [alerts, odd, resets] = all;
  banner();
}

/* ---------- devices and accounts ---------- */
const system = d => `${{ windows: 'Windows', darwin: 'macOS', linux: 'Linux' }[d.os] || d.os} ${d.arch === 'amd64' ? 'x64' : d.arch}`;

function status(d) {
  if (!d.active) return state(d.imported_at > d.seen_at ? `${ago(d.imported_at)}导入` : '已停用', 'var(--mfg)');
  if (d.online) return state('在线', 'var(--ok)');
  return state(d.seen_at ? `离线 ${ago(d.seen_at)}` : '未上报', 'var(--mfg)');
}

// trouble says what is wrong with a device, one thing per line. What is long is cut until
// somebody wants to read it.
function trouble(d) {
  const box = el('div', { class: 'sm err wrap' }), lines = d.problem.split('\n'), long = lines.length > 1 || lines[0].length > 60;
  const fill = () => {
    const open = S.unfolded.has(d.id);
    box.replaceChildren(...open || !long ? lines.map(x => el('div', {}, x)) : [`${lines[0].slice(0, 60)}… `], ...long ? [link(open ? '收起' : '展开', () => {
      if (!S.unfolded.delete(d.id)) S.unfolded.add(d.id);
      fill();
      box.querySelector('button').focus();
    })] : []);
  };
  fill();
  return box;
}

// usageOf leads to the usage page, narrowed to one account or device.
const usageOf = (dim, x) => x.usage && link('用量', () => {
  S.pick = { [dim]: { key: String(x.id), name: x.name } };
  S.by = 'model';
  location.hash = '#/usage';
});
const actions = (list, dim, name, change) => (admin() || list.some(x => x.usage)) &&
  ['', x => [usageOf(dim, x), admin() && link(name, () => change(x))], 'num'];

async function devices() {
  const p = can(), [ds, as, files] = await Promise.all([p.devices && get('/api/devices'), p.accounts && get('/api/accounts'), admin() && api('GET', '/api/admin/imports')]);
  const size = {}, acts = [admin() && button('导入用量', importUsage), adding()].filter(Boolean);
  for (const a of as || []) size[a.pool] = (size[a.pool] || 0) + 1;
  return [
    (ds || acts.length > 0) && card('设备', acts.length > 0 && el('div', { class: 'acts' }, acts), ds && (ds.length ? table(ds, [
      ['名称', d => [d.name, sub(system(d))]],
      ['状态', d => [status(d), d.pending > 0 && sub(`待上报 ${d.pending}`), d.problem && trouble(d)]],
      p.accounts && ['账号', d => [d.account || '–', unknown(d)]],
      admin() && S.me.groups.length > 1 && ['分组', d => groupName(d.group), 'mute'],
      ds.some(d => d.owner) && ['用户', d => d.owner, 'mute'],
      ['版本', d => d.outdated && d.active ? [d.version, el('div', { class: 'sm' }, link('更新', () => update(d)))] : d.version, 'mute'],
      actions(ds, 'device', '管理', editDevice),
    ]) : none('没有设备'))),
    as && card('账号', null, as.length ? table(as, [
      ['名称', a => [a.name, a.alias && sub(a.email)]],
      ['套餐', a => a.plan || '–', 'mute'],
      ['额度池', a => size[a.pool] > 1 || a.pool_name !== a.name ? a.pool_name : '–', 'mute'],
      p.devices && ['设备', a => (a.devices || []).join('、') || '–', 'mute wrap'],
      as.some(a => a.owner) && ['用户', a => a.owner, 'mute'],
      actions(as, 'account', '编辑', editAccount),
    ]) : none('没有账号')),
    files?.length > 0 && card('导入记录', null, imported(files.slice(0, 10)), files.length > 10 && el('details', {}, el('summary', {}, `更早的（${files.length - 10}）`), imported(files.slice(10)))),
  ];
}

function unknown(d) {
  if (!(d.unknown_tokens > 0)) return null;
  const text = `${fmt(d.unknown_tokens)} token 未识别`;
  return el('div', { class: 'sm mute' }, d.accounts?.length ? link(text, () => ask('未识别账号的用量', [
    { name: 'unknown', label: '归给', type: 'select', options: d.accounts.map(a => [a.id, a.name]) },
  ], { text: `${d.name}：${fmt(d.unknown_tokens)} token。归给账号后不能撤销。`, ok: '归给此账号', save: v => api('PUT', `/api/admin/devices/${d.id}`, { unknown: +v.unknown }) })
    .then(v => v && draw())) : text);
}

const between = x => `${date(x.from)} – ${date(x.to)}`;
const imported = files => table(files, [
  ['导入时间', x => date(x.at)], ['设备', x => x.device], S.me.users.length > 1 && ['用户', x => x.user, 'mute'], ['用量时间', between, 'mute'],
  ['调用', x => fmt(x.calls), 'num'], ['token', x => fmt(x.tokens), 'num'],
  ['', x => x.undone_at ? el('span', { class: 'mute' }, '已撤销') : link('撤销', () => confirmed('撤销导入', `「${x.device}」的 ${fmt(x.calls)} 次调用将从统计中移除。`, '撤销', () => api('DELETE', `/api/admin/imports/${x.id}`))), 'num'],
]);

// importUsage takes files of the offline program, one after another.
function importUsage() {
  const input = el('input', { type: 'file', accept: '.jsonl,.json,.txt', multiple: true, onchange: async () => {
    const failed = [];
    for (const file of input.files) {
      try { if (!await importFile(file)) break; } catch (e) { failed.push(`${file.name}：${e.message}`); }
    }
    if (failed.length) show('没有导入', el('div', { class: 'err' }, failed.map(text => el('p', {}, text))));
    await draw();
  } });
  input.click();
}

// importFile shows what is in a file before it counts. Whose usage it is, and which accounts it goes to,
// can be changed. It returns whether to go on with the next one.
async function importFile(file) {
  const [body, headers] = window.CompressionStream ? [await new Response(file.stream().pipeThrough(new CompressionStream('gzip'))).blob(), { 'Content-Encoding': 'gzip' }] : [file, {}];
  const send = query => api('POST', `/api/admin/imports?${new URLSearchParams(query)}`, body, headers);
  const first = await send([['dry', 1]]), d = $('dialog');
  return new Promise(resolve => {
    const done = v => { d.close(); resolve(v); };
    const row = (name, ...value) => el('div', { class: 'row' }, el('span', { class: 'mute' }, name), el('span', {}, value));
    const field = (name, note, input) => el('label', {}, el('span', { class: 'lbl' }, name, note && el('span', { class: 'unit' }, note)), input);
    const fill = x => {
      const err = el('p', { class: 'err', role: 'alert' }), old = x.owner > 0 && !x.fresh.calls, again = x.calls - x.fresh.calls, go = el('button', { class: 'btn primary', disabled: !x.fresh.calls }, '导入');
      const look = async owner => {
        go.disabled = true;
        try { fill(await send([['dry', 1], ['owner', owner]])); } catch (e) { err.textContent = e.message; }
      };
      const to = x.accounts.map(a => [a, select([[0, a.key ? '新账号' : '未知账号'], ...x.known.map(k => [k.id, k.name])], a.to)]);
      const form = el('form', { onsubmit: async ev => {
        ev.preventDefault();
        go.disabled = true;
        try {
          const { fresh } = await send([['owner', x.owner], ...to.map(([a, box]) => ['to', `${a.key}:${box.value}`])]);
          toast(`已导入 ${fmt(fresh.calls)} 次调用`);
          done(true);
        } catch (e) { err.textContent = e.message; go.disabled = false; }
      } }, el('div', {}, row('时间', between(x)), row('导出', dotted(date(x.made_at), system(x))),
        row('用量', old ? '没有新的用量' : x.owner ? dotted(`${fmt(x.fresh.calls)} 次调用`, `${fmt(total(x.fresh))} token`, usd(x.fresh.weighted)) : `${fmt(x.calls)} 次调用`,
          x.owner > 0 && again > 0 && sub(`${fmt(again)} 次已经统计过`)),
        (x.problem || x.others) && row('提示', el('span', { class: 'err' }, [...x.others ? [`这个文件已经导入给${x.others.join('、')}`] : [], ...x.problem ? x.problem.split('\n') : []].map(line => el('div', {}, line))))),
      field('用户', null, select([...x.owner ? [] : [['', '请选择']], ...x.users.map(u => [u.id, u.name])], x.owner || '', look)),
      x.owner > 0 && to.map(([a, box]) => field(a.email || '未知账号', `${fmt(a.calls)} 次调用`, box)),
      err, el('div', { class: 'acts' }, button(old ? '跳过' : '取消', () => done(old)), go));
      d.oncancel = () => resolve(false);
      d.replaceChildren(el('h2', {}, `导入 ${x.device}`), form);
      if (!d.open) d.showModal();
    };
    fill(first);
  });
}

const UPDATE = { windows: '& "$HOME\\.agy-meter\\bin\\agy-meter.exe" update', other: '~/.agy-meter/bin/agy-meter update' };
const update = d => show(`更新 ${d.name}`, el('div', {}, copyable(UPDATE[d.os] || UPDATE.other)));

// The offline program is no command, but a file for each system.
const OFFLINE = { Windows: [['x64', 'windows-amd64.exe'], ['ARM64', 'windows-arm64.exe']], macOS: [['Apple 芯片', 'darwin-arm64'], ['Intel', 'darwin-amd64']], Linux: [['x64', 'linux-amd64'], ['ARM64', 'linux-arm64']] };

function commands() {
  const c = S.code, box = el('div');
  const fill = () => {
    const tabs = seg([['unix', 'Linux / macOS'], ['windows', 'Windows'], ['offline', '离线版']], S.os, os => { S.os = os; fill(); }, '系统');
    if (S.os === 'offline') {
      return box.replaceChildren(tabs, el('div', { class: 'files' }, Object.entries(OFFLINE).map(([name, files]) =>
        el('div', { class: 'row' }, el('span', { class: 'mute' }, name), el('span', { class: 'opts' }, files.map(([arch, file]) => el('a', { href: c.offline + file }, arch)))))));
    }
    const [text, copy] = copyable(c[S.os]);
    box.replaceChildren(tabs, text, el('div', { class: 'opts' }, copy, el('span', { class: 'sm mute' }, `${date(c.expires_at)} 前有效`),
      c.limit >= 0 && el('span', { class: c.devices < c.limit ? 'sm mute' : 'sm err' }, `已用 ${c.devices} / ${c.limit} 台`)));
  };
  fill();
  return box;
}

// adding is the button for everybody who may connect devices of their own. A preview only shows that it
// is there, as the command would be for the administrator.
const adding = () => self().deploy && el('button', { type: 'button', class: 'btn primary', disabled: !!S.as, onclick: addDevice }, '添加设备');

async function addDevice() {
  try { S.code = await api('POST', '/api/deploy'); } catch (e) { return toast(e.message); }
  show('添加设备', commands(), () => { S.code = null; draw(); });
}

function editDevice(d) {
  const path = `/api/admin/devices/${d.id}`;
  edit(d.name, [
    { name: 'name', label: '名称', value: d.name },
    { name: 'group', label: '分组', type: 'select', value: d.own_group ? d.group : 0, options: [[0, `跟随用户 ${d.owner}`], ...S.me.groups.map(g => [g.id, g.name])] },
    d.accounts?.length > 0 && !d.unknown_tokens && {
      name: 'unknown', label: '未识别账号的用量归给', type: 'select', value: d.unknown_to || 0, options: [[0, '不指定'], ...d.accounts.map(a => [a.id, a.name])],
    },
  ], v => {
    const changed = v.unknown !== undefined && +v.unknown !== (d.unknown_to || 0);
    return api('PUT', path, { name: v.name, group: +v.group, ...changed && { unknown: +v.unknown } });
  }, {
    extra: d.active
      ? { text: '停用', kind: 'danger-text', run: () => confirmed('停用设备', `「${d.name}」将停止上报。`, '停用', () => api('DELETE', path)) }
      : { text: '删除数据', kind: 'danger-text', run: () => confirmed('删除数据', `「${d.name}」的全部统计将被永久删除。`, '删除', () => api('DELETE', path + '?data=1')) },
  });
}

async function editAccount(a) {
  const v = await api('GET', '/api/pools').catch(() => ({ pools: [] }));
  edit(a.email, [
    { name: 'alias', label: '别名', value: a.alias, placeholder: a.email },
    { name: 'pool', label: '额度池', type: 'select', value: a.pool, options: [...v.pools.map(p => [p.id, p.name]), [0, '独立额度']] },
  ], x => api('PUT', `/api/admin/accounts/${a.id}`, { alias: x.alias, ...+x.pool !== a.pool && { pool: +x.pool } }));
}

/* ---------- sub-users ---------- */
const RIGHTS = { usage: '用量', quota: '额度', accounts: '账号', devices: '设备' };
const EVERYTHING = { usage: true, quota: true, accounts: true, devices: true };
const PRESETS = {
  '只看自己': { own: EVERYTHING },
  '看家庭组': { own: EVERYTHING, family: { usage: true, quota: true } },
  '看整个分组': { own: EVERYTHING, group: EVERYTHING },
  '只看额度': { own: { quota: true }, group: { quota: true } },
  '仅上报': {},
};

// One line for each part of the data, with the rights in it. What is allowed for all of the
// data is allowed for each part.
function scopes(u, save) {
  const s = u.scopes, groups = s.groups || {}, others = S.me.groups.filter(g => g.id !== u.group);
  const rows = [['own', '自己的设备'], ['family', '所在家庭组'], ['group', `所属分组：${groupName(u.group)}`], ...others.map(g => [g.id, `分组：${g.name}`]), ['all', '全部']];
  const has = k => s[k] || groups[k] || {};
  const box = ([k, name], right) => {
    const implied = k !== 'all' && s.all[right];
    return el('input', {
      type: 'checkbox', checked: has(k)[right] || implied, disabled: implied, 'aria-label': `${name} ${RIGHTS[right]}`, onchange: ev => {
        const now = { ...has(k), [right]: ev.target.checked };
        save({ scopes: typeof k === 'number' ? { ...s, groups: { ...groups, [k]: now } } : { ...s, [k]: now } });
      },
    });
  };
  return el('div', { class: 'rights' }, table(rows, [['', r => r[1]], ...Object.entries(RIGHTS).map(([right, name]) => [name, r => box(r, right), 'tick'])]));
}

async function users() {
  const us = (await api('GET', '/api/admin/users')).filter(u => !u.admin), u = us.find(x => x.id === S.user) || us[0];
  const pick = id => { S.user = id; S.code = null; draw(); };
  return [el('div', { class: 'split' },
    el('div', {}, us.length > 0 && el('div', { class: 'list' }, us.map(x => el('button', { type: 'button', 'aria-current': String(x === u), onclick: () => pick(x.id) },
      x.username, sub([groupName(x.group), `${x.devices} 台设备`, !x.active && '已停用'].filter(Boolean).join(' · '))))),
    el('div', { class: 'acts' }, button('新建子用户', addUser), button('分组', editGroups))),
    u ? userForm(u) : card(null, null, none('没有子用户')))];
}

function userForm(u) {
  const path = `/api/admin/users/${u.id}`, save = body => run(() => api('PUT', path, body));
  const check = (key, name) => el('label', { class: 'opt' }, el('input', { type: 'checkbox', checked: u[key], onchange: () => save({ [key]: !u[key] }) }), name);
  const group = (name, ...kids) => el('fieldset', {}, el('legend', {}, name), kids);
  const preview = async () => {
    try { lookAs(await api('GET', `/api/me?as=${u.id}`)); } catch (e) { return toast(e.message); }
    location.hash = '#/';
    draw();
  };
  const password = async () => {
    try { show(`${u.username} 的登录链接`, el('div', {}, copyable((await api('POST', path + '/link')).url), sub('72 小时内有效，仅可使用一次')), draw); } catch (e) { toast(e.message); }
  };
  const login = u.last_login_at ? `${ago(u.last_login_at)}登录` : u.has_password ? '未登录过' : '未设置密码';
  return el('section', { class: 'card form' },
    el('header', {}, el('h2', {}, u.username), el('span', { class: 'sm mute' }, login), button('预览', preview, 'end')),
    group('分组', select(S.me.groups.map(g => [g.id, g.name]), u.group, v => save({ group: +v }), '分组')),
    group('数据范围', scopes(u, save), el('div', { class: 'opts more-opts' }, Object.entries(PRESETS).map(([name, v]) => button(name, () => save({ scopes: v }), 'small')))),
    group('部署', el('div', { class: 'opts' }, check('can_deploy', '允许部署'), u.can_deploy && [
      el('label', { class: 'opt' }, '设备上限', el('input', { type: 'number', min: 0, max: 1000, value: u.device_limit, onchange: ev => save({ device_limit: +ev.target.value }) })),
      el('span', { class: 'mute' }, `已用 ${u.devices}`)]),
    u.can_deploy && (S.code?.for === u.id ? commands() : button('生成部署命令', async () => {
      try { S.code = { ...await api('POST', path + '/deploy'), for: u.id }; } catch (e) { toast(e.message); }
      draw();
    }))),
    group('账号', el('div', { class: 'acts' }, button(u.has_password ? '重设密码' : '生成登录链接', password), button(u.active ? '停用' : '启用', () => save({ active: !u.active })),
      button('删除', () => confirmed('删除子用户', `「${u.username}」及其全部设备和统计将被永久删除。`, '删除', () => api('DELETE', path)), 'danger-text'))));
}

async function addUser() {
  await edit('新建子用户', [
    { name: 'username', label: '用户名', required: true },
    { name: 'group', label: '分组', type: 'select', value: S.me.groups.at(-1).id, options: S.me.groups.map(g => [g.id, g.name]) },
  ], async v => { S.user = (await api('POST', '/api/admin/users', { username: v.username, group: +v.group })).id; S.code = null; }, { ok: '创建' });
}

function editGroups() {
  const reload = async () => { S.me = await api('GET', '/api/me'); S.only = ''; };
  const change = g => edit(g ? g.name : '新建分组', [{ name: 'name', label: '名称', value: g?.name, required: true }], async v => {
    await api(g ? 'PUT' : 'POST', '/api/admin/groups' + (g ? `/${g.id}` : ''), v);
    await reload();
  }, g && { extra: { text: '删除', kind: 'danger-text', run: () => run(async () => { await api('DELETE', `/api/admin/groups/${g.id}`); await reload(); }, '已删除') } });
  show('分组', el('div', { class: 'list' }, S.me.groups.map(g => el('button', { type: 'button', onclick: () => change(g) }, g.name)), button('新建分组', () => change())));
}

/* ---------- webhooks ---------- */
const KINDS = {
  json: ['通用 JSON', 'https://'],
  telegram: ['Telegram', 'https://api.telegram.org/bot<令牌>/sendMessage?chat_id=<会话>'],
  bark: ['Bark', 'https://api.day.app/<key>'],
  ntfy: ['ntfy', 'https://ntfy.sh/<主题>'],
  feishu: ['飞书', 'https://open.feishu.cn/open-apis/bot/v2/hook/…'],
  dingtalk: ['钉钉', 'https://oapi.dingtalk.com/robot/send?access_token=…'],
  wecom: ['企业微信', 'https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=…'],
  slack: ['Slack', 'https://hooks.slack.com/services/…'],
  discord: ['Discord', 'https://discord.com/api/webhooks/…'],
};
const BUCKETS = ['gemini-5h', 'gemini-weekly', '3p-5h', '3p-weekly'].map(b => [b, bucketName({ family: b.split('-')[0], window: b.split('-')[1] })]);
const anyWeek = buckets => !buckets.length || buckets.some(b => b.endsWith('weekly')); // limits are for a week

async function push() {
  const [hs, v] = await Promise.all([api('GET', '/api/webhooks'), api('GET', '/api/pools')]);
  return [el('div', { class: 'bar' }, el('h2', {}, '额度推送'), button('新建', () => editHook(null, v), 'primary end')),
    hs.length ? el('div', { class: 'cards' }, hs.map(h => hookCard(h, v))) : card(null, null, none('没有推送'))];
}

function hookCard(h, v) {
  const path = `/api/webhooks/${h.id}`, row = (name, ...value) => el('div', { class: 'row' }, el('span', { class: 'mute' }, name), el('span', {}, value));
  return card(h.name, el('span', { class: 'sm mute' }, KINDS[h.kind]?.[0] || h.kind, !h.active && ' · 已停用'),
    row('提醒', [...h.thresholds.map(t => `${t}%`), h.on_reset && h.thresholds.length > 0 && '重置后', h.on_limit && anyWeek(h.buckets) && '超出上限'].filter(Boolean).join('、')),
    row('窗口', h.buckets.length ? h.buckets.map(b => BUCKETS.find(x => x[0] === b)?.[1] || b).join('、') : '全部'),
    row('额度池', h.pools.length ? h.pools.map(id => v.pools.find(p => p.id === id)?.name || '不可见').join('、') : '全部'),
    row('地址', h.url),
    row('上次发送', h.last_at ? [ago(h.last_at), h.last_error && el('div', { class: 'err' }, h.last_error)] : '–'),
    el('div', { class: 'acts' }, el('button', { class: 'btn', onclick: act(() => api('POST', path + '/test'), '已发送') }, '测试'), button('编辑', () => editHook(h, v)),
      button('删除', () => confirmed('删除推送', `「${h.name}」将停止发送。`, '删除', () => api('DELETE', path)), 'danger-text')));
}

function editHook(h, v) {
  edit(h ? '编辑推送' : '新建推送', [
    { name: 'name', label: '名称', value: h?.name ?? '额度提醒', required: true },
    { name: 'kind', label: '类型', type: 'select', value: h?.kind ?? 'json', options: Object.entries(KINDS).map(([k, x]) => [k, x[0]]) },
    { name: 'url', label: '地址', value: h?.url },
    { name: 'thresholds', label: '剩余额度低于（%）', value: (h?.thresholds ?? [30, 10]).join(', ') },
    { name: 'on_reset', label: '重置后通知', type: 'check', value: h?.on_reset ?? true },
    self().cycles && { name: 'on_limit', label: '超出周额度上限时通知', type: 'check', value: h?.on_limit ?? true },
    { name: 'buckets', label: '窗口', type: 'checks', value: h?.buckets ?? [], options: BUCKETS },
    v.pools.length > 1 && { name: 'pools', label: '额度池', type: 'checks', value: h?.pools ?? [], options: v.pools.map(p => [p.id, p.name]) },
    h && { name: 'active', label: '启用', type: 'check', value: h.active },
  ], x => {
    const thresholds = x.thresholds.split(/[^\d.]+/).filter(Boolean).map(Number);
    if (thresholds.some(isNaN) || !thresholds.length && (x.thresholds.trim() || !x.on_limit || !anyWeek(x.buckets))) throw new Error('请填写百分比，例如 30, 10');
    return api(h ? 'PUT' : 'POST', '/api/webhooks' + (h ? `/${h.id}` : ''), { ...x, thresholds });
  }, { change: (value, field) => {
    field('url').querySelector('input').placeholder = KINDS[value('kind')][1];
    field('on_reset').hidden = !value('thresholds').trim(); // only told about what was low
    if (field('on_limit')) field('on_limit').hidden = ![...field('buckets').querySelectorAll('input')].some((x, i) => x.checked && anyWeek([BUCKETS[i][0]]));
  } });
}

/* ---------- settings ---------- */
const SOURCE = { builtin: '内置', auto: '自动', custom: '自定义' };
const unit = text => el('span', { class: 'unit' }, text);
const price = x => x === undefined ? '–' : '$' + +x.toFixed(4);
const PRICES = [['输入', 'input'], ['缓存读取', 'cache_read'], ['缓存写入', 'cache_write'], ['输出', 'output']];

function baseline(st) {
  const save = (b, x) => run(() => settings({ pro_base: { ...st.pro_base, [b.bucket]: x } }));
  return card(['AI Pro 基准用量', unit('USD')], null, el('div', { class: 'windows' }, table(st.buckets, [
    ['窗口', b => bucketName(b, '\n')],
    ['基准', b => el('input', {
      type: 'number', min: 0, step: 'any', value: st.pro_base[b.bucket] || '', placeholder: '未设置', 'aria-label': bucketName(b), onchange: ev => save(b, +ev.target.value),
    })],
    ['推算', b => {
      const e = st.estimates?.[b.bucket];
      return e ? [usd(e.usd), ' ', link('采用', () => save(b, +e.usd.toFixed(2)))] : '–';
    }],
  ])));
}

// multiples has a field for every plan and window, as the quotas for some models grow less with the
// plan than others. What is cleared goes back to the usual one.
function multiples(st) {
  const field = plan => b => el('input', {
    type: 'number', min: 0, step: 'any', value: st.plan_units[plan][b.bucket] ?? '', placeholder: '未设置', 'aria-label': `${PLANS[plan]} ${bucketName(b)}`,
    onchange: ev => run(() => settings({ plan_units: { [plan]: { [b.bucket]: ev.target.value === '' ? null : +ev.target.value } } })),
  });
  return card(['套餐倍数', unit('AI Pro = 1')], null, el('div', { class: 'windows' },
    table(st.buckets, [['窗口', b => bucketName(b, '\n')], ...Object.keys(PLANS).filter(k => st.plan_units[k]).map(k => [PLANS[k], field(k)])])));
}

function priceName(p) {
  const { source, from } = p.now || {}, coming = r => r.from > now() && (source !== 'custom' || r.source === 'custom');
  const other = p.rows.filter(r => r.over ? r.source === source && r.from === from : coming(r));
  if (!p.ids && !other.length) return p.name;
  const scope = r => r.over ? `提示超过 ${r.over / 1000}K` : `${new Date(r.from * 1000).toLocaleDateString('zh-CN')} 起`;
  return details(p.name, () => [
    p.ids && table(p.ids, [ID(p.name), ['token', x => fmt(x.tokens), 'num'], ['调用', x => fmt(x.calls), 'num'], ['最近使用', x => x.last ? ago(x.last) : '–', 'num']]),
    other.length > 0 && table(other, [['价格', scope], ...PRICES.map(([name, k]) => [name, r => price(r[k]), 'num'])]),
  ]);
}

function prices(st, ps) {
  const f = st.price_feed_state, used = ps.filter(p => p.used), rest = ps.filter(p => !p.used);
  const list = rows => table(rows, [
    ['模型', priceName], ...PRICES.map(([name, k]) => [name, p => price(p.now?.[k]), 'num']),
    ['额度倍数', p => `${p.factor}x`, 'num'],
    ['来源', p => p.now ? SOURCE[p.now.source] : el('span', { class: 'err' }, '无单价'), 'mute'],
    ['', p => link('编辑', () => editPrice(p)), 'num'],
  ]);
  return card(['模型单价', unit('USD / 百万 token')], null,
    used.length ? list(used) : none('没有数据'),
    rest.length > 0 && el('details', {}, el('summary', {}, `其他模型（${rest.length}）`), list(rest)),
    el('div', { class: 'opts foot' }, el('button', { class: 'btn', onclick: act(() => api('POST', '/api/admin/prices/refresh'), '已更新') }, '立即更新'),
      button('来源', () => edit('价格来源', [{ name: 'price_feed', label: '网址', value: st.price_feed, placeholder: '默认（models.dev、LiteLLM）' }], settings)),
      f.at > 0 && el('span', { class: 'sm mute' }, `${f.source} · ${ago(f.at)}`), f.error && el('span', { class: 'sm err' }, '更新失败')));
}

// colours lets administrators choose the colour of every model in use, for all charts and for everybody.
function colours(ps) {
  const save = (p, colour) => run(() => settings({ model_colours: { [p.model]: colour } })), used = ps.filter(p => p.used);
  return used.length > 0 && card('模型配色', null, el('div', { class: 'opts' }, used.map(p => el('span', { class: 'acts' }, el('label', { class: 'opt' },
    el('input', { type: 'color', value: p.colour || usual(p.slot), onchange: ev => save(p, ev.target.value) }), p.name), p.colour && link('恢复默认', () => save(p, ''))))));
}

function editPrice(p) {
  const custom = p.rows.some(r => r.source === 'custom'), old = Object.fromEntries(PRICES.map(([, k]) => [k, p.now?.[k] ?? null]));
  const today = new Date().setHours(0, 0, 0, 0) / 1000;
  edit(p.name, [
    ...PRICES.map(([label, name]) => ({ name, label, type: 'number', value: old[name] })),
    { name: 'since', label: '单价适用于', type: 'select', value: 'all', options: [['all', '全部用量'], ['today', '今天起'], ['date', '指定日期起']] },
    { name: 'from', label: '日期', type: 'date' },
    { name: 'factor', label: '额度倍数', type: 'number', value: p.factor },
  ], async v => {
    if (v.since === 'date' && !v.from) throw new Error('请选择日期');
    const from = v.since === 'all' ? 0 : v.since === 'today' ? today : new Date(v.from + 'T00:00').getTime() / 1000;
    if (v.since !== 'all' || PRICES.some(([, k]) => v[k] !== old[k])) {
      await api('PUT', '/api/admin/prices', { model: p.model, from, ...Object.fromEntries(PRICES.map(([, k]) => [k, v[k] ?? 0])) });
    }
    if ((v.factor ?? 1) !== p.factor) await settings({ quota_factor: { [p.model]: v.factor ?? 1 } });
  }, {
    change: (value, field) => field('from').hidden = value('since') !== 'date',
    extra: custom && { text: '恢复自动', run: () => run(() => api('PUT', '/api/admin/prices', { model: p.model, remove: true }), '已恢复') },
  });
}

// interval offers common intervals in minutes, and any other on request.
function interval(st, key, label, minutes) {
  const chosen = st[key], all = [...new Set([...minutes, chosen])].sort((a, b) => a - b);
  return select([...all.map(m => [m, m ? span(m * 60) : '实时']), ['', '自定义…']], chosen, (v, ev) => {
    if (v) return run(() => settings({ [key]: +v }));
    ev.target.value = chosen;
    edit(label, [{ name: 'minutes', label: '分钟', type: 'number', value: chosen || '' }], x => settings({ [key]: x.minutes ?? 0 }));
  }, label);
}

async function preferences() {
  const row = (name, ...value) => el('div', { class: 'row' }, el('span', { class: 'mute' }, name), el('span', {}, value));
  const password = () => edit('修改密码', [
    { name: 'old', label: '当前密码', type: 'password', required: true },
    { name: 'new', label: '新密码', type: 'password', required: true, placeholder: '至少 10 个字符' },
  ], v => api('POST', '/api/password', v));
  const account = card('账户', null, row('用户名', S.me.user.username), row('密码', link('修改', password)), row('版本', S.me.version));
  if (!S.me.user.admin) return [account];
  const [st, ps] = await Promise.all([api('GET', '/api/admin/settings'), api('GET', '/api/admin/prices')]);
  const zones = [...new Set([st.timezone, ...Intl.supportedValuesOf('timeZone')])].filter(Boolean).map(z => [z, z]);
  return [baseline(st), multiples(st), prices(st, ps), colours(ps), card('设备上报', null,
    row('上报间隔', interval(st, 'report_every', '上报间隔', [0, 5, 10, 15, 30, 60])),
    row('额度查询', seg([['timed', '定时'], ['used', '有新对话时'], ['off', '关闭']], st.quota_query, v => run(() => settings({ quota_query: v })), '额度查询')),
    st.quota_query === 'timed' && row('空闲查询间隔', interval(st, 'quota_idle', '空闲查询间隔', [15, 30, 60, 120, 240, 720, 1440]))),
  card('常规', null,
    row('时区', select([['', `跟随服务器（${st.server_zone}）`], ...zones], st.timezone, v => run(() => settings({ timezone: v })), '时区')),
    row('访问地址', st.public_url)), account];
}

/* ---------- signing in ---------- */
function gate(title, fields, ok, submit) {
  $('top').hidden = $('preview').hidden = $('alerts').hidden = true;
  const err = el('p', { class: 'err', role: 'alert' }), go = el('button', { class: 'btn primary' }, ok);
  const inputs = fields.map(f => el('input', {
    type: f.type || 'text', name: f.name, autocomplete: f.auto, placeholder: f.placeholder, required: true, value: f.value || '',
  }));
  $('main').replaceChildren(el('form', { class: 'gate card', onsubmit: async ev => {
    ev.preventDefault();
    err.textContent = '';
    go.disabled = true;
    try {
      await submit(Object.fromEntries(inputs.map(i => [i.name, i.value])));
      await start();
    } catch (e) { err.textContent = e.message; } finally { go.disabled = false; }
  } }, el('h1', {}, title), fields.map((f, i) => el('label', {}, el('span', { class: 'lbl' }, f.label), inputs[i])), err, go));
  inputs[0].focus();
}
function signIn() {
  Object.assign(lookAs(null), { seen: {} }); // somebody else may be next
  gate('agy-meter', [
    { name: 'username', label: '用户名', auto: 'username' },
    { name: 'password', label: '密码', type: 'password', auto: 'current-password' },
  ], '登录', v => api('POST', '/api/login', v));
}

async function choosePassword(token) {
  let who;
  try { who = await api('POST', '/api/link', { token }); } catch (e) {
    $('main').replaceChildren(el('div', { class: 'gate card' }, el('h1', {}, '链接不可用'), el('p', {}, e.message), el('a', { href: '#/' }, '登录')));
    return;
  }
  gate(who.choose_name ? '创建管理员' : who.username, [
    who.choose_name && { name: 'username', label: '用户名', auto: 'username', value: who.username },
    { name: 'password', label: '密码', type: 'password', auto: 'new-password', placeholder: '至少 10 个字符' },
    { name: 'again', label: '确认密码', type: 'password', auto: 'new-password' },
  ].filter(Boolean), '保存并登录', async v => {
    if (v.password !== v.again) throw new Error('两次输入的密码不一致');
    await api('POST', '/api/link', { token, username: v.username, password: v.password });
    location.hash = '#/';
  });
}

/* ---------- drawing ---------- */
const PAGES = {
  over: { name: '总览', show: p => p.usage || p.quota, draw: overview, live: true },
  quota: { name: '额度', show: p => p.quota, draw: quota, live: true },
  usage: { name: '用量', show: p => p.usage, draw: usage, live: true, bar: controls },
  devices: { name: '设备与账号', show: p => p.devices || p.accounts || self().deploy, draw: devices, live: true },
  users: { name: '子用户', show: () => admin(), draw: users },
  push: { name: '推送', show: p => p.quota && !S.as, draw: push },
  settings: { name: '设置', show: () => !S.as, draw: preferences },
};
const visible = () => Object.entries(PAGES).filter(([, p]) => p.show(can()));
function current() {
  const key = location.hash.slice(2), pages = visible();
  return pages.find(p => p[0] === key) || pages[0];
}

function frame(page) {
  const { users, groups = [] } = self(), choices = [groups.length > 1 && ['分组', groups.map(g => [`g${g.id}`, g.name])], users.length > 1 && ['用户', users.map(u => [`u${u.id}`, u.name])]];
  if (S.only && !choices.some(c => c && c[1].some(([k]) => k === S.only))) S.only = ''; // it is gone
  $('top').hidden = false;
  const tabs = $('tabs');
  tabs.replaceChildren(...visible().map(([k, p]) => el('a', { href: `#/${k}`, 'aria-current': k === page?.[0] && 'page' }, p.name)));
  tabs.scrollLeft = (tabs.querySelector('[aria-current]')?.offsetLeft || 0) - tabs.offsetLeft - tabs.clientWidth / 2;
  $('who').replaceChildren(...[
    page?.[1].live && choices.some(Boolean) && select([['', '全部'], ...choices.filter(Boolean)], S.only, v => { S.only = v; redraw(); }, '范围'),
    page?.[1].live && el('label', { class: 'opt' }, el('input', { type: 'checkbox', checked: S.auto, onchange: ev => {
      S.auto = ev.target.checked;
      try { localStorage.setItem('auto', S.auto ? 'on' : 'off'); } catch { /* private mode */ }
    } }), '自动刷新'),
    page?.[1].live && link('刷新', async ev => { const b = ev.currentTarget; b.disabled = true; if (await draw(true)) toast('已刷新'); b.disabled = false; }),
    el('span', {}, S.me.user.username), link('退出', signOut)].filter(Boolean));
  $('preview').hidden = !S.as;
  $('preview').replaceChildren(...S.as ? [el('span', {}, `预览：${S.as.user.username}`), button('退出预览', () => { lookAs(null); location.hash = '#/users'; draw(); })] : []);
}

// changed brings in what is new about the user, such as their rights, and reports whether
// anything is.
let asked = 0;
async function changed() {
  const as = S.as, before = self();
  if (Date.now() - asked < 5000) return false;
  asked = Date.now();
  const now = await api('GET', '/api/me' + (as ? `?as=${as.user.id}` : ''));
  if (S.as !== as || !S.me || JSON.stringify(now) === JSON.stringify(before)) return false;
  if (as) S.as = now; else S.me = now;
  return true;
}

// keepFocus changes what the page shows. What had the focus has it afterwards, too, if it is still there.
function keepFocus(change, same = true) {
  const main = $('main'), was = same && main.contains(document.activeElement) && document.activeElement;
  change();
  const id = e => [e.tagName, e.textContent, e.getAttribute('aria-label'), e.parentElement?.getAttribute('aria-label')].join('|');
  if (was && !main.contains(was)) [...main.querySelectorAll(was.tagName)].find(e => id(e) === id(was))?.focus({ preventScroll: true });
}

// draw loads the current page. A quiet one, for the same page, does not dim it meanwhile and
// leaves everything as it was if that fails. It returns whether there is something new.
let turn = 0, drawn = 0;
async function draw(quiet) {
  if (!S.me) return false;
  const page = current(), mine = ++turn, main = $('main');
  if (!quiet) frame(page);
  if (!page) return main.replaceChildren(card(null, null, none('没有可查看的内容')));
  if (!quiet) main.classList.add('stale'); // the previous numbers stay readable while new ones load
  if (!quiet && main.contains(bar)) page[1].bar?.();
  const news = changed().catch(() => false);
  warn().catch(() => {});
  let kids;
  try { kids = await page[1].draw(); } catch (e) {
    if (e.status === 401) { S.me = S.as = null; return signIn(); }
    if (e.status === 403 && await news) return mine === turn && draw();
    if (outdated && mine === turn && !$('dialog').open) return renew(); // no wonder that it failed
    drawn = Date.now();
    if (quiet) { toast(e.message); return false; }
    kids = [page[1].bar?.(), card(null, null, el('p', { class: 'err' }, e.message))];
  }
  const again = await news;
  if (mine !== turn) return false;
  if (outdated && !$('dialog').open) return renew();
  if (again) return draw();
  drawn = Date.now();
  closeDetails();
  const same = main.dataset.page === page[0], y = scrollY, open = same && main.querySelector('details[open]');
  main.classList.remove('stale');
  keepFocus(() => swap(main, [kids].flat(Infinity).filter(Boolean)), same);
  paint(main);
  main.dataset.page = page[0];
  if (open) main.querySelector('details')?.setAttribute('open', '');
  scrollTo(0, same ? y : 0);
  return true;
}

// renew loads the page again after an upgrade of the server. What was chosen is kept.
function renew() {
  const { only, days, cycle, back, family, from, to, hours, by, stack, what, table, pick, picking, open, user } = S;
  try { sessionStorage.setItem('view', JSON.stringify({ only, days, cycle, back, family, from, to, hours, by, stack, what, table, pick, picking, open, user, as: S.as?.user.id, me: S.me.user.id })); } catch { /* private mode */ }
  location.reload();
  return false;
}

async function resume() {
  let view = null;
  try {
    view = JSON.parse(sessionStorage.getItem('view'));
    sessionStorage.removeItem('view');
  } catch { /* private mode */ }
  const { as, me, ...chosen } = view || {};
  if (!view || me && me !== S.me.user.id) return;
  Object.assign(S, chosen);
  if (S.stack === S.by) S.stack = null; // up to 0.3.0 that said nothing about bars
  [from.value, to.value] = [S.from, S.to];
  if (as) S.as = await api('GET', `/api/me?as=${as}`).catch(() => null);
  toast(`已更新到 ${S.me.version}`);
}

async function start() {
  const token = location.hash.match(/^#link=(.+)$/)?.[1];
  if (token) return choosePassword(token);
  try { S.me = await api('GET', '/api/me'); asked = Date.now(); } catch (e) {
    return e.status === 401 ? signIn() : $('main').replaceChildren(card(null, null, el('p', { class: 'err' }, e.message)));
  }
  await resume();
  await draw();
}
async function signOut() {
  try { await api('POST', '/api/logout'); } catch { /* signed out either way */ }
  S.me = S.as = null;
  history.replaceState(null, '', '#/'); // unlike a new hash, this does not draw the form twice
  signIn();
}

addEventListener('hashchange', () => S.me && !location.hash.startsWith('#link=') ? draw() : start());
const LIST_OPEN = CSS.supports('selector(:open)') ? ', select:open' : '';
function refresh() {
  const busy = document.hidden || $('dialog').open || detailsOpen() || document.querySelector('.tip:not([hidden])' + LIST_OPEN);
  if (S.me && S.auto && !busy && Date.now() - drawn >= 60000 && current()?.[1].live) draw(true);
}
setInterval(refresh, 5000);
document.addEventListener('visibilitychange', refresh);
start();
