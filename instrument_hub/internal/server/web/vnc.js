'use strict';
/* InstrumentHub 内置「屏幕」控件（widget type = "screen"）。
 *
 * 设计约束（与 app.js 的三条同源）：
 *  1. 插件只声明"用哪个控件"，绝不注入 JS；本文件是**宿主自带**的控件实现，
 *     通过 window.IHVnc.renderScreen 被 app.js 的 renderWidget 调用。
 *  2. 与 app.js 的耦合只保留一个 `case 'screen':`——DOM 绑定不侵入
 *     bindCardWidgets，而是由本文件自己的 MutationObserver 完成。原因：
 *     app.js 每次 SSE 状态事件都会重建整张卡片（content.innerHTML 换掉），
 *     如果绑定写在 app.js 里，会话状态（img 元素、上游连接）会跟着丢。
 *     这里把 `<img>` 元素**跨重绘复用**：新 host 出现时把同一个元素搬进去，
 *     MJPEG 连接不会因为卡片重绘而断开。
 *  3. 暂停必须真的断开连接（img.src=''）：服务端的 MJPEG 处理函数在客户端
 *     断开时关闭上游 VNC 会话——如果固件的 VNC 是按需启停的，这是它能不能
 *     安静下来的关键。
 *
 * 远端设备（inst.origin === 'remote'）没有本机可达的 VNC 端口，改为按 fps
 * 轮询 `screenshot_frame` 操作（走既有联邦转发，对端 hub 自己连 VNC）。
 */
