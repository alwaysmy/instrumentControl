/**
 * InstrumentHub VNC 屏幕控件的真实浏览器验收（宿主内置 widget type="screen"）。
 *
 * 只断言"新控件不破坏既有版面 + 自身状态机正确"：
 *   - 中卡出现"屏幕"按钮；
 *   - 大卡主区仍是波形（verify_hub_ui.mjs 的核心断言不变）；
 *   - 大卡侧栏出现屏幕控件（工具栏 + 画面区）；
 *   - VNC 不可达时显示"屏幕服务不可达"与重试按钮（不静默失败）；
 *   - "主区/侧栏"切换能把屏幕换到主区并记住，波形移入侧栏，再切回来。
 *
 * 运行（与 verify_hub_ui.mjs 相同的 playwright-core，但用系统 Chrome）：
 *   node TEST_SCRIPTS/instrument_hub/verify_hub_vnc_ui.mjs --base http://127.0.0.1:18841
 */
import { createRequire } from 'node:module';
import { mkdirSync } from 'node:fs';
import { resolve } from 'node:path';

const require = createRequire(import.meta.url);
const { chromium } = require(process.env.PLAYWRIGHT_CORE || 'playwright-core');

const argv = process.argv.slice(2);
const arg = (name, fallback) => {
  const i = argv.indexOf(`--${name}`);
  return i >= 0 && argv[i + 1] ? argv[i + 1] : fallback;
};
const BASE = arg('base', 'http://127.0.0.1:18841');
const OUT_DIR = resolve(import.meta.dirname, '..', '..', 'TEST_DATA', 'instrument_hub');
const CHROME = process.env.CHROME_PATH || 'C:/Program Files/Google/Chrome/Application/chrome.exe';
const stamp = new Date().toISOString().replace(/[-:]/g, '').replace(/\..+/, '').replace('T', '_');
mkdirSync(OUT_DIR, { recursive: true });

const failures = [];
function check(name, ok, detail = '') {
  console.log(`${ok ? 'PASS' : 'FAIL'} ${name}${detail ? ' — ' + detail : ''}`);
  if (!ok) failures.push(name);
}

async function setCardSize(page, size) {
  const card = page.locator('.card').first();
  const cls = (await card.getAttribute('class')) || '';
  if (cls.split(/\s+/).includes(size)) return;
  await card.locator('.size-trigger').click();
  await page.locator(`.size-popover li[data-size="${size}"]:not([disabled])`).click();
  await page.waitForSelector(`.card.${size}`, { timeout: 10000 });
  await page.waitForTimeout(300); // 等一次重绘落定
}

async function main() {
  const browser = await chromium.launch({ executablePath: CHROME, headless: true });
  const page = await browser.newPage({ viewport: { width: 1440, height: 1000 } });
  const pageErrors = [];
  page.on('pageerror', err => pageErrors.push(String(err)));
  try {
    await page.goto(`${BASE}/ui/`, { waitUntil: 'domcontentloaded' });
    await page.waitForSelector('.card', { timeout: 20000 });
    const card = page.locator('.card').first();

    // 1) 中卡：只放一个"屏幕"按钮，不占主区。
    //    卡片尺寸是持久化的，前一次跑测试可能留下 large，所以先显式切回 medium。
    await setCardSize(page, 'medium');
    const mediumBtn = page.locator('.card.medium .scope-aside button.vnc-open-btn');
    check('medium card exposes a screen button', await mediumBtn.count() === 1);
    if (await mediumBtn.count()) {
      check('medium screen button is labelled', (await mediumBtn.first().innerText()).includes('屏幕'));
    }

    // 2) 切到大卡。
    await setCardSize(page, 'large');
    await page.waitForSelector('.card.large', { timeout: 10000 });
    // 等屏幕会话元素挂上来（vnc.js 的 MutationObserver 是异步的）。
    await page.waitForSelector('.card.large .scope-aside .vnc-box', { timeout: 10000 });

    check('large card keeps waveform in the main zone',
      await page.locator('.card.large .scope-main .waveform-box').count() === 1);
    check('large card places the screen widget in the aside',
      await page.locator('.card.large .scope-aside .vnc-box').count() === 1);
    check('screen toolbar has play/pause + single frame + new tab',
      await page.locator('.card.large .vnc-play, .card.large [data-vnc-single], .card.large [data-vnc-open-tab]').count() === 3);

    // 3) 要么出画面（VNC 在线），要么给出可操作错误（VNC 不在线）——
    //    不能是"静默空框"。两种状态都算契约成立，分别断言。
    const outcome = await page.waitForFunction(() => {
      const img = document.querySelector('.card.large .vnc-box img[data-vnc-img]');
      if (img && img.complete && img.naturalWidth > 0) return 'live';
      const err = document.querySelector('.card.large .vnc-error:not(.hidden)');
      if (err) return 'error';
      return '';
    }, { timeout: 25000 });
    const status = await outcome.jsonValue();
    if (status === 'live') {
      const dims = await page.evaluate(() => {
        const img = document.querySelector('.card.large .vnc-box img[data-vnc-img]');
        return [img.naturalWidth, img.naturalHeight];
      });
      check('live screen is 1024x600', dims[0] === 1024 && dims[1] === 600, dims.join('x'));
      check('live status line says streaming',
        /直播中|轮询中/.test(await page.locator('.card.large .vnc-status').first().innerText()));
      check('error overlay is hidden while live',
        await page.locator('.card.large .vnc-error:not(.hidden)').count() === 0);
    } else {
      const errText = await page.locator('.card.large [data-vnc-error-text]').first().innerText();
      check('unreachable VNC shows an explicit error', /屏幕服务不可达|不可达|失败/.test(errText), errText);
      check('error state has a retry button', await page.locator('.card.large [data-vnc-retry]').count() === 1);
    }
    console.log('screen state:', status);

    await card.screenshot({ path: resolve(OUT_DIR, `vnc_ui_large_${stamp}.png`) });

    // 4) 主区/侧栏切换。
    await page.locator('.card.large [data-vnc-swap]').click();
    await page.waitForSelector('.card.large .scope-main .vnc-box.vnc-main', { timeout: 5000 });
    check('swap moves the screen into the main zone',
      await page.locator('.card.large .scope-main .vnc-box.vnc-main').count() === 1);
    check('swap parks the waveform panel in the aside',
      await page.locator('.card.large .scope-aside .wpanel.vnc-wave-moved').count() === 1);
    await card.screenshot({ path: resolve(OUT_DIR, `vnc_ui_swapped_${stamp}.png`) });

    await page.locator('.card.large [data-vnc-swap]').click();
    await page.waitForSelector('.card.large .scope-aside .vnc-box', { timeout: 5000 });
    check('swap back returns the screen to the aside',
      await page.locator('.card.large .scope-aside .vnc-box').count() === 1);
    check('waveform is back in the main zone',
      await page.locator('.card.large .scope-main .waveform-box').count() === 1);

    check('no uncaught page errors', pageErrors.length === 0, pageErrors.slice(0, 3).join(' | '));
  } finally {
    await browser.close();
  }
  console.log(failures.length ? `\nRESULT: FAIL (${failures.length})` : '\nRESULT: PASS');
  if (failures.length) process.exitCode = 1;
}

main().catch(err => {
  console.error('FATAL', err && err.message ? err.message : err);
  process.exit(2);
});
