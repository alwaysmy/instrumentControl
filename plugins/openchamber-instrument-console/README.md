# OpenChamber 适配层

把**同一个仪器中控**接进 OpenChamber。与 DSH 插件的关系：**共用 `instrument_console/`
的全部实现**，只替换这层适配——这正是"分层正确"的判据。

## 为什么这一层比 DSH 更薄

勘察结论（2026-11-09，`resources/app.asar` 39.9 MB + `app.asar.unpacked` + `web-dist`）：

| 能力 | DSH | OpenChamber |
|---|---|---|
| 通用 UI 插件 API | 有（Loader + `webServer` 路由 + 客户端槽位） | **没有**——只有 `@openchamber/web/server/lib/**` 服务端扩展（source-control / trackers / quota / tunnels）与 `built-in-extensions/registry.json`（`{version:1, extensions:[]}`）、opencode 插件（`.opencode/plugin/*.ts`） |
| 侧边栏 tab 类型 | 有（`sidebarRightTabs.register`） | **没有** |
| 浏览器面板 | — | 有（`browser-panel-preload.cjs`，可加载任意 URL） |
| MCP 客户端 | 有（`dsh-mcp-client`） | 有（opencode 的 `mcp` 配置，**已注册 `instrument`** 指向 `mcp_instruments/server.py`） |

`web-dist` 是**静态构建产物**（改不了，改了也会被下次升级覆盖），所以"往 OpenChamber
里塞一个 React 面板"这条路不存在。

**因此 OpenChamber 侧的适配是"两个入口"，而不是"一份插件"**：

1. **UI 入口**：中控自带的 Web UI（`http://127.0.0.1:8766/ui/`）在 OpenChamber 的
   **浏览器面板**里打开——同机、同用户、同一个中控进程，看到的是同一份状态。
2. **agent 入口**：opencode 的 `instrument` MCP 服务器（**已注册**）→
   `mcp_instruments/server.py` → `console_bridge` 镜像 → 中控。agent 的每次写操作
   都会让浏览器面板里的值变，**不需要任何 OpenChamber 专属代码**。

## 用法

```powershell
# 1. 确保中控在跑（幂等；没跑就起）
pwsh -File instrument_console\run_console.ps1 start

# 2. 在 OpenChamber 的浏览器面板里打开（脚本会打印地址并尝试直接打开）
pwsh -File plugins\openchamber-instrument-console\open.ps1

# 3. 只想确认状态
pwsh -File plugins\openchamber-instrument-console\open.ps1 -Status
```

## 与 DSH 侧的差异（**只有这些**）

| | DSH | OpenChamber |
|---|---|---|
| UI 怎么进宿主 | 插件注册右侧边栏 tab 类型，**iframe + host 代理**（同源） | 浏览器面板直接加载中控 URL（**跨源**，所以中控的写操作需要把面板来源加进 `INSTRUMENT_CONSOLE_ALLOWED_ORIGINS`） |
| 人类改动怎么进 agent 上下文 | `systemPrompt.section` 注入（每 5s 拉 `/api/context` 缓存） | opencode 侧同样能读 `/api/context`（见下） |
| 契约发现 | `/instrument-console/health` 探针 | 直接 `GET /api/health` |

### ⚠ 跨源写操作

中控**刻意不发 CORS 头**（任何网页都能 `fetch` 本机端口 = 把仪器交给任何被访问的网站）。
浏览器面板里加载的页面是**跨源**的，所以：

```powershell
# 把 OpenChamber 前端的来源加进白名单（逗号分隔；重启中控生效）
$env:INSTRUMENT_CONSOLE_ALLOWED_ORIGINS = 'http://127.0.0.1:3080'
```

**只读**（看状态、看事件）不需要这一步。

### 人类改动进 agent 上下文

opencode 没有 DSH 那样的系统提示词注入点，但有两条等价路径：

1. **脚本/插件读**：`python -m instrument_console.client context` 返回待同步的人类改动；
2. **MCP 侧**：`mcp_instruments/console_bridge.py` 的 `ConsoleBridge.context()` 可直接
   被 opencode 插件调用。

**不要**在 OpenChamber 侧另写一份渲染逻辑——中控已经渲染好了（`GET /api/context`），
两份实现迟早漂移，而漂移的表现是"agent 看到的人和面板上的人不一样"，极难查。

## 待办

- [ ] opencode 插件（`.opencode/plugin/instrument-console-context.ts`）：在会话开始/工具
      调用前调 `ConsoleBridge.context()` 注入人类改动。**当前需要 opencode 插件 API 的
      确切形态**（先做一次最小验证再落码，别猜）。
- [ ] 确认浏览器面板能否接受 `?embed=1` 之外的参数（当前中控已支持嵌入模式）。

设计与取舍见 [`docs/architecture/20261109-instrument-console.md`](../../docs/architecture/20261109-instrument-console.md)。
