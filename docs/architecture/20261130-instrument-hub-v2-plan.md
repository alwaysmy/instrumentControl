# InstrumentHub V2：跨 Agent 仪器服务规划

> 状态：架构规划，未实施。  
> 关联：`20261109-instrument-console.md`（旧中控设计）、`20261117-instrument-plugin-plan.md`（旧 Python 插件化计划）、`20261116-magpie-agent-design.md`（Magpie 原则）。  
> 外部评审：`docs/gemini_qa/20261130-instrument-v2-cross-agent.md`、`docs/gpt_qa/20261130-instrument-v2-cross-agent.md`。

## 一、旧 V2 的规划与当前进展

### 1.1 旧设计文档规划了什么

旧 V2 的核心不是 DSH 插件，而是**独立常驻中控**：

- 一台机器一个 `InstrumentConsole` 进程，HTTP/JSON + SSE，提供 Web UI。
- 所有 agent 与人类共享同一份状态；操作统一经过 `CommandBus`。
- 四个同步：agent 写后回读并推 UI、人类操作进入 agent 上下文、调用前读、调用后读。
- 工作集与租约：物理状态、可见性、控制权分离；仪器/通道 TTL、fencing token、按设备族处理耦合。
- 可选轮询：默认关，支持字段子集、优先级、断路器、空闲暂停。
- DSH/OpenChamber 只是适配层，不是核心；DSH 负责代理、提示词注入和身份传递。
- 仪器插件化计划仍处于 Python 进程内 `import` 插件阶段，五期改造尚未实施。

权威文档：

- `docs/architecture/20261109-instrument-console.md`
- `docs/architecture/20261116-magpie-agent-design.md`
- `docs/architecture/20261117-instrument-plugin-plan.md`

### 1.2 远端最新实际进展

截至 `origin/main` 的 `1334c8a`：

- `origin/v2dev` 已合入主线。
- `instrument_console/` 已实现：规范、驱动、CommandBus、StateStore、租约、轮询、HTTP/SSE、Web UI。
- DSH 与 OpenChamber 适配已实现；MCP 侧已接入租约校验、状态镜像和请求级 actor 身份。
- 新增 `resolve_checked()`、SDS 真机响应归一与 TMC 分帧修复。
- 插件化仍只有设计文档，没有运行期插件加载器。
- 离线回归已扩展到 41 个套件；真机回归仍不完整，DSH 逐 Agent 身份尚未完成真实挂载验证。

## 二、V2 的产品定义

InstrumentHub 是独立桌面产品，不依赖 DSH：

1. 后台服务常驻，托盘可打开配置与仪器面板。
2. 同一套 Web 前端同时运行在本地 WebView 和远程浏览器。
3. 仪器能力由插件结构化声明，宿主统一生成 REST、MCP 和 UI。
4. 同型号仪器通过配置复用插件；地址、序列号、轮询和现场参数只进入本机 config。
5. 宿主与既有仪器插件不使用 Python；Python 只作为知识库脚本片段或用户显式启动的测试 runner。
6. 设备/通道支持标记、旁观、共享、独占、强占和人工释放。
7. 重要状态推送到已建立 session 的 agent；断线后可补事件并重新同步。

## 三、关键架构决定

### 3.1 进程边界

V2 默认先交付**单进程 mygo 应用**：同一进程内提供托盘、WebView、HTTP API、CommandBus、状态、租约和调度。这样部署简单，也避免在核心功能尚未验证时引入双进程运维成本。

后续如果实测证明 WebView/UI 故障需要与实验控制平面隔离，再把核心控制服务抽成无头 `instrumentd`，托盘壳通过 loopback HTTP 连接。进程拆分是**可选演进项，不是 P0 开工门槛**。

插件与特殊通信仍使用独立进程：

```text
InstrumentHub (mygo, 默认单进程)
  托盘、窗口、WebView2、HTTP/SSE、MCP、Web 静态资源
  CommandBus、能力注册表、资源图、租约/fencing
  StateStore、EventLog、Scheduler、TransportBroker、PluginSupervisor
                    |
       +------------+-------------+
       |                          |
instrument-worker            visa-bridge / native-helper
  每台仪器插件进程             厂商 VISA、GPIB、WinUSB 等
  设备协议与状态语义           仅执行宿主授权的物理 I/O
```

