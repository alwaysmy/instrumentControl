"""轮询调度器——**可选功能，默认全关**。

用户需求原文（要点）：中控本身可以对仪器轮询，哪些信息需要轮询是**可配置**的，
这个功能**本身可以开关**（避免有的仪器容易被长轮询打入异常状态），而且它**不是
必须的**——作用是方便人类在前面板上操作时信息没有同步到 agent。不同设备可能有
不同的重要程度。

所以本模块的设计取向与"后台常驻采集"相反：

* **默认全关**（`PollPolicy.enabled=False`），要显式打开；
* **按仪器独立**（一台在轮询不影响另一台）；
* **字段可选**（只轮询面板上真正关心的几个，别把整机快照每秒打一遍）；
* **断路器**：连续失败 N 次自动关闭该仪器（并把原因写进状态），不重试打满日志
  ——长轮询把仪器打入异常状态是已知风险，出问题要**退让**而不是加压；
* **空闲即停**（`idle_stop_ms`）：没有 UI 订阅者时自动暂停，人走了就别一直发命令。

线程模型：一个调度线程 + `threading.Condition` 定时，**不做**每仪器一线程
（设备访问必须串行，多线程只会增加竞态面积）。
"""
from __future__ import annotations

import os
import threading
import time
from dataclasses import dataclass
from typing import Any, Callable, Mapping

from .errors import PollingDisabled, ValidationError
from .snapshot import SOURCE_POLL

__all__ = ["MAX_POLLERS_ENV", "MAX_POLLERS_DEFAULT", "PollerStatus", "PollScheduler"]

#: 同时轮询的仪器上限。超了就按 `PollPolicy.priority` 让位——用户明确说过
#: "不同设备可能有不同的重要程度"，而没有上限时每开一台都会多一路设备 I/O。
MAX_POLLERS_ENV = "INSTRUMENT_CONSOLE_MAX_POLLERS"
MAX_POLLERS_DEFAULT = 4


def _env_int(name: str, default: int) -> int:
    """读整数环境变量；坏值/非正数回退默认（配置写错不该让服务起不来）。"""
    try:
        value = int(str(os.environ.get(name, "")).strip() or default)
    except (TypeError, ValueError):
        return default
    return value if value > 0 else default


@dataclass
class PollerStatus:
    instrument: str
    enabled: bool
    interval_ms: int
    priority: int = 50
    last_run_ts: float = 0.0
    last_ok_ts: float = 0.0
    last_error: str | None = None
    consecutive_errors: int = 0
    runs: int = 0
    disabled_reason: str | None = None

    def to_dict(self) -> dict[str, Any]:
        return {
            "instrument": self.instrument,
            "enabled": self.enabled,
            "interval_ms": self.interval_ms,
            "priority": self.priority,
            "last_run_ts": self.last_run_ts,
            "last_ok_ts": self.last_ok_ts,
            "last_error": self.last_error,
            "consecutive_errors": self.consecutive_errors,
            "runs": self.runs,
            "disabled_reason": self.disabled_reason,
        }


