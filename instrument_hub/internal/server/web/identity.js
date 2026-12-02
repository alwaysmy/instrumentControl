'use strict';
/* InstrumentHub 操作者身份（"我是谁"）—— 归属，不是认证。
 *
 * 立场（与 internal/server/identity.go 一致）：名字由使用者自己填写、随每个请求
 * 以 X-InstrumentHub-Actor 头发给中控，服务端**不校验**也不据此放行任何操作。
 * 它的唯一用途是让占用记录/事件里能看出"这台仪器现在是谁在用"。
 *
 * 存放位置：`localStorage['ih-operator']`（每个浏览器配置、每个中控源各一份）。
 * 没设置时用 `local`——那是 V2 之前的默认归属，所以没填名字的人看到的东西
 * 与以前完全一样。
 *
 * 线上格式（服务端 sanitizeActor 只认这两种，规则必须与 validate() 逐条一致）：
 *   <who>          本机操作者，例如 "张三"
 *   <node>/<who>   别的中控转发时的形态，例如 "Lab-B/张三"
 * 浏览器**只发 <who>**：转发形态由中控在转发时自己加节点前缀，浏览器别抢这个活。
 *
 * 导出：window.IHIdentity = { get(), set(name), header(), validate(name), split(actor) }
 * 事件：保存后派发 `ih-identity-changed`（detail = {name}），其他代码可据此重画。
 */
