/**
 * dsh-instrument-console — **host half**（适配层）。
 *
 * ## 这个文件为什么能这么短
 *
 * 仪器的一切（规范、状态、轮询、审计、安全门）都在**中控进程**里
 * （`instrument_console/`，纯 Python 标准库）。DSH 插件只做四件适配：
 *
 *   1. **代理**：把 `/instrument-console/*` 转发到 `http://127.0.0.1:8766`
 *      —— 浏览器侧因此是**同源**的（DSH 页面在 61767，中控在 8766，直接 fetch
 *      会被 CORS 挡掉；而且中控刻意**不发** CORS 头，见其安全模型）。
 *   2. **提示词注入**：把"人类在面板上改了哪些仪器设置"渲染成一行系统提示词。
 *      这是"人类操作要进入 agent 上下文"那条需求在 DSH 侧的落点。
 *   3. **契约发现**：`/instrument-console/health` 告诉浏览器半侧中控在不在跑。
 *   4. **调用身份（可选）**：逐 Agent 挂载带 session header 的共享 MCP 客户端。
 *
 * 如果将来要接 OpenChamber，**只需要重写这四件事**——这正是"架构是否解耦"的
 * 判据：`instrument_console/` 一行都不用改。
 *
 * ## 提示词注入为什么是拉取 + 缓存
 *
 * `systemPrompt.section({ text })` 的 `text` 必须是**同步**函数（它在组装提示词
 * 时调用）。而"人类改动"只能从中控 HTTP 拿。所以：后台定时拉取 + 缓存，
 * `text()` 只读缓存。**没有待同步改动时返回空串**——空串不产生任何提示词开销，
 * 也不会破坏 KV 缓存前缀（这是 DSH 侧最贵的资源）。
 */
