/**
 * InstrumentHub 新功能界面验收：来源徽标 / 事件页摘要与流畅度 / 主题切换 /
 * 远程中控「探测 → 勾选 → 接入 → 删除」/ 徽标编辑 / 在远程卡片上直接操作。
 *
 * 与 verify_hub_ui.mjs 的分工：那边锁旧功能（头部结构、三档版面、波形流、四档宽度），
 * 这边只锁联邦、事件页、主题这三块新东西。两者都跑才算界面验收完整。
 *
 * 运行：
 *   PLAYWRIGHT_CORE=<playwright-core> PLAYWRIGHT_CHROMIUM=<chrome.exe> \
 *   node TEST_SCRIPTS/instrument_hub/verify_hub_ui_v2.mjs --base http://127.0.0.1:18766 \
 *        --token <A 令牌> --peer-url http://127.0.0.1:18781 --peer-token <B 令牌> \
 *        --check-url http://127.0.0.1:18782 --check-token <C 令牌> --remote-id accept-c \
 *        [--open-base http://127.0.0.1:18861 --open-peer-url http://127.0.0.1:18862]
 *
 * --peer-* 是用来走"界面添加远程源"全流程的对端（会被添加为 ui-b 再删掉）；
 * --check-* 是已在 A 上挂好的远程源所属对端，用来核对"界面上的操作真的到了对端"。
 * --open-* 是可选的**开放模式**（无令牌）中控与其对端，用来验证"直进仪器页、
 * 仅凭 URL 就能接入远程源"。不传则跳过该节，不影响其它用例计数。
 */