- 宿主是唯一控制平面和唯一物理 I/O 所有权入口。
- 每个仪器插件是独立 worker，插件崩溃不拖垮宿主。
- 厂商 VISA/GPIB 等高风险原生栈集中在少量 helper，不为每台仪器再拆一层 transport 进程。
- Windows 使用 Job Object 管理 worker/helper 进程树；插件进入 `READY` 前必须完成版本、hash、能力和身份握手。
- 单进程生命周期必须保证：崩溃后配置与事件不丢、重启后旧租约失效、未完成写操作进入恢复流程。

### 3.2 插件模型

插件包包含：

```text
plugin.json / manifest
capabilities.json          # operations / state / resources / risk / poll / UI
worker executable           # 首批既有仪器全部为 Go
knowledge/                  # 手册片段、命令出处、示例
tests/
```

插件分两级信任：

| 类型 | 运行方式 | 设备访问 |
|---|---|---|
| Trusted Plugin | 独立 worker，宿主监督 | 只能通过 `TransportBroker` |
| Restricted Third-party Plugin | 后续支持，OS 级隔离待验证 | 默认禁止直接 TCP/USB/VISA/文件访问 |

首批只开放受信任 Go 插件。签名和 hash 证明来源与完整性，不等于沙箱；不得把普通子进程的 manifest 权限描述成操作系统强制隔离。

### 3.3 宿主与插件的职责

| 宿主 | 仪器插件 | Transport |
|---|---|---|
| 认证、授权、confirm、限幅、审计 | 命令语义、参数域、响应解析 | 打开/关闭物理会话 |
| 资源图、租约、fencing、调度 | 状态字段与单位、回读方法 | 字节传输、分帧、超时 |
| 唯一 StateStore/EventLog | 型号/固件差异、耦合声明 | 总线/控制器信息 |
| 生成 REST/MCP/UI | 不直接写数据库、不直接开设备 | 不拥有租约，不决定业务安全 |

插件不能降低宿主风险等级；宿主也不能把任意 SCPI 字符串黑名单当作唯一安全边界。常规入口只开放类型化操作，原始 SCPI 透传默认关闭。

### 3.4 配置与复用

默认配置目录：`%LOCALAPPDATA%\InstrumentHub\config`，支持便携模式。

- `config.json`：全局设置、插件启用状态、仪器实例、transport、轮询、推送订阅。
- `state.db`：SQLite WAL，保存状态、事件、审计、request_id 去重、未完成操作。
- 实例配置引用 `plugin_id + plugin_version + config_profile`。
- 插件包不包含 IP、序列号或现场地址。
- 配置变更必须 schema 校验、事务写入、备份、版本迁移和审计。

## 四、能力模型与 URL API

### 4.1 一份能力描述，多个适配器

插件声明：

- operation id、参数 schema、返回值 schema；
- 状态字段、单位、枚举、质量；
- 资源影响集合与耦合域；
- 风险、副作用、confirm、readback；
- 轮询字段、推荐间隔、transport 需求；
- 安全 UI widget 与知识库链接。

宿主从同一注册表生成：

- REST/OpenAPI；
- MCP compact 工具面；
- Web UI 通用面板；
- 租约、审计和事件订阅。

复杂示波器波形使用宿主内置 `waveform_view` 等类型化组件，不允许插件注入任意同源 JavaScript。

### 4.2 稳定 URL

```text
GET  /v1/instruments
GET  /v1/instruments/{id}
GET  /v1/instruments/{id}/state
POST /v1/instruments/{id}/operations/{op}

POST /v1/leases
POST /v1/leases/{id}/renew
POST /v1/leases/{id}/release

GET  /v1/events/resume
GET  /v1/events/stream
GET  /v1/knowledge/search
GET  /v1/plugins
```

写请求元数据：

```json
{
  "request_id": "uuid",
  "lease_id": "lease-id",
  "fencing_token": "token",
  "expected_control_revision": 12,
  "arguments": {}
}
```

`actor_id` 与 `session_id` 来自认证上下文，不信任 agent 自报身份。非幂等请求按 `(request_id, payload_hash)` 持久化去重；结果不明时返回 `outcome_unknown`，禁止自动重放。

### 4.3 批量与序列

MVP 不支持任意变量、表达式、条件或循环。只提供：

