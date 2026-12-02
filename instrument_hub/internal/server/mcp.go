package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/alwaysmy/instrumentHub/internal/mcp"
)

// 本文件是 MCP 端点在 HTTP 层的**唯一**落点（路由 + 自述信息），
// 协议与工具实现全在 internal/mcp。
//
// 为什么要单独一个文件：server.go 由另一位协作者维护，本端点只允许在那里加
// **一行** registerMCPRoutes(mux)；其余都收在这里，减少合并冲突面。
//
// 认证：不在这里加任何门。/mcp 走 server.mux() → server.guard()，因此它自动
// 遵守"配了令牌就要求令牌、开放模式就开放"的既有规则——再写一套判断就会与
// /v1/* 产生两条不一致的规则（历史上最难查的那类缺陷）。

// mcpPath 是 MCP 端点的路径。
const mcpPath = "/mcp"

// mcpVersion 是对外播报的版本（与 /health 的 version 保持一致）。
const mcpVersion = "0.2.0"

// registerMCPRoutes 注册 /mcp，并把 mcp 自述段挂到 /v1/harness 与 /v1/remote。
//
// 两件事必须一起做：harness 一直把客户端指向 <base>/mcp，如果端点没注册，
// "建议的配置"就是一条 404。注册与自述放在同一个函数里，避免出现
// "自述说 enabled 但路由没挂"（或反之）的半完成状态。
func (s *Server) registerMCPRoutes(mux *http.ServeMux) {
	endpoint := mcp.New(s.hub, mcpVersion)
	// 身份解析：有 X-InstrumentHub-Actor 时用 server.actorOf（与 REST 同一套归一规则），
	// 否则交给 mcp.DeriveActor 从 harness 会话头推导（推导不出来时是 "agent"，
	// 并在返回体里标 actor_source=default）。**绝不**编造一个会话。
	handler := endpoint.Handler(func(r *http.Request) string {
		if strings.TrimSpace(r.Header.Get("X-InstrumentHub-Actor")) != "" {
			return s.actorOf(r)
		}
		return mcp.DeriveActor(r)
	})
	mux.Handle(mcpPath, handler)
	mux.Handle(mcpPath+"/", handler)

	// /v1/harness 与 /v1/remote 的 GET 路径：在原 handler 的输出上**注入** mcp 段。
	//
	// 为什么用包装而不是重写一份：harnessList 归另一位协作者维护，重写一份会把
	// 它的逻辑复制到这里，日后那边加字段/改探测时 GET 路径会静默落后。包装的
	// 语义是"原样输出 + 多一个键"，任何上游改动自动继承。
	// 方法限定的模式比通用模式更具体，Go 1.22+ 的 mux 优先匹配它（已实测：
	// 通用 "/v1/harness" 与 "GET /v1/harness" 可共存，GET 走后者、其余走前者）。
	mux.HandleFunc("GET /v1/harness", injectMCPDescription(s.harnessList))
	mux.HandleFunc("GET /v1/remote", injectMCPDescription(s.remoteSelfDescription))
}

// mcpSelfDescription 是写进 /v1/harness 与 /v1/remote 的 mcp 段。
func mcpSelfDescription() map[string]any {
	return map[string]any{
		"enabled":  true,
		"path":     mcpPath,
		"protocol": mcp.ProtocolVersions(),
		"tools":    mcp.ToolNames(),
	}
}

// remoteSelfDescription 是 /v1/remote 的原始自述（与 server.go 里的匿名 handler 同义）。
//
// 之所以在这里重述一份而不是复用那个匿名函数：mux 注册是"后者覆盖前者"，
// 注册顺序不受本文件控制；把 /v1/remote 的 GET 明确交给本文件的函数，语义才确定。
// 注意：内容必须与 server.go 里那条保持一致（同一个 mode/node_label 契约）。
func (s *Server) remoteSelfDescription(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "peer", "node_label": s.nodeLabel})
}

// injectMCPDescription 包装一个 handler，在它的 JSON 响应体里注入 "mcp" 键。
//
// 约束：只在**成功的 JSON 对象**响应上注入。非 200、非 JSON、或顶层不是对象时
// 原样透传（绝不改写别人的错误体）。这也意味着注入失败不会让接口坏掉——
// 前端拿不到 mcp 段时会显示"未知"，而不是整个设置页崩掉。
func injectMCPDescription(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		capture := &captureWriter{header: make(http.Header)}
		next(capture, r)
		body := capture.body.Bytes()
		if capture.status == http.StatusOK {
			if injected, ok := withMCPKey(body, mcpSelfDescription()); ok {
				body = injected
			}
		}
		for key, values := range capture.header {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		status := capture.status
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}
}

// withMCPKey 把 extra 里的键合并进一个顶层 JSON 对象。
//
// 返回 (新体, true) 表示成功；顶层不是对象或解析失败时返回 (nil, false)。
func withMCPKey(body []byte, extra map[string]any) ([]byte, bool) {
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		return nil, false
	}
	obj["mcp"] = extra
	merged, err := json.Marshal(obj)
	if err != nil {
		return nil, false
	}
	return merged, true
}

// captureWriter 是一个只缓冲不发送的 ResponseWriter（用于包装既有 handler）。
//
// 刻意不复用 httptest：它是测试专用包，生产代码引用它会把测试依赖带进二进制。
type captureWriter struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func (c *captureWriter) Header() http.Header { return c.header }

func (c *captureWriter) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}

func (c *captureWriter) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	return c.body.Write(p)
}

// Flush 满足 http.Flusher：被包装的 handler 若尝试流式输出，这里静默接受
// （/v1/harness 与 /v1/remote 都是短响应，不存在真正的流）。
func (c *captureWriter) Flush() {}
