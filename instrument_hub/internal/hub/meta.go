package hub

import "context"

// executeMeta 是一次操作调用的元信息。
//
// 为什么走 context 而不是改 plugin.Runtime 接口：接口是插件契约，改它会让所有
// 插件（含外部 worker 的 IPC 协议）一起变；而租约/请求号这些信息只有"远程转发"
// 一种运行时需要。context 是天然的调用边界载体。
type executeMeta struct {
	Actor        string
	RequestID    string
	LeaseID      string
	FencingToken string
	Confirm      bool
	Source       string
}

type executeMetaKey struct{}

func withExecuteMeta(ctx context.Context, _ *Runtime, req ExecuteRequest) context.Context {
	return context.WithValue(ctx, executeMetaKey{}, executeMeta{
		Actor: req.Actor, RequestID: req.RequestID, LeaseID: req.LeaseID,
		FencingToken: req.FencingToken, Confirm: req.Confirm, Source: req.Source,
	})
}

func executeMetaFrom(ctx context.Context) (executeMeta, bool) {
	meta, ok := ctx.Value(executeMetaKey{}).(executeMeta)
	return meta, ok
}
