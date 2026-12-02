# Gemini 讨论：InstrumentHub V2 卡片与占用细化（2026-11-30）

<!-- gemini-discuss: session=instrument-v2-cards-20261130 conv=https://gemini.google.com/app/65249cab7a70b6db account=mike1413117598@gmail.com mode=4 Neon 高 updated=2026-11-30 15:27:39 rounds=1 -->
- 会话: instrument-v2-cards-20261130 | 账号: mike1413117598@gmail.com | 模式: 4 Neon 高 | 链接: https://gemini.google.com/app/65249cab7a70b6db

## Q1 2026-11-30 15:27:39
**Q:** 请继续作为 InstrumentHub V2 的产品/交互/架构评审者，给出一版可以直接落到 Go + Web 前端的详细设计。不要泛泛而谈，不要写完整代码，不要创建 Canvas。

## 背景

InstrumentHub 是 Windows 独立仪器服务：mygo 托盘/WebView + Go 控制平面 + 独立仪器 worker 插件。已有 REST、SQLite 状态/事件、租约/fencing、SSE、manifest 发现、stdio JSON-RPC worker。当前要接入 34465A、3458A、SDS824X HD、SDG2122X，并要求手册可程控能力完整接入。

用户已经确认：
- 破坏性操作可以在 UI 直接暴露给人类，但必须用应用内自定义确认弹层，不能用浏览器原生 confirm/alert。
- 小卡片 4 列、中卡片 2 列、大卡片占满一行；网格吸附，行为类似手机桌面 App 图标。
- 大中小不是简单缩放，而是信息取舍；插件可以不支持所有尺寸。
- 支持手动添加/移除卡片、拖动排序、每台设备独立尺寸、自动隐藏未连接设备开关。
- 每张卡片像仪器的虚拟屏幕；复杂设置通过卡片上的 ⚙ 按钮打开整页设置视图，不再做三级菜单嵌套。
- 轮询每次查询后释放资源，不长期占用设备通道。
- 占用要支持标记、旁观、共享、独占、强占、人工释放；状态查询与占用要分开。
- 功能优先，worker 自动重启/熔断等防御机制后置。

## 当前能力模型草案

plugin.json：id/name/version/api_version/entry/transports。
capabilities：state fields、operations、resources/couplings、risk/confirm/readback、poll、UI。
state field：key/type/unit/label/importance/quality/source/observed_at/revision。
operation：id/label/description/parameters/risk/confirm/resources/readback/side_effects。
宿主统一生成 REST/MCP/UI，插件只负责设备语义和 I/O。

## 请详细回答

### A. 卡片布局与拖动
1. 给出一套具体的响应式网格模型：4 列小卡、2 列中卡、大卡跨满行；混合尺寸时如何排列、空洞如何处理、窗口宽度变化时如何重排。
2. 手机桌面式拖动的具体交互：拖动中预览、吸附单位、跨尺寸拖动、自动挤位、排序键、位置持久化、键盘可访问性、触摸支持。
3. 每台设备的 size 配置存在哪里；插件声明不支持某尺寸时，宿主如何选择最接近尺寸并提示。
4. 手动添加/移除、自动隐藏离线设备的推荐交互与状态模型；隐藏后租约/事件是否保留。
5. 大卡片的波形/频谱/扫描区域如何与通用 schema 共存；哪些组件必须是宿主内置类型化 widget。

### B. 卡片信息架构
6. 分别给 34465A、3458A、SDS、SDG 设计 small/medium/large 三档卡片字段和操作示例。强调信息取舍，不要只是全量字段缩放。
7. 单通道电源类小卡片的“设定值 + 回读值 + 开关”如何合并为一个清晰控件，同时避免误触。
8. ⚙ 整页设置视图的信息架构：左侧分组/搜索、右侧表单、顶部设备摘要与返回；如何避免三级菜单；危险操作区如何集中但不过度打扰。
9. 自定义确认弹层需要绑定哪些信息（操作、参数、设备、当前状态、影响范围、租约、审批有效期），如何防止确认后参数被替换。

### C. 占用与查询
10. 给出 Mark / Observe / Shared / Exclusive / Force Takeover / Manual Release 的精确定义、API、状态转换和 UI 表达。
11. 查询是否自动获取 observe/shared 租约？查询与写操作如何共享同一设备锁但又不让查询长期占资源；查询后立即释放的具体调度边界。
12. 多 agent 同时查看、单 agent 写、人类强占、agent 崩溃、租约过期时，卡片和设置页分别显示什么。
13. 3458A 查询本身会做 GPIB 恢复并影响总线，SDS/SDG 查询可能改变测量模式或错误队列；哪些查询应视为有副作用，如何声明和审批。
14. 重要状态推送与轮询的关系：哪些事件必须推送，离线 agent 如何补收，卡片如何显示 freshness/stale。

### D. 能力定义
15. 对 capabilities schema 提出具体字段和约束，特别是 operation 的 readback、resource impact、side effects、card layout、settings group、poll safety。
16. 如何表达“完整支持手册可程控能力”而不会把 schema 做成无限扩张的万能配置；哪些必须代码实现，哪些可以数据声明。

## 期望输出

结论先行；然后给：
- 卡片网格/拖动的可落地模型；
- 四台设备三档卡片示例表；
- 整页设置视图结构；
- 占用/查询状态机与 API；
- capabilities schema 字段表；
- 10 条以内必须遵守的不变量；
- 明确列出待验证假设。


**A:**
## 核心结论

