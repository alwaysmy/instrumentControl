package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alwaysmy/instrumentHub/internal/config"
	"github.com/alwaysmy/instrumentHub/internal/hub"
	"github.com/alwaysmy/instrumentHub/internal/plugin"
	"github.com/alwaysmy/instrumentHub/internal/store"
)

// 本文件是 MCP 端点的回归套件（离线，不碰任何真实仪器）。
//
// 覆盖面刻意按"坏了会出真事故"排序：协议握手与版本协商、工具面形状、
// 5 个工具各一条 happy path、写操作的三道门（租约 / confirm / human_only）、
// 幂等、错误码、通知与批量、Accept 选择、GET/DELETE 405，以及一条
// **穿过真实 server.Handler()** 的断言（证明路由真的挂上了）。

// ---------------- 测试用 hub ----------------

// humanOnlyRuntime 在 fake PSU 的能力表上加一条 human_only 操作。
type humanOnlyRuntime struct {
	*plugin.FakePSU
}

func (h humanOnlyRuntime) Manifest() plugin.Manifest {
	m := h.FakePSU.Manifest()
	m.Operations = append(m.Operations, plugin.Operation{
		ID: "reset", Label: "复位", Description: "仅人类可执行的复位",
		Risk: "danger", Confirm: true, HumanOnly: true, Resources: []string{"instrument"},
	})
	return m
}

func (h humanOnlyRuntime) Execute(ctx context.Context, op string, args map[string]any) (map[string]any, error) {
	if op == "reset" {
		return map[string]any{"reset": true}, nil
	}
	return h.FakePSU.Execute(ctx, op, args)
}

