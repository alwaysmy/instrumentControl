package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alwaysmy/instrumentHub/internal/config"
	"github.com/alwaysmy/instrumentHub/internal/hub"
	"github.com/alwaysmy/instrumentHub/internal/model"
	"github.com/alwaysmy/instrumentHub/internal/store"
)

func testServer(t *testing.T) (*Server, string) {
	t.Helper()
	cfg := config.Config{Version: 1, Listen: "127.0.0.1:8766", Token: "secret", DataDir: t.TempDir(), Instruments: []config.InstrumentConfig{{ID: "fake-psu", Label: "Fake", Plugin: "fake-psu", Enabled: true}}}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := hub.New(context.Background(), cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return New(Config{Listen: cfg.Listen, Token: cfg.Token}, h), cfg.Token
}

func TestAuthHostAndInstruments(t *testing.T) {
	srv, token := testServer(t)
	req := httptest.NewRequest(http.MethodGet, "/v1/instruments", nil)
	req.Host = "127.0.0.1:8766"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected unauthorized, got %d", rec.Code)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "fake-psu") {
		t.Fatalf("bad instruments response: %d %s", rec.Code, rec.Body.String())
	}
	req.Host = "evil.example"
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected host forbidden, got %d", rec.Code)
	}
}

func TestSessionAndOperationFlow(t *testing.T) {
	srv, token := testServer(t)
	body := `{"token":"` + token + `"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/session", strings.NewReader(body))
	req.Host = "127.0.0.1:8766"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || len(rec.Result().Cookies()) != 1 {
		t.Fatalf("session failed: %d %s", rec.Code, rec.Body.String())
	}
	cookie := rec.Result().Cookies()[0]
	req = httptest.NewRequest(http.MethodPost, "/v1/leases", strings.NewReader(`{"instrument":"fake-psu","resource":"instrument","ttl_seconds":30}`))
	req.Host = "127.0.0.1:8766"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-InstrumentHub-Request", "1")
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("lease failed: %d %s", rec.Code, rec.Body.String())
	}
	var lease map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &lease)
	opBody := `{"arguments":{"on":true},"request_id":"r1","lease_id":"` + lease["id"].(string) + `","fencing_token":"` + lease["fencing_token"].(string) + `","confirm":true,"source":"human"}`
	req = httptest.NewRequest(http.MethodPost, "/v1/instruments/fake-psu/operations/set_output", strings.NewReader(opBody))
	req.Host = "127.0.0.1:8766"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-InstrumentHub-Request", "1")
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"output_enabled":true`) {
		t.Fatalf("operation failed: %d %s", rec.Code, rec.Body.String())
	}
}

// TestActorHeaderIsHonoured：远程中控转发时带 X-InstrumentHub-Actor，
// 本机要把"是谁透过谁来动的"记进租约归属与审计，而不是一律记成 local。
func TestActorHeaderIsHonoured(t *testing.T) {
	srv, token := testServer(t)
	body := `{"instrument":"fake-psu","resource":"instrument","ttl_seconds":30}`
	req := httptest.NewRequest(http.MethodPost, "/v1/leases", strings.NewReader(body))
	req.Host = "127.0.0.1:8766"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-InstrumentHub-Actor", "Lab-B/agent-7")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("lease failed: %d %s", rec.Code, rec.Body.String())
	}
	var lease map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &lease)
	if lease["owner"] != "Lab-B/agent-7" {
		t.Fatalf("lease owner = %v, want the forwarded actor", lease["owner"])
	}
}

// TestRemoteEndpointsRequireAuthAndJson：远程源管理是写路径，
// 必须过同一套认证 + JSON + CSRF 门，不能因为是"配置"就放松。
func TestRemoteEndpointsGuarded(t *testing.T) {
	srv, token := testServer(t)

	// 未认证
	req := httptest.NewRequest(http.MethodGet, "/v1/remotes", nil)
	req.Host = "127.0.0.1:8766"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /v1/remotes without auth = %d, want 401", rec.Code)
	}

	// 认证但非 JSON
	req = httptest.NewRequest(http.MethodPost, "/v1/remotes/discover", strings.NewReader("url=x"))
	req.Host = "127.0.0.1:8766"
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "text/plain")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("non-JSON discover = %d, want 415", rec.Code)
	}
}

