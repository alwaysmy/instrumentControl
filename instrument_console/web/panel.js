/** 仪器面板：**完全由类规范驱动**（没有一行仪器专属代码）。
 *
 * 这是"每台仪器一个控制面板"能持续维护的关键：面板不认识任何具体仪器，只认识
 * `groups` / `rows` / `fields` / `widget` / `when` / `format`。新增一台仪器只要写
 * JSON 规范，面板自动出现；新增一个**品类**才需要加一个 widget。
 * （`verify_console_acceptance.py` 的 R5 会断言这个文件里不出现任何仪器 id 字面量。）
 *
 * ## 布局模型：卡片 → 行 → 字段
 *
 * 一个 `group` 是一块区域，三种形态：
 *
 *   card    带标题栏的卡片（一个通道 / 一个子系统一张）。标题栏上有**输出开关**
 *           （`group.switch` 指向的字段）与副标题（量程/接线柱）。
 *   banner  横幅：不放字段，只在 `when` 成立时提示"当前拓扑变了"（TRAC/SERI/PARA）。
 *   inline  裸网格：公共小控件，不值得占一张卡片。
 *
 * 卡片内部按 `rows` 组织，**行标签是"哪一组量"**（设定 / 保护 / 回读），字段自己
 * 的 label 只是量名（电压 / 电流）。平铺成一个字段一个标签时，横向比较反而被标签
 * 切碎——这是仪表盘与表单的差别，不是审美偏好。
 *
 * ## 三条硬约束（都是有历史事故的）
 *
 * 1. **禁止 `innerHTML`**：面板里的值来自仪器回读，走 `innerHTML` 等于把设备响应
 *    当 HTML 解析（`dom.js` 文件头有完整说明）。这里全程 `textContent`。
 * 2. **不丢输入焦点**：结构只建一次，`updateValues()` 只改值；正在编辑的控件
 *    （`document.activeElement` 是它）且值没变时**一个字节都不动**。
 * 3. **不做前端二次确认**：`window.confirm` 已全部移除。真正的门在驱动/总线
 *    （`confirm_required` / `resource_busy` 都会以 409 回来），前端再问一遍只会
 *    让"两个地方都能拒绝"变成"两处语义不一致"。
 */

import { formatNumber, h } from './dom.js';

const WRITE_DEBOUNCE_MS = 400;

/** SI 词头（10^-24 … 10^24，每 3 个数量级一档）。索引 8 对应 10^0。 */
const SI_PREFIXES = ['y', 'z', 'a', 'f', 'p', 'n', 'µ', 'm', '', 'k', 'M', 'G', 'T', 'P', 'E', 'Z', 'Y'];
const SI_ZERO_INDEX = 8;

/** 行内网格是 **6 轨**：`auto`/`half` 占 3 轨（两列），`third` 占 2 轨，`full` 占满。
 *  用 6 而不是 2 或 3，是为了让"半宽/三分之一"这两个跨度在同一套底数上都落得整。
 *  跨度**只由 CSS 落**（`app.css` 的 `[data-span]` 规则）——写成 inline style 会盖掉
 *  窄侧栏的 `@container` 折叠规则，300px 下会挤成两列小字。
 *  这里只负责把未知值归一到 `auto`。 */
const FIELD_SPANS = new Set(['auto', 'half', 'third', 'full']);

// ==================================================================== 纯函数
// 下面这些**不碰 DOM**，因此可以在 node 里直接测
// （`TEST_SCRIPTS/instrument_console/verify_console_panel.mjs`）。格式化与可见性
// 判定是面板里最容易写错、又最难靠肉眼发现的两块，必须能脱离浏览器断言。

/** 去掉定点小数的尾零。`"12.0000"` → `"12"`，`"-0.0000"` → `"0"`。 */
export function trimTrailingZeros(text) {
  const raw = String(text);
  if (!raw.includes('.')) return raw;
  const trimmed = raw.replace(/0+$/, '').replace(/\.$/, '');
  // 负零：`(-0.0001).toFixed(3)` 是 `"-0.000"`，去零后成了 `"-0"`，看着像笔误
  return trimmed === '-0' ? '0' : trimmed;
}