// newTestHub 构造一个只含 fake-psu 的 hub（可用注入的运行时替换）。
func newTestHub(t *testing.T, runtime plugin.Runtime) *hub.Hub {
	t.Helper()
	cfg := config.Config{
		Version: 1, Listen: "127.0.0.1:18766", DataDir: t.TempDir(),
		Instruments: []config.InstrumentConfig{{ID: "fake-psu", Label: "Fake PSU", Plugin: "fake-psu", Enabled: true}},
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	injected := map[string]plugin.Runtime{"fake-psu": runtime}
	h, err := hub.NewWithRuntimes(context.Background(), cfg, st, injected)
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func newFakeHub(t *testing.T) *hub.Hub { return newTestHub(t, plugin.NewFakePSU()) }

// callEndpoint 直接驱动 endpoint.Handler（不经 HTTP 服务器）。
func callEndpoint(t *testing.T, srv *Server, actor string, method string, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/mcp", strings.NewReader(body))
	if headers == nil {
		headers = map[string]string{"Content-Type": "application/json"}
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	req.Header.Set("X-InstrumentHub-Actor", actor)
	rec := httptest.NewRecorder()
	srv.Handler(func(r *http.Request) string {
		if v := strings.TrimSpace(r.Header.Get("X-InstrumentHub-Actor")); v != "" {
			return v
		}
		return "local"
	}).ServeHTTP(rec, req)
	return rec
}

// rpcCall 发一条 JSON-RPC 请求并解出 result。
func rpcCall(t *testing.T, srv *Server, actor, method string, params any) map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	rec := callEndpoint(t, srv, actor, http.MethodPost, string(body), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: status %d body %s", method, rec.Code, rec.Body.String())
	}
	var resp struct {
		Result map[string]any `json:"result"`
		Error  *rpcError      `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("%s: decode %v (body %s)", method, err, rec.Body.String())
	}
	if resp.Error != nil {
		t.Fatalf("%s: rpc error %+v", method, resp.Error)
	}
	return resp.Result
}

// toolCallResult 调一个工具，返回解析后的文本 payload 与 isError。
func toolCallResult(t *testing.T, srv *Server, actor, tool string, args map[string]any) (map[string]any, bool) {
	t.Helper()
	result := rpcCall(t, srv, actor, "tools/call", map[string]any{"name": tool, "arguments": args})
	content, _ := result["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("%s: unexpected content %#v", tool, result["content"])
	}
	item, _ := content[0].(map[string]any)
	text, _ := item["text"].(string)
	var payload map[string]any
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		t.Fatalf("%s: tool text is not JSON: %v (%s)", tool, err, text)
	}
	isError, _ := result["isError"].(bool)
	return payload, isError
}

// ---------------- 协议 ----------------

func TestInitializeNegotiatesVersions(t *testing.T) {
	srv := New(newFakeHub(t), "9.9.9")
	cases := []struct{ requested, want string }{
		{"2024-11-05", "2024-11-05"},
		{"2025-03-26", "2025-03-26"},
		{"2025-06-18", "2025-06-18"},
		{"1999-01-01", ProtocolVersionLatest},
		{"", ProtocolVersionLatest},
	}
	for _, tc := range cases {
		got := rpcCall(t, srv, "agent", "initialize", map[string]any{
			"protocolVersion": tc.requested, "capabilities": map[string]any{},
			"clientInfo": map[string]any{"name": "test", "version": "1"},
		})
		if got["protocolVersion"] != tc.want {
			t.Errorf("requested %q: protocolVersion = %v, want %q", tc.requested, got["protocolVersion"], tc.want)
		}
		serverInfo, _ := got["serverInfo"].(map[string]any)
		if serverInfo["name"] != "instrument-hub" || serverInfo["version"] != "9.9.9" {
			t.Errorf("serverInfo = %#v", serverInfo)
		}
		caps, _ := got["capabilities"].(map[string]any)
		if _, ok := caps["tools"]; !ok {
			t.Errorf("capabilities.tools missing: %#v", caps)
		}
		instructions, _ := got["instructions"].(string)
		if len(instructions) < 80 {
			t.Errorf("instructions too short: %q", instructions)
		}
	}
}

func TestToolsListShape(t *testing.T) {
	srv := New(newFakeHub(t), "0.2.0")
	result := rpcCall(t, srv, "agent", "tools/list", map[string]any{})
	tools, _ := result["tools"].([]any)
	if len(tools) != 5 {
		t.Fatalf("want 5 tools, got %d", len(tools))
	}
	want := map[string]bool{
		"instr_devices": false, "instr_search": false, "instr_describe": false,
		"instr_call": false, "instr_batch": false,
	}
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		name, _ := tool["name"].(string)
		if _, ok := want[name]; !ok {
			t.Errorf("unexpected tool %q", name)
			continue
		}
		want[name] = true
		if desc, _ := tool["description"].(string); strings.TrimSpace(desc) == "" {
			t.Errorf("%s: empty description", name)
		}
		schema, _ := tool["inputSchema"].(map[string]any)
		if schema["type"] != "object" {
			t.Errorf("%s: inputSchema.type = %v", name, schema["type"])
		}
		if _, ok := schema["properties"].(map[string]any); !ok {
			t.Errorf("%s: inputSchema.properties missing", name)
		}
		// 序列化后再解一次：schema 必须是合法 JSON（客户端会直接塞进 tool 定义）。
		if _, err := json.Marshal(schema); err != nil {
			t.Errorf("%s: schema not JSON-encodable: %v", name, err)
		}
	}
	for name, seen := range want {
		if !seen {
			t.Errorf("missing tool %q", name)
		}
	}
}

func TestPromptsAndResourcesListsAreEmpty(t *testing.T) {
	srv := New(newFakeHub(t), "0.2.0")
	if got := rpcCall(t, srv, "agent", "prompts/list", nil); len(got["prompts"].([]any)) != 0 {
		t.Fatalf("prompts should be empty: %#v", got)
	}
	if got := rpcCall(t, srv, "agent", "resources/list", nil); len(got["resources"].([]any)) != 0 {
		t.Fatalf("resources should be empty: %#v", got)
	}
	if got := rpcCall(t, srv, "agent", "ping", nil); len(got) != 0 {
		t.Fatalf("ping should return {}, got %#v", got)
	}
}

func TestUnknownMethodAndNotificationAndGetDelete(t *testing.T) {
	srv := New(newFakeHub(t), "0.2.0")

	// 未知方法 → -32601
	rec := callEndpoint(t, srv, "agent", http.MethodPost,
		`{"jsonrpc":"2.0","id":7,"method":"tools/unknown","params":{}}`, nil)
	var resp struct {
		ID    any       `json:"id"`
		Error *rpcError `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Error == nil || resp.Error.Code != codeMethodNotFound {
		t.Fatalf("want -32601, got %#v", resp)
	}

	// 通知 → 202 无 body
	rec = callEndpoint(t, srv, "agent", http.MethodPost,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil)
	if rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
		t.Fatalf("notification: want 202 empty, got %d %q", rec.Code, rec.Body.String())
	}

	// GET / DELETE → 405
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		rec = callEndpoint(t, srv, "agent", method, "", map[string]string{})
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s /mcp: want 405, got %d", method, rec.Code)
		}
	}

	// Content-Type 不对 → 415
	rec = callEndpoint(t, srv, "agent", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"ping"}`,
		map[string]string{"Content-Type": "text/plain"})
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain: want 415, got %d", rec.Code)
	}

	// 非法 JSON → -32700
	rec = callEndpoint(t, srv, "agent", http.MethodPost, `{not json`, nil)
	var parseResp struct {
		Error *rpcError `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &parseResp)
	if parseResp.Error == nil || parseResp.Error.Code != codeParseError {
		t.Fatalf("want parse error, got %s", rec.Body.String())
	}
}

