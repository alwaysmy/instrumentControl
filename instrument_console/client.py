"""Python 客户端——**脚本化调用的唯一入口**，也是 MCP 桥接的传输层。

## 为什么脚本要用它而不是直接 `requests.get(...)`

因为它把三件容易写错的事包好了：

1. **服务发现**：地址按 `INSTRUMENT_CONSOLE_URL` → `service.json` → 默认端口
   的顺序找，与 `common.resolver` 对仪器的解析是同一个思路（不写死地址）；
2. **可达性判定**：`available()` 用一次 `GET /api/health` 判定，**超时短**
   （0.35s）——它在 MCP 的每次设备调用前都会跑，不能拖慢热路径；
3. **失败形态**：`ok=False` 的结果**不抛异常**（返回 dict），只有传输层失败才抛
   `ConsoleUnavailable`。这样 agent 拿到的永远是可判读的结构化结果，与进程内嵌
   模式完全一致。

## 典型用法

```python
from instrument_console.client import ConsoleClient

with ConsoleClient() as console:
    print(console.state("psu"))
    result = console.write_field("psu", "ch1.voltage_v", 5.0)
    if not result["ok"]:
        print("失败：", result["error_type"], result["hint"])
```
"""
from __future__ import annotations

import json
import os
import urllib.error
import urllib.parse
import urllib.request
import uuid
from pathlib import Path
from typing import Any

__all__ = [
    "ConsoleClient",
    "ConsoleUnavailable",
    "DEFAULT_URL",
    "URL_ENV",
    "console_url",
]

#: 环境变量：显式指定中控地址（反代 / 远程实验台 / 多实例）。
URL_ENV = "INSTRUMENT_CONSOLE_URL"
DEFAULT_URL = "http://127.0.0.1:8766"

#: 可达性探测超时。**必须短**：它在 MCP 每次设备调用前都会跑。
PROBE_TIMEOUT_S = 0.35


class ConsoleUnavailable(RuntimeError):
    """中控服务不可达（未启动 / 端口占错 / 反代挂了）。

    调用方（`mcp_instruments/console_bridge.py`）据此决定降级到进程内嵌模式。
    """


def console_url() -> str:
    """解析中控地址：环境变量 > `service.json` > 默认。"""
    explicit = os.environ.get(URL_ENV, "").strip()
    if explicit:
        return explicit.rstrip("/")
    try:
        from .console import console_paths

        state_file: Path = console_paths()["state"]
        if state_file.is_file():
            data = json.loads(state_file.read_text(encoding="utf-8"))
            url = str(data.get("url") or "").strip()
            if url:
                return url.rstrip("/").removesuffix("/ui")
    except Exception:                            # noqa: BLE001 状态文件坏了就用默认
        pass
    return DEFAULT_URL


