# GPT 讨论：Instrument V2 跨 Agent 服务架构评审（2026-11-30）

<!-- chatgpt-discuss: session=instrument-v2-cross-agent-20261130 conv=https://chatgpt.com/c/6b0caa7f-fe18-83e9-a7ec-5d770556e159 updated=2026-11-30 06:48:01 rounds=1 -->
- 会话: instrument-v2-cross-agent-20261130 | 链接: https://chatgpt.com/c/6b0caa7f-fe18-83e9-a7ec-5d770556e159

## Q1 2026-11-30 06:48:01
**Q:** # Instrument V2 跨 Agent 服务架构评审

请作为资深桌面/分布式系统架构评审者，独立审查下面的方案。请优先指出会导致真实仪器误操作、状态失真、占用失效或无法落地的问题，不要复述需求，也不要为了赞同而赞同。只讨论架构，不写完整代码，不创建 Canvas。

## 一、背景与旧 V2

项目是一个 Windows 仪器控制集合，现有设备包括示波器、信号源、电源、数字万用表、八位半万用表和校准器。现有代码是 Python + VISA/SCPI，已经有一个常驻 Instrument Console：单进程、HTTP/JSON + SSE、原生 Web UI、状态快照、事件日志、可选轮询、agent 工作集、仪器/通道 TTL 租约、fencing token、人类操作同步、MCP 桥接。旧设计的重要原则是：所有 agent 与人类共享同一状态源；设备 I/O 在单设备内串行；写操作必须审计、查错、回读；危险操作必须确认；轮询默认关闭；服务重启后旧租约全部失效；释放占用绝不自动复位仪器。

旧 V2 曾计划把仪器驱动和 MCP 工具面插件化，但那份计划仍是 Python 进程内 import 插件，且 DSH 插件只是可选 UI/身份适配。现在用户调整方向：DSH 专用插件暂缓，产品要成为独立应用，可被任意 agent 使用。

## 二、新产品需求

1. 独立桌面应用，常驻 Windows 托盘，可打开配置页；人类不需要 DSH 才能使用。
2. 同一套 Web 页面同时用于本地桌面和远程浏览器访问，避免两套 UI/状态机。
3. 宿主技术栈使用 mygo 框架（https://mygo.run/zh），不要用 Python 做宿主或既有仪器插件。mygo 是纯 Go、无 cgo 的桌面框架，支持 WebView 前端、托盘、通知、类型安全 Go/JS 绑定。
4. 仪器支持插件化：一台仪器是插入的插件；插件结构化声明能力、状态字段、操作参数、风险、资源范围、UI 面板和通信方式。同型号仪器通过配置复用插件，地址和现场配置写入应用 config，不写进插件包。
5. 每个插件可定义通信方式：裸 TCP、USB bulk、USB-TMC、串口、VISA 及 VISA 地址等。通信与仪器逻辑解耦。
6. 插件提供低频轮询以更新状态；轮询由人类和 agent 配置，默认关闭，需要优先级、断路器、空闲暂停和每设备互斥。
7. 重要状态变化（尤其电源输出开关）要主动推给已建立 session 的 agent。推送需要适配层；断线重连后必须能补事件并重新同步快照。
8. 能力既可通过稳定 URL 请求调用，也可转换成 MCP/工具描述给不同 agent。插件结构化编排能力，宿主统一生成 API、工具面和审计。
9. 知识库提供手册片段、操作示例和测试脚本片段；脚本片段可以是 Python 例程，仅作为知识内容，不作为宿主或仪器插件运行时。
10. 设备/通道支持“标记、旁观、共享、独占、强占”。强占必须可用、可审计；人类可手动释放异常残留占用，避免 agent 崩溃后永久锁死。释放不得自动复位设备。
11. UI 参考 yetone/magpie 的思路：当前工作对象优先、运行时目录、显式身份、共享状态、可恢复配置；不照搬其代码。

## 三、已查明的 mygo 边界

- mygo 的插件是编译期通过 `mygo.Use` 注册的 Go service + JS client，不是运行期从磁盘安装的仪器插件。
- `mygo.Protocol.Handle` 是 WebView 内部自定义 scheme 映射到 `http.Handler`，不是供外部浏览器访问的通用 HTTP 服务。
- 托盘可用 `mygo.NewTray`，但托盘图标本身不保活；关闭窗口需要隐藏并在退出标志允许时真正退出。
- 前端构建产物可嵌入可执行文件；远程访问仍需宿主自己提供 HTTP/TLS。
- mygo 主打纯 Go 无 cgo。Go 生态有 gotmc/visa 可覆盖 TCPIP/USBTMC/ASRL，但 Windows USBTMC 实机支持与 VXI-11/HiSLIP/GPIB 仍是待验证项；3458A 的 Keysight VISA 核心与 GPIB 不能假定纯 Go 可直接替代。

## 四、候选架构（请重点审查）

### 4.1 进程与产品形态

- 一个 mygo 可执行文件同时是托盘壳、Web 宿主和 HTTP API 服务；核心控制平面用 Go 标准库实现。
- 每台仪器插件是独立子进程，通过版本化 IPC 与宿主通信；插件崩溃不会拖垮宿主。首批既有仪器全部重写为 Go 插件，不建立 Python 仪器插件桥。
- 不采用 Windows 原生 Go `.so` 动态插件，也不把 mygo 编译期插件当作仪器运行期插件。
- 每个插件包包含 manifest、操作/状态/UI schema、Go 实现和测试；宿主启动时发现、校验版本、签名/信任、权限和能力，然后监督子进程。
- 迁移期允许旧 Python Console 作为临时 legacy backend 适配，但新仪器能力不走 Python；稳定后移除。

### 4.2 配置与复用

- 配置目录默认 `%LOCALAPPDATA%\InstrumentHub\config`，支持便携模式；包含全局设置、插件启用状态、仪器实例、通信参数、轮询、推送订阅、知识库索引和用户偏好。
- 插件包不含 IP、序列号或现场配置。实例配置引用 `plugin_id + plugin_version + config_profile`，同型号可创建多个实例。
- 配置变更走统一事务式写入、schema 校验、版本号、备份和审计；涉及输出/模式的变更需要额外确认。

### 4.3 结构化能力与 URL

- 插件 manifest 声明 operations、state fields、resources/couplings、risk/confirm、readback、poll、UI widgets、knowledge links。
- 宿主从同一份注册表生成：
  - REST/OpenAPI，例如 `POST /v1/instruments/{id}/operations/{op}`；
  - 通用批量/序列 DSL，支持变量、capture、循环、deadline，整批 non-interleaving；
  - MCP compact 工具面（devices/search/describe/call/batch）和可选 legacy 兼容面；
  - Web UI 面板。
- URL 是稳定产品 API，不暴露进程内函数签名；每次请求带 request_id、actor/session、expected state revision 和 lease token。
- 非幂等写请求需要 request_id 去重；结果不明时返回 outcome_unknown，不盲目重发。

### 4.4 通信解耦

- 定义统一 Transport 接口：Open、Write、Read、Query、ReadBlock、Flush、Close、Capabilities。
- 仪器插件只使用 Query/ReadBlock 等语义接口；TCP framing、TMC header、bulk endpoint、串口参数、VISA 资源串由 transport 处理。
- Transport 也插件化，可内置 Go transport，也可由独立 helper 进程提供 Vendor VISA/WinUSB/GPIB 能力。
- VISA 地址只是配置中的一种 transport 参数，不强迫所有仪器走 VISA；地址解析与身份校验仍在宿主/transport 层。
- 3458A 等特殊设备保留独立 transport helper，不阻塞主机和普通仪器插件。

### 4.5 状态、轮询与推送

- 宿主维护唯一 StateStore：快照、单调递增 seq、状态 revision、来源（agent/human/poll/device）、事件日志。
- 每设备一个 I/O 调度器；查询/写操作/轮询共享同一物理通道，完整 Write+Read 生命周期串行。
- 轮询默认关闭；支持字段子集、间隔、优先级、最大并发、连续错误断路器、无订阅者暂停；人类和 agent 都可配置，但高风险参数需要权限。
- Agent 通过 SSE/WebSocket/streamable HTTP 建立 session，订阅仪器/资源/事件类型；重要事件至少一次投递，带 seq 和 event_id。
- 断线后先给快照，再按 `since_seq` 补事件；重复事件可去重，缺口无法补齐时要求全量 resync。
- 服务只能推给在线 session；离线 agent 通过持久事件日志补收，不能假装实时推送成功。

### 4.6 占用与人工恢复

- 分开三个概念：物理状态、可见性/标记、控制权租约。
- 资源图支持 instrument、channel、coupling domain；插件声明影响范围，宿主执行硬冲突判定。
- 租约有 owner/session/purpose/TTL/heartbeat/fencing token；多资源原子申请，执行前在执行锁内再次验证。
- 状态标记与租约分离：可以标记“实验中”但不自动获得独占权；旁观不影响写权限。
- 人类可 emergency takeover/force release，必须填写理由并审计；被强占 agent 的后续写请求失败。
- 过期只撤销授权，不复位仪器； takeover 后标记 recovery_required，并提示人类/agent 核验真实状态。
- 服务重启后旧租约全部失效并从事件日志记录原因。

### 4.7 知识库与脚本

