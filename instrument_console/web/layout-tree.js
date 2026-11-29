/** 无限嵌套拆分布局的**纯逻辑**树（VSCode / Blender 式）。
 *
 * ## 为什么单独成一个文件、且零 DOM 依赖
 *
 * 拆分 / 塌缩 / 归一化错一个分支，表现出来就是"关掉一个面板后另一个面板莫名变小"
 * 或者"拖到边角时整棵树结构坏掉"——这类缺陷在浏览器里靠肉眼几乎测不出来，而一旦
 * 混进渲染代码就只能靠手点。树是**纯数据 + 纯方法**，就能在 node 里跑 200 次随机
 * split/close 把不变量钉死（`TEST_SCRIPTS/instrument_console/verify_console_layout.mjs`）。
 * 这条边界和 `instrument_console/core/` 不 import 设备库是同一个理由：能测的东西
 * 才敢改。
 *
 * ## 节点形状（只有两种，没有第三种状态）
 *
 *     { type: 'leaf',  id, instrument: string|null }
 *     { type: 'split', id, direction: 'row'|'column', sizes: number[], children: Node[] }
 *
 * - `direction` 的语义是 **flex-direction**，不是"分割线方向"：`row` = 左右排
 *   （竖分割条），`column` = 上下排（横分割条）。选这个语义是为了让 `sizes` 能直接
 *   落到 `flex-grow` 上，渲染层不用再做一次方向映射（少一次映射少一处能写反的地方）。
 * - `sizes` 是**归一化权重**（和恒为 1、长度恒等于 `children.length`），不是像素：
 *   容器尺寸由宿主（侧边栏 / 全屏 / iframe）决定，布局必须按比例缩放。
 *
 * ## 根节点可以是 leaf，非根 split 恒有 ≥2 个孩子
 *
 * 只剩 1 个孩子的 split 是"塌缩失败"的中间态：渲染出来就是一个空容器白吃一块空间，
 * 而且它的分割条没有意义。所以 `closeLeaf` 塌缩到根时，根本身退化成那个幸存 leaf。
 * **唯一例外**是 `new LayoutTree()` 造出来的空壳（一个 `sizes:[1]` 的 split 套一个
 * 空 leaf）—— 它就是为了让"第一次 split"有个父节点可插，任何一次关闭之后就不存在了。
 */

/** 拖动分割条时单个子节点能压到的最小份额。
 *  0.08 而不是 0：比例到 0 之后分割条就再也抓不回来了（用户点不中一个 0 像素宽的面板）。 */
const MIN_SIZE = 0.08;

/** 判定"份额和已经是 1"的阈值。
 *  `normalize()` 必须幂等，否则 `serialize()` → `deserialize()` 往返会被浮点除法
 *  搓掉最后一位，深比较就假失败了。 */
const SIZE_EPS = 1e-12;

/** 反序列化的深度/规模上限：`localStorage` 里的内容可能是上一版代码写的、
 *  也可能被人手改坏。宁可回退到单 leaf，也不要让一棵病树把渲染栈打爆。 */
const MAX_DEPTH = 48;
const MAX_NODES = 512;

/** 全局自增序号：id 只在**本页面生命周期**内需要唯一（它就是个 DOM 定位句柄），
 *  不承担跨会话身份，所以不需要 UUID。已关闭节点的 id 不复用——留着当墓碑，
 *  免得"关掉 A 再拆出个 A"时旧的事件处理器认错节点。 */
let idSequence = 0;

function mintId(prefix, used) {
  for (;;) {
    idSequence += 1;
    const id = prefix + idSequence.toString(36);
    if (!used || !used.has(id)) return id;
  }
}

function clamp(value, low, high) {
  if (value < low) return low;
  if (value > high) return high;
  return value;
}

function normalizeInstrument(value) {
  return typeof value === 'string' && value ? value : null;
}

/** 份额表规整：长度不对或含非法值就退回等分，否则按和归一。
 *  **和已在 1 附近时原样返回**（见 `SIZE_EPS` 的理由）。 */
