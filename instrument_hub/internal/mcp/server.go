package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// 本文件是 Streamable HTTP 传输层（MCP 2025-03-26 / 2025-06-18 的**无状态**形态）。
//
// 为什么无状态：不签发 Mcp-Session-Id，因此任何进程、任何请求都能直连，不需要
// 客户端先 initialize 再记住会话；进程重启也不会让客户端拿到"会话已失效"。
// Python 服务的客户端（mcp_instruments/client.py）走的就是这条路径。
//
// 行为约定：
//   - POST：body 是 JSON-RPC 单条消息或数组。请求 → 单个响应/数组响应（application/json，
//     客户端只接受 SSE 时用 text/event-stream）；只有通知/响应 → 202 无 body。
//   - GET：405（不提供服务端主动推送流）。
//   - DELETE：405（无会话可删）。
//
// 认证：本层**不做**任何认证。hub 的 server.guard 已经在 /v1/* 上按配置执行令牌校验，
// /mcp 走同一个 mux 与同一个 guard，因此"配了令牌就要求令牌、开放模式就开放"
// 自动成立——这里再加一层只会制造两条不一致的规则。

// maxBodyBytes 是单次请求体上限。批量 plan 可能不小，但仍要有界（1<<20 与
// server.decodeJSON 的既有上限一致）。
const maxBodyBytes = 4 << 20

// Handler 返回 /mcp 的 http.Handler。
//
// resolveActor 由调用方注入（server.actorOf），这样身份解析规则与 REST 完全一致，
// 不会出现"REST 记 Lab-B/agent-7、MCP 记 local"这种对不上号的情况。
func (s *Server) Handler(resolveActor func(*http.Request) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			s.handlePost(w, r, resolveActor)
		case http.MethodGet, http.MethodHead:
			// 无状态模式不提供服务端主动流。按 MCP 规范这是合法响应。
			w.Header().Set("Allow", "POST")
			writeMCPError(w, http.StatusMethodNotAllowed, "method_not_allowed",
				"GET is not supported: this server is stateless (no server-initiated SSE stream)")
		case http.MethodDelete:
			w.Header().Set("Allow", "POST")
			writeMCPError(w, http.StatusMethodNotAllowed, "method_not_allowed",
				"DELETE is not supported: this server is stateless (no Mcp-Session-Id)")
		default:
			w.Header().Set("Allow", "POST")
			writeMCPError(w, http.StatusMethodNotAllowed, "method_not_allowed", r.Method+" is not supported")
		}
	})
}

func (s *Server) handlePost(w http.ResponseWriter, r *http.Request, resolveActor func(*http.Request) string) {
	// Content-Type 必须是 JSON。按 MCP 规范客户端必须发 application/json；
	// 放行 text/plain 只会让"发错格式"的客户端在后续步骤里更困惑。
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(strings.ToLower(strings.TrimSpace(ct)), "application/json") {
		writeMCPError(w, http.StatusUnsupportedMediaType, "json_required",
			"Content-Type must be application/json")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		writeMCPError(w, http.StatusBadRequest, "read_failed", err.Error())
		return
	}
	if len(body) > maxBodyBytes {
		writeMCPError(w, http.StatusRequestEntityTooLarge, "body_too_large",
			"request body exceeds the 4 MiB limit")
		return
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		writeMCPError(w, http.StatusBadRequest, "empty_body", "request body is empty")
		return
	}
	actor := resolveActor(r)
	// actor 只取一次：一个请求内的所有消息都属于同一个调用方。

	var responses []*rpcResponse
	if strings.HasPrefix(trimmed, "[") {
		var batch []rpcMessage
		if err := json.Unmarshal([]byte(trimmed), &batch); err != nil {
			s.writeResponses(w, r, true, []*rpcResponse{
				jsonrpcError(nil, codeParseError, "parse error: "+err.Error(), nil),
			})
			return
		}
		if len(batch) == 0 {
			s.writeResponses(w, r, true, []*rpcResponse{
				jsonrpcError(nil, codeInvalidRequest, "empty batch array", nil),
			})
			return
		}
		for _, msg := range batch {
			if resp := s.handleMessage(r.Context(), actor, msg); resp != nil {
				responses = append(responses, resp)
			}
		}
		s.writeResponses(w, r, true, responses)
		return
	}

	var msg rpcMessage
	if err := json.Unmarshal([]byte(trimmed), &msg); err != nil {
		s.writeResponses(w, r, false, []*rpcResponse{
			jsonrpcError(nil, codeParseError, "parse error: "+err.Error(), nil),
		})
		return
	}
	if resp := s.handleMessage(r.Context(), actor, msg); resp != nil {
		responses = append(responses, resp)
	}
	s.writeResponses(w, r, false, responses)
}