func TestBatchArrayAndSSEAccept(t *testing.T) {
	srv := New(newFakeHub(t), "0.2.0")
	body := `[
	  {"jsonrpc":"2.0","id":1,"method":"ping"},
	  {"jsonrpc":"2.0","method":"notifications/initialized"},
	  {"jsonrpc":"2.0","id":2,"method":"tools/list"}
	]`
	rec := callEndpoint(t, srv, "agent", http.MethodPost, body, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("batch: status %d %s", rec.Code, rec.Body.String())
	}
	var responses []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &responses); err != nil {
		t.Fatalf("batch response is not an array: %v (%s)", err, rec.Body.String())
	}
	if len(responses) != 2 {
		t.Fatalf("batch: want 2 responses (notification produces none), got %d", len(responses))
	}

	// 客户端只接受 SSE → text/event-stream 帧
	rec = callEndpoint(t, srv, "agent", http.MethodPost,
		`{"jsonrpc":"2.0","id":1,"method":"ping"}`,
		map[string]string{"Content-Type": "application/json", "Accept": "text/event-stream"})
	if rec.Code != http.StatusOK {
		t.Fatalf("sse: status %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("sse: Content-Type = %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "event: message") || !strings.Contains(rec.Body.String(), "data: {") {
		t.Fatalf("sse framing missing: %q", rec.Body.String())
	}
	// Accept 同时允许 JSON 时优先 JSON
	rec = callEndpoint(t, srv, "agent", http.MethodPost,
		`{"jsonrpc":"2.0","id":1,"method":"ping"}`,
		map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"})
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("prefer json: Content-Type = %q", ct)
	}
}

// ---------------- 工具 ----------------

func TestToolDevices(t *testing.T) {
	srv := New(newFakeHub(t), "0.2.0")
	payload, isError := toolCallResult(t, srv, "agent-verify-test", "instr_devices", map[string]any{})
	if isError || payload["ok"] != true {
		t.Fatalf("instr_devices failed: %#v", payload)
	}
	if payload["actor"] != "agent-verify-test" {
		t.Fatalf("actor header missing/wrong: %#v", payload["actor"])
	}
	devices, _ := payload["devices"].([]any)
	if len(devices) != 1 {
		t.Fatalf("want 1 device, got %d", len(devices))
	}
	device, _ := devices[0].(map[string]any)
	if device["id"] != "fake-psu" || device["operation_count"].(float64) < 4 {
		t.Fatalf("device entry: %#v", device)
	}
	if payload["scanned"] != false || payload["mode"] != "cached" {
		t.Fatalf("default mode should be cached/no scan: %#v", payload)
	}

	payload, isError = toolCallResult(t, srv, "agent", "instr_devices", map[string]any{"full": true})
	if isError || payload["mode"] != "refreshed" {
		t.Fatalf("full=true should report refreshed: %#v", payload)
	}
	devices, _ = payload["devices"].([]any)
	device, _ = devices[0].(map[string]any)
	state, _ := device["state"].(map[string]any)
	if _, ok := state["voltage_v"]; !ok {
		t.Fatalf("full=true should include state: %#v", device)
	}
}

