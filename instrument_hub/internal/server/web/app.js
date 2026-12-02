'use strict';
/* InstrumentHub 前端。
 *
 * 三条设计约束（改之前先看）：
 *  1. 卡片布局只存**一维 sort_order + 每台设备 preferred_size**，不存二维坐标——
 *     窗口从 4 列缩到 2 列再拉回，顺序无损还原。
 *  2. 三档卡片是**信息取舍**，不是缩放：字段与控件由插件 manifest 的 cards 决定，
 *     宿主只按 widget 类型渲染。插件可以只支持部分档位。
 *  3. 破坏性操作走**应用内自定义确认弹层**，不用浏览器原生 confirm/alert。
 */

const SIZES = ['small', 'medium', 'large'];
const SIZE_RANK = {small: 0, medium: 1, large: 2};
const SIZE_LABEL = {small: '小', medium: '中', large: '大'};

/** 事件页的过滤档位。默认 `writes`——"状态与写操作"才是人关心的高信噪比信号，
 *  纯读取/波形帧默认不出现在列表里（旧版把 200 条 payload 全量倾倒，波形流一来
 *  浏览器就假死）。 */
const EVENT_FILTERS = [
  {id: 'all', label: '全部'},
  {id: 'writes', label: '状态与写操作'},
  {id: 'leases', label: '租约'},
  {id: 'errors', label: '异常'},
];

/** 高频/大体积操作：它们的完成事件默认不渲染（数组动辄上千点）。
 *  后端也会裁剪，但前端必须自己再挡一道——两边任何一边漏了都不该卡。 */
const STREAM_OPS = new Set(['waveform', 'screenshot', 'screenshot_png', 'screenshot_raw', 'read_burst']);
/** 无状态变化的只读操作：只在"全部"档位出现。 */
const NOISE_OPS = new Set(['waveform', 'screenshot', 'screenshot_png', 'status', 'read', 'read_burst', 'snapshot']);

const VIEWS = ['instruments', 'leases', 'events', 'knowledge', 'settings'];

const state = {
  view: 'instruments',
  // 令牌只作为**可选**功能存在：本机 config.json 填了 token 才需要它。
  // 正常情况下这里恒为空，界面也不会出现任何登录/令牌字样。
  token: sessionStorage.getItem('ih-token') || '',
  // 'open' = 本机未启用令牌（默认），'token' = 已启用；空串 = 还没问过服务端。
  mode: '',
  instruments: [],
  cards: [],            // [{instrument, preferred_size, sort_order, hidden}]
  states: {},           // instrumentId -> {field: {value, quality, ...}}
  leases: [],
  events: [],
  pollTargets: [],
  harnesses: [],
  mcpURL: '',
  mcp: null,           // /v1/harness 的 mcp 段（{enabled,path,protocol,tools}）；null=未探测
  hideOffline: localStorage.getItem('ih-hide-offline') === '1',
  // remote 非空表示本机是客户端，值来自 /v1/remote（主控地址与可达性）。
  remote: null,
  settingsFor: null,    // 打开设置页的设备 id
  settingsGroup: null,
  // 主题：'system' | 'dark' | 'light'，持久化在 localStorage。
  theme: localStorage.getItem('ih-theme') || 'system',
  // 事件页过滤状态
  eventFilter: 'writes',
  eventInstrument: '',
  expandedEvents: new Set(),
  // 仪器页来源过滤：'all' | 'local' | 'busy' | 'badge:<徽标>'
  sourceFilter: 'all',
  // 远程中控源（/v1/remotes）；端点不可用时保持空数组并降级提示。
  remotes: [],
  nodeLabel: '本地',
  remotesError: '',
  // 远程源表单草稿（编辑现有源时由 loadRemoteForEdit 填充）
  remoteDraft: null,
  discovered: [],       // POST /v1/remotes/discover 的结果
  discoverError: '',
  discoverURL: '',
  // 探测到的对端自报节点名（用来算"接入后卡片上的链"）
  discoverNodeLabel: '',
  // 事件回溯分页：`replay_complete=false` 时后端会给 next_since_seq，
  // 说明库里还有更早的事件没随首次 resume 一起下发。
  replayIncomplete: false,
  nextSinceSeq: null,
  loadingEarlier: false,
};

const $ = (s, root = document) => root.querySelector(s);
const content = $('#content');

/* ---------------- 基础工具 ---------------- */

