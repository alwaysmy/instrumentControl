/** 中控 UI 主装配。
 *
 * 布局是一棵**无限嵌套拆分树**：任意面板都能被拆成任意方向、任意深度的子面板，
 * 和 VSCode / Blender 一样。树本身在 `layout-tree.js`（纯逻辑、node 里可测），
 * 渲染与拖放协议在 `layout-dom.js`；这个文件只负责把仪器数据、面板组件、推送流
 * 接到那两层上。
 *
 * ## 为什么 UI 里没有"仪器专属"代码
 *
 * 面板全部由 `describe` 下发的 `groups`/`fields`/`actions` 驱动。所以新增一台仪器
 * 只需要写 JSON 规范；这个文件只有在**新增 widget 类型**或**新增全局交互**时才改。
 * 这条是"架构是否解耦"的可操作判据：`git log -- instrument_console/web/` 里不应
 * 出现"加某台仪器"的提交。
 *
 * ## 面板实例按 **leaf** 而不是按仪器
 *
 * 同一台仪器可以同时出现在多块面板里（从 rail 拖两次就是两个 pane）。若
 * `state.panels` 按 instrumentId 做 key，第二块会覆盖第一块的引用，`applyState()`
 * 只更新后建的那块，另一块永远停在旧值——"一半面板是活的"是最难查的一类缺陷。
 */

import { ConsoleApi, ConsoleApiError } from './api.js';
import { ageLabel, clockTime, h, iconFor } from './dom.js';
import { LayoutTree } from './layout-tree.js';
import { LayoutView } from './layout-dom.js';
import { InstrumentPanel, leaseLabel } from './panel.js';

/** 拆分树的持久化 key（`LayoutView` 自己读写）。 */
const PANES_KEY = 'instrument-console.panes';
/** 老版本的"单/双面板"布局开关，只在迁移时清一次。 */
const LEGACY_VIEW_KEY = 'instrument-console.view';
const MAX_EVENTS = 8;

/** 嵌入模式（`?embed=1`）：被 DSH 插件 / OpenChamber 用 iframe 装进侧边栏时用。
 *  宿主已经提供了自己的标题栏与状态条，这里不再重复一份品牌区。 */
const EMBED = new URLSearchParams(window.location.search).get('embed') === '1';
/** 嵌入时宿主可以指定初始仪器（`?instrument=psu`）。 */
const EMBED_INSTRUMENT = new URLSearchParams(window.location.search).get('instrument');

const state = {
  api: new ConsoleApi(''),
  layout: null,        // LayoutView 实例：树 + 渲染 + 拖放全在它身上
  instruments: new Map(), // 工作集（自己用到/关注 + 其他 agent 正占用）
  available: new Map(),   // 轻量目录；只有显式加入才进入工作集
  sharing: { leases: [] },
  order: [],
  seq: 0,
  pendingHuman: 0,
  panels: new Map(),   // **leafId** -> InstrumentPanel（见文件头：不能按仪器 id）
  stream: null,
  connected: false,
};

const el = {};

// ------------------------------------------------------------------ 启动
async function boot() {
  cacheElements();
  el.app.dataset.embed = EMBED ? '1' : '0';
  migrateLegacyLayout();
  bindGlobalControls();
  try {
    const payload = await state.api.describe();
    ingestDescribe(payload);
    // 布局必须等仪器表齐了再建：`renderLeaf` 会去查 describe 的描述对象
    createLayout();
    renderAll();
    connectStream();
    setHealth('ok', payload.mode === 'service' ? '服务' : '内嵌');
    notifyHost();
    // 只续自己的 watch/touch 工作集；不带 lease_ids，绝不会替任何 agent 续写租约。
    setInterval(() => { void state.api.heartbeat().catch(() => {}); }, 60000);
  } catch (error) {
    renderFatal(error);
  }
  // 首屏只刷新**已经显示**的仪器；用 system 来源，避免"别人占用所以显示"
  // 被这次被动刷新误记成自己的工作集。
  void refreshAll({ source: 'system' });
}