func TestToolSearchCatalogAndQuery(t *testing.T) {
	srv := New(newFakeHub(t), "0.2.0")

	payload, _ := toolCallResult(t, srv, "agent", "instr_search", map[string]any{"query": ""})
	if payload["mode"] != "catalog" {
		t.Fatalf("empty query should return catalog: %#v", payload)
	}
	groups, _ := payload["devices"].(map[string]any)
	if ids, _ := groups["fake-psu"].([]any); len(ids) == 0 {
		t.Fatalf("catalog should list fake-psu ops: %#v", groups)
	}

	payload, _ = toolCallResult(t, srv, "agent", "instr_search", map[string]any{"query": "set voltage"})
	results, _ := payload["results"].([]any)
	if len(results) == 0 {
		t.Fatalf("no results for 'set voltage': %#v", payload)
	}
	first, _ := results[0].(map[string]any)
	if first["id"] != "fake-psu.set_voltage" {
		t.Fatalf("best match = %v, want fake-psu.set_voltage", first["id"])
	}

	// limit 越界 → param_validation
	payload, isError := toolCallResult(t, srv, "agent", "instr_search", map[string]any{"query": "x", "limit": 99})
	if !isError || payload["error_type"] != "param_validation" {
		t.Fatalf("limit 99 should be rejected: %#v", payload)
	}
}

func TestToolDescribe(t *testing.T) {
	srv := New(newFakeHub(t), "0.2.0")
	payload, isError := toolCallResult(t, srv, "agent", "instr_describe", map[string]any{"ids": "fake-psu.set_voltage"})
	if isError {
		t.Fatalf("describe failed: %#v", payload)
	}
	ops, _ := payload["operations"].([]any)
	if len(ops) != 1 {
		t.Fatalf("want 1 operation, got %d", len(ops))
	}
	op, _ := ops[0].(map[string]any)
	if op["risk"] != "config" || op["id"] != "fake-psu.set_voltage" {
		t.Fatalf("operation: %#v", op)
	}
	schema, _ := op["parameter_schema"].(map[string]any)
	props, _ := schema["properties"].(map[string]any)
	voltage, _ := props["voltage_v"].(map[string]any)
	if voltage["type"] != "number" || voltage["minimum"] == nil || voltage["maximum"] == nil {
		t.Fatalf("parameter schema missing range: %#v", voltage)
	}
	if _, ok := payload["reserved_args"].([]any); !ok {
		t.Fatalf("reserved_args missing: %#v", payload)
	}

	// 仪器 id 形态 → instruments 段
	payload, _ = toolCallResult(t, srv, "agent", "instr_describe", map[string]any{"ids": "fake-psu"})
	if insts, _ := payload["instruments"].([]any); len(insts) != 1 {
		t.Fatalf("instrument describe: %#v", payload)
	}
	// 未知 id → not_found + hint（ok 仍为 true）
	payload, isError = toolCallResult(t, srv, "agent", "instr_describe", map[string]any{"ids": "nope.nope"})
	if isError || payload["not_found"] == nil || payload["hint"] == nil {
		t.Fatalf("unknown id should be reported with hint: %#v", payload)
	}
}

