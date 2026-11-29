"""状态快照 + 变更事件日志——中控的**唯一可变状态**。

为什么需要它（旧架构缺的东西）：仪器是**有状态**的（输出开着吗？电压设成多少？
触发源挂在哪一路？），但旧版每个工具都是"连上→做一件事→断开"，**没有任何地方
记录当前状态**。于是：

* UI 无法显示仪器状态；
* agent 无法知道"人类刚才在面板上改了什么"；
* 无法做"调用前/调用后"的状态对照（而 AGENTS.md 一.3 要求写操作必须回读）。

本模块提供三样东西：

1. `Snapshot` —— 某台仪器在某一时刻的**规范化状态**（字段 → 值）+ 健康信息。
2. `ChangeEvent` —— 一次状态变化（含来源 `human`/`agent`/`poll`/`system`）。
   来源是**一等公民**：只有 `human` 的事件会注入 agent 上下文。
3. `StateStore` —— 线程安全的中枢：保存最新快照、事件环形缓冲、JSONL 落盘、
   SSE 订阅者分发。

三条不变量（改这个文件前先读）：

* **事件序号单调且全局唯一**（跨仪器），SSE 断线重连靠它做断点续传。
* **写快照必然产出事件**（哪怕值没变也记一条 `noop`），否则"人类操作了但值没变"
  会被误判成"没操作"。值没变时 `changes` 为空数组。
* **落盘失败不影响内存状态**（磁盘满/权限不足时只记一次告警）。
"""
from __future__ import annotations

import json
import os
import threading
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Callable, Iterable, Mapping

__all__ = [
    "SOURCE_HUMAN",
    "SOURCE_AGENT",
    "SOURCE_POLL",
    "SOURCE_SYSTEM",
    "SOURCES",
    "Snapshot",
    "ChangeEvent",
    "StateStore",
    "flatten",
    "diff_values",
]

SOURCE_HUMAN = "human"
SOURCE_AGENT = "agent"
SOURCE_POLL = "poll"
SOURCE_SYSTEM = "system"
SOURCES = (SOURCE_HUMAN, SOURCE_AGENT, SOURCE_POLL, SOURCE_SYSTEM)

#: 浮点比较容差（相对）：仪器会舍入参数（12.1 → 12.099998），用 `==` 会
#: 每次轮询都产生一条假"变更"。见 AGENTS.md 一.7。
_REL_TOL = 1e-6
_ABS_TOL = 1e-9


def _same(a: Any, b: Any) -> bool:
    """值相等判定：数值用容差，其它用 `==`（bool 与 int 不互等）。"""
    if isinstance(a, bool) or isinstance(b, bool):
        return type(a) is type(b) and a == b
    if isinstance(a, (int, float)) and isinstance(b, (int, float)):
        try:
            fa, fb = float(a), float(b)
        except (TypeError, ValueError):
            return a == b
        return abs(fa - fb) <= max(_ABS_TOL, _REL_TOL * max(abs(fa), abs(fb)))
    if isinstance(a, Mapping) and isinstance(b, Mapping):
        return set(a) == set(b) and all(_same(a[k], b[k]) for k in a)
    if isinstance(a, (list, tuple)) and isinstance(b, (list, tuple)):
        return len(a) == len(b) and all(_same(x, y) for x, y in zip(a, b))
    return a == b


def flatten(values: Mapping[str, Any], prefix: str = "") -> dict[str, Any]:
    """把嵌套快照压成 `a.b.0` 形式的扁平字典（只压 dict / list）。"""
    out: dict[str, Any] = {}
    for key, value in values.items():
        path = f"{prefix}.{key}" if prefix else str(key)
        if isinstance(value, Mapping):
            out.update(flatten(value, path))
        elif isinstance(value, (list, tuple)) and value and all(
                isinstance(v, (Mapping, list, tuple)) for v in value):
            out.update(flatten({str(i): v for i, v in enumerate(value)}, path))
        else:
            out[path] = value
    return out


def diff_values(before: Mapping[str, Any], after: Mapping[str, Any]
                ) -> list[dict[str, Any]]:
    """逐字段比较两个**扁平**快照，返回 `[{key, prev, next}]`（只含真变化）。"""
    changes: list[dict[str, Any]] = []
    for key in sorted(set(before) | set(after)):
        prev = before.get(key)
        nxt = after.get(key)
        if key in before and key in after and _same(prev, nxt):
            continue
        if key not in before and key not in after:
            continue
        changes.append({"key": key, "prev": prev, "next": nxt})
    return changes


