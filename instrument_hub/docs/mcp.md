# MCP 端点（`/mcp`）

Agent 通过 MCP 使用本中控的唯一入口。实现：`internal/mcp/`（协议 + 工具，纯标准库），
HTTP 落点：`internal/server/mcp.go`。

在此之前 harness 自动配置一直把客户端指向 `http://127.0.0.1:<port>/mcp`，而那个地址
返回 404——"建议了配置却连不上"比"没有这个能力"更糟。现在端点已上线，`/v1/harness`
的自述也改为**有条件**：`mcp.enabled` 只在端点真的注册了时才为 true。

---

## 一、传输

| 项 | 值 |
|---|---|
| 路径 | `POST /mcp`（`/mcp/` 同样接受） |
| 形态 | **无状态** Streamable HTTP：不签发 `Mcp-Session-Id` |
| 协议版本 | `2024-11-05` / `2025-03-26` / `2025-06-18`（请求哪个就回哪个，未知回最新 `2025-06-18`） |
| 请求体 | JSON-RPC 2.0 单条消息，或数组（batch） |
| 响应体 | `application/json`（单个响应 / 数组响应）；客户端**只**接受 SSE 时用 `text/event-stream`（一个 `event: message` 帧后结束） |
| 认证 | **无额外认证**：走 hub 的既有门（开放模式开放；配了令牌则 `/v1/*` 与 `/mcp` 都要求 `Authorization: Bearer <token>`） |
| CORS | 无（与 hub 其余部分一致）；Host 检查沿用 hub 规则 |

### 状态码

| 场景 | 状态码 |
|---|---|
| 请求（有 `id`） | `200` + JSON-RPC 响应 |
| 只有通知/响应（无 `id`） | `202 Accepted`，无 body |
| `GET /mcp`、`DELETE /mcp` | `405 Method Not Allowed`（无状态模式不提供服务端主动流，也没有会话可删） |
| `Content-Type` 不是 `application/json` | `415`（这是 hub `guard` 的既有规则） |
| 请求体 > 4 MiB | `413` |
| 非法 JSON | `200` + JSON-RPC `-32700`（JSON-RPC 层错误用 JSON-RPC 表达） |
| 未知方法 | `-32601 method not found` |
| 未认证（配了令牌时） | `401`（hub `guard`） |

> 注意 `DELETE` 不带 `Content-Type: application/json` 时会被 hub 的全局门更早拦成 `415`
> ——两者都是拒绝，不是"方法可用"。

### 方法

| 方法 | 行为 |
|---|---|
| `initialize` | 返回 `protocolVersion`（协商）、`capabilities.tools={}`、`serverInfo{name:"instrument-hub",version}`、`instructions` |
| `notifications/initialized` | `202` |
| `ping` | `{}` |
| `tools/list` | 5 个工具（name / description / inputSchema） |
| `tools/call` | `{content:[{type:"text",text:<JSON>}], isError:<bool>}` |
| `prompts/list`、`resources/list`、`resources/templates/list` | 空表（客户端探测这些能力时不会报错） |

---

## 二、身份（`X-InstrumentHub-Actor`）

身份是**归属**，不是认证（授权只看令牌/开放模式）。

解析顺序：

1. 请求头 `X-InstrumentHub-Actor`（权威来源，由 `server.actorOf` → `sanitizeActor` 归一；
   浏览器面板与 MCP 共用这一个头）；
2. 否则从 harness 会话头推导：`x-dsh-session-id` / `x-opencode-session-id` /
   `X-Magpie-Session` / `mcp-session-id` → `agent-<client>-<会话前 8 字符>`；
3. 否则按 `User-Agent` 识别客户端 → `agent-opencode` / `agent-dsh` / `agent-zcode` / …
4. 都没有 → `agent`，且返回体标 `"actor_source":"default"`。

线上格式受 `internal/server/identity.go` 约束（**不要在这里另立格式**）：
`<who>` 或 `<node>/<who>`；允许 Unicode 字母（含 CJK）、数字、空格、`_ - .`；
至多一个 `/`；`who` 段 ≤ 32 rune。**冒号不在白名单里**——推导值用 `-` 作分隔符，
否则会被 `sanitizeActor` 判非法并静默退回 `local`。

每个工具返回体的**第一个**字段就是：

```json
{"actor":"agent-opencode-ab12cd34","actor_source":"derived","ok":true,...}
```

`instr_call` / `instr_batch` 取得的租约归属于该 actor（与 `POST /v1/leases` 带同一个头
得到的归属一致）。未识别出调用方时 `actor_source=default`，agent 应补上该头。

---

## 三、5 个工具

工具名、参数名与返回体形状**镜像** Python 服务的 compact profile
（`mcp_instruments/compact_tools.py`），为那个服务写的 skill / 文档在 hub 上继续成立。

### `instr_devices(full: bool = false)`

列出仪器。

- `full=false`（默认）：**瞬时**，返回 hub 的仪器表（`id`/`label`/`badge`/`origin`/
  `provider`/`plugin`/`online`/`reachable`/`operation_count`/`operations`），
  **不扫描、不做设备 I/O**，`mode:"cached"`。
