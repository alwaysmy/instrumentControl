/**
 * 主题视觉留痕：深色 / 浅色各截一张，供人工核对"层次和对比度真的到手了"。
 *
 * 为什么单独一个脚本：`verify_console_contrast.py` 只算 token 的数学关系，算不出
 * "卡片到底看不看得出是卡片"。配色改动的验收必须是**看图**，所以这里把两种
 * `prefers-color-scheme` 都渲染出来。
 *
 * 运行：
 *     $env:PLAYWRIGHT_CORE='C:\...\node_modules\playwright-core'
 *     node TEST_SCRIPTS/instrument_console/screenshot_console_theme.mjs [--base URL] [--instrument sds]
 */
import { createRequire } from 'node:module';
import { mkdirSync } from 'node:fs';
import { resolve } from 'node:path';

// playwright-core 是 CJS 包，本文件是 ESM（要用顶层 await）→ 走 createRequire 加载，
// 不要混用 `require` 与顶层 await（Node 会因"模块格式不明确"直接拒绝执行）。
const require = createRequire(import.meta.url);
const { chromium } = require(process.env.PLAYWRIGHT_CORE || 'playwright-core');

const argv = process.argv.slice(2);
function arg(name, fallback) {
  const i = argv.indexOf(`--${name}`);
  return i >= 0 && argv[i + 1] ? argv[i + 1] : fallback;
}

const BASE = arg('base', 'http://127.0.0.1:8766');
const INSTRUMENT = arg('instrument', 'sds');
const ACTOR = 'human:panel';
const OUT_DIR = resolve(import.meta.dirname, '..', '..', 'TEST_DATA', 'console');
const stamp = new Date().toISOString().replace(/[-:]/g, '').replace(/\..+/, '').replace('T', '_');

/** 让工作集里至少有一台仪器，否则截图只有空态。 */
async function ensureWatched() {
  const response = await fetch(`${BASE}/api/use`, {
    method: 'POST',
    headers: { 'content-type': 'application/json', 'X-Instrument-Source': 'human' },
    body: JSON.stringify({ actor: ACTOR, instrument: INSTRUMENT, action: 'watch' }),
  });
  if (!response.ok) throw new Error(`watch ${INSTRUMENT} 失败：HTTP ${response.status}`);
}

const browser = await chromium.launch({
  executablePath: process.env.PLAYWRIGHT_CHROMIUM || undefined,
});
mkdirSync(OUT_DIR, { recursive: true });
const shots = [];

try {
  await ensureWatched();
  for (const scheme of ['dark', 'light']) {
    const page = await browser.newPage({ viewport: { width: 1280, height: 900 }, colorScheme: scheme });
    await page.goto(`${BASE}/ui/`, { waitUntil: 'domcontentloaded' });
    // 面板是异步建的：等卡片出来再截，否则截到空态
    await page.waitForSelector('.card', { timeout: 15000 });
    await page.waitForTimeout(600);
    const file = resolve(OUT_DIR, `ui_theme_${scheme}_${stamp}.png`);
    await page.screenshot({ path: file, fullPage: true });
    shots.push({ scheme, file });
    await page.close();
  }
  console.log(JSON.stringify({ ok: true, shots }, null, 2));
} finally {
  await browser.close();
}