function escapeHtml(v) {
  return String(v ?? '').replace(/[&<>"']/g, c => ({'&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;'}[c]));
}

function toast(message, kind = '') {
  const el = $('#toast');
  el.textContent = message;
  el.className = 'toast ' + kind;
  el.classList.remove('hidden');
  clearTimeout(toast._t);
  toast._t = setTimeout(() => el.classList.add('hidden'), kind === 'bad' ? 6000 : 3200);
}

async function api(path, options = {}) {
  // `X-InstrumentHub-Request` 只在**令牌模式**下被服务端校验（防"别站页面借
  // 会话 cookie 打本机"）；开放模式没有 cookie、这道门不启用。这里无条件发送
  // 是无害的：多一个自定义头只会让跨站请求变成非简单请求，进一步降低风险。
  const headers = {'Content-Type': 'application/json', 'X-InstrumentHub-Request': '1', ...(options.headers || {})};
  if (state.token) headers.Authorization = 'Bearer ' + state.token;
  // 操作者身份（归属，不是认证）：由 identity.js 提供，服务端 actorOf 读取。
  // 只发裸操作者名——转发到别的中控时由那个 hub 自己加节点前缀。
  const actor = window.IHIdentity?.header?.();
  if (actor) headers['X-InstrumentHub-Actor'] = actor;
  const res = await fetch(path, {...options, headers});
  const data = await res.json().catch(() => ({ok: false, error: 'invalid response'}));
  if (!res.ok || data.ok === false) throw new Error(data.error || ('HTTP ' + res.status));
  return data;
}

/* ---------------- 主题（跟随系统 / 暗 / 亮） ----------------
 *
 * 三档写进 `localStorage['ih-theme']`：
 *   system → 移除 `data-theme`，交给 `@media (prefers-color-scheme)` 决定；
 *   dark / light → 设 `data-theme`，显式覆盖系统偏好。
 *
 * 画布不吃 CSS 变量，所以主题变化后必须**重画**已挂载的波形/趋势图，
 * 否则切到亮色会留下一块黑底波形（实测过）。
 */
const THEME_MEDIA = window.matchMedia ? window.matchMedia('(prefers-color-scheme: dark)') : null;

function applyTheme(theme, {persist = true} = {}) {
  const next = ['system', 'dark', 'light'].includes(theme) ? theme : 'system';
  state.theme = next;
  if (persist) localStorage.setItem('ih-theme', next);
  const root = document.documentElement;
  if (next === 'system') root.removeAttribute('data-theme');
  else root.dataset.theme = next;
  document.querySelectorAll('#theme-switcher button').forEach(btn => {
    const on = btn.dataset.themeChoice === next;
    btn.classList.toggle('active', on);
    btn.setAttribute('aria-pressed', on ? 'true' : 'false');
  });
  redrawCanvases();
}

/** 当前生效的是暗色还是亮色（"跟随系统"要问系统）。 */
function isDarkTheme() {
  const root = document.documentElement;
  if (root.dataset.theme === 'dark') return true;
  if (root.dataset.theme === 'light') return false;
  return THEME_MEDIA ? THEME_MEDIA.matches : true;
}

/** 读 CSS 变量——画布配色必须与主题同源，不能在 JS 里另抄一份 hex。 */
function cssVar(name, fallback = '') {
  const v = getComputedStyle(document.documentElement).getPropertyValue(name).trim();
  return v || fallback;
}

/** 画布配色表：网格、坐标轴文字、底色全部取自当前主题。 */
function canvasTheme() {
  return {
    grid: cssVar('--grid', '#25303d'),
    gridStrong: cssVar('--grid-strong', '#3a4655'),
    text: cssVar('--canvas-fg', '#8b98a9'),
    bg: cssVar('--canvas-bg', '#0a0f16'),
    accent: cssVar('--accent', '#58a6ff'),
    warn: cssVar('--warn', '#d29922'),
    dark: isDarkTheme(),
  };
}

/** 主题切换后重画所有已挂载的画布（波形流 + 趋势图）。 */
function redrawCanvases() {
  for (const stream of waveStreams.values()) {
    if (stream.data && stream.data.size) drawWaveform(stream);
  }
  document.querySelectorAll('[data-chart]').forEach(box => {
    const card = box.closest('.card');
    const inst = card && instrumentOf(card.dataset.id);
    if (inst) drawChart(inst, box, box.dataset.chart, {push: false});
  });
}

function bindThemeSwitcher() {
  const bar = $('#theme-switcher');
  if (!bar) return;
  bar.querySelectorAll('[data-theme-choice]').forEach(btn => {
    btn.onclick = () => applyTheme(btn.dataset.themeChoice);
  });
  // 系统主题变化时，只有"跟随系统"档需要重画画布。
  const onSystemChange = () => { if (state.theme === 'system') redrawCanvases(); };
  if (THEME_MEDIA) {
    if (THEME_MEDIA.addEventListener) THEME_MEDIA.addEventListener('change', onSystemChange);
    else if (THEME_MEDIA.addListener) THEME_MEDIA.addListener(onSystemChange);
  }
}

/* ---------------- 来源徽标 / 层级 ---------------- */

/** 来源徽标文案：优先用户自定义 badge，其次 provider_label，最后"本地"。 */
function badgeOf(inst) {
  if (!inst) return '本地';
  if (inst.badge) return inst.badge;
  if (inst.provider_label) return inst.provider_label;
  return inst.origin === 'remote' ? (inst.provider_id || '远程') : (state.nodeLabel || '本地');
}

/** 层级链：`本地` / `TS-ASTATION` / `Lab-B → TS-ASTATION`。悬停提示用。 */
function hierarchyOf(inst) {
  const h = inst?.hierarchy;
  if (Array.isArray(h) && h.length) return h;
  return [badgeOf(inst)];
}

/** 该仪器是否被本机任一租约占用。 */
function busyLeaseOf(id) {
  return state.leases.find(l => l.instrument === id);
}

/** 仪器页可用的来源筛选档：全部 / 本地 / 各徽标 / 当前占用。 */
function sourceFilterOptions() {
  const counts = new Map();
  let local = 0;
  for (const inst of state.instruments) {
    if (inst.origin === 'remote') {
      const b = badgeOf(inst);
      counts.set(b, (counts.get(b) || 0) + 1);
    } else {
      local++;
    }
  }
  const opts = [{id: 'all', label: '全部', count: state.instruments.length}];
  opts.push({id: 'local', label: state.nodeLabel || '本地', count: local});
  for (const [badge, n] of [...counts.entries()].sort((a, b) => a[0].localeCompare(b[0]))) {
    opts.push({id: 'badge:' + badge, label: badge, count: n});
  }
  if (state.leases.length) opts.push({id: 'busy', label: '当前占用', count: state.leases.length});
  return opts;
}

function instrumentMatchesSourceFilter(inst) {
  const f = state.sourceFilter;
  if (f === 'all') return true;
  if (f === 'local') return inst.origin !== 'remote';
  if (f === 'busy') return !!busyLeaseOf(inst.id);
  if (f.startsWith('badge:')) return badgeOf(inst) === f.slice(6);
  return true;
}

/* ---------------- 数值/字段格式化 ---------------- */

function instrumentOf(id) {
  return state.instruments.find(i => i.id === id);
}

function fieldSpec(inst, key) {
  return (inst?.fields || []).find(f => f.key === key);
}

function fieldState(id, key) {
  return state.states[id]?.[key];
}

function formatNumber(v, spec) {
  if (v === null || v === undefined || v === '') return '—';
  const n = Number(v);
  if (!Number.isFinite(n)) return String(v);
  if (n === 0) return '0';
  const abs = Math.abs(n);
  // 大/小量级用工程记数，避免 0.0000001234 这种读不出量级的显示
  if (abs >= 1e6 || abs < 1e-4) {
    return n.toExponential(spec?.decimals ?? 3).replace('e', 'E');
  }
  const decimals = spec?.decimals ?? (abs < 1 ? 5 : abs < 100 ? 3 : 2);
  return n.toFixed(Math.min(decimals, 12)).replace(/\.?0+$/, '') || '0';
}

function formatField(inst, key, st) {
  const spec = fieldSpec(inst, key);
  const value = st?.value;
  if (value === null || value === undefined || value === '') return '—';
  if (typeof value === 'boolean') return value ? 'ON' : 'OFF';
  if (typeof value === 'number') return formatNumber(value, spec) + (spec?.unit ? ' ' + spec.unit : '');
  if (spec?.type === 'enum' || (spec?.options || []).length) {
    const map = {RISING: '上升沿', FALLING: '下降沿', ALTERNATE: '交替', NORMAL: '普通', AUTO: '自动',
      SINGLE: '单次', STOP: '停止', DC: 'DC', AC: 'AC', GND: 'GND', HZ: '高阻', '50': '50Ω',
      INVERT: '反相', PEAK: '峰值', AVERAGE: '平均', ERES: '高分辨率'};
    return map[String(value).toUpperCase()] || String(value);
  }
  return String(value);
}

function qualityBadge(st) {
  const q = st?.quality || 'unknown';
  if (q === 'confirmed') return '';
  const label = {derived: '推算', stale: '过期', unknown: '未知'}[q] || q;
  return `<span class="qual ${q}">${label}</span>`;
}

/* ---------------- 尺寸选择：插件不支持时降级到最接近 ---------------- */

function supportedSizes(inst) {
  const cards = inst?.cards || {};
  return SIZES.filter(s => cards[s]?.supported);
}

function resolveSize(inst, preferred) {
  const supported = supportedSizes(inst);
  if (!supported.length) return 'small';
  if (supported.includes(preferred)) return preferred;
  // 最接近：先按等级差，平局优先更大（宁可占宽，不丢关键信息）
  const target = SIZE_RANK[preferred] ?? 1;
  let best = supported[0], bestScore = Infinity;
  for (const s of supported) {
    const diff = Math.abs(SIZE_RANK[s] - target);
    const score = diff * 10 - SIZE_RANK[s];
    if (score < bestScore) { bestScore = score; best = s; }
  }
  return best;
}

function cardOf(id) {
  return state.cards.find(c => c.instrument === id);
}

/* ---------------- 连接 / （可选）登录 ----------------
 *
 * 默认路径是**开放模式**：本机 config.json 没有 token，`/v1/session` 直接回
 * `{ok:true, mode:"open"}`，这里拿到的 token 参数是空串，永远不显示登录块。
 * 只有本机**显式**配置了令牌时才会看到下面的提示（历史遗留的最小入口）。
 */

function showLogin(message = '') {
  const el = $('#login');
  if (!el) return;                     // 开放模式已把登录块摘掉，无从显示
  el.classList.remove('hidden');
  content.classList.add('hidden');
  $('#login-error').textContent = message;
}

function showContent() {
  const el = $('#login');
  if (el) el.classList.add('hidden');
  content.classList.remove('hidden');
}

/** 建立会话。token 为空就是开放模式——由服务端回答 mode，前端不猜。
 *
 * 开放模式（默认）下把登录块**从 DOM 里摘掉**：不是隐藏，是删除。
 * 留一个 hidden 的空壳仍然意味着"这页有登录概念"，而 owner 的要求是
 * 开发用的仪器在局域网内直接可操作，页面上根本不该出现授权入口。
 * 只有本机显式配了令牌（mode:"token"）时它才继续存在。
 */
async function connect(token = '') {
  state.token = token;
  if (token) sessionStorage.setItem('ih-token', token);
  else sessionStorage.removeItem('ih-token');
  const res = await api('/v1/session', {method: 'POST', body: JSON.stringify({token})});
  state.mode = res && res.mode === 'token' ? 'token' : 'open';
  if (state.mode === 'open') {
    // 开放模式：丢掉可能残留的旧令牌，别把没用的头发给服务端。
    state.token = '';
    sessionStorage.removeItem('ih-token');
    const loginEl = $('#login');
    if (loginEl) loginEl.remove();
  }
  showContent();
  await refresh();
  startEvents();
}

/* ---------------- 拉取与渲染 ---------------- */

async function refresh() {
  try {
    const [inst, cards, leases, events, poll, remote] = await Promise.all([
      api('/v1/instruments'),
      api('/v1/ui/cards'),
      api('/v1/leases'),
      api('/v1/events/resume?since_seq=0'),
      api('/v1/poll').catch(() => ({targets: []})),
      // 客户端模式下这个端点由本机回答（不转发），用来告诉用户"我在用谁的主控"。
      // 主控模式下不存在 → 忽略 404。
      api('/v1/remote').catch(() => null),
    ]);
    state.pollTargets = poll.targets || [];
    state.remote = remote && remote.mode === 'remote' ? remote.master : null;
    await Promise.all([refreshHarnesses(), refreshRemotes()]);
    state.instruments = inst.instruments;
    state.cards = cards.cards;
    state.leases = leases.leases;
    // resume 给的是**最新的一批**（后端倒序取最近 N 条），前端按"最近的在上"排列。
    state.events = events.replay_events.slice().reverse();
    // `replay_complete=false` 表示库里还有更早的事件没随本次下发；
    // `next_since_seq` 是下一页的游标（可能缺省——那就只提示、不提供翻页）。
    state.replayIncomplete = events.replay_complete === false;
    state.nextSinceSeq = Number.isFinite(events.next_since_seq) ? events.next_since_seq : null;
    $('#service-dot').classList.add('good');
    $('#service-text').textContent = state.remote
      ? (state.remote.reachable ? '主控在线 · ' + shortHost(state.remote.url) : '主控不可达')
      : '服务在线';
    $('#service-text').title = state.remote ? '主控：' + state.remote.url : '';
    if (state.remote && !state.remote.reachable) {
      // 主控不可达 ≠ 设备离线：这两件事的处置完全不同，必须分开说。
      $('#service-dot').classList.remove('good');
      toast('主控不可达：' + (state.remote.detail || state.remote.url), 'bad');
    }
    await Promise.all(state.instruments.map(loadState));
    render();
  } catch (e) {
    $('#service-dot').classList.remove('good');
    $('#service-text').textContent = '连接失败';
    // 开放模式（本机没有令牌）下解析到失败就一定是真失败，不该再弹登录框。
    if (state.mode !== 'open' && !state.token && /unauthor|401|token/i.test(e.message)) showLogin(e.message);
    else toast(e.message, 'bad');
  }
}

/** 远程中控源列表。老版本后端没有这个端点 → 静默降级为空，不打扰使用者。 */
async function refreshRemotes() {
  try {
    const data = await api('/v1/remotes');
    state.remotes = Array.isArray(data.remotes) ? data.remotes : [];
    state.nodeLabel = data.node_label || state.nodeLabel || '本地';
    state.remotesError = '';
  } catch (e) {
    state.remotes = [];
    state.remotesError = e.message;
  }
}

/** 载入更早的事件（首次 resume 没给全时用 `next_since_seq` 往回翻）。
 *
 * 为什么单独一个函数：这是**唯一**会往列表尾部追加的地方，而 SSE 一直在
 * 往头部插新事件。两边都改同一个数组，所以插入时要按 seq 去重并重排，
 * 否则翻页与实时流交错时会出现重复行或顺序错乱。
 */
async function loadEarlierEvents(btn) {
  if (state.loadingEarlier) return;
  if (state.nextSinceSeq == null) { toast('后端未提供翻页游标'); return; }
  state.loadingEarlier = true;
  if (btn) { btn.disabled = true; btn.textContent = '载入中…'; }
  try {
    const data = await api('/v1/events/resume?since_seq=' + encodeURIComponent(state.nextSinceSeq));
    const older = (data.replay_events || []).slice().reverse();
    const seen = new Set(state.events.map(seqKey));
    for (const ev of older) {
      const k = seqKey(ev);
      if (seen.has(k)) continue;
      seen.add(k);
      state.events.push(ev);
    }
    state.replayIncomplete = data.replay_complete === false;
    state.nextSinceSeq = Number.isFinite(data.next_since_seq) ? data.next_since_seq : null;
    renderEvents();
  } catch (e) {
    toast('载入更早事件失败：' + e.message, 'bad');
    if (btn) { btn.disabled = false; btn.textContent = '载入更早'; }
  } finally {
    state.loadingEarlier = false;
  }
}

/** 事件去重键：优先 event_id，退化为 seq，再退化为时间+类型。 */
function seqKey(ev) {
  if (ev?.event_id) return 'id:' + ev.event_id;
  if (ev?.seq != null) return 'seq:' + ev.seq;
  return 't:' + (ev?.created_at || '') + '|' + (ev?.type || '');
}

/* shortHost 只留 host:port，标题栏放不下完整 URL。 */
function shortHost(u) {
  try { return new URL(u).host; } catch { return u; }
}

async function loadState(inst) {
  try {
    const data = await api('/v1/instruments/' + encodeURIComponent(inst.id) + '/state');
    state.states[inst.id] = data.state;
  } catch (e) {
    state.states[inst.id] = {connection: {value: e.message, quality: 'unknown'}};
  }
}

function render() {
  const titles = {
    instruments: ['仪器', '卡片即仪器的虚拟屏幕：拖动排序、切换三档大小、⚙ 打开全部设置'],
    leases: ['占用', '租约、强占与人工释放'],
    events: ['事件', '状态变化与审计流水'],
    knowledge: ['知识库', '手册、命令出处与脚本片段'],
    settings: ['配置', '服务与本机设置'],
  };
  const t = titles[state.view] || titles.instruments;
  $('#view-title').textContent = t[0];
  $('#view-subtitle').textContent = t[1];
  $('#hide-offline-wrap').classList.toggle('hidden', state.view !== 'instruments');
  if (state.view === 'instruments') renderInstruments();
  if (state.view === 'leases') renderLeases();
  if (state.view === 'events') renderEvents();
  if (state.view === 'knowledge') renderKnowledge();
  if (state.view === 'settings') renderSettings();
}

/* ---------------- 仪器卡片 ---------------- */

function isOnline(inst) {
  const conn = fieldState(inst.id, 'connection');
  if (conn && (conn.quality === 'unknown' || conn.quality === 'stale')) return false;
  return inst.online !== false;
}

function renderInstruments() {
  const ordered = state.cards
    .slice()
    .sort((a, b) => a.sort_order - b.sort_order || a.instrument.localeCompare(b.instrument))
    .filter(c => {
      const inst = instrumentOf(c.instrument);
      if (!inst) return false;
      if (c.hidden) return false;
      if (state.hideOffline && !isOnline(inst)) return false;
      if (!instrumentMatchesSourceFilter(inst)) return false;
      return true;
    });

  // 来源筛选条：只有存在远程源或占用时才出现（纯本地单机不必多一条 UI）。
  const opts = sourceFilterOptions();
  const showFilter = state.instruments.some(i => i.origin === 'remote') || state.leases.length > 0;
  if (!showFilter && state.sourceFilter !== 'all') state.sourceFilter = 'all';
  const filterBar = showFilter
    ? `<div class="source-filter" role="group" aria-label="按来源筛选">
        <span class="filter-label">来源</span>
        ${opts.map(o => `<button class="filter-pill${o.id === state.sourceFilter ? ' active' : ''}" data-source-filter="${escapeHtml(o.id)}">${escapeHtml(o.label)}<span class="count">${o.count}</span></button>`).join('')}
      </div>`
    : '';

  pruneWaveformStreams(ordered);
  if (!ordered.length) {
    content.innerHTML = filterBar + '<div class="empty">没有可显示的仪器卡片</div>';
  } else {
    content.innerHTML = filterBar + '<div class="grid" id="instrument-grid"></div>';
    const grid = $('#instrument-grid');
    for (const card of ordered) grid.appendChild(buildCard(instrumentOf(card.instrument), card));
    enableDrag(grid);
  }
  content.querySelectorAll('[data-source-filter]').forEach(btn => {
    btn.onclick = () => {
      state.sourceFilter = btn.dataset.sourceFilter;
      renderInstruments();
    };
  });
}

function buildCard(inst, card) {
  const size = resolveSize(inst, card.preferred_size);
  const el = document.createElement('article');
  el.className = 'card ' + size + (isOnline(inst) ? '' : ' offline');
  el.dataset.id = inst.id;
  el.draggable = false;

  const supported = supportedSizes(inst);
  const sizeItems = SIZES.map(s =>
    `<li role="menuitemradio" aria-checked="${s === size}" tabindex="${s === size ? '0' : '-1'}" data-size="${s}" ${supported.includes(s) ? '' : 'disabled'}>
      <span>${SIZE_LABEL[s]}<em>${s === 'small' ? '1列' : s === 'medium' ? '2列' : '整行'}</em></span>
      <span class="check-mark" aria-hidden="true">${s === size ? '✓' : ''}</span>
    </li>`
  ).join('');

  const conn = fieldState(inst.id, 'connection');
  const online = isOnline(inst);
  const status = online
    ? '<span class="status-badge is-online"><span class="status-dot"></span>在线</span>'
    : `<span class="status-badge is-offline" title="${escapeHtml(conn?.value || '')}"><span class="status-dot"></span>离线</span>`;
  const subtitle = `${inst.plugin} · v${inst.plugin_version}`;
  // 来源徽标：点击打开"徽标 / 名称"编辑弹层。层级链放 title，不占横向空间。
  const badge = badgeOf(inst);
  const hierarchy = hierarchyOf(inst);
  const badgeEl = `<button class="source-badge ${inst.origin === 'remote' ? 'is-remote' : 'is-local'}"
      data-edit-badge="${escapeHtml(inst.id)}"
      title="来源层级：${escapeHtml(hierarchy.join(' → '))}（点击修改徽标与名称）"
      aria-label="来源 ${escapeHtml(badge)}，点击修改徽标与名称">${escapeHtml(badge)}</button>`;

  el.innerHTML = `
    <header class="card-header">
      <div class="card-meta-row">
        <div class="card-meta-left">
          ${status}
          ${badgeEl}
          <span class="card-subtitle" title="${escapeHtml(inst.id)}">${escapeHtml(subtitle)}</span>
        </div>
        <div class="card-tools">
          <div class="size-menu-wrap">
            <button class="icon-btn size-trigger" aria-haspopup="menu" aria-expanded="false"
              aria-label="切换卡片尺寸，当前：${SIZE_LABEL[size]}" title="卡片尺寸：${SIZE_LABEL[size]}">
              <svg width="12" height="12" viewBox="0 0 12 12" aria-hidden="true"><path d="M2.5 4.5L6 8l3.5-3.5" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/></svg>
            </button>
            <ul class="size-popover" role="menu" hidden>${sizeItems}</ul>
          </div>
          <button class="icon-btn settings-btn" data-act="settings" aria-label="设备设置" title="全部设置">
            <svg width="15" height="15" viewBox="0 0 24 24" aria-hidden="true"><path d="M12 8a4 4 0 1 0 0 8 4 4 0 0 0 0-8Zm7.4 2a7.6 7.6 0 0 0-.1-1l2-1.5-2-3.4-2.4 1a8 8 0 0 0-1.7-1L15 2h-4l-.4 2.6a8 8 0 0 0-1.7 1l-2.4-1-2 3.4 2 1.5a7.6 7.6 0 0 0 0 2l-2 1.5 2 3.4 2.4-1a8 8 0 0 0 1.7 1L11 22h4l.4-2.6a8 8 0 0 0 1.7-1l2.4 1 2-3.4-2.1-1.5Z" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linejoin="round"/></svg>
          </button>
        </div>
      </div>
      <div class="card-title-row">
        <span class="card-grip" title="拖动排序" aria-label="拖动排序">
          <svg width="12" height="16" viewBox="0 0 12 16" aria-hidden="true"><circle cx="3" cy="3" r="1" fill="currentColor"/><circle cx="9" cy="3" r="1" fill="currentColor"/><circle cx="3" cy="8" r="1" fill="currentColor"/><circle cx="9" cy="8" r="1" fill="currentColor"/><circle cx="3" cy="13" r="1" fill="currentColor"/><circle cx="9" cy="13" r="1" fill="currentColor"/></svg>
        </span>
        <h2 class="card-title" title="${escapeHtml(inst.label)}">${escapeHtml(inst.label)}</h2>
      </div>
    </header>
    <div class="card-body${size === 'large' ? '' : ' scroll'}" data-body></div>`;

  const body = el.querySelector('[data-body]');
  body.innerHTML = renderCardBody(inst, card, size);

  bindSizeMenu(el, inst, size);
  el.querySelector('[data-act="settings"]').onclick = ev => {
    ev.stopPropagation();
    openSettings(inst.id);
  };
  // 来源徽标：卡片重绘会丢掉 DOM，所以每次渲染都重新绑（不做事件委托——
  // 委托要挂在 content 上，而 content.innerHTML 会被整段替换，反而更容易漏）。
  const badgeBtn = el.querySelector('[data-edit-badge]');
  if (badgeBtn) {
    badgeBtn.onclick = ev => {
      ev.stopPropagation();
      openMetaEditor(inst.id);
    };
  }

  bindCardWidgets(inst, el);
  if (!online) {
    body.querySelectorAll('input,select,button,[data-wave-toggle]').forEach(x => { x.disabled = true; });
  }
  return el;
}

/* 尺寸菜单：触发器和弹层总宽约 50px，不再是三个抢眼的文字按钮。 */
function bindSizeMenu(el, inst, currentSize) {
  const trigger = el.querySelector('.size-trigger');
  const menu = el.querySelector('.size-popover');
  const close = () => { menu.hidden = true; trigger.setAttribute('aria-expanded', 'false'); };
  const open = () => {
    document.querySelectorAll('.size-popover:not([hidden])').forEach(m => { m.hidden = true; });
    menu.hidden = false;
    trigger.setAttribute('aria-expanded', 'true');
    const active = menu.querySelector('[aria-checked="true"]:not([disabled])') || menu.querySelector('li:not([disabled])');
    active?.focus();
  };
  trigger.onclick = ev => { ev.stopPropagation(); menu.hidden ? open() : close(); };
  trigger.onkeydown = ev => {
    if (ev.key === 'ArrowDown' || ev.key === 'Enter' || ev.key === ' ') { ev.preventDefault(); open(); }
  };
  menu.querySelectorAll('li').forEach(li => {
    li.onclick = ev => {
      ev.stopPropagation();
      if (li.disabled) return;
      close();
      setCardSize(inst.id, li.dataset.size);
    };
    li.onkeydown = ev => {
      const items = [...menu.querySelectorAll('li:not([disabled])')];
      const i = items.indexOf(li);
      if (ev.key === 'ArrowDown') { ev.preventDefault(); items[(i + 1) % items.length]?.focus(); }
      if (ev.key === 'ArrowUp') { ev.preventDefault(); items[(i - 1 + items.length) % items.length]?.focus(); }
      if (ev.key === 'Home') { ev.preventDefault(); items[0]?.focus(); }
      if (ev.key === 'End') { ev.preventDefault(); items[items.length - 1]?.focus(); }
      if (ev.key === 'Escape') { ev.preventDefault(); close(); trigger.focus(); }
      if (ev.key === 'Enter' || ev.key === ' ') { ev.preventDefault(); li.click(); }
    };
  });
  document.addEventListener('click', ev => { if (!el.contains(ev.target)) close(); });
}

/* 按 manifest 的 layout/zone 渲染：三档是信息架构差异，不是宽度差异。
 *
 * 三档的分工（这是设计约束，不是样式微调）：
 *   小卡 = 一眼看完。一个主值 + 至多三条状态 + 一个动作键，不做滚动。
 *   中卡 = 可调。主值 + 常用设定项纵向排列，设定项按自然高度，不撑满留白。
 *   大卡 = 全景。主值放大 + 图表/波形占主区 + 侧栏放全部设定与回读。
 * 版面类型只决定"这些零件摆在哪"，零件本身由 panel() 统一产出，
 * 所以新仪器接进来不需要改 UI 代码。 */
function renderCardBody(inst, card, size) {
  const spec = inst.cards?.[size];
  if (!spec || !spec.supported) {
    return `<div class="empty">${escapeHtml(spec?.empty_message || '该插件不提供这一档卡片')}</div>`;
  }
  const widgets = spec.widgets || [];
  const used = new Set(widgets.flatMap(w => [w.field, w.secondary_field]).filter(Boolean));
  const rest = (spec.fields || []).filter(k => !used.has(k));
  const zone = name => widgets.filter(w => (w.zone || 'main') === name);
  const main = zone('main');
  const aside = zone('aside');
  const footer = zone('footer');
  const kv = keys => {
    const rows = keys.map(key => {
      const st = fieldState(inst.id, key);
      const f = fieldSpec(inst, key);
      if (!f || f.hidden) return '';
      return `<dt title="${escapeHtml(key)}">${escapeHtml(f.label || key)}</dt><dd>${escapeHtml(formatField(inst, key, st))} ${qualityBadge(st)}</dd>`;
    }).join('');
    return rows ? `<dl class="kv">${rows}</dl>` : '';
  };

  if (spec.layout === 'compact') {
    // 小卡：main 里挑一个主值当"头版"，其余压成状态格，动作键压到底栏。
    return `<div class="compact-layout">${renderPanel(inst, [...main, ...footer], size, {hero: true, stats: true, actions: true})}</div>`;
  }
  if (spec.layout === 'channels') {
    // 多通道仪器：每通道一个独立面板，各有自己的主值与动作键。
    const chans = [...new Set(widgets.map(widgetChannel).filter(Boolean))];
    const panels = chans.map(ch => {
      const ws = widgets.filter(w => widgetChannel(w) === ch);
      const keys = rest.filter(k => k.startsWith('ch' + ch + '_'));
      return `<section class="channel-panel">
        <h3>CH${ch}</h3>
        ${renderPanel(inst, ws, size, {hero: true, stats: true, actions: true})}
        ${kv(keys)}
      </section>`;
    }).join('');
    const other = rest.filter(k => !/^ch\d_/.test(k));
    return `<div class="channels-layout">${panels}</div>${kv(other)}`;
  }
  if (spec.layout === 'strip') {
    // 小卡的"多通道"专用形态：每个通道压成一行（名字 / 主值 / 状态 / 开关）。
    // 这是 1 列宽度下唯一读得下去的排版——两列面板会把每格挤到 60px 以内。
    const chans = [...new Set(widgets.map(widgetChannel).filter(Boolean))];
    const rows = chans.map(ch => {
      const ws = widgets.filter(w => widgetChannel(w) === ch);
      const hero = ws.find(isHeroWidget);
      const stats = ws.filter(w => w !== hero && !isActionWidget(w) && !isCanvasWidget(w));
      const action = ws.find(isActionWidget);
      return `<div class="strip-row">
        <span class="strip-name">CH${ch}</span>
        <span class="strip-value">${hero ? renderWidget(inst, hero, size, {hero: true}) : ''}</span>
        <span class="strip-state">${stats.map(w => renderWidget(inst, w, size, {stat: true})).join('')}</span>
        ${action ? renderWidget(inst, action, size, {action: true, inline: true}) : ''}
      </div>`;
    }).join('');
    return `<div class="strip-layout">${rows}</div>`;
  }
  if (spec.layout === 'scope') {
    // 示波器的波形区是主区，动作键（run/stop）放底栏——scope 的 main 里
    // 只会有波形控件，没有 switch，所以这里 actions 传 false 不会丢东西。
    return `<div class="scope-layout">
      <div class="scope-main">${renderPanel(inst, main, size, {hero: true})}</div>
      <aside class="scope-aside">${renderRows(inst, aside, size)}${kv(rest)}</aside>
      <div class="scope-footer">${renderStats(inst, footer, size)}</div>
    </div>`;
  }
  if (spec.layout === 'split' || spec.layout === 'meter') {
    // actions:true 是必须的——不加这一项，开关会被静默丢掉
    // （实测：电源大卡的输出开关整个消失，卡片上没有任何开/关入口）。
    return `<div class="split-layout">
      <div class="split-main">${renderPanel(inst, [...main, ...footer], size, {hero: true, stats: true, actions: true})}</div>
      <aside class="split-aside">${renderRows(inst, aside, size)}${kv(rest)}</aside>
    </div>`;
  }
  if (spec.layout === 'stack') {
    // 中卡（单通道设备）：设定项一行一条、按自然高度排列，底部收一行状态。
    // 不用 flex:1 —— 那会把两个控件拉成两个大空框（这是上一版的真实缺陷）。
    return `<div class="stack-layout">
      <div class="stack-rows">${renderRows(inst, main, size)}</div>
      <div class="stack-stats">${renderStats(inst, footer, size)}</div>
    </div>`;
  }
  return renderRows(inst, widgets, size) + kv(rest);
}

/** 通道号：优先看 id 尾数字（out1 / freq2），其次看字段名 chN_。 */
function widgetChannel(w) {
  const byField = /^ch(\d)_/.exec(w.field || '') || /^ch(\d)_/.exec(w.secondary_field || '');
  if (byField) return byField[1];
  const byID = /(\d)$/.exec(w.id || '');
  return byID ? byID[1] : '';
}

function isActionWidget(w) { return w.type === 'switch'; }
function isCanvasWidget(w) { return w.type === 'waveform' || w.type === 'chart'; }
function isHeroWidget(w) {
  if (isActionWidget(w) || isCanvasWidget(w) || w.compact) return false;
  return w.type === 'setpoint' || w.type === 'readback' || w.type === 'text';
}

/** panel 是小卡/通道面板的骨架：主值 → 画布 → 状态格 → 动作键。
 *
 * 主值优先取插件显式标记的 primary；没标时取第一个读数控件（设定值优先于
 * 回读，因为"设了多少"比"实测多少"更像一张卡片的脸）。剩下的读数压成状态行，
 * 这样小卡不会变成"一堆同样大小的数字"。
 *
 * 两种骨架：
 *   - 有画布（示波器/趋势图）：画布 flex:1 吃掉剩余高度，其余紧凑排列。
 *   - 没有画布：按内容自然排列，不拉伸——拉伸会留下大片空白。 */
function renderPanel(inst, list, size, opts = {}) {
  const candidates = opts.hero ? list.filter(isHeroWidget) : [];
  const explicit = candidates.find(w => w.primary);
  const heroW = explicit || candidates.find(w => w.type !== 'text') || candidates[0] || null;
  const canvases = list.filter(isCanvasWidget);
  const actions = opts.actions ? list.filter(isActionWidget) : [];
  const stats = opts.stats
    ? list.filter(w => w !== heroW && !isActionWidget(w) && !isCanvasWidget(w))
    : [];
  const cls = canvases.length ? 'wpanel has-canvas' : 'wpanel';
  return `
    <div class="${cls}">
      ${heroW ? `<div class="wpanel-hero">${renderWidget(inst, heroW, size, {hero: true})}</div>` : ''}
      ${stats.length ? `<div class="wpanel-stats">${stats.map(w => renderWidget(inst, w, size, {stat: true})).join('')}</div>` : ''}
      ${canvases.map(w => `<div class="wpanel-canvas">${renderWidget(inst, w, size)}</div>`).join('')}
      ${actions.length ? `<div class="wpanel-actions">${actions.map(w => renderWidget(inst, w, size, {action: true})).join('')}</div>` : ''}
    </div>`;
}

/** 纵向设定项（中卡/大卡侧栏）：一行一条，按自然高度。 */
function renderRows(inst, list, size) {
  return list.map(w => `<div class="layout-row">${renderWidget(inst, w, size, {row: true})}</div>`).join('');
}

/** 底部状态行：压成小字，不抢主值。 */
function renderStats(inst, list, size) {
  if (!list.length) return '';
  return `<div class="wpanel-stats">${list.map(w => renderWidget(inst, w, size, {stat: true})).join('')}</div>`;
}

function renderWidget(inst, w, size, opts = {}) {
  const st = fieldState(inst.id, w.field);
  const spec = fieldSpec(inst, w.field);
  const label = w.title || spec?.label || w.field;
  const value = st?.value;
  const compact = opts.stat || w.compact;

  switch (w.type) {
    case 'readback': {
      const unit = spec?.unit ? `<span class="unit">${escapeHtml(spec.unit)}</span>` : '';
      if (compact) return `<div class="compact-stat"><span>${escapeHtml(label)}</span><strong>${escapeHtml(formatNumber(value, spec))}${unit}</strong>${qualityBadge(st)}</div>`;
      return `<div class="readout${opts.hero ? ' hero' : ''}" title="${escapeHtml(label)}"><span class="label">${escapeHtml(label)}</span><span class="value">${escapeHtml(formatNumber(value, spec))}</span>${unit}${qualityBadge(st)}</div>`;
    }
    case 'text':
      if (compact) return `<div class="compact-stat"><span>${escapeHtml(label)}</span><strong>${escapeHtml(formatField(inst, w.field, st))}</strong>${qualityBadge(st)}</div>`;
      return `<div class="readout text${opts.hero ? ' hero' : ''}"><span class="label">${escapeHtml(label)}</span><span class="value text-value">${escapeHtml(formatField(inst, w.field, st))}</span>${qualityBadge(st)}</div>`;
    case 'setpoint':
      return renderSetpoint(inst, w, spec, st, opts);
    case 'switch':
      return renderSwitch(inst, w, spec, st, opts);
    case 'chart':
      return `<div class="chart-box" data-chart="${escapeHtml(w.field)}">
        <canvas data-canvas></canvas>
        <div class="chart-empty">${escapeHtml(w.title || '')}：随状态事件累积</div>
      </div>`;
    case 'waveform':
      return renderWaveform(inst, w);
    case 'screen':
      // 宿主内置的 VNC 屏幕控件，实现在 vnc.js（不在本文件里生长）。
      return window.IHVnc ? window.IHVnc.renderScreen(inst, w, size, opts) : '';
    default:
      return '';
  }
}

/* 设定值 + 回读 + 开关合成一个控件。
 * 关键点：设定框失焦/回车才提交（不每敲一键发命令），回读独立显示，
 * 开关单独一个圆形键（不与设定框相邻，避免误触）。 */
function renderSetpoint(inst, w, spec, st, opts = {}) {
  const unit = spec?.unit || '';
  const current = st?.value ?? '';
  const secondary = w.secondary_field ? fieldState(inst.id, w.secondary_field) : null;
  const secSpec = w.secondary_field ? fieldSpec(inst, w.secondary_field) : null;
  const readback = secondary
    ? `<div class="sp-readback">实测 ${escapeHtml(formatNumber(secondary.value, secSpec))}${secSpec?.unit ? ' ' + escapeHtml(secSpec.unit) : ''}</div>`
    : '';
  const isEnum = (spec?.options || []).length > 0;
  const input = isEnum
    ? `<select class="sp-input" data-setpoint="${escapeHtml(w.field)}" data-op="${escapeHtml(w.operation || '')}">${spec.options.map(o => `<option value="${escapeHtml(o)}" ${String(current).toUpperCase() === String(o).toUpperCase() ? 'selected' : ''}>${escapeHtml(o)}</option>`).join('')}</select>`
    : `<input class="sp-input" type="number" inputmode="decimal"
        data-setpoint="${escapeHtml(w.field)}" data-op="${escapeHtml(w.operation || '')}"
        ${spec?.min != null ? `min="${spec.min}"` : ''} ${spec?.max != null ? `max="${spec.max}"` : ''}
        ${spec?.step != null ? `step="${spec.step}"` : 'step="any"'}
        value="${escapeHtml(current)}">`;
  const cls = ['setpoint-widget'];
  if (opts.hero) cls.push('hero');
  if (opts.row) cls.push('row');
  if (opts.stat) cls.push('stat');
  return `<div class="${cls.join(' ')}">
    <div>
      <div class="sp-main">
        <span class="sp-label">${escapeHtml(w.title || spec?.label || w.field)}${unit ? `<span class="sp-unit">${escapeHtml(unit)}</span>` : ''}</span>
        ${input}
      </div>
      ${readback}
    </div>
  </div>`;
}

function renderSwitch(inst, w, spec, st, opts = {}) {
  const on = st?.value === true;
  const secondary = w.secondary_field ? fieldState(inst.id, w.secondary_field) : null;
  const secSpec = w.secondary_field ? fieldSpec(inst, w.secondary_field) : null;
  if (opts.action) {
    // 动作键形态：只有标签 + 圆形键，不带空白的设定框
    if (opts.inline) {
      return `<button class="power-btn small${on ? ' on' : ''}" data-switch="${escapeHtml(w.field)}" data-op="${escapeHtml(w.operation || '')}" title="${on ? '点击关闭' : '点击开启'}">${on ? 'ON' : 'OFF'}</button>`;
    }
    return `<div class="switch-action">
      <span class="sp-label">${escapeHtml(w.title || spec?.label || '输出')}</span>
      <span class="switch-state" style="color:${on ? '#7ee787' : 'var(--muted)'}">${on ? '已开启' : '已关闭'}</span>
      <button class="power-btn${on ? ' on' : ''}" data-switch="${escapeHtml(w.field)}" data-op="${escapeHtml(w.operation || '')}" title="${on ? '点击关闭' : '点击开启'}">${on ? 'ON' : 'OFF'}</button>
    </div>`;
  }
  return `<div class="setpoint-widget">
    <div>
      <div class="sp-main"><span class="sp-label">${escapeHtml(w.title || spec?.label || '输出')}</span>
      <span style="font-size:13px;font-weight:600;color:${on ? '#7ee787' : 'var(--muted)'}">${on ? '已开启' : '已关闭'}</span></div>
      ${secondary ? `<div class="sp-readback">${escapeHtml(secSpec?.label || w.secondary_field)} ${escapeHtml(formatNumber(secondary.value, secSpec))}${secSpec?.unit ? ' ' + escapeHtml(secSpec.unit) : ''}</div>` : ''}
    </div>
    <button class="power-btn${on ? ' on' : ''}" data-switch="${escapeHtml(w.field)}" data-op="${escapeHtml(w.operation || '')}" title="${on ? '点击关闭' : '点击开启'}">${on ? 'ON' : 'OFF'}</button>
  </div>`;
}

/* ---------------- 卡片交互 ---------------- */

function bindCardWidgets(inst, el) {
  // 设定值：失焦或回车提交
  el.querySelectorAll('[data-setpoint]').forEach(input => {
    const commit = async () => {
      const key = input.dataset.setpoint;
      const opId = input.dataset.op;
      if (!opId) return;
      const spec = fieldSpec(inst, key);
      const raw = input.value;
      let value = raw;
      if (spec?.type === 'number') {
        value = Number(raw);
        if (!Number.isFinite(value)) { input.classList.add('invalid'); return; }
        if (spec.min != null && value < spec.min) { toast(`最小 ${spec.min}${spec.unit || ''}`, 'bad'); input.classList.add('invalid'); return; }
        if (spec.max != null && value > spec.max) { toast(`最大 ${spec.max}${spec.unit || ''}`, 'bad'); input.classList.add('invalid'); return; }
      }
      input.classList.remove('invalid');
      const current = fieldState(inst.id, key)?.value;
      if (String(current) === String(value)) return;
      const op = (inst.operations || []).find(o => o.id === opId);
      // 事件处理函数里**必须**吞掉异常：runOperation 已经 toast 过，
      // 再抛出去就变成 unhandled rejection（浏览器 console 里一条
      // "pageerror"，验收按报错处理，但用户其实已经看到提示了）。
      try { await runOperation(inst, op, {[key]: value}); } catch { /* 已 toast */ }
    };
    input.addEventListener('keydown', e => { if (e.key === 'Enter') { e.preventDefault(); input.blur(); } });
    input.addEventListener('blur', commit);
    input.addEventListener('input', () => input.classList.remove('invalid'));
  });

  // 开关：二次确认（自定义弹层）
  el.querySelectorAll('[data-switch]').forEach(btn => {
    btn.onclick = async ev => {
      ev.stopPropagation();
      const key = btn.dataset.switch;
      const opId = btn.dataset.op;
      if (!opId) return;
      const on = fieldState(inst.id, key)?.value === true;
      const op = (inst.operations || []).find(o => o.id === opId);
      const params = {on: !on};
      // 带负载校验的插件（SDG）：用当前负载作为 expect_load，避免幅度误判
      if (op?.parameters?.expect_load) {
        params.expect_load = fieldState(inst.id, 'ch' + (opId.match(/_ch(\d)$/) || [])[1] + '_load')?.value || 'HZ';
      }
      try { await runOperation(inst, op, params, {confirmTitle: on ? '关闭输出' : '开启输出'}); } catch { /* 已 toast */ }
    };
  });

  el.querySelectorAll('[data-chart]').forEach(box => drawChart(inst, box, box.dataset.chart));
  el.querySelectorAll('[data-wave-key]').forEach(box => bindWaveform(inst, box));
}

/* ---------------- 真实波形流（不是截图） ---------------- */

const waveStreams = new Map();
/* 通道色：深色主题用亮色（在 #0a0f16 上清楚），浅色主题用同色相更深的一档
 * （亮黄/亮蓝压在白底上会糊成一片）。两套都从主题变量里取不到——它们是
 * 数据编码色，不是 UI 语义色，所以在这里按明暗各给一组。 */
const WAVE_COLORS_DARK = {C1: '#e3b341', C2: '#58a6ff', C3: '#3fb950', C4: '#d75fd7'};
const WAVE_COLORS_LIGHT = {C1: '#9a6700', C2: '#0969da', C3: '#1a7f37', C4: '#a03bb0'};

function waveColors() {
  return isDarkTheme() ? WAVE_COLORS_DARK : WAVE_COLORS_LIGHT;
}

function renderWaveform(inst, w) {
  const key = inst.id + '/' + (w.id || 'wave');
  const channels = w.parameters?.channels || ['C1'];
  const interval = w.parameters?.interval_ms || 700;
  const stream = waveStreams.get(key);
  const running = !!stream?.running;
  return `<div class="waveform-box" data-wave-key="${escapeHtml(key)}"
      data-channels="${escapeHtml(JSON.stringify(channels))}" data-interval="${interval}">
    <div class="wave-toolbar">
      <button class="wave-toggle" data-wave-toggle aria-label="${running ? '暂停波形' : '启动波形'}" title="${running ? '暂停' : '启动波形流'}">
        ${running
          ? '<svg width="12" height="12" viewBox="0 0 12 12"><path d="M3 2h2v8H3zm4 0h2v8H7z" fill="currentColor"/></svg>'
          : '<svg width="12" height="12" viewBox="0 0 12 12"><path d="M3 1.5L10 6 3 10.5z" fill="currentColor"/></svg>'}
      </button>
      <span class="wave-status">${running ? '波形流运行中' : '波形流未启动'}</span>
      <span class="wave-fresh"></span>
    </div>
    <div class="wave-canvas-wrap">
      <canvas data-wave-canvas></canvas>
      <div class="wave-empty">点击播放读取真实波形<br><small>读取会短暂 STOP→RUN，已由插件声明副作用</small></div>
    </div>
  </div>`;
}

function bindWaveform(inst, box) {
  const key = box.dataset.waveKey;
  let stream = waveStreams.get(key);
  if (!stream) {
    stream = {
      key, inst, box, running: false, timer: null, lease: null,
      channels: JSON.parse(box.dataset.channels || '["C1"]'),
      interval: Number(box.dataset.interval) || 700,
      data: new Map(), failures: 0,
    };
    waveStreams.set(key, stream);
  }
  stream.box = box;
  const btn = box.querySelector('[data-wave-toggle]');
  btn.onclick = async ev => {
    ev.stopPropagation();
    if (stream.running) {
      pauseWaveform(stream);
    } else {
      await startWaveform(stream);
    }
  };
  updateWaveformUI(stream);
  if (stream.data.size) drawWaveform(stream);
}

async function startWaveform(stream) {
  const ok = await confirmDialog({
    title: '启动真实波形流',
    desc: '每次刷新会短暂停止采集，读取 PREamble + WORD 数据后再恢复运行。',
    facts: [
      ['设备', stream.inst.label],
      ['通道', stream.channels.join(' / ')],
      ['刷新间隔', stream.interval + ' ms'],
      ['副作用', 'STOP → 读波形 → RUN'],
    ],
    warn: '不要与其它需要连续采集的任务同时使用。可随时暂停，暂停不会关闭仪器输出。',
  });
  if (!ok) return;
  try {
    stream.lease = await ensureLease(stream.inst, ['instrument']);
    stream.running = true;
    stream.failures = 0;
    updateWaveformUI(stream);
    await waveTick(stream);
  } catch (e) {
    stream.running = false;
    updateWaveformUI(stream, e.message);
    toast('波形流启动失败：' + e.message, 'bad');
  }
}

function pauseWaveform(stream) {
  stream.running = false;
  if (stream.timer) clearTimeout(stream.timer);
  stream.timer = null;
  updateWaveformUI(stream);
}

async function waveTick(stream) {
  if (!stream.running) return;
  const wrap = stream.box.querySelector('.wave-canvas-wrap');
  const width = wrap?.getBoundingClientRect().width || 800;
  // 约 1.5 点/像素：足够表现形状，又不把 1M 点全拉到前端。
  const points = Math.max(800, Math.min(2400, Math.round(width * 1.5)));
  try {
    for (const channel of stream.channels) {
      const out = await api(`/v1/instruments/${encodeURIComponent(stream.inst.id)}/operations/waveform`, {
        method: 'POST',
        body: JSON.stringify({
          arguments: {channel, points},
          request_id: crypto.randomUUID(),
          lease_id: stream.lease.id,
          fencing_token: stream.lease.fencing_token,
          source: 'human',
        }),
      });
      stream.data.set(channel, out.result);
    }
    stream.failures = 0;
    drawWaveform(stream);
    updateWaveformUI(stream);
  } catch (e) {
    stream.failures++;
    updateWaveformUI(stream, e.message);
    if (stream.failures >= 3) {
      stream.running = false;
      updateWaveformUI(stream, '连续失败，已暂停：' + e.message);
      return;
    }
  }
  if (stream.running) {
    stream.timer = setTimeout(() => waveTick(stream), stream.interval);
  }
}

function updateWaveformUI(stream, error = '') {
  const box = stream.box;
  if (!box) return;
  const btn = box.querySelector('[data-wave-toggle]');
  const status = box.querySelector('.wave-status');
  const fresh = box.querySelector('.wave-fresh');
  const empty = box.querySelector('.wave-empty');
  if (btn) {
    btn.innerHTML = stream.running
      ? '<svg width="12" height="12" viewBox="0 0 12 12"><path d="M3 2h2v8H3zm4 0h2v8H7z" fill="currentColor"/></svg>'
      : '<svg width="12" height="12" viewBox="0 0 12 12"><path d="M3 1.5L10 6 3 10.5z" fill="currentColor"/></svg>';
    btn.setAttribute('aria-label', stream.running ? '暂停波形' : '启动波形');
  }
  if (status) status.textContent = error || (stream.running ? '波形流运行中' : (stream.data.size ? '已暂停' : '波形流未启动'));
  if (fresh) {
    const times = [...stream.data.values()].map(d => new Date(d.captured_at).getTime()).filter(Number.isFinite);
    fresh.textContent = times.length ? '更新于 ' + new Date(Math.max(...times)).toLocaleTimeString() : '';
  }
  if (empty) empty.style.display = stream.data.size ? 'none' : '';
}

function drawWaveform(stream) {
  const canvas = stream.box?.querySelector('[data-wave-canvas]');
  const wrap = stream.box?.querySelector('.wave-canvas-wrap');
  if (!canvas || !wrap) return;
  const rect = wrap.getBoundingClientRect();
  if (rect.width < 20 || rect.height < 20) return;
  const dpr = window.devicePixelRatio || 1;
  canvas.width = rect.width * dpr;
  canvas.height = rect.height * dpr;
  const ctx = canvas.getContext('2d');
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
  ctx.clearRect(0, 0, rect.width, rect.height);

  const datasets = [...stream.data.entries()].filter(([, d]) => Array.isArray(d?.volts) && d.volts.length);
  if (!datasets.length) return;
  let min = Infinity, max = -Infinity, span = 0;
  for (const [, d] of datasets) {
    min = Math.min(min, d.min_v); max = Math.max(max, d.max_v); span = Math.max(span, d.time_span_s || 0);
  }
  if (!Number.isFinite(min) || !Number.isFinite(max)) return;
  if (min === max) { min -= 1; max += 1; }
  const pad = (max - min) * 0.08;
  min -= pad; max += pad;

  const L = 54, R = 12, T = 26, B = 28;
  const w = rect.width - L - R, h = rect.height - T - B;
  const x = i => L + w * i;
  const y = v => T + h * (1 - (v - min) / (max - min));

  // 画布配色随主题：网格/文字/触发线全部取自 CSS 变量，切主题时由
  // redrawCanvases() 重新调用本函数，不会留下"亮底 + 深色网格"的错配。
  const th = canvasTheme();

  // 10×8 示波器网格
  ctx.strokeStyle = th.grid; ctx.lineWidth = 1;
  for (let i = 0; i <= 10; i++) {
    ctx.beginPath(); ctx.moveTo(L + w * i / 10, T); ctx.lineTo(L + w * i / 10, T + h); ctx.stroke();
  }
  for (let i = 0; i <= 8; i++) {
    ctx.beginPath(); ctx.moveTo(L, T + h * i / 8); ctx.lineTo(L + w, T + h * i / 8); ctx.stroke();
  }
  // 中心线更亮
  ctx.strokeStyle = th.gridStrong;
  ctx.beginPath(); ctx.moveTo(L, y(0)); ctx.lineTo(L + w, y(0)); ctx.stroke();

  // 触发电平线
  const level = fieldState(stream.inst.id, 'trigger_level')?.value;
  if (typeof level === 'number' && level >= min && level <= max) {
    ctx.strokeStyle = th.warn; ctx.setLineDash([4, 4]);
    ctx.beginPath(); ctx.moveTo(L, y(level)); ctx.lineTo(L + w, y(level)); ctx.stroke();
    ctx.setLineDash([]);
  }

  // 多通道叠加（通道色按主题取一套：亮底上用更深的一档才看得清）
  const colors = waveColors();
  for (const [channel, d] of datasets) {
    ctx.strokeStyle = colors[channel] || th.accent;
    ctx.lineWidth = 1.35;
    ctx.beginPath();
    d.volts.forEach((v, i) => {
      const px = L + w * i / (d.volts.length - 1);
      const py = y(v);
      i ? ctx.lineTo(px, py) : ctx.moveTo(px, py);
    });
    ctx.stroke();
    ctx.fillStyle = ctx.strokeStyle;
    ctx.font = '11px system-ui';
    ctx.fillText(channel, L + 6 + (Object.keys(colors).indexOf(channel) * 34), 15);
  }

  // 刻度标注
  ctx.fillStyle = th.text; ctx.font = '10px system-ui';
  ctx.fillText(formatNumber(max, {decimals: 3}) + ' V', 4, T + 4);
  ctx.fillText(formatNumber(min, {decimals: 3}) + ' V', 4, T + h);
  ctx.fillText(formatSeconds(0), L, rect.height - 8);
  ctx.fillText(formatSeconds(span / 2), L + w / 2 - 12, rect.height - 8);
  ctx.fillText(formatSeconds(span), L + w - 36, rect.height - 8);
}

function formatSeconds(v) {
  if (!Number.isFinite(v)) return '';
  if (v === 0) return '0 s';
  if (Math.abs(v) < 1e-6) return (v * 1e9).toFixed(0) + ' ns';
  if (Math.abs(v) < 1e-3) return (v * 1e6).toFixed(0) + ' µs';
  if (Math.abs(v) < 1) return (v * 1e3).toFixed(0) + ' ms';
  return v.toFixed(2) + ' s';
}

function pruneWaveformStreams(orderedCards) {
  const visible = new Set();
  for (const c of orderedCards) {
    const inst = instrumentOf(c.instrument);
    const size = resolveSize(inst, c.preferred_size);
    const spec = inst?.cards?.[size];
    for (const w of spec?.widgets || []) {
      if (w.type === 'waveform') visible.add(inst.id + '/' + (w.id || 'wave'));
    }
  }
  for (const [key, stream] of waveStreams) {
    if (!visible.has(key)) pauseWaveform(stream);
  }
}

/* 极简趋势图：只画当前会话里见过的最小/最大值区间，不做假数据。
 *
 * `push:false` 用于**主题切换后的重画**——重画不能往历史里再塞一个点，
 * 否则切一次主题就凭空多一个采样（数据是假的）。
 */
const chartHistory = new Map();
function drawChart(inst, box, field, opts = {}) {
  const canvas = box.querySelector('[data-canvas]');
  if (!canvas) return;
  const st = fieldState(inst.id, field);
  const spec = fieldSpec(inst, field);
  const key = inst.id + '/' + field;
  const hist = chartHistory.get(key) || [];
  if (opts.push !== false && typeof st?.value === 'number' && Number.isFinite(st.value)) {
    hist.push({t: Date.now(), v: st.value});
    while (hist.length > 240) hist.shift();
    chartHistory.set(key, hist);
  }
  const dpr = window.devicePixelRatio || 1;
  const rect = box.getBoundingClientRect();
  if (rect.width < 10 || rect.height < 10) return;
  canvas.width = rect.width * dpr;
  canvas.height = rect.height * dpr;
  const ctx = canvas.getContext('2d');
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
  ctx.clearRect(0, 0, rect.width, rect.height);
  if (hist.length < 2) {
    box.classList.remove('has-data');
    return;
  }
  box.classList.add('has-data');
  const values = hist.map(h => h.v);
  let min = Math.min(...values), max = Math.max(...values);
  if (min === max) { min -= 1; max += 1; }
  const pad = 8, w = rect.width - pad * 2, h = rect.height - pad * 2;
  const th = canvasTheme();
  ctx.strokeStyle = th.grid;
  ctx.lineWidth = 1;
  for (let i = 0; i <= 3; i++) {
    const y = pad + h * i / 3;
    ctx.beginPath(); ctx.moveTo(pad, y); ctx.lineTo(pad + w, y); ctx.stroke();
  }
  ctx.strokeStyle = th.accent;
  ctx.lineWidth = 1.6;
  ctx.beginPath();
  hist.forEach((pt, i) => {
    const x = pad + w * (i / (hist.length - 1));
    const y = pad + h * (1 - (pt.v - min) / (max - min));
    i ? ctx.lineTo(x, y) : ctx.moveTo(x, y);
  });
  ctx.stroke();
  ctx.fillStyle = th.text;
  ctx.font = '10px system-ui';
  ctx.fillText(formatNumber(max, spec) + (spec?.unit ? ' ' + spec.unit : ''), pad + 2, pad + 9);
  ctx.fillText(formatNumber(min, spec), pad + 2, pad + h + 2);
}

/* ---------------- 拖动排序（一维顺序 + 网格吸附） ---------------- */

let dragState = null;

function enableDrag(grid) {
  grid.querySelectorAll('.card').forEach(card => {
    const grip = card.querySelector('.card-grip');
    if (!grip) return;
    grip.addEventListener('pointerdown', ev => {
      ev.preventDefault();
      const rect = card.getBoundingClientRect();
      dragState = {card, grid, offsetX: ev.clientX - rect.left, offsetY: ev.clientY - rect.top, startX: ev.clientX, startY: ev.clientY, moved: false};
      card.classList.add('dragging');
      grip.setPointerCapture(ev.pointerId);
      document.addEventListener('pointermove', onDragMove);
      document.addEventListener('pointerup', onDragEnd, {once: true});
    });
  });
}

function onDragMove(ev) {
  if (!dragState) return;
  const {card, grid} = dragState;
  if (Math.abs(ev.clientX - dragState.startX) > 4 || Math.abs(ev.clientY - dragState.startY) > 4) dragState.moved = true;
  if (!dragState.moved) return;
  // 用中心点判定落点：命中哪张卡片就插到它前面/后面
  const cards = [...grid.querySelectorAll('.card:not(.dragging)')];
  let target = null;
  for (const other of cards) {
    const r = other.getBoundingClientRect();
    if (ev.clientX >= r.left && ev.clientX <= r.right && ev.clientY >= r.top && ev.clientY <= r.bottom) {
      target = other;
      break;
    }
  }
  cards.forEach(c => c.classList.remove('drop-target'));
  if (target) {
    target.classList.add('drop-target');
    const r = target.getBoundingClientRect();
    const after = (ev.clientX - r.left) > r.width / 2;
    grid.insertBefore(card, after ? target.nextSibling : target);
  }
}

async function onDragEnd() {
  document.removeEventListener('pointermove', onDragMove);
  if (!dragState) return;
  const {card, grid, moved} = dragState;
  card.classList.remove('dragging');
  grid.querySelectorAll('.drop-target').forEach(c => c.classList.remove('drop-target'));
  dragState = null;
  if (!moved) return;
  // DOM 顺序 = 新的一维顺序，按步长 1000 重新编号后落盘
  const ids = [...grid.querySelectorAll('.card')].map(c => c.dataset.id);
  const byId = new Map(state.cards.map(c => [c.instrument, c]));
  state.cards = ids.map((id, i) => {
    const prev = byId.get(id) || {instrument: id, preferred_size: 'medium', hidden: false};
    return {...prev, sort_order: (i + 1) * 1000};
  });
  // 未显示（隐藏/离线过滤掉）的卡片保留在末尾，避免拖动把它们的顺序弄丢
  for (const c of byId.values()) {
    if (!ids.includes(c.instrument)) state.cards.push(c);
  }
  try {
    await api('/v1/ui/cards', {method: 'POST', body: JSON.stringify({cards: state.cards})});
    toast('顺序已保存');
  } catch (e) {
    toast('保存顺序失败：' + e.message, 'bad');
  }
  renderInstruments();
}

async function setCardSize(id, size) {
  const inst = instrumentOf(id);
  const resolved = resolveSize(inst, size);
  if (resolved !== size) toast(`该插件不支持${SIZE_LABEL[size]}卡，已用${SIZE_LABEL[resolved]}卡`, '');
  state.cards = state.cards.map(c => c.instrument === id ? {...c, preferred_size: size} : c);
  try {
    await api('/v1/ui/cards', {method: 'POST', body: JSON.stringify({cards: state.cards})});
  } catch (e) {
    toast('保存卡片大小失败：' + e.message, 'bad');
  }
  renderInstruments();
}

/* ---------------- 操作执行（租约 + 确认） ---------------- */

/** 拿一张可用租约。
 *
 * 缓存规则要小心：`state.leases` 是**页面打开时的快照 + 自己新建的**，
 * 别人（另一个 agent、验收脚本、TTL 到期）释放之后页面并不知道。
 * 于是下一次操作会拿一个已失效的 lease_id 去执行，后端回 409
 * `lease_required` —— 这正是验收里看到的"点一下报错、再点一下才行"。
 *
 * 两道保险：
 *   1. 选缓存前先看 `expires_at`，已过期的不算；
 *   2. 执行失败且错误是 lease 相关时，**丢掉缓存重取一次**（见 runOperation）。
 */
function leaseUsable(l, instrumentID, resource) {
  if (!l || l.instrument !== instrumentID) return false;
  if (l.mode !== 'exclusive') return false;
  if (l.resource !== resource && l.resource !== 'instrument') return false;
  const exp = new Date(l.expires_at).getTime();
  return Number.isFinite(exp) ? exp > Date.now() + 2000 : true;
}

async function ensureLease(inst, resources, {force = false} = {}) {
  const resource = (resources && resources[0]) || 'instrument';
  if (!force) {
    const mine = state.leases.find(l => leaseUsable(l, inst.id, resource));
    if (mine) return mine;
  } else {
    // 强制重取：把该设备所有缓存租约丢掉，避免再选中失效的那张。
    state.leases = state.leases.filter(l => l.instrument !== inst.id);
  }
  const lease = await api('/v1/leases', {
    method: 'POST',
    body: JSON.stringify({instrument: inst.id, resource: 'instrument', mode: 'exclusive', purpose: 'UI operation', ttl_seconds: 600, force: true}),
  });
  state.leases.push(lease);
  return lease;
}

/** 错误是否属于"租约失效/缺失"——这类错误可以安全地重取租约后重试一次。 */
function isLeaseError(e) {
  const msg = String(e?.message || '');
  return /lease_required|lease not found|lease belongs|fencing|409|conflict/i.test(msg);
}

async function runOperation(inst, op, args, opts = {}) {
  if (!op) { toast('未知操作', 'bad'); return; }
  try {
    const needsConfirm = op.confirm || op.risk === 'output' || op.risk === 'danger';
    if (needsConfirm) {
      const facts = [
        ['设备', `${inst.label} (${inst.id})`],
        ['操作', `${op.label || op.id}`],
        ['参数', Object.keys(args || {}).length ? JSON.stringify(args) : '—'],
        ['风险', op.risk],
        ['影响资源', (op.resources || []).join(', ') || 'instrument'],
      ];
      if (op.side_effects?.length) facts.push(['副作用', op.side_effects.join('；')]);
      const ok = await confirmDialog({
        title: opts.confirmTitle || `${op.label || op.id}`,
        desc: op.description || '',
        facts,
        warn: op.human_only ? '此操作只能由人类执行。' : '',
        danger: op.risk === 'danger' || op.risk === 'output',
      });
      if (!ok) return;
    }
    const isReadOnly = op.risk === 'read_only';
    const buildBody = lease => {
      const body = {
        arguments: args || {},
        request_id: crypto.randomUUID(),
        confirm: needsConfirm,
        source: 'human',
      };
      if (lease) { body.lease_id = lease.id; body.fencing_token = lease.fencing_token; }
      return body;
    };
    const url = `/v1/instruments/${encodeURIComponent(inst.id)}/operations/${encodeURIComponent(op.id)}`;
    let lease = isReadOnly ? null : await ensureLease(inst, op.resources);
    let result;
    try {
      result = await api(url, {method: 'POST', body: JSON.stringify(buildBody(lease))});
    } catch (e) {
      // 缓存租约可能已被别人释放/TTL 到期。这类错误**不是**用户操作失败，
      // 重取一张租约重试一次；仍失败才把错误抛给用户。
      if (isReadOnly || !isLeaseError(e)) throw e;
      state.leases = state.leases.filter(l => l.instrument !== inst.id);
      lease = await ensureLease(inst, op.resources, {force: true});
      result = await api(url, {method: 'POST', body: JSON.stringify(buildBody(lease))});
    }
    toast(`${op.label || op.id} 完成`, 'good');
    await loadState(inst);
    render();
    if (state.settingsFor === inst.id) renderSettingsSheet();
    return result;
  } catch (e) {
    toast(`${op.label || op.id} 失败：${e.message}`, 'bad');
    throw e;
  }
}

/* 自定义确认弹层：不用浏览器原生 confirm（原生样式在深色主题里很丑）。 */
function confirmDialog({title, desc, facts, warn, danger}) {
  return new Promise(resolve => {
    $('#confirm-title').textContent = title || '确认操作';
    $('#confirm-desc').textContent = desc || '';
    $('#confirm-facts').innerHTML = (facts || []).map(([k, v]) =>
      `<dt>${escapeHtml(k)}</dt><dd>${escapeHtml(v)}</dd>`).join('');
    $('#confirm-warn').textContent = warn || '';
    const okBtn = $('#confirm-ok');
    okBtn.className = danger ? 'danger' : 'primary';
    okBtn.textContent = danger ? '确认执行' : '确认';
    $('#confirm').classList.remove('hidden');
    okBtn.focus();

    const done = value => {
      $('#confirm').classList.add('hidden');
      okBtn.onclick = null;
      $('#confirm-cancel').onclick = null;
      document.removeEventListener('keydown', onKey);
      resolve(value);
    };
    const onKey = e => {
      if (e.key === 'Escape') done(false);
      if (e.key === 'Enter' && document.activeElement === okBtn) done(true);
    };
    okBtn.onclick = () => done(true);
    $('#confirm-cancel').onclick = () => done(false);
    document.addEventListener('keydown', onKey);
  });
}

/* ---------------- 徽标 / 名称编辑（POST /v1/instruments/{id}/meta） ----------------
 *
 * 只改本机显示：本地设备写 config.json 的 instrument.badge/label，
 * 远程设备写该远程源下这台设备的 pick。不影响对端中控。
 */
function openMetaEditor(id) {
  const inst = instrumentOf(id);
  if (!inst) return;
  const modal = $('#meta-editor');
  const badgeInput = $('#meta-badge');
  const labelInput = $('#meta-label');
  $('#meta-editor-sub').textContent = `${inst.label} · ${inst.id}（来源：${hierarchyOf(inst).join(' → ')}）`;
  badgeInput.value = badgeOf(inst);
  labelInput.value = inst.label || '';
  $('#meta-editor-error').textContent = '';
  updateMetaPreview(inst);
  badgeInput.oninput = () => updateMetaPreview(inst);
  labelInput.oninput = () => updateMetaPreview(inst);
  modal.classList.remove('hidden');
  badgeInput.focus();
  badgeInput.select();

  const done = () => {
    modal.classList.add('hidden');
    modal.onclick = null;
    $('#meta-save').onclick = null;
    $('#meta-cancel').onclick = null;
    document.removeEventListener('keydown', onKey);
  };
  const onKey = e => { if (e.key === 'Escape') done(); };
  document.addEventListener('keydown', onKey);
  // 点遮罩关闭（与确认弹层同口径：点面板内部不关）。
  modal.onclick = ev => { if (ev.target === modal) done(); };
  $('#meta-cancel').onclick = done;
  $('#meta-save').onclick = async () => {
    const saveBtn = $('#meta-save');
    const badge = badgeInput.value.trim();
    const label = labelInput.value.trim();
    saveBtn.disabled = true;
    $('#meta-editor-error').textContent = '';
    try {
      await api(`/v1/instruments/${encodeURIComponent(id)}/meta`, {
        method: 'POST',
        body: JSON.stringify({label, badge}),
      });
      // 就地更新本地副本，避免为一条元数据改动整页重拉
      const target = instrumentOf(id);
      if (target) {
        if (label) target.label = label;
        if (badge) target.badge = badge;
      }
      done();
      toast('已保存徽标与名称', 'good');
      render();
      if (state.settingsFor === id) renderSettingsSheet();
    } catch (e) {
      $('#meta-editor-error').textContent = '保存失败：' + e.message;
    } finally {
      saveBtn.disabled = false;
    }
  };
}

function updateMetaPreview(inst) {
  const badge = $('#meta-badge').value.trim() || badgeOf(inst);
  const label = $('#meta-label').value.trim() || inst.label;
  const preview = $('#meta-preview-badge');
  preview.textContent = badge;
  preview.className = 'source-badge ' + (inst.origin === 'remote' ? 'is-remote' : 'is-local');
  $('#meta-preview-label').textContent = label;
}

/* ---------------- 整页设置（⚙） ---------------- */

function openSettings(id) {
  state.settingsFor = id;
  state.settingsGroup = null;
  $('#settings-sheet').classList.remove('hidden');
  renderSettingsSheet();
}

function closeSettings() {
  state.settingsFor = null;
  $('#settings-sheet').classList.add('hidden');
}

function renderSettingsSheet() {
  const inst = instrumentOf(state.settingsFor);
  if (!inst) { closeSettings(); return; }
  const st = state.states[inst.id] || {};
  $('#sheet-title').textContent = inst.label;
  $('#sheet-sub').textContent = `${inst.plugin} ${inst.plugin_version} · ${inst.id}`;
  const conn = st.connection;
  const online = isOnline(inst);
  $('#sheet-conn').className = 'pill ' + (online ? '' : 'bad');
  $('#sheet-conn').textContent = online ? '在线' : '离线';
  $('#sheet-conn').title = conn?.value || '';

  // 头部：来源徽标 + 编辑入口。徽标在卡片上也能改，这里给一条更显眼的路径。
  const headActions = $('.sheet-head-actions');
  let badgeBox = $('#sheet-badge');
  if (!badgeBox && headActions) {
    badgeBox = document.createElement('span');
    badgeBox.id = 'sheet-badge';
    badgeBox.style.display = 'inline-flex';
    badgeBox.style.alignItems = 'center';
    badgeBox.style.gap = '6px';
    headActions.insertBefore(badgeBox, headActions.firstChild);
  }
  if (badgeBox) {
    const badge = badgeOf(inst);
    badgeBox.innerHTML = `<button class="source-badge ${inst.origin === 'remote' ? 'is-remote' : 'is-local'}"
        data-edit-badge="${escapeHtml(inst.id)}"
        title="来源层级：${escapeHtml(hierarchyOf(inst).join(' → '))}">${escapeHtml(badge)}</button>
      <button class="secondary" id="sheet-edit-meta" style="padding:4px 9px;font-size:11.5px">编辑徽标/名称</button>`;
    badgeBox.querySelector('[data-edit-badge]').onclick = () => openMetaEditor(inst.id);
    badgeBox.querySelector('#sheet-edit-meta').onclick = () => openMetaEditor(inst.id);
  }

  const groups = (inst.settings || []).slice().sort((a, b) => (a.order || 0) - (b.order || 0));
  // 兜底：插件没声明设置组时，用全部字段造一个组，避免设置页空白
  if (!groups.length) {
    groups.push({id: 'all', label: '全部字段', fields: (inst.fields || []).filter(f => !f.hidden).map(f => f.key), operations: (inst.operations || []).map(o => o.id)});
  }
  // `__poll` 是**伪分组**（不在插件声明的 groups 里，由宿主追加）。
  // 这里的校验必须显式放行它：否则点"轮询" → 本函数把 settingsGroup 重置回
  // 第一个分组 → 永远打不开轮询面板（旧实现的真实缺陷，2026-12-01 修）。
  const PSEUDO_GROUPS = new Set(['__poll']);
  if (!state.settingsGroup ||
      (!PSEUDO_GROUPS.has(state.settingsGroup) && !groups.find(g => g.id === state.settingsGroup))) {
    state.settingsGroup = groups[0].id;
  }

  $('#sheet-nav').innerHTML = groups.map(g =>
    `<button data-group="${escapeHtml(g.id)}" class="${g.id === state.settingsGroup ? 'active' : ''}${g.danger ? ' danger-group' : ''}">${escapeHtml(g.label)}</button>`
  ).join('');
  $('#sheet-nav').querySelectorAll('button').forEach(btn => {
    btn.onclick = () => { state.settingsGroup = btn.dataset.group; renderSettingsSheet(); };
  });

  const group = groups.find(g => g.id === state.settingsGroup);
  const pollGroup = {id: '__poll', label: '轮询'};
  $('#sheet-nav').innerHTML += `<button data-group="__poll" class="${state.settingsGroup === '__poll' ? 'active' : ''}">轮询</button>`;
  $('#sheet-nav').querySelectorAll('button').forEach(btn => {
    btn.onclick = () => { state.settingsGroup = btn.dataset.group; renderSettingsSheet(); };
  });

  if (state.settingsGroup === '__poll') {
    $('#sheet-form').innerHTML = renderPollPanel(inst);
    bindPollPanel(inst);
    return;
  }
  $('#sheet-form').innerHTML = renderGroup(inst, group, st);
  bindSettingsForm(inst);
}

function renderGroup(inst, group, st) {
  const parts = [`<div class="group-head"><h3>${escapeHtml(group.label)}</h3>${group.danger ? '<span class="pill warn">危险区</span>' : ''}</div>`];

  // 字段：可写的给输入框，只读的给文本
  const rows = (group.fields || []).map(key => {
    const f = fieldSpec(inst, key);
    if (!f || f.hidden) return '';
    const cur = st[key];
    const label = `<div class="fl"><label for="f-${escapeHtml(key)}">${escapeHtml(f.label || key)}</label><small>${escapeHtml(key)}${f.unit ? ' · ' + escapeHtml(f.unit) : ''}</small></div>`;
    if (f.read_only) {
      return `<div class="field-row">${label}<div class="ro">${escapeHtml(formatField(inst, key, cur))}</div><span>${qualityBadge(cur)}</span></div>`;
    }
    // 可写字段：找出能写它的操作
    const op = (inst.operations || []).find(o => o.parameters && Object.prototype.hasOwnProperty.call(o.parameters, key));
    if (!op) {
      return `<div class="field-row">${label}<div class="ro">${escapeHtml(formatField(inst, key, cur))}</div><span class="pill muted">只读</span></div>`;
    }
    const input = (f.options || []).length
      ? `<select id="f-${escapeHtml(key)}" data-key="${escapeHtml(key)}" data-op="${escapeHtml(op.id)}">${f.options.map(o =>
          `<option value="${escapeHtml(o)}" ${String(cur?.value).toUpperCase() === String(o).toUpperCase() ? 'selected' : ''}>${escapeHtml(o)}</option>`).join('')}</select>`
      : `<input id="f-${escapeHtml(key)}" type="number" inputmode="decimal" data-key="${escapeHtml(key)}" data-op="${escapeHtml(op.id)}"
          value="${cur?.value ?? ''}" ${f.min != null ? `min="${f.min}"` : ''} ${f.max != null ? `max="${f.max}"` : ''} ${f.step != null ? `step="${f.step}"` : 'step="any"'}>`;
    return `<div class="field-row" data-row="${escapeHtml(key)}">${label}${input}<button class="primary apply" data-apply="${escapeHtml(key)}">应用</button></div>`;
  }).join('');
  if (rows) parts.push(`<div>${rows}</div>`);

  // 操作：按参数表渲染表单（不嵌套三级菜单）
  const ops = (group.operations || []).map(id => {
    const op = (inst.operations || []).find(o => o.id === id);
    if (!op) return '';
    const params = Object.entries(op.parameters || {}).map(([k, spec]) => {
      const input = (spec.options || []).length
        ? `<select data-param="${escapeHtml(k)}">${spec.options.map(o => `<option value="${escapeHtml(o)}">${escapeHtml(o)}</option>`).join('')}</select>`
        : `<input data-param="${escapeHtml(k)}" type="${spec.type === 'number' ? 'number' : 'text'}"
            ${spec.type === 'number' ? 'inputmode="decimal"' : ''}
            ${spec.min != null ? `min="${spec.min}"` : ''} ${spec.max != null ? `max="${spec.max}"` : ''}
            ${spec.step != null ? `step="${spec.step}"` : 'step="any"'}
            placeholder="${spec.required ? '必填' : '可选'}" value="${spec.default ?? ''}">`;
      return `<label>${escapeHtml(spec.label || k)}${spec.unit ? ` (${escapeHtml(spec.unit)})` : ''}${spec.required ? ' *' : ''}${input}</label>`;
    }).join('');
    return `<div class="op-block" data-op-block="${escapeHtml(op.id)}">
      <h4>${escapeHtml(op.label || op.id)}<span class="risk ${escapeHtml(op.risk)}">${escapeHtml(op.risk)}</span>${op.human_only ? '<span class="pill warn">仅人类</span>' : ''}</h4>
      <p class="desc">${escapeHtml(op.description || '')}</p>
      ${params ? `<div class="op-params">${params}</div>` : ''}
      <div><button class="${op.risk === 'danger' || op.risk === 'output' ? 'danger' : 'secondary'}" data-run-op="${escapeHtml(op.id)}">执行</button></div>
    </div>`;
  }).join('');
  if (ops) parts.push(ops);
  return parts.join('');
}

function bindSettingsForm(inst) {
  const form = $('#sheet-form');

  // 字段改动 → 标记 dirty → 点"应用"才提交（避免每敲一键发命令）
  form.querySelectorAll('[data-key]').forEach(input => {
    const row = input.closest('.field-row');
    const markDirty = () => row.classList.add('dirty');
    input.addEventListener('input', markDirty);
    input.addEventListener('change', markDirty);
    input.addEventListener('keydown', e => {
      if (e.key === 'Enter') {
        e.preventDefault();
        const btn = row.querySelector('[data-apply]');
        if (btn) btn.click();
      }
    });
  });

  form.querySelectorAll('[data-apply]').forEach(btn => {
    btn.onclick = async () => {
      const key = btn.dataset.apply;
      const input = form.querySelector(`[data-key="${CSS.escape(key)}"]`);
      const row = btn.closest('.field-row');
      const opId = input.dataset.op;
      const op = (inst.operations || []).find(o => o.id === opId);
      const spec = fieldSpec(inst, key);
      let value = input.value;
      if (spec?.type === 'number') {
        value = Number(value);
        if (!Number.isFinite(value)) { toast('请输入有效数值', 'bad'); return; }
        if (spec.min != null && value < spec.min) { toast(`最小 ${spec.min}`, 'bad'); return; }
        if (spec.max != null && value > spec.max) { toast(`最大 ${spec.max}`, 'bad'); return; }
      }
      try {
        await runOperation(inst, op, {[key]: value});
        row.classList.remove('dirty');
      } catch { /* toast 已在 runOperation 里出过 */ }
    };
  });

  // 操作块：收集参数 → 执行
  form.querySelectorAll('[data-run-op]').forEach(btn => {
    btn.onclick = async () => {
      const block = btn.closest('[data-op-block]');
      const opId = btn.dataset.runOp;
      const op = (inst.operations || []).find(o => o.id === opId);
      const args = {};
      block.querySelectorAll('[data-param]').forEach(input => {
        const spec = op.parameters[input.dataset.param];
        if (input.value === '') return;
        args[input.dataset.param] = spec.type === 'number' ? Number(input.value) : input.value;
      });
      try { await runOperation(inst, op, args); } catch { /* 已 toast */ }
    };
  });
}

/* 轮询面板：间隔与开关由插件规格约束（Allowed / RequiresApproval / MinMS）。
 * 有副作用的查询（如 3458A 的 ERRSTR?、会扰动 GPIB 总线的连接）必须显示为不可开。 */
function renderPollPanel(inst) {
  const spec = inst.poll || {allowed: false};
  const target = state.pollTargets.find(t => t.instrument === inst.id);
  const enabled = !!target?.enabled;
  const interval = target?.interval_ms || spec.recommended_ms || 2000;
  const reasons = [];
  if (!spec.allowed) reasons.push('插件声明该设备的查询不适合后台轮询');
  if (spec.requires_approval) reasons.push('插件要求显式批准');
  (spec.side_effects || []).forEach(s => reasons.push('副作用：' + s));
  const blocked = !spec.allowed || spec.requires_approval;

  return `<div class="group-head"><h3>轮询</h3>${blocked ? '<span class="pill warn">不可开启</span>' : ''}</div>
    <p class="meta">轮询每次查询后立即释放设备通道（不长期占用）。间隔下限由插件决定：${spec.min_ms || 0} ms。</p>
    <div class="field-row">
      <div class="fl"><label>启用轮询</label><small>${escapeHtml(inst.id)}</small></div>
      <label class="toggle"><input type="checkbox" id="poll-enabled" ${enabled ? 'checked' : ''} ${blocked ? 'disabled' : ''}> <span>${enabled ? '开启中' : '已关闭'}</span></label>
      <span></span>
    </div>
    <div class="field-row">
      <div class="fl"><label>间隔</label><small>毫秒，最小 ${spec.min_ms || 0}</small></div>
      <input id="poll-interval" type="number" min="${spec.min_ms || 200}" step="100" value="${interval}" ${blocked ? 'disabled' : ''}>
      <button class="secondary" id="poll-apply" ${blocked ? 'disabled' : ''}>应用</button>
    </div>
    ${reasons.length ? `<div class="op-block"><h4>为什么${blocked ? '不能' : '要谨慎'}开启</h4><p class="desc">${reasons.map(escapeHtml).join('<br>')}</p></div>` : ''}
    ${target ? `<div class="settings-row"><span>上次运行</span><strong>${target.last_run ? escapeHtml(new Date(target.last_run).toLocaleTimeString()) : '—'}</strong></div>
    <div class="settings-row"><span>连续失败</span><strong>${target.failures}${target.last_error ? ' · ' + escapeHtml(target.last_error) : ''}</strong></div>` : ''}`;
}

function bindPollPanel(inst) {
  const apply = $('#poll-apply');
  if (!apply || apply.disabled) return;
  apply.onclick = async () => {
    const enabled = $('#poll-enabled').checked;
    const interval = Number($('#poll-interval').value) || 0;
    try {
      await api('/v1/poll', {method: 'POST', body: JSON.stringify({instrument: inst.id, enabled, interval_ms: interval})});
      toast(enabled ? '轮询已开启' : '轮询已关闭', 'good');
      await refreshPollTargets();
      renderSettingsSheet();
    } catch (e) {
      toast('轮询设置失败：' + e.message, 'bad');
    }
  };
}

async function refreshPollTargets() {
  try {
    const data = await api('/v1/poll');
    state.pollTargets = data.targets || [];
  } catch {
    state.pollTargets = [];
  }
}

/* ---------------- 其它视图 ---------------- */

function renderLeases() {
  const me = window.IHIdentity?.get?.() || 'local';
  const rows = state.leases.map(l => {
    const inst = instrumentOf(l.instrument);
    const expired = new Date(l.expires_at) < new Date();
    // 归属胶囊：actor 可能是 "<节点>/<人>"（别的中控转发而来），拆开显示。
    const {node, who} = window.IHIdentity?.split?.(l.owner) || {node: '', who: String(l.owner || '')};
    const hue = window.IHIdentity?.hueOf?.(who) ?? 212;
    const mine = who === me && !node;
    const ownerChip = `<span class="lease-owner${mine ? ' is-me' : ''}" style="--owner-hue:${hue}"
        title="${escapeHtml(node ? `经 ${node} 转发` : '本机操作者')}">占用者：${escapeHtml(who)}${node ? ` <span class="lease-owner-node">经 ${escapeHtml(node)}</span>` : ''}</span>`;
    return `<div class="field-row" style="grid-template-columns:1fr auto auto">
      <div class="fl">
        <label>${escapeHtml(inst?.label || l.instrument)} · ${escapeHtml(l.resource)}</label>
        <small>${ownerChip}</small>
        <small>${escapeHtml(l.mode)} · 到期 ${escapeHtml(new Date(l.expires_at).toLocaleTimeString())}${expired ? '（已过期）' : ''}</small>
      </div>
      <span class="pill ${expired ? 'muted' : ''}">${escapeHtml(l.purpose || '')}</span>
      <button class="secondary" data-release="${escapeHtml(l.id)}">释放</button>
    </div>`;
  }).join('');
  content.innerHTML = `<div class="panel">
    <h2>当前租约</h2>
    <p class="meta">租约过期只撤销控制授权，不会自动复位仪器或关闭输出。</p>
    ${rows || '<div class="empty">没有占用</div>'}
  </div>`;
  content.querySelectorAll('[data-release]').forEach(btn => {
    btn.onclick = async () => {
      const ok = await confirmDialog({
        title: '释放占用',
        desc: '释放后其他 agent 可以获取这台设备的独占租约。',
        facts: [['租约', btn.dataset.release]],
        warn: '释放不会改变仪器当前状态（输出保持原样）。',
      });
      if (!ok) return;
      try {
        await api('/v1/leases/' + encodeURIComponent(btn.dataset.release) + '/release', {
          method: 'POST', body: JSON.stringify({reason: 'manual release from UI'}),
        });
        toast('已释放');
        await refresh();
      } catch (e) { toast(e.message, 'bad'); }
    };
  });
}

/* ---------------- 事件页：单行摘要 + 按需详情 ----------------
 *
 * 旧实现把最近 200 条的 payload 全部 `JSON.stringify(..., 2)` 塞进 <pre>，
 * 波形流一来（每 500ms 一条、每条上千个 float）就把主线程打死。
 *
 * 新规则（对应设计文档 §2.1 三条铁律）：
 *   1. 列表里**只有一行文本**，DOM 节点数与 payload 体量无关；
 *   2. 大数组/长字符串在这里再折叠一次（后端也裁，但两边都不能漏）；
 *   3. 详情点开才生成，且只生成**被点的那一行**的一个 <pre>。
 */

/** 来源标签：把后端各种 source 写法归一到 5 类。
 *
 * 四类标签必须**同一语言**（验收实测：混用"人类/系统/AGENT"读起来像半成品）。
 * 统一用中文；Agent 是行业通用词，保留原样比硬翻成"代理"更准。
 */
function eventSourceKind(ev) {
  const s = String(ev?.source || '').toLowerCase();
  if (s.startsWith('remote')) return {id: 'remote', label: '远程'};
  if (s === 'poller' || s === 'poll') return {id: 'poll', label: '轮询'};
  if (s === 'system' || s === '') return {id: 'system', label: '系统'};
  if (s === 'human' || s === 'local' || s === 'ui') return {id: 'human', label: '人类'};
  return {id: 'agent', label: 'Agent'};
}

/** 操作 id 去掉 `<instrument>.` 前缀。 */
function shortOp(ev) {
  const raw = ev?.payload?.operation || '';
  if (!raw) return '';
  const dot = raw.indexOf('.');
  return dot >= 0 ? raw.slice(dot + 1) : raw;
}

function operationLabel(inst, opId) {
  const op = (inst?.operations || []).find(o => o.id === opId);
  return op?.label || opId;
}

/** 判断一个字符串是不是"二进制/blob 的文本投影"（base64 / 十六进制 / PNG 头）。
 *
 * 为什么必须单独判：截图操作的结果是 base64，摘要里出现
 * `→ Qk06gCUAAAAAAADo...` 这种东西对人毫无意义，还会把一行撑得很长。
 * 判据取"足够长 + 字符集像编码"——短字符串（如 "OK"、量程 "1e-3"）不会误判。
 */
function looksBinary(v) {
  if (typeof v !== 'string' || v.length < 64) return false;
  // data URI / base64 头
  if (/^data:[a-z0-9.+/-]+;base64,/i.test(v)) return true;
  // PNG / JPEG / GIF / ZIP 的 base64 前缀（iVBORw0KGgo / /9j/ / R0lGOD / UEsDB）
  if (/^(iVBORw0KGgo|\/9j\/|R0lGOD|UEsDB)/.test(v)) return true;
  // 纯十六进制长串（波形/字节块常被这样序列化）
  if (/^[0-9a-fA-F\s]{64,}$/.test(v)) return true;
  // 通用 base64：无空白、字符集合规、够长。用"没有明显可读词"再收一道，
  // 避免把超长英文错误信息误判成二进制。
  const compact = v.replace(/\s+/g, '');
  if (compact.length >= 128 && /^[A-Za-z0-9+/=_-]+$/.test(compact)) {
    const words = v.match(/[A-Za-z]{4,}/g) || [];
    return words.length < compact.length / 40;
  }
  return false;
}

/** 二进制字符串的一行描述：`[截图/二进制 12345 字符]`。 */
function binarySummary(v) {
  const kind = /^data:image\/png|^iVBORw0KGgo/.test(v) ? '截图' : '二进制';
  return `[${kind}/${v.length} 字符]`;
}

/** 把任意值压成一行可读文本；数组超过 limit 项折叠成 `[N 点]` 之类。 */
function summarizeValue(v, limit = 8) {
  if (v === null || v === undefined) return '—';
  if (Array.isArray(v)) {
    if (v.length > limit) {
      const nums = v.filter(x => typeof x === 'number' && Number.isFinite(x));
      if (nums.length === v.length && nums.length) {
        return `[${v.length} 项 · ${formatNumber(Math.min(...nums), {decimals: 4})} ~ ${formatNumber(Math.max(...nums), {decimals: 4})}]`;
      }
      return `[${v.length} 项]`;
    }
    return '[' + v.map(x => summarizeValue(x, limit)).join(', ') + ']';
  }
  if (typeof v === 'object') {
    const keys = Object.keys(v);
    if (!keys.length) return '{}';
    const head = keys.slice(0, 3).map(k => `${k}=${summarizeValue(v[k], 3)}`).join(', ');
    return '{' + head + (keys.length > 3 ? `, …+${keys.length - 3}` : '') + '}';
  }
  if (typeof v === 'number') return formatNumber(v, {});
  if (typeof v === 'boolean') return v ? 'ON' : 'OFF';
  const s = String(v);
  if (looksBinary(s)) return binarySummary(s);
  return s.length > 120 ? s.slice(0, 117) + '…' : s;
}

/** 单行摘要里的错误文本上限：超过就截断，全文留给展开详情。
 *
 * 预算是**整行**的，不是错误串自己的：行里还有时间、来源标签、设备名、
 * 徽标和操作名，实测这些都算上能占掉 60~80 字符。错误串按 120 截断时
 * 整行会到 180+，看起来仍然像"没处理"。所以这里按剩余空间动态收。
 */
const ROW_TEXT_MAX = 120;
/** 一行文本的目标上限（含时间/标签/设备名）。实测前缀
 *  （时间 8 + 来源标签 5 + 设备名 17 + 徽标 11 + "操作 失败 · " 11 + 后缀 6）
 *  约 60 字符，所以错误串的预算按"目标 − 60"算。 */
const ROW_TOTAL_MAX = 135;
const ROW_PREFIX_BUDGET = 60;

function clipText(s, max = ROW_TEXT_MAX) {
  const str = String(s ?? '');
  if (looksBinary(str)) return binarySummary(str);
  const budget = Math.max(24, Math.min(max, ROW_TOTAL_MAX - ROW_PREFIX_BUDGET));
  return str.length > budget ? str.slice(0, budget - 1) + '…' : str;
}

/** 事件 → 一行人类摘要。返回 {html, isError}。 */
function eventSummary(ev) {
  const inst = ev.instrument ? instrumentOf(ev.instrument) : null;
  const type = String(ev.type || '');
  const payload = ev.payload || {};
  // 后端若已给出 summary，直接用（后端最清楚结果语义）。
  if (typeof payload.summary === 'string' && payload.summary) {
    return {html: escapeHtml(payload.summary), isError: /failed|error/i.test(type)};
  }
  if (type === 'operation.completed') {
    const opId = shortOp(ev);
    const label = operationLabel(inst, opId) || opId || '操作';
    const changes = Array.isArray(payload.changes) ? payload.changes : [];
    const result = payload.result;
    let detail = '';
    if (changes.length) {
      detail = ` · ${changes.slice(0, 6).map(c => escapeHtml(c)).join(', ')}${changes.length > 6 ? ` 等 ${changes.length} 项` : ''}`;
    } else if (result && typeof result === 'object') {
      // 单值结果（如 单次读数 → 9.999975）：挑第一个标量展示
      const scalar = Object.entries(result).find(([, v]) => v === null || ['number', 'string', 'boolean'].includes(typeof v));
      if (scalar) detail = ` → <strong>${escapeHtml(summarizeValue(scalar[1]))}</strong>`;
    }
    return {html: `<strong>${escapeHtml(label)}</strong>${detail}`, isError: false};
  }
  if (type === 'operation.failed') {
    const label = operationLabel(inst, shortOp(ev)) || shortOp(ev) || '操作';
    const err = payload.error || '未知错误';
    // 错误串可能是 200 字符的底层异常（实测 3458A 连接失败）。
    // 一行只留前 120 字符，全文在展开详情里。
    return {html: `<strong>${escapeHtml(label)}</strong> 失败 · ${escapeHtml(clipText(err))}${payload.outcome_unknown ? '（结果未知）' : ''}`, isError: true};
  }
  if (type === 'state.error') {
    return {html: `状态读取失败 · ${escapeHtml(clipText(payload.error || '未知错误'))}`, isError: true};
  }
  if (type === 'state.poll_failed') {
    return {html: `轮询失败 · ${escapeHtml(clipText(payload.error || payload.cause || '未知错误'))}`, isError: true};
  }
  if (type === 'remote.unreachable') {
    return {html: `远程中控不可达 · ${escapeHtml(clipText(payload.error || payload.remote || '未知原因'))}`, isError: true};
  }
  if (type === 'state.snapshot') {
    return {html: `状态快照（${escapeHtml(String(payload.reason || 'snapshot'))}）`, isError: false};
  }
  if (type === 'state.polled') {
    const changes = Array.isArray(payload.changes) ? payload.changes : [];
    if (!changes.length) return {html: '轮询：无变化', isError: false};
    return {html: `轮询更新 · ${changes.slice(0, 6).map(c => escapeHtml(c)).join(', ')}${changes.length > 6 ? ` 等 ${changes.length} 项` : ''}`, isError: false};
  }
  if (type.startsWith('lease.')) {
    const owner = payload.owner || payload.actor || payload.previous_owner || ev.source || '—';
    const mode = payload.mode || 'exclusive';
    const resource = payload.resource || 'instrument';
    if (type === 'lease.preempted') {
      return {html: `<strong>强占</strong> · 原占用者 ${escapeHtml(String(owner))} · 资源 ${escapeHtml(String(resource))}`, isError: false};
    }
    if (type === 'lease.released') {
      const why = payload.reason ? ` · ${escapeHtml(String(payload.reason))}` : '';
      return {html: `<strong>释放租约</strong> · ${escapeHtml(String(owner))} · ${escapeHtml(String(resource))}${why}`, isError: false};
    }
    const ttl = payload.expires_at
      ? Math.max(0, Math.round((new Date(payload.expires_at) - new Date(payload.created_at || Date.now())) / 1000))
      : null;
    return {html: `<strong>获取租约</strong> · ${escapeHtml(String(owner))} · ${escapeHtml(String(mode))} / ${escapeHtml(String(resource))}${ttl ? ` · TTL ${ttl}s` : ''}`, isError: false};
  }
  // 兜底：类型 + payload 的一行摘要
  const keys = Object.keys(payload).filter(k => k !== 'summary');
  const tail = keys.length ? ' · ' + keys.slice(0, 4).map(k => `${k}=${summarizeValue(payload[k], 4)}`).join(', ') : '';
  return {html: `${escapeHtml(type)}${escapeHtml(tail)}`, isError: /error|failed/i.test(type)};
}

/** 该事件属于哪个过滤档。 */
function eventMatchesFilter(ev, filter) {
  const type = String(ev.type || '');
  if (filter === 'all') return true;
  if (filter === 'errors') {
    return type === 'operation.failed' || type === 'state.error' || type === 'state.poll_failed' ||
      type === 'state.stale' || ev.payload?.error != null;
  }
  if (filter === 'leases') return type.startsWith('lease.');
  // writes（默认）：状态与写操作。排除纯读取/无变化的高频噪音。
  if (type.startsWith('lease.')) return false;
  if (type === 'state.polled') return Array.isArray(ev.payload?.changes) && ev.payload.changes.length > 0;
  if (type === 'operation.completed') {
    const changes = ev.payload?.changes;
    if (Array.isArray(changes) && changes.length) return true;
    // 无状态变化的完成事件：只按**操作名**降噪，不按"有没有 changes 字段"降噪。
    // 后者会把"写了但读回一致"的写操作一并藏起来，那是要给人看的信号。
    const op = shortOp(ev).toLowerCase();
    return !STREAM_OPS.has(op) && !NOISE_OPS.has(op);
  }
  if (type === 'state.snapshot') return false;
  return true;
}

function filteredEvents() {
  return state.events.filter(ev => {
    if (state.eventInstrument && ev.instrument !== state.eventInstrument) return false;
    return eventMatchesFilter(ev, state.eventFilter);
  });
}

/** 事件行稳定键：同一事件在重渲染/翻页/SSE 之间必须得到同一个 key，
 *  否则展开状态会丢、去重也会失效。 */
function eventKeyOf(ev, time) {
  if (ev?.event_id) return 'id:' + ev.event_id;
  if (ev?.seq != null) return 'seq:' + ev.seq;
  return (time || '') + (ev?.type || '');
}

function renderEvents() {
  const list = filteredEvents();
  // 上限 300 行：再多也没有人看得完，而 DOM 越小越流畅。
  const shown = list.slice(0, 300);
  const instOpts = state.instruments
    .slice()
    .sort((a, b) => a.label.localeCompare(b.label))
    .map(i => `<option value="${escapeHtml(i.id)}" ${state.eventInstrument === i.id ? 'selected' : ''}>${escapeHtml(badgeOf(i))} · ${escapeHtml(i.label)}</option>`)
    .join('');
  const pills = EVENT_FILTERS.map(f =>
    `<button class="filter-pill${state.eventFilter === f.id ? ' active' : ''}" data-event-filter="${f.id}">${f.label}</button>`
  ).join('');

  const rows = shown.map(ev => {
    const src = eventSourceKind(ev);
    const inst = ev.instrument ? instrumentOf(ev.instrument) : null;
    // 远程来源的事件带 `payload.remote` / `payload.remote_label`：徽标要用
    // 远程源的名字，而不是"本地"。优先 payload.remote_label（后端已给人类可读名），
    // 退化到 instruments 里的 badgeOf（卡片同一套口径）。
    const remoteLabel = ev.payload?.remote_label || '';
    const badge = remoteLabel || (inst ? badgeOf(inst) : '');
    const name = inst?.label || ev.instrument || (ev.payload?.remote_label ? '远程中控' : 'system');
    const summary = eventSummary(ev);
    const time = new Date(ev.created_at).toLocaleTimeString();
    const key = eventKeyOf(ev, time);
    const open = state.expandedEvents.has(key);
    const isRemote = ev.payload?.remote != null || inst?.origin === 'remote';
    // 本地设备的"本地"徽标不重复显示（右上角已经是本机）；远程徽标一定显示。
    const showBadge = badge && (isRemote || badge !== (state.nodeLabel || '本地'));
    const instHtml = `<span class="event-inst">${escapeHtml(name)}</span>` +
      (showBadge ? ` <span class="event-badge ${isRemote ? 'is-remote' : ''}">${escapeHtml(badge)}</span>` : '');
    return `<div class="event-row${summary.isError ? ' is-error' : ''}" data-event-key="${escapeHtml(key)}"${ev.seq != null ? ` data-event-seq="${ev.seq}"` : ''} role="button" tabindex="0" aria-expanded="${open ? 'true' : 'false'}">
      <time>${escapeHtml(time)}</time>
      <span class="src-tag src-${src.id}" title="来源：${escapeHtml(ev.source || 'system')}">${src.label}</span>
      <span class="event-body">${instHtml} <span class="event-summary">${summary.html}</span></span>
      ${open ? renderEventDetail(ev) : ''}
    </div>`;
  }).join('');

  const earlier = state.replayIncomplete
    ? `<div class="event-earlier">
        <span>更早的事件未载入</span>
        ${state.nextSinceSeq != null ? '<button class="secondary" id="event-load-earlier">载入更早</button>' : ''}
      </div>`
    : '';

  content.innerHTML = `<div class="panel events-panel">
    <h2>事件流</h2>
    <p class="meta">状态变化、操作审计与租约事件（最近的在上）。默认隐藏纯读取与波形帧，切「全部」可看原始流水。</p>
    ${earlier}
    <div class="event-filters">
      ${pills}
      <select id="event-inst-filter" aria-label="按仪器筛选">
        <option value="">全部仪器</option>
        ${instOpts}
      </select>
      <span class="spacer"></span>
      <span class="event-count">${shown.length} / ${list.length} 条</span>
    </div>
    <div class="event-list">${rows || '<div class="empty">当前过滤条件下没有事件</div>'}</div>
  </div>`;

  content.querySelectorAll('[data-event-filter]').forEach(btn => {
    btn.onclick = () => { state.eventFilter = btn.dataset.eventFilter; renderEvents(); };
  });
  const sel = $('#event-inst-filter');
  if (sel) sel.onchange = () => { state.eventInstrument = sel.value; renderEvents(); };
  const earlierBtn = $('#event-load-earlier');
  if (earlierBtn) earlierBtn.onclick = () => loadEarlierEvents(earlierBtn);

  content.querySelectorAll('.event-row').forEach(row => {
    const toggle = () => {
      const key = row.dataset.eventKey;
      if (state.expandedEvents.has(key)) {
        state.expandedEvents.delete(key);
      } else {
        state.expandedEvents.add(key);
        // 展开集合只记"当前展开的几行"，超出就丢掉最早的（否则长时间挂着会无限涨）。
        if (state.expandedEvents.size > 200) {
          state.expandedEvents.delete(state.expandedEvents.values().next().value);
        }
      }
      renderEvents();
    };
    row.onclick = toggle;
    row.onkeydown = e => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); toggle(); } };
  });
}

