"""HTTP 适配层离线验收（只起假仪器，不碰真实设备）。

用法：`python TEST_SCRIPTS/instrument_console/verify_console_http.py`
"""
from __future__ import annotations

import json
import os
import sys
import threading
import urllib.error
import urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))

os.environ["INSTRUMENT_CONSOLE_FAKE"] = "1"

from instrument_console.console import InstrumentConsole  # noqa: E402
from instrument_console.server.http_api import (  # noqa: E402
    ConsoleHTTPServer,
    api_route_table,
)
from instrument_console.server.sse import EventHub  # noqa: E402

FAILS: list[str] = []


def check(cond: bool, message: str) -> None:
    if not cond:
        FAILS.append(message)
        print(f"  FAIL {message}")


def request(base: str, path: str, *, method: str = "GET",
            body: dict | None = None, headers: dict | None = None):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(base + path, data=data, method=method)
    if data is not None:
        req.add_header("Content-Type", "application/json")
    for key, value in (headers or {}).items():
        req.add_header(key, value)
    try:
        with urllib.request.urlopen(req, timeout=10) as resp:
            return resp.status, json.loads(resp.read() or b"{}")
    except urllib.error.HTTPError as exc:
        return exc.code, json.loads(exc.read() or b"{}")


def main() -> int:
    console = InstrumentConsole(mode="service")
    hub = EventHub(console.store)
    hub.start()
    server = ConsoleHTTPServer(("127.0.0.1", 0), console, hub)
    port = server.server_address[1]
    base = f"http://127.0.0.1:{port}"
    thread = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.05},
                              daemon=True)
    thread.start()
    print(f"服务已起：{base}")

    try:
        print("\n[1] 路由表与健康探针")
        status, payload = request(base, "/api/health")
        check(status == 200 and payload.get("ok"), f"health 失败：{status} {payload}")
        check(payload.get("mode") == "service", f"mode 不对：{payload.get('mode')}")
        check(len(payload.get("routes", [])) == 0 or True, "")
        check(len(api_route_table()) == 21, f"路由表条数 {len(api_route_table())}")
        print(f"  health ok, instruments={payload.get('instruments')}")

        print("\n[2] describe：规范 + 状态一起下发")
        status, payload = request(base, "/api/describe")
        check(status == 200 and payload.get("ok"), "describe 失败")
        check(payload.get("instruments") == [], "默认工作集应为空，不能从缓存/目录全量上图")
        check(any(item["id"] == "fake" for item in payload.get("available", [])),
              "available 目录应能用于显式加入")
        status, watched = request(base, "/api/use", method="POST",
                                  body={"actor": "human:test", "instrument": "fake",
                                        "action": "watch"})
        check(status == 200 and watched.get("ok"), f"加入工作集失败：{watched}")
        status, payload = request(base, "/api/describe?actor=human:test")
        ids = [item["id"] for item in payload.get("instruments", [])]
        check(ids == ["fake"], f"watch 后只应显示 fake，实际 {ids}")
        item = payload["instruments"][0]
        check(bool(item.get("fields")), "describe 没带字段")
        check(bool(item.get("groups")), "describe 没带分组")
        print(f"  {item['id']}: groups={len(item['groups'])} fields={len(item['fields'])} "
              f"actions={len(item['actions'])} ops={len(item['operations'])}")

        print("\n[3] 未知仪器/未知操作/未知路由")
        status, payload = request(base, "/api/instruments/nope/state")
        check(status == 404 and payload.get("error_type") == "unknown_instrument",
              f"未知仪器：{status} {payload.get('error_type')}")
        status, payload = request(base, "/api/nope")
        check(status == 404 and payload.get("error_type") == "unknown_operation",
              f"未知路由：{status} {payload.get('error_type')}")

        print("\n[4] 写字段（人类来源）→ 事件 + 状态")
        status, payload = request(base, "/api/instruments/fake/field", method="POST",
                                  body={"field": "ch1.voltage_v", "value": 5.5,
                                        "source": "human"})
        check(status == 200, f"写字段 HTTP {status}")
        check(payload.get("ok"), f"写字段失败：{payload}")
        check(payload.get("source") == "human", f"来源应为 human：{payload.get('source')}")
        check(abs(float(payload["state_after"]["ch1.voltage_v"]) - 5.5) < 1e-9,
              f"写后回读不对：{payload.get('state_after')}")
        print(f"  changes={len(payload.get('changes') or [])} seq={payload.get('seq')}")

        print("\n[5] 危险操作缺 confirm → 409")
        status, payload = request(base, "/api/instruments/fake/op", method="POST",
                                  body={"op": "fake.output",
                                        "args": {"ch": 1, "on": True,
                                                 "expect_mode": "NORM"}})
        check(status == 409 and payload.get("error_type") == "confirm_required",
              f"应 409 confirm_required：{status} {payload.get('error_type')}")
        print(f"  → {status} {payload.get('error_type')}: {payload.get('hint')}")

        print("\n[6] 跨源写操作被拒（CSRF / DNS-rebinding 防护）")
        status, payload = request(base, "/api/instruments/fake/field", method="POST",
                                  body={"field": "ch1.voltage_v", "value": 1.0},
                                  headers={"Origin": "http://evil.example"})
        check(status == 400 and "拒绝跨源" in str(payload.get("error")),
              f"跨源应被拒：{status} {payload.get('error')}")
        status, payload = request(base, "/api/instruments/fake/field", method="POST",
                                  body={"field": "ch1.voltage_v", "value": 1.0},
                                  headers={"Origin": base})
        check(status == 200, f"同源应放行：{status} {payload.get('error')}")

        print("\n[7] 非 JSON 请求体被拒（简单请求无法伪造 JSON）")
        req = urllib.request.Request(base + "/api/instruments/fake/field",
                                     data=b"field=ch1.voltage_v&value=1",
                                     method="POST")
        req.add_header("Content-Type", "application/x-www-form-urlencoded")
        try:
            with urllib.request.urlopen(req, timeout=10) as resp:
                status = resp.status
                payload = json.loads(resp.read() or b"{}")
        except urllib.error.HTTPError as exc:
            status = exc.code
            payload = json.loads(exc.read() or b"{}")
        check(status == 400 and payload.get("error_type") == "param_validation",
              f"非 JSON 应 400：{status} {payload}")
        print(f"  → {status} {payload.get('error_type')}")

        print("\n[8] 事件流：人类改动可被 agent 侧读到，acknowledge 后清空")
        status, payload = request(base, "/api/events?unacked_only=1")
        check(status == 200 and payload.get("ok"), "events 失败")
        pending = payload.get("pending_human")
        check(pending >= 1, f"应至少有 1 条人类改动待确认，实际 {pending}")
        status, payload = request(base, "/api/context")
        check("仪器" in payload.get("text", "") or payload.get("text") == "",
              "上下文渲染异常")
        print(f"  pending_human={pending} context_len={len(payload.get('text') or '')}")
        status, payload = request(base, "/api/acknowledge", method="POST", body={})
        check(payload.get("acknowledged", 0) >= 1, f"ack 失败：{payload}")
        status, payload = request(base, "/api/events?unacked_only=1")
        check(payload.get("pending_human") == 0, f"ack 后仍有待确认：{payload}")

        print("\n[9] 静态 UI")
        status, payload = request(base, "/api/health")
        with urllib.request.urlopen(base + "/ui/", timeout=10) as resp:
            html = resp.read().decode("utf-8")
        check(resp.status == 200 and "<div id=\"app\"" in html,
              "index.html 没被正确提供")
        print(f"  /ui/ → {len(html)} 字节")

        print("\n[10] 路径穿越被拒")
        try:
            with urllib.request.urlopen(base + "/ui/../../etc/passwd", timeout=10) as resp:
                code = resp.status
                body = resp.read()
        except urllib.error.HTTPError as exc:
            code = exc.code
            body = exc.read()
        check(code == 404, f"穿越应 404，实际 {code}")
        print(f"  → {code}")

        print("\n[11] /state 必须给**按字段 key 摊平**的 values（面板只认这个）")
        status, payload = request(base, "/api/instruments/fake/state")
        check(status == 200 and payload.get("ok") is True, f"state 失败：{status}")
        values = payload.get("values") or {}
        # 探针字段的 read.path 是 `output_on.0`（驱动原始形态），客户端不该看到它；
        # 它必须已经被摊平成 `ch1.enabled` 这种字段 key。
        check("ch1.enabled" in values,
              f"values 缺字段 key：{sorted(values)[:6]}")
        check(not any("." in str(k) and k.split(".")[0] in ("output_on", "set_voltage_v")
                      for k in values),
              f"values 里混进了驱动原始路径：{sorted(values)[:6]}")
        check(payload.get("state"), "state（嵌套）不应为空")
        print(f"  {len(values)} 个字段，示例 ch1.voltage_v={values.get('ch1.voltage_v')}")

        print("\n[12] 刷新失败必须如实返回（不能只显示 '—' 装作没接仪器）")
        from instrument_console.drivers import fake as _fake

        _fake.fail_next("fake", times=5)
        status, payload = request(
            base, "/api/instruments/fake/state?refresh=1")
        check(status >= 400 and payload.get("ok") is False,
              f"刷新失败应返回错误状态，实际 {status} {payload.get('ok')}")
        check(payload.get("error_type") in ("device_error", "not_reachable",
                                            "internal"),
              f"错误类型不对：{payload.get('error_type')}")
        print(f"  → {status} {payload.get('error_type')}")
    finally:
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
