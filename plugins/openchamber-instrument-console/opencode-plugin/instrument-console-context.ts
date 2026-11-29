/**
 * opencode 插件：把**人类在中控面板上的改动**注入 agent 的系统提示词。
 *
 * 与 DSH 插件是同一件事的两个适配层：
 *
 *   DSH        systemPrompt.section  ← GET /api/context
 *   opencode   experimental.chat.system.transform  ← GET /api/context
 *
 * **渲染逻辑只有一份**（中控的 `core/context.py`）。这里刻意不做任何格式化——
 * 两份实现迟早漂移，而漂移的表现是"agent 看到的人和面板上的人不一样"，极难查。
 *
 * 三条纪律：
 *
 * 1. **不可达就静默**：中控没跑时这段不注入任何东西，也不报错。一个仪器中控挂掉
 *    不该让整个 agent 会话不可用。
 * 2. **空内容不注入**：中控在没有待同步改动时返回空串（保护 prompt 前缀缓存）。
 *    这里不能"补一句'暂无改动'"——那会每轮都改变 system 数组，把缓存全打掉。
 * 3. **短缓存**：每次 LLM 调用都会走这个钩子，2 秒缓存让连续调用不重复打 HTTP。
 */

import type { Plugin } from "@opencode-ai/plugin"

const DEFAULT_PORT = 8766
const CACHE_MS = 2000
const TIMEOUT_MS = 1200

type Cached = { text: string; at: number }

function consolePort(): number {
  const raw = process.env.INSTRUMENT_CONSOLE_PORT
  const parsed = raw ? Number.parseInt(raw, 10) : Number.NaN
  return Number.isFinite(parsed) && parsed > 0 ? parsed : DEFAULT_PORT
}

async function fetchContext(port: number, actor = ""): Promise<string> {
  const controller = new AbortController()
  const timer = setTimeout(() => controller.abort(), TIMEOUT_MS)
  const query = actor ? `?actor=${encodeURIComponent(actor)}` : ""
  try {
    const response = await fetch(`http://127.0.0.1:${port}/api/context${query}`, {
      signal: controller.signal,
      headers: { Accept: "application/json" },
    })
    if (!response.ok) return ""
    const payload = (await response.json()) as { text?: string }
    return typeof payload.text === "string" ? payload.text.trim() : ""
  } catch {
    // 中控不可达/超时：不注入、不报错。见文件头纪律 1。
    return ""
  } finally {
    clearTimeout(timer)
  }
}

export const InstrumentConsoleContext: Plugin = async ({ directory }) => {
  const port = consolePort()
  const cache = new Map<string, Cached>()
  const pending = new Map<string, Promise<string>>()

  async function contextText(actor: string): Promise<string> {
    const now = Date.now()
    const cached = cache.get(actor)
    if (cached && now - cached.at < CACHE_MS) return cached.text
    const running = pending.get(actor)
    if (running) return running
    const request = fetchContext(port, actor).then((text) => {
      cache.set(actor, { text, at: Date.now() })
      pending.delete(actor)
      return text
    }, () => {
      pending.delete(actor)
      return ""
    })
    pending.set(actor, request)
    return request
  }

  return {
    "experimental.chat.system.transform": async (input, output) => {
      const actor = input.sessionID ? `opencode:${input.sessionID}` : ""
      const text = await contextText(actor)
      if (!text) return
      output.system.push(
        [
          "## 仪器中控：人类在面板上做过的改动（尚未同步给你）",
          "",
          "以下是人类操作者在中控面板上直接改动的仪器状态。你已经拥有这些信息，",
          "**不需要**再向用户确认当前值；如果你要对同一台仪器写操作，请以这里为准。",
          "",
          text,
        ].join("\n"),
      )
    },
  }
}

/** 供自检脚本直接调用（opencode 不会用到）。 */
export async function readContextForTest(): Promise<string> {
  return fetchContext(consolePort())
}