func TestToolCallHappyPathAndStateAfter(t *testing.T) {
	srv := New(newFakeHub(t), "0.2.0")
	payload, isError := toolCallResult(t, srv, "agent-a", "instr_call", map[string]any{
		"op": "fake-psu.status", "args": map[string]any{},
	})
	if isError || payload["ok"] != true {
		t.Fatalf("status call failed: %#v", payload)
	}
	if payload["result"] == nil {
		t.Fatalf("result missing: %#v", payload)
	}
	if payload["state_after"] == nil {
		t.Fatalf("state_after (write-then-readback) missing: %#v", payload)
	}
}

func TestToolCallWriteWithoutLeaseHasHint(t *testing.T) {
	srv := New(newFakeHub(t), "0.2.0")
	payload, isError := toolCallResult(t, srv, "agent-a", "instr_call", map[string]any{
		"op": "fake-psu.set_voltage", "args": map[string]any{"voltage_v": 5},
	})
	if !isError {
		t.Fatalf("write without lease must fail: %#v", payload)
	}
	if payload["error_type"] != "lease_required" {
		t.Fatalf("error_type = %v, want lease_required", payload["error_type"])
	}
	hint, _ := payload["hint"].(string)
	if !strings.Contains(hint, "args.lease") || !strings.Contains(hint, "agent-a") {
		t.Fatalf("hint should tell the agent exactly what to do: %q", hint)
	}
}

func TestToolCallInlineLeaseAndConfirm(t *testing.T) {
	srv := New(newFakeHub(t), "0.2.0")

	// args.lease 让 instr_call 自己取租约（写成功），再 release_after 释放
	payload, isError := toolCallResult(t, srv, "agent-writer", "instr_call", map[string]any{
		"op": "fake-psu.set_voltage",
		"args": map[string]any{
			"voltage_v": 12.5, "confirm": true,
			"lease":         map[string]any{"resource": "instrument", "mode": "exclusive", "ttl_seconds": 30},
			"release_after": true,
		},
	})
	if isError || payload["ok"] != true {
		t.Fatalf("inline lease write failed: %#v", payload)
	}
	if payload["lease_used"] == nil {
		t.Fatalf("lease_used missing: %#v", payload)
	}
	if payload["state_after"] == nil {
		t.Fatalf("state_after missing: %#v", payload)
	}

	// 输出操作声明 confirm：没给 confirm 必须被拒且 hint 指向 confirm=true
	payload, isError = toolCallResult(t, srv, "agent-writer", "instr_call", map[string]any{
		"op": "fake-psu.set_output",
		"args": map[string]any{
			"on": true, "lease": map[string]any{"resource": "instrument", "ttl_seconds": 30},
		},
	})
	if !isError || payload["error_type"] != "confirm_required" {
		t.Fatalf("confirm gate: %#v", payload)
	}
	if hint, _ := payload["hint"].(string); !strings.Contains(hint, "confirm=true") {
		t.Fatalf("confirm hint: %q", hint)
	}

	// 带上 confirm=true 后应成功
	payload, isError = toolCallResult(t, srv, "agent-writer", "instr_call", map[string]any{
		"op": "fake-psu.set_output",
		"args": map[string]any{
			"on": true, "confirm": true,
			"lease": map[string]any{"resource": "instrument", "ttl_seconds": 30}, "release_after": true,
		},
	})
	if isError || payload["ok"] != true {
		t.Fatalf("confirm=true should succeed: %#v", payload)
	}
}

func TestToolCallHumanOnlyRefused(t *testing.T) {
	h := newTestHub(t, humanOnlyRuntime{plugin.NewFakePSU()})
	srv := New(h, "0.2.0")
	payload, isError := toolCallResult(t, srv, "agent-x", "instr_call", map[string]any{
		"op": "fake-psu.reset",
		"args": map[string]any{
			"confirm": true,
			"lease":   map[string]any{"resource": "instrument", "ttl_seconds": 30}, "release_after": true,
		},
	})
	if !isError || payload["error_type"] != "human_only" {
		t.Fatalf("human_only must be refused even with confirm: %#v", payload)
	}
	if hint, _ := payload["hint"].(string); !strings.Contains(hint, "human") {
		t.Fatalf("human_only hint: %q", hint)
	}
}