- 知识库是版本化本地内容库：手册片段、命令出处、操作示例、Python 测试片段、故障案例。
- 每条知识关联插件/操作/设备固件，支持搜索和 agent 检索 API。
- 脚本片段默认只展示和复制，不自动执行；执行需要单独 runner、权限白名单、用户确认和审计。
- Python 只允许作为知识示例或用户显式启动的测试 runner，不进入 mygo 宿主和既有仪器插件链路。

### 4.8 UI、远程与安全

- mygo 托盘 + 内嵌 WebView 加载同一前端；宿主同时监听 loopback HTTP，远程模式显式启用 TLS、认证和 RBAC。
- 本地默认只绑定 127.0.0.1；远程 UI 与 API 同源，避免 CORS。反向代理也必须保留认证、Origin/Host 校验和审计身份。
- UI 参考 Magpie：工作集、agent/占用、状态卡片、事件流、插件/配置/知识库；不是固定仪器清单。
- 插件子进程按能力授权：可访问哪些 transport、配置路径、网络目标和文件路径；新插件/新权限需要人类批准。
- 宿主保留全局危险命令黑名单、confirm 门、输出/模式联锁、审计和回读纪律，插件不能自行降级安全门。
- 远程访问不能绕过本机占用与 fencing；所有入口最终进入同一个 CommandBus。

## 五、请回答的问题

1. 候选架构中最错误的 3 个决定是什么？请给出替代方案和理由。
2. mygo 宿主 + Go 插件子进程 + 自建 HTTP API 的进程边界是否合理？IPC 应选 stdio JSON-RPC、gRPC、本地 TCP 还是其他？如何避免插件进程崩溃、半启动和版本不一致？
3. 仪器插件与 transport 插件的边界怎样划分最稳妥？纯 Go 无法覆盖 VISA/GPIB/WinUSB 时，helper 进程应该放在哪一层，如何保持单设备 I/O 串行和身份/错误归一？
4. 状态轮询与命令 I/O 如何共享调度器，才能既保证实时性又不让轮询拖垮操作或导致响应串台？
5. 强占、租约过期、人工释放、服务重启后的 fencing 与 recovery_required 模型是否足够？还缺哪些不变量？
6. 同一份能力 schema 生成 REST、MCP 和 UI 是否可行？哪些字段必须留在插件，哪些必须由宿主裁决？URL API 的稳定版本策略如何设计？
7. 远程 Web 与本地 Web 同源复用时，认证、CSRF/DNS rebinding、推送 session、插件权限应该如何落地？
8. 从现有 Python V2 到 mygo/Go 插件产品，给出风险最低的分期顺序。哪些设备应先迁移，哪些必须最后？如何保留回滚而不形成永久 Python 依赖？
9. 列出开工前必须做的 5 个技术验证（spike），每个给出通过/失败判据。
10. 你认为 MVP 应该砍掉哪些功能，先保证哪三条端到端链路？

## 六、期望输出

结论先行；然后给“必须修正/建议修正/可保留”的表格；再给推荐进程与模块边界、关键不变量、分期路线和 spike 清单。明确区分确定建议与待验证假设。不要写完整代码，不要泛泛而谈，不要假设 Python 可以继续承担既有仪器插件。

**A:**
Instrument V2 跨 Agent 服务架构评审
一、结论先行
有条件通过，暂不建议直接开工

总体方向合理，核心风险集中在三个地方：插件信任边界、物理 I/O 所有权边界、租约强制回收后的执行隔离。

从仪器控制系统的角度看，当前方案已经具备比较完整的产品架构雏形，但有几处设计仍停留在软件服务层的抽象，没有充分考虑仪器命令的物理副作用、通信超时后的不确定性，以及多个逻辑设备共享同一物理总线的情况。

我认为最需要修正的三个决定是：

优先级

	

候选决定

	

核心问题

	

建议




P0

	

把签名插件包、manifest 和子进程权限机制视为插件安全体系

	

子进程崩溃隔离不等于安全隔离。签名只证明来源，不能限制插件对当前 Windows 用户权限范围内资源的访问

	

将插件视为可执行代码，实行可信插件分级、操作系统级权限隔离和宿主代理 I/O




P0

	

每台仪器一个 I/O 调度器

	

物理总线、控制器、机箱等共享资源可能跨越多个仪器实例。单设备串行仍可能发生总线竞争和事务交错

	

使用资源图驱动的多级调度器，覆盖仪器、通道、机箱、物理接口和总线




P0

	

租约过期或强占后即可撤销旧控制权

	

fencing token 只能约束经过宿主的请求，不能自动终止已经发往仪器的命令或正在运行的旧 I/O

	

引入执行屏障、在途事务隔离、资源 quarantine 和 recovery_required 状态

另外还有四个重要问题：

关闭轮询时，重要物理状态变化不一定能够被发现。 电源前面板操作、外部控制器操作和设备自主状态变化，只有在仪器支持原生事件机制或者宿主继续进行检测时才能获知。

一次状态快照与事件补发需要原子一致性。 单纯先读快照，再按 since_seq 获取事件，设计不严谨时仍会出现漏事件窗口。

通用批量 DSL 的 non-interleaving 不意味着物理原子性。 批次中途失败、断电、超时，都可能留下部分执行的仪器状态。

同一份 schema 生成 REST、MCP、UI 可行，但不能把安全策略和业务语义也全部交给 schema。

建议保留 mygo + Go 宿主 + 独立插件进程的总体方向。宿主必须是控制权、I/O 调度、状态、审计和安全策略的唯一裁决者。

二、必须修正 / 建议修正 / 可保留

分类

	

设计项

	

评审意见




必须修正

	

插件签名和权限

	

必须区分代码来源可信、运行时隔离和设备访问授权




必须修正

	

单设备 I/O 调度

	

必须扩大到物理共享资源域




必须修正

	

强占和强制释放

	

必须增加在途操作屏障，不能立即将资源交给新 owner




必须修正

	

状态事件恢复

	

快照、seq、事件日志需要事务一致性




必须修正

	

轮询和重要状态推送

	

必须明确设备原生事件、命令回读和轮询的状态覆盖能力




必须修正

	

超时和插件崩溃

	

必须处理命令已经执行、响应却丢失的情况




建议修正

	

每个仪器一个插件进程

	

可以保留为默认隔离单元，但进程布局应考虑共享物理总线




建议修正

	

Transport 插件化

	

先建立宿主统一调度的 transport broker，再考虑运行时第三方 transport




建议修正

	

通用批量 DSL

	

MVP 暂时限制为有限的预定义操作序列




建议修正

	

UI schema

	

限制为宿主提供的安全 widget，避免插件注入同源任意 JavaScript




建议修正

	

expected state revision

	

应支持操作相关状态前置条件，避免无关状态变化导致误拒绝




建议修正

	

API/MCP 生成

	

共用能力描述，但分别设置 REST、MCP 和 UI 适配层




可保留

	

mygo 桌面壳

	

适合托盘、窗口和本地 UI 生命周期管理




可保留

	

独立 Go 插件进程

	

适合崩溃隔离、版本管理和生命周期监督




可保留

	

单一 StateStore

	

前提是事件持久化与状态 revision 有统一事务边界




可保留

	

配置事务与 schema 校验

	

应继续保留备份、版本迁移和审计




可保留

	

默认关闭轮询

	

符合仪器控制场景，必须配套状态新鲜度标记




可保留

	

Python legacy backend 迁移方案

	

仅作为既有设备的临时后端适配，不允许新设备依赖它

下面逐项分析。

三、问题 1：三个错误决定的详细分析
1.1 插件签名、权限声明和进程隔离混淆

候选方案有一个隐含假设：

插件经过签名、manifest 校验、权限授权，再放进独立子进程，就形成了比较完整的安全边界。

这个假设不成立。

Windows 普通子进程通常继承启动用户的安全上下文。假设某个插件拥有当前用户权限，它可能仍然能够：

读取当前用户有权访问的配置、凭据和文件。

连接其他网络地址。

启动额外进程。

访问宿主没有通过 IPC 暴露给它的其他资源。

绕过宿主直接与网络仪器通信。

宿主给插件声明 allowed_transports=["visa"]，本身不会阻止插件使用 WinSock 或其他库建立 TCP 连接。

签名解决的是代码来源与完整性问题。进程隔离解决的是部分故障传播问题。操作系统权限隔离才涉及访问控制。

推荐调整：将插件分成两个信任级别。

类型

	

使用场景

	

权限




Trusted Instrument Plugin

	

官方及经过审核的仪器插件

	

独立进程，受宿主调度，可以使用授权 transport




Restricted Third-party Plugin

	

将来允许第三方安装的插件

	

受限 Windows Token、AppContainer 或其他 OS 隔离机制，默认不能直接访问设备和任意网络

实际执行：

官方插件包使用代码签名和 manifest 签名。

宿主验证包内全部文件的 hash，避免 manifest 签名后替换实现文件。

权限授权按插件、实例、transport、操作范围分别保存。

插件不直接获得任意 TCP、USB、VISA 权限。

设备通信通过宿主授权的 transport broker。

如果当前 Windows USB/VISA 设备访问方式无法放进 AppContainer，就明确将该插件标记为可信代码，不能宣称它获得了完整沙箱保护。

尤其要避免一个设计：允许第三方插件直接执行任意 SCPI，同时仅靠宿主全局危险命令黑名单保护仪器。

宿主无法可靠地通过任意字符串黑名单识别所有设备特有的危险命令。安全策略必须和受信任的操作实现绑定。

1.2 每设备调度器不等于物理资源互斥

这是对仪器控制影响最大的结构性问题。

假设：

