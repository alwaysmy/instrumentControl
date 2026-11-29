"""中控门面——**所有适配层（HTTP 服务 / MCP 桥接 / 脚本客户端 / 测试）的唯一入口**。

它把四件东西装配在一起，并且是**唯一**知道"怎么装配"的地方：

    spec 加载  ──▶  CommandBus（执行 + 状态 + 事件）
                    PollScheduler（可选轮询）
                    ContextAssembler（人类改动 → 提示词）
                    StateStore（快照 + 事件日志 + 落盘）

## 为什么门面里没有业务逻辑

业务全在 `core/`（纯标准库）与 `drivers/`（碰设备）。门面只做三件事：
**装配**、**路径/环境变量**、**降级**。这样"HTTP 服务里能做的事"与"进程内嵌
模式下能做的事"天然一致——不存在"某些功能只有 HTTP 模式才有"这类分裂。

## 降级（degraded）语义

中控**不是**必须常驻的：`instrument_console` 可以被 MCP 服务进程内嵌（`embedded`
模式）。此时 UI 不可用，但设备操作、上下文策略、审计照常工作。返回值里的
`mode` 字段说明当前是哪种，调用方据此决定是否提示"启动中控以使用面板"。
"""
from __future__ import annotations

import os
import threading
import uuid
from pathlib import Path
from typing import Any, Iterable, Mapping

from .core.bus import CommandBus, OperationResult
from .core.context import ContextAssembler, context_enabled
from .core.errors import ConsoleError, UnknownInstrument
from .core.poller import PollScheduler, PollerStatus
from .core.sharing import SharingRegistry
from .core.snapshot import (
    SOURCE_AGENT,
    SOURCE_HUMAN,
    SOURCE_POLL,
    SOURCE_SYSTEM,
    ChangeEvent,
    StateStore,
)
from .core.spec import effective_context, effective_fields, effective_poll, load_all

__all__ = [
    "InstrumentConsole",
    "console_paths",
    "MODE_EMBEDDED",
    "MODE_SERVICE",
]

MODE_EMBEDDED = "embedded"
MODE_SERVICE = "service"

#: 设 `1` 时只启用假仪器（离线开发/CI）。
FAKE_ENV = "INSTRUMENT_CONSOLE_FAKE"


def console_paths() -> dict[str, Path]:
    """中控的状态/日志目录（本机专用，不入库）。

    与 `common.resolver` 同源（`%LOCALAPPDATA%\\instrumentControl`），但**不**写
    仓库源码树——MCP 与中控都要能从任意工作目录启动（AGENTS.md 四）。
    """
    base = Path(
        os.environ.get("LOCALAPPDATA")
        or os.environ.get("XDG_CACHE_HOME")
        or (Path.home() / ".cache")
    ) / "instrumentControl" / "console"
    base.mkdir(parents=True, exist_ok=True)
    return {
        "dir": base,
        "events": base / "events.jsonl",
        "snapshots": base / "snapshots.json",
        "state": base / "service.json",
    }