(function () {
  const STORAGE_KEY = 'ih-operator';
  const DEFAULT_ACTOR = 'local';
  const MAX_RUNES = 32;
  // 与服务端 allowedActorRune 同一白名单：字母（含 CJK）/ 数字 / 空格 / _ - .
  // 用 Unicode 属性而不是 ASCII 范围，否则中文名字会被判非法。
  const ALLOWED = /^[\p{L}\p{N} _.\-]+$/u;

  /* ---------------- 校验与归一 ---------------- */

  /** 把任意输入归一成合法名字；不合法时返回 null（由调用方决定退回 local 还是报错）。 */
  function normalize(name) {
    if (typeof name !== 'string') return null;
    const trimmed = name.trim();
    if (!trimmed) return null;
    if (trimmed.includes('/')) return null;      // 浏览器侧不接受节点前缀
    if (/\p{Cc}/u.test(trimmed)) return null;    // 控制字符
    if ([...trimmed].length > MAX_RUNES) return null;
    if (!ALLOWED.test(trimmed)) return null;
    // 连续空白压成一个空格，与服务端 normalizeActorPart 对齐。
    return trimmed.replace(/\s+/g, ' ');
  }

  /** 给 UI 用的校验：返回 {ok, value, message}。 */
  function validate(name) {
    const value = normalize(name);
    if (value) return {ok: true, value, message: ''};
    const raw = String(name ?? '').trim();
    let message = '名字不能为空';
    if (raw.includes('/')) message = '不能包含 /（节点前缀由中控自动添加）';
    else if (/\p{Cc}/u.test(raw)) message = '不能包含换行或控制字符';
    else if ([...raw].length > MAX_RUNES) message = `最多 ${MAX_RUNES} 个字符`;
    else if (raw) message = '只能使用字母、数字、空格、_ - .（可用中文）';
    return {ok: false, value: '', message};
  }

  /* ---------------- 读写 ---------------- */

  function read() {
    let raw = '';
    try { raw = localStorage.getItem(STORAGE_KEY) || ''; } catch { /* 隐私模式 */ }
    return normalize(raw) || DEFAULT_ACTOR;
  }

  /** 当前操作者名字（永远非空；没设置或存的是脏值时是 local）。 */
  function get() { return read(); }

  /** 该名字是否由用户显式设置过（首屏提示用）。 */
  function isSet() {
    try { return !!normalize(localStorage.getItem(STORAGE_KEY) || ''); } catch { return false; }
  }

  /** 保存名字；返回归一后的值（不合法时什么都不改并返回 null）。 */
  function set(name) {
    const value = normalize(name);
    if (!value) return null;
    try { localStorage.setItem(STORAGE_KEY, value); } catch { return null; }
    paint();
    window.dispatchEvent(new CustomEvent('ih-identity-changed', {detail: {name: value}}));
    return value;
  }

  /** 请求头里要发的值：裸操作者名（不带节点前缀）。
   *
   * **必须是"字节串"形态**：`fetch` 要求头值每个字符的码点 <= 0xFF，直接塞
   * "张三" 会抛 TypeError（实测：Chrome 报 "String contains non ISO-8859-1
   * code point"）。所以把名字的 UTF-8 字节逐个映射成 latin-1 字符——线上发出
   * 的就是 UTF-8 字节，Go 的 net/http 按 UTF-8 读回来仍是原名。纯 ASCII 名字
   * 原样返回，行为与以前完全一致。
   */
  function header() {
    const name = get();
    if (!/[^\x00-\x7f]/.test(name)) return name;
    let out = '';
    for (const byte of new TextEncoder().encode(name)) out += String.fromCharCode(byte);
    return out;
  }

  /** 把 actor 拆成 {node, who}——与服务端 splitActor 同语义，供占用页展示。 */
  function split(actor) {
    const s = String(actor ?? '');
    const i = s.indexOf('/');
    if (i < 0) return {node: '', who: s || DEFAULT_ACTOR};
    const node = s.slice(0, i);
    const who = s.slice(i + 1) || DEFAULT_ACTOR;
    return {node, who};
  }

  /* ---------------- 头像配色 ----------------
   * 同一个名字永远映射到同一色相，两个人一眼能分开。取 6 个色相，避开
   * 纯红（与危险态 --bad 撞）与纯绿（与在线态 --good 撞）。
   */
  const HUES = [212, 268, 32, 174, 302, 96];
  function hueOf(name) {
    const s = String(name || '');
    let h = 0;
    for (let i = 0; i < s.length; i++) h = (h * 31 + s.charCodeAt(i)) >>> 0;
    return HUES[h % HUES.length];
  }

  /** 名字首字符（按 code point，中文/emoji 都不会截成半个）。 */
  function initial(name) {
    const chars = [...String(name || '')];
    return (chars[0] || '?').toUpperCase();
  }

  /* ---------------- 渲染 ---------------- */

  let mount = null;
  let popover = null;

  function paint() {
    if (!mount) return;
    const name = get();
    const chip = mount.querySelector('.identity-chip');
    if (!chip) return;
    const avatar = chip.querySelector('.identity-avatar');
    const label = chip.querySelector('.identity-name');
    if (avatar) {
      avatar.textContent = initial(name);
      avatar.style.setProperty('--identity-hue', String(hueOf(name)));
    }
    if (label) label.textContent = name;
    chip.title = `操作者：${name}（点击修改）`;
    chip.setAttribute('aria-label', `操作者 ${name}，点击修改`);
  }

  function closePopover() {
    if (!popover) return;
    popover.remove();
    popover = null;
    document.removeEventListener('keydown', onPopoverKey, true);
    document.removeEventListener('click', onDocClick, true);
  }

  function onPopoverKey(e) {
    if (e.key === 'Escape') { e.stopPropagation(); closePopover(); }
  }

  function onDocClick(e) {
    if (popover && !popover.contains(e.target) && !mount.contains(e.target)) closePopover();
  }

  /** 打开内联编辑弹层（**不用** prompt()/alert()：本仓库禁止浏览器原生对话框）。 */
  function openPopover(opts = {}) {
    closePopover();
    if (!mount) return;
    const name = get();
    const box = document.createElement('div');
    box.className = 'identity-popover';
    box.setAttribute('role', 'dialog');
    box.setAttribute('aria-label', '设置操作者名字');
    box.innerHTML = `
      <label class="identity-label" for="identity-input">你的名字</label>
      <input id="identity-input" class="identity-input" type="text" maxlength="${MAX_RUNES}"
             autocomplete="off" spellcheck="false" value="">
      <p class="identity-hint">显示在占用记录里，让其他人知道是谁在用这台仪器</p>
      <p class="identity-error" role="alert"></p>
      <div class="identity-actions">
        <button type="button" class="secondary identity-cancel">取消</button>
        <button type="button" class="primary identity-save">保存</button>
      </div>`;
    if (opts.message) {
      const note = document.createElement('p');
      note.className = 'identity-note';
      note.textContent = opts.message;
      box.insertBefore(note, box.firstChild);
    }
    mount.appendChild(box);
    popover = box;

    const input = box.querySelector('.identity-input');
    const error = box.querySelector('.identity-error');
    // 首次设置时把默认 local 预填进去容易被误存成真名，所以只在已设置时预填。
    input.value = isSet() ? name : '';
    input.placeholder = DEFAULT_ACTOR;

    const save = () => {
      const result = validate(input.value);
      if (!result.ok) { error.textContent = result.message; input.focus(); return; }
      set(result.value);
      closePopover();
    };
    box.querySelector('.identity-save').onclick = save;
    box.querySelector('.identity-cancel').onclick = closePopover;
    input.addEventListener('keydown', e => {
      if (e.key === 'Enter') { e.preventDefault(); save(); }
    });
    input.addEventListener('input', () => { error.textContent = ''; });
    input.focus();
    input.select();

    document.addEventListener('keydown', onPopoverKey, true);
    // 延到下一轮再加"点外面关闭"，否则打开这一次点击自己就把弹层关了。
    setTimeout(() => document.addEventListener('click', onDocClick, true), 0);
  }

  function mountControl(el) {
    mount = el;
    mount.innerHTML = `
      <button type="button" class="identity-chip" aria-haspopup="dialog">
        <span class="identity-avatar" aria-hidden="true"></span>
        <span class="identity-name"></span>
      </button>`;
    const chip = mount.querySelector('.identity-chip');
    chip.addEventListener('click', e => {
      e.stopPropagation();
      // 点头像永远表达"我要改名字"：若弹层已开（含首屏自动弹的）就聚焦输入框，
      // 而不是把它关掉——关掉需要显式点"取消"或点弹层外。
      if (popover) {
        const input = popover.querySelector('.identity-input');
        if (input) { input.focus(); input.select(); }
        return;
      }
      openPopover();
    });
    paint();
  }

  /* ---------------- 首屏提示 ----------------
   * 只有在"名字还没设置"且"这台中控上已经有人在用（有别人的租约）"时才提一次。
   * 非阻塞、可关闭：绝不在它上面 await 任何东西。
   *
   * 为什么这里自己拉一次 /v1/leases 而不是让 app.js 调用 maybeNudge()：
   * app.js 的改动要**极小**（只允许 api() 加头、占用页加归属行两处）。自己拉
   * 一次租约列表成本极低（一次 GET），换来的是这个模块自包含、不需要别人配合。
   * 失败（令牌模式未带、服务未起）一律静默跳过——提示是锦上添花，不能变成报错源。
   */
  const NUDGE_KEY = 'ih-identity-nudged';
  let nudged = false;

  function maybeNudge(leases) {
    if (nudged || isSet()) return false;
    try { if (localStorage.getItem(NUDGE_KEY) === '1') return false; } catch { /* 忽略 */ }
    const others = (leases || []).some(l => {
      const who = split(l && l.owner).who;
      return who && who !== DEFAULT_ACTOR && who !== 'system';
    });
    if (!others) return false;
    nudged = true;
    try { localStorage.setItem(NUDGE_KEY, '1'); } catch { /* 忽略 */ }
    openPopover({message: '这台中控有其他人在用，设置你的名字以便区分'});
    return true;
  }

  async function autoNudge() {
    if (nudged || isSet()) return;
    try { if (localStorage.getItem(NUDGE_KEY) === '1') return; } catch { return; }
    const headers = {'X-InstrumentHub-Request': '1'};
    let token = '';
    try { token = sessionStorage.getItem('ih-token') || ''; } catch { /* 忽略 */ }
    if (token) headers.Authorization = 'Bearer ' + token;
    const res = await fetch('/v1/leases', {headers});
    if (!res.ok) return;
    const data = await res.json();
    maybeNudge(data && data.leases);
  }

  /* ---------------- 启动 ---------------- */

  function boot() {
    const el = document.getElementById('identity-mount');
    if (el) mountControl(el);
    // 首屏提示延后一点：让 app.js 先完成连接，避免两条请求抢在会话建立之前。
    setTimeout(() => { autoNudge().catch(() => {}); }, 800);
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', boot, {once: true});
  } else {
    boot();
  }

  window.IHIdentity = {get, set, header, validate, split, isSet, hueOf, openPopover, maybeNudge};
})();