function cacheElements() {
  el.app = document.getElementById('app');
  el.rail = document.getElementById('rail');
  el.panes = document.getElementById('panes');
  el.events = document.getElementById('events');
  el.toast = document.getElementById('toast');
  el.healthDot = document.getElementById('health-dot');
  el.healthMode = document.getElementById('health-mode');
  el.statPending = document.getElementById('stat-pending');
  el.dialog = document.getElementById('dialog-context');
  el.contextText = document.getElementById('context-text');
  el.btnAck = document.getElementById('btn-ack');
  el.btnRefreshAll = document.getElementById('btn-refresh-all');
  el.btnContext = document.getElementById('btn-context');
}

// ---------------------------------------------------------------- 数据
function ingestDescribe(payload) {
  state.instruments.clear();
  state.available.clear();
  state.order = [];
  for (const item of payload.available || []) state.available.set(item.id, item);
  state.sharing = payload.sharing || { leases: [] };
  for (const instrumentDesc of payload.instruments || []) {
    state.instruments.set(instrumentDesc.id, instrumentDesc);
    state.order.push(instrumentDesc.id);
  }
  state.order.sort((a, b) => (state.instruments.get(a).order ?? 0) - (state.instruments.get(b).order ?? 0));
  state.seq = payload.seq || 0;
  updateStats();
  // 布局自愈**不在这里**做：此时 LayoutView 还没建（它要等仪器表齐了才能渲染
  // 面板）。见 `createLayout()` 后面的 `healLayout()`。
}

// 布局装配 ------------------------------------------------------------
function createLayout() {
  state.layout = new LayoutView({
    container: el.panes,
    storageKey: PANES_KEY,
    // instrument 为 null 的 leaf 给空面板；否则照仪器 id 建一块真面板
    renderLeaf: (leaf) => (leaf.instrument
      ? renderPane(leaf.instrument, leaf.id)
      : renderEmptyPane()),
    onFocus: () => {
      renderRail();
      notifyHost();
    },
    onChange: () => {
      syncPanels();
      renderRail();
      notifyHost();
    },
  });
  healLayout();
}

/** 布局自愈：规范里删掉的仪器要从 leaf 上摘掉。
 *  **不关面板**——用户花时间排出来的位置，不能因为某台仪器暂时不在就整块消失。 */
function healLayout() {
  const tree = state.layout.tree;
  let dirty = false;
  for (const leaf of tree.leaves) {
    if (leaf.instrument && !state.instruments.has(leaf.instrument)) {
      tree.setInstrument(leaf.id, null);
      dirty = true;
    }
  }
  if (dirty) state.layout.patch();

  // 宿主（DSH 插件 / OpenChamber）指定的初始仪器优先于记忆布局
  if (EMBED_INSTRUMENT && state.instruments.has(EMBED_INSTRUMENT)) {
    state.layout.openInstrument(EMBED_INSTRUMENT, { zone: 'center' });
    return;
  }
  // 一块面板都没配仪器（首次打开 / 全被删了）→ 补上列表里的第一台
  if (state.order.length && tree.leaves.every((leaf) => !leaf.instrument)) {
    state.layout.openInstrument(state.order[0], { zone: 'center' });
  }
}

/** 把已经不在树上的面板实例扔掉。
 *
 *  `LayoutView.render()` 会为每个 leaf 重新 `new InstrumentPanel`，被关掉的那块
 * 不会自己从 `state.panels` 里消失——不清理就会一直被 `applyState()` 当成活面板
 * 去更新（而且持有整棵旧 DOM，是实打实的内存泄漏）。 */
function syncPanels() {
  if (!state.layout) return;
  const alive = new Set(state.layout.tree.leaves.map((leaf) => leaf.id));
  for (const leafId of [...state.panels.keys()]) {
    if (!alive.has(leafId)) state.panels.delete(leafId);
  }
}

/** 把"当前 pane 在看哪台仪器"告诉宿主（嵌入模式下宿主的标题/状态条要跟着变）。 */
function notifyHost() {
  if (!EMBED || window.parent === window) return;
  const activeId = state.layout ? state.layout.tree.activeId : null;
  const leaf = activeId ? state.layout.tree.find(activeId)?.node : null;
  const active = leaf?.instrument ?? null;
  const instrumentDesc = active ? instrument(active) : null;
  window.parent.postMessage({
    type: 'instrument-console:active',
    instrument: active || null,
    label: instrumentDesc?.label || null,
  }, window.location.origin);
}