- 有界、扁平、全字面量的静态步骤组；
- 每一步可独立完成参数域、限幅、风险和资源 preflight；
- 步间允许 P0 急停插队；
- 已执行步骤与未知结果全部返回，不承诺物理事务回滚。

复杂扫描优先做成设备插件内的受审计原语（例如带中止的 sweep），或由客户端逐步持租调用。

## 五、通信与调度

### 5.1 Transport 边界

统一接口：

```text
Open / Close
Write / Read / Exchange / ReadBlock
Flush / Capabilities
```

目标支持：

- 裸 TCP；
- 串口；
- USB bulk；
- USB-TMC；
- VISA 与 VISA 地址；
- VXI-11 / HiSLIP；
- GPIB 与厂商专用栈。

落地顺序：

1. Go 原生 TCP、串口。
2. 单一 `visa-bridge` 承载 Windows VISA、GPIB、USB-TMC。
3. Windows USB bulk / 纯 Go USBTMC 在实机 spike 通过后再启用。

`Flush` 不是通用安全恢复手段；超时后的恢复必须按 transport 与设备类型执行。

### 5.2 物理资源图与调度

资源不再只有 instrument/channel，还包括：

- 物理总线（GPIB、RS-485）；
- 控制器、USB Hub、PXI 机箱；
- instrument；
- channel；
- acquisition / trigger / output 等耦合域。

所有操作按全局稳定顺序原子申请资源集合，避免交叉死锁。同一物理资源的完整 `Write → 查错 → Readback` 是不可交错的调度单元。

优先级：

- P0：人类急停、紧急关断、安全接管；
- P1：人类/agent 显式操作；
- P2：恢复核验；
- P3：低频轮询。

轮询遵守：

- 默认关闭；
- 单设备最多一个待执行 poll，不积压历史 tick；
- 命令排队时让路；
- 最小间隔、占空比预算、断路器、空闲暂停；
- 任何查询若可能消费缓冲区或改变设备状态，必须按有副作用操作分类。

### 5.3 超时与未知结果

写操作超时后：

1. 标记 `outcome_unknown`；
2. 标记 transport `DIRTY / DESYNCHRONIZED`；
3. 停止受影响资源的新操作；
4. 按设备类型重连、清缓冲、同步探针；
5. 实机回读核验；
6. 只有显式恢复后才解除隔离。

禁止盲目重发原命令，也禁止把超时直接当作失败后继续复用响应流。

## 六、状态、轮询与推送

### 6.1 StateStore

每个字段包含：

```text
value / quality / source / observed_at / committed_at
field_revision / connection_generation
```

`quality` 至少区分 `confirmed / derived / stale / unknown`。

轮询关闭时，系统无法保证发现所有面板或外部控制器造成的物理变化。重要状态必须显示来源与新鲜度，不能把“上次命令成功”当成“现在仍处于该状态”。

### 6.2 事件一致性

状态变更、revision、事件、审计和 outbox 在同一 SQLite 事务中提交。

事件序号使用 `(boot_id, seq)`。服务重启产生新 `boot_id`，旧租约与旧 cursor 全部失效。

### 6.3 Agent 推送

首个可用版本先实现 SSE，WebSocket 作为后续增强保留：

- agent 建立独立认证 session；
- 订阅仪器、资源和事件类型；
- 事件至少一次投递，带 `event_id + seq`；
- 慢消费者直接断开并要求 resync，不反压 StateStore。

恢复接口 `GET /v1/events/resume` 在同一一致性快照中返回：

```json
{
  "snapshot": {},
  "snapshot_seq": 150,
  "replay_events": [],
  "replay_complete": true,
  "full_resync_required": false
}
```

随后实时流只发送 `seq > snapshot_seq`。日志有缺口时如实返回 `replay_complete=false`。

## 七、占用、强占与人工恢复

### 7.1 四种可见性与控制语义

| 模式 | 权限 |
|---|---|
| Mark | 只标记用途，不授予操作权 |
| Observe | 查看与订阅，不授予写权限 |
| Shared | 只允许宿主和插件判定安全的共享操作 |
| Exclusive | 独占资源集合 |
| Force Takeover | 撤销旧 owner，进入恢复流程 |

### 7.2 租约与执行分离

租约表示“谁有权发起”，执行锁表示“现在能否开始物理操作”。

