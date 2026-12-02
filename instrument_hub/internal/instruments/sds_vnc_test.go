package instruments

import (
	"context"
	"encoding/base64"
	"image/jpeg"
	"image/png"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alwaysmy/instrumentHub/internal/device"
	"github.com/alwaysmy/instrumentHub/internal/plugin"
	"github.com/alwaysmy/instrumentHub/internal/rfb/rfbtest"
)

func TestHostFromVisaResource(t *testing.T) {
	cases := []struct {
		resource string
		host     string
		port     int
		ok       bool
	}{
		{"TCPIP0::192.168.31.220::inst0::INSTR", "192.168.31.220", 0, true},
		{"TCPIP0::192.168.31.220::5025::SOCKET", "192.168.31.220", 5025, true},
		{"TCPIP::scope.local::INSTR", "scope.local", 0, true},
		{"TCPIP0::[fe80::1%3]::INSTR", "fe80::1%3", 0, true},
		{"USB0::0x1234::0x5678::SN123::INSTR", "", 0, false},
		{"ASRL5::INSTR", "", 0, false},
		{"", "", 0, false},
	}
	for _, c := range cases {
		host, port, ok := device.HostFromResource(c.resource)
		if ok != c.ok || host != c.host || port != c.port {
			t.Fatalf("HostFromResource(%q) = (%q,%d,%v), want (%q,%d,%v)",
				c.resource, host, port, ok, c.host, c.port, c.ok)
		}
	}
}

func TestScreenCaptureJPEGAndPNG(t *testing.T) {
	fs, err := rfbtest.New(64, 48, rfbtest.ModeRaw)
	if err != nil {
		t.Fatalf("fake rfb: %v", err)
	}
	defer fs.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	out, err := screenCapture(ctx, fs.Addr(), "jpeg", 80, "raw")
	if err != nil {
		t.Fatalf("screenCapture jpeg: %v", err)
	}
	if out["width"] != 64 || out["height"] != 48 {
		t.Fatalf("size = %v x %v", out["width"], out["height"])
	}
	if out["format"] != "jpeg" {
		t.Fatalf("format = %v", out["format"])
	}
	raw, err := base64.StdEncoding.DecodeString(out["base64"].(string))
	if err != nil {
		t.Fatalf("base64: %v", err)
	}
	if len(raw) != out["bytes"].(int) {
		t.Fatalf("bytes = %d, decoded %d", out["bytes"], len(raw))
	}
	img, err := jpeg.Decode(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("jpeg decode: %v", err)
	}
	if img.Bounds().Dx() != 64 || img.Bounds().Dy() != 48 {
		t.Fatalf("jpeg size = %v", img.Bounds())
	}
	for _, key := range []string{"connect_ms", "frame_ms", "encode_ms", "total_ms", "server_name"} {
		if _, ok := out[key]; !ok {
			t.Fatalf("missing metric %q", key)
		}
	}

	pngOut, err := screenCapture(ctx, fs.Addr(), "png", 0, "raw")
	if err != nil {
		t.Fatalf("screenCapture png: %v", err)
	}
	pngRaw, err := base64.StdEncoding.DecodeString(pngOut["base64"].(string))
	if err != nil {
		t.Fatalf("png base64: %v", err)
	}
	pngImg, err := png.Decode(strings.NewReader(string(pngRaw)))
	if err != nil {
		t.Fatalf("png decode: %v", err)
	}
	if pngImg.Bounds().Dx() != 64 {
		t.Fatalf("png width = %d", pngImg.Bounds().Dx())
	}
}

func TestScreenCaptureUnreachableIsClearError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// 127.0.0.1:1 通常没有监听者；错误必须说明是 VNC 连接失败。
	_, err := screenCapture(ctx, "127.0.0.1:1", "jpeg", 80, "raw")
	if err == nil || !strings.Contains(err.Error(), "vnc") {
		t.Fatalf("want vnc connect error, got %v", err)
	}
}

func TestScreenFrameRejectsNonTCPIPTransport(t *testing.T) {
	s := &SDS824XHD{cfg: device.Config{Resource: "USB0::0x1234::0x5678::SN::INSTR"}}
	_, err := s.screenFrame(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "TCPIP") {
		t.Fatalf("want TCPIP requirement error, got %v", err)
	}
}

// TestScreenOperationIsStreamClassified 钉住"操作 id 必须命中 hub 的流分类"。
//
// hub.isStreamOperation 的判据是 local id == "waveform" 或前缀 "screenshot"
// （internal/hub/events.go，不在本插件可改范围）。命中后该操作不写
// events/audit/requests、不广播 SSE——这是"每帧读屏不污染事件表"的唯一机制。
func TestScreenOperationIsStreamClassified(t *testing.T) {
	manifest, err := NewSDS824XHD(plugin.WorkerConfig{
		Transport: map[string]any{"kind": "visa", "resource": "TCPIP0::127.0.0.1::inst0::INSTR"},
	})
	if err != nil {
		t.Fatalf("new plugin: %v", err)
	}
	if err := manifest.Manifest().Validate(); err != nil {
		t.Fatalf("manifest validation: %v", err)
	}
	op, ok := manifest.Manifest().Operation("screenshot_frame")
	if !ok {
		t.Fatal("manifest is missing screenshot_frame")
	}
	if !strings.HasPrefix(strings.ToLower(op.ID), "screenshot") {
		t.Fatalf("operation %q does not match the hub stream classifier prefix (screenshot*)", op.ID)
	}
	if op.Risk != "read_only" {
		t.Fatalf("risk = %q, want read_only", op.Risk)
	}
	if op.Confirm {
		t.Fatal("screen capture must not require confirm")
	}
	for _, widget := range manifest.Manifest().Cards["large"].Widgets {
		if widget.Type == "screen" {
			if widget.Zone != "aside" {
				t.Fatalf("large card screen widget zone = %q, want aside by default", widget.Zone)
			}
			return
		}
	}
	t.Fatal("large card is missing the screen widget")
}

func TestScreenFrameViaResource(t *testing.T) {
	// 默认传输是 WebSocket（真机约束），假服务器也必须走 WS 才能验证真实路径。
	fs, err := rfbtest.NewWebSocket(32, 24, rfbtest.ModeHextile)
	if err != nil {
		t.Fatalf("fake rfb: %v", err)
	}
	defer fs.Close()
	host, portText, err := net.SplitHostPort(fs.Addr())
	if err != nil {
		t.Fatalf("parse addr %q: %v", fs.Addr(), err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatalf("parse port %q: %v", portText, err)
	}
	s := &SDS824XHD{cfg: device.Config{Resource: "TCPIP0::" + host + "::" + portText + "::SOCKET"}}
	out, err := s.screenFrame(context.Background(), map[string]any{"format": "jpeg", "quality": 70})
	if err != nil {
		t.Fatalf("screenFrame: %v", err)
	}
	if out["width"] != 32 || out["height"] != 24 {
		t.Fatalf("size = %v x %v", out["width"], out["height"])
	}
	if out["host"] != host {
		t.Fatalf("host = %v, want %v", out["host"], host)
	}
	if out["port"] != port {
		t.Fatalf("port = %v, want %v", out["port"], port)
	}
}
