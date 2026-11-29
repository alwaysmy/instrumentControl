#!/usr/bin/env node
/** 拆分树的**不变量**离线断言（纯逻辑，不碰浏览器、不碰仪器）。
 *
 * 用法：`node TEST_SCRIPTS/instrument_console/verify_console_layout.mjs`
 * 退出码非零 = 有 FAIL。
 *
 * 为什么这个套件只测 `layout-tree.js`：拆分/塌缩的错法全是"树结构错了"，而树是纯
 * 数据。把它放到浏览器里测，等于用截图去证明一个数组的长度——能测的层次越高越好，
 * 但**最低那一层必须自己测**。渲染层（`layout-dom.js`）的错法不在这里兜：它是
 * "事件没接上"和"样式没生效"，那属于人工验收。
 *
 * 随机用例用**固定种子**（mulberry32）：失败必须能原地复现，`Math.random()` 出
 * 一次红然后下次就绿是审计意义上最坏的情况。
 */

import assert from 'node:assert/strict';
import { LayoutTree } from '../../instrument_console/web/layout-tree.js';

/** 份额和的容差。规格是 < 1e-6；浮点除法实际能做到 1e-16 量级。 */
const SIZE_TOL = 1e-6;
const ZONES = ['left', 'right', 'top', 'bottom'];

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

