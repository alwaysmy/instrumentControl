"""多 agent 工作集 + 资源租约 —— "谁在用这台仪器"的唯一事实来源。

## 这个模块解决什么

中控是**一台机器上一个进程**，但连它的 agent 可能有很多个（MCP 客户端、DSH 插件、
OpenChamber、临时脚本）。没有租约时，"两个人同时改同一台仪器"只能靠运气：一个
agent 扫频扫到一半，另一个把频率设成别的值，两边都以为自己是唯一操作者——而且
**两边都成功**，用"成功/失败"判断不出来（与 `docs/visa_concurrency_20260917.md`
记录的同设备并发串台是同一类问题）。

租约把这件事变成**可查询的状态**：谁持有、占什么资源、什么时候过期、为什么占用。

## 资源图

本模块只认两种资源，且**不认识任何具体仪器**：

    instrument       整机——与任何 channel 互斥
    channel:ch1      单通道——不同通道可共存

**拓扑耦合不在这里做**。像电源 SERI/PARA 下"ch1 与 ch2 必须一起占用"这种约束需要
类规范（`spec/classes/*.json`）的知识，由上层按规范展开成多个 `channel:*` 租约。
本模块只保证"给定资源集合的互斥语义正确"，这样它才能被任意仪器复用。

展开成多个资源时用 `acquire_many()`（**全有或全无**），不要循环调 `acquire()`：
后者第二次被拒会留下没人释放的部分占用，别人永远等不到
（`docs/gpt_qa/20261110-instrument-console-sharing.md` 的坑 #6）。

## 冲突判据（`leases_conflict`）

四条同时成立才算冲突：**同一台仪器** + **不同 owner** + **资源不兼容** +
**至少一方 exclusive**。

| 场景 | 结果 |
|---|---|
| 同资源，exclusive vs 任何 | 冲突 |
| 同资源，shared vs shared | 相容 |
| 不同 channel | 相容 |
| instrument vs 任意 channel | 至少一方 exclusive 时冲突 |
| 同 owner（同 instrument+resource+mode） | 相容，幂等续租 |

**shared + shared 永不冲突**（含整机 vs 通道）——这是 `shared` 的定义：持有人在语义
上接受并发。要独占就用 `exclusive`。反过来，只要任一方是 `exclusive`，整机与通道
之间就一定冲突（整机租约覆盖通道的资源）。

## 时钟可注入、不持久化

`clock` 默认 `time.time`，测试注入假时钟即可精确驱动过期。**租约只在内存里**：
进程重启必须清空——"设备已经在别人手里"这种事实跨重启残留，比没有租约更危险。

## 线程模型

只有一把 `RLock`，**不起线程**。过期清理是**显式**的（每个公开方法开头做一遍），
没有后台 tick——后台线程会把"什么时候清掉"变成不可测的时序问题。

## 输出契约

公开方法的返回值都可 `json.dumps`：查询类直接返回 `dict` / `list[dict]`；
`acquire()` 返回 `Lease`（数据类），它的 `to_dict()` 同样 JSON-safe（时间戳已四舍五入，
`metadata` 在入口就校验过可序列化）。失败走 `ConsoleError` 子类，其 `to_dict()`
即稳定错误载荷——与本仓"core 抛错、总线转载荷"的分层一致。
"""
from __future__ import annotations

import json
import math
import threading
import time
import uuid
from dataclasses import dataclass, field, replace
from typing import Any, Callable, Mapping

from .errors import Busy, ValidationError

__all__ = [
    "ACTOR_SOURCE_DEFAULT",
    "ACTOR_TTL_S",
    "DEFAULT_TTL_S",
    "MAX_TTL_S",
    "LEASE_MODES",
    "MODE_EXCLUSIVE",
    "MODE_SHARED",
    "RESOURCE_CHANNEL_PREFIX",
    "RESOURCE_INSTRUMENT",
    "Actor",
    "Conflict",
    "Lease",
    "LeaseError",
    "SharingRegistry",
    "channel_resource",
    "leases_conflict",
    "normalize_resource",
    "resources_incompatible",
]

#: 整机资源：与任意通道互斥。
RESOURCE_INSTRUMENT = "instrument"
#: 通道资源前缀，完整形如 `channel:ch1`。
RESOURCE_CHANNEL_PREFIX = "channel:"

#: 独占：同资源同期只允许一个 owner。
MODE_EXCLUSIVE = "exclusive"
#: 共享：与其他 shared 持有人相容（只读/旁观场景）。
MODE_SHARED = "shared"
LEASE_MODES = (MODE_EXCLUSIVE, MODE_SHARED)