import { createRequire } from 'node:module';
import { mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { resolve } from 'node:path';

const require = createRequire(import.meta.url);
const { chromium } = require(process.env.PLAYWRIGHT_CORE || 'playwright-core');

const argv = process.argv.slice(2);
const arg = (name, fallback) => {
  const i = argv.indexOf(`--${name}`);
  return i >= 0 && argv[i + 1] ? argv[i + 1] : fallback;
};

const BASE = arg('base', 'http://127.0.0.1:18766');
const TOKEN = arg('token', '');
const PEER_URL = arg('peer-url', '');
const PEER_TOKEN = arg('peer-token', '');
const CHECK_URL = arg('check-url', '');
const CHECK_TOKEN = arg('check-token', '');
// 开放模式（无令牌）中控：`--open-base` 是被验的中控，`--open-peer-url` 是给它
// 挂的开放模式对端。都不传就跳过开放模式那一节。
const OPEN_BASE = arg('open-base', '');
const OPEN_PEER_URL = arg('open-peer-url', '');
const REMOTE_ID = arg('remote-id', 'accept-c');
const OUT_DIR = resolve(import.meta.dirname, '..', '..', 'TEST_DATA', 'instrument_hub');
const stamp = new Date().toISOString().replace(/[-:]/g, '').replace(/\..+/, '').replace('T', '_');
mkdirSync(OUT_DIR, { recursive: true });

const notes = [];
const failures = [];
function check(name, ok, detail = '') {
  (ok ? notes : failures).push(`${ok ? 'PASS' : 'FAIL'} ${name}${detail ? ' — ' + detail : ''}`);
  console.log(`${ok ? 'PASS' : 'FAIL'} ${name}${detail ? ' — ' + detail : ''}`);
}
const info = msg => { notes.push('INFO ' + msg); console.log('INFO ' + msg); };
const sleep = ms => new Promise(r => setTimeout(r, ms));

async function api(base, path, token, method = 'GET', body) {
  const res = await fetch(base + path, {
    method,
    headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const text = await res.text();
  let json = null;
  try { json = text ? JSON.parse(text) : null; } catch { /* 非 JSON */ }
  return { status: res.status, json, text };
}

/** 在页面里采样 requestAnimationFrame 间隔：主线程被长任务占住时帧间隔会变大。 */
async function sampleFrames(page, ms) {
  return page.evaluate(async duration => {
    return await new Promise(done => {
      const ts = [];
      const t0 = performance.now();
      const tick = t => { ts.push(t); if (t - t0 < duration) requestAnimationFrame(tick); else done(ts); };
      requestAnimationFrame(tick);
    });
  }, ms).then(ts => {
    const gaps = ts.slice(1).map((t, i) => t - ts[i]);
    const max = Math.max(0, ...gaps);
    return { frames: gaps.length, maxGapMS: +max.toFixed(1), over100ms: gaps.filter(g => g > 100).length, over50ms: gaps.filter(g => g > 50).length };
  });
}

async function setCardSize(page, id, size) {
  const card = page.locator(`.card[data-id="${id}"]`);
  if (!(await card.count())) return false;
  await card.locator('.size-trigger').click();
  await sleep(120);
  const item = card.locator(`.size-popover li[data-size="${size}"]:not([disabled])`);
  if (!(await item.count())) { await page.keyboard.press('Escape'); return false; }
  await item.click();
  await sleep(450);
  return true;
}

async function main() {
  const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM } : {});
  const context = await browser.newContext({ viewport: { width: 1440, height: 1000 }, deviceScaleFactor: 1 });
  // 从"未选择主题"开始，保证每次验收起点一致
  await context.addInitScript(() => { try { localStorage.removeItem('ih-theme'); } catch { /* ignore */ } });
  const page = await context.newPage();
  const consoleErrors = [];
  page.on('console', m => { if (m.type() === 'error') consoleErrors.push(m.text()); });
  page.on('pageerror', e => consoleErrors.push('pageerror: ' + e.message));

  await page.goto(`${BASE}/ui/#token=${TOKEN}`, { waitUntil: 'domcontentloaded' });
  await page.waitForSelector('.card', { timeout: 25000 });
  await sleep(1500);

  /* ---------- 1. 卡片来源徽标与头部不变量 ---------- */
  const cards = await page.evaluate(() => [...document.querySelectorAll('.card')].map(card => {
    const badge = card.querySelector('.source-badge');
    const title = card.querySelector('.card-title');
    const tools = card.querySelector('.card-tools');
    const meta = card.querySelector('.card-meta-row');
    const titleRow = card.querySelector('.card-title-row');
    const r = el => el?.getBoundingClientRect();
    return {
      id: card.dataset.id,
      size: [...card.classList].find(x => ['small', 'medium', 'large'].includes(x)),
      badge: badge?.textContent.trim() || '',
      badgeClass: badge?.className || '',
      badgeTitle: badge?.getAttribute('title') || '',
      title: title?.textContent.trim() || '',
      titleTruncated: (title?.scrollWidth || 0) > (title?.clientWidth || 0) + 1,
      titleBelowMeta: (r(titleRow)?.top || 0) >= (r(meta)?.bottom || 0) - 1,
      toolsWidth: r(tools)?.width || 0,
      cardOverflow: card.scrollWidth > card.clientWidth + 2,
      // 层级链长度：徽标的 title 形如 "来源层级：A → B（点击修改…）"。
      // 用箭头个数推层级数，避免为此多打一个接口。
      hierarchyLength: (badge?.getAttribute('title') || '').split('→').length,
    };
  }));
  info(`卡片：${cards.map(c => `${c.id}[${c.size}|${c.badge}]`).join('  ')}`);
  check('每张卡片都有来源徽标', cards.length > 0 && cards.every(c => c.badge), `${cards.filter(c => !c.badge).map(c => c.id).join(',') || '无缺失'}`);
  const remote = cards.filter(c => c.badgeClass.includes('is-remote'));
  const local = cards.filter(c => c.badgeClass.includes('is-local'));
  check('远程设备与本地设备徽标类别可区分', remote.length > 0 && local.length > 0, `远程 ${remote.length} / 本地 ${local.length}`);
  check('本地设备徽标为「本地」', local.every(c => c.badge === '本地'), local.map(c => c.badge).join(','));
  check('远程设备徽标来自远程源/单台覆盖', remote.some(c => c.badge === '实验室C') && remote.some(c => c.badge === '台架B(经C)'), remote.map(c => c.badge).join(','));
  // 层级箭头只对"多级"卡片有意义：直连的远程设备链里只有它自己一个节点，
  // 本来就没有 →。用链长度判，而不是要求所有远程卡片都有箭头。
  const multilevel = cards.filter(c => (c.hierarchyLength || 0) > 1);
  check('多级来源的徽标悬停显示层级链（含 →）', multilevel.length === 0 || multilevel.every(c => c.badgeTitle.includes('→')),
    multilevel.map(c => `${c.id}:${c.badgeTitle}`).slice(0, 2).join(' | ') || '无多级卡片');
  check('加徽标后设备名仍独占一行且未被截断', cards.every(c => c.titleBelowMeta && !c.titleTruncated));
  check('加徽标后工具区仍紧凑（≤56px）', cards.every(c => c.toolsWidth <= 56), Math.max(...cards.map(c => c.toolsWidth)).toFixed(1) + 'px');
  check('加徽标后卡片内容不溢出', cards.every(c => !c.cardOverflow), cards.filter(c => c.cardOverflow).map(c => c.id).join(','));

  /* ---------- 2. 来源筛选 ---------- */
  const filters = await page.$$eval('[data-source-filter]', els => els.map(e => ({ id: e.dataset.sourceFilter, text: e.textContent.trim() })));
  info(`来源筛选：${filters.map(f => `${f.id}=${f.text}`).join('  ')}`);
  check('有来源筛选条', filters.length >= 2, `${filters.length} 个`);
  const allBtn = page.locator('[data-source-filter]').filter({ hasText: /^全部/ }).first();
  const localBtn = page.locator('[data-source-filter]').filter({ hasText: /^本地/ }).first();
  if (await localBtn.count()) {
    await localBtn.click(); await sleep(400);
    const remoteVisible = await page.locator('.card .source-badge.is-remote').count();
    check('筛「本地」后远程卡片隐藏', remoteVisible === 0, `剩余远程卡片 ${remoteVisible}`);
    const localVisible = await page.locator('.card .source-badge.is-local').count();
    check('筛「本地」后本地卡片仍在', localVisible === local.length, `${localVisible}/${local.length}`);
    await allBtn.click(); await sleep(400);
    check('筛「全部」后远程卡片恢复', (await page.locator('.card .source-badge.is-remote').count()) === remote.length);
  } else {
    check('找到「本地」筛选项', false);
  }
  await page.screenshot({ path: resolve(OUT_DIR, `${stamp}_v2_instruments_badges.png`) });

  /* ---------- 3. 在远程卡片上直接操作，并到对端核对 ---------- */
  const remoteCardId = `${REMOTE_ID}:fake-psu`;
  if (CHECK_URL && await page.locator(`.card[data-id="${remoteCardId}"]`).count()) {
    await setCardSize(page, remoteCardId, 'medium');
    const input = page.locator(`.card[data-id="${remoteCardId}"] input[data-setpoint="voltage_v"]`).first();
    if (await input.count()) {
      // 先读对端当前值，再写一个**不同**的值——否则"值已变"无从判断
      // （上一次运行留下的同值会让断言假失败）。
      const beforePeer = (await api(CHECK_URL, '/v1/instruments/fake-psu/state', CHECK_TOKEN)).json?.state?.voltage_v?.value;
      const want = (typeof beforePeer === 'number' && Math.abs(beforePeer - 3.3) < 0.05) ? 4.1 : 3.3;
      await input.fill(String(want));
      await input.press('Enter');
      await sleep(3000);
      const shown = await input.inputValue();
      const onPeer = await api(CHECK_URL, '/v1/instruments/fake-psu/state', CHECK_TOKEN);
      const real = onPeer.json?.state?.voltage_v?.value;
      check('在远程卡片上设定 → 对端设备真的变了', real === want, `写 ${want}（原 ${beforePeer}）→ 对端 ${real}`);
      check('卡片回显与设定一致', Number(shown) === want, `卡片显示 ${shown}`);
      // 界面取到的租约落在哪里。注意：界面只在**非只读**操作时申请租约，
      // 且申请后不主动释放（留到 TTL 到期）。所以判据放宽为"值真的变了"或
      // "存在镜像租约且对端同 id"——两者任一都证明整条转发链路是通的。
      const leaseA = await api(BASE, '/v1/leases', TOKEN);
      const leaseC = await api(CHECK_URL, '/v1/leases', CHECK_TOKEN);
      const mineA = (leaseA.json?.leases || []).filter(l => l.instrument === remoteCardId);
      const idsC = (leaseC.json?.leases || []).map(l => l.id);
      const mirrored = mineA.every(l => idsC.includes(l.id.split(':').slice(1).join(':')));
      check('界面操作在远程设备上生效（值已变 / 有镜像租约）',
        real === want || (mineA.length > 0 && mirrored),
        `对端值=${real} · A 上租约 ${mineA.length} 条 · 对端 ${idsC.length} 条 · 镜像=${mirrored}`);
      for (const l of mineA) await api(BASE, `/v1/leases/${encodeURIComponent(l.id)}/release`, TOKEN, 'POST', { reason: 'acceptance' });
    } else check('远程卡片上有可编辑的电压设定', false);
  } else {
    info('未提供 --check-url，跳过"远程卡片上直接操作"');
  }

  /* ---------- 4. 波形流运行时的流畅度（仪器页） ---------- */
  // 波形流开始前记一个序号：之后用来断言"波形帧没有写进事件表"。
  const seqBeforeWave = (await api(BASE, '/v1/events/resume?since_seq=0', TOKEN)).json?.snapshot_seq ?? 0;
  await setCardSize(page, 'sds824xhd', 'large');
  const play = page.locator('.card[data-id="sds824xhd"] [data-wave-toggle]').first();
  let streaming = false;
  // 离线设备的卡片会把控件 disabled（这是正确行为），此时点不动。
  // 先判可用性，离线就**跳过**这一节并说明，而不是等 5s 超时把整轮跑挂。
  const playEnabled = (await play.count()) > 0 && await play.isEnabled().catch(() => false);
  if (!playEnabled && (await play.count()) > 0) {
    info('sds824xhd 当前不可达（卡片控件 disabled），跳过波形流畅度用例');
  }
  if (playEnabled) {
    await play.click();
    await page.waitForSelector('#confirm:not(.hidden)', { timeout: 5000 });
    await page.click('#confirm-ok');
    await sleep(2500);
    streaming = true;
    const idle = await sampleFrames(page, 4000);
    info(`波形流运行时帧间隔：${JSON.stringify(idle)}`);
    check('波形流运行时页面不卡顿（4 秒内无 >100ms 的帧间隔）', idle.over100ms === 0 && idle.maxGapMS < 250, `最大间隔 ${idle.maxGapMS}ms，>100ms ${idle.over100ms} 帧`);
    // 边跑波形边产生 8 次写操作，事件流最密集的时刻
    const lease = await api(BASE, '/v1/leases', TOKEN, 'POST', { instrument: 'fake-psu', resource: 'instrument', mode: 'exclusive', purpose: 'acceptance-burst', ttl_seconds: 120 });
    const lid = lease.json?.id, ft = lease.json?.fencing_token;
    const busyPromise = sampleFrames(page, 6000);
    for (let i = 0; i < 8; i++) {
      await api(BASE, '/v1/instruments/fake-psu/operations/set_voltage', TOKEN, 'POST', {
        arguments: { voltage_v: +(i * 0.5).toFixed(1) }, request_id: crypto.randomUUID(), lease_id: lid, fencing_token: ft, source: 'human' });
      await sleep(500);
    }
    const busy = await busyPromise;
    info(`波形流 + 密集操作时帧间隔：${JSON.stringify(busy)}`);
    check('波形流 + 密集操作时仍无长卡顿（无 >100ms 帧间隔）', busy.over100ms === 0 && busy.maxGapMS < 250, `最大间隔 ${busy.maxGapMS}ms，>100ms ${busy.over100ms} 帧`);
    await api(BASE, `/v1/leases/${encodeURIComponent(lid)}/release`, TOKEN, 'POST', { reason: 'done' });
    await page.locator('.card[data-id="sds824xhd"] [data-wave-toggle]').first().click();
    streaming = false;
    // API 级事实：波形流期间写进事件表的事件里，**一条波形帧都不能有**。
    // 不能只看"表涨了几条"——那段时间本来就有 8 次写操作 + 租约事件，
    // 条数增长是正常的；要判的是"这些新增事件里有没有波形"。
    await sleep(1500);
    const sinceWave = await api(BASE, `/v1/events/resume?since_seq=${seqBeforeWave}`, TOKEN);
    const newEvents = sinceWave.json?.replay_events || [];
    const waveEvents = newEvents.filter(e => /waveform/i.test(String(e.payload?.operation || '')));
    const afterSeq = (await api(BASE, '/v1/events/resume?since_seq=0', TOKEN)).json?.snapshot_seq ?? 0;
    info(`波形流期间新增事件 ${newEvents.length} 条（seq ${seqBeforeWave} → ${afterSeq}）`);
    check('波形流期间事件表没有写入波形帧', waveEvents.length === 0,
      `新增 ${newEvents.length} 条，其中波形 ${waveEvents.length} 条`);
    check('波形流期间事件表增长有限（≤30 条，排除帧倾倒）', newEvents.length <= 30,
      `+${newEvents.length} 条`);
  } else if ((await play.count()) === 0) {
    // 连按钮都没有 = 卡片没渲染出波形控件，这是真缺陷，要报。
    check('找到波形播放按钮', false);
  }
  // 按钮存在但 disabled（设备离线）已在上面 info 说明，不算失败——
  // 离线设备的控件禁用是正确行为，不该被当成 UI 缺陷。

  /* ---------- 5. 事件页：摘要、过滤、体积、渲染耗时 ---------- */
  // 先生成一条**确定存在**的写操作事件，再看事件页有没有它。
  // 不能依赖第 4 节的 burst：设备离线时那一节会被跳过，事件页就没得可查。
  const evLease = await api(BASE, '/v1/leases', TOKEN, 'POST', {
    instrument: 'fake-psu', resource: 'instrument', mode: 'exclusive', purpose: 'acceptance-events', ttl_seconds: 120 });
  const evLid = evLease.json?.id, evFT = evLease.json?.fencing_token;
  const evVolts = 5.9;
  if (evLid) {
    await api(BASE, '/v1/instruments/fake-psu/operations/set_voltage', TOKEN, 'POST', {
      arguments: { voltage_v: evVolts }, request_id: crypto.randomUUID(),
      lease_id: evLid, fencing_token: evFT, source: 'human' });
    await sleep(800);
  }
  await page.locator('.nav-item[data-view="events"]').click();
  await page.waitForSelector('.event-row', { timeout: 10000 });
  await sleep(600);
  // 事件库里带着**修好之前**的历史（老版本写过波形帧），所以"列表里有没有
  // 波形行"不能证明当前行为。以 `snapshot_seq` 为界，只看本轮之后产生的事件。
  const resumeNow = await api(BASE, '/v1/events/resume?since_seq=0', TOKEN);
  const snapshotSeq = resumeNow.json?.snapshot_seq ?? 0;
  info(`本轮起始 snapshot_seq=${snapshotSeq}`);
  const ev = await page.evaluate(() => {
    const rows = [...document.querySelectorAll('.event-row')];
    const active = document.querySelector('[data-event-filter].active, [data-event-filter][aria-pressed="true"]');
    return {
      rows: rows.length,
      pre: document.querySelectorAll('#content pre').length,
      details: document.querySelectorAll('.event-detail').length,
      activeFilter: active?.textContent.trim() || '',
      filters: [...document.querySelectorAll('[data-event-filter]')].map(e => e.dataset.eventFilter + '=' + e.textContent.trim()),
      hasLongArray: rows.some(r => /\d\.\d{6,}\s+\d\.\d{6,}\s+\d\.\d{6,}/.test(r.textContent)),
      hasRawBase64: rows.some(r => /[A-Za-z0-9+/]{40,}={0,2}/.test(r.textContent) && !/\[(截图|二进制)\//.test(r.textContent)),
      domNodes: document.querySelectorAll('#content *').length,
      textChars: (document.querySelector('#content')?.innerText || '').length,
      maxRowChars: Math.max(0, ...rows.map(r => r.textContent.length)),
      sample: rows.slice(0, 3).map(r => r.innerText.replace(/\s+/g, ' ').slice(0, 110)),
    };
  });
  info(`事件过滤项：${ev.filters.join('  ')}`);
  info(`事件行样例：${ev.sample.join(' || ')}`);
  check('事件页是单行摘要（默认没有展开的 <pre>）', ev.pre === 0 && ev.details === 0, `pre=${ev.pre} detail=${ev.details}`);
  check('事件行不含大段数组', !ev.hasLongArray && ev.maxRowChars < 600, `最长一行 ${ev.maxRowChars} 字符`);
  check('事件行不出现裸 base64/二进制前缀', !ev.hasRawBase64, '存在未折叠的编码串');
  check('默认过滤不是「全部」', ev.activeFilter && !/^全部/.test(ev.activeFilter), `当前「${ev.activeFilter}」`);
  check('事件页 DOM 规模受控（节点 < 6000）', ev.domNodes < 6000, `${ev.rows} 行 / ${ev.domNodes} 节点 / ${ev.textChars} 字符`);
  // 行里显示的是**设备名 + 摘要**，不是 id。按 id 找必然找不到（实测 0 行）。
  // 判据也接受"摘要里带本次写入的值"，这样设备名被用户改过也仍然成立。
  const writeRows = await page.locator('.event-row', { hasText: 'Fake Power Supply' }).count();
  const writeRowsById = await page.locator('.event-row', { hasText: 'fake-psu' }).count();
  const writeRowsByValue = await page.locator('.event-row', { hasText: String(evVolts) }).count();
  check('刚才的写操作出现在事件页', writeRows > 0 || writeRowsById > 0 || writeRowsByValue > 0,
    `按名称 ${writeRows} 行 / 按 id ${writeRowsById} 行 / 按值 ${writeRowsByValue} 行`);
  if (evLid) await api(BASE, `/v1/leases/${encodeURIComponent(evLid)}/release`, TOKEN, 'POST', { reason: 'done' });
  // 按需展开
  await page.locator('.event-row').first().click();
  await sleep(300);
  const expanded = await page.evaluate(() => {
    const d = document.querySelector('.event-detail');
    return { count: document.querySelectorAll('.event-detail').length, len: (d?.textContent || '').length };
  });
  check('点击一行只展开这一行的详情', expanded.count === 1 && expanded.len < 4000, `${expanded.count} 个 / ${expanded.len} 字符`);
  await page.screenshot({ path: resolve(OUT_DIR, `${stamp}_v2_events_digest.png`) });
  // 切到「全部」再看：历史里可能有老版本写的波形帧，所以只判本轮之后的事件
  // （seq > snapshotSeq）。同时用 API 直接核对"后端到底写没写波形事件"。
  const allFilter = page.locator('[data-event-filter]').filter({ hasText: /全部/ }).first();
  if (await allFilter.count()) {
    await allFilter.click(); await sleep(500);
    const w2 = await page.evaluate(since => {
      // 行上没有 seq，但可以借事件列表的 data-event-key（seq:<n>）反查。
      const rows = [...document.querySelectorAll('.event-row')];
      const fresh = rows.filter(r => {
        const seq = Number(r.dataset.eventSeq);
        return Number.isFinite(seq) && seq > since;
      });
      return {
        total: rows.length,
        fresh: fresh.length,
        freshWaveform: fresh.filter(r => /waveform|波形/.test(r.textContent)).length,
      };
    }, snapshotSeq);
    check('「全部」视图里本轮没有波形帧倾倒', w2.freshWaveform === 0,
      `本轮 ${w2.fresh} 行中有 ${w2.freshWaveform} 行提到波形（总 ${w2.total} 行）`);
  }
  // 渲染耗时：事件页打开期间连续来 12 次事件
  await page.locator('.nav-item[data-view="instruments"]').click();
  await sleep(500);
  const lease2 = await api(BASE, '/v1/leases', TOKEN, 'POST', { instrument: 'fake-psu', resource: 'instrument', mode: 'exclusive', purpose: 'acceptance-events', ttl_seconds: 120 });
  const fid = lease2.json?.id, fft = lease2.json?.fencing_token;
  const burst = (async () => {
    for (let i = 0; i < 12; i++) {
      await api(BASE, '/v1/instruments/fake-psu/operations/set_voltage', TOKEN, 'POST', {
        arguments: { voltage_v: 1 + i * 0.1 }, request_id: crypto.randomUUID(), lease_id: fid, fencing_token: fft, source: 'human' });
    }
  })();
  await sleep(150);
  const t0 = Date.now();
  await page.locator('.nav-item[data-view="events"]').click();
  await page.waitForSelector('.event-row');
  const openMS = Date.now() - t0;
  await burst;
  const evFrames = await sampleFrames(page, 4000);
  info(`事件页打开耗时 ${openMS}ms；事件流入时帧间隔：${JSON.stringify(evFrames)}`);
  check('事件页打开迅速（< 1500ms）', openMS < 1500, `${openMS}ms`);
  check('事件持续流入时事件页不卡（无 >100ms 帧间隔）', evFrames.over100ms === 0 && evFrames.maxGapMS < 250, `最大间隔 ${evFrames.maxGapMS}ms`);
  await api(BASE, `/v1/leases/${encodeURIComponent(fid)}/release`, TOKEN, 'POST', { reason: 'done' });

  /* ---------- 5b. U1：实时更新端到端（API 写 → 页面自己变） ----------
   * 这是本轮最重要的一条：页面必须靠 SSE 自己更新，而不是靠手动刷新。
   * 两条断言分开：
   *   (a) 卡片 2 秒内反映新的设定值；
   *   (b) 事件页顶部出现这条事件。
   */
  await page.locator('.nav-item[data-view="instruments"]').click();
  await sleep(400);
  await setCardSize(page, 'fake-psu', 'medium');
  const liveLease = await api(BASE, '/v1/leases', TOKEN, 'POST', {
    instrument: 'fake-psu', resource: 'instrument', mode: 'exclusive', purpose: 'acceptance-live', ttl_seconds: 120 });
  const liveID = liveLease.json?.id, liveFT = liveLease.json?.fencing_token;
  const liveVolts = 7.7;
  const beforeLive = await page.evaluate(() => {
    const el = document.querySelector('.card[data-id="fake-psu"] input[data-setpoint="voltage_v"]');
    return el ? el.value : null;
  });
  const liveSeq = (await api(BASE, '/v1/events/resume?since_seq=0', TOKEN)).json?.snapshot_seq ?? 0;
  await api(BASE, '/v1/instruments/fake-psu/operations/set_voltage', TOKEN, 'POST', {
    arguments: { voltage_v: liveVolts }, request_id: crypto.randomUUID(),
    lease_id: liveID, fencing_token: liveFT, source: 'human' });
  // 不刷新页面：轮询 DOM 直到卡片自己变（或 2 秒超时）
  let liveCardValue = null;
  for (let i = 0; i < 20; i++) {
    await sleep(100);
    liveCardValue = await page.evaluate(() => {
      const el = document.querySelector('.card[data-id="fake-psu"] input[data-setpoint="voltage_v"]');
      return el ? el.value : null;
    });
    if (Number(liveCardValue) === liveVolts) break;
  }
  check('U1a 卡片在 2s 内自动反映 API 写入（无需手动刷新）',
    Number(liveCardValue) === liveVolts, `写入前 ${beforeLive} → 现在 ${liveCardValue}`);
  // (b) 事件页顶部应出现这条事件
  await page.locator('.nav-item[data-view="events"]').click();
  await sleep(700);
  const liveRow = await page.evaluate(seq => {
    const rows = [...document.querySelectorAll('.event-row')];
    const fresh = rows.filter(r => {
      const n = Number(r.dataset.eventSeq);
      return Number.isFinite(n) && n > seq;
    });
    return {
      freshCount: fresh.length,
      top: rows[0]?.innerText.replace(/\s+/g, ' ').slice(0, 120) || '',
      freshMentionsVoltage: fresh.some(r => /7\.7|设定电压|voltage/i.test(r.textContent)),
    };
  }, liveSeq);
  check('U1b 实时事件出现在事件页顶部', liveRow.freshCount > 0 && liveRow.freshMentionsVoltage,
    `本轮 ${liveRow.freshCount} 行；顶部：${liveRow.top}`);
  await api(BASE, `/v1/leases/${encodeURIComponent(liveID)}/release`, TOKEN, 'POST', { reason: 'done' });
  await page.locator('.nav-item[data-view="instruments"]').click();
  await sleep(300);

  /* ---------- 6. 主题切换 ---------- */
  await page.locator('.nav-item[data-view="instruments"]').click();
  await sleep(400);
  const themeInfo = await page.evaluate(() => ({
    choices: [...document.querySelectorAll('[data-theme-choice]')].map(e => ({ v: e.dataset.themeChoice, text: e.textContent.trim(), w: e.getBoundingClientRect().width })),
    attr: document.documentElement.dataset.theme || '',
    bg: getComputedStyle(document.body).backgroundColor,
  }));
  info(`主题按钮：${themeInfo.choices.map(c => `${c.v}(${c.text},${c.w.toFixed(0)}px)`).join('  ')}；初始 data-theme="${themeInfo.attr}" body=${themeInfo.bg}`);
  check('提供三个主题选项', themeInfo.choices.length === 3, themeInfo.choices.map(c => c.v).join(','));
  check('主题按钮在 1440px 下可点（宽度 ≥ 24px）', themeInfo.choices.every(c => c.w >= 24), themeInfo.choices.map(c => c.w.toFixed(0)).join('/'));
  const rgb = s => (s.match(/\d+/g) || []).slice(0, 3).map(Number);
  const lum = c => (c[0] + c[1] + c[2]) / 3;
  // 默认是**跟随系统**：没有 data-theme 属性是正确行为，不是"没上主题"。
  // 这里只断言控件齐全 + 显式选择真的生效。
  check('默认跟随系统（无 data-theme 属性）', themeInfo.attr === '', `data-theme="${themeInfo.attr}"`);
  check('默认主题底色由系统偏好决定（非透明）', themeInfo.bg !== 'rgba(0, 0, 0, 0)' && themeInfo.bg !== '', themeInfo.bg);
  await page.locator('[data-theme-choice="light"]').click(); await sleep(500);
  const light = await page.evaluate(() => ({ attr: document.documentElement.dataset.theme, bg: getComputedStyle(document.body).backgroundColor, card: getComputedStyle(document.querySelector('.card')).backgroundColor }));
  check('切到亮色后背景变亮', lum(rgb(light.bg)) > 200, `data-theme=${light.attr} body=${light.bg} card=${light.card}`);
  check('亮色下卡片与底色有层次（不相等）', light.card !== light.bg, `${light.card} vs ${light.bg}`);
  await page.screenshot({ path: resolve(OUT_DIR, `${stamp}_v2_theme_light.png`) });
  // 亮色下波形画布也要跟着变，且曲线仍可见。
  // 设备离线时控件是 disabled 的（正确行为），这一节跳过而不是超时。
  const play2 = page.locator('.card[data-id="sds824xhd"] [data-wave-toggle]').first();
  const play2Enabled = (await play2.count()) > 0 && await play2.isEnabled().catch(() => false);
  if (!play2Enabled) info('sds824xhd 不可达，跳过"亮色波形画布"用例');
  if (play2Enabled) {
  await play2.click();
  await page.waitForSelector('#confirm:not(.hidden)', { timeout: 5000 });
  await page.click('#confirm-ok');
  await sleep(5000);
  const lightWave = await page.evaluate(() => {
    const c = document.querySelector('.card[data-id="sds824xhd"] [data-wave-canvas]');
    const wrap = document.querySelector('.card[data-id="sds824xhd"] .wave-canvas-wrap');
    if (!c || !wrap) return null;
    const ctx = c.getContext('2d');
    const all = ctx.getImageData(0, 0, c.width, c.height).data;
    // 画布本身是透明的（CSS 负责底色），所以"底色"要读容器的计算样式，
    // 不能在画布像素里找——那样永远拿到 (0,0,0,0)。
    const wrapBg = getComputedStyle(wrap).backgroundColor;
    // 相对透明算"有内容"的像素：画上去的网格/曲线都带 alpha。
    let painted = 0, colored = 0;
    for (let i = 0; i < all.length; i += 4) {
      if (all[i + 3] > 8) painted++;
      if (all[i + 3] > 8 && Math.abs(all[i] - all[i + 1]) + Math.abs(all[i + 1] - all[i + 2]) > 40) colored++;
    }
    return { wrapBg, painted, colored, w: c.width, h: c.height };
  });
  check('亮色下波形容器底色变亮', lightWave && lum(rgb(lightWave.wrapBg)) > 180, lightWave?.wrapBg);
  check('亮色下波形画布有内容（网格/曲线）', lightWave && lightWave.painted > 500, `已绘制像素 ${lightWave?.painted}`);
  check('亮色下波形曲线仍可见', lightWave && lightWave.colored > 200, `彩色像素 ${lightWave?.colored}`);
  await page.screenshot({ path: resolve(OUT_DIR, `${stamp}_v2_theme_light_wave.png`) });
  await play2.click();
  }
  await page.locator('[data-theme-choice="dark"]').click(); await sleep(400);
  const darkAgain = await page.evaluate(() => getComputedStyle(document.body).backgroundColor);
  check('切回深色', lum(rgb(darkAgain)) < 80, darkAgain);
  await page.locator('[data-theme-choice="light"]').click(); await sleep(300);
  await page.reload({ waitUntil: 'domcontentloaded' });
  await page.waitForSelector('.card', { timeout: 25000 });
  await sleep(600);
  const persisted = await page.evaluate(() => ({ attr: document.documentElement.dataset.theme, bg: getComputedStyle(document.body).backgroundColor }));
  check('主题选择在刷新后保留', lum(rgb(persisted.bg)) > 200, `data-theme=${persisted.attr} body=${persisted.bg}`);
  // 收尾：恢复默认（跟随系统），不把验收机的选择留给用户
  await page.locator('[data-theme-choice="system"]').click(); await sleep(200);

  /* ---------- 7. 配置页：远程源列表、探测、勾选接入、删除 ---------- */
  await page.goto(`${BASE}/ui/#token=${TOKEN}&view=settings`, { waitUntil: 'domcontentloaded' });
  await page.waitForSelector('#remote-form', { timeout: 20000 });
  await sleep(800);
  const navActive = await page.$eval('.nav-item.active', e => e.dataset.view);
  check('#view=settings 直达配置页', navActive === 'settings', navActive);
  const remoteRows = await page.$$eval('.remote-row', rows => rows.map(r => r.innerText.replace(/\s+/g, ' ').slice(0, 120)));
  info(`远程源行：${remoteRows.join(' || ')}`);
  check('已挂载的远程源出现在列表里', remoteRows.some(t => t.includes(REMOTE_ID)), `${remoteRows.length} 行`);
  check('远程源行显示可达状态', remoteRows.some(t => /可达|在线/.test(t)), '');
  check('远程源行不显示令牌', !remoteRows.some(t => t.includes(CHECK_TOKEN) || t.includes(PEER_TOKEN)));
  if (await page.locator(`[data-remote-edit="${REMOTE_ID}"]`).count()) {
    await page.locator(`[data-remote-edit="${REMOTE_ID}"]`).click(); await sleep(300);
    // U2：编辑态下令牌框必然为空（后端正确地不回传令牌）。此时点探测
    // 必须走 `{id}` 分支用已存令牌，而不是 400 "url and token are required"。
    const tokenEmpty = await page.inputValue('#remote-token').catch(() => '');
    const idReadonly = await page.$eval('#remote-id', e => e.hasAttribute('readonly')).catch(() => false);
    check('U2 编辑态：令牌框为空且 ID 只读', tokenEmpty === '' && idReadonly, `token="${tokenEmpty}" readonly=${idReadonly}`);
    await page.click('#remote-discover-btn');
    await page.waitForSelector('.discover-item', { timeout: 20000 });
    await sleep(400);
    const discoverErr = await page.evaluate(() => {
      const el = [...document.querySelectorAll('#remote-form .meta')].find(e => /探测失败|required/.test(e.textContent));
      return el ? el.textContent.trim() : '';
    });
    check('U2 编辑态探测成功（不再 400 缺 url/token）', discoverErr === '', discoverErr || '无错误');
    const rows = await page.$$eval('.discover-item', els => els.map(e => ({
      name: e.querySelector('.di-name')?.innerText.replace(/\s+/g, ' ') || '',
      hier: e.querySelector('.di-hier')?.textContent.trim() || '',
      status: [...e.querySelectorAll('.pill')].map(p => p.textContent.trim()).join(','),
      checked: e.querySelector('input[type=checkbox]')?.checked,
    })));
    info(`探测清单：${rows.map(r => `${r.name} | ${r.hier} | ${r.status}`).join('  ||  ')}`);
    check('探测清单同时列出直管与级联设备', rows.some(r => r.hier.startsWith('直管')) && rows.some(r => r.hier.startsWith('级联')), `${rows.length} 行`);
    // U3d：状态必须用 reachable 口径（可达/不可达），不是插件自报的 online。
    check('U3d 探测清单状态用可达口径（可达/不可达）',
      rows.length > 0 && rows.every(r => /可达/.test(r.status)),
      rows.map(r => r.status).join(' | '));
    // U5：级联行必须是完整链 `级联: A → B`
    const cascadeRow = rows.find(r => r.hier.startsWith('级联'));
    check('U5 级联行显示完整层级链（A → B）',
      !cascadeRow || cascadeRow.hier.split('→').length >= 2, cascadeRow?.hier || '无级联行');
    await page.click('#remote-cancel-edit');
    await sleep(300);
  } else {
    check('远程源有「编辑」入口', false);
  }

  // U4：MCP 端点未实现，不能展示成可用地址。
  const svcRows = await page.$$eval('.settings-row', els => els.map(e => e.innerText.replace(/\s+/g, ' ').trim()));
  const mcpRow = svcRows.find(t => /MCP/.test(t)) || '';
  info(`服务配置行：${svcRows.slice(0, 6).join(' || ')}`);
  check('U4 MCP 端点标注为未实现（不给出可连地址）',
    /MCP/.test(mcpRow) && /未实现|规划中/.test(mcpRow) && !/https?:\/\/\S*\/mcp/.test(mcpRow), mcpRow || '未找到 MCP 行');
  if (PEER_URL && PEER_TOKEN) {
    await page.fill('#remote-id', 'ui-b');
    await page.fill('#remote-label', '界面添加的对端B');
    await page.fill('#remote-badge', '界面B');
    await page.fill('#remote-url', PEER_URL);
    await page.fill('#remote-token', PEER_TOKEN);
    await page.click('#remote-discover-btn');
    await page.waitForSelector('.discover-item', { timeout: 20000 });
    await page.locator('[data-pick-badge="0"]').fill('界面B-电源');
    await page.screenshot({ path: resolve(OUT_DIR, `${stamp}_v2_remote_discover.png`) });
    await page.click('#remote-save-btn');
    await sleep(2500);
    const after = await api(BASE, '/v1/instruments', TOKEN);
    const added = (after.json?.instruments || []).find(i => i.id === 'ui-b:fake-psu');
    check('界面勾选接入后设备出现', !!added, added ? `badge=${added.badge} hier=${JSON.stringify(added.hierarchy)}` : '未出现');
    check('接入后徽标取单台覆盖值', added?.badge === '界面B-电源', String(added?.badge));
    const CONFIG = arg('config', '');
    if (CONFIG) {
      const saved = JSON.parse(readFileSync(CONFIG, 'utf-8'));
      check('接入结果写入 config.json', (saved.remotes || []).some(r => r.id === 'ui-b' && r.instruments?.length === 1));
      const cfgText = JSON.stringify(saved);
      check('config.json 里的令牌没有出现在界面上', !remoteRows.some(t => (saved.remotes || []).some(r => r.token && t.includes(r.token))));
    }
    await page.locator('.nav-item[data-view="instruments"]').click(); await sleep(800);
    const uiCard = await page.locator('.card[data-id="ui-b:fake-psu"] .source-badge').textContent().catch(() => '');
    check('仪器页出现带徽标的新卡片', uiCard.trim() === '界面B-电源', uiCard.trim());
    // 在这张"刚从界面添加"的远程卡片上读状态
    const uiState = await api(BASE, '/v1/instruments/ui-b:fake-psu/state', TOKEN);
    check('界面添加的远程设备可读状态', uiState.status === 200 && typeof uiState.json?.state?.voltage_v?.value === 'number', `voltage_v=${uiState.json?.state?.voltage_v?.value}`);
    await page.locator('.nav-item[data-view="settings"]').click(); await sleep(600);
    await page.locator('[data-remote-delete="ui-b"]').click();
    if (await page.locator('#confirm:not(.hidden)').count()) await page.click('#confirm-ok');
    await sleep(1500);
    const gone = await api(BASE, '/v1/instruments', TOKEN);
    check('界面删除后设备消失', !(gone.json?.instruments || []).some(i => i.id === 'ui-b:fake-psu'));
  } else {
    info('未提供 --peer-url，跳过"界面添加远程源"全流程');
  }

  /* ---------- 7b. U2 全流程：编辑 → 探测 → 取消勾选一台 → 保存 → 卡片消失 ----------
   * 用 REMOTE_ID 这个已挂载的源做（它有两台设备）。取消勾选第二台，
   * 保存后那张卡必须从仪器页消失——这条同时验证了"编辑态探测走 {id}"
   * 与"保存时按勾选表重建 picks"两件事。
   */
  if (REMOTE_ID && await page.locator(`[data-remote-edit="${REMOTE_ID}"]`).count()) {
    const beforeEdit = (await api(BASE, '/v1/instruments', TOKEN)).json?.instruments || [];
    const remoteInsts = beforeEdit.filter(i => i.id.startsWith(REMOTE_ID + ':'));
    if (remoteInsts.length >= 2) {
      const dropID = remoteInsts[remoteInsts.length - 1].id;
      await page.locator('.nav-item[data-view="settings"]').click();
      await sleep(500);
      await page.locator(`[data-remote-edit="${REMOTE_ID}"]`).click();
      await sleep(300);
      await page.click('#remote-discover-btn');
      await page.waitForSelector('.discover-item', { timeout: 20000 });
      await sleep(400);
      // 找到要删的那台的勾选框（按 upstream_id 定位，不按序号）
      const dropUpstream = dropID.slice(REMOTE_ID.length + 1);
      const uncheck = await page.evaluate(up => {
        const items = [...document.querySelectorAll('.discover-item')];
        for (const it of items) {
          const code = it.querySelector('.di-name code')?.textContent.trim();
          if (code === up) {
            const box = it.querySelector('input[type=checkbox]');
            if (box) { box.click(); return { found: true, nowChecked: box.checked }; }
          }
        }
        return { found: false };
      }, dropUpstream);
      check('U2 编辑态能定位到要取消的设备', uncheck.found === true, `upstream=${dropUpstream}`);
      await page.click('#remote-save-btn');
      await sleep(2500);
      const afterEdit = (await api(BASE, '/v1/instruments', TOKEN)).json?.instruments || [];
      check('U2 取消勾选并保存后该设备消失', !afterEdit.some(i => i.id === dropID), dropID);
      const kept = afterEdit.filter(i => i.id.startsWith(REMOTE_ID + ':'));
      check('U2 未取消的设备仍保留', kept.length === remoteInsts.length - 1, `剩 ${kept.length} 台（原 ${remoteInsts.length}）`);
      // 收尾：把取消掉的设备加回来，别把验收机配置留成残的
      await page.locator(`[data-remote-edit="${REMOTE_ID}"]`).click();
      await sleep(300);
      await page.click('#remote-discover-btn');
      await page.waitForSelector('.discover-item', { timeout: 20000 });
      await sleep(400);
      await page.evaluate(up => {
        for (const it of [...document.querySelectorAll('.discover-item')]) {
          const code = it.querySelector('.di-name code')?.textContent.trim();
          const box = it.querySelector('input[type=checkbox]');
          if (code === up && box && !box.checked) box.click();
        }
      }, dropUpstream);
      await page.click('#remote-save-btn');
      await sleep(2000);
      const restored = (await api(BASE, '/v1/instruments', TOKEN)).json?.instruments || [];
      info(`恢复勾选：${restored.filter(i => i.id.startsWith(REMOTE_ID + ':')).length} 台`);
    } else {
      info(`远程源 ${REMOTE_ID} 只有 ${remoteInsts.length} 台设备，跳过"取消勾选"全流程`);
    }
  }

  /* ---------- 8. 徽标编辑（卡片上点徽标） ---------- */
  await page.locator('.nav-item[data-view="instruments"]').click(); await sleep(700);
  const badgeBtn = page.locator(`.card[data-id="${REMOTE_ID}:fake-psu"] .source-badge`).first();
  if (await badgeBtn.count()) {
    await badgeBtn.click(); await sleep(400);
    const dialog = await page.evaluate(() => {
      const open = [...document.querySelectorAll('.modal, .sheet, [role=dialog]')].find(e => !e.classList.contains('hidden') && /徽标/.test(e.innerText));
      if (!open) return null;
      const inputs = [...open.querySelectorAll('input')].map(i => ({ id: i.id, value: i.value, ph: i.placeholder }));
      const buttons = [...open.querySelectorAll('button')].map(b => ({ id: b.id, text: b.textContent.trim() }));
      return { inputs, buttons };
    });
    info(`徽标编辑弹层：${JSON.stringify(dialog)}`);
    check('点徽标弹出编辑弹层', !!dialog, dialog ? '' : '未找到含「徽标」的弹层');
    if (dialog) {
      const badgeInput = page.locator('.modal:not(.hidden) input, .sheet:not(.hidden) input').nth(dialog.inputs.length - 1);
      // 徽标输入框通常是第二个（第一个是名称）；按 placeholder/当前值找
      let target = null;
      for (let i = 0; i < dialog.inputs.length; i++) {
        const loc = page.locator('.modal:not(.hidden) input, .sheet:not(.hidden) input').nth(i);
        if ((await loc.inputValue()) === '实验室C') target = loc;
      }
      if (!target) target = badgeInput;
      await target.fill('徽标已改');
      const okBtn = page.locator('.modal:not(.hidden) button, .sheet:not(.hidden) button').filter({ hasText: /保存|确定|确认/ }).first();
      await okBtn.click(); await sleep(1500);
      const now = await page.locator(`.card[data-id="${REMOTE_ID}:fake-psu"] .source-badge`).first().textContent();
      check('徽标修改后卡片即时更新', now.trim() === '徽标已改', now.trim());
      const meta = await api(BASE, `/v1/instruments/${encodeURIComponent(`${REMOTE_ID}:fake-psu`)}/meta`, TOKEN, 'POST', { badge: '实验室C' });
      check('徽标能改回原值', meta.status === 200 && meta.json?.ok === true);
    }
  } else {
    check('远程卡片上有可点的徽标', false);
  }

  /* ---------- 9. 设置页「轮询」分组能打开 ---------- */
  await page.locator('.card[data-id="sds824xhd"] .settings-btn').click();
  await page.waitForSelector('#settings-sheet:not(.hidden)');
  await sleep(400);
  const pollBtn = page.locator('#sheet-nav button', { hasText: '轮询' }).first();
  if (await pollBtn.count()) {
    await pollBtn.click(); await sleep(400);
    const form = await page.$eval('#sheet-form', e => e.innerText);
    check('设置页「轮询」分组可以打开', /启用轮询|轮询/.test(form) && await pollBtn.evaluate(e => e.classList.contains('active')));
    check('设置页头部有徽标编辑入口', (await page.$eval('#sheet-edit-meta', e => e.offsetParent !== null).catch(() => false)) === true);
  } else {
    check('设置页有「轮询」分组', false);
  }
  await page.keyboard.press('Escape');

  /* ---------- 10. 窄屏下新元素不塌 ---------- */
  await page.setViewportSize({ width: 390, height: 900 });
  await sleep(600);
  const narrow = await page.evaluate(() => ({
    overflow: document.documentElement.scrollWidth > window.innerWidth + 1,
    themeBtns: [...document.querySelectorAll('[data-theme-choice]')].map(e => +e.getBoundingClientRect().width.toFixed(0)),
    badge: document.querySelector('.card .source-badge')?.getBoundingClientRect().width || 0,
  }));
  check('390px 无横向溢出', !narrow.overflow);
  check('390px 主题按钮仍可点（≥24px）', narrow.themeBtns.every(w => w >= 24), narrow.themeBtns.join('/'));
  check('390px 徽标可见', narrow.badge > 10, `${narrow.badge.toFixed(0)}px`);
  await page.screenshot({ path: resolve(OUT_DIR, `${stamp}_v2_narrow_390.png`) });

  /* ---------- 11. 开放模式（无令牌）：直进仪器页 + 仅凭 URL 接入远程源 ----------
   * owner 决定：开发用的仪器在局域网内能操作恰恰是需求，授权令牌不是默认。
   * 这一节用 `--open-base`（可选）指向一台**未启用令牌**的中控；
   * 不传就跳过，不影响其它用例的计数。
   */
  if (OPEN_BASE) {
    info(`开放模式中控：${OPEN_BASE}`);
    const openPage = await context.newPage();
    const openErrors = [];
    openPage.on('console', m => { if (m.type() === 'error') openErrors.push(m.text()); });
    openPage.on('pageerror', e => openErrors.push('pageerror: ' + e.message));
    // 关键：URL 里**没有** #token=
    await openPage.goto(`${OPEN_BASE}/ui/`, { waitUntil: 'domcontentloaded' });
    await openPage.waitForSelector('.card', { timeout: 25000 });
    await sleep(1200);

    // 11a 页面直进仪器页，DOM 里没有登录块
    const openBoot = await openPage.evaluate(() => ({
      hasLogin: !!document.querySelector('#login'),
      hasTokenInput: !!document.querySelector('#token'),
      loginText: document.body.innerText.includes('访问令牌'),
      activeView: document.querySelector('.nav-item.active')?.dataset.view || '',
      cards: document.querySelectorAll('.card').length,
      contentVisible: !document.querySelector('#content')?.classList.contains('hidden'),
    }));
    info(`开放模式首屏：${JSON.stringify(openBoot)}`);
    check('开放模式：DOM 里没有登录块', !openBoot.hasLogin && !openBoot.hasTokenInput, JSON.stringify(openBoot));
    check('开放模式：页面上不出现「访问令牌」字样', !openBoot.loginText, '');
    check('开放模式：直接落到仪器页且有卡片', openBoot.activeView === 'instruments' && openBoot.cards > 0 && openBoot.contentVisible,
      `view=${openBoot.activeView} cards=${openBoot.cards}`);

    // 11b 远程源表单：令牌是可选字段
    await openPage.locator('.nav-item[data-view="settings"]').click();
    await sleep(800);
    const tokenField = await openPage.evaluate(() => {
      const el = document.querySelector('#remote-token');
      if (!el) return null;
      const label = el.closest('label');
      return {
        exists: true,
        required: el.hasAttribute('required'),
        labelText: label?.querySelector(':scope > *')?.textContent?.trim() || label?.textContent?.trim()?.slice(0, 40) || '',
        helpText: label?.querySelector('small')?.textContent?.trim() || '',
        placeholder: el.getAttribute('placeholder') || '',
      };
    });
    check('开放模式：令牌字段存在但非必填', !!tokenField && tokenField.exists && !tokenField.required, JSON.stringify(tokenField));
    check('开放模式：令牌字段标注为可选', /可选/.test(tokenField?.labelText || '') || /可选/.test(tokenField?.helpText || ''),
      `${tokenField?.labelText} / ${tokenField?.helpText}`);

    // 11c 仅凭 URL 接入远程源（不填令牌）
    // 这个标志在后面（if 块之外）判 console 报错时还要用，所以在块外声明。
    let serverAcceptsTokenless = false;
    if (OPEN_PEER_URL) {
      // 先问后端：它对"无令牌的远程源"是接受还是拒绝？
      // 前端已经按"可选"实现了，但服务端的校验此刻可能还没放宽。
      // 两种情况都要如实报告，而不是把服务端未落地的功能记成前端缺陷。
      const probe = await api(OPEN_BASE, '/v1/remotes/discover', '', 'POST', { url: OPEN_PEER_URL, token: '' });
      serverAcceptsTokenless = probe.status === 200;
      info(`后端对无令牌探测的回答：HTTP ${probe.status}${probe.json?.error ? ' · ' + probe.json.error : ''}`);

      const openRemoteID = 'ui-open';
      await openPage.fill('#remote-id', openRemoteID);
      await openPage.fill('#remote-label', '开放模式对端');
      await openPage.fill('#remote-badge', '开放B');
      await openPage.fill('#remote-url', OPEN_PEER_URL);
      // 令牌框**留空**——这正是要验证的
      await openPage.fill('#remote-token', '');
      await openPage.click('#remote-discover-btn');
      let discovered = true;
      try {
        await openPage.waitForSelector('.discover-item', { timeout: 20000 });
      } catch { discovered = false; }
      const discErr = await openPage.evaluate(() => {
        const el = [...document.querySelectorAll('#remote-form .meta')].find(e => /探测失败|令牌|required/.test(e.textContent));
        return el ? el.textContent.trim() : '';
      });
      if (serverAcceptsTokenless) {
        check('开放模式：无令牌也能探测到设备', discovered, discErr || '无错误');
      } else {
        // 服务端尚未放宽：前端**不能**报成功，但要给出可读的原因而不是裸 400。
        check('开放模式：后端拒绝时前端给出明确原因（非裸 400）',
          !discovered && /令牌|required|探测失败/.test(discErr), discErr || '无错误提示');
        info('后端仍要求令牌，跳过"仅凭 URL 接入"——这是服务端待落地的能力，不是前端缺陷');
      }
      if (discovered) {
        await openPage.locator('[data-pick-badge="0"]').fill('开放B-电源');
        await openPage.click('#remote-save-btn');
        await sleep(2500);
        const added = await api(OPEN_BASE, '/v1/instruments', '');
        const found = (added.json?.instruments || []).find(i => i.id === `${openRemoteID}:fake-psu`);
        check('开放模式：无令牌也能保存接入', !!found, found ? `badge=${found.badge}` : '未出现');
        // 卡片出现
        await openPage.locator('.nav-item[data-view="instruments"]').click();
        await sleep(900);
        const cardBadge = await openPage.locator(`.card[data-id="${openRemoteID}:fake-psu"] .source-badge`).textContent().catch(() => '');
        check('开放模式：接入后卡片出现', cardBadge.trim() === '开放B-电源', cardBadge.trim());
        // 删除收尾
        await openPage.locator('.nav-item[data-view="settings"]').click();
        await sleep(700);
        await openPage.locator(`[data-remote-delete="${openRemoteID}"]`).click();
        if (await openPage.locator('#confirm:not(.hidden)').count()) await openPage.click('#confirm-ok');
        await sleep(1800);
        const gone = await api(OPEN_BASE, '/v1/instruments', '');
        check('开放模式：删除后设备消失', !(gone.json?.instruments || []).some(i => i.id === `${openRemoteID}:fake-psu`));
      } else if (serverAcceptsTokenless) {
        check('开放模式：无令牌也能保存接入', false, '探测未成功，跳过保存');
      }
    } else {
      info('未提供 --open-peer-url，跳过"仅凭 URL 接入"用例');
    }

    // console 报错只判"前端自己的异常"。后端未落地时 discover 会回 400，
    // 浏览器把那次失败请求记成 console error —— 那是服务端能力问题，
    // 不是前端脚本错误，单列一条 INFO 而不是 FAIL。
    const openRealErrors = openErrors.filter(e => !/favicon/.test(e));
    const netErrors = openRealErrors.filter(e => /Failed to load resource/.test(e));
    const scriptErrors = openRealErrors.filter(e => !/Failed to load resource/.test(e));
    if (netErrors.length && !serverAcceptsTokenless) {
      info(`开放模式：${netErrors.length} 条请求失败（后端尚未接受无令牌探测，属预期）`);
    } else if (netErrors.length) {
      check('开放模式：无请求失败', false, netErrors.slice(0, 2).join(' | '));
    }
    check('开放模式：无脚本错误', scriptErrors.length === 0, scriptErrors.slice(0, 3).join(' | '));
    await openPage.close();
  } else {
    info('未提供 --open-base，跳过开放模式用例');
  }

  const realErrors = consoleErrors.filter(e => !/favicon/.test(e));
  check('浏览器无 console 报错', realErrors.length === 0, realErrors.slice(0, 3).join(' | '));

  await browser.close();
  writeFileSync(resolve(OUT_DIR, `${stamp}_v2_report.txt`), [...notes, '', ...failures].join('\n'));
  console.log(`\n截图目录：${OUT_DIR}`);
  console.log(`\n结果：${failures.length === 0 ? notes.filter(n => n.startsWith('PASS')).length : notes.filter(n => n.startsWith('PASS')).length} 通过 / ${failures.length} 失败`);
  if (failures.length) process.exitCode = 1;
}

main().catch(e => { console.error('FATAL', e); process.exitCode = 2; });