DMM-A 通过 GPIB0::10 访问。

DMM-B 通过 GPIB0::11 访问。

两个仪器分别运行在两个插件子进程。

两个插件拥有各自的设备锁。

此时两个调度器认为各自独占设备，实际却同时使用 GPIB0 控制器。

可能发生总线事务交错。

类似的问题还会出现在：

USB Hub 和共享 USB 控制器。

PXI 机箱。

同一物理设备的多个逻辑通道。

多仪器之间的触发、同步和联锁关系。

共用外部开关矩阵的多台仪器。

所以调度器需要两个层次：

设备操作调度器 + 物理资源冲突调度器。

物理资源图示意：

纯文本
GPIB Controller 0
    |
    +---- GPIB Bus Lock
              |
              +---- Instrument A
              |
              +---- Instrument B
              |
              +---- Instrument C

USB Controller 1
    |
    +---- USB Hub
              |
              +---- Instrument D
              +---- Instrument E

Instrument F
    |
    +---- Channel 1
    +---- Channel 2

每个操作声明自己的资源影响集合，宿主计算真正需要占用的资源集合。

例如：

操作

	

资源占用




DMM-A 读取电压

	

GPIB Bus 0 + DMM-A




DMM-B 读取电阻

	

GPIB Bus 0 + DMM-B




示波器读取 CH1 波形

	

Scope + CH1




示波器修改时基

	

Scope + Acquisition Domain




电源修改 CH1 输出

	

PSU + CH1 + Output Domain

宿主必须原子地获得整个资源集合，不能先获得设备锁，再等待总线锁，同时让另一个操作以相反顺序申请资源。

推荐按稳定的全局资源顺序申请，或者使用专门的资源集合调度器，避免死锁。

1.3 强占只撤销租约，不代表旧操作已经停止

这是当前架构里最危险的隐含假设。

考虑这个具体时序：

Agent A 持有 PSU 的独占租约。

A 调用设置输出电压的操作。

命令已经发送到仪器。

仪器尚未返回响应。

A 网络断开。

租约过期。

人类强占设备。

Agent B 获得新的 fencing token。

A 原来启动的 I/O 事务仍在运行。

此时，新的 fencing token 能拒绝 Agent A 后续经过宿主的请求，但它无法撤销已经被仪器接收的命令。

更加严重的情况是：旧插件进程仍然存活，直接通过 transport helper 发送第二个命令。

因此需要明确：

强占分成授权撤销和物理执行隔离两个阶段。

建议流程：

纯文本
ACTIVE
  |
  | Lease expired / Force release
  v
REVOKING
  |
  | Increment resource generation
  | Reject old fencing tokens
  | Cancel queued operations
  v
DRAINING
  |
  | Wait for in-flight I/O
  | Or terminate isolated worker
  | Close / quarantine transport
  v
RECOVERY_REQUIRED
  |
  | Human inspection and readback
  v
AVAILABLE
  |
  | New lease
  v
ACTIVE

如果旧操作已经超时，宿主无法证明仪器没有执行命令，那么必须保持 RECOVERY_REQUIRED。

不能因为旧租约消失，就把设备标记为可正常控制。

四、问题 2：进程边界与 IPC 方案
2.1 推荐进程模型

我建议采用三个层次，必要时第四层：

Process A：InstrumentHub Host

MyGo 桌面宿主，唯一控制平面

HTTP / REST / MCP

AuthN / AuthZ / Session

CommandBus

StateStore / EventLog

LeaseManager / Fencing

ResourceScheduler

TransportBroker

PluginSupervisor

Web 静态资源与 UI

版本化双向 IPC，宿主监督生命周期

Process B：Instrument Worker

按仪器实例隔离

SCPI 命令语义

参数和状态解析

操作执行

readback 规则

型号/固件差异

Process C：Transport Helper

按供应商 I/O 栈或物理资源隔离

Vendor VISA

GPIB

WinUSB

原生 DLL

驱动相关操作

Go 原生 TCP、串口等 transport 可以由 Host 的 TransportBroker 管理；需要特殊运行环境的通信后端才使用独立 helper。

唯一受授权的物理 I/O 入口

Physical Instruments

TCP/IP、USB、GPIB、串口、VISA 等

这里有一个重要调整：

仪器插件进程不能自行决定物理设备的最终访问权。

插件可以持有逻辑 Transport Client，但实际通信请求必须经过宿主调度授权的 broker。

否则，Host 持有的 fencing token、资源锁和取消机制都可能被插件绕过。

我建议：

Host 负责打开和管理 Go 原生 transport。

Worker 调用操作时，获得具有明确资源范围的临时 transport session。

Worker 发出的通信动作经过 TransportBroker。

Vendor helper 只接受来自受信任宿主 broker 的请求。

设备状态只能由 Host 提交到 StateStore，插件不能直接修改数据库。

2.2 IPC 选择

三种方案的比较：

IPC

	

优点

	

缺点

	

建议




stdio + framed JSON-RPC

	

父子关系明确，无监听端口，调试方便

	

需要自行规定 framing、背压和二进制传输

	

首选




gRPC + Named Pipe

	

类型强、接口成熟、支持流式传输和 Windows ACL

	

需要额外依赖及跨语言运行约定

	

大数据或复杂 helper 可选




localhost TCP

	

Go 生态通用，部署和调试方便

	

端口暴露、身份验证、端口竞争和错误配置风险

	

不作为默认

我的首选是 stdio 双向 JSON-RPC，采用明确的长度前缀 framing。

具体约定：

stdin/stdout 专门传输协议帧。

stderr 专门输出日志。

每个请求具有唯一 request_id。

请求和响应都有 operation_id、deadline、connection_generation。

取消请求具有明确语义。

帧大小必须有硬限制。

控制消息和大型二进制块采用不同的数据编码策略。

协议支持请求超时、插件通知和宿主主动健康检查。

不要把大型波形数据转换成一大段 JSON Base64 后一次性传输。

可以使用二进制帧、分块流，或者由 Host 管理的临时数据文件句柄。

对于单台示波器读取几 MB 甚至更大的波形数据，IPC 数据路径必须经过实测。

gRPC 的优势在于类型约束和流式语义，但它不会自动解决进程可信度、设备互斥或事务恢复问题。

2.3 插件启动和崩溃处理

不能采用简单的：

纯文本
发现插件 → 启动进程 → 注册能力

建议有明确的状态机：

状态

	

含义




DISCOVERED

	

找到插件包




VERIFIED

	

签名、hash、manifest、版本和权限通过




SPAWNING

	

正在创建子进程




HANDSHAKING

	

正在交换协议能力




INITIALIZING

	

执行无副作用的连接初始化




READY

	

可以接收操作




DEGRADED

	

部分能力不可用




FAILED

	

启动或通信失败




STOPPING

	

正在排空并关闭

进入 READY 前，至少检查：

插件 ID 和版本与 manifest 一致。

IPC 协议版本兼容。

manifest hash 与经过验证的包一致。

实际实现声明的能力符合已批准能力。

transport 授权已经建立。

必要的设备身份核验成功。

设备初始化阶段禁止默认执行复位、清除输出、切换模式等有副作用的操作。

Windows 进程监督建议使用 Job Object。

将插件 worker 及其子进程纳入宿主管理的 Job Object，并设置 JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE。这样宿主退出时可以清理整个进程树。Windows 文档明确支持通过该限制在 Job Object 最后一个句柄关闭时终止关联进程。
Microsoft Learn
+1

还必须区分：

Worker 崩溃。

Worker 卡死。

Transport 断开。

Instrument 无响应。

Instrument 已执行命令但响应丢失。

这些故障不能统一处理为 plugin unavailable。

对运行中的写操作，插件崩溃后应返回 outcome_unknown，使相应资源进入待核验状态。重新启动插件也不能自动重放该操作。

2.4 版本策略

至少维护四种独立版本：

版本

	

管理对象




Host API Version

	

REST/MCP 对外接口




Manifest Schema Version

	

插件声明格式




Plugin IPC Version

	

Host 和 Worker 的通信协议




Instrument Plugin Version

	

具体仪器实现及能力

不能让四者共用一个版本号。

实例配置应该固定 plugin 版本，升级采用显式迁移：

纯文本
旧实例配置
    ↓
验证目标插件版本
    ↓
执行配置迁移
    ↓
启动新 Worker
    ↓
执行非破坏性健康检查
    ↓
确认 READY
    ↓
切换插件实例

切换之前必须排空操作并撤销旧租约。

如果新版本启动失败，应保留旧插件和原配置，恢复路由。不能在正在执行电源输出操作时热替换插件。

五、问题 3：Instrument Plugin 与 Transport Plugin 的边界

这个边界值得重新定义。

当前 Transport 的定义过于抽象，尤其是 Query、Flush 和 Capabilities。

3.1 推荐职责划分

功能

	

Instrument Plugin

	

Transport Layer

	

Host




SCPI 命令语义

	

负责

	

不负责

	

审核安全策略




命令参数校验

	

设备专用校验

	

不负责

	

公共约束校验




响应解析

	

负责

	

负责字节级传输完整性

	

记录错误




VISA 地址解析

	

提供设备需求

	

负责资源打开

	

校验配置和授权




USBTMC framing

	

不负责

	

负责

	

管理资源权限




GPIB EOI/EOS

	

不负责

	

负责

	

管理共享总线锁




数据块读取

	

决定读取语义

	

负责分块和传输

	

承担限流和超时




仪器身份核验

	

负责解释身份

	