/** 详情：只给被展开的那一行生成。大数组在这里折叠成一行元信息。 */
function renderEventDetail(ev) {
  const payload = ev.payload || {};
  const lines = [];
  if (ev.source) lines.push(`source: ${ev.source}`);
  if (ev.event_id) lines.push(`event_id: ${ev.event_id}`);
  if (ev.seq != null) lines.push(`seq: ${ev.seq}`);
  for (const [k, v] of Object.entries(payload)) {
    if (k === 'summary') continue;
    if (Array.isArray(v) && v.length > 16) {
      const nums = v.filter(x => typeof x === 'number' && Number.isFinite(x));
      const stat = nums.length === v.length && nums.length
        ? ` min=${formatNumber(Math.min(...nums), {decimals: 5})} max=${formatNumber(Math.max(...nums), {decimals: 5})}`
        : '';
      lines.push(`${k}: [${v.length} items${stat}, first: ${summarizeValue(v[0], 4)}]`);
    } else if (looksBinary(String(v))) {
      // 二进制只给元信息；完整字节流在事件里，展开也没意义（几万字符）。
      lines.push(`${k}: ${binarySummary(String(v))}`);
    } else if (typeof v === 'string' && v.length > 4000) {
      // 普通长文本（错误串、说明）在详情里给**全文**——展开的意义就在于此。
      // 只有超过 4000 字符才截，并明确标出截了多少。
      lines.push(`${k}: "${v.slice(0, 4000)}…" (${v.length} chars, 已截断)`);
    } else if (typeof v === 'string' && v.length > 200) {
      lines.push(`${k}: "${v}"`);
    } else {
      lines.push(`${k}: ${summarizeValue(v, 16)}`);
    }
  }
  return `<pre class="event-detail">${escapeHtml(lines.join('\n'))}</pre>`;
}