@dataclass
class Snapshot:
    """某台仪器在某一时刻的状态。"""

    instrument: str
    values: dict[str, Any]
    ts: float = field(default_factory=time.time)
    source: str = SOURCE_SYSTEM
    seq: int = 0
    health: dict[str, Any] = field(default_factory=dict)

    @property
    def age_s(self) -> float:
        return max(0.0, time.time() - self.ts)

    def to_dict(self) -> dict[str, Any]:
        return {
            "instrument": self.instrument,
            "values": self.values,
            "ts": self.ts,
            "source": self.source,
            "seq": self.seq,
            "health": self.health,
            "flat": flatten(self.values),
        }


@dataclass
class ChangeEvent:
    """一次状态变化。`source` 区分是谁改的（只有 human 会进 agent 上下文）。"""

    seq: int
    instrument: str
    source: str
    ts: float
    op: str | None = None
    changes: list[dict[str, Any]] = field(default_factory=list)
    ok: bool = True
    error: str | None = None
    acknowledged: bool = False
    #: 操作入参（不含敏感信息；UI 与审计用）。
    args: dict[str, Any] = field(default_factory=dict)
    #: 协调身份与实际影响资源；lease id 是本次执行的 fencing token。
    actor: str = ""
    resources: tuple[str, ...] = ()
    lease_ids: tuple[str, ...] = ()
    #: 每个 agent 独立确认；旧 `acknowledged` 仅保留给不带 actor 的兼容调用。
    acknowledged_by: set[str] = field(default_factory=set)

    def to_dict(self) -> dict[str, Any]:
        return {
            "seq": self.seq,
            "instrument": self.instrument,
            "source": self.source,
            "ts": self.ts,
            "op": self.op,
            "changes": self.changes,
            "ok": self.ok,
            "error": self.error,
            "acknowledged": self.acknowledged,
            "args": self.args,
            "actor": self.actor,
            "resources": list(self.resources),
            "lease_ids": list(self.lease_ids),
            "acknowledged_by": sorted(self.acknowledged_by),
        }

    def summary(self, labels: Mapping[str, str] | None = None) -> str:
        """人类可读的一行摘要（注入上下文用）。"""
        labels = labels or {}
        if not self.ok:
            return f"{self.instrument}: {self.op or '操作'} 失败（{self.error or '未知'}）"
        if not self.changes:
            return f"{self.instrument}: {self.op or '状态刷新'}（值未变）"
        parts = []
        for ch in self.changes[:8]:
            name = labels.get(ch["key"], ch["key"])
            parts.append(f"{name}: {_fmt(ch['prev'])} → {_fmt(ch['next'])}")
        if len(self.changes) > 8:
            parts.append(f"…共 {len(self.changes)} 项")
        return f"{self.instrument}: {self.op or '状态刷新'} — " + "；".join(parts)


def _fmt(value: Any) -> str:
    if value is None:
        return "—"
    if isinstance(value, bool):
        return "ON" if value else "OFF"
    if isinstance(value, float):
        return f"{value:g}"
    return str(value)


