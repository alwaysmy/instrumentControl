"""在线工作集/占用验收：只调用协调 API，**不连接、不读写任何仪器**。

前置：中控运行。可用 `INSTRUMENT_CONSOLE_URL` 指向服务。
"""
from __future__ import annotations

import os
import sys
import uuid
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))

from instrument_console.client import ConsoleClient  # noqa: E402


def main() -> int:
    suffix = uuid.uuid4().hex[:8]
    human = ConsoleClient(os.environ.get("INSTRUMENT_CONSOLE_URL"), actor=f"live-human:{suffix}")
    agent_a = ConsoleClient(os.environ.get("INSTRUMENT_CONSOLE_URL"), actor=f"live-a:{suffix}")
    agent_b = ConsoleClient(os.environ.get("INSTRUMENT_CONSOLE_URL"), actor=f"live-b:{suffix}")
    failures: list[str] = []

    def check(condition: bool, message: str) -> None:
        if not condition:
            failures.append(message)
            print(f"  FAIL {message}")

    try:
        health = human.health()
        check(health.get("ok") is True, f"中控不在线：{health}")
        if not health.get("ok"):
            return 1
        check(human.describe().get("instruments") == [],
              "新 actor 的默认工作集不是空（cache 不应让仪器自动上图）")

        human.use("psu", "watch")
        described = human.describe()
        check([item["id"] for item in described.get("instruments", [])] == ["psu"],
              "watch 后工作集应只含 psu")
        check(len(described.get("available", [])) >= 9,
              "轻量 available 目录缺失")

        first = agent_a.prepare_legacy(
            "psu", "psu_output", {"ch": 1, "on": True}, risk="output")
        check(first.get("ok") and first.get("resources") == ["channel:ch1"],
              f"agent A 未取得 CH1 占用：{first}")
        occupied = human.describe()["instruments"][0].get("occupancy", [])
        check(any(item.get("owner") == agent_a.actor["id"] and
                  item.get("resource") == "channel:ch1" for item in occupied),
              f"人类视图看不到其他 agent 的 CH1 占用：{occupied}")

        conflict = agent_b.prepare_legacy(
            "psu", "psu_output", {"ch": 1, "on": True}, risk="output")
        check(conflict.get("ok") is False and conflict.get("error_type") == "resource_busy",
              f"同通道冲突未拒绝：{conflict}")
        second = agent_b.prepare_legacy(
            "psu", "psu_output", {"ch": 2, "on": True}, risk="output")
        check(second.get("ok") and second.get("resources") == ["channel:ch2"],
              f"独立 CH2 被误拦：{second}")
        whole = agent_b.prepare_legacy(
            "psu", "psu_set_mode", {"mode": "NORM"}, risk="config")
        check(whole.get("ok") is False and whole.get("error_type") == "resource_busy",
              f"整机拓扑操作未与通道占用互斥：{whole}")

        check(agent_a.validate_legacy("psu", ["channel:ch1"], first["lease_ids"]).get("ok"),
              "A 的 fencing 校验失败")
        check(not agent_b.validate_legacy("psu", ["channel:ch1"], first["lease_ids"]).get("ok"),
              "B 盗用 A 的 fencing token 竟通过")
    finally:
        for client in (agent_a, agent_b):
            for lease_id in list(client._lease_ids):
                try:
                    client.release(lease_id)
                except Exception:
                    pass
        try:
            human.use("psu", "unwatch")
        except Exception:
            pass

    if failures:
        print(f"\nFAILED {len(failures)} 项")
        return 1
    print("PASS 在线工作集 / 他人占用 / 分通道互斥 / fencing（零仪器 I/O）")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
