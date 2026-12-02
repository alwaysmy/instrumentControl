# InstrumentHub V2：对等中控联邦、性能与 UI 设计规范及实施计划

> 日期：2026-12-01  
> 状态：已对齐，规划冻结（待统一实施，当前未改代码）  
> 关联：`docs/architecture/20261130-instrument-hub-v2-plan.md`、`docs/architecture/20261116-magpie-agent-design.md`、`TEST_SCRIPTS/instrument_console/verify_console_contrast.py`

---

## 一、核心心智模型对齐（对等中控 + 内置远程源）

1. **插件 vs 中控本体 vs UI 的职责边界**
   - **插件（Plugin）**：是为了提供某类物理仪器底层通信与协议接入能力的“接入点”。同类型仪器只需一个插件，通过配置参数可以实例化多台仪器。
   - **中控本体（Hub）**：是给 Agent 和上层调用的**统一转发与管理台**。负责汇总仪器能力表、路由命令、管理状态/事件与占用记录。
   - **Web UI & 托盘桌面端**：主要服务于**人类**，方便直观检查状态、查看实时波形、调整参数以及在配置阶段管理本地仪器与远程中控源；Agent 则走 REST / SSE 推送 / MCP 查询与操作。

2. **远程中控接入 = 中控本体的内置多仪器提供方（不做成外部插件）**
   - 引入另一个正在运行的 `InstrumentHub` URL，本质上是接入一个“已经做好底层适配、内部包含多台现成仪器的特殊仪器源”。
   - 这项能力直接作为**中控本体的内置能力**（不拆成外部 worker 插件，避免过度解耦），在内部把勾选导入的每台远程仪器实例化为一个与本地插件同级的 `Runtime`（其 `ReadState` / `Execute` 实现是向远程中控转发 HTTP 请求）。
   - 每个中控既可以挂 `0..M` 台本地插件仪器，也可以同时挂载 `0..N` 个远程中控源。

3. **支持级联索引 + 导入时可视化层级勾选（不做复杂防环机制）**
   - **不限制“只能索引对方的本地设备”**，允许级联索引（例如 C 挂了 B，A 挂 B 时也能看到 B 上的 C 设备）。
   - 添加远程中控是**低频、几乎一次性的配置期动作**，设备天然带有来源层级信息（例如 `本地` vs `TS-ASTATION` vs `Lab-B / TS-ASTATION`）。
   - 在引入远程中控时，先**探测（Discover）**拉出对方当前的全部设备清单（展示每台设备的名称、ID、来源层级、在线状态），由**用户在配置界面勾选要导入哪些设备**。在配置阶段由人一眼看清层级并勾选，不堆砌复杂图论防环代码。

4. **UI 来源徽标（Badge）支持用户自定义编辑**
   - 默认值：本地设备默认徽标为 `本地`（或配置文件的 `node_label`），远程中控导入的设备默认继承该远程源的 `badge`（默认等于远程源名称，如 `TS-ASTATION`）。
   - 用户可编辑：无论是本地设备、整个远程中控源，还是某台具体导入的仪器，用户都可以自定义其显示的徽标字样。

---

## 二、软件性能、事件流架构与 UI 设计规范（新增）

### 2.1 事件系统性能铁律与“人机分离”设计（解决事件页巨卡问题）

#### 根因剖析（参考截图 `operation.completed · sds824xhd`）
当前实现存在三层严重的性能与设计缺陷：
1. **后端事件载荷未裁剪（大块采样数据涌入事件表与 SSE）**：
   - `sds824xhd.waveform` 每次刷新（每 500ms 读 4 个通道）都会走 `Hub.Execute()`，将包含 **1296~2400 个 `float64` 的 `volts` 完整数组**原样写入 SQLite `events` 表、`audit` 表、`requests` 表，并通过 SSE 广播给所有客户端。
   - 波形流开启 1 分钟就会向 SQLite 和 SSE 倾倒上百条各数十 KB 的 JSON。
2. **前端 DOM 爆炸**：
   - `app.js` 的 `renderEvents()` 将最近 200 条事件直接 `JSON.stringify(e.payload || {}, null, 2)` 塞进 `<pre>`；200 条事件 × 1296 行浮点数 = **二十多万行文本在单个 `<pre>` 列表中反复全量 `innerHTML` 重绘**，且每 500ms 收到一条新 SSE 事件就触发一次全量重排，必然导致浏览器主线程假死。
