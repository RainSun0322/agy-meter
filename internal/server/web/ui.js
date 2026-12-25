// Building blocks of the panel. Names come from devices, so nothing is ever inserted as HTML.

export const $ = id => document.getElementById(id);

const add = (e, kids) => {
  e.append(...kids.flat(Infinity).filter(x => x != null && x !== false));
  return e;
};

export function el(tag, props = {}, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (v == null || v === false) continue;
    if (k === 'class') e.className = v;
    else if (k === 'style') e.style.cssText = v; // the content policy forbids the attribute
    else if (k === 'value') e.value = v;
    else if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
    else e.setAttribute(k, v === true ? '' : v);
  }
  return add(e, kids);
}

// swap puts new children in place of the old ones. Those that stay are not touched, so that
// they keep the focus, an open calendar and what is half typed.
export function swap(parent, kids) {
  for (const e of [...parent.childNodes]) if (!kids.includes(e)) e.remove();
  kids.forEach((e, i) => { if (parent.childNodes[i] !== e) parent.insertBefore(e, parent.childNodes[i] || null); });
}

export function svg(tag, attrs = {}, ...kids) {
  const e = document.createElementNS('http://www.w3.org/2000/svg', tag);
  for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v);
  return add(e, kids);
}

/* ---------- numbers and times ---------- */
export const total = r => r.input + r.cache_read + r.cache_write + r.output;

export function fmt(n) {
  if (n >= 1e9) return (n / 1e9).toFixed(2) + 'B';
  if (n >= 1e6) return (n / 1e6).toFixed(n >= 1e8 ? 0 : n >= 1e7 ? 1 : 2) + 'M';
  if (n >= 1e4) return (n / 1e3).toFixed(1) + 'K';
  return Math.round(n).toLocaleString('en-US');
}

export function usd(n) {
  if (n === 0) return '$0';
  if (n < 0.005) return '<$0.01';
  return '$' + (n >= 1000 ? Math.round(n).toLocaleString('en-US') : n.toFixed(2));
}

export function pct(x) {
  const p = x * 100;
  return (p > 0 && p < 1 ? p.toFixed(1) : p > 99 && p < 100 ? '99' : Math.round(p)) + '%';
}

export const now = () => Date.now() / 1000;

export function span(seconds) {
  const m = Math.max(1, Math.round(seconds / 60)), d = Math.floor(m / 1440), h = Math.floor(m / 60) % 24;
  if (d) return `${d} 天` + (h ? ` ${h} 小时` : '');
  return h ? `${h} 小时` + (m % 60 ? ` ${m % 60} 分` : '') : `${m} 分钟`;
}

export function ago(t) {
  const s = now() - t;
  if (s < 90) return '刚刚';
  if (s < 3600) return `${Math.round(s / 60)} 分钟前`;
  if (s < 86400) return `${Math.round(s / 3600)} 小时前`;
  return `${Math.round(s / 86400)} 天前`;
}

