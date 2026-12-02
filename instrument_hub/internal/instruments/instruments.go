// Package instruments 是各仪器插件的设备语义实现。
//
// 分工（宿主 vs 插件）：
//   - 宿主：schema 校验、REST/MCP/UI 生成、安全门、租约、审计、状态存储；
//   - 插件：设备命令语义、参数翻译、响应解析、状态读取、回读。
//
// 因此这个包里不会出现 HTTP、JSON-RPC、UI 相关的东西，只做"把手册上的可程控
// 能力翻译成操作与状态字段"。新增一台仪器 = 在这里加一个文件 + 一个 plugin.json
// + 一个 cmd 入口。
package instruments