负责传输

	

负责允许实例绑定




资源冲突

	

声明影响范围

	

提供物理资源信息

	

最终裁决




回读语义

	

负责

	

提供响应

	

强制执行策略




风险和确认

	

声明风险提示

	

无权降级风险

	

最终裁决

例如：

某台电源的 set_voltage 操作：

Instrument Plugin：

检查电压范围。

查询当前输出模式。

生成型号对应的 SCPI 命令。

请求 TransportBroker 发送命令。

请求读取实际设定值。

解析响应。

返回结果和经过确认的状态数据。

Transport：

管理 TCP/VISA session。

按设备约定发送字节。

管理终止符和传输超时。

正确读取响应。

管理二进制块和通信错误。

Host：

验证 owner、租约、fencing token。

申请资源集合。

判断操作是否需要确认。

检查状态前置条件。

限制执行时间。

审计原始操作和执行结果。

提交状态变更及事件。

3.2 不建议直接把 Query 当作完整 Transport 原语

Query 对 SCPI 很自然，但过度依赖它会把传输语义和设备语义混在一起。

建议抽象成：

Write

Read

Exchange

ReadBlock

Flush

Close

Capabilities

其中 Exchange 是 Transport 层提供的原子写读事务。

但是复杂仪器操作通常有多个通信步骤：

纯文本
设置测量模式
    ↓
确认测量模式
    ↓
等待采集完成
    ↓
读取数据
    ↓
解析数据

因此还需要 Host 调度器提供一个事务级执行边界。

事务期间，所有属于同一操作的 I/O 都在既定资源集合保护下完成。

需要特别规定：Flush 不能被当作安全通用的恢复手段。它可能丢弃尚未读取的响应，造成协议同步状态变化。恢复动作必须由设备类型和通信后端共同确定。

3.3 VISA Helper 应该放在哪一层？

放在 Transport 层的最底部。

推荐：

纯文本
Instrument Worker
       |
       | Transport RPC
       v
Host TransportBroker
       |
       +---- Go TCP Transport
       |
       +---- Go Serial Transport
       |
       +---- Go USBTMC Transport
       |
       +---- Vendor VISA Client
                    |
                    v
              VISA Helper
                    |
                    v
              Vendor VISA DLL
                    |
                    v
                GPIB / USB

不要把 VISA Helper 放进 3458A 的 Instrument Plugin 内部。

否则以后增加其他 VISA 设备时，会重复建设 Vendor API、错误处理、会话管理和互斥设施。

VISA Helper 的职责：

管理 vendor VISA resource manager。

管理 VISA session。

做资源字符串解析及打开。

返回标准化 I/O 结果。

管理 VISA 超时与状态码。

保存原始厂商错误信息。

在传输断开时清理相应 session。

不执行设备复位或任何仪器级恢复命令。

3.4 必须注意 gotmc/visa 的实际覆盖范围

当前公开的 gotmc/visa README 列出的驱动是 TCPIP、USBTMC 和 ASRL。它的设计也采用按需注册具体接口驱动的方式。这个信息不能作为 Windows 实机 USBTMC 兼容性或 GPIB 完整支持的证明。
GitHub
+1

Keysight 官方文档则明确列出其 Windows VISA 对 GPIB、VXI、串口、LAN、PXI 和 USB 的支持。
helpfiles.keysight.com
+1

所以我建议：

设备/接口

	

首选实现




TCP Socket SCPI

	

Go 原生




VXI-11 / HiSLIP

	

独立验证 Go 实现




串口

	

Go 原生，验证驱动和设备行为




USBTMC

	

先做 Windows 实机验证，再决定原生 Go 或 helper




GPIB

	

Vendor VISA Helper




3458A + Keysight VISA

	

保留 Vendor VISA Helper




特殊 PXI/VXI

	

根据具体厂商栈决定 helper

尤其不能把 GPIB 当成 USBTMC 的一个变体。

3.5 身份与错误归一

每次 transport session 建立时，宿主都应保存：

纯文本
instrument_instance_id
plugin_instance_id
transport_type
physical_resource_key
resource_generation
transport_session_id
device_identity
connection_generation

device_identity 至少保存：

厂商。

型号。

序列号。

固件版本。

识别时间。

识别来源。

同一 VISA 地址重新连接后，如果识别到的序列号与配置实例不匹配，应阻止自动控制。

错误归一也不能只转换成一个字符串。

建议有以下错误类别：

错误类别

	

含义




connection_failed

	

无法连接




permission_denied

	

设备访问权限不足




timeout_before_write

	

确定未发送命令




timeout_after_write

	

命令可能已经送达




response_timeout

	

等待响应超时




framing_error

	

响应边界或协议解析错误




short_transfer

	

数据不完整




device_error

	

仪器返回设备错误




transport_disconnected

	

通信过程中断开




outcome_unknown

	

操作结果无法确定




transport_desynchronized

	

通信流可能已失去同步

原始 VISA/WinUSB/系统错误码应保留，不能只给 agent 一个通用错误字符串。

六、问题 4：状态轮询和命令 I/O 共用调度器

这是需要在开始实现前确定的核心机制。

我建议采用一个以操作事务为调度单位、以物理资源冲突图为互斥依据的优先级调度器。

4.1 不要给轮询建立独立 I/O 通道

正确结构：

纯文本
                   Resource Scheduler
                         |
              +----------+----------+
              |          |          |
           Human       Agent       Poll
           Queue       Queue       Queue
              |          |          |
              +----------+----------+
                         |
                   Resource Locks
                         |
                    CommandBus
                         |
                   Instrument Worker
                         |
                   TransportBroker
                         |
                     Transport

轮询必须使用正式的 Instrument Worker 和 TransportBroker。

否则就会出现：

Agent 操作正在读取响应。

Poller 同时发出查询。

两个响应在同一通信流中交错。

一个请求读取到另一个请求的响应。

状态被错误提交。

对 SCPI 这类基于命令和响应流的协议，必须确保同一个响应通道始终只有一个未完成的请求。

4.2 调度优先级

建议至少有三类：

优先级

	

类型

	

规则




P0

	

安全相关操作和紧急人类操作

	

按权限及安全规则执行




P1

	

普通 Agent / Human 操作

	

满足资源条件后执行




P2

	

Polling

	

仅在资源空闲且符合预算时执行

这里有两个注意事项。

第一，优先级不能覆盖互斥。

如果示波器正在执行一个不可中断的二进制波形读取，新的高优先级操作不能直接抢占数据流。

第二，必须避免低优先级轮询永久饥饿，建议使用有限等待时间、优先级老化和轮询预算管理。

4.3 Polling 必须在事务边界被调度

例如一个电源设置电压操作：

纯文本
Acquire resources
    |
    v
Read current mode
    |
    v
Write voltage command
    |
    v
Read voltage setting
    |
    v
Verify readback
    |
    v
Commit state + event
    |
    v
Release resources

整个过程是一个不可交错的事务。

轮询只能在事务前或事务后插入。

对于复杂设备，可以定义一个操作由多个低层通信事务组成，但 Host 必须知道它们属于同一个逻辑执行区间。

尤其注意：不能让插件把操作拆成多个 RPC，再在两个 RPC 中间释放设备锁。

4.4 轮询队列不能积压

轮询系统很容易出现隐蔽故障：

假设仪器某次查询花费 3 秒，配置轮询周期 500 ms。

如果采用简单定时任务，每 500 ms 新建一个轮询请求，那么恢复正常后会出现大量历史轮询请求积压。

它们会消耗本应留给操作的时间。

建议：

同一设备同一字段集合最多有一个待执行轮询。

当前轮询未完成时，新的轮询请求直接合并或跳过。

不积累历史 tick。

Polling 设置最小合法间隔。

使用 token bucket 控制设备轮询预算。

连续超时触发 circuit breaker。

恢复时进行一次受控探测。

无订阅者时暂停非必要轮询。

设备写操作排队时降低轮询优先级。

如果某个轮询操作可能改变仪器设置、清除状态或者消费数据，就不能仅凭它是 Query 就将它归为无副作用轮询。

4.5 状态新鲜度必须是正式数据

建议每个状态字段有：

纯文本
value
quality
source
observed_at
committed_at
field_revision
connection_generation

例如：

纯文本
output_enabled:
    value: true
    quality: stale
    source: command_readback
    observed_at: 2026-11-30T05:00:00Z

quality 至少区分：

confirmed

derived

stale

unknown

同时可以将 age 作为运行时计算属性。

有一个必须明确的产品限制：

轮询默认关闭时，系统无法保证发现所有物理状态变化。

例如人类直接按下电源前面板 OUTPUT OFF：

如果仪器支持主动事件、SRQ 或设备事件通知，宿主可以及时检测。

如果只能通过 SCPI 查询获得状态，那么必须轮询或等待下一次查询。

如果两者都没有，就无法及时知道该物理状态已经改变。

所以 agent 收到的 output_enabled=false，必须能够区分：

设备事件确认。

本系统命令执行后回读确认。

最近一次轮询确认。

已超过有效观察时间。

当前未知。

不能把“某次 Agent 命令成功”误认为“仪器当前仍处于该状态”。

4.6 通信超时后不能直接释放并继续

例如：

纯文本
WRITE :OUTP ON
       |
       v
Read response timeout
       |
       v
Release device mutex
       |
       v
Next operation starts

这是错误处理方式。

因为第一条命令可能已经执行，通信流也可能没有正确恢复。

建议：

