/**
 * dsh-instrument-console — **browser half**（适配层，只有 300 行）。
 *
 * ## 设计决定：用 iframe，而不是重写一份 React 面板
 *
 * 中控的 UI 已经是一份**框架无关**的完整前端（`instrument_console/web/`，原生
 * ES module + 一个 CSS）。把它在 DSH 里重写一遍意味着：
 *
 *   * 两套面板实现 → 加一个 widget 要改两处（正是用户要避免的"两头维护"）；
 *   * 两套状态机 → "agent 改了仪器"在两边表现不一致；
 *   * 两套安全门（confirm 二次确认）→ 迟早有一套忘记加。
 *
 * 所以这里**只做三件事**：注册一个 tab 类型、给一条代理路由、把中控页面放进
 * iframe。iframe 是**同源**的（host 把 `/instrument-console/*` 反代到中控），
 * 因此 `postMessage`、`localStorage`、主题变量都可以正常用。
 *
 * 换 OpenChamber 时这份文件**不用改**：它同样只是"一个能开中控页面的容器"。
 *
 * ## tab 实例与仪器
 *
 * `multiple: true` 让同一个 tab 类型可以有多个**实例**（拆分侧边栏时每个 pane
 * 一个）。每个实例显示哪台仪器，由该实例自己的 `localStorage` 键决定——这样
 * "左边 pane 看电源、右边 pane 看示波器"就能同时成立，而两边互不干扰。
 *
 * 打开时如果宿主给了 `instrument` 参数（`openTab(kind, {instrument})`），就用它
 * 作为初始值。
 */
