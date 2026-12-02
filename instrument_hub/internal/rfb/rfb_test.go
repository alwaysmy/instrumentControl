package rfb

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alwaysmy/instrumentHub/internal/rfb/rfbtest"
)

// fakeServer 是一个进程内的最小 RFB 服务器，用来验证客户端的握手与解码。
//
// 它只实现测试需要的部分：3.8/3.3 握手、SecurityNone、ServerInit、
// SetEncodings 回读，以及响应 FramebufferUpdateRequest 的 Raw / Hextile /
// CopyRect 矩形。
type fakeServer struct {
	t      *testing.T
	ln     net.Listener
	width  int
	height int
	mode   string
	// updateHook 在每次收到 FramebufferUpdateRequest 后调用；为 nil 时按 mode 发帧。
	updateHook func(w *bufio.Writer, full bool) error

	mu        sync.Mutex
	encodings []int32
	gotReqs   int
	done      chan struct{}
}

func newFakeServer(t *testing.T, width, height int, mode string) *fakeServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	fs := &fakeServer{t: t, ln: ln, width: width, height: height, mode: mode, done: make(chan struct{})}
	go fs.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		select {
		case <-fs.done:
		case <-time.After(2 * time.Second):
		}
	})
	return fs
}

func (f *fakeServer) addr() string { return f.ln.Addr().String() }

func (f *fakeServer) getMode() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mode
}

func (f *fakeServer) setMode(mode string) {
	f.mu.Lock()
	f.mode = mode
	f.mu.Unlock()
}

func (f *fakeServer) serve() {
	defer close(f.done)
	conn, err := f.ln.Accept()
	if err != nil {
		return
	}
	defer conn.Close()
	if err := f.handle(conn); err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
		f.t.Logf("fake server: %v", err)
	}
}