/**
 * 工程记数法：按 3 的整数倍幂选 SI 词头，尾数按 `digits` 位定点。
 *
 * 为什么不用科学计数法：时基 / 频率 / 采样率跨 9 个数量级，`1e-6` 与 `0.000001`
 * 都不如 `1.000 µ` 一眼可读；而定点小数在纳秒档会写成 `0.000000001`。
 * 尾零**保留**——`1.000 µ` 的"4 位有效"本身就是分辨率的提示。
 *
 * @param {number} value
 * @param {number} [digits=3] 尾数小数位
 * @returns {string} 形如 `"1.000 µ"`；10^0 档没有词头也没有多余空格
 */
export function siFormat(value, digits = 3) {
  const num = Number(value);
  if (!Number.isFinite(num)) return String(value);
  const places = Number.isInteger(digits) && digits >= 0 ? digits : 3;
  if (num === 0) return (0).toFixed(places);

  let exponent = Math.floor(Math.log10(Math.abs(num)) / 3);
  exponent = Math.max(-SI_ZERO_INDEX, Math.min(SI_ZERO_INDEX, exponent));
  let scaled = num / 10 ** (exponent * 3);
  // 四舍五入会进位到 1000（999.9999 保留 3 位 → 1000.000）：那一档已经不成立，
  // 再往上挪一位，否则会出现 "1000.000 m"。
  if (Math.abs(Number(scaled.toFixed(places))) >= 1000 && exponent < SI_ZERO_INDEX) {
    exponent += 1;
    scaled = num / 10 ** (exponent * 3);
  }
  const prefix = SI_PREFIXES[exponent + SI_ZERO_INDEX];
  return `${scaled.toFixed(places)}${prefix ? ' ' + prefix : ''}`;
}

/**
 * 按字段规范格式化一个**展示值**（readonly / gauge / 摘要用）。
 *
 * 三种 `format` 的差别只在"要不要保留尾零"：
 *
 *   fixed  `toFixed(decimals)` —— 尾零是**分辨率信息**，必须保留（4 位半的表
 *          显示 `24` 会让人以为只有 2 位）
 *   si     工程记数法 + 词头
 *   auto   通用：有 `decimals` 就按它取整并去尾零，没有就按量级自动
 *          （`decimals` 的语义是"分辨率"，`format` 决定"尾零要不要显示出来"）
 *
 * 非数值（`'****'`、`'设备未回读'` 这类）**原样返回**：把它变成 `NaN` 或空串
 * 会让"读不到"和"读到 0"看起来一样。
 */
export function formatFieldValue(value, field = {}) {
  if (value == null) return '';
  if (typeof value === 'string' && value.trim() === '') return '';
  const num = Number(value);
  if (!Number.isFinite(num)) return String(value);
  const decimals = Number.isInteger(field.decimals) ? field.decimals : null;
  switch (field.format) {
    case 'fixed':
      return num.toFixed(decimals ?? 0);
    case 'si':
      return siFormat(num, decimals ?? 3);
    default:
      return decimals == null ? formatNumber(num) : trimTrailingZeros(num.toFixed(decimals));
  }
}

/**
 * `<input type="number">` 的显示值。
 *
 * 与 `formatFieldValue` 分开的理由只有一个：**输入框只接受数字字面量**。
 * 把 `1.000 µ` 写进 number 输入框，浏览器会判定非法并清空——用户看到的是
 * "值没了"，而不是"值换了个写法"。所以 `si` 格式在可写字段上退化成纯数字。
 */
export function formatInputValue(value, field = {}) {
  if (value == null || value === '') return '';
  const num = Number(value);
  if (!Number.isFinite(num)) return '';
  if (field.format === 'fixed' && Number.isInteger(field.decimals)) {
    return num.toFixed(field.decimals);
  }
  return String(num);
}