3. **受众错位（把给机器的原始报文丢给人类看）**：
   - Web UI 的「事件」页是**给人看的**，人只需要看高信噪比的一行摘要（谁、在什么时间、对哪台仪器做了什么、状态从什么变成了什么）；
   - Agent 才通过 SSE 推送或 `/v1/events/resume` 结构化查询来消费状态变更事件。

#### 设计规范与改造方案

1. **铁律 1：高频数据流（Stream / Bulk Data）与控制事件流（Control & State Events）分离**
   - 凡是高频采样或大体积二进制/数组返回的操作（如 `waveform` 波形流、`screenshot_*` 截图、`read_burst` 大批量采样）：
     - **不进入常规控制事件广播**（或仅在状态发生实质切换时发摘要，高频帧刷新不写 `events` 表、不推 SSE）；
     - **哪怕记审计或事件，严禁把大数组（如 `volts`、`png_base64`、`readings`）写进 `Event.Payload` 和 `Audit`**——后端内置 `summarizeResultForEvent(result)`：遇到长度 `> 16` 的数组或长字符串，自动折叠为摘要元数据（例如 `volts: "[1296 points, min=-0.0010V, max=0.0167V]"`）。
2. **铁律 2：UI 事件页“给人看摘要，按需看详情”**
   - **默认单行结构化摘要**（不再裸打 JSON）：
     - 时间 | 来源徽标（`human` / `agent` / `poll` / `system`） | 仪器名称 | 人类可读的一句话摘要（例如：`设定电压 → 5.000 V (回读 4.999 V)`、`获取独占租约 (local, TTL 300s)`、`单次读数 → 9.999974 V`）。
   - **折叠/降噪高频无变化操作**：对于 `changes: []` 的纯读取操作，默认折叠或提供「仅看状态变更 / 写操作 / 异常」过滤开关（默认隐藏无状态变化的轮询与流读取）。
   - **按需展开详情**：点击某一行才懒加载展开格式化后的精简键值对，绝不在列表渲染时一次性生成几百个 `<pre>`。
3. **铁律 3：前端渲染性能预算**
   - SSE `onmessage` 更新采用增量插入或 `requestAnimationFrame` 节流（合并 100ms 内的多次事件只渲染一次），禁止高频 `innerHTML` 全表重建。

---

### 2.2 借鉴 Magpie 的架构与交互设计规范

对照 `docs/architecture/20261116-magpie-agent-design.md` 与 Magpie 的核心理念，在 V2 中落实以下 4 条规范：

1. **显式调用归属与身份透传（Explicit Attribution）**
   - 区分 `human`（UI 面板点击）、`agent:<app-or-session>`（Agent 调用）、`poll`（后台轮询）、`remote:<node>`（跨中控转发）。
   - 在卡片占用徽标和事件摘要上用不同语义色标识操作来源（如 `--human` 紫色、`--agent` 蓝色、`--poll` 青色），一眼看清“是谁刚才动了这台仪器”。
2. **当前工作集优先于全集（Working Set / Active First）**
   - 当挂载了多个远程中控后，全网可能有十几台仪器，但当前实验只用到其中 2~3 台。
   - 借鉴 Magpie 与旧 Console 的“工作集”理念：支持在「仪器」页按**来源分组/筛选**（`全部` / `本地` / `TS-ASTATION` / `当前占用或关注`），并可一键隐藏未连接的设备或未勾选关注的设备。
3. **菜单栏（托盘）、桌面窗口与 Web / CLI 共用同一份运行时状态**
   - 托盘菜单不是静态摆设，而是直接反映当前运行态（在线仪器数、当前活跃租约数、一键紧急释放全部软件租约、打开仪器面板/配置页）。
4. **UI 不靠长篇说明文字解释自身**
   - 用卡片头部徽标、读写控件形态、质量角标（`推算`/`过期`/`未知`）和来源色块表达语义；只在危险确认弹窗与受阻提示中保留简短的操作契约。

---

### 2.3 暗色 / 亮色主题切换规范（Dark / Light / System Theme）

1. **三态主题切换器**
   - 在侧边栏底部（或顶栏工具区）提供主题切换按钮：**`跟随系统 (System)` / `暗色 (Dark)` / `亮色 (Light)`**，状态持久化在 `localStorage.getItem('ih-theme')`，并在 `<html data-theme="dark|light">` 上设置属性。
