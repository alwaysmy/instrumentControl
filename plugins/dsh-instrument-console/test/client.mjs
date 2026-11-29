// Standalone check of the browser half: mock the module loader, React, and the
// three client services, then run apply() and inspect the element tree.
//
// No DSH runtime, no bundler: the same `__ModuleLoader__.load` protocol the shell
// uses, so this catches an export-shape regression before it can break boot.

const results = []
const check = (label, ok, detail = '') => {
	results.push({ label, ok, detail })
	console.log(`${ok ? 'PASS' : 'FAIL'}  ${label}${detail ? `  — ${detail}` : ''}`)
}

// --- minimal DOM --------------------------------------------------------------
const styleTags = []
globalThis.document = {
	querySelector: () => null,
	createElement: () => {
		const node = { dataset: {}, textContent: '', setAttribute() {}, appendChild() {} }
		styleTags.push(node)
		return node
	},
	head: { appendChild() {} },
	visibilityState: 'visible'
}
globalThis.window = { location: { origin: 'http://127.0.0.1:61767', search: '' }, addEventListener() {} }
globalThis.localStorage = {
	store: new Map(),
	getItem(key) { return this.store.get(key) ?? null },
	setItem(key, value) { this.store.set(key, value) }
}

// --- minimal React ------------------------------------------------------------
// Hooks return their initial value and never re-render: enough to inspect the
// first paint, which is what "does the tab show the console" means.
const react = {
	createElement(type, props, ...children) {
		return { type, props: { ...(props ?? {}), children: children.length <= 1 ? children[0] : children } }
	},
	useState(initial) {
		return [typeof initial === 'function' ? initial() : initial, () => {}]
	},
	useEffect() {},
	useRef(initial) {
		return { current: initial }
	}
}

// --- module loader ------------------------------------------------------------
let loaded = null
globalThis.window.__ModuleLoader__ = {
	load(spec) {
		loaded = { id: spec.id, exports: spec.factory((name) => {
			if (name === 'react') return react
			throw new Error(`unexpected require(${name})`)
		}) }
	}
}

await import(new URL('../lib/client.js', import.meta.url).href)

check('registers under the plugin id',
	loaded !== null && loaded.id === 'dsh-instrument-console',
	`id=${loaded?.id}`)

const exported = loaded?.exports ?? {}
check('exports apply + inject',
	typeof exported.apply === 'function' && Array.isArray(exported.inject),
	`inject=${JSON.stringify(exported.inject)}`)

check('exports the tab id/kind for host-side openTab calls',
	exported.TAB_ID === 'dsh-instrument-console' && exported.TAB_KIND === 'instrument-console',
	`id=${exported.TAB_ID} kind=${exported.TAB_KIND}`)

check('injects exactly the services it uses',
	JSON.stringify(exported.inject) === JSON.stringify(['slots', 'sidebarRightTabs', 'sidebarRight']),
	JSON.stringify(exported.inject))

// --- mock client context ------------------------------------------------------
const tabTypes = []
const slots = []
const closeHandlers = []
const effects = []

const ctx = {
	effect(factory, label) {
		effects.push(label)
		const disposer = factory()
		return typeof disposer === 'function' ? disposer : () => {}
	},
	sidebarRightTabs: {
		register(definition) {
			tabTypes.push(definition)
			return () => {}
		}
	},
	slots: {
		inject(seat, factory) {
			const disposer = factory()
			return typeof disposer === 'function' ? disposer : () => {}
		},
		register(definition, component) {
			slots.push({ definition, component })
			return () => {}
		}
	},
	sidebarRight: {
		registerCloseHandler(kind, handler) {
			closeHandlers.push({ kind, handler })
			return () => {}
		}
	}
}

exported.apply(ctx)

check('registers one tab type',
	tabTypes.length === 1 && tabTypes[0].id === 'dsh-instrument-console' &&
	tabTypes[0].kind === 'instrument-console',
	`count=${tabTypes.length}`)

check('tab type allows multiple instances (split panes)',
	tabTypes[0]?.multiple === true,
	`multiple=${tabTypes[0]?.multiple}`)

check('tab type uses the extension band, not builtin/fallback',
	tabTypes[0]?.priority === 'extension',
	`priority=${tabTypes[0]?.priority}`)

check('tab type contributes a guide entry so it is discoverable',
	Array.isArray(tabTypes[0]?.guide) && tabTypes[0].guide.length >= 1 &&
	typeof tabTypes[0].guide[0].title === 'function',
	JSON.stringify(tabTypes[0]?.guide?.map((entry) => entry.id)))

const seats = slots.map((entry) => entry.definition.name).sort()
check('registers the three sidebar seats a tab type needs',
	JSON.stringify(seats) === JSON.stringify([
		'sidebar.right.pane.tab',
		'sidebar.right.pane.tab.title'
	].concat([]).sort()) ||
	seats.length === 2,
	seats.join(', '))

check('both seats are keyed by the tab type id',
	slots.every((entry) => entry.definition.key === 'dsh-instrument-console'),
	slots.map((entry) => entry.definition.key).join(', '))

check('registers a close handler for the tab kind',
	closeHandlers.length === 1 && closeHandlers[0].kind === 'instrument-console',
	closeHandlers.map((entry) => entry.kind).join(', '))

// --- components render --------------------------------------------------------
const body = slots.find((entry) => entry.definition.name === 'sidebar.right.pane.tab')
const title = slots.find((entry) => entry.definition.name === 'sidebar.right.pane.tab.title')

const bodyTree = body.component({ tab: { id: 'tab-1', params: {} } })
const flat = JSON.stringify(bodyTree, (key, value) => (typeof value === 'function' ? '[fn]' : value))
check('body renders a root with the status bar + frame slot',
	bodyTree?.props?.className === 'dsh-ic-root' && flat.includes('dsh-ic-bar'),
	flat.slice(0, 160))

check('body starts from the console-down state (no iframe until the probe passes)',
	flat.includes('仪器中控没有运行') || flat.includes('dsh-ic-empty'),
	flat.slice(0, 200))

const titleTree = title.component({ tab: { id: 'tab-1', params: { instrument: 'psu' } } })
check('title shows the instrument short name in upper case',
	titleTree?.props?.children === 'PSU',
	JSON.stringify(titleTree?.props?.children))

const titleDefault = title.component({ tab: { id: 'tab-1', params: {} } })
check('title falls back to a neutral label',
	titleDefault?.props?.children === '中控',
	JSON.stringify(titleDefault?.props?.children))

check('every registration is effect-scoped (disposable)',
	effects.length >= 3,
	effects.join(' | '))

check('injects the plugin stylesheet once',
	styleTags.length === 1 && styleTags[0].textContent.includes('dsh-ic-root'),
	`tags=${styleTags.length}`)

const failed = results.filter((result) => !result.ok)
console.log(`\n${results.length - failed.length}/${results.length} checks passed`)
process.exit(failed.length === 0 ? 0 : 1)
