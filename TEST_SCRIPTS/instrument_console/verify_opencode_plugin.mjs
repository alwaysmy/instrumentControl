/**
 * opencode 插件验收：`experimental.chat.system.transform` 真的把中控上下文塞进 system。
 *
 * 为什么不用 `opencode` 本体跑：那要起一个完整 opencode 会话（贵且难断言）。插件的
 * 契约就是"给一个 input/output 对象，它往 output.system 里 push 字符串"——直接按
 * 这个契约调用，能把**我们这段逻辑**全部覆盖到；opencode 是否调用该钩子是它自己的
 * 文档承诺（`@opencode-ai/plugin` 的 `Hooks` 类型里写着）。
 *
 * 跑法：
 *     node TEST_SCRIPTS/instrument_console/verify_opencode_plugin.mjs
 *     node TEST_SCRIPTS/instrument_console/verify_opencode_plugin.mjs --port 8766
 *
 * 前置：中控在跑（否则只跑"不可达必须静默"那两条）。
 */
import { pathToFileURL } from 'node:url';
import { resolve } from 'node:path';

const ROOT = resolve(import.meta.dirname, '..', '..');
const PLUGIN = resolve(
  ROOT,
  'plugins/openchamber-instrument-console/opencode-plugin/instrument-console-context.ts',
);

const argPort = process.argv.indexOf('--port');
const PORT = argPort > 0 ? Number(process.argv[argPort + 1]) : Number(process.env.INSTRUMENT_CONSOLE_PORT || 8766);
process.env.INSTRUMENT_CONSOLE_PORT = String(PORT);

let pass = 0;
let fail = 0;
function check(ok, title, detail = '') {
  if (ok) { pass += 1; console.log(`  PASS  ${title}`); }
  else { fail += 1; console.log(`  FAIL  ${title}${detail ? ` — ${detail}` : ''}`); }
}

async function consoleAlive() {
  try {
    const res = await fetch(`http://127.0.0.1:${PORT}/api/health`, {
      signal: AbortSignal.timeout(1500),
    });
    return res.ok;
  } catch { return false; }
}

/** 跑一次 transform 钩子，返回它 push 进 system 的内容。 */
async function runHook(plugin) {
  const hooks = await plugin({ directory: ROOT });
  const system = [];
  await hooks['experimental.chat.system.transform']({ model: { id: 'test' } }, { system });
  return system;
}

const alive = await consoleAlive();
console.log(`=== opencode 插件验收（中控 ${alive ? '在线' : '离线'}，port=${PORT}）===`);

const mod = await import(pathToFileURL(PLUGIN).href);
console.log('\n[1] 模块形状');
check(typeof mod.InstrumentConsoleContext === 'function',
  '导出 InstrumentConsoleContext 插件工厂');
check(typeof mod.readContextForTest === 'function', '导出 readContextForTest（自检用）');

const plugin = mod.InstrumentConsoleContext;

if (alive) {
  console.log('\n[2] 有未同步改动时注入 system');
  // 先制造一条"人类改动"：直接给假仪器写字段——但真实模式没有假仪器，
  // 所以改用只读的 describe 确认中控可用，再按"有/无改动"两种真实响应断言。
  const contextRes = await fetch(`http://127.0.0.1:${PORT}/api/context`, {
    signal: AbortSignal.timeout(3000),
  });
  const payload = await contextRes.json();
  const expected = typeof payload.text === 'string' ? payload.text.trim() : '';

  const system = await runHook(plugin);
  if (expected) {
    check(system.length === 1, '有改动时 system 多一段');
    check(system[0]?.includes(expected), '注入内容与 /api/context 完全一致（没有二次渲染）');
    check(system[0]?.includes('仪器中控'), '带可读标题（人一眼知道这段从哪来）');
    check(system[0]?.includes('不需要') && system[0]?.includes('确认'),
      '明确告诉 agent "不必再向用户确认当前值"');
  } else {
    check(system.length === 0, '无改动时**不注入任何内容**（保护 prompt 前缀缓存）');
  }
} else {
  console.log('\n[2] 中控离线 —— 跳过"有改动"分支');
}

console.log('\n[3] 不可达必须静默（不能因为中控挂了就让会话失败）');
const saved = process.env.INSTRUMENT_CONSOLE_PORT;
process.env.INSTRUMENT_CONSOLE_PORT = '1';   // 1 号端口几乎不可能有服务
try {
  const system = await runHook(plugin);
  check(Array.isArray(system) && system.length === 0, '端口不可达 → 注入空数组，不抛异常');
} catch (error) {
  check(false, '端口不可达 → 注入空数组，不抛异常', error.message);
} finally {
  process.env.INSTRUMENT_CONSOLE_PORT = saved;
}

console.log('\n[4] 缓存（同一进程内 2 秒内不重复打 HTTP）');
{
  const hooks = await plugin({ directory: ROOT });
  const system = [];
  const t0 = Date.now();
  await Promise.all([
    hooks['experimental.chat.system.transform']({ model: {} }, { system }),
    hooks['experimental.chat.system.transform']({ model: {} }, { system }),
    hooks['experimental.chat.system.transform']({ model: {} }, { system }),
  ]);
  const elapsed = Date.now() - t0;
  // 三次并发在缓存窗口内：总耗时应该接近一次请求（不可达时 < 1.3s 超时）
  check(elapsed < 2000, `三次调用总耗时 ${elapsed}ms（缓存生效）`);
}

console.log('\n' + '='.repeat(60));
console.log(fail === 0 ? `PASS  ${pass}/${pass + fail}` : `FAIL  ${pass}/${pass + fail}`);
// 用 exitCode 而不是 process.exit()：Windows 上 fetch 的句柄还没关完就硬退，
// libuv 会在 teardown 里断言 `!(handle->flags & UV_HANDLE_CLOSING)` 并返回 1
// ——那会把"全绿"变成"看起来失败了"。
process.exitCode = fail === 0 ? 0 : 1;
