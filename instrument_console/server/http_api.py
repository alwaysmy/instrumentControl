"""HTTP/JSON API + SSE + 静态 UI（纯标准库）。

## 安全模型（**这是控制物理仪器的服务**）

| 层 | 措施 | 原因 |
|---|---|---|
| 绑定 | 默认 `127.0.0.1:8766` | 不暴露到局域网；要远程用必须显式 `--host` |
| CORS | **不发** `Access-Control-Allow-Origin` | 任何网页都能 `fetch` 本机端口的话，等于把仪器交给任何被访问的网站 |
| Origin 校验 | 写操作检查 `Origin` 必须是本服务自身或白名单 | 防 **DNS rebinding**（恶意域名解析到 127.0.0.1 绕过同源策略） |
| 令牌 | `INSTRUMENT_CONSOLE_TOKEN` 可选 Bearer | 多用户机器/远程转发时的最低门槛 |
| 方法 | 写操作只接受 `POST` + `application/json` | 简单请求（form/text-plain）无法伪造 JSON body，天然挡掉 CSRF |

白名单见 `INSTRUMENT_CONSOLE_ALLOWED_ORIGINS`（逗号分隔，仅用于 DSH 插件
反代 / OpenChamber browser panel 这类**显式**场景）。

## 为什么 SSE 而不是 WebSocket

见 `sse.py` 的说明：单向推送 + `EventSource` 自动重连 + stdlib 实现。

## 路由

    GET  /                          → 302 /ui/
    GET  /ui/**                     → 静态资源（web/ 目录）
    GET  /api/health                → 存活探针（托盘/脚本/DSH 插件用它判断）
    GET  /api/describe              → 全量规范 + 当前状态（UI 首屏）
    GET  /api/instruments           → 仪器列表（精简）
    GET  /api/instruments/<id>      → 单台仪器的规范 + 状态
    GET  /api/instruments/<id>/state → 当前状态（?refresh=1 先重读）
    POST /api/instruments/<id>/refresh
    POST /api/instruments/<id>/field → {field, value, source}
    POST /api/instruments/<id>/action → {action, args?, source}
    POST /api/instruments/<id>/op     → {op, args?, source}
    GET  /api/events?since_seq=&limit=
    GET  /api/events/stream         → SSE
    POST /api/acknowledge           → {instrument?, upto_seq?}
    GET  /api/context               → {text} 系统提示词片段
    POST /api/poll                  → {instrument?, action, ...}
"""
from __future__ import annotations

import json
import os
import sys
import threading
import traceback
from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any, Callable
from urllib.parse import parse_qs, urlparse

from ..console import MODE_EMBEDDED, InstrumentConsole, console_paths
from ..core.errors import ERROR_TYPES, ConsoleError, to_payload
from .sse import EventHub
from .static import NO_CACHE, content_type, resolve_static

__all__ = ["ConsoleHTTPServer", "build_handler", "serve", "api_route_table"]

TOKEN_ENV = "INSTRUMENT_CONSOLE_TOKEN"
ORIGINS_ENV = "INSTRUMENT_CONSOLE_ALLOWED_ORIGINS"

_STATUS_BY_ERROR = {
    "spec_invalid": HTTPStatus.INTERNAL_SERVER_ERROR,
    "unknown_instrument": HTTPStatus.NOT_FOUND,
    "unknown_operation": HTTPStatus.NOT_FOUND,
    "param_validation": HTTPStatus.BAD_REQUEST,
    "confirm_required": HTTPStatus.CONFLICT,
    "not_reachable": HTTPStatus.SERVICE_UNAVAILABLE,
    "device_error": HTTPStatus.BAD_GATEWAY,
    "busy": HTTPStatus.CONFLICT,
    "resource_busy": HTTPStatus.CONFLICT,
    "polling_disabled": HTTPStatus.NOT_IMPLEMENTED,
    "timeout": HTTPStatus.GATEWAY_TIMEOUT,
    "internal": HTTPStatus.INTERNAL_SERVER_ERROR,
}
assert set(_STATUS_BY_ERROR) == set(ERROR_TYPES), "错误码与 HTTP 状态表必须一一对应"