/** 两个值算不算"同一个状态"。设备回读常是 `'1'` 而规范写 `1`（SCPI §7.3），
 *  严格 `===` 会让这类条件永远不成立。布尔与字符串/数字**不**互相等价（`false`
 *  与 `0` 的语义不同，混起来会把"关"判成"开"）。 */
function sameValue(a, b) {
  if (a === b) return true;
  if (a == null || b == null) return false;
  if (typeof a === 'boolean' || typeof b === 'boolean') return false;
  // 空串**不**参与数值等价：`Number('')` 是 0，会把"还没读到"判成"读到 0"，
  // 于是通道明明没数据，面板却显示成关断状态。
  if (typeof a === 'string' && a.trim() === '') return false;
  if (typeof b === 'string' && b.trim() === '') return false;
  const na = Number(a);
  const nb = Number(b);
  if (!Number.isFinite(na) || !Number.isFinite(nb)) return false;
  return na === nb;
}

/**
 * `when` 条件求值：**多个键是 AND**，每个键的当前值必须在允许列表里。
 *
 * 条件只做"值在集合里"这一种（`model.py` 的取舍：规范要能被非程序员维护，
 * 表达式越强越难审）。空/缺省条件恒真。
 */
export function matchWhen(when, values) {
  if (!when) return true;
  const keys = Object.keys(when);
  if (!keys.length) return true;
  const source = values || {};
  for (const key of keys) {
    const allowed = when[key];
    const list = Array.isArray(allowed) ? allowed : [allowed];
    if (!list.length) return false;
    const current = source[key];
    if (!list.some((item) => sameValue(item, current))) return false;
  }
  return true;
}

/**
 * 把 describe 的 `groups` + `fields` 解析成**可直接渲染**的结构。
 *
 * 做三件事，每一件都是"规范可以少写、面板不能少一块"的兜底：
 *
 * 1. `group.switch` 那个字段从行里**摘掉**——它长在标题栏上，再出现一次就是重复
 *    控件（点哪个都行、两个不同步时最难受）。
 * 2. 规范没写 `rows`（或漏了字段）时，剩下的字段一字段一行兜底，而不是**消失**。
 * 3. `group` 里没有的字段（规范写错时）单独成区，宁可难看也不静默丢。
 *
 * @returns {Array<{id,kind,title,subtitle,description,accent,order,when,switchField,rows}>}
 */
export function buildLayout(groups, fields) {
  const allFields = Array.isArray(fields) ? fields : [];
  const byKey = new Map(allFields.map((field) => [field.key, field]));
  const known = new Set((groups || []).map((group) => group.id));
  const sections = [];

  const ordered = [...(groups || [])].sort((a, b) => (a.order ?? 0) - (b.order ?? 0));
  for (const group of ordered) {
    const groupFields = allFields.filter((field) => field.group === group.id);
    const switchField = group.switch ? byKey.get(group.switch) || null : null;
    const rows = [];
    const claimed = new Set();

    for (const row of group.rows || []) {
      const cells = [];
      for (const key of row.fields || []) {
        const field = byKey.get(key);
        // 跨卡片的行是规范错误（ClassSpec 加载期已拦），这里再挡一次：
        // 渲染别人的字段会让两块卡片显示同一个控件
        if (!field || field.group !== group.id) continue;
        if (field.key === group.switch) continue;   // 标题栏开关不占行
        cells.push(field);
        claimed.add(field.key);
      }
      if (cells.length) {
        rows.push({ label: row.label || '', emphasis: row.emphasis || 'normal', fields: cells });
      }
    }

    for (const field of groupFields) {
      if (claimed.has(field.key) || field.key === group.switch) continue;
      rows.push({ label: '', emphasis: 'normal', fields: [field], fallback: true });
    }

    sections.push({
      id: group.id,
      kind: group.kind || 'card',
      title: group.title || group.label || group.id,
      subtitle: group.subtitle || '',
      description: group.description || '',
      accent: group.accent || '',
      order: group.order ?? 0,
      when: group.when || {},
      switchField,
      rows,
    });
  }

  // 规范里没声明的 group：单独成区。ClassSpec 加载期会拒绝这种规范，
  // 但 describe 可能来自手写/旧版本，静默丢字段是最坏的失败方式。
  const orphans = allFields.filter((field) => !known.has(field.group));
  if (orphans.length) {
    sections.push({
      id: '__orphan__',
      kind: 'card',
      title: '未分组',
      subtitle: '',
      description: '',
      accent: 'warn',
      order: Number.MAX_SAFE_INTEGER,
      when: {},
      switchField: null,
      rows: orphans.map((field) => ({ label: '', emphasis: 'normal', fields: [field], fallback: true })),
    });
  }
  return sections;
}