function renderKnowledge() {
  const refs = state.instruments.flatMap(i => (i.knowledge || []).map(k => ({...k, instrument: i.label})));
  content.innerHTML = `<div class="panel">
    <h2>知识库</h2>
    <p class="meta">每个插件声明的参考文档与脚本片段。脚本可直接查看、复制，后续接入执行器。</p>
    ${refs.length ? refs.map(r => `<div class="settings-row">
      <span>${escapeHtml(r.instrument)}</span>
      <strong>${escapeHtml(r.title)}${r.path ? ` · <code>${escapeHtml(r.path)}</code>` : ''}</strong>
    </div>`).join('') : '<div class="empty">插件尚未声明知识条目</div>'}
  </div>`;
}

function renderSettings() {
  const harnessRows = state.harnesses.length
    ? state.harnesses.map(h => {
        const status = h.already_configured
          ? `<span class="pill">已配置</span> <code style="font-size:11px">${escapeHtml(h.current_url || '')}</code>`
          : (h.exists ? '<span class="pill warn">未配置</span>' : '<span class="pill muted">未安装</span>');
        const action = h.exists && !h.already_configured
          ? `<button class="secondary" data-harness="${escapeHtml(h.config_path)}">配置</button>`
          : '';
        return `<div class="field-row" style="grid-template-columns:1fr auto auto">
          <div class="fl"><label>${escapeHtml(h.name)}</label><small>${escapeHtml(h.config_path)} · ${escapeHtml(h.merge_hint)}</small></div>
          <span>${status}</span>
          ${action}
        </div>`;
      }).join('')
    : '<div class="empty">未探测到客户端配置</div>';

  content.innerHTML = `${renderRemotesPanel()}
  <div class="panel" style="margin-bottom:16px">
    <h2>服务配置</h2>
    <div class="settings-row"><span>监听地址</span><strong>${escapeHtml(location.host)}</strong></div>
    <!-- MCP 端点已上线（internal/mcp）：地址来自 /v1/harness，enabled 也来自同一响应，
         所以"显示地址"与"端点真的能连"永远一致。未探测到 mcp 段时退回"未知"。 -->
    <div class="settings-row"><span>MCP 端点</span><strong>${state.mcp && state.mcp.enabled
      ? `<code>${escapeHtml(state.mcpURL)}</code> <span class="pill">已启用</span>`
      : '<span class="meta">未知（后端未播报 mcp 段）</span>'}</strong></div>
    <div class="settings-row"><span>运行模式</span><strong>单进程 mygo 宿主（托盘 + Web 同一页面）</strong></div>
    <div class="settings-row"><span>已接入仪器</span><strong>${state.instruments.length} 台（本地 ${state.instruments.filter(i => i.origin !== 'remote').length} · 远程 ${state.instruments.filter(i => i.origin === 'remote').length}）</strong></div>
    <div class="settings-row"><span>插件目录</span><strong>plugins/（每个仪器一个 plugin.json + 独立 worker 进程）</strong></div>
  </div>
  <div class="panel">
    <h2>Agent 客户端（MCP）</h2>
    <p class="meta">自动探测本机已安装的客户端。写入前会展示变更预览并备份原文件，可一键回滚。</p>
    ${harnessRows}
  </div>`;

  content.querySelectorAll('[data-harness]').forEach(btn => {
    btn.onclick = () => configureHarness(btn.dataset.harness, btn);
  });
  bindRemotesPanel();
}