function instrument(id) { return state.instruments.get(id); }

// ---------------------------------------------------------------- 渲染
function renderAll() {
  state.layout.render();
  syncPanels();
  renderRail();
  notifyHost();
}

/** 左侧竖 tab 只显示工作集：自己 touch/watch 的仪器 + 其他 agent 正占用的仪器。
 *  缓存与快照不再让整台仪器自动上图。 */
function railItems() {
  return state.order.map((id) => state.instruments.get(id)).filter(Boolean);
}

const resourceLabel = leaseLabel;

function occupancyTitle(instrumentDesc) {
  const leases = instrumentDesc.occupancy || [];
  if (!leases.length) return '';
  return leases.map((lease) => `${lease.owner} · ${resourceLabel(lease.resource)} · ${lease.purpose || '使用中'}`).join('\n');
}

/** @param {object[]} [items] 已解析的仪器描述；省略 = `railItems()` */
function renderRail(items = railItems()) {
  el.rail.replaceChildren();
  if (items.length) {
    el.rail.appendChild(h('div.rail__group', { text: `工作集 ${items.length}` }));
  } else {
    el.rail.appendChild(h('div.rail__group', { text: '工作集' }));
    el.rail.appendChild(h('div.rail__empty', { text: '从下方加入要用的仪器' }));
  }
  for (const instrumentDesc of items) {
    const id = instrumentDesc.id;
    const selected = state.layout
      ? state.layout.tree.leaves.some((leaf) => leaf.instrument === id && leaf.id === state.layout.tree.activeId)
      : false;
    const occupied = (instrumentDesc.occupancy || []).length > 0;
    const entry = h('div.rail__entry', { dataset: { instrument: id } });
    const button = h('button.rail__item', {
      type: 'button',
      role: 'tab',
      draggable: 'true',
      'aria-selected': selected ? 'true' : 'false',
      title: occupancyTitle(instrumentDesc) || instrumentDesc.label,
      ondragstart: (event) => {
        event.dataTransfer.setData('application/x-instrument', id);
        event.dataTransfer.effectAllowed = 'copy';
      },
      onclick: () => selectInstrument(id),
    },
      h('span.rail__icon', { text: iconFor(id, instrumentDesc.class) }),
      h('span.rail__label', { text: instrumentDesc.short || instrumentDesc.label }),
      h('span.rail__share', {
        text: occupied ? `⬢ ${(instrumentDesc.occupancy || []).length}` : '',
        dataset: { busy: occupied ? '1' : '0' },
        title: occupancyTitle(instrumentDesc) || '占用',
      }),
      h('span.rail__badge', { dataset: { on: hasPending(id) ? '1' : '0' } }),
    );
    entry.appendChild(button);
    entry.appendChild(h('button.rail__remove', {
      type: 'button', text: '×', title: '移出工作集（不影响其他 agent 的占用；会清空这块面板）',
      onclick: (event) => { event.stopPropagation(); void removeInstrument(id); },
    }));
    el.rail.appendChild(entry);
  }

  const candidates = [...state.available.values()]
    .filter((item) => !state.instruments.has(item.id))
    .sort((a, b) => (a.order ?? 0) - (b.order ?? 0));
  const select = h('select.rail__add', {
    'aria-label': '把仪器加入工作集',
    title: '加入本次要用的仪器',
    onchange: () => {
      if (!select.value) return;
      const id = select.value;
      select.value = '';
      void addInstrument(id);
    },
  }, h('option', { value: '', text: '+ 仪器' }));
  for (const item of candidates) {
    select.appendChild(h('option', { value: item.id, text: item.short || item.label }));
  }
  select.disabled = !candidates.length;
  el.rail.appendChild(select);
}

async function addInstrument(id) {
  try {
    await state.api.use(id, 'watch');
    await reloadDescribe();
    selectInstrument(id);
  } catch (error) {
    showToast(`加入 ${id} 失败：${error.message}`, 'err');
  }
}