#: 租约与工作集的默认有效期（秒）。短于一次典型实验的构建时间，长于一次测量。
DEFAULT_TTL_S = 300.0
#: 客户端只能申请**有限**租约；长任务靠心跳/重入续租。拒绝 inf/NaN 与超长 TTL，
#: 否则一个写错参数的调用就能把仪器永久占住。
MAX_TTL_S = 3600.0
#: 没有任何租约/工作集时，Actor 记录自身的存活时间（秒）——只影响 `describe()` 的可见性。
ACTOR_TTL_S = 900.0
#: `source` 的默认值。取值与 `core.snapshot.SOURCES` 同一套词汇（此处不 import，
#: 保持本模块只依赖标准库）。
ACTOR_SOURCE_DEFAULT = "agent"

_PRESENCE_TOUCH = "touch"
_PRESENCE_WATCH = "watch"
_PRESENCE_KINDS = (_PRESENCE_TOUCH, _PRESENCE_WATCH)


# ── 错误 ────────────────────────────────────────────────────────────────
class Conflict(Busy):
    """资源租约冲突（与**单次 I/O 正在执行**的 `busy` 明确区分）。"""

    error_type = "resource_busy"
    hint = ("等对方释放或改选其它通道；用 conflicts() 查是谁占着。"
            "示波器的时基/触发/采集属于整机资源，不因目标通道不同而自动兼容")


class LeaseError(ValidationError):
    """租约操作失败：lease_id 不存在（含已过期）／不是自己的租约。

    归 `param_validation`——这两种都是**入参**问题（id 拼错、拿别人的 id 来释放），
    不是设备或资源状态问题。
    """

    hint = "用 describe() 看当前租约；过期租约在下一次调用时自动清理"


# ── 值对象 ──────────────────────────────────────────────────────────────
@dataclass(frozen=True)
class Actor:
    """一个 agent 的身份（`id` 是唯一键，其余是给人看的上下文）。"""

    id: str
    label: str = ""
    workspace: str = ""
    session: str = ""
    source: str = ACTOR_SOURCE_DEFAULT
    last_seen: float = 0.0

    def to_dict(self) -> dict[str, Any]:
        return {
            "id": self.id,
            "label": self.label,
            "workspace": self.workspace,
            "session": self.session,
            "source": self.source,
            "last_seen": _round_ts(self.last_seen),
        }

    @classmethod
    def coerce(cls, value: Any) -> "Actor":
        """`Actor` / dict / 纯 id 字符串 → `Actor`（空 id 立即拒绝）。"""
        if isinstance(value, cls):
            record = value
        elif isinstance(value, Mapping):
            record = cls(
                id=str(value.get("id") or "").strip(),
                label=str(value.get("label") or ""),
                workspace=str(value.get("workspace") or ""),
                session=str(value.get("session") or ""),
                source=str(value.get("source") or ACTOR_SOURCE_DEFAULT),
                last_seen=float(value.get("last_seen") or 0.0),
            )
        else:
            record = cls(id=str(value or "").strip())
        if not record.id:
            raise ValidationError("actor 不能为空（可以是 Actor 或 id 字符串）")
        return record


@dataclass(frozen=True)
class Lease:
    """一次资源占用。不可变——续租返回新实例（`id` 与 `created_at` 保持不变）。"""

    id: str
    instrument: str
    resource: str
    owner: str
    mode: str = MODE_EXCLUSIVE
    purpose: str = ""
    created_at: float = 0.0
    expires_at: float = 0.0
    ttl_s: float = DEFAULT_TTL_S
    metadata: Mapping[str, Any] = field(default_factory=dict)
    #: 单调时钟截止点（**不序列化**）。`expires_at` 是墙钟，只用于展示；
    #: 真正过期判定绝不随用户改系统时间而漂移。
    deadline: float = field(default=0.0, repr=False, compare=False)

    def is_expired(self, now: float) -> bool:
        return now >= (self.deadline or self.expires_at)

    def remaining_s(self, now: float) -> float:
        return max(0.0, _round_ts((self.deadline or self.expires_at) - now))

    def to_dict(self, now: float | None = None) -> dict[str, Any]:
        payload: dict[str, Any] = {
            "id": self.id,
            "instrument": self.instrument,
            "resource": self.resource,
            "owner": self.owner,
            "mode": self.mode,
            "purpose": self.purpose,
            "created_at": _round_ts(self.created_at),
            "expires_at": _round_ts(self.expires_at),
            "ttl_s": _round_ts(self.ttl_s),
            "metadata": dict(self.metadata),
        }
        if now is not None:
            payload["remaining_s"] = self.remaining_s(now)
        return payload