class ConsoleClient:
    """中控 HTTP 客户端（同步、标准库、无第三方依赖）。"""

    def __init__(self, base_url: str | None = None, *,
                 timeout_s: float = 180.0, probe_timeout_s: float = PROBE_TIMEOUT_S,
                 actor: str | dict[str, Any] | None = None,
                 workspace: str | None = None, label: str | None = None):
        self.base_url = (base_url or console_url()).rstrip("/")
        self.timeout_s = timeout_s
        self.probe_timeout_s = probe_timeout_s
        self.actor = self._make_actor(actor, workspace=workspace, label=label)
        self._lease_ids: set[str] = set()

    @staticmethod
    def _make_actor(actor: str | dict[str, Any] | None, *,
                    workspace: str | None, label: str | None) -> dict[str, Any]:
        if isinstance(actor, dict):
            out = {key: str(actor.get(key) or "")
                   for key in ("id", "label", "workspace", "session")}
        else:
            # 每次客户端实例都有独立 incarnation；同机两个脚本不会因同名而互续租约。
            ident = str(actor or os.environ.get("INSTRUMENT_AGENT_ID")
                      or os.environ.get("DSH_SESSION_ID")
                      or os.environ.get("OPENCODE_SESSION_ID") or "")
            out = {"id": ident or f"python:{os.getpid()}:{uuid.uuid4().hex[:8]}",
                   "label": label or "", "workspace": workspace or "",
                   "session": ident}
        if workspace:
            out["workspace"] = workspace
        if label:
            out["label"] = label
        return out

    # ------------------------------------------------------------- 传输
    def _request(self, path: str, *, method: str = "GET",
                 body: Any = None, timeout_s: float | None = None,
                 source: str | None = None) -> dict[str, Any]:
        data = None
        headers = {"Accept": "application/json"}
        if source:
            headers["X-Instrument-Source"] = source
        if body is not None:
            data = json.dumps(body, ensure_ascii=False).encode("utf-8")
            headers["Content-Type"] = "application/json"
        request = urllib.request.Request(self.base_url + path, data=data,
                                         method=method, headers=headers)
        try:
            with urllib.request.urlopen(
                    request, timeout=timeout_s or self.timeout_s) as response:
                raw = response.read()
        except urllib.error.HTTPError as exc:
            # 4xx/5xx 的 body 也是我们的结构化错误，照常解析
            raw = exc.read()
            try:
                return json.loads(raw.decode("utf-8"))
            except (UnicodeDecodeError, json.JSONDecodeError) as parse_exc:
                raise ConsoleUnavailable(
                    f"中控返回 {exc.code} 且不是 JSON：{raw[:200]!r}") from parse_exc
        except (urllib.error.URLError, TimeoutError, ConnectionError) as exc:
            raise ConsoleUnavailable(
                f"中控不可达（{self.base_url}）：{exc}") from exc
        try:
            return json.loads(raw.decode("utf-8"))
        except (UnicodeDecodeError, json.JSONDecodeError) as exc:
            raise ConsoleUnavailable(
                f"中控响应不是 JSON：{raw[:200]!r}") from exc

    # ------------------------------------------------------------- 探活
    def available(self) -> bool:
        """服务在跑吗？（一次健康探针，**不抛异常**）"""
        try:
            payload = self._request("/api/health", timeout_s=self.probe_timeout_s)
        except ConsoleUnavailable:
            return False
        return bool(payload.get("ok")) and payload.get("service") == "instrument-console"

    def health(self) -> dict[str, Any]:
        return self._request("/api/health")

    def _actor(self, actor: str | dict[str, Any] | None = None) -> dict[str, Any]:
        return (self._make_actor(actor, workspace=None, label=None)
                if actor is not None else self.actor)

    def _remember_result(self, payload: dict[str, Any]) -> dict[str, Any]:
        for lease in payload.get("leases") or []:
            if isinstance(lease, dict) and lease.get("id"):
                self._lease_ids.add(str(lease["id"]))
        sharing = payload.get("sharing") or {}
        for lease_id in sharing.get("lease_ids") or []:
            self._lease_ids.add(str(lease_id))
        return payload

    # ------------------------------------------------------------- 读
    def describe(self, *, view: str = "active",
                 actor: str | dict[str, Any] | None = None) -> dict[str, Any]:
        query = urllib.parse.urlencode({
            "view": view, "actor": self._actor(actor)["id"]})
        return self._request(f"/api/describe?{query}")

    def state(self, instrument_id: str, *, refresh: bool = False,
              source: str | None = None,
              actor: str | dict[str, Any] | None = None) -> dict[str, Any]:
        query = {}
        if refresh:
            query["refresh"] = "1"
        if source:
            query["source"] = source
            query["actor"] = self._actor(actor)["id"]
        suffix = f"?{urllib.parse.urlencode(query)}" if query else ""
        return self._request(
            f"/api/instruments/{urllib.parse.quote(instrument_id)}/state{suffix}",
            source=source)

    def events(self, *, since_seq: int = 0, unacked_only: bool = False,
               limit: int = 200) -> dict[str, Any]:
        query: dict[str, Any] = {"limit": limit}
        if since_seq:
            query["since_seq"] = since_seq
        if unacked_only:
            query["unacked_only"] = "1"
        return self._request(f"/api/events?{urllib.parse.urlencode(query)}")

    def context_text(self, *, actor: str | dict[str, Any] | None = None) -> str:
        query = urllib.parse.urlencode({"actor": self._actor(actor)["id"]})
        return str(self._request(f"/api/context?{query}").get("text") or "")

    # ------------------------------------------------------------- 写
    def execute(self, instrument_id: str, op_id: str,
                args: dict[str, Any] | None = None, *,
                source: str = "agent",
                actor: str | dict[str, Any] | None = None,
                purpose: str = "", ttl_s: float | None = None) -> dict[str, Any]:
        payload = self._request(
            f"/api/instruments/{urllib.parse.quote(instrument_id)}/op",
            method="POST", body={"op": op_id, "args": args or {},
                                "actor": self._actor(actor), "purpose": purpose,
                                "ttl_s": ttl_s}, source=source)
        return self._remember_result(payload)

    def write_field(self, instrument_id: str, field: str, value: Any, *,
                    source: str = "human",
                    actor: str | dict[str, Any] | None = None,
                    purpose: str = "", ttl_s: float | None = None) -> dict[str, Any]:
        payload = self._request(
            f"/api/instruments/{urllib.parse.quote(instrument_id)}/field",
            method="POST", body={"field": field, "value": value,
                                "actor": self._actor(actor), "purpose": purpose,
                                "ttl_s": ttl_s}, source=source)
        return self._remember_result(payload)

    def run_action(self, instrument_id: str, action: str, *,
                   args: dict[str, Any] | None = None,
                   source: str = "human",
                   actor: str | dict[str, Any] | None = None,
                   purpose: str = "", ttl_s: float | None = None) -> dict[str, Any]:
        payload = self._request(
            f"/api/instruments/{urllib.parse.quote(instrument_id)}/action",
            method="POST", body={"action": action, "args": args,
                                "actor": self._actor(actor), "purpose": purpose,
                                "ttl_s": ttl_s}, source=source)
        return self._remember_result(payload)

    def refresh(self, instrument_id: str, *, source: str = "agent",
                actor: str | dict[str, Any] | None = None) -> dict[str, Any]:
        return self._request(
            f"/api/instruments/{urllib.parse.quote(instrument_id)}/refresh",
            method="POST", body={"actor": self._actor(actor)}, source=source)

    # ------------------------------------------------------------- 工作集 / 租约
    def use(self, instrument_id: str, action: str = "watch", *,
            actor: str | dict[str, Any] | None = None) -> dict[str, Any]:
        payload = self._request("/api/use", method="POST", body={
            "instrument": instrument_id, "action": action,
            "actor": self._actor(actor), "lease_ids": sorted(self._lease_ids)},
            source="human" if action in ("watch", "unwatch", "leave") else "agent")
        if action == "leave":
            self._lease_ids.clear()
        return payload

    def acquire(self, instrument_id: str, resources: list[str] | tuple[str, ...],
                *, purpose: str = "", ttl_s: float = 300.0,
                actor: str | dict[str, Any] | None = None) -> dict[str, Any]:
        payload = self._request("/api/leases", method="POST", body={
            "instrument": instrument_id, "resources": list(resources),
            "actor": self._actor(actor), "purpose": purpose, "ttl_s": ttl_s},
            source="agent")
        return self._remember_result(payload)

    def release(self, lease_id: str, *,
                actor: str | dict[str, Any] | None = None) -> dict[str, Any]:
        payload = self._request("/api/leases/release", method="POST",
                                body={"lease_id": lease_id,
                                      "actor": self._actor(actor)}, source="agent")
        self._lease_ids.discard(lease_id)
        return payload

    def heartbeat(self, *, actor: str | dict[str, Any] | None = None) -> dict[str, Any]:
        return self._request("/api/leases/heartbeat", method="POST",
                             body={"actor": self._actor(actor),
                                   "lease_ids": sorted(self._lease_ids)}, source="agent")

    def sharing(self) -> dict[str, Any]:
        return self._request("/api/sharing")

    def prepare_legacy(self, kind: str, tool: str, args: dict[str, Any], *,
                       risk: str, actor: str | dict[str, Any] | None = None
                       ) -> dict[str, Any]:
        return self._remember_result(self._request("/api/legacy/prepare", method="POST", body={
            "kind": kind, "tool": tool, "args": args, "risk": risk,
            "actor": self._actor(actor)}, source="agent"))

    def validate_legacy(self, instrument: str, resources: list[str],
                        lease_ids: list[str], *,
                        actor: str | dict[str, Any] | None = None) -> dict[str, Any]:
        return self._request("/api/leases/validate", method="POST", body={
            "instrument": instrument, "resources": resources,
            "lease_ids": lease_ids, "actor": self._actor(actor)}, source="agent")

    def acknowledge(self, *, instrument: str | None = None,
                    upto_seq: int | None = None,
                    actor: str | dict[str, Any] | None = None) -> dict[str, Any]:
        return self._request("/api/acknowledge", method="POST",
                             body={"instrument": instrument, "upto_seq": upto_seq,
                                   "actor": self._actor(actor)}, source="agent")

    def poll(self, instrument_id: str | None = None, action: str = "status",
             **extra: Any) -> dict[str, Any]:
        return self._request("/api/poll", method="POST",
                             body={"instrument": instrument_id, "action": action,
                                   **extra})

    # ------------------------------------------------------------- 生命周期
    def __enter__(self) -> "ConsoleClient":
        return self

    def __exit__(self, *exc: Any) -> None:
        return None