func (f *fakeServer) handle(conn net.Conn) error {
	br := bufio.NewReader(conn)
	bw := bufio.NewWriter(conn)
	version := "RFB 003.008\n"
	if f.getMode() == "3.3" {
		version = "RFB 003.003\n"
	}
	if _, err := bw.WriteString(version); err != nil {
		return err
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	hello := make([]byte, 12)
	if _, err := io.ReadFull(br, hello); err != nil {
		return err
	}
	if string(hello[:4]) != "RFB " {
		return fmt.Errorf("bad client version %q", hello)
	}
	if f.getMode() == "3.3" {
		if _, err := bw.Write([]byte{SecurityNone}); err != nil {
			return err
		}
	} else {
		if _, err := bw.Write([]byte{1, SecurityNone}); err != nil {
			return err
		}
		if err := bw.Flush(); err != nil {
			return err
		}
		if _, err := br.ReadByte(); err != nil {
			return err
		}
		if err := binary.Write(bw, binary.BigEndian, uint32(0)); err != nil { // SecurityResult
			return err
		}
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	if _, err := br.ReadByte(); err != nil { // ClientInit shared flag
		return err
	}
	// ServerInit：32bpp 小端 truecolour，R/G/B 移位 16/8/0。
	pf := []byte{32, 24, 0, 1}
	pf = append(pf, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0)
	if err := binary.Write(bw, binary.BigEndian, uint16(f.width)); err != nil {
		return err
	}
	if err := binary.Write(bw, binary.BigEndian, uint16(f.height)); err != nil {
		return err
	}
	if _, err := bw.Write(pf); err != nil {
		return err
	}
	name := []byte("fake")
	if err := binary.Write(bw, binary.BigEndian, uint32(len(name))); err != nil {
		return err
	}
	if _, err := bw.Write(name); err != nil {
		return err
	}
	if err := bw.Flush(); err != nil {
		return err
	}

	for {
		msgType, err := br.ReadByte()
		if err != nil {
			return err
		}
		switch msgType {
		case 2: // SetEncodings
			if _, err := br.Discard(1); err != nil {
				return err
			}
			var n uint16
			if err := binary.Read(br, binary.BigEndian, &n); err != nil {
				return err
			}
			encs := make([]int32, n)
			for i := range encs {
				var v uint32
				if err := binary.Read(br, binary.BigEndian, &v); err != nil {
					return err
				}
				encs[i] = int32(v)
			}
			f.mu.Lock()
			f.encodings = encs
			f.mu.Unlock()
		case 0: // SetPixelFormat：1 字节类型 + 3 字节 padding + 16 字节格式
			skip := make([]byte, 19)
			if _, err := io.ReadFull(br, skip); err != nil {
				return err
			}
		case 3: // FramebufferUpdateRequest
			var body [9]byte
			if _, err := io.ReadFull(br, body[:]); err != nil {
				return err
			}
			full := body[0] == 0
			f.mu.Lock()
			f.gotReqs++
			f.mu.Unlock()
			if f.getMode() == "close_after_first" {
				return nil // 直接断连，模拟服务端中途关闭
			}
			if f.updateHook != nil {
				if err := f.updateHook(bw, full); err != nil {
					return err
				}
			} else if err := f.writeUpdate(bw, full); err != nil {
				return err
			}
			if err := bw.Flush(); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unexpected client message %d", msgType)
		}
	}
}

func (f *fakeServer) writeUpdate(bw *bufio.Writer, full bool) error {
	w, h := f.width, f.height
	if !full {
		w, h = 2, 2
	}
	switch f.getMode() {
	case "hextile":
		return f.writeHextile(bw, 0, 0, w, h)
	case "copyrect":
		return f.writeCopyRect(bw, 0, 0, w, h)
	default:
		return f.writeRaw(bw, 0, 0, w, h)
	}
}

func (f *fakeServer) startRect(bw *bufio.Writer, x, y, w, h int, enc int32) error {
	bw.WriteByte(0) // FramebufferUpdate
	bw.WriteByte(0) // padding
	if err := binary.Write(bw, binary.BigEndian, uint16(1)); err != nil {
		return err
	}
	binary.Write(bw, binary.BigEndian, uint16(x))
	binary.Write(bw, binary.BigEndian, uint16(y))
	binary.Write(bw, binary.BigEndian, uint16(w))
	binary.Write(bw, binary.BigEndian, uint16(h))
	return binary.Write(bw, binary.BigEndian, uint32(enc))
}

// pixelAt 生成固定图案：红 = x 的低 8 位、绿 = y 的低 8 位、蓝 = 0x80。
func pixelAt(x, y int) uint32 {
	return uint32(x&0xff)<<16 | uint32(y&0xff)<<8 | 0x80
}

func (f *fakeServer) writeRaw(bw *bufio.Writer, x, y, w, h int) error {
	if err := f.startRect(bw, x, y, w, h, EncRaw); err != nil {
		return err
	}
	for row := 0; row < h; row++ {
		for col := 0; col < w; col++ {
			if err := binary.Write(bw, binary.LittleEndian, pixelAt(x+col, y+row)); err != nil {
				return err
			}
		}
	}
	return nil
}

// writeHextile 按 16x16 瓦片发背景色（蓝）。每个瓦片只用
// BackgroundSpecified|ForegroundSpecified，不带子矩形。
func (f *fakeServer) writeHextile(bw *bufio.Writer, x, y, w, h int) error {
	if err := f.startRect(bw, x, y, w, h, EncHextile); err != nil {
		return err
	}
	for tileY := 0; tileY < h; tileY += 16 {
		for tileX := 0; tileX < w; tileX += 16 {
			bw.WriteByte(2 | 4) // bg + fg，no subrects
			binary.Write(bw, binary.LittleEndian, uint32(0x000000ff))
			binary.Write(bw, binary.LittleEndian, uint32(0x00000000))
		}
	}
	return nil
}

func (f *fakeServer) writeCopyRect(bw *bufio.Writer, x, y, w, h int) error {
	if err := f.startRect(bw, x, y, w, h, EncCopyRect); err != nil {
		return err
	}
	// 从 (4,4) 复制到目标矩形（8x8 帧里合法），这样测试能验证源坐标生效。
	binary.Write(bw, binary.BigEndian, uint16(4))
	binary.Write(bw, binary.BigEndian, uint16(4))
	return nil
}

/* ---------------- 测试 ---------------- */

func TestHandshakeAndRawFrame(t *testing.T) {
	fs := newFakeServer(t, 32, 24, "raw")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, fs.addr(), Options{})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	if c.Width() != 32 || c.Height() != 24 {
		t.Fatalf("size = %dx%d, want 32x24", c.Width(), c.Height())
	}
	if c.Name() != "fake" {
		t.Fatalf("name = %q", c.Name())
	}
	img, err := c.ReadFrame(ctx)
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	if got := img.Bounds().Dx(); got != 32 {
		t.Fatalf("image width = %d", got)
	}
	for _, p := range []struct{ x, y int }{{0, 0}, {5, 3}, {31, 23}} {
		r, g, b, a := img.At(p.x, p.y).RGBA()
		if r>>8 != uint32(p.x) || g>>8 != uint32(p.y) || b>>8 != 0x80 || a>>8 != 255 {
			t.Fatalf("pixel (%d,%d) = %d,%d,%d,%d", p.x, p.y, r>>8, g>>8, b>>8, a>>8)
		}
	}
	// 默认编码偏好必须包含 Hextile 与 Raw（实测固件拒绝只含 Raw 的 SetEncodings）。
	fs.mu.Lock()
	encs := append([]int32(nil), fs.encodings...)
	fs.mu.Unlock()
	hasHextile, hasRaw := false, false
	for _, e := range encs {
		if e == EncHextile {
			hasHextile = true
		}
		if e == EncRaw {
			hasRaw = true
		}
	}
	if !hasHextile || !hasRaw {
		t.Fatalf("SetEncodings = %v, want Hextile and Raw", encs)
	}
}

func TestHextileFrame(t *testing.T) {
	fs := newFakeServer(t, 16, 16, "hextile")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, fs.addr(), Options{})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	img, err := c.ReadFrame(ctx)
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	r, g, b, _ := img.At(3, 4).RGBA()
	if b>>8 != 0xff || r>>8 != 0 || g>>8 != 0 {
		t.Fatalf("hextile pixel = %d,%d,%d", r>>8, g>>8, b>>8)
	}
}

