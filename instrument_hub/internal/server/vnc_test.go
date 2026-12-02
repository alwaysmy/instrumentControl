package server

import (
	"context"
	"image/jpeg"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alwaysmy/instrumentHub/internal/config"
	"github.com/alwaysmy/instrumentHub/internal/hub"
	"github.com/alwaysmy/instrumentHub/internal/rfb/rfbtest"
	"github.com/alwaysmy/instrumentHub/internal/store"
)

// screenTestServer 构造一个**开放模式**（无令牌）的 hub + server，
// 并挂一台 transport 指向假 RFB 服务器的"示波器"。
//
// 用 fake-psu 插件是为了让 hub 能起来（屏幕端点只看配置里的 transport，
// 不经过插件），这样测试不需要 VISA/真实仪器。
func screenTestServer(t *testing.T, transport map[string]any) (*Server, *hub.Hub) {
	t.Helper()
	// rfbtest 是裸 RFB 假服务器；生产默认走 WebSocket（真机约束），测试里显式切回 raw。
	t.Setenv("INSTRUMENT_HUB_VNC_TRANSPORT", "raw")
	cfg := config.Config{
		Version: 1, Listen: "127.0.0.1:8766", DataDir: t.TempDir(),
		Instruments: []config.InstrumentConfig{{
			ID: "scope", Label: "Scope", Plugin: "fake-psu", Enabled: true, Transport: transport,
		}},
	}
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
	return New(Config{Listen: cfg.Listen}, h), h
}

func screenTransportFor(t *testing.T, fs *rfbtest.Server) map[string]any {
	t.Helper()
	host, port, err := net.SplitHostPort(fs.Addr())
	if err != nil {
		t.Fatalf("split addr: %v", err)
	}
	return map[string]any{
		"kind":     "visa",
		"resource": "TCPIP0::" + host + "::" + port + "::SOCKET",
	}
}

func TestScreenRoutesRegistered(t *testing.T) {
	srv, _ := screenTestServer(t, map[string]any{"kind": "visa", "resource": "USB0::0x1234::0x5678::SN::INSTR"})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/instruments/scope/screen/frame", nil)
	req.Host = "127.0.0.1:8766"
	srv.Handler().ServeHTTP(rec, req)
	// USB 资源没有可拨的 IP：路由必须命中并给出 409，而不是 404。
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "no_screen_target") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestScreenFrameUnknownInstrument(t *testing.T) {
	srv, _ := screenTestServer(t, map[string]any{"kind": "visa", "resource": "USB0::0::0::0::INSTR"})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/instruments/nope/screen/frame", nil)
	req.Host = "127.0.0.1:8766"
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestScreenFrameJPEG(t *testing.T) {
	fs, err := rfbtest.New(100, 60, rfbtest.ModeRaw)
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	srv, _ := screenTestServer(t, screenTransportFor(t, fs))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/instruments/scope/screen/frame", nil)
	req.Host = "127.0.0.1:8766"
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("content-type = %q", ct)
	}
	img, err := jpeg.Decode(rec.Body)
	if err != nil {
		t.Fatalf("jpeg decode: %v", err)
	}
	if img.Bounds().Dx() != 100 || img.Bounds().Dy() != 60 {
		t.Fatalf("image size = %v", img.Bounds())
	}
	if got := rec.Header().Get("X-Screen-Width"); got != "100" {
		t.Fatalf("X-Screen-Width = %q", got)
	}
}