async function removeInstrument(id) {
  try {
    await state.api.use(id, 'unwatch');
    await reloadDescribe();
  } catch (error) {
    showToast(`移出 ${id} 失败：${error.message}`, 'err');
  }
}

function selectInstrument(id) {
  if (!state.instruments.has(id)) return;
  // 已经在某个面板里 → 只把焦点挪过去（不重复开）；否则在当前焦点面板里换仪器。
  // 想**再开一块**看同一台仪器，就按住它拖到面板边缘。
  const shown = state.layout.tree.leaves.find((leaf) => leaf.instrument === id);
  if (shown) state.layout.focus(shown.id);
  else state.layout.openInstrument(id, { zone: 'center' });
}

function renderPane(instrumentId, leafId) {
  const instrumentDesc = instrument(instrumentId);
  const pane = h('section.pane', {
    // id / data-leaf-id 都用 **leaf** 而不是仪器：同一台仪器可能同时开在多块里
    id: `pane-${leafId}`,
    role: 'tabpanel',
    dataset: { instrument: instrumentId, leafId },
    onmousedown: () => state.layout.focus(leafId),
  });
  pane.appendChild(h('div.pane__head', {
    // 拖动标题栏 = 搬这整块面板（协议见 layout-dom.js 的 MIME_PANE）
    draggable: 'true',
    ondragstart: (event) => {
      event.dataTransfer.setData('application/x-pane', leafId);
      event.dataTransfer.effectAllowed = 'move';
    },
  },
    h('span.pane__title', { text: instrumentDesc.label }),
    h('span.pane__class', { text: instrumentDesc.class_label || instrumentDesc.class }),
    h('span.pane__occupancy', {
      dataset: { occupancy: '1' },
      hidden: !(instrumentDesc.occupancy || []).length,
      text: `占用 · ${[...new Set((instrumentDesc.occupancy || []).map((item) => resourceLabel(item.resource)))].join(' / ')}`,
      title: occupancyTitle(instrumentDesc),
    }),
    h('span.pane__resource', { text: instrumentDesc.resource || '未解析地址', title: instrumentDesc.resource || '' }),
    h('span.pane__head-spacer'),
    h('span.pane__resource', {
      dataset: { age: '1' },
      text: ageLabel(instrumentDesc.state_age_s),
      title: instrumentDesc.state_ts
        ? `上次读取：${clockTime(instrumentDesc.state_ts)}（来源 ${instrumentDesc.state_source || '—'}）`
        : '从未读取',
    }),
    h('button.btn.btn--ghost', {
      type: 'button',
      text: '读取',
      title: '只读，不改仪器状态',
      onclick: (event) => { event.stopPropagation(); void refreshOne(instrumentId); },
    }),
    h('button.btn.btn--ghost', {
      type: 'button',
      text: '×',
      title: '关闭面板（不影响仪器）',
      onclick: (event) => { event.stopPropagation(); state.layout.closeLeaf(leafId); },
    }),
  ));

  const scroll = h('div.pane__scroll');
  const panel = new InstrumentPanel({
    api: state.api,
    instrument: instrumentDesc,
    toast: showToast,
    onChanged: (changedInstrumentId, result) => {
      // 同一台仪器可能同时开在多块面板里：每块都要标一次"刚改过"
      const keys = (result.changes || []).map((c) => c.key);
      for (const leaf of state.layout.tree.leaves) {
        if (leaf.instrument === changedInstrumentId) state.panels.get(leaf.id)?.markChanged(keys);
      }
      void refreshOne(changedInstrumentId);
    },
  });
  state.panels.set(leafId, panel);

  if (instrumentDesc.poll) {
    scroll.appendChild(renderPollBar(instrumentDesc));
  }
  scroll.appendChild(panel.root);
  pane.appendChild(scroll);
  return pane;
}

