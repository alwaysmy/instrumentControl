/**
 * Optional per-Agent instrument MCP clients.
 *
 * DSH's legacy global stdio entry cannot infer the GUI session id. When
 * explicitly enabled, every newly created Agent gets its own Streamable HTTP
 * client to the same MCP singleton, with its session id fixed in the headers.
 * The client and all of its tools are owned by that Agent's scope.
 */

const ENABLE_ENV = 'INSTRUMENT_CONSOLE_DSH_AGENT_MCP';
const URL_ENV = 'INSTRUMENT_CONSOLE_DSH_AGENT_MCP_URL';
const DEFAULT_MCP_URL = 'http://127.0.0.1:8765/mcp';
const MCP_CLIENT_PACKAGE = '@deepseek-ai/dsh-mcp-client';
const SERVER_NAME = 'instrument';
const HEADER_NAME = 'x-dsh-session-id';
const STARTUP_TIMEOUT_MS = 5000;

/** Build the exact official dsh-mcp-client configuration for one Agent. */
function createAgentMcpConfig(sessionId, { url = DEFAULT_MCP_URL } = {}) {
	if (typeof sessionId !== 'string' || sessionId.length === 0) {
		throw new TypeError('agent.session.id must be a non-empty string');
	}
	const parsed = new URL(url);
	if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
		throw new TypeError('instrument MCP URL must use HTTP(S)');
	}
	return {
		serverName: SERVER_NAME,
		transport: 'streamable-http',
		url,
		headers: { [HEADER_NAME]: sessionId },
		startupTimeoutMs: STARTUP_TIMEOUT_MS,
		// A dead singleton must not reject Agent creation. The supervisor keeps
		// its normal reconnect policy; inherited headerless tools stay denied.
		failOnStartupError: false
	};
}

/** Resolve the shipped package through DSH's Loader, not the linked repo. */
async function loadOfficialMcpClient(loader) {
	if (loader && typeof loader.import === 'function') {
		return await loader.import(MCP_CLIENT_PACKAGE);
	}
	// Useful for tests and non-Loader hosts that install the peer explicitly.
	return await import(MCP_CLIENT_PACKAGE);
}

/**
 * Hide inherited instrument tools before mounting the Agent-owned client.
 * Own-scope registrations are exempt from this restriction, so the same public
 * names come back with the session-aware HTTP implementation. If mounting or
 * connecting fails, the legacy implementation cannot silently take the call.
 */
function denyInheritedInstrumentTools(agent) {
	const tools = agent?.ctx?.tools;
	if (typeof tools?.definitions !== 'function' || typeof tools?.restrict !== 'function') {
		throw new Error('Agent-scoped tools.definitions/restrict API is unavailable; refusing a headerless fallback');
	}
	const prefix = `mcp__${SERVER_NAME}__`;
	const names = tools.definitions(agent)
		.map((definition) => definition?.name)
		.filter((name) => typeof name === 'string' && name.startsWith(prefix));
	if (names.length === 0) return undefined;
	return tools.restrict({ deny: [...new Set(names)] });
}

/**
 * Install the opt-in adapter without making it a hard dependency of the console.
 * Dependency injection options are intentionally small and used by mock tests.
 */
