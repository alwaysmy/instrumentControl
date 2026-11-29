"""`python -m instrument_console` —— 启动中控服务。

    python -m instrument_console                  # 起服务（默认 127.0.0.1:8766）
    python -m instrument_console --open           # 起服务并打开浏览器
    python -m instrument_console --fake           # 只跑假仪器（离线开发/CI）
    python -m instrument_console --status         # 查是否在跑（退出码 0/3）

`run_console.ps1` 是它的**运维外壳**（幂等 start / stop / restart / status /
install-task / tray），日常用它；本模块只负责"起来"。
"""
from __future__ import annotations

import argparse
import os
import sys


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="instrument_console",
                                     description="仪器中控服务")
    parser.add_argument("--host", default=None,
                        help="监听地址（默认 127.0.0.1；对外暴露前先想清楚安全模型）")
    parser.add_argument("--port", type=int, default=None, help="监听端口（默认 8766）")
    parser.add_argument("--open", action="store_true", help="启动后打开浏览器")
    parser.add_argument("--fake", action="store_true",
                        help="只启用假仪器（不碰任何真实设备）")
    parser.add_argument("--no-poll", action="store_true",
                        help="关闭轮询调度器（只保留手动刷新）")
    parser.add_argument("--status", action="store_true",
                        help="只查状态：在跑打印 JSON 并退出 0，否则退出 3")
    args = parser.parse_args(argv)

    if args.fake:
        os.environ["INSTRUMENT_CONSOLE_FAKE"] = "1"

    from . import DEFAULT_HOST, DEFAULT_PORT

    host = args.host or os.environ.get("INSTRUMENT_CONSOLE_HOST") or DEFAULT_HOST
    port = args.port or int(os.environ.get("INSTRUMENT_CONSOLE_PORT") or DEFAULT_PORT)

    if args.status:
        from .client import ConsoleClient, ConsoleUnavailable

        client = ConsoleClient(f"http://{host}:{port}")
        try:
            import json

            print(json.dumps(client.health(), ensure_ascii=False, indent=2))
            return 0
        except ConsoleUnavailable as exc:
            print(f"未运行：{exc}")
            return 3

    from .console import InstrumentConsole
    from .server.http_api import run_forever, serve

    console = InstrumentConsole(mode="service", base_url=f"http://{host}:{port}",
                                enable_polling=not args.no_poll)
    server = serve(host, port, console=console, open_browser=args.open)
    return run_forever(server)


if __name__ == "__main__":                        # pragma: no cover
    raise SystemExit(main(sys.argv[1:]))
