// Package rfb 是一个最小可用的纯 Go RFB（VNC）客户端。
//
// 为什么自己写而不是引第三方库：宿主（hub）与插件都不能带 cgo，也不该为一个
// "读屏"功能引入一个会跟着 VNC 生态演进的依赖。这里只实现**够用**的那一小块：
//
//   - 握手 3.8 / 3.7 / 3.3（3.8 是当前主流，3.3 只为兼容老固件）；
//   - 安全类型 None；VNC Authentication（DES 挑战应答）也支持（crypto/des 在标准库）；
//   - ServerInit / SetEncodings / FramebufferUpdateRequest；
//   - 解码 Raw / Hextile / CopyRect；DesktopSize 伪编码（画面尺寸变化自动适应）；
//   - 其它 Server→Client 消息（Bell、ServerCutText、SetColourMapEntries）读掉不处理。
//
// 明确**不做**的事：
//   - 不发送任何会改变设备状态的客户端消息（KeyEvent/PointerEvent/ClientCutText）。
//     这一版只读屏。输入转发不在本包范围内——即使以后要加，也应该是调用方
//     显式调用，不能默认开启。
//   - 不实现 ZRLE/Tight/RRE 等"省带宽但实现重"的编码。厂商固件若只认这些，
//     Dial 会返回明确的错误而不是假装成功。
//
// 连接关闭的处理：读端遇到 EOF / 连接重置一律返回错误，由调用方决定重连
// （hub 的 /screen/stream 就是"断开即结束本次观看"，不自动重连）。
package rfb

