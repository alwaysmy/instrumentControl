package device

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Visa 通过原生辅助进程（native/visa-helper）走 VISA。
//
// 为什么不用 cgo 直连：本机 GPIB 只有 Keysight IO Libraries 的 ktvisa32.dll 能用，
// 且必须先 SetDllDirectoryW 到套件 bin 并预加载 ioGPIB.dll/ioGpibIntfc.dll，
// 否则系统 visa32.dll 报 VI_ERROR_LIBRARY_NFOUND。这些是进程级副作用，
// 放在独立子进程里做最干净（也便于以后换成 SICL 或厂商 DLL 而不动宿主）。
//
// 协议（stdin/stdout 逐行，参数 base64）：
//
//	READY <b64 dllpath>     启动时
//	OPEN <b64 resource>     OK | ERR <b64 msg>
//	WRITE <b64 data>        OK <n>
//	QUERY <b64 data>        OK <b64 data>
//	READ <max>              OK <b64 data>
//	CLEAR / IFC / CLOSE     OK
type Visa struct {
	helper  string
	dllPath string
	timeout time.Duration
	term    string

	mu     sync.Mutex
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	reader *bufio.Reader
	dll    string
}

func NewVisa(cfg Config) (*Visa, error) {
	helper, err := ResolveHelper(cfg.HelperPath)
	if err != nil {
		return nil, err
	}
	v := &Visa{
		helper: helper, dllPath: cfg.DLLPath,
		timeout: timeoutOf(cfg), term: cfg.Terminator,
	}
	if err := v.start(cfg.Resource); err != nil {
		return nil, err
	}
	return v, nil
}

// DLL 返回实际加载的 VISA 库路径（诊断用：能区分 ktvisa32 与系统 visa32）。
func (v *Visa) DLL() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.dll
}

func (v *Visa) start(resource string) error {
	args := []string{}
	if v.dllPath != "" {
		args = append(args, "--dll", v.dllPath)
	}
	args = append(args, "--timeout-ms", strconv.Itoa(int(v.timeout.Milliseconds())))
	cmd := exec.Command(v.helper, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", v.helper, err)
	}
	v.cmd, v.stdin, v.reader = cmd, stdin, bufio.NewReaderSize(stdout, 64<<10)
	ready, err := v.readLine(10 * time.Second)
	if err != nil {
		_ = v.kill()
		return fmt.Errorf("visa-helper handshake: %w", err)
	}
	if strings.HasPrefix(ready, "ERR ") {
		_ = v.kill()
		return fmt.Errorf("visa-helper init failed: %s", decodeErr(ready))
	}
	if !strings.HasPrefix(ready, "READY ") {
		_ = v.kill()
		return fmt.Errorf("unexpected visa-helper greeting %q", ready)
	}
	v.dll = decodeB64(strings.TrimPrefix(ready, "READY "))
	resp, err := v.roundTrip("OPEN "+base64.StdEncoding.EncodeToString([]byte(resource)), v.timeout)
	if err != nil {
		_ = v.kill()
		return err
	}
	if strings.HasPrefix(resp, "ERR ") {
		_ = v.kill()
		return fmt.Errorf("open %s: %s", resource, decodeErr(resp))
	}
	return nil
}

func (v *Visa) roundTrip(line string, timeout time.Duration) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.roundTripLocked(line, timeout)
}

func (v *Visa) roundTripLocked(line string, timeout time.Duration) (string, error) {
	if v.stdin == nil {
		return "", fmt.Errorf("visa session is closed")
	}
	if _, err := io.WriteString(v.stdin, line+"\n"); err != nil {
		return "", err
	}
	return v.readLine(timeout)
}

func (v *Visa) readLine(timeout time.Duration) (string, error) {
	type result struct {
		line string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		line, err := v.reader.ReadString('\n')
		ch <- result{strings.TrimRight(line, "\r\n"), err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return "", r.err
		}
		return r.line, nil
	case <-time.After(timeout + 5*time.Second):
		_ = v.kill()
		return "", fmt.Errorf("visa-helper did not answer within %s", timeout+5*time.Second)
	}
}

func (v *Visa) Query(ctx context.Context, cmd string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	resp, err := v.roundTrip("QUERY "+base64.StdEncoding.EncodeToString([]byte(cmd+terminator(v.term))), v.timeout)
	if err != nil {
		return "", fmt.Errorf("query %q: %w", cmd, err)
	}
	if strings.HasPrefix(resp, "ERR ") {
		return "", fmt.Errorf("query %q: %s", cmd, decodeErr(resp))
	}
	if !strings.HasPrefix(resp, "OK ") {
		return "", fmt.Errorf("query %q: unexpected reply %q", cmd, resp)
	}
	return strings.TrimSpace(decodeB64(strings.TrimPrefix(resp, "OK "))), nil
}