// TestHextileColouredSubrectsBeyondFirstTile 钉住一个真实回归：
// 子矩形坐标是瓦片内的，裁剪边界必须相对瓦片；否则非首列/首行瓦片的子矩形
// 全被丢掉，真机 1024x600 的波形会变成一条稀疏虚线。
func TestHextileColouredSubrectsBeyondFirstTile(t *testing.T) {
	fs, err := rfbtest.New(48, 48, rfbtest.ModeHextileColoured)
	if err != nil {
		t.Fatalf("fake rfb: %v", err)
	}
	defer fs.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, fs.Addr(), Options{})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	img, err := c.ReadFrame(ctx)
	if err != nil {
		t.Fatalf("frame: %v", err)
	}
	// 瓦片 (32,16) 的左上角像素与中心都必须被绘制（不是黑）。
	for _, p := range []struct{ x, y int }{{32, 16}, {33, 17}, {47, 31}} {
		r, g, b, _ := img.At(p.x, p.y).RGBA()
		if r>>8 == 0 && g>>8 == 0 && b>>8 == 0 {
			t.Fatalf("pixel (%d,%d) is black; coloured subrect was dropped", p.x, p.y)
		}
	}
	// 非彩色路径（背景+前景子矩形）也要正常。
	fs2, err := rfbtest.New(32, 32, rfbtest.ModeHextile)
	if err != nil {
		t.Fatalf("fake rfb 2: %v", err)
	}
	defer fs2.Close()
	c2, err := Dial(ctx, fs2.Addr(), Options{})
	if err != nil {
		t.Fatalf("dial 2: %v", err)
	}
	defer c2.Close()
	if _, err := c2.ReadFrame(ctx); err != nil {
		t.Fatalf("frame 2: %v", err)
	}
}

