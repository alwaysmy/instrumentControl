package device

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var execLookPath = exec.LookPath

// rawTCPVISA 解析 VISA 形式的裸 socket 资源串：
//
//	TCPIP0::192.168.31.123::5025::SOCKET
var rawTCPVISA = regexp.MustCompile(`(?i)^TCPIP\d*::([^:]+)::(\d+)::SOCKET$`)

// RawTCP 是"LAN SCPI = 带端口的 TCP"那条通路：不做 VISA，纯 net.Dial。
//
// 默认每次查询开一条连接、查完就关（keepalive=false）。这是刻意的：
// 示波器/信号源对长期挂着的 socket 会进异常状态，且多客户端并发同一台设备会串台。
type RawTCP struct {
	address   string
	timeout   time.Duration
	term      string
	keepAlive bool

	mu   sync.Mutex
	conn net.Conn
	br   *bufio.Reader
}

func NewRawTCP(cfg Config) (*RawTCP, error) {
	match := rawTCPVISA.FindStringSubmatch(strings.TrimSpace(cfg.Resource))
	if match == nil {
		return nil, fmt.Errorf("unsupported raw TCP VISA resource %q (want TCPIP0::host::port::SOCKET)", cfg.Resource)
	}
	port, err := strconv.Atoi(match[2])
	if err != nil || port <= 0 || port > 65535 {
		return nil, fmt.Errorf("invalid TCP port in %q", cfg.Resource)
	}
	return &RawTCP{
		address:   net.JoinHostPort(match[1], match[2]),
		timeout:   timeoutOf(cfg),
		term:      cfg.Terminator,
		keepAlive: cfg.KeepAlive,
	}, nil
}

// Address 返回 host:port，便于日志与测试断言。
func (t *RawTCP) Address() string { return t.address }