1. **布局与持久化**：只持久化 **一维 `sort_order` + 每台设备 `preferred_size**`，不持久化二维 `(x, y)` 坐标。前端按固定 4/2/1 列响应式断点做确定性行流排版，大卡独占整行，避免窗口缩放或混排时卡片位置错乱。
2. **信息分层与扩展边界**：大中小三档采用 **宿主内置类型化 Widget + 声明式字段槽位** 组合；插件禁止注入任意 HTML/JS。复杂参数全部下沉到两级扁平的 `⚙` 整页设置视图；破坏性操作通过 **Prepare → Challenge 哈希绑定 → Execute** 两阶段提交彻底杜绝“确认后参数被替换”。
3. **占用与查询解耦**：严格区分 **逻辑租约（Control Plane，秒～小时级，存 SQLite）** 与 **物理 I/O 通道互斥（Scheduler，毫秒～秒级，内存优先级队列）**。普通读取默认走状态缓存（0 I/O）；实时硬件查询仅获取单次物理通道槽位并在 `finally` 中立刻释放，不自动生成逻辑租约。
4. **完整手册程控不炸 Schema**：采用 **三层能力分层**（高频结构化卡片/操作 + 按手册章节分组的声明式设置表单 + Worker 侧命令式状态机与受控 `raw_scpi` 兜底），把协议细节、二进制解包和跨参数耦合留在插件 Go/Python 代码里，把元数据、风险、锁资源和 UI 映射留在 Schema 里。

---

## A. 卡片布局与拖动模型

### 1. 响应式网格模型与混排策略

采用 **一维顺序驱动的 CSS Grid 排版**，以 4 列桌面网格为基准，不同尺寸统一列宽与行高基线：

| 窗口宽度断点 | 总列数 | Small 跨列 | Medium 跨列 | Large 跨列 | 行高策略 |
| --- | --- | --- | --- | --- | --- |
| ≥ 1280px（标准桌面） | 4 列 | 1 列 | 2 列 | 4 列（`1 / -1`） | Small/Medium 统一固定行高（如 `220px`），Large 为 `440px`（双倍行高，独立起行） |
| 768px – 1279px（半屏/窄窗） | 2 列 | 1 列 | 2 列 | 2 列（`1 / -1`） | Small/Medium `220px`，Large `420px` |
| 小于 768px（窄侧栏） | 1 列 | 1 列 | 1 列 | 1 列 | 卡片纵向堆叠，按自身内容高度展开 |

* **混排与空洞处理**：**默认不使用 `grid-auto-flow: dense` 自动跨序补洞**，严格维持用户设定的 `sort_order` 阅读顺序。理由：仪器控制台里，自动补洞会导致调整某张卡片尺寸时，后面的 3458A 突然跳到前面，破坏空间记忆。
* **行尾空洞规则**：当当前行剩余列数装不下下一张卡片（如 `Small(1) + Medium(2)` 后紧跟 `Medium(2)` 或 `Large(4)`）时，下一张卡自然换到新行，行尾保留 1 列留白。用户只需将任意 Small 卡拖入该空位，前端更新其 `sort_order` 即可手动填洞。
* **窗口缩放重排**：由于底层只存一维 `sort_order`，窗口从 4 列缩到 2 列再拉回 4 列时，顺序完全无损还原，不需要多套断点布局缓存。

### 2. 手机桌面式拖动交互规格

* **触发区域与防误触**：仅卡片标题栏（或顶部 24px 抓手区）绑定拖动；卡片内部按钮、开关、输入框、波形缩放区域禁用拖动事件冒泡。鼠标移动超过 `5px` 触发拖动；触屏长按 `250ms` 进入拖动并轻微震动/视觉上浮。
* **拖动中预览与吸附**：被拖卡片脱离文档流（缩放 `1.02`、投影加深、`opacity: 0.92`）跟随指针；目标插入位置渲染虚线占位框，**占位框直接按被拖卡片的实际跨列数（1/2/全行）渲染**，让用户精确看到放手后的真实排版。
* **跨尺寸拖动与挤位**：
* 吸附单位为 **1D 列表槽位索引**，以目标卡片中心线（横向 50%；当目标是 Large 整行卡时改为纵向 50%）作为前插/后插判定线。
* 指针悬停防抖 `80ms` 后重算临时 `sort_order`，通过 CSS FLIP 动画（`180ms ease-out`）平滑推移其他卡片。
* 拖着 Large 卡经过一组 Small 卡时，整排 Small 卡整体上移或下移，不会出现半截卡被拆碎的抖动。


* **排序键与持久化**：
* SQLite `ui_cards.sort_order` 使用步长 `1000` 的整数（插在两项中间取中值；间隔小于 `2` 时单事务重排整表步长）。
* 放手瞬间前端乐观更新，单次提交 `PATCH /api/v2/ui/layout`，写入 SQLite 而非 `localStorage`，确保 mygo WebView 与浏览器打开同一地址时布局一致。


* **键盘可访问性与触摸**：
* 焦点落到卡片标题栏后，按 `Space` 进入重排模式（ARIA live region 播报当前位置），方向键 `←/→/↑/↓` 移动槽位，`Space/Enter` 提交，`Esc` 回滚。
* 统一使用 Pointer Events API（`setPointerCapture`），仅抓手元素设 `touch-action: none`，保证触屏上列表纵向滚动正常。



### 3. 每台设备的 Size 存储与不支持尺寸降级

* **存储位置**：存在控制平面 SQLite `ui_cards` 表，主键为稳定的 `device_id`（优先由型号+序列号生成，而非易变的 COM/USB 句柄）：`device_id, preferred_size, sort_order, pinned, updated_at`。
* **插件声明**：插件在 `capabilities.ui` 中声明 `supported_sizes`（如 `["medium", "large"]`）与 `default_size`（如 `"medium"`）。
* **最接近尺寸降级算法**：尺寸映射为有序等级 `small=0, medium=1, large=2`。当 `preferred_size` 不在 `supported_sizes` 时：
1. 计算所有支持尺寸与目标尺寸的距离 `|s - preferred|`；
2. 选取距离最小者；
3. **平局规则（如目标 `medium`，插件仅支持 `small` 和 `large`）优先选更大尺寸（`large`）**，遵循“宁可占宽、不丢关键安全/测量信息”原则。


