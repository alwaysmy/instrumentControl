#!/usr/bin/env node
/** 面板**纯逻辑**离线断言（不碰浏览器、不碰仪器）。
 *
 * 用法：`node TEST_SCRIPTS/instrument_console/verify_console_panel.mjs`
 * 退出码非零 = 有 FAIL。
 *
 * 为什么只测这些：`panel.js` 里真正会错、且**肉眼发现不了**的只有三块——
 *
 *  1. 数值格式（尾零该不该留、SI 词头选哪一档）；
 *  2. `when` 可见性（AND、类型宽松、行/区块的两级判定）；
 *  3. 行解析（标题栏开关不能被重复渲染、规范没写 rows 时字段不能消失）。
 *
 * 真实 DOM 的错法是"事件没接上""样式没生效"，那属于人工验收；把它们塞进 node
 * 只会得到一堆假绿的断言。
 */

import assert from 'node:assert/strict';
import { readFileSync, readdirSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import path from 'node:path';

import {
  buildLayout,
  errorMessage,
  formatFieldValue,
  formatInputValue,
  leaseDetail,
  leaseLabel,
  matchWhen,
  rowVisible,
  sectionVisible,
  siFormat,
  splitEmphasis,
  summarizeOccupancy,
  trimTrailingZeros,
  visibleSections,
} from '../../instrument_console/web/panel.js';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..', '..');
const WEB = path.join(ROOT, 'instrument_console', 'web');

let passed = 0;
const failed = [];

function check(name, fn) {
  try {
    fn();
    passed += 1;
    console.log(`  PASS  ${name}`);
  } catch (error) {
    failed.push(name);
    const detail = String(error?.message ?? error).split('\n').join('\n        ');
    console.log(`  FAIL  ${name}\n        ${detail}`);
  }
}

function section(title) {
  console.log(`\n${title}`);
}

/** 造一个最小可用的字段（只带被测代码会读的键）。 */
function field(key, extra = {}) {
  return { key, label: key, widget: 'readonly', group: 'g', when: {}, ...extra };
}

// ================================================================ 1. 定点
section('1. 尾零与定点小数（`format: fixed` 必须保留尾零）');
check('trimTrailingZeros 只动小数部分', () => {
  assert.equal(trimTrailingZeros('12.0000'), '12');
  assert.equal(trimTrailingZeros('12.5000'), '12.5');
  assert.equal(trimTrailingZeros('12'), '12');
  assert.equal(trimTrailingZeros('0.0000'), '0');
  assert.equal(trimTrailingZeros('-0.0000'), '0', '负零要归一成 0，否则看着像笔误');
  assert.equal(trimTrailingZeros('100'), '100', '整数部分不能被吃掉');
  assert.equal(trimTrailingZeros('-1.2500'), '-1.25');
});

check('fixed 按 decimals 保留尾零（4 位半的表不能显示成 2 位）', () => {
  assert.equal(formatFieldValue(12, { format: 'fixed', decimals: 4 }), '12.0000');
  assert.equal(formatFieldValue(12.5, { format: 'fixed', decimals: 2 }), '12.50');
  assert.equal(formatFieldValue(0, { format: 'fixed', decimals: 2 }), '0.00');
  assert.equal(formatFieldValue(5.6, { format: 'fixed', decimals: 0 }), '6');
  assert.equal(formatFieldValue(-0.0001, { format: 'fixed', decimals: 3 }), '-0.000');
  assert.equal(formatFieldValue(1e-9, { format: 'fixed', decimals: 9 }), '0.000000001');
});

check('auto 走通用：有 decimals 取整去零，没有按量级', () => {
  assert.equal(formatFieldValue(12, { format: 'auto', decimals: 4 }), '12', 'auto 省略尾零');
  assert.equal(formatFieldValue(12.5, { format: 'auto', decimals: 4 }), '12.5');
  assert.equal(formatFieldValue(12, { format: 'auto' }), '12.000', '没有 decimals 时按量级');
  assert.equal(formatFieldValue(0.5, { format: 'auto' }), '0.5000');
  assert.equal(formatFieldValue(1234, { format: 'auto' }), '1234.0');
});

check('空值与非数值原样（`读不到` 不能变成 `读到 0`）', () => {
  assert.equal(formatFieldValue(null, { format: 'fixed', decimals: 2 }), '');
  assert.equal(formatFieldValue(undefined, { format: 'fixed', decimals: 2 }), '');
  assert.equal(formatFieldValue('', { format: 'fixed', decimals: 2 }), '');
  assert.equal(formatFieldValue('   ', { format: 'fixed', decimals: 2 }), '');
  assert.equal(formatFieldValue('****', { format: 'fixed', decimals: 2 }), '****');
  assert.equal(formatFieldValue('设备未回读', { format: 'si' }), '设备未回读');
  assert.equal(formatFieldValue(NaN, { format: 'fixed', decimals: 2 }), 'NaN');
});

// ================================================================ 2. SI
section('2. 工程记数法（`format: si`）');
check('按 3 的整数倍幂选词头，尾数定点', () => {
  assert.equal(siFormat(1, 3), '1.000', '10^0 档不带词头也不留尾空格');
  assert.equal(siFormat(1e-6, 3), '1.000 µ');
  assert.equal(siFormat(1e-9, 3), '1.000 n');
  assert.equal(siFormat(1e-3, 3), '1.000 m');
  assert.equal(siFormat(1e3, 3), '1.000 k');
  assert.equal(siFormat(1e9, 3), '1.000 G');
  assert.equal(siFormat(100e6, 6), '100.000000 M');
  assert.equal(siFormat(-1e-3, 3), '-1.000 m');
  assert.equal(siFormat(0, 3), '0.000');
  assert.equal(siFormat(0.000001, 3), '1.000 µ');
});

check('四舍五入进到 1000 时必须再挪一档（不能出现 "1000.000 m"）', () => {
  assert.equal(siFormat(999999.9, 3), '1.000 M');
  assert.equal(siFormat(0.0009999999, 3), '1.000 m');
  assert.equal(siFormat(999.999, 3), '999.999', '没进位的不许动');
});

check('si 的非数值透传', () => {
  assert.equal(siFormat('abc', 3), 'abc');
  assert.equal(siFormat(Number.POSITIVE_INFINITY, 3), 'Infinity');
});

check('可写字段用纯数字字面量喂 number 输入框（`1.000 µ` 会被浏览器清空）', () => {
  assert.equal(formatInputValue(0.000001, { format: 'si', decimals: 6 }), '0.000001');
  assert.equal(formatInputValue(1.5, { format: 'fixed', decimals: 2 }), '1.50');
  assert.equal(formatInputValue(12, { format: 'auto' }), '12', 'auto 不能补尾零（输入框里那是噪音）');
  assert.equal(formatInputValue(null, { format: 'fixed', decimals: 2 }), '');
  assert.equal(formatInputValue('****', { format: 'fixed', decimals: 2 }), '');
});

// ================================================================ 3. when
section('3. `when` 可见性（多键 AND）');
check('单键命中 / 不命中', () => {
  assert.equal(matchWhen({ output_mode: ['TRAC', 'SERI'] }, { output_mode: 'TRAC' }), true);
  assert.equal(matchWhen({ output_mode: ['TRAC', 'SERI'] }, { output_mode: 'PARA' }), false);
  assert.equal(matchWhen({ output_mode: ['TRAC'] }, { output_mode: 'NORM' }), false);
});

check('多键是 AND，不是 OR', () => {
  const when = { output_mode: ['TRAC'], 'ch1.enabled': [true] };
  assert.equal(matchWhen(when, { output_mode: 'TRAC', 'ch1.enabled': true }), true);
  assert.equal(matchWhen(when, { output_mode: 'TRAC', 'ch1.enabled': false }), false,
    '任一键不成立整条不成立');
  assert.equal(matchWhen(when, { output_mode: 'NORM', 'ch1.enabled': true }), false);
});

check('缺键 = 不成立（不能因为没读到就假设显示）', () => {
  assert.equal(matchWhen({ output_mode: ['TRAC'] }, {}), false);
  assert.equal(matchWhen({ output_mode: ['TRAC'] }, { other: 'TRAC' }), false);
  assert.equal(matchWhen({ output_mode: ['TRAC'] }, null), false);
});

check('空/缺省条件恒真', () => {
  assert.equal(matchWhen({}, { any: 1 }), true);
  assert.equal(matchWhen(null, { any: 1 }), true);
  assert.equal(matchWhen(undefined, null), true);
});

check('标量条件等价于单元素列表（手写规范少敲两层括号）', () => {
  assert.equal(matchWhen({ output_mode: 'TRAC' }, { output_mode: 'TRAC' }), true);
  assert.equal(matchWhen({ output_mode: 'TRAC' }, { output_mode: 'NORM' }), false);
  assert.equal(matchWhen({ output_mode: [] }, { output_mode: 'TRAC' }), false, '空条件列表恒假');
});

check('类型宽松：设备回读 "1" 与规范里的 1 同值', () => {
  assert.equal(matchWhen({ 'ch1.enabled': [1] }, { 'ch1.enabled': '1' }), true);
  assert.equal(matchWhen({ 'ch1.enabled': ['1'] }, { 'ch1.enabled': 1 }), true);
  assert.equal(matchWhen({ n: [0] }, { n: '0' }), true);
});

check('布尔与字符串/数字**不**互相等价（`关` 不能被判成 `开`）', () => {
  assert.equal(matchWhen({ 'ch1.enabled': [false] }, { 'ch1.enabled': '0' }), false);
  assert.equal(matchWhen({ 'ch1.enabled': [true] }, { 'ch1.enabled': 1 }), false);
  assert.equal(matchWhen({ 'ch1.enabled': [true] }, { 'ch1.enabled': true }), true);
});

check('空串不参与数值等价（Number("") 是 0，会把"没读到"判成 0）', () => {
  assert.equal(matchWhen({ n: [0] }, { n: '' }), false);
  assert.equal(matchWhen({ n: [''] }, { n: 0 }), false);
});

// ================================================================ 4. 行解析
section('4. `buildLayout`：卡片 → 行 → 字段');
const fields = [
  field('ch1.enabled', { group: 'ch1', widget: 'switch' }),
  field('ch1.voltage_v', { group: 'ch1', label: '电压', short: 'CH1 设定电压' }),
  field('ch1.measured_v', { group: 'ch1', label: '电压' }),
  field('ch1.spare', { group: 'ch1', label: '备用' }),
  field('output_mode', { group: 'mode' }),
  field('stray', { group: 'nowhere' }),
];
const groups = [
  {
    id: 'ch1', label: 'CH1', order: 20, kind: 'card', title: 'CH1', subtitle: '0–32 V',
    switch: 'ch1.enabled', accent: 'ch1',
    rows: [
      { label: '设定', fields: ['ch1.voltage_v'] },
      { label: '回读', fields: ['ch1.measured_v'], emphasis: 'strong' },
      // 标题栏开关被误写进行里：必须去重
      { label: '开关', fields: ['ch1.enabled'] },
    ],
  },
  { id: 'mode', label: '输出模式', order: 10, kind: 'card', title: '输出模式', rows: [{ label: '拓扑', fields: ['output_mode'] }] },
  { id: 'topology_trac', label: '跟踪', order: 50, kind: 'banner', title: '跟踪（TRAC）', description: 'CH2 跟随 **等值负压**', when: { output_mode: ['TRAC'] } },
];

check('按 order 排序，banner 与 card 都有 kind/title', () => {
  const layout = buildLayout(groups, fields);
  // `nowhere` 是故意留的孤儿 group（规范里没声明）→ 归入统一的 `__orphan__` 区
  assert.deepEqual(layout.map((item) => item.id), ['mode', 'ch1', 'topology_trac', '__orphan__']);
  assert.equal(layout[0].kind, 'card');
  assert.equal(layout[2].kind, 'banner');
  assert.equal(layout[2].title, '跟踪（TRAC）');
  assert.equal(layout[1].subtitle, '0–32 V');
  assert.equal(layout[1].accent, 'ch1');
});

check('标题栏开关被摘出行（不许重复渲染）', () => {
  const layout = buildLayout(groups, fields);
  const ch1 = layout.find((item) => item.id === 'ch1');
  assert.equal(ch1.switchField.key, 'ch1.enabled');
  const rowKeys = ch1.rows.flatMap((row) => row.fields.map((item) => item.key));
  assert.ok(!rowKeys.includes('ch1.enabled'), `开关不能出现在行里：${rowKeys}`);
  assert.deepEqual(rowKeys, ['ch1.voltage_v', 'ch1.measured_v', 'ch1.spare']);
});

check('行标签 / 强调程度 / 字段对象都保留', () => {
  const ch1 = buildLayout(groups, fields).find((item) => item.id === 'ch1');
  assert.equal(ch1.rows[0].label, '设定');
  assert.equal(ch1.rows[0].emphasis, 'normal');
  assert.equal(ch1.rows[1].emphasis, 'strong');
  assert.equal(ch1.rows[1].fields[0].key, 'ch1.measured_v');
  assert.equal(ch1.rows[1].fields[0].label, '电压');
});

check('规范没写 rows 时兜底成"一字段一行"（不能丢字段）', () => {
  const layout = buildLayout(
    [{ id: 'g', label: 'G', order: 0 }],
    [field('a', { group: 'g' }), field('b', { group: 'g' })],
  );
  assert.equal(layout.length, 1);
  assert.deepEqual(layout[0].rows.map((row) => row.fields[0].key), ['a', 'b']);
  assert.ok(layout[0].rows.every((row) => row.fallback), '兜底行要标出来');
});

check('rows 里漏掉的字段也要兜底出来', () => {
  const layout = buildLayout(
    [{ id: 'g', label: 'G', order: 0, rows: [{ label: 'A', fields: ['a'] }] }],
    [field('a', { group: 'g' }), field('b', { group: 'g' })],
  );
  const keys = layout[0].rows.flatMap((row) => row.fields.map((item) => item.key));
  assert.deepEqual(keys, ['a', 'b']);
});

check('行的字段属于别的 group 时丢弃（跨卡片渲染会显示两个同控件）', () => {
  const layout = buildLayout(
    [{ id: 'g', label: 'G', order: 0, rows: [{ label: 'A', fields: ['a', 'b'] }] }],
    [field('a', { group: 'g' }), field('b', { group: 'other' })],
  );
  const keys = layout[0].rows.flatMap((row) => row.fields.map((item) => item.key));
  assert.deepEqual(keys, ['a'], '别人的字段不能画进来');
});

check('规范里没声明的 group 单独成区（宁可难看也不静默丢字段）', () => {
  const layout = buildLayout([], [field('orphan', { group: 'ghost' })]);
  assert.equal(layout.length, 1);
  assert.equal(layout[0].id, '__orphan__');
  assert.equal(layout[0].rows[0].fields[0].key, 'orphan');
});

check('空输入不炸', () => {
  assert.deepEqual(buildLayout(undefined, undefined), []);
  assert.deepEqual(buildLayout([], []), []);
});

// ================================================================ 5. 可见性
section('5. 两级可见性（行 / 区块）');
check('行内任一字段可见即整行可见', () => {
  const row = {
    fields: [
      field('a', { when: { mode: ['X'] } }),
      field('b', { when: { mode: ['Y'] } }),
    ],
  };
  assert.equal(rowVisible(row, { mode: 'X' }), true);
  assert.equal(rowVisible(row, { mode: 'Y' }), true);
  assert.equal(rowVisible(row, { mode: 'Z' }), false);
});

check('卡片：所有行都不可见时整块消失；banner 只看 group.when', () => {
  const card = {
    kind: 'card',
    when: {},
    rows: [{ fields: [field('a', { when: { mode: ['X'] } })] }],
  };
  assert.equal(sectionVisible(card, { mode: 'X' }), true);
  assert.equal(sectionVisible(card, { mode: 'Z' }), false);

  const banner = { kind: 'banner', when: { output_mode: ['TRAC'] }, rows: [] };
  assert.equal(sectionVisible(banner, { output_mode: 'TRAC' }), true, 'banner 没有字段，靠 when 显示');
  assert.equal(sectionVisible(banner, { output_mode: 'NORM' }), false);
});

check('group.when 不成立时整块消失（连字段可见也不行）', () => {
  const card = {
    kind: 'card',
    when: { output_mode: ['SERI'] },
    rows: [{ fields: [field('a')] }],
  };
  assert.equal(sectionVisible(card, { output_mode: 'SERI' }), true);
  assert.equal(sectionVisible(card, { output_mode: 'NORM' }), false);
});

check('visibleSections：TRAC 拓扑下只留下跟踪横幅', () => {
  const layout = buildLayout(groups, fields);
  const tracing = visibleSections(layout, { output_mode: 'TRAC', 'ch1.enabled': true });
  assert.deepEqual(tracing.map((item) => item.id), ['mode', 'ch1', 'topology_trac', '__orphan__']);
  const normal = visibleSections(layout, { output_mode: 'NORM' });
  assert.ok(!normal.some((item) => item.id === 'topology_trac'), 'NORM 下三个拓扑横幅都不显示');
});

check('visibleSections 会把隐藏字段从行里剔掉', () => {
  const layout = buildLayout(
    [{ id: 'g', label: 'G', order: 0, rows: [{ label: 'R', fields: ['a', 'b'] }] }],
    [field('a', { group: 'g' }), field('b', { group: 'g', when: { mode: ['X'] } })],
  );
  const shown = visibleSections(layout, { mode: 'Y' });
  assert.deepEqual(shown[0].rows[0].fields.map((item) => item.key), ['a']);
});

// ================================================================ 6. 占用
section('6. 占用提示（lease）');
const leases = [
  { resource: 'instrument', owner: 'agent-a', mode: 'exclusive', remaining_s: 30 },
  { resource: 'channel:ch1', owner: 'agent-b', mode: 'exclusive', remaining_s: 42 },
  { resource: 'channel:ch2', owner: 'agent-c', mode: 'shared', remaining_s: 5 },
];

check('整机与分通道分开分组（严重程度不同）', () => {
  const { instrument, channels } = summarizeOccupancy(leases);
  assert.equal(instrument.length, 1);
  assert.equal(instrument[0].owner, 'agent-a');
  assert.deepEqual([...channels.keys()], ['CH1', 'CH2']);
  assert.equal(channels.get('CH1')[0].owner, 'agent-b');
});

check('容错：非数组 / 空项 / 未知资源都不炸', () => {
  assert.deepEqual(summarizeOccupancy(null).instrument, []);
  assert.deepEqual(summarizeOccupancy('nope').instrument, []);
  const { instrument } = summarizeOccupancy([null, undefined, 42, { resource: '' }]);
  assert.equal(instrument.length, 1, '未知资源按整机处理（宁可报警也不要静默）');
});

check('资源短名', () => {
  assert.equal(leaseLabel('instrument'), '整机');
  assert.equal(leaseLabel('channel:ch1'), 'CH1');
  assert.equal(leaseLabel('channel:ch12'), 'CH12');
  assert.equal(leaseLabel(''), '未知资源');
  assert.equal(leaseLabel(undefined), '未知资源');
  assert.equal(leaseLabel('weird:thing'), 'weird:thing');
});

check('租约一行文字', () => {
  assert.equal(leaseDetail({ owner: 'agent-a', mode: 'exclusive', remaining_s: 42 }),
    'agent-a（独占） · 剩余 42s');
  assert.equal(leaseDetail({ owner: 'x', mode: 'shared', remaining_s: 1.4 }),
    'x（共享） · 剩余 1s');
  assert.equal(leaseDetail({ owner: 'x' }), 'x（独占）', '没有剩余时间就不写');
  assert.equal(leaseDetail({}), '未知（独占）');
});

// ================================================================ 7. 文案
section('7. 说明文本与错误文本');
check('`**强调**` 拆片（禁止 innerHTML，只能走 textContent + <strong>）', () => {
  assert.deepEqual(splitEmphasis('CH2 跟随 **等值负压**——正常'), [
    { text: 'CH2 跟随 ', strong: false },
    { text: '等值负压', strong: true },
    { text: '——正常', strong: false },
  ]);
  assert.deepEqual(splitEmphasis('无强调'), [{ text: '无强调', strong: false }]);
  assert.deepEqual(splitEmphasis(''), []);
  assert.deepEqual(splitEmphasis(null), []);
});

check('error.hint **原样**带上（409 资源冲突的处置建议就在 hint 里）', () => {
  assert.equal(errorMessage(new Error('写入失败')), '写入失败');
  assert.equal(
    errorMessage({ message: '资源被占用', hint: '先释放 agent-a 的 ch1 租约，或等它过期' }),
    '资源被占用 — 先释放 agent-a 的 ch1 租约，或等它过期',
  );
  assert.equal(errorMessage({ message: 'x', hint: '' }), 'x');
  assert.equal(errorMessage({ message: 'x', hint: 'x' }), 'x', 'hint 与 message 相同时不重复');
  assert.equal(errorMessage(null), '未知错误');
});

// ================================================================ 8. 静态约束
section('8. 静态约束（源码级）');
const panelSource = readFileSync(path.join(WEB, 'panel.js'), 'utf8');
const cssSource = readFileSync(path.join(WEB, 'app.css'), 'utf8');

/** 去掉注释再查禁用词：文件头**必须**能把"为什么禁止 innerHTML / window.confirm"
 *  写清楚，把这些说明当成违规等于逼后来的人删掉理由。 */
function stripComments(source) {
  return source
    .replace(/\/\*[\s\S]*?\*\//g, ' ')
    .replace(/(^|[^:])\/\/.*$/gm, '$1');
}
const panelCode = stripComments(panelSource);

check('panel.js 里没有 window.confirm（确认门在总线/驱动）', () => {
  assert.ok(!/window\.confirm|\bconfirm\(/.test(panelCode), '前端二次确认已移除');
});

check('panel.js 里没有 innerHTML（面板值来自仪器回读）', () => {
  assert.ok(!/innerHTML/.test(panelCode), '禁止 innerHTML');
});

check('panel.js 里没有仪器 id 字面量（规范驱动，不是 if-else 驱动）', () => {
  const stems = readdirSync(path.join(ROOT, 'instrument_console', 'spec', 'instruments'))
    .filter((name) => name.endsWith('.json'))
    .map((name) => name.slice(0, -'.json'.length));
  assert.ok(stems.length > 0, '实例规范目录为空，检查路径');
  const hard = stems.filter((stem) => new RegExp(`['"]${stem}['"]`).test(panelSource));
  assert.deepEqual(hard, [], `panel.js 里写死了仪器：${hard}`);
});

check('CSS 里有 hidden 规则（`.banner`/`.card__row` 自己声明了 display，会盖掉 UA 默认）', () => {
  assert.ok(/\.panel \[hidden\]\s*\{[^}]*display:\s*none/.test(cssSource), '缺 `.panel [hidden]`');
});

check('CSS 里数字用 tabular-nums，只读/可写有视觉区分，跨度规则齐全', () => {
  assert.ok(/font-variant-numeric:\s*tabular-nums/.test(cssSource), '缺 tabular-nums（位数不齐无法比大小）');
  assert.ok(/\[data-readonly="1"\]/.test(cssSource), '缺只读样式');
  for (const span of ['auto', 'half', 'third', 'full']) {
    assert.ok(cssSource.includes(`[data-span="${span}"]`), `缺 data-span=${span} 的跨度规则`);
  }
  assert.ok(/@container \(max-width:\s*250px\)/.test(cssSource), '缺窄侧栏折叠');
});

// ================================================================ 汇总
const total = passed + failed.length;
console.log(`\n${'='.repeat(64)}`);
if (failed.length) {
  console.log(`FAIL  ${passed}/${total} 通过，${failed.length} 项失败：`);
  for (const name of failed) console.log(`  - ${name}`);
  process.exitCode = 1;
} else {
  console.log(`PASS  ${passed}/${total} 全部通过`);
  process.exitCode = 0;
}
