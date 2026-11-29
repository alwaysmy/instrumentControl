# 仪器中控（Instrument Console）架构

> 状态：**已实现；离线、在线协调与浏览器验收通过**（2026-11-16）。真实仪器逐台回归见文末「待办」。
> 本文是这个子系统的**设计权威**：改动前先读「三、不变量」与「五、决策记录」。

## 一、为什么要做

`instrumentControl` 原来是一个**面向调用**的仓库：68 个 MCP 工具 + 9 个设备库，
每次调用都是 `connect → op → close`。这套东西对 agent 很好用，但有四个结构性问题：

1. **没有"仪器现在是什么状态"这个概念**。每次调用都从零连接，状态只存在于仪器的
   面板上。于是 agent 想知道"电源现在开着吗"必须再发一条查询；而人想看到同样的
   信息只能看仪器面板。
2. **人类操作与 agent 上下文完全断裂**。人在面板上把输出关了，agent 不知道，下一
   条脚本还假设在供电。
3. **"调用前先读、写后回读、电源先查模式"只是文档约定**，没有代码强制点
   （`catalog.VERIFY_BY_TOOL` 声明了但无人消费）。
4. **没有单例、没有可视面**。每个 MCP 客户端各起各的进程，谁也不知道别人在动哪台
   仪器。

中控（`instrument_console/`）就是为了把"状态"与"可见性"变成**一等公民**。

## 二、分层

```
┌─ L3  server/        HTTP/JSON + SSE + 静态 UI          ← 唯一知道 HTTP 的模块
├─ L1  drivers/       每台仪器的驱动（唯一 import 设备库的地方）
├─ L2  core/          规范/操作目录/总线/轮询/上下文        ← 只用标准库
└─ L0  spec/          仪器与类规范（JSON，数据不是代码）
```

### 依赖规则（可执行断言）

| 层 | 允许依赖 | 禁止 | 断言 |
|---|---|---|---|
| `core/` | 标准库 | 设备库、pyvisa、HTTP、numpy/yaml | `verify_console_layering.py` §1-2 |
| `drivers/` | `core/` + 设备库 | HTTP 框架 | §3 |
| `server/` | `core/`、`drivers/` | — | §5 |
| `spec/` | 无（纯数据） | 任何 `.py` | §4 |

**这条规则就是"解耦"的操作判据**：新增一个前端（DSH 插件 / OpenChamber / CLI）
不应该改动 `core/` 或 `drivers/` 的任何一行。DSH 插件总共有 3 个职责（代理、
提示词注入、契约发现），`lib/index.js` + `lib/client.js` 合计约 600 行——如果哪天
它需要改 `core/`，说明分层错了。

### 为什么 core 只能是标准库

与 `instrument_runtime/` 同一个理由，且更硬：中控要能在**任何一台装了 Python 的
机器**上起来（实验台工控机、别人笔记本、CI）。一旦 `core` 依赖 numpy，装不上
numpy 的机器上"看仪器状态"这件事就做不了——而它恰恰是排障时最需要的。

## 三、不变量（改动前必须保持）

1. **`core/` 只依赖标准库**。加护栏/语义放 `core/`，加设备逻辑放 `drivers/`。
2. **危险操作必须有 `confirm` 门**，且**规范里的字段/按钮声明了 `confirm` 才算数**
   （`validate_references` 会在加载期拒绝"绑定了 confirm 操作但没声明"的规范）。
3. **`allow_reuse_address = False`**。Windows 上 `SO_REUSEADDR` 的语义是"允许绑定
   已被占用的端口"——两个中控实例会同时绑定成功，请求随机落到其中一个，于是"我在
   面板上关掉的电源，agent 那边看还是开的"。宁可持续启动失败也不能静默双开。
4. **写操作只接受 `application/json`**（CSRF 防护）+ **校验 `Origin`**（DNS
   rebinding 防护）。中控能开关真实电源输出，这个面不能开。
5. **`ok=False` 的业务失败不抛异常**（返回结构化 dict）。异常只留给传输层失败。
   两种模式（HTTP / 进程内嵌）的 `error_type` 必须逐字一致。