function normalizeSizes(raw, count) {
  if (!(count > 0)) return [];
  let values = null;
  if (Array.isArray(raw) && raw.length === count) {
    const mapped = raw.map((item) => Number(item));
    if (mapped.every((item) => Number.isFinite(item) && item > 0)) values = mapped;
  }
  if (!values) return new Array(count).fill(1 / count);
  let sum = 0;
  for (const value of values) sum += value;
  if (!(sum > 0) || !Number.isFinite(sum)) return new Array(count).fill(1 / count);
  if (Math.abs(sum - 1) < SIZE_EPS) return values;
  return values.map((value) => value / sum);
}

/** 从任意输入重建一个合法节点；任何一处不合法就整棵放弃（返回 null）。
 *  部分修复比整棵回退更坏：半棵树会渲染出一个既有面板又缺一块的界面，
 *  用户以为仪器丢了。 */
function normalizeNode(raw, used, depth) {
  if (!raw || typeof raw !== 'object' || depth > MAX_DEPTH) return null;
  if (raw.type === 'leaf') {
    return { type: 'leaf', id: takeId(raw.id, 'l', used), instrument: normalizeInstrument(raw.instrument) };
  }
  if (raw.type !== 'split') return null;
  if (raw.direction !== 'row' && raw.direction !== 'column') return null;
  const rawChildren = raw.children;
  if (!Array.isArray(rawChildren) || !rawChildren.length || rawChildren.length > MAX_NODES) return null;
  const children = [];
  for (const child of rawChildren) {
    const node = normalizeNode(child, used, depth + 1);
    if (!node) return null;
    children.push(node);
  }
  return {
    type: 'split',
    id: takeId(raw.id, 's', used),
    direction: raw.direction,
    sizes: normalizeSizes(raw.sizes, children.length),
    children,
  };
}

function takeId(raw, prefix, used) {
  if (typeof raw === 'string' && raw && !used.has(raw)) {
    used.add(raw);
    return raw;
  }
  const id = mintId(prefix, used);
  used.add(id);
  return id;
}

/** 序列化用的深拷贝：交给宿主的必须是**快照**，否则宿主一改就把活树改坏了。 */
function cloneNode(node) {
  if (node.type === 'leaf') return { type: 'leaf', id: node.id, instrument: node.instrument };
  return {
    type: 'split',
    id: node.id,
    direction: node.direction,
    sizes: node.sizes.slice(),
    children: node.children.map(cloneNode),
  };
}

export class LayoutTree {
  #root;
  #activeId;
  #used;

