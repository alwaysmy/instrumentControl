// Package mcp 是 InstrumentHub 对 agent 暴露的 MCP 入口（Streamable HTTP）。
//
// 为什么要有它：hub 的 harness 自动配置一直把客户端指向 http://127.0.0.1:<port>/mcp，
// 但在本包之前那个地址返回 404——"建议了配置却连不上"比"没有这个能力"更糟。
//
// 设计约束（改之前先读）：
//
//   - **无第三方依赖**：传输层只用 net/http + encoding/json。Streamable HTTP 的
//     无状态形态（不签发 Mcp-Session-Id）本身就是一个小协议，引 SDK 只会把
//     go.mod 绑到某个 SDK 版本的语义上。
//   - **工具面与 Python 服务对齐**：工具名/参数名/返回体形状镜像
//     mcp_instruments/compact_tools.py（instr_devices / instr_search /
//     instr_describe / instr_call / instr_batch），这样为 Python 服务写的
//     skill 与文档在 hub 上继续成立。
//   - **执行语义完全复用 hub**：instr_call 只做"取参数 → hub.Execute"，租约、
//     fencing、confirm、human_only、request_id 幂等、流操作分流全部由 hub 裁决。
//     本包**不实现**第二套安全逻辑，只把 hub 的错误翻译成带 hint 的结构化返回。
//   - **无状态**：不签发会话 id，GET /mcp 返回 405。任何进程/任何请求都能直连。
package mcp

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ProtocolVersionLatest 是本服务最新的 MCP 协议版本（initialize 时优先回它）。
const ProtocolVersionLatest = "2025-06-18"

// SupportedProtocolVersions 是接受的协议版本。
//
// 2024-11-05 也接受：一批已发布的客户端（含 DSH/opencode 的旧版本）仍发它，
// 拒绝只会让它们连不上，而我们的工具面在这三个版本之间没有语义差异。
var SupportedProtocolVersions = []string{"2024-11-05", "2025-03-26", "2025-06-18"}

// ProtocolVersions 返回接受列表的副本（给 /v1/harness 的自述用，调用方改不动真值）。
func ProtocolVersions() []string {
	out := make([]string, len(SupportedProtocolVersions))
	copy(out, SupportedProtocolVersions)
	return out
}

// ToolNames 返回 5 个 compact 工具名（顺序即 tools/list 的顺序）。
func ToolNames() []string {
	defs := toolDefinitions()
	out := make([]string, 0, len(defs))
	for _, def := range defs {
		out = append(out, def.Name)
	}
	return out
}

// JSON-RPC 2.0 错误码。
const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternalError  = -32603
)

// rpcMessage 是一条入站消息：请求、通知、或（客户端发回的）响应。
//
// ID 用 json.RawMessage：JSON-RPC 允许 id 是字符串或数字，回显时必须**逐字节**
// 保持客户端给的原样，否则客户端对不上号。
type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func (m rpcMessage) isNotification() bool { return len(m.ID) == 0 }

// toolDef 是一条 tools/list 条目。
type toolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// instructions 是 initialize 返回给模型的 3~5 行指引。
//
// 只写"不读它就会做错事"的内容：怎么列能力、调用前要 describe、写操作的两道门
// （租约 + confirm）、human_only 对 agent 关闭、状态是缓存（新鲜度看字段）。
const instructions = "InstrumentHub MCP (compact tools). Start with instr_devices (instant, cached) to see " +
	"which instruments exist; use instr_search / instr_describe to find and inspect an operation before calling it. " +
	"Writes (risk != read_only) need an exclusive lease: pass args.lease_id + args.fencing_token, or args.lease " +
	"{\"resource\":\"channel:ch1\"} to let instr_call acquire one for that call; operations declaring confirm need " +
	"args.confirm=true. human_only operations are refused for agents - a human must run them in the hub UI. " +
	"State values are cached: judge freshness from each field's quality/committed_at. Send X-InstrumentHub-Actor to " +
	"identify yourself; leases you acquire are owned by that actor."

