/** 拆分树的**渲染 + 拖放**层。
 *
 * 逻辑全部在 `./layout-tree.js`（纯数据，node 里可测）；这里只做三件事：
 * 把树铺成 flex 容器、把指针/拖放事件翻译成树操作、在**不重建 DOM** 的前提下
 * 更新高亮。
 *
 * ## 为什么分 `render()` 与 `patch()`
 *
 * 面板里有 `input` / `select`，用户可能正打到一半。结构性变化（拆分、关闭）本来
 * 就要换 DOM；但"切换焦点"与"某个 leaf 换了仪器"不该动其它 leaf。所以：
 *
 *   render()  全量重建 —— 只在结构变化后调用
 *   patch()   只改 `data-active` 与**内容真的变了**的那个 leaf —— 保留输入焦点
 *
 * 这条和 `panel.js` 的 `updateValues()` 是同一个约束的两个层次：那边保住输入框
 * 的焦点，这边保住"别的面板一根手指都没被碰"。
 *
 * ## DOM 契约（`app.css` 末尾的 docking 区块按这个写）
 *
 *     <div class="split split--row" data-split-id data-direction="row">
 *       <div class="split__child" style="flex-grow:.5">
 *         <div class="dock-leaf" data-leaf-id data-active="1" data-dropzone="left">
 *           …宿主 renderLeaf() 返回的面板…
 *         </div>
 *       </div>
 *       <div class="split__handle" data-split-id data-index="0"></div>
 *       <div class="split__child" style="flex-grow:.5">…</div>
 *     </div>
 *
 * 方案里写的是 `.split__child`，所以这里沿用 `.split*` 前缀；leaf 壳用 `.dock-leaf`
 * ——它和 split 不是同一个概念（根节点可以是没有 split 父的 leaf），混用会诱导后面
 * 写选择器的人以为 leaf 一定在 split 里。
 */

import { h } from './dom.js';
import { LayoutTree } from './layout-tree.js';

/** 与 `app.js` 约定的拖放类型。用自定义 MIME 而不是 `text/plain`：
 *  否则从浏览器外面拖一段文字进来也会被当成"投放仪器"，而 instrumentId 是
 *  直接喂给 API 的。 */
const MIME_INSTRUMENT = 'application/x-instrument';
const MIME_PANE = 'application/x-pane';

/** 边缘多少比例算"投到侧边"。25% 是 VSCode 的量级：再小就点不准，
 *  再大就没有"放到中间换仪器"的安全区了。 */
const EDGE_RATIO = 0.25;

/**
 * 鼠标在 leaf 内的相对位置 → 5 个投放区之一。
 * 用"到四条边的最小距离"而不是先判 x 再判 y：这样四个角天然收敛到最近的那条边，
 * 不会出现"鼠标在左上角却判定成 left 还是 top 看代码顺序"的歧义。
 */
function zoneFor(event, element) {
  const rect = element.getBoundingClientRect();
  if (!(rect.width > 0) || !(rect.height > 0)) return 'center';
  const x = (event.clientX - rect.left) / rect.width;
  const y = (event.clientY - rect.top) / rect.height;
  const edges = [['left', x], ['right', 1 - x], ['top', y], ['bottom', 1 - y]];
  let zone = 'center';
  let best = EDGE_RATIO;
  for (const [name, distance] of edges) {
    if (distance < best) {
      best = distance;
      zone = name;
    }
  }
  return zone;
}

/** `dragover` 期间 `getData()` 是空的（浏览器出于安全把内容保护起来了），
 *  只有 `types` 可读。所以"是哪种拖放"只能在 dragover 用 types 判断，
 *  "是谁"只能在 drop 里读。 */
function dragKind(event) {
  const types = event.dataTransfer?.types;
  if (!types) return null;
  const list = Array.from(types);
  if (list.includes(MIME_INSTRUMENT)) return 'instrument';
  if (list.includes(MIME_PANE)) return 'pane';
  return null;
}

export class LayoutView {
  #container;
  #renderLeaf;
  #onFocus;
  #onChange;
  #storageKey;
  #tree;
  /** splitId → { el, direction, childEls, handleEls }；resize 时只碰 childEls */
  #views = new Map();
  /** leafId → { el, instrument, child }；patch 时按 instrument 比对决定换不换内容 */
  #leafEls = new Map();
  #resize = null;
  /** 正在拖的源 leaf（`dragstart` 冒泡到 document 时记下）。
   *  只用来"别把 pane 拖到自己头上时高亮自己"，drop 时以 dataTransfer 为准。 */
  #dragSourceLeafId = null;
  #documentHandlers;