import (
	"bufio"
	"context"
	"crypto/des"
	"encoding/binary"
	"fmt"
	"image"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 安全类型。
const (
	SecurityNone = 1
	// SecurityVNCAuth 是传统的 DES 挑战应答（密码最多 8 字节）。
	SecurityVNCAuth = 2
)

// 编码类型（有线协议里的 int32）。
const (
	EncRaw         = 0
	EncCopyRect    = 1
	EncHextile     = 5
	EncDesktopSize = -223
	EncLastRect    = -224
	EncCursor      = -239
)

// Options 控制握手与更新请求。
type Options struct {
	// Password 仅用于 VNC Authentication；None 安全类型下被忽略。
	Password string
	// Encodings 是 SetEncodings 的偏好顺序。空表示 [Hextile, CopyRect, Raw, DesktopSize]。
	// 实测某些固件（SDS824X HD）拒绝只含 Raw 的 SetEncodings 并直接断开，
	// 所以默认把 Hextile 放第一位。
	Encodings []int32
	// ReadTimeout 是单次协议读的超时上限（含 ctx 无 deadline 时）。默认 15s。
	ReadTimeout time.Duration
	// DialTimeout 是 TCP 建连超时。默认 5s。
	DialTimeout time.Duration
	// WebSocketPath 非空时用 WebSocket 传输 RFB（SDS824X HD 必须写 "/websockify"）。
	//
	// 实测（2026-12-01）：这台示波器的 5900 端口对**裸 RFB 客户端**是致命的——
	// 握手能过、一发包服务端就断开且整个 VNC 守护进程退出（只能重启仪器恢复）；
	// 而 web UI 的 noVNC 走 WebSocket 一切正常。因此 SDS 集成一律用 WS。
	WebSocketPath string
	// FallbackToRaw 仅当 WebSocket **握手被拒**时退回裸 TCP。默认 false：
	// 对已知固件来说退回裸 RFB 等于把服务打死，不能"自动降级"。
	FallbackToRaw bool
}

func (o Options) withDefaults() Options {
	out := o
	if len(out.Encodings) == 0 {
		// 默认列表刻意与 SDS824X HD 自带 noVNC 的列表一致（去掉它不用的
		// Tight/TightPNG）：**实测这台固件对 SetEncodings 列表敏感**——只发
		// [Hextile,CopyRect,Raw,DesktopSize] 会让 VNC 守护进程退出，而带上
		// 这些伪编码（DesktopSize/Cursor/JPEG quality/compress_hi/LastRect）
		// 就正常。服务端实际选用 Hextile。
		out.Encodings = []int32{
			EncCopyRect, EncHextile, 2 /* RRE */, EncRaw,
			EncDesktopSize, EncCursor, -26, /* JPEG_quality_med */
			-247 /* compress_hi */, EncLastRect,
		}
	}
	if out.ReadTimeout <= 0 {
		out.ReadTimeout = 15 * time.Second
	}
	if out.DialTimeout <= 0 {
		out.DialTimeout = 5 * time.Second
	}
	return out
}

// PixelFormat 是 ServerInit 里的像素格式。
type PixelFormat struct {
	BitsPerPixel uint8
	Depth        uint8
	BigEndian    uint8
	TrueColour   uint8
	RedMax       uint16
	GreenMax     uint16
	BlueMax      uint16
	RedShift     uint8
	GreenShift   uint8
	BlueShift    uint8
}

// Client 是一个已握手完成的 RFB 会话。非并发安全：同一时刻只允许一个
// reader（ReadUpdate/ReadFrame）与一个 writer（RequestUpdate），调用方自行串行化。
type Client struct {
	conn net.Conn
	br   *bufio.Reader
	opts Options

	width, height int
	name          string
	pf            PixelFormat

	fb  *image.RGBA
	mu  sync.Mutex // 保护 fb 的尺寸/内容（ReadUpdate 写、Snapshot 读）
	seq uint64     // 已处理的 FramebufferUpdate 数

	closed bool
}

// Dial 建立连接（裸 TCP 或 WebSocket）并完成 RFB 握手。
func Dial(ctx context.Context, address string, opts Options) (*Client, error) {
	opts = opts.withDefaults()
	var conn net.Conn
	var err error
	if opts.WebSocketPath != "" {
		conn, err = dialWebSocket(ctx, address, opts.WebSocketPath, opts.DialTimeout)
		if err != nil {
			if !opts.FallbackToRaw {
				return nil, fmt.Errorf("rfb websocket %s%s: %w", address, opts.WebSocketPath, err)
			}
			// 只在**握手阶段**（还没发出任何 RFB 字节）退回裸 TCP。
			d := net.Dialer{Timeout: opts.DialTimeout}
			conn, err = d.DialContext(ctx, "tcp", address)
			if err != nil {
				return nil, fmt.Errorf("rfb dial %s: %w", address, err)
			}
		}
	} else {
		d := net.Dialer{Timeout: opts.DialTimeout}
		conn, err = d.DialContext(ctx, "tcp", address)
		if err != nil {
			return nil, fmt.Errorf("rfb dial %s: %w", address, err)
		}
	}
	// 握手阶段的读也受 deadline 约束；握手完成后每次读前会用 ctx 重设。
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(opts.ReadTimeout))
	}
	c := &Client{conn: conn, br: bufio.NewReaderSize(conn, 64<<10), opts: opts}
	if err := c.handshake(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return c, nil
}

