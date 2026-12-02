package rfb

// 本文件给 RFB 客户端加一条 **WebSocket 传输**（RFC 6455 的最小客户端侧实现）。
//
// 为什么需要它（2026-12-01 实测）：Siglent SDS824X HD 的 5900 端口同时"看起来"
// 接受裸 RFB——连接后能收到 `RFB 003.008\n`，但客户端一旦发出 SetEncodings /
// FramebufferUpdateRequest，服务端就断开连接，**并且整个 VNC 守护进程退出**
// （5900 从 refused 变 timeout，80/5025/21 照常；只有重启仪器才恢复）。
// 而示波器自带的 web UI（noVNC）走的是 `ws://<ip>:5900/websockify`，可以正常
// 看屏并操作面板。因此对这台设备**唯一安全的传输是 WebSocket**，裸 RFB 会把
// 服务打死。这不是"保险起见"，是实测过的硬约束。
//
// 实现刻意只覆盖客户端需要的子集：
//   - 握手：HTTP Upgrade + Sec-WebSocket-Key/Accept 校验（SHA-1 + base64 标准库）；
//   - 数据帧：只发二进制帧（客户端必须加掩码）；接收时兼容分片、文本帧（忽略）、
//     ping（回 pong）、close；
//   - 超长帧（>64KB）用 126/127 长度扩展；读侧支持任意分片组合。
//
// 不做：扩展协商（permessage-deflate）、子协议校验（请求里带 binary，但响应
// 不强制要求回显——不同固件的 websockify 行为不一致）。

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// wsGUID 是 RFC 6455 的固定拼接串。
const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// wsConn 把 WebSocket 连接包装成 net.Conn：
//
//	Write(p) → 一个二进制帧（客户端掩码）
//	Read(p)  → 按字节流返回二进制帧的载荷（跨帧拼接）
type wsConn struct {
	conn net.Conn
	br   *bufio.Reader
	// mode 是 RFB 字节在 WebSocket 里的封装方式：
	//   "binary" — 每个 WS 二进制帧就是一段 RFB 字节（现代 noVNC 首选）；
	//   "base64" — 文本帧里装 base64 的 RFB 字节（SDS824X HD 自带的老版
	//              noVNC 就是这种：它只请求 'base64' 子协议）。
	mode string

	writeMu sync.Mutex

	readBuf []byte // 已解出的、还没被 Read 消费的载荷
	closed  bool
}

func dialWebSocket(ctx context.Context, address, path string, timeout time.Duration) (net.Conn, error) {
	if path == "" {
		path = "/websockify"
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, fmt.Errorf("websocket dial %s: %w", address, err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(timeout))
	}
	ws, err := wsHandshake(conn, address, path)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return ws, nil
}

// wsHandshake 发 HTTP Upgrade 并校验 101 + Sec-WebSocket-Accept。
func wsHandshake(conn net.Conn, address, path string) (*wsConn, error) {
	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyBytes)
	host := address
	req := "GET " + path + " HTTP/1.1\r\n" +
		"Host: " + host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Sec-WebSocket-Protocol: base64\r\n" +
		"Origin: http://" + host + "\r\n" +
		"\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		return nil, fmt.Errorf("websocket handshake write: %w", err)
	}
	br := bufio.NewReaderSize(conn, 64<<10)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		return nil, fmt.Errorf("websocket handshake read: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return nil, fmt.Errorf("websocket upgrade rejected: %s", resp.Status)
	}
	if !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") {
		return nil, fmt.Errorf("websocket upgrade missing Upgrade header")
	}
	want := base64.StdEncoding.EncodeToString(sha1Sum(key + wsGUID))
	if got := resp.Header.Get("Sec-WebSocket-Accept"); got != "" && got != want {
		return nil, fmt.Errorf("websocket accept mismatch: %q", got)
	}
	mode := "base64" // 服务端不回声子协议时按 base64（老 noVNC 的默认）
	if strings.EqualFold(resp.Header.Get("Sec-WebSocket-Protocol"), "binary") {
		mode = "binary"
	}
	return &wsConn{conn: conn, br: br, mode: mode}, nil
}

func sha1Sum(text string) []byte {
	sum := sha1.Sum([]byte(text))
	return sum[:]
}

func (w *wsConn) Read(p []byte) (int, error) {
	for len(w.readBuf) == 0 {
		if err := w.readFrame(); err != nil {
			return 0, err
		}
	}
	n := copy(p, w.readBuf)
	w.readBuf = w.readBuf[n:]
	return n, nil
}