class PollScheduler:
    """按仪器调度 `bus.refresh()`。"""

    def __init__(self, bus, *, subscriber_count: Callable[[], int] | None = None,
                 clock: Callable[[], float] = time.monotonic,
                 max_pollers: int | None = None):
        self._bus = bus
        self._clock = clock
        self._subscriber_count = subscriber_count or (lambda: 0)
        self._max_pollers = (max_pollers if max_pollers is not None
                             else _env_int(MAX_POLLERS_ENV, MAX_POLLERS_DEFAULT))
        self._lock = threading.RLock()
        self._wake = threading.Condition(self._lock)
        self._status: dict[str, PollerStatus] = {}
        self._next_due: dict[str, float] = {}
        self._thread: threading.Thread | None = None
        self._stopping = threading.Event()
        self._idle_since: float | None = None
        self._global_enabled = True

    # ------------------------------------------------------------- 生命周期
    def start(self) -> None:
        with self._lock:
            if self._thread is not None and self._thread.is_alive():
                return
            self._stopping.clear()
            self._thread = threading.Thread(target=self._run, daemon=True,
                                           name="instrument-poller")
            self._thread.start()

    def stop(self) -> None:
        self._stopping.set()
        with self._wake:
            self._wake.notify_all()
        thread = self._thread
        if thread is not None:
            thread.join(timeout=5.0)
        self._thread = None

    def set_global_enabled(self, enabled: bool) -> None:
        """总开关（运维用：`INSTRUMENT_CONSOLE_POLL=0` 或托盘菜单）。"""
        with self._wake:
            self._global_enabled = bool(enabled)
            self._wake.notify_all()

    # ------------------------------------------------------------- 配置
    def configure(self, instrument: str, *, enabled: bool | None = None,
                  interval_ms: int | None = None,
                  fields: list[str] | None = None,
                  priority: int | None = None) -> PollerStatus:
        runtime = self._bus.runtime(instrument)
        with self._wake:
            status = self._status.get(instrument)
            if status is None:
                status = PollerStatus(
                    instrument=instrument,
                    enabled=runtime.poll.enabled,
                    interval_ms=runtime.poll.interval_ms,
                    priority=runtime.poll.priority,
                )
                self._status[instrument] = status
            if interval_ms is not None:
                if interval_ms < 50:
                    raise PollingDisabled("轮询间隔不得小于 50ms（会把串口打坏）")
                status.interval_ms = int(interval_ms)
            if priority is not None:
                if not 0 <= int(priority) <= 100:
                    # 参数错误而不是"功能未启用"：HTTP 层据此回 400 而不是 501，
                    # 调用方能一眼分清"我填错了"和"这功能没开"。
                    raise ValidationError("轮询优先级必须在 0~100",
                                          details={"priority": priority})
                status.priority = int(priority)
                self._apply_priority(instrument, status.priority)
            if fields is not None:
                for key in fields:
                    if key not in runtime.field_map:
                        raise PollingDisabled(
                            f"{instrument} 没有字段 {key!r} 可轮询",
                            details={"available": sorted(runtime.field_map)},
                        )
                runtime.poll = type(runtime.poll)(  # type: ignore[misc]
                    enabled=runtime.poll.enabled,
                    interval_ms=runtime.poll.interval_ms,
                    priority=runtime.poll.priority,
                    fields=tuple(fields),
                    max_consecutive_errors=runtime.poll.max_consecutive_errors,
                    idle_stop_ms=runtime.poll.idle_stop_ms,
                )
            if enabled is not None and bool(enabled) and not status.enabled:
                # 准入在**置位之前**判：超额且优先级不够就不要打开，更不要
                # 先开再关（那会真的打一次设备，也让你看到"开了又关"的闪烁）。
                self._admit(instrument, status)
            if enabled is not None:
                status.enabled = bool(enabled)
                status.disabled_reason = None
                status.consecutive_errors = 0
            if status.enabled:
                self._next_due[instrument] = self._clock()
                self.start()
            self._wake.notify_all()
            return status

    def enable(self, instrument: str, **kwargs: Any) -> PollerStatus:
        return self.configure(instrument, enabled=True, **kwargs)

    def disable(self, instrument: str, reason: str = "manual") -> PollerStatus:
        status = self.configure(instrument, enabled=False)
        status.disabled_reason = reason
        return status

    # ------------------------------------------------------- 重要程度（准入/排序）
    def _priority(self, instrument: str) -> int:
        status = self._status.get(instrument)
        if status is not None:
            return status.priority
        return self._bus.runtime(instrument).poll.priority

    def _apply_priority(self, instrument: str, priority: int) -> None:
        """优先级改动同步到运行时策略，`describe()` 与调度读同一个值。"""
        runtime = self._bus.runtime(instrument)
        if runtime.poll.priority == priority:
            return
        runtime.poll = type(runtime.poll)(  # type: ignore[misc]
            enabled=runtime.poll.enabled,
            interval_ms=runtime.poll.interval_ms,
            priority=priority,
            fields=runtime.poll.fields,
            max_consecutive_errors=runtime.poll.max_consecutive_errors,
            idle_stop_ms=runtime.poll.idle_stop_ms,
        )

    def _ranking(self) -> list[dict[str, Any]]:
        rows = [{"instrument": name, "priority": self._priority(name)}
                for name, item in self._status.items() if item.enabled]
        return sorted(rows, key=lambda row: (-row["priority"], row["instrument"]))

    def _due_order(self, names: list[str]) -> list[str]:
        """本轮的执行顺序：重要程度高的先刷；同分按 id 稳定排序（不靠字典序碰运气）。"""
        return sorted(names, key=lambda name: (-self._priority(name), name))

    def _admit(self, instrument: str, status: PollerStatus) -> None:
        """按重要程度准入：超额时低优先级让位，平手时不打断已在跑的那台。

        为什么不是"先开再看谁倒霉"：每开一台都会立刻打一次设备 I/O。先准入
        再置位，才可能做到"没被接纳的仪器一次命令都没发"。
        """
        others = [name for name, item in self._status.items()
                  if item.enabled and name != instrument]
        if len(others) < self._max_pollers:
            return
        mine = status.priority
        weakest = min(others, key=lambda n: (self._priority(n), n))
        weakest_priority = self._priority(weakest)
        if weakest_priority < mine:
            victim = self._status[weakest]
            victim.enabled = False
            victim.disabled_reason = (
                f"轮询并发上限 {self._max_pollers}：让位给重要程度更高的 "
                f"{instrument}（{mine} > {weakest_priority}）")
            self._next_due.pop(weakest, None)
            try:
                self._bus.store.update(
                    weakest, None, source="system", op="poll.evicted", ok=False,
                    error=victim.disabled_reason,
                    args={"by": instrument, "priority": mine})
            except Exception:                          # noqa: BLE001 记账失败不挡轮询
                pass
            return
        raise PollingDisabled(
            f"轮询并发上限 {self._max_pollers} 已满，且 {instrument}（{mine}）"
            f"不高于当前最低的 {weakest}（{weakest_priority}）：先关掉一台，"
            "或把该仪器的 poll.priority 调高",
            details={"max_pollers": self._max_pollers, "ranking": self._ranking()})

    # ------------------------------------------------------------- 查询
    def status(self) -> dict[str, Any]:
        with self._lock:
            rows = {k: v.to_dict() for k, v in self._status.items()}
            return {
                "global_enabled": self._global_enabled,
                "running": bool(self._thread and self._thread.is_alive()),
                "max_pollers": self._max_pollers,
                "ranking": [item["instrument"] for item in self._ranking()],
                "instruments": rows,
            }

    def status_of(self, instrument: str) -> PollerStatus:
        with self._lock:
            status = self._status.get(instrument)
            if status is None:
                runtime = self._bus.runtime(instrument)
                status = PollerStatus(instrument=instrument,
                                      enabled=runtime.poll.enabled,
                                      interval_ms=runtime.poll.interval_ms,
                                      priority=runtime.poll.priority)
                self._status[instrument] = status
            return status

    # ------------------------------------------------------------- 主循环
    def _run(self) -> None:
        while not self._stopping.is_set():
            due: list[str] = []
            with self._wake:
                now = self._clock()
                if not self._global_enabled or not self._any_enabled():
                    self._wake.wait(timeout=1.0)
                    continue
                for name, status in self._status.items():
                    if not status.enabled:
                        continue
                    if self._idle_paused(name):
                        continue
                    if self._next_due.get(name, 0.0) <= now:
                        due.append(name)
                if not due:
                    timeout = self._closest_delay(now)
                    self._wake.wait(timeout=timeout)
                    continue
                # 同一轮里多台到期时**先刷重要的那台**：一次 tick 可能要几百毫秒
                # （SDS 快照 75ms 起），顺序决定了谁的数据新鲜。低优先级只会
                # 延后到下一轮，不会被饿死（每轮都会重新收集到期集合）。
                due = self._due_order(due)
            for name in due:
                self._tick(name)

    def _any_enabled(self) -> bool:
        return any(s.enabled for s in self._status.values())

    def _idle_paused(self, instrument: str) -> bool:
        runtime = self._bus.runtime(instrument)
        idle_stop = runtime.poll.idle_stop_ms
        if idle_stop <= 0:
            return False
        if self._subscriber_count() > 0:
            self._idle_since = None
            return False
        now = self._clock()
        if self._idle_since is None:
            self._idle_since = now
        return (now - self._idle_since) * 1000 >= idle_stop

    def _closest_delay(self, now: float) -> float:
        delays = []
        for name, status in self._status.items():
            if not status.enabled:
                continue
            due = self._next_due.get(name, now)
            delays.append(max(0.05, due - now))
        return min(delays) if delays else 1.0

    def _tick(self, instrument: str) -> None:
        runtime = self._bus.runtime(instrument)
        status = self._status[instrument]
        interval = max(0.05, status.interval_ms / 1000.0)
        self._next_due[instrument] = self._clock() + interval
        status.runs += 1
        status.last_run_ts = time.time()
        try:
            fields = runtime.poll.fields or None
            self._bus.refresh(instrument, source=SOURCE_POLL, fields=fields)
            status.last_ok_ts = time.time()
            status.last_error = None
            status.consecutive_errors = 0
        except Exception as exc:                        # noqa: BLE001
            status.consecutive_errors += 1
            status.last_error = f"{type(exc).__name__}: {exc}"
            limit = runtime.poll.max_consecutive_errors
            if status.consecutive_errors >= limit:
                status.enabled = False
                status.disabled_reason = (
                    f"连续失败 {status.consecutive_errors} 次，已自动关闭轮询"
                    f"（最后一次：{status.last_error}）"
                )
                self._bus.store.update(
                    instrument, None, source="system", op="poll.circuit_breaker",
                    ok=False, error=status.disabled_reason,
                    health={"reachable": False},
                )


def describe_poll(config: Mapping[str, Any]) -> str:
    """给 UI/上下文用的一行摘要。"""
    if not config.get("enabled"):
        return "轮询：关"
    fields = config.get("fields") or []
    scope = "全部字段" if not fields else f"{len(fields)} 个字段"
    return f"轮询：开（{config.get('interval_ms')}ms，{scope}）"