// handshake 完成版本协商、安全类型协商与 ServerInit。
func (c *Client) handshake() error {
	// ServerHello: "RFB 003.008\n"
	var hello [12]byte
	if _, err := io.ReadFull(c.br, hello[:]); err != nil {
		return fmt.Errorf("rfb read version: %w", err)
	}
	if string(hello[:4]) != "RFB " || hello[11] != '\n' {
		return fmt.Errorf("rfb: bad version banner %q", string(hello[:]))
	}
	major, err := strconv.Atoi(string(hello[4:7]))
	if err != nil || major != 3 {
		return fmt.Errorf("rfb: unsupported server version %q", string(hello[4:11]))
	}
	minor, err := strconv.Atoi(string(hello[8:11]))
	if err != nil {
		return fmt.Errorf("rfb: bad minor version %q", string(hello[8:11]))
	}
	ourMinor := 8
	switch {
	case minor <= 3:
		ourMinor = 3
	case minor < 8:
		ourMinor = 7
	}
	version := fmt.Sprintf("RFB 003.%03d\n", ourMinor)
	if _, err := c.conn.Write([]byte(version)); err != nil {
		return fmt.Errorf("rfb write version: %w", err)
	}

	if ourMinor == 3 {
		// 3.3：服务端直接指定一个安全类型。
		secType, err := c.readU8()
		if err != nil {
			return err
		}
		if secType == 0 {
			return fmt.Errorf("rfb: server refused connection: %s", c.readReason())
		}
		if err := c.authenticate(secType); err != nil {
			return err
		}
	} else {
		// 3.7/3.8：服务端给类型列表。
		count, err := c.readU8()
		if err != nil {
			return err
		}
		if count == 0 {
			return fmt.Errorf("rfb: server refused connection: %s", c.readReason())
		}
		types := make([]byte, count)
		if _, err := io.ReadFull(c.br, types); err != nil {
			return fmt.Errorf("rfb read security types: %w", err)
		}
		choice := byte(0)
		for _, t := range types {
			if t == SecurityNone {
				choice = SecurityNone
				break
			}
		}
		// 没有 None 时才尝试 VNC auth；调用方没给密码就给明确错误。
		if choice == 0 {
			for _, t := range types {
				if t == SecurityVNCAuth {
					choice = SecurityVNCAuth
					break
				}
			}
		}
		if choice == 0 {
			return fmt.Errorf("rfb: no supported security type (server offered %v; supported: None, VNC auth)", types)
		}
		if _, err := c.conn.Write([]byte{choice}); err != nil {
			return fmt.Errorf("rfb write security choice: %w", err)
		}
		if err := c.authenticate(choice); err != nil {
			return err
		}
		if ourMinor >= 8 {
			// 3.8 的 SecurityResult 对 None 也会发。
			result, err := c.readU32()
			if err != nil {
				return err
			}
			if result != 0 {
				reason := ""
				if text, rerr := c.readReasonOrEmpty(); rerr == nil {
					reason = text
				}
				return fmt.Errorf("rfb: security handshake failed: %s", reason)
			}
		}
	}

	// ClientInit: shared=1（与其它观看者共享，不踢掉已有会话）。
	if _, err := c.conn.Write([]byte{1}); err != nil {
		return fmt.Errorf("rfb write client init: %w", err)
	}
	if err := c.readServerInit(); err != nil {
		return err
	}
	// 先 SetPixelFormat 再 SetEncodings，并且**放在同一次写里**——这是
	// SDS824X HD 自带 noVNC 的固定形态（它把 PF+SetEncodings+首个 FBU 拼成
	// 一帧发）。我们请求服务端**自己声明的原生格式**，解码器本来就按
	// ServerInit 的格式工作。
	return c.setPixelFormatAndEncodings(c.opts.Encodings)
}

// setPixelFormatAndEncodings 把 SetPixelFormat（类型 0）与 SetEncodings
// （类型 2）拼成一条消息发出。分开写在同一台固件上曾被证实会让 VNC 守护
// 进程退出（见 ws.go 文件头的实测记录），所以这里不拆。
func (c *Client) setPixelFormatAndEncodings(encodings []int32) error {
	buf := make([]byte, 20)
	buf[0] = 0 // SetPixelFormat
	buf[4] = c.pf.BitsPerPixel
	buf[5] = c.pf.Depth
	buf[6] = c.pf.BigEndian
	buf[7] = c.pf.TrueColour
	binary.BigEndian.PutUint16(buf[8:10], c.pf.RedMax)
	binary.BigEndian.PutUint16(buf[10:12], c.pf.GreenMax)
	binary.BigEndian.PutUint16(buf[12:14], c.pf.BlueMax)
	buf[14] = c.pf.RedShift
	buf[15] = c.pf.GreenShift
	buf[16] = c.pf.BlueShift
	enc := make([]byte, 4+4*len(encodings))
	enc[0] = 2 // SetEncodings
	binary.BigEndian.PutUint16(enc[2:4], uint16(len(encodings)))
	for i, id := range encodings {
		binary.BigEndian.PutUint32(enc[4+i*4:], uint32(id))
	}
	if _, err := c.conn.Write(append(buf, enc...)); err != nil {
		return fmt.Errorf("rfb write pixel format + encodings: %w", err)
	}
	return nil
}

