package instruments

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image/jpeg"
	"image/png"
	"strings"
	"time"

	"github.com/alwaysmy/instrumentHub/internal/device"
	"github.com/alwaysmy/instrumentHub/internal/plugin"
	"github.com/alwaysmy/instrumentHub/internal/rfb"
)

// 本文件是 SDS824X HD 的"直接读屏"能力：绕过 SCPI，直连示波器的 VNC 服务
// （默认 5900）抓一帧整屏。
//
// 为什么值得单独做一条路（实测动机）：
//   - SCPI 的 `PRIN? BMP` 截图要 1MB+ 且会走 VISA 会话；
//   - `waveform` 每读一次要 STOP→读→RUN，会打断采集（AGENTS.md 铁律：SDS 的
//     采集引擎反复 WAV:DATA? 会卡死）；
//   - VNC 路径只读帧缓冲，**不发任何 SCPI**，因此不影响触发/采集状态。
//
// 操作 id 必须是 `screenshot_*` 前缀：hub 的 isStreamOperation 按这个前缀
// 判定"高频/大体积数据流"（internal/hub/events.go），命中后走 executeStream：
// 不写 events/audit/requests，也不广播 SSE。命名为 screen_frame 会污染事件表，
// 且那个分类函数不在本插件的可改范围内。

// sdsScreenOperation 返回 VNC 读屏操作（由 sds824xhd.go 追加进 manifest）。
func sdsScreenOperation() plugin.Operation {
	return plugin.Operation{
		ID: "screenshot_frame", Label: "屏幕画面（VNC）", Risk: "read_only",
		Description: "直连示波器 VNC 服务抓取当前屏幕（JPEG/PNG base64）。不经过 SCPI，不影响触发与采集状态；会短暂打开一个 VNC 连接",
		Resources:   []string{"instrument"},
		Parameters: map[string]plugin.ParamSpec{
			"format":  {Type: "enum", Required: false, Label: "格式", Options: []string{"jpeg", "png"}, Default: "jpeg"},
			"quality": {Type: "number", Required: false, Label: "JPEG 质量", Min: f64(10), Max: f64(95), Default: 80},
			// 传输默认 WebSocket：实测裸 RFB 会让这台示波器的 VNC 守护进程退出
			// （见 internal/rfb/ws.go 的文件头）。raw 仅供诊断/别的固件。
			"transport": {Type: "enum", Required: false, Label: "传输", Options: []string{"websocket", "raw"}, Default: "websocket"},
		},
		SideEffects: []string{"opens a short-lived VNC connection to the scope; does not touch acquisition state"},
		Returns:     "{format,width,height,bytes,base64,server_name,connect_ms,frame_ms,encode_ms,total_ms}",
	}
}

// screenFrame 是 `screenshot_frame` 操作的实现。
func (s *SDS824XHD) screenFrame(ctx context.Context, args map[string]any) (map[string]any, error) {
	format := "jpeg"
	if v, ok := args["format"].(string); ok && v != "" {
		format = strings.ToLower(v)
	}
	if format != "jpeg" && format != "png" {
		return nil, fmt.Errorf("format must be jpeg or png")
	}
	quality := 80
	if v, ok := floatArg(args, "quality"); ok {
		quality = int(v)
	}
	if quality < 10 || quality > 95 {
		return nil, fmt.Errorf("quality out of range 10..95")
	}
	transport := "websocket"
	if v, ok := args["transport"].(string); ok && v != "" {
		transport = strings.ToLower(v)
	}
	if transport != "websocket" && transport != "raw" {
		return nil, fmt.Errorf("transport must be websocket or raw")
	}

	host, port, ok := device.HostFromResource(s.cfg.Resource)
	if !ok {
		return nil, fmt.Errorf("screen capture needs a TCPIP transport resource, got %q", s.cfg.Resource)
	}
	if port <= 0 || port == 5025 {
		// 5025 是 SCPI SOCKET 端口，不是 VNC；资源串里写了 SOCKET 端口时
		// 不能拿它当 VNC 端口用。
		port = 5900
	}
	address := netJoinHostPort(host, port)
	out, err := screenCapture(ctx, address, format, quality, transport)
	if err != nil {
		return nil, err
	}
	out["host"] = host
	out["port"] = port
	return out, nil
}

// screenCapture 连一次 VNC、抓一帧、编码成 base64。address 形如 host:port。
//
// 独立成函数（而不是塞进 screenFrame）是为了让测试能对着进程内的假 RFB
// 服务器跑，不必伪造 VISA 资源串。
func screenCapture(ctx context.Context, address, format string, quality int, transport string) (map[string]any, error) {
	started := time.Now()
	opts := rfb.Options{}
	if transport != "raw" {
		opts.WebSocketPath = "/websockify"
	}
	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	client, err := rfb.Dial(dialCtx, address, opts)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("vnc connect %s: %w", address, err)
	}
	defer client.Close()
	connectMS := time.Since(started).Milliseconds()

	frameStart := time.Now()
	frameCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	img, err := client.ReadFrame(frameCtx)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("vnc read frame: %w", err)
	}
	frameMS := time.Since(frameStart).Milliseconds()

	encodeStart := time.Now()
	var buf bytes.Buffer
	format = strings.ToLower(format)
	switch format {
	case "png":
		if err := png.Encode(&buf, img); err != nil {
			return nil, fmt.Errorf("encode png: %w", err)
		}
	default:
		format = "jpeg"
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
			return nil, fmt.Errorf("encode jpeg: %w", err)
		}
	}
	encodeMS := time.Since(encodeStart).Milliseconds()

	return map[string]any{
		"format": format, "width": img.Bounds().Dx(), "height": img.Bounds().Dy(),
		"bytes": buf.Len(), "base64": base64.StdEncoding.EncodeToString(buf.Bytes()),
		"server_name": client.Name(),
		"connect_ms":  connectMS, "frame_ms": frameMS, "encode_ms": encodeMS,
		"total_ms": time.Since(started).Milliseconds(),
	}, nil
}

// netJoinHostPort 避免在插件层 import net 只为一个 JoinHostPort（保持依赖面小）。
func netJoinHostPort(host string, port int) string {
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return "[" + host + "]:" + itoa(port)
	}
	return host + ":" + itoa(port)
}

func itoa(v int) string {
	return fmt.Sprintf("%d", v)
}