2. **配色 Token 与对比度硬指标（复用 `verify_console_contrast.py` 验收标准）**
   - 严格沿用本仓在 `instrument_console` 中经过真机与离线脚本验证过的双主题 Token 体系：
     - **文字可读性（WCAG 2.1 AA）**：`--fg`、`--fg-muted`、`--fg-dim` 及直接做文字的状态色（`--ok`/`--warn`/`--err`/`--accent`）对 `--bg` 的对比度 **≥ 4.5:1**。
     - **表面层次（CIE L* 感知亮度差）**：浮起面 `--panel` / `--raised` 与底色 `--bg` 的 L* 差 **≥ 4.0**；下沉面（输入框/画布底）L* 差 **≥ 3.0**；浅色主题下卡片辅以微投影 `0 1px 2px rgba(31, 35, 40, .07)` 防止低对比度显示器上边界消失。
   - **Canvas 动态适配**：示波器波形画布与趋势图在绘制时读取当前主题的 CSS 变量（网格线、坐标轴文字、底色随亮/暗主题实时切换，通道波形曲线在亮色主题下自动加深明度以保证对比度）。

---

### 2.4 托盘桌面应用（mygo）现状核查与完善规范

#### 现状说明：托盘代码已经写了，但之前验证时一直用 `--headless` 启动
- 在 `instrument_hub/cmd/instrument-hub/main.go`（第 156~265 行）中，**已经基于 `github.com/egoist/mygo` 实现了 `runGUI()`**：
  - 包含单实例锁 `RequestSingleInstanceLock()`；
  - 系统托盘图标 `mygo.NewTray()` 与托盘右键菜单（`打开仪器面板`、`配置`、`退出 InstrumentHub`）；
  - 桌面 WebView2 窗口 `mygo.NewWindow()`（尺寸 `1180×760`，自动携带 `#token=` 免输密码登录）；
  - 拦截窗口关闭按钮 `win.OnClose`：点 `×` 只是 `win.Hide()` 退到系统托盘后台常驻，不会误杀服务；点托盘菜单的「退出」才真正 `Shutdown`。
- **为什么你一直只看到 WebUI**：因为前几轮我在命令行启动服务做自动化测试时，传了 `--headless` 参数（`instrument-hub.exe --headless`），跳过了 `runGUI()`。

#### 托盘应用的待完善项（纳入本次计划）
1. **Windows GUI 子系统编译（去掉黑框控制台窗口）**：
   - 桌面版构建时加上 `-ldflags="-H=windowsgui"`（或提供 `instrument-hub-gui.exe` / 默认无控制台窗口，带 `--headless` 时写日志文件），避免双击启动托盘应用时桌面上永远挂着一个关不掉的 `cmd` 黑框。
2. **托盘菜单动作与状态增强**：
   - 点击托盘「配置」菜单项时，不仅 `win.Show()`，还要让窗口导航到 `#view=settings`（打开配置视图）；
   - 增加「在默认浏览器中打开」菜单项；
   - 托盘 `ToolTip` 动态显示当前监听端口与在线设备概况（如 `InstrumentHub (127.0.0.1:18766 · 5 台在线)`）；
   - 窗口 `BackgroundColor` 与当前暗/亮主题同步，避免亮色模式下启动闪黑屏。

---

## 三、分步实施计划（Checklist）

> 说明：当前仅制定计划并冻结文档，**暂不修改代码**。后续按以下 5 个独立工作包（Work Packages）依次或交由指定模型执行：

### WP1：对等中控配置与内置多远程源（Backend Core）
- [ ] **1.1 重构 `internal/config/config.go`**：
  - 移除单一互斥的 `Remote *RemoteConfig` 及 `internal/remote/` 整站反向代理包；
  - 新增 `NodeLabel string`、`InstrumentConfig.Badge string`、`Remotes []RemoteHubConfig`（含 `ID`、`Label`、`Badge`、`URL`、`Token`、`Enabled`、`Instruments []RemoteInstrumentPick`）。
- [ ] **1.2 内置远程设备 Runtime（`internal/hub/remote_runtime.go`）**：
  - 实现 `DiscoverRemote(ctx, url, token)`：拉取远程 `/health` 与 `/v1/instruments`，计算每台设备的来源层级 `hierarchy`；
  - 实现 `remoteInstrumentRuntime`：将勾选的远程设备挂载为 `<remote_id>:<upstream_id>`，转发 `ReadState`、`Execute`（含波形流）、`Acquire/Release/Heartbeat` 租约与 `/v1/poll`；
  - 后台订阅远程中控 SSE `/v1/events/stream`，将远程状态变更事件加上 `<remote_id>:` 前缀汇入本机事件流。
