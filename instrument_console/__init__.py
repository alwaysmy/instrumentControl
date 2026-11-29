"""仪器中控（Instrument Console）——**agent-native 的仪器控制面**。

## 一句话

给每台仪器一个**控制面板**，给所有 agent 一个**共享的、自描述的中控**；agent 的
每一次仪器调用都会**在同一个地方**改变 UI 状态，人类在面板上的每一次操作都会
**进入 agent 的上下文**——因此不存在"两头维护"。

## 分层（依赖只能向下）

```
L3  server/        HTTP/JSON + SSE + 静态 UI   ← 唯一知道 HTTP 的模块
L2  core/          规范/操作目录/总线/轮询/上下文  ← **只用标准库**
L1  drivers/       每台仪器的驱动（唯一 import 设备库的地方）
L0  spec/          仪器与类规范的 JSON（数据，不是代码）
```

判据（可离线断言，见 `TEST_SCRIPTS/instrument_console/verify_console_layering.py`）：
`core/` 不 import pyvisa、不 import 任何 `*_control`；`drivers/` 不 import HTTP；
`spec/` 是纯数据。**新增前端（DSH 插件 / OpenChamber / CLI）只应改动 L3 及其上层。**

## 四个"同步"（用户需求的核心）

1. **agent 调用 → UI**：所有写操作经 `CommandBus` 执行，执行后**自动重读**仪器状态
   并推事件（`core/bus.py::_read_if_needed`）。
2. **人类操作 → agent 上下文**：面板写操作标 `source="human"`，`ContextAssembler`
   把**未确认**的人类改动渲染成系统提示词片段（`core/context.py`）。
3. **调用前 read**：按类规范的 `context.before` 声明，执行前先读指定字段
   （例如电源先读开关/电压/电流），读到的旧值随结果一起返回（`state_before`）。
4. **调用后自动查询**：`context.after` 声明的字段执行后重读，差值进 `changes`。

## 为什么不是"另一个 MCP 服务器"

MCP 是**协议**，不是**状态机**。中控需要的是"所有调用方共享同一份状态 + 同一个
可见面"，这在 MCP 的 request/response 模型里表达不了（每个 MCP 客户端各连各的）。
所以中控是一个**进程**（`run_console.ps1` 保它单例），MCP 只是它的**一个客户端**：
`mcp_instruments/console_bridge.py` 优先走 HTTP，不可达时**同进程内嵌**（降级，
设备操作照常，只是没有 UI）。
"""
from __future__ import annotations

__all__ = [
    "CONSOLE_VERSION",
    "DEFAULT_HOST",
    "DEFAULT_PORT",
    "console_paths",
]

CONSOLE_VERSION = "1.0"

#: 默认端口。**8765 已被 MCP streamable-http 占用**（见 AGENTS.md 三），
#: 中控用 8766；两者都改的话同步 `run_console.ps1` 与 DSH 插件配置。
DEFAULT_HOST = "127.0.0.1"
DEFAULT_PORT = 8766


def console_paths():
    """延迟导入，避免 `import instrument_console` 就拉起整个 core。"""
    from .console import console_paths as _paths

    return _paths()