* **状态保留与提示**：**不覆写数据库中的 `preferred_size**`，后端在 `/api/v2/ui/dashboard` 响应中同时返回 `preferred_size`、`effective_size` 与 `size_fallback_reason`。卡片尺寸切换菜单中禁用不支持的选项，并在悬浮提示说明原因（如“示波器不支持 Small 视图，已自动使用 Medium”）。

### 4. 手动添加/移除与自动隐藏离线设备

* **模型解耦**：将 **设备注册表（`devices`：在线/离线/发现状态）** 与 **看板钉选状态（`ui_cards.pinned`）** 拆开。全局偏好表 `ui_preferences` 存 `auto_hide_offline: bool`。
* **可见性判定公式**：
* 当 `pinned == false`：隐藏（归入右上角 `+ 添加设备` 抽屉）。
* 当 `pinned == true` 且 `auto_hide_offline == true` 且设备离线时：若 **无活跃租约 且 无未确认告警/错误**，自动隐藏并在顶部状态栏显示轻量胶囊（如 `已隐藏 2 台离线设备`，点击可临时展开）；**若存在活跃租约或硬件告警，强制保持显示**，防止“设备掉线但租约还占着/电源故障被藏起来”。


* **移除/隐藏的副作用边界**：移除或隐藏卡片 **纯属 UI 视图操作**，**完全保留** SQLite 中的租约、fencing token、历史事件流和设备配置。唯一允许的后台优化是：当设备同时满足“未在任何活跃 UI 中显示 + 无活跃租约 + 无活跃 SSE 订阅”时，后台轮询降频为低频保活探测（或暂停常规轮询）。

### 5. 大卡片可视化区域与通用 Schema 共存

* **结构分区**：Large 卡片固定为 **左/上主可视化视口（Host 内置类型化 Widget） + 右/下声明式参数与快捷操作栏（通用 Schema 渲染）**，二者通过 `state_key` 和 `stream_channel` 绑定。
* **数据通道分离**：波形/频谱/扫描数组绝不塞进 SQLite 标量 `state` 表，也避免高频走 JSON-RPC 文本序列化。插件声明 `streams[]`，控制平面通过 `GET /api/v2/devices/{id}/streams/{channel}/latest` 返回二进制帧（带元信息头：`x_unit, y_unit, sample_rate, trigger_offset, points, revision`），SSE 只推送轻量 `stream.frame_ready` 通知。
* **必须由宿主内置的类型化 Widget（封闭核心集）**：
1. `numeric_big_readout`：高精度等宽大字读数（支持 8.5 位分组空格格式化、超量程 `OVLD`、稳定度/归零角标）。
2. `trend_sparkline`：标量时间序列折线图（滚动环形缓冲、Min/Max/Avg/StdDev/ppm 偏差统计、游标读取）。
3. `waveform_plot`：多通道时域波形图（CH1–CH4 色彩映射、触发电平/位置准星、网格刻度、缩放/游标）。
4. `spectrum_sweep_plot`：频域/扫描 X-Y 曲线图（支持线性/对数坐标，用于 FFT、扫频、I-V 扫描）。
5. `channel_matrix`：多通道状态矩阵（通道色条、设定/回读/负载/输出开关组合，用于双通道信号源与多路电源）。
6. `register_status_bar`：状态位/保护标志条（OVP/OCP/OTP、GPIB SRQ、触发状态、校准温漂灯）。



---

## B. 卡片信息架构与安全交互

### 6. 四台设备三档卡片信息取舍表

以下设计遵循 **Small = 一眼扫读与安全急停 / Medium = 日常高频台面操作 / Large = 虚拟仪器主屏**，绝不做全量字段硬缩放：

| 设备 | Small（1 列：最小监控面） | Medium（2 列：高频操作面） | Large（满行：虚拟仪器主屏） |
| --- | --- | --- | --- |
| **Keysight 34465A**<br>

<br>*(6.5 位万用表)* | **读数**：主测量值（大号等宽）+ 单位 + 功能标（DCV/Ω4W）<br>

<br>**状态**：租约点、Freshness 点<br>

<br>**操作**：单次触发 `Trig`（仅 1 键）<br>

<br>*舍弃：统计、NPLC、量程细节、历史曲线* | **读数**：主测量值 + 模式/量程/NPLC 胶囊 + Front/Rear 与 AutoZero 标<br>

<br>**微图**：最近 60 点 `trend_sparkline`<br>

<br>**操作**：高频模式切换（DCV/ACV/DCI/Ω2W/Ω4W）、Run/Hold、Rel/Null 归零 | **主区**：`numeric_big_readout` + 可交互 `trend_sparkline`（带游标与 Min/Max/Avg/StdDev/P-P 统计栏）<br>

<br>**控制栏**：量程、Aperture/NPLC、AutoZero、输入阻抗（10M/Auto）、数字滤波、前后面板显示<br>

<br>**操作**：突发采样、快照导出 CSV |
| **Keysight 3458A**<br>

<br>*(8.5 位计量表，GPIB)* | **读数**：8.5 位分组格式值（如 `10.000 012 3 V`）+ 模式<br>

<br>**状态**：`On-Demand` 静态时间戳 + 温漂/校准警示点（ΔT 超阈值亮黄）<br>

<br>**操作**：单次读取 `Read Once`（默认不启高频轮询）<br>

<br>*舍弃：自动轮询、量程切换、ACAL* | **读数**：8.5 位主值 + NPLC / NDIG / 量程 + 机内温度与上次 ACAL 温差 `ΔT`<br>

<br>**状态**：GPIB 总线状态、Guard/端子状态<br>

<br>**操作**：`Read Once`、NPLC 预设（1/10/100）、AutoZero 开关（关闭需确认） | **主区**：8.5 位计量读数 + 长期稳定度 `trend_sparkline`（支持相对目标值的 **ppm 偏差视图**）<br>

<br>**健康条**：内部温度、距上次 ACAL 时长/温差、错误队列计数<br>