/* ---------------- 远程中控源（级联接入） ----------------
 *
 * 两步式：先 `POST /v1/remotes/discover` 把对端设备**探测出来**（带 hierarchy，
 * 让人一眼看清级联深度），勾选后再 `POST /v1/remotes` 落盘并热加载。
 * 为什么不在保存时一次性完成：探测是"看一眼"，保存是"改配置"，两者失败
 * 处置完全不同（探测失败可能只是对端没开，保存失败是配置没写进去）。
 */
function renderRemotesPanel() {
  const draft = state.remoteDraft || {};
  const rows = state.remotes.length
    ? state.remotes.map(r => {
        const reach = r.reachable
          ? '<span class="pill">在线</span>'
          : `<span class="pill bad" title="${escapeHtml(r.error || '')}">不可达</span>`;
        const count = r.instrument_count != null ? r.instrument_count : (r.instruments || []).length;
        const enabledCount = (r.instruments || []).filter(i => i.enabled).length;
        return `<div class="remote-row" data-remote-id="${escapeHtml(r.id)}">
          <span class="source-badge is-remote" title="${escapeHtml(r.url || '')}">${escapeHtml(r.badge || r.label || r.id)}</span>
          <div class="rr-main">
            <div class="rr-title"><strong>${escapeHtml(r.label || r.id)}</strong><code class="meta">${escapeHtml(r.id)}</code>${reach}${r.enabled === false ? '<span class="pill muted">已停用</span>' : ''}</div>
            <div class="rr-sub">${escapeHtml(r.url || '')}${r.error ? ' · ' + escapeHtml(r.error) : ''}</div>
            <div class="rr-sub">已导入 ${enabledCount} / 可导入 ${count} 台${r.insecure ? ' · 忽略证书校验' : ''}</div>
          </div>
          <div class="rr-actions">
            <button class="secondary" data-remote-edit="${escapeHtml(r.id)}">编辑/勾选设备</button>
            <button class="secondary" data-remote-sync="${escapeHtml(r.id)}">同步</button>
            <button class="danger" data-remote-delete="${escapeHtml(r.id)}">删除</button>
          </div>
        </div>`;
      }).join('')
    : '<div class="empty">尚未接入远程中控源</div>';

  const warn = state.remotesError
    ? `<p class="meta" style="color:var(--warn)">远程源接口不可用：${escapeHtml(state.remotesError)}（后端未实现 /v1/remotes 时属正常）</p>`
    : '';

  return `<div class="panel remote-panel">
    <h2>远程中控源（级联接入）</h2>
    <p class="meta">接入另一个运行中的 InstrumentHub。探测后勾选要导入的设备，来源层级会显示在卡片徽标上。</p>
    ${warn}
    ${rows}
    <div class="group-head" style="margin-top:14px"><h3>${draft.editing ? '编辑远程中控' : '添加远程中控'}</h3>${draft.editing ? `<span class="pill muted">${escapeHtml(draft.id || '')}</span>` : ''}</div>
    <div class="remote-form" id="remote-form">
      <label>远程中控 ID
        <input id="remote-id" type="text" placeholder="astation" value="${escapeHtml(draft.id || '')}"
          autocomplete="off" ${draft.editing ? 'readonly title="编辑时 ID 不可改（改 ID 等于新建一个源）"' : ''}>
        <small>${draft.editing ? '编辑时 ID 固定；要换 ID 请删除后重新添加' : '留空时自动从主机名推断，例如 192.168.31.35 → 192-168-31-35'}</small>
      </label>
      <label>显示名称
        <input id="remote-label" type="text" placeholder="TS-ASTATION" value="${escapeHtml(draft.label || '')}" autocomplete="off">
      </label>
      <label>默认徽标字样
        <input id="remote-badge" type="text" placeholder="TS-ASTATION" value="${escapeHtml(draft.badge || '')}" autocomplete="off">
        <small>显示在卡片左上角，可随时修改</small>
      </label>
      <label>远程 URL
        <input id="remote-url" type="text" placeholder="http://192.168.31.35:8795" value="${escapeHtml(draft.url || '')}" autocomplete="off">
      </label>
      <label>访问令牌（可选，仅对端启用令牌时填写）
        <input id="remote-token" type="password" placeholder="${draft.has_token ? '已保存（留空则不修改）' : '留空即可——对端默认不需要令牌'}" autocomplete="new-password">
        <small>对端默认是开放模式，不需要令牌。只有对端显式配置了令牌时才填。</small>
      </label>
      <label class="toggle" style="flex-direction:row;align-items:center;gap:7px">
        <input type="checkbox" id="remote-insecure" ${draft.insecure ? 'checked' : ''}> <span>忽略证书校验（自签 HTTPS）</span>
      </label>
      <div class="form-actions">
        <button class="secondary" id="remote-discover-btn">1. 探测可导入设备</button>
        <button class="primary" id="remote-save-btn" ${state.discovered.length ? '' : 'disabled'}>2. 保存并接入勾选设备</button>
        ${draft.editing ? '<button class="ghost" id="remote-cancel-edit">取消编辑</button>' : ''}
        ${state.discoverURL ? `<span class="meta">探测自 ${escapeHtml(state.discoverURL)}</span>` : ''}
      </div>
      ${state.discoverError ? `<p class="meta" style="color:var(--bad);grid-column:1/-1">${escapeHtml(state.discoverError)}</p>` : ''}
      ${renderDiscoverTable()}
    </div>
  </div>`;
}