@dataclass(frozen=True)
class _Presence:
    """工作集条目（touch / watch）。两者独立：`unwatch` 不会抹掉 `touch`。"""

    actor_id: str
    instrument: str
    kind: str
    created_at: float
    expires_at: float
    ttl_s: float
    deadline: float = field(default=0.0, repr=False, compare=False)

    def to_dict(self, now: float) -> dict[str, Any]:
        return {
            "actor": self.actor_id,
            "instrument": self.instrument,
            "kind": self.kind,
            "created_at": _round_ts(self.created_at),
            "expires_at": _round_ts(self.expires_at),
            "ttl_s": _round_ts(self.ttl_s),
            "remaining_s": max(0.0, _round_ts((self.deadline or self.expires_at) - now)),
        }


# ── 资源与冲突判据（纯函数，可单独测）──────────────────────────────────
def resources_incompatible(a: str, b: str) -> bool:
    """两个资源是否互相排斥。

    同资源排斥；整机与任意通道排斥；**不同通道共存**。本函数只看资源，不看 mode
    与 owner——那两维由 `leases_conflict` 叠加。
    """
    if a == b:
        return True
    return a == RESOURCE_INSTRUMENT or b == RESOURCE_INSTRUMENT


def leases_conflict(a: Lease, b: Lease) -> bool:
    """两个租约是否互斥（四条同时成立：同仪器 + 不同 owner + 资源不兼容 + 任一方独占）。"""
    if a.instrument != b.instrument:
        return False
    if a.owner == b.owner:
        return False
    if not resources_incompatible(a.resource, b.resource):
        return False
    return a.mode == MODE_EXCLUSIVE or b.mode == MODE_EXCLUSIVE


def normalize_resource(value: Any) -> str:
    """资源名归一化：`None`/空/`instrument` → 整机；`channel:chN` 或 `chN` → 通道。

    通道名统一小写——否则 `channel:CH1` 与 `channel:ch1` 会被当成两个资源，
    冲突检测静默失效。
    """
    if value is None:
        return RESOURCE_INSTRUMENT
    text = str(value).strip().lower()
    if not text or text == RESOURCE_INSTRUMENT:
        return RESOURCE_INSTRUMENT
    if text.startswith(RESOURCE_CHANNEL_PREFIX):
        name = text[len(RESOURCE_CHANNEL_PREFIX):].strip()
        if _valid_channel_name(name):
            return RESOURCE_CHANNEL_PREFIX + name
        raise ValidationError(
            f"非法通道资源 {value!r}；形如 'channel:ch1'",
            details={"resource": str(value)})
    if text.startswith("ch") and text[2:].isdigit() and len(text) > 2:
        return RESOURCE_CHANNEL_PREFIX + text
    raise ValidationError(
        f"未知资源 {value!r}；只接受 'instrument' 或 'channel:<name>'",
        details={"resource": str(value)})


def channel_resource(name: Any) -> str:
    """`1` / `'ch1'` / `'channel:ch1'` → `'channel:ch1'`（便利函数，统一成规范串）。"""
    text = str(name).strip().lower()
    if text.startswith(RESOURCE_CHANNEL_PREFIX) or (text.startswith("ch") and len(text) > 2):
        return normalize_resource(text)
    if text.isdigit():
        return normalize_resource(f"ch{text}")
    return normalize_resource(RESOURCE_CHANNEL_PREFIX + text)


