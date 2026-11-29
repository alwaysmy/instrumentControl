/** 真实浏览器 UI 验收：工作集、占用显示与基础布局；不读写仪器。
 * 运行：$env:PLAYWRIGHT_CORE='C:\...\playwright-core'; node .../verify_console_browser.mjs
 */
import { createRequire } from 'node:module';
import { mkdir } from 'node:fs/promises';
import { resolve } from 'node:path';
const require = createRequire(import.meta.url);
const { chromium } = require(process.env.PLAYWRIGHT_CORE || 'playwright-core');
const root = resolve(import.meta.dirname, '..', '..');
const outDir = resolve(root, 'TEST_DATA', 'console');
await mkdir(outDir, { recursive: true });
const stamp = new Date().toISOString().replace(/[-:]/g, '').replace(/\..+/, '').replace('T', '_');
const base = process.env.INSTRUMENT_CONSOLE_URL || 'http://127.0.0.1:8766';
const actor = `browser-human:${stamp}`;
const agent = `browser-agent:${stamp}`;
const browser = await chromium.launch({
  executablePath: process.env.EDGE_PATH || 'C:\\Program Files (x86)\\Microsoft\\Edge\\Application\\msedge.exe',
  headless: true,
});
const page = await browser.newPage({ viewport: { width: 1440, height: 960 } });
const errors = [];
page.on('pageerror', error => errors.push(String(error)));
page.on('console', message => {
  if (message.type() === 'error' && !message.text().startsWith('Failed to load resource:')) {
    errors.push(message.text());
  }
});
page.on('response', response => {
  if (response.status() >= 400 && !response.url().endsWith('/favicon.ico')) {
    errors.push(`HTTP ${response.status()} ${response.url()}`);
  }
});
let leaseId = null;
function check(condition, message) { if (!condition) throw new Error(message); }
try {
  await page.goto(`${base}/ui/?actor=${encodeURIComponent(actor)}`, { waitUntil: 'domcontentloaded' });
  await page.locator('.rail__add').waitFor();
  check(await page.locator('.rail__entry').count() === 0, '新工作集应为空');
  await page.locator('.rail__add').selectOption('psu');
  await page.locator('.pane[data-instrument="psu"]').waitFor();
  check(await page.locator('.rail__entry').count() === 1, '加入后应只有一台仪器');
  check(await page.locator('.card__title').allTextContents().then(x => x.join('|')).then(x => x.includes('CH1') && x.includes('CH2') && x.includes('CH3')), '三路卡片缺失');
  check(!(await page.locator('body').innerText()).includes('多个 agent 之间的占用语义'), '耦合说明不应常驻占用 UI');
  await page.screenshot({ path: resolve(outDir, `ui_workspace_${stamp}.png`), fullPage: true });

  const prepared = await page.evaluate(async ({ base, agent }) => {
    const response = await fetch(`${base}/api/legacy/prepare`, {
      method: 'POST', headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ kind: 'psu', tool: 'psu_output', args: { ch: 1, on: true }, risk: 'output', actor: { id: agent } }),
    });
    return await response.json();
  }, { base, agent });
  check(prepared.ok, `占用申请失败：${JSON.stringify(prepared)}`);
  leaseId = prepared.lease_ids[0];
  await page.locator('.pane__occupancy').waitFor();
  check((await page.locator('.pane__occupancy').innerText()).includes('CH1'), '占用应定位到 CH1');
  check((await page.locator('.rail__share').innerText()).includes('1'), 'rail 未显示占用计数');
  await page.screenshot({ path: resolve(outDir, `ui_occupied_${stamp}.png`), fullPage: true });
  check(errors.length === 0, `浏览器错误：${errors.join('\n')}`);
  console.log(JSON.stringify({ ok: true, screenshots: [`TEST_DATA/console/ui_workspace_${stamp}.png`, `TEST_DATA/console/ui_occupied_${stamp}.png`] }));
} finally {
  if (leaseId) {
    await page.evaluate(async ({ base, agent, leaseId }) => {
      await fetch(`${base}/api/leases/release`, { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ actor: { id: agent }, lease_id: leaseId }) });
    }, { base, agent, leaseId }).catch(() => {});
  }
  await page.evaluate(async ({ base, actor }) => {
    await fetch(`${base}/api/use`, { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ actor: { id: actor }, instrument: 'psu', action: 'unwatch' }) });
  }, { base, actor }).catch(() => {});
  await browser.close();
}