<br>**控制栏**：NPLC/Aperture、NDIG、Delay、LFILTER、OCOMP、显式“按需查询 / 暂停轮询”开关 |
| **Siglent SDS824X HD**<br>

<br>*(4 通道 12-bit 示波器)* | *推荐声明不支持 Small（自动降级到 Medium）；若必须支持，仅作状态卡*：<br>

<br>**读数**：触发态（`Trig'd / Ready / Stop`）+ 时基 + CH1–4 开启色点<br>

<br>**操作**：`Run/Stop`、`Single`<br>

<br>*舍弃：所有波形与测量值* | **主区**：低帧率抽稀预览 `waveform_plot`（仅看形状，无游标）<br>

<br>**读数**：时基、采样率、触发源/电平 + 最多 3 项钉选测量（如 CH1 Vpp/Freq）<br>

<br>**操作**：`Run/Stop`、`Single`、`AutoSetup`（弹层确认） | **主区**：全功能 `waveform_plot`（4 通道 + Math/FFT 叠层、触发准星、X/Y 游标）<br>

<br>**通道条**：CH1–CH4 独立开关、V/div、耦合、带宽限制、探头倍率<br>

<br>**时基/触发栏**：Timebase、存储深度、触发边沿/源/电平<br>

<br>**底栏**：6 项自动测量表 + 截屏/波形导出 |
| **Siglent SDG2122X**<br>

<br>*(双通道 120MHz 信号源)* | **读数**：CH1 与 CH2 紧凑两行（波形图标 + 频率 + 幅度）+ 醒目 `ON/OFF` 状态胶囊<br>

<br>**操作**：单通道输出开关（开启防误触、关闭一键）<br>

<br>*舍弃：偏置、相位、负载、调制参数* | **主区**：双列 `channel_matrix`（CH1 / CH2 并排）<br>

<br>**每通道**：波形类型、频率、幅度、偏置、负载（50Ω/HiZ）、调制/扫频激活标<br>

<br>**操作**：快速改频/改幅弹框、通道输出开关、相位对齐 `Phase Sync` | **主区**：双通道合成示意波形预览（直观展示 CH1/CH2 频率比、相位差、偏置与限幅）<br>

<br>**控制区**：CW / Mod / Sweep / Burst 切换、全参数行内编辑（Freq/Period、Amp/Hi-Lo、Offset、Phase、Duty）、通道耦合/跟踪<br>

<br>**安全区**：负载/极性/过压限值 + 醒目 `All Outputs OFF` 急停键 |

### 7. 单通道电源小卡片“设定 + 回读 + 开关”合并控件

小卡片宽度有限，最容易把“设定值”当成“实测值”，或在点修改电压时误触开启输出。推荐采用 **双层数值区 + 非对称摩擦输出键**：

* **视觉结构（单卡两区）**：
* **主读数层（大字粗体，不可编辑）**：实时回读值 `12.01 V` / `0.482 A`，右侧附模式胶囊（`CV` 绿 / `CC` 琥珀 / `OFF` 灰 / `OVP` 红）。
* **次设定层（等宽小字，独立点击区）**：`Set 12.00 V · Lim 1.00 A`，带轻微编辑下划线。点击后在卡片内弹出紧凑编辑浮层，**绝不在输入过程中实时下发**，必须点击 `[应用]` 才提交；若输出已开启且电压调升超过安全阈值，点击 `[应用]` 触发确认弹层。


* **防误触输出开关（物理隔离 + 非对称安全）**：
* 开关固定在卡片右上角或右下角独立热区，与设定层间距至少 `16px`。
* **OFF → ON（高风险）**：采用 **按住 600ms 环形进度解锁**（或配置为“二次点击 `[确认开启?]`”）；若 `V_set` 超过安全门槛（如 30V）则直接弹出标准确认弹层。
* **ON → OFF（安全态）**：永远 **单击瞬间触发、零确认、最高调度优先级 `P0**`。



### 8. `⚙` 整页设置视图信息架构

点击卡片右上角 `⚙` 进入独立路由 `/devices/{id}/settings`（不弹层中层，彻底消除三级菜单）：

1. **顶部固定摘要栏（Sticky Header）**：
* `← 返回看板` + 设备型号/别名/序列号/连接地址；
* **核心实测微条**（如 34465A 的实时主读数，或电源的 `V/I/Output` 状态），让用户调参数时不用来回切页就能看到变化；
* **租约状态胶囊**（显示当前占用者、剩余 TTL，提供一键 `申请独占` / `释放` / `强占`）。


2. **左侧固定导航栏（240px，严格一级分组）**：
* 顶部实时搜索框：按参数中文名、英文 key、SCPI 关键字模糊过滤，命中时右侧直接高亮并滚动到对应项；
* 一级分组清单（由 `capabilities.settings_groups` 驱动）：如 `概览与连接`、`通道/测量设置`、`触发与采样`、`校准与系统`、`高级/手册命令`、分割线 + `危险操作区`。


3. **右侧扁平工作区（最多两级：分组 → 参数卡片）**：
* 常规参数按语义区块平铺为表单卡片，每个控件清晰标示 **当前设备回读值**、**未提交修改态**、**耦合影响提示**（如“修改 NPLC 会影响采样率与 AutoZero 周期”）及 **新鲜度时间戳**；
* 极低频参数用原生折叠区（默认收起）收纳在同页下方，绝不引入子路由或弹窗套弹窗。


4. **危险操作区设计（集中但不骚扰）**：
* 仅在左侧导航最底部以独立分组存在，带低饱和度红/橙圆点提示；正常配置页中不出现刺眼红色横幅。
* 内部集中放置：恢复出厂（`*RST`）、自校准（`ACAL`）、清除非易失配置、强制总线复位、解锁高压/大电流上限、原始 SCPI 终端。每项均为通栏说明行，明确写出阻塞时长与恢复方式，点击一律走自定义确认弹层。



### 9. 自定义确认弹层与防参数篡改机制