// TestRemoteDiscoverAndCRUD：探测 → 接入 → 同步 → 移除 的完整 REST 闭环。
// 用一台真实的假中控（httptest）当对端，不碰任何仪器。
func TestRemoteDiscoverAndCRUD(t *testing.T) {
	// 对端：只提供探测与列表所需的最小 JSON。
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer peer-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error":"unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"ok":true,"service":"instrument-hub","node_label":"Lab-B","badge":"Lab-B"}`))
		case "/v1/instruments":
			_, _ = w.Write([]byte(`{"ok":true,"instruments":[
				{"id":"dev","label":"Dev","plugin":"test-dev","plugin_version":"1","online":true,
				 "origin":"local","badge":"Lab-B","hierarchy":["Lab-B"],
				 "operations":[{"id":"status","label":"读","risk":"read_only","resources":["instrument"]}],
				 "fields":[{"key":"voltage_v","label":"电压","type":"number"}]}]}`))
		case "/v1/instruments/dev/state":
			_, _ = w.Write([]byte(`{"ok":true,"state":{"voltage_v":{"value":1.5,"quality":"confirmed","source":"test"}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(peer.Close)

	srv, token := testServer(t)

	// 探测
	req := httptest.NewRequest(http.MethodPost, "/v1/remotes/discover",
		strings.NewReader(`{"url":"`+peer.URL+`","token":"peer-token"}`))
	req.Host = "127.0.0.1:8766"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"node_label":"Lab-B"`) {
		t.Fatalf("discover failed: %d %s", rec.Code, rec.Body.String())
	}

	// 接入
	req = httptest.NewRequest(http.MethodPost, "/v1/remotes",
		strings.NewReader(`{"id":"b","label":"Lab-B","url":"`+peer.URL+`","token":"peer-token","enabled":true}`))
	req.Host = "127.0.0.1:8766"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("upsert failed: %d %s", rec.Code, rec.Body.String())
	}

	// 列表里能看到它，且设备被挂上
	req = httptest.NewRequest(http.MethodGet, "/v1/instruments", nil)
	req.Host = "127.0.0.1:8766"
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `"b:dev"`) {
		t.Fatalf("remote instrument not mounted: %s", rec.Body.String())
	}

	// 移除
	req = httptest.NewRequest(http.MethodDelete, "/v1/remotes/b", nil)
	req.Host = "127.0.0.1:8766"
	// 前端的 api() 一律带 JSON Content-Type；写路径的守卫要求这一点。
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete failed: %d %s", rec.Code, rec.Body.String())
	}
}

// TestResumeReturnsNewestAndPages 锁住 B3 的 HTTP 契约：
//
//   - since_seq=0 → 返回**最新**的 N 条（不是最老的），最新一条的 seq 等于
//     snapshot_seq；
//   - since_seq>0 且落后超过 N 条 → replay_complete=false 并给出 next_since_seq，
//     调用方据此翻页；绝不能"只给最老的一页还声称回放完整"（那是静默丢数据）。
func TestResumeReturnsNewestAndPages(t *testing.T) {
	srv, token := testServer(t)
	h := srv.hubForTest()
	ctx := context.Background()

	// 用真实写路径造事件：每次 status 操作落一条 operation.completed。
	// 不绕过 Hub 直接写库——回放读路径要在真实数据形状上验。
	const total = 1200
	for i := 0; i < total; i++ {
		if _, err := h.Execute(ctx, hub.ExecuteRequest{
			Actor: "test", Operation: "fake-psu.status",
		}); err != nil {
			t.Fatalf("seed event %d: %v", i, err)
		}
	}

	// --- since_seq=0：要最新的 ---
	req := httptest.NewRequest(http.MethodGet, "/v1/events/resume?since_seq=0", nil)
	req.Host = "127.0.0.1:8766"
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("resume failed: %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		SnapshotSeq    int64            `json:"snapshot_seq"`
		ReplayEvents   []map[string]any `json:"replay_events"`
		ReplayComplete bool             `json:"replay_complete"`
		NextSinceSeq   *int64           `json:"next_since_seq"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.ReplayEvents) != 500 {
		t.Fatalf("replay returned %d events, want 500", len(body.ReplayEvents))
	}
	lastSeq := int64(body.ReplayEvents[len(body.ReplayEvents)-1]["seq"].(float64))
	if lastSeq != body.SnapshotSeq {
		t.Fatalf("last replayed seq = %d, want newest %d (B3: got the oldest page)", lastSeq, body.SnapshotSeq)
	}
	if !body.ReplayComplete {
		t.Error("since_seq=0 covers the whole log in one page, so replay_complete should be true here")
	}

	// --- since_seq=1 落后 1199 条：必须明说没回放完并给游标 ---
	req = httptest.NewRequest(http.MethodGet, "/v1/events/resume?since_seq=1", nil)
	req.Host = "127.0.0.1:8766"
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("resume failed: %d %s", rec.Code, rec.Body.String())
	}
	body = struct {
		SnapshotSeq    int64            `json:"snapshot_seq"`
		ReplayEvents   []map[string]any `json:"replay_events"`
		ReplayComplete bool             `json:"replay_complete"`
		NextSinceSeq   *int64           `json:"next_since_seq"`
	}{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.ReplayEvents) != 500 {
		t.Fatalf("paged replay returned %d, want 500", len(body.ReplayEvents))
	}
	if body.ReplayComplete {
		t.Fatal("replay_complete must be false when more than one page remains (silent data loss)")
	}
	if body.NextSinceSeq == nil {
		t.Fatal("paging requires next_since_seq")
	}
	wantNext := int64(body.ReplayEvents[len(body.ReplayEvents)-1]["seq"].(float64))
	if *body.NextSinceSeq != wantNext {
		t.Fatalf("next_since_seq = %d, want last returned seq %d", *body.NextSinceSeq, wantNext)
	}
}