function updatePaneMeta(leafId, instrumentDesc) {
  const pane = el.panes.querySelector(`[data-leaf-id="${CSS.escape(leafId)}"]`);
  if (!pane) return;
  const occupancy = pane.querySelector('[data-occupancy="1"]');
  if (occupancy) {
    const leases = instrumentDesc.occupancy || [];
    occupancy.hidden = leases.length === 0;
    occupancy.textContent = leases.length
      ? `占用 · ${[...new Set(leases.map((item) => resourceLabel(item.resource)))].join(' / ')}`
      : '';
    occupancy.title = occupancyTitle(instrumentDesc);
  }
  const age = pane.querySelector('[data-age="1"]');
  if (age) {
    age.textContent = ageLabel(instrumentDesc.state_age_s);
    age.title = instrumentDesc.state_ts
      ? `上次读取：${clockTime(instrumentDesc.state_ts)}（来源 ${instrumentDesc.state_source || '—'}）`
      : '从未读取';
  }
}

function renderPollBar(instrumentDesc) {
  const status = instrumentDesc.poll_status || {};
  const enabled = Boolean(status.enabled);
  const circuit = status.circuit_open;
  const bar = h('div.actions', { style: { marginBottom: '10px' } },
    h('button.btn', {
      type: 'button',
      text: enabled ? `轮询 开 · ${Math.round((status.interval_ms || 1000) / 1000)}s` : '轮询 关',
      title: '轮询把面板状态定时同步给 agent',
      onclick: async (event) => {
        const button = event.currentTarget;
        button.disabled = true;
        try {
          await state.api.poll(instrumentDesc.id, enabled ? 'disable' : 'enable');
          await reloadOne(instrumentDesc.id);
        } catch (error) {
          showToast(`轮询切换失败：${error.message}`, 'err');
        } finally {
          button.disabled = false;
        }
      },
    }),
    circuit
      ? h('span.tag.tag--err', { text: '自动轮询已暂停（连续失败）' })
      : null,
    status.error_count
      ? h('span.tag.tag--warn', { text: `失败 ${status.error_count}` })
      : null,
    status.last_error
      ? h('span.tag.tag--warn', { text: String(status.last_error).slice(0, 60), title: status.last_error })
      : null,
  );
  return bar;
}

/** 空面板。它本身也是一个**完整投放目标**（`.dock-leaf` 上的监听），
 *  所以"把一个 pane 拖到空白处"和"从 rail 拖过来"都能落到这里。 */
function renderEmptyPane() {
  return h('section.pane', {},
    h('div.empty', {},
      h('div.empty__title', { text: '从工作集加入仪器，或拖到面板边缘拆分' }),
    ));
}

function renderFatal(error) {
  const isApi = error instanceof ConsoleApiError;
  el.panes.replaceChildren(h('div.empty', {},
    h('div.empty__title', { text: isApi && error.status === 0 ? '中控服务不可达' : '中控启动失败' }),
    h('div.empty__hint', { text: error.message }),
    error.hint ? h('div.empty__hint', {}, h('code', { text: error.hint })) : null,
    h('div.empty__hint', { text: 'pwsh -File instrument_console/run_console.ps1 start' }),
  ));
  setHealth('err', '离线');
}

// ------------------------------------------------------------- 刷新
let describeTimer = 0;
let describeRunning = false;
let describeAgain = false;

async function reloadDescribe() {
  if (describeRunning) {
    describeAgain = true;
    return;
  }
  describeRunning = true;
  try {
    const payload = await state.api.describe();
    ingestDescribe(payload);
    healLayout();
    for (const leaf of state.layout.tree.leaves) {
      if (!leaf.instrument) continue;
      const desc = instrument(leaf.instrument);
      const panel = state.panels.get(leaf.id);
      if (desc && panel) panel.setDescription(desc);
      if (desc) updatePaneMeta(leaf.id, desc);
    }
    renderRail();
    notifyHost();
  } finally {
    describeRunning = false;
    if (describeAgain) {
      describeAgain = false;
      await reloadDescribe();
    }
  }
}

function scheduleDescribe() {
  clearTimeout(describeTimer);
  describeTimer = setTimeout(() => {
    void reloadDescribe().catch((error) => showToast(`工作集刷新失败：${error.message}`, 'err'));
  }, 80);
}

async function refreshOne(id, source = 'human') {
  try {
    const payload = await state.api.state(id, { refresh: true, source });
    applyState(id, payload.values ?? payload.state ?? {}, {
      source, ageS: 0, health: payload.health,
    });
    state.seq = Math.max(state.seq, payload.seq || 0);
    updateStats();
  } catch (error) {
    showToast(`读取 ${instrument(id)?.label || id} 失败：${error.message}`, 'err');
  }
}

