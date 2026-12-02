package server

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/alwaysmy/instrumentHub/internal/config"
	"github.com/alwaysmy/instrumentHub/internal/harness"
	"github.com/alwaysmy/instrumentHub/internal/hub"
	"github.com/alwaysmy/instrumentHub/internal/model"
	"github.com/alwaysmy/instrumentHub/internal/store"
)

//go:embed web/*
var webFiles embed.FS

type Server struct {
	http *http.Server
	hub  *hub.Hub
	cfg  Config
	// nodeLabel 是本机在中控联邦里的名字，用于把 X-InstrumentHub-Actor 解析成
	// "<node>/<actor>" 之外的形态，也用于 /health 让对端知道自己连的是谁。
	nodeLabel string
}

type Config struct {
	Listen string
	Token  string
	// AllowedHosts 允许额外的 Host 名（局域网用主机名访问时填）。
	// IP 字面量已默认放行，这里只用于 "astation.local" 这类域名。
	AllowedHosts []string
	// NodeLabel 是本机名字（默认"本地"），对外播报给远程中控。
	NodeLabel string
}

// New 构造服务。V2 起只有一种形态：对等中控——自己管本地仪器，也可以挂远程源。
func New(cfg Config, h *hub.Hub) *Server {
	s := &Server{hub: h, cfg: cfg, nodeLabel: cfg.NodeLabel}
	if s.nodeLabel == "" {
		s.nodeLabel = "本地"
	}
	s.http = &http.Server{
		Handler:           s.guard(s.mux()),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return s
}

func (s *Server) mux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.health)
	mux.HandleFunc("/v1/session", s.session)
	mux.HandleFunc("/v1/instruments", s.instruments)
	mux.HandleFunc("/v1/instruments/", s.instrument)
	mux.HandleFunc("/v1/leases", s.leases)
	mux.HandleFunc("/v1/leases/", s.lease)
	mux.HandleFunc("/v1/events/resume", s.resume)
	mux.HandleFunc("/v1/events/stream", s.stream)
	mux.HandleFunc("/v1/knowledge/search", s.knowledge)
	mux.HandleFunc("/v1/ui/cards", s.uiCards)
	mux.HandleFunc("/v1/poll", s.poll)
	mux.HandleFunc("/v1/remotes", s.remotes)
	mux.HandleFunc("/v1/remotes/discover", s.remoteDiscover)
	mux.HandleFunc("/v1/remotes/", s.remote)
	mux.HandleFunc("/v1/harness", s.harnessList)
	mux.HandleFunc("/v1/harness/apply", s.harnessApply)
	mux.HandleFunc("/v1/harness/rollback", s.harnessRollback)
	// 示波器屏幕（VNC→MJPEG / 单帧 JPEG），实现在 vnc.go。
	s.registerScreenRoutes(mux)
	// MCP 端点（Streamable HTTP）与 /v1/harness|/v1/remote 的 mcp 自述段，实现在 mcp.go。
	s.registerMCPRoutes(mux)
	// /v1/remote 保留为自述信息（前端据此判断"我连的是哪台中控"）。
	// V2 起没有"客户端模式"了，mode 恒为 peer，remote 列表见 /v1/remotes。
	mux.HandleFunc("/v1/remote", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "peer", "node_label": s.nodeLabel})
	})
	mux.Handle("/ui/", http.StripPrefix("/ui/", http.FileServer(http.FS(webFS()))))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "/ui/", http.StatusFound)
	})
	return mux
}

func (s *Server) ListenAndServe() error {
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return err
	}
	return s.http.Serve(ln)
}

func (s *Server) Serve(ln net.Listener) error { return s.http.Serve(ln) }

func (s *Server) Handler() http.Handler { return s.http.Handler }

func (s *Server) Shutdown(ctx context.Context) error { return s.http.Shutdown(ctx) }

func webFS() fs.FS {
	sub, err := fs.Sub(webFiles, "web")
	if err != nil {
		panic(err)
	}
	return sub
}