纯文本
Response timeout
       |
       v
Mark transaction outcome_unknown
       |
       v
Mark transport session desynchronized
       |
       v
Stop new operations for affected resource
       |
       v
Model-specific recovery / reconnect
       |
       v
Safe readback and state reconciliation
       |
       v
Clear quarantine only when justified

绝不能用盲目重发原命令作为通用恢复方法。

七、问题 5：租约、强占、fencing 与 recovery_required

目前设计方向正确，但需要补充几个硬不变量。

5.1 租约与实际执行分离

租约回答的是：

谁当前有权发起操作？

资源执行锁回答的是：

此时是否可以开始一个物理操作？

它们应当分开。

建议模型：

纯文本
Lease:
    owner
    session_id
    purpose
    resource_set
    ttl
    heartbeat
    fencing_token

Execution:
    operation_id
    actor_id
    resource_set
    fencing_token
    start_time
    deadline
    execution_state

租约过期以后：

不接受新操作。

不允许旧 session 续租。

增加对应资源的 generation。

取消尚未开始的请求。

在途操作按照事务结果处理。

未知结果进入恢复流程。

不能将租约到期等价于物理操作已经停止。

5.2 fencing token 需要在每一层检查

建议 fencing 不变量：

检查位置

	

必须验证




REST/MCP 入口

	

当前 owner、session、权限、token




CommandBus

	

token 与操作所需资源匹配




ResourceScheduler

	

资源 generation 未变化




Worker RPC

	

当前 operation 对应授权有效




TransportBroker

	

当前事务仍属于有效资源 generation




Helper

	

请求来自授权 broker，资源/session 没有被撤销

如果 Worker 可以绕过 TransportBroker 直接发 TCP/USB/VISA，那么这套 fencing 只能保护正常路径，不能保护绕过路径。

所以物理 I/O 所有权必须集中。

5.3 Force Release 不应立即授予普通写权限

我建议把接口语义拆成三个动作：

动作

	

语义




Revoke Lease

	

撤销原 owner 的控制授权




Emergency Takeover

	

进入紧急接管流程




Recover Resource

	

核验实际设备状态后解除隔离

其中：

Emergency Takeover 可以在明确授权下获得恢复操作权限，但在资源恢复完成前，应限制普通写操作。

例如：

纯文本
AVAILABLE
    |
    v
EXCLUSIVE_OWNER_A
    |
    v
FORCED_REVOKE
    |
    v
RECOVERY_ONLY_OWNER_HUMAN
    |
    v
IDENTITY_CHECK
    |
    v
STATE_READBACK
    |
    v
HUMAN_ACKNOWLEDGEMENT
    |
    v
AVAILABLE

人类必须可以手动清理异常残留占用，但应当明确区分“清除软件占用记录”和“证明物理设备处于安全状态”。

两者需要不同的审计事件。

5.4 共享占用需要操作级规则

建议不要把 shared 定义成可以同时执行任意操作的权限。

例如两个 Agent 同时持有示波器共享租约：

Agent A 修改时基。

Agent B 读取波形。

Agent A 更改采样率。

Agent B 读取采样配置。

即使每个命令串行，Agent B 得到的波形也可能与原来预期的测量配置不一致。

因此：

访问模式

	

建议语义




Mark

	

仅标记用途，不授予设备操作权




Observe

	

允许观察和订阅，不授予写权限




Shared

	

只允许插件和 Host 判定安全的共享操作




Exclusive

	

获取资源集合的独占控制权




Force Takeover

	

撤销旧 owner，并进入恢复流程

设备级 shared 也要服从 operation-level access policy。

某些读操作会改变仪器内部状态，例如消费读取缓冲区，所以插件必须能声明其实际副作用。

5.5 服务重启需要 boot epoch

除了单调递增 fencing token，建议再引入 boot_id。

例如：

纯文本
boot_id = random UUID
resource_generation = monotonically increasing integer
fencing_token = boot_id + resource_generation

服务重启：

产生新 boot_id。

所有旧租约失效。

旧 session 无权继续操作。

清理所有子进程和 helper。

重新发现设备。

读取持久化的未完成操作记录。

所有中断且可能已经发送的写操作进入 outcome_unknown。

对相关设备设置 recovery_required。

另外，租约 TTL 必须使用单调时钟计算，不能依赖墙上时钟。否则系统时间调整可能改变过期判断。

5.6 建议的关键状态模型

物理状态与访问状态分开：

纯文本
PhysicalState:
    known
    unknown
    stale
    faulted

ControlState:
    available
    shared
    exclusive
    revoking
    draining
    recovery_required
    quarantined

这能避免出现一种严重的状态失真：

设备通信失败，但 UI 仍然显示“独占占用成功，设备正常”。

5.7 必须增加的审计事件

至少包括：

lease_acquired

lease_renewed

lease_expired

lease_revoked

force_takeover_requested

force_takeover_approved

fencing_generation_changed

operation_cancel_requested

operation_outcome_unknown

transport_quarantined

recovery_started

recovery_completed

recovery_rejected

service_restart_reconciliation

对强占和恢复操作，审计内容需要包括原 owner、新 owner、操作者身份、原因、资源范围和当时存在的在途事务。

八、问题 6：统一 Schema 生成 REST、MCP、UI

这条路线可行，但必须区分能力描述、运行策略和交互呈现。

建议分为三个 Schema 层。

6.1 Plugin Capability Schema

由插件提供设备知识。

包括：

字段

	

归属




plugin_id、型号、固件范围

	

插件




operation_id

	

插件




参数 schema

	

插件




返回值 schema

	

插件




状态字段类型、单位

	

插件




字段解释与枚举值

	

插件




操作对设备的影响范围声明

	

插件




设备专用风险提示

	

插件




readback 方法

	

插件




操作的副作用声明

	

插件




Polling 字段与推荐频率

	

插件




transport 需求

	

插件




手册和知识库链接

	

插件

其中资源影响范围由插件声明，最终冲突关系由 Host 根据资源图裁决。

6.2 Host Policy Schema

这些东西必须由宿主负责：

是否允许该操作。

当前 actor 是否具有权限。

是否需要独占租约。

是否需要人工确认。

是否需要限制电压、电流、频率或功率。

是否存在安全联锁。

是否允许批量调用。

请求是否过期。

request_id 是否重复。

fencing token 是否有效。

是否允许读取或写入指定资源。

操作结果应如何审计。

readback 是强制还是可选。

发生异常时资源如何隔离。

特别强调：

插件声明操作风险只能提高安全要求，不能降低宿主设定的安全等级。

例如一个插件把 output_enable 错标为 low，宿主仍然要根据自己的危险操作规则执行确认。

6.3 Presentation Schema

UI schema 仅描述安全的显示方式。

例如：

纯文本
panel
  ├── status_card
  ├── numeric_field
  ├── enum_selector
  ├── boolean_indicator
  ├── command_button
  ├── waveform_view
  └── event_table

操作组件关联 operation_id，按钮确认流程交给 Host。

不要允许普通插件通过 manifest 提供任意 JavaScript，然后直接运行在 UI 的同源 WebView 中。

这会产生几个风险：

读取或窃取 UI 中的身份凭据。

绕过前端权限控制。

调用未经过宿主 UI 约束的接口。

与宿主的高权限窗口共享脚本环境。

MVP 使用宿主内置 widget 足够。

以后要开放定制 UI，可以单独研究 iframe 隔离、独立 Origin 和受限消息桥。

6.4 REST API 设计

目前的：

纯文本
POST /v1/instruments/{id}/operations/{op}

方向正确。

建议把系统 API 与插件能力区分开：

纯文本
/v1/instruments
/v1/instruments/{id}
/v1/instruments/{id}/state
/v1/instruments/{id}/operations
/v1/instruments/{id}/operations/{op}

/v1/leases
/v1/leases/{id}
/v1/leases/{id}/renew
/v1/leases/{id}/release

/v1/sessions
/v1/events
/v1/knowledge/search

/v1/plugins
/v1/plugins/{plugin_id}

命令调用的请求元数据建议包括：

纯文本
request_id
expected_control_revision
lease_id
fencing_token
deadline
arguments

actor_id 和 session_id 应由认证上下文确定，不能信任 Agent 自行填写的值。

另一个值得修改的点是 expected state revision。

如果设备某个无关测量字段刚刚被轮询更新，就让本来合法的电压操作因全局 revision 变化被拒绝，体验会很差。

建议拆出：

state_revision：整个状态快照版本。

control_revision：影响控制决策的配置或安全状态版本。

field_revision：具体字段版本。

connection_generation：物理连接代次。

写操作可以明确指定依赖的字段及版本。

6.5 非幂等请求

request_id 去重必须持久化。

建议规则：

情况

	

处理




同 request_id、同参数、操作完成

	

返回原结果




同 request_id、同参数、仍在执行

	

返回执行中




同 request_id、不同参数

	

冲突




超时且确认未发送

	

可以根据调用方策略重新提交




已发送但无确定响应

	

outcome_unknown




outcome_unknown 的旧 request_id 再次提交

	

返回未知结果，不重复执行

否则设备输出切换、单次触发和校准调整都可能被 agent 的自动重试重复执行。

6.6 MCP 设计

compact 工具面保留。

建议：

纯文本
devices/search
devices/describe
devices/state
leases/acquire
leases/release
operations/call
operations/batch
events/subscribe

但有两个限制：

MCP 的身份必须绑定真实认证主体，不能使用 agent 自报名称作为权限依据。