/** 行是否可见：行内**任一**字段的 `when` 成立即可。
 *  反过来的话，一行里只要有一个字段因为条件隐藏，整行就消失——那不是用户想要的。 */
export function rowVisible(row, values) {
  return (row.fields || []).some((field) => matchWhen(field.when, values));
}

/** 区块是否可见：`group.when` 成立，且（banner 除外）至少有一行可见。
 *  `banner` 没有字段，它的存在本身就是条件成立的提示。 */
export function sectionVisible(section, values) {
  if (!matchWhen(section.when, values)) return false;
  if (section.kind === 'banner') return true;
  return (section.rows || []).some((row) => rowVisible(row, values));
}

/** `buildLayout` + `values` 的纯函数组合（测试与"当前应该看到什么"的对照口径）。 */
export function visibleSections(sections, values) {
  return (sections || [])
    .filter((section) => sectionVisible(section, values))
    .map((section) => ({
      ...section,
      rows: (section.rows || [])
        .filter((row) => rowVisible(row, values))
        .map((row) => ({
          ...row,
          fields: (row.fields || []).filter((field) => matchWhen(field.when, values)),
        })),
    }));
}

/** 租约资源 → 面板上的短名：`instrument` → `整机`，`channel:ch1` → `CH1`。 */
export function leaseLabel(resource) {
  const text = String(resource ?? '');
  if (!text) return '未知资源';
  if (text === 'instrument') return '整机';
  if (text.startsWith('channel:')) return text.slice('channel:'.length).toUpperCase();
  return text;
}

/** 把租约列表按"整机 / 分通道"分组。
 *
 *  为什么要分组而不是平铺：整机被占是"谁都别碰"，通道被占是"这一路别碰"，
 *  两种提示的严重程度完全不同；混在一个列表里，用户会以为整机也忙。
 */
export function summarizeOccupancy(occupancy) {
  const instrument = [];
  const channels = new Map();
  for (const lease of Array.isArray(occupancy) ? occupancy : []) {
    if (!lease || typeof lease !== 'object') continue;
    const resource = String(lease.resource ?? '');
    if (resource === 'instrument' || !resource.startsWith('channel:')) {
      instrument.push(lease);
      continue;
    }
    const name = leaseLabel(resource);
    if (!channels.has(name)) channels.set(name, []);
    channels.get(name).push(lease);
  }
  return { instrument, channels };
}

/** 租约的一行文字：`owner · 剩余 42s`。 */
export function leaseDetail(lease) {
  const owner = lease?.owner || lease?.actor || '未知';
  const mode = lease?.mode === 'shared' ? '共享' : '独占';
  const remaining = Number(lease?.remaining_s);
  const ttl = Number.isFinite(remaining) ? ` · 剩余 ${Math.max(0, Math.round(remaining))}s` : '';
  return `${owner}（${mode}）${ttl}`;
}

/**
 * 规范里的说明文本支持 `**强调**`（`power.json` 的拓扑说明在用）。
 *
 * 拆成片段而不是交给 markdown 解析器：面板禁止 `innerHTML`，而片段化之后
 * 只需要 `textContent` + `<strong>`，天然免疫注入。
 */
export function splitEmphasis(text) {
  const parts = [];
  String(text ?? '').split('**').forEach((chunk, index) => {
    if (!chunk) return;
    parts.push({ text: chunk, strong: index % 2 === 1 });
  });
  return parts;
}