async function reloadOne(id) {
  const payload = await state.api.state(id);
  const instrumentDesc = instrument(id);
  if (instrumentDesc) instrumentDesc.state_age_s = payload.age_s;
  applyState(id, payload.values ?? payload.state ?? {}, payload);
}

async function refreshAll({ source = 'human' } = {}) {
  el.btnRefreshAll.disabled = true;
  try {
    // 同一台仪器可能开在多块面板里：去重，别对仪器发两遍同样的只读查询
    const shown = new Set(state.layout.tree.leaves.map((leaf) => leaf.instrument).filter(Boolean));
    await Promise.all([...shown].map((id) => refreshOne(id, source)));
  } finally {
    el.btnRefreshAll.disabled = false;
  }
}

/** 把一份摊平后的 `values` 灌给**所有**正在显示这台仪器的面板。 */
function applyState(instrumentId, values, meta = {}) {
  const instrumentDesc = instrument(instrumentId);
  if (instrumentDesc) {
    instrumentDesc.values = values || {};
    instrumentDesc.state_source = meta.source ?? instrumentDesc.state_source;
    instrumentDesc.state_age_s = meta.ageS ?? instrumentDesc.state_age_s;
    instrumentDesc.health = meta.health ?? instrumentDesc.health;
  }
  if (!state.layout) return;
  for (const leaf of state.layout.tree.leaves) {
    if (leaf.instrument !== instrumentId) continue;
    const panel = state.panels.get(leaf.id);
    if (!panel) continue;
    panel.updateValues(values || {}, {
      source: meta.source, ageS: meta.ageS, health: meta.health,
    });
    // 每块面板的"读取于"必须按 leaf 定位：按 instrument 查会全落到第一块上
    const ageEl = el.panes.querySelector(`[data-leaf-id="${CSS.escape(leaf.id)}"] [data-age="1"]`);
    if (ageEl && meta.ageS != null) ageEl.textContent = ageLabel(meta.ageS);
  }
}

// ------------------------------------------------------------- 推送
function connectStream() {
  state.stream?.();
  state.stream = state.api.stream({
    onStatus: (status) => {
      state.connected = status === 'open';
      setHealth(state.connected ? 'ok' : 'warn', state.connected ? '服务' : '重连中');
    },
    onEvent: (event) => {
      if (event.type === 'heartbeat') {
        setHealth('ok', '服务');
        return;
      }
      if (event.type !== 'change') return;
      state.seq = Math.max(state.seq, event.seq || 0);
      pushEvent(event);
      const op = event.op || '';
      if (op.startsWith('lease.') || op.startsWith('workspace.')) scheduleDescribe();
      // 只重读**该仪器**：其它仪器不受影响，且不丢焦点
      if (instrument(event.instrument)) void reloadOne(event.instrument);
      if (event.source === 'human' && event.ok !== false) {
        state.pendingHuman += 1;
      }
      updateStats();
    },
  });
}

function pushEvent(event) {
  const source = event.source || 'system';
  const tagClass = { human: 'tag--human', agent: 'tag--agent', poll: 'tag--poll' }[source] || '';
  const count = (event.changes || []).length;
  const op = event.op || '';
  const node = h('span.event', {
    dataset: {
      ok: event.ok === false ? '0' : '1',
      instrument: event.instrument || '',
      pending: event.source === 'human' && event.ok !== false ? '1' : '0',
    },
    title: `${event.instrument || ''} · ${event.actor || source}\n` +
      ((event.changes || []).map((c) => `${c.key}: ${JSON.stringify(c.prev)} → ${JSON.stringify(c.next)}`).join('\n') || op),
  },
    h('span.event__time', { text: clockTime(event.ts) }),
    h('span.tag', { class: tagClass, text: source }),
    h('span.event__op', { text: op.replace(/^[\w]+\./, '') }),
    count ? h('span.event__time', { text: `×${count}` }) : null,
    event.ok === false ? h('span.tag.tag--err', { text: '失败' }) : null,
  );
  el.events.prepend(node);
  while (el.events.children.length > MAX_EVENTS) el.events.lastElementChild.remove();
}

