package device

import "context"

// Sessioner 表示该 Conn 能开一条"作用域内独占"的会话。
//
// 为什么需要它：裸 TCP 每 Query 开一条连接（不长期占通道）是刻意的，但一次状态
// 读取要发 8~10 条查询，逐条重连既慢又给设备添乱。正确粒度是"一次操作/一次状态
// 读取 = 一条连接，读完立刻关"。
type Sessioner interface {
	Session(ctx context.Context) (Conn, error)
}

// Scoped 返回一条作用域连接与关闭函数。
//
//	scoped, done, err := device.Scoped(ctx, conn)
//	if err != nil { return err }
//	defer done()
//	scoped.Query(ctx, "*IDN?")
//
// 对已经自带会话的对象（如 VISA helper 进程）返回自身与空关闭函数。
func Scoped(ctx context.Context, conn Conn) (Conn, func(), error) {
	if s, ok := conn.(Sessioner); ok {
		scoped, err := s.Session(ctx)
		if err != nil {
			return nil, nil, err
		}
		return scoped, func() { _ = scoped.Close() }, nil
	}
	return conn, func() {}, nil
}
