// Offline contract tests for the optional per-Agent MCP identity adapter.
// No DSH process, MCP connection, or instrument is used.
import test from 'node:test';
import assert from 'node:assert/strict';
import {
	createAgentMcpConfig,
	denyInheritedInstrumentTools,
	installAgentMcpIdentity,
	DEFAULT_MCP_URL,
	ENABLE_ENV,
	URL_ENV
} from '../lib/agent-identity.js';

function mockHost({ enabled = '1', loadMcpClient = async () => ({ mock: true }), agentRegistry } = {}) {
	const listeners = new Map();
	const cleanups = [];
	const warnings = [];
	const ctx = {
		logger: { warn: (message) => warnings.push(String(message)) },
		on(name, listener) { listeners.set(name, listener); },
		effect(factory) {
			const cleanup = factory();
			if (typeof cleanup === 'function') cleanups.push(cleanup);
		},
		get() { return undefined; }
	};
	const adapter = installAgentMcpIdentity(ctx, {
		env: { [ENABLE_ENV]: enabled },
		loadMcpClient,
		agentRegistry
	});
	return { adapter, listeners, cleanups, warnings };
}

function mockAgent(sessionId, { plugin, tools = true } = {}) {
	const mounts = [];
	const restrictions = [];
	let disposals = 0;
	let restrictionLifts = 0;
	const agent = {
		id: sessionId,
		session: { id: sessionId },
		ctx: {
			...(plugin === null ? {} : {
				plugin: plugin ?? (async (_mcpClient, config) => {
					mounts.push(config);
					return { dispose: async () => { disposals += 1; } };
				})
			}),
			...(tools ? {
				tools: {
					definitions: () => [
						{ name: 'mcp__instrument__instr_call' },
						{ name: 'mcp__other__search' }
					],
					restrict: (filter) => {
						restrictions.push(filter);
						return () => { restrictionLifts += 1; };
					}
				}
			} : {})
		}
	};
	return {
		agent,
		mounts,
		restrictions,
		get disposals() { return disposals; },
		get restrictionLifts() { return restrictionLifts; }
	};
}

test('configuration uses the shared HTTP singleton and exact session header', () => {
	assert.deepEqual(createAgentMcpConfig('session-A'), {
		serverName: 'instrument',
		transport: 'streamable-http',
		url: DEFAULT_MCP_URL,
		headers: { 'x-dsh-session-id': 'session-A' },
		startupTimeoutMs: 5000,
		failOnStartupError: false
	});
	assert.equal(
		createAgentMcpConfig('session-B', { url: 'http://localhost:9000/custom' }).url,
		'http://localhost:9000/custom'
	);
	assert.throws(() => createAgentMcpConfig(''), /agent\.session\.id/);
	assert.throws(() => createAgentMcpConfig('session-A', { url: 'file:///tmp/mcp' }), /HTTP/);
});

test('default is disabled and does not register listeners or load MCP', () => {
	let loads = 0;
	const listeners = new Map();
	const adapter = installAgentMcpIdentity({
		on(name, listener) { listeners.set(name, listener); },
		logger: { warn() {} }
	}, {
		env: {},
		loadMcpClient: async () => { loads += 1; }
	});
	assert.equal(adapter.status().enabled, false);
	assert.equal(adapter.status().state, 'disabled');
	assert.equal(listeners.size, 0);
	assert.equal(loads, 0);
});

test('each Agent gets its own session header and only inherited instrument tools are denied', async () => {
	const host = mockHost();
	const first = mockAgent('session-A');
	first.agent.id = 'agent-id-must-not-be-used';
	const second = mockAgent('session-B');
	await host.listeners.get('agent/created')({ agent: first.agent });
	await host.listeners.get('agent/created')({ agent: second.agent });
	assert.deepEqual(first.mounts.map((config) => config.headers), [
		{ 'x-dsh-session-id': 'session-A' }
	]);
	assert.deepEqual(second.mounts.map((config) => config.headers), [
		{ 'x-dsh-session-id': 'session-B' }
	]);
	assert.deepEqual(first.restrictions, [{ deny: ['mcp__instrument__instr_call'] }]);
	assert.deepEqual(second.restrictions, [{ deny: ['mcp__instrument__instr_call'] }]);
	assert.equal(first.mounts[0].url, DEFAULT_MCP_URL);
	assert.equal(second.mounts[0].url, DEFAULT_MCP_URL);
	assert.equal(host.adapter.status().agents.mounted, 2);
});