// writeResponses 按客户端 Accept 选编码。
//
// 规范要求：客户端必须同时接受 application/json 与 text/event-stream；**优先 JSON**
// （少一层帧解析，也便于 curl 调试）。只有客户端明确不接受 JSON 时才用 SSE。
// batch 是入站形态：数组入站一律回数组（即便内部只处理了一条），单条入站回单条。
func (s *Server) writeResponses(w http.ResponseWriter, r *http.Request, batch bool, responses []*rpcResponse) {
	// 通知/响应型消息不产生 JSON-RPC 响应：按规范回 202 且无 body。
	if len(responses) == 0 {
		w.Header().Set("MCP-Protocol-Version", ProtocolVersionLatest)
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if batch || len(responses) != 1 {
		payload := make([]any, 0, len(responses))
		for _, resp := range responses {
			payload = append(payload, resp)
		}
		s.writePayload(w, r, payload)
		return
	}
	s.writePayload(w, r, responses[0])
}

func (s *Server) writePayload(w http.ResponseWriter, r *http.Request, payload any) {
	w.Header().Set("MCP-Protocol-Version", ProtocolVersionLatest)
	accept := strings.ToLower(r.Header.Get("Accept"))
	preferJSON := accept == "" || strings.Contains(accept, "application/json") || strings.Contains(accept, "*/*")
	if preferJSON {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		enc := json.NewEncoder(w)
		_ = enc.Encode(payload)
		return
	}
	// 客户端只接受 SSE：发一个 message 事件后立即结束流（无状态服务不保持连接）。
	flusher, ok := w.(http.Flusher)
	if !ok {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(payload)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	data, err := json.Marshal(payload)
	if err != nil {
		data = []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"marshal failed"}}`)
	}
	_, _ = w.Write([]byte("event: message\ndata: "))
	_, _ = w.Write(data)
	_, _ = w.Write([]byte("\n\n"))
	flusher.Flush()
}

// handleMessage 处理一条入站消息，返回响应（通知返回 nil）。
func (s *Server) handleMessage(ctx context.Context, actor string, msg rpcMessage) *rpcResponse {
	// 客户端发回来的响应（有 result/error 无 method）：无状态服务没有未决请求，
	// 直接忽略（不报错，否则批量里夹带的响应会让整批失败）。
	if msg.Method == "" {
		if len(msg.ID) == 0 && msg.Result == nil && msg.Error == nil {
			return jsonrpcError(msg.ID, codeInvalidRequest, "message has neither method nor result", nil)
		}
		return nil
	}
	if msg.isNotification() {
		// notifications/initialized、notifications/cancelled 等：不需要回应。
		return nil
	}
	params, err := jsonrpcParams(msg.Params)
	if err != nil {
		return jsonrpcError(msg.ID, codeInvalidParams, err.Error(), nil)
	}
	switch msg.Method {
	case "initialize":
		return jsonrpcResult(msg.ID, s.initializeResult(params))
	case "ping":
		return jsonrpcResult(msg.ID, map[string]any{})
	case "tools/list":
		return jsonrpcResult(msg.ID, map[string]any{"tools": toolDefinitions()})
	case "tools/call":
		return s.handleToolsCall(ctx, actor, msg.ID, params)
	case "prompts/list":
		// 客户端会探测这些能力；返回空表而不是 -32601，避免它把服务判成不可用。
		return jsonrpcResult(msg.ID, map[string]any{"prompts": []any{}})
	case "resources/list":
		return jsonrpcResult(msg.ID, map[string]any{"resources": []any{}})
	case "resources/templates/list":
		return jsonrpcResult(msg.ID, map[string]any{"resourceTemplates": []any{}})
	}
	return jsonrpcError(msg.ID, codeMethodNotFound, "method not found: "+msg.Method, nil)
}

func (s *Server) initializeResult(params map[string]any) map[string]any {
	requested, _ := params["protocolVersion"].(string)
	return map[string]any{
		"protocolVersion": selectProtocolVersion(requested),
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]any{"name": "instrument-hub", "version": s.version},
		"instructions":    instructions,
	}
}

func (s *Server) handleToolsCall(ctx context.Context, actor string, id json.RawMessage, params map[string]any) *rpcResponse {
	name, _ := params["name"].(string)
	if name == "" {
		return jsonrpcError(id, codeInvalidParams, "tools/call requires a tool name", nil)
	}
	args, err := jsonrpcParams(rawOrEmpty(params["arguments"]))
	if err != nil {
		return jsonrpcError(id, codeInvalidParams, "arguments must be a JSON object", nil)
	}
	text, isError := s.callTool(ctx, actor, name, args)
	return jsonrpcResult(id, map[string]any{
		"content": []any{map[string]any{"type": "text", "text": text}},
		"isError": isError,
	})
}

// rawOrEmpty 把 any 转回 RawMessage（params 已被解成 map）。
func rawOrEmpty(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	data, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return data
}

func writeMCPError(w http.ResponseWriter, status int, errorType, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok": false, "error_type": errorType, "error": message,
	})
}
