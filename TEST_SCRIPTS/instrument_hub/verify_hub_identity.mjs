/**
 * InstrumentHub 操作者身份界面验收（Playwright）。
 *
 * 与 verify_hub_identity.py 的分工：那边锁**服务端契约**（租约归属、事件载荷、
 * 归一化），这里锁**浏览器行为**——头像控件渲染、保存后持久化、api() 真的
 * 把 X-InstrumentHub-Actor 头发出去、占用页的归属胶囊配色与 390px 换行。
 *
 * 运行（与 verify_hub_ui_v2.mjs 相同的 playwright-core；用系统 Chrome 时
 * 用 PLAYWRIGHT_CHROMIUM 指到实际 chrome.exe）：
 *
 *   PLAYWRIGHT_CORE=<playwright-core> PLAYWRIGHT_CHROMIUM=<chrome.exe> \
 *   node TEST_SCRIPTS/instrument_hub/verify_hub_identity.mjs \
 *        --base http://127.0.0.1:18881 [--token <令牌>]
 *
 * --base 可以是本脚本自己起的 hub（由 verify_hub_identity.py 那套参数化方式
 * 启动），也可以是别人已经起好的实例。本脚本**从不**按进程名杀进程：它只
 * 关掉自己打开的浏览器。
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

const BASE = arg('base', 'http://127.0.0.1:18881');
const TOKEN = arg('token', '');
const OUT_DIR = resolve(import.meta.dirname, '..', '..', 'TEST_DATA', 'instrument_hub');
const stamp = new Date().toISOString().replace(/[-:]/g, '').replace(/\..+/, '').replace('T', '_');
mkdirSync(OUT_DIR, { recursive: true });

const ZHANG = '\u5f20\u4e09';   // "Zhang San"
const LI = '\u674e\u56db';      // "Li Si"

const notes = [];
const failures = [];
function check(name, ok, detail = '') {
  (ok ? notes : failures).push(`${ok ? 'PASS' : 'FAIL'} ${name}${detail ? ' — ' + detail : ''}`);
  console.log(`${ok ? 'PASS' : 'FAIL'} ${name}${detail ? ' — ' + detail : ''}`);
}
const info = msg => { notes.push('INFO ' + msg); console.log('INFO ' + msg); };
const sleep = ms => new Promise(r => setTimeout(r, ms));

/**
 * 把 UTF-8 文本变成"逐字节的 latin-1 字符串"，用于放进 HTTP 头。
 *
 * Node 的 fetch/undici 要求头值能塞进 ByteString（每字符 <=255），中文会直接
 * 抛 TypeError；浏览器则是把 UTF-8 字节原样放到线上。这样编码之后二者等价：
 * Go 的 net/http 收到的字节就是 UTF-8，actorOf 解码后仍是完整中文。
 */
const headerValue = text => Buffer.from(String(text), 'utf8').toString('latin1');

async function api(path, method = 'GET', body, actor) {
  const headers = { 'Content-Type': 'application/json', 'X-InstrumentHub-Request': '1' };
  if (TOKEN) headers.Authorization = 'Bearer ' + TOKEN;
  if (actor) headers['X-InstrumentHub-Actor'] = headerValue(actor);
  const res = await fetch(BASE + path, {
    method, headers, body: body === undefined ? undefined : JSON.stringify(body),
  });
  const text = await res.text();
  let json = null;
  try { json = text ? JSON.parse(text) : null; } catch { /* 非 JSON */ }
  return { status: res.status, json, text };
}