func TestCopyRectAndIncremental(t *testing.T) {
	fs := newFakeServer(t, 8, 8, "raw")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, fs.addr(), Options{})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	if _, err := c.ReadFrame(ctx); err != nil {
		t.Fatalf("full frame: %v", err)
	}
	fs.setMode("copyrect")
	if err := c.RequestUpdate(ctx, true); err != nil {
		t.Fatalf("request: %v", err)
	}
	if _, err := c.ReadUpdate(ctx); err != nil {
		t.Fatalf("copyrect update: %v", err)
	}
	img := c.Snapshot()
	// 目标 (0,0) 应当变成源 (4,4) 的图案：红=4、绿=4、蓝=0x80。
	r, g, b, _ := img.At(0, 0).RGBA()
	if r>>8 != 4 || g>>8 != 4 || b>>8 != 0x80 {
		t.Fatalf("copyrect pixel = %d,%d,%d, want 4,4,128", r>>8, g>>8, b>>8)
	}
}

func TestServerClosesMidStream(t *testing.T) {
	fs := newFakeServer(t, 16, 16, "close_after_first")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, fs.addr(), Options{})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	_, err = c.ReadFrame(ctx)
	if err == nil {
		t.Fatal("expected error when server closes mid-stream")
	}
	if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, net.ErrClosed) {
		t.Fatalf("error should wrap EOF, got %v", err)
	}
}

func TestVersion33(t *testing.T) {
	fs := newFakeServer(t, 8, 8, "3.3")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, fs.addr(), Options{})
	if err != nil {
		t.Fatalf("dial 3.3: %v", err)
	}
	defer c.Close()
	if c.Width() != 8 {
		t.Fatalf("width = %d", c.Width())
	}
}

func TestUnsupportedEncodingIsClearError(t *testing.T) {
	fs := newFakeServer(t, 8, 8, "raw")
	fs.updateHook = func(bw *bufio.Writer, full bool) error {
		if err := fs.startRect(bw, 0, 0, 8, 8, 16); err != nil { // ZRLE
			return err
		}
		bw.Write([]byte{0})
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, fs.addr(), Options{})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	_, err = c.ReadFrame(ctx)
	if err == nil || !strings.Contains(err.Error(), "unsupported encoding 16") {
		t.Fatalf("want unsupported-encoding error, got %v", err)
	}
}

func TestReadDeadlineOnSilentServer(t *testing.T) {
	// 服务端不回任何更新：客户端必须能靠 ctx 超时返回，而不是永久挂住。
	fs := newFakeServer(t, 8, 8, "raw")
	fs.updateHook = func(bw *bufio.Writer, full bool) error { return nil }
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, fs.addr(), Options{})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	short, cancel2 := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel2()
	if err := c.RequestUpdate(short, false); err != nil {
		t.Fatalf("request: %v", err)
	}
	if _, err := c.ReadUpdate(short); err == nil {
		t.Fatal("expected timeout error")
	}
}

func TestVNCAuthChallengeResponse(t *testing.T) {
	password := "pass1234"
	challenge := []byte{
		0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
		0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10,
	}
	resp, err := vncAuthResponse(password, challenge)
	if err != nil {
		t.Fatalf("vnc auth: %v", err)
	}
	if len(resp) != 16 {
		t.Fatalf("response len = %d", len(resp))
	}
	again, _ := vncAuthResponse(password, challenge)
	if string(resp) != string(again) {
		t.Fatal("vnc auth is not deterministic")
	}
	if reverseBits(0x01) != 0x80 || reverseBits(0x80) != 0x01 || reverseBits(0xAA) != 0x55 {
		t.Fatal("reverseBits is wrong")
	}
}

