# InstrumentHub V2

跨 Agent 的独立仪器服务：Windows 托盘常驻（mygo）+ Go 控制平面 + 独立仪器 worker 插件。
桌面窗口与远程浏览器打开的是**同一个页面**。

## 运行

```bash
go run ./cmd/instrument-hub --headless --addr 127.0.0.1:8791 --home ./run/dev
```

打开 <http://127.0.0.1:8791/ui/>。**默认是开放模式**：没有登录、没有令牌，
局域网里能访问就能操作（开发用仪器的需求）。要加一道门再显式设 `token`。
不加 `--headless` 会打开 mygo 窗口 + 托盘图标；关窗口只是隐藏，托盘菜单退出。
桌面端构建与日志见 [`docs/desktop.md`](../docs/desktop.md)。

```bash
go test ./...          # 全部离线测试
```

```powershell
./build.ps1            # 宿主 + 全部插件 + visa-helper 一起编
```

> **改了卡片版面 / 字段 / 操作后，只编宿主是不够的。** 每台仪器是一个**独立进程**
> （`plugins/<id>/*.exe`），能力表由插件在 `initialize` 时返回。只重编
> `instrument-hub.exe` 会留下旧插件，UI 看到的还是旧能力——这个坑踩过一次
> （改完 fake-psu 小卡版面，界面纹丝不动，因为插件 exe 没重编）。用 `build.ps1`。

## 已接入的仪器

| 仪器 | 插件 | 通信 | 操作数 | 真机验证 |
|---|---|---|---|---|
| Keysight 34465A 六位半万用表 | `dmm34465a` | 裸 TCP 5025 | 13 | ✅ 配置写入闭环，收尾零差异 |
| Siglent SDG2122X 双通道信号源 | `sdg2122x` | VXI-11（原生 helper） | 10 | ✅ 含输出开关/负载校验 |
| Siglent SDS824X HD 四通道示波器 | `sds824xhd` | VXI-11（原生 helper） | 21 | ✅ 含整屏截图（1024×600 BMP） |
| HP/Keysight 3458A 八位半 | `hp3458a` | GPIB（Keysight VISA） | 11 | ✅ 远程机 TS-ASTATION 真机：读数 9.999974668 V，收尾零漂移 |
| Fake PSU（回归用） | `fake-psu` | 无 | 4 | — |

**离线设备不会拖垮服务**：插件进程照常启动并自报完整能力表（UI 能看到它支持什么），
只是状态字段全部 `unknown` 并带上具体原因。这是刻意的——一台仪器没上电是常态。

## 插件能力如何定义

**能力表由插件代码在 `initialize` 时返回**，`plugin.json` 只声明身份与入口。
好处是能力定义只有一份真源，不会出现"JSON 里写了、代码里没实现"的漂移。

```go
plugin.Manifest{
    ID: "dmm34465a", Version: "0.3.0", APIVersion: "1",
    Transports: []string{"raw_tcp", "visa"},   // 支持哪些通信方式
    Fields:     []plugin.FieldSpec{...},        // 状态字段：类型/单位/范围/重要度/分组
    Operations: []plugin.Operation{...},        // 操作：risk/confirm/参数/回读/副作用
    Cards:      map[string]plugin.Card{...},    // 三档卡片：字段与控件的取舍
    Settings:   []plugin.SettingsGroup{...},    // ⚙ 整页设置的分组
    Poll:       plugin.PollSpec{...},           // 轮询准入与副作用声明
    Knowledge:  []plugin.KnowledgeRef{...},     // 手册与脚本片段出处
}
```

三条关键约束（改之前先看）：

1. **参数是强类型的**。`ParamSpec` 带 `Type`/`Options`/`Min`/`Max`，枚举与范围在**下发设备之前**
   由宿主拦下——错值会变成真实 SCPI 命令发给仪器，事后只能靠错误队列捞。
2. **写操作必须声明 `Readback`**。宿主据此校验"写→同步→回读"，缺一不可。
3. **有副作用的查询要声明**。`SideEffects` 非空或 `Poll.Allowed=false` 时，后台轮询默认不可开
   （3458A 就是这种：`ERRSTR?` 会弹错误队列，连接本身会做 Device Clear 扰动整条 GPIB 总线）。