# ── 注册表 ──────────────────────────────────────────────────────────────
class SharingRegistry:
    """多 agent 工作集 + 资源租约（线程安全、内存态、时钟可注入）。

    典型用法：

        registry = SharingRegistry()
        lease = registry.acquire("agent-a", "psu", "channel:ch1",
                                 purpose="扫频 0-5V")
        try:
            ...                                        # 干活
        finally:
            registry.release("agent-a", lease.id)

    同一 agent 对同一 `(instrument, resource, mode)` 重复 `acquire` 是**幂等续租**：
    租约 id 不变、`expires_at` 顺延。所以长任务只要周期性重入即可保活。
    """

    def __init__(self, *, clock: Callable[[], float] | None = None,
                 wall_clock: Callable[[], float] | None = None) -> None:
        # 过期用 monotonic，展示用墙钟。测试只传 clock 时墙钟也用它，保持假时钟
        # 测试的确定性；生产默认则是 time.monotonic + time.time。
        self._clock = clock or time.monotonic
        self._wall_clock = wall_clock or (clock if clock is not None else time.time)
        self._lock = threading.RLock()
        self._actors: dict[str, Actor] = {}
        self._actor_activity: dict[str, float] = {}
        self._presences: dict[tuple[str, str, str], _Presence] = {}
        self._leases: dict[str, Lease] = {}

    # ------------------------------------------------------------- 工作集
    def touch(self, actor: Any, instrument: Any,
              ttl_s: float = DEFAULT_TTL_S) -> dict[str, Any]:
        """登记"这个 agent 正在这台仪器上工作"（不占资源、不阻塞任何人）。"""
        return self._upsert_presence(actor, instrument, _PRESENCE_TOUCH, ttl_s)

    def watch(self, actor: Any, instrument: Any,
              ttl_s: float = DEFAULT_TTL_S) -> dict[str, Any]:
        """登记"这个 agent 关注这台仪器的状态"（与 touch 独立，`unwatch` 只撤 watch）。"""
        return self._upsert_presence(actor, instrument, _PRESENCE_WATCH, ttl_s)

    def unwatch(self, actor: Any, instrument: Any) -> dict[str, Any]:
        """撤销 watch。**不**影响同 actor 的 touch 与租约。"""
        actor_id = _actor_id(actor)
        instrument_id = _instrument_id(instrument)
        with self._lock:
            now = self._now()
            self._expire_locked(now)
            removed = self._presences.pop((actor_id, instrument_id, _PRESENCE_WATCH),
                                          None)
            return {
                "ok": True,
                "removed": removed is not None,
                "actor": actor_id,
                "instrument": instrument_id,
            }

    def heartbeat(self, actor: Any, lease_ids: Any = None) -> dict[str, Any]:
        """刷新 actor 与工作集，并只续租**本次显式列出**的 lease id。

        不传 `lease_ids` 时只保活 presence，不续任何租约。这样旧进程延迟恢复时，
        不会仅凭一个相同 actor 名称就把新一世代的全部租约续上。
        """
        with self._lock:
            now = self._now()
            self._expire_locked(now)
            record = self._remember_actor(actor, now)
            refreshed = 0
            for key, presence in list(self._presences.items()):
                if presence.actor_id != record.id:
                    continue
                self._presences[key] = replace(
                    presence, expires_at=self._wall() + presence.ttl_s,
                    deadline=now + presence.ttl_s)
                refreshed += 1
            wanted = {str(item) for item in (lease_ids or ())}
            leases_refreshed = 0
            for lease_id in wanted:
                lease = self._leases.get(lease_id)
                if lease is None or lease.owner != record.id:
                    raise Conflict(
                        f"心跳里的租约 {lease_id!r} 已失效或不属于 {record.id!r}",
                        details={"actor": record.id, "lease_id": lease_id,
                                 "reason": "stale_fencing_token"})
                self._leases[lease_id] = replace(
                    lease, expires_at=self._wall() + lease.ttl_s,
                    deadline=now + lease.ttl_s)
                leases_refreshed += 1
            return {
                "ok": True,
                "actor": record.to_dict(),
                "presences_refreshed": refreshed,
                "leases_refreshed": leases_refreshed,
            }

    # ------------------------------------------------------------- 租约
    def acquire(self, actor: Any, instrument: Any,
                resource: Any = RESOURCE_INSTRUMENT,
                mode: str = MODE_EXCLUSIVE,
                purpose: str = "",
                ttl_s: float = DEFAULT_TTL_S,
                metadata: Mapping[str, Any] | None = None) -> Lease:
        """申请资源租约。

        同一 `(instrument, resource, mode)` 上重复申请是**幂等续租**：id 与
        `created_at` 保留，`expires_at` 顺延；`purpose` 只在本次非空时覆盖，
        `metadata` 按键合并（本次的值优先）。

        与既有租约冲突时抛 `Conflict`（`error_type == "resource_busy"`），`details` 里带
        冲突租约的完整快照。
        """
        instrument_id = _instrument_id(instrument)
        resource_id = normalize_resource(resource)
        mode_id = _normalize_mode(mode)
        ttl = _positive_ttl(ttl_s)
        meta = _json_safe_metadata(metadata)

        with self._lock:
            now = self._now()
            self._expire_locked(now)
            record = self._remember_actor(actor, now)

            existing = self._find_lease(record.id, instrument_id, resource_id, mode_id)
            if existing is not None:
                renewed = replace(
                    existing,
                    purpose=str(purpose) or existing.purpose,
                    expires_at=self._wall() + ttl,
                    deadline=now + ttl,
                    ttl_s=ttl,
                    metadata={**dict(existing.metadata), **meta},
                )
                self._leases[renewed.id] = renewed
                return renewed

            probe = Lease(
                id="",
                instrument=instrument_id,
                resource=resource_id,
                owner=record.id,
                mode=mode_id,
                purpose=str(purpose),
                created_at=self._wall(),
                expires_at=self._wall() + ttl,
                deadline=now + ttl,
                ttl_s=ttl,
                metadata=meta,
            )
            blockers = [lease for lease in self._leases.values()
                        if leases_conflict(probe, lease)]
            if blockers:
                holders = ", ".join(sorted({lease.owner for lease in blockers}))
                raise Conflict(
                    f"{instrument_id} 的 {resource_id} 已被 {holders} 占用",
                    details={
                        "instrument": instrument_id,
                        "resource": resource_id,
                        "mode": mode_id,
                        "conflicts": [lease.to_dict(now) for lease in blockers],
                    })

            lease = replace(probe, id=_new_lease_id())
            self._leases[lease.id] = lease
            return lease

    def acquire_many(self, actor: Any, instrument: Any, resources: Any, *,
                     mode: str = MODE_EXCLUSIVE,
                     purpose: str = "",
                     ttl_s: float = DEFAULT_TTL_S,
                     metadata: Mapping[str, Any] | None = None) -> list[Lease]:
        """一次申请**多个**资源，**全有或全无**。

        为什么必须有它：按规范做拓扑耦合时（电源 SERI/PARA 下 ch1 与 ch2 是一对），
        调用方若写成 `for r in resources: acquire(r)`，第二次被拒就会留下**部分占用**
        ——已占的资源没人释放，别人永远等不到（`docs/gpt_qa/20261110-instrument-console-sharing.md`
        的坑 #6）。本方法在**同一把锁内**先判定全部冲突再统一落库，因此不存在中间态。

        重叠资源按首次出现去重；任一资源冲突则整体拒绝，`details["resources"]` 给出
        请求的全集，`details["conflicts"]` 给出挡路的租约。
        """
        instrument_id = _instrument_id(instrument)
        requested: list[str] = []
        for item in (resources or ()):
            resource_id = normalize_resource(item)
            if resource_id not in requested:
                requested.append(resource_id)
        if not requested:
            raise ValidationError("resources 不能为空",
                                  details={"instrument": instrument_id})
        mode_id = _normalize_mode(mode)
        ttl = _positive_ttl(ttl_s)
        meta = _json_safe_metadata(metadata)

        with self._lock:
            now = self._now()
            self._expire_locked(now)
            record = self._remember_actor(actor, now)

            # 第一遍：只算，不写——任何一条冲突都整体拒绝（全有或全无）。
            renew: list[Lease] = []
            create: list[Lease] = []
            for resource_id in requested:
                existing = self._find_lease(record.id, instrument_id, resource_id,
                                            mode_id)
                if existing is not None:
                    renew.append(existing)
                    continue
                create.append(Lease(id="", instrument=instrument_id,
                                    resource=resource_id, owner=record.id,
                                    mode=mode_id, purpose=str(purpose),
                                    created_at=self._wall(), expires_at=self._wall() + ttl,
                                    deadline=now + ttl, ttl_s=ttl, metadata=meta))

            blockers: dict[str, Lease] = {}
            for probe in create:
                for lease in self._leases.values():
                    if leases_conflict(probe, lease):
                        blockers[lease.id] = lease
            if blockers:
                holders = ", ".join(sorted({lease.owner
                                            for lease in blockers.values()}))
                raise Conflict(
                    f"{instrument_id} 的资源已被 {holders} 占用，本次申请整体拒绝",
                    details={
                        "instrument": instrument_id,
                        "resources": requested,
                        "mode": mode_id,
                        "conflicts": [lease.to_dict(now)
                                      for _, lease in sorted(blockers.items())],
                    })

            # 第二遍：落库。走到这里一定没有冲突。
            granted: list[Lease] = []
            for existing in renew:
                lease = replace(
                    existing,
                    purpose=str(purpose) or existing.purpose,
                    expires_at=self._wall() + ttl,
                    deadline=now + ttl,
                    ttl_s=ttl,
                    metadata={**dict(existing.metadata), **meta},
                )
                self._leases[lease.id] = lease
                granted.append(lease)
            for probe in create:
                lease = replace(probe, id=_new_lease_id())
                self._leases[lease.id] = lease
                granted.append(lease)
            return sorted(granted, key=lambda item: item.resource)

    def release(self, actor: Any, lease_id: Any) -> dict[str, Any]:
        """释放租约。**必须 owner + lease_id 同时匹配**——拿别人的 id 释放会被拒绝。"""
        actor_id = _actor_id(actor)
        wanted = str(lease_id or "").strip()
        if not wanted:
            raise LeaseError("release 需要 lease_id", details={"lease_id": ""})

        with self._lock:
            now = self._now()
            self._expire_locked(now)
            lease = self._leases.get(wanted)
            if lease is None:
                raise LeaseError(f"租约 {wanted!r} 不存在（可能已过期）",
                                 details={"lease_id": wanted})
            if lease.owner != actor_id:
                raise LeaseError(
                    f"租约 {wanted!r} 属于 {lease.owner!r}，{actor_id!r} 无权释放",
                    details={"lease_id": wanted, "owner": lease.owner,
                             "actor": actor_id})
            del self._leases[wanted]
            self._drop_idle_actors(now)
            return {"ok": True, "actor": actor_id, "released": lease.to_dict(now)}

    def validate(self, actor: Any, lease_ids: Any, *,
                 instrument: Any = None, resources: Any = None) -> list[Lease]:
        """在执行 I/O 前校验 fencing：这些**确切的 lease id**仍有效且覆盖资源。

        lease id 是随机唯一的 fencing token；不做"过期后顺手重申请"。旧任务即使
        恢复，也必须重新走 acquire，不能在另一个 owner 的租约之后悄悄继续写。
        调用方应在设备 I/O 锁内调用本方法。
        """
        actor_id = _actor_id(actor)
        ids = list(dict.fromkeys(str(item) for item in (lease_ids or ()) if str(item)))
        if not ids:
            raise Conflict("写操作没有有效租约", details={"actor": actor_id})
        with self._lock:
            now = self._now()
            self._expire_locked(now)
            leases: list[Lease] = []
            for lease_id in ids:
                lease = self._leases.get(lease_id)
                if lease is None or lease.owner != actor_id:
                    raise Conflict(
                        f"租约 {lease_id!r} 已失效或不属于 {actor_id!r}；本次未写仪器",
                        details={"actor": actor_id, "lease_id": lease_id,
                                 "reason": "stale_fencing_token"})
                if lease.mode != MODE_EXCLUSIVE:
                    raise Conflict(
                        f"shared 租约 {lease_id!r} 只能观察，不能授权写操作",
                        details={"actor": actor_id, "lease_id": lease_id,
                                 "reason": "shared_lease_cannot_write"})
                if instrument is not None and lease.instrument != _instrument_id(instrument):
                    raise Conflict("租约与目标仪器不符",
                                   details={"lease_id": lease_id,
                                            "instrument": _instrument_id(instrument)})
                leases.append(lease)
            held = {lease.resource for lease in leases}
            required = [normalize_resource(item) for item in (resources or ())]
            # 整机租约覆盖它的通道；通道租约**绝不**反向覆盖整机。
            missing = [item for item in required
                       if item not in held and RESOURCE_INSTRUMENT not in held]
            if missing:
                raise Conflict(
                    f"租约没有覆盖本次实际影响资源：{missing}",
                    details={"actor": actor_id, "missing": missing,
                             "held": sorted(held)})
            return leases

    def leave(self, actor: Any, instrument: Any, lease_ids: Any = None) -> dict[str, Any]:
        """结束工作：清除 touch/watch，并只释放**显式列出**的自有租约。

        只表示**控制关系结束**，不声称仪器已恢复安全态，也绝不自动复位/关输出。
        不传 lease_ids 时只移除观察，不释放任何租约（防止旧进程误清新世代）。
        """
        actor_id = _actor_id(actor)
        instrument_id = _instrument_id(instrument)
        with self._lock:
            now = self._now()
            self._expire_locked(now)
            wanted = {str(item) for item in (lease_ids or ())}
            lease_ids = [lease_id for lease_id, lease in self._leases.items()
                         if lease_id in wanted and lease.owner == actor_id
                         and lease.instrument == instrument_id]
            for lease_id in lease_ids:
                del self._leases[lease_id]
            presence_keys = [key for key in self._presences
                             if key[0] == actor_id and key[1] == instrument_id]
            for key in presence_keys:
                del self._presences[key]
            self._drop_idle_actors(now)
            return {"ok": True, "actor": actor_id, "instrument": instrument_id,
                    "released": len(lease_ids), "removed_presence": len(presence_keys)}

    def expire(self) -> list[str]:
        """清掉过期租约与过期工作集；返回被清掉的**租约 id**（升序）。"""
        with self._lock:
            return self._expire_locked(self._now())

    # ------------------------------------------------------------- 查询
    def active_instruments(self, actor: Any = None) -> list[str]:
        """当前有活动的仪器 id（升序）。

        默认全局 = 未过期的 touch/watch **加上**所有活跃租约；传 `actor` 则只看它。
        """
        actor_id = _actor_id(actor) if actor is not None else None
        with self._lock:
            now = self._now()
            self._expire_locked(now)
            names: set[str] = set()
            for presence in self._presences.values():
                if actor_id is None or presence.actor_id == actor_id:
                    names.add(presence.instrument)
            for lease in self._leases.values():
                if actor_id is None or lease.owner == actor_id:
                    names.add(lease.instrument)
            return sorted(names)

    def describe(self, actor: Any = None) -> dict[str, Any]:
        """全量快照（JSON-safe）。传 `actor` 只看它自己的活动。"""
        actor_id = _actor_id(actor) if actor is not None else None
        with self._lock:
            now = self._now()
            self._expire_locked(now)
            actors = [record.to_dict() for record in self._actors.values()
                      if actor_id is None or record.id == actor_id]
            presences = [presence.to_dict(now) for presence in self._presences.values()
                         if actor_id is None or presence.actor_id == actor_id]
            leases = [lease.to_dict(now) for lease in self._leases.values()
                      if actor_id is None or lease.owner == actor_id]
            instruments = sorted({item["instrument"] for item in presences}
                                 | {item["instrument"] for item in leases})
            return {
                "ok": True,
                "now": _round_ts(now),
                "actor": actor_id,
                "actors": sorted(actors, key=lambda item: item["id"]),
                "presences": sorted(presences, key=lambda item: (item["instrument"],
                                                                 item["actor"],
                                                                 item["kind"])),
                "leases": sorted(leases, key=lambda item: (item["instrument"],
                                                           item["resource"],
                                                           item["owner"])),
                "instruments": instruments,
            }

    def conflicts(self, instrument: Any,
                  resource: Any = RESOURCE_INSTRUMENT,
                  actor: Any = None) -> list[dict[str, Any]]:
        """查"谁会挡住 `actor` 以 exclusive 方式占用 `resource`"（JSON-safe 列表）。

        只看占位，不改状态——想拿租约仍然要 `acquire()`，届时在同一把锁内重新判定，
        所以本函数**不提供**任何并发保证。
        """
        instrument_id = _instrument_id(instrument)
        resource_id = normalize_resource(resource)
        actor_id = _actor_id(actor) if actor is not None else ""
        with self._lock:
            now = self._now()
            self._expire_locked(now)
            probe = Lease(id="", instrument=instrument_id, resource=resource_id,
                          owner=actor_id, mode=MODE_EXCLUSIVE,
                          created_at=now, expires_at=now, ttl_s=0.0)
            return [lease.to_dict(now) for lease in self._leases.values()
                    if leases_conflict(probe, lease)]

    # ------------------------------------------------------------- 内部
    def _now(self) -> float:
        return float(self._clock())

    def _wall(self) -> float:
        return float(self._wall_clock())

    def _upsert_presence(self, actor: Any, instrument: Any, kind: str,
                         ttl_s: float) -> dict[str, Any]:
        instrument_id = _instrument_id(instrument)
        ttl = _positive_ttl(ttl_s)
        with self._lock:
            now = self._now()
            self._expire_locked(now)
            record = self._remember_actor(actor, now)
            key = (record.id, instrument_id, kind)
            previous = self._presences.get(key)
            presence = _Presence(
                actor_id=record.id,
                instrument=instrument_id,
                kind=kind,
                created_at=previous.created_at if previous else self._wall(),
                expires_at=self._wall() + ttl,
                ttl_s=ttl,
                deadline=now + ttl,
            )
            self._presences[key] = presence
            return {"ok": True, "kind": kind, "presence": presence.to_dict(now)}

    def _remember_actor(self, actor: Any, now: float) -> Actor:
        """登记/刷新 actor。已知字段只在本次**非空**时覆盖（允许只传 id 的心跳）。"""
        incoming = Actor.coerce(actor)
        existing = self._actors.get(incoming.id)
        wall = self._wall()
        if existing is None:
            record = replace(incoming, last_seen=wall)
        else:
            record = Actor(
                id=existing.id,
                label=incoming.label or existing.label,
                workspace=incoming.workspace or existing.workspace,
                session=incoming.session or existing.session,
                source=incoming.source or existing.source,
                last_seen=wall,
            )
        self._actors[record.id] = record
        self._actor_activity[record.id] = now
        return record

    def _find_lease(self, owner: str, instrument: str, resource: str,
                    mode: str) -> Lease | None:
        for lease in self._leases.values():
            if (lease.owner == owner and lease.instrument == instrument
                    and lease.resource == resource and lease.mode == mode):
                return lease
        return None

    def _expire_locked(self, now: float) -> list[str]:
        """清理过期租约/工作集，并回收彻底空闲的 actor 记录。调用方必须持锁。"""
        expired = sorted(lease_id for lease_id, lease in self._leases.items()
                         if lease.is_expired(now))
        for lease_id in expired:
            del self._leases[lease_id]
        for key, presence in list(self._presences.items()):
            if now >= (presence.deadline or presence.expires_at):
                del self._presences[key]
        self._drop_idle_actors(now)
        return expired

    def _drop_idle_actors(self, now: float) -> None:
        """没有任何租约/工作集、且 `last_seen` 已陈旧的 actor 记录一并回收。"""
        busy = {lease.owner for lease in self._leases.values()}
        busy |= {presence.actor_id for presence in self._presences.values()}
        for actor_id, record in list(self._actors.items()):
            if actor_id in busy:
                continue
            if now - self._actor_activity.get(actor_id, record.last_seen) >= ACTOR_TTL_S:
                del self._actors[actor_id]
                self._actor_activity.pop(actor_id, None)


