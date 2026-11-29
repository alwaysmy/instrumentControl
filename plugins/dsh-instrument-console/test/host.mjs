// Standalone check of the host half: mock the two injected services, run apply(),
// and assert what it registers plus how the proxy behaves against a **real**
// HTTP server standing in for the console.
//
// Deliberately no DSH runtime and no child processes: this test must pass on any
// machine, in CI, with no instrument console installed.
import { createServer } from 'node:http'

const results = []
const check = (label, ok, detail = '') => {
	results.push({ label, ok, detail })
	console.log(`${ok ? 'PASS' : 'FAIL'}  ${label}${detail ? `  — ${detail}` : ''}`)
}

// --- a stand-in console -------------------------------------------------------
// Serves just enough of the real contract: /api/health, /api/context, and an
// echo route that proves method + body + query survive the hop.
const seen = []
let contextText = ''
const consoleServer = createServer((req, res) => {
	const url = new URL(req.url, 'http://127.0.0.1')
	seen.push({ method: req.method, path: url.pathname, search: url.search, origin: req.headers.origin })
	const chunks = []
	req.on('data', (chunk) => chunks.push(chunk))
	req.on('end', () => {
		const body = Buffer.concat(chunks).toString('utf8')
		if (url.pathname === '/api/health') {
			res.writeHead(200, { 'content-type': 'application/json' })
			res.end(JSON.stringify({ ok: true, service: 'instrument-console', mode: 'service', instruments: 1, pid: 4242 }))
			return
		}
		if (url.pathname === '/api/context') {
			res.writeHead(200, { 'content-type': 'application/json' })
			res.end(JSON.stringify({ ok: true, text: contextText }))
			return
		}
		if (url.pathname === '/ui/index.html') {
			res.writeHead(200, { 'content-type': 'text/html; charset=utf-8' })
			res.end('<!doctype html><title>console</title>')
			return
		}
		res.writeHead(200, { 'content-type': 'application/json' })
		res.end(JSON.stringify({ ok: true, echo: { method: req.method, path: url.pathname, search: url.search, body } }))
	})
})
await new Promise((resolve) => consoleServer.listen(0, '127.0.0.1', resolve))
const consolePort = consoleServer.address().port
process.env.INSTRUMENT_CONSOLE_URL = `http://127.0.0.1:${consolePort}`
// 生产值是 5s；测试里缩短，否则每条"改动能否到达提示词"的断言都要等 5 秒。
process.env.INSTRUMENT_CONSOLE_REFRESH_MS = '120'
// This suite asserts the adapter's default; dedicated tests cover the opt-in path.
delete process.env.INSTRUMENT_CONSOLE_DSH_AGENT_MCP

// Resolved relative to this file, so the test travels with the plugin.
const pluginUrl = new URL('../lib/index.js', import.meta.url).href
const mod = await import(pluginUrl)

// --- a mock plugin context ----------------------------------------------------
const routes = []
let section = null
const effects = []

const ctx = {
	effect(factory, label) {
		effects.push(label)
		const disposer = factory()
		return typeof disposer === 'function' ? disposer : () => {}
	},
	webServer: {
		register(spec) {
			routes.push(spec)
			return () => {}
		}
	},
	systemPrompt: {
		section(spec) {
			section = spec
			return () => {}
		}
	},
	logger: { warn() {} }
}

/** Wait until `predicate()` is true (the context poller runs on a timer). */
async function eventually(predicate, timeoutMs = 4000) {
	const deadline = Date.now() + timeoutMs
	while (Date.now() < deadline) {
		if (predicate()) return true
		await new Promise((resolve) => setTimeout(resolve, 50))
	}
	return false
}

// --- apply -------------------------------------------------------------------
mod.apply(ctx)

check('exports apply/inject/name',
	typeof mod.apply === 'function' && Array.isArray(mod.inject) && mod.name === 'instrument-console',
	`name=${mod.name} inject=${JSON.stringify(mod.inject)}`)

check('inject list matches the bundle patch expectations',
	JSON.stringify(mod.inject) === JSON.stringify(['webServer', 'systemPrompt']),
	JSON.stringify(mod.inject))

const proxyRoute = routes.find((route) => route.kind === 'prefix')
check('registers a prefix proxy route at /instrument-console',
	proxyRoute !== undefined && proxyRoute.path === '/instrument-console',
	proxyRoute ? `kind=${proxyRoute.kind} path=${proxyRoute.path}` : 'no prefix route')

check('prefix route uses the Fetch-style resource form (not the Node handler)',
	typeof proxyRoute?.resource === 'function' && proxyRoute?.handler === undefined,
	`resource=${typeof proxyRoute?.resource} handler=${typeof proxyRoute?.handler}`)