  /**
   * @param {object} options
   * @param {HTMLElement} options.container      引擎接管（会被清空）
   * @param {(leaf: object) => (HTMLElement|null)} options.renderLeaf 给 leaf 返回面板 DOM；
   *        `leaf.instrument` 为 null 时应当返回空面板
   * @param {(leafId: string, instrumentId: string|null) => void} [options.onFocus]
   * @param {(tree: import('./layout-tree.js').LayoutTree) => void} [options.onChange]
   *        结构变化（拆分/关闭/拖动比例）之后回调，宿主拿它持久化
   * @param {string} [options.storageKey] 给了就自己读写 localStorage（宿主不必再管）
   * @param {import('./layout-tree.js').LayoutTree} [options.tree] 显式初始树
   */
  constructor({ container, renderLeaf, onFocus, onChange, storageKey = null, tree = null } = {}) {
    if (!container) throw new Error('LayoutView 需要一个 container 元素');
    if (typeof renderLeaf !== 'function') throw new Error('LayoutView 需要 renderLeaf 回调');
    this.#container = container;
    this.#renderLeaf = renderLeaf;
    this.#onFocus = onFocus;
    this.#onChange = onChange;
    this.#storageKey = storageKey;
    this.#tree = tree || this.#restore();
    this.#documentHandlers = {
      dragstart: (event) => {
        const target = event.target;
        const leafEl = target instanceof Element ? target.closest('.dock-leaf') : null;
        this.#dragSourceLeafId = leafEl?.dataset.leafId ?? null;
      },
      dragend: () => {
        this.#dragSourceLeafId = null;
        this.#clearDropzones();
      },
      drop: () => this.#clearDropzones(),
    };
    document.addEventListener('dragstart', this.#documentHandlers.dragstart);
    document.addEventListener('dragend', this.#documentHandlers.dragend);
    document.addEventListener('drop', this.#documentHandlers.drop);
    this.render();
  }

  get tree() { return this.#tree; }

  // ---------------------------------------------------------------- 渲染

  render() {
    this.#views.clear();
    this.#leafEls.clear();
    this.#container.replaceChildren(this.#buildNode(this.#tree.root));
    this.#applyActive();
  }

  /** 只更新焦点高亮与"内容变了"的 leaf。
   *  结构真的变了（多/少了 leaf）时它不会补建——那是 `render()` 的活；
   *  这样误用也不会悄悄丢一个面板。 */
  patch() {
    for (const leaf of this.#tree.leaves) {
      const view = this.#leafEls.get(leaf.id);
      if (!view) continue;
      if (view.instrument === leaf.instrument) continue;
      const child = this.#renderLeaf(leaf);
      view.instrument = leaf.instrument;
      view.child = child || null;
      view.el.replaceChildren(...(child ? [child] : []));
      delete view.el.dataset.dropzone;
    }
    this.#applyActive();
  }

  #buildNode(node) {
    if (node.type === 'leaf') return this.#buildLeaf(node);

    const el = h('div.split', { dataset: { splitId: node.id, direction: node.direction } });
    el.classList.add(node.direction === 'row' ? 'split--row' : 'split--column');

    const childEls = [];
    const handleEls = [];
    node.children.forEach((child, index) => {
      if (index > 0) {
        // 分割条属于"它左边那个 child"，index 从 0 起，与 resize(splitId, index) 对齐
        const handle = h('div.split__handle', {
          role: 'separator',
          'aria-orientation': node.direction === 'row' ? 'vertical' : 'horizontal',
          'aria-label': '拖动调整比例，双击复位',
          tabindex: '-1',
          dataset: { splitId: node.id, index: String(index - 1) },
        });
        handle.addEventListener('pointerdown', (event) => this.#beginResize(event, handle));
        handle.addEventListener('dblclick', () => this.#resetSplit(node.id, index - 1));
        handleEls.push(handle);
        el.appendChild(handle);
      }
      const childEl = h('div.split__child');
      childEl.style.flexGrow = String(node.sizes[index] || 1);
      childEl.appendChild(this.#buildNode(child));
      childEls.push(childEl);
      el.appendChild(childEl);
    });

    this.#views.set(node.id, { el, direction: node.direction, childEls, handleEls });
    return el;
  }

  #buildLeaf(leaf) {
    const el = h('div.dock-leaf', { role: 'group', dataset: { leafId: leaf.id } });
    // 整块 leaf 都是投放目标：用户看到的高亮就是"落在哪"，不需要再去找细小的把手
    el.addEventListener('dragover', (event) => this.#onDragOver(event, leaf.id));
    el.addEventListener('dragleave', (event) => this.#onDragLeave(event, el));
    el.addEventListener('drop', (event) => this.#onDrop(event, leaf.id));
    const child = this.#renderLeaf(leaf);
    if (child) el.appendChild(child);
    this.#leafEls.set(leaf.id, { el, instrument: leaf.instrument, child: child || null });
    return el;
  }

  #applyActive() {
    const activeId = this.#tree.activeId;
    for (const [id, view] of this.#leafEls) {
      view.el.dataset.active = id === activeId ? '1' : '0';
    }
  }

  #applySizes(splitId) {
    const view = this.#views.get(splitId);
    const hit = this.#tree.find(splitId);
    if (!view || !hit || hit.node.type !== 'split') return;
    const { sizes } = hit.node;
    view.childEls.forEach((childEl, index) => {
      const size = sizes[index];
      if (Number.isFinite(size)) childEl.style.flexGrow = String(size);
    });
  }

  // ---------------------------------------------------------------- 对外操作

  /** @returns {string|null} 落到哪个 leaf（新开或复用）；失败 null */
  openInstrument(instrumentId, { zone = 'center', targetId = null } = {}) {
    if (!instrumentId) return null;
    const leafId = targetId || this.#tree.activeId;
    if (!leafId) return null;
    if (!zone || zone === 'center') {
      if (!this.#tree.setInstrument(leafId, instrumentId)) return null;
      this.#tree.focus(leafId);
      this.patch();
      this.#emitFocus(leafId, instrumentId);
      this.#notify();
      return leafId;
    }
    const freshId = this.#tree.splitLeaf(leafId, zone, instrumentId);
    if (!freshId) return null;
    this.render();
    this.#emitFocus(freshId, instrumentId);
    this.#notify();
    return freshId;
  }

  closeLeaf(id) {
    if (!this.#tree.closeLeaf(id)) return false;
    this.render();
    this.#emitFocus(this.#tree.activeId, this.#leafInstrument(this.#tree.activeId));
    this.#notify();
    return true;
  }

  focus(id) {
    if (!this.#tree.focus(id)) return false;
    this.#applyActive();
    this.#emitFocus(id, this.#leafInstrument(id));
    // 焦点也要落盘：否则刷新回来永远是第一个面板高亮（用户会以为布局没存住）
    this.#persist();
    return true;
  }

  reset() {
    this.#tree = new LayoutTree(null);
    this.render();
    this.#emitFocus(this.#tree.activeId, this.#leafInstrument(this.#tree.activeId));
    this.#notify();
  }

  /** 拆掉 document 上挂的监听（宿主换页面/卸载面板时调用；不调只是泄漏两个闭包）。 */
  destroy() {
    document.removeEventListener('dragstart', this.#documentHandlers.dragstart);
    document.removeEventListener('dragend', this.#documentHandlers.dragend);
    document.removeEventListener('drop', this.#documentHandlers.drop);
    this.#container.replaceChildren();
  }

  // ---------------------------------------------------------------- 拖放

  #onDragOver(event, leafId) {
    const kind = dragKind(event);
    if (!kind) return;
    // 必须 preventDefault 才会触发 drop；这一步同时告诉浏览器"这里接得住"
    event.preventDefault();
    event.stopPropagation();
    const view = this.#leafEls.get(leafId);
    if (!view) return;
    if (kind === 'pane' && this.#dragSourceLeafId === leafId) {
      view.el.dataset.dropzone = 'none';
      if (event.dataTransfer) event.dataTransfer.dropEffect = 'none';
      return;
    }
    if (event.dataTransfer) event.dataTransfer.dropEffect = 'copy';
    const zone = zoneFor(event, view.el);
    for (const [id, other] of this.#leafEls) {
      if (id !== leafId && other.el.dataset.dropzone) delete other.el.dataset.dropzone;
    }
    view.el.dataset.dropzone = zone;
  }

  #onDragLeave(event, el) {
    // 鼠标在 leaf 的子元素之间移动也会触发 dragleave；relatedTarget 还在里面就不算离开
    const related = event.relatedTarget;
    if (related instanceof Node && el.contains(related)) return;
    if (el.dataset.dropzone) delete el.dataset.dropzone;
  }

  #onDrop(event, leafId) {
    const data = event.dataTransfer;
    if (!data) return;
    const instrumentId = data.getData(MIME_INSTRUMENT);
    const paneId = data.getData(MIME_PANE);
    if (!instrumentId && !paneId) return;
    event.preventDefault();
    event.stopPropagation();
    const zone = this.#leafEls.get(leafId)?.el.dataset.dropzone || 'center';
    this.#clearDropzones();
    if (instrumentId) {
      this.openInstrument(instrumentId, { zone, targetId: leafId });
      return;
    }
    if (paneId && paneId !== leafId && this.#tree.movePane(paneId, leafId, zone)) {
      this.render();
      this.#emitFocus(this.#tree.activeId, this.#leafInstrument(this.#tree.activeId));
      this.#notify();
    }
  }

  #clearDropzones() {
    for (const view of this.#leafEls.values()) {
      if (view.el.dataset.dropzone) delete view.el.dataset.dropzone;
    }
  }

  // ---------------------------------------------------------------- 拖分隔条

  #beginResize(event, handle) {
    if (event.button !== 0 || event.isPrimary === false || this.#resize) return;
    const splitId = handle.dataset.splitId;
    const index = Number(handle.dataset.index);
    const view = this.#views.get(splitId);
    if (!view || !Number.isInteger(index)) return;
    event.preventDefault();
    event.stopPropagation();
    const rect = view.el.getBoundingClientRect();
    // 用**容器**的像素而不是子节点：子节点会随拖拽变化，拿它当分母会自反馈
    const extent = view.direction === 'row' ? rect.width : rect.height;
    if (!(extent > 0)) return;

    const drag = {
      handle,
      splitId,
      index,
      extent,
      pointerId: event.pointerId,
      last: view.direction === 'row' ? event.clientX : event.clientY,
      detach: null,
    };
    this.#resize = drag;
    this.#container.dataset.resizing = view.direction;
    try { handle.setPointerCapture(event.pointerId); } catch { /* 没有指针捕获也能靠冒泡拖，只是拖出元素会断 */ }

    const move = (moveEvent) => this.#onResizeMove(moveEvent, drag);
    const finish = () => this.#endResize(drag);
    handle.addEventListener('pointermove', move);
    handle.addEventListener('pointerup', finish);
    handle.addEventListener('pointercancel', finish);
    drag.detach = () => {
      handle.removeEventListener('pointermove', move);
      handle.removeEventListener('pointerup', finish);
      handle.removeEventListener('pointercancel', finish);
    };
  }

  #onResizeMove(event, drag) {
    const view = this.#views.get(drag.splitId);
    if (!view) return;
    const position = view.direction === 'row' ? event.clientX : event.clientY;
    const deltaPx = position - drag.last;
    if (!Number.isFinite(deltaPx) || deltaPx === 0) return;
    drag.last = position;
    // 只改两个子节点的 flex-grow，**不** render()：全量重建会让面板里的输入框
    // 在拖动过程中不断失焦/重排，肉眼可见地卡
    if (!this.#tree.resize(drag.splitId, drag.index, deltaPx / drag.extent)) return;
    this.#applySizes(drag.splitId);
  }

  #endResize(drag) {
    drag.detach?.();
    try { drag.handle.releasePointerCapture(drag.pointerId); } catch { /* 已经释放 */ }
    this.#resize = null;
    delete this.#container.dataset.resizing;
    this.#notify();
  }

  #resetSplit(splitId, index) {
    const hit = this.#tree.find(splitId);
    if (!hit || hit.node.type !== 'split') return;
    const first = hit.node.sizes[index];
    const second = hit.node.sizes[index + 1];
    if (!Number.isFinite(first) || !Number.isFinite(second)) return;
    // a + (b-a)/2 = (a+b)/2，即"让两者相等需要的增量"；被最小份额卡住时就不动
    if (!this.#tree.resize(splitId, index, (second - first) / 2)) return;
    this.#applySizes(splitId);
    this.#notify();
  }

  // ---------------------------------------------------------------- 内部

  #leafInstrument(leafId) {
    const hit = leafId ? this.#tree.find(leafId) : null;
    return hit && hit.node.type === 'leaf' ? hit.node.instrument : null;
  }

  #emitFocus(leafId, instrumentId) {
    this.#onFocus?.(leafId, instrumentId ?? null);
  }

  #notify() {
    this.#persist();
    this.#onChange?.(this.#tree);
  }

  #persist() {
    if (!this.#storageKey) return;
    try {
      localStorage.setItem(this.#storageKey, JSON.stringify(this.#tree.serialize()));
    } catch {
      /* localStorage 不可用（隐私模式 / 配额满）：布局只是个人偏好，
         存不下也不该让面板操作失败 */
    }
  }

  #restore() {
    if (!this.#storageKey) return new LayoutTree(null);
    try {
      const raw = localStorage.getItem(this.#storageKey);
      return raw ? LayoutTree.deserialize(JSON.parse(raw)) : new LayoutTree(null);
    } catch {
      return new LayoutTree(null);
    }
  }
}
