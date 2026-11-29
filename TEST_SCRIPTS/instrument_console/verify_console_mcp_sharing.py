"""MCP 统一 `_call` 的共享租约收口（离线，不碰仪器）。

验证 legacy/compact 共用的执行体真的做到：写前申请 → 冲突零 I/O → 连接后 fencing
→ 设备函数；而不是只在独立 HTTP API 上"有租约功能"。
"""
from __future__ import annotations

import json
import os
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))
os.environ["INSTRUMENT_MCP_PROFILE"] = "compact"

from mcp_instruments import console_bridge  # noqa: E402
from mcp_instruments import server  # noqa: E402

FAILS: list[str] = []


def check(condition: bool, message: str) -> None:
    if not condition:
        FAILS.append(message)
        print(f"  FAIL {message}")


class FakeBridge:
    def __init__(self) -> None:
        self.leases: dict[str, tuple[str, str]] = {}
        self.valid = True
        self.fail_prepare = False
        self.log: list[str] = []

    def prepare_legacy(self, instrument, *, kind, tool, args, risk, actor):
        self.log.append("prepare")
        if self.fail_prepare:
            raise RuntimeError("test transport failure")
        if risk == "read_only":
            return {"ok": True, "instrument": instrument, "actor": actor,
                    "resources": [], "lease_ids": []}
        resource = "instrument" if "all" in tool or "ch" not in args \
            else f"channel:ch{args['ch']}"
        owner = actor["id"]
        lease_id = f"lease-{owner}-{resource}"
        held = self.leases.get(resource)
        if held and held[0] != owner:
            return {"ok": False, "error_type": "resource_busy",
                    "error": f"{resource} 被 {held[0]} 占用", "hint": "换通道或等待释放"}
        self.leases[resource] = (owner, lease_id)
        return {"ok": True, "instrument": instrument, "actor": actor,
                "resources": [resource], "lease_ids": [lease_id]}

    def validate_legacy(self, instrument, resources, lease_ids, *, actor):
        self.log.append("validate")
        if not self.valid:
            return {"ok": False, "error_type": "resource_busy",
                    "error": "fencing token 已过期"}
        return {"ok": True}

    def mirror(self, instrument, **kwargs):
        self.log.append("mirror")


def invoke(tool: str, args: dict, actor: str, bridge: FakeBridge):
    events: list[str] = []

    class Dev:
        def close(self):
            events.append("close")

    def connect():
        events.append("connect")
        return Dev()

    def write(_dev):
        events.append("write")
        bridge.log.append("write")
        return {"written": True}

    token = server._CURRENT_TOOL.set(tool)
    args_token = server._CURRENT_ARGS.set(args)
    old_actor = os.environ.get("INSTRUMENT_AGENT_ID")
    os.environ["INSTRUMENT_AGENT_ID"] = actor
    try:
        raw = server._call("DH1766", connect, write)
        return json.loads(raw), events
    finally:
        server._CURRENT_ARGS.reset(args_token)
        server._CURRENT_TOOL.reset(token)
        if old_actor is None:
            os.environ.pop("INSTRUMENT_AGENT_ID", None)
        else:
            os.environ["INSTRUMENT_AGENT_ID"] = old_actor


def main() -> int:
    fake = FakeBridge()
    original = console_bridge.bridge
    console_bridge.bridge = fake
    try:
        print("[1] 通道 A 写入：prepare → connect → validate → write")
        result, events = invoke("psu_output", {"ch": 1, "value": 5.0}, "agent:A", fake)
        check(result.get("ok") and events == ["connect", "write", "close"],
              f"A 写入顺序不对：{result} {events}")
        check(fake.log[:3] == ["prepare", "validate", "write"],
              f"fencing 不在写前：{fake.log}")
        check(result.get("sharing", {}).get("resources") == ["channel:ch1"],
              f"返回体没带通道租约：{result}")

        print("[2] 另一 agent 同通道冲突：零连接、零设备函数")
        result, events = invoke("psu_output", {"ch": 1, "value": 6.0}, "agent:B", fake)
        check(not result.get("ok") and result.get("error_type") == "resource_busy",
              f"同通道冲突未拦：{result}")
        check(events == [], f"冲突后仍发生设备 I/O：{events}")

        print("[3] 另一 agent 用 CH2 可共享同一台电源")
        result, events = invoke("psu_output", {"ch": 2, "value": 3.3}, "agent:B", fake)
        check(result.get("ok") and "write" in events, f"独立通道被误拦：{result}")

        print("[4] 整机操作与既有通道租约冲突")
        result, events = invoke("psu_set_mode", {"mode": "NORM"},
                                "agent:C", fake)
        # FakeBridge 的 instrument 与 channel 冲突由真实 SharingRegistry 套件覆盖；
        # 这里至少确认整机资源被映射出来。
        check(result.get("sharing", {}).get("resources") == ["instrument"] or
              result.get("error_type") == "resource_busy",
              f"整机操作没有按整机申请：{result}")

        print("[5] fencing 失效：允许连接，但绝不能调用设备写函数")
        fake.valid = False
        result, events = invoke("psu_output", {"ch": 1, "value": 7.0}, "agent:A", fake)
        check(not result.get("ok") and result.get("error_type") == "resource_busy",
              f"过期 token 未拒绝：{result}")
        check("write" not in events and "close" in events,
              f"过期 token 仍写或会话未关：{events}")
        fake.valid = True

        print("[6] 中控已在工作但写前仲裁传输失败：写操作 fail closed")
        fake.fail_prepare = True
        result, events = invoke("psu_output", {"ch": 1, "value": 8.0}, "agent:A", fake)
        check(result.get("error_type") == "console_unavailable" and events == [],
              f"仲裁失败仍碰设备：{result} {events}")
        fake.fail_prepare = False

        print("[7] 只读操作不申请写租约")
        before = dict(fake.leases)
        result, _events = invoke("psu_status", {}, "agent:D", fake)
        check(result.get("ok") and fake.leases == before,
              f"状态读取产生了写租约：{fake.leases}")
    finally:
        console_bridge.bridge = original

    print()
    if FAILS:
        print(f"FAILED {len(FAILS)} 项")
        return 1
    print("PASS 全部通过")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