- `full=true`：额外对**每台可达仪器**重读一次状态（`mode:"refreshed"`，每台带
  `state:{field:{value,quality,committed_at}}`）。这仍**不是**网络扫描——hub 没有
  "扫描发现新设备"的概念（设备来自 `config.json`）。

### `instr_search(query: string, device?: string, limit: int = 8)`

在操作标签/描述/参数名/仪器 id 上做关键词检索，返回紧凑匹配
（`id`=`"<instrument>.<op>"`、`instrument`、`op`、`label`、`risk`、`requires_confirm`、
`human_only`、一句话 `summary`）。中文按二元组切并做中英别名扩展。

`query` 为空 = **能力目录**（按仪器分组，只给操作 id）；`limit` 取值 1–20。

### `instr_describe(ids: string | string[])`

取完整定义，逗号分隔（或字符串数组），单次最多 8 个：

- `"<instrument>.<op>"` → 参数 schema（`type`/`title`/`unit`/`enum`/`minimum`/`maximum`/
  `multipleOf`/`default`/`decimals`/`required`）、`risk`、`confirm`、`human_only`、
  `resources`、`readback`、`side_effects`、`returns`；
- 裸 `<instrument>` → 该仪器的字段/卡片/设置分组/耦合/轮询元数据 + 操作清单；
- 顶层始终附 `reserved_args`（`instr_call` 里那些**不进设备参数**的控制键）。

### `instr_call(op: string, args?: object)`

执行**一个**操作，经 `hub.Execute` 走与 REST 完全相同的路径：租约 / fencing /
`confirm` / `human_only` / `request_id` 幂等 / 流操作分流全部由 hub 裁决。

`args` 里的**保留控制键**（摘掉后才校验设备参数）：

| 键 | 含义 |
|---|---|
| `lease_id` + `fencing_token` | 使用已有租约（写操作必须 exclusive） |
| `lease` | `{instrument?, resource, mode?, purpose?, ttl_seconds?, force?}`：本次调用**自己取**一张租约（归属当前 actor） |
| `release_after` | `true` = 本次调用结束后释放所用租约 |
| `confirm` | `true` = 调用方已确认（操作声明 `confirm` 时必需） |
| `request_id` | 幂等键；写操作省略时自动生成 |
| `source` | 事件来源标签，MCP 默认 `"agent"` |
| `full_result` | `true` = 返回流操作完整载荷（波形数组 / base64 图） |

返回：`ok` / `instrument` / `operation` / `result` / `changes` / `state_after`（写后回读）/
`state_before` / `seq` / `latency_ms` / `request_id` / `source`，取租约时另有 `lease_used`。

**流操作**（`waveform`、`screenshot*`）默认返回压缩摘要（`result_compacted:true`，
数值数组给 `count/min/max/first/last`，长字符串给 `chars`），需要原数据时传 `full_result=true`。

### `instr_batch(plan: object)`

Batch Plan DSL v1（见下）。**语义差异**（与 Python 服务，必读）：

> Python 的 batch 是**一个** executor job，整批期间 BUSY 保持，进程内其它调用拿到
> `device_busy` 而不会插进扫频中间。**Go hub 没有 batch job API**，所以本实现是
> **顺序执行叶子、每片照常用 hub 的按设备锁**：UI / 其它 agent / 另一个 MCP 调用
> **可以**在叶子之间插入。读数仍合法，但"整段扫频来自同一组设定"不再有保证。
> 工具返回体的 `note` 字段每次都会写明这一点。

仍保留的语义：preflight 失败 → **零设备调用**；顺序执行；失败时**部分结果全部返回**；
deadline 只在叶子开始前检查；capture 以事件日志返回。

---

## 四、错误形状与 hint

工具失败时返回 `{"ok":false,"error_type":...,"error":...,"hint":...}`，`tools/call` 的
`isError` 同时为 true。`error_type` 是稳定分类，`hint` 说明**下一步具体做什么**。

| `error_type` | 触发 | hint 大意 |
|---|---|---|
| `param_validation` | 参数缺失/类型不符/越界/未知键 | 先 `instr_describe`；**未下发设备** |
| `unknown_operation` | 操作 id 不存在 | 用 `instr_search` 找（空查询列目录） |
| `lease_required` | 写操作没带租约 | 同一次调用加 `args.lease={"resource":"instrument",...}`，或走 `POST /v1/leases` 再传 id+token |
| `exclusive_lease_required` | 写操作用了非 exclusive 租约 | 用 `mode:"exclusive"` 重取 |
| `fencing_failed` | 租约被顶掉/释放/过期，或 token 不符 | 重取租约，**不要复用旧 token** |
| `lease_resource_mismatch` | 租约资源与操作声明不符 | 取匹配资源（或 `instrument`）的租约 |
| `resource_busy` | 别的 actor 持有冲突租约 | 等它过期 / 换资源 / 让持有者释放；仅在确知可抢占时 `force:true` |
| `confirm_required` | 操作声明 `confirm` 但没给 | 确认意图后同调用加 `args.confirm=true` |
| `human_only` | 仅人类操作（复位等）被 agent 调用 | 即使 `confirm=true` 也拒绝，请人类在面板执行 |
| `request_id_conflict` | 同一 `request_id` 换了参数 | 换新 `request_id`（或省略） |
| `request_outcome_unknown` | 同 `request_id` 上次失败且结果未知 | 先重读状态，再用**新** `request_id` |
| `request_in_progress` | 同 `request_id` 仍在跑 | 等待，不要重试 |
| `operation_failed` | 设备拒绝/失败 | 状态字段已标 stale，先重读再决定 |
| `plan_validation` | batch preflight 失败 | 带结构化 `issues`（`path`/`code`/`message`），**零设备调用** |
| `lease_not_allowed_in_batch` | batch 叶子里写了 `args.lease` | 先单独取一张租约，每片传 `lease_id`+`fencing_token` |
| `capture_pointer_not_found` | capture pointer 在 result 里不存在 | 换 pointer 或去掉 pointer 取整个 result |