**新增一台仪器** = 在 `internal/instruments/` 加一个文件 + `plugins/<id>/plugin.json` +
`cmd/instrument-hub-plugin-<id>/main.go`。同类型仪器复用同一个插件，靠 `config.json` 里的
`transport`/`options` 区分实例。

## 通信：插件自己决定怎么连

`internal/device` 把"怎么连仪器"收敛成一个可配置对象，插件只依赖 `Conn` 接口：

```json
{"kind":"raw_tcp","resource":"TCPIP0::192.168.31.123::5025::SOCKET"}
{"kind":"visa","resource":"TCPIP0::192.168.31.220::inst0::INSTR"}
{"kind":"visa","resource":"GPIB0::9::INSTR","dll_path":"...\\ktvisa32.dll"}
```

- **裸 TCP**：LAN SCPI 本质就是带端口的 TCP，不需要 VISA。34465A 走这条。
- **VXI-11**：Siglent 的 5025 可连不应答（仓库既有记录，2026-11-30 复验一致），必须走 VXI-11。
- **GPIB**：3458A 只能走 Keysight VISA 核心。原生 helper（`native/visa-helper`）负责
  `SetDllDirectoryA(套件 bin)` + 预加载 `ioGPIB.dll`/`ioGpibIntfc.dll` —— 少这一步
  `viOpen("GPIB0::...")` 会报 `VI_ERROR_RSRC_NFOUND`。这是 C++ 而非 Python，符合技术栈约束。

**轮询纪律**：默认 `keepalive=false`，即"一次状态读取 = 一条连接，读完立刻关"。
实测（2026-11-30）：轮询运行期间 `netstat` 对该设备只有 `TIME_WAIT`，**没有 ESTABLISHED 常驻连接**。

## UI

### 三档是信息取舍，不是缩放

小卡（4 列网格的 1 列）只放**一个头版值 + 至多三条状态 + 一个动作键**；
中卡 2 列，放常用可调项；大卡整行，波形/图表占主区、侧栏放全部设定与回读。
插件可以只支持部分档位，宿主按"最接近且优先更大"降级并提示。

**每档必须显式标出 `primary`**：电源的头版是电压设定（不是回读电流），
示波器是时基，万用表是读数。不标时 UI 会退化成"第一个读数控件"，
于是电源小卡的脸面变成 0A——这个错犯过一次。

版面类型（`layout`）只决定零件摆在哪，零件本身由统一的 panel 骨架产出
（主值 → 画布 → 状态行 → 动作键），所以**接新仪器不需要改 UI 代码**：

| layout | 用在哪 | 骨架 |
|---|---|---|
| `compact` | 单值设备小卡 | 主值 + 状态行 + 动作键，纵向 |
| `strip` | 多通道设备小卡 | 一行一通道（名字/主值/状态/开关）——1 列宽下唯一读得下去的排法 |
| `stack` | 单通道中卡 | 可调项按自然高度纵向排列，不拉伸 |
| `channels` | 多通道中卡/大卡 | 每通道一个独立面板 |
| `scope` | 示波器 | 波形吃满主区，侧栏参数，底栏状态 |
| `split` / `meter` | 读数型大卡 | 主值+图表 / 侧栏设定 |

**不要拉伸填充**：`stack` 和通道面板刻意不用 `flex:1`——拉伸会把两个控件变成
两个大空框，看起来像没设计（这是上一版的真实缺陷）。

### 真实波形流（不是截图）

示波器大/中卡直接读 `WAV:DATA?` 的 int16 波形，`STOP → 读 → RUN`，
参数（`WAV:POIN`/`WAV:WIDT`）用完复原。实测 1600 点端到端 630ms，
设备侧 5000 点仅 11.5ms。**不用拉取截图的理由**：截图是位图，量值不可靠
（超屏会被钳制），而且看不清细节；真实数据还能画触发电平线、做多通道叠加。

两个必须知道的坑：
- **二进制块必须关行终止符**：int16 载荷里天然含 `0x0A`，helper 若把 0x0A 当
  行尾，2592 字节只拿到 24 字节（症状 `waveform data short: got 24 bytes`）。
  `visa-helper` 的 `BLOCK` 动词现在会先关 `TERMCHAR_EN` 再读、读完恢复。
- **运行中反复读波形会把采集引擎搞进异常态**，所以每次刷新都 STOP→读→RUN。