func (t *RawTCP) dial(ctx context.Context) (net.Conn, *bufio.Reader, error) {
	dialer := net.Dialer{Timeout: t.timeout}
	conn, err := dialer.DialContext(ctx, "tcp", t.address)
	if err != nil {
		return nil, nil, fmt.Errorf("connect %s: %w", t.address, err)
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	return conn, bufio.NewReader(conn), nil
}

func (t *RawTCP) session(ctx context.Context) (net.Conn, *bufio.Reader, func(), error) {
	if !t.keepAlive {
		conn, br, err := t.dial(ctx)
		if err != nil {
			return nil, nil, nil, err
		}
		_ = conn.SetDeadline(time.Now().Add(t.timeout))
		return conn, br, func() { _ = conn.Close() }, nil
	}
	t.mu.Lock()
	if t.conn == nil {
		conn, br, err := t.dial(ctx)
		if err != nil {
			t.mu.Unlock()
			return nil, nil, nil, err
		}
		t.conn, t.br = conn, br
	}
	_ = t.conn.SetDeadline(time.Now().Add(t.timeout))
	conn, br := t.conn, t.br
	return conn, br, func() { t.mu.Unlock() }, nil
}

func (t *RawTCP) Write(ctx context.Context, cmd string) error {
	conn, _, done, err := t.session(ctx)
	if err != nil {
		return err
	}
	defer done()
	if _, err := fmt.Fprintf(conn, "%s%s", cmd, t.term); err != nil {
		t.dropIfKeepAlive()
		return fmt.Errorf("write %q: %w", cmd, err)
	}
	return nil
}

func (t *RawTCP) Query(ctx context.Context, cmd string) (string, error) {
	conn, br, done, err := t.session(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	if _, err := fmt.Fprintf(conn, "%s%s", cmd, t.term); err != nil {
		t.dropIfKeepAlive()
		return "", fmt.Errorf("write %q: %w", cmd, err)
	}
	line, err := readLineLimited(br)
	if err != nil {
		t.dropIfKeepAlive()
		return "", fmt.Errorf("read %q: %w", cmd, err)
	}
	return line, nil
}

func (t *RawTCP) ReadLine(ctx context.Context) (string, error) {
	_, br, done, err := t.session(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	line, err := readLineLimited(br)
	if err != nil {
		t.dropIfKeepAlive()
		return "", err
	}
	return line, nil
}

// QueryBlock 读 IEEE-488.2 二进制块（`#<d><len><payload>`）。
//
// raw socket 没有消息分帧，必须按块头声明的长度循环读满——单次 Read 只会拿到
// 头几个字节（MHO 实测整屏 PNG 97KB，单次 read 只给 6 字节）。
func (t *RawTCP) QueryBlock(ctx context.Context, cmd string, maxBytes int) ([]byte, error) {
	conn, br, done, err := t.session(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if maxBytes <= 0 {
		maxBytes = 32 << 20
	}
	_ = conn.SetDeadline(time.Now().Add(t.timeout + time.Duration(maxBytes/1_000_000)*time.Second))
	if _, err := fmt.Fprintf(conn, "%s%s", cmd, t.term); err != nil {
		t.dropIfKeepAlive()
		return nil, fmt.Errorf("write %q: %w", cmd, err)
	}
	data, err := ReadTMCBlock(br, maxBytes)
	if err != nil {
		t.dropIfKeepAlive()
		return nil, err
	}
	return data, nil
}

// Session 开一条作用域连接：一次状态读取/一次操作共用一条 TCP 连接，用完即关。
// 这是轮询的默认粒度——不长期占住设备通道，也不为每条查询重连。
func (t *RawTCP) Session(ctx context.Context) (Conn, error) {
	conn, br, err := t.dial(ctx)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(t.timeout))
	return &rawTCPSession{conn: conn, br: br, timeout: t.timeout, term: t.term}, nil
}

type rawTCPSession struct {
	conn    net.Conn
	br      *bufio.Reader
	timeout time.Duration
	term    string
	closed  bool
}

func (s *rawTCPSession) Write(ctx context.Context, cmd string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_ = s.conn.SetDeadline(time.Now().Add(s.timeout))
	if _, err := fmt.Fprintf(s.conn, "%s%s", cmd, s.term); err != nil {
		return fmt.Errorf("write %q: %w", cmd, err)
	}
	return nil
}

func (s *rawTCPSession) Query(ctx context.Context, cmd string) (string, error) {
	if err := s.Write(ctx, cmd); err != nil {
		return "", err
	}
	return s.ReadLine(ctx)
}

func (s *rawTCPSession) ReadLine(context.Context) (string, error) {
	_ = s.conn.SetDeadline(time.Now().Add(s.timeout))
	return readLineLimited(s.br)
}

func (s *rawTCPSession) QueryBlock(ctx context.Context, cmd string, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = 32 << 20
	}
	if err := s.Write(ctx, cmd); err != nil {
		return nil, err
	}
	_ = s.conn.SetDeadline(time.Now().Add(s.timeout + time.Duration(maxBytes/1_000_000)*time.Second))
	return ReadTMCBlock(s.br, maxBytes)
}

func (s *rawTCPSession) Clear(context.Context) error { return nil }

func (s *rawTCPSession) IFC(context.Context) error {
	return fmt.Errorf("IFC is not available on raw TCP transport")
}

func (s *rawTCPSession) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	return s.conn.Close()
}

func (t *RawTCP) Clear(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.conn != nil {
		_ = t.conn.Close()
		t.conn, t.br = nil, nil
	}
	return nil
}

// IFC 对裸 socket 无意义（GPIB 才有），显式报错而不是假装成功。
func (t *RawTCP) IFC(context.Context) error {
	return fmt.Errorf("IFC is not available on raw TCP transport")
}

func (t *RawTCP) Close() error {
	return t.Clear(context.Background())
}

func (t *RawTCP) dropIfKeepAlive() {
	if !t.keepAlive {
		return
	}
	t.mu.Lock()
	if t.conn != nil {
		_ = t.conn.Close()
		t.conn, t.br = nil, nil
	}
	t.mu.Unlock()
}

func readLineLimited(br *bufio.Reader) (string, error) {
	line, err := br.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// ReadTMCBlock 读一个 IEEE-488.2 块：`#<digits><length><payload>`；`#0` 表示
// 无长度声明、靠连接结束/EOI 终止（这里按 maxBytes 兜底）。
func ReadTMCBlock(br *bufio.Reader, maxBytes int) ([]byte, error) {
	head, err := br.ReadByte()
	if err != nil {
		return nil, err
	}
	if head != '#' {
		// 不是块：按一行文本返回，便于调用方看到设备说了什么
		line, _ := br.ReadString('\n')
		return nil, fmt.Errorf("expected IEEE-488.2 block header, got %q%s", string(head), line)
	}
	digitByte, err := br.ReadByte()
	if err != nil {
		return nil, err
	}
	if digitByte < '0' || digitByte > '9' {
		return nil, fmt.Errorf("invalid block length digit %q", string(digitByte))
	}
	ndigits := int(digitByte - '0')
	if ndigits == 0 {
		data, err := br.ReadBytes(0)
		if err != nil && len(data) == 0 {
			return nil, err
		}
		if len(data) > maxBytes {
			return nil, fmt.Errorf("block exceeds %d bytes", maxBytes)
		}
		return data, nil
	}
	lenBuf := make([]byte, ndigits)
	if _, err := io.ReadFull(br, lenBuf); err != nil {
		return nil, err
	}
	size, err := strconv.Atoi(string(lenBuf))
	if err != nil {
		return nil, fmt.Errorf("invalid block length %q", string(lenBuf))
	}
	if size < 0 || size > maxBytes {
		return nil, fmt.Errorf("block length %d exceeds limit %d", size, maxBytes)
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(br, data); err != nil {
		return nil, err
	}
	// 尾随换行可有可无
	if b, err := br.Peek(1); err == nil && (b[0] == '\n' || b[0] == '\r') {
		_, _ = br.ReadByte()
	}
	return data, nil
}