func (v *Visa) Write(ctx context.Context, cmd string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	resp, err := v.roundTrip("WRITE "+base64.StdEncoding.EncodeToString([]byte(cmd+terminator(v.term))), v.timeout)
	if err != nil {
		return fmt.Errorf("write %q: %w", cmd, err)
	}
	if strings.HasPrefix(resp, "ERR ") {
		return fmt.Errorf("write %q: %s", cmd, decodeErr(resp))
	}
	return nil
}

// QueryBlock 用于二进制块读取：这里让 helper 直接把整块读回来再 base64 传输。
func (v *Visa) QueryBlock(ctx context.Context, cmd string, maxBytes int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if maxBytes <= 0 {
		maxBytes = 32 << 20
	}
	// 用 BLOCK：让 helper 按 IEEE-488.2 块头声明的长度循环读满。
	// QUERY 只读一次 viRead（上限 64KB），大块（波形/整屏 BMP）会被截断。
	req := "BLOCK " + base64.StdEncoding.EncodeToString([]byte(cmd+terminator(v.term))) + " " + strconv.Itoa(maxBytes)
	resp, err := v.roundTrip(req, v.timeout+30*time.Second)
	if err != nil {
		return nil, fmt.Errorf("query block %q: %w", cmd, err)
	}
	if strings.HasPrefix(resp, "ERR ") {
		return nil, fmt.Errorf("query block %q: %s", cmd, decodeErr(resp))
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(resp, "OK "))
	if err != nil {
		return nil, err
	}
	return TrimTMC(data, maxBytes)
}

func (v *Visa) ReadLine(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	resp, err := v.roundTrip("READ 65536", v.timeout)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(resp, "ERR ") {
		return "", fmt.Errorf("%s", decodeErr(resp))
	}
	return strings.TrimSpace(decodeB64(strings.TrimPrefix(resp, "OK "))), nil
}

func (v *Visa) Clear(context.Context) error {
	resp, err := v.roundTrip("CLEAR", v.timeout)
	if err != nil {
		return err
	}
	if strings.HasPrefix(resp, "ERR ") {
		return fmt.Errorf("%s", decodeErr(resp))
	}
	return nil
}

func (v *Visa) IFC(context.Context) error {
	resp, err := v.roundTrip("IFC", v.timeout)
	if err != nil {
		return err
	}
	if strings.HasPrefix(resp, "ERR ") {
		return fmt.Errorf("%s", decodeErr(resp))
	}
	return nil
}

func (v *Visa) Close() error {
	v.mu.Lock()
	if v.stdin == nil {
		v.mu.Unlock()
		return nil
	}
	_, _ = io.WriteString(v.stdin, "QUIT\n")
	_ = v.stdin.Close()
	cmd := v.cmd
	v.stdin, v.reader, v.cmd = nil, nil, nil
	v.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			_ = cmd.Process.Kill()
		}
	}
	return nil
}

func (v *Visa) kill() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.stdin != nil {
		_ = v.stdin.Close()
	}
	if v.cmd != nil && v.cmd.Process != nil {
		_ = v.cmd.Process.Kill()
	}
	v.stdin, v.reader, v.cmd = nil, nil, nil
	return nil
}

func terminator(t string) string {
	if t == "" {
		return "\n"
	}
	return t
}

func decodeB64(s string) string {
	data, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return s
	}
	return string(data)
}

