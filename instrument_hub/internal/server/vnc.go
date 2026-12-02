package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/jpeg"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alwaysmy/instrumentHub/internal/hub"
	"github.com/alwaysmy/instrumentHub/internal/rfb"
)

// 本文件是"示波器屏幕"的 HTTP 落点：MJPEG 直播（给 <img> 用，零依赖）、
// 单帧 JPEG（给 agent/截图用）。
//
// 为什么是 MJPEG 而不是 MJPEG-over-WebSocket/MSE：浏览器对
// `multipart/x-mixed-replace` 的 `<img>` 支持是零代码的，暂停只需 `img.src=''`
// 就会断开连接（于是上游 VNC 会话也跟着关掉）。不引入 JS 解析分片，也就没有
// 分片解析的兼容坑。
//
// 三条纪律：
//  1. **每台仪器同时只保留一个观看者**：新观看者会踢掉旧的（旧连接收到 stop
//     信号后关闭自己的 VNC 会话）。固件的 VNC 服务对并发会话的行为未验证，
//     宁可按"单观看者"设计，也不冒把固件响应流搞乱的风险；
//  2. **观看者断开 → 上游 VNC 立刻关闭**（ctx watcher + conn.Close），不能留下
//     一个"没人看还在拉帧"的连接——如果固件的 VNC 是按需启停的，这直接决定它
//     会不会一直亮着；
//  3. **只读**：这里只发 FramebufferUpdateRequest，不发任何输入/按键事件。

// ScreenStreamConfig 是流参数的缺省与上限。
const (
	screenDefaultFPS     = 10
	screenMaxFPS         = 30
	screenDefaultQuality = 75
	screenMinQuality     = 30
	screenMaxQuality     = 95
	screenMaxWidthHint   = 4096
)

// registerScreenRoutes 由 server.go 的 mux 构建处调用（一行）。
//
// 用 Go 1.22 的 pattern 语法（带 {id} 与 method），和既有的
// `/v1/instruments/` 前缀处理器共存：更具体的 pattern 优先匹配。
func (s *Server) registerScreenRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/instruments/{id}/screen/stream", s.screenStream)
	mux.HandleFunc("GET /v1/instruments/{id}/screen/frame", s.screenFrame)
}

/* ---------------- 观看者互斥（同一仪器同时只允许一个流） ---------------- */

type screenViewer struct {
	stop     chan struct{}
	stopOnce sync.Once
}

func (v *screenViewer) cancel() { v.stopOnce.Do(func() { close(v.stop) }) }

type screenRegistry struct {
	mu      sync.Mutex
	viewers map[string]*screenViewer
}

// screenRegs 按 *Server 隔离：测试里会起多个 Server 实例，不能串。
var screenRegs sync.Map // *Server -> *screenRegistry

func (s *Server) screenRegistry() *screenRegistry {
	if v, ok := screenRegs.Load(s); ok {
		return v.(*screenRegistry)
	}
	reg := &screenRegistry{viewers: make(map[string]*screenViewer)}
	actual, _ := screenRegs.LoadOrStore(s, reg)
	return actual.(*screenRegistry)
}

// beginViewer 登记观看者并**踢掉**同一仪器的上一个观看者。
func (reg *screenRegistry) beginViewer(instrument string) *screenViewer {
	reg.mu.Lock()
	prev := reg.viewers[instrument]
	viewer := &screenViewer{stop: make(chan struct{})}
	reg.viewers[instrument] = viewer
	reg.mu.Unlock()
	if prev != nil {
		prev.cancel()
	}
	return viewer
}

func (reg *screenRegistry) endViewer(instrument string, viewer *screenViewer) {
	reg.mu.Lock()
	if reg.viewers[instrument] == viewer {
		delete(reg.viewers, instrument)
	}
	reg.mu.Unlock()
	viewer.cancel()
}

/* ---------------- 路由处理 ---------------- */