/** 错误 → 一行用户可读文本。`error.hint` **原样**带上（409 资源冲突的处置建议
 *  在 hint 里，复述或改写等于把最有用的那句话丢掉）。 */
export function errorMessage(error) {
  const message = String(error?.message ?? error ?? '未知错误');
  const hint = typeof error?.hint === 'string' ? error.hint.trim() : '';
  if (!hint || hint === message) return message;
  return `${message} — ${hint}`;
}

// ================================================================== 组件
export class InstrumentPanel {
  /**
   * @param {object} options
   * @param {import('./api.js').ConsoleApi} options.api
   * @param {object} options.instrument describe 返回的单个仪器对象
   * @param {(msg: string, kind?: string) => void} options.toast
   * @param {(instrumentId: string, result: object) => void} options.onChanged 写成功后回调
   */
  constructor({ api, instrument, toast, onChanged }) {
    this.api = api;
    this.toast = toast;
    this.onChanged = onChanged || (() => {});
    this.desc = instrument;
    this.controls = new Map();   // fieldKey -> { apply(value), el, field }
    this.sections = [];          // [{ el, kind, when, rows: [{ el, fields: [key] }] }]
    this.pending = new Set();
    this.root = this.#build();
    this.updateValues(instrument.values || {}, {
      source: instrument.state_source,
      ageS: instrument.state_age_s,
      health: instrument.health,
    });
  }

  /** 规范/占用变化时才重建；纯值变化走 `updateValues()`（不丢输入焦点）。 */
  setDescription(instrument) {
    const rebuilt = instrument.id !== this.desc.id || instrument.class !== this.desc.class;
    this.desc = instrument;
    if (rebuilt) {
      this.controls.clear();
      this.sections.length = 0;
      const fresh = this.#build();
      this.root.replaceWith(fresh);
      this.root = fresh;
    } else {
      this.#renderMeta();
    }
    this.updateValues(instrument.values || {}, {
      source: instrument.state_source,
      ageS: instrument.state_age_s,
      health: instrument.health,
    });
  }

  // ------------------------------------------------------------ 结构
  #build() {
    this.sections.length = 0;
    this.metaSignature = null;   // 新 DOM，签名作废
    const container = h('div.panel', { dataset: { instrument: this.desc.id } });

    // 元信息块（备注 / 占用 / 耦合提示）单独一层：占用随租约变化，值不随它变
    this.metaEl = h('div.panel__meta');
    this.#renderMeta();
    container.appendChild(this.metaEl);

    for (const section of buildLayout(this.desc.groups || [], this.desc.fields || [])) {
      const built = section.kind === 'banner' ? this.#buildBanner(section) : this.#buildCard(section);
      this.sections.push({ el: built.el, kind: section.kind, when: section.when, rows: built.rows });
      container.appendChild(built.el);
    }