// toolDefinitions 是 5 个 compact 工具。描述刻意写清"什么时候不该用"，
// 因为候选集只有 5 个时，误用的代价集中在这几处。
func toolDefinitions() []toolDef {
	return []toolDef{
		{
			Name: "instr_devices",
			Description: "List instruments known to this hub. full=false (default) is instant: it returns the hub's " +
				"cached instrument table (id, label, badge, origin, provider, reachable, online, plugin, operation count) " +
				"and performs no device I/O and no network scan. full=true additionally re-reads cached state for every " +
				"reachable instrument (a state refresh, still not a network scan) - use it when you need to know what the " +
				"instruments currently report before deciding anything. Do not use this to find a specific capability: " +
				"use instr_search.",
			InputSchema: objectSchema(map[string]any{
				"full": map[string]any{
					"type":        "boolean",
					"default":     false,
					"description": "true = also refresh cached state for reachable instruments (slower, still no scan)",
				},
			}, nil),
		},
		{
			Name: "instr_search",
			Description: "Keyword search over instrument operations (labels, descriptions, parameter names, instrument " +
				"ids). Returns compact matches: operation id (\"<instrument>.<op>\"), instrument, label, risk and a " +
				"one-line description. An empty query returns the full capability catalog grouped by instrument (ids " +
				"only) - use that when you do not know the vocabulary. Follow up with instr_describe before calling.",
			InputSchema: objectSchema(map[string]any{
				"query": map[string]any{
					"type":        "string",
					"description": "Keywords or a natural-language phrase, e.g. \"set voltage\" / \"\\u793a\\u6ce2\\u5668 \\u6d4b\\u91cf\"; empty = list the whole catalog",
				},
				"device": map[string]any{
					"type":        "string",
					"description": "Optional instrument id to restrict the search to (e.g. \"fake-psu\")",
				},
				"limit": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"maximum":     20,
					"default":     8,
					"description": "Maximum number of matches (1-20, default 8); ignored in catalog mode",
				},
			}, []string{"query"}),
		},
		{
			Name: "instr_describe",
			Description: "Full definition of one or more operations or instruments. For \"<instrument>.<op>\" ids it " +
				"returns the parameter schema (types, units, ranges, options, defaults, required), risk/confirm, " +
				"resources, readback and side effects, and the reserved control keys accepted in args. For a bare " +
				"instrument id it returns that instrument's field/card/settings/poll metadata plus its operation list. " +
				"Always describe before calling: descriptions carry preconditions that are not visible from the schema " +
				"(e.g. a protection interlock that must be armed first).",
			InputSchema: objectSchema(map[string]any{
				"ids": map[string]any{
					"type": "string",
					"description": "Comma-separated operation ids (\"fake-psu.set_voltage\") or instrument ids " +
						"(\"fake-psu\"), max 8. An array of strings is also accepted.",
				},
			}, []string{"ids"}),
		},
		{
			Name: "instr_call",
			Description: "Execute ONE operation through the hub's normal path: lease/fencing enforced for writes, " +
				"confirm honoured, human_only refused for agents, request_id idempotency. Reserved keys inside args " +
				"(not sent to the device): lease_id, fencing_token, confirm, request_id, source, lease, release_after. " +
				"args.lease = {\"resource\":\"channel:ch1\",\"mode\":\"exclusive\",\"ttl_seconds\":60} makes instr_call " +
				"acquire the lease as you (the resolved actor) and use it for this call; args.release_after=true " +
				"releases it again afterwards. Stream operations (waveform, screenshot*) return a compact summary " +
				"unless the result is small. Do not stack calls for sweeps/matrices - use instr_batch.",
			InputSchema: objectSchema(map[string]any{
				"op": map[string]any{
					"type":        "string",
					"description": "Operation id \"<instrument>.<operation>\" (find it with instr_search)",
				},
				"args": map[string]any{
					"type":                 "object",
					"description":          "Operation arguments, keys as returned by instr_describe, plus the reserved control keys",
					"additionalProperties": true,
				},
			}, []string{"op"}),
		},
		{
			Name: "instr_batch",
			Description: "Submit several operations in one call (sweeps, batch acquisition, parameter matrices). plan is " +
				"Batch Plan DSL v1: {plan_version:1, on_error:\"stop\"|\"continue\", max_leaf_steps, max_nesting_depth, " +
				"execution_deadline_s?, steps:[...]} where a step is either {op, args?, capture?} or " +
				"{foreach:{var,values}, steps:[...]}. Variables are typed references {\"$var\":\"name\"}; capture takes " +
				"the whole result or an RFC 6901 pointer. Scope is strict and checked statically (no shadowing, no " +
				"escaping a foreach). IMPORTANT: unlike the Python server, the Go hub has no batch job API, so leaves " +
				"run sequentially with the hub's normal per-call locking - other clients (UI, other agents) CAN " +
				"interleave between leaves. Partial results are always returned on failure.",
			InputSchema: objectSchema(map[string]any{
				"plan": map[string]any{
					"type":        "object",
					"description": "Batch Plan DSL v1 object (see the tool description / docs/mcp.md)",
				},
			}, []string{"plan"}),
		},
	}
}