---

## 五、Batch Plan DSL v1（`instr_batch`）

版本化 JSON，契约与 Python 的 `instrument_runtime/plan.py` 对齐。

```json
{
  "plan_version": 1,
  "on_error": "stop",
  "max_leaf_steps": 100,
  "max_nesting_depth": 1,
  "execution_deadline_s": 120,
  "steps": [
    {"op": "fake-psu.status",
     "capture": {"var": "v", "source": "result", "pointer": "/voltage_v"}},
    {"foreach": {"var": "f", "values": [100, 200]},
     "steps": [
       {"op": "fake-psu.set_voltage", "args": {"voltage_v": {"$var": "f"}}}
     ]}
  ]
}
```

**必填**：`plan_version`（=1）、`steps`、`on_error`（`stop`|`continue`）、
`max_leaf_steps`、`max_nesting_depth`；可选 `execution_deadline_s`。

规则：

- step 只能是 operation（含 `op`，可选 `args`/`capture`）或 foreach（`{foreach:{var,values},steps}`）；
- 变量引用是**类型化节点** `{"$var":"name"}`，必须占据完整 JSON 值；**不支持字符串模板**；
- `capture`：`{var, source:"result", pointer?}`；无 `pointer` 取整个 `result`，
  有则按 RFC 6901 取；取不到是明确的 `capture_pointer_not_found`；
- **严格词法作用域**（preflight 静态拒绝）：foreach 变量只在 body 内可见；capture 只对其后
  同级 sibling 可见；foreach 内 capture **不能逃逸**到外层；**禁止 shadowing**；
- **规模**：`max_leaf_steps` 精确计数但不展开（嵌套用乘法）；服务器硬上限 500；
  `max_nesting_depth` 服务器硬上限 4；每 plan 最多 200 个 capture；
- **失败**：`on_error=stop` 停在第一个失败叶子，`on_error=continue` 跑完；
  两种情况**已产生的 `leaf_results` / `capture_log` 全部返回**（设备副作用已发生）。

**与 Python 的差异（仅此一条）**：整批**不是**一个执行单元——叶子顺序执行、各自取
hub 的按设备锁，其它调用可插入。见上文 `instr_batch` 一节。

---

## 六、验收

```bash
# 离线单测（协议 / 工具 / 计划 DSL / 路由注册）
go test ./internal/mcp/ ./internal/server/

# 真机（本脚本自起自停，只杀自己的 PID；端口 >= 18871）
python TEST_SCRIPTS/instrument_hub/verify_hub_mcp.py \
    --exe instrument_hub/run/agent-e/instrument-hub.exe \
    --home instrument_hub/run/agent-e/verify-mcp

# 对一个已在跑的中控（只读序列）
python TEST_SCRIPTS/instrument_hub/verify_hub_mcp.py --base http://127.0.0.1:18871
```

脚本覆盖：`/v1/harness` 的 `mcp` 段与 `mcp_url` 真能 `initialize`、三个版本协商 + 未知回退、
`initialize → initialized → tools/list → instr_devices → instr_search → instr_describe →
instr_call(读) → 取租约 → instr_call(写,confirm) → 释放`、无租约写被拒且带 hint、
GET/DELETE 405、未知方法 -32601、batch 数组、SSE 帧，以及（`mcp` 包可导入时）
用仓库自己的 Python 客户端 `mcp_instruments/client.py` 实调一次。结果写
`TEST_DATA/instrument_hub/verify_hub_mcp_<timestamp>.json`。

---

## 七、未做的事 / 留给后续

- **`instr_batch` 的"整批一个执行单元"**：需要 hub 层提供批量 job（`internal/hub`，
  不归本端点负责）。在那之前本端点只保证顺序执行与部分结果返回，并如实标注。
- **`/v1/harness` 的 `mcp` 段由 `internal/server/mcp.go` 注入**（方法限定的
  `GET /v1/harness` / `GET /v1/remote` 覆盖通用 handler），`harness.go` 未改。若将来
  要让"harness 只在 `/mcp` 存活时才建议配置"，判据已经在 `mcpSelfDescription()` 里，
  由 `registerMCPRoutes` 的调用与否自然表达。