/** 探测结果勾选表：勾选框 / 名称+ID / 来源层级 / 可达 / 单台徽标覆盖。
 *
 * 状态用 `reachable`（后端 B1 新增）而不是 `online`：`online` 只说"插件认为自己
 * 连着"，而 `reachable` 是"这次探测真的能问到它"。不可达却显示「在线」会让人
 * 以为可以直接操作，实际一按就报错。`reachable` 缺失时退化到 connection 字段，
 * 再退化到 online——老后端仍然能显示，但不会把"没探测到"当成"在线"。
 */
function instrumentReachable(d) {
  if (typeof d.reachable === 'boolean') return d.reachable;
  const conn = String(d.connection ?? '').trim();
  if (conn) return !/fail|error|timeout|超时|失败/i.test(conn);
  if (typeof d.online === 'boolean') return d.online;
  return false;
}

/** 层级链渲染：`直管: X` / `级联: A → B → X`。
 *
 * 后端给的是**完整链**（含对端自己）。两段以上才算级联——一段就是"直管"，
 * 这时链里只有一个节点名，不需要箭头。
 */
function hierarchyLabel(chain) {
  const parts = (Array.isArray(chain) ? chain : []).filter(Boolean);
  if (!parts.length) return {kind: '直管', text: '本地', cascade: false};
  return {
    kind: parts.length > 1 ? '级联' : '直管',
    text: parts.join(' → '),
    cascade: parts.length > 1,
  };
}