func TestSnapshotIsCopy(t *testing.T) {
	fs := newFakeServer(t, 4, 2, "raw")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, fs.addr(), Options{})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	first, err := c.ReadFrame(ctx)
	if err != nil {
		t.Fatalf("frame: %v", err)
	}
	before := append([]byte(nil), first.Pix...)
	second := c.Snapshot()
	second.Pix[0] = 0xAB
	if string(before) != string(first.Pix) {
		t.Fatal("Snapshot did not return an independent copy")
	}
}

// TestWebSocketTransport：真实设备（SDS824X HD）只接受 WebSocket 传输，
// 裸 RFB 会把它的 VNC 守护进程打死。这里用假 WS 服务器验证客户端这条路径。
func TestWebSocketTransport(t *testing.T) {
	fs, err := rfbtest.NewWebSocket(40, 30, rfbtest.ModeRaw)
	if err != nil {
		t.Fatalf("fake ws rfb: %v", err)
	}
	defer fs.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := Dial(ctx, fs.Addr(), Options{WebSocketPath: "/websockify"})
	if err != nil {
		t.Fatalf("dial over websocket: %v", err)
	}
	defer c.Close()
	if c.Width() != 40 || c.Height() != 30 {
		t.Fatalf("size = %dx%d", c.Width(), c.Height())
	}
	img, err := c.ReadFrame(ctx)
	if err != nil {
		t.Fatalf("read frame over websocket: %v", err)
	}
	r, g, b, _ := img.At(7, 9).RGBA()
	if r>>8 != 7 || g>>8 != 9 || b>>8 != 0x80 {
		t.Fatalf("pixel = %d,%d,%d", r>>8, g>>8, b>>8)
	}
	// 第二条增量更新也必须能跨 WS 帧工作。
	if err := c.RequestUpdate(ctx, true); err != nil {
		t.Fatalf("request: %v", err)
	}
	if _, err := c.ReadUpdate(ctx); err != nil {
		t.Fatalf("incremental over websocket: %v", err)
	}
}

func TestWebSocketUpgradeRejected(t *testing.T) {
	// 裸 RFB 服务器（不是 WS）→ 必须明确报"升级被拒"，不能误以为连上了。
	fs := newFakeServer(t, 8, 8, "raw")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := Dial(ctx, fs.addr(), Options{WebSocketPath: "/websockify"})
	if err == nil || !strings.Contains(err.Error(), "websocket") {
		t.Fatalf("want websocket upgrade error, got %v", err)
	}
}

func TestColorDecode(t *testing.T) {
	// 16bpp RGB565 大端：0xF800 = 纯红，0x07E0 = 纯绿。
	c := &Client{pf: PixelFormat{
		BitsPerPixel: 16, Depth: 16, BigEndian: 1, TrueColour: 1,
		RedMax: 31, GreenMax: 63, BlueMax: 31, RedShift: 11, GreenShift: 5, BlueShift: 0,
	}}
	if got := c.decodePixel([]byte{0xF8, 0x00}); got != (RGBA{255, 0, 0, 255}) {
		t.Fatalf("RGB565 red = %+v", got)
	}
	if got := c.decodePixel([]byte{0x07, 0xE0}); got != (RGBA{0, 255, 0, 255}) {
		t.Fatalf("RGB565 green = %+v", got)
	}
	c32 := &Client{pf: PixelFormat{
		BitsPerPixel: 32, Depth: 24, TrueColour: 1,
		RedMax: 255, GreenMax: 255, BlueMax: 255, RedShift: 16, GreenShift: 8, BlueShift: 0,
	}}
	if got := c32.decodePixel([]byte{0x33, 0x22, 0x11, 0x00}); got != (RGBA{0x11, 0x22, 0x33, 255}) {
		t.Fatalf("RGB888 decode = %+v", got)
	}
}