/** 固定种子的 PRNG（mulberry32）：同一份代码跑出来的随机序列恒定。 */
function makeRandom(seed) {
  let state = seed >>> 0;
  return () => {
    state = (state + 0x6d2b79f5) >>> 0;
    let t = state;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

function countLeaves(node) {
  if (node.type === 'leaf') return 1;
  return node.children.reduce((sum, child) => sum + countLeaves(child), 0);
}

function collectSplits(node, out = []) {
  if (node.type === 'split') {
    out.push(node);
    for (const child of node.children) collectSplits(child, out);
  }
  return out;
}

/** 六条不变量一次全查。
 *
 *  `allowShellRoot` 只放行"构造出来的空壳"：根 split 有一个孩子。这个状态**只能**
 *  由构造函数产生——任何一次 closeLeaf 之后都必须消失（否则界面上会留一块空容器，
 *  而且它的分割条没有意义）。所以关闭用例里显式传 false。 */
function assertTree(tree, { allowShellRoot = true, label = '树' } = {}) {
  const ids = new Set();

  const walk = (node, parent, depth) => {
    assert.ok(node && typeof node === 'object', `${label}：节点必须是对象`);
    assert.equal(typeof node.id, 'string', `${label}：节点 id 必须是字符串`);
    assert.ok(node.id.length > 0, `${label}：节点 id 不能为空`);
    assert.ok(!ids.has(node.id), `${label}：id 重复 —— ${node.id}`);
    ids.add(node.id);
    assert.ok(depth < 200, `${label}：树深超过 200，可能有环`);

    if (node.type === 'leaf') {
      assert.ok(
        node.instrument === null || typeof node.instrument === 'string',
        `${label}：leaf.instrument 必须是 string|null（拿到 ${typeof node.instrument}）`,
      );
      return;
    }

    assert.equal(node.type, 'split', `${label}：未知节点类型 ${JSON.stringify(node.type)}`);
    assert.ok(
      node.direction === 'row' || node.direction === 'column',
      `${label}：split.direction 非法（${JSON.stringify(node.direction)}）`,
    );
    assert.ok(Array.isArray(node.children) && node.children.length > 0, `${label}：split 至少要有一个孩子`);
    assert.ok(Array.isArray(node.sizes), `${label}：split.sizes 必须是数组`);
    assert.equal(node.sizes.length, node.children.length, `${label}：sizes 长度必须等于 children 长度`);

    let sum = 0;
    for (const size of node.sizes) {
      assert.ok(Number.isFinite(size) && size > 0, `${label}：份额必须是正的有限数（拿到 ${size}）`);
      sum += size;
    }
    assert.ok(Math.abs(sum - 1) < SIZE_TOL, `${label}：份额和必须为 1（拿到 ${sum}）`);

    const isShell = allowShellRoot && parent === null && node.children.length === 1;
    assert.ok(
      node.children.length >= 2 || isShell,
      `${label}：非空壳 split 必须有 >= 2 个孩子（拿到 ${node.children.length}）`,
    );

    for (const child of node.children) walk(child, node, depth + 1);
  };

  walk(tree.root, null, 0);

  // leaves 是 DFS 的 leaf 视图，必须与树一致（否则渲染层会少画一块）
  const leaves = tree.leaves;
  assert.equal(leaves.length, countLeaves(tree.root), `${label}：leaves 数量与树不一致`);
  assert.ok(leaves.every((leaf) => leaf.type === 'leaf'), `${label}：leaves 里混进了 split`);
  // activeId 必须指向真实存在的 leaf —— 渲染层靠它画高亮，指向空会让"当前面板"消失
  assert.ok(
    leaves.some((leaf) => leaf.id === tree.activeId),
    `${label}：activeId(${tree.activeId}) 必须指向存在的 leaf`,
  );
}

// ================================================================ 用例

section('1. 默认构造与基本形状');
check('空树 = 1 个 leaf 的空壳，instrument 为 null', () => {
  const tree = new LayoutTree(null);
  assert.ok(tree.root, 'root 不能为空');
  assert.equal(tree.root.type, 'split', '空壳根必须是 split（第一次拆分要有个父节点可插）');
  assert.equal(tree.root.direction, 'row');
  assert.deepEqual(tree.root.sizes, [1]);
  assert.equal(tree.root.children.length, 1);
  assert.equal(tree.leaves.length, 1);
  assert.equal(tree.leaves[0].instrument, null);
  assert.equal(tree.activeId, tree.leaves[0].id);
  assertTree(tree);
});

check('find 能返回 parent/index，根节点 parent 为 null、index 为 -1', () => {
  const tree = new LayoutTree(null);
  tree.splitLeaf(tree.activeId, 'right', 'psu');
  const leaf = tree.leaves[0];
  const hit = tree.find(leaf.id);
  assert.ok(hit, 'find 必须命中');
  assert.equal(hit.node.id, leaf.id);
  assert.equal(hit.parent.id, tree.root.id);
  assert.equal(hit.index, 0);

  const rootHit = tree.find(tree.root.id);
  assert.equal(rootHit.parent, null);
  assert.equal(rootHit.index, -1);

  assert.equal(tree.find('不存在'), null);
  assert.equal(tree.find(''), null);
});

section('2. splitLeaf：四个方向、方向不匹配时包一层、50/50 分额');
check('left/right 进 row 父、top/bottom 进 column 父，且新 leaf 数恰好 +1', () => {
  for (const zone of ZONES) {
    const tree = new LayoutTree(null);
    const first = tree.activeId;
    const before = tree.leaves.length;
    const freshId = tree.splitLeaf(first, zone, 'psu');
    assert.ok(freshId, `${zone}：必须返回新 leaf 的 id`);
    assert.equal(tree.leaves.length, before + 1, `${zone}：split 后 leaf 数必须 +1`);
    assertTree(tree, { label: `${zone} 拆分后` });

    const hit = tree.find(freshId);
    assert.equal(hit.node.instrument, 'psu', `${zone}：新 leaf 必须带上仪器 id`);
    assert.equal(
      hit.parent.direction,
      zone === 'left' || zone === 'right' ? 'row' : 'column',
      `${zone}：父 split 的方向必须是 ${zone === 'left' || zone === 'right' ? 'row' : 'column'}`,
    );
    // 落点必须真的在那一侧
    const firstIndex = hit.parent.children.findIndex((child) => child.id === first);
    const newIndex = hit.parent.children.findIndex((child) => child.id === freshId);
    const shouldBeBefore = zone === 'left' || zone === 'top';
    assert.equal(newIndex === firstIndex + (shouldBeBefore ? -1 : 1), true, `${zone}：新 leaf 插错了边`);
    assert.ok(Math.abs(hit.parent.sizes[firstIndex] - 0.5) < SIZE_TOL, `${zone}：目标 leaf 应剩一半份额`);
    assert.ok(Math.abs(hit.parent.sizes[newIndex] - 0.5) < SIZE_TOL, `${zone}：新 leaf 应拿一半份额`);
    assert.equal(tree.activeId, freshId, `${zone}：拆分后焦点应落在新 leaf（VSCode 行为）`);
  }
});

check('父 split 方向不同时先包一层同方向的 split，且总份额不变', () => {
  const tree = new LayoutTree(null);
  const first = tree.activeId;
  tree.splitLeaf(first, 'right', 'sds');       // root(row)[first, sds]
  const sdsId = tree.leaves[1].id;
  const rootBefore = tree.root;
  const totalBefore = rootBefore.sizes.reduce((a, b) => a + b, 0);

  const freshId = tree.splitLeaf(sdsId, 'bottom', 'psu');   // 在 sds 下面插 → 必须是 column
  const wrapperHit = tree.find(sdsId);
  assert.equal(wrapperHit.parent.type, 'split');
  assert.equal(wrapperHit.parent.direction, 'column', "上下关系必须落在 column split 里");
  assert.deepEqual(wrapperHit.parent.sizes, [0.5, 0.5], '包出来的 split 内部分 50/50');
  assert.equal(wrapperHit.parent.children[0].id, sdsId, 'bottom 投放：原 leaf 在上');
  assert.equal(wrapperHit.parent.children[1].id, freshId, 'bottom 投放：新 leaf 在下');
  // 外层（root）的结构没被翻动
  assert.equal(tree.root.id, rootBefore.id, '外层 split 不应被替换');
  assert.ok(Math.abs(tree.root.sizes.reduce((a, b) => a + b, 0) - totalBefore) < SIZE_TOL);
  assertTree(tree);
});

check('splitLeaf 对非法 zone / 不存在的 id 返回 null 且不改树', () => {
  const tree = new LayoutTree(null);
  const snapshot = JSON.stringify(tree.serialize());
  assert.equal(tree.splitLeaf(tree.activeId, 'center', 'psu'), null, 'center 不是拆分方向（那是换仪器）');
  assert.equal(tree.splitLeaf(tree.activeId, 'diagonal', 'psu'), null);
  assert.equal(tree.splitLeaf('不存在', 'left', 'psu'), null);
  assert.equal(JSON.stringify(tree.serialize()), snapshot, '失败时不能改动树');
});

section('3. closeLeaf：减一、塌缩、最后一个关不掉');
check('closeLeaf 后 leaf 数恰好 -1，且不留 1 个孩子的 split', () => {
  const tree = new LayoutTree(null);
  const a = tree.activeId;
  const b = tree.splitLeaf(a, 'right', 'sds');
  const c = tree.splitLeaf(b, 'right', 'mho');
  assert.equal(tree.leaves.length, 3);
  assertTree(tree);

  assert.equal(tree.closeLeaf(b), true, '关闭中间的 leaf 必须成功');
  assert.equal(tree.leaves.length, 2, 'close 后 leaf 数必须 -1');
  assertTree(tree, { allowShellRoot: false, label: '关闭后' });
  // 只剩 A、C 两个，父 split 仍是 row 且没有残留空壳
  assert.equal(tree.root.type, 'split');
  assert.equal(tree.root.children.length, 2);
  assert.deepEqual(tree.root.children.map((child) => child.id), [a, c]);
});

check('父 split 只剩 1 个孩子时塌缩（子节点顶替父节点，包括根）', () => {
  const tree = new LayoutTree(null);
  const a = tree.activeId;
  const b = tree.splitLeaf(a, 'right', 'sds');
  assert.equal(tree.root.children.length, 2);
  assert.equal(tree.closeLeaf(b), true);
  // 关掉 B 之后根 split 只剩 A → 根退化成 leaf
  assert.equal(tree.root.type, 'leaf', '根 split 只剩一个孩子时必须塌缩成 leaf');
  assert.equal(tree.root.id, a);
  assert.equal(tree.leaves.length, 1);
  assertTree(tree, { allowShellRoot: false, label: '塌缩到根' });
});

check('嵌套塌缩：关掉里层的一个 leaf 只影响里层', () => {
  const tree = new LayoutTree(null);
  const a = tree.activeId;
  const b = tree.splitLeaf(a, 'right', 'sds');
  const c = tree.splitLeaf(b, 'bottom', 'mho');   // B 上面 B、下面 C
  assert.equal(tree.leaves.length, 3);
  assert.equal(tree.closeLeaf(c), true);
  assert.equal(tree.leaves.length, 2, '里层塌缩后只剩两个 leaf');
  assert.equal(tree.find(b).node.type, 'leaf', '里层 split 只剩 B 时必须塌缩成 leaf');
  assert.equal(tree.find(a).parent.id, tree.root.id, 'A 仍在根 split 下');
  assertTree(tree, { allowShellRoot: false, label: '嵌套塌缩' });
});

check('最后一个 leaf 关不掉（返回 false 且树不变）', () => {
  const tree = new LayoutTree(null);
  const only = tree.activeId;
  const snapshot = JSON.stringify(tree.serialize());
  assert.equal(tree.closeLeaf(only), false, '最后一个 leaf 必须拒绝关闭');
  assert.equal(JSON.stringify(tree.serialize()), snapshot, '拒绝时不能改动树');
  assert.equal(tree.closeLeaf('不存在'), false);
});

check('关掉焦点 leaf 后 activeId 自动落到相邻 leaf', () => {
  const tree = new LayoutTree(null);
  const a = tree.activeId;
  const b = tree.splitLeaf(a, 'right', 'sds');   // 焦点在 b
  assert.equal(tree.activeId, b);
  assert.equal(tree.closeLeaf(b), true);
  assert.equal(tree.activeId, a, '焦点必须落到幸存的那个 leaf');
});

section('4. resize：增量、clamp 到 0.08、和恒为 1');
check('拖动增量落到两个相邻份额上，和恒为 1', () => {
  const tree = new LayoutTree(null);
  const a = tree.activeId;
  tree.splitLeaf(a, 'right', 'sds');
  const splitId = tree.root.id;
  assert.equal(tree.resize(splitId, 0, 0.2), true);
  assert.ok(Math.abs(tree.root.sizes[0] - 0.7) < SIZE_TOL, `应为 0.7，实际 ${tree.root.sizes[0]}`);
  assert.ok(Math.abs(tree.root.sizes[1] - 0.3) < SIZE_TOL, `应为 0.3，实际 ${tree.root.sizes[1]}`);
  assertTree(tree, { allowShellRoot: false });
});

check('clamp 到最小 0.08（拖到底也不把面板压成 0 宽）', () => {
  const tree = new LayoutTree(null);
  tree.splitLeaf(tree.activeId, 'right', 'sds');
  const splitId = tree.root.id;
  assert.equal(tree.resize(splitId, 0, -10), true);
  assert.ok(Math.abs(tree.root.sizes[0] - 0.08) < SIZE_TOL, `小的一侧应停在 0.08，实际 ${tree.root.sizes[0]}`);
  assert.ok(Math.abs(tree.root.sizes[1] - 0.92) < SIZE_TOL);
  assert.equal(tree.resize(splitId, 0, 10), true);
  assert.ok(Math.abs(tree.root.sizes[1] - 0.08) < SIZE_TOL, `另一侧同样受 0.08 保护，实际 ${tree.root.sizes[1]}`);
  assertTree(tree, { allowShellRoot: false });
});

check('resize 的非法入参返回 false 且不改树', () => {
  const tree = new LayoutTree(null);
  tree.splitLeaf(tree.activeId, 'right', 'sds');
  const splitId = tree.root.id;
  const snapshot = JSON.stringify(tree.serialize());
  assert.equal(tree.resize(splitId, 5, 0.1), false, 'index 越界');
  assert.equal(tree.resize(splitId, -1, 0.1), false, 'index 为负');
  assert.equal(tree.resize(splitId, 0.5, 0.1), false, 'index 非整数');
  assert.equal(tree.resize(splitId, 0, NaN), false, 'delta 非有限数');
  assert.equal(tree.resize('不存在', 0, 0.1), false, 'split 不存在');
  assert.equal(JSON.stringify(tree.serialize()), snapshot, '拒绝时不能改动树');
});

check('normalize 幂等：已经归一的树再归一化不改一个字节', () => {
  const tree = new LayoutTree(null);
  tree.splitLeaf(tree.activeId, 'right', 'sds');
  tree.splitLeaf(tree.root.children[1].id, 'bottom', 'mho');
  const before = JSON.stringify(tree.serialize());
  tree.normalize();
  tree.normalize();
  assert.equal(JSON.stringify(tree.serialize()), before, 'serialize/deserialize 往返不能被浮点除法搓掉最后一位');
});

check('手工改坏的份额能被 normalize 拉回合法（和 = 1）', () => {
  const tree = new LayoutTree(null);
  tree.splitLeaf(tree.activeId, 'right', 'sds');
  tree.root.sizes = [2, 2];
  tree.normalize();
  assert.ok(Math.abs(tree.root.sizes[0] - 0.5) < SIZE_TOL);
  assert.ok(Math.abs(tree.root.sizes[1] - 0.5) < SIZE_TOL);
  tree.root.sizes = [-1, 3];
  tree.normalize();
  assertTree(tree, { allowShellRoot: false, label: '非法份额被修复后' });
});

section('5. 序列化往返');
check('serialize → deserialize → serialize 深比较等价（含嵌套与份额）', () => {
  const tree = new LayoutTree(null);
  const a = tree.activeId;
  const b = tree.splitLeaf(a, 'right', 'sds');
  tree.splitLeaf(b, 'bottom', 'mho');
  tree.splitLeaf(a, 'top', 'psu');
  tree.resize(tree.root.id, 0, 0.13);
  tree.focus(b);
  assertTree(tree, { allowShellRoot: false });

  const payload = tree.serialize();
  // 必须是纯 JSON：宿主要把它塞进 localStorage
  assert.equal(JSON.stringify(payload), JSON.stringify(JSON.parse(JSON.stringify(payload))));
  const revived = LayoutTree.deserialize(JSON.parse(JSON.stringify(payload)));
  assert.deepEqual(revived.serialize(), payload, '往返后必须逐字段等价');
  assert.equal(revived.activeId, tree.activeId, 'activeId 也要还原');
});

check('serialize 返回的是快照：改它不会影响活树', () => {
  const tree = new LayoutTree(null);
  tree.splitLeaf(tree.activeId, 'right', 'sds');
  const payload = tree.serialize();
  payload.root.children[0].instrument = '被改坏';
  payload.root.sizes[0] = 0.99;
  assert.notEqual(tree.root.children[0].instrument, '被改坏', '活树不能被外部改动污染');
  assertTree(tree, { allowShellRoot: false });
});

check('deserialize 容错：任何一处不合法都回退到默认单 leaf', () => {
  const bad = [
    null,
    undefined,
    'garbage',
    42,
    {},
    { type: 'leaf' },                                                  // 没有 id → 补 id（合法）
    { type: 'split', direction: 'diagonal', children: [] },            // 方向非法
    { type: 'split', direction: 'row', children: [] },                 // 没有孩子
    { type: 'split', direction: 'row', children: [{ type: 'nope', id: 'x' }] },
  ];
  for (const payload of bad) {
    const tree = LayoutTree.deserialize(payload);
    assertTree(tree, { label: `容错输入 ${JSON.stringify(payload)}` });
    assert.ok(tree.leaves.length >= 1, '回退后至少有一个 leaf');
  }
  // 结构合法但没有 sizes → 等分，不是回退整棵
  const salvaged = LayoutTree.deserialize({
    type: 'split', id: 's-x', direction: 'row', sizes: 'nope',
    children: [{ type: 'leaf', id: 'l-a', instrument: 'psu' }, { type: 'leaf', id: 'l-b', instrument: 'sds' }],
  });
  assert.equal(salvaged.leaves.length, 2, '结构合法时只修份额，不整棵丢弃');
  assert.deepEqual(salvaged.root.sizes, [0.5, 0.5]);
  assert.equal(salvaged.leaves[0].instrument, 'psu');
});

check('deserialize 遇到重复 id 会重新编号（否则 DOM 定位会串）', () => {
  const tree = LayoutTree.deserialize({
    type: 'split', id: 'dup', direction: 'row', sizes: [0.5, 0.5],
    children: [{ type: 'leaf', id: 'dup', instrument: 'psu' }, { type: 'leaf', id: 'dup', instrument: 'sds' }],
  });
  const ids = tree.leaves.map((leaf) => leaf.id);
  assert.equal(new Set(ids).size, ids.length, 'leaf id 必须唯一');
  assertTree(tree, { label: '重编号后' });
});

check('deserialize 接受裸根节点（老版本只存了 root）', () => {
  const tree = LayoutTree.deserialize({ type: 'leaf', id: 'l-only', instrument: 'psu' });
  assert.equal(tree.root.type, 'leaf');
  assert.equal(tree.root.instrument, 'psu');
  assert.equal(tree.activeId, 'l-only');
});

section('6. movePane：中心互换、边投放搬走');
check('center 投放 = 互换两台仪器的槽位，不动结构', () => {
  const tree = new LayoutTree(null);
  const a = tree.activeId;
  tree.setInstrument(a, 'psu');
  const b = tree.splitLeaf(a, 'right', 'sds');
  const leafCount = tree.leaves.length;
  assert.equal(tree.movePane(a, b, 'center'), true);
  assert.equal(tree.find(a).node.instrument, 'sds');
  assert.equal(tree.find(b).node.instrument, 'psu');
  assert.equal(tree.leaves.length, leafCount, '互换不应改变结构');
  assertTree(tree, { allowShellRoot: false });
});

check('边投放 = 在目标边上新开一块并摘掉源槽位（净 leaf 数不变）', () => {
  const tree = new LayoutTree(null);
  const a = tree.activeId;
  tree.setInstrument(a, 'psu');
  const b = tree.splitLeaf(a, 'right', 'sds');
  const leafCount = tree.leaves.length;
  assert.equal(tree.movePane(a, b, 'right'), true);
  assert.equal(tree.leaves.length, leafCount, '搬走一个槽位、新开一个，净数不变');
  const instruments = tree.leaves.map((leaf) => leaf.instrument);
  assert.deepEqual(instruments, ['sds', 'psu'], '源槽位被摘掉，psu 落在 sds 右边');
  assertTree(tree, { allowShellRoot: false });
});

check('movePane 对自己 / 不存在的 id 返回 false', () => {
  const tree = new LayoutTree(null);
  const a = tree.activeId;
  tree.splitLeaf(a, 'right', 'sds');
  assert.equal(tree.movePane(a, a, 'right'), false);
  assert.equal(tree.movePane(a, '不存在', 'right'), false);
  assert.equal(tree.movePane(null, a, 'right'), false);
});

section('7. 随机 fuzz：200 次 split / close / resize，每步断言全部不变量');
check('200 轮随机操作后树仍然合法，且 leaf 数始终与操作对得上', () => {
  const random = makeRandom(0x5eed1234);
  const tree = new LayoutTree(null);
  tree.splitLeaf(tree.activeId, 'right', 'psu');   // 先把空壳撑开
  assertTree(tree);
  const stats = { split: 0, close: 0, resize: 0 };
  let maxLeaves = tree.leaves.length;

  for (let round = 0; round < 200; round += 1) {
    const before = tree.leaves.length;
    const roll = random();
    if (roll < 0.45 || before <= 1) {
      const target = tree.leaves[Math.floor(random() * tree.leaves.length)];
      const zone = ZONES[Math.floor(random() * ZONES.length)];
      const freshId = tree.splitLeaf(target.id, zone, `inst-${round}`);
      assert.ok(freshId, `第 ${round} 轮 splitLeaf 必须成功`);
      stats.split += 1;
      assert.equal(tree.leaves.length, before + 1, `第 ${round} 轮：split 后 leaf 数必须 +1`);
      assert.equal(tree.activeId, freshId, `第 ${round} 轮：焦点应落在新 leaf`);
    } else if (roll < 0.75) {
      const target = tree.leaves[Math.floor(random() * tree.leaves.length)];
      assert.equal(tree.closeLeaf(target.id), true, `第 ${round} 轮 closeLeaf 必须成功`);
      stats.close += 1;
      assert.equal(tree.leaves.length, before - 1, `第 ${round} 轮：close 后 leaf 数必须 -1`);
    } else {
      const splits = collectSplits(tree.root);
      const split = splits[Math.floor(random() * splits.length)];
      if (split && split.children.length >= 2) {
        const index = Math.floor(random() * (split.children.length - 1));
        tree.resize(split.id, index, (random() - 0.5) * 0.4);
        stats.resize += 1;
      }
    }

    maxLeaves = Math.max(maxLeaves, tree.leaves.length);
    assertTree(tree, { allowShellRoot: false, label: `第 ${round} 轮` });
  }

  // 三种操作都真的被随机到了（否则这个 fuzz 是假绿）
  assert.ok(stats.split > 20, `split 覆盖不足：${stats.split}`);
  assert.ok(stats.close > 10, `close 覆盖不足：${stats.close}`);
  assert.ok(stats.resize > 5, `resize 覆盖不足：${stats.resize}`);
  assert.ok(maxLeaves > 5, `树没有真正长起来：最多 ${maxLeaves} 个 leaf`);

  // fuzz 结束后仍然可序列化往返
  const payload = tree.serialize();
  assert.deepEqual(LayoutTree.deserialize(JSON.parse(JSON.stringify(payload))).serialize(), payload);
  console.log(`        运行统计：split ${stats.split} · close ${stats.close} · resize ${stats.resize} · 峰值 leaf ${maxLeaves}`);
});

check('把 fuzz 的树关到只剩一个 leaf 也必须合法（塌缩链完整）', () => {
  const random = makeRandom(0xc0ffee);
  const tree = new LayoutTree(null);
  tree.splitLeaf(tree.activeId, 'right', 'psu');
  for (let round = 0; round < 60; round += 1) {
    const leaves = tree.leaves;
    const target = leaves[Math.floor(random() * leaves.length)];
    tree.splitLeaf(target.id, ZONES[Math.floor(random() * ZONES.length)], `x-${round}`);
  }
  assert.ok(tree.leaves.length > 30);
  while (tree.leaves.length > 1) {
    const victim = tree.leaves[Math.floor(random() * tree.leaves.length)];
    assert.equal(tree.closeLeaf(victim.id), true, '非最后一个 leaf 必须关得掉');
    assertTree(tree, { allowShellRoot: false, label: `关到 ${tree.leaves.length} 个` });
  }
  assert.equal(tree.leaves.length, 1);
  assert.equal(tree.root.type, 'leaf', '关到最后一个时根必须已塌缩成 leaf');
  assert.equal(tree.closeLeaf(tree.activeId), false, '最后一个关不掉');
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