test('duplicate agent/created delivery is idempotent even while mounting', async () => {
	const host = mockHost();
	const item = mockAgent('session-A');
	const created = host.listeners.get('agent/created');
	await Promise.all([created({ agent: item.agent }), created({ agent: item.agent })]);
	assert.equal(item.mounts.length, 1);
	assert.equal(item.restrictions.length, 1);
});

test('URL override is applied without replacing the shared transport', async () => {
	const listeners = new Map();
	const item = mockAgent('session-A');
	installAgentMcpIdentity({
		on(name, listener) { listeners.set(name, listener); },
		effect() {},
		logger: { warn() {} }
	}, {
		env: { [ENABLE_ENV]: '1', [URL_ENV]: 'http://127.0.0.1:9999/mcp' },
		loadMcpClient: async () => ({})
	});
	await listeners.get('agent/created')({ agent: item.agent });
	assert.equal(item.mounts[0].transport, 'streamable-http');
	assert.equal(item.mounts[0].url, 'http://127.0.0.1:9999/mcp');
	assert.equal(item.mounts[0].headers['x-dsh-session-id'], 'session-A');
});

test('loader failure warns, degrades status, and never falls back to headerless tools', async () => {
	const host = mockHost({
		loadMcpClient: async () => { throw new Error('package missing'); }
	});
	const item = mockAgent('session-A');
	await assert.doesNotReject(host.listeners.get('agent/created')({ agent: item.agent }));
	assert.equal(item.mounts.length, 0);
	assert.deepEqual(item.restrictions, [{ deny: ['mcp__instrument__instr_call'] }]);
	assert.match(host.warnings.at(-1), /package missing/);
	assert.match(host.warnings.at(-1), /console remains available/);
	assert.equal(host.adapter.status().state, 'degraded');
	assert.equal(host.adapter.status().agents.failed, 1);
});

test('missing agent.ctx.plugin is contained and reported', async () => {
	const host = mockHost();
	const item = mockAgent('session-A', { plugin: null });
	await assert.doesNotReject(host.listeners.get('agent/created')({ agent: item.agent }));
	assert.match(host.warnings.at(-1), /agent\.ctx\.plugin API is unavailable/);
	assert.equal(host.adapter.status().state, 'degraded');
});

test('missing tool restriction API fails closed without blocking the listener', async () => {
	const host = mockHost();
	const item = mockAgent('session-A', { tools: false });
	await assert.doesNotReject(host.listeners.get('agent/created')({ agent: item.agent }));
	assert.equal(item.mounts.length, 0);
	assert.match(host.warnings.at(-1), /refusing a headerless fallback/);
	assert.equal(host.adapter.status().state, 'degraded');
});

test('plugin cleanup disposes Agent-owned clients; agent disposal updates health', async () => {
	const host = mockHost();
	const item = mockAgent('session-A');
	await host.listeners.get('agent/created')({ agent: item.agent });
	host.listeners.get('agent/disposed')({ agent: item.agent });
	assert.equal(host.adapter.status().agents.mounted, 0);
	// Agent scope owns normal disposal; plugin cleanup only owns HMR survivors.
	assert.equal(item.disposals, 0);
	const other = mockAgent('session-B');
	await host.listeners.get('agent/created')({ agent: other.agent });
	await host.cleanups[0]();
	assert.equal(other.disposals, 1);
	assert.equal(other.restrictionLifts, 1);
});

test('existing Agents are covered after HMR and a later created event stays idempotent', async () => {
	const item = mockAgent('session-existing');
	const host = mockHost({ agentRegistry: { list: () => [item.agent] } });
	// The mocked loader and plugin contain only promise-microtask work.
	await new Promise((resolve) => setImmediate(resolve));
	assert.equal(item.mounts.length, 1);
	await host.listeners.get('agent/created')({ agent: item.agent });
	assert.equal(item.mounts.length, 1);
	assert.equal(item.mounts[0].headers['x-dsh-session-id'], 'session-existing');
});

test('pure restriction helper deduplicates names and returns its disposer', () => {
	const denied = [];
	const agent = {
		ctx: {
			tools: {
				definitions: () => [
					{ name: 'mcp__instrument__a' },
					{ name: 'mcp__instrument__a' },
					{ name: 'mcp__other__b' }
				],
				restrict: (filter) => {
					denied.push(filter);
					return () => {};
				}
			}
		}
	};
	const lift = denyInheritedInstrumentTools(agent);
	assert.equal(typeof lift, 'function');
	assert.deepEqual(denied, [{ deny: ['mcp__instrument__a'] }]);
});
