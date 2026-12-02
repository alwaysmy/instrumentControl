# Gemini 讨论：Instrument V2 跨 Agent 服务架构评审（2026-11-30）

<!-- gemini-discuss: session=instrument-v2-cross-agent-20261130 conv=https://gemini.google.com/app/3ac7efbf96474197 updated=2026-11-30 06:43:45 rounds=1 -->
- 会话: instrument-v2-cross-agent-20261130 | 模式: 4 Neon 高 | 链接: https://gemini.google.com/app/3ac7efbf96474197

## Q1 2026-11-30 06:43:45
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
这份候选架构在安全意识与控制平面原则上底子很正（单一状态源、单设备串行、写后查错回读、不自动复位、fencing token），但在进程拓扑、通信边界、批量 DSL 和 Windows 运行时假设上存在致命过度设计与安全漏洞。如果按当前方案直接开工，最终会做出一个“UI 崩溃拖死过夜实验、超时引发 SCPI 响应串台、批量脚本绕过安全门且无法急停、GPIB 与 USBTMC 在 Windows 驱动层彻底卡死”的脆弱系统。

一、最错误的 3 个决定及替代方案（问题 1）
错误 1：把 mygo 托盘/WebView 壳与核心控制平面合入同一个进程 [确定建议]

致命风险： Windows 桌面进程强绑定交互式会话与 GUI 消息循环。WebView2 渲染器异常、显卡驱动重置、远程桌面（RDP）断开重连、甚至用户误关/重启 UI，都会直接拖死整个控制平面——导致所有活跃租约瞬间失效、正在运行的 agent 自动化测试中断、且已上电的电源失去监控。

替代方案： 拆分为双进程——无头纯 Go 守护进程 instrumentd（负责状态库、租约、调度器、Transport、HTTP/MCP API）+ 极薄 mygo 桌面壳 instrument-tray（仅做托盘、窗口、WebView2 加载和守护进程保活拉起）。UI 崩溃或重启对控制平面与仪器零影响。

错误 2：“每台仪器独立插件子进程 + Transport 再插件化/独立 Helper”的双层进程拆分 [确定建议]

致命风险：

宿主失去物理线缆级 Fencing： 如果仪器子进程持有通信句柄或直接连 Transport，当宿主因强占或超时撤销租约时，卡死的子进程仍可能在几百毫秒后把滞留的 OUTP ON 发上物理总线。

破坏多仪器共享总线互斥： GPIB（如 Keysight 82357B / NI-488.2 上挂 3458A 与校准器）和 RS-485 是总线级独占，按单台仪器拆进程无法在总线层做原子仲裁。

双跳 IPC 延迟与运维灾难： 每条 SCPI 查询经过 Host → 仪器进程 → Transport 进程 → 硬件，调试、句柄泄漏和波形大块二进制传输全成噩梦。

替代方案： 所有物理 Transport 句柄与总线/设备调度器必须收归 instrumentd 统一独占。 首批自有仪器驱动先做进程内 Go 接口化（保持声明式 Manifest 与可外置边界，但 V2.0 不为自有驱动起子进程）；仅对必须调用原生 Windows DLL（VISA/GPIB/WinUSB）的通信能力，在 Transport 层下设单一 visa-bridge 隔离进程。

错误 3：在宿主层做图灵完备的“通用批量/序列 DSL（变量、capture、循环、整批 non-interleaving）” [确定建议]

致命风险：

静态安全门彻底失效： 只要允许变量运算与循环，宿主就无法在执行前判定某次迭代是否会算出超压值（如 V = captured * 2），风险确认与联锁检查沦为摆设。

“整批不可打断”饿死急停： 长循环锁死单设备调度器后，人类点 Emergency Takeover 或紧急关断电源会被阻塞；若强杀批处理，硬件会残留在“电压已升、限流未降”的危险中间态。