// TestSSEFramesAreDefaultType 锁住 B5：
//
//	SSE 的 EventSource.onmessage 只在帧**没有** event 字段（默认类型 "message"）
//	时触发。旧实现写 `event: <type>`，于是浏览器把每一帧都当成未知命名事件
//	丢弃——UI 从来没收到过一条实时事件，卡片只能靠"自己调用后再读状态"更新。
//
// 判据：解析 /v1/events/stream 写出的帧，除 message 外不得有 event 字段；
// 且 id 与 data 必须在，data 里的 JSON 要带 type（类型改由载荷自述）。
func TestSSEFramesAreDefaultType(t *testing.T) {
	srv, token := testServer(t)
	ctx := context.Background()

	srvURL := httptest.NewServer(srv.Handler())
	defer srvURL.Close()

	req, err := http.NewRequest(http.MethodGet, srvURL.URL+"/v1/events/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Host 必须是配置里的监听地址：守卫用它挡 DNS rebinding，
	// httptest 的随机端口不在白名单里，会先被 403。
	req.Host = "127.0.0.1:8766"
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-InstrumentHub-Request", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d", resp.StatusCode)
	}

	// 触发一条事件（租约会产生 lease.acquired）。
	go func() {
		_, _ = srv.hubForTest().Acquire(ctx, hub.LeaseRequest{
			Actor: "sse-test", Instrument: "fake-psu", Resource: "instrument",
			Mode: model.LeaseExclusive, TTLSeconds: 30,
		})
	}()

	frames := readSSEFrames(t, resp.Body, 1, 5*time.Second)
	if len(frames) == 0 {
		t.Fatal("no SSE frame received")
	}
	for i, frame := range frames {
		if got, ok := frame["event"]; ok && got != "message" {
			t.Fatalf("frame %d carries event: %q — EventSource.onmessage will never fire (B5)", i, got)
		}
		if frame["id"] == "" {
			t.Errorf("frame %d missing id field", i)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(frame["data"]), &payload); err != nil {
			t.Fatalf("frame %d data is not JSON: %v", i, err)
		}
		if payload["type"] == "" {
			t.Errorf("frame %d payload has no type — the type must move into the JSON body", i)
		}
	}
}

// readSSEFrames 读至少 want 帧（或超时），返回每帧的字段表。
func readSSEFrames(t *testing.T, body io.Reader, want int, timeout time.Duration) []map[string]string {
	t.Helper()
	type result struct {
		frames []map[string]string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		var frames []map[string]string
		scanner := bufio.NewScanner(body)
		scanner.Buffer(make([]byte, 0, 64<<10), 8<<20)
		current := map[string]string{}
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				// 只收"真事件帧"：带 data 的才算。`retry:` 之类的控制帧
				// （以及以 ':' 开头的注释帧）会被浏览器静默忽略，测试也不该数它。
				if _, hasData := current["data"]; hasData {
					frames = append(frames, current)
					if len(frames) >= want {
						done <- result{frames: frames}
						return
					}
				}
				current = map[string]string{}
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			key, value, found := strings.Cut(line, ":")
			if !found {
				continue
			}
			current[strings.TrimSpace(key)] = strings.TrimPrefix(value, " ")
		}
		done <- result{frames: frames, err: scanner.Err()}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("read stream: %v", r.err)
		}
		return r.frames
	case <-time.After(timeout):
		t.Fatal("timed out waiting for SSE frames")
		return nil
	}
}