MCP、REST、UI 都只能调用同一个 CommandBus，不能分别实现自己的写操作逻辑。

人工确认也必须在 Host 产生一个绑定到具体请求的批准记录。

批准记录应绑定：

actor。

具体设备。

operation_id。

完整参数 hash。

资源 generation。

有效期。

一次性使用标记。

只提供 confirm=true 不够，容易导致确认信息在调用参数变化后被错误复用。

6.7 URL 稳定版本策略

建议四层版本彼此独立：

纯文本
REST API:             /v1
Plugin Manifest:      schema_version
Plugin IPC:           protocol_version
Instrument Capability: plugin version + operation schema

API 向后兼容规则：

新增可选参数：允许。

新增状态字段：允许。

新增 operation：允许。

删除字段：需要弃用周期。

修改已有参数语义：视为 breaking change。

修改风险、单位、量程解释：应发布新的操作 schema 版本或显式迁移。

不允许插件升级后悄悄改变已有 URL 的操作含义。

URL API 稳定不意味着插件内部实现永远不变。两者通过兼容层分离。

九、问题 7：本地 Web 与远程 Web 的安全设计

这里我建议做一个重要架构选择：

前端核心功能完全使用 HTTP API 和事件流，MyGo 的原生 Go/JS Binding 只负责桌面壳能力。

例如托盘菜单、通知、窗口控制可以由 MyGo 绑定提供。

仪器查询、命令调用、状态更新则统一进入 HTTP API。

原因是 MyGo 的 WebView 页面可以调用其生成的 TypeScript 服务接口，但普通浏览器没有 MyGo 运行时，相关调用会失败。官方文档也明确描述了这一运行环境差异。
MyGo
+1

如果把设备操作做成 MyGo 原生绑定，那么 UI 最终会出现两种执行路径。

这会直接削弱统一认证、审计和调用语义。

7.1 建议使用统一 HTTP Origin 的思路

建议：

纯文本
                    Same frontend build
                           |
              +------------+------------+
              |                         |
          MyGo WebView             Remote Browser
              |                         |
      http://127.0.0.1             https://host
              |                         |
              +------------+------------+
                           |
                    Same HTTP Handlers
                           |
                       CommandBus

具体方式：

前端构建产物嵌入可执行文件。

Host 提供标准 HTTP 服务。

本地默认监听 loopback。

WebView 加载本地 HTTP 服务上的页面。

远程浏览器加载 HTTPS 页面。

前端通过相对 URL 访问 /v1/...。

两个入口调用完全相同的 handler。

这样可以避免利用自定义 scheme 模拟远程 HTTP 服务。

MyGo 的 Protocol.Handle 确实能够通过 http.Handler 为 WebView 提供自定义协议内容，但它的作用是 WebView 内部资源服务，不应取代独立的外部 HTTP 监听器。
MyGo
+1

7.2 本地服务也必须认证

不要认为绑定 127.0.0.1 就已经安全。

恶意网站可以尝试访问用户机器上的 localhost 服务。

尤其需要防范 DNS rebinding：

攻击者控制的网页将域名解析到本机。

浏览器访问本地仪器服务。

如果服务器不验证 Host 和 Origin，就可能接受不可信网页发起的请求。

OWASP 专门将桌面应用和本地 HTTP 服务列为 DNS rebinding 测试对象，并建议验证 Host、认证本地请求及检查跨站状态修改请求。
GitHub
+1

本地安全配置至少包括：

项目

	

要求




Bind

	

默认只绑定 127.0.0.1 和必要的 ::1




Host

	

严格匹配允许的 Host 和端口




Origin

	

严格允许实际 UI 来源




CORS

	

禁止通配符




Authentication

	

本地请求也必须验证身份




CSRF

	

所有状态修改请求验证 CSRF




Cookie

	

HttpOnly、SameSite，支持时设置 Secure




HTTP Methods

	

对写请求严格限制方法和 Content-Type




DNS rebinding

	

拒绝不允许的 Host 和 Origin




API Token

	

不通过 URL query 暴露

7.3 人类和 Agent 的身份分离

推荐两套认证体系。

人类身份：

登录账号或本机受信任会话。

UI Session。

RBAC。

手工批准高风险操作。

人工释放占用权限。

应急接管权限。

Agent 身份：

每个 Agent 独立 token。

Token 具有资源范围。

Token 具有操作范围。

Token 可以撤销。

Token 绑定 Agent principal。

Agent 不具备人工确认权限，除非系统明确设置独立的授权规则。

不要使用一个全局 API Key 给所有 Agent 共用。

否则审计日志只能看到“agent”，无法判断具体哪个主体做了什么。

7.4 远程 HTTPS 与反向代理

远程模式需要显式启用。

最低要求：

TLS 1.2 或更高版本。

身份认证。

RBAC。

精确 Origin 验证。

精确 Host 验证。

请求大小和频率限制。

所有写操作审计。

推送 session 授权。

Token 撤销。

代理身份可信配置。

反向代理只能从管理员明确配置的可信代理地址接受转发身份信息。

不允许客户端自己提交：

纯文本
X-Forwarded-For
X-Forwarded-Host
X-Forwarded-User

然后被直接当成真实身份。

7.5 SSE / WebSocket Session

MVP 建议选择 SSE。

因为仪器操作本身已经通过 POST/REST 进行，状态变化只需要服务器向 Agent 推送。

每个 Agent session：

绑定 actor。

绑定订阅资源。

绑定事件权限。

绑定事件 cursor。

有最大连接数限制。

Token 撤销后断开。

事件推送前再次验证订阅范围。

事件顺序以 seq 为准，不以时间戳为准。

7.6 Snapshot + Event Replay 必须原子化

我建议增加一个专门的恢复接口：

纯文本
GET /v1/events/resume?since_seq=N

宿主在同一个数据库一致性快照中获得：

当前状态快照。

快照对应的最大 seq。

从 since_seq 到该最大 seq 的事件。

是否存在无法补齐的事件缺口。

示意：

纯文本
Client last_seq = 100

Atomic resume transaction:
    snapshot_seq = 150
    snapshot = current_state_at_150
    events = [101 ... 150]

Response:
    snapshot
    snapshot_seq
    replay_events
    replay_complete

Then live stream:
    events > 150

客户端可以用快照恢复当前状态，历史事件用于补充事件流和审计视图。

这两个用途要区分，避免用较早的 replay event 覆盖较新的快照。

如果日志保留期不够：

纯文本
replay_complete = false
full_resync_required = true

不能假装事件已经全部补齐。

7.7 StateStore 与 EventLog 的事务关系

建议使用 SQLite WAL 或其他能够实现可靠事务持久化的本地数据库。

每次重要状态变更：

纯文本
BEGIN TRANSACTION

Update State
Increment State Revision
Append Event
Append Audit Record
Append Outbox Record

COMMIT

然后由独立 publisher 将已提交事件推给在线 session。

这样不会出现：

状态已经更新，但事件永远没有记录。

事件已经发出，但数据库提交失败。

事件 seq 已经增加，状态却仍是旧版本。

服务只能向在线 session 实时推送。离线 Agent 的补收必须依赖持久化事件日志、重连 cursor 和必要的 ACK，不能仅凭一条 SSE write 成功就宣称 Agent 已收到事件。

十、问题 8：从 Python V2 迁移到 Go 的最低风险路线

这里需要避免两个极端：

一次性重写全部仪器。

长期让 Python Console 与新 Go Host 并列控制同一设备。

第二种情况会逐渐演变成双状态源、双锁系统和永久兼容层。

推荐采用单入口、单控制权、按设备实例渐进迁移。

8.1 迁移阶段

Phase 0：冻结旧系统并建立设备基线

建立每台设备的完整信息：

型号、序列号、固件。

VISA 地址和物理接口。

共用总线和控制器关系。

全部操作清单。

操作风险分类。

状态字段与回读方式。

典型错误及恢复行为。

现有轮询规则和设备副作用。

特别记录当前 Python Console 实际执行过的命令，防止重写时遗漏隐含初始化行为。

退出条件： 每台设备都有可审查的能力和操作清单。

Phase 1：建立 Go Host 和 MyGo 产品外壳

不接入真实仪器。

实现：

MyGo 生命周期和托盘。

HTTP API。

本地配置。

StateStore。

EventLog。

CommandBus。

LeaseManager。

ResourceScheduler。

插件监督框架。

模拟仪器。

Web UI。

这一阶段必须验证本地与远程前端共用同一 API。

退出条件： 模拟设备能完整执行授权、写入、回读、事件恢复和强占恢复流程。

Phase 2：完成 Go 插件和 Transport 基础

先实现：

一个简单 TCP SCPI transport。

一个只读仪器插件。

标准错误分类。

Worker IPC。

资源调度。

插件版本管理。

不急于同时实现所有通信协议。

退出条件： 通过真实设备的基本连接、读取、断开、重连、超时和异常测试。

Phase 3：接入第一个真实设备，保留其他设备 Legacy Backend

从容易控制、具有明确读取语义、通过网络连接的普通 DMM 开始。

新 Host 是唯一 API 和状态入口。

尚未迁移的仪器由 Legacy Backend 临时提供能力。

退出条件： 新旧设备都通过同一 CommandBus、StateStore、LeaseManager 和 EventLog。

Phase 4：迁移普通仪器

推荐顺序：

低风险 TCP DMM。

示波器的读取、采集和波形传输能力。

普通信号源的配置能力。

电源的输出控制能力。