def api_route_table() -> tuple[str, ...]:
    """路由清单（文档/测试共用，防止"文档里有的路由实际没有"）。"""
    return (
        "GET /api/health",
        "GET /api/describe",
        "GET /api/sharing",
        "POST /api/use",
        "POST /api/leases",
        "POST /api/leases/release",
        "POST /api/leases/heartbeat",
        "POST /api/leases/validate",
        "POST /api/legacy/prepare",
        "GET /api/instruments",
        "GET /api/instruments/<id>",
        "GET /api/instruments/<id>/state",
        "POST /api/instruments/<id>/refresh",
        "POST /api/instruments/<id>/field",
        "POST /api/instruments/<id>/action",
        "POST /api/instruments/<id>/op",
        "GET /api/events",
        "GET /api/events/stream",
        "POST /api/acknowledge",
        "GET /api/context",
        "POST /api/poll",
    )


class ConsoleHTTPServer(ThreadingHTTPServer):
    """带中控引用的服务器（handler 通过 `self.server.console` 拿到一切）。"""

    daemon_threads = True

    #: ⚠ **必须是 False**。`HTTPServer` 默认 `allow_reuse_address = 1`，而 Windows 上
    #: `SO_REUSEADDR` 的语义是"允许绑定**已被占用**的端口"（不是 Unix 的
    #: TIME_WAIT 复用）——两个中控实例会**同时绑定成功**，请求随机落到其中一个，
    #: 于是"我在面板上关掉的电源，agent 那边看还是开的"。单例服务宁可启动失败
    #: 也不能静默双开（2026-11-09 实测：Store 存根转发层曾造成两个 python 同时
    #: 监听 8799）。
    allow_reuse_address = False

    def __init__(self, address: tuple[str, int], console: InstrumentConsole,
                 hub: EventHub | None = None) -> None:
        self.console = console
        self.hub = hub
        self.allowed_origins = _allowed_origins()
        super().__init__(address, build_handler())


def _allowed_origins() -> set[str]:
    raw = os.environ.get(ORIGINS_ENV, "")
    return {item.strip().rstrip("/") for item in raw.replace(";", ",").split(",")
            if item.strip()}


