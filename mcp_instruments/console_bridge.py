"""MCP ↔ 中控桥接：**让 agent 的每次调用都落到中控上**。

## 为什么需要这一层

MCP 工具是**一次性请求/响应**：`sds_measure` 跑完就结束，没有"仪器当前状态"这个
概念。中控要的恰好是那个概念。桥接做两件事：

1. **镜像（mirror）**——任何 MCP 工具**写完**设备后，异步让中控 `refresh` 一次该
   仪器。于是"agent 改了仪器"立刻变成"面板上看见了"，而且**不用改 68 个工具函数**
   （它们仍然只认设备库）。
2. **代理（proxy）**——给 agent 一套**面向中控**的操作面（`console_state` /
   `console_call` / `console_context`），它能一次拿到"规范 + 当前值 + 人类未同步的
   改动"，而不是"再发三条 MCP 工具去问"。

## 三种运行模式（绝不假装）

| 模式 | 条件 | 行为 |
|---|---|---|
| `service` | 中控在跑 | 全部能力：UI 同步、上下文、轮询 |
| `embedded` | 中控没起 | 设备操作照常（同进程驱动），**没有** UI；镜像静默跳过 |
| `disabled` | `INSTRUMENT_CONSOLE=0` | 完全不碰中控（老行为，回滚路径） |

`embedded` 是**降级而不是失败**：MCP 服务器独立可用是硬要求（有人只想跑一条
SCPI 脚本）。`mode` 字段会如实告诉 agent 现在是什么状态，它据此决定要不要提示
用户启动中控。

## 镜像为什么必须异步且限频

`refresh` 是一次真实设备读（SDS 快照要几十毫秒到几百毫秒）。在工具返回路径上同步
做，会把每次写操作都拖慢一倍。所以：**后台线程 + 每台仪器 1 秒内最多一次**。
镜像失败**绝不影响**工具结果（它只是 UI 同步）。
"""
from __future__ import annotations

import os
import threading
import time
from typing import Any

__all__ = [
    "BRIDGE_MODE_DISABLED",
    "BRIDGE_MODE_EMBEDDED",
    "BRIDGE_MODE_SERVICE",
    "ConsoleBridge",
    "bridge",
]

BRIDGE_MODE_DISABLED = "disabled"
BRIDGE_MODE_EMBEDDED = "embedded"
BRIDGE_MODE_SERVICE = "service"

#: `0` / `false` / `off` = 完全不碰中控（回滚到 2026-11 之前的行为）。
ENABLED_ENV = "INSTRUMENT_CONSOLE"
#: `1` = MCP 启动时若中控没跑就**顺手拉起**它（默认关：拉起服务是运维动作，
#: 不该由某个 MCP 客户端隐式触发）。
AUTOSTART_ENV = "INSTRUMENT_CONSOLE_AUTOSTART"
#: 镜像限频（秒/仪器）。
MIRROR_INTERVAL_S = 1.0
#: 可达性探测的缓存时长（秒）。热路径上不能每次都发健康探针。
PROBE_TTL_S = 5.0


def _enabled() -> bool:
    return os.environ.get(ENABLED_ENV, "1").strip().lower() not in (
        "0", "false", "no", "off", "disabled")