function updateStats() {
  el.statPending.textContent = String(state.pendingHuman);
  el.statPending.dataset.hot = state.pendingHuman > 0 ? '1' : '0';
  for (const id of state.order) {
    const badge = el.rail.querySelector(`[data-instrument="${CSS.escape(id)}"] .rail__badge`);
    if (badge) badge.dataset.on = hasPending(id) ? '1' : '0';
  }
}

function hasPending(id) {
  for (const node of el.events.children) {
    if (node.dataset.instrument === id && node.dataset.pending === '1') return true;
  }
  return false;
}

function setHealth(kind, label) {
  el.healthDot.dataset.state = kind;
  el.healthMode.textContent = label;
}

// ------------------------------------------------------------- 交互
function bindGlobalControls() {
  el.btnRefreshAll.addEventListener('click', () => void refreshAll());
  el.btnContext.addEventListener('click', () => void openContext());
  el.btnAck.addEventListener('click', () => void acknowledge());

  document.addEventListener('keydown', (event) => {
    // Ctrl+W 先判：它要先于"正在输入框里打字"的守卫生效（否则焦点在输入框时
    // 浏览器会去关标签页，而用户以为是在关面板）
    if (event.ctrlKey && (event.key === 'w' || event.key === 'W')) {
      event.preventDefault();
      closeActivePane();
      return;
    }
    if (event.target instanceof HTMLInputElement || event.target instanceof HTMLSelectElement) return;
    if (event.key === 'r' || event.key === 'R') { void refreshAll(); }
    if (event.key >= '1' && event.key <= '9') {
      const index = Number(event.key) - 1;
      if (state.order[index]) selectInstrument(state.order[index]);
    }
  });
}

function closeActivePane() {
  const activeId = state.layout ? state.layout.tree.activeId : null;
  if (activeId) state.layout.closeLeaf(activeId);
}

async function openContext() {
  try {
    const payload = await state.api.contextText();
    el.contextText.textContent = payload.text || '（当前没有需要注入的改动）';
    el.dialog.showModal();
  } catch (error) {
    showToast(`读取上下文失败：${error.message}`, 'err');
  }
}

async function acknowledge() {
  try {
    const result = await state.api.acknowledge({});
    state.pendingHuman = 0;
    for (const node of el.events.children) node.dataset.pending = '0';
    updateStats();
    if (result.acknowledged === 0) showToast('没有待同步改动', 'ok');
  } catch (error) {
    showToast(`确认失败：${error.message}`, 'err');
  }
}

let toastTimer = 0;
function showToast(message, kind = 'ok') {
  el.toast.textContent = message;
  el.toast.dataset.kind = kind;
  el.toast.dataset.show = '1';
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { el.toast.dataset.show = '0'; }, 3200);
}

// ------------------------------------------------------------- 布局迁移
/** 老版本存的是 `[psu, sds]` 这种固定长度数组 + 一个 `single|split` 视图开关。
 *  转成树之后必须把这些老 key 清掉：留着的话下次启动会以为"有旧布局"再迁移一遍，
 *  而用户后来排的树会被它覆盖——那种"布局每隔一次启动就回到从前"极难查。 */
function migrateLegacyLayout() {
  try {
    // 老 key 与新 key 同名（历史上就是 'instrument-console.panes'），靠**值的形状**
    // 区分：数组 = 老格式，要迁移；对象 = 新格式（树），原样留给 LayoutView。
    const legacy = JSON.parse(localStorage.getItem(PANES_KEY) || 'null');
    if (!Array.isArray(legacy)) return;
    const tree = new LayoutTree(null);
    const firstId = tree.activeId;
    tree.setInstrument(firstId, legacy[0] ?? null);
    if (legacy[1]) tree.splitLeaf(firstId, 'right', legacy[1]);
    localStorage.setItem(PANES_KEY, JSON.stringify(tree.serialize()));
    localStorage.removeItem(LEGACY_VIEW_KEY);
  } catch {
    /* localStorage 不可用（隐私模式）就用默认布局 */
  }
}

boot();