def build_handler() -> type[BaseHTTPRequestHandler]:
    class Handler(BaseHTTPRequestHandler):
        server_version = "InstrumentConsole/1.0"
        protocol_version = "HTTP/1.1"

        # --------------------------------------------------------- 日志
        def log_message(self, fmt: str, *args: Any) -> None:
            # 标准库默认写 stderr；中控是常驻服务，日志要带时间戳且可被托盘读到
            sys.stderr.write(
                f"[{self.log_date_time_string()}] {self.address_string()} "
                f"{fmt % args}\n")

        # --------------------------------------------------------- 入口
        def do_GET(self) -> None:                      # noqa: N802
            self._dispatch("GET")

        def do_POST(self) -> None:                     # noqa: N802
            self._dispatch("POST")

        def do_OPTIONS(self) -> None:                  # noqa: N802
            # **明确不回** CORS 头：见模块文档的安全模型
            self._send(HTTPStatus.NO_CONTENT, b"", "text/plain")

        # --------------------------------------------------------- 分派
        def _dispatch(self, method: str) -> None:
            parsed = urlparse(self.path)
            path = parsed.path
            query = parse_qs(parsed.query)
            try:
                if path.startswith("/api/"):
                    self._handle_api(method, path, query)
                elif method == "GET" and path in ("/", "/ui", "/ui/"):
                    self._serve_static("index.html")
                elif method == "GET" and path.startswith("/ui/"):
                    self._serve_static(path[len("/ui/"):])
                else:
                    self._json(HTTPStatus.NOT_FOUND,
                               {"ok": False, "error": f"未知路径 {path}",
                                "error_type": "unknown_operation",
                                "routes": list(api_route_table())})
            except ConsoleError as exc:
                self._json(_STATUS_BY_ERROR.get(exc.error_type,
                             HTTPStatus.INTERNAL_SERVER_ERROR), exc.to_dict())
            except Exception as exc:                   # noqa: BLE001
                traceback.print_exc(file=sys.stderr)
                self._json(HTTPStatus.INTERNAL_SERVER_ERROR, {
                    "ok": False, "error": f"{type(exc).__name__}: {exc}",
                    "error_type": "internal"})

        # --------------------------------------------------------- API
        def _handle_api(self, method: str, path: str,
                        query: dict[str, list[str]]) -> None:
            console = self.server.console
            parts = [p for p in path.split("/") if p]
            # parts[0] == "api"
            head = parts[1] if len(parts) > 1 else ""

            if head == "health" and method == "GET":
                self._json(HTTPStatus.OK, {
                    "ok": True, "service": "instrument-console",
                    "mode": console.mode,
                    "instruments": len(console.instruments),
                    "seq": console.store.last_seq(),
                    "sse_subscribers": self.server.hub.subscriber_count
                    if self.server.hub else 0,
                    "pid": os.getpid(),
                })
                return

            if head == "describe" and method == "GET":
                self._json(HTTPStatus.OK, console.describe(
                    view=_str(query, "view") or "active",
                    actor=_str(query, "actor") or None))
                return

            if head == "sharing" and method == "GET":
                self._json(HTTPStatus.OK, console.sharing_status())
                return

            if head == "use" and method == "POST":
                self._guard_write()
                body = self._read_json()
                self._json(HTTPStatus.OK, console.use(
                    body.get("actor"), str(body.get("instrument") or ""),
                    action=str(body.get("action") or "watch"),
                    lease_ids=body.get("lease_ids") or ()))
                return

            if head == "leases" and method == "POST":
                self._guard_write()
                if len(parts) == 2:
                    body = self._read_json()
                    self._respond(console.acquire(
                        body.get("actor"), str(body.get("instrument") or ""),
                        resources=body.get("resources") or ("instrument",),
                        purpose=str(body.get("purpose") or ""),
                        ttl_s=float(body.get("ttl_s") or 300.0)))
                    return
                action = parts[2]
                body = self._read_json()
                if action == "release":
                    self._respond(console.release(
                        body.get("actor"), str(body.get("lease_id") or "")))
                    return
                if action == "heartbeat":
                    self._respond(console.heartbeat(
                        body.get("actor"), body.get("lease_ids") or ()))
                    return
                if action == "validate":
                    self._respond(console.validate_legacy(
                        str(body.get("instrument") or ""),
                        body.get("resources") or (), body.get("lease_ids") or (),
                        actor=body.get("actor")))
                    return

            if head == "legacy" and len(parts) > 2 and parts[2] == "prepare" and method == "POST":
                self._guard_write()
                body = self._read_json()
                self._respond(console.prepare_legacy(
                    str(body.get("kind") or ""), str(body.get("tool") or ""),
                    body.get("args") or {}, actor=body.get("actor"),
                    risk=str(body.get("risk") or "config")))
                return

            if head == "context" and method == "GET":
                self._json(HTTPStatus.OK, {"ok": True,
                                           "text": console.context_text(
                                               actor=_str(query, "actor") or None)})
                return

            if head == "events":
                if len(parts) > 2 and parts[2] == "stream":
                    self._stream_sse()
                    return
                self._json(HTTPStatus.OK, console.changes(
                    since_seq=_int(query, "since_seq", 0),
                    instrument=_str(query, "instrument"),
                    source=_str(query, "source"),
                    unacked_only=_bool(query, "unacked_only"),
                    limit=_int(query, "limit", 200)))
                return

            if head == "acknowledge" and method == "POST":
                body = self._read_json()
                self._json(HTTPStatus.OK, console.acknowledge(
                    instrument=body.get("instrument"),
                    upto_seq=body.get("upto_seq"), actor=body.get("actor")))
                return

            if head == "poll" and method == "POST":
                body = self._read_json()
                action = str(body.pop("action", "status"))
                instrument = body.pop("instrument", None)
                self._json(HTTPStatus.OK,
                           console.poll(instrument, action=action,
                                        **_poll_kwargs(body)))
                return

            if head != "instruments":
                self._json(HTTPStatus.NOT_FOUND,
                           {"ok": False, "error_type": "unknown_operation",
                            "error": f"未知 API {path}",
                            "routes": list(api_route_table())})
                return

            # /api/instruments[/<id>[/<verb>]]
            if len(parts) == 2 and method == "GET":
                view = _str(query, "view") or "all"
                actor = _str(query, "actor") or None
                active = set(console.active_instruments(actor))
                self._json(HTTPStatus.OK, {
                    "ok": True, "mode": console.mode, "view": view,
                    "service_epoch": console.service_epoch,
                    "sharing": console.sharing_status(),
                    "instruments": [
                        {"id": r.spec.id, "label": r.spec.label,
                         "class": r.klass.id, "class_label": r.klass.label,
                         "driver": r.spec.driver,
                         "order": r.spec.order, "enabled": r.spec.enabled,
                         "note": r.spec.note}
                        for r in console.bus.instruments()
                        if view != "active" or r.spec.id in active]})
                return

            if len(parts) < 3:
                self._json(HTTPStatus.BAD_REQUEST,
                           {"ok": False, "error_type": "param_validation",
                            "error": "缺少仪器 id"})
                return

            instrument_id = parts[2]
            verb = parts[3] if len(parts) > 3 else ""
            # 来源由**传输适配器**决定，不再接受 body 自报 source=human/agent。
            # 本机无认证时 actor 仍只是协调身份；需要抗恶意进程必须启用 Bearer token。
            source = self.headers.get("X-Instrument-Source") or "human"
            if source not in ("human", "agent", "system", "poll"):
                from ..core.errors import ValidationError
                raise ValidationError(f"非法 X-Instrument-Source：{source}")

            if not verb and method == "GET":
                self._json(HTTPStatus.OK, console.instrument(instrument_id))
                return

            if verb == "state" and method == "GET":
                if _bool(query, "refresh"):
                    # 刷新失败**必须**如实返回：否则面板上只显示"—"，看起来像
                    # "仪器没接"，实际是连接/导入失败（真机实测踩过：DH1766 的
                    # src 布局没进 sys.path，全部显示"—"）。
                    refreshed = console.refresh(
                        instrument_id,
                        source=(self.headers.get("X-Instrument-Source")
                                or _str(query, "source") or "system"),
                        actor=_str(query, "actor") or None)
                    if not refreshed.get("ok"):
                        self._respond(refreshed)
                        return
                self._json(HTTPStatus.OK, console.state(instrument_id))
                return

            if verb == "refresh" and method == "POST":
                self._guard_write()
                body = self._read_json()
                self._respond(console.refresh(
                    instrument_id, source=source, actor=body.get("actor")))
                return

            if verb in ("field", "action", "op") and method == "POST":
                self._guard_write()
                body = self._read_json()
                actor = body.get("actor")
                purpose = str(body.get("purpose") or "")
                ttl_s = body.get("ttl_s")
                if verb == "field":
                    self._respond(console.write_field(
                            instrument_id, str(body.get("field", "")),
                            body.get("value"), source=source, actor=actor,
                            purpose=purpose, ttl_s=ttl_s))
                elif verb == "action":
                    self._respond(console.run_action(
                            instrument_id, str(body.get("action", "")),
                            source=source, actor=actor, purpose=purpose,
                            ttl_s=ttl_s, extra_args=body.get("args") or None))
                else:
                    self._respond(console.execute(
                            instrument_id, str(body.get("op", "")),
                            body.get("args") or {}, source=source, actor=actor,
                            purpose=purpose, ttl_s=ttl_s))
                return

            self._json(HTTPStatus.NOT_FOUND,
                       {"ok": False, "error_type": "unknown_operation",
                        "error": f"未知路由 {method} {path}",
                        "routes": list(api_route_table())})

        # --------------------------------------------------------- SSE
        def _stream_sse(self) -> None:
            hub = self.server.hub
            if hub is None:
                self._json(HTTPStatus.NOT_IMPLEMENTED,
                           {"ok": False, "error_type": "polling_disabled",
                            "error": "embedded 模式没有事件流"})
                return
            self.send_response(HTTPStatus.OK)
            self.send_header("Content-Type", "text/event-stream; charset=utf-8")
            self.send_header("Cache-Control", NO_CACHE)
            self.send_header("Connection", "keep-alive")
            self.send_header("X-Accel-Buffering", "no")
            self.end_headers()

            since = 0
            raw = self.headers.get("Last-Event-ID")
            if raw:
                from .sse import EventHub as _Hub

                since = _Hub.parse_last_event_id(raw)
            queue_ = hub.subscribe()
            try:
                self.wfile.write(b": connected\n\n")
                for data in hub.backlog(since):
                    self.wfile.write(hub.format_event(data))
                self.wfile.flush()
                while True:
                    item = queue_.get()
                    if item is None:
                        break
                    self.wfile.write(hub.format_event(item))
                    self.wfile.flush()
            except (BrokenPipeError, ConnectionResetError, OSError):
                pass
            finally:
                hub.unsubscribe(queue_)

        # --------------------------------------------------------- 静态
        def _serve_static(self, relative: str) -> None:
            file = resolve_static(relative)
            if file is None:
                self._json(HTTPStatus.NOT_FOUND,
                           {"ok": False, "error_type": "unknown_operation",
                            "error": f"没有这个静态资源：{relative}"})
                return
            data = file.read_bytes()
            self._send(HTTPStatus.OK, data, content_type(file),
                       cache_header=NO_CACHE if "?" not in self.path
                       else "public, max-age=31536000, immutable")

        # --------------------------------------------------------- 工具
        def _guard_write(self) -> None:
            """写操作的 CSRF / DNS-rebinding 防护（见模块文档）。"""
            origin = (self.headers.get("Origin") or "").rstrip("/")
            if not origin or origin == "null":
                return                                # 同源/非浏览器客户端放行
            host = self.headers.get("Host") or ""
            own = {f"http://{host}", f"https://{host}"}
            if origin in own or origin in self.server.allowed_origins:
                return
            raise ConsoleError(
                f"拒绝跨源写操作：Origin={origin!r}",
                error_type="param_validation",
                hint=(f"把该来源加进 {ORIGINS_ENV}（逗号分隔）后重启中控。"),
            )

        def _check_token(self) -> None:
            expected = os.environ.get(TOKEN_ENV, "").strip()
            if not expected:
                return
            header = self.headers.get("Authorization") or ""
            if header.removeprefix("Bearer ").strip() != expected:
                raise ConsoleError("缺少或错误的 Bearer 令牌",
                                   error_type="param_validation",
                                   hint=f"请求头需要 Authorization: Bearer <{TOKEN_ENV}>")

        def _read_json(self) -> dict[str, Any]:
            self._check_token()
            ctype = (self.headers.get("Content-Type") or "").split(";")[0].strip()
            if ctype and ctype != "application/json":
                raise ConsoleError(
                    f"写操作只接受 application/json（收到 {ctype!r}）",
                    error_type="param_validation",
                    hint="简单请求无法伪造 JSON body，这条限制本身就是 CSRF 防护。")
            length = int(self.headers.get("Content-Length") or 0)
            if length <= 0:
                return {}
            if length > 4 * 1024 * 1024:
                raise ConsoleError("请求体过大（>4MB）",
                                   error_type="param_validation")
            raw = self.rfile.read(length)
            try:
                data = json.loads(raw.decode("utf-8"))
            except (UnicodeDecodeError, json.JSONDecodeError) as exc:
                raise ConsoleError(f"请求体不是合法 JSON：{exc}",
                                   error_type="param_validation") from exc
            if not isinstance(data, dict):
                raise ConsoleError("请求体必须是 JSON 对象",
                                   error_type="param_validation")
            return data

        def _json(self, status: int, payload: Any) -> None:
            body = json.dumps(payload, ensure_ascii=False, default=str).encode("utf-8")
            self._send(status, body, "application/json; charset=utf-8")

        def _respond(self, payload: Any) -> None:
            """`ok=False` 的业务结果 → 对应 HTTP 状态码。

            为什么需要这一层：`console.execute()` **不抛异常**（失败也是
            `OperationResult.to_dict()`），这是刻意的——脚本客户端要拿到结构化
            的 `error_type` 而不是异常。但 HTTP 客户端会看状态码，所以两者的
            映射必须集中在一处，且**必须与 `_STATUS_BY_ERROR` 同源**（`assert`
            在模块加载时已经钉死了完整性）。
            """
            if isinstance(payload, dict) and payload.get("ok") is False:
                status = _STATUS_BY_ERROR.get(
                    str(payload.get("error_type") or "internal"),
                    HTTPStatus.INTERNAL_SERVER_ERROR)
                self._json(status, payload)
                return
            self._json(HTTPStatus.OK, payload)

        def _send(self, status: int, body: bytes, ctype: str,
                  cache_header: str | None = None) -> None:
            try:
                self.send_response(status)
                self.send_header("Content-Type", ctype)
                self.send_header("Content-Length", str(len(body)))
                self.send_header("Cache-Control", cache_header or NO_CACHE)
                self.send_header("X-Content-Type-Options", "nosniff")
                self.end_headers()
                if body:
                    self.wfile.write(body)
            except (BrokenPipeError, ConnectionResetError):
                pass

    return Handler