(function () {
  const DEFAULT_FPS = 10;
  const MIN_FPS = 1;
  const MAX_FPS = 30;
  const JPEG_QUALITY = 75;

  const sessions = new Map(); // key -> session

  function esc(value) {
    return String(value ?? '').replace(/[&<>"']/g, c => ({
      '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;',
    }[c]));
  }

  function token() {
    try { return sessionStorage.getItem('ih-token') || ''; } catch { return ''; }
  }

  function authHeaders(json) {
    const headers = {'X-InstrumentHub-Request': '1'};
    if (json) headers['Content-Type'] = 'application/json';
    const t = token();
    if (t) headers.Authorization = 'Bearer ' + t;
    return headers;
  }

  function clampFps(v) {
    const n = Number(v);
    if (!Number.isFinite(n)) return DEFAULT_FPS;
    return Math.max(MIN_FPS, Math.min(MAX_FPS, Math.round(n)));
  }

  /* ---------------- 渲染 ---------------- */

  function renderScreen(inst, w, size, opts = {}) {
    const params = w.parameters || {};
    const fps = clampFps(params.fps);
    const remote = inst.origin === 'remote';
    const title = w.title || '屏幕';
    // 中卡：只放一个"打开屏幕"的按钮，不占主区、不引入布局风险。
    if (params.button) {
      return `<button type="button" class="vnc-open-btn${opts.row ? ' row' : ''}"
        data-vnc-open="${esc(inst.id)}" data-vnc-remote="${remote ? '1' : '0'}" data-vnc-fps="${fps}"
        title="在新标签页打开屏幕直播">${esc(title)}</button>`;
    }
    const key = inst.id + '/' + (w.id || 'screen');
    const height = Number(params.height) > 0 ? Number(params.height) : 200;
    return `<div class="vnc-host" data-vnc-key="${esc(key)}" data-vnc-id="${esc(inst.id)}"
      data-vnc-title="${esc(title)}" data-vnc-remote="${remote ? '1' : '0'}"
      data-vnc-fps="${fps}" data-vnc-height="${height}">
      <div class="vnc-placeholder">屏幕连接中…</div>
    </div>`;
  }

  /* ---------------- 会话 ---------------- */

  function createSession(attrs) {
    const el = document.createElement('div');
    el.className = 'vnc-box';
    el.innerHTML = `
      <div class="vnc-toolbar">
        <button type="button" class="vnc-play" data-vnc-toggle title="暂停/播放" aria-label="暂停屏幕">
          <svg width="12" height="12" viewBox="0 0 12 12" aria-hidden="true"><path d="M3 2h2v8H3zm4 0h2v8H7z" fill="currentColor"/></svg>
        </button>
        <span class="vnc-status" data-vnc-status>连接中…</span>
        <span class="vnc-readout" data-vnc-readout></span>
        <span class="vnc-actions">
          <button type="button" class="vnc-btn" data-vnc-single title="抓取一帧并暂停直播">单帧刷新</button>
          <button type="button" class="vnc-btn" data-vnc-open-tab title="在新标签页打开">新标签页</button>
          <button type="button" class="vnc-btn" data-vnc-swap title="在主区与侧栏间切换">主区</button>
        </span>
      </div>
      <div class="vnc-stage">
        <img class="vnc-img" data-vnc-img alt="${esc(attrs.title)}" draggable="false">
        <div class="vnc-error hidden" data-vnc-error>
          <span data-vnc-error-text>屏幕服务不可达（VNC 5900）</span>
          <button type="button" class="vnc-btn" data-vnc-retry>重试</button>
          <button type="button" class="vnc-btn" data-vnc-single2>单帧</button>
        </div>
      </div>`;

    const session = {
      key: attrs.key,
      instId: attrs.instId,
      title: attrs.title,
      remote: attrs.remote,
      fps: attrs.fps,
      host: null,
      el,
      img: el.querySelector('[data-vnc-img]'),
      statusEl: el.querySelector('[data-vnc-status]'),
      readoutEl: el.querySelector('[data-vnc-readout]'),
      errorEl: el.querySelector('[data-vnc-error]'),
      errorTextEl: el.querySelector('[data-vnc-error-text]'),
      running: false,
      userPaused: false,
      startedOnce: false,
      timer: null,
      watchdog: null,
      frameURL: null,
      startedAt: 0,
      frameTimes: [],
      latencyMS: null,
      swapped: false,
      missingSince: 0,
    };
    try { session.swapped = localStorage.getItem('ih-vnc-swap:' + attrs.instId) === '1'; } catch { /* private mode */ }

    const toggle = el.querySelector('[data-vnc-toggle]');
    toggle.addEventListener('click', ev => {
      ev.stopPropagation();
      if (session.running) {
        pauseSession(session, '已暂停');
        session.userPaused = true;
      } else {
        session.userPaused = false;
        startSession(session);
      }
    });
    el.querySelector('[data-vnc-single]').addEventListener('click', ev => { ev.stopPropagation(); grabSingle(session); });
    el.querySelector('[data-vnc-single2]').addEventListener('click', ev => { ev.stopPropagation(); grabSingle(session); });
    el.querySelector('[data-vnc-open-tab]').addEventListener('click', ev => { ev.stopPropagation(); openViewer(session); });
    el.querySelector('[data-vnc-swap]').addEventListener('click', ev => { ev.stopPropagation(); toggleSwap(session); });
    el.querySelector('[data-vnc-retry]').addEventListener('click', ev => {
      ev.stopPropagation();
      session.userPaused = false;
      startSession(session);
    });

    session.img.addEventListener('load', () => {
      if (!session.running || session.remote) return;
      if (session.watchdog) { clearTimeout(session.watchdog); session.watchdog = null; }
      // MJPEG 的首帧加载完成 ≈ 端到端首帧延迟（含服务端拨号、抓帧、编码、传输）。
      if (!session.latencyMS) session.latencyMS = Math.round(performance.now() - session.startedAt);
      setStatus(session, '直播中');
      updateReadout(session);
    });
    session.img.addEventListener('error', () => {
      if (!session.running) return;
      failSession(session);
    });
    return session;
  }

  function streamURL(session) {
    const q = new URLSearchParams({fps: String(session.fps), quality: String(JPEG_QUALITY)});
    return `/v1/instruments/${encodeURIComponent(session.instId)}/screen/stream?${q.toString()}`;
  }

  function frameURL(session) {
    return `/v1/instruments/${encodeURIComponent(session.instId)}/screen/frame?quality=${JPEG_QUALITY}`;
  }

  function startSession(session) {
    if (session.running) return;
    session.running = true;
    session.startedOnce = true;
    session.latencyMS = null;
    session.errorEl.classList.add('hidden');
    session.startedAt = performance.now();
    setStatus(session, session.remote ? '轮询单帧中…' : '连接中…');
    updateReadout(session);
    if (session.remote) {
      pollRemote(session);
      return;
    }
    // 换一个 query 强制重新建立 MJPEG 连接（同一 URL 在部分浏览器会复用旧流）。
    session.img.src = streamURL(session) + '&_=' + Date.now();
    // 看门狗：Chromium 对"multipart/x-mixed-replace 请求被 502 拒绝"不一定触发
    // img.error（实测 3s 后仍停在 complete=false），所以不能只靠 error 事件，
    // 超时没有首帧就按不可达处理，保证 UI 给出可操作提示。
    if (session.watchdog) clearTimeout(session.watchdog);
    session.watchdog = setTimeout(() => {
      session.watchdog = null;
      if (session.running && !session.latencyMS) {
        failSession(session, '屏幕服务不可达（VNC 5900）');
      }
    }, 8000);
  }

  function pauseSession(session, text) {
    session.running = false;
    if (session.timer) { clearTimeout(session.timer); session.timer = null; }
    if (session.watchdog) { clearTimeout(session.watchdog); session.watchdog = null; }
    if (!session.remote) session.img.src = '';
    setStatus(session, text || '已暂停');
    updateReadout(session);
  }

  function failSession(session, message) {
    session.running = false;
    if (session.timer) { clearTimeout(session.timer); session.timer = null; }
    if (session.watchdog) { clearTimeout(session.watchdog); session.watchdog = null; }
    // 释放可能还挂着的 MJPEG 请求（例如首帧之前就被判定不可达）。
    if (!session.remote) session.img.src = '';
    session.errorTextEl.textContent = message || '屏幕服务不可达（VNC 5900）';
    session.errorEl.classList.remove('hidden');
    setStatus(session, '连接失败');
    updateReadout(session);
  }

  function setStatus(session, text) {
    session.statusEl.textContent = text;
  }

  function updateReadout(session) {
    const parts = [];
    if (session.remote) {
      const times = session.frameTimes;
      if (times.length >= 2) {
        const span = (times[times.length - 1] - times[0]) / 1000;
        if (span > 0) parts.push(((times.length - 1) / span).toFixed(1) + ' fps');
      }
    } else {
      parts.push('上限 ' + session.fps + ' fps');
    }
    if (session.latencyMS != null) parts.push(session.latencyMS + ' ms');
    session.readoutEl.textContent = parts.join(' · ');
    const btn = session.el.querySelector('[data-vnc-toggle]');
    if (btn) {
      btn.innerHTML = session.running
        ? '<svg width="12" height="12" viewBox="0 0 12 12" aria-hidden="true"><path d="M3 2h2v8H3zm4 0h2v8H7z" fill="currentColor"/></svg>'
        : '<svg width="12" height="12" viewBox="0 0 12 12" aria-hidden="true"><path d="M3 1.5L10 6 3 10.5z" fill="currentColor"/></svg>';
      btn.setAttribute('aria-label', session.running ? '暂停屏幕' : '播放屏幕');
    }
  }

  /* ---------------- 远端：轮询 screenshot_frame ---------------- */

  async function pollRemote(session) {
    if (!session.running) return;
    const started = performance.now();
    try {
      const res = await fetch(`/v1/instruments/${encodeURIComponent(session.instId)}/operations/screenshot_frame`, {
        method: 'POST',
        headers: authHeaders(true),
        body: JSON.stringify({arguments: {format: 'jpeg', quality: JPEG_QUALITY}, source: 'human'}),
        cache: 'no-store',
      });
      const data = await res.json().catch(() => null);
      if (!res.ok || !data || data.ok === false) {
        throw new Error((data && data.error) || ('HTTP ' + res.status));
      }
      const b64 = data.result && data.result.base64;
      if (!b64) throw new Error('远端未返回画面');
      session.img.src = 'data:image/jpeg;base64,' + b64;
      session.latencyMS = Math.round(performance.now() - started);
      const now = performance.now();
      session.frameTimes.push(now);
      while (session.frameTimes.length > 11) session.frameTimes.shift();
      setStatus(session, '轮询中');
      updateReadout(session);
    } catch (e) {
      if (session.running) {
        failSession(session, '屏幕服务不可达：' + e.message);
        return;
      }
    }
    if (session.running) {
      session.timer = setTimeout(() => pollRemote(session), Math.max(200, Math.round(1000 / session.fps)));
    }
  }

  /* ---------------- 单帧 / 新标签页 ---------------- */

  async function fetchFrameBlob(session) {
    if (session.remote) {
      const res = await fetch(`/v1/instruments/${encodeURIComponent(session.instId)}/operations/screenshot_frame`, {
        method: 'POST',
        headers: authHeaders(true),
        body: JSON.stringify({arguments: {format: 'jpeg', quality: JPEG_QUALITY}, source: 'human'}),
        cache: 'no-store',
      });
      const data = await res.json().catch(() => null);
      const b64 = data && data.result && data.result.base64;
      if (!res.ok || !b64) throw new Error((data && data.error) || ('HTTP ' + res.status));
      const bin = atob(b64);
      const bytes = new Uint8Array(bin.length);
      for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
      return new Blob([bytes], {type: 'image/jpeg'});
    }
    const res = await fetch(frameURL(session) + '&_=' + Date.now(), {headers: authHeaders(false), cache: 'no-store'});
    if (!res.ok) {
      const text = await res.text().catch(() => '');
      let message = 'HTTP ' + res.status;
      try { message = JSON.parse(text).error || message; } catch { /* 非 JSON */ }
      throw new Error(message);
    }
    return res.blob();
  }

  async function grabSingle(session) {
    const wasRunning = session.running;
    pauseSession(session, '抓取单帧…');
    const started = performance.now();
    try {
      const blob = await fetchFrameBlob(session);
      if (session.frameURL) URL.revokeObjectURL(session.frameURL);
      session.frameURL = URL.createObjectURL(blob);
      session.img.src = session.frameURL;
      session.latencyMS = Math.round(performance.now() - started);
      session.errorEl.classList.add('hidden');
      setStatus(session, '单帧 ' + session.latencyMS + ' ms');
      updateReadout(session);
    } catch (e) {
      if (wasRunning) session.running = false;
      failSession(session, '取帧失败：' + e.message);
    }
  }

  function openViewer(session) {
    if (!session.remote) {
      window.open(streamURL(session) + '&_=' + Date.now(), '_blank', 'noopener');
      return;
    }
    // 远端：生成一个同源 blob 页面，自己按 fps 轮询操作端点。
    const origin = location.origin;
    const tok = token();
    const html = `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><title>${esc(session.title)} · 屏幕</title>
<style>html,body{margin:0;background:#0b0f16;color:#c9d1d9;font:12px system-ui}img{display:block;width:100%;height:auto}
p{padding:6px 10px;margin:0;color:#8b949e}</style></head><body>
<img id="screen" alt="screen"><p id="state">连接中…</p>
<script>
const ID=${JSON.stringify(session.instId)}, FPS=${session.fps}, TOKEN=${JSON.stringify(tok)};
const img=document.getElementById('screen'), state=document.getElementById('state');
async function tick(){
  const started=performance.now();
  try{
    const headers={'Content-Type':'application/json','X-InstrumentHub-Request':'1'};
    if(TOKEN) headers.Authorization='Bearer '+TOKEN;
    const res=await fetch(${JSON.stringify(origin)}+'/v1/instruments/'+encodeURIComponent(ID)+'/operations/screenshot_frame',{
      method:'POST',headers,body:JSON.stringify({arguments:{format:'jpeg',quality:${JPEG_QUALITY}},source:'human'}),cache:'no-store'});
    const data=await res.json();
    if(!res.ok||data.ok===false||!data.result||!data.result.base64) throw new Error((data&&data.error)||('HTTP '+res.status));
    img.src='data:image/jpeg;base64,'+data.result.base64;
    state.textContent='轮询中 · '+Math.round(performance.now()-started)+' ms';
  }catch(e){ state.textContent='屏幕服务不可达：'+e.message; }
  setTimeout(tick, Math.max(200, Math.round(1000/FPS)));
}
tick();
<\/script></body></html>`;
    const url = URL.createObjectURL(new Blob([html], {type: 'text/html;charset=utf-8'}));
    window.open(url, '_blank', 'noopener');
    setTimeout(() => URL.revokeObjectURL(url), 60000);
  }

  /* ---------------- 主区/侧栏切换 ---------------- */

  function toggleSwap(session) {
    session.swapped = !session.swapped;
    try {
      if (session.swapped) localStorage.setItem('ih-vnc-swap:' + session.instId, '1');
      else localStorage.removeItem('ih-vnc-swap:' + session.instId);
    } catch { /* private mode */ }
    applySwap(session, true);
  }

  // applySwap 只做 DOM 级重排（不改 app.js 的渲染结果）：
  //   主区模式：把屏幕会话元素放进 .scope-main，把原来的波形面板挪到 .scope-aside；
  //   侧栏模式：放回 host，若波形面板还活着就放回 .scope-main。
  // 卡片重绘后由 scan() 重新调用，因此交换状态能跨重绘保持。
  function applySwap(session, force) {
    const layout = session.host && session.host.closest('.scope-layout');
    const btn = session.el.querySelector('[data-vnc-swap]');
    if (btn) btn.disabled = !layout;
    if (!layout) return;
    const main = layout.querySelector('.scope-main');
    const aside = layout.querySelector('.scope-aside');
    if (!main || !aside) return;
    if (session.swapped) {
      if (session.el.parentElement !== main) main.insertBefore(session.el, main.firstChild);
      const wave = main.querySelector('.wpanel');
      if (wave && !wave.classList.contains('vnc-wave-moved')) {
        wave.classList.add('vnc-wave-moved');
        session.movedWave = wave;
        session.movedWaveParent = wave.parentElement;
        aside.appendChild(wave);
      }
      session.el.classList.add('vnc-main');
      if (btn) btn.textContent = '侧栏';
    } else {
      if (session.el.parentElement !== session.host) session.host.appendChild(session.el);
      const wave = session.movedWave;
      if (wave && wave.isConnected && session.movedWaveParent && session.movedWaveParent.isConnected) {
        session.movedWaveParent.appendChild(wave);
        wave.classList.remove('vnc-wave-moved');
      }
      session.movedWave = null;
      session.el.classList.remove('vnc-main');
      if (btn) btn.textContent = '主区';
    }
    if (force) window.dispatchEvent(new Event('resize'));
  }

  /* ---------------- 绑定与重绘跟随 ---------------- */

  function bindHost(host) {
    const key = host.dataset.vncKey;
    const instId = host.dataset.vncId;
    if (!key || !instId) return;
    const fps = clampFps(host.dataset.vncFps);
    let session = sessions.get(key);
    if (!session) {
      session = createSession({
        key, instId, fps,
        title: host.dataset.vncTitle || '屏幕',
        remote: host.dataset.vncRemote === '1',
      });
      sessions.set(key, session);
    }
    session.fps = fps;
    session.remote = host.dataset.vncRemote === '1';
    session.host = host;
    host.style.setProperty('--vnc-height', (Number(host.dataset.vncHeight) || 200) + 'px');
    host.classList.toggle('vnc-attached', true);
    const placeholder = host.querySelector('.vnc-placeholder');
    if (placeholder) placeholder.remove();
    if (session.el.parentElement !== host && !session.swapped) host.appendChild(session.el);
    applySwap(session, false);
    // 只在会话**第一次挂载**时自动开播：失败后不能靠"下一次扫描"反复重连
    // （扫描由任意 DOM 变化触发，包括我们自己的状态文字更新——那会变成
    // 8 秒一次的自动重连风暴，还会把错误提示瞬间盖掉）。
    if (!session.running && !session.userPaused && !session.startedOnce) startSession(session);
  }

  function bindOpenButtons(root) {
    root.querySelectorAll('[data-vnc-open]').forEach(btn => {
      if (btn.dataset.vncBound === '1') return;
      btn.dataset.vncBound = '1';
      btn.addEventListener('click', ev => {
        ev.stopPropagation();
        openViewer({
          instId: btn.dataset.vncOpen,
          remote: btn.dataset.vncRemote === '1',
          fps: clampFps(btn.dataset.vncFps),
          title: btn.textContent || '屏幕',
        });
      });
    });
  }

  function scan() {
    bindOpenButtons(document);
    const seen = new Set();
    document.querySelectorAll('.vnc-host[data-vnc-key]').forEach(host => {
      seen.add(host.dataset.vncKey);
      bindHost(host);
    });
    const now = Date.now();
    for (const [key, session] of sessions) {
      if (seen.has(key)) { session.missingSince = 0; continue; }
      // 卡片重绘时 content.innerHTML 会短暂为空；给 1.5s 宽限，避免把直播
      // 当成"用户关掉了"而反复重连。
      if (!session.missingSince) session.missingSince = now;
      if (now - session.missingSince > 1500) {
        pauseSession(session, '已暂停');
        if (session.frameURL) URL.revokeObjectURL(session.frameURL);
        sessions.delete(key);
      }
    }
  }

  let scanScheduled = false;
  function scheduleScan() {
    if (scanScheduled) return;
    scanScheduled = true;
    const run = () => { scanScheduled = false; scan(); };
    if (typeof requestAnimationFrame === 'function') requestAnimationFrame(run);
    else setTimeout(run, 32);
  }

  new MutationObserver(scheduleScan).observe(document.body, {childList: true, subtree: true});
  document.addEventListener('DOMContentLoaded', scan);
  scan();

  window.IHVnc = {renderScreen, scan};
})();