// authenticate 执行选定安全类型的认证动作（不读 3.8 的 SecurityResult）。
func (c *Client) authenticate(securityType byte) error {
	switch securityType {
	case SecurityNone:
		return nil
	case SecurityVNCAuth:
		if c.opts.Password == "" {
			return fmt.Errorf("rfb: server requires VNC authentication but no password was configured")
		}
		var challenge [16]byte
		if _, err := io.ReadFull(c.br, challenge[:]); err != nil {
			return fmt.Errorf("rfb read vnc challenge: %w", err)
		}
		response, err := vncAuthResponse(c.opts.Password, challenge[:])
		if err != nil {
			return err
		}
		if _, err := c.conn.Write(response); err != nil {
			return fmt.Errorf("rfb write vnc response: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("rfb: unsupported security type %d (only None and VNC auth are implemented)", securityType)
	}
}

// vncAuthResponse 按 RFB 规范做 DES 挑战应答：
// 密码截断/补零到 8 字节，每个字节的位序反转，作为两个 DES key 加密 16 字节挑战。
func vncAuthResponse(password string, challenge []byte) ([]byte, error) {
	key := make([]byte, 8)
	copy(key, []byte(password))
	for i := range key {
		key[i] = reverseBits(key[i])
	}
	block, err := des.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("rfb: vnc auth key: %w", err)
	}
	out := make([]byte, 16)
	block.Encrypt(out[0:8], challenge[0:8])
	block.Encrypt(out[8:16], challenge[8:16])
	return out, nil
}

func reverseBits(b byte) byte {
	b = (b&0xF0)>>4 | (b&0x0F)<<4
	b = (b&0xCC)>>2 | (b&0x33)<<2
	b = (b&0xAA)>>1 | (b&0x55)<<1
	return b
}

func (c *Client) readServerInit() error {
	var fixed [24]byte
	if _, err := io.ReadFull(c.br, fixed[:]); err != nil {
		return fmt.Errorf("rfb read server init: %w", err)
	}
	c.width = int(binary.BigEndian.Uint16(fixed[0:2]))
	c.height = int(binary.BigEndian.Uint16(fixed[2:4]))
	c.pf = PixelFormat{
		BitsPerPixel: fixed[4], Depth: fixed[5], BigEndian: fixed[6], TrueColour: fixed[7],
		RedMax: binary.BigEndian.Uint16(fixed[8:10]), GreenMax: binary.BigEndian.Uint16(fixed[10:12]),
		BlueMax:  binary.BigEndian.Uint16(fixed[12:14]),
		RedShift: fixed[14], GreenShift: fixed[15], BlueShift: fixed[16],
	}
	nameLen := int(binary.BigEndian.Uint32(fixed[20:24]))
	if nameLen < 0 || nameLen > 4096 {
		return fmt.Errorf("rfb: bad desktop name length %d", nameLen)
	}
	name := make([]byte, nameLen)
	if _, err := io.ReadFull(c.br, name); err != nil {
		return fmt.Errorf("rfb read desktop name: %w", err)
	}
	c.name = strings.TrimSpace(string(name))
	if c.width <= 0 || c.height <= 0 || c.width > 8192 || c.height > 8192 {
		return fmt.Errorf("rfb: implausible framebuffer %dx%d", c.width, c.height)
	}
	switch c.pf.BitsPerPixel {
	case 8, 16, 32:
	default:
		return fmt.Errorf("rfb: unsupported bits-per-pixel %d", c.pf.BitsPerPixel)
	}
	if c.pf.TrueColour == 0 {
		return fmt.Errorf("rfb: colour-map framebuffers are not supported (only true-colour)")
	}
	c.fb = image.NewRGBA(image.Rect(0, 0, c.width, c.height))
	return nil
}

// RequestUpdate 发一次 FramebufferUpdateRequest。
//
// incremental=false 表示"要整屏"（第一次取帧）；true 表示"只要上次之后的
// 变化区域"。服务端没有变化时可能把请求挂着不回——这正是我们希望的
// （不白烧 CPU），所以读端必须有 deadline/ctx 取消。
func (c *Client) RequestUpdate(ctx context.Context, incremental bool) error {
	if err := c.applyDeadline(ctx); err != nil {
		return err
	}
	buf := make([]byte, 10)
	buf[0] = 3 // FramebufferUpdateRequest
	if incremental {
		buf[1] = 1
	}
	binary.BigEndian.PutUint16(buf[2:4], 0)
	binary.BigEndian.PutUint16(buf[4:6], 0)
	binary.BigEndian.PutUint16(buf[6:8], uint16(c.width))
	binary.BigEndian.PutUint16(buf[8:10], uint16(c.height))
	if _, err := c.conn.Write(buf); err != nil {
		return fmt.Errorf("rfb write update request: %w", err)
	}
	return nil
}

// Update 是一次 FramebufferUpdate 的结果。
type Update struct {
	Rectangles int
	// Changed 表示这次更新确实动了像素（哪怕是 0 个矩形也可能是服务端空应答）。
	Changed bool
}

// ReadUpdate 读取并处理一条完整的 FramebufferUpdate（期间收到 Bell/CutText
// 会自动跳过）。返回后 framebuffer 已更新。
func (c *Client) ReadUpdate(ctx context.Context) (Update, error) {
	if err := c.applyDeadline(ctx); err != nil {
		return Update{}, err
	}
	for {
		msgType, err := c.readU8()
		if err != nil {
			return Update{}, err
		}
		switch msgType {
		case 0: // FramebufferUpdate
			return c.readFramebufferUpdate()
		case 1: // SetColourMapEntries
			if err := c.skipColourMapEntries(); err != nil {
				return Update{}, err
			}
		case 2: // Bell
			// 无载荷
		case 3: // ServerCutText
			if err := c.skipServerCutText(); err != nil {
				return Update{}, err
			}
		default:
			return Update{}, fmt.Errorf("rfb: unexpected server message type %d", msgType)
		}
	}
}

// ReadFrame 请求并读取一帧完整画面（增量=false），返回 framebuffer 的拷贝。
func (c *Client) ReadFrame(ctx context.Context) (*image.RGBA, error) {
	if err := c.RequestUpdate(ctx, false); err != nil {
		return nil, err
	}
	if _, err := c.ReadUpdate(ctx); err != nil {
		return nil, err
	}
	return c.Snapshot(), nil
}

// Snapshot 返回 framebuffer 的深拷贝（调用方可以安全地拿去编码，不受下一次
// 更新影响）。
func (c *Client) Snapshot() *image.RGBA {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := image.NewRGBA(c.fb.Rect)
	copy(out.Pix, c.fb.Pix)
	return out
}

// Width / Height / Name / PixelFormat 是 ServerInit 的只读信息。
func (c *Client) Width() int               { return c.width }
func (c *Client) Height() int              { return c.height }
func (c *Client) Name() string             { return c.name }
func (c *Client) PixelFormat() PixelFormat { return c.pf }
func (c *Client) Frames() uint64           { return c.seq }

// Close 关闭底层连接。不发送任何协议消息——服务端看到的就是一次普通的
// 客户端离开（不会触发复位/停止采集之类）。
func (c *Client) Close() error {
	if c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

/* ---------------- 帧数据解析 ---------------- */

func (c *Client) readFramebufferUpdate() (Update, error) {
	if _, err := c.readU8(); err != nil { // padding
		return Update{}, err
	}
	count, err := c.readU16()
	if err != nil {
		return Update{}, err
	}
	update := Update{Rectangles: int(count)}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := 0; i < int(count); i++ {
		x, err := c.readU16()
		if err != nil {
			return Update{}, err
		}
		y, err := c.readU16()
		if err != nil {
			return Update{}, err
		}
		w, err := c.readU16()
		if err != nil {
			return Update{}, err
		}
		h, err := c.readU16()
		if err != nil {
			return Update{}, err
		}
		enc, err := c.readI32()
		if err != nil {
			return Update{}, err
		}
		switch enc {
		case EncRaw:
			if err := c.readRawRect(int(x), int(y), int(w), int(h)); err != nil {
				return Update{}, err
			}
			update.Changed = true
		case EncHextile:
			if err := c.readHextileRect(int(x), int(y), int(w), int(h)); err != nil {
				return Update{}, err
			}
			update.Changed = true
		case EncCopyRect:
			if err := c.readCopyRect(int(x), int(y), int(w), int(h)); err != nil {
				return Update{}, err
			}
			update.Changed = true
		case EncDesktopSize:
			// 伪编码：宽高放在 x/y 里，无像素数据。
			if err := c.resize(int(x), int(y)); err != nil {
				return Update{}, err
			}
			update.Changed = true
		case EncLastRect:
			// LastRect 表示"这条更新就到这里"，提前结束循环。
			update.Rectangles = i
			return update, nil
		case EncCursor:
			if err := c.skipCursor(int(w), int(h)); err != nil {
				return Update{}, err
			}
		default:
			return Update{}, fmt.Errorf("rfb: unsupported encoding %d (implemented: Raw, Hextile, CopyRect, DesktopSize)", enc)
		}
	}
	c.seq++
	return update, nil
}

// resize 按 DesktopSize 伪编码调整 framebuffer 尺寸（保留重叠区域）。
func (c *Client) resize(w, h int) error {
	if w <= 0 || h <= 0 || w > 8192 || h > 8192 {
		return fmt.Errorf("rfb: implausible desktop size %dx%d", w, h)
	}
	if w == c.width && h == c.height {
		return nil
	}
	next := image.NewRGBA(image.Rect(0, 0, w, h))
	copyRect(next, c.fb, image.Rect(0, 0, minInt(w, c.width), minInt(h, c.height)))
	c.width, c.height, c.fb = w, h, next
	return nil
}

func (c *Client) readRawRect(x, y, w, h int) error {
	if err := c.checkRect(x, y, w, h); err != nil {
		return err
	}
	pxSize := int(c.pf.BitsPerPixel) / 8
	buf := make([]byte, w*h*pxSize)
	if _, err := io.ReadFull(c.br, buf); err != nil {
		return fmt.Errorf("rfb read raw rect: %w", err)
	}
	for row := 0; row < h; row++ {
		for col := 0; col < w; col++ {
			off := (row*w + col) * pxSize
			c.setPixel(x+col, y+row, buf[off:off+pxSize])
		}
	}
	return nil
}

func (c *Client) readCopyRect(x, y, w, h int) error {
	if err := c.checkRect(x, y, w, h); err != nil {
		return err
	}
	srcX, err := c.readU16()
	if err != nil {
		return err
	}
	srcY, err := c.readU16()
	if err != nil {
		return err
	}
	if err := c.checkRect(int(srcX), int(srcY), w, h); err != nil {
		return fmt.Errorf("rfb copyrect source: %w", err)
	}
	// Go 的 image 没有高效的原地 blit，直接按行拷贝（1024x600 量级足够）。
	for row := 0; row < h; row++ {
		copy(
			c.fb.Pix[(y+row)*c.fb.Stride+x*4:(y+row)*c.fb.Stride+(x+w)*4],
			c.fb.Pix[(int(srcY)+row)*c.fb.Stride+int(srcX)*4:(int(srcY)+row)*c.fb.Stride+(int(srcX)+w)*4],
		)
	}
	return nil
}

// readHextileRect 解码 Hextile：16x16 瓦片，每瓦片一个 subencoding 字节。
func (c *Client) readHextileRect(x, y, w, h int) error {
	if err := c.checkRect(x, y, w, h); err != nil {
		return err
	}
	pxSize := int(c.pf.BitsPerPixel) / 8
	var background, foreground []byte
	for tileY := 0; tileY < h; tileY += 16 {
		for tileX := 0; tileX < w; tileX += 16 {
			tw := minInt(16, w-tileX)
			th := minInt(16, h-tileY)
			sub, err := c.readU8()
			if err != nil {
				return err
			}
			if sub&1 != 0 { // Raw 瓦片
				buf := make([]byte, tw*th*pxSize)
				if _, err := io.ReadFull(c.br, buf); err != nil {
					return fmt.Errorf("rfb read hextile raw tile: %w", err)
				}
				for row := 0; row < th; row++ {
					for col := 0; col < tw; col++ {
						off := (row*tw + col) * pxSize
						c.setPixel(x+tileX+col, y+tileY+row, buf[off:off+pxSize])
					}
				}
				continue
			}
			if sub&2 != 0 { // BackgroundSpecified
				background = make([]byte, pxSize)
				if _, err := io.ReadFull(c.br, background); err != nil {
					return err
				}
			}
			if sub&4 != 0 { // ForegroundSpecified
				foreground = make([]byte, pxSize)
				if _, err := io.ReadFull(c.br, foreground); err != nil {
					return err
				}
			}
			// SubrectsColoured 时**不会**发 foreground（每个子矩形自带颜色），
			// 只有非彩色子矩形才依赖 foreground。旧实现要求两者都有，遇到
			// `0x1a`（BG|AnySubrects|SubrectsColoured）这种合法组合会误报
			// "tile without foreground" 并让整条流错位。
			if background == nil {
				return fmt.Errorf("rfb: hextile tile without background (subencoding %#x)", sub)
			}
			if sub&8 != 0 && sub&16 == 0 && foreground == nil {
				return fmt.Errorf("rfb: hextile tile without foreground for coloured subrects (subencoding %#x)", sub)
			}
			// 先铺背景。
			bg := c.decodePixel(background)
			for row := 0; row < th; row++ {
				for col := 0; col < tw; col++ {
					c.setPixelRGBA(x+tileX+col, y+tileY+row, bg)
				}
			}
			if sub&8 == 0 { // 无子矩形
				continue
			}
			subCount, err := c.readU8()
			if err != nil {
				return err
			}
			for i := 0; i < int(subCount); i++ {
				var colour RGBA
				if sub&16 != 0 { // SubrectsColoured
					px := make([]byte, pxSize)
					if _, err := io.ReadFull(c.br, px); err != nil {
						return err
					}
					colour = c.decodePixel(px)
				} else {
					colour = c.decodePixel(foreground)
				}
				geom0, err := c.readU8()
				if err != nil {
					return err
				}
				geom1, err := c.readU8()
				if err != nil {
					return err
				}
				sx := int(geom0 >> 4)
				sy := int(geom0 & 0x0f)
				sw := int(geom1>>4) + 1
				sh := int(geom1&0x0f) + 1
				// 子矩形坐标是**瓦片内**的；裁剪边界也必须相对瓦片
				// （x+tileX+tw / y+tileY+th）。旧实现写成 x+tw/y+th，
				// 把除第一个瓦片外的子矩形全裁掉了——症状是画面只剩左上角
				// 附近零散像素（实测 1024x600 的波形变成一条虚线）。
				for row := 0; row < sh; row++ {
					for col := 0; col < sw; col++ {
						px := x + tileX + sx + col
						py := y + tileY + sy + row
						if px < x+tileX+tw && py < y+tileY+th {
							c.setPixelRGBA(px, py, colour)
						}
					}
				}
			}
		}
	}
	return nil
}

func (c *Client) skipCursor(w, h int) error {
	pxSize := int(c.pf.BitsPerPixel) / 8
	pixels := make([]byte, w*h*pxSize)
	if _, err := io.ReadFull(c.br, pixels); err != nil {
		return fmt.Errorf("rfb read cursor pixels: %w", err)
	}
	mask := make([]byte, ((w+7)/8)*h)
	if _, err := io.ReadFull(c.br, mask); err != nil {
		return fmt.Errorf("rfb read cursor mask: %w", err)
	}
	return nil
}

func (c *Client) skipColourMapEntries() error {
	if _, err := c.readU8(); err != nil { // padding
		return err
	}
	first, err := c.readU16()
	if err != nil {
		return err
	}
	_ = first
	count, err := c.readU16()
	if err != nil {
		return err
	}
	skip := make([]byte, int(count)*6)
	if _, err := io.ReadFull(c.br, skip); err != nil {
		return fmt.Errorf("rfb read colour map: %w", err)
	}
	return nil
}

func (c *Client) skipServerCutText() error {
	var pad [3]byte
	if _, err := io.ReadFull(c.br, pad[:]); err != nil {
		return err
	}
	length, err := c.readU32()
	if err != nil {
		return err
	}
	if length > 8<<20 {
		return fmt.Errorf("rfb: cut text too large (%d bytes)", length)
	}
	skip := make([]byte, length)
	_, err = io.ReadFull(c.br, skip)
	return err
}

/* ---------------- 低层读写 ---------------- */

func (c *Client) applyDeadline(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(c.opts.ReadTimeout)
	}
	return c.conn.SetDeadline(deadline)
}

func (c *Client) checkRect(x, y, w, h int) error {
	if x < 0 || y < 0 || w < 0 || h < 0 || x+w > c.width || y+h > c.height {
		return fmt.Errorf("rfb: rect %dx%d+%d+%d outside %dx%d framebuffer", w, h, x, y, c.width, c.height)
	}
	return nil
}

func (c *Client) readU8() (byte, error) {
	b, err := c.br.ReadByte()
	if err != nil {
		return 0, wrapReadErr(err)
	}
	return b, nil
}

func (c *Client) readU16() (uint16, error) {
	var buf [2]byte
	if _, err := io.ReadFull(c.br, buf[:]); err != nil {
		return 0, wrapReadErr(err)
	}
	return binary.BigEndian.Uint16(buf[:]), nil
}

func (c *Client) readU32() (uint32, error) {
	var buf [4]byte
	if _, err := io.ReadFull(c.br, buf[:]); err != nil {
		return 0, wrapReadErr(err)
	}
	return binary.BigEndian.Uint32(buf[:]), nil
}

func (c *Client) readI32() (int32, error) {
	v, err := c.readU32()
	return int32(v), err
}

func (c *Client) readReason() string {
	text, err := c.readReasonOrEmpty()
	if err != nil || text == "" {
		return "(no reason given)"
	}
	return text
}

func (c *Client) readReasonOrEmpty() (string, error) {
	length, err := c.readU32()
	if err != nil {
		return "", err
	}
	if length > 4096 {
		return "", fmt.Errorf("reason too long")
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(c.br, buf); err != nil {
		return "", err
	}
	return strings.TrimSpace(string(buf)), nil
}

func wrapReadErr(err error) error {
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return fmt.Errorf("rfb: connection closed by server: %w", err)
	}
	return err
}

/* ---------------- 像素格式 ---------------- */

// RGBA 是解码后的 8 位颜色。
type RGBA struct{ R, G, B, A uint8 }

func (c *Client) decodePixel(px []byte) RGBA {
	pf := c.pf
	var value uint32
	switch pf.BitsPerPixel {
	case 8:
		value = uint32(px[0])
	case 16:
		if pf.BigEndian != 0 {
			value = uint32(binary.BigEndian.Uint16(px))
		} else {
			value = uint32(binary.LittleEndian.Uint16(px))
		}
	case 32:
		if pf.BigEndian != 0 {
			value = binary.BigEndian.Uint32(px)
		} else {
			value = binary.LittleEndian.Uint32(px)
		}
	}
	r := scaleChannel((value>>pf.RedShift)&uint32(pf.RedMax), pf.RedMax)
	g := scaleChannel((value>>pf.GreenShift)&uint32(pf.GreenMax), pf.GreenMax)
	b := scaleChannel((value>>pf.BlueShift)&uint32(pf.BlueMax), pf.BlueMax)
	return RGBA{R: r, G: g, B: b, A: 255}
}

func scaleChannel(value uint32, max uint16) uint8 {
	if max == 0 {
		return 0
	}
	return uint8((value * 255) / uint32(max))
}

func (c *Client) setPixel(x, y int, px []byte) { c.setPixelRGBA(x, y, c.decodePixel(px)) }

func (c *Client) setPixelRGBA(x, y int, colour RGBA) {
	if x < 0 || y < 0 || x >= c.width || y >= c.height {
		return
	}
	off := y*c.fb.Stride + x*4
	c.fb.Pix[off] = colour.R
	c.fb.Pix[off+1] = colour.G
	c.fb.Pix[off+2] = colour.B
	c.fb.Pix[off+3] = 255
}

func copyRect(dst, src *image.RGBA, r image.Rectangle) {
	for y := r.Min.Y; y < r.Max.Y; y++ {
		copy(
			dst.Pix[y*dst.Stride+r.Min.X*4:y*dst.Stride+r.Max.X*4],
			src.Pix[y*src.Stride+r.Min.X*4:y*src.Stride+r.Max.X*4],
		)
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