func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.hostAllowed(r.Host) {
			writeError(w, http.StatusForbidden, "host_forbidden", "Host is not allowed")
			return
		}
		if r.URL.Path == "/health" || strings.HasPrefix(r.URL.Path, "/ui/") || r.URL.Path == "/" ||
			r.URL.Path == "/v1/session" || r.URL.Path == "/v1/remote" {
			next.ServeHTTP(w, r)
			return
		}
		if !s.authenticated(r) {
			writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				writeError(w, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
				return
			}
			// Origin / CSRF 头这两道门只在**启用了令牌**时才有意义：它们防的是
			// "别站页面借浏览器里的会话 cookie 打本机"。开放模式没有 cookie 也没有
			// 会话，浏览器本身就会挡住跨站读响应（我们不发 CORS 头），再拦 Origin
			// 只会误伤局域网/反代的正常调用。
			if s.cfg.Token != "" {
				if origin := r.Header.Get("Origin"); origin != "" && !s.originAllowed(origin) {
					writeError(w, http.StatusForbidden, "origin_forbidden", "Origin is not allowed")
					return
				}
				if _, err := r.Cookie("instrumenthub_session"); err == nil && r.Header.Get("X-InstrumentHub-Request") != "1" {
					writeError(w, http.StatusForbidden, "csrf_required", "X-InstrumentHub-Request: 1 is required")
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// hostAllowed 防的是 DNS rebinding：恶意网页把自己的域名解析到 127.0.0.1，
// 用浏览器去读本机服务。判据是"Host 头是不是我们认可的形态"。
//
// 允许：
//   - 配置里的 listen 原样（含 0.0.0.0:8766 这种）；
//   - localhost / 127.0.0.1 / [::1] 同端口；
//   - **任意 IP 字面量**同端口——别的机器用 http://192.168.31.35:8766 访问时
//     Host 就是 IP。IP 字面量不可能是 rebinding 用的域名，放行不降低防护；
//   - 显式配置的 allowed_hosts（主控给局域网/虚拟局域网用时可写主机名）。
func (s *Server) hostAllowed(host string) bool {
	// 开放模式（未配置令牌）放行任意 Host。
	//
	// 这道检查存在的唯一理由是 DNS rebinding：恶意网页把域名解析到本机端口，
	// 借浏览器读**需要授权**的接口。没有令牌就没有可保护的对象——接口本来就
	// 对局域网开放（这是需求），拦住 Host 只会让"用主机名访问"莫名 403。
	if s.cfg.Token == "" {
		return true
	}
	if host == s.cfg.Listen {
		return true
	}
	hostName, port, err := net.SplitHostPort(host)
	if err != nil {
		return false
	}
	_, wantPort, err := net.SplitHostPort(s.cfg.Listen)
	if err != nil {
		return false
	}
	if port != wantPort {
		return false
	}
	if hostName == "localhost" {
		return true
	}
	// IP 字面量放行（含 IPv6 的 [::1]）
	if ip := net.ParseIP(hostName); ip != nil {
		return true
	}
	for _, allowed := range s.cfg.AllowedHosts {
		if strings.EqualFold(allowed, hostName) {
			return true
		}
	}
	return false
}

func (s *Server) originAllowed(origin string) bool {
	// 开放模式接受任意 Origin（同 hostAllowed 的理由）。
	if s.cfg.Token == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return s.hostAllowed(u.Host)
}

func (s *Server) authenticated(r *http.Request) bool {
	// 开放模式：空令牌 = 不要求任何认证头。
	if s.cfg.Token == "" {
		return true
	}
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		return subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(auth, "Bearer ")), []byte(s.cfg.Token)) == 1
	}
	cookie, err := r.Cookie("instrumenthub_session")
	return err == nil && subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(s.cfg.Token)) == 1
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	// node_label / badge 让对端探测时就知道连的是哪台中控（用于默认徽标与层级）。
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "service": "instrument-hub", "version": "0.2.0", "boot_id": s.hub.BootID(),
		"node_label": s.nodeLabel, "badge": s.nodeLabel,
	})
}

// actorOf 解析调用者身份（归属，不是认证）。
//
// X-InstrumentHub-Actor 由远程中控转发时带上（形如 "Lab-B/local"），让本机
// 的审计与租约归属能看出"这是谁透过谁来动的"。没有该头时按本机 local 处理。
//
// 形态归一全部交给 sanitizeActor（identity.go），与浏览器 identity.js 的
// validate() 同一套规则——转发来的 "Lab-B/张三" 才能与本地设置的名字
// 拆成同样的 (node, who)。它仍是审计字段，不是授权依据。
func (s *Server) actorOf(r *http.Request) string {
	return sanitizeActor(r.Header.Get("X-InstrumentHub-Actor"))
}