替代方案： 砍掉循环、表达式和 capture。 宿主只提供有界、扁平、全字面量的静态原子步骤组（如最多 16 步，执行前可对每一步完成静态限幅与风险评估），且步骤间隙必须允许 P0 急停插队。复杂扫描收口为仪器驱动内部经过审计的原语操作（如带硬件斜坡/中止的 sweep），或由客户端编排并逐次持租执行。

二、架构审查分级表
级别	候选方案条目	判定依据与修正方向	属性
必须修正	mygo 单进程兼任托盘壳与 API 宿主	拆分 instrumentd（无头核心）与 instrument-tray（mygo 薄壳）。	[确定建议]
必须修正	每台仪器独立子进程 + Transport 插件化	句柄与总线锁收归宿主；自有驱动先进程内接口化；仅用单一 visa-bridge 隔离原生 VISA/GPIB DLL。	[确定建议]
必须修正	含变量/capture/循环/不可打断的通用批量 DSL	降级为无循环、静态可校验的线性步骤组，步间可被 P0 急停抢占。	[确定建议]
必须修正	宿主全局“危险命令黑名单”安全门	SCPI 缩写/别名（OUTP 1 vs :OUTPUT:STATE ON）及 3458A 非 SCPI 语法极易绕过黑名单；必须改用类型化操作能力 + 宿主侧硬限幅 + 原始透传默认禁用。	[确定建议]
必须修正	断线后“先发快照再按 since_seq 补事件”	存在竞态漏事件；必须先挂载内存订阅缓冲 → 查快照与日志 → 按 (boot_epoch, seq) 去重衔接。	[确定建议]
必须修正	轮询默认关闭 + 直接依赖缓存 state_revision 做写前校验	物理面板操作或 OVP/OCP 保护跳闸会导致缓存失真；高危写操作必须在锁内执行写前实时硬件回读。	[确定建议]
必须修正	本地 127.0.0.1 无鉴权或仅靠同源防护	浏览器 DNS Rebinding 可直接操控本地电源；必须强制 Host 白名单 + 本地文件密钥鉴权 + Origin/自定义头校验。	[确定建议]
建议修正	插件子进程声明式权限（文件/网络/配置隔离）	Windows 普通子进程靠 manifest 无法防恶意代码越权，实为“君子协定”；MVP 明确为“签名/受信任扩展 + 控制平面能力校验”，不要宣称沙箱安全。	[确定建议]
建议修正	单一 Schema 自动生成全部 Web UI	适合参数表单与状态卡，不适合示波器波形/扫描图；复杂面板应采用前端内置类型化组件槽位。	[确定建议]
建议修正	纯 Go USBTMC（gotmc/visa）用于 Windows 实机	Windows 上 WinUSB/libusb 驱动替换极易破坏现有 Keysight/NI VISA 驱动栈，不可作为默认前提。	[待验证假设]
建议修正	纯 Go 无 cgo 调用 Windows visa64.dll 稳定性	理论上 syscall.NewLazyDLL 可免 cgo 调用，但供应商 C DLL 的异常/线程亲和性仍可能导致宿主崩溃，需实机压测。	[待验证假设]
可保留	物理状态 / 可见性标记 / 控制租约三者分离	避免“旁观/标注实验中”误锁仪器，语义非常清晰。	[确定建议]
可保留	释放租约绝不自动复位仪器 + 强占标 recovery_required	防止复位瞬间拉低供电或切换量程烧毁 DUT，符合实验室物理安全直觉。	[确定建议]
可保留	知识库纯内容化，Python 仅做只读示例/独立 runner	彻底斩断运行时对 Python 环境的隐性耦合。	[确定建议]
可保留	实例配置与驱动分离（plugin_id + profile）+ 事务写入	同型号多机复用和配置回滚的基础正确。	[确定建议]
三、推荐进程与模块边界（覆盖问题 2、3、6、7）
3.1 进程拓扑与 IPC 选型（问题 2）