6. **响应头归一化在驱动里做**（如 SDS 的 `TRIG:MODE AUTO` → `AUTO`），不在规范里做。
   规范不该知道某台仪器回显什么。

## 四、规范：仪器怎么接入

接入一台新仪器 = **写一个 JSON**（品类存在时）。

### 4.1 实例规范 `spec/instruments/<id>.json`

```json
{
  "id": "psu",
  "label": "DH1766 三路电源",
  "class": "power",            // 选一个类规范（决定面板长什么样）
  "driver": "psu",             // 选一个驱动（决定怎么说话）
  "resolver_kind": "psu",      // 交给 common.resolver 的地址类型
  "order": 10,
  "enabled": true,
  "note": "现场模式与带电状态会变；动电源前先看 warnings。",
  "poll":     { "enabled": false, "interval_ms": 2000, "fields": [...] },
  "context":  { "before": [...], "after": [...], "inject_human_changes": true },
  "labels":   { "ch1.enabled": "CH1 输出" },
  "extra_fields": [ ... ],
  "field_overrides": { "ch1.voltage_v": { "decimals": 3, "format": "fixed" } }
}
```

### 4.2 类规范 `spec/classes/<class>.json`

类规范 = **一个命令族的控制面板定义**。它声明：

* `groups` —— 面板分组（按 `order` 排）；
* `fields` —— 每个字段：`key` / `label` / `widget` / `group` / `read`（从快照取值的
  路径）/ `write`（哪个操作 + 参数模板，如 `{"ch": 1, "volts": "{{value}}"}`）/
  `unit` / `min` / `max` / `step` / `options` / `dangerous` / `help`；
* `actions` —— 按钮（`op` + 固定参数）；
* `poll` / `context` / `required_ops`；
* `sharing` —— 占用策略与通道耦合（见「五、工作集与占用」）。

实例的 `field_overrides` 只允许覆盖展示元数据（如 `decimals`、`format`、`span`、`when`），
**不允许改 `read` / `write`**；加载期校验引用，未知覆盖键直接拒绝。这样同系列不同型号
可以共用类规范，而不会把设备语义复制到实例里。

**类是按命令族拆的，不是按设备品类**。同是示波器，Siglent 与 RIGOL 的操作名和
参数都不同（`auto_scale` vs `fit_channel`），硬合并会做出一个谁都不像的规范。现有
9 个类：`power` / `scope_sds` / `scope_rigol` / `signal_source_sdg` /
`signal_source_dg` / `dmm` / `dmm_3458a` / `calibrator` / `fake`。

### 4.3 参数模板

`write.args` 里的值支持三种形式：

| 写法 | 含义 |
|---|---|
| 字面量（`1`、`"NORM"`） | 原样传给操作 |
| `"{{value}}"` | 用户/agent 填的值 |
| `"{{prev}}"` | 该字段写之前的旧值 |
| `"{{<快照字段>}}"` | 当前快照里某个字段的值 |

最后一类就是"电源开输出必须声明当前模式"的落点：`psu` 的 `ch1.enabled` 写成
`{"ch": 1, "on": "{{value}}", "expect_mode": "{{output_mode}}"}`——`expect_mode`
从**当前快照**取，agent 不可能填错，也不可能"顺手"绕过。

**刻意不做表达式求值**：模板一旦能算数，规范就变成了代码，而规范要能被非程序员
维护（这份需求的"规范本身可持续维护"）。

### 4.4 widget 类型

`switch` / `number` / `select` / `text` / `readonly` / `gauge` / `action`。

新增品类才需要加 widget；新增**仪器**不需要碰 UI 代码——这是"每台仪器一个面板"
能持续维护的原因。

## 五、四个"同步"（用户需求的核心）

```
        ┌──────────────────────────────────────────────┐
        │            InstrumentConsole（单例进程）       │
        │                                              │
 agent ─┼─▶ CommandBus.execute ──┬─▶ 驱动 ─▶ 仪器       │
        │                       ├─▶ StateStore（快照）  │
        │                       ├─▶ 事件日志（JSONL）    │
        │                       └─▶ SSE ─▶ UI 面板      │
        │                                              │
 human ─┼─▶ POST /field (source=human) ─▶ ContextAssembler
        │                                     │        │
        └─────────────────────────────────────┼────────┘
                                              ▼
                                  系统提示词（agent 看见）
```