// readFrame 读一个完整的服务端帧；二进制载荷进 readBuf，控制帧就地处理。
func (w *wsConn) readFrame() error {
	var header [2]byte
	if _, err := io.ReadFull(w.br, header[:]); err != nil {
		return err
	}
	fin := header[0]&0x80 != 0
	opcode := header[0] & 0x0f
	masked := header[1]&0x80 != 0
	length := uint64(header[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(w.br, ext[:]); err != nil {
			return err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(w.br, ext[:]); err != nil {
			return err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > 16<<20 {
		return fmt.Errorf("websocket frame too large: %d bytes", length)
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(w.br, mask[:]); err != nil {
			return err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(w.br, payload); err != nil {
		return err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	switch opcode {
	case 0x0: // continuation：追加到现有载荷（分片）
		if w.mode == "base64" {
			decoded, err := base64.StdEncoding.DecodeString(string(payload))
			if err != nil {
				return fmt.Errorf("websocket base64 frame: %w", err)
			}
			w.readBuf = append(w.readBuf, decoded...)
		} else {
			w.readBuf = append(w.readBuf, payload...)
		}
	case 0x1: // text：base64 封装
		decoded, err := base64.StdEncoding.DecodeString(string(payload))
		if err != nil {
			return fmt.Errorf("websocket base64 frame: %w", err)
		}
		w.readBuf = append(w.readBuf, decoded...)
	case 0x2: // binary
		w.readBuf = append(w.readBuf, payload...)
	case 0x8: // close
		return io.EOF
	case 0x9: // ping → pong（控制帧必须回）
		_ = w.writeFrame(0xA, payload)
	case 0xA: // pong：忽略
	default:
		return fmt.Errorf("websocket: unsupported opcode %#x", opcode)
	}
	_ = fin
	return nil
}

// Write 把 p 作为**一个**帧发出（RFB 的消息都很小，不需要分片）。
func (w *wsConn) Write(p []byte) (int, error) {
	if w.mode == "base64" {
		encoded := base64.StdEncoding.EncodeToString(p)
		if err := w.writeFrame(0x1, []byte(encoded)); err != nil {
			return 0, err
		}
		return len(p), nil
	}
	if err := w.writeFrame(0x2, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *wsConn) writeFrame(opcode byte, payload []byte) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	n := len(payload)
	var header []byte
	// 客户端帧必须置掩码位（RFC 6455 §5.3）。
	switch {
	case n < 126:
		header = []byte{0x80 | opcode, 0x80 | byte(n)}
	case n < 65536:
		header = []byte{0x80 | opcode, 0x80 | 126, byte(n >> 8), byte(n)}
	default:
		header = make([]byte, 10)
		header[0] = 0x80 | opcode
		header[1] = 0x80 | 127
		binary.BigEndian.PutUint64(header[2:], uint64(n))
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	frame := make([]byte, 0, len(header)+4+n)
	frame = append(frame, header...)
	frame = append(frame, mask[:]...)
	for i := 0; i < n; i++ {
		frame = append(frame, payload[i]^mask[i%4])
	}
	_, err := w.conn.Write(frame)
	return err
}

func (w *wsConn) Close() error {
	w.writeMu.Lock()
	closed := w.closed
	if !closed {
		w.closed = true
	}
	if !closed {
		// 标准关闭帧（客户端掩码、空载荷）。服务端对 close 帧的处理比直接
		// RST 温和；这个设备的 VNC 守护进程很脆，尽量按协议告辞。
		mask := []byte{1, 2, 3, 4}
		_, _ = w.conn.Write([]byte{0x88, 0x80, mask[0], mask[1], mask[2], mask[3]})
	}
	w.writeMu.Unlock()
	return w.conn.Close()
}

func (w *wsConn) LocalAddr() net.Addr                { return w.conn.LocalAddr() }
func (w *wsConn) RemoteAddr() net.Addr               { return w.conn.RemoteAddr() }
func (w *wsConn) SetDeadline(t time.Time) error      { return w.conn.SetDeadline(t) }
func (w *wsConn) SetReadDeadline(t time.Time) error  { return w.conn.SetReadDeadline(t) }
func (w *wsConn) SetWriteDeadline(t time.Time) error { return w.conn.SetWriteDeadline(t) }