* **弹层必须绑定的 7 类信息**：
1. **操作与风险级别**：操作名、`operation_id`、风险等级（`medium / high / destructive`）；
2. **目标设备身份**：别名、型号、序列号、物理地址（防止多台同型号 34465A 误操作）；
3. **参数变更 Diff**：冻结后的精确参数表（若可读当前值，强制展示 `当前值 → 目标值`）；
4. **当前设备关键态快照**：`state_revision` 及关键安全态（如 `CH1 输出: ON (5.0Vpp)`、`3458A 当前在积分中`）；
5. **资源与副作用说明**：受影响资源列表、耦合变化、`side_effects` 说明、预计阻塞时长；
6. **租约上下文**：当前 `lease_id`、`holder`、`fencing_token`（若需临时强占，显式高亮被挤掉的占用方）；
7. **审批有效期**：服务器下发的 `expires_at` 倒计时（建议 `30s`，过期后确认按钮置灰，需重新拉取快照）。


* *高危摩擦*：`destructive` 级操作要求输入设备短别名或确认词（如 `RESET 3458A`）才解锁确认按钮。


* **防止“确认后参数被替换”的两阶段冻结协议**：
1. **Prepare**：前端提交 `POST /api/v2/devices/{id}/operations/{op_id}/prepare`，携带 `{params, expected_state_revision, lease_id, fencing_token}`。
2. **Freeze & Hash**：Go 控制平面校验参数 Schema，读取当前设备最新 `state_revision`，将参数序列化为规范 JSON 并计算 `params_sha256`，在 SQLite `approval_challenges` 表中落盘单次记录：`approval_id, confirm_nonce, device_id, op_id, canonical_params_json, params_sha256, bound_state_revision, bound_fencing_token, expires_at, used=0`。返回 `approval_id`、`confirm_nonce` 与 **服务端渲染摘要**。
3. **Display**：自定义弹层 **只渲染服务端返回的冻结摘要**，不读取前端本地表单状态。
4. **Execute**：用户点击确认时，前端仅调用 `POST /api/v2/approvals/{approval_id}/execute`，提交 `{confirm_nonce}`，**不再传递任何 `params**`。
5. **Atomic Verify**：服务端在单个 SQLite 事务内校验 `used == 0`、`now ≤ expires_at`、`confirm_nonce` 匹配、当前 `fencing_token` 未变更（严格模式下校验 `state_revision` 未漂移），将 `used` 置为 `1` 后，使用表中冻结的 `canonical_params_json` 下发 Worker。参数替换、重放攻击和陈旧状态竞态在协议层被彻底封死。



---

## C. 占用与查询状态机与 API

### 10. 六种占用/控制语义的定义、状态机与 API

核心原则：**`Mark` 和 `Observe` 是正交的非阻塞元数据层**；真正互斥的逻辑锁状态机只有三个主态：`IDLE`、`SHARED(n≥1)`、`EXCLUSIVE(1)`。

| 语义 | 精确定义与互斥规则 | API 接口 | UI 表达 |
| --- | --- | --- | --- |
| **Mark（标记）** | 人工/Agent 留下的协作便签（如“老化测试中勿动连线”）。**无锁、无 fencing token、不阻断任何读写**，可多条共存或按类型覆盖。 | `PUT /api/v2/devices/{id}/marks`<br>

<br>`DELETE /api/v2/devices/{id}/marks/{mark_id}` | 卡片标题栏灰色/蓝色小标签（悬浮显示作者、时间与备注） |
| **Observe（旁观）** | 声明持续观测意图（订阅遥测/事件）。**无写锁、不阻断 Shared/Exclusive**，用于向人类和其他 Agent 暴露“有谁在看”。 | `POST /api/v2/devices/{id}/leases` (`mode=observe`) 或 SSE 会话自动登记 | 卡片右上角眼睛图标 + 计数 `👁 2`（悬浮显示观察者列表） |
| **Shared（共享）** | 协作式多持有者占用。多个 `shared` 可共存，**阻止普通 `exclusive` 申请**。允许安全读及声明了 **互不冲突资源域**（如 CH1 vs CH2）的写操作；资源冲突直接返 `409`。 | `POST /api/v2/devices/{id}/leases` (`mode=shared, resources, ttl_sec`) | 蓝青色胶囊 `共享 · 2`（悬浮展开持有者与各自资源域） |
| **Exclusive（独占）** | 单写者排他控制，分配全局单调递增 `fencing_token`。阻止其他 `shared`/`exclusive` 申请与写操作；可选 `isolate_bus=true` 暂停后台轮询。缓存读与 SSE 旁观仍放行。 | `POST /api/v2/devices/{id}/leases` (`mode=exclusive, resources, ttl_sec, isolate_bus`) | 琥珀/紫色实心锁 `独占 · Agent-A · 04:12`（自己持有时显示绿色 `已由你独占`） |
| **Force Takeover（强占）** | 立即驱逐当前所有冲突的 `exclusive`/`shared` 租约，递增 `fencing_token`（旧持有者后续及在途请求一律被拒 `409 FENCING_STALE`），强制写入审计日志并广播 `lease.preempted`。 | `POST /api/v2/devices/{id}/leases/takeover` (`mode, reason, approval_id`) | UI 需经自定义确认弹层；成功后原持有者端弹出红/橙色强占提示横幅 |
| **Manual Release（人工释放）** | 提前终止指定租约（可释放自己或由人类管理员释放任意 Agent 租约）。释放后立即递增 `fencing_token`，广播 `lease.released`。 | `POST /api/v2/devices/{id}/leases/{lease_id}/release` (`reason`) | 卡片操作菜单与设置页顶栏提供 `释放租约`；释放他人租约需确认弹层，释放自己一键完成 |

**核心状态转换**：