import { execFile } from 'node:child_process';
import { existsSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { installAgentMcpIdentity } from './agent-identity.js';

/** Loader 诊断名；也是 bundle patch 里的模块说明符。 */
const name = 'instrument-console';

/** 用到的服务；两个都在 apply() 里直接使用，所以等它们就绪。 */
const inject = ['webServer', 'systemPrompt'];

/** 浏览器半侧访问的**同源**前缀（host 代理）。 */
const ROUTE_PREFIX = '/instrument-console';

/** 中控默认地址；`INSTRUMENT_CONSOLE_URL` 可覆盖（反代 / 远程实验台 / 多实例）。 */
const DEFAULT_CONSOLE_URL = 'http://127.0.0.1:8766';

/** 探活/拉取上下文的超时。**必须短**：它在每次提示词组装前后都可能被等。 */
const FETCH_TIMEOUT_MS = 1200;

/** 后台刷新上下文缓存的间隔。5s 足够"人类改完立刻看见"，又不会打满中控。
 *  `INSTRUMENT_CONSOLE_REFRESH_MS` 可覆盖（测试用，否则没人愿意等 5 秒）。 */
const CONTEXT_REFRESH_MS = Number(process.env.INSTRUMENT_CONSOLE_REFRESH_MS) > 0
	? Number(process.env.INSTRUMENT_CONSOLE_REFRESH_MS)
	: 5000;

/** 提示词片段的位置：早于 persona（0），晚于 harness 身份（-1000）。 */
const SECTION_ORDER = -400;

/** 转发时**不**透传的请求头（逐跳头 / 由 fetch 自己算的）。 */
const DROP_HEADERS = new Set([
	'host',
	'connection',
	'content-length',
	'accept-encoding',
	'transfer-encoding',
	'upgrade',
	'origin',
	'referer'
]);

/** 本插件的仓库根（用于在必要时启动中控）。 */
const PLUGIN_DIR = dirname(dirname(fileURLToPath(import.meta.url)));
const REPO_ROOT = resolve(PLUGIN_DIR, '..', '..');

/** 中控地址（每次调用都读环境变量，改配置不用重载插件）。 */
function consoleBase() {
	return (process.env.INSTRUMENT_CONSOLE_URL || DEFAULT_CONSOLE_URL).replace(/\/+$/, '');
}

/**
 * 带超时的 fetch。中控不在跑时**立刻**失败，绝不挂住 DSH 的请求。
 *
 * @param url - 绝对 URL。
 * @param init - fetch 选项。
 * @returns 响应；超时或网络错误时抛出。
 */
async function fetchWithTimeout(url, init = {}) {
	const controller = new AbortController();
	const timer = setTimeout(() => controller.abort(), FETCH_TIMEOUT_MS);
	try {
		return await fetch(url, { ...init, signal: controller.signal });
	} finally {
		clearTimeout(timer);
	}
}

/**
 * 把"人类未同步的改动"渲染成提示词片段。
 *
 * 中控自己已经渲染好了（`GET /api/context` 返回一段 Markdown 风格的纯文本），
 * 这里只负责加一层包裹与防重。**不在这里重新拼装语义**——两份渲染逻辑迟早
 * 会漂移，而漂移的表现是"agent 看到的人和面板上的人不一样"，极难查。
 *
 * @param text - 中控返回的上下文文本。
 * @returns 要注入的片段；空串表示无需注入。
 */
function wrapContext(text) {
	const body = String(text || '').trim();
	if (!body) return '';
	return [
		'## 仪器中控：人类刚做过的改动',
		'',
		'下面这些改动**不是 agent 做的**，是人类在仪器中控面板上操作的。据此判断是否需要调整后续操作（例如人类把电源输出关了，就不要假设它还在供电）。',
		'',
		body
	].join('\n');
}

/**
 * 插件主体。
 *
 * @param ctx - 插件上下文；`inject` 保证 webServer 与 systemPrompt 已就绪。
 */
function apply(ctx) {
	/** 可选的逐 Agent MCP 身份适配；默认关闭，不影响现有全局配置。 */
	const agentMcp = installAgentMcpIdentity(ctx);
	/** 最近一次拉取到的上下文文本（`systemPrompt.section` 只读它）。 */
	let cachedContext = '';
	/** 最近一次探活结果，供 `/health` 使用（避免浏览器轮询打满中控）。 */
	let lastHealth = { ok: false, mode: 'unknown', at: 0 };

	/**
	 * 刷新上下文缓存 + 健康状态。失败**不清空**旧值：
	 * 中控短暂不可达不该让 agent 突然"忘记"人类刚做的改动。
	 */
	async function refresh() {
		try {
			const response = await fetchWithTimeout(`${consoleBase()}/api/context`, {
				headers: { accept: 'application/json' }
			});
			if (!response.ok) throw new Error(`HTTP ${response.status}`);
			const payload = await response.json();
			cachedContext = wrapContext(payload?.text);
			lastHealth = { ok: true, mode: 'service', at: Date.now() };
		} catch (error) {
			lastHealth = {
				ok: false,
				mode: 'embedded',
				at: Date.now(),
				error: String(error?.message ?? error)
			};
		}
	}

	/** 提示词片段：没有待同步改动时是空串（零开销）。 */
	ctx.systemPrompt.section({
		name: 'instrument-console',
		order: SECTION_ORDER,
		text: () => cachedContext
	});

	ctx.effect(() => {
		void refresh();
		const timer = setInterval(() => {
			void refresh();
		}, CONTEXT_REFRESH_MS);
		// 不让定时器拖住进程退出（DSH 关闭时要干净收尾）
		timer.unref?.();
		return () => clearInterval(timer);
	}, 'instrument-console: context poller');

	ctx.effect(
		() =>
			ctx.webServer.register({
				kind: 'prefix',
				path: ROUTE_PREFIX,
				resource: (request) => proxy(request)
			}),
		'instrument-console: proxy route'
	);

	/**
	 * 把浏览器请求转发到中控。
	 *
	 * 路径映射：`/instrument-console/api/...` → `<console>/api/...`，
	 * `/instrument-console/ui/...` → `<console>/ui/...`。
	 *
	 * **不转发 Origin**：中控的写操作有 Origin 白名单（防 DNS rebinding），
	 * 而 DSH 的 Origin 是 61767，转发过去会被拒。这里已经是服务端到服务端，
	 * 浏览器无法伪造——去掉 Origin 正是"由 host 代持信任边界"的正确做法。
	 *
	 * @param request - Fetch API 请求。
	 * @returns 中控的响应，原样返回（含状态码与 content-type）。
	 */
	async function proxy(request) {
		const url = new URL(request.url);
		const suffix = url.pathname.slice(ROUTE_PREFIX.length) || '/';
		const target = `${consoleBase()}${suffix}${url.search}`;

		if (suffix === '/health' || suffix === '/api/health') {
			return jsonResponse(200, {
				ok: true,
				console: lastHealth,
				dshAgentMcp: agentMcp.status(),
				// 插件侧不缓存，浏览器拿到的永远是"现在"的判断
				route: ROUTE_PREFIX
			});
		}

		/** @type {RequestInit} */
		const init = { method: request.method, redirect: 'manual' };
		const headers = {};
		for (const [key, value] of request.headers) {
			if (!DROP_HEADERS.has(key.toLowerCase())) headers[key] = value;
		}
		init.headers = headers;
		if (request.method !== 'GET' && request.method !== 'HEAD') {
			init.body = await request.arrayBuffer();
		}

		try {
			const upstream = await fetchWithTimeout(target, init);
			const body = await upstream.arrayBuffer();
			const outHeaders = new Headers();
			for (const [key, value] of upstream.headers) {
				// 逐跳头不能带过来（fetch 会报错或让连接语义错乱）
				if (['content-encoding', 'transfer-encoding', 'connection'].includes(
					key.toLowerCase())) continue;
				outHeaders.set(key, value);
			}
			outHeaders.set('cache-control', 'no-store');
			return new Response(body, { status: upstream.status, headers: outHeaders });
		} catch (error) {
			return jsonResponse(503, {
				ok: false,
				error_type: 'not_reachable',
				error: `仪器中控不可达（${consoleBase()}）：${String(error?.message ?? error)}`,
				hint: '启动：powershell -File instrument_console\\run_console.ps1 start',
				mode: 'embedded'
			});
		}
	}

	// 启动按钮：单独一条精确路由（不在 prefix 里，避免与代理的路径映射混淆）
	ctx.effect(
		() =>
			ctx.webServer.register({
				kind: 'exact',
				path: `${ROUTE_PREFIX}/start`,
				handler: async (req, res) => {
					if (req.method !== 'POST') {
						res.writeHead(405, { allow: 'POST' });
						res.end();
						return;
					}
					const chunks = [];
					for await (const chunk of req) chunks.push(chunk);
					const fakeBody = Buffer.concat(chunks).toString('utf8');
					const script = join(REPO_ROOT, 'instrument_console', 'run_console.ps1');
					if (!existsSync(script)) {
						res.writeHead(404, { 'content-type': 'application/json' });
						res.end(JSON.stringify({ ok: false, error: `缺少 ${script}` }));
						return;
					}
					let fake = false;
					try {
						fake = JSON.parse(fakeBody || '{}')?.fake === true;
					} catch {
						fake = false;
					}
					const args = ['-NoProfile', '-File', script, 'start'];
					if (fake) args.push('-Fake');
					execFile('pwsh', args, { cwd: REPO_ROOT, timeout: 90_000 },
						(error, stdout, stderr) => {
							void refresh();
							res.writeHead(error ? 500 : 200, {
								'content-type': 'application/json; charset=utf-8',
								'cache-control': 'no-store'
							});
							res.end(JSON.stringify({
								ok: !error,
								stdout: String(stdout || '').trim(),
								stderr: String(stderr || '').trim(),
								error: error ? String(error.message) : null
							}));
						});
				}
			}),
		'instrument-console: start route'
	);
}

/**
 * 构造 JSON 响应。
 *
 * @param status - HTTP 状态码。
 * @param payload - 可序列化对象。
 * @returns Fetch Response。
 */
function jsonResponse(status, payload) {
	return new Response(JSON.stringify(payload), {
		status,
		headers: {
			'content-type': 'application/json; charset=utf-8',
			'cache-control': 'no-store'
		}
	});
}

export { apply, inject, name, ROUTE_PREFIX };