window.__ModuleLoader__.load({
	id: 'dsh-instrument-console',
	factory: (require) => {
		var module = { exports: {} };
		var exports = module.exports;
		Object.defineProperty(exports, Symbol.toStringTag, { value: 'Module' });

		const react = require('react');
		const h = react.createElement;

		/** host 侧的代理前缀（与 lib/index.js 的 ROUTE_PREFIX 一致）。 */
		const ROUTE_PREFIX = '/instrument-console';
		/** 中控页面在代理下的路径。 */
		const UI_PATH = `${ROUTE_PREFIX}/ui/`;
		/** tab 类型 id（全局唯一）。 */
		const TAB_ID = 'dsh-instrument-console';
		/** tab 种类名（`multiple: true` 时一个 kind 多个实例）。 */
		const TAB_KIND = 'instrument-console';
		/** 每实例记住当前仪器的 localStorage 前缀。 */
		const REMEMBER_PREFIX = 'dsh-instrument-console:instrument:';
		/** 轮询健康状态的间隔（只在 tab 可见时）。 */
		const HEALTH_POLL_MS = 10_000;
		const ACTIVE_LABELS = new Map();
		const LABEL_EVENT = 'instrument-console:label';

		const CSS = `
.dsh-ic-root { display: flex; flex-direction: column; height: 100%; min-height: 0; background: var(--dsw-alias-bg-base, #fff); }
.dsh-ic-bar {
	display: flex; align-items: center; gap: 8px;
	padding: 6px 10px; min-height: 34px;
	border-bottom: 1px solid var(--dsw-alias-border-base, #e5e7eb);
	font-size: 12px; color: var(--dsw-alias-label-secondary);
}
.dsh-ic-dot { width: 7px; height: 7px; border-radius: 50%; background: var(--dsw-alias-label-tertiary, #9ca3af); flex: none; }
.dsh-ic-dot[data-state="ok"] { background: var(--dsw-alias-state-success-primary, #22c55e); }
.dsh-ic-dot[data-state="warn"] { background: var(--dsw-alias-state-warn-primary, #f59e0b); }
.dsh-ic-dot[data-state="err"] { background: var(--dsw-alias-state-danger-primary, #ef4444); }
.dsh-ic-label { font-weight: 600; color: var(--dsw-alias-label-primary); }
.dsh-ic-spacer { flex: 1; }
.dsh-ic-btn {
	appearance: none; border: 1px solid var(--dsw-alias-border-base, #e5e7eb);
	background: transparent; color: inherit; font: inherit;
	padding: 2px 8px; border-radius: 6px; cursor: pointer; line-height: 18px;
}
.dsh-ic-btn:hover { background: var(--dsw-alias-bg-subtle, #f3f4f6); }
.dsh-ic-btn[disabled] { opacity: .45; cursor: not-allowed; }
.dsh-ic-frame { flex: 1; width: 100%; min-height: 0; border: 0; display: block; background: transparent; }
.dsh-ic-empty {
	flex: 1; display: grid; place-content: center; justify-items: center; gap: 10px;
	padding: 32px; text-align: center; font-size: 12px; line-height: 1.7;
	color: var(--dsw-alias-label-secondary);
}
.dsh-ic-empty-title { font-size: 14px; font-weight: 600; color: var(--dsw-alias-label-primary); }
.dsh-ic-empty code {
	font-family: var(--dsw-font-mono, ui-monospace, monospace); font-size: 11px;
	padding: 1px 5px; border-radius: 4px;
	background: var(--dsw-alias-bg-subtle, #f3f4f6);
}
`;

		if (
			typeof document !== 'undefined' &&
			document.querySelector(`style[data-plugin-css=${JSON.stringify(TAB_ID)}]`) === null
		) {
			const tag = document.createElement('style');
			tag.dataset.plugin = TAB_ID;
			tag.dataset.pluginCss = TAB_ID;
			tag.textContent = CSS;
			document.head.appendChild(tag);
		}

		/**
		 * 取中控健康状态（走 host 的 `/health`，不给中控加浏览器直连）。
		 *
		 * @param signal - 取消信号。
		 * @returns `{ok, mode, error?}`；网络失败也返回对象（绝不抛）。
		 */
		async function probe(signal) {
			try {
				const response = await fetch(`${ROUTE_PREFIX}/health`, {
					headers: { accept: 'application/json' },
					signal
				});
				const payload = await response.json();
				return { ok: payload?.console?.ok === true, ...payload?.console };
			} catch (error) {
				return { ok: false, mode: 'unknown', error: String(error?.message ?? error) };
			}
		}

		/**
		 * tab 主体：状态条 + 中控页面。
		 *
		 * @param props - 由宿主注入；`tab` 是当前 tab（含 id 与 params）。
		 */
		function ConsoleBody(props) {
			const tab = props?.tab ?? props?.view?.();
			const tabKey = tab?.id ?? 'default';
			const params = tab?.params ?? {};
			const [health, setHealth] = react.useState({ ok: false, mode: 'unknown' });
			const [nonce, setNonce] = react.useState(0);
			const [starting, setStarting] = react.useState(false);
			const [instrumentLabel, setInstrumentLabel] = react.useState('');
			const frameRef = react.useRef(null);

			// 当前仪器：优先宿主参数，其次本实例记忆，最后交给中控自己决定
			const [instrument, setInstrument] = react.useState(() => {
				if (typeof params.instrument === 'string') return params.instrument;
				try {
					return localStorage.getItem(REMEMBER_PREFIX + tabKey) || '';
				} catch {
					return '';
				}
			});

			react.useEffect(() => {
				try {
					if (instrument) localStorage.setItem(REMEMBER_PREFIX + tabKey, instrument);
				} catch {
					/* 隐私模式：不记住也照常工作 */
				}
			}, [instrument, tabKey]);

			// 健康探活：只在页面可见时轮询（后台 tab 不该持续打中控）
			react.useEffect(() => {
				const controller = new AbortController();
				let timer = 0;
				const tick = async () => {
					if (document.visibilityState === 'visible') {
						setHealth(await probe(controller.signal));
					}
					timer = setTimeout(tick, HEALTH_POLL_MS);
				};
				void tick();
				return () => {
					controller.abort();
					clearTimeout(timer);
				};
			}, []);

			// 中控页面里的仪器切换会 postMessage 过来，用来同步状态条上的名字
			react.useEffect(() => {
				const onMessage = (event) => {
					if (event.origin !== window.location.origin) return;
					if (event.data?.type !== 'instrument-console:active') return;
					if (typeof event.data.instrument === 'string') setInstrument(event.data.instrument);
					if (typeof event.data.label === 'string') {
						setInstrumentLabel(event.data.label);
						ACTIVE_LABELS.set(tabKey, event.data.label);
						window.dispatchEvent(new CustomEvent(LABEL_EVENT, {
							detail: { tabId: tabKey, label: event.data.label }
						}));
					}
				};
				window.addEventListener('message', onMessage);
				return () => window.removeEventListener('message', onMessage);
			}, []);

			const start = async () => {
				setStarting(true);
				try {
					const response = await fetch(`${ROUTE_PREFIX}/start`, {
						method: 'POST',
						headers: { 'content-type': 'application/json' },
						body: JSON.stringify({})
					});
					const payload = await response.json();
					if (!payload?.ok) {
						setHealth({ ok: false, mode: 'error', error: payload?.stderr || payload?.error });
					} else {
						setHealth(await probe());
						setNonce((value) => value + 1);
					}
				} catch (error) {
					setHealth({ ok: false, mode: 'error', error: String(error?.message ?? error) });
				} finally {
					setStarting(false);
				}
			};

			const reload = () => {
				setNonce((value) => value + 1);
				void probe().then(setHealth);
			};

			const state = health.ok ? 'ok' : (health.mode === 'error' ? 'err' : 'warn');
			const src = `${UI_PATH}?embed=1${instrument ? `&instrument=${encodeURIComponent(instrument)}` : ''}${nonce ? `&rev=${nonce}` : ''}`;

			return h(
				'div',
				{ className: 'dsh-ic-root' },
				h(
					'div',
					{ className: 'dsh-ic-bar' },
					h('span', { className: 'dsh-ic-dot', 'data-state': state, title: health.ok ? '在线' : '离线' }),
					h('span', { className: 'dsh-ic-label' }, instrumentLabel || instrument || '仪器中控'),
					h('span', { className: 'dsh-ic-spacer' }),
					health.ok
						? null
						: h(
								'button',
								{ className: 'dsh-ic-btn', type: 'button', disabled: starting, onClick: start },
								starting ? '启动中…' : '启动'
							),
					h('button', { className: 'dsh-ic-btn', type: 'button', title: '重新加载', onClick: reload }, '↻')
				),
				health.ok
					? h('iframe', {
							ref: frameRef,
							className: 'dsh-ic-frame',
							title: '仪器中控',
							src,
							// 同源（host 代理），允许脚本与同源存储
							sandbox: 'allow-scripts allow-same-origin allow-forms allow-popups allow-modals'
						})
					: h(
							'div',
							{ className: 'dsh-ic-empty' },
							h('div', { className: 'dsh-ic-empty-title' }, '中控未运行'),
							health.error
								? h('div', { style: { opacity: 0.7 } }, String(health.error).slice(0, 300))
								: null
						)
			);
		}

		/**
		 * tab 标题（侧边栏 chip 上的文字）。
		 *
		 * 只依赖仪器 id 的短名，不去请求中控——标题在标签栏里频繁重渲染，
		 * 每次都发请求会把中控打满。
		 */
		function ConsoleTitle(props) {
			const tab = props?.tab ?? props?.view?.();
			const tabId = tab?.id ?? 'default';
			const instrument = tab?.params?.instrument;
			const [label, setLabel] = react.useState(
				() => ACTIVE_LABELS.get(tabId) || (instrument ? String(instrument).toUpperCase() : '中控')
			);
			react.useEffect(() => {
				const onLabel = (event) => {
					if (event.detail?.tabId === tabId) setLabel(event.detail.label);
				};
				window.addEventListener(LABEL_EVENT, onLabel);
				return () => window.removeEventListener(LABEL_EVENT, onLabel);
			}, [tabId]);
			return h('span', null, label);
		}

		const inject = ['slots', 'sidebarRightTabs', 'sidebarRight'];

		/**
		 * @param ctx - 客户端根上下文。
		 */
		function apply(ctx) {
			ctx.effect(
				() =>
					ctx.sidebarRightTabs.register({
						id: TAB_ID,
						kind: TAB_KIND,
						// 一个 kind 多个实例：拆分侧边栏后每个 pane 可以盯一台不同的仪器
						multiple: true,
						// extension = 普通插件带（builtin 是 DSH 自带类型用的）
						priority: 'extension',
						title: () => '仪器中控',
						guide: [
							{
								id: 'open',
								order: 40,
								title: () => '打开仪器中控',
								description: () => '仪器面板与占用状态；操作会同步给 agent'
							}
						]
					}),
				'instrument-console: tab type'
			);

			ctx.effect(
				() =>
					ctx.slots.inject('sidebar.right.pane.tab', () =>
						ctx.slots.register(
							{
								name: 'sidebar.right.pane.tab',
								key: TAB_ID,
								locale: 'instrumentConsole',
								inject: (sessionId) => ({ sessionId })
							},
							ConsoleBody
						)
					),
				'instrument-console: tab body'
			);

			ctx.effect(
				() =>
					ctx.slots.inject('sidebar.right.pane.tab.title', () =>
						ctx.slots.register(
							{
								name: 'sidebar.right.pane.tab.title',
								key: TAB_ID,
								locale: 'instrumentConsole'
							},
							ConsoleTitle
						)
					),
				'instrument-console: tab title'
			);

			// 关 tab 时不需要清理服务端资源（中控是共享的常驻服务，不是 per-tab 进程）
			ctx.effect(
				() =>
					ctx.sidebarRight.registerCloseHandler(TAB_KIND, () => {
						/* 中控常驻；关 tab 不停止服务 */
					}),
				'instrument-console: close handler'
			);
		}

		exports.apply = apply;
		exports.inject = inject;
		exports.TAB_ID = TAB_ID;
		exports.TAB_KIND = TAB_KIND;
		return module.exports;
	}
});