1. **agent 调用 → UI**：写操作执行后**自动重读**仪器状态（`context.after` 声明的
   字段），差值进 `changes` 并推 SSE。
2. **人类操作 → agent 上下文**：面板写操作标 `source="human"`，`ContextAssembler`
   把**未确认**的人类改动渲染成系统提示词片段。**没有改动时是空串**——空串不产生
   任何提示词开销，也不破坏 KV 缓存前缀。
3. **调用前 read**：按 `context.before` 声明，执行前先读指定字段，旧值随结果返回
   （`state_before`）。
4. **调用后自动查询**：见第 1 条。

### 降级（embedding）

中控**不是**必须常驻：MCP 服务器可以在同进程内嵌一份中控（`embedded` 模式）。
此时 UI 不可用，但设备操作、上下文策略、审计照常。返回值里的 `mode` 字段说明当前
状态，agent 据此决定要不要提示"启动中控以使用面板"。

三种模式：`service`（在跑）/ `embedded`（没起，降级）/ `disabled`
（`INSTRUMENT_CONSOLE=0`，完全回滚到 2026-11 之前的行为）。

## 五、工作集与占用（agent-based）

### 三个平面必须分开

| 平面 | 负责 | 不代表什么 |
|---|---|---|
| 物理状态 | `StateStore` 的快照、回读、事件 | 不代表某个 agent 正在使用 |
| 可见性 | `touch` / `watch` / `unwatch` | 不代表获得写权限 |
| 占用 | `SharingRegistry` 的带 TTL 租约 | 不代表设备被自动复位或关断 |

**默认工作集为空**。只有本 actor 使用过、显式加入的仪器，以及其他 actor 当前占用的
仪器，才进入 `describe(view="active")`；`available` 是轻量目录，不会让缓存中的所有仪器
自动出现在面板上。租约过期只撤销控制授权，**不碰仪器、不假设设备已恢复安全态**。

### 资源粒度与写前 fencing

资源名只有两种：`instrument` 与 `channel:chN`。MVP 的写操作默认 exclusive，读操作不占
写租约。多资源申请必须 `acquire_many` 全有或全无；同一仪器/资源的兼容性与冲突由
`core/sharing.py` 单独判定。

旧 MCP 工具在统一 `_call` 收口里执行：

```
prepare_legacy → connect → validate_legacy(fencing) → 设备库函数 → 回读/镜像
```

冲突或 fencing 失败时**不调用设备库函数**；仲裁传输失败对写操作 fail closed。lease id
同时作为 fencing token，过期旧请求不能继续写。跨进程协调依赖显式 actor，MCP 单例进程
PID 不是 agent 身份；没有身份时返回 `mcp-connection:*` 或 `mcp-stdio:<pid>` 并标明未提供
工程会话身份。

### 按设备族声明耦合

`power` 使用 `channels`：NORM 下可按通道共享，TRAC/SERI/PARA 由 `couplings` 扩展为
CH1/CH2 原子占用，切模式是整机操作。示波器使用 `coupled_channels`：时基、触发、采集、
自动定标是整机操作；`dependency_field: trigger.source` 命中对应通道时升级整机，读不到时
fail closed。信号源按通道共享，但 counter 等全局操作仍占整机。

这些策略是**类规范数据**，不是 UI 的 `if psu` / `if scope`。物理连线是否允许多个工程共用
一台仪器，必须由工程接线信息或用户确认决定；AI 不自动改接线（除非有程控 mux）。


## 六、轮询（可选功能）

`core/poller.py`：单调度线程 + 条件变量。每台仪器独立配置：

| 配置 | 含义 |
|---|---|
| `poll.enabled` | 开关（默认**关**） |
| `poll.interval_ms` | 间隔 |
| `poll.fields` | 只轮询这些字段（不必全量快照） |
| `poll.max_consecutive_errors` | 断路器：连续失败这么多次自动关 |
| `poll.idle_stop_ms` | 无订阅者时暂停 |
| `poll.priority` | **重要程度** 0~100（默认 50），见下 |