### 其它

- **拖动排序**：只持久化**一维 `sort_order` + 每台设备 `preferred_size`**，不存二维坐标——
  窗口从 4 列缩到 2 列再拉回，顺序无损还原。实测重载后顺序与尺寸都保持。
- **⚙ 整页设置**：按插件声明的分组（功能与量程/采集/触发/数学/诊断…）渲染，无三级菜单嵌套。
  字段可写就出输入框（失焦或回车提交），只读就给文本 + 质量标记。
- **自定义确认弹层**：不用浏览器原生 `confirm`（深色主题里很丑）。弹层绑定设备、操作、参数、
  风险等级、影响资源与副作用；取消后设备状态零变化（实测验证）。
- **隐藏离线**：开关持久化在 `localStorage`。
- **响应式**：<900px 侧栏改顶部横排；示波器的波形与侧栏改为上下堆叠
  （390px 下并排会把波形压成 60px 窄缝，等于没有波形）。

### 验收脚本

```bash
# 离线：三档版面结构、主值标记、无静态值图表
go test ./internal/instruments/ -run 'TestFakePSU|TestSDS|TestSDG|TestLargeCard'

# 真机（需要 hub 在跑）：截三档卡片 + 启动波形流 + 四档宽度检查
PLAYWRIGHT_CORE=<playwright-core> PLAYWRIGHT_CHROMIUM=<chrome.exe> \
  node TEST_SCRIPTS/instrument_hub/verify_hub_ui.mjs --base http://127.0.0.1:8791 --token <token>
```

后者会断言：设备名独占一行且未被截断、工具区 ≤56px、无"小/中/大"文本按钮、
波形画布真的画上了像素（不是空框）、四档宽度无横向溢出。截图落
`TEST_DATA/instrument_hub/`。

## 对等中控联邦：本地仪器 + 远程源

仪器接在谁身上是物理事实（GPIB 卡、USB、串口）。**每台中控既能持有自己的本地仪器，
也能把别的中控当作"内置仪器提供方"挂上来**——勾选导入的设备会变成与本地插件同级的
运行时，`id` 是 `<remote_id>:<upstream_id>`（如 `astation:hp3458a`）。

```
A（本机）                     C（对端）                    B（对端的对端）
instrument-hub  ──mounts──▶  instrument-hub  ──mounts──▶  instrument-hub
  本地 sds824xhd               本地 fake-psu               本地 fake-psu
  + accept-c:*                 + b:*                        （级联可见）
```

级联是允许的：A 挂 C、C 挂 B，A 上就能看到 `accept-c:b:fake-psu`，`hierarchy`
字段保留完整来源链（`["台架B", "台架C"]`）。

**租约留在真正持有设备的那一侧。** 本机只做镜像：id 加 `<remote_id>:` 前缀，
`epoch` / `generation` / `fencing_token` **原样保留对端的值**——本地不替对端
维护世代号，否则调用方拿到一个"和对端对不上"的租约，拿去对端直连校验必然
`fencing_failed`。写操作转发失败一律 fail closed，绝不"本地发一张然后照写不误"。

**远程来源的事件与本地同等对待**：对端发生的事会写进本机 `events` / `audit`
（本地 seq、`payload.remote` 标记、`audit` 记为 `remote.<type>`），所以重启后
事件页仍能看到对端历史，带游标续传的 agent 也不会漏。重连时按已处理到的上游
seq 走 `/v1/events/resume` 回补；对端重启（`boot_id` 变了）或缺口超过一页补不回来
时，发一条 `remote.resync_required` 明说。

### 配置

```jsonc
// 一台对等中控：既管自己的仪器，也可以挂别的中控
{
  "version": 1,
  "listen": "0.0.0.0:8766",
  "data_dir": "./data",           // 相对值按**本配置文件所在目录**解析（见下）
  "plugin_dir": "../../plugins",
  "node_label": "台架A",           // 联邦里的名字，也是本地设备的默认徽标
  "instruments": [ { "id": "sds824xhd", "plugin": "sds824xhd", "enabled": true } ],
  "remotes": [
    {
      "id": "astation",                       // 命名空间前缀：设备 id 变成 astation:hp3458a
      "url": "192.168.31.35:8795",            // 只需要 URL
      "token": "",                            // 可选：对端启用了令牌校验才填
      "enabled": true,
      "instruments": [ { "upstream_id": "hp3458a", "enabled": true, "badge": "远程八位半" } ]
    }
  ]
}
```