// screenStream 是 `GET /v1/instruments/{id}/screen/stream`：MJPEG 直播。
//
// 查询参数：fps（1..30，默认 10）、quality（30..95，默认 75）。
// 环境变量：INSTRUMENT_HUB_SCREEN_FPS / INSTRUMENT_HUB_SCREEN_QUALITY。
func (s *Server) screenStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	target, ok := s.hub.ScreenTarget(id)
	if !ok {
		writeError(w, http.StatusNotFound, "unknown_instrument", "Instrument not found")
		return
	}
	if target.Remote {
		writeError(w, http.StatusConflict, "remote_screen_not_local",
			"this instrument lives on another hub; use the screenshot_frame operation (pull) instead")
		return
	}
	if target.Host == "" {
		writeError(w, http.StatusConflict, "no_screen_target",
			"instrument transport has no TCPIP host to dial for VNC")
		return
	}
	fps := clampInt(queryInt(r, "fps", envInt("INSTRUMENT_HUB_SCREEN_FPS", screenDefaultFPS)), 1, screenMaxFPS)
	quality := clampInt(queryInt(r, "quality", envInt("INSTRUMENT_HUB_SCREEN_QUALITY", screenDefaultQuality)), screenMinQuality, screenMaxQuality)
	minInterval := time.Second / time.Duration(fps)

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "stream_unsupported", "Streaming unsupported")
		return
	}

	reg := s.screenRegistry()
	viewer := reg.beginViewer(id)
	defer reg.endViewer(id, viewer)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		select {
		case <-viewer.stop:
			cancel()
		case <-ctx.Done():
		}
	}()

	// 先拨号再写响应头：连不上时还能给一个结构化的 502，而不是一个坏图片。
	dialCtx, dialCancel := context.WithTimeout(ctx, 6*time.Second)
	client, err := rfb.Dial(dialCtx, netAddr(target.Host, target.Port), screenRFBOptions())
	dialCancel()
	if err != nil {
		writeError(w, http.StatusBadGateway, "screen_unreachable", err.Error())
		return
	}
	defer client.Close()
	// 观看者断开时立刻关连接，把阻塞中的 ReadUpdate 拽出来（否则要等它 15s 读超时）。
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = client.Close()
		case <-done:
		}
	}()

	frameCtx, frameCancel := context.WithTimeout(ctx, 8*time.Second)
	img, err := client.ReadFrame(frameCtx)
	frameCancel()
	if err != nil {
		writeError(w, http.StatusBadGateway, "screen_frame_failed", err.Error())
		return
	}
	jpg, err := encodeJPEG(img, quality)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "screen_encode_failed", err.Error())
		return
	}

	mw := multipart.NewWriter(w)
	w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary="+mw.Boundary())
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("X-Screen-FPS", strconv.Itoa(fps))
	w.Header().Set("X-Screen-Width", strconv.Itoa(img.Bounds().Dx()))
	w.Header().Set("X-Screen-Height", strconv.Itoa(img.Bounds().Dy()))
	w.WriteHeader(http.StatusOK)
	if err := writeScreenPart(mw, w, flusher, jpg); err != nil {
		return
	}

	last := time.Now()
	for {
		// 先请求、后限速：读取本身要等服务端产生变化（实测 ~114ms），
		// 若把 fps 间隔放在请求**之前**，实际周期会变成 间隔+读取时间
		// （10fps 配置只跑出 ~4fps）。放在写完帧之后按"距上一帧的时长"补差，
		// 服务端能多快就给多快，上限由 fps 决定。
		if err := client.RequestUpdate(ctx, true); err != nil {
			return
		}
		update, err := client.ReadUpdate(ctx)
		if err != nil {
			return
		}
		if !update.Changed || update.Rectangles == 0 {
			continue
		}
		img := client.Snapshot()
		jpg, err := encodeJPEG(img, quality)
		if err != nil {
			return
		}
		if err := writeScreenPart(mw, w, flusher, jpg); err != nil {
			return
		}
		now := time.Now()
		if wait := minInterval - now.Sub(last); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		last = time.Now()
	}
}

