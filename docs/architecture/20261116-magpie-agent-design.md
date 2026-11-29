# Magpie 的 agent-based 设计对本仓的启发

> 调研对象：[yetone/magpie](https://github.com/yetone/magpie)。
> 本文只记录可迁移的设计原则，不表示本仓使用 Magpie 的代码或服务。

## 观察到的机制

- [Integrating](https://github.com/yetone/magpie/blob/main/docs/integrating.md)：本地
  gateway 默认 `127.0.0.1:3425`，通过 `GET /api/hello` 做发现；`magpie-<app-id>`
  标识调用归属，`X-Magpie-Session` 可选传递会话。Agents 页按 agent 展示当前对象，
  adapter 负责安装、模型配置和断开恢复。
- [Reference](https://github.com/yetone/magpie/blob/main/docs/reference.md)：菜单栏、
  窗口和 CLI 共用同一份状态；模型列表从运行时读取；配置修改强调归属和可恢复性。

## 已迁移到 instrument_console 的原则

| 原则 | 本仓落点 |
|---|---|
| 身份随调用链显式传递 | `ConsoleClient.actor`、MCP `_meta` / `x-dsh-session-id` / `x-opencode-session-id`；没有身份时明确标记，不伪造 session |
| 共享服务只有一个状态源 | `InstrumentConsole` + `StateStore`；DSH/OpenChamber 只做适配层 |
| 当前工作对象优先于缓存全集 | `describe(view="active")`、`touch/watch`、显式加入工作集 |
| 控制关系可过期、可核对 | `SharingRegistry` 的 actor、资源、TTL、fencing token、心跳和过期事件 |
| 列表来自运行时目录 | `available` 与类/实例规范目录，不在 UI 编译死仪器清单 |
| UI 不靠说明段落解释自身 | 卡片、行标签、读写样式、占用徽标和拓扑横幅表达语义；说明只保留必要的操作契约 |

## 没有照搬的部分

Magpie 的 Agents 页不是仪器占用协议，不能直接替代本仓的通道级租约。仪器还需要表达
整机/通道资源、拓扑耦合、fencing 和“过期不复位设备”的硬件语义；这些由
`core/sharing.py` 与类规范负责。

DSH 的全局 stdio MCP 条目目前不会自动带 GUI session。按 Magpie 的“显式身份”原则，
只有确认每个 Agent 的 streamable-http client 已挂载并发送 `x-dsh-session-id`，才能把
DSH 描述为按会话隔离；在此之前只报告连接级回退身份。
