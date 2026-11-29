"""MCP ↔ 中控桥接离线验收（起一个假仪器中控，走真实 HTTP）。

用法：`python TEST_SCRIPTS/instrument_console/verify_console_bridge.py`
"""
from __future__ import annotations

import json
import os
import sys
import threading
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))

os.environ["INSTRUMENT_CONSOLE_FAKE"] = "1"

from instrument_console.console import InstrumentConsole  # noqa: E402
from instrument_console.server.http_api import ConsoleHTTPServer  # noqa: E402
from instrument_console.server.sse import EventHub  # noqa: E402

FAILS: list[str] = []


def check(cond: bool, message: str = "") -> None:
    if not cond:
        FAILS.append(message or "assertion failed")
        print(f"  FAIL {message}")


def main() -> int:
    console = InstrumentConsole(mode="service")
    hub = EventHub(console.store)
    hub.start()
    server = ConsoleHTTPServer(("127.0.0.1", 0), console, hub)
    port = server.server_address[1]
    threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.05},
                     daemon=True).start()
    os.environ["INSTRUMENT_CONSOLE_URL"] = f"http://127.0.0.1:{port}"
    print(f"假中控：{os.environ['INSTRUMENT_CONSOLE_URL']}")

    from mcp_instruments.console_bridge import (  # noqa: E402
        BRIDGE_MODE_DISABLED,
        BRIDGE_MODE_EMBEDDED,
        BRIDGE_MODE_SERVICE,
        ConsoleBridge,
    )

    try:
        print("\n[1] 模式判定")
        br = ConsoleBridge()
        check(br.mode() == BRIDGE_MODE_SERVICE, f"应 service，实际 {br.mode()}")
        print(f"  mode={br.mode()}")

        print("\n[2] 代理：describe / state / call / context / ack")
        described = br.describe()
        check(described.get("ok") is True, f"describe 失败：{described}")
        check(described["instruments"] == [], "默认工作集应为空（目录/缓存不自动上图）")
        state = br.state("fake")
        check(state.get("ok") is True and "ch1.voltage_v" in (state.get("flat") or {}),
              f"state 缺字段：{state}")
        result = br.call("fake", "fake.set_voltage", {"ch": 1, "volts": 3.3})
        check(result.get("ok") is True, f"call 失败：{result}")
        check(abs(float(result["state_after"]["ch1.voltage_v"]) - 3.3) < 1e-9,
              f"call 回读不对：{result.get('state_after')}")
        visible = br.describe()
        check([i["id"] for i in visible["instruments"]] == ["fake"],
              "实际 agent 调用后仪器才进入工作集")
        ctx = br.context()
        check(ctx.get("ok") is True, "context 失败")
        check("仪器" in ctx["text"] or ctx["text"] == "", "上下文文本异常")
        ack = br.acknowledge()
        check(ack.get("ok") is True and ack.get("acknowledged", 0) >= 1,
              f"ack 失败：{ack}")
        print(f"  describe/state/call/context/ack 全通，call 后 changes={len(result.get('changes') or [])}")

        from instrument_console.client import ConsoleClient
        actor_client = ConsoleClient(actor="bridge-default")
        check(actor_client._actor("bridge-override")["id"] == "bridge-override",
              "显式 actor 覆盖必须保留（ MCP 写前仲裁依赖它）")
        check(actor_client._actor({"id": "bridge-dict"})["id"] == "bridge-dict",
              "dict actor 覆盖不能丢失")

        print("\n[3] 未知仪器/未知操作仍返回结构化错误（不抛异常）")
        bad = br.call("fake", "psu.output", {"ch": 1})
        check(bad.get("ok") is False and bad.get("error_type") == "unknown_operation",
              f"应 unknown_operation：{bad.get('error_type')}")
        print(f"  → {bad.get('error_type')}: {bad.get('error')}")

        print("\n[4] 镜像：写操作后在后台刷新，不阻塞调用方")
        import time

        before = console.store.snapshot("fake").seq
        br.mirror("fake", reason="test")
        deadline = time.monotonic() + 5.0
        while time.monotonic() < deadline:
            snap = console.store.snapshot("fake")
            if snap and snap.seq > before:
                break
            time.sleep(0.05)
        after = console.store.snapshot("fake").seq
        check(after > before, f"镜像没有产生新快照：{before} → {after}")
        print(f"  快照 seq {before} → {after}")

        print("\n[5] 限频：1 秒内重复 mirror 只刷一次")
        seq0 = console.store.snapshot("fake").seq
        for _ in range(10):
            br.mirror("fake")
        time.sleep(1.6)
        seq1 = console.store.snapshot("fake").seq
        check(seq1 - seq0 <= 1, f"限频失效：{seq0} → {seq1}")
        print(f"  10 次 mirror → 新增 {seq1 - seq0} 次刷新")

        print("\n[6] 中控不可达时降级到 embedded（不抛异常）")
        os.environ["INSTRUMENT_CONSOLE_URL"] = "http://127.0.0.1:1"
        dead = ConsoleBridge()
        check(dead.mode() == BRIDGE_MODE_EMBEDDED, f"应 embedded，实际 {dead.mode()}")
        payload = dead.describe()
        check(payload.get("ok") is False and payload.get("mode") == BRIDGE_MODE_EMBEDDED,
              f"降级载荷不对：{payload}")
        check(bool(payload.get("hint")), "降级时应给可执行建议")
        print(f"  → {payload['mode']}：{payload['error']}")

        print("\n[7] INSTRUMENT_CONSOLE=0 完全不碰中控")
        os.environ["INSTRUMENT_CONSOLE"] = "0"
        off = ConsoleBridge()
        check(off.mode() == BRIDGE_MODE_DISABLED, f"应 disabled，实际 {off.mode()}")
        print(f"  → {off.mode()}")
    finally:
        os.environ.pop("INSTRUMENT_CONSOLE", None)
        server.shutdown()
        server.server_close()
        console.shutdown()

    print()
    if FAILS:
        print(f"FAILED {len(FAILS)} 项")
        for item in FAILS:
            print(f"  - {item}")
        return 1
    print("PASS 全部通过")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