export const date = t => new Date(t * 1000).toLocaleString('zh-CN', { month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit' });

/* ---------- costs ---------- */
export const API_COST = 'API 成本', WEIGHTED = '套餐加权成本';
export const unpriced = r => r.unpriced && !r.usd; // nobody knows what it cost, which is not the same as nothing
export const apiCost = r => unpriced(r) ? '无单价' : usd(r.usd);
export const weightedCost = r => unpriced(r) ? '–' : usd(r.weighted);
export const factor = r => r.factor !== undefined && r.factor !== 1 && el('sub', {}, `${r.factor}x`);

/* ---------- controls ---------- */
export const button = (text, onclick, kind = '') => el('button', { type: 'button', class: `btn ${kind}`, onclick }, text);
export const link = (text, onclick) => el('button', { type: 'button', class: 'link', onclick }, text);
export const none = text => el('p', { class: 'mute' }, text);
export const sub = (...kids) => el('div', { class: 'sm mute' }, kids);
export const code = text => el('code', { class: 'code' }, text);

export const card = (title, action, ...kids) => el('section', { class: 'card' },
  (title || action) && el('header', {}, title && el('h2', {}, title), action), kids);

export function seg(items, value, set, label) {
  const box = el('div', { class: 'seg', role: 'group', 'aria-label': label }, items.map(([k, name]) =>
    el('button', { type: 'button', onclick: () => { box.show(k); set(k); } }, name)));
  box.show = v => items.forEach(([k], i) => box.children[i].setAttribute('aria-pressed', String(k === v)));
  box.show(value);
  return box;
}

// An option is [value, name], or [title, options] for a group of them.
export const select = (options, value, set, label) => el('select', { 'aria-label': label, onchange: ev => set?.(ev.target.value, ev) },
  options.map(function option([v, name]) {
    return Array.isArray(name) ? el('optgroup', { label: v }, name.map(option)) : el('option', { value: v, selected: String(v) === String(value) }, name);
  }));

// A column is [title, cell, class]. Columns that do not apply are false. What below(r) returns
// is shown under a row, as wide as the part of the table that is in view.
export function table(rows, columns, below) {
  const cols = columns.filter(Boolean);
  const line = r => {
    const more = below?.(r);
    return [el('tr', {}, cols.map(([, cell, style]) => el('td', { class: style }, cell(r)))),
      more && el('tr', { class: 'below' }, el('td', { colspan: cols.length }, el('div', {}, more)))];
  };
  return el('div', { class: below ? 'scroll wide' : 'scroll' }, el('table', {},
    el('thead', {}, el('tr', {}, cols.map(([name, , style]) => el('th', { class: style }, name)))), el('tbody', {}, rows.map(line))));
}

export const LEVELS = [[.0005, '用完', 'var(--des)'], [.1, '告急', 'var(--des)'], [.25, '偏低', 'var(--warn)']];
export const level = v => LEVELS.find(l => v <= l[0]);
export const meter = (v, label) => el('div', {
  class: 'meter', role: 'meter', 'aria-valuenow': Math.round(v * 100), 'aria-valuemin': 0, 'aria-valuemax': 100, 'aria-label': label,
  style: `--c:${level(v)?.[2] || 'var(--pri)'}`,
}, el('i', { style: `width:${v * 100}%` }));

let timer;
export function toast(text) {
  $('toast').textContent = text;
  $('toast').hidden = false;
  clearTimeout(timer);
  timer = setTimeout(() => $('toast').hidden = true, 4000);
}

// Browsers offer navigator.clipboard only over HTTPS and on localhost.
async function toClipboard(text) {
  if (navigator.clipboard) return navigator.clipboard.writeText(text);
  const t = el('textarea', { 'aria-hidden': 'true', style: 'position:fixed;top:0;opacity:0', value: text });
  (document.querySelector('dialog[open]') || document.body).append(t);
  t.select();
  const ok = document.execCommand('copy');
  t.remove();
  if (!ok) throw new Error('copy');
}
export const copyable = text => [code(text), button('复制', async ev => {
  const b = ev.currentTarget;
  try { await toClipboard(text); b.textContent = '已复制'; } catch { b.textContent = '请手动复制'; }
  setTimeout(() => b.textContent = '复制', 1800);
})];

/* ---------- details behind a name ---------- */
// Pointing at the name, tabbing to it or tapping it opens them; one at a time.
let shut = null;
export const closeDetails = () => shut?.();
export const detailsOpen = () => !!shut;

export function details(name, content) {
  const btn = el('button', { type: 'button', class: 'more', 'aria-expanded': 'false' }, name), at = el('span', {}, btn);
  let box = null, pinned = false, wait = 0;
  const place = () => {
    const a = btn.getBoundingClientRect(), h = box.offsetHeight, room = document.documentElement.clientWidth - box.offsetWidth - 8;
    if (a.bottom < 0 || a.top > innerHeight) return close();
    box.style.left = Math.max(8, Math.min(a.left, room)) + 'px';
    box.style.top = (a.bottom + h > innerHeight && a.top > h ? a.top - h : a.bottom) + 'px';
  };
  const away = ev => { if (!at.contains(ev.target)) close(); };
  const esc = ev => { if (ev.key === 'Escape') close(); };
  const listen = [['scroll', place], ['resize', place], ['pointerdown', away], ['keydown', esc]];
  function open() {
    clearTimeout(wait);
    if (box) return;
    shut?.();
    shut = close;
    box = el('div', { class: 'pop' }, el('div', {}, content()));
    at.append(box);
    btn.setAttribute('aria-expanded', 'true');
    place(); // closes them again if the name is out of view
    if (box) for (const [k, f] of listen) addEventListener(k, f, true);
  }
  function close() {
    clearTimeout(wait);
    if (!box) return;
    box.remove();
    box = shut = null;
    pinned = false;
    btn.setAttribute('aria-expanded', 'false');
    for (const [k, f] of listen) removeEventListener(k, f, true);
  }
  at.addEventListener('pointerenter', ev => ev.pointerType !== 'touch' && open());
  at.addEventListener('pointerleave', ev => { if (ev.pointerType !== 'touch' && !pinned) wait = setTimeout(close, 200); });
  at.addEventListener('keyup', ev => ev.key === 'Tab' && open());
  at.addEventListener('focusout', ev => { if (!at.contains(ev.relatedTarget)) close(); });
  btn.addEventListener('click', () => { // keeps them open until the next click
    if (pinned) return close();
    open();
    pinned = !!box;
  });
  return at;
}

/* ---------- dialogs ---------- */
function field(f, read) {
  const data = { 'data-field': f.name };
  if (f.type === 'check') {
    const box = el('input', { type: 'checkbox', checked: f.value });
    read[f.name] = () => box.checked;
    return el('label', { class: 'opt', ...data }, box, f.label);
  }
  if (f.type === 'checks') { // an empty list on record means all, including those to come
    const boxes = f.options.map(([v, n]) => [v, n, el('input', { type: 'checkbox', checked: !f.value.length || f.value.includes(v) })]);
    read[f.name] = () => {
      const on = boxes.filter(b => b[2].checked).map(b => b[0]);
      if (!on.length) throw new Error(`请选择${f.label}`);
      return on.length === boxes.length ? [] : on;
    };
    return el('fieldset', data, el('legend', {}, f.label), el('div', { class: 'opts' }, boxes.map(([, n, box]) => el('label', { class: 'opt' }, box, n))));
  }
  if (f.type === 'grid') { // numbers by row and column, or null
    const boxes = f.rows.map(([r, name]) => [r, name, f.columns.map(([c, title]) => [c, el('input', { type: 'number', min: 0, max: 100, step: 'any', value: f.value(r, c) ?? '', 'aria-label': `${name} ${title}` })])]);
    read[f.name] = () => Object.fromEntries(boxes.map(([r, , line]) => [r, Object.fromEntries(line.map(([c, box]) => [c, box.value === '' ? null : +box.value]))]));
    return el('fieldset', data, el('legend', {}, f.label), table(boxes, [['', b => b[1]], ...f.columns.map(([, title, note], i) => [[title, note && sub(note)], b => b[2][i][1]])]));
  }
  const input = f.type === 'select' ? select(f.options, f.value) : el('input', {
    type: f.type || 'text', value: f.value ?? '', placeholder: f.placeholder, required: f.required,
    step: f.type === 'number' && 'any', min: f.type === 'number' && 0, autocomplete: f.type === 'password' ? 'new-password' : 'off',
  });
  read[f.name] = () => f.type !== 'number' ? input.value : input.value === '' ? null : +input.value;
  return el('label', data, el('span', { class: 'lbl' }, f.label), input);
}

// ask shows a form. It resolves with the values once save has accepted them, or with null.
// change(value, field) runs whenever something was picked and can adapt the form.
export function ask(title, fields, { text, ok = '保存', danger, save, extra, change } = {}) {
  return new Promise(resolve => {
    const d = $('dialog'), read = {}, err = el('p', { class: 'err', role: 'alert' });
    const done = v => { d.close(); resolve(v); };
    const values = () => Object.fromEntries(Object.entries(read).map(([k, f]) => [k, f()]));
    const go = el('button', { class: 'btn ' + (danger ? 'danger' : 'primary') }, ok);
    const form = el('form', { onsubmit: async ev => {
      ev.preventDefault();
      err.textContent = '';
      go.disabled = true;
      try {
        const v = values();
        await save?.(v);
        done(v);
      } catch (e) { err.textContent = e.message; } finally { go.disabled = false; }
    } }, text && el('p', {}, text), fields.filter(Boolean).map(f => field(f, read)), err, el('div', { class: 'acts' },
      extra && button(extra.text, () => { done(null); extra.run(); }, extra.kind), button('取消', () => done(null)), go));
    if (change) {
      const update = () => change(name => read[name](), name => form.querySelector(`[data-field=${name}]`));
      form.addEventListener('change', update);
      update();
    }
    d.oncancel = () => resolve(null);
    d.replaceChildren(el('h2', {}, title), form);
    d.showModal();
  });
}

export function show(title, content, done) {
  const d = $('dialog');
  d.oncancel = done;
  d.replaceChildren(el('h2', {}, title), content, el('div', { class: 'acts' }, button('完成', () => { d.close(); done?.(); }, 'primary')));
  if (!d.open) d.showModal();
}