class StateStore:
    """线程安全的中枢状态：最新快照 + 事件环形缓冲 + 落盘 + 订阅分发。"""

    def __init__(self, *, event_log: Path | None = None, snapshot_file: Path | None = None,
                 max_events: int = 2000, max_log_bytes: int = 8 * 1024 * 1024):
        self._lock = threading.RLock()
        self._snapshots: dict[str, Snapshot] = {}
        self._events: list[ChangeEvent] = []
        self._seq = 0
        self._max_events = max_events
        self._subscribers: list[Callable[[ChangeEvent], None]] = []
        self._event_log = event_log
        self._snapshot_file = snapshot_file
        self._max_log_bytes = max_log_bytes
        self._log_failed = False
        self._load_snapshots()

    # ------------------------------------------------------------- 读写
    def update(self, instrument: str, values: Mapping[str, Any] | None = None, *,
               source: str = SOURCE_SYSTEM, op: str | None = None,
               ok: bool = True, error: str | None = None,
               health: Mapping[str, Any] | None = None,
               args: Mapping[str, Any] | None = None,
               changed_keys: Iterable[str] | None = None,
               actor: str = "", resources: Iterable[str] = (),
               lease_ids: Iterable[str] = ()) -> ChangeEvent:
        """写入一次观测结果并产出事件。

        `values=None` 表示"只记事件不改快照"（例如一次失败的写操作）——此时
        `changes` 为空，但事件仍然产生（UI 要显示这次操作失败）。
        `changed_keys` 给定时只比较这些字段（`before_read` 只读部分字段时用，
        避免把"没读的字段"误判成变化）。
        """
        with self._lock:
            self._seq += 1
            seq = self._seq
            prev = self._snapshots.get(instrument)
            before_flat = flatten(prev.values) if prev is not None else {}
            changes: list[dict[str, Any]] = []
            if values is not None:
                current = dict(values)
                after_flat = flatten(current)
                if changed_keys is None:
                    changes = diff_values(before_flat, after_flat)
                else:
                    wanted = set(changed_keys)
                    changes = diff_values(
                        {k: v for k, v in before_flat.items() if k in wanted},
                        {k: v for k, v in after_flat.items() if k in wanted},
                    )
                self._snapshots[instrument] = Snapshot(
                    instrument=instrument, values=current, ts=time.time(),
                    source=source, seq=seq, health=dict(health or {}),
                )
            elif health is not None and prev is not None:
                prev.health = dict(health)

            event = ChangeEvent(
                seq=seq, instrument=instrument, source=source, ts=time.time(),
                op=op, changes=changes, ok=ok, error=error, args=dict(args or {}),
                actor=actor, resources=tuple(resources), lease_ids=tuple(lease_ids),
            )
            self._events.append(event)
            if len(self._events) > self._max_events:
                del self._events[: len(self._events) - self._max_events]
            self._append_log(event)

        # 分发在锁外：订阅者回调里再取锁不会死锁
        self._dispatch(event)
        return event

    def record_operation(self, instrument: str, op: str, *, source: str,
                         ok: bool, error: str | None = None,
                         args: Mapping[str, Any] | None = None,
                         ) -> ChangeEvent:
        """只记"操作发生过"，不改快照（快照由随后的读回填）。"""
        return self.update(instrument, None, source=source, op=op, ok=ok,
                           error=error, args=args)

    # ------------------------------------------------------------- 查询
    def snapshot(self, instrument: str) -> Snapshot | None:
        with self._lock:
            snap = self._snapshots.get(instrument)
            return None if snap is None else Snapshot(
                instrument=snap.instrument, values=dict(snap.values), ts=snap.ts,
                source=snap.source, seq=snap.seq, health=dict(snap.health))

    def snapshots(self) -> dict[str, Snapshot]:
        with self._lock:
            return {k: self.snapshot(k) for k in self._snapshots}  # type: ignore[misc]

    def values(self, instrument: str) -> dict[str, Any]:
        snap = self.snapshot(instrument)
        return dict(snap.values) if snap else {}

    def flat_values(self, instrument: str) -> dict[str, Any]:
        snap = self.snapshot(instrument)
        return flatten(snap.values) if snap else {}

    def events(self, *, since_seq: int = 0, instrument: str | None = None,
               source: str | None = None, unacked_only: bool = False,
               limit: int = 200) -> list[ChangeEvent]:
        with self._lock:
            out = [
                e for e in self._events
                if e.seq > since_seq
                and (instrument is None or e.instrument == instrument)
                and (source is None or e.source == source)
                and (not unacked_only or not e.acknowledged)
            ]
            return out[-limit:]

    def last_seq(self) -> int:
        with self._lock:
            return self._seq

    # --------------------------------------------------------- 确认（ack）
    def acknowledge(self, *, upto_seq: int | None = None,
                    instrument: str | None = None, actor: Any = None) -> int:
        """把人类改动标记为"已被某个 agent 看到"，返回本次新增确认条数。"""
        actor_id = (str(actor.get("id") or "") if isinstance(actor, Mapping)
                    else str(actor or ""))
        with self._lock:
            n = 0
            for event in self._events:
                if actor_id:
                    if actor_id in event.acknowledged_by:
                        continue
                elif event.acknowledged:
                    continue
                if instrument is not None and event.instrument != instrument:
                    continue
                if upto_seq is not None and event.seq > upto_seq:
                    continue
                if actor_id:
                    event.acknowledged_by.add(actor_id)
                else:
                    event.acknowledged = True
                n += 1
            return n

    def pending_human_changes(self, *, limit: int = 12,
                              actor: Any = None) -> list[ChangeEvent]:
        """尚未被**这个 actor** 确认的人类改动（按时间正序，最新 limit 条）。"""
        actor_id = (str(actor.get("id") or "") if isinstance(actor, Mapping)
                    else str(actor or ""))
        with self._lock:
            rows = [e for e in self._events
                    if e.source == SOURCE_HUMAN
                    and (not e.acknowledged if not actor_id
                         else actor_id not in e.acknowledged_by)]
        return rows[-limit:]

    # --------------------------------------------------------- 订阅（SSE）
    def subscribe(self, callback: Callable[[ChangeEvent], None]) -> Callable[[], None]:
        with self._lock:
            self._subscribers.append(callback)
        def _unsubscribe() -> None:
            with self._lock:
                try:
                    self._subscribers.remove(callback)
                except ValueError:
                    pass
        return _unsubscribe

    def _dispatch(self, event: ChangeEvent) -> None:
        with self._lock:
            subs = list(self._subscribers)
        for callback in subs:
            try:
                callback(event)
            except Exception:      # 订阅者异常绝不能影响设备操作
                pass

    # --------------------------------------------------------- 持久化
    def _append_log(self, event: ChangeEvent) -> None:
        if self._event_log is None or self._log_failed:
            return
        try:
            path = self._event_log
            path.parent.mkdir(parents=True, exist_ok=True)
            if path.exists() and path.stat().st_size > self._max_log_bytes:
                rotated = path.with_suffix(path.suffix + ".1")
                try:
                    os.replace(path, rotated)
                except OSError:
                    pass
            with path.open("a", encoding="utf-8") as fh:
                fh.write(json.dumps(event.to_dict(), ensure_ascii=False) + "\n")
        except Exception:          # 磁盘满/权限不足：只告警一次
            self._log_failed = True

    def _load_snapshots(self) -> None:
        """恢复上次会话的**最后已知状态**（标记为 stale，UI 会显示为"未刷新"）。"""
        if self._snapshot_file is None or not self._snapshot_file.exists():
            return
        try:
            raw = json.loads(self._snapshot_file.read_text(encoding="utf-8"))
        except Exception:          # noqa: BLE001
            return
        if not isinstance(raw, Mapping):
            return
        for name, row in raw.items():
            if not isinstance(row, Mapping):
                continue
            values = row.get("values")
            if not isinstance(values, Mapping):
                continue
            ts = float(row.get("ts") or 0.0)
            if time.time() - ts > 24 * 3600:
                continue           # 超过一天的状态不再回填（几乎是错的）
            self._snapshots[str(name)] = Snapshot(
                instrument=str(name), values=dict(values), ts=ts,
                source="restored", seq=0,
                health={"stale": True, "reachable": None},
            )

    def persist_snapshots(self) -> None:
        """把最新快照写盘（进程退出/定时调用）。"""
        if self._snapshot_file is None:
            return
        with self._lock:
            payload = {
                name: {"values": snap.values, "ts": snap.ts}
                for name, snap in self._snapshots.items()
            }
        try:
            self._snapshot_file.parent.mkdir(parents=True, exist_ok=True)
            tmp = self._snapshot_file.with_suffix(".json.tmp")
            tmp.write_text(json.dumps(payload, ensure_ascii=False, default=str),
                           encoding="utf-8")
            os.replace(tmp, self._snapshot_file)
        except Exception:          # noqa: BLE001
            pass

    # --------------------------------------------------------- 自检
    def stats(self) -> dict[str, Any]:
        with self._lock:
            return {
                "seq": self._seq,
                "instruments": sorted(self._snapshots),
                "events": len(self._events),
                "subscribers": len(self._subscribers),
                "pending_human": len([e for e in self._events
                                      if e.source == SOURCE_HUMAN and not e.acknowledged]),
            }