**`data_dir` 与 `plugin_dir` 都会被解析成绝对路径**（相对值按配置文件所在目录）。
这是刻意的：留着相对路径会让 `state.db` 被**进程 CWD** 解析，于是从同一个目录启动的
多个 hub 会打开同一个库——共享 `requests` 表之后，转发给对端的写请求会撞上本机自己
写入的 `request_id`，报 `request_id conflict`，而两边事件日志还会一模一样。
现在每个配置文件拥有自己的库；真被两个 hub 指向同一个库时，启动会直接报错拒绝
（库里记着 `hub_identity`）。

用 CLI 改，不要手改：

```bash
instrument-hub-config.exe                                  # 看当前配置
instrument-hub-config.exe -listen 0.0.0.0:8766 -node-label 台架A
instrument-hub-config.exe -add-remote astation -url 192.168.31.35:8795   # 无需令牌
instrument-hub-config.exe -add-remote astation -url ... -token <可选>
instrument-hub-config.exe -probe astation                  # 只探测，不改配置
instrument-hub-config.exe -remove-remote astation
```

### 令牌（可选，默认关闭）

**开放模式是默认**：`token` 为空即不校验任何认证头，局域网内可直接操作——这是开发
用仪器的实际需求。需要时再显式开启：把本机 `token` 设成任意字符串，对端在 `remotes`
里填同一个值即可。远程源**只需要 URL**；令牌只是可选加固。

服务端若返回 401，探测会明确提示"这个对端启用了访问令牌校验"，不会让人猜。

### 三条设计裁定

**1. 租约与 fencing 只由持有设备的一方裁决。**
本机镜像远程租约用于本地冲突提示与 UI 展示，但授权判定留给对端。本地若重复
用自己那套计数去否决一张合法租约，就会出现"经 A 用得好好的租约，拿去 C 直连
却 fencing_failed"这种自相矛盾。

**2. 本地仪器与远程源可以并存，两者都空也合法。**
一台中控既可以持自己的仪器，也同时挂若干远程源。刚装好、什么都没配的空 hub
同样能启动——用户要能从 Web UI 里把它配起来。

**3. 对端不可达 ≠ 设备离线。**
`GET /v1/remotes` 的 `reachable` 说的是"这个远程源现在能不能连上"，与设备自身的
`reachable`（`connection` 字段为 `ok`）是两件事。前者是网络/服务问题，后者是
仪器问题，处置完全不同，不能混成一个"离线"。

### Host 校验（局域网访问）

`hostAllowed` 防的是 DNS rebinding。放行：配置的 listen 原样、`localhost`、
**任意 IP 字面量同端口**（别的机器用 `http://192.168.31.35:8766` 访问时 Host 就是 IP，
而 IP 字面量不可能是 rebinding 用的域名，放行不降低防护）、以及
`allowed_hosts` 里显式写的主机名。

### 验收

```bash
go test ./internal/config/ -run "TestRemote|TestDataDir|TestPluginDir"  # 配置与路径解析
go test ./internal/hub/ -run "TestRemote|TestTokenless|TestUpsertRemote" # 联邦转发 / 租约 / 事件
```

真机端到端（三进程、含级联）：
`TEST_SCRIPTS/instrument_hub/verify_hub_federation_live.py`，
A(18800) 挂 C(18802)、C 挂 B(18801)。脚本 `--token` 可选（开放模式）。

## 占用与并发

- **租约**：`observe` / `shared` / `exclusive`。写操作必须持 `exclusive`。
- **fencing**：同一资源发新租约会让旧 token **立刻失效**（epoch 校验），堵住"失联 agent 迟到写入"。
  被顶掉的租约记为 `fencing_failed` 而不是 `lease_required`，便于调用方区分"要重取"与"从没拿过"。
- **强占**：`force=true` 顶掉别人的租约（人类在 UI 上走这条），留下 `lease.preempted` 事件。
- **仅人类操作**：`HumanOnly` 的操作（复位）对 agent 一律拒绝，`confirm=true` 也不能降级。

## 轮询

```bash
GET  /v1/poll                     # 当前轮询配置
POST /v1/poll {"instrument":"dmm34465a","enabled":true,"interval_ms":1500}
```