对信号源和电源，分阶段开放操作。例如先开放查询与配置回读，再开放输出使能，最后开放更高风险的输出范围。

退出条件： 每台设备的操作覆盖率、精度和异常恢复满足既定验收标准。

Phase 5：迁移高精度与特殊接口设备

最后处理：

八位半 DMM。

3458A。

校准器。

GPIB。

特殊 VISA、PXI、VXI 设备。

这些设备需要额外关注历史命令语义、测量精度、缓冲区行为、长时间采集以及厂商 I/O 栈兼容性。

退出条件： 实机回归通过，VISA Helper 运行稳定，故障恢复和测量一致性均经过验证。

Phase 6：退役 Python

逐台确认：

所有必要操作已经由 Go 实现。

配置迁移完成。

设备回归通过。

事件日志可恢复。

没有 Agent 或脚本依赖旧 Python API。

回滚窗口已经结束。

然后删除 Legacy Backend、Python Console 适配器及相应部署依赖。

8.2 设备迁移优先级

设备

	

建议顺序

	

原因




普通 LAN DMM

	

1

	

通常具备较清晰的 SCPI 查询和身份识别路径




示波器

	

2

	

可验证大型二进制块、采集状态和复杂 UI




信号源

	

3

	

有输出副作用，需要完善确认和联锁




普通电源

	

4

	

输出状态和参数操作具有实际风险




八位半 DMM

	

5

	

对测量一致性、缓冲区和通信细节要求高




3458A

	

6

	

需要验证具体 Keysight VISA/GPIB 路径




校准器

	

7

	

高风险输出、精密测量链路和恢复责任要求高

这里的排序以具体设备接口为前提。

如果某台普通 DMM 只能通过未经验证的 USB 驱动连接，而另一台仪器具备成熟的 TCP SCPI 接口，应以实际 transport 风险调整顺序。

8.3 Python Legacy Backend 的正确边界

建议：

纯文本
                   New InstrumentHub
                          |
                      CommandBus
                          |
                    ResourceScheduler
                          |
                 Backend Router
                    /          \
                   /            \
            Go Plugin        Legacy Adapter
                |                  |
           Go Transport       Python Console
                |                  |
                +--------+---------+
                         |
                      Instrument

必须有一个约束：

同一台物理设备在同一时刻只能有一个 active backend。

不能在新旧后端之间进行无条件请求复制。

尤其禁止：

纯文本
Python Backend  ── Set Voltage
Go Backend      ── Set Voltage

为了比较结果而将写操作同时发送给两个后端，会直接破坏设备状态。

比较只能采取：

两套软件同时连接模拟器。

非控制阶段读取并核验。

对相同仪器配置逐条比较查询和解析结果。

实机采用单后端顺序执行测试。

旧 Python Console 作为临时后端时，它的所有设备 I/O 必须经过同一调度和资源控制体系。若旧 Console 无法做到这一点，就必须由适配器独占其设备访问，并禁止 Go Worker 同时打开相同物理资源。

8.4 回滚机制

建议按实例配置 backend：

纯文本
instrument_id:
    backend: go
    plugin_id: vendor.model
    plugin_version: 2.1.0

回滚步骤：

停止接受新操作。

等待当前事务结束。

检查 outcome_unknown。

撤销旧 lease。

使旧 fencing token 失效。

保存当前配置和状态快照。

释放 Go transport。

将 backend 切回 legacy。

重新识别设备。

确认设备实际状态后恢复可操作状态。

旧 backend 路由切换不能自动触发设备复位。

同时要定义明确的 Python 退役条件，避免 Legacy Adapter 因为“方便回滚”而长期存在。

十一、问题 9：开工前必须做的五个 Spike

这五项我认为都是正式开发的前置验证，尤其第 2、3、4 项不应推迟到中后期。

Spike 1：MyGo 生命周期及统一 Web 服务

P0

验证范围

Windows 10/11。

MyGo 托盘和窗口。

关闭窗口隐藏到托盘。

托盘 Quit 真正结束进程。

前端静态资源嵌入。

WebView 加载 loopback HTTP。

外部浏览器通过 HTTPS 加载相同前端。

两种环境调用相同 REST handler。

单实例与异常退出恢复。

通过判据

同一前端构建产物，在 WebView 和普通浏览器中具有相同的仪器控制行为、状态展示和会话语义。关闭窗口不会无意终止服务。

失败判据

必须为桌面与浏览器分别实现两套核心 API 调用路径；或者 Windows 目标环境的 WebView2、托盘生命周期不符合预期。

Spike 2：Go Transport 与 Vendor VISA 实机验证

P0

验证范围

至少准备：

一台 LAN SCPI 仪器。

一台实际目标 USBTMC 仪器。

3458A + 实际 GPIB 控制器。

安装目标 Keysight IO Libraries Suite 的 Windows 环境。

测试内容：

*IDN?。

连续查询和写后回读。

长时间连接。

二进制数据块。

Timeout。

拔线和重新连接。

多台仪器共用 GPIB 控制器。

断开时的 session 清理。

设备序列号核验。

通过判据

每条目标接口路径都有明确的实际实现；连续操作没有响应串台；错误可以区分发送前失败和发送后结果未知；GPIB 并发冲突能够被正确检测和阻止。

对 3458A，必须在目标硬件和安装的厂商运行环境下成功完成实际查询及测量回读。

失败判据

只能通过模拟器，不能通过目标设备；USBTMC 在目标 Windows 环境不稳定；或者 VISA/GPIB session 无法可靠隔离和关闭。

Spike 3：Worker IPC、生命周期和权限隔离

P0

验证范围

用最小 Go Host + Go Worker 原型测试：

stdio 双向 RPC。

版本协商。

半启动。

超大消息。

非法消息。

Worker Crash。

Worker Hang。

请求超时。

子进程树清理。

Host 重启。

helper 与 Worker 不同步崩溃。

Windows 受限权限运行。

通过判据

Worker 崩溃不会拖垮 Host；Host 可以识别 in-flight 操作；宿主退出后不会残留插件进程；IPC 协议不匹配时插件无法注册为 READY。

同时必须明确哪些资源访问能够被操作系统真正限制。

失败判据

子进程崩溃留下能够继续控制设备的后台进程；权限配置只能依靠约定而无法强制执行；或者异常消息可以阻塞 Host。

Spike 4：Scheduler、Fencing 和故障注入

P0

验证范围

使用 SCPI 模拟器和至少一台真实设备。

并发场景：

Human + Agent 同时操作。

Agent A 过期后 Agent B 接管。

两个仪器共享同一 GPIB 总线。

Polling 与命令竞争。

操作中途拔线。

写命令送达后丢失响应。

Worker 运行中崩溃。

Helper 运行中崩溃。

Host 异常退出和重新启动。

在途事务期间强制释放。

通过判据

同一资源的事务没有交错。

旧 fencing token 永远无法启动新事务。

未知操作不会盲目重放。

在途事务没有确定结束前，新 owner 不能获得普通写权限。

无法核实的资源保持 recovery_required。

释放租约不触发自动复位。

轮询不会产生积压。

快照和事件序号没有漏失窗口。

失败判据

任何一个旧操作能在新 owner 获得普通写权限后继续执行，或者出现无法解释的状态回退。

Spike 5：Schema、API、MCP、状态恢复及安全

P1

验证范围

用一个完整的模拟电源插件实现：

Manifest。

Operation Schema。

State Schema。

UI 生成。

REST。

MCP 工具描述。

租约。

Confirm。

Readback。

Request ID 去重。

SSE。

Snapshot + Replay。

插件 schema 升级。

安全测试：

CSRF。

DNS rebinding。

Host/Origin 验证。

Agent Token 撤销。

SSE 事件权限。

不可信插件 UI 注入。

不同权限 Agent 的资源隔离。

通过判据

同一个操作在 UI、REST、MCP 三条路径中产生完全一致的权限判断、参数验证、设备副作用、审计记录和状态变更。

所有入口都不能跳过 CommandBus。

失败判据

MCP 与 REST 产生不同的安全行为；快照恢复丢事件；同一 request_id 产生两次物理写操作；或者本地网页能够绕过身份认证执行写操作。

Spike 的重要执行顺序

我建议先并行进行 Spike 1、2、3。

Spike 4 的核心模型可以在模拟器上实现，但必须等待真实 Transport 的错误语义得到验证。

Spike 5 在 Host 和 manifest 初步确定后进行。

不要先写几十个插件，再发现 IPC、Transport 或状态恢复模型不合适。

十二、问题 10：MVP 应该砍掉哪些功能？

当前候选方案存在一个典型风险：试图同时交付桌面应用、插件生态、设备通信抽象、通用自动化引擎、Agent 工具平台和知识库系统。

对于仪器控制产品，这会把最需要验证的安全路径放在大量非核心功能之后。

12.1 建议从 MVP 删除或延期

功能

	

MVP 建议

	

理由




任意第三方插件安装

	

延期

	

先验证官方插件及可信执行模型




运行时 Transport 插件市场

	

延期

	

内置几种可靠 transport 足够




通用循环/变量/条件 DSL

	

删除

	

增加复杂事务语义和部分执行风险




任意插件 JavaScript UI

	

删除

	

增加 WebView 高权限代码风险




多种推送协议

	

只留 SSE

	

初期没有必要同时实现 SSE、WebSocket、streamable HTTP




Python 测试 Runner

	

延期

	

知识库先支持查看与复制




自动脚本执行

	

删除

	