推荐最多 3 类进程，严控进程爆炸：

instrumentd（纯 Go 无头核心进程）： 持有唯一 StateStore（SQLite WAL + 内存快照）、LeaseManager、CommandBus、Bus/Device Scheduler、内置纯 Go Transport（Raw TCP、Serial）、内置标准仪器驱动、HTTP/SSE/WS 与 MCP 服务。

instrument-tray（mygo 桌面壳）： 托盘图标、系统通知、WebView2 容器。启动时检查并拉起 instrumentd（或连接已有实例）；关闭窗口仅隐藏；退出菜单可选择“仅退出界面”或“停止后台服务（存在活跃租约/上电设备时二次拦截）”。

visa-bridge（单一隔离辅助进程，按需启动）： 专门封装 Keysight/NI visa64.dll、GPIB 和受限 USBTMC。即使某条 VISA 调用触发 C 层访问违规崩溃，也只重启 visa-bridge，不拖垮 instrumentd 和其他 LAN/串口仪器。未来若真引入第三方二进制插件，再增加单一受管的 plugin-host 进程。

IPC 选型结论 [确定建议]：选用 Windows Named Pipe（\\.\pipe\InstrumentHub-{random}）+ 长度前缀 Protobuf（或 Pipe 上的 gRPC），不要选裸 stdio JSON-RPC 或本地 TCP。

淘汰 stdio JSON-RPC 的原因： Windows 上加载供应商 VISA DLL 时，底层 C 库偶发向 stdout 打印诊断信息会直接撕裂 JSON-RPC 帧流；且示波器兆字节级波形用 JSON Base64 编码会产生严重内存抖动。

淘汰本地 TCP 的原因： 易端口冲突，且易被本机其他进程探测。

防崩溃、防半启动与版本校验机制：

Windows Job Object： instrumentd 用 JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE 绑定所有子进程，宿主异常退出时 OS 强制清理子进程并释放设备句柄，杜绝僵尸进程霸占串口/GPIB。

严格握手状态机： SPAWNED → HANDSHAKING（3s 超时，校验 protocol_semver、abi_hash、binary_sha256）→ READY → DRAINING → DEAD。未达 READY 前绝不向 API/MCP 暴露。

崩溃熔断： 60 秒内重启超 3 次进入 FAULTED，关联仪器全部置 recovery_required 并广播告警，绝不静默重试未完成的写操作。

3.2 仪器驱动与 Transport 边界（问题 3）
维度	Transport 层（含 visa-bridge）	仪器驱动/插件层
核心职责	物理句柄生命周期、总线级互斥、帧定界（LF/EOI、IEEE 488.2 二进制块 #n...）、超时控制、底层总线清零（viClear/SDC/TCP 重连）。	协议语义翻译（SCPI 或 3458A 的 HPML 私有指令如 END ALWAYS / ID? / ERRSTR?）、参数合法性、响应解析为标准字段、耦合域与风险声明。
不该做什么	不解析业务参数，不懂电压/量程含义。	绝不直接打开 socket/串口/VISA 句柄；不自行做无限重试；不私建后台定时器轮询。
错误归一	输出统一传输错误码：TIMEOUT、DISCONNECTED、BUS_LOCKED、IDENTITY_MISMATCH、IO_ABORTED。	将仪器错误队列（SYST:ERR? / ERRSTR?）映射为统一业务错误码：PARAM_OUT_OF_RANGE、HW_INTERLOCK、DEVICE_FAULT。

visa-bridge 位置： 位于 Transport 接口之下。对 3458A 驱动而言，调用 tx.Query("ID?") 与 LAN 仪器无异，完全解耦。

硬件身份钉扎（防串机）： 每次 Open() 或重连必须核对不可变物理身份（*IDN?/ID? + 序列号/USB 序列号）。若 Windows 重新枚举 COM 口或 DHCP 漂移导致另一台设备应答，直接返回 IDENTITY_MISMATCH 拒绝上线，防止把电源指令发给校准器。