准入门槛在插件侧：`Allowed=false` 或 `RequiresApproval=true` 直接拒绝并回传原因；
间隔不得低于插件声明的 `MinMS`。连续失败自动降频（最多 8 倍间隔），避免对离线设备高频重试。
轮询失败只把字段标 stale/unknown，**不把设备从列表里移除**。

## MCP 客户端自动配置

```bash
GET  /v1/harness                                              # 探测本机客户端
POST /v1/harness/apply {"config_path":"...","dry_run":true}   # 只出 diff，不落盘
POST /v1/harness/apply {"config_path":"...","dry_run":false}  # 备份后写入
POST /v1/harness/rollback {"config_path":"..."}               # 从备份恢复
```

已探测：opencode、Claude Code、Codex、ZCode、DSH（含项目级配置）。

纪律：**默认 dry-run**；写入前一定备份（`*.bak-instrumenthub`）；**只合并 `instruments` 这一条**，
其它 mcp 条目与顶层键原样保留；JSON 解析失败直接报错、绝不覆盖；
YAML/TOML 配置（DSH）不自动写，只给可粘贴的片段。

## HTTP API 摘要

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/health` | 健康检查（含 boot_id） |
| POST | `/v1/session` | 令牌换 Cookie |
| GET | `/v1/instruments` | 设备清单 + **完整能力表** |
| GET | `/v1/instruments/{id}/state` | 状态（含 quality/source/observed_at） |
| POST | `/v1/instruments/{id}/operations/{op}` | 执行操作（需租约 + fencing + confirm） |
| GET/POST | `/v1/leases` | 租约列表 / 申请（支持 `force`） |
| POST | `/v1/leases/{id}/release`、`/heartbeat` | 释放 / 续期 |
| GET/POST | `/v1/ui/cards` | 卡片布局（一维顺序 + 尺寸） |
| GET/POST | `/v1/poll` | 轮询配置 |
| GET | `/v1/events/resume?since_seq=` | 事件补收（分页语义见下） |
| GET | `/v1/events/stream` | SSE 实时推送（**默认类型帧**，见下） |
| GET/POST | `/v1/harness`、`/v1/harness/apply`、`/v1/harness/rollback` | MCP 客户端探测与配置 |

安全门：loopback 默认、令牌认证、Host 白名单、Origin 校验、写操作必须
`application/json` + `X-InstrumentHub-Request: 1`、Cookie 为 `HttpOnly SameSite=Strict`。

### SSE 消费契约（务必按这个写客户端）

`/v1/events/stream` 推送的是 **默认类型（`message`）** 的帧：

```text
retry: 1000