// screenFrame 是 `GET /v1/instruments/{id}/screen/frame`：单帧 JPEG。
//
// 本地仪器：直连 VNC 抓一帧（不经过插件）。
// 远程设备：转发 `screenshot_frame` 操作（联邦拉取），把 base64 解码回图像。
func (s *Server) screenFrame(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	target, ok := s.hub.ScreenTarget(id)
	if !ok {
		writeError(w, http.StatusNotFound, "unknown_instrument", "Instrument not found")
		return
	}
	quality := clampInt(queryInt(r, "quality", envInt("INSTRUMENT_HUB_SCREEN_QUALITY", screenDefaultQuality)), screenMinQuality, screenMaxQuality)

	var jpg []byte
	var meta map[string]any
	if target.Remote {
		result, err := s.hub.Execute(r.Context(), hub.ExecuteRequest{
			Operation: id + ".screenshot_frame",
			Arguments: map[string]any{"format": "jpeg", "quality": quality},
			Source:    "human",
		})
		if err != nil {
			writeError(w, http.StatusBadGateway, "remote_screen_failed", err.Error())
			return
		}
		encoded, _ := result.Result["base64"].(string)
		jpg, err = base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(jpg) == 0 {
			writeError(w, http.StatusBadGateway, "remote_screen_failed", "remote did not return a screenshot")
			return
		}
		meta = result.Result
	} else {
		if target.Host == "" {
			writeError(w, http.StatusConflict, "no_screen_target",
				"instrument transport has no TCPIP host to dial for VNC")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
		defer cancel()
		client, err := rfb.Dial(ctx, netAddr(target.Host, target.Port), screenRFBOptions())
		if err != nil {
			writeError(w, http.StatusBadGateway, "screen_unreachable", err.Error())
			return
		}
		defer client.Close()
		img, err := client.ReadFrame(ctx)
		if err != nil {
			writeError(w, http.StatusBadGateway, "screen_frame_failed", err.Error())
			return
		}
		jpg, err = encodeJPEG(img, quality)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "screen_encode_failed", err.Error())
			return
		}
		meta = map[string]any{"width": img.Bounds().Dx(), "height": img.Bounds().Dy(), "server_name": client.Name()}
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(jpg)))
	if wd, ok := meta["width"].(int); ok {
		w.Header().Set("X-Screen-Width", strconv.Itoa(wd))
	}
	if ht, ok := meta["height"].(int); ok {
		w.Header().Set("X-Screen-Height", strconv.Itoa(ht))
	}
	if name, ok := meta["server_name"].(string); ok && name != "" {
		w.Header().Set("X-Screen-Name", name)
	}
	_, _ = w.Write(jpg)
}

/* ---------------- 小工具 ---------------- */

func writeScreenPart(mw *multipart.Writer, w http.ResponseWriter, flusher http.Flusher, jpg []byte) error {
	header := textproto.MIMEHeader{}
	header.Set("Content-Type", "image/jpeg")
	header.Set("Content-Length", strconv.Itoa(len(jpg)))
	part, err := mw.CreatePart(header)
	if err != nil {
		return err
	}
	if _, err := part.Write(jpg); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}

// screenRFBOptions 决定用哪种 RFB 传输连示波器。
//
// 默认 **WebSocket**（路径 /websockify）：实测 SDS824X HD 的 5900 对裸 RFB
// 客户端会在第一次发包后退出整个 VNC 守护进程，只有重启仪器能恢复；而它自带
// 的 noVNC 页面走 WebSocket 一切正常。`INSTRUMENT_HUB_VNC_TRANSPORT=raw`
// 或 `INSTRUMENT_HUB_VNC_WS_PATH=/other` 是给别的固件/诊断留的开关。
func screenRFBOptions() rfb.Options {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("INSTRUMENT_HUB_VNC_TRANSPORT")), "raw") {
		return rfb.Options{}
	}
	path := strings.TrimSpace(os.Getenv("INSTRUMENT_HUB_VNC_WS_PATH"))
	if path == "" {
		path = "/websockify"
	}
	return rfb.Options{WebSocketPath: path}
}

func netAddr(host string, port int) string {
	if port <= 0 {
		port = hub.DefaultVNCport
	}
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return "[" + host + "]:" + strconv.Itoa(port)
	}
	return host + ":" + strconv.Itoa(port)
}

func queryInt(r *http.Request, key string, fallback int) int {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return n
}

func envInt(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return n
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// encodeJPEG 是流/单帧两个端点共用的编码入口。
func encodeJPEG(img image.Image, quality int) ([]byte, error) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
