/** 极简 DOM 辅助（替代 JSX，避免引入构建步骤）。
 *
 * 为什么手写 `h()` 而不是 `<template>` 字符串 + `innerHTML`：
 * 面板里的值**来自仪器的回读**，如果走 `innerHTML` 就等于把设备响应当 HTML 解析
 * ——一台被注入或返回奇怪字符串的仪器就能执行脚本（中控跑在本机、能开电源输出，
 * 这个面不能开）。`h()` 全程走 `textContent` / `setAttribute`，天然免疫。
 */

/**
 * @param {string} tag       形如 `div`、`div.cls`、`div.a.b`、`button#id`
 * @param {object|null} props 属性；`on*` 走事件、`dataset` 是对象、`style` 是对象
 * @param {...(Node|string|number|false|null|undefined|Array)} children
 */
export function h(tag, props, ...children) {
  const [name, ...rest] = tag.split(/(?=[.#])/);
  const el = document.createElement(name || 'div');
  for (const token of rest) {
    if (token.startsWith('.')) el.classList.add(token.slice(1));
    else if (token.startsWith('#')) el.id = token.slice(1);
  }
  for (const [key, value] of Object.entries(props || {})) {
    if (value == null || value === false) continue;
    if (key.startsWith('on') && typeof value === 'function') {
      el.addEventListener(key.slice(2).toLowerCase(), value);
    } else if (key === 'dataset') {
      for (const [k, v] of Object.entries(value)) {
        if (v != null) el.dataset[k] = String(v);
      }
    } else if (key === 'style' && typeof value === 'object') {
      Object.assign(el.style, value);
    } else if (key === 'class') {
      el.className = String(value);
    } else if (key === 'text') {
      el.textContent = String(value);
    } else if (value === true) {
      el.setAttribute(key, '');
    } else {
      el.setAttribute(key, String(value));
    }
  }
  append(el, children);
  return el;
}

function append(el, children) {
  for (const child of children.flat(Infinity)) {
    if (child == null || child === false || child === '') continue;
    el.appendChild(child instanceof Node ? child : document.createTextNode(String(child)));
  }
}

/** 数值展示：按量级自动定小数位（1e-9 与 1e3 用同一套规则会看不清）。 */
export function formatNumber(value) {
  if (value == null || Number.isNaN(Number(value))) return '—';
  const num = Number(value);
  if (num === 0) return '0';
  const abs = Math.abs(num);
  if (abs >= 1e9 || (abs < 1e-6 && abs > 0)) return num.toExponential(3);
  if (abs >= 1000) return num.toFixed(1);
  if (abs >= 100) return num.toFixed(2);
  if (abs >= 1) return num.toFixed(3);
  if (abs >= 1e-3) return num.toFixed(4);
  return num.toFixed(6);
}

/** 统一的值格式化：布尔 → 开/关，数组 → 逗号，对象 → JSON。 */
export function formatValue(value, unit = '') {
  if (value == null) return '';
  if (typeof value === 'boolean') return value ? '开' : '关';
  if (typeof value === 'number') return `${formatNumber(value)}${unit ? ' ' + unit : ''}`;
  if (Array.isArray(value)) return value.map((v) => formatValue(v)).join(' · ');
  if (typeof value === 'object') return JSON.stringify(value);
  const text = String(value);
  // 仪器有时回 "1"/"0" 表示布尔（SCPI §7.3）；这里只在纯 0/1 时折叠
  if (text === '1' || text === '0') return text === '1' ? '开' : '关';
  return `${text}${unit ? ' ' + unit : ''}`;
}

/** 从 describe 的嵌套 state 里按 `a.b.0` 取路径。 */
export function pick(state, path) {
  if (!path) return undefined;
  let node = state;
  for (const part of String(path).split('.')) {
    if (node == null) return undefined;
    node = node[part];
  }
  return node;
}

export function clockTime(ts) {
  const date = ts ? new Date(ts * 1000) : new Date();
  return date.toLocaleTimeString('zh-CN', { hour12: false });
}

export function ageLabel(seconds) {
  if (seconds == null) return '从未读取';
  if (seconds < 1) return '刚刚';
  if (seconds < 60) return `${seconds.toFixed(0)} 秒前`;
  if (seconds < 3600) return `${(seconds / 60).toFixed(0)} 分钟前`;
  return `${(seconds / 3600).toFixed(1)} 小时前`;
}

/** 仪器 id → 单字图标（左侧竖 tab 用；没有图标资源，用首字最稳）。 */
export function iconFor(id, klass) {
  const table = {
    psu: '⏻', sds: '∿', mho: '∿', dho: '∿',
    sdg: '~', dg: '~', dmm: 'Ω', ks3458a: 'Ω', emoe: '⌁', fake: '⚙',
  };
  return table[id] || (klass ? String(klass)[0].toUpperCase() : '·');
}

export function debounce(fn, wait) {
  let timer = 0;
  return (...args) => {
    clearTimeout(timer);
    timer = setTimeout(() => fn(...args), wait);
  };
}