def _str(query: dict[str, list[str]], key: str) -> str | None:
    values = query.get(key)
    return values[0] if values else None


def _int(query: dict[str, list[str]], key: str, default: int) -> int:
    raw = _str(query, key)
    try:
        return int(raw) if raw is not None else default
    except (TypeError, ValueError):
        return default


def _bool(query: dict[str, list[str]], key: str) -> bool:
    raw = (_str(query, key) or "").strip().lower()
    return raw in ("1", "true", "yes", "on")


def _poll_kwargs(body: dict[str, Any]) -> dict[str, Any]:
    # `priority` 必须在白名单里：它只影响准入/排序，不放行就等于"重要程度"
    # 只能改 JSON 规范、不能运行时调整——那和用户要的"可配置"不一致。
    allowed = ("enabled", "interval_ms", "fields", "max_consecutive_errors",
               "idle_stop_ms", "priority", "reason")
    return {k: v for k, v in body.items() if k in allowed}


# --------------------------------------------------------------------- 启动
def serve(host: str = "127.0.0.1", port: int = 8766, *,
          console: InstrumentConsole | None = None,
          open_browser: bool = False) -> ConsoleHTTPServer:
    """启动中控服务（阻塞在 `serve_forever` 之外的调用方负责收尾）。"""
    console = console or InstrumentConsole(mode="service",
                                           base_url=f"http://{host}:{port}")
    console.mode = "service"
    console.base_url = f"http://{host}:{port}"
    hub = EventHub(console.store)
    hub.start()
    console.store.subscribe(lambda event: None)   # 保证事件总线有消费者语义
    server = ConsoleHTTPServer((host, port), console, hub)
    paths = console_paths()
    paths["state"].write_text(
        json.dumps({"pid": os.getpid(), "host": host, "port": port,
                    "url": f"http://{host}:{port}/ui/",
                    "started_at": _now_iso()}, ensure_ascii=False, indent=2),
        encoding="utf-8")
    if open_browser:
        import webbrowser

        threading.Timer(0.8, lambda: webbrowser.open(
            f"http://{host}:{port}/ui/")).start()
    return server


def _now_iso() -> str:
    from datetime import datetime

    return datetime.now().astimezone().isoformat(timespec="seconds")


def run_forever(server: ConsoleHTTPServer) -> int:
    host, port = server.server_address[:2]
    print(f"仪器中控已启动：http://{host}:{port}/ui/", flush=True)
    print(f"  模式：{server.console.mode}  仪器：{len(server.console.instruments)} 台",
          flush=True)
    try:
        server.serve_forever(poll_interval=0.2)
    except KeyboardInterrupt:
        print("\n收到中断，正在收尾…", flush=True)
    finally:
        server.shutdown()
        server.console.shutdown()
        server.server_close()
        try:
            console_paths()["state"].unlink(missing_ok=True)
        except OSError:
            pass
    return 0


#: 让"embedded 模式"也能被 `python -m` 复用（无 HTTP 时的最小面）
def embedded_console() -> InstrumentConsole:
    return InstrumentConsole(mode=MODE_EMBEDDED)


_ = (Callable, to_payload)