class InstrumentConsole:
    """一台机器上的仪器中控（单例语义由 `run_console.ps1` 保证）。"""

    def __init__(self, *, spec_root: Path | None = None,
                 mode: str = MODE_EMBEDDED,
                 base_url: str | None = None,
                 enable_polling: bool = True) -> None:
        from . import drivers  # 延迟导入：drivers 会 import 设备库之外的一切（轻）

        drivers.register_all()
        self.mode = mode
        self.base_url = base_url
        paths = console_paths()
        self.paths = paths

        fake_only = os.environ.get(FAKE_ENV, "").strip().lower() in ("1", "true", "yes", "on")
        self._fake_only = fake_only

        # 假仪器在规范里默认 `enabled=false`（真实面板上不该多一台假设备）。
        # `force_enable` 必须传给 load_all —— 操作目录是按 enabled 建的，晚一步
        # 打开只会得到"仪器在、操作全无"的空壳。
        classes, instruments, catalog = load_all(
            spec_root,
            driver_lookup=drivers.DRIVERS.__getitem__,
            force_enable=("fake",) if fake_only else (),
        )
        if fake_only:
            instruments = {k: v for k, v in instruments.items() if v.driver == "fake"}
            classes = {k: v for k, v in classes.items()
                       if any(i.klass == k for i in instruments.values())}
            catalog = _filter_catalog(catalog, set(instruments))
        else:
            instruments = {k: v for k, v in instruments.items() if v.driver != "fake"}

        self.classes = classes
        self.instruments = instruments
        self.catalog = catalog
        self.store = StateStore(event_log=paths["events"],
                               snapshot_file=paths["snapshots"])
        # 三个平面不能混：store=物理状态；sharing=可见性与占用；设备锁=即时 I/O。
        # 租约只存内存，服务重启后全部失效；service_epoch 让客户端能识别这次重启。
        self.sharing = SharingRegistry()
        self.service_epoch = uuid.uuid4().hex[:12]
        self.bus = CommandBus(classes, instruments, catalog, self.store,
                              sharing=self.sharing)
        self.context = ContextAssembler(self.store, base_url=base_url)
        self._lock = threading.RLock()
        self._closed = False
        self._sharing_stop = threading.Event()
        self._sharing_reaper = threading.Thread(
            target=self._sharing_reaper_loop, name="console-lease-reaper", daemon=True)
        self._sharing_reaper.start()

        self.poller: PollScheduler | None = None
        if enable_polling:
            self.poller = PollScheduler(
                self.bus,
                subscriber_count=lambda: len(self.store.stats().get("subscribers", 0))
                if False else _subscriber_count(self.store),
            )
            for runtime in self.bus.instruments():
                if runtime.poll.enabled:
                    self.poller.configure(runtime.spec.id, enabled=True)
            self.poller.start()

    # ------------------------------------------------------------- 描述
    def active_instruments(self, actor: Any = None) -> list[str]:
        """按需工作集：自己的 touch/watch/lease + **其他 actor 正在占用的**仪器。

        不传 actor 是全局管理视图（所有活动并集）。缓存/快照本身不会使仪器出现。
        """
        own = set(self.sharing.active_instruments(actor)) if actor is not None else set()
        occupied = {item["instrument"] for item in
                    self.sharing.describe().get("leases", [])}
        if actor is None:
            return self.sharing.active_instruments()
        return sorted(own | occupied)

    def describe(self, *, view: str = "all", actor: Any = None) -> dict[str, Any]:
        """面板描述。`view=active` 只返回工作集；`all` 是显式目录/兼容视图。"""
        if view not in ("all", "active"):
            from .core.errors import ValidationError
            raise ValidationError("view 必须是 active 或 all", details={"view": view})
        active = set(self.active_instruments(actor))
        runtimes = [runtime for runtime in self.bus.instruments()
                    if view == "all" or runtime.spec.id in active]
        out = [self._describe_one(runtime) for runtime in runtimes]
        return {
            "ok": True,
            "mode": self.mode,
            "view": view,
            "actor": (actor.get("id") if isinstance(actor, Mapping)
                      else str(actor) if actor is not None else None),
            "base_url": self.base_url,
            "service_epoch": self.service_epoch,
            "context_enabled": context_enabled(),
            "instruments": out,
            "active_instruments": sorted(active),
            # 可用目录只给轻量条目；人点"加入"才 watch，不申请写权。
            "available": [
                {"id": r.spec.id, "label": r.spec.label,
                 "short": r.spec.short or r.spec.label, "class": r.klass.id,
                 "class_label": r.klass.label, "order": r.spec.order,
                 "note": r.spec.note}
                for r in self.bus.instruments()],
            "sharing": self.sharing.describe(),
            "seq": self.store.last_seq(),
            "paths": {k: str(v) for k, v in self.paths.items()},
        }

    def _describe_one(self, runtime) -> dict[str, Any]:
        payload = runtime.describe()
        snapshot = self.store.snapshot(runtime.spec.id)
        payload["state"] = snapshot.values if snapshot else {}
        # `values` 是**按字段 key 摊平后**的值：客户端不该知道 `channels.ch1.scale_v_div`
        # 这类路径（那是规范的事）。取不到的字段给 None 而不是省略——省略会让
        # 前端分不清"没这个字段"和"还没读到值"。
        # `values` 是**按字段 key 摊平**的值（`ch1.voltage_v`）：客户端不该知道
        # `channels.ch1.scale_v_div` 这类读取路径（那是规范的事）。取不到的字段给
        # None 而不是省略——省略会让前端分不清"没这个字段"和"还没读到值"。
        payload["values"] = (self.store.flat_values(runtime.spec.id)
                             if snapshot else {})
        payload["health"] = (
            snapshot.health if snapshot else {"reachable": None, "stale": True})
        payload["state_ts"] = snapshot.ts if snapshot else None
        payload["state_source"] = snapshot.source if snapshot else None
        payload["state_age_s"] = snapshot.age_s if snapshot else None
        payload["poll_status"] = (
            self.poller.status_of(runtime.spec.id).to_dict()
            if self.poller is not None else None)
        payload["operations"] = [
            {"id": info.id, "local": info.local, "label": info.label,
             "description": info.description, "risk": info.risk,
             "confirm": info.confirm, "panel": info.panel,
             "schema": info.schema}
            for info in self.catalog.for_instrument(runtime.spec.id).values()]
        payload["labels"] = {
            key: runtime.spec.label_for(key, field.label)
            for key, field in runtime.field_map.items()}
        payload["occupancy"] = [
            item for item in self.sharing.describe().get("leases", [])
            if item.get("instrument") == runtime.spec.id]
        return payload

    def instrument(self, instrument_id: str) -> dict[str, Any]:
        return self._describe_one(self.bus.runtime(instrument_id))

    def state(self, instrument_id: str) -> dict[str, Any]:
        runtime = self.bus.runtime(instrument_id)  # 未知仪器在这里抛（不静默返回空）
        snapshot = self.store.snapshot(instrument_id)
        if snapshot is None:
            return {"ok": True, "instrument": instrument_id, "state": {},
                    "values": {}, "flat": {}, "never_read": True}
        return {"ok": True, "instrument": instrument_id, "state": snapshot.values,
                # `values` 与 `describe()` 的同名字段同义：**按字段 key 摊平**。
                # 客户端只认这个（它不该知道 `channels.ch1.scale_v_div` 这类路径）。
                "values": self.store.flat_values(instrument_id),
                # `flat` 是同一个东西的历史别名（早先的脚本在用），保留。
                "flat": self.store.flat_values(instrument_id),
                "ts": snapshot.ts, "source": snapshot.source,
                "health": snapshot.health, "seq": snapshot.seq,
                "age_s": snapshot.age_s}

    # ------------------------------------------------------------- 执行
    def execute(self, instrument_id: str, op_id: str,
                args: Mapping[str, Any] | None = None, *,
                source: str = SOURCE_AGENT, actor: Any = None,
                purpose: str = "", ttl_s: float | None = None) -> dict[str, Any]:
        result = self.bus.execute(instrument_id, op_id, args, source=source,
                                  actor=actor, purpose=purpose, ttl_s=ttl_s)
        return result.to_dict()

    def write_field(self, instrument_id: str, field: str, value: Any, *,
                    source: str = SOURCE_HUMAN, actor: Any = None,
                    purpose: str = "", ttl_s: float | None = None) -> dict[str, Any]:
        return self.bus.write_field(instrument_id, field, value, source=source,
                                    actor=actor, purpose=purpose, ttl_s=ttl_s).to_dict()

    def run_action(self, instrument_id: str, action: str, *,
                   source: str = SOURCE_HUMAN,
                   extra_args: Mapping[str, Any] | None = None,
                   actor: Any = None, purpose: str = "",
                   ttl_s: float | None = None) -> dict[str, Any]:
        return self.bus.run_action(instrument_id, action, source=source,
                                   extra_args=extra_args, actor=actor,
                                   purpose=purpose, ttl_s=ttl_s).to_dict()

    def refresh(self, instrument_id: str, *,
                source: str = SOURCE_SYSTEM, actor: Any = None) -> dict[str, Any]:
        try:
            flat = self.bus.refresh(instrument_id, source=source, actor=actor)
        except ConsoleError as exc:
            return exc.to_dict()
        return {"ok": True, "instrument": instrument_id, "flat": flat,
                "state": self.state(instrument_id)["state"]}

    def health(self, instrument_id: str) -> dict[str, Any]:
        info = self.bus.health(instrument_id)
        return {"ok": bool(info.get("reachable")), "instrument": instrument_id,
                "health": info}

    def refresh_all(self, *, source: str = SOURCE_SYSTEM) -> dict[str, Any]:
        """刷新全部仪器（**串行**，单台失败不影响其它台）。"""
        results: dict[str, Any] = {}
        for runtime in self.bus.instruments():
            results[runtime.spec.id] = self.refresh(runtime.spec.id, source=source)
        return {"ok": True, "results": results}

    # ------------------------------------------------------------- 工作集与租约
    def use(self, actor: Any, instrument_id: str, action: str = "watch", *,
            lease_ids: Iterable[str] = ()) -> dict[str, Any]:
        """加入/退出工作集。watch 只观察，不获得写权；leave 需显式 lease_ids。"""
        runtime = self.bus.runtime(instrument_id)
        if action == "touch":
            before = instrument_id in self.sharing.active_instruments()
            payload = self.sharing.touch(actor, instrument_id)
            if not before:
                self.store.update(instrument_id, None, source=SOURCE_AGENT,
                                  op="workspace.use", args=payload,
                                  actor=_actor_id(actor))
            return payload
        if action == "watch":
            payload = self.sharing.watch(actor, instrument_id)
            self.store.update(instrument_id, None, source=SOURCE_HUMAN,
                              op="workspace.watch", args={"actor": _actor_id(actor)},
                              actor=_actor_id(actor))
            return payload
        if action == "unwatch":
            payload = self.sharing.unwatch(actor, instrument_id)
        elif action == "leave":
            payload = self.sharing.leave(actor, instrument_id, lease_ids)
        else:
            from .core.errors import ValidationError
            raise ValidationError("action 必须是 touch/watch/unwatch/leave",
                                  details={"action": action})
        self.store.update(instrument_id, None, source=SOURCE_HUMAN,
                          op=f"workspace.{action}", args={"actor": _actor_id(actor)},
                          actor=_actor_id(actor))
        return payload

    def acquire(self, actor: Any, instrument_id: str, *,
                resources: Iterable[str] = ("instrument",),
                purpose: str = "", ttl_s: float = 300.0) -> dict[str, Any]:
        """显式申请任务期**写**租约（MVP 所有写都 exclusive）。"""
        runtime = self.bus.runtime(instrument_id)
        resources = tuple(resources)
        self._validate_resources(runtime, resources)
        known = {item["id"] for item in self.sharing.describe().get("leases", [])}
        leases = self.sharing.acquire_many(actor, instrument_id, resources,
                                           purpose=purpose, ttl_s=ttl_s)
        self.bus._emit_new_leases(runtime, _actor_dict(actor, SOURCE_AGENT),
                                  SOURCE_AGENT, leases, known)
        return {"ok": True, "instrument": instrument_id,
                "service_epoch": self.service_epoch,
                "leases": [lease.to_dict() for lease in leases]}

    def release(self, actor: Any, lease_id: str) -> dict[str, Any]:
        payload = self.sharing.release(actor, lease_id)
        lease = payload["released"]
        self.store.update(lease["instrument"], None, source=SOURCE_AGENT,
                          op="lease.release", args={"lease_id": lease_id},
                          actor=_actor_id(actor), resources=(lease["resource"],),
                          lease_ids=(lease_id,))
        return payload

    def heartbeat(self, actor: Any, lease_ids: Iterable[str] = ()) -> dict[str, Any]:
        return self.sharing.heartbeat(actor, list(lease_ids))

    def sharing_status(self) -> dict[str, Any]:
        return {"ok": True, "service_epoch": self.service_epoch,
                **self.sharing.describe()}

    def prepare_legacy(self, kind: str, tool_name: str, args: Mapping[str, Any],
                       *, actor: Any, risk: str) -> dict[str, Any]:
        """既有 MCP 工具的统一**写前**仲裁；读操作只 touch，不占写租约。"""
        runtime = next((r for r in self.bus.instruments()
                        if r.spec.id == kind or r.spec.resolver_kind == kind), None)
        if runtime is None:
            raise UnknownInstrument(f"没有 resolver_kind={kind!r} 的仪器")
        caller = _actor_dict(actor, SOURCE_AGENT)
        self.bus._touch(runtime, caller, SOURCE_AGENT)
        resource = runtime.klass.sharing.legacy_resource(tool_name, args, risk=risk)
        if resource is None:
            return {"ok": True, "instrument": runtime.spec.id, "actor": caller,
                    "resources": [], "lease_ids": [], "service_epoch": self.service_epoch}
        known = {item["id"] for item in self.sharing.describe().get("leases", [])}
        self._validate_resources(runtime, (resource,))
        leases = self.sharing.acquire_many(
            caller, runtime.spec.id, (resource,), purpose=tool_name,
            metadata={"tool": tool_name, "legacy": True})
        self.bus._emit_new_leases(runtime, caller, SOURCE_AGENT, leases, known)
        return {"ok": True, "instrument": runtime.spec.id, "actor": caller,
                "resources": [resource], "lease_ids": [lease.id for lease in leases],
                "expires_at": min(lease.expires_at for lease in leases),
                "service_epoch": self.service_epoch}

    def validate_legacy(self, instrument_id: str, resources: Iterable[str],
                        lease_ids: Iterable[str], *, actor: Any) -> dict[str, Any]:
        self.sharing.validate(actor, list(lease_ids), instrument=instrument_id,
                              resources=list(resources))
        return {"ok": True}

    def _validate_resources(self, runtime: Any, resources: Iterable[str]) -> None:
        from .core.errors import ValidationError
        from .core.sharing import normalize_resource
        for item in resources:
            resource = normalize_resource(item)
            if resource == "instrument":
                continue
            channel = resource.split(":", 1)[1]
            if not any(key.startswith(channel + ".") for key in runtime.field_map):
                raise ValidationError(
                    f"{runtime.spec.id} 没有通道 {channel}",
                    details={"instrument": runtime.spec.id, "resource": resource})

    def _sharing_reaper_loop(self) -> None:
        """周期清理过期控制关系；**不碰设备**，更不假装设备已恢复安全态。"""
        while not self._sharing_stop.wait(1.0):
            before = {item["id"]: item for item in
                      self.sharing.describe().get("leases", [])}
            active_before = set(self.sharing.active_instruments())
            expired = self.sharing.expire()
            for lease_id in expired:
                lease = before.get(lease_id)
                if not lease:
                    continue
                self.store.update(
                    lease["instrument"], None, source=SOURCE_SYSTEM,
                    op="lease.expired", ok=False,
                    error="租约已过期；只撤销控制授权，仪器状态需重新读取核验",
                    args={"lease_id": lease_id, "purpose": lease.get("purpose", "")},
                    actor=lease["owner"], resources=(lease["resource"],),
                    lease_ids=(lease_id,))
            disappeared = active_before - set(self.sharing.active_instruments())
            for instrument_id in sorted(disappeared):
                self.store.update(instrument_id, None, source=SOURCE_SYSTEM,
                                  op="workspace.expire",
                                  args={"reason": "presence_or_lease_ttl"})

    # ------------------------------------------------------------- 事件
    def changes(self, *, since_seq: int = 0, instrument: str | None = None,
                source: str | None = None, unacked_only: bool = False,
                limit: int = 200) -> dict[str, Any]:
        rows = self.store.events(since_seq=since_seq, instrument=instrument,
                                 source=source, unacked_only=unacked_only,
                                 limit=limit)
        return {
            "ok": True,
            "seq": self.store.last_seq(),
            "events": [event.to_dict() for event in rows],
            "pending_human": len(self.store.pending_human_changes(limit=1000)),
        }

    def acknowledge(self, *, instrument: str | None = None,
                    upto_seq: int | None = None, actor: Any = None) -> dict[str, Any]:
        count = self.context.acknowledge(instrument=instrument, upto_seq=upto_seq,
                                        actor=actor)
        return {"ok": True, "acknowledged": count, "seq": self.store.last_seq()}

    def context_text(self, *, actor: Any = None) -> str:
        """系统提示词片段，只覆盖这个 actor 的工作集（及他人正在占用的仪器）。

        不再把"缓存里所有从未读取的仪器"注入每个会话——那既不是按需，也会让所有
        工程的系统提示词互相污染。
        """
        active = set(self.active_instruments(actor))
        labels = {r.spec.id: {k: r.spec.label_for(k, f.label)
                              for k, f in r.field_map.items()}
                  for r in self.bus.instruments() if r.spec.id in active}
        policies = {r.spec.id: r.context for r in self.bus.instruments()
                    if r.spec.id in active}
        return self.context.render(labels_by_instrument=labels, policies=policies,
                                   actor=actor)

    # ------------------------------------------------------------- 轮询
    def poll(self, instrument_id: str | None = None,
             action: str = "status", **kwargs: Any) -> dict[str, Any]:
        """轮询控制：`action` ∈ status | enable | disable | configure。"""
        if self.poller is None:
            raise ConsoleError("轮询未启用（构造时 enable_polling=False）",
                               hint="中控启动时打开了轮询才有这个接口。")
        if action == "status":
            status = self.poller.status()
            if instrument_id:
                status["instrument"] = self.poller.status_of(instrument_id).to_dict()
            return {"ok": True, **status}
        if instrument_id is None:
            raise ConsoleError("轮询操作需要 instrument_id")
        if action == "enable":
            return {"ok": True, "status": self.poller.enable(
                instrument_id, **{k: v for k, v in kwargs.items() if v is not None}
            ).to_dict()}
        if action == "disable":
            return {"ok": True, "status": self.poller.disable(
                instrument_id, reason=kwargs.get("reason") or "manual").to_dict()}
        if action == "configure":
            keep = {k: v for k, v in kwargs.items() if v is not None}
            return {"ok": True,
                    "status": self.poller.configure(instrument_id, **keep).to_dict()}
        raise ConsoleError(f"未知轮询动作 {action!r}",
                           hint="可用：status / enable / disable / configure")

    # ------------------------------------------------------------- 生命周期
    def shutdown(self) -> None:
        with self._lock:
            if self._closed:
                return
            self._closed = True
        if self.poller is not None:
            self.poller.stop()
        self._sharing_stop.set()
        self._sharing_reaper.join(timeout=2.0)
        self.store.persist_snapshots()

    def __enter__(self) -> "InstrumentConsole":
        return self

    def __exit__(self, *exc: Any) -> None:
        self.shutdown()