func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	// 开放模式：不校验、不发 cookie，直接告诉前端"无需登录"。前端据此跳过
	// 登录界面直接加载数据（正常流程里根本不该出现令牌这种东西）。
	if s.cfg.Token == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "open"})
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if subtle.ConstantTimeCompare([]byte(body.Token), []byte(s.cfg.Token)) != 1 {
		writeError(w, http.StatusUnauthorized, "unauthorized", "Invalid token")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: "instrumenthub_session", Value: s.cfg.Token, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
		MaxAge: 12 * 60 * 60,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "token"})
}

// uiCards 是卡片布局的唯一真源：GET 取当前布局，POST 整表保存。
//
// 前端只传一维顺序 + 每台设备的尺寸，不传二维坐标——窗口缩放/混排时才不会错乱。
func (s *Server) uiCards(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cards, err := s.hub.UICards(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cards": cards})
	case http.MethodPost:
		var body struct {
			Cards []struct {
				Instrument    string `json:"instrument"`
				PreferredSize string `json:"preferred_size"`
				SortOrder     int    `json:"sort_order"`
				Hidden        bool   `json:"hidden"`
			} `json:"cards"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		cards := make([]store.UICard, 0, len(body.Cards))
		for _, c := range body.Cards {
			cards = append(cards, store.UICard{
				Instrument: c.Instrument, PreferredSize: c.PreferredSize,
				SortOrder: c.SortOrder, Hidden: c.Hidden,
			})
		}
		if err := s.hub.SaveUICards(r.Context(), cards); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_layout", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET or POST required")
	}
}

// poll 是轮询配置入口：GET 看当前配置，POST 开关/调间隔。
//
// 轮询的准入门槛在插件侧（PollSpec.Allowed / RequiresApproval / MinMS），
// 宿主只做转发与错误透传——有副作用的查询必须由插件自己拒绝。
func (s *Server) poll(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "targets": s.hub.PollTargets()})
	case http.MethodPost:
		var body struct {
			Instrument string `json:"instrument"`
			Enabled    *bool  `json:"enabled"`
			IntervalMS int    `json:"interval_ms"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		if body.Instrument == "" || body.Enabled == nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "instrument and enabled are required")
			return
		}
		target, err := s.hub.ConfigurePoll(body.Instrument, *body.Enabled, body.IntervalMS)
		if err != nil {
			writeError(w, http.StatusBadRequest, "poll_rejected", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "target": target})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET or POST required")
	}
}

func (s *Server) instruments(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "instruments": s.hub.Instruments()})
}

func (s *Server) instrument(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 3 {
		writeError(w, http.StatusNotFound, "not_found", "Instrument not found")
		return
	}
	id := parts[2]
	if len(parts) == 4 && parts[3] == "state" {
		state, ok := s.hub.State(id)
		if !ok {
			writeError(w, http.StatusNotFound, "unknown_instrument", "Instrument not found")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "instrument": id, "state": state})
		return
	}
	// POST /v1/instruments/{id}/meta：改展示名与来源徽标（本地与远程都可）。
	if len(parts) == 4 && parts[3] == "meta" {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
			return
		}
		var body struct {
			Label string `json:"label"`
			Badge string `json:"badge"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		inst, err := s.hub.UpdateInstrumentMeta(r.Context(), id, body.Label, body.Badge)
		if err != nil {
			writeError(w, http.StatusBadRequest, "meta_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "instrument": inst})
		return
	}
	if len(parts) == 5 && parts[3] == "operations" && r.Method == http.MethodPost {
		op := parts[4]
		var body struct {
			Arguments    map[string]any `json:"arguments"`
			RequestID    string         `json:"request_id"`
			LeaseID      string         `json:"lease_id"`
			FencingToken string         `json:"fencing_token"`
			Confirm      bool           `json:"confirm"`
			Source       string         `json:"source"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		result, err := s.hub.Execute(r.Context(), hub.ExecuteRequest{
			Actor: s.actorOf(r), Operation: id + "." + op, Arguments: body.Arguments,
			RequestID: body.RequestID, LeaseID: body.LeaseID, FencingToken: body.FencingToken,
			Confirm: body.Confirm, Source: body.Source,
		})
		if err != nil {
			writeError(w, http.StatusConflict, "operation_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, result)
		return
	}
	for _, inst := range s.hub.Instruments() {
		if inst["id"] == id {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "instrument": inst})
			return
		}
	}
	writeError(w, http.StatusNotFound, "unknown_instrument", "Instrument not found")
}

func (s *Server) leases(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "leases": s.hub.Leases()})
	case http.MethodPost:
		var req hub.LeaseRequest
		if err := decodeJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		req.Actor = s.actorOf(r)
		lease, err := s.hub.Acquire(r.Context(), req)
		if err != nil {
			writeError(w, http.StatusConflict, "lease_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, lease)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET or POST required")
	}
}

