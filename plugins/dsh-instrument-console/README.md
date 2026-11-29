# dsh-instrument-console

DeepSeek Harness 侧边栏里的**仪器中控**标签页。适配层，不含仪器逻辑。

## 它是什么

一台机器上一个常驻的**仪器中控服务**（`instrument_console/`，Python 标准库），
所有 agent 与所有人共用同一份仪器状态。本插件把它的面板放进 DSH 的右侧边栏：

* **右侧边栏 tab 类型** `instrument-console`，`multiple: true`——拆分侧边栏后每个
  pane 可以盯一台不同的仪器；
* **人类操作进入 agent 上下文**：面板上的改动渲染成系统提示词片段（没有改动时是
  空串，不产生任何 token 开销）；
* **同源 iframe**：面板是同一个页面（不是重写的第二份 UI）；
* **可选的 Agent 身份**：每个 Agent 用带 `x-dsh-session-id` 的 HTTP 客户端访问同一个
  instrument MCP 单例，工具名保持 `mcp__instrument__*` 不变。

## 装

```bash
# 仓库根目录
dsh plugin --profile web add "link:./plugins/dsh-instrument-console"
```

然后启动中控：

```bash
pwsh -File instrument_console/run_console.ps1 start     # 起服务
pwsh -File instrument_console/run_console.ps1 tray      # 挂托盘（可选）
```

> **需要重启 DSH 一次**：把插件加进 `dsh.profile.bundles` 是 profile 级变更，
> HMR 只重载 `cordis.patch.yml`，不会热加 Loader 条目。之后改本插件的代码（含
> `cordis.patch.yml` 与 client bundle）都会热加载。

## 配置

| 环境变量 | 默认 | 说明 |
|---|---|---|
| `INSTRUMENT_CONSOLE_URL` | `http://127.0.0.1:8766` | 中控地址（反代 / 远程实验台 / 多实例） |
| `INSTRUMENT_CONSOLE_REFRESH_MS` | `5000` | 上下文拉取间隔 |
| `INSTRUMENT_CONSOLE_DSH_AGENT_MCP` | 未设置（关闭） | 设为 `1` 才启用逐 Agent instrument MCP 身份适配 |
| `INSTRUMENT_CONSOLE_DSH_AGENT_MCP_URL` | `http://127.0.0.1:8765/mcp` | 共享 instrument MCP 单例地址 |

逐 Agent 适配**默认关闭**，避免安装面板插件就隐式增加 MCP 连接、改变既有工具路由。
启用后，插件在 `agent/created` 时通过官方 `agent.ctx.plugin(McpClient, config)` 挂载
Streamable HTTP 客户端，并固定请求头 `x-dsh-session-id: <agent.session.id>`。所有 Agent
仍连接同一个 MCP 服务进程，不会各起一份仪器服务。

Agent 作用域使用相同的 `serverName: instrument`，因此工具名不变，并由本作用域实现覆盖
全局旧工具。挂载前会屏蔽继承来的旧 `mcp__instrument__*`，防止连接失败时静默退回不带
session 的 stdio 路径。运行时缺少所需 API 或挂载失败只记录 warning，不影响中控代理与
面板；`/instrument-console/health` 的 `dshAgentMcp` 字段报告开关、状态、端点和 Agent
挂载计数。

开关由 **DSH Host 进程环境**读取。要启用，需在启动 DSH 前设置
`INSTRUMENT_CONSOLE_DSH_AGENT_MCP=1` 并重启 DSH；只对已经运行的进程修改仓库文件不会
改变该开关。适配覆盖启用时仍存活的 Agent，并监听之后创建的 Agent。

## 结构

```
lib/index.js           host：代理路由 + 提示词注入 + 健康探针
lib/agent-identity.js  可选的逐 Agent MCP session 身份适配
lib/client.js          浏览器：tab 类型 + 两个槽位
test/host.mjs          host 断言（mock ctx + 真 HTTP 服务）
test/client.mjs        浏览器断言（mock loader + React）
test/agent-identity.mjs 身份配置 / header / 幂等 / 降级（全 mock）
```

## 为什么这么薄

仪器的一切（规范、状态、轮询、审计、安全门）都在中控里。插件只做四件适配：
**代理**（同源）、**提示词注入**（人类改动 → agent 上下文）、**契约发现**（中控
在不在跑）、**可选的调用身份**（Agent session → MCP header）。

这条是"架构是否解耦"的可操作判据：**新增一个前端（OpenChamber / CLI）只应改动
适配层**。如果哪天本插件需要改 `instrument_console/core/`，说明分层错了。

设计与取舍见 [`docs/architecture/20261109-instrument-console.md`](../../docs/architecture/20261109-instrument-console.md)。

## 测试

```bash
node plugins/dsh-instrument-console/test/host.mjs
node plugins/dsh-instrument-console/test/client.mjs
node --test plugins/dsh-instrument-console/test/agent-identity.mjs
```

三套测试都不需要 DSH 运行时，也不需要仪器——可以在任何机器上跑。