当前没有必要承担通用执行环境的安全责任




复杂知识库向量索引

	

延期

	

先保证手册、命令出处和示例可查




跨主机分布式锁

	

延期

	

第一版明确为一个 Host 实例




高级 Polling QoS

	

简化

	

有优先级、预算、断路器、默认关闭即可




动态插件 UI 布局系统

	

简化

	

先使用通用宿主面板




多套 MCP 兼容协议

	

延期

	

先实现一个稳定工具面




自动插件热升级

	

延期

	

先做停机、排空、版本切换

有两个事情不能因为 MVP 简化而砍掉：

Force Release / Emergency Takeover。

outcome_unknown、fencing 和 recovery_required。

这两项直接关系到仪器控制安全，必须从第一个真实设备开始就具备。

12.2 MVP 最合理的三条端到端链路
链路 A

人类控制链路

纯文本
MyGo UI
   |
HTTP API
   |
Auth + Resource Check
   |
CommandBus
   |
Go Instrument Worker
   |
Transport
   |
Physical Instrument
   |
Readback
   |
StateStore + Audit + EventLog
   |
UI Update

验收目标：人类可以通过桌面应用发现设备、识别设备、读取状态、执行有确认的写操作，并看到真实回读与审计结果。

链路 B

Agent 控制链路

纯文本
Agent
   |
REST / MCP
   |
Agent Authentication
   |
Describe Capability
   |
Acquire Lease
   |
Confirm if Required
   |
CommandBus
   |
Same Worker + Same Transport
   |
Readback + Event Commit
   |
SSE Push

验收目标：Agent 能够发现并使用设备，和人类操作共享同一状态、资源锁和审计记录。

人类 UI 与 Agent 的设备控制必须调用完全相同的操作。

链路 C

故障恢复链路

纯文本
Agent A starts write
   |
Command delivered
   |
Response lost
   |
outcome_unknown
   |
Device quarantined
   |
Lease A revoked
   |
Agent B blocked
   |
Human recovery takeover
   |
Identity + State Readback
   |
Recovery approved
   |
Agent B obtains new lease

同时验证服务重启后的 snapshot + event replay。

验收目标：任何未知的物理执行结果都不会因为 Agent 断线、租约过期或插件重启而被错误当作成功，也不会让新的 owner 在旧执行仍可能生效时接管普通写权限。

我认为这三条链路比先做完整知识库、任意批量 DSL 或动态插件市场重要得多。

十三、推荐的最终模块边界

综合上述问题，我建议最终采用以下模块职责。

模块

	

位置

	

唯一职责




MyGo Shell

	

Host

	

托盘、窗口、桌面生命周期、通知




HTTP Server

	

Host

	

本地及远程统一 API




Auth Service

	

Host

	

人类和 Agent 身份、认证及授权




CommandBus

	

Host

	

所有设备操作的唯一入口




Capability Registry

	

Host

	

管理插件能力及 schema




Plugin Supervisor

	

Host

	

插件发现、启动、监控和升级




Resource Manager

	

Host

	

资源图、租约和 fencing




Scheduler

	

Host

	

设备和物理总线的 I/O 调度




Transport Broker

	

Host

	

统一物理 I/O 入口




Instrument Worker

	

独立进程

	

设备专用操作和状态语义




Transport Helper

	

独立进程，可选

	

Vendor VISA 等特殊通信能力




StateStore

	

Host

	

唯一设备状态




EventLog

	

Host

	

事务性事件记录与恢复




Event Publisher

	

Host

	

SSE 推送与事件补发




Knowledge Service

	

Host

	

本地知识检索




Frontend

	

WebView / Browser

	

唯一 UI 代码及交互

这里最重要的三个限制：

第一，Instrument Worker 不拥有最终控制权。

它负责实现仪器行为，Host 负责决定操作能否执行。

第二，Transport 不拥有租约。

它只能执行 Host 授权的物理 I/O 请求。

第三，UI 和 MCP 不拥有独立业务逻辑。

所有操作必须进入同一个 CommandBus。

十四、必须写入架构规范的关键不变量

我建议把以下内容作为后续开发的架构验收条件。

编号

	

不变量

	

验收方式




I-01

	

一个物理资源只有一个受控 I/O 所有权入口

	

检查所有 transport




I-02

	

同一物理资源的事务不可交错

	

并发与压力测试




I-03

	

所有设备写操作必须经过 CommandBus

	

REST、MCP、UI 统一验证




I-04

	

Agent 自报身份不能获得授权

	

身份伪造测试




I-05

	

旧 fencing token 永远不能发起新事务

	

租约过期和强占测试




I-06

	

未结束的在途操作不能被简单视为已经取消

	

故障注入




I-07

	

outcome_unknown 不允许自动重放

	

request_id 重试测试




I-08

	

租约释放不得改变仪器物理状态

	

操作审计和实机验证




I-09

	

无法确认物理状态时必须允许资源隔离

	

恢复流程测试




I-10

	

状态快照和事件具有事务一致性

	

重连及故障恢复测试




I-11

	

所有设备状态必须具有来源及新鲜度

	

UI 和 API 检查




I-12

	

Polling 永远不能越过命令调度器

	

并发轮询测试




I-13

	

插件崩溃不能导致 Host 崩溃

	

进程异常测试




I-14

	

插件不能自行降低宿主安全策略

	

恶意 manifest 测试




I-15

	

人类、Agent、Legacy Backend 共用统一资源管理规则

	

集成测试

此外，未来实现批量 DSL 时增加三条：

Non-interleaving 表示整个批次持有资源执行权。

Non-interleaving 不代表物理操作具备 ACID 原子性。

中途失败必须保留逐步执行结果，禁止默认回滚或自动重放。

例如批次前三步成功，第四步设置电源输出时超时，系统必须知道前三步已经产生的实际副作用，并把第四步列为未知结果。

十五、确定建议与待验证假设

最后将架构结论分成两类，避免把尚未验证的技术能力当成设计前提。

确定建议

这些属于架构层面的明确建议：

项目

	

结论




MyGo 作为桌面框架

	

采用




Go 作为宿主技术栈

	

采用




Go 仪器插件独立进程

	

采用




stdio framed JSON-RPC

	

优先采用




Host 统一 HTTP API

	

采用




本地和远程统一 HTTP handler

	

采用




Host 独占状态权威性

	

强制




物理资源图和多资源调度

	

强制




Vendor VISA Helper

	

采用独立进程方案




插件与 Transport 分离

	

强制




事务性状态和事件持久化

	

强制




SSE + snapshot/replay

	

MVP 采用




Force Release 与 Recovery 分离

	

强制




迁移期单设备单后端

	

强制




MVP 删除通用脚本引擎

	

建议




MVP 不开放任意第三方插件代码

	

建议

待验证假设

项目

	

目前判断

	

必须验证的内容




MyGo 在目标 Windows 设备的生命周期

	

可行性较高

	

托盘、隐藏窗口、退出、WebView2




Go 原生 TCP SCPI

	

可行性较高

	

目标设备协议和长期连接行为




gotmc USBTMC

	

有候选实现

	

目标 Windows、USB 芯片和设备实测




Go 原生 VXI-11

	

待验证

	

设备兼容性、超时和连接恢复




Go 原生 HiSLIP

	

待验证

	

实际目标仪器兼容性




Go 原生 GPIB

	

不作假设

	

控制器及驱动支持




Keysight VISA Helper

	

技术路线合理

	

DLL、位数、session 生命周期、GPIB 并发




Worker AppContainer

	

待验证

	

USB、VISA 和必要设备访问是否可行




SQLite WAL 事件恢复

	

技术路线成熟

	

Windows 异常退出及磁盘故障场景




同一资源跨实例调度

	

架构可实现

	

实际物理资源关系是否完整

特别是 Keysight VISA 的 helper，不应仅仅验证 *IDN? 成功。需要验证正常测量、超时、会话关闭、控制器共享以及进程退出后资源释放。

十六、最终评审意见

推荐架构决策

Proceed with conditions

允许进入技术验证阶段，完成 P0 Spike 后再冻结正式接口设计。

建议保留：

MyGo 单一桌面宿主。

Go 独立仪器 Worker。

Host 自建 HTTP API。

统一 REST/MCP/UI 能力注册。

共享 StateStore 和 EventLog。

设备租约和 fencing。

Vendor VISA Helper。

但正式开发前必须完成三个架构修改：

1. 将 I/O 所有权提升为物理资源级。

单设备锁不够。必须能够管理 GPIB 总线、共享 USB 控制器、机箱、仪器和通道之间的冲突关系。

2. 将强占改为有执行屏障的恢复流程。

旧租约失效不代表旧操作停止。没有确认在途 I/O 已经结束或隔离，就不能把设备交给新的普通写操作。

3. 将插件执行权限与宿主控制权分开。

插件负责仪器知识，Host 负责控制权。签名、manifest 和子进程监督是必要组成部分，但它们不能代替操作系统级隔离和集中式设备 I/O。

我最建议的开发顺序是：先完成 Host + 模拟仪器 + CommandBus + ResourceScheduler + EventStore，再完成 Worker IPC 和一个真实 TCP 仪器，最后验证 GPIB/VISA Helper。

这样做可以较早验证决定整个产品能否安全运行的核心问题。

当前方案不需要推翻重做。主要工作是把物理 I/O 所有权、未知执行结果和强占恢复三个边界从隐含约定提升为强制架构机制。完成这一步，才适合逐台迁移真实仪器。