/** 预览"接入后卡片上的来源链"。
 *
 * 与后端 `buildHierarchy` 同口径（`internal/hub/remote.go`）：上游链的第一段
 * 若只是"上游自己"（自报节点名或默认"本地"），换成本机给这个远程源起的徽标；
 * 末段若不是该徽标就补上。前端复刻一份是为了让用户在**保存前**就看到结果，
 * 不是另立一套规则——两处必须同步改。
 */
function previewHierarchy(upstreamChain, peerSelf, localBadge) {
  const out = (Array.isArray(upstreamChain) ? upstreamChain : []).filter(Boolean).slice();
  if (!localBadge) return out;
  if (!out.length) return [localBadge];
  if (out[0] === peerSelf || out[0] === '本地') out[0] = localBadge;
  if (out[out.length - 1] !== localBadge) out.push(localBadge);
  return out;
}

function renderDiscoverTable() {
  if (!state.discovered.length) {
    return state.discoverURL && !state.discoverError
      ? '<div class="discover-table"><div class="discover-empty">对端没有可导入的仪器</div></div>'
      : '';
  }
  // 用户在表单里填的徽标/名称，决定"接入后卡片上会显示成什么"。
  const draftBadge = state.remoteDraft?.badge || $('#remote-badge')?.value?.trim() || '';
  const peerSelf = state.discoverNodeLabel || '本地';
  const items = state.discovered.map((d, i) => {
    const h = hierarchyLabel(d.hierarchy);
    const ok = instrumentReachable(d);
    const preview = previewHierarchy(d.hierarchy, peerSelf, draftBadge);
    // 预览与"对端视角的链"不同时才多给一行，避免两行一模一样。
    const previewText = preview.join(' → ');
    const showPreview = draftBadge && previewText !== h.text;
    return `<div class="discover-item">
      <input type="checkbox" data-pick-index="${i}" ${d.enabled !== false ? 'checked' : ''} aria-label="导入 ${escapeHtml(d.label || d.upstream_id)}">
      <span class="di-name"><strong>${escapeHtml(d.label || d.upstream_id)}</strong><code>${escapeHtml(d.upstream_id || '')}</code></span>
      <span class="di-hier">${h.kind}: ${escapeHtml(h.text)}${showPreview ? `<small class="di-preview">卡片：${escapeHtml(previewText)}</small>` : ''}</span>
      <span class="pill ${ok ? '' : 'bad'}">${ok ? '可达' : '不可达'}</span>
      <input type="text" data-pick-badge="${i}" placeholder="${escapeHtml(draftBadge || '继承默认徽标')}" value="${escapeHtml(d.customBadge || '')}" aria-label="单台徽标覆盖">
    </div>`;
  }).join('');
  return `<div class="discover-table">
    <div class="discover-head"><span></span><span>仪器</span><span>来源层级</span><span>可达</span><span>徽标覆盖</span></div>
    ${items}
  </div>`;
}

function bindRemotesPanel() {
  const discoverBtn = $('#remote-discover-btn');
  if (discoverBtn) discoverBtn.onclick = () => discoverRemotes(discoverBtn);
  const saveBtn = $('#remote-save-btn');
  if (saveBtn && !saveBtn.disabled) saveBtn.onclick = () => saveRemote(saveBtn);

  // 表单值同步进 draft：探测后要重渲染一次（勾选表出现），不落 draft 的话
  // 用户刚填的 URL/Token 会被清空——尤其 token 是 password 框，重渲染后
  // 保存就变成"空 token"，对端直接 401。
  const draftInputs = [
    ['#remote-id', 'id'], ['#remote-label', 'label'], ['#remote-badge', 'badge'],
    ['#remote-url', 'url'], ['#remote-token', 'token'],
  ];
  for (const [sel, key] of draftInputs) {
    const el = $(sel);
    if (!el) continue;
    el.oninput = () => {
      state.remoteDraft = {...(state.remoteDraft || {}), [key]: el.value};
    };
  }
  const insecureEl = $('#remote-insecure');
  if (insecureEl) insecureEl.onchange = () => {
    state.remoteDraft = {...(state.remoteDraft || {}), insecure: insecureEl.checked};
  };
  // Token 是 password 框，**不能**写进 HTML（会进 DOM 树与截图）。
  // 探测后表单会整段重渲染，所以这里把内存里的草稿值回填回去——
  // 否则"探测 → 保存"这条主路径必然带着空 token 发出去（对端 401）。
  const tokenEl = $('#remote-token');
  if (tokenEl && state.remoteDraft?.token) tokenEl.value = state.remoteDraft.token;

  // 勾选/徽标输入不回写 state.discovered，保存时统一读 DOM——避免每次按键都重渲染表单。
  content.querySelectorAll('[data-pick-index]').forEach(cb => {
    cb.onchange = () => {
      const i = Number(cb.dataset.pickIndex);
      if (state.discovered[i]) state.discovered[i].enabled = cb.checked;
    };
  });

  content.querySelectorAll('[data-remote-edit]').forEach(btn => {
    btn.onclick = () => loadRemoteForEdit(btn.dataset.remoteEdit);
  });
  content.querySelectorAll('[data-remote-sync]').forEach(btn => {
    btn.onclick = async () => {
      btn.disabled = true;
      try {
        await api(`/v1/remotes/${encodeURIComponent(btn.dataset.remoteSync)}/sync`, {method: 'POST', body: '{}'});
        toast('已同步', 'good');
        await refreshRemotes();
        await refresh();
      } catch (e) {
        toast('同步失败：' + e.message, 'bad');
      } finally {
        btn.disabled = false;
      }
    };
  });
  content.querySelectorAll('[data-remote-delete]').forEach(btn => {
    btn.onclick = async () => {
      const id = btn.dataset.remoteDelete;
      const ok = await confirmDialog({
        title: '删除远程中控源',
        desc: '删除后该源导入的设备会从本机移除（不影响对端中控）。',
        facts: [['远程源', id]],
        warn: '正在使用的远程设备会立即从卡片上消失。',
        danger: true,
      });
      if (!ok) return;
      try {
        await api('/v1/remotes/' + encodeURIComponent(id), {method: 'DELETE'});
        toast('已删除', 'good');
        await refreshRemotes();
        await refresh();
      } catch (e) {
        toast('删除失败：' + e.message, 'bad');
      }
    };
  });
  const cancel = $('#remote-cancel-edit');
  if (cancel) cancel.onclick = () => {
    state.remoteDraft = null;
    state.discovered = [];
    state.discoverURL = '';
    state.discoverError = '';
    renderSettings();
  };
}