- TTL 使用单调时钟；
- heartbeat 只能延长仍有效的同一 lease；
- 多资源原子申请；
- fencing token 在 REST/MCP、CommandBus、Scheduler、Worker、TransportBroker 各层校验；
- 字节写入前的最后一刻再次校验资源 generation。

### 7.3 强占流程

```text
ACTIVE
  -> REVOKING      撤销授权、增加 generation、取消排队请求
  -> DRAINING      等待在途 I/O，或终止 worker 并隔离 transport
  -> RECOVERY_REQUIRED
  -> IDENTITY_CHECK + STATE_READBACK
  -> HUMAN_ACK
  -> AVAILABLE
```

- 过期只撤销授权，不自动复位仪器。
- 人工释放只清除软件占用，不证明物理安全。
- 紧急关断可穿透租约，但必须经过 CommandBus 并审计。
- `recovery_required` 只能由新鲜实机回读和显式 ack 解除；高危未知结果仅允许人类解除。

## 八、知识库

- 本地版本化 Markdown：手册片段、命令出处、操作示例、Python 测试片段、故障案例。
- SQLite FTS5 提供本地全文检索；MVP 不做向量库。
- 每条知识关联插件、operation、固件范围与来源。
- 脚本片段支持查看、复制和编辑；自动执行器在安全核心稳定后接入。
- 自动执行必须使用独立 runner、权限白名单、用户确认和审计。
- Python 不进入宿主、仪器插件或 transport 链路。

## 九、UI 与 Magpie 原则

同一前端由 InstrumentHub 宿主提供；未来若拆出无头服务，也由该服务提供：

- mygo WebView 加载 loopback HTTP；
- 远程浏览器加载 HTTPS；
- 两者调用完全相同的 handler。

UI 参考 Magpie：

- 当前工作对象优先于缓存全集；
- 显式 agent/session 身份；
- 运行时能力目录；
- 工作集、占用徽标、事件流；
- 配置、插件、知识库入口；
- 不照搬 Magpie 代码，也不把 Agents 页当作仪器租约协议。

## 十、安全边界

- 本地默认绑定 `127.0.0.1` / `::1`，但本地请求仍必须认证。
- 严格 Host 白名单、Origin 白名单、CSRF 自定义头、`HttpOnly + SameSite` Cookie。
- 本地 token 放在用户独占 ACL 目录，不通过 URL query 传递。
- 远程模式显式启用 TLS 或 VPN，使用 RBAC 和每 agent 独立 token。
- 反向代理只信任管理员配置的 `trusted_proxies`。
- 高风险操作批准记录绑定 actor、operation、参数 hash、资源 generation、有效期和一次性标记。
- 首批只接受签名/受信任插件；第三方 OS 级隔离另行验证。

## 十一、迁移路线

### P0：技术 spike

完成五个前置验证，冻结接口前不写大量驱动。

### P1：核心产品骨架

- 单进程 mygo 应用（托盘 + HTTP API + WebView）；无头服务作为后续可选演进；
- SQLite StateStore/EventLog/Audit；
- CommandBus、资源图、租约/fencing；
- fake 插件；
- 统一 Web UI、REST、SSE、MCP compact；
- 本地认证与配置。

### P2：第一个真实仪器

优先选择在线且低风险的 LAN SCPI 设备，通常为 34465A DMM；若不可用，先用 SDG2122X 的只读与配置能力。

验证连接、身份、查询、写后回读、断线、超时、重连和事件推送。

### P3：普通仪器迁移

顺序按实际 transport 风险调整：

1. LAN DMM；
2. 示波器读取、采集与波形；
3. 信号源配置；
4. 电源输出控制；
5. DG832 等 USB/VISA 设备。

电源和信号源先开放只读/配置，再开放输出使能，最后开放高风险范围。

### P4：特殊接口

- 3458A；
- 校准器；
- GPIB、Keysight VISA、特殊 USB/PXI/VXI。

### P5：退役 Python

- 旧 Console 冻结，不新增能力；
- 同一物理设备同一时刻只有一个 active backend；
- 回滚必须排空事务、释放 Go transport、重新识别并核验状态；
- 全部设备迁移并稳定后删除 Legacy Backend，不形成永久双状态源。

## 十二、交付顺序与范围

首个可交付版本优先保证：

- 托盘与配置页；
- 同一 Web UI 本地/远程访问；
- 插件 manifest、Go worker、能力注册表；
- TCP/串口/VISA helper；
- 租约、fencing、强占、恢复；
- 状态、事件、SSE；
- REST + MCP compact；
- 本地知识库查看、搜索、脚本片段编辑。

