// Package device 是插件侧的通信层：把"怎么连仪器"收敛成一个可配置对象。
//
// 每个仪器实例在 config.json 的 transport 里声明自己的通信方式，插件只依赖 Conn
// 接口，不关心底层是裸 TCP、VXI-11、串口还是厂商 DLL：
//
//	{"kind":"raw_tcp","resource":"TCPIP0::192.168.31.123::5025::SOCKET"}
//	{"kind":"visa","resource":"TCPIP0::192.168.31.45::INSTR"}
//	{"kind":"visa","resource":"GPIB0::9::INSTR","dll_path":"...\\ktvisa32.dll"}
//
// 轮询纪律：默认 keepalive=false，即每次查询开连接、查完就关，不长期占住设备通道。
package device

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Config 是一台仪器的通信配置（来自 config.json 的 transport 字段）。
type Config struct {
	Kind       string `json:"kind"`                 // raw_tcp | visa
	Resource   string `json:"resource"`             // VISA 资源串
	Terminator string `json:"terminator,omitempty"` // 默认 "\n"
	TimeoutMS  int    `json:"timeout_ms,omitempty"`
	KeepAlive  bool   `json:"keepalive,omitempty"`   // true = 复用会话；默认每次查询后释放
	HelperPath string `json:"helper_path,omitempty"` // visa-helper.exe 路径
	DLLPath    string `json:"dll_path,omitempty"`    // 显式指定 VISA DLL
}

// Conn 是插件看到的最小通信接口。Query 负责一次"写+读一行"，Write 只写。
// QueryBlock 用于带 IEEE-488.2 块头的二进制响应（波形/截图）。
type Conn interface {
	Query(ctx context.Context, cmd string) (string, error)
	Write(ctx context.Context, cmd string) error
	QueryBlock(ctx context.Context, cmd string, maxBytes int) ([]byte, error)
	ReadLine(ctx context.Context) (string, error)
	Clear(ctx context.Context) error
	IFC(ctx context.Context) error
	Close() error
}

// Open 按配置建立连接。
func Open(cfg Config) (Conn, error) {
	if cfg.TimeoutMS <= 0 {
		cfg.TimeoutMS = 5000
	}
	if cfg.Terminator == "" {
		cfg.Terminator = "\n"
	}
	switch strings.ToLower(strings.TrimSpace(cfg.Kind)) {
	case "", "raw_tcp", "tcp":
		return NewRawTCP(cfg)
	case "visa", "vxi11", "gpib":
		return NewVisa(cfg)
	default:
		return nil, fmt.Errorf("unsupported transport kind %q", cfg.Kind)
	}
}

// ParseConfig 把 config.json 里的 map 解码成 Config，便于插件在 initialize 时使用。
func ParseConfig(raw map[string]any) (Config, error) {
	cfg := Config{}
	if raw == nil {
		return cfg, fmt.Errorf("transport is required")
	}
	getStr := func(key string) string {
		if v, ok := raw[key].(string); ok {
			return v
		}
		return ""
	}
	cfg.Kind = getStr("kind")
	cfg.Resource = getStr("resource")
	cfg.Terminator = getStr("terminator")
	cfg.HelperPath = getStr("helper_path")
	cfg.DLLPath = getStr("dll_path")
	if v, ok := raw["timeout_ms"]; ok {
		switch n := v.(type) {
		case float64:
			cfg.TimeoutMS = int(n)
		case int:
			cfg.TimeoutMS = n
		}
	}
	if v, ok := raw["keepalive"].(bool); ok {
		cfg.KeepAlive = v
	}
	if cfg.Resource == "" {
		return cfg, fmt.Errorf("transport.resource is required")
	}
	return cfg, nil
}

// ResolveHelper 找到 visa-helper 可执行文件。
// 顺序：显式配置 → INSTRUMENT_HUB_HOME/native → 本进程目录向上找 native/ → PATH。
func ResolveHelper(explicit string) (string, error) {
	name := "visa-helper"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	candidates := make([]string, 0, 6)
	if explicit != "" {
		candidates = append(candidates, explicit)
	}
	if home := os.Getenv("INSTRUMENT_HUB_HOME"); home != "" {
		candidates = append(candidates, filepath.Join(home, "native", name))
	}
	// 插件进程的 exe 在 plugins/<id>/ 下，helper 通常放在 plugins/ 或 native/：
	// 从 exe 目录逐级向上找这两处，部署时不必给每个插件各配一份 helper_path。
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		for i := 0; i < 5; i++ {
			candidates = append(candidates,
				filepath.Join(dir, name),
				filepath.Join(dir, "native", name),
				filepath.Join(dir, "..", "native", name),
			)
			dir = filepath.Dir(dir)
		}
	}
	for _, path := range candidates {
		if path == "" {
			continue
		}
		if _, err := os.Stat(path); err == nil {
			return path, nil
		}
	}
	if found, err := execLookPath(name); err == nil {
		return found, nil
	}
	return "", fmt.Errorf("visa-helper not found (build native/visa-helper and set helper_path)")
}

func timeoutOf(cfg Config) time.Duration {
	if cfg.TimeoutMS <= 0 {
		return 5 * time.Second
	}
	return time.Duration(cfg.TimeoutMS) * time.Millisecond
}