* `IDLE` → `SHARED(1)`（任一 Shared 申请成功）
* `SHARED(k)` → `SHARED(k+1)`（新 Shared 申请且资源不冲突）；`SHARED(1)` → `IDLE`（最后持有者释放或过期）
* `IDLE` → `EXCLUSIVE(1)`（Exclusive 申请成功，发放新 `fencing_token`）
* `SHARED(k)` 或 `EXCLUSIVE(1)` → `EXCLUSIVE(1)'`（仅经 **Force Takeover**，递增 `fencing_token` 并驱逐旧租约）
* `EXCLUSIVE(1)` → `IDLE`（Manual Release 或 TTL 过期，递增 `fencing_token`）

### 11. 查询与租约的关系、物理通道调度边界

* **查询不自动获取逻辑租约**：HTTP `GET /state` 或主动读取操作 **不会** 创建 `observe` 或 `shared` 租约，避免大量只读查询在 SQLite 产生租约风暴或误阻塞写者。
* **双模式读取语义**：
1. **缓存读（默认）**：`GET /api/v2/devices/{id}/state?max_age_ms=2000`，直接读 Go 控制平面内存/SQLite 缓存，**零硬件 I/O**，不受写锁阻塞，支撑多 Agent 高并发查看。
2. **实时查询**：`POST /api/v2/devices/{id}/poll` 或 `GET .../state?fresh=true`，进入物理 I/O 调度器。


* **物理通道锁与“用完即放”调度边界**：
* Go 控制平面为每台设备以及每个共享物理总线（如 `bus:gpib0`）维护独立的 **优先级 I/O 调度队列**，优先级严格排序：
* `P0`：安全急停（Output OFF / Abort）
* `P1`：有效 `fencing_token` 的独占/共享写操作
* `P2`：按需实时查询（用户点击刷新 / Agent `fresh=true`）
* `P3`：后台定时轮询


* **立即释放边界**：调度器按优先级取出 1 个任务 → 获取对应设备及总线（若有）的内存互斥锁 → 通过 stdio JSON-RPC 向 Worker 下发单次原语（带硬超时 `timeout_ms`）→ Worker 完成一次 SCPI 收发并落盘状态 → **`defer` 立即释放物理互斥锁**。
* 任何单次查询都无法跨 HTTP 请求持续占用通道；若 `Exclusive` 租约声明了 `isolate_bus=true`（如 3458A 长积分或 SDS 单次捕获），调度器自动跳过 `P3` 后台轮询，对 `P2` 返回缓存值或 `423 Locked`（按调用方 `fallback_to_cache` 参数决定）。



### 12. 五种并发/异常场景下卡片与设置页显示规范

| 场景 | 看板卡片显示 | `⚙` 整页设置视图显示 |
| --- | --- | --- |
| **多 Agent 同时查看** | 顶栏显示 `👁 3`；无锁标，所有安全只读与操作正常可用 | 顶栏显示 `3 个观察者（悬浮见名称）`；表单完全可编辑，提示“修改将自动申请临时写锁或独占” |
| **单 Agent 独占写入** | 卡片外框轻微琥珀色描边；顶栏显示 `🔒 独占 · agent-cal · 03:45`；写操作按钮置灰（`Output OFF` 急停保留并走强占确认），悬浮显示“需强占” | 顶栏弹出静态信息条：`当前由 agent-cal 独占（原因：自动校准），剩余 03:45` + `[强占控制权]` 按钮；表单进入 **只读预览态**（可看值、可搜参数，应用按钮禁用） |
| **人类执行强占** | 卡片锁标立刻变为绿色 `🔓 你已独占`；短暂 Toast 提示 `已接管控制权，agent-cal 已被隔离` | 顶栏信息条切换为绿色 `已由你独占（可续期/释放）`；表单解锁为可编辑状态 |
| **Agent 崩溃（失联至过期）** | 心跳超时前正常显示剩余 TTL；最后 15 秒锁标变虚线闪烁提示 `即将过期 00:12`；到期后自动转 `Idle` 并在事件角标留一条 `上次占用者超时释放` | 顶栏同步倒计时；到期瞬间通过 SSE 推送自动解锁表单，顶部提示 `agent-cal 租约已超时释放，现在可操作` |
| **当前用户的租约过期** | 绿色独占标褪为灰色 `Idle`；若此时点快捷写操作，提示重新申请租约 | **绝不清空用户尚未提交的表单草稿**；顶栏出现琥珀色条 `你的租约已过期，暂无法下发` + `[重新申请独占并继续]` 一键恢复按钮 |

### 13. 有副作用的查询分类、声明与审批

针对 3458A GPIB 恢复、SDS 自动测量改态、错误队列读取等硬件现实，将所有读/轮询动作强制归入 4 个 `side_effect_level`：

1. **`pure_cache`**：纯读控制平面状态缓存，零总线开销。
2. **`bus_read_only`**：触发硬件 I/O，但绝不改变设备状态机、触发状态、错误队列或共享总线（如被动读取状态字节或常规读数查询）。**只有这一级允许进入 `safe_background` 后台轮询**。
3. **`bus_perturbing`（总线扰动）**：不改逻辑配置，但会干扰共享总线或打断长积分/高速采集（典型：**3458A** GPIB 读取触发总线同步/IFC/SDC 恢复、长 NPLC 积分期间插队查询）。
* *声明与策略*：`poll.safety = "on_demand_only"`，必须声明总线级资源锁 `resources: ["bus:gpib0", "device"]`；同总线其他设备若持有 `isolate_bus` 独占锁，调度器直接拒绝插队。


4. **`state_mutating_query`（改态查询）**：查询命令本身会改变仪器状态或消费一次性队列（典型：`SYST:ERR?` 弹出并清空错误队列、**SDS824X HD** 为读某项参数而开启测量统计或切换存储页、**3458A** 读取附带 `TRIG SGL`、**SDG** 切页查询）。
* *声明与策略*：**禁止作为后台 poll 字段**，必须建模为正式 `operation`，声明 `side_effects[]` 与 `risk`；若存在其他 `shared/exclusive` 持有者或 `risk ≥ medium`，须持有独占锁或经确认弹层审批。



### 14. 状态推送与轮询的关系、离线补收与新鲜度展示