const startRoute = routes.find((route) => route.kind === 'exact')
check('registers the exact /instrument-console/start route',
	startRoute !== undefined && startRoute.path === '/instrument-console/start',
	startRoute ? `path=${startRoute.path}` : 'no exact route')

check('registers a system-prompt section',
	section !== null && section.name === 'instrument-console' && typeof section.order === 'number',
	section ? `name=${section.name} order=${section.order}` : 'no section')

check('section text is a provider (evaluated per assembly)',
	typeof section?.text === 'function',
	`typeof text = ${typeof section?.text}`)

// --- section is empty while the human has not touched anything ---------------
await eventually(() => seen.some((entry) => entry.path === '/api/context'))
check('context poller hits /api/context on startup',
	seen.some((entry) => entry.path === '/api/context'),
	JSON.stringify(seen.map((entry) => entry.path)))

check('section contributes nothing while there are no human changes',
	section.text() === '',
	JSON.stringify(section.text()))

// --- section renders human changes once the console reports them --------------
contextText = '- 电源 psu：CH1 输出 开 → 关'
await eventually(() => section.text() !== '')
check('section carries the human-change text',
	section.text().includes('CH1 输出 开 → 关') && section.text().includes('人类'),
	JSON.stringify(section.text().slice(0, 120)))

// --- proxy: health is answered locally (no console round-trip needed) --------
const health = await proxyRoute.resource(new Request('http://dsh.local/instrument-console/health'))
const healthJson = await health.json()
check('proxy answers /health locally with the cached console state',
	health.status === 200 && healthJson.ok === true && healthJson.console?.ok === true,
	JSON.stringify(healthJson))

check('health exposes the safe default of the per-Agent MCP adapter',
	healthJson.dshAgentMcp?.enabled === false && healthJson.dshAgentMcp?.state === 'disabled' &&
		healthJson.dshAgentMcp?.header === 'x-dsh-session-id' &&
		healthJson.dshAgentMcp?.url === 'http://127.0.0.1:8765/mcp',
	JSON.stringify(healthJson.dshAgentMcp))

// --- proxy: GET passthrough with query --------------------------------------
const before = seen.length
const getResponse = await proxyRoute.resource(
	new Request('http://dsh.local/instrument-console/api/events?limit=7&since_seq=3'))
const getJson = await getResponse.json()
check('proxy forwards GET path + query to the console',
	getJson.echo?.path === '/api/events' && getJson.echo?.search === '?limit=7&since_seq=3',
	JSON.stringify(getJson.echo))
check('proxy strips Origin so the console CSRF gate admits the hop',
	seen[before]?.origin === undefined,
	`origin=${seen[before]?.origin}`)
check('proxy forces no-store on the response',
	getResponse.headers.get('cache-control') === 'no-store',
	`cache-control=${getResponse.headers.get('cache-control')}`)

// --- proxy: POST body passthrough ------------------------------------------
const postResponse = await proxyRoute.resource(
	new Request('http://dsh.local/instrument-console/api/instruments/psu/field', {
		method: 'POST',
		headers: { 'content-type': 'application/json' },
		body: JSON.stringify({ field: 'ch1.voltage_v', value: 5 })
	}))
const postJson = await postResponse.json()
check('proxy forwards POST body verbatim',
	postJson.echo?.method === 'POST' && JSON.parse(postJson.echo?.body ?? '{}').value === 5,
	JSON.stringify(postJson.echo))

// --- proxy: UI assets are served through the same prefix --------------------
const uiResponse = await proxyRoute.resource(
	new Request('http://dsh.local/instrument-console/ui/index.html'))
check('proxy serves the console UI under the same origin',
	uiResponse.status === 200 && (await uiResponse.text()).includes('console'),
	`status=${uiResponse.status} type=${uiResponse.headers.get('content-type')}`)

// --- proxy: console down degrades to a structured 503 ----------------------
process.env.INSTRUMENT_CONSOLE_URL = 'http://127.0.0.1:1'
const downResponse = await proxyRoute.resource(
	new Request('http://dsh.local/instrument-console/api/describe'))
const downJson = await downResponse.json()
check('console down → 503 with error_type + executable hint',
	downResponse.status === 503 && downJson.error_type === 'not_reachable' &&
		String(downJson.hint).includes('run_console.ps1'),
	JSON.stringify(downJson))

// --- effect labels ---------------------------------------------------------
check('every registration is effect-scoped (disposable)',
	effects.length >= 3 && effects.every((label) => typeof label === 'string'),
	effects.join(' | '))

consoleServer.close()
const failed = results.filter((result) => !result.ok)
console.log(`\n${results.length - failed.length}/${results.length} checks passed`)
process.exit(failed.length === 0 ? 0 : 1)