func TestToolCallRequestIDIdempotency(t *testing.T) {
	h := newFakeHub(t)
	srv := New(h, "0.2.0")
	args := map[string]any{
		"op": "fake-psu.set_current_limit",
		"args": map[string]any{
			"current_limit_a": 0.4, "request_id": "fixed-req-1",
			"lease": map[string]any{"resource": "instrument", "ttl_seconds": 60},
		},
	}
	first, isError := toolCallResult(t, srv, "agent-idem", "instr_call", args)
	if isError {
		t.Fatalf("first call failed: %#v", first)
	}
	// 同一 request_id + 同参数 → 命中幂等缓存（返回同一 seq），不再下发设备
	second, isError := toolCallResult(t, srv, "agent-idem", "instr_call", args)
	if isError {
		t.Fatalf("second call failed: %#v", second)
	}
	if first["seq"] != second["seq"] {
		t.Fatalf("idempotent replay should return the same seq: %v vs %v", first["seq"], second["seq"])
	}
	// 同 request_id + 不同参数 → conflict
	conflictArgs := map[string]any{
		"op": "fake-psu.set_current_limit",
		"args": map[string]any{
			"current_limit_a": 0.5, "request_id": "fixed-req-1",
			"lease": map[string]any{"resource": "instrument", "ttl_seconds": 60},
		},
	}
	payload, isError := toolCallResult(t, srv, "agent-idem", "instr_call", conflictArgs)
	if !isError || payload["error_type"] != "request_id_conflict" {
		t.Fatalf("request_id conflict: %#v", payload)
	}
}

func TestToolCallValidationBeforeDevice(t *testing.T) {
	srv := New(newFakeHub(t), "0.2.0")
	payload, isError := toolCallResult(t, srv, "agent", "instr_call", map[string]any{
		"op": "fake-psu.set_voltage", "args": map[string]any{"voltage_v": 99},
	})
	if !isError || payload["error_type"] != "param_validation" {
		t.Fatalf("out-of-range value must be rejected locally: %#v", payload)
	}
	payload, isError = toolCallResult(t, srv, "agent", "instr_call", map[string]any{
		"op": "fake-psu.set_voltage", "args": map[string]any{"bogus": 1},
	})
	if !isError || payload["error_type"] != "param_validation" {
		t.Fatalf("unknown argument must be rejected: %#v", payload)
	}
	payload, isError = toolCallResult(t, srv, "agent", "instr_call", map[string]any{"op": "nope.nope"})
	if !isError || payload["error_type"] != "unknown_operation" {
		t.Fatalf("unknown op: %#v", payload)
	}
}

func TestToolBatchHappyPathAndCapture(t *testing.T) {
	srv := New(newFakeHub(t), "0.2.0")
	plan := map[string]any{
		"plan_version": 1, "on_error": "stop", "max_leaf_steps": 20, "max_nesting_depth": 1,
		"steps": []any{
			map[string]any{"op": "fake-psu.status", "capture": map[string]any{"var": "v", "source": "result", "pointer": "/voltage_v"}},
			map[string]any{"foreach": map[string]any{"var": "i", "values": []any{1, 2, 3}}, "steps": []any{
				map[string]any{"op": "fake-psu.status"},
			}},
		},
	}
	payload, isError := toolCallResult(t, srv, "agent-b", "instr_batch", map[string]any{"plan": plan})
	if isError || payload["ok"] != true {
		t.Fatalf("batch failed: %#v", payload)
	}
	if payload["leaf_count"].(float64) != 4 {
		t.Fatalf("leaf_count = %v, want 4", payload["leaf_count"])
	}
	captures, _ := payload["capture_log"].([]any)
	if len(captures) != 1 {
		t.Fatalf("capture_log: %#v", captures)
	}
	cap, _ := captures[0].(map[string]any)
	if cap["var"] != "v" {
		t.Fatalf("capture var: %#v", cap)
	}
	if note, _ := payload["note"].(string); !strings.Contains(note, "sequentially") {
		t.Fatalf("batch must state it runs sequentially: %q", note)
	}
}