* **分工关系**：轮询是 **数据采集生产者**（采集后写入 SQLite 状态表，仅当数值超过死区 `deadband` 或状态/质量变化时才生成事件）；SSE 推送是 **统一分发平面**，覆盖全部前端卡片与在线 Agent。
* **必须立即推送的事件（不等待轮询周期）**：
* `lease.acquired / renewed / released / preempted / expired`
* `device.connected / disconnected / transport_error`
* `operation.started / succeeded / failed / readback_mismatch`
* `safety.fault`（OVP/OCP/OTP、急停、量程保护触发）
* `state.updated`（任意写操作回读完成后立刻推，或轮询检测到有效变化时推）


* **离线 Agent 事件补收机制**：
* SQLite `events` 表使用单调递增主键 `event_seq`；每条 SSE 帧附带 `id: {event_seq}`。
* Agent 断线重连时通过 HTTP 头 `Last-Event-ID: {last_seq}` 或拉取接口 `GET /api/v2/events?after_seq={last_seq}&device_id=...&limit=200` 顺序补齐。
* 若 `last_seq` 已被保留策略清理（如超过 7 天或 10 万条上限），服务端推送 `event: resync_required`（REST 返回 `410 Gone`），要求客户端先拉取一次 `/api/v2/devices/{id}/state` 全量快照，再以新 `event_seq` 续订。


* **卡片 Freshness / Stale 展示规则**：综合 `observed_at`、`quality`、`source` 与字段级 `stale_after_ms` 计算 4 种视觉态：
* **实时（Live）**：绿点（开启后台轮询且延迟 ≤ `stale_after_ms`，或刚完成写后回读）。
* **按需静止（On-Demand）**：中性灰色时间标（如 `14:02:11`），专用于 3458A 这类刻意关闭轮询的设备——明确告诉用户“这是上次主动读取的值，并非掉线报错”。
* **陈旧（Stale）**：琥珀色标 + 相对时间（`Stale · 2m前`），数值轻微降饱和度（开启了轮询但超时未更新，或连续轮询失败）。
* **断连/故障（Error/Offline）**：红色标，最后已知值灰化并标注 `离线于 13:58`，不直接清空最后读数以便故障排查。



---

## D. Capabilities Schema 设计与完整程控边界

### 15. Capabilities Schema 核心字段与约束表

在现有草案基础上，补齐强约束字段以直接驱动 Go 调度器、SQLite、MCP 工具生成与前端渲染：

| 所属对象 | 字段路径 | 类型 / 枚举约束 | 核心语义与宿主强制行为 |
| --- | --- | --- | --- |
| **Plugin UI** | `ui.supported_sizes` / `ui.default_size` | `enum[]` (`small`, `medium`, `large`) | 至少包含 1 项；宿主据此执行最近尺寸降级并禁用无效切换项 |
| **Plugin UI** | `ui.card_layouts.{size}` | `{widget, primary_fields[], secondary_fields[], quick_ops[]}` | 严格区分三档信息取舍；`widget` 必须是宿主内置白名单类型 |
| **Plugin UI** | `ui.settings_groups[]` | `{id, label, order, danger_zone: bool, items[]}` | 决定 `⚙` 页左侧一级导航；禁止嵌套子分组，`danger_zone=true` 自动沉底 |
| **State Field** | `fields[].stale_after_ms` | `int` (`0` 表示按需字段不标 Stale) | 宿主前端据此判定 `Live / On-Demand / Stale` |
| **State Field** | `fields[].deadband` | `number`（可选，数值字段） | 轮询变化小于死区时不触发 SSE 广播与事件落盘，抑制噪声 |
| **State Field** | `fields[].precision_format` | `{digits, group_sep, scientific_threshold}` | 满足 3458A 等 8.5 位读数分组对齐显示 |
| **Poll Policy** | `poll.groups[]` | `{id, fields[], interval_ms, safety, resources[], timeout_ms}` | `safety` 枚举：`safe_background` / `on_demand_only` / `exclusive_only` / `forbidden_in_poll`；宿主绝不对非 `safe_background` 组启定时轮询 |
| **Operation** | `ops[].side_effect_level` | `pure_cache` / `bus_read_only` / `bus_perturbing` / `state_mutating_query` / `state_mutating_write` | 决定是否允许在非独占/共享态运行及是否需要总线锁 |
| **Operation** | `ops[].resources[]` | `string[]`（如 `device`, `ch1`, `trigger`, `bus:gpib0`） | 调度器按资源前缀做冲突检测（`bus:*` 跨设备互斥，`ch1` 与 `ch2` 共享态并行） |
| **Operation** | `ops[].couplings[]` | `{target_field, effect, note}` | UI 在设置页/确认弹层展示联动副作用（如改 `range` 会关闭 `auto_range`） |
| **Operation** | `ops[].readback` | `{mode, verify_fields[], tolerance, timeout_ms, on_mismatch}` | `mode`：`none` / `best_effort` / `strict_verify`；`strict_verify` 写后强制回读比对，偏差超 `tolerance` 抛 `operation.readback_mismatch` |
| **Operation** | `ops[].risk` & `confirm` | `risk`: `low/medium/high/destructive`; `confirm`: `{required, when_expr, require_typed_phrase, ttl_sec}` | `when_expr` 仅限宿主受限表达式（如 `params.voltage > 30 || state.output == true`），触发即强制走 Prepare-Execute 两阶段确认 |
| **Operation** | `ops[].side_effects[]` | `string[]`（人类可读影响声明） | 直接渲染在自定义确认弹层与 MCP Tool 描述中 |
| **Operation** | `ops[].blocking_ms_est` | `int` | 预计硬件阻塞耗时（如 3458A `ACAL` 需 60000ms），用于调整调度超时与弹层提示 |
| **Stream** | `streams[]` | `{id, widget_type, format, max_fps, on_demand_only}` | 绑定 Large 卡片二进制波形/频谱通道，绕过 SQLite 标量表 |