    const actions = this.#buildActions();
    if (actions) container.appendChild(actions);
    return container;
  }

  #renderMeta() {
    // 占用/备注是**低频**变化，而 `setDescription()` 会被每次 describe 刷新调到
    // （SSE 一有改动就来一次）。签名没变就不碰 DOM——重建一个完全相同的块
    // 除了让浏览器白算一次布局，没有任何好处。
    const signature = JSON.stringify(this.desc.occupancy || []);
    if (signature === this.metaSignature) return;
    this.metaSignature = signature;

    const nodes = [];
    const sharingNote = this.desc.sharing?.note || '';
    const { instrument, channels } = summarizeOccupancy(this.desc.occupancy);
    if (instrument.length) {
      nodes.push(h('div.panel__occupancy', { dataset: { scope: 'instrument' }, title: sharingNote },
        h('span.occupancy__tag', { text: '整机占用' }),
        ...instrument.map((lease) => h('span.occupancy__item', {
          text: leaseDetail(lease), title: lease.purpose || '',
        }))));
    }
    for (const [name, leases] of channels) {
      nodes.push(h('div.panel__occupancy', { dataset: { scope: 'channel' }, title: sharingNote },
        h('span.occupancy__tag', { text: name }),
        ...leases.map((lease) => h('span.occupancy__item', {
          text: leaseDetail(lease), title: lease.purpose || '',
        }))));
    }
    this.metaEl.replaceChildren(...nodes);
  }

  #emphasisNodes(text) {
    return splitEmphasis(text).map((part) => (part.strong ? h('strong', { text: part.text }) : part.text));
  }

  #buildBanner(section) {
    const el = h('section.banner', {
      role: 'note',
      dataset: { group: section.id, accent: section.accent || 'warn' },
    });
    el.appendChild(h('span.banner__title', { text: section.title }));
    if (section.description) {
      el.appendChild(h('p.banner__text', {}, ...this.#emphasisNodes(section.description)));
    }
    return { el, rows: [] };
  }

  #buildCard(section) {
    const el = h('section.card', {
      dataset: { group: section.id, kind: section.kind, accent: section.accent || 'none' },
    });
    const rows = [];

    // inline 是"裸网格"，连标题栏都不要；card 才有。
    const wantHead = section.kind !== 'inline' && (section.title || section.switchField);
    if (wantHead) {
      el.appendChild(h('header.card__head', {},
        h('span.card__accent'),
        h('span.card__title', { text: section.title, title: section.title }),
        section.subtitle ? h('span.card__subtitle', { text: section.subtitle, title: section.subtitle }) : null,
        h('span.card__spacer'),
        // 输出开关长在标题栏上（一个通道一个），不占一行
        section.switchField ? this.#buildFieldCell(section.switchField, { inHead: true }) : null,
      ));
    }

    const body = h('div.card__rows');
    for (const row of section.rows) {
      const rowEl = h('div.card__row', { dataset: { emphasis: row.emphasis } });
      if (row.label) rowEl.appendChild(h('span.card__row-label', { text: row.label }));
      else rowEl.dataset.label = '0';
      const cells = h('div.card__cells');
      for (const field of row.fields) cells.appendChild(this.#buildFieldCell(field));
      rowEl.appendChild(cells);
      body.appendChild(rowEl);
      // 存 **Field 对象**而不是 key：`rowVisible()` 要读 `field.when`，
      // 存 key 的话每个字段的条件都会静默失效（`'x'.when` 是 undefined → 恒真）
      rows.push({ el: rowEl, fields: row.fields });
    }
    el.appendChild(body);
    return { el, rows };
  }

  #buildActions() {
    const actions = this.desc.actions || [];
    if (!actions.length) return null;
    const row = h('div.panel__actions');
    for (const action of actions) row.appendChild(this.#buildActionButton(action));
    return row;
  }

  #buildActionButton(action) {
    const button = h('button.btn', {
      type: 'button',
      text: action.label || action.id,
      title: action.help || '',
    });
    if (action.dangerous) button.classList.add('btn--danger');
    // **没有 window.confirm**：确认门在总线/驱动（`confirm_required` → 409），
    // 前端再问一遍只会让两处语义打架。
    button.addEventListener('click', () => this.#runAction(action, button));
    return button;
  }

  /** 一个字段的完整单元（标签 + 控件）。标题栏开关走 `inHead` 时只出控件。 */
  #buildFieldCell(field, { inHead = false } = {}) {
    const el = h('div.field', {
      dataset: {
        key: field.key,
        widget: field.widget,
        span: FIELD_SPANS.has(field.span) ? field.span : 'auto',
        align: field.align || '',
      },
      title: field.help || '',
    });
    if (field.dangerous) el.dataset.danger = '1';
    if (!field.writable && field.widget !== 'gauge') el.dataset.readonly = '1';

    const control = h('div.field__control');
    const apply = this.#buildControl(field, control);
    if (inHead) {
      el.dataset.inline = '1';
    } else {
      el.appendChild(h('div.field__label', { title: field.help || field.label || field.key },
        h('span.field__name', { text: field.short || field.label || field.key }),
        field.unit ? h('span.field__unit', { text: field.unit }) : null));
    }
    el.appendChild(control);
    this.controls.set(field.key, { apply, el, field });
    return el;
  }

  /** @returns {(value: any) => void} 把值灌进控件的唯一入口（焦点安全由它保证） */
  #buildControl(field, control) {
    switch (field.widget) {
      case 'switch': {
        const button = h('button.switch', {
          type: 'button',
          role: 'switch',
          'aria-checked': 'false',
          'aria-label': field.label || field.key,
          title: field.help || '',
        });
        button.addEventListener('click', () => this.#write(field, button.dataset.on !== '1'));
        control.appendChild(button);
        return (value) => {
          const on = value === true || value === 1 || value === '1';
          button.dataset.on = on ? '1' : '0';
          button.setAttribute('aria-checked', on ? 'true' : 'false');
        };
      }

      case 'select': {
        const select = h('select', { 'aria-label': field.label || field.key });
        for (const option of field.options || []) {
          const value = typeof option === 'string' ? option : option.value;
          const text = typeof option === 'string' ? option : (option.label || option.value);
          select.appendChild(h('option', { value, text }));
        }
        select.addEventListener('change', () => this.#write(field, select.value));
        control.appendChild(select);
        return (value) => {
          if (value == null) return;
          const text = String(value);
          // 设备回读可能是选项表里没有的短格式（`CHAN1` vs `Channel1`）：
          // 补一个选项而不是把当前值丢掉（丢掉在面板上表现为"选空白"）
          if (![...select.options].some((option) => option.value === text)) {
            select.appendChild(h('option', { value: text, text: `${text}（设备回读）` }));
          }
          if (select.value !== text) select.value = text;
        };
      }

      case 'number': {
        const input = h('input', {
          type: 'number',
          'aria-label': field.label || field.key,
          min: field.min ?? undefined,
          max: field.max ?? undefined,
          step: field.step ?? 'any',
          inputmode: 'decimal',
        });
        let timer = 0;
        const commit = () => {
          clearTimeout(timer);
          const raw = input.value.trim();
          if (raw === '') return;
          const value = Number(raw);
          if (Number.isNaN(value)) {
            this.toast(`${field.label || field.key}：不是合法数字`, 'err');
            return;
          }
          this.#write(field, value);
        };
        input.addEventListener('change', commit);
        input.addEventListener('keydown', (event) => {
          if (event.key === 'Enter') {
            event.preventDefault();
            commit();
            input.blur();
          } else if (event.key === 'Escape') {
            input.blur();
          }
        });
        input.addEventListener('input', () => {
          clearTimeout(timer);
          timer = setTimeout(commit, WRITE_DEBOUNCE_MS * 4);
        });
        control.appendChild(input);
        return (value) => {
          if (value == null || value === '') {
            input.value = '';
            input.placeholder = '—';
            return;
          }
          if (document.activeElement === input) return;   // 正在编辑，别抢
          const text = formatInputValue(value, field);
          if (input.value !== text) input.value = text;
        };
      }

      case 'text': {
        const input = h('input', { type: 'text', 'aria-label': field.label || field.key });
        let timer = 0;
        input.addEventListener('input', () => {
          clearTimeout(timer);
          timer = setTimeout(() => this.#write(field, input.value), WRITE_DEBOUNCE_MS);
        });
        control.appendChild(input);
        return (value) => {
          if (document.activeElement === input) return;
          input.value = value == null ? '' : String(value);
        };
      }

      case 'gauge': {
        const value = h('span.value', { text: '—' });
        const fill = h('div.gauge__fill');
        control.appendChild(h('div.gauge', {}, value, h('div.gauge__track', {}, fill)));
        return (raw) => {
          const text = formatFieldValue(raw, field);
          value.textContent = text === '' ? '—' : text;
          value.dataset.empty = text === '' ? '1' : '0';
          // 仪表条只是"有没有量"的形状提示；量程未知时用 |value| 的 sigmoid 归一
          const num = Number(raw);
          const pct = Number.isFinite(num) ? Math.min(100, Math.abs(num) * 8) : 0;
          fill.style.width = `${pct}%`;
        };
      }

      case 'action': {
        const button = h('button.btn', {
          type: 'button',
          text: field.label || field.key,
          title: field.help || '',
        });
        if (field.dangerous) button.classList.add('btn--danger');
        button.addEventListener('click', () => this.#write(field, true));
        control.appendChild(button);
        return () => {};
      }

      case 'readonly':
      default: {
        const value = h('span.value.value--ro', { text: '—' });
        control.appendChild(value);
        return (raw) => {
          const text = formatFieldValue(raw, field);
          value.textContent = text === '' ? '—' : text;
          value.dataset.empty = text === '' ? '1' : '0';
        };
      }
    }
  }

  // ------------------------------------------------------------ 数据
  updateValues(values, meta = {}) {
    this.lastValues = values || {};
    for (const [key, control] of this.controls) {
      control.apply(this.lastValues[key]);
      control.el.dataset.stale = meta.health?.stale ? '1' : '0';
    }
    // 可见性必须**每次值变化都重算**：拓扑（TRAC/SERI/PARA）、通道开关都会
    // 让横幅/行整块出现或消失，而结构是不重建的
    this.#applyVisibility(this.lastValues);
    if (meta.ageS != null) this.root.dataset.ageS = String(Math.round(meta.ageS));
    if (meta.source) this.root.dataset.source = meta.source;
  }

  #applyVisibility(values) {
    for (const section of this.sections) {
      section.el.hidden = !sectionVisible(section, values);
      // 行**无条件**重算：区块隐藏时若跳过，行会保留上一次的 hidden，
      // 区块重新显示的那一帧就会闪出本该隐藏的行
      for (const row of section.rows) row.el.hidden = !rowVisible(row, values);
    }
  }

  markChanged(keys) {
    const changed = new Set(keys || []);
    for (const [key, control] of this.controls) {
      if (!changed.has(key)) continue;
      control.el.dataset.changed = '1';
      setTimeout(() => { control.el.dataset.changed = '0'; }, 4000);
    }
  }

  // ------------------------------------------------------------ 写
  async #write(field, value) {
    if (this.pending.has(field.key)) return;
    this.pending.add(field.key);
    const control = this.controls.get(field.key);
    if (control) control.el.dataset.pending = '1';
    try {
      const result = await this.api.writeField(this.desc.id, field.key, value, 'human');
      this.#handleResult(result);
      this.markChanged((result.changes || []).map((change) => change.key));
    } catch (error) {
      this.toast(`${field.short || field.label || field.key} 写入失败：${errorMessage(error)}`, 'err');
      this.#restore(field);
    } finally {
      this.pending.delete(field.key);
      if (control) control.el.dataset.pending = '0';
    }
  }

  async #runAction(action, button) {
    button.disabled = true;
    try {
      const result = await this.api.runAction(this.desc.id, action.id, null, 'human');
      this.#handleResult(result);
    } catch (error) {
      this.toast(`执行 ${action.label || action.id} 失败：${errorMessage(error)}`, 'err');
    } finally {
      button.disabled = false;
    }
  }

  #handleResult(result) {
    const warnings = result.warnings || [];
    if (warnings.length) {
      this.toast(`告警 ${warnings.length} 条：${warnings[0]}`, 'warn');
    }
    // **不在这里 updateValues**：`result.state_after` 是**嵌套**快照
    // （`channels.ch1.scale_v_div`），而本组件只认字段 key。父级会调
    // `refreshOne()` 走 `/state` 拿摊平后的 `values` —— 那才是唯一正确的来源，
    // 两份渲染数据迟早不一致。
    this.onChanged(this.desc.id, result);
  }

  #restore(field) {
    this.updateValues(this.lastValues || {}, { health: { stale: true } });
    const control = this.controls.get(field.key);
    if (control) control.el.dataset.changed = '0';
  }
}

