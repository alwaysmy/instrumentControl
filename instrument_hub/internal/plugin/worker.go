package plugin

import (
	"context"
	"encoding/json"
	"io"
)

// Factory 按实例配置构造插件运行时。
//
// 这是"同类型仪器复用同一插件"的落点：插件二进制只描述能力，具体连哪台设备、
// 用什么通信方式，全部来自 config.json 里该实例的 transport/options。
type Factory func(cfg WorkerConfig) (Runtime, error)

// ServeWorker 是插件进程的主循环（stdio + 4 字节长度前缀 JSON-RPC）。
//
//	initialize  params=WorkerConfig  result=Manifest
//	read_state  params=nil           result=map[string]FieldState
//	execute     params={op,args}     result=map[string]any
//	close       params=nil           result=null（随后进程退出）
func ServeWorker(in io.Reader, out io.Writer, factory Factory) error {
	var runtime Runtime
	defer func() {
		if runtime != nil {
			_ = runtime.Close()
		}
	}()
	for {
		var req rpcRequest
		if err := readFrame(in, &req); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		resp := rpcResponse{ID: req.ID}
		switch req.Method {
		case "initialize":
			if runtime != nil {
				resp.Error = &rpcError{Code: -32600, Message: "already initialized"}
				break
			}
			var cfg WorkerConfig
			if len(req.Params) > 0 {
				if err := json.Unmarshal(req.Params, &cfg); err != nil {
					resp.Error = &rpcError{Code: -32602, Message: err.Error()}
					break
				}
			}
			rt, err := factory(cfg)
			if err != nil {
				resp.Error = &rpcError{Code: -32000, Message: err.Error()}
				break
			}
			runtime = rt
			data, err := json.Marshal(runtime.Manifest())
			if err != nil {
				resp.Error = &rpcError{Code: -32000, Message: err.Error()}
				break
			}
			resp.Result = data
		case "read_state":
			if runtime == nil {
				resp.Error = &rpcError{Code: -32002, Message: "not initialized"}
				break
			}
			state, err := runtime.ReadState(context.Background())
			if err != nil {
				resp.Error = &rpcError{Code: -32000, Message: err.Error()}
			} else {
				data, _ := json.Marshal(state)
				resp.Result = data
			}
		case "execute":
			if runtime == nil {
				resp.Error = &rpcError{Code: -32002, Message: "not initialized"}
				break
			}
			var params struct {
				Op   string         `json:"op"`
				Args map[string]any `json:"args"`
			}
			if err := json.Unmarshal(req.Params, &params); err != nil {
				resp.Error = &rpcError{Code: -32602, Message: err.Error()}
				break
			}
			result, err := runtime.Execute(context.Background(), params.Op, params.Args)
			if err != nil {
				resp.Error = &rpcError{Code: -32000, Message: err.Error()}
			} else {
				data, _ := json.Marshal(result)
				resp.Result = data
			}
		case "close":
			if err := writeFrame(out, resp); err != nil {
				return err
			}
			return nil
		default:
			resp.Error = &rpcError{Code: -32601, Message: "method not found"}
		}
		if err := writeFrame(out, resp); err != nil {
			return err
		}
	}
}