class ConsoleBridge:
    """MCP 侧的桥接单例（进程内）。"""

    def __init__(self) -> None:
        self._client = None
        self._lock = threading.Lock()
        self._probe_ts = 0.0
        self._probe_ok = False
        self._last_mirror: dict[str, float] = {}
        self._mirror_thread: threading.Thread | None = None
        self._pending: dict[str, str | None] = {}
        self._autostart_tried = False

    # ------------------------------------------------------------- 客户端
    def _get_client(self):
        if self._client is None:
            from instrument_console.client import ConsoleClient

            self._client = ConsoleClient()
        return self._client

    def mode(self) -> str:
        """当前桥接模式（每次调用都可以问；探测结果缓存 `PROBE_TTL_S` 秒）。"""
        if not _enabled():
            return BRIDGE_MODE_DISABLED
        now = time.monotonic()
        with self._lock:
            fresh = (now - self._probe_ts) < PROBE_TTL_S
            cached = self._probe_ok
        if fresh:
            return BRIDGE_MODE_SERVICE if cached else BRIDGE_MODE_EMBEDDED
        ok = self._probe()
        return BRIDGE_MODE_SERVICE if ok else BRIDGE_MODE_EMBEDDED

    def _probe(self) -> bool:
        ok = False
        try:
            ok = self._get_client().available()
        except Exception:                          # noqa: BLE001 探针绝不抛
            ok = False
        if not ok and os.environ.get(AUTOSTART_ENV, "").strip().lower() in (
                "1", "true", "yes", "on"):
            ok = self._try_autostart()
        with self._lock:
            self._probe_ts = time.monotonic()
            self._probe_ok = ok
        return ok

    def _try_autostart(self) -> bool:
        """按需拉起中控（显式开启才做；失败静默降级）。"""
        with self._lock:
            if self._autostart_tried:
                return False
            self._autostart_tried = True
        try:
            import subprocess
            import sys
            from pathlib import Path

            script = (Path(__file__).resolve().parents[1]
                      / "instrument_console" / "run_console.ps1")
            if not script.is_file():
                return False
            subprocess.run(
                ["pwsh", "-NoProfile", "-File", str(script), "start"],
                check=False, timeout=90,
                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            return self._get_client().available()
        except Exception:                          # noqa: BLE001
            return False

    # ------------------------------------------------------------- 镜像
    def mirror(self, instrument: str, *, source: str = "agent",
               reason: str = "", actor: str | dict[str, Any] | None = None) -> None:
        """异步让中控重读该仪器（**写完设备后调用**；失败静默）。"""
        if self.mode() != BRIDGE_MODE_SERVICE:
            return
        now = time.monotonic()
        with self._lock:
            if now - self._last_mirror.get(instrument, 0.0) < MIRROR_INTERVAL_S:
                return
            self._last_mirror[instrument] = now
            self._pending[instrument] = actor
            if self._mirror_thread is not None and self._mirror_thread.is_alive():
                return
            self._mirror_thread = threading.Thread(
                target=self._mirror_loop, name="console-mirror", daemon=True)
            self._mirror_thread.start()

    def _mirror_loop(self) -> None:
        while True:
            with self._lock:
                if not self._pending:
                    self._mirror_thread = None
                    return
                instrument, actor = self._pending.popitem()
            try:
                self._get_client().refresh(instrument, source="agent", actor=actor)
            except Exception:                      # noqa: BLE001 镜像绝不影响工具
                pass

    def prepare_legacy(self, instrument: str, *, kind: str, tool: str,
                       args: dict[str, Any], risk: str,
                       actor: str | dict[str, Any] | None = None) -> dict[str, Any]:
        """在旧 MCP 工具真正写设备前，申请仪器/通道租约。

        中控不可用或显式禁用时保持老行为，但明确返回 ``skipped``；调用方不得把
        它当成已经获得授权。资源冲突会原样返回 409 的结构化错误。
        """
        mode = self.mode()
        if mode != BRIDGE_MODE_SERVICE:
            return {"ok": True, "skipped": True, "mode": mode,
                    "resources": [], "lease_ids": [], "actor": actor}
        return self._get_client().prepare_legacy(
            kind, tool, args, risk=risk, actor=actor)

    def validate_legacy(self, instrument: str, resources: list[str],
                        lease_ids: list[str], *,
                        actor: str | dict[str, Any] | None = None) -> dict[str, Any]:
        """写 I/O 前的 fencing 校验；过期 token 绝不能被当作有效租约。"""
        if self.mode() != BRIDGE_MODE_SERVICE:
            return {"ok": True, "skipped": True}
        return self._get_client().validate_legacy(
            instrument, resources, lease_ids, actor=actor)

    # ------------------------------------------------------------- 代理
    def describe(self, *, actor: str | dict[str, Any] | None = None) -> dict[str, Any]:
        mode = self.mode()
        if mode != BRIDGE_MODE_SERVICE:
            return {"ok": False, "mode": mode,
                    "error_type": "not_reachable",
                    "error": "中控未运行（embedded 模式；设备操作仍可用）",
                    "hint": ("启动：powershell -File instrument_console\\run_console.ps1 start"
                             "  （或设 INSTRUMENT_CONSOLE_AUTOSTART=1 让 MCP 自动拉起）")}
        payload = self._get_client().describe(actor=actor)
        payload["mode"] = mode
        return payload

    def state(self, instrument: str, *, refresh: bool = False,
              actor: str | dict[str, Any] | None = None) -> dict[str, Any]:
        mode = self.mode()
        if mode != BRIDGE_MODE_SERVICE:
            return {"ok": False, "mode": mode, "error_type": "not_reachable",
                    "error": "中控未运行"}
        payload = self._get_client().state(instrument, refresh=refresh,
                                           source="agent" if refresh else None,
                                           actor=actor)
        payload["mode"] = mode
        return payload

    def call(self, instrument: str, op: str, args: dict[str, Any] | None = None,
             *, source: str = "agent",
             actor: str | dict[str, Any] | None = None) -> dict[str, Any]:
        mode = self.mode()
        if mode != BRIDGE_MODE_SERVICE:
            return {"ok": False, "mode": mode, "error_type": "not_reachable",
                    "error": "中控未运行；请改用 legacy 具名工具或启动中控",
                    "hint": "python -m instrument_console.client describe 可确认状态"}
        payload = self._get_client().execute(instrument, op, args or {}, source=source,
                                             actor=actor)
        payload["mode"] = mode
        return payload

    def context(self, *, actor: str | dict[str, Any] | None = None) -> dict[str, Any]:
        mode = self.mode()
        if mode != BRIDGE_MODE_SERVICE:
            return {"ok": False, "mode": mode, "error_type": "not_reachable",
                    "error": "中控未运行"}
        return {"ok": True, "mode": mode,
                "text": self._get_client().context_text(actor=actor)}

    def acknowledge(self, *, instrument: str | None = None,
                    actor: str | dict[str, Any] | None = None) -> dict[str, Any]:
        mode = self.mode()
        if mode != BRIDGE_MODE_SERVICE:
            return {"ok": False, "mode": mode, "error_type": "not_reachable",
                    "error": "中控未运行"}
        return {"ok": True, "mode": mode,
                **self._get_client().acknowledge(instrument=instrument, actor=actor)}

    def poll(self, instrument: str | None = None,
             action: str = "status", **extra: Any) -> dict[str, Any]:
        mode = self.mode()
        if mode != BRIDGE_MODE_SERVICE:
            return {"ok": False, "mode": mode, "error_type": "not_reachable",
                    "error": "中控未运行"}
        return {"ok": True, "mode": mode,
                **self._get_client().poll(instrument, action, **extra)}


#: 进程级单例（MCP 服务器是单 worker，不需要更复杂的东西）。
bridge = ConsoleBridge()