// visaStatusMeanings 是常见 VISA 状态码的**英文**释义（B10）。
//
// 为什么要这张表：viStatusDesc 返回的是**本地化**文本，随系统语言/代码页变，
// 而且经 ANSI 代码页转手后常常变成乱码。英文含义是唯一跨机器稳定的部分，
// 日志、UI 与排障都靠它。
var visaStatusMeanings = map[string]string{
	"-1073807343": "VI_ERROR_RSRC_NFOUND: no matching device resource",
	"-1073807342": "VI_ERROR_RSRC_BUSY: resource is busy",
	"-1073807341": "VI_ERROR_INV_PARAMETER: invalid parameter",
	"-1073807340": "VI_ERROR_INV_SESSION: invalid session",
	"-1073807339": "VI_ERROR_TMO: timeout",
	"-1073807338": "VI_ERROR_NSUP_ATTR: attribute not supported",
	"-1073807332": "VI_ERROR_CONN_LOST: connection lost",
	"-1073807331": "VI_ERROR_INV_SETUP: invalid setup",
	"-1073807330": "VI_ERROR_NSUP_OPER: operation not supported",
	"-1073807325": "VI_ERROR_IO: I/O error",
	"-1073807324": "VI_ERROR_NENABLED: session not enabled",
	"-1073807323": "VI_ERROR_ABORT: operation aborted",
	"-1073807322": "VI_ERROR_RAW_WR_PROT_VIOL: raw write protocol violation",
	"-1073807321": "VI_ERROR_RAW_RD_PROT_VIOL: raw read protocol violation",
	"-1073807320": "VI_ERROR_OUTP_PROT_VIOL: output protocol violation",
	"-1073807319": "VI_ERROR_INP_PROT_VIOL: input protocol violation",
	"-1073807313": "VI_ERROR_INV_MASK: invalid mask",
	"-1073807304": "VI_ERROR_SYSTEM_ERROR: system error",
	"-1073807300": "VI_ERROR_LIBRARY_NFOUND: VISA library not found",
	"-1073807299": "VI_ERROR_INTF_NUM_NCONFIG: interface not configured",
	"-1073807298": "VI_ERROR_INTF_NUM_NSUP: interface number not supported",
	"-1073807297": "VI_ERROR_INV_OBJECT: invalid object",
	"-1073807290": "VI_ERROR_ALLOC: allocation failed",
	"-1073807264": "VI_ERROR_NLISTENERS: no listeners",
	"-1073807248": "VI_ERROR_TMO: operation timed out",
}

// decodeErr 把辅助进程的 `ERR <b64 msg>` 解成可读文本。
//
// 两层兜底（B10）：
//  1. **UTF-8 消毒**：辅助进程把 VISA 的本地化文本（ANSI 代码页）原样送回，
//     按 UTF-8 解码就是乱码。老版本 exe / 第三方替换的 exe 都可能这样，宿主
//     不能假设它一定是新版——非法字节一律替换成 U+FFFD。
//  2. **补英文释义**：本地化文本可能是任何语言，英文状态码含义是唯一稳定的
//     那部分，追加在后面（原文已含则不重复）。
func decodeErr(resp string) string {
	text := sanitizeVisaText(decodeB64(strings.TrimPrefix(resp, "ERR ")))
	text = strings.TrimSpace(text)
	if text == "" {
		return text
	}
	code := leadingStatusCode(text)
	meaning, ok := visaStatusMeanings[code]
	if !ok {
		return text
	}
	// 原文里已经有英文释义（新 exe 会带），不要重复堆。
	if strings.Contains(strings.ToLower(text), strings.ToLower(shortMeaning(meaning))) {
		return text
	}
	return text + " (" + meaning + ")"
}

// sanitizeVisaText 把任意字节流收敛成合法 UTF-8。
func sanitizeVisaText(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "�")
}

// leadingStatusCode 取文本开头的状态码（辅助进程的格式是 "<code> <desc>"）。
func leadingStatusCode(text string) string {
	end := 0
	for end < len(text) {
		c := text[end]
		if c == '-' || (c >= '0' && c <= '9') {
			end++
			continue
		}
		break
	}
	return text[:end]
}

// shortMeaning 取释义里冒号后的部分，用于"原文是否已含该含义"的判据。
func shortMeaning(meaning string) string {
	if i := strings.Index(meaning, ": "); i >= 0 {
		return meaning[i+2:]
	}
	return meaning
}

// TrimTMC 剥掉 IEEE-488.2 块头（如果存在）。
func TrimTMC(data []byte, maxBytes int) ([]byte, error) {
	if len(data) == 0 || data[0] != '#' {
		if maxBytes > 0 && len(data) > maxBytes {
			return nil, fmt.Errorf("response exceeds %d bytes", maxBytes)
		}
		return data, nil
	}
	if len(data) < 2 {
		return nil, fmt.Errorf("truncated block header")
	}
	ndigits := int(data[1] - '0')
	if ndigits < 0 || ndigits > 9 {
		return nil, fmt.Errorf("invalid block length digit %q", string(data[1]))
	}
	if ndigits == 0 {
		return data[2:], nil
	}
	if len(data) < 2+ndigits {
		return nil, fmt.Errorf("truncated block length")
	}
	size, err := strconv.Atoi(string(data[2 : 2+ndigits]))
	if err != nil {
		return nil, fmt.Errorf("invalid block length %q", string(data[2:2+ndigits]))
	}
	body := data[2+ndigits:]
	if size > len(body) {
		return nil, fmt.Errorf("block length %d exceeds payload %d", size, len(body))
	}
	body = body[:size]
	if maxBytes > 0 && len(body) > maxBytes {
		return nil, fmt.Errorf("block exceeds %d bytes", maxBytes)
	}
	return body, nil
}