# ── 入参校验 ────────────────────────────────────────────────────────────
def _round_ts(value: Any) -> float:
    return round(float(value), 3)


def _new_lease_id() -> str:
    return f"lease-{uuid.uuid4().hex[:12]}"


def _valid_channel_name(name: str) -> bool:
    return bool(name) and all(char.isalnum() or char in "_.-" for char in name)


def _actor_id(value: Any) -> str:
    # Mapping 也必须按 id 取，不能 str(dict)：HTTP 的 actor 常是
    # {id, label, workspace, session}，否则 release/conflicts 会查到一个
    # "字典字符串"的假 owner。
    text = Actor.coerce(value).id
    if not text:
        raise ValidationError("actor 不能为空（可以是 Actor 或 id 字符串）")
    return text


def _instrument_id(value: Any) -> str:
    text = str(value or "").strip()
    if not text:
        raise ValidationError("instrument 不能为空",
                              details={"instrument": str(value)})
    return text


def _positive_ttl(value: Any) -> float:
    try:
        ttl = float(value)
    except (TypeError, ValueError):
        raise ValidationError(f"ttl_s 必须是正数，收到 {value!r}") from None
    if not math.isfinite(ttl) or not 0 < ttl <= MAX_TTL_S:
        raise ValidationError(
            f"ttl_s 必须是有限值且 0 < ttl_s <= {MAX_TTL_S:g}，收到 {value!r}")
    return ttl


def _normalize_mode(value: Any) -> str:
    text = str(value or MODE_EXCLUSIVE).strip().lower()
    if text not in LEASE_MODES:
        raise ValidationError(
            f"未知租约模式 {value!r}；可用：{', '.join(LEASE_MODES)}",
            details={"mode": str(value)})
    return text


def _json_safe_metadata(value: Any) -> dict[str, Any]:
    """`metadata` 在入口就断言可 JSON 序列化——否则污染的是**下游**的每次序列化。"""
    if value is None:
        return {}
    if not isinstance(value, Mapping):
        raise ValidationError(f"metadata 必须是对象，收到 {type(value).__name__}")
    payload = {str(key): item for key, item in value.items()}
    try:
        json.dumps(payload)
    except (TypeError, ValueError):
        raise ValidationError(
            "metadata 必须可 JSON 序列化（值用 str/number/bool/null/容器）",
            details={"keys": sorted(payload)}) from None
    return payload
