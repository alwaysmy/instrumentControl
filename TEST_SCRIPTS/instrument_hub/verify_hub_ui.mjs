/**
 * InstrumentHub UI 验收：三档卡片信息架构 + 真实波形流。
 *
 * 为什么要看图：`verify_console_*` 那套是 Python 中控的断言，管不到 V2 的卡片排版。
 * 这里用真实 Chromium 渲染 /ui/，把每个尺寸的卡片**单独截出来**，并断言
 * 标题没有被工具按钮挤掉、波形画布真的画上了像素（不是空框）。
 *
 * 运行（playwright-core 是 CJS 包，ESM 里走 createRequire）：
 *     $env:PLAYWRIGHT_CORE='C:\Users\AlwaysTS\AppData\Roaming\npm\node_modules\@executeautomation\playwright-mcp-server\node_modules\playwright-core'
 *     node TEST_SCRIPTS/instrument_hub/verify_hub_ui.mjs --base http://127.0.0.1:8792 --token <token>
 */
import { createRequire } from 'node:module';
import { mkdirSync, writeFileSync } from 'node:fs';
import { resolve } from 'node:path';

const require = createRequire(import.meta.url);
const { chromium } = require(process.env.PLAYWRIGHT_CORE || 'playwright-core');

const argv = process.argv.slice(2);
const arg = (name, fallback) => {
  const i = argv.indexOf(`--${name}`);
  return i >= 0 && argv[i + 1] ? argv[i + 1] : fallback;
};

const BASE = arg('base', 'http://127.0.0.1:8792');
const TOKEN = arg('token', process.env.INSTRUMENT_HUB_TOKEN || '');
const OUT_DIR = resolve(import.meta.dirname, '..', '..', 'TEST_DATA', 'instrument_hub');
const stamp = new Date().toISOString().replace(/[-:]/g, '').replace(/\..+/, '').replace('T', '_');
mkdirSync(OUT_DIR, { recursive: true });

const failures = [];
const notes = [];
function check(name, ok, detail = '') {
  (ok ? notes : failures).push(`${ok ? 'PASS' : 'FAIL'} ${name}${detail ? ' — ' + detail : ''}`);
  console.log(`${ok ? 'PASS' : 'FAIL'} ${name}${detail ? ' — ' + detail : ''}`);
}

const WIDTHS = [1440, 1024, 768, 390];

