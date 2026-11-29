/** 中控 API 客户端（浏览器侧）。
 *
 * **只走相对路径**：UI 由中控自己提供（同源），也允许被 DSH 插件 / OpenChamber
 * 反代到别的路径前缀下。写死 `http://127.0.0.1:8766` 会让反代场景直接失效。
 *
 * 错误统一抛 `ConsoleApiError`，带 `errorType` / `hint`——UI 要把 `hint` 显示给
 * 用户看（"先 psu_status 查当前模式"这种是可执行的，复述错误不是）。
 */

export class ConsoleApiError extends Error {
  constructor(payload, status) {
    super(payload?.error || `HTTP ${status}`);
    this.name = 'ConsoleApiError';
    this.status = status;
    this.errorType = payload?.error_type || 'internal';
    this.hint = payload?.hint || '';
    this.details = payload?.details || null;
    this.payload = payload;
  }
}

export class ConsoleApi {
  constructor(base = '', { actor = null } = {}) {
    this.base = base.replace(/\/$/, '');
    this.actor = actor || new URLSearchParams(window.location.search).get('actor') || 'human:panel';
  }

  async #request(path, { method = 'GET', body = null, source = null } = {}) {
    const init = { method, headers: { Accept: 'application/json' } };
    if (source) init.headers['X-Instrument-Source'] = source;
    if (body !== null) {
      init.headers['Content-Type'] = 'application/json';
      init.body = JSON.stringify(body);
    }
    let response;
    try {
      response = await fetch(this.base + path, init);
    } catch (cause) {
      throw new ConsoleApiError(
        { error: '中控服务不可达', error_type: 'not_reachable',
          hint: '中控没在运行；启动：powershell -File instrument_console\\run_console.ps1 start' },
        0);
    }
    const text = await response.text();
    let payload = {};
    try {
      payload = text ? JSON.parse(text) : {};
    } catch {
      throw new ConsoleApiError(
        { error: `响应不是 JSON（HTTP ${response.status}）: ${text.slice(0, 160)}` },
        response.status);
    }
    if (!response.ok || payload.ok === false) {
      throw new ConsoleApiError(payload, response.status);
    }
    return payload;
  }

  health() { return this.#request('/api/health'); }

  #actorQuery(path) {
    const separator = path.includes('?') ? '&' : '?';
    return `${path}${separator}actor=${encodeURIComponent(this.actor)}`;
  }

  describe() { return this.#request(this.#actorQuery('/api/describe?view=active')); }

  state(instrumentId, { refresh = false, source } = {}) {
    const query = new URLSearchParams({ actor: this.actor });
    if (refresh) query.set('refresh', '1');
    if (source) query.set('source', source);
    return this.#request(`/api/instruments/${encodeURIComponent(instrumentId)}/state?${query}`);
  }

  refresh(instrumentId) {
    return this.#request(`/api/instruments/${encodeURIComponent(instrumentId)}/refresh`,
      { method: 'POST', body: { actor: this.actor }, source: 'human' });
  }

  use(instrumentId, action = 'watch', leaseIds = []) {
    return this.#request('/api/use', {
      method: 'POST',
      body: { actor: this.actor, instrument: instrumentId, action, lease_ids: leaseIds },
    });
  }

  heartbeat(leaseIds = []) {
    return this.#request('/api/leases/heartbeat', {
      method: 'POST', body: { actor: this.actor, lease_ids: leaseIds },
    });
  }

  sharing() { return this.#request('/api/sharing'); }

  writeField(instrumentId, field, value, source = 'human') {
    return this.#request(`/api/instruments/${encodeURIComponent(instrumentId)}/field`,
      { method: 'POST', body: { field, value, actor: this.actor }, source });
  }

  runAction(instrumentId, action, args = null, source = 'human') {
    return this.#request(`/api/instruments/${encodeURIComponent(instrumentId)}/action`,
      { method: 'POST', body: { action, args, actor: this.actor }, source });
  }

  execute(instrumentId, op, args = {}, source = 'human') {
    return this.#request(`/api/instruments/${encodeURIComponent(instrumentId)}/op`,
      { method: 'POST', body: { op, args, actor: this.actor }, source });
  }

  events({ sinceSeq = 0, unackedOnly = false, limit = 200 } = {}) {
    const query = new URLSearchParams();
    if (sinceSeq) query.set('since_seq', String(sinceSeq));
    if (unackedOnly) query.set('unacked_only', '1');
    query.set('limit', String(limit));
    return this.#request(`/api/events?${query}`);
  }

  contextText() { return this.#request(this.#actorQuery('/api/context')); }

  acknowledge({ instrument = null, uptoSeq = null } = {}) {
    return this.#request('/api/acknowledge', {
      method: 'POST',
      body: { instrument, upto_seq: uptoSeq, actor: this.actor },
    });
  }

  poll(instrumentId, action = 'status', extra = {}) {
    return this.#request('/api/poll', {
      method: 'POST',
      body: { instrument: instrumentId, action, ...extra },
    });
  }

  /** SSE 订阅。返回 `close()`；`onChange(event)` 每条事件回调一次。 */
  stream({ onEvent, onStatus } = {}) {
    const source = new EventSource(`${this.base}/api/events/stream`);
    source.addEventListener('message', (raw) => {
      try {
        onEvent?.(JSON.parse(raw.data));
      } catch {
        /* 心跳/注释帧忽略 */
      }
    });
    source.addEventListener('open', () => onStatus?.('open'));
    source.addEventListener('error', () => onStatus?.('closed'));
    return () => source.close();
  }
}