**默认关**的理由：有的仪器被长轮询会进异常状态（用户明确提过），而轮询的价值只是
"方便人在面板上操作时信息同步到 agent"——这属于**便利功能**，不该是默认行为。
断路器是必需的：一台仪器掉线不该让中控持续打它。

### 重要程度：准入而不是排队

原始需求里写着"不同设备可能有不同的重要程度"，所以它必须是**数据**（类规范的
`poll.priority`），不是代码里的 `if kind == "psu"`。它只影响两件事，都不改变设备行为：

1. **准入**：并发轮询上限 `INSTRUMENT_CONSOLE_MAX_POLLERS`（默认 4）。满员时新开的
   仪器若**严格高于**当前最低者，就把最低那台挤下线并记 `poll.evicted` 事件；
   否则**拒绝开启**并返回当前排名。平手时拒绝新来的——不打断已经跑稳的那台。
2. **排序**：同一轮里多台同时到期，重要的先刷。一次 tick 可能是几百毫秒
   （SDS 快照实测 75 ms 起），顺序决定谁的数据新鲜；低优先级只延后不饿死
   （每轮重新收集到期集合）。

准入判在**置位之前**，所以没被接纳的仪器**一次设备命令都没发**。这与"先开再关"
的区别在真机上很实在：后者会白打一次 I/O，面板还会闪一下。

当前分级（类规范）：电源 80 · 示波器 60 · 信号源 50 · 万用表 40 · 八位半 30 ·
校准器 10 · 假仪器 0。理由：电源带不带电直接影响被测电路是否受损，最该让 agent 第一时间
看到；八位半每次读数都要真触发一次测量，高频轮询既慢又吵。

运行时可用 `POST /api/poll {instrument, action:"configure", priority}` 改；越界回
**400**（参数错误，不是"功能未启用"的 501）。

## 七、DSH / OpenChamber 适配层

### DSH（已实现）

`plugins/dsh-instrument-console/`，三个职责：

1. **代理** `/instrument-console/*` → `http://127.0.0.1:8766`。浏览器因此同源
   （DSH 在 61767，中控在 8766，直连会被 CORS 挡；而且中控刻意不发 CORS 头）。
   **不转发 `Origin`**：中控的写操作有 Origin 白名单（防 DNS rebinding），而 DSH 的
   Origin 是 61767，转发过去会被拒。服务端到服务端已经是可信边界，去掉 Origin 正确。
2. **提示词注入**：`systemPrompt.section` 把人类未同步的改动渲染进上下文。
   后台 5 秒拉一次 `/api/context` 并缓存（`section.text` 必须同步求值）。
3. **契约发现**：`/instrument-console/health` 告诉浏览器半侧中控在不在跑。

**身份是调用链的一部分**：`mcp_instruments/server.py::_request_actor()` 优先读取显式
`_meta` 或 `x-dsh-session-id` / `x-opencode-session-id`，没有身份才退到连接/stdio 标识。
DSH 0.2.2 的全局 stdio MCP 条目不会自动携带 GUI session；要让多个会话真正分开占用，
应使用每个 Agent 一个 streamable-http client 到共享 `http://127.0.0.1:8765/mcp`，并在建连
header 中固定 `x-dsh-session-id: <agent.session.id>`。这不是修改 68 个工具的参数 schema。
适配层尚未启用前，不应把当前 DSH 状态描述为“已按 session 隔离”。

**UI 用 iframe，不重写一份 React 面板**。重写意味着两套面板实现、两套状态机、两套
安全门（confirm 二次确认）——迟早有一边忘记加。iframe 是同源的（见第 1 条），
`postMessage` / `localStorage` / 主题变量都正常。

### OpenChamber（已实现，适配更薄）

`plugins/openchamber-instrument-console/`。勘察结论：OpenChamber **没有通用 UI 插件
API**（只有 `@openchamber/web/server/lib/**` 服务端扩展与 opencode 插件），`web-dist`
是静态构建产物（改了会被升级覆盖）。所以这一侧不写插件，只做**两个入口**：

1. **UI 入口**：中控自带的 Web UI 在 OpenChamber 的**浏览器面板**里打开（`open.ps1`）；
2. **agent 入口**：opencode 的 `instrument` MCP 服务器（**已注册**）→
   `console_bridge` 镜像 → 中控。