3.3 统一 Schema、裁决权划分与 URL 版本策略（问题 6）

可行性判断 [确定建议]： 一份能力 Schema 生成 REST/OpenAPI、MCP 工具描述和基础表单/状态卡 UI完全可行；但不要试图用 Schema 描述复杂交互界面（如示波器波形缩放、多通道联动图）。UI 应采用“Schema 驱动通用控制面板 + 前端内置类型化 Widget 槽位（如 waveform_view）”。

裁决权硬边界：

插件声明（结构与硬件边界）： 操作名、参数类型与统一 SI 单位（强制全系统统一 V、A、Hz、s、Ohm，禁止混用 mV 与 V）、硬件理论量程、状态字段、耦合域、默认风险等级（READ_ONLY / MUTATE / ENERGIZE / CALIBRATION）。

宿主裁决（不可降级的安全与策略）： 现场用户限幅（如 DUT 保护上限 5.5V，高于插件的 30V 硬件上限）、风险只升不降（宿主可把某操作升级为需确认，插件不能降级）、租约/fencing/审计/去重。彻底放弃全局 SCPI 黑名单——常规路径只开放类型化操作；原始 SCPI 透传作为独立高危能力默认关闭，开启需显式 RBAC 权限与逐次人工确认。

URL 稳定版本策略：

控制平面按主版本路由：/api/v1/instruments/{id}/ops/{op}，v1 内严格只增不改（新增可选参数带默认值，永不改变字段单位与语义）；破坏性变更必须发布新操作名或操作版本（如 set_output_v2）。

非幂等写请求强制携带 request_id，宿主在 SQLite 中持久化 (request_id, actor, payload_hash, state, result)（保留 24 小时）：同 ID 重试直接返回原结果或 outcome_unknown，绝不二次下发硬件；同 ID 不同 payload 直接报 409 Conflict。

3.4 本地/远程同源 Web、安全加固与事件补收（问题 7）