async function main() {
  // 先确认 hub 在线；连不上就直接报错退出，别让后面的超时看起来像 UI 缺陷。
  const health = await fetch(`${BASE}/health`).then(r => r.json()).catch(() => null);
  if (!health || !health.ok) {
    console.error(`FATAL hub not reachable at ${BASE}`);
    process.exitCode = 2;
    return;
  }

  // 造一条别人的租约，供占用页展示（本脚本结束时释放）。
  // 用 `channel:ch2` 而不是 `instrument`：同一资源上的独占租约会互相顶掉，
  // 占用页就只剩一条，看不出"两个人的胶囊配色不同"。
  const foreign = await api('/v1/leases', 'POST', {
    instrument: 'fake-psu', resource: 'channel:ch2', mode: 'exclusive',
    purpose: 'identity-ui-verify', ttl_seconds: 120, force: true,
  }, LI);
  const foreignId = foreign.json?.id || '';
  info(`seed lease for ${LI}: status=${foreign.status} id=${foreignId || '(none)'}`);

  const launchOpts = process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM } : {};
  const browser = await chromium.launch(launchOpts);
  const context = await browser.newContext({ viewport: { width: 1440, height: 1000 }, deviceScaleFactor: 1 });
  // 每次从"没设过名字"开始，避免上一轮残留让用例假通过。
  // 注意用 addInitScript 的一次性守卫：init script 在**每次导航**都会跑，
  // 无条件清空会让"刷新后名字仍在"这个用例永远失败。
  await context.addInitScript(() => {
    try {
      if (!sessionStorage.getItem('ih-test-cleared')) {
        localStorage.removeItem('ih-operator');
        localStorage.removeItem('ih-identity-nudged');
        sessionStorage.setItem('ih-test-cleared', '1');
      }
    } catch { /* ignore */ }
  });
  const page = await context.newPage();
  const consoleErrors = [];
  const actorHeaders = [];
  page.on('console', m => { if (m.type() === 'error') consoleErrors.push(m.text()); });
  page.on('pageerror', e => consoleErrors.push('pageerror: ' + e.message));
  page.on('request', req => {
    const v = req.headers()['x-instrumenthub-actor'];
    if (v) actorHeaders.push(v);
  });

  try {
    const url = TOKEN ? `${BASE}/ui/#token=${TOKEN}` : `${BASE}/ui/`;
    await page.goto(url, { waitUntil: 'domcontentloaded' });
    await page.waitForSelector('.card', { timeout: 25000 });
    await sleep(1200);

    /* ---------- 1. 头像控件渲染 ---------- */
    const chip = page.locator('#identity-mount .identity-chip');
    check('1.1 侧栏出现身份控件', await chip.count() === 1);
    const initialName = (await page.locator('#identity-mount .identity-name').textContent())?.trim();
    check('1.2 未设置时默认显示 local', initialName === 'local', `name=${initialName}`);
    const avatar = (await page.locator('#identity-mount .identity-avatar').textContent())?.trim();
    check('1.3 头像取名字首字符', avatar === 'L', `avatar=${avatar}`);

    /* ---------- 2. 打开弹层（不是原生 prompt） ---------- */
    // 上面已经造了一条别人的租约，所以这里同时就是"首屏提示"路径：identity.js
    // 会自动弹出一次带说明的弹层。断言它非阻塞且带那句提示，再继续用同一个
    // 弹层（点头像只聚焦、不关掉它）。
    let nativeDialogs = 0;
    page.on('dialog', async d => { nativeDialogs++; await d.dismiss(); });
    await page.waitForSelector('.identity-popover', { timeout: 6000 }).catch(() => null);
    const autoOpened = await page.locator('.identity-popover').count() === 1;
    check('2.0 有别人的租约时自动弹出一次首屏提示', autoOpened,
      autoOpened ? '' : 'no auto popover (identity.js autoNudge)');
    const nudgeNote = (await page.locator('.identity-popover .identity-note').textContent().catch(() => ''))?.trim() || '';
    check('2.0b 提示说明"有其他人在用"', nudgeNote.includes('其他人在用'), nudgeNote || '(none)');

    await chip.click();
    await sleep(250);
    check('2.1 点击头像打开内联弹层', await page.locator('.identity-popover').count() === 1);
    check('2.2 弹层含输入框 / 保存按钮 / 提示',
      await page.locator('.identity-popover .identity-input').count() === 1 &&
      await page.locator('.identity-popover .identity-save').count() === 1 &&
      await page.locator('.identity-popover .identity-hint').count() === 1);
    const hint = (await page.locator('.identity-popover .identity-hint').textContent())?.trim() || '';
    check('2.3 提示说明名字的用途', hint.includes('占用记录') && hint.includes('谁在用'), hint);
    check('2.4 全程没有使用浏览器原生对话框', nativeDialogs === 0, `dialogs=${nativeDialogs}`);

    /* ---------- 3. 非法输入被拒绝且不改名字 ---------- */
    await page.fill('.identity-popover .identity-input', 'a/b');
    await page.click('.identity-popover .identity-save');
    await sleep(200);
    const errText = (await page.locator('.identity-popover .identity-error').textContent())?.trim() || '';
    check('3.1 含 / 的名字被拒绝并给出原因', errText.includes('/'), errText);
    check('3.2 拒绝后弹层仍开着', await page.locator('.identity-popover').count() === 1);

    /* ---------- 4. 保存中文名：立即生效 + 持久化 ---------- */
    await page.fill('.identity-popover .identity-input', ZHANG);
    await page.click('.identity-popover .identity-save');
    await sleep(300);
    check('4.1 保存后弹层关闭', await page.locator('.identity-popover').count() === 0);
    const shown = (await page.locator('#identity-mount .identity-name').textContent())?.trim();
    check('4.2 头像标签立即更新', shown === ZHANG, `name=${shown}`);
    const stored = await page.evaluate(() => localStorage.getItem('ih-operator'));
    check('4.3 名字存进 localStorage[ih-operator]', stored === ZHANG, `stored=${stored}`);

    /* ---------- 5. 刷新后仍保留 ---------- */
    await page.reload({ waitUntil: 'domcontentloaded' });
    await page.waitForSelector('.card', { timeout: 25000 });
    await sleep(900);
    const afterReload = (await page.locator('#identity-mount .identity-name').textContent())?.trim();
    check('5.1 刷新后名字仍在', afterReload === ZHANG, `name=${afterReload}`);

    /* ---------- 6. api() 真的把身份头发出去 ---------- */
    actorHeaders.length = 0;
    await page.click('#refresh');
    await sleep(1200);
    // DevTools 协议给回头值时可能按 latin-1 解释，所以两种形态都认。
    const decode = h => Buffer.from(String(h), 'latin1').toString('utf8');
    const asZhang = h => h === ZHANG || decode(h) === ZHANG;
    const sentZhang = actorHeaders.filter(asZhang).length;
    check('6.1 页面请求带 X-InstrumentHub-Actor', sentZhang > 0, `sent=${sentZhang} of ${actorHeaders.length}`);
    check('6.2 头发的是裸操作者名（没有节点前缀）', !actorHeaders.some(h => h.includes('/')),
      actorHeaders.find(h => h.includes('/')) || 'clean');
    // 服务端看到的归属必须就是中文名（而不是 latin-1 乱码）：造一条租约看 owner。
    // 用独立通道 ch3——`resource: "instrument"` 的独占租约会顶掉同机所有通道租约
    // （hub.Acquire 的既有语义），那会把后面占用页要用的 ch1/ch2 一起清掉。
    const roundTrip = await api('/v1/leases', 'POST', {
      instrument: 'fake-psu', resource: 'channel:ch3', mode: 'exclusive',
      purpose: 'identity-ui-roundtrip', ttl_seconds: 60, force: true,
    }, ZHANG);
    check('6.3 中文名经头往返后服务端仍读到原名', roundTrip.json?.owner === ZHANG,
      `owner=${JSON.stringify(roundTrip.json?.owner)}`);
    if (roundTrip.json?.id) {
      await api(`/v1/leases/${encodeURIComponent(roundTrip.json.id)}/release`, 'POST',
        { reason: 'identity-ui-verify' }, ZHANG);
    }

    /* ---------- 7. 占用页归属胶囊 ---------- */
    // 造一条本机租约，归属是刚设置的 ZHANG。直接走页面的 IHIdentity.header()，
    // 顺便证明它产出的值真的能被 fetch 接受（中文名字曾因非 latin-1 抛 TypeError）。
    const viaPage = await page.evaluate(async () => {
      const res = await fetch('/v1/leases', {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json', 'X-InstrumentHub-Request': '1',
          'X-InstrumentHub-Actor': window.IHIdentity.header(),
        },
        body: JSON.stringify({ instrument: 'fake-psu', resource: 'channel:ch1', mode: 'exclusive',
          purpose: 'identity-ui-mine', ttl_seconds: 120, force: true }),
      });
      return { status: res.status, json: await res.json().catch(() => null) };
    });
    const mineId = viaPage.json?.id || '';
    check('7.0 页面用自己的身份头造出一条租约', viaPage.status === 200 && !!mineId,
      `status=${viaPage.status} id=${mineId || '(none)'}`);

    // 占用页渲染的是 refresh() 缓存下来的 state.leases，新造的租约要再拉一次才出现。
    await page.click('#refresh');
    await sleep(900);
    await page.locator('.nav-item[data-view="leases"]').click();
    await sleep(700);
    const owners = await page.locator('.lease-owner').allTextContents();
    check('7.1 占用页显示"占用者：<名字>"', owners.some(t => t.includes('占用者') && t.includes(ZHANG)),
      owners.join(' | '));
    const hues = await page.evaluate(() => [...document.querySelectorAll('.lease-owner')]
      .map(el => getComputedStyle(el).getPropertyValue('--owner-hue').trim()));
    check('7.2 不同操作者用不同色相', new Set(hues).size >= 2, hues.join(','));
    const mineChip = await page.locator('.lease-owner.is-me').count();
    check('7.3 自己的租约带 is-me 标记', mineChip >= 1, `count=${mineChip}`);
    await page.screenshot({ path: resolve(OUT_DIR, `${stamp}_identity_leases.png`) });

    /* ---------- 8. 390px：胶囊换行不溢出 ---------- */
    await page.setViewportSize({ width: 390, height: 844 });
    await sleep(700);
    const overflow = await page.evaluate(() => {
      const doc = document.documentElement;
      const chips = [...document.querySelectorAll('.lease-owner')].map(el => {
        const r = el.getBoundingClientRect();
        return { right: r.right, width: r.width, scroll: el.scrollWidth, client: el.clientWidth };
      });
      return {
        docOverflow: doc.scrollWidth > doc.clientWidth + 2,
        chipOverflow: chips.some(c => c.scroll > c.client + 2),
        outside: chips.some(c => c.right > 392),
        chips,
      };
    });
    check('8.1 390px 下页面不横向溢出', !overflow.docOverflow);
    check('8.2 归属胶囊不溢出容器', !overflow.chipOverflow && !overflow.outside,
      JSON.stringify(overflow.chips));
    await page.screenshot({ path: resolve(OUT_DIR, `${stamp}_identity_390.png`) });

    // 窄屏侧栏里身份控件仍可点开（弹层改成视口固定，不被 overflow 裁掉）
    const mountVisible = await page.locator('#identity-mount .identity-chip').isVisible();
    check('8.3 390px 下身份控件仍可见', mountVisible);
    // 侧栏在窄屏是横向滚动条：身份控件必须落在**可见区**里，不能被滚出屏外。
    const chipBox = await page.locator('#identity-mount .identity-chip').boundingBox();
    check('8.3b 390px 下身份控件落在视口内（不被横向滚动带走）',
      !!chipBox && chipBox.x >= 0 && chipBox.x + chipBox.width <= 390 + 1,
      chipBox ? JSON.stringify(chipBox) : 'not visible');
    await page.locator('#identity-mount .identity-chip').click();
    await sleep(300);
    const popBox = await page.locator('.identity-popover').boundingBox().catch(() => null);
    check('8.4 390px 下弹层完整落在视口内',
      !!popBox && popBox.x >= 0 && popBox.y >= 0 && popBox.x + popBox.width <= 390 + 1,
      popBox ? JSON.stringify(popBox) : 'no popover');
    await page.keyboard.press('Escape');
    await sleep(200);
    check('8.5 Esc 关闭弹层', await page.locator('.identity-popover').count() === 0);

    /* ---------- 9. 首屏提示：有别人的租约时提一次 ---------- */
    const nudgeContext = await browser.newContext({ viewport: { width: 1440, height: 1000 } });
    await nudgeContext.addInitScript(() => {
      try {
        localStorage.removeItem('ih-operator');
        localStorage.removeItem('ih-identity-nudged');
      } catch { /* ignore */ }
    });
    const nudgePage = await nudgeContext.newPage();
    await nudgePage.goto(url, { waitUntil: 'domcontentloaded' });
    await nudgePage.waitForSelector('.card', { timeout: 25000 });
    // identity.js 的 autoNudge 延后 800ms 才拉租约，再留一点渲染时间。
    await nudgePage.waitForSelector('.identity-popover', { timeout: 6000 }).catch(() => null);
    const nudgeText = (await nudgePage.locator('.identity-popover .identity-note').textContent().catch(() => ''))?.trim() || '';
    check('9.1 有别人的租约时首屏提示设置名字', nudgeText.includes('其他人在用'), nudgeText || '(no nudge)');
    // 非阻塞：提示出现时页面主体仍可用（导航能点）
    const navWorks = await nudgePage.locator('.nav-item[data-view="events"]').isVisible();
    check('9.2 首屏提示不阻塞界面', navWorks);
    await nudgeContext.close();

    /* ---------- 10. 无 console 报错 ---------- */
    const realErrors = consoleErrors.filter(e => !/favicon/.test(e));
    check('10.1 浏览器无 console 报错', realErrors.length === 0, realErrors.slice(0, 3).join(' | '));

    /* ---------- 清理：释放本脚本造的租约 ---------- */
    if (mineId) await api(`/v1/leases/${encodeURIComponent(mineId)}/release`, 'POST', { reason: 'identity-ui-verify' }, ZHANG);
    if (foreignId) await api(`/v1/leases/${encodeURIComponent(foreignId)}/release`, 'POST', { reason: 'identity-ui-verify' }, LI);
  } finally {
    await browser.close();
  }

  writeFileSync(resolve(OUT_DIR, `${stamp}_identity_report.txt`), [...notes, '', ...failures].join('\n'));
  console.log(`\n截图目录：${OUT_DIR}`);
  console.log(`\n结果：${notes.filter(n => n.startsWith('PASS')).length} 通过 / ${failures.length} 失败`);
  if (failures.length) process.exitCode = 1;
}

main().catch(e => { console.error('FATAL', e); process.exitCode = 2; });
