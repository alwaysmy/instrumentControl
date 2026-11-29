"""HTTP 适配层（L3）：**只有这一个模块知道 HTTP 存在**。

`core/` 是纯标准库的仪器语义，`drivers/` 才是设备 I/O；`server/` 把两者包成
HTTP/JSON + SSE + 静态 UI。想换传输（stdio / 命名管道 / DSH 的 `webServer` 路由）
只需要换这一层——这是"架构是否解耦"的**判据**：新增一个前端（DSH 插件 /
OpenChamber / CLI）不应该改动 `core/` 或 `drivers/` 的任何一行。
"""
from __future__ import annotations

from .http_api import (
    ConsoleHTTPServer,
    api_route_table,
    embedded_console,
    run_forever,
    serve,
)
from .sse import HEARTBEAT_S, EventHub
from .static import WEB_ROOT, resolve_static

__all__ = [
    "HEARTBEAT_S",
    "ConsoleHTTPServer",
    "EventHub",
    "WEB_ROOT",
    "api_route_table",
    "embedded_console",
    "resolve_static",
    "run_forever",
    "serve",
]