def main(argv: list[str] | None = None) -> int:
    """命令行入口：`python -m instrument_console.client [--url URL] <子命令>`。

    存在的理由：**人类排障时不该写脚本**。想知道"中控看见什么"就跑
    `python -m instrument_console.client describe`，比翻日志快。
    """
    import argparse

    parser = argparse.ArgumentParser(prog="instrument_console.client",
                                     description="仪器中控命令行客户端")
    parser.add_argument("--url", default=None, help=f"中控地址（默认 {DEFAULT_URL}）")
    sub = parser.add_subparsers(dest="command", required=True)

    sub.add_parser("health", help="探活")
    sub.add_parser("describe", help="全量规范 + 状态")
    sub.add_parser("context", help="注入 agent 的上下文文本")
    sub.add_parser("events", help="最近事件")
    state_parser = sub.add_parser("state", help="单台仪器状态")
    state_parser.add_argument("instrument")
    state_parser.add_argument("--refresh", action="store_true")
    op_parser = sub.add_parser("op", help="执行操作")
    op_parser.add_argument("instrument")
    op_parser.add_argument("op")
    op_parser.add_argument("--args", default="{}", help="JSON 对象")
    field_parser = sub.add_parser("field", help="写字段（人类来源）")
    field_parser.add_argument("instrument")
    field_parser.add_argument("field")
    field_parser.add_argument("value")
    ack_parser = sub.add_parser("ack", help="确认人类改动已同步")
    ack_parser.add_argument("--instrument", default=None)

    args = parser.parse_args(argv)
    client = ConsoleClient(args.url)
    try:
        if args.command == "health":
            payload = client.health()
        elif args.command == "describe":
            payload = client.describe()
        elif args.command == "context":
            payload = {"ok": True, "text": client.context_text()}
        elif args.command == "events":
            payload = client.events()
        elif args.command == "state":
            payload = client.state(args.instrument, refresh=args.refresh,
                                   source="human" if args.refresh else None)
        elif args.command == "op":
            payload = client.execute(args.instrument, args.op,
                                     json.loads(args.args))
        elif args.command == "field":
            payload = client.write_field(args.instrument, args.field, args.value)
        elif args.command == "ack":
            payload = client.acknowledge(instrument=args.instrument)
        else:                                    # pragma: no cover
            parser.error(f"未知子命令 {args.command}")
            return 2
    except ConsoleUnavailable as exc:
        print(f"中控不可达：{exc}")
        print("启动：powershell -File instrument_console\\run_console.ps1 start")
        return 3
    print(json.dumps(payload, ensure_ascii=False, indent=2, default=str))
    return 0 if payload.get("ok", True) else 1


if __name__ == "__main__":                       # pragma: no cover
    raise SystemExit(main())