### 16. 如何完整支持手册可程控能力而不让 Schema 无限膨胀

关键在于 **承认“声明式 Schema 是接口契约，不是编程语言”**，按三层划分职责：

1. **声明式数据负责的边界（JSON Schema）**：
* 所有 **参数契约**：类型、单位、最小/最大值、枚举、默认值、耦合说明；
* 所有 **治理策略**：风险等级、确认条件、锁资源域、副作用标签、回读校验规则、轮询安全级；
* 所有 **投影视图**：大中小卡片槽位、设置页一级分组、MCP Tool 名称与文档。


2. **必须由插件代码实现的边界（Worker 内部逻辑）**：
* **协议方言与编解码**：3458A 的非 SCPI HP-IB 指令集与 SINT/DINT 二进制块解包、SDS824X HD 的 IEEE 488.2 波形块解析与垂直/水平缩放换算、SDG2122X 任意波点表分段上传；
* **多步仪器状态机**：需要顺序执行 + 条件等待 + 轮询 `*OPC?` / SRQ 的复合动作（如 3458A `ACAL`、SDS 单次捕获等触发就绪、量程切换后的稳定延时）；
* **动态合法性约束**：跨多参数的复杂硬件依赖（如 SDG 高频下幅度上限随频率衰减、SDS 采样率随通道开启数与存储深度联动），由 Worker 在 `prepare` 阶段动态返回校验错误或裁剪建议，而不是在 JSON 里写图灵完备公式。


3. **实现“100% 手册覆盖”而不污染主界面**：
* **高频 20% 能力**：做细粒度结构化 `state` + `operation`，进看板三档卡片与常用设置分组；
* **中低频 75% 手册能力**：按仪器编程手册章节（如 Math、Decode、Pass/Fail、Sweep、Burst、Memory、System）注册为标准参数化 `operation` 与 `settings_group`，自动生成 REST、MCP 与 `⚙` 设置页表单，**零额外前端代码**；
* **长尾 5% 与专家兜底**：每个插件统一提供受控的 `raw_command` / `raw_query` 操作（固定声明 `risk: high`、`side_effect_level: state_mutating_write`、`resources: ["device"]`，执行完毕后宿主自动将设备相关缓存标记为 `stale` 并按需触发安全刷新）。人类和 AI Agent 既能通过强类型能力安全操作 95% 场景，也能在审计与租约保护下直达手册中任何冷门命令。



---

## 核心不变量（必须遵守）

1. **一维排序唯一真理**：看板顺序只由 SQLite `ui_cards.sort_order` 决定，禁止持久化二维网格坐标，确保跨断点缩放不丢顺序。
2. **视图操作零硬件副作用**：移除/隐藏卡片、切换卡片尺寸、关闭浏览器窗口，绝不释放租约、不停止事件记录、不改变仪器状态。
3. **确认即冻结**：所有需要人类确认的操作必须走 `prepare → approval_id(params_sha256) → execute`，执行接口不接受二次传入参数。
4. **急停零摩擦，开启有摩擦**：任何电源/信号源的 `Output OFF` / `Abort` 必须单次点击直达 `P0` 队列；`Output ON` 及破坏性动作必须具备明确交互摩擦或确认弹层。
5. **逻辑租约与物理锁分离**：普通读取不拿逻辑租约；硬件查询只在单次 JSON-RPC 调用期间占用物理通道互斥锁，调用结束即刻释放。
6. **Fencing Token 贯穿到底**：每次独占获取、强占、释放都严格递增 `fencing_token`，控制平面与 Worker 执行前必须核验，彻底阻断失联旧 Agent 的迟到写命令。
7. **危险查询不入后台轮询**：后台定时轮询只能执行 `side_effect_level == bus_read_only` 且 `poll.safety == safe_background` 的分组；总线扰动与改态查询禁止自动后台轮询。
8. **插件沙箱化展示**：插件只提供声明式能力和类型化数据帧，绝不向 WebView 注入自定义 HTML/JS，所有可视化由宿主内置 Widget 承接。
9. **不破坏未提交草稿**：设置页中遇到租约过期、设备短时重连或他人释放时，只切换操作许可态，绝不静默重置用户已编辑的表单内容。

---

## 待验证假设

1. **3458A GPIB 适配器与并发隔离**：需实测当前所用的 GPIB 转接方案（如 NI-GPIB / Agilent 82357B / Prologix / LAN-GPIB）在总线空闲查询时是否会触发隐式 `SDC/GET`，以及同一 GPIB 控制器下挂载多台设备时 `bus:gpib0` 串行化对吞吐的实际影响。
2. **SDS824X HD 大卡片波形刷新帧率**：需实测通过 LAN/USB 拉取 4 通道抽稀波形（如每通道 1000–2000 点）的端到端延迟与示波器面板卡顿阈值，以确定 `Medium` 预览与 `Large` 交互视口的合理 `max_fps`（通常 2–5 FPS 即可，避免拖垮示波器自身响应）。
3. **mygo WebView2 指针与拖拽兼容性**：需验证 Windows WebView2 内嵌环境下，Pointer Events 拖拽（`setPointerCapture`）在多显示器 DPI 缩放不同（如 125% / 150%）时的坐标偏移与滚动容器边界行为。
4. **SDG2122X 高频幅度耦合校验**：需验证在 `prepare` 阶段调用设备校验还是在 Worker 内置规格表校验——若每次表单变更都向仪器发测试命令，可能影响实时输出，建议优先在 Worker 内做规格表预检 + 下发后 `strict_verify` 回读实际限幅值。
5. **MCP 工具数量膨胀上限**：若将四台设备 95% 手册能力全部展平为独立 MCP Tool，工具列表可能超过 100+ 影响 LLM 选择准确率；需验证 MCP 层是否采用 **“高频核心动作独立工具 + 通用 `device_invoke(device_id, op_id, params)` + `device_search_capabilities` 渐进发现”** 的混合暴露策略。