**没有一行 OpenChamber 专属的仪器逻辑**——这正是分层的验证：中控、驱动、规范一行
没改。唯一的差异是跨源写操作需要把面板来源加进 `INSTRUMENT_CONSOLE_ALLOWED_ORIGINS`
（中控刻意不发 CORS 头，见「三、不变量」第 4 条）。

**不写第二份上下文渲染逻辑**：中控已经渲染好了（`GET /api/context`），OpenChamber
侧直接读。两份实现迟早漂移，而漂移的表现是"agent 看到的人和面板上的人不一样"。

## 八、缺陷清单与改进（对原仓库）

| # | 缺陷 | 处置 |
|---|---|---|
| D1 | 地址解析只读缓存、**不验可用性**（`resolve()` 零 I/O） | 新增 `common.resolver.resolve_checked()`（探测策略 `INSTRUMENT_RESOLVE_PROBE=auto\|always\|never`，返回 `Resolved(..., idn, probed, warnings)`）；驱动在 `*IDN?` 失败时**自愈一次**（只有地址真的变了才重试） |
| D2 | 设备知识三处重复（resolver / catalog / server） | 中控侧收敛为"实例规范 + 驱动注册表"两处；`catalog` 仍保留（MCP 面需要），但**新增仪器只改规范** |
| D3 | 没有"仪器状态"概念 | `StateStore`（快照 + 事件日志 + 落盘） |
| D4 | 人类操作与 agent 上下文断裂 | `ContextAssembler` + `source` 标记 + DSH 提示词注入 |
| D5 | "调用前后 read"只是文档约定 | `context.before` / `context.after` 由 `CommandBus` 强制执行 |
| D6 | 无可视化控制面板 | `instrument_console/web/`（零构建，原生 ES module） |
| D7 | 传输层与设备库耦合 | `CommandBus` 与驱动分离；`server/` 是唯一知道 HTTP 的层 |
| D8 | 无单例 | `run_console.ps1`（幂等 start / 托盘 / 计划任务）+ `allow_reuse_address=False` |

### 顺带修掉的两个真 bug