同源加载方案： instrumentd 内嵌前端静态产物并统一服务页面与 /api/v1/*。mygo WebView2 直接加载 [http://127.0.0.1](http://127.0.0.1):{port}（不走 mygo.Protocol.Handle 伪协议，避免与浏览器行为分叉），通过内存/启动注入一次性认证票据换取会话，绝不把 token 放在 URL query 中。

防 CSRF 与防 DNS Rebinding（本地模式必做）：

严禁零鉴权 localhost： 启动时在用户独占 ACL 目录生成高熵 local.token，本地 CLI/Agent/UI 均需凭此鉴权。

Host 头严格白名单： 只放行 127.0.0.1:{port}、[::1]:{port}、localhost:{port} 或显式配置的远程域名，直接击穿 DNS Rebinding。

双因子防跨站： 浏览器会话用 HttpOnly; SameSite=Strict Cookie，同时所有写接口和 SSE/WS 握手强制校验 Origin 白名单 + 自定义防 CSRF Header（或 API 直接走 Authorization: Bearer）。

远程模式： 必须显式开启 TLS（或限定绑定 Tailscale/WireGuard 虚拟网卡）；反向代理模式下仅当来源 IP 命中 trusted_proxies 时才采信转发身份头。

无漏事件推送与断线重连协议：

客户端建连携带 (boot_epoch, since_seq)。

服务端先在内存为该连接挂载订阅缓冲队列，再检查 SQLite 事件日志：若 boot_epoch 不一致或 since_seq 已被清理，下发 RESYNC_REQUIRED 帧（附带带精确 snapshot_seq 的全量快照），随后无缝吐出缓冲队列中 seq 大于 snapshot_seq 的事件。

慢消费者保护：单连接发送缓冲满直接踢断并要求重连 resync，绝不反压阻塞 StateStore。

四、核心调度与安全不变量（覆盖问题 4、5）
4.1 轮询与命令共享调度器（问题 4）

为每个物理总线与设备建立分层锁（BusKey → DeviceKey）及 4 级严格优先级队列：

P0（安全急停）： 人类 Emergency Off、强制接管、总线 Device Clear。直接清退排队的 P3 轮询；若 P1/P2 超出宽限时间未返回，强制取消上下文并触发底层传输复位。

P1（显式命令 + 事务内查错回读）： 人类与 Agent 的显式读写。关键原则：一次写操作的 Write → 查错(SYST:ERR?/ERRSTR?) → 关键字段回读 必须作为同一个不可分割的调度单元执行，禁止轮询或其他请求插入写操作与回读之间。

P2（恢复核验）： 断线重连或 recovery_required 后的全量状态校准。

P3（低频轮询）： 最低优先级、单槽合并（不堆积队列）、有 P1 到达时自动让路并推迟下一次采样；强制占空比上限（如单次轮询耗时不得超过间隔的 20%）。对于 3458A 在长积分（如 NPLC 100 耗时数秒）期间的轮询，驱动必须先读轻量状态字节（STB/SRQ）确认空闲，避免把轮询变成数秒阻塞。

防 SCPI 响应串台铁律（最容易出事故的点）：

任何 Query 一旦在 Write 发出后发生超时或取消，严禁直接复用当前通道发下一条命令（仪器迟到的应答会被下一条命令误读）。

超时立即将传输通道标为 DIRTY，执行强制洗槽后才恢复 READY：

Raw TCP（5025 端口）： 直接关闭并重建 TCP 连接（TCP 字节流无法区分旧应答与新应答）。

GPIB / USBTMC / VXI-11： 下发 Device Clear (SDC) + 清空读缓冲 + 发送特征同步探针（如 *OPC? 或 ID? 验证回包匹配）。

串口： 清空 RX/TX 缓冲 + 发送换行同步探针。

洗槽失败则熔断该设备并置 recovery_required。

4.2 必须补齐的 7 条安全不变量（问题 5）

候选方案的租约/强占/恢复框架方向正确，但缺少以下 7 条硬不变量，任何一条缺失都会在并发或异常时击穿防线：

线缆前终极 Fencing 不变量： fencing_token 必须在设备调度器的独占临界区内、字节写入 Transport 前的最后一微秒再次校验；排队期间租约被抢占的写命令必须直接丢弃，绝不发往硬件。

outcome_unknown 传染不变量： 任何写操作因超时/断链返回 outcome_unknown，必须立刻将设备标为 STATE_UNCERTAIN（触发 recovery_required），阻断包括原持有者在内的所有后续写操作，直到完成一次实机回读核验。

物理漂移与写前实测不变量： 因轮询默认关闭且存在前脸面板/硬件 OVP 跳闸，缓存中的 StateStore 必须带 observed_at 与鲜度标记（FRESH/STALE/UNVERIFIED）。所有 ENERGIZE（如开输出、升压、切量程）类高危写操作，不得仅信缓存的 expected_state_revision，必须在锁内先做实时硬件回读再裁决联锁。

跨重启单调纪元不变量： 持久化严格单调递增的 boot_epoch（禁止依赖可能回拨的系统时钟），所有事件序号 (boot_epoch, seq) 与 fencing_token 绑定纪元，彻底杜绝重启后 token 或 since_seq 碰撞。

recovery_required 显式解除契约： 后台轮询不得自动清除 recovery_required；必须由新鲜实机回读 + 显式 ack_recovery(observed_revision) 解除；若涉及带电强占或高危写未知结果，强制仅允许人类确认解除。

多资源加锁全序不变量： 多资源原子申请租约（含耦合域展开）必须按全局字典序排序资源 ID 后加锁，从数学上杜绝两个 Agent 交叉申请 {PSU_CH1, DMM1} 与 {DMM1, PSU_CH1} 引发死锁。

P0 急停无视租约不变量： 人类发起的“关闭输出/进入安全态”操作必须能穿透任何 Agent 的独占租约直接执行，随后再异步作废该租约并写入审计日志。

五、分期迁移路线与 MVP 裁剪（覆盖问题 8、10）
5.1 最低风险分期路线与设备迁移顺序（问题 8）

Phase 0（前置 Spike，1-2 周）： 完成下文 5 个技术验证，锁定 visa-bridge 方案与 USBTMC 路线。

Phase 1（核心控制平面 + Wave 1 仪器，3-4 周）：

落地 instrumentd + instrument-tray 双进程架构、SQLite 状态/事件/审计、租约与 fencing、TCP/串口 Transport、基础 Web UI 与 MCP。

先迁移 Wave 1 设备： LAN/串口程控电源 + 普通台式 DMM + 信号源。理由：标准 SCPI、纯 Go TCP/Serial 无驱动风险、能立刻跑通“上电互锁 + 电源状态强推送 + 急停强占”最高价值场景。

Phase 2（大块二进制与 Wave 2 仪器，2-3 周）：

接入示波器（验证 IEEE 488.2 兆字节波形块传输、长触发超时洗槽、专用前端波形组件）。

Phase 3（visa-bridge 与 Wave 3 仪器，2-3 周）：

最后迁移 Wave 3 设备： Keysight 3458A（八位半）与校准器。理由：强依赖 Keysight VISA/GPIB 总线共享互斥、非 SCPI 语法、长积分阻塞、计量与高压风险最高。

防永久 Python 依赖的退场契约：

功能冻结： 旧 Python Console 进入只读维护，严禁在其上加任何新仪器或新字段。

物理独占切流： 同一台真实仪器在任意时刻只能由 Go 或 Python 二选一接管，严禁双活抢占硬件句柄；回滚手段是停用 Go 实例配置、释放句柄后切回 Python。

硬删除门槛： 旧 Python 桥接代码封装在单一 legacy_bridge 包中，Wave 3 仪器在 visa-bridge 上连续通过 72 小时稳定性与故障注入压测后，作为 Phase 3 结项强制项整包删除。

5.2 MVP 必须砍掉的功能与 3 条保底主链路（问题 10）

MVP 坚决砍掉以下 6 项（推迟至 V2.1+）：

运行时动态加载第三方外部仪器插件（签名、信任库、动态发现、权限沙箱）。

含变量、capture、循环的通用批量/序列 DSL。

知识库脚本执行 runner 与复杂全文检索（MVP 仅保留静态文档链接字段）。

公网远程访问、多角色复杂 RBAC 与反向代理联邦（MVP 仅支持 127.0.0.1 + 可选局域网/Tailscale 单令牌模式）。

通用 Schema 驱动的复杂可视化界面（复杂仪表直接用内置固定前端组件）。

可插拔 Transport 市场（内置固定 3 类：TCP、Serial、visa-bridge）。

MVP 必须死保的 3 条端到端主链路：

安全控制与闭环审计链路： Agent（MCP/REST）申领租约 → 宿主做用户限幅校验与锁内线缆前 fencing → 下发电源调压/开输出 → 事务内查错 + 实机回读 → 写入持久化审计与 StateStore → 实时推送 OUTP ON 到 Web UI 及所有订阅 Agent。

人工急停强占与恢复链路： Agent 持独占租约（且有轮询或命令排队）时，人类在 mygo 界面触发 Emergency Takeover / Output Off → P0 穿透队列立刻切断输出 → Agent 租约失效且排队命令被 fence 拦截 → 设备置 recovery_required → 人类核验真实状态后显式解除。

故障自愈与无漏重连链路： 制造写入超时（outcome_unknown）、Agent SSE 断线 2 分钟、以及强杀重启 mygo UI → instrumentd 全程不中断且租约不异常丢失，超时通道自动洗槽防串台，重连 UI/Agent 通过 (boot_epoch, seq) 快照+补事件恢复精确一致状态。

六、开工前必须完成的 5 个技术验证（Spike 清单，问题 9）
编号	验证目标（对应待验证假设）	实验方法	通过判据（Pass）	失败判据与回退决策（Fail）
Spike 1	Windows visa64.dll 与 3458A GPIB 隔离稳定性 [待验证假设]	用纯 Go LazyDLL（无 cgo）与极简 C++ 分别写最小 visa-bridge，经 Keysight IO Libraries 连真机 3458A：连续 1000 次 ID?/读数、NPLC 100 中途超时 + viClear、强杀子进程重启重连。	1000 次零崩溃/内存泄漏；超时后 viClear 在 2 秒内恢复且无串台；强杀子进程后 3 秒内新进程可正常重新打开 GPIB 句柄。	若 Go LazyDLL 出现 SEH/栈/回调异常，改用 C++ 编写单一 visa-bridge；若强杀导致 Keysight 驱动永久死锁，必须增加优雅退出看门狗并记录已知硬件限制。
Spike 2	纯 Go Windows USBTMC 实机兼容性 [待验证假设]	在已安装 Keysight/NI VISA 的 Windows 10/11 主机上，用纯 Go USBTMC 库连真实示波器/电源，测大块波形读取（超过 1MB）和物理热插拔。	无需用 Zadig 替换官方 IVI/VISA USBTMC 驱动即可通信；大块读取零丢包；拔线 1 秒内报错、插回可恢复。	若必须替换驱动（会破坏本机现有 VISA 工具链）或热插拔卡死，放弃纯 Go USBTMC，Windows 下 USBTMC 统一走 visa-bridge。
Spike 3	mygo 薄壳 + 无头 instrumentd 生命周期与会话韧性 [待验证假设]	mygo 托盘拉起独立 instrumentd 并用 WebView2 加载 [http://127.0.0.1](http://127.0.0.1) 鉴权页面；依次执行：强杀 WebView2 进程、关闭再打开窗口、RDP 断开重连、系统休眠唤醒。	上述操作期间 instrumentd 保持存活，外部 Agent 的 SSE 连接与租约 0 中断；WebView2 1 秒内自动重连恢复界面。	若 mygo 进程退出机制误杀后台服务，调整 instrumentd 为分离进程组（CREATE_NEW_PROCESS_GROUP）或 Windows 任务计划/服务启动。
Spike 4	SCPI 超时洗槽与防串台压测（TCP 5025 + 串口）	对真实电源和示波器注入 100 次人为短超时（写成功但读超时）、高频并发轮询+写操作、拔网线/串口线，触发自动 DIRTY 洗槽（TCP 重连/串口同步）。	100/100 次超时后零响应错配（后续查询绝不收到前一次残包）；高负载轮询下 P0 急停 OUTP OFF 在 500ms 内完成物理关断。	出现任意 1 次响应串台，或半开 TCP 卡死超过 5 秒未中止，必须重做传输层 deadline 与连接强制回收逻辑。
Spike 5	高并发租约 Fencing + SSE 断线补收 + 幂等去重压测	模拟 3 个 Agent + 1 个人类 UI 并发抢占同一模拟电源：穿插心跳过期、排队中人工强占、同一 request_id 网络重放、SSE 断链 60 秒期间产生 500 条含电源开关的事件。	强占后原 Agent 已入队和后续写请求 0 次落盘/发硬件；重复 request_id 永不二次执行；重连 Agent 精确收到全量关键状态变化或触发 RESYNC_REQUIRED，无事件漏报。	出现任何一次越权写入、二次执行、或丢失 OUTP ON/OFF 状态事件，禁止进入驱动开发阶段。
需要我把这 5 个前置 Spike 细化成可执行的测试清单和目录骨架吗？
是
