// Package rfbtest 提供一个进程内的最小 RFB 服务器，仅供测试使用。
//
// 它不依赖 testing 包（可以被任何测试文件导入），只做一件事：握手完成后，
// 对每个 FramebufferUpdateRequest 回一帧固定图案（Raw 或 Hextile 编码）。
package rfbtest

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Mode 决定假服务器用哪种编码回帧。
type Mode string

const (
	ModeRaw     Mode = "raw"
	ModeHextile Mode = "hextile"
	// ModeHextileColoured 用"彩色子矩形"覆盖每个瓦片（不指定 foreground），
	// 专门验证解码器的子矩形裁剪与颜色路径。
	ModeHextileColoured Mode = "hextile_coloured"
	// ModeCloseAfterFirst 在收到第一个更新请求后直接断开，用于验证客户端
	// 对"服务端中途关闭"的处理。
	ModeCloseAfterFirst Mode = "close_after_first"
)

// Server 是一个运行在 loopback 上的假 RFB 服务器（只服务一个客户端，
// 客户端断开后 Accept 继续，方便测试重连）。
type Server struct {
	Width, Height int
	Mode          Mode
	// Fill 决定像素颜色，默认按 (x,y) 生成可辨识的图案。
	Fill func(x, y int) (r, g, b uint8)
	// Name 是 ServerInit 里的桌面名。
	Name string

	ln   net.Listener
	done chan struct{}

	websocket bool

	mu        sync.Mutex
	encodings []int32
	requests  int
	clients   int
	closed    atomic.Int64
}

// New 启动一个假服务器（裸 RFB）。调用方必须 Close。
func New(width, height int, mode Mode) (*Server, error) {
	return newServer(width, height, mode, false)
}

// NewWebSocket 启动一个假服务器，前面套一层 RFC 6455 WebSocket（路径
// /websockify），用于验证真实设备的传输方式：SDS824X HD 只认 WebSocket。
func NewWebSocket(width, height int, mode Mode) (*Server, error) {
	return newServer(width, height, mode, true)
}

func newServer(width, height int, mode Mode, websocket bool) (*Server, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &Server{
		Width: width, Height: height, Mode: mode, Name: "rfbtest",
		ln: ln, done: make(chan struct{}), websocket: websocket,
	}
	s.Fill = func(x, y int) (uint8, uint8, uint8) {
		return uint8(x & 0xff), uint8(y & 0xff), 0x80
	}
	go s.serve()
	return s, nil
}

// Addr 返回监听地址（127.0.0.1:port）。
func (s *Server) Addr() string { return s.ln.Addr().String() }

// Encodings 返回客户端最近一次 SetEncodings 的列表。
func (s *Server) Encodings() []int32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int32(nil), s.encodings...)
}

// Requests 返回累计收到的 FramebufferUpdateRequest 数。
func (s *Server) Requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// Clients 返回累计接入过的客户端数（测试重连用）。
func (s *Server) Clients() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clients
}

// ClosedClients 返回累计已断开的客户端连接数。
//
// 流的生命周期测试用它断言"观看者走了 → 上游 VNC 连接真的关了"。
func (s *Server) ClosedClients() int { return int(s.closed.Load()) }

// Close 停止监听并断开当前连接。
func (s *Server) Close() {
	_ = s.ln.Close()
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
	}
}

func (s *Server) serve() {
	defer close(s.done)
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.clients++
		s.mu.Unlock()
		go func(conn net.Conn) {
			defer func() {
				_ = conn.Close()
				s.closed.Add(1)
			}()
			if s.websocket {
				wrapped, err := acceptWebSocket(conn)
				if err != nil {
					return
				}
				_ = s.handle(wrapped)
				return
			}
			_ = s.handle(conn)
		}(conn)
	}
}