async function main() {
  // 本机 playwright-core 与已装浏览器版本不匹配时，用 PLAYWRIGHT_CHROMIUM 指到实际 chrome.exe
  // （ms-playwright 里只有 chromium-1228，而该 playwright-core 期望 1200）。
  const launchOpts = process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM } : {};
  const browser = await chromium.launch(launchOpts);
  const context = await browser.newContext({ viewport: { width: 1440, height: 1000 }, deviceScaleFactor: 1 });
  const page = await context.newPage();
  const consoleErrors = [];
  page.on('console', m => { if (m.type() === 'error') consoleErrors.push(m.text()); });
  page.on('pageerror', e => consoleErrors.push('pageerror: ' + e.message));

  // 不能用 networkidle：页面常开一条 SSE（/v1/events/stream），网络永远不会空闲。
  await page.goto(`${BASE}/ui/#token=${TOKEN}`, { waitUntil: 'domcontentloaded' });
  await page.waitForSelector('.card', { timeout: 20000 });
  await page.waitForTimeout(1200);

  const instruments = await page.evaluate(() => [...document.querySelectorAll('.card')].map(c => c.dataset.id));
  notes.push('卡片：' + instruments.join(', '));

  // 1) 头部结构：标题独占一行、工具区不超过 56px、标题未被截断
  const headers = await page.evaluate(() => [...document.querySelectorAll('.card')].map(card => {
    const title = card.querySelector('.card-title');
    const tools = card.querySelector('.card-tools');
    const meta = card.querySelector('.card-meta-row');
    const titleRow = card.querySelector('.card-title-row');
    return {
      id: card.dataset.id,
      size: [...card.classList].find(x => ['small', 'medium', 'large'].includes(x)),
      titleWidth: title?.clientWidth || 0,
      titleScroll: title?.scrollWidth || 0,
      titleText: title?.textContent || '',
      toolsWidth: tools?.getBoundingClientRect().width || 0,
      metaHeight: meta?.getBoundingClientRect().height || 0,
      titleTop: titleRow?.getBoundingClientRect().top || 0,
      metaBottom: meta?.getBoundingClientRect().bottom || 0,
      hasChevron: !!card.querySelector('.size-trigger svg'),
      hasGear: !!card.querySelector('.settings-btn svg'),
      textSizeButtons: [...card.querySelectorAll('button')].filter(b => /^(小|中|大)$/.test(b.textContent.trim())).length,
    };
  }));
  for (const h of headers) {
    check(`[${h.id}] 设备名独占一行（标题行在元信息行下方）`, h.titleTop >= h.metaBottom - 1,
      `titleTop=${h.titleTop.toFixed(1)} metaBottom=${h.metaBottom.toFixed(1)}`);
    check(`[${h.id}] 标题未被截断`, h.titleScroll <= h.titleWidth + 1,
      `${h.titleScroll} / ${h.titleWidth}px`);
    check(`[${h.id}] 工具区紧凑（≤56px）`, h.toolsWidth <= 56, `${h.toolsWidth.toFixed(1)}px`);
    check(`[${h.id}] 尺寸入口是下拉箭头`, h.hasChevron);
    check(`[${h.id}] 有 ⚙ 入口`, h.hasGear);
    check(`[${h.id}] 无"小/中/大"文本按钮`, h.textSizeButtons === 0, `${h.textSizeButtons} 个`);
  }

  // 2) 各尺寸信息架构：小卡不该是大卡拉宽
  for (const size of ['small', 'medium', 'large']) {
    const supported = await page.evaluate(async size => {
      const r = await fetch('/v1/instruments', { headers: { Authorization: 'Bearer ' + sessionStorage.getItem('ih-token') } });
      const d = await r.json();
      return (d.instruments || []).filter(i => i.cards?.[size]?.supported).map(i => i.id);
    }, size).catch(() => []);
    notes.push(`${size} 档支持：${supported.join(', ') || '(读取失败)'}`);
  }

  // 切档走真实 UI（下拉菜单），顺带验证菜单本身可用。
  async function setSize(id, size) {
    const card = await page.$(`.card[data-id="${id}"]`);
    if (!card) return false;
    await card.$eval('.size-trigger', b => b.click());
    await page.waitForTimeout(150);
    const item = await page.$(`.card[data-id="${id}"] .size-popover li[data-size="${size}"]:not([disabled])`);
    if (!item) {
      await page.keyboard.press('Escape');
      return false;
    }
    await item.click();
    await page.waitForTimeout(450);
    return true;
  }

  // 3) 逐尺寸截图（挑一台示波器 + 一台电源）
  const layoutReport = [];
  for (const id of ['sds824xhd', 'fake-psu', 'sdg2122x']) {
    const card = await page.$(`.card[data-id="${id}"]`);
    if (!card) continue;
    for (const size of ['small', 'medium', 'large']) {
      const switched = await setSize(id, size);
      if (!switched) { notes.push(`${id}: 插件未提供 ${size} 档（菜单项禁用）`); continue; }
      const box = await (await page.$(`.card[data-id="${id}"]`))?.boundingBox();
      if (box) {
        await (await page.$(`.card[data-id="${id}"]`)).screenshot({
          path: resolve(OUT_DIR, `${stamp}_card_${id}_${size}.png`),
        });
      }
      const metrics = await page.evaluate(id => {
        const card = document.querySelector(`.card[data-id="${id}"]`);
        if (!card) return null;
        const body = card.querySelector('[data-body]');
        const wave = card.querySelector('.wave-canvas-wrap');
        const readouts = [...card.querySelectorAll('.readout .value')].map(e => e.textContent.trim());
        const kv = [...card.querySelectorAll('.kv dt')].map(e => e.textContent.trim());
        return {
          size: [...card.classList].find(x => ['small', 'medium', 'large'].includes(x)),
          cardH: card.getBoundingClientRect().height,
          bodyH: body?.getBoundingClientRect().height || 0,
          waveH: wave?.getBoundingClientRect().height || 0,
          waveW: wave?.getBoundingClientRect().width || 0,
          readouts, kv,
          layout: card.querySelector('.compact-layout') ? 'compact'
            : card.querySelector('.scope-layout') ? 'scope'
            : card.querySelector('.split-layout') ? 'split'
            : card.querySelector('.channels-layout') ? 'channels' : '?',
        };
      }, id);
      layoutReport.push({ id, ...metrics });
      if (metrics) {
        notes.push(`${id}/${metrics.size}: layout=${metrics.layout} cardH=${metrics.cardH.toFixed(0)} wave=${metrics.waveW.toFixed(0)}×${metrics.waveH.toFixed(0)} readouts=[${metrics.readouts.join('|')}] kv=${metrics.kv.length}`);
      }
    }
  }
  writeFileSync(resolve(OUT_DIR, `${stamp}_layout.json`), JSON.stringify(layoutReport, null, 2));

  // 4) 波形区高度：大卡示波器必须够高（>300px），中卡也不该塌成一条
  const sdsLarge = layoutReport.find(r => r.id === 'sds824xhd' && r.size === 'large');
  if (sdsLarge?.waveH) {
    check('大卡示波器波形区高度 ≥300px', sdsLarge.waveH >= 300, `${sdsLarge.waveH.toFixed(1)}px`);
    check('大卡示波器用 scope 版面', sdsLarge.layout === 'scope', sdsLarge.layout);
  }
  const sdsMedium = layoutReport.find(r => r.id === 'sds824xhd' && r.size === 'medium');
  if (sdsMedium?.waveH) check('中卡示波器波形区 ≥120px', sdsMedium.waveH >= 120, `${sdsMedium.waveH.toFixed(1)}px`);
  const psuSmall = layoutReport.find(r => r.id === 'fake-psu' && r.size === 'small');
  if (psuSmall) check('小卡电源用 compact 版面', psuSmall.layout === 'compact', psuSmall.layout);

  // 5) 真实波形流：点播放 → 确认弹层 → 画布出现非空像素
  await setSize('sds824xhd', 'large');
  await page.waitForTimeout(500);
  const playBtn = await page.$('.card[data-id="sds824xhd"] [data-wave-toggle]');
  if (playBtn) {
    await playBtn.click();
    await page.waitForSelector('#confirm:not(.hidden)', { timeout: 5000 });
    const dialogText = await page.textContent('#confirm');
    check('波形启动走自定义确认弹层', /STOP/.test(dialogText || ''), (dialogText || '').replace(/\s+/g, ' ').slice(0, 120));
    await page.click('#confirm-ok');
    await page.waitForTimeout(6000);
    const wave = await page.evaluate(() => {
      const canvas = document.querySelector('.card[data-id="sds824xhd"] [data-wave-canvas]');
      const status = document.querySelector('.card[data-id="sds824xhd"] .wave-status')?.textContent || '';
      if (!canvas) return { found: false, status };
      const ctx = canvas.getContext('2d');
      const { data } = ctx.getImageData(0, 0, canvas.width, canvas.height);
      let painted = 0, colored = 0;
      for (let i = 0; i < data.length; i += 4) {
        if (data[i + 3] > 8) painted++;
        if (data[i + 3] > 8 && (Math.abs(data[i] - 10) > 12 || Math.abs(data[i + 1] - 15) > 12)) colored++;
      }
      return { found: true, w: canvas.width, h: canvas.height, painted, colored, status };
    });
    check('波形画布有像素', wave.found && wave.painted > 500, JSON.stringify(wave));
    check('波形画布画出曲线（非仅网格）', wave.colored > 200, `colored=${wave.colored}`);
    check('波形流状态非报错', !/失败/.test(wave.status || ''), wave.status);
    await (await page.$('.card[data-id="sds824xhd"]')).screenshot({ path: resolve(OUT_DIR, `${stamp}_wave_running.png`) });
    // 暂停，别让脚本退出后还在读波形
    await (await page.$('.card[data-id="sds824xhd"] [data-wave-toggle]'))?.click();
  } else {
    check('找到波形播放按钮', false);
  }

  // 6) 响应式：四个宽度整页截图 + 无横向溢出
  for (const width of WIDTHS) {
    await page.setViewportSize({ width, height: 1000 });
    await page.waitForTimeout(500);
    const overflow = await page.evaluate(() => ({
      docScroll: document.documentElement.scrollWidth,
      win: window.innerWidth,
      cards: [...document.querySelectorAll('.card')].filter(c => c.scrollWidth > c.clientWidth + 2).map(c => c.dataset.id),
    }));
    check(`${width}px 无横向溢出`, overflow.docScroll <= overflow.win + 1, `scroll=${overflow.docScroll} win=${overflow.win}`);
    check(`${width}px 卡片内容不溢出`, overflow.cards.length === 0, overflow.cards.join(','));
    await page.screenshot({ path: resolve(OUT_DIR, `${stamp}_page_${width}.png`), fullPage: false });
  }

  check('浏览器无 console 报错', consoleErrors.length === 0, consoleErrors.slice(0, 3).join(' | '));

  await browser.close();
  writeFileSync(resolve(OUT_DIR, `${stamp}_report.txt`), [...notes, '', ...failures].join('\n'));
  console.log('\n截图目录：' + OUT_DIR);
  console.log(`\n结果：${notes.filter(n => n.startsWith('PASS')).length} 通过 / ${failures.length} 失败`);
  if (failures.length) process.exitCode = 1;
}

main().catch(e => { console.error('FATAL', e); process.exitCode = 2; });