以下功能**不从产品范围删除**，按顺序推进：

1. 安全核心稳定后：通用循环/变量/条件 DSL、预定义 sweep 原语。
2. 插件契约稳定后：复杂动态 UI、波形/扫描组件、插件自定义布局。
3. 执行器安全完成后：脚本自动执行、独立 runner、审计与恢复。
4. 推送稳定后：WebSocket、多协议适配。
5. 知识库成熟后：向量检索、跨库联邦。
6. 远程能力成熟后：公网多角色 RBAC、跨主机协调。

当前唯一明确推迟的是**第三方插件市场/下载分发**；插件编写、安装目录和 manifest 契约仍需实现。插件热升级/热卸载也先做停机排空切换，不作为首发前提。

## 十三、三条必须打通的端到端链路

1. **人类控制**：发现 → 身份核验 → 状态读取 → 确认写操作 → 回读 → 审计/事件 → UI 更新。
2. **Agent 控制**：认证 → 能力发现 → 租约 → 必要时确认 → 同一 CommandBus → 回读 → SSE 推送。
3. **故障恢复**：写已送达但响应丢失 → `outcome_unknown` → transport 隔离 → 旧 lease 撤销 → 新 owner 被阻断 → 人类核验 → 显式恢复。

三条链路都通过模拟器和至少一台真实设备验收。

## 十四、开工前五个 spike

| Spike | 通过判据 | 失败回退 |
|---|---|---|
| mygo 托盘 + 单进程宿主 + 同一 Web | 关闭窗口不误退出；重启后配置/事件可恢复；本地与远程前端行为一致 | 先修生命周期与持久化；必要时再抽无头服务，不阻塞后续开发 |
| Windows Transport/VISA | LAN、USB-TMC、GPIB/3458A 真机均无串台；超时可区分发送前后 | USB-TMC/GPIB 统一走 vendor helper |
| Worker IPC 与进程监督 | 崩溃不拖垮宿主；无残留进程；版本不匹配无法 READY | 收紧协议或改用 named pipe/gRPC |
| Scheduler/fencing/故障注入 | 旧 token 零越权；未知结果零重放；强占期间旧 I/O 不污染新 owner | 保持资源隔离，不开放普通写权限 |
| Schema/REST/MCP/SSE/安全 | 三入口权限与审计一致；request_id 不重复执行；重连无事件缺口 | 先收敛单一适配器，延期其他入口 |

## 十五、最终评审结论

Gemini 与 ChatGPT 均建议“有条件通过，先做 P0 spike”。两者主要分歧在首批插件是否全部进程化；本规划采用折中方案：

- 首发采用单进程 mygo 宿主；无头服务作为后续可选演进，不作为开工门槛；
- 所有仪器插件使用独立 Go worker，满足插件化和崩溃隔离；
- 所有 transport 句柄收归宿主，避免插件绕过 fencing；
- 厂商原生栈集中到少量 helper，避免双层进程爆炸；
- 通用 DSL、脚本执行和复杂动态 UI 都保留，按安全核心 → 编排 → 执行器 → 高级 UI 的顺序交付；
- 只推迟第三方插件市场，不推迟插件编写与安装契约。

旧中控的状态模型、租约、轮询、审计和 Magpie 原则继续保留；V2 的主要升级是**独立产品形态、Go/mygo 技术栈、运行期插件契约、物理资源级调度和可恢复的强占机制**。

---

## 实施进展（2026-11-30，本轮）

本节记录**已落地**的部分与实测证据，供后续接续；上面的规划章节保持原样。

### 已完成