  /** @param {object|null} root 上一版 `serialize()` 的结果（或裸节点）；null = 空壳 */
  constructor(root = null) {
    this.#used = new Set();
    this.#root = null;
    this.#activeId = null;
    const restored = root ? normalizeNode(root, this.#used, 0) : null;
    this.#root = restored || this.#createShell();
    this.#activeId = this.leaves[0]?.id ?? null;
  }

  // ---------------------------------------------------------------- 读

  get root() { return this.#root; }

  /** 深度优先的 leaf 数组（**引用**，改 `instrument` 会直接落到树上）。 */
  get leaves() {
    const out = [];
    const walk = (node) => {
      if (node.type === 'leaf') { out.push(node); return; }
      for (const child of node.children) walk(child);
    };
    walk(this.#root);
    return out;
  }

  /** 当前焦点 leaf 的 id。焦点所在的 leaf 被关掉后由 `closeLeaf` 重新指派，
   * 这里再兜一次底——宿主可能直接改树，getter 不能假设自己一定被维护过。 */
  get activeId() {
    const leaves = this.leaves;
    if (!leaves.length) return null;
    if (!leaves.some((leaf) => leaf.id === this.#activeId)) this.#activeId = leaves[0].id;
    return this.#activeId;
  }

  /** @returns {{node: object, parent: object|null, index: number}|null} */
  find(id) {
    if (!id) return null;
    const walk = (node, parent, index) => {
      if (node.id === id) return { node, parent, index };
      if (node.type !== 'split') return null;
      for (let i = 0; i < node.children.length; i += 1) {
        const hit = walk(node.children[i], node, i);
        if (hit) return hit;
      }
      return null;
    };
    return walk(this.#root, null, -1);
  }

  // ---------------------------------------------------------------- 改

  setInstrument(id, instrumentId) {
    const hit = this.find(id);
    if (!hit || hit.node.type !== 'leaf') return false;
    hit.node.instrument = normalizeInstrument(instrumentId);
    return true;
  }

  /** 把 `id` 这个 leaf 拆成两半，新 leaf 落在 `zone` 那一侧。
   *
   * @param {string} id
   * @param {'left'|'right'|'top'|'bottom'} zone
   * @param {string|null} newInstrument
   * @returns {string|null} 新 leaf 的 id；zone/id 不合法时 null
   *
   * 方向与父 split 不一致时**先包一层**同方向的 split（VSCode 行为）：
   * 一个左右排的父容器里放不下"上下"关系，只能给目标 leaf 造一个新父容器。
   * 反过来若直接改父容器的 direction，会把同级的其它面板一起翻转——那不是用户
   * 拖放时看到的手势。
   */
  splitLeaf(id, zone, newInstrument = null) {
    const direction = zone === 'left' || zone === 'right' ? 'row'
      : zone === 'top' || zone === 'bottom' ? 'column'
        : null;
    if (!direction) return null;
    const hit = this.find(id);
    if (!hit || hit.node.type !== 'leaf') return null;

    const leaf = hit.node;
    const insertBefore = zone === 'left' || zone === 'top';
    const fresh = { type: 'leaf', id: takeId(null, 'l', this.#used), instrument: normalizeInstrument(newInstrument) };

    if (hit.parent && hit.parent.direction === direction) {
      const parent = hit.parent;
      const index = hit.index;
      // 从目标 leaf 的份额里分一半出去：新老各占一半（50/50），总份额不变
      const share = parent.sizes[index] / 2;
      const at = insertBefore ? index : index + 1;
      parent.sizes[index] = share;
      parent.sizes.splice(at, 0, share);
      parent.children.splice(at, 0, fresh);
    } else {
      const wrapper = {
        type: 'split',
        id: takeId(null, 's', this.#used),
        direction,
        sizes: [0.5, 0.5],
        children: insertBefore ? [fresh, leaf] : [leaf, fresh],
      };
      if (hit.parent) hit.parent.children[hit.index] = wrapper;
      else this.#root = wrapper;
    }
    this.normalize();
    this.#activeId = fresh.id;
    return fresh.id;
  }

  /** 关掉一个 leaf。
   *
   * @returns {boolean} 真的关掉了才会 true（**最后一个 leaf 关不掉**——关掉之后
   *   界面上就没有任何能接收拖放的容器了，等于把用户锁在外面）
   */
  closeLeaf(id) {
    const hit = this.find(id);
    if (!hit || hit.node.type !== 'leaf') return false;
    const order = this.leaves.map((leaf) => leaf.id);
    if (order.length <= 1) return false;
    const { parent, index } = hit;
    if (!parent) return false;
    const wasActive = this.#activeId === id;
    const position = order.indexOf(id);

    parent.children.splice(index, 1);
    parent.sizes.splice(index, 1);

    // 只剩一个孩子的 split 会退化成"空壳 + 一块"，直接让另一个孩子顶替它
    if (parent.children.length === 1) {
      const survivor = parent.children[0];
      if (parent === this.#root) this.#root = survivor;
      else {
        const grand = this.find(parent.id);
        if (grand && grand.parent) grand.parent.children[grand.index] = survivor;
      }
    }
    this.normalize();

    if (wasActive) {
      const leaves = this.leaves;
      this.#activeId = (leaves[Math.min(position, leaves.length - 1)] || leaves[0])?.id ?? null;
    }
    return true;
  }

  focus(id) {
    const hit = this.find(id);
    if (!hit || hit.node.type !== 'leaf') return false;
    this.#activeId = id;
    return true;
  }

  /** 拖分隔条：把 `index` 与 `index + 1` 的份额各让 `deltaFraction`（正 = 后者变小）。
   *
   * 按**像素增量**换算成份额增量是因为 `requestAnimationFrame` 的节奏不可控，
   * 用"目标位置"每次都要反解一次起点；增量模型天然幂等，丢帧只是少走一步。
   *
   * @returns {boolean} 是否真的动了（被最小份额卡住时不声不响地不动，
   *   而不是把份额压成 0 让分割条消失）
   */
  resize(splitId, index, deltaFraction) {
    const hit = this.find(splitId);
    if (!hit || hit.node.type !== 'split') return false;
    const split = hit.node;
    if (!Number.isInteger(index) || index < 0 || index >= split.children.length - 1) return false;
    if (!Number.isFinite(deltaFraction)) return false;
    const first = split.sizes[index];
    const second = split.sizes[index + 1];
    if (!Number.isFinite(first) || !Number.isFinite(second)) return false;
    const total = first + second;
    if (total < MIN_SIZE * 2) return false;
    const nextFirst = clamp(first + deltaFraction, MIN_SIZE, total - MIN_SIZE);
    split.sizes[index] = nextFirst;
    split.sizes[index + 1] = total - nextFirst;
    this.normalize();
    return true;
  }

  /** 把一个 pane 拖到另一个 pane 上（`application/x-pane` 那条协议）。
   *
   * 中心投放 = **互换**而不是"搬空"：控制面板的槽位是有意义的（比如左边
   * 固定看电源、右边看示波器），搬空会在原地留一个空面板。边投放 = 在目标
   * 边上新开一块，然后摘掉源槽位——这才是"把这块挪过去"。
   */
  movePane(sourceId, targetId, zone = 'center') {
    if (!sourceId || !targetId || sourceId === targetId) return false;
    const source = this.find(sourceId);
    const target = this.find(targetId);
    if (!source || source.node.type !== 'leaf') return false;
    if (!target || target.node.type !== 'leaf') return false;
    const instrument = source.node.instrument;
    if (!zone || zone === 'center') {
      source.node.instrument = target.node.instrument;
      target.node.instrument = instrument;
      this.#activeId = targetId;
      return true;
    }
    const freshId = this.splitLeaf(targetId, zone, instrument);
    if (!freshId) return false;
    if (this.leaves.length > 1) this.closeLeaf(sourceId);
    this.#activeId = freshId;
    return true;
  }

  /** 份额归一化（和 = 1）。对已经归一化的树是**空操作**（见 `SIZE_EPS`）。 */
  normalize() {
    const walk = (node) => {
      if (node.type !== 'split') return;
      const count = node.children.length;
      const sane = Array.isArray(node.sizes)
        && node.sizes.length === count
        && node.sizes.every((value) => Number.isFinite(value) && value > 0);
      if (!sane) {
        node.sizes = normalizeSizes(null, count);
      } else {
        let sum = 0;
        for (const value of node.sizes) sum += value;
        if (Math.abs(sum - 1) > SIZE_EPS) {
          node.sizes = node.sizes.map((value) => value / sum);
        }
      }
      for (const child of node.children) walk(child);
    };
    walk(this.#root);
  }

  // ---------------------------------------------------------------- 持久化

  /** @returns {{v: number, activeId: string|null, root: object}} 纯 JSON 对象 */
  serialize() {
    return { v: 1, activeId: this.activeId, root: cloneNode(this.#root) };
  }

  /** 容错反序列化：任何一处结构不合法就整体回退到默认单 leaf。
   *  接受 `serialize()` 的完整形态，也接受裸的根节点（老版本只存了根）。 */
  static deserialize(obj) {
    const fallback = new LayoutTree(null);
    try {
      if (!obj || typeof obj !== 'object') return fallback;
      const rawRoot = obj.root && typeof obj.root === 'object' ? obj.root : obj;
      const used = new Set(fallback.#used);
      const node = normalizeNode(rawRoot, used, 0);
      if (!node) return fallback;
      const tree = new LayoutTree(null);
      tree.#used = used;
      tree.#root = node;
      const leaves = tree.leaves;
      const wanted = typeof obj.activeId === 'string' ? obj.activeId : null;
      tree.#activeId = leaves.some((leaf) => leaf.id === wanted) ? wanted : (leaves[0]?.id ?? null);
      return tree;
    } catch {
      return fallback;
    }
  }

  // ---------------------------------------------------------------- 内部

  /** 空壳：一个 `sizes:[1]` 的 split 套一个空 leaf。
   *  根永远是 split 的理由是"第一次切分要有个父节点可插"，而它只有一个孩子这一点
   *  在 `closeLeaf` 之后就不成立了（见文件头）。 */
  #createShell() {
    const leaf = { type: 'leaf', id: takeId(null, 'l', this.#used), instrument: null };
    return {
      type: 'split',
      id: takeId(null, 's', this.#used),
      direction: 'row',
      sizes: [1],
      children: [leaf],
    };
  }
}