// TestScreenStreamMJPEGAndUpstreamClose 是核心行为：
//  1. 响应是 multipart/x-mixed-replace；
//  2. 第一段是能解码的 JPEG，尺寸等于假服务器的画面；
//  3. 客户端断开后，上游 VNC 连接真的被关闭（rfbtest 记录到 closed）。
func TestScreenStreamMJPEGAndUpstreamClose(t *testing.T) {
	fs, err := rfbtest.New(80, 48, rfbtest.ModeHextile)
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	srv, _ := screenTestServer(t, screenTransportFor(t, fs))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/v1/instruments/scope/screen/stream?fps=30")
	if err != nil {
		t.Fatalf("get stream: %v", err)
	}
	contentType := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(contentType, "multipart/x-mixed-replace") {
		resp.Body.Close()
		t.Fatalf("content-type = %q", contentType)
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "multipart/x-mixed-replace" || params["boundary"] == "" {
		resp.Body.Close()
		t.Fatalf("bad content type %q: %v", contentType, err)
	}
	reader := multipart.NewReader(resp.Body, params["boundary"])
	part, err := reader.NextPart()
	if err != nil {
		resp.Body.Close()
		t.Fatalf("next part: %v", err)
	}
	if ct := part.Header.Get("Content-Type"); ct != "image/jpeg" {
		resp.Body.Close()
		t.Fatalf("part content-type = %q", ct)
	}
	data, err := io.ReadAll(io.LimitReader(part, 4<<20))
	if err != nil {
		resp.Body.Close()
		t.Fatalf("read part: %v", err)
	}
	img, err := jpeg.Decode(strings.NewReader(string(data)))
	if err != nil {
		resp.Body.Close()
		t.Fatalf("jpeg decode: %v", err)
	}
	if img.Bounds().Dx() != 80 || img.Bounds().Dy() != 48 {
		resp.Body.Close()
		t.Fatalf("image size = %v", img.Bounds())
	}
	// 客户端断开：模拟浏览器关掉 <img>（暂停）。
	resp.Body.Close()
	deadline := time.Now().Add(3 * time.Second)
	for fs.ClosedClients() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("upstream VNC connection was not closed after the viewer disconnected")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestScreenStreamRejectsUnknownAndNoTarget(t *testing.T) {
	srv, _ := screenTestServer(t, map[string]any{"kind": "visa", "resource": "USB0::0x1234::0x5678::SN::INSTR"})
	for _, path := range []string{"/v1/instruments/scope/screen/stream", "/v1/instruments/nope/screen/stream"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "127.0.0.1:8766"
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusConflict && rec.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d body=%s", path, rec.Code, rec.Body.String())
		}
	}
}

// TestScreenSecondViewerKicksFirst：同一仪器只保留一个观看者。
// 第二个流建立后，第一个流必须被服务端主动断开。
func TestScreenSecondViewerKicksFirst(t *testing.T) {
	fs, err := rfbtest.New(32, 24, rfbtest.ModeRaw)
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	srv, _ := screenTestServer(t, screenTransportFor(t, fs))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	first, err := http.Get(ts.URL + "/v1/instruments/scope/screen/stream?fps=30")
	if err != nil {
		t.Fatalf("first viewer: %v", err)
	}
	defer first.Body.Close()
	// 读到第一段，确保流已经建立。
	_, params, err := mime.ParseMediaType(first.Header.Get("Content-Type"))
	if err != nil {
		t.Fatalf("parse content type: %v", err)
	}
	if _, err := multipart.NewReader(first.Body, params["boundary"]).NextPart(); err != nil {
		t.Fatalf("first part: %v", err)
	}

	second, err := http.Get(ts.URL + "/v1/instruments/scope/screen/stream?fps=30")
	if err != nil {
		t.Fatalf("second viewer: %v", err)
	}
	defer second.Body.Close()

	// 第一个响应应当很快结束（服务端 cancel + 关上游连接）。
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, first.Body)
		done <- err
	}()
	select {
	case <-done:
		// 正常：读端收到 EOF/错误。
	case <-time.After(3 * time.Second):
		t.Fatal("first viewer was not kicked when a second viewer connected")
	}
}

// TestScreenOpenModeNeedsNoToken：开放模式（Token 为空）下屏幕端点必须
// 不要求 Authorization——局域网内 <img> 直接可用是需求。
func TestScreenOpenModeNeedsNoToken(t *testing.T) {
	fs, err := rfbtest.New(16, 16, rfbtest.ModeRaw)
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	srv, _ := screenTestServer(t, screenTransportFor(t, fs))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/v1/instruments/scope/screen/frame")
	if err != nil {
		t.Fatalf("get frame: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
}

func TestScreenTokenModeRequiresAuth(t *testing.T) {
	fs, err := rfbtest.New(16, 16, rfbtest.ModeRaw)
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	srv, h := screenTestServer(t, screenTransportFor(t, fs))
	// 把令牌补上：同一 hub，换一个带令牌的 server 配置。
	tokenSrv := New(Config{Listen: "127.0.0.1:8766", Token: "secret"}, h)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/instruments/scope/screen/frame", nil)
	req.Host = "127.0.0.1:8766"
	tokenSrv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	// 带 Bearer 后应放行（这里只验证过了认证门，不必须成功抓到帧）。
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/v1/instruments/scope/screen/frame", nil)
	req.Host = "127.0.0.1:8766"
	req.Header.Set("Authorization", "Bearer secret")
	tokenSrv.Handler().ServeHTTP(rec, req)
	if rec.Code == http.StatusUnauthorized {
		t.Fatalf("bearer token was rejected: %d", rec.Code)
	}
	_ = srv
}
