package plugin

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/alwaysmy/instrumentHub/internal/model"
)

const maxIPCMessage = 16 << 20

type rpcRequest struct {
	ID     string          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return e.Message }

type rpcResponse struct {
	ID     string          `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

type WorkerRuntime struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	stdout   io.ReadCloser
	reader   *bufio.Reader
	manifest Manifest
	mu       sync.Mutex
	closed   bool
}

type WorkerConfig struct {
	ID        string         `json:"id"`
	Label     string         `json:"label"`
	Transport map[string]any `json:"transport,omitempty"`
	Options   map[string]any `json:"options,omitempty"`
}

func StartWorker(manifest Manifest, pluginDir string, cfg WorkerConfig) (*WorkerRuntime, error) {
	entry := manifest.Entry
	if entry == "" {
		return nil, fmt.Errorf("manifest entry is required")
	}
	path := filepath.Join(pluginDir, manifest.ID, entry)
	if runtime.GOOS == "windows" && filepath.Ext(path) == "" {
		path += ".exe"
	}
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("plugin entry %s: %w", path, err)
	}
	cmd := exec.Command(path, manifest.Args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		return nil, err
	}
	w := &WorkerRuntime{cmd: cmd, stdin: stdin, stdout: stdout, reader: bufio.NewReader(stdout), manifest: manifest}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var got Manifest
	if err := w.call(ctx, "initialize", cfg, &got); err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("initialize plugin %s: %w", manifest.ID, err)
	}
	if got.ID != manifest.ID || got.Version != manifest.Version || got.APIVersion != manifest.APIVersion {
		_ = w.Close()
		return nil, fmt.Errorf("plugin handshake mismatch: manifest=%s/%s/%s worker=%s/%s/%s", manifest.ID, manifest.Version, manifest.APIVersion, got.ID, got.Version, got.APIVersion)
	}
	// 能力表以插件自报为准：plugin.json 只声明身份与入口，完整 schema（字段/操作/
	// 卡片/设置组/轮询）由插件代码在 initialize 时返回。这样能力定义只有一份真源，
	// 不会出现"JSON 里写了、代码里没实现"的漂移。
	if err := got.Validate(); err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("plugin %s declared invalid capabilities: %w", manifest.ID, err)
	}
	w.manifest = got
	return w, nil
}

func (w *WorkerRuntime) Manifest() Manifest { return w.manifest }

func (w *WorkerRuntime) ReadState(ctx context.Context) (map[string]model.FieldState, error) {
	var out map[string]model.FieldState
	err := w.call(ctx, "read_state", nil, &out)
	return out, err
}

func (w *WorkerRuntime) Execute(ctx context.Context, op string, args map[string]any) (map[string]any, error) {
	params := struct {
		Op   string         `json:"op"`
		Args map[string]any `json:"args"`
	}{Op: op, Args: args}
	var out map[string]any
	err := w.call(ctx, "execute", params, &out)
	return out, err
}

func (w *WorkerRuntime) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	w.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = w.call(ctx, "close", nil, nil)
	_ = w.stdin.Close()
	_ = w.stdout.Close()
	if w.cmd.Process != nil {
		_ = w.cmd.Process.Kill()
	}
	return w.cmd.Wait()
}

func (w *WorkerRuntime) call(ctx context.Context, method string, params any, result any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return fmt.Errorf("plugin worker is closed")
	}
	id := fmt.Sprintf("%d", time.Now().UnixNano())
	req := rpcRequest{ID: id, Method: method}
	if params != nil {
		data, err := json.Marshal(params)
		if err != nil {
			return err
		}
		req.Params = data
	}
	if err := writeFrame(w.stdin, req); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = w.cmd.Process.Kill() })
	defer stop()
	var resp rpcResponse
	if err := readFrame(w.reader, &resp); err != nil {
		return err
	}
	if resp.ID != id {
		return fmt.Errorf("IPC response id mismatch: got %q want %q", resp.ID, id)
	}
	if resp.Error != nil {
		return resp.Error
	}
	if result != nil && len(resp.Result) > 0 {
		return json.Unmarshal(resp.Result, result)
	}
	return nil
}

func writeFrame(w io.Writer, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(data) > maxIPCMessage {
		return fmt.Errorf("IPC message too large: %d", len(data))
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(data)))
	if _, err := w.Write(header[:]); err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func readFrame(r io.Reader, value any) error {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return err
	}
	size := binary.BigEndian.Uint32(header[:])
	if size == 0 || size > maxIPCMessage {
		return fmt.Errorf("invalid IPC frame size: %d", size)
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}