func (s *Server) handle(conn net.Conn) error {
	br := bufio.NewReader(conn)
	bw := bufio.NewWriter(conn)
	if _, err := bw.WriteString("RFB 003.008\n"); err != nil {
		return err
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	hello := make([]byte, 12)
	if _, err := io.ReadFull(br, hello); err != nil {
		return err
	}
	if _, err := bw.Write([]byte{1, 1}); err != nil { // 1 个安全类型：None
		return err
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	if _, err := br.ReadByte(); err != nil {
		return err
	}
	if err := binary.Write(bw, binary.BigEndian, uint32(0)); err != nil { // SecurityResult OK
		return err
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	if _, err := br.ReadByte(); err != nil { // ClientInit
		return err
	}
	// ServerInit：32bpp 小端 truecolour。
	if err := binary.Write(bw, binary.BigEndian, uint16(s.Width)); err != nil {
		return err
	}
	if err := binary.Write(bw, binary.BigEndian, uint16(s.Height)); err != nil {
		return err
	}
	pf := []byte{32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0}
	if _, err := bw.Write(pf); err != nil {
		return err
	}
	name := []byte(s.Name)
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
			s.mu.Lock()
			s.encodings = encs
			s.mu.Unlock()
		case 0: // SetPixelFormat
			if _, err := br.Discard(19); err != nil {
				return err
			}
		case 3: // FramebufferUpdateRequest
			var body [9]byte
			if _, err := io.ReadFull(br, body[:]); err != nil {
				return err
			}
			s.mu.Lock()
			s.requests++
			s.mu.Unlock()
			if s.Mode == ModeCloseAfterFirst {
				return nil
			}
			if err := s.writeUpdate(bw); err != nil {
				return err
			}
			if err := bw.Flush(); err != nil {
				return err
			}
		default:
			return fmt.Errorf("rfbtest: unexpected client message %d", msgType)
		}
	}
}

func (s *Server) writeUpdate(bw *bufio.Writer) error {
	enc := int32(0)
	if s.Mode == ModeHextile {
		enc = 5
	}
	bw.WriteByte(0) // FramebufferUpdate
	bw.WriteByte(0) // padding
	if err := binary.Write(bw, binary.BigEndian, uint16(1)); err != nil {
		return err
	}
	binary.Write(bw, binary.BigEndian, uint16(0))
	binary.Write(bw, binary.BigEndian, uint16(0))
	binary.Write(bw, binary.BigEndian, uint16(s.Width))
	binary.Write(bw, binary.BigEndian, uint16(s.Height))
	if err := binary.Write(bw, binary.BigEndian, uint32(enc)); err != nil {
		return err
	}
	if s.Mode == ModeHextile {
		return s.writeHextileTiles(bw)
	}
	for y := 0; y < s.Height; y++ {
		for x := 0; x < s.Width; x++ {
			r, g, b := s.Fill(x, y)
			if err := binary.Write(bw, binary.LittleEndian, uint32(r)<<16|uint32(g)<<8|uint32(b)); err != nil {
				return err
			}
		}
	}
	return nil
}

// writeHextileTiles 每个 16x16 瓦片发一个"Raw 瓦片"，内容与 Raw 模式同图案——
// 这样两种模式的断言可以直接比较。
func (s *Server) writeHextileTiles(bw *bufio.Writer) error {
	for tileY := 0; tileY < s.Height; tileY += 16 {
		for tileX := 0; tileX < s.Width; tileX += 16 {
			tw := min(16, s.Width-tileX)
			th := min(16, s.Height-tileY)
			bw.WriteByte(1) // Raw 瓦片
			for y := 0; y < th; y++ {
				for x := 0; x < tw; x++ {
					r, g, b := s.Fill(tileX+x, tileY+y)
					if err := binary.Write(bw, binary.LittleEndian, uint32(r)<<16|uint32(g)<<8|uint32(b)); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

/* ---------------- 最小 WebSocket 服务端（测试用） ---------------- */

// acceptWebSocket 完成 HTTP Upgrade 并返回一个按字节流读写的 net.Conn。
func acceptWebSocket(conn net.Conn) (net.Conn, error) {
	br := bufio.NewReader(conn)
	key := ""
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if strings.HasPrefix(strings.ToLower(line), "sec-websocket-key:") {
			key = strings.TrimSpace(line[len("sec-websocket-key:"):])
		}
	}
	if key == "" {
		return nil, fmt.Errorf("rfbtest: missing websocket key")
	}
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n" +
		"Sec-WebSocket-Protocol: binary\r\n" +
		"\r\n"
	if _, err := conn.Write([]byte(resp)); err != nil {
		return nil, err
	}
	return &wsServerConn{conn: conn, br: br}, nil
}

// wsServerConn 把 WebSocket 帧转成字节流（服务端帧不加掩码）。
type wsServerConn struct {
	conn    net.Conn
	br      *bufio.Reader
	buf     []byte
	writeMu sync.Mutex
}

func (c *wsServerConn) Read(p []byte) (int, error) {
	for len(c.buf) == 0 {
		var header [2]byte
		if _, err := io.ReadFull(c.br, header[:]); err != nil {
			return 0, err
		}
		opcode := header[0] & 0x0f
		length := uint64(header[1] & 0x7f)
		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return 0, err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return 0, err
			}
			length = uint64(binary.BigEndian.Uint64(ext[:]))
		}
		var mask [4]byte
		masked := header[1]&0x80 != 0
		if masked {
			if _, err := io.ReadFull(c.br, mask[:]); err != nil {
				return 0, err
			}
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return 0, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
		switch opcode {
		case 0x2, 0x0:
			c.buf = append(c.buf, payload...)
		case 0x8:
			return 0, io.EOF
		case 0x9:
			_ = c.writeFrame(0xA, payload)
		}
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

func (c *wsServerConn) Write(p []byte) (int, error) {
	if err := c.writeFrame(0x2, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *wsServerConn) writeFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	n := len(payload)
	var header []byte
	switch {
	case n < 126:
		header = []byte{0x80 | opcode, byte(n)}
	case n < 65536:
		header = []byte{0x80 | opcode, 126, byte(n >> 8), byte(n)}
	default:
		header = make([]byte, 10)
		header[0] = 0x80 | opcode
		header[1] = 127
		binary.BigEndian.PutUint64(header[2:], uint64(n))
	}
	if _, err := c.conn.Write(append(header, payload...)); err != nil {
		return err
	}
	return nil
}

func (c *wsServerConn) Close() error                       { return c.conn.Close() }
func (c *wsServerConn) LocalAddr() net.Addr                { return c.conn.LocalAddr() }
func (c *wsServerConn) RemoteAddr() net.Addr               { return c.conn.RemoteAddr() }
func (c *wsServerConn) SetDeadline(t time.Time) error      { return c.conn.SetDeadline(t) }
func (c *wsServerConn) SetReadDeadline(t time.Time) error  { return c.conn.SetReadDeadline(t) }
func (c *wsServerConn) SetWriteDeadline(t time.Time) error { return c.conn.SetWriteDeadline(t) }
