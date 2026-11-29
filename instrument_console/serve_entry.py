"""中控服务的**脱离启动入口**（`run_console.ps1` 专用）。

为什么需要它：`run_console.ps1` 用 `mcp_instruments/spawn_detached.py` 起服务，
而启动器只接受 `<python.exe> <script.py> <out.log> <err.log>` 四个位置参数
（不转发额外参数）。所以服务配置改由**环境变量**给：

| 变量 | 默认 | 说明 |
|---|---|---|
| `INSTRUMENT_CONSOLE_HOST` | `127.0.0.1` | 监听地址 |
| `INSTRUMENT_CONSOLE_PORT` | `8766` | 监听端口 |
| `INSTRUMENT_CONSOLE_FAKE` | 空 | `1` = 只跑假仪器 |
| `INSTRUMENT_CONSOLE_NO_POLL` | 空 | `1` = 关闭轮询调度器 |

**不要用 `Start-Process -RedirectStandard*` 起本服务**：那会让服务与调用方共享
console/句柄，服务永不退出 → 调用方 shell 的输出捕获等到超时（`mcp_instruments/
spawn_detached.py` 的 docstring 有 2026-10-08 的三种方案实测记录，别重踩）。
"""
from __future__ import annotations

import os
import sys
from pathlib import Path

#: 被 `spawn_detached.py` 以**脚本**方式启动（`python serve_entry.py`），此时
#: `__package__` 是空的 → 相对 import 会 `ImportError`。把仓库根塞进 sys.path
#: 再走绝对 import。这样它既能当脚本跑，也能被 `python -m instrument_console.serve_entry`
#: 跑（两条路必须等价，否则"我本地能起"就是假的）。
_REPO_ROOT = Path(__file__).resolve().parents[1]
if str(_REPO_ROOT) not in sys.path:
    sys.path.insert(0, str(_REPO_ROOT))


def main() -> int:
    from instrument_console.console import InstrumentConsole
    from instrument_console.server.http_api import run_forever, serve

    host = os.environ.get("INSTRUMENT_CONSOLE_HOST") or "127.0.0.1"
    port = int(os.environ.get("INSTRUMENT_CONSOLE_PORT") or 8766)
    no_poll = os.environ.get("INSTRUMENT_CONSOLE_NO_POLL", "").strip().lower() in (
        "1", "true", "yes", "on")

    console = InstrumentConsole(mode="service", base_url=f"http://{host}:{port}",
                                enable_polling=not no_poll)
    server = serve(host, port, console=console)
    return run_forever(server)


if __name__ == "__main__":                        # pragma: no cover
    sys.exit(main())