def _subscriber_count(store: StateStore) -> int:
    return int(store.stats().get("subscribers") or 0)


def _safe_extract(runtime, snapshot: Mapping[str, Any]) -> dict[str, Any]:
    """按字段规范从快照抽值；单个字段取不到只影响它自己（不炸整个 describe）。

    ⚠ 当前 `describe()` / `state()` 都走 `StateStore.flat_values()`（快照本来就是
    按字段 key 存的），本函数只在**快照是驱动原始形态**（`output_on` 这种嵌套）时
    才需要——保留给"直接拿驱动返回值渲染面板"这类扩展点，别删。
    """
    try:
        return runtime.extract(snapshot)
    except Exception:                            # noqa: BLE001
        return {}


def _filter_catalog(catalog, keep: set[str]):
    """假模式：只保留假仪器的操作。"""
    from .core.ops import OpCatalog

    return OpCatalog({info.id: info for info in catalog if info.instrument in keep})


def _actor_id(actor: Any) -> str:
    if isinstance(actor, Mapping):
        return str(actor.get("id") or "")
    return str(actor or "")


def _actor_dict(actor: Any, source: str) -> dict[str, Any]:
    if isinstance(actor, Mapping):
        out = {key: str(actor.get(key) or "")
               for key in ("id", "label", "workspace", "session")}
    else:
        out = {"id": str(actor or ""), "label": "", "workspace": "", "session": ""}
    if not out["id"]:
        out["id"] = "human:panel" if source == SOURCE_HUMAN else "agent:unattributed"
    out["source"] = source
    return out


def describe_policies(console: InstrumentConsole) -> dict[str, Any]:
    """给上下文装配器的策略表（测试用）。"""
    return {r.spec.id: effective_context(r.spec, r.klass)
            for r in console.bus.instruments()}


def describe_fields(console: InstrumentConsole, instrument_id: str):
    runtime = console.bus.runtime(instrument_id)
    return effective_fields(runtime.spec, runtime.klass)


def describe_poll(console: InstrumentConsole, instrument_id: str):
    runtime = console.bus.runtime(instrument_id)
    return effective_poll(runtime.spec, runtime.klass)


def _unused(*_args: Any) -> None:  # pragma: no cover
    return None


for _name in ("SOURCE_AGENT", "SOURCE_HUMAN", "SOURCE_POLL", "SOURCE_SYSTEM"):
    globals().setdefault(_name, globals().get(_name))

# 让类型检查器知道这些名字被用到（导出给调用方）
_ = (OperationResult, ChangeEvent, UnknownInstrument, PollerStatus, _unused)