// objectSchema 构造一个 JSON Schema 对象。
func objectSchema(props map[string]any, required []string) map[string]any {
	schema := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

// reservedArgKeys 是 instr_call / instr_batch 叶子 args 里的控制键：
// 它们不进操作 schema，必须在参数校验前摘掉。
var reservedArgKeys = map[string]string{
	"lease_id":      "use this lease for the call (exclusive lease required for writes)",
	"fencing_token": "fencing token of that lease",
	"confirm":       "true = the caller has verified this action is intended (required when the operation declares confirm)",
	"request_id":    "idempotency key; a new one is generated per call when omitted",
	"source":        "event source tag; MCP defaults to \"agent\"",
	"lease":         "acquire a lease for this call as the resolved actor: {instrument?, resource, mode?, purpose?, ttl_seconds?, force?}",
	"release_after": "true = release the lease used by this call when it finishes",
	"full_result":   "true = return the full payload of a stream operation (waveform arrays / base64 image) instead of a compact summary",
}

// reservedKeyDocs 是给 instr_describe 用的有序说明（map 遍历无序，文档要稳定）。
func reservedKeyDocs() []map[string]any {
	order := []string{"lease_id", "fencing_token", "confirm", "request_id", "source", "lease", "release_after", "full_result"}
	out := make([]map[string]any, 0, len(order))
	for _, key := range order {
		out = append(out, map[string]any{"key": key, "meaning": reservedArgKeys[key]})
	}
	return out
}

// extractReserved 把控制键从 args 里摘出来，剩下的才是设备参数。
func extractReserved(args map[string]any) (deviceArgs map[string]any, reserved map[string]any) {
	deviceArgs = make(map[string]any, len(args))
	reserved = make(map[string]any, 4)
	for key, value := range args {
		if _, ok := reservedArgKeys[key]; ok {
			reserved[key] = value
			continue
		}
		deviceArgs[key] = value
	}
	return deviceArgs, reserved
}

// selectProtocolVersion 实现版本协商：客户端请求的版本受支持就回它，否则回最新的。
func selectProtocolVersion(requested string) string {
	requested = strings.TrimSpace(requested)
	for _, v := range SupportedProtocolVersions {
		if v == requested {
			return v
		}
	}
	return ProtocolVersionLatest
}

func jsonrpcError(id json.RawMessage, code int, message string, data any) *rpcResponse {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return &rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: message, Data: data}}
}

func jsonrpcResult(id json.RawMessage, result any) *rpcResponse {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return &rpcResponse{JSONRPC: "2.0", ID: id, Result: result}
}

// jsonrpcParams 把 params 解成对象；缺省返回空对象。
func jsonrpcParams(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 {
		return map[string]any{}, nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("params must be a JSON object: %w", err)
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}