function installAgentMcpIdentity(ctx, options = {}) {
	const env = options.env ?? process.env;
	const enabled = env[ENABLE_ENV] === '1';
	const url = options.url ?? env[URL_ENV] ?? DEFAULT_MCP_URL;
	const logger = options.logger ?? ctx.logger;
	// Capture optional services during apply: event callbacks are outside the
	// plugin's injection scope in DSH.
	const loader = options.loader ?? ctx.get?.('loader');
	const agentRegistry = options.agentRegistry ?? ctx.get?.('agents');
	const loadMcpClient = options.loadMcpClient ?? (() => loadOfficialMcpClient(loader));
	const records = new Map();
	const ownedFibers = new Map();
	const inheritedRestrictions = new Map();
	const seen = new WeakSet();
	const disposedAgents = new WeakSet();
	let listening = false;
	let disposed = false;
	let lastWarning = null;

	function warn(message) {
		lastWarning = message;
		logger?.warn?.(`[instrument-console] ${message}`);
	}

	function status() {
		const agents = { mounting: 0, mounted: 0, failed: 0 };
		for (const record of records.values()) agents[record.state] += 1;
		return {
			enabled,
			state: !enabled
				? 'disabled'
				: !listening
					? 'unavailable'
					: agents.failed > 0 || lastWarning
						? 'degraded'
						: agents.mounting > 0 ? 'starting' : 'listening',
			serverName: SERVER_NAME,
			transport: 'streamable-http',
			url,
			header: HEADER_NAME,
			agents,
			...(lastWarning ? { warning: lastWarning } : {})
		};
	}

	if (!enabled) return { status };
	if (typeof ctx?.on !== 'function') {
		warn('DSH agent/created API is unavailable; per-Agent instrument MCP is disabled');
		return { status };
	}

	async function mount(agent) {
		if (disposed) return;
		if ((typeof agent !== 'object' && typeof agent !== 'function') || agent === null) {
			warn('agent/created did not supply an Agent; per-Agent instrument MCP was skipped');
			return;
		}
		if (seen.has(agent) || disposedAgents.has(agent)) return;
		seen.add(agent);
		const sessionId = agent.session?.id;
		try {
			const config = createAgentMcpConfig(sessionId, { url });
			const liftRestriction = denyInheritedInstrumentTools(agent);
			if (typeof liftRestriction === 'function') inheritedRestrictions.set(agent, liftRestriction);
			const mcpClient = await loadMcpClient();
			if (disposed || disposedAgents.has(agent)) return;
			if (typeof agent.ctx?.plugin !== 'function') {
				throw new Error('agent.ctx.plugin API is unavailable');
			}
			records.set(agent, { sessionId, state: 'mounting' });
			const fiber = await agent.ctx.plugin(mcpClient, config);
			if (disposed || disposedAgents.has(agent)) {
				await fiber?.dispose?.();
				return;
			}
			ownedFibers.set(agent, fiber);
			records.set(agent, { sessionId, state: 'mounted' });
		} catch (error) {
			if (disposedAgents.has(agent) || disposed) return;
			records.set(agent, { sessionId: sessionId || '(missing)', state: 'failed' });
			warn(`per-Agent instrument MCP failed for session ${sessionId || '(missing)'}: ${String(error?.message ?? error)}; the instrument console remains available`);
		}
	}

	ctx.on('agent/created', ({ agent }) => mount(agent));
	ctx.on('agent/disposed', ({ agent }) => {
		if ((typeof agent !== 'object' && typeof agent !== 'function') || agent === null) return;
		disposedAgents.add(agent);
		records.delete(agent);
		ownedFibers.delete(agent);
		inheritedRestrictions.delete(agent);
	});
	listening = true;

	// Agent scope normally owns teardown. Keep a second owner as well so plugin
	// HMR/unload cannot leave old clients behind to conflict with replacements.
	ctx.effect(() => async () => {
		disposed = true;
		for (const lift of inheritedRestrictions.values()) {
			try {
				lift();
			} catch (error) {
				logger?.warn?.(`[instrument-console] inherited-tool cleanup failed: ${String(error)}`);
			}
		}
		inheritedRestrictions.clear();
		const fibers = [...ownedFibers.values()];
		ownedFibers.clear();
		const results = await Promise.allSettled(fibers.map((fiber) => fiber?.dispose?.()));
		for (const result of results) {
			if (result.status === 'rejected') {
				logger?.warn?.(`[instrument-console] per-Agent MCP cleanup failed: ${String(result.reason)}`);
			}
		}
	}, 'instrument-console: per-agent MCP clients');

	// Normal startup has no live Agents yet. This also covers plugin HMR, where
	// the old adapter's cleanup has just removed its Agent-scoped registrations.
	if (typeof agentRegistry?.list === 'function') {
		try {
			for (const agent of agentRegistry.list()) void mount(agent);
		} catch (error) {
			warn(`could not enumerate live Agents for instrument MCP: ${String(error?.message ?? error)}`);
		}
	}

	return { status };
}

export {
	createAgentMcpConfig,
	denyInheritedInstrumentTools,
	installAgentMcpIdentity,
	DEFAULT_MCP_URL,
	ENABLE_ENV,
	HEADER_NAME,
	SERVER_NAME,
	URL_ENV
};