/** 从 URL 猜一个远程源 id（不猜端口之外的任何东西）。 */
function suggestRemoteID(url) {
  try {
    const host = new URL(url).hostname;
    return host.replace(/[^a-z0-9]+/gi, '-').replace(/^-|-$/g, '').toLowerCase();
  } catch {
    return '';
  }
}

async function discoverRemotes(btn) {
  const url = $('#remote-url').value.trim();
  const token = $('#remote-token').value;
  const insecure = $('#remote-insecure')?.checked || false;
  const editingID = state.remoteDraft?.editing ? (state.remoteDraft.id || '').trim() : '';
  state.discoverError = '';
  state.discovered = [];
  state.discoverURL = '';
  // 编辑已有源时**不要求**用户重贴令牌：后端保存了令牌，但（正确地）从不回传，
  // 所以这里以 `{id}` 让后端用存下来的令牌探测。只有用户改了 URL 时才连 URL 一起给。
  const useStored = !!editingID;
  if (!useStored && !url) {
    state.discoverError = '请先填写远程 URL';
    renderSettings();
    return;
  }
  // 令牌是**可选**的：开放模式的对端不需要它。这里不再拦空令牌，
  // 只有对端真的启用了令牌（回 401）时才提示用户去填。
  btn.disabled = true;
  btn.textContent = '探测中…';
  try {
    const payload = useStored
      ? {id: editingID, insecure, ...(token ? {token} : {}), ...(url && url !== (state.remotes.find(r => r.id === editingID)?.url || '') ? {url} : {})}
      : {url, token, insecure};
    const data = await api('/v1/remotes/discover', {
      method: 'POST',
      body: JSON.stringify(payload),
    });
    // 编辑已有源时，探测结果要与**已保存的勾选清单**合并：用户之前给某台
    // 设备设的单台徽标覆盖必须保住，否则"编辑 → 探测 → 保存"会静默把它清掉
    // （实测：`台架B(经C)` 变成空，卡片徽标退化成远程源默认值）。
    const existing = new Map();
    if (editingID) {
      const saved = state.remotes.find(r => r.id === editingID);
      for (const pick of saved?.instruments || []) existing.set(pick.upstream_id, pick);
    }
    state.discovered = (data.instruments || []).map(d => {
      const prev = existing.get(d.upstream_id);
      return {
        upstream_id: d.upstream_id,
        // 已保存的自定义名称优先于对端自报的名称（用户改过就要保住）。
        label: prev?.label || d.label,
        plugin: d.plugin,
        online: d.online !== false,
        // 可达性是"这次探测真的问到它了吗"，与插件自报的 online 是两件事。
        reachable: typeof d.reachable === 'boolean' ? d.reachable : (d.online !== false),
        origin: d.origin,
        badge: d.badge,
        hierarchy: d.hierarchy || ['本地'],
        enabled: prev ? prev.enabled !== false : d.enabled !== false,
        // 探测结果里的 badge 是**对端视角**（对端自己的本地设备就写"本地"），
        // 不能当本机的单台覆盖值；但**已保存的**单台覆盖要原样带回来。
        customBadge: prev?.badge || '',
      };
    });
    state.discoverURL = data.url || url || (state.remotes.find(r => r.id === editingID)?.url || '');
    state.discoverNodeLabel = data.node_label || '';
    if (!state.discovered.length) state.discoverError = '对端没有可导入的仪器';
    // 表单里没填的名称/徽标/id 用探测结果补齐（不覆盖用户已输入的值）
    const idInput = $('#remote-id');
    const labelInput = $('#remote-label');
    const badgeInput = $('#remote-badge');
    if (idInput && !idInput.value.trim()) idInput.value = suggestRemoteID(state.discoverURL);
    if (labelInput && !labelInput.value.trim()) labelInput.value = (idInput?.value || '').toUpperCase();
    if (badgeInput && !badgeInput.value.trim()) badgeInput.value = labelInput?.value || '';
    state.remoteDraft = {
      ...(state.remoteDraft || {}),
      url: state.discoverURL,
      id: idInput?.value.trim() || '',
      label: labelInput?.value.trim() || '',
      badge: badgeInput?.value.trim() || '',
      insecure,
    };
    renderSettings();
  } catch (e) {
    state.discoverError = peerErrorMessage(e, '探测失败');
    renderSettings();
  }
}

/** 把对端的鉴权失败翻译成"该做什么"，而不是把 401 原样抛给用户。
 *
 * 开放模式是默认，所以"对端要令牌"是一件**需要说明的例外**：用户没填令牌
 * 却被拒，唯一有用的提示就是"对端启用了访问令牌，请填写"。
 *
 * 判据要窄：只看**鉴权**语义（unauthorized / 401 / 令牌）。本机自己的入参
 * 校验错误（如 "url and token are required"）里也有 token 字样，把那条
 * 也翻译成"对端要令牌"就是误导——那种情况要原样告诉用户缺的是哪个字段。
 */
function peerErrorMessage(e, prefix) {
  const msg = String(e?.message || '');
  const isAuthFailure = /unauthorized|invalid token|bad_token|401|对端.{0,6}令牌/i.test(msg);
  if (isAuthFailure) {
    return '对端启用了访问令牌，请填写「访问令牌」后重试';
  }
  return `${prefix}：${msg}`;
}

async function saveRemote(btn) {
  const id = $('#remote-id').value.trim() || suggestRemoteID($('#remote-url').value.trim());
  const label = $('#remote-label').value.trim() || id;
  const badge = $('#remote-badge').value.trim() || label;
  const url = $('#remote-url').value.trim();
  const token = $('#remote-token').value;
  const insecure = $('#remote-insecure')?.checked || false;
  if (!id || !url) {
    toast('ID 与 URL 必填', 'bad');
    return;
  }
  const instruments = state.discovered.map((d, i) => {
    const box = content.querySelector(`[data-pick-index="${i}"]`);
    const badgeInput = content.querySelector(`[data-pick-badge="${i}"]`);
    return {
      upstream_id: d.upstream_id,
      enabled: box ? box.checked : d.enabled !== false,
      label: d.label || '',
      badge: badgeInput ? badgeInput.value.trim() : (d.customBadge || ''),
    };
  }).filter(x => x.enabled);
  if (!instruments.length) {
    toast('至少勾选一台设备', 'bad');
    return;
  }
  btn.disabled = true;
  btn.textContent = '保存中…';
  try {
    // 令牌可选：留空就按开放模式保存（后端会存空令牌，之后照常转发）。
    await api('/v1/remotes', {
      method: 'POST',
      body: JSON.stringify({id, label, badge, url, token: token || '', enabled: true, insecure, instruments}),
    });
    toast(`已接入 ${instruments.length} 台远程设备`, 'good');
    state.remoteDraft = null;
    state.discovered = [];
    state.discoverURL = '';
    await refreshRemotes();
    await refresh();
  } catch (e) {
    toast(peerErrorMessage(e, '保存失败'), 'bad');
    btn.disabled = false;
    btn.textContent = '2. 保存并接入勾选设备';
  }
}

/** 编辑现有远程源：用 /v1/remotes 的数据回填表单，并把已导入设备预勾选。 */
async function loadRemoteForEdit(id) {
  const r = state.remotes.find(x => x.id === id);
  if (!r) return;
  state.remoteDraft = {id: r.id, label: r.label, badge: r.badge, url: r.url, insecure: !!r.insecure, has_token: true, editing: true};
  // 已有配置里的勾选清单先作为"探测结果"填进去，用户可再点探测刷新
  state.discovered = (r.instruments || []).map(i => ({
    upstream_id: i.upstream_id,
    label: i.label,
    online: true,
    badge: i.badge,
    hierarchy: [r.badge || r.label || r.id],
    enabled: i.enabled !== false,
    customBadge: i.badge || '',
  }));
  state.discoverURL = r.url || '';
  state.discoverError = '';
  renderSettings();
  toast('已载入配置，可重新探测以刷新设备清单');
}

/* harness 配置：先 dry-run 拿 diff → 自定义弹层确认 → 真正写入。 */
async function configureHarness(configPath, btn) {
  try {
    btn.disabled = true;
    const preview = await api('/v1/harness/apply', {
      method: 'POST', body: JSON.stringify({config_path: configPath, dry_run: true}),
    });
    const plan = preview.plan;
    if (plan.action === 'unsupported') {
      await confirmDialog({
        title: '需要手工配置',
        desc: plan.diff,
        facts: [['文件', plan.config_path]],
        warn: '该客户端使用 YAML/TOML，本工具只自动写 JSON。',
      });
      return;
    }
    if (plan.action === 'noop') {
      toast('已是最新配置，无需修改');
      return;
    }
    const ok = await confirmDialog({
      title: `写入 ${plan.name} 配置`,
      desc: '只合并 instruments 这一条 MCP 服务器，其它条目原样保留。原文件会先备份。',
      facts: [
        ['文件', plan.config_path],
        ['动作', plan.action === 'create' ? '新建文件' : '更新现有文件'],
        ['MCP 地址', state.mcpURL || '未知'],
        ['备份', plan.action === 'update' ? plan.config_path + '.bak-instrumenthub' : '（新建，无需备份）'],
      ],
      warn: 'JSON 会被重排为 2 空格缩进（无法保留原始排版与注释）。',
    });
    if (!ok) return;
    const applied = await api('/v1/harness/apply', {
      method: 'POST', body: JSON.stringify({config_path: configPath, dry_run: false}),
    });
    toast('已写入，备份：' + (applied.plan.backup || '无（新建文件）'), 'good');
    await refreshHarnesses();
    renderSettings();
  } catch (e) {
    toast('配置失败：' + e.message, 'bad');
  } finally {
    btn.disabled = false;
  }
}

async function refreshHarnesses() {
  try {
    const data = await api('/v1/harness');
    state.harnesses = data.harnesses || [];
    state.mcpURL = data.mcp_url || '';
    state.mcp = data.mcp || null;
  } catch {
    state.harnesses = [];
    state.mcp = null;
  }
}

/* ---------------- 事件流 ----------------
 *
 * SSE 是**单条长连接**，波形流开启后每秒会来好几条。旧实现在 onmessage 里
 * 直接 renderEvents() + renderInstruments()，等于每条消息都整页重排 →
 * 主线程被占满。现在的做法：
 *
 *   1. 高频/大体积操作的完成事件**不进 UI 队列**（波形帧只更新画布，不刷列表）；
 *   2. 所有渲染请求合并到一个 rAF 帧（另有 120ms 兜底，rAF 在后台标签页不跑）；
 *   3. 状态刷新按设备去重，同一设备一帧内只拉一次 /state。
 */
let renderPending = false;
let renderTimer = null;
const dirtyStates = new Set();
// 设置页只有"这一台设备"发生了状态变化才重绘——否则用户在输入框里打字，
// 任何一条无关的 SSE 事件都会把输入清掉（旧实现只在设备匹配时重绘，必须保住）。
const dirtySheetIds = new Set();

function scheduleRender() {
  if (renderPending) return;
  renderPending = true;
  const flush = () => {
    renderPending = false;
    if (renderTimer) { clearTimeout(renderTimer); renderTimer = null; }
    if (state.view === 'events') renderEvents();
    if (state.view === 'instruments') renderInstruments();
    if (state.settingsFor && dirtySheetIds.has(state.settingsFor)) {
      dirtySheetIds.delete(state.settingsFor);
      renderSettingsSheet();
    }
    dirtySheetIds.clear();
  };
  if (typeof requestAnimationFrame === 'function') requestAnimationFrame(flush);
  renderTimer = setTimeout(flush, 120);
}

/** 该事件是否需要触发该设备的状态重读。 */
function eventTouchesState(ev) {
  const type = String(ev.type || '');
  if (!type.startsWith('state.') && !type.startsWith('operation.')) return false;
  if (type === 'state.polled') return Array.isArray(ev.payload?.changes) && ev.payload.changes.length > 0;
  if (type === 'operation.completed') {
    const op = shortOp(ev).toLowerCase();
    if (STREAM_OPS.has(op)) return false;              // 波形/截图不刷卡片
    const changes = ev.payload?.changes;
    if (Array.isArray(changes) && !changes.length && NOISE_OPS.has(op)) return false;
  }
  return true;
}

async function flushDirtyStates() {
  if (!dirtyStates.size) return;
  const ids = [...dirtyStates];
  dirtyStates.clear();
  await Promise.all(ids.map(id => {
    const inst = instrumentOf(id);
    return inst ? loadState(inst) : null;
  }));
}

function startEvents() {
  if (window.eventSource) window.eventSource.close();
  const es = new EventSource('/v1/events/stream');
  window.eventSource = es;
  // SSE 帧是**默认类型**（后端不再写 `event:` 行），所以只挂 onmessage。
  // 若哪天后端改成具名事件，这里会静默收不到——但那属于后端契约变更，
  // 不该由前端用 onmessage + addEventListener('*') 之类的方式猜。
  es.onmessage = e => {
    let ev;
    try { ev = JSON.parse(e.data); } catch { return; }
    // 去重：翻页（载入更早）与实时流可能给同一条事件。
    const key = seqKey(ev);
    if (state.events.some(x => seqKey(x) === key)) return;
    state.events.unshift(ev);
    if (state.events.length > 500) state.events.pop();
    // 远程来源的事件也带 payload.remote；后端会在推完事件后刷新该设备状态，
    // 本机这边照同样节奏重读一次，卡片才会跟着变。
    if (eventTouchesState(ev) && ev.instrument) {
      dirtyStates.add(ev.instrument);
      dirtySheetIds.add(ev.instrument);
      flushDirtyStates().then(scheduleRender);
      return;
    }
    if (state.view === 'events') scheduleRender();
  };
  es.onerror = () => {
    $('#service-dot').classList.remove('good');
    $('#service-text').textContent = '事件流重连中';
  };
}

/* ---------------- 启动 ---------------- */

/** 把 state.view 落到侧栏高亮上。 */
function activateView(view) {
  const target = VIEWS.includes(view) ? view : 'instruments';
  state.view = target;
  document.querySelectorAll('.nav-item').forEach(x => {
    x.classList.toggle('active', x.dataset.view === target);
  });
}

/** 从 `#view=settings&token=...` 读视图。托盘"配置"菜单就是靠这个跳转的。 */
function viewFromHash() {
  try {
    const params = new URLSearchParams(location.hash.slice(1));
    const v = params.get('view');
    return VIEWS.includes(v) ? v : '';
  } catch {
    return '';
  }
}

function switchView(view, {updateHash = true} = {}) {
  activateView(view);
  if (updateHash) {
    // 保留 token 之外的其它 hash 参数没意义：只写 view，避免 token 残留到地址栏。
    const next = '#view=' + state.view;
    if (location.hash !== next) history.replaceState(null, '', location.pathname + next);
  }
  render();
}

document.querySelectorAll('.nav-item').forEach(btn => {
  btn.onclick = () => switchView(btn.dataset.view);
});
$('#refresh').onclick = refresh;
// 登录按钮只在本机**显式启用令牌**时才存在；开放模式下登录块已被 connect()
// 摘掉，这两个绑定必须容错，否则开放模式启动就抛 TypeError。
const loginBtn = $('#login-button');
const tokenInput = $('#token');
if (loginBtn) loginBtn.onclick = () => connect(tokenInput?.value.trim() || '').catch(e => showLogin(e.message));
if (tokenInput) tokenInput.addEventListener('keydown', e => { if (e.key === 'Enter') loginBtn?.click(); });
$('#sheet-close').onclick = closeSettings;
$('#settings-sheet').addEventListener('click', e => { if (e.target.id === 'settings-sheet') closeSettings(); });
document.addEventListener('keydown', e => { if (e.key === 'Escape' && !$('#settings-sheet').classList.contains('hidden')) closeSettings(); });
$('#hide-offline').checked = state.hideOffline;
$('#hide-offline').onchange = e => {
  state.hideOffline = e.target.checked;
  localStorage.setItem('ih-hide-offline', state.hideOffline ? '1' : '0');
  renderInstruments();
};

// 主题：先应用（避免首屏闪一下错误的底色），再绑按钮。
applyTheme(state.theme, {persist: false});
bindThemeSwitcher();

// 托盘/外链跳转：`#view=settings` 直接落到配置页；之后 hash 变化也跟随。
const bootView = viewFromHash();
if (bootView) activateView(bootView);
window.addEventListener('hashchange', () => {
  const v = viewFromHash();
  if (v && v !== state.view) switchView(v, {updateHash: false});
});

// 启动即连：**不需要令牌**是常态。`#token=` 只是给"本机显式启用了令牌"的人
// 的快捷入口（比如老的托盘链接），有就用、没有也照常连——它的缺失绝不触发登录框。
const bootParams = new URLSearchParams(location.hash.slice(1));
const bootToken = bootParams.get('token');
if (bootToken) {
  // token 用完即从地址栏抹掉（它不该留在历史里），但保留 view——
  // 托盘"配置"菜单可能同时带 token 与 view=settings，抹掉 view 就跳不到配置页了。
  history.replaceState(null, '', location.pathname + (bootView ? '#view=' + bootView : ''));
}
// 连接失败时**只有**令牌模式才值得让人填令牌。开放模式连不上就是服务没起，
// 弹一个"输入令牌"的框只会误导（而开放模式里那个框甚至已经被摘掉了）。
connect(bootToken || state.token || '').catch(e => {
  if (state.mode === 'token' || bootToken || state.token) showLogin(e.message);
  else toast('连接失败：' + e.message, 'bad');
});