func (s *Server) lease(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 4 {
		writeError(w, http.StatusNotFound, "not_found", "Lease not found")
		return
	}
	id := parts[2]
	switch parts[3] {
	case "release":
		var body struct {
			Reason string `json:"reason"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		if err := s.hub.Release(r.Context(), s.actorOf(r), id, body.Reason); err != nil {
			writeError(w, http.StatusConflict, "release_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case "heartbeat":
		lease, err := s.hub.Heartbeat(s.actorOf(r), id)
		if err != nil {
			writeError(w, http.StatusConflict, "heartbeat_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, lease)
	default:
		writeError(w, http.StatusNotFound, "not_found", "Lease action not found")
	}
}

// resumeLimit 是单次回放的条数上限。与 store 内部的 500 保持一致。
const resumeLimit = 500

// resume 是事件回放入口，语义分两段（B3）：
//
//   - `since_seq=0`（首次连接/冷启动）：返回**最新**的 N 条，而不是最老的 N 条。
//     事件表超过 N 条时，从最老开始回放意味着客户端永远停在开天辟地那一段，
//     最近的事件一条都拿不到。
//   - `since_seq>0`（带游标续读）：返回该游标之后**最早**的 N 条（顺序消费），
//     并在还有更多时置 `replay_complete=false` 且给出 `next_since_seq`。
//     旧实现无条件 `replay_complete=true`，落后超过 N 条的 agent 会被骗——
//     它以为已追上，实际丢了中间一大段。
//
// `snapshot_seq` 始终是**当前**最大 seq，`full_resync_required` 留给
// "游标比库里最老的还旧"这类真缺口（保留字段，当前不主动置 true）。
func (s *Server) resume(w http.ResponseWriter, r *http.Request) {
	seq := int64(0)
	if raw := r.URL.Query().Get("since_seq"); raw != "" {
		if _, err := fmt.Sscan(raw, &seq); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_seq", "since_seq must be an integer")
			return
		}
	}
	latest, err := s.hub.LatestSeq(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}

	var events []model.Event
	replayComplete := true
	var nextSince *int64
	if seq <= 0 {
		// 首次回放：给最新的窗口。它天然覆盖到 latest，所以这一页就是完整的。
		events, err = s.hub.LatestEvents(r.Context(), resumeLimit)
	} else {
		// 多取一条用来判断"还有没有下一页"，不靠比较 seq 与 latest 猜
		// ——中间可能有被 retention 剪掉的空洞，那样猜会误判。
		events, err = s.hub.EventsSince(r.Context(), seq, resumeLimit+1)
		if len(events) > resumeLimit {
			events = events[:resumeLimit]
			replayComplete = false
		}
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if !replayComplete && len(events) > 0 {
		cursor := events[len(events)-1].Seq
		nextSince = &cursor
	}

	state := make(map[string]any)
	for _, inst := range s.hub.Instruments() {
		id, _ := inst["id"].(string)
		if id == "" {
			continue
		}
		if fields, ok := s.hub.State(id); ok {
			state[id] = fields
		}
	}
	body := map[string]any{
		"ok": true, "boot_id": s.hub.BootID(), "snapshot_seq": latest,
		"snapshot": state, "replay_events": events, "replay_complete": replayComplete,
		"full_resync_required": false,
	}
	if nextSince != nil {
		body["next_since_seq"] = *nextSince
	}
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "stream_unsupported", "Streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	ch, cancel := s.hub.Subscribe()
	defer cancel()
	w.WriteHeader(http.StatusOK)
	// retry 让浏览器的自动重连别用默认 3s——事件流断了多半是服务重启，
	// 1s 重连能更快恢复实时性。
	fmt.Fprint(w, "retry: 1000\n\n")
	flusher.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case event, ok := <-ch:
			if !ok {
				return
			}
			data, _ := json.Marshal(event)
			// **不要写 `event:` 行**（B5）。
			//
			// 按 SSE 规范，只有**没有** event 字段的帧才是默认类型 "message"，
			// 而 EventSource.onmessage 也只对 message 触发。旧实现给每帧标了
			// `event: <type>`，浏览器把它们当成未知的命名事件整帧丢弃——
			// UI 从来没收到过一条实时事件（卡片只靠"自己调用后再读状态"更新）。
			//
			// 类型信息已经在 data 的 JSON 里（`type` 字段），消费方监听
			// message 后按 `.type` 分发即可。id 保留，供断线重连时定位游标。
			fmt.Fprintf(w, "id: %d\ndata: %s\n\n", event.Seq, data)
			flusher.Flush()
		}
	}
}

func (s *Server) knowledge(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "items": []any{}, "note": "knowledge index is not populated yet"})
}

func decodeJSON(r *http.Request, out any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	return dec.Decode(out)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, errorType, message string) {
	writeJSON(w, status, map[string]any{"ok": false, "error_type": errorType, "error": message})
}

// MCPURL 是本服务对 agent 客户端暴露的 MCP 地址。
//
// 用 127.0.0.1 而不是 listen 里的地址：客户端在别的机器上时用户会自己改，
// 但默认值必须是本机可达的那个。
func (s *Server) mcpURL() string {
	_, port, err := net.SplitHostPort(s.cfg.Listen)
	if err != nil {
		port = "8765"
	}
	return "http://127.0.0.1:" + port + "/mcp"
}

// harnessList 探测本机客户端及其配置状态（只读）。
func (s *Server) harnessList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required")
		return
	}
	found, err := harness.Detect(s.mcpURL())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "server_name": harness.ServerName, "mcp_url": s.mcpURL(), "harnesses": found,
	})
}

// harnessApply 生成变更计划；dry_run=true 时只返回 diff 不落盘。
//
// 这是"自动修改本机 harness 配置文件"的落点。纪律：默认 dry-run，
// 写入前一定备份，且只合并我们那一条 mcp 条目。
func (s *Server) harnessApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	var body struct {
		ConfigPath string `json:"config_path"`
		DryRun     *bool  `json:"dry_run"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	dryRun := true
	if body.DryRun != nil {
		dryRun = *body.DryRun
	}
	found, err := harness.Detect(s.mcpURL())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	var target *harness.Detected
	for i := range found {
		if strings.EqualFold(found[i].ConfigPath, body.ConfigPath) {
			target = &found[i]
			break
		}
	}
	if target == nil {
		writeError(w, http.StatusNotFound, "unknown_harness", "config_path is not one of the detected harness configs")
		return
	}
	entry := harness.ServerEntry{Type: "remote", URL: s.mcpURL(), Enabled: true}
	plan, err := harness.BuildPlan(*target, entry)
	if err != nil {
		writeError(w, http.StatusBadRequest, "plan_failed", err.Error())
		return
	}
	if !dryRun {
		plan, err = harness.Apply(plan)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "apply_failed", err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dry_run": dryRun, "plan": plan})
}

// harnessRollback 从备份恢复客户端配置。
func (s *Server) harnessRollback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	var body struct {
		ConfigPath string `json:"config_path"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if body.ConfigPath == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "config_path is required")
		return
	}
	backup := body.ConfigPath + ".bak-instrumenthub"
	if err := harness.Rollback(backup, body.ConfigPath); err != nil {
		writeError(w, http.StatusBadRequest, "rollback_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "restored_from": backup})
}

/* ---------------- 远程中控源管理（V2 对等联邦） ---------------- */

// remotes 是远程源列表入口：GET 看状态，POST 新增/更新并热加载。
func (s *Server) remotes(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "node_label": s.nodeLabel, "remotes": s.hub.RemotesStatus(r.Context()),
		})
	case http.MethodPost:
		var body struct {
			ID    string `json:"id"`
			Label string `json:"label"`
			Badge string `json:"badge"`
			URL   string `json:"url"`
			// 指针：nil = 没提交（沿用已保存的令牌）；"" = 显式清空（R3）。
			// 开放模式是默认，所以"清空令牌"是正常操作，必须能表达。
			Token    *string `json:"token"`
			Enabled  *bool   `json:"enabled"`
			Insecure bool    `json:"insecure"`
			// 指针：nil（没提交）与 []（显式清空 = 导入全部）语义不同，
			// 用普通切片会把两者都当成"空"，UI 就永远清不掉勾选清单。
			Instruments *[]config.RemoteInstrumentPick `json:"instruments"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		enabled := true
		if body.Enabled != nil {
			enabled = *body.Enabled
		}
		var picks []config.RemoteInstrumentPick
		if body.Instruments != nil {
			picks = *body.Instruments
			if picks == nil {
				// 显式提交 `[]` 时反序列化会给出空但非 nil 的切片；这里保证
				// "显式清空"不会被误当成"没提交"。
				picks = []config.RemoteInstrumentPick{}
			}
		}
		rc := config.RemoteHubConfig{
			ID: body.ID, Label: body.Label, Badge: body.Badge, URL: body.URL,
			Enabled: enabled, Insecure: body.Insecure, Instruments: picks,
		}
		if body.Token == nil {
			rc.KeepToken = true
		} else {
			rc.Token = *body.Token
		}
		status, err := s.hub.UpsertRemote(r.Context(), rc)
		if err != nil {
			writeError(w, http.StatusBadRequest, "remote_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "remote": status})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET or POST required")
	}
}

// remoteDiscover 探测一个远程中控：返回它当前的全部设备（含来源层级），
// 供配置界面做勾选。**不落盘、不接入**——探测是纯读动作。
func (s *Server) remoteDiscover(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	var body struct {
		// ID 指向一个**已保存**的远程源：用它存储的令牌探测（B9）。
		// 编辑页里令牌框是空的（令牌从不回传浏览器），没有这条路径就得让用户
		// 重新粘贴一次令牌才能刷新设备清单。
		ID       string `json:"id"`
		URL      string `json:"url"`
		Token    string `json:"token"`
		Insecure bool   `json:"insecure"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if body.ID != "" {
		stored, ok := s.hub.RemoteConfig(body.ID)
		if !ok {
			writeError(w, http.StatusNotFound, "unknown_remote", "no remote with id "+body.ID)
			return
		}
		// 令牌/地址以存储为准；只允许 URL 覆盖（用户可能想先改地址再探测）。
		if strings.TrimSpace(body.URL) != "" {
			stored.URL = body.URL
		}
		if body.Token != "" {
			stored.Token = body.Token
		}
		body.URL = stored.URL
		body.Token = stored.Token
		body.Insecure = stored.Insecure
	}
	// 只要求 URL：令牌是可选的（R3，开放模式是默认）。对端若启用了令牌
	// 校验，探测会收到 401，下面的错误信息会明确说明"这个对端需要令牌"。
	if body.URL == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "url is required (or id of a saved remote)")
		return
	}
	discovery, err := hub.DiscoverRemote(r.Context(), body.URL, body.Token, body.Insecure)
	if err != nil {
		writeError(w, http.StatusBadRequest, "discover_failed", err.Error())
		return
	}
	if !discovery.OK {
		// 探测不到不是"成功但空列表"：前端的 api() 只在 ok=false 时抛错，
		// 把真实原因放进 error 里，用户才能看到"令牌不对"还是"对端没开"。
		msg := discovery.Error
		if body.Token == "" && isUnauthorizedMessage(msg) {
			msg = "这个对端启用了访问令牌校验，请在令牌框里填入它的令牌（" + msg + "）"
		}
		writeError(w, http.StatusBadGateway, "peer_unreachable", msg)
		return
	}
	// 扁平返回（而不是嵌套 discovery）：前端直接读 data.instruments / data.url。
	// 嵌套会让 UI 侧多一层解包，且与 /v1/remotes 的形态不一致。
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "url": discovery.URL, "node_label": discovery.NodeLabel,
		"badge": discovery.Badge, "version": discovery.Version, "boot_id": discovery.BootID,
		"instruments": discovery.Instruments,
	})
}

// isUnauthorizedMessage 判断对端的失败信息是不是"需要令牌"。
//
// 开放模式是默认，所以"探测失败"最常见的原因不是令牌而是对端没起；
// 只有真的是 401 才提示填令牌，免得把人往错误方向引。
func isUnauthorizedMessage(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "401") || strings.Contains(m, "unauthorized") ||
		strings.Contains(m, "authentication required")
}

// remote 是单个远程源的入口：DELETE 移除、POST /sync 重新探测。
func (s *Server) remote(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 3 {
		writeError(w, http.StatusNotFound, "not_found", "Remote not found")
		return
	}
	id := parts[2]
	if len(parts) == 4 && parts[3] == "sync" {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
			return
		}
		status, err := s.hub.SyncRemote(r.Context(), id)
		if err != nil {
			writeError(w, http.StatusBadRequest, "sync_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "remote": status})
		return
	}
	if len(parts) != 3 {
		writeError(w, http.StatusNotFound, "not_found", "Remote action not found")
		return
	}
	switch r.Method {
	case http.MethodDelete:
		if err := s.hub.DeleteRemote(r.Context(), id); err != nil {
			writeError(w, http.StatusBadRequest, "delete_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "DELETE required")
	}
}