func TestToolBatchPreflightRejects(t *testing.T) {
	srv := New(newFakeHub(t), "0.2.0")
	cases := []struct {
		name string
		plan map[string]any
		code string
	}{
		{"undefined var", map[string]any{
			"plan_version": 1, "on_error": "stop", "max_leaf_steps": 10, "max_nesting_depth": 1,
			"steps": []any{map[string]any{"op": "fake-psu.set_voltage",
				"args": map[string]any{"voltage_v": map[string]any{"$var": "missing"}}}},
		}, "undefined_variable"},
		{"unknown op", map[string]any{
			"plan_version": 1, "on_error": "stop", "max_leaf_steps": 10, "max_nesting_depth": 0,
			"steps": []any{map[string]any{"op": "fake-psu.nope"}},
		}, "unknown_operation"},
		{"too many leaves", map[string]any{
			"plan_version": 1, "on_error": "stop", "max_leaf_steps": 2, "max_nesting_depth": 1,
			"steps": []any{map[string]any{"foreach": map[string]any{"var": "i", "values": []any{1, 2, 3}}, "steps": []any{
				map[string]any{"op": "fake-psu.status"},
			}}},
		}, "too_many_leaf_steps"},
		{"capture escape", map[string]any{
			"plan_version": 1, "on_error": "stop", "max_leaf_steps": 10, "max_nesting_depth": 1,
			"steps": []any{
				map[string]any{"foreach": map[string]any{"var": "i", "values": []any{1}}, "steps": []any{
					map[string]any{"op": "fake-psu.status", "capture": map[string]any{"var": "c", "source": "result"}},
				}},
				// 外层引用 foreach 内捕获的变量：必须被静态拒绝（逃逸是结构性禁止的）。
				map[string]any{"op": "fake-psu.set_voltage",
					"args": map[string]any{"voltage_v": map[string]any{"$var": "c"}}},
			},
		}, "undefined_variable"},
	}
	for _, tc := range cases {
		payload, isError := toolCallResult(t, srv, "agent", "instr_batch", map[string]any{"plan": tc.plan})
		if !isError || payload["error_type"] != "plan_validation" {
			t.Errorf("%s: want plan_validation, got %#v", tc.name, payload)
			continue
		}
		issues, _ := payload["issues"].([]any)
		found := false
		for _, raw := range issues {
			if issue, _ := raw.(map[string]any); issue["code"] == tc.code {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: want issue code %q, got %#v", tc.name, tc.code, issues)
		}
	}
}

func TestToolBatchPartialResultsOnFailure(t *testing.T) {
	srv := New(newFakeHub(t), "0.2.0")
	plan := map[string]any{
		"plan_version": 1, "on_error": "stop", "max_leaf_steps": 10, "max_nesting_depth": 0,
		"steps": []any{
			map[string]any{"op": "fake-psu.status"},
			map[string]any{"op": "fake-psu.set_voltage", "args": map[string]any{"voltage_v": 3}}, // 无租约 → 失败
			map[string]any{"op": "fake-psu.status"},
		},
	}
	payload, isError := toolCallResult(t, srv, "agent", "instr_batch", map[string]any{"plan": plan})
	if !isError || payload["status"] != "stopped_on_error" {
		t.Fatalf("batch should stop on error: %#v", payload)
	}
	leaves, _ := payload["leaf_results"].([]any)
	if len(leaves) != 2 {
		t.Fatalf("partial results should include both the success and the failure, got %d", len(leaves))
	}
	first, _ := leaves[0].(map[string]any)
	if first["ok"] != true {
		t.Fatalf("first leaf should have succeeded: %#v", first)
	}
	if payload["failed_step"] == nil {
		t.Fatalf("failed_step missing: %#v", payload)
	}
}

func TestToolBatchRejectsInlineLease(t *testing.T) {
	srv := New(newFakeHub(t), "0.2.0")
	plan := map[string]any{
		"plan_version": 1, "on_error": "stop", "max_leaf_steps": 10, "max_nesting_depth": 0,
		"steps": []any{map[string]any{"op": "fake-psu.set_voltage", "args": map[string]any{
			"voltage_v": 3, "lease": map[string]any{"resource": "instrument"},
		}}},
	}
	payload, _ := toolCallResult(t, srv, "agent", "instr_batch", map[string]any{"plan": plan})
	leaves, _ := payload["leaf_results"].([]any)
	if len(leaves) != 1 {
		t.Fatalf("leaf_results: %#v", payload)
	}
	leaf, _ := leaves[0].(map[string]any)
	if leaf["error_type"] != "lease_not_allowed_in_batch" {
		t.Fatalf("inline lease in batch should be refused: %#v", leaf)
	}
}

// ---------------- 身份 ----------------

func TestActorHeaderFlowsIntoLeaseOwnership(t *testing.T) {
	h := newFakeHub(t)
	srv := New(h, "0.2.0")
	payload, isError := toolCallResult(t, srv, "agent-opencode-abcd", "instr_call", map[string]any{
		"op": "fake-psu.set_voltage",
		"args": map[string]any{
			"voltage_v": 1.5, "confirm": true,
			"lease": map[string]any{"resource": "instrument", "ttl_seconds": 30},
		},
	})
	if isError {
		t.Fatalf("call failed: %#v", payload)
	}
	if payload["actor"] != "agent-opencode-abcd" {
		t.Fatalf("actor = %v", payload["actor"])
	}
	leaseUsed, _ := payload["lease_used"].(map[string]any)
	if leaseUsed["owner"] != "agent-opencode-abcd" {
		t.Fatalf("lease owner = %v, want the MCP actor", leaseUsed["owner"])
	}
	// 租约确实在 hub 里，且归属于该 actor
	leases := h.Leases()
	found := false
	for _, lease := range leases {
		if lease.ID == leaseUsed["id"] && lease.Owner == "agent-opencode-abcd" {
			found = true
		}
	}
	if !found {
		t.Fatalf("lease not registered under the MCP actor: %#v", leases)
	}
}

func TestFallbackActorWhenNothingIdentifies(t *testing.T) {
	srv := New(newFakeHub(t), "0.2.0")
	req := httptest.NewRequest(http.MethodPost, "/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"instr_devices","arguments":{}}}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	// 模拟 server.actorOf 的行为：无头 → "local"
	srv.Handler(func(r *http.Request) string {
		if v := strings.TrimSpace(r.Header.Get("X-InstrumentHub-Actor")); v != "" {
			return v
		}
		return "local"
	}).ServeHTTP(rec, req)
	payload, isError := decodeToolText(t, rec)
	if isError {
		t.Fatalf("instr_devices failed: %#v", payload)
	}
	if payload["actor"] != "local" {
		t.Fatalf("unidentified caller should still get an actor header, got %v", payload["actor"])
	}
}

// decodeToolText 从一条 JSON-RPC 响应里取出 tools/call 的文本并解析成 payload。
func decodeToolText(t *testing.T, rec *httptest.ResponseRecorder) (map[string]any, bool) {
	t.Helper()
	var resp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode rpc response: %v (%s)", err, rec.Body.String())
	}
	if len(resp.Result.Content) != 1 {
		t.Fatalf("unexpected content: %s", rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(resp.Result.Content[0].Text), &payload); err != nil {
		t.Fatalf("tool text is not JSON: %v (%s)", err, resp.Result.Content[0].Text)
	}
	return payload, resp.Result.IsError
}

// ---------------- 穿过真实 server.Handler() 的路由 ----------------
//
// 这条断言必须在 internal/server 包里做（mcp 不能 import server，否则成环）。
// 见 internal/server/mcp_route_test.go 的 TestMCPRouteRegisteredThroughServerHandler。