| 项 | 落点 | 验证方式 |
|---|---|---|
| 插件能力 schema（强类型参数/枚举/范围） | `internal/plugin/plugin.go` | 单测 + 真机 |
| 插件契约：能力表由插件自报 | `plugin.ServeWorker` + `initialize` | 单测 |
| 通信层解耦（裸 TCP / VXI-11 / GPIB） | `internal/device/` | 真机三台 |
| 原生 VISA helper（C++，非 Python） | `native/visa-helper/main.cpp` | SDG/SDS/34465A 实测连通 |
| 34465A 完整插件（13 操作） | `internal/instruments/dmm34465a.go` | 真机 37 次操作，零差异 |
| SDG2122X 插件（10 操作） | `internal/instruments/sdg2122x.go` | 真机 21 次操作，零差异 |
| SDS824X HD 插件（21 操作） | `internal/instruments/sds824xhd.go` | 真机 26 次操作，零差异 |
| 3458A 插件（11 操作） | `internal/instruments/hp3458a.go` | 离线契约测试（GPIB 卡未插） |
| 离线设备降级（不阻塞启动） | `hub.offlineRuntime` | 3458A 离线时服务正常 |
| fencing epoch（旧 token 立刻失效） | `hub.epochs` / `hub.revoked` | 单测 |
| HumanOnly 闸门 | `hub.Execute` | 单测（agent 被拒且设备零 I/O） |
| 三档卡片 + 拖动吸附 + 整页设置 | `internal/server/web/` | 浏览器实测 |
| 自定义确认弹层 | 同上 | 浏览器实测（取消后状态不变） |
| 轮询准入 + 查询后释放通道 | `internal/hub/poll.go` | netstat 实证（只有 TIME_WAIT） |
| MCP 客户端探测与自动配置 | `internal/harness/` | 探测到 6 个配置；dry-run 不动文件 |

### 本轮修掉的真缺陷

1. **fencing 漏洞**：同一资源发新租约后旧 token 仍有效 → 失联 agent 可覆盖新持有者的设置。
   修法：按 `(instrument, resource)` 递增 epoch，写操作校验 epoch；被顶掉的租约记 `revoked`，
   错误区分为 `fencing_failed`（要重取）与 `lease_required`（从没拿过）。
2. **离线设备阻塞启动**：一台仪器连不上导致整个服务起不来。修法：插件**惰性连接**
   （`initialize` 只返回能力表），启动失败用 `offlineRuntime` 占位。
3. **stale 字段污染**：上一轮写入的 `reading_hint` 在读数恢复后仍留在状态里，
   UI 同时显示有效读数和"无可用读数"。修法：本次未返回的字段标 stale。
4. **`parseFloat` 不剥响应头**：`C1:OFST 0.00E+00V` 抓到通道号 `1`，
   四个通道的偏置/探头全变成 1/2/3/4。
5. **`stripHeader` 判据错误**：曾用"头部不含数字才剥"，`C1:VDIV` 的头永远剥不掉。
6. **SDG `OUTP?` 解析错位**：响应首个 token 是开关状态（`OFF,LOAD,HZ,...`），
   按纯键值对解析会让后续全部错位。
7. **SDS 截图截断**：`PRIN? BMP` 返回裸 BMP（无 IEEE-488.2 块头），
   helper 在第一个 64KB 就"读完了"。修法：按 BMP 头声明长度判定读满（实测声明值少 1 字节）。
8. **SDS 测量命令猜错**：写成 `MEAS:SIMP:VAL? C1,PKPK` 超时；手册是
   `SOURce` 设源 + `ITEM <type>,ON` + `VALue? <type>`（只接类型）。
9. **3458A helper 打不开 GPIB**：只加载 `ktvisa32.dll`（VISA 核心，无资源发现）且
   把 DLL 搜索目录覆盖成 ktbin，导致 GPIB 护照虽加载成功但 `viOpen` 报 `VI_ERROR_RSRC_NFOUND`。
   修法：优先 ktbin 的 `visa32.dll` + 预加载 `ioGPIB.dll`/`ioGpibIntfc.dll` + **不覆盖**套件 bin 搜索目录。
10. **`ACQ:TYPE AVERAGE` 写成功但不生效**（SDS 无错误队列，无从判断原因）→
    按"设备没照做要如实报"处理，返回错误而不是假装成功。

### 仍然待办

- **3458A 真机验证**：GPIB 卡（82357B）当前不在 PnP 列表里，物理不可达。
  代码与离线契约测试已就绪，设备回来后在 `run/dev/config.json` 启用即可。
- **DH1766**：按用户要求不接入、不操作。
- **知识库全文检索**：目前只列插件声明的引用（`/v1/knowledge/search` 仍是 stub）。
- **MCP 侧暴露**：本服务自身的 MCP 端点（`/mcp`）尚未实现，harness 配置已指向它。
- **DSH 的 YAML 配置**：只给手工片段，不自动改写（避免破坏带注释的 patch 文件）。