// TestDiscoverByRemoteIDUsesStoredToken 锁住 B9：
//
//	已保存的令牌从不回传给浏览器（这是对的）。但"编辑已有远程源"时表单里
//	的令牌是空的，再点"探测"就会 400 "url and token are required"——用户
//	被迫重新粘贴令牌才能刷新设备清单。
//
// 判据：只传 {"id": "<已存在的远程源>"} 也能探测，用的是存储的令牌。
func TestDiscoverByRemoteIDUsesStoredToken(t *testing.T) {
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer stored-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error":"unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"ok":true,"node_label":"Lab-B"}`))
		case "/v1/instruments":
			_, _ = w.Write([]byte(`{"ok":true,"instruments":[{"id":"dev","label":"Dev","plugin":"p","plugin_version":"1","online":true,"reachable":true,"origin":"local","hierarchy":["Lab-B"]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(peer.Close)

	srv, token := testServer(t)
	srv.hubForTest() // 确认可用

	// 先落一个远程源（令牌只在服务端）。
	body := `{"id":"b","label":"Lab-B","url":"` + peer.URL + `","token":"stored-token","enabled":true}`
	req := httptest.NewRequest(http.MethodPost, "/v1/remotes", strings.NewReader(body))
	req.Host = "127.0.0.1:8766"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("upsert: %d %s", rec.Code, rec.Body.String())
	}

	// 只带 id 去探测——模拟"编辑页里令牌框是空的"。
	req = httptest.NewRequest(http.MethodPost, "/v1/remotes/discover", strings.NewReader(`{"id":"b"}`))
	req.Host = "127.0.0.1:8766"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("discover by id = %d %s (B9: must reuse the stored token)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"upstream_id":"dev"`) {
		t.Fatalf("discover by id returned no instruments: %s", rec.Body.String())
	}
	// 存储的令牌绝不能被回显。
	if strings.Contains(rec.Body.String(), "stored-token") {
		t.Fatal("discover must never echo the stored token")
	}

	// 不存在的 id 要明确报错，不能静默用空令牌去试。
	req = httptest.NewRequest(http.MethodPost, "/v1/remotes/discover", strings.NewReader(`{"id":"nope"}`))
	req.Host = "127.0.0.1:8766"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatal("unknown remote id must be rejected")
	}
}

// TestDiscoverWithoutToken 是 R3 的服务端回归：
// 开放模式是默认，探测只需要 URL。旧实现要求 url+token，把最常见的情形
// （局域网里没配令牌的对端）挡在门外。
func TestDiscoverWithoutToken(t *testing.T) {
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 对端是开放模式：**不**校验 Authorization。
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"ok":true,"node_label":"Lab-B"}`))
		case "/v1/instruments":
			_, _ = w.Write([]byte(`{"ok":true,"instruments":[{"id":"dev","label":"Dev","plugin":"p","plugin_version":"1","online":true,"reachable":true,"origin":"local","hierarchy":["Lab-B"]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(peer.Close)

	srv, token := testServer(t)
	req := httptest.NewRequest(http.MethodPost, "/v1/remotes/discover",
		strings.NewReader(`{"url":"`+peer.URL+`"}`))
	req.Host = "127.0.0.1:8766"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("discover without token = %d %s (R3: open mode is the default)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"upstream_id":"dev"`) {
		t.Fatalf("discover returned no instruments: %s", rec.Body.String())
	}
}

// TestDiscoverAgainstTokenProtectedPeerExplains 锁住 R3 的错误可读性：
// 对端启用了令牌而我们没填时，错误必须明说"这个对端需要令牌"，
// 而不是丢一句裸的 401。
func TestDiscoverAgainstTokenProtectedPeerExplains(t *testing.T) {
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"ok":false,"error":"Authentication required","error_type":"unauthorized"}`))
	}))
	t.Cleanup(peer.Close)

	srv, token := testServer(t)
	req := httptest.NewRequest(http.MethodPost, "/v1/remotes/discover",
		strings.NewReader(`{"url":"`+peer.URL+`"}`))
	req.Host = "127.0.0.1:8766"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatal("discovering a token-protected peer without a token must fail")
	}
	body := rec.Body.String()
	if !strings.Contains(body, "令牌") {
		t.Fatalf("error should tell the user this peer needs a token, got: %s", body)
	}
}