id: 42
data: {"seq":42,"type":"operation.completed","instrument":"fake-psu",...}
```

**不要**期待 `event: <type>` 行。按 SSE 规范，带 `event` 字段的帧只有
`addEventListener(<type>)` 才能收到，`EventSource.onmessage` **完全不会触发**。
事件类型在 `data` 的 JSON 里（`type` 字段），消费方监听 `message` 后按 `.type` 分发：

```js
const es = new EventSource('/v1/events/stream');
es.onmessage = (e) => {
  const ev = JSON.parse(e.data);
  if (ev.type === 'operation.completed') { /* ... */ }
};
```

`id:` 保留，供断线重连时定位游标（`lastEventId`）。`retry: 1000` 让浏览器 1s 重连。

### 事件回放的分页语义（`/v1/events/resume`）

| 请求 | 返回 | `replay_complete` |
|---|---|---|
| `since_seq=0` | **最新**的 500 条（不是最老的） | `true`（这一页就是当前窗口） |
| `since_seq=N` 且后面 ≤500 条 | N 之后的全部 | `true` |
| `since_seq=N` 且后面 >500 条 | N 之后**最早**的 500 条 + `next_since_seq` | **`false`** |

落后超过一页时**必须**看 `replay_complete`：它是 `false` 就带上
`next_since_seq` 再请求一次，直到 `true`。把 `replay_complete` 当常量看会
**静默丢事件**——中间那段永远拿不到。`snapshot_seq` 始终是当前最大 seq，
`full_resync_required` 为保留字段（当前恒 `false`）。

### 事件/审计日志保留（`event_retention_*`）

`events` 与 `audit` 两张表在**启动时**和**每小时**各裁剪一次：

```json
{
  "event_retention_rows": 20000,
  "event_retention_days": 14
}
```

- 两条规则同时生效，取更严格的：保留最新 `N` 行 **且** 丢弃早于 `D` 天的行。
- 缺省 20000 行 / 14 天；下限 1000 行 / 1 天，写更小的值会被**抬到下限**
  （配置写错一个 `0` 不该把事件表清空）。
- 两张表按同一个 seq/时间界裁剪，保持同步（否则"事件里没有、审计里还有"）。
- 裁剪只删日志，**不碰** `state` 表——设备当前状态不受影响。

## 目录

```text
cmd/instrument-hub/                主程序（托盘 + 无头）
cmd/instrument-hub-plugin-<id>/    各插件进程入口
internal/config/                   配置加载/保存（含 transport/options）
internal/model/                    状态字段、事件、租约
internal/store/                    SQLite（state/events/audit/requests/ui_cards）
internal/plugin/                   插件契约：manifest schema、IPC、worker 循环
internal/device/                   通信层：裸 TCP / VISA helper、SCPI 响应解析
internal/instruments/              各仪器的设备语义实现
internal/hub/                      控制平面：执行、租约/fencing、轮询、事件
internal/harness/                  MCP 客户端探测与配置写入
internal/server/                   HTTP + SSE + 内嵌 UI
native/visa-helper/                原生 VISA 辅助进程（C++）
plugins/<id>/                      plugin.json + 插件可执行文件
scripts/                           远程部署辅助脚本（见下）
build.ps1                          一次编完宿主 + 全部插件 + helper
```

## 远程部署（GPIB 仪器不在本机时）

3458A 挂在 **TS-ASTATION**（`192.168.31.35`）的 82357B 上。那台机器上跑一份独立的
hub 实例，本机通过 WinRM 操作它。

**部署步骤**（脚本在 `scripts/`）：

1. 交叉编译 `CGO_ENABLED=0 go build -ldflags="-s -w"`（两边都是 windows/amd64，
   远端 Go 版本可能比 go.mod 要求低，直接传二进制省掉拉工具链）；
2. 打包宿主 + `plugins/` + `visa-helper.exe`，经临时 HTTP 传过去；
3. 用 `scripts/write_remote_home.ps1` 写 home 配置；
4. 用**计划任务**（`/RU SYSTEM`）启动，不要用 `Start-Process` 直接起——
   WinRM 会话结束时子进程会被一起回收（实测：进程起来了、监听也在，
   调用返回后就没了）。

**两个传输坑（都踩过）**：

- **PowerShell 5.1 的 `Set-Content -Encoding UTF8` 会写 BOM**，Go 的 `encoding/json`
  直接报 `invalid character '\ufeff'`。必须 `[System.IO.File]::WriteAllText($p, $s, (New-Object System.Text.UTF8Encoding($false)))`。
- **`.ps1` 里的中文注释会被按 ANSI(GBK) 读成乱码 → 解析失败**（除非带 BOM）。
  远程脚本一律**纯 ASCII**。同理，WinRM 的 `-Command` 多层引号会吃掉 JSON 里的
  反斜杠（症状 `invalid escape sequence '\M'`），复杂内容走脚本文件 + base64 传。

**3458A 的两个设备行为（远程实测，已固化成代码 + 离线测试）**：

- **新建 GPIB 会话后响应流滞后一格**：`ID?` 拿到空、接着 `ERRSTR?` 拿到 "HP3458A"。
  `alignSession()` 连查两次 `ID?` 并以第二次为准，既对齐流又完成身份校验。
  不对齐的话状态里每个字段都是上一个字段的值——**值都合法，用成功/失败判断不出来**。
- **`TARM SGL,1` 会把 TARM 置为 HOLD(4)**：不还原的话每读一次就把仪器留在 HOLD，
  之后面板 SINGLE / 外部触发静默不响应。`triggerRead()` 记住原值、读完复原
  （修复前实测 `DRIFT tarm: AUTO -> HOLD`，修复后零漂移）。

**远程验收**：`scripts/verify_remote_3458a.ps1`（ASCII，取租约 → 读状态 → snapshot →
read → 比对漂移 → 释放租约）。实测读数 9.999974668 V，11 个状态字段零漂移。