* **Store 存根解释器**：`run_console.ps1` 原来用 `Get-Command python` 拿到的可能是
  Microsoft Store 的 App Execution Alias——它把真正的解释器作为**子进程**拉起并等它
  退出，于是记录的 pid 是转发器的 pid。`Stop-Process` 只杀转发器，真服务变孤儿继续
  占端口。修法：`Resolve-Python` 排除 `\Microsoft\WindowsApps\`，并且**以监听端口上的
  pid 为准**（`/api/health` 回报的 `pid`）。
* **`SO_REUSEADDR` 双开**：见「三、不变量」第 3 条。

### 真机回归发现的两个缺陷（2026-11-09，DH1766-2 实测）

**D9 `dh1766_control` 的 src 布局没进 `sys.path`** —— 中控是**独立进程**，
MCP 服务器启动时补的那条 `dh1766_control/src` 路径它拿不到。表现是
`ImportError: cannot import name 'DH1766' from 'dh1766_control' (unknown location)`
（"unknown location" 是命名空间包的典型症状，很容易被误读成"库没装"）。
**更严重的是它被发现的方式**：面板上所有格子显示 "—"，看起来像"仪器没接"，
而实际上是导入失败——**静默降级比报错难查**。修法：`drivers/psu.py::_ensure_src_on_path()`。

**D10 刷新失败被 HTTP 层吞掉** —— `GET /state?refresh=1` 原来丢弃 `console.refresh()`
的返回值，无条件回 200 + 空状态。于是"连接失败"和"从没读过"在 UI 上完全一样。
修法：刷新失败**如实返回**对应状态码与 `error_type`（测试 §12 钉住）。

> 这两条都只有**真机**能发现——`fake` 驱动不会 import 设备库，也不会失败。
> 这就是"离线套件全绿 ≠ 能用"的具体例子，也是本文待办里"真机回归"必须先做的原因。

### 真机验收记录（2026-11-09，DH1766-2）

```
GET /api/instruments/psu/state?refresh=1
{
  "ch1.enabled": false,  "ch1.voltage_v": 24.0,  "ch1.current_a": 1.0,
  "ch1.measured_v": 0.0, "ch1.ovp_v": 33.5,     "ch1.ocp_a": 6.1,
  "ch2.enabled": true,   "ch2.voltage_v": 24.0,  "ch2.current_a": 0.15,
  "ch2.measured_v": 23.999775, "ch2.measured_a": 0.06626,
  "ch3.enabled": false,  "ch3.measured_a": 0.037773,
  "output_mode": "NORM"
}
```

`TCPIP0::192.168.1.51::inst0::INSTR`（来自 `last_good_resources.json` 缓存，
**没有**重新发现——正好验证了"缓存优先"这条路径）。

## 九、验证套件

全部**离线**（除最后一条），不碰真实仪器：

```bash
python TEST_SCRIPTS/instrument_console/verify_console_spec.py      # 规范加载 + 目录推导 + 假驱动全链路
python TEST_SCRIPTS/instrument_console/verify_console_http.py      # HTTP 路由 / 安全门 / SSE / 静态 UI
python TEST_SCRIPTS/instrument_console/verify_console_bridge.py    # MCP 桥接：模式判定 / 代理 / 镜像限频 / 降级
python TEST_SCRIPTS/instrument_console/verify_console_layering.py  # 分层边界（子进程 import）
python TEST_SCRIPTS/instrument_console/verify_console_sharing.py   # 工作集 / 租约 / TTL / fencing
python TEST_SCRIPTS/instrument_console/verify_console_mcp_sharing.py # MCP 写前仲裁与冲突零 I/O
node   plugins/dsh-instrument-console/test/host.mjs                # DSH 插件 host：路由 / 代理 / 提示词
node   plugins/dsh-instrument-console/test/client.mjs              # DSH 插件 client：tab 类型 / 三个座位
node   TEST_SCRIPTS/instrument_console/verify_opencode_plugin.mjs  # opencode 上下文钩子
node   TEST_SCRIPTS/instrument_console/verify_console_panel.mjs    # 卡片 / 行 / 数值格式 / 占用展示
node   TEST_SCRIPTS/instrument_console/verify_console_layout.mjs   # 无限拆分 / 拖放 / 序列化 fuzz
```

以下两项是**在线协调验收**，不纳入离线批次；它们仍不写入仪器输出：

```bash
python TEST_SCRIPTS/instrument_console/verify_console_live_workspace.py  # 真实 HTTP 服务上的 actor / 占用 / fencing
node   TEST_SCRIPTS/instrument_console/verify_console_browser.mjs        # 真实 Edge 的工作集与占用渲染
```

`TEST_SCRIPTS/common/regression_offline.ps1` 已接入上述离线与 UI 套件；在线服务与浏览器
测试必须单独运行并保留时间戳输出。

真实环境的烟测（不碰仪器）：

```bash
pwsh -File instrument_console/run_console.ps1 start -Fake   # 只跑假仪器
pwsh -File instrument_console/run_console.ps1 status
pwsh -File instrument_console/run_console.ps1 tray          # 托盘常驻
python -m instrument_console.client describe                # 脚本化调用
```

## 十、决策记录

| 决定 | 理由 | 反过来会怎样 |
|---|---|---|
| 中控是**独立进程**，MCP 只是它的一个客户端 | MCP 是协议不是状态机；"所有调用方共享同一份状态"在 request/response 模型里表达不了 | 每个 MCP 客户端各连各的，UI 与 agent 看到的是两份状态 |
| UI **零构建**（原生 ES module） | 中控要能在任何装了 Python 的机器上起来；引入打包步骤会变成新的部署前提 | "先 pnpm build 再启动"——排障时最不该出现的步骤 |
| DSH 侧用 **iframe** 而不是重写 React 面板 | 避免两套面板/两套状态机/两套安全门 | 加一个 widget 要改两处，且 confirm 门迟早有一边忘 |
| 轮询**默认关** | 有的仪器被长轮询会进异常状态；它只是便利功能 | 默认开启会让"中控把仪器搞坏"成为真事 |
| 参数模板**不做表达式求值** | 规范要能被非程序员维护 | 规范变成代码，可维护性归零 |
| 业务失败**返回 dict 不抛异常** | 脚本与 agent 拿到的永远是可判读的结构化结果 | 调用方要写两套判断（异常 vs 返回值） |
| `allow_reuse_address = False` | Windows 上 `SO_REUSEADDR` 允许双开 | 两个实例同时绑定，请求随机落点——"关了的电源还是开的" |

## 十一、待办

- [x] **真机回归（DH1766-2）**：`psu` 已在真实仪器上跑通（读快照 + 回读比对），
      并因此发现并修掉了 D9/D10 两条只有真机才能暴露的缺陷。
- [ ] **真机回归（其余 8 台）**：`sds` / `mho` / `dho` / `sdg` / `dg` / `dmm` /
      `ks3458a` / `emoe` 逐台跑一轮 `verify_console_*`（当前用 `fake` 驱动覆盖）。
      重点是**驱动方法名与设备库实际签名的一致性**——`fake` 驱动只能证明规范与
      面板对得上，证明不了驱动调对了库。
- [ ] **DSH 按会话身份真实挂载验证**：代码侧可接受 `x-dsh-session-id`，但全局 stdio
      配置不会自动携带 GUI session；须确认每个 Agent 的 streamable-http 适配已启用，
      再宣称多会话占用隔离。
- [x] **OpenChamber 适配**（`plugins/openchamber-instrument-console/`：UI 入口 +
      MCP 入口 + opencode 上下文钩子；无通用 UI 插件 API，故不改 `web-dist`）。
- [ ] `emoe` 校准器：编程手册到位后补业务命令（当前只读）。
- [x] 轮询的"仪器重要程度"分级（`poll.priority` + `INSTRUMENT_CONSOLE_MAX_POLLERS`
      准入 + 同轮排序；`verify_console_poll_priority.py` 钉住）。
- [x] MCP 侧镜像接进 legacy 工具（`server.py::_mirror_console` 挂在
      `_call.audited()` 这个唯一收口上；`instr_write` 另有显式镜像）。
- [x] `TEST_SCRIPTS/common/regression_offline.ps1` 接入离线与 UI 套件（在线/浏览器
      测试仍单独运行）。
- [x] 亮色主题的对比度（`verify_console_contrast.py` 把"看着发灰"变成可计算断言：
      文字 ≥4.5:1、浮起面 ΔL* ≥4、下沉面必须更暗且落在浮起面之下、主按钮白字达标；
      浅色媒体块内的浮起面另加投影，因为白底上 1.06 的对比度只能靠投影分层）。
- [ ] 真机回归收尾：`psu`/`mho`/`dg` 当前断电（`192.168.1.51`/`192.168.1.55` 不通），
      `dho`/`sdg`/`dmm`/`ks3458a` 从未配置地址；仪器上电后重跑
      `verify_console_live_devices.py` 即可，不需要改代码。

## 十二、主题与视觉验收

配色改动不能只凭感觉，所以有两条互补的检查：

| 检查 | 钉住什么 | 跑法 |
|---|---|---|
| `verify_console_contrast.py` | token 的数学关系（WCAG 对比度、CIE L* 层次） | 离线批次内 |
| `screenshot_console_theme.mjs` | "卡片到底看不看得出是卡片"——两种 `prefers-color-scheme` 各截一张 | 人工看图，需 Playwright |

阈值取舍（写进脚本 docstring，避免后人以为是随手定的）：

* 文字（`--fg` / `--fg-muted` / `--fg-dim`）对底色一律 **≥4.5:1**。`--fg-dim` 给
  单位、时间戳这类小字用，之前浅色只有 3.04:1，等于把"辅助信息"变成"看不清的信息"；
* `--accent-strong` **只做主按钮背景**（配白字），所以判"白字压在其上是否达标"，
  而不是"它作前景是否够亮"——按后者判会得出 4.08 这种假失败；
* 浮起面只判**感知差**（ΔL* ≥4），不判方向：深色里浮起更亮，浅色里底色已是纯白、
  只能往灰走（Primer 的白底 + 灰卡片就是这个做法）；
* 下沉面则必须有方向：**比底色暗，且落在浮起面之下**，否则"可输入的凹槽"会看成凸起。
