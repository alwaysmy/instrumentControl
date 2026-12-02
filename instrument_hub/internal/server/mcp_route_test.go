package server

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
	"github.com/alwaysmy/instrumentHub/internal/store"
)

// 本文件是 MCP 端点在**真实 server.Handler()** 上的路由断言。
//
// 为什么放在 server 包：internal/mcp 不能 import internal/server（会成环），
// 而"路由真的挂上了"只有穿过 mux + guard 才能证明——单测 endpoint.Handler
// 只证明协议层对，证明不了 server.mux() 里那行注册没被合并冲突吃掉。

func newMCPServer(t *testing.T, token string) *Server {
	t.Helper()
	cfg := config.Config{
		Version: 1, Listen: "127.0.0.1:18766", Token: token, DataDir: t.TempDir(),
		Instruments: []config.InstrumentConfig{{ID: "fake-psu", Label: "Fake", Plugin: "fake-psu", Enabled: true}},
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := hub.New(context.Background(), cfg, st)
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return New(Config{Listen: cfg.Listen, Token: cfg.Token}, h)
}

func doMCP(t *testing.T, srv *Server, method, path, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Host = "127.0.0.1:18766"
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestMCPRouteRegisteredThroughServerHandler(t *testing.T) {
	const token = "mcp-secret"
	srv := newMCPServer(t, token)

	// 1) 认证门：/mcp 与 /v1/* 用同一套规则（这里没有令牌 → 401）。
	if rec := doMCP(t, srv, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /mcp: want 401, got %d %s", rec.Code, rec.Body.String())
	}

	// 2) initialize 必须真的回 serverInfo（证明路由 + 协议层都通）。
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	rec := doMCP(t, srv, http.MethodPost, "/mcp", body, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("initialize: status %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode initialize: %v", err)
	}
	info, _ := resp.Result["serverInfo"].(map[string]any)
	if info["name"] != "instrument-hub" {
		t.Fatalf("serverInfo: %#v", resp.Result)
	}
	if resp.Result["protocolVersion"] != "2025-03-26" {
		t.Fatalf("protocolVersion: %#v", resp.Result["protocolVersion"])
	}

	// 3) tools/list 必须列出 5 个工具（证明工具表在真实服务实例里可用）。
	rec = doMCP(t, srv, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, token)
	var listResp struct {
		Result struct {
			Tools []map[string]any `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	if len(listResp.Result.Tools) != 5 {
		t.Fatalf("want 5 tools, got %d", len(listResp.Result.Tools))
	}

	// 4) GET / DELETE → 405（路由存在，方法不支持）。
	if rec := doMCP(t, srv, http.MethodGet, "/mcp", "", token); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp: want 405, got %d", rec.Code)
	}
	// DELETE 带 JSON Content-Type 才能穿过 hub 全局的"非 GET 必须 application/json"门
	// （那是 server.guard 的既有规则，不是 MCP 自己加的；不带 Content-Type 时更早返回 415，
	// 同样是拒绝，见 docs/mcp.md 的"状态码"一节）。
	rec = doMCP(t, srv, http.MethodDelete, "/mcp", "{}", token)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE /mcp: want 405, got %d %s", rec.Code, rec.Body.String())
	}

	// 5) /v1/harness 的 mcp 段必须与"端点存在"一致。
	rec = doMCP(t, srv, http.MethodGet, "/v1/harness", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/harness: %d %s", rec.Code, rec.Body.String())
	}
	var harnessBody map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &harnessBody); err != nil {
		t.Fatalf("decode harness: %v", err)
	}
	section, _ := harnessBody["mcp"].(map[string]any)
	if section["enabled"] != true || section["path"] != "/mcp" {
		t.Fatalf("harness mcp section: %#v", harnessBody["mcp"])
	}
	protocols, _ := section["protocol"].([]any)
	if len(protocols) != 3 {
		t.Fatalf("harness mcp.protocol: %#v", section["protocol"])
	}
	if url, _ := harnessBody["mcp_url"].(string); !strings.HasSuffix(url, "/mcp") {
		t.Fatalf("mcp_url: %v", harnessBody["mcp_url"])
	}
	// 自述里播报的工具名必须与 tools/list 一致（防两边漂移）
	tools, _ := section["tools"].([]any)
	if len(tools) != len(listResp.Result.Tools) {
		t.Fatalf("harness tools %d != tools/list %d", len(tools), len(listResp.Result.Tools))
	}

	// 6) /v1/remote 也带 mcp 段，且 mode 仍是 peer。
	rec = doMCP(t, srv, http.MethodGet, "/v1/remote", "", token)
	var remoteBody map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &remoteBody); err != nil {
		t.Fatalf("decode /v1/remote: %v", err)
	}
	if remoteBody["mode"] != "peer" {
		t.Fatalf("/v1/remote mode: %#v", remoteBody["mode"])
	}
	if mcp, _ := remoteBody["mcp"].(map[string]any); mcp["enabled"] != true {
		t.Fatalf("/v1/remote mcp: %s", rec.Body.String())
	}

	// 7) harness 的非 GET 方法仍走原 handler（方法限定模式不吞掉它们）。
	if rec := doMCP(t, srv, http.MethodPost, "/v1/harness", `{}`, token); rec.Code == http.StatusOK {
		t.Fatalf("POST /v1/harness should not be served by the GET-only route: %d %s", rec.Code, rec.Body.String())
	}
}

// TestMCPRouteOpenModeNeedsNoToken：开放模式（无令牌）下 /mcp 与 /v1/* 一样直通。
func TestMCPRouteOpenModeNeedsNoToken(t *testing.T) {
	srv := newMCPServer(t, "")
	rec := doMCP(t, srv, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"instr_devices","arguments":{}}}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("open mode /mcp: want 200, got %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "fake-psu") {
		t.Fatalf("instr_devices should list fake-psu: %s", rec.Body.String())
	}
	// 未识别调用方：actor 回落到 "agent"，且 actor_source=default（不编造会话）。
	// 注意：payload 在 tools/call 的 content[0].text 里（是 JSON 字符串，引号被转义）。
	payload := mcpToolPayload(t, rec)
	if payload["actor"] != "agent" || payload["actor_source"] != "default" {
		t.Fatalf("unidentified caller: want agent/default, got %v/%v", payload["actor"], payload["actor_source"])
	}

	// 带上 X-InstrumentHub-Actor 时，身份必须逐字进返回体（agent F 的 UI 与 MCP 共用一个头）。
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"instr_devices","arguments":{}}}`))
	req.Host = "127.0.0.1:18766"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-InstrumentHub-Actor", "operator-alice")
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req)
	payload = mcpToolPayload(t, rec2)
	if payload["actor"] != "operator-alice" || payload["actor_source"] != "header" {
		t.Fatalf("explicit actor: got %v/%v", payload["actor"], payload["actor_source"])
	}

	// 会话头（无 X-InstrumentHub-Actor）→ 推导出稳定 actor（不编造）。
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"instr_devices","arguments":{}}}`))
	req.Host = "127.0.0.1:18766"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-opencode-session-id", "sess-1234567890abcdef")
	rec3 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec3, req)
	payload = mcpToolPayload(t, rec3)
	if actor, _ := payload["actor"].(string); !strings.HasPrefix(actor, "agent-opencode-") || payload["actor_source"] != "derived" {
		t.Fatalf("session-derived actor: got %v/%v", payload["actor"], payload["actor_source"])
	}
}

// mcpToolPayload 从一条 tools/call 的 JSON-RPC 响应里取出工具返回体。
func mcpToolPayload(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var resp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Result.Content) != 1 {
		t.Fatalf("unexpected content: %s", rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(resp.Result.Content[0].Text), &payload); err != nil {
		t.Fatalf("tool text is not JSON: %v (%s)", err, resp.Result.Content[0].Text)
	}
	return payload
}

// TestInjectMCPDescriptionIsNonDestructive：包装器只在"200 + 顶层 JSON 对象"上注入，
// 其它情况必须原样透传——否则一个内部错误体会被悄悄改成另一种形状。
func TestInjectMCPDescriptionIsNonDestructive(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		wantStatus int
		wantMCP    bool
		wantBody   string
	}{
		{"ok json object gets mcp", 200, `{"ok":true,"x":1}`, 200, true, ""},
		{"500 passes through untouched", 500, `{"ok":false,"error_type":"boom"}`, 500, false, `{"ok":false,"error_type":"boom"}`},
		{"non-object json passes through", 200, `[1,2,3]`, 200, false, `[1,2,3]`},
		{"non-json passes through", 200, `not json`, 200, false, `not json`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inner := func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}
			req := httptest.NewRequest(http.MethodGet, "/x", nil)
			rec := httptest.NewRecorder()
			injectMCPDescription(inner)(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if tc.wantBody != "" && strings.TrimSpace(rec.Body.String()) != tc.wantBody {
				t.Fatalf("body = %q, want passthrough %q", rec.Body.String(), tc.wantBody)
			}
			var obj map[string]any
			parsed := json.Unmarshal(rec.Body.Bytes(), &obj) == nil
			_, hasMCP := obj["mcp"]
			if tc.wantMCP {
				if !parsed || !hasMCP {
					t.Fatalf("want mcp injected, got %s", rec.Body.String())
				}
				if obj["x"] != float64(1) {
					t.Fatalf("original keys must be preserved: %s", rec.Body.String())
				}
			} else if hasMCP {
				t.Fatalf("mcp must NOT be injected here: %s", rec.Body.String())
			}
		})
	}
}