- [ ] **1.3 暴露远程源管理与元数据编辑 REST API（`internal/server/server.go`）**：
  - `POST /v1/remotes/discover`（探测并列出可勾选设备与层级）；
  - `GET / POST / DELETE /v1/remotes`（增删改远程中控源并热加载 `runtimes`）；
  - `POST /v1/instruments/{id}/meta`（修改本地或远程设备的 `label` 与 `badge` 并持久化到 `config.json`）。

### WP2：事件系统性能治理与 UI 摘要化（Performance & Events）
- [ ] **2.1 后端事件载荷裁剪与流过滤（`internal/hub/hub.go`）**：
  - `waveform`、`screenshot_*` 等高频只读/流式采集操作不写入 `events` 表、不触发 SSE 全网广播；
  - 实现 `summarizePayload(result)`：所有写入 `events` / `audit` 的结果自动裁剪大数组（`>16` 项）与长字节串，只保留统计摘要（点数、极值、字节长度）。
- [ ] **2.2 前端事件页重构（`internal/server/web/app.js`）**：
  - 废除 `<pre>${JSON.stringify(payload, null, 2)}</pre>` 全量倾倒；
  - 改为单行高信噪比摘要（时间 + 来源语义标签 + 仪器徽标与名称 + 变更摘要，如 `voltage_v: 0 → 5 V`），点击行才按需展开详情；
  - 增加过滤器（`全部` / `仅状态变更与写操作` / `仅异常`）与 `requestAnimationFrame` 渲染节流。

### WP3：前端「远程中控级联勾选」与「可编辑来源徽标」（Frontend Federation UI）
- [ ] **3.1 卡片来源徽标与筛选栏**：
  - 每张卡片头部渲染来源徽标（如 `[本地]`、`[TS-ASTATION]`），区分本地/远程色调，悬停显示完整层级链；
  - 点击徽标可原地弹窗修改徽标字样（调 `POST /v1/instruments/{id}/meta`）；
  - 顶栏增加按来源快速筛选（`全部` / `本地` / 各远程中控 / `当前占用`）。
- [ ] **3.2 配置页「远程中控源」可视化面板**：
  - 支持填入 `URL + Token + 默认徽标` → 点「探测设备」→ 展示带层级（`hierarchy`）和在线状态的设备勾选表（支持按设备单独改徽标）→ 点「保存并接入」热生效。

### WP4：暗色 / 亮色主题切换与对比度验收（Theme & Design System）
- [ ] **4.1 双主题 CSS 变量与切换器（`app.css` / `index.html` / `app.js`）**：
  - 补齐 `:root[data-theme="dark"]` 与 `:root[data-theme="light"]`（及 `@media (prefers-color-scheme: light)`）完整 Token；
  - 侧边栏底部加入 `暗色 / 亮色 / 跟随系统` 切换控件；
  - `drawWaveform` 与 `drawChart` 读取当前主题配色绘制网格与文字。
- [ ] **4.2 对比度自动化校验**：
  - 将 `verify_console_contrast.py` 扩展支持 `instrument_hub/internal/server/web/app.css`，确保暗/亮两套主题全部通过 WCAG AA (`≥4.5:1`) 与 CIE L* (`≥4.0 / ≥3.0`) 断言。

### WP5：mygo 托盘桌面端完善与 TS-ASTATION 3458A 联调验收（Tray & Live Verification）
- [ ] **5.1 托盘应用打磨（`cmd/instrument-hub/main.go` & `build.ps1`）**：
  - 托盘「配置」菜单直接跳 `#view=settings`，增加「在浏览器中打开」菜单项；
  - `build.ps1` 产出带托盘 GUI 的主程序，并验证双击启动托盘图标、窗口隐藏到托盘与托盘退出生命周期。
- [ ] **5.2 TS-ASTATION 3458A 远程中控接入实测**：
  - `TS-ASTATION` 监听 `0.0.0.0:8795` 直管 `hp3458a`；
  - 本机 `18766` 移除本地离线 `hp3458a`，通过 `remotes` 勾选接入 `TS-ASTATION` 的 `hp3458a`；
  - 验证本机 UI 上 `[TS-ASTATION] HP/Keysight 3458A` 显示**在线**、读数与配置转发正常、事件页流畅不卡顿。
