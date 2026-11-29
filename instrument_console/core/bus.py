"""命令总线——**所有仪器操作的唯一入口**（agent 与人类都走这里）。

这就是"agent-native"的核心：一次操作**不是**"发一条 SCPI 然后返回字符串"，而是

    校验 → (可选)调用前读 → 执行 → (可选)调用后读 → 写状态 → 产出变更事件 → 返回

于是"调用的本身会让中控变化"是**结构性保证**，不依赖调用方记得去同步 UI。

## 为什么必须只有一条路径

旧架构里 agent 走 MCP 工具、人类没有任何通道；即便将来加面板，只要面板自己发
SCPI，就会出现"UI 显示的状态 ≠ 设备真实状态"。把执行收敛到总线后：

* 设备串行化只有一处（`_LOCK_BY_INSTRUMENT`）——同时修掉"两个进程并发访问同一台
  仪器会静默串台"的老问题（`docs/visa_concurrency_20260917.md`）；
* 上下文策略（`context.before/after`）是**规范数据**，不是每个工具自己记得；
* 变更来源（`human` / `agent` / `poll` / `system`）被显式记录，agent 才能知道
  "刚才有人动过"。

## 失败也要产出事件

写操作失败时设备状态**可能已经变了**（超时不代表没执行）。所以 `execute()` 无论
成功失败都记事件，并把失败前的状态一起带回——调用方据此判断要不要重读
（`instrument_runtime/batch.py` 的"部分结果全返回"是同一个理由）。
"""
from __future__ import annotations

import threading
import time
from dataclasses import dataclass, field
from typing import Any, Iterable, Mapping

from .driver import BaseDriver, DriverContext, driver_for
from .errors import (
    Busy,
    ConfirmRequired,
    ConsoleError,
    NotReachable,
    UnknownInstrument,
    UnknownOperation,
    ValidationError,
    to_payload,
)
from .model import ClassSpec, Field, InstrumentSpec, resolve_template
from .sharing import MODE_EXCLUSIVE, SharingRegistry
from .snapshot import (
    SOURCE_AGENT,
    SOURCE_SYSTEM,
    ChangeEvent,
    StateStore,
    flatten,
)
from .spec import (
    OpCatalog,
    effective_actions,
    effective_context,
    effective_fields,
    effective_poll,
    qualify_op_id,
)

__all__ = [
    "OperationResult",
    "InstrumentRuntime",
    "CommandBus",
]

_READ_ONLY = "read_only"

_JSON_TYPES: dict[str, tuple[type, ...]] = {
    "string": (str,),
    "integer": (int,),
    "number": (int, float),
    "boolean": (bool,),
    "array": (list,),
    "object": (dict,),
}


def _validate_args(op_id: str, schema: Mapping[str, Any],
                   args: Mapping[str, Any]) -> dict[str, Any]:
    """按 ops.json 的 JSON Schema 做**最小必要**校验。

    只查三件事（其它交给驱动与设备）：
      1. 未知参数（拼错的参数名会被静默忽略，那是最难查的一类）；
      2. 必填缺失；
      3. `enum` 与基础类型（错值会触发真实仪器动作，必须拦）。

    `confirm` 参数**不在这里**判（它是授权语义，见 `execute`），但仍要求类型正确。
    """
    schema = schema or {}
    props: Mapping[str, Any] = schema.get("properties") or {}
    required: Iterable[str] = schema.get("required") or ()
    unknown = sorted(set(args) - set(props))
    if unknown:
        raise ValidationError(
            f"{op_id} 不认识参数 {unknown}；可用参数：{sorted(props)}",
            details={"op": op_id, "unknown": unknown, "allowed": sorted(props)},
        )
    missing = [name for name in required if name not in args]
    if missing:
        raise ValidationError(
            f"{op_id} 缺少必填参数 {missing}",
            details={"op": op_id, "missing": missing},
        )
    clean: dict[str, Any] = {}
    for name, value in args.items():
        spec = props.get(name) or {}
        expected = spec.get("type")
        enum = spec.get("enum")
        if enum is not None and value not in enum:
            raise ValidationError(
                f"{op_id}.{name} 取值 {value!r} 非法；可选：{list(enum)}",
                details={"op": op_id, "param": name, "enum": list(enum)},
            )
        if expected in _JSON_TYPES and value is not None:
            # JSON schema 的 integer 不接受 bool（Python 的 bool 是 int 子类）
            if expected == "integer" and isinstance(value, bool):
                raise ValidationError(f"{op_id}.{name} 需要整数，得到布尔值",
                                     details={"op": op_id, "param": name})
            if expected == "boolean" and not isinstance(value, bool):
                raise ValidationError(f"{op_id}.{name} 需要布尔值，得到 {type(value).__name__}",
                                     details={"op": op_id, "param": name})
            if expected in ("integer",) and not isinstance(value, int):
                raise ValidationError(f"{op_id}.{name} 需要整数，得到 {value!r}",
                                     details={"op": op_id, "param": name})
            if expected == "number" and not isinstance(value, (int, float)):
                raise ValidationError(f"{op_id}.{name} 需要数值，得到 {value!r}",
                                     details={"op": op_id, "param": name})
            if expected == "string" and not isinstance(value, str):
                raise ValidationError(f"{op_id}.{name} 需要字符串，得到 {value!r}",
                                     details={"op": op_id, "param": name})
            if expected in ("array", "object") and not isinstance(value, _JSON_TYPES[expected]):
                raise ValidationError(
                    f"{op_id}.{name} 需要 {expected}，得到 {type(value).__name__}",
                    details={"op": op_id, "param": name})
        clean[name] = value
    return clean


@dataclass
class OperationResult:
    """一次操作的完整结果（**成功与失败同构**，调用方不需要两套判断）。"""

    ok: bool
    instrument: str
    op: str
    result: Any = None
    state_before: dict[str, Any] | None = None
    state_after: dict[str, Any] | None = None
    changes: list[dict[str, Any]] = field(default_factory=list)
    warnings: list[str] = field(default_factory=list)
    error_type: str | None = None
    error: str | None = None
    hint: str | None = None
    details: dict[str, Any] = field(default_factory=dict)
    latency_ms: float = 0.0
    seq: int = 0
    resource: str | None = None
    source: str = SOURCE_AGENT
    #: 本次调用的协调身份与实际影响资源；lease id 同时是 fencing token。
    sharing: dict[str, Any] = field(default_factory=dict)

    def to_dict(self) -> dict[str, Any]:
        payload: dict[str, Any] = {
            "ok": self.ok,
            "instrument": self.instrument,
            "op": self.op,
            "source": self.source,
            "latency_ms": self.latency_ms,
            "seq": self.seq,
        }
        if self.ok:
            payload["result"] = self.result
        else:
            payload["error_type"] = self.error_type or "internal"
            payload["error"] = self.error or ""
        if self.hint:
            payload["hint"] = self.hint
        if self.details:
            payload["details"] = self.details
        if self.state_before is not None:
            payload["state_before"] = self.state_before
        if self.state_after is not None:
            payload["state_after"] = self.state_after
        if self.changes:
            payload["changes"] = self.changes
        if self.warnings:
            payload["warnings"] = list(self.warnings)
        if self.resource:
            payload["resource"] = self.resource
        if self.sharing:
            payload["sharing"] = dict(self.sharing)
        return payload


class InstrumentRuntime:
    """一台仪器的运行期视图：规范 + 驱动 + 锁 + 字段表。"""

    def __init__(self, inst: InstrumentSpec, klass: ClassSpec, catalog: OpCatalog,
                 *, resource: str | None = None):
        self.spec = inst
        self.klass = klass
        self.catalog = catalog
        self.fields = effective_fields(inst, klass)
        self.field_map = {f.key: f for f in self.fields}
        self.actions = effective_actions(inst, klass)
        self.poll = effective_poll(inst, klass)
        self.context = effective_context(inst, klass)
        self.resource = resource or inst.resource
        self._driver_cls = driver_for(inst.driver)
        self.lock = threading.RLock()
        self._driver: BaseDriver | None = None
        self._consecutive_errors = 0

    # ------------------------------------------------------------- 驱动
    def driver(self) -> BaseDriver:
        """惰性构造驱动（每次调用都新建：设备库是 connect/close 型的无状态用法）。

        为什么**不**复用驱动实例：设备库的 `close()` 会关 VISA 会话，复用就要管理
        重连；而"每次新建 + 关闭"与既有 68 个工具的行为完全一致（这是可回归的
        前提）。真正的连接复用属于将来的独立课题。
        """
        wanted: dict[str, Any] = {}
        for field in self.fields:
            if field.write is None:
                continue
            op_id = qualify_op_id(field.write.op, self.spec.id)
            info = self.catalog.get(op_id)
            if info is not None:
                wanted[info.id] = info
        return self._driver_cls(DriverContext(
            instrument=self.spec.id,
            resource=self.resource,
            ops=wanted,
        ))

    def with_driver(self, fn):
        """在仪器锁内跑一次驱动调用（不同仪器可并发，同一台串行）。"""
        if not self.lock.acquire(timeout=0):
            raise Busy(
                f"{self.spec.id} 正被另一操作占用（同一台仪器绝不能并发访问）",
                hint="等它结束后重试；不要对同一台仪器并行发命令。",
                details={"instrument": self.spec.id},
            )
        driver = None
        try:
            driver = self.driver()
            result = fn(driver)
            # 驱动内部可能自愈出**新的**地址（旧缓存过期 → 重新发现），
            # 把实际用的地址回填给运行期，返回体与 UI 才能显示真实地址。
            used = getattr(driver, "resource_used", None)
            if used:
                self.resource = used
            return result
        finally:
            self.lock.release()

    # ------------------------------------------------------------- 状态读取
    def read_state(self) -> dict[str, Any]:
        return self.with_driver(lambda d: d.read_state())

    def health(self) -> dict[str, Any]:
        try:
            return self.with_driver(lambda d: d.health())
        except ConsoleError as exc:
            return {"reachable": False, "error": exc.message,
                    "error_type": exc.error_type}

    def extract(self, snapshot: Mapping[str, Any],
                keys: Iterable[str] | None = None) -> dict[str, Any]:
        """按字段规范从驱动快照里抽值（规范里的 `read.path` 就是这段契约）。"""
        wanted = list(self.field_map) if keys is None else list(keys)
        out: dict[str, Any] = {}
        for key in wanted:
            field = self.field_map.get(key)
            if field is None or field.read is None:
                continue
            try:
                out[key] = field.read.extract(snapshot)
            except Exception as exc:              # 规范写错要在值上体现，不静默
                out[key] = f"<spec error: {exc}>"
        return out

    def nested(self, flat: Mapping[str, Any]) -> dict[str, Any]:
        """把扁平字段表还原成嵌套结构（UI 与上下文都按组消费）。"""
        out: dict[str, Any] = {}
        for key, value in flat.items():
            cursor = out
            parts = key.split(".")
            for part in parts[:-1]:
                cursor = cursor.setdefault(part, {})
                if not isinstance(cursor, dict):     # 键冲突（a 与 a.b 同时存在）
                    break
            else:
                cursor[parts[-1]] = value
        return out

    def describe(self) -> dict[str, Any]:
        """给 UI 的完整描述（规范 + 当前值 + 可用操作）。"""
        return {
            "id": self.spec.id,
            "label": self.spec.label,
            "short": self.spec.short or self.spec.label,
            "class": self.klass.id,
            "class_label": self.klass.label,
            "note": self.spec.note,
            "order": self.spec.order,
            "resource": self.resource,
            "enabled": self.spec.enabled,
            "groups": [
                {
                    "id": g.id,
                    "label": g.label,
                    "order": g.order,
                    "description": g.description,
                    "kind": g.kind,
                    "title": g.title or g.label,
                    "subtitle": g.subtitle,
                    "switch": g.switch,
                    "accent": g.accent,
                    "rows": [{"label": r.label, "emphasis": r.emphasis,
                              "fields": list(r.fields)} for r in g.rows],
                    "when": {k: list(v) for k, v in g.when.items()},
                }
                for g in sorted(self.klass.groups, key=lambda g: (g.order, g.id))
            ],
            "fields": [
                {
                    "key": f.key,
                    "label": self.spec.label_for(f.key, f.label),
                    "widget": f.widget,
                    "group": f.group,
                    "unit": f.unit,
                    "min": f.min,
                    "max": f.max,
                    "step": f.step,
                    "options": list(f.options),
                    "dangerous": f.dangerous,
                    "help": f.help,
                    "writable": f.writable,
                    "short": f.context_name(),
                    "decimals": f.decimals,
                    "align": f.align,
                    "span": f.span,
                    "format": f.format,
                    "when": {k: list(v) for k, v in f.when.items()},
                }
                for f in self.fields
            ],
            "actions": [
                {"id": a.id, "label": a.label, "op": a.op, "confirm": a.confirm,
                 "dangerous": a.dangerous, "help": a.help}
                for a in self.actions
            ],
            "poll": {
                "enabled": self.poll.enabled,
                "interval_ms": self.poll.interval_ms,
                "priority": self.poll.priority,
                "fields": list(self.poll.fields),
                "max_consecutive_errors": self.poll.max_consecutive_errors,
                "idle_stop_ms": self.poll.idle_stop_ms,
            },
            "context": {
                "before": list(self.context.before),
                "after": list(self.context.after),
                "inject_human_changes": self.context.inject_human_changes,
                "max_changes": self.context.max_changes,
            },
            "sharing": {
                "strategy": self.klass.sharing.strategy,
                "channel_arg": self.klass.sharing.channel_arg,
                "global_ops": list(self.klass.sharing.global_ops),
                "note": self.klass.sharing.note,
                "dependency_field": self.klass.sharing.dependency_field,
                "dependency_values": {
                    key: list(values) for key, values in
                    self.klass.sharing.dependency_values.items()},
                "couplings": [
                    {"when": {k: list(v) for k, v in rule.when.items()},
                     "channels": [list(group) for group in rule.channels],
                     "note": rule.note}
                    for rule in self.klass.sharing.couplings
                ],
            },
        }


class CommandBus:
    """总线：把 (仪器, 操作, 入参) 变成一次**可观测**的执行。"""

    def __init__(self, classes: Mapping[str, ClassSpec],
                 instruments: Mapping[str, InstrumentSpec], catalog: OpCatalog,
                 store: StateStore, *, resources: Mapping[str, str] | None = None,
                 clock=time.monotonic,
                 sharing: SharingRegistry | None = None):
        self.catalog = catalog
        self.store = store
        self.sharing = sharing or SharingRegistry()
        self._clock = clock
        self._runtimes: dict[str, InstrumentRuntime] = {}
        for inst_id, inst in instruments.items():
            if not inst.enabled:
                continue
            klass = classes[inst.klass]
            resource = (resources or {}).get(inst_id) or inst.resource
            self._runtimes[inst_id] = InstrumentRuntime(
                inst, klass, catalog, resource=resource)

    # ------------------------------------------------------------- 查询
    def __contains__(self, instrument_id: object) -> bool:
        return instrument_id in self._runtimes

    def runtime(self, instrument_id: str) -> InstrumentRuntime:
        try:
            return self._runtimes[instrument_id]
        except KeyError:
            raise UnknownInstrument(
                f"未启用的仪器 {instrument_id!r}；可用：{sorted(self._runtimes)}",
                hint="检查 spec/instruments 里该实例是否 enabled，或 id 是否拼错。",
                details={"available": sorted(self._runtimes)},
            ) from None

    def instruments(self) -> list[InstrumentRuntime]:
        return sorted(self._runtimes.values(),
                      key=lambda r: (r.spec.order, r.spec.id))

    def set_resource(self, instrument_id: str, resource: str | None) -> None:
        """运行期替换资源串（地址解析/故障转移后调用）。"""
        self.runtime(instrument_id).resource = resource

    # ------------------------------------------------------------- 执行
    def execute(self, instrument_id: str, op_id: str,
                args: Mapping[str, Any] | None = None, *,
                source: str = SOURCE_AGENT,
                actor: Any = None, purpose: str = "",
                ttl_s: float | None = None) -> OperationResult:
        """执行一次操作（**唯一入口**，见模块顶部）。

        `source` 只由**传输层**决定：MCP 工具传 `agent`，面板 HTTP 传 `human`，
        轮询传 `poll`。`actor` 是宿主会话身份；缺省时明确标成 unattributed，绝不
        把共享 MCP 进程的 PID 冒充成某个 agent。

        写操作在 pre-read 后按类规范计算**实际影响资源**，自动申请 exclusive 租约；
        在设备 I/O 锁内再用 lease id（fencing token）二次校验。租约过期/被接管后，
        旧调用绝不静默重申请并继续写。agent 租约跨调用保留；人类面板操作使用一次
        操作期的短租约，结束后释放，但**不自动复位或关输出**。
        """
        args = dict(args or {})
        started = self._clock()
        result = OperationResult(ok=False, instrument=instrument_id, op=op_id,
                                 source=source)
        runtime: InstrumentRuntime | None = None
        caller: dict[str, Any] | None = None
        leases: list[Any] = []
        resources: tuple[str, ...] = ()
        try:
            runtime = self.runtime(instrument_id)
            result.resource = runtime.resource
            op_info = self.catalog.require(op_id)
            if op_info.instrument != instrument_id:
                raise UnknownOperation(
                    f"操作 {op_id!r} 属于仪器 {op_info.instrument!r}，"
                    f"不能在 {instrument_id!r} 上执行",
                    hint="操作 id 的第一段必须是仪器 id（`<instrument>.<op>`）。",
                    details={"op": op_id, "instrument": instrument_id,
                             "owner": op_info.instrument},
                )
            clean = _validate_args(op_id, op_info.schema, args)
            if op_info.confirm and not clean.get("confirm"):
                raise ConfirmRequired(
                    f"{op_id} 需要 confirm=true",
                    hint="确认授权来源：① 用户本轮明确要求；② 用户声明独占使用。",
                    details={"op": op_id},
                )
            caller = _coerce_actor(actor, source)
            result.sharing = {"actor": caller, "resources": []}
            self._touch(runtime, caller, source)

            before = self._read_if_needed(runtime, runtime.context.before, op_info,
                                          source, phase="pre")
            result.state_before = before

            if op_info.risk != _READ_ONLY:
                values = before if before is not None else self.store.flat_values(instrument_id)
                resources = runtime.klass.sharing.resources_for(
                    op_info.local, clean, risk=op_info.risk, values=values)
                result.sharing["resources"] = list(resources)
                known_lease_ids = {item["id"] for item in
                                   self.sharing.describe().get("leases", [])}
                leases = self.sharing.acquire_many(
                    caller, instrument_id, resources, mode=MODE_EXCLUSIVE,
                    purpose=purpose or op_info.label,
                    ttl_s=ttl_s or (10.0 if source == "human" else 300.0),
                    metadata={"op": op_id, "source": source,
                              "workspace": caller.get("workspace", "")},
                )
                lease_ids = [lease.id for lease in leases]
                result.sharing.update({
                    "lease_ids": lease_ids,
                    "expires_at": min(lease.expires_at for lease in leases),
                    "purpose": purpose or op_info.label,
                })
                self._emit_new_leases(runtime, caller, source, leases,
                                      known_lease_ids)
                result.warnings.extend(self._coupling_warnings(runtime, caller))

            def apply_with_fencing(driver):
                if leases:
                    # 与真实写 I/O 同一把仪器锁：等待/预读之后租约可能已失效，
                    # 必须在 apply 前再验，且不得在这里自动重申请。
                    self.sharing.validate(
                        caller, [lease.id for lease in leases],
                        instrument=instrument_id, resources=resources)
                return driver.apply(op_id, clean)

            raw = runtime.with_driver(apply_with_fencing)
            after = self._read_if_needed(runtime, runtime.context.after, op_info,
                                         source, phase="post")
            result.state_after = after

            changes: list[dict[str, Any]] = []
            if before is not None and after is not None:
                changes = _diff(before, after)
            result.changes = changes
            result.result = raw
            result.ok = True
            event = self.store.update(
                instrument_id,
                after if op_info.risk != _READ_ONLY and after is not None else None,
                source=source, op=op_id, ok=True, args=_safe_args(clean),
                health={"reachable": True},
                actor=caller["id"], resources=resources,
                lease_ids=[lease.id for lease in leases],
            )
            result.seq = event.seq
            runtime._consecutive_errors = 0
        except ConsoleError as exc:
            result.ok = False
            result.error_type = exc.error_type
            result.error = exc.message
            result.hint = exc.hint or None
            result.details = exc.details
            event = self._record_failure(instrument_id, op_id, source, exc, args,
                                         actor=(caller or {}).get("id", ""),
                                         resources=resources, leases=leases)
            result.seq = event.seq
            if runtime is not None:
                runtime._consecutive_errors += 1
        except Exception as exc:                        # noqa: BLE001
            payload = to_payload(exc)
            result.ok = False
            result.error_type = payload["error_type"]
            result.error = payload["error"]
            event = self._record_failure(instrument_id, op_id, source, exc, args,
                                         actor=(caller or {}).get("id", ""),
                                         resources=resources, leases=leases)
            result.seq = event.seq
        finally:
            result.latency_ms = round((self._clock() - started) * 1000, 1)
            if source == "human":
                # 面板的一次明确操作不形成长期 agent 占用。只释放本次拿到的 id；
                # 若它已过期/被接管，释放失败也不能碰继任者。
                for lease in leases:
                    try:
                        self.sharing.release(caller, lease.id)
                    except Exception:               # noqa: BLE001
                        pass
        return result

    # ------------------------------------------------------------- 字段写入
    def write_field(self, instrument_id: str, field_key: str, value: Any, *,
                    source: str = SOURCE_AGENT, actor: Any = None,
                    purpose: str = "", ttl_s: float | None = None) -> OperationResult:
        """按字段规范写一个面板控件（UI 的通用写路径）。"""
        runtime = self.runtime(instrument_id)
        field = _require_field(runtime, field_key)
        if field.write is None:
            raise ValidationError(
                f"字段 {field_key!r} 只读（规范里没有 write）",
                details={"instrument": instrument_id, "field": field_key},
            )
        prev_state = _field_state(runtime)
        prev = prev_state.get(field_key)
        op_id = qualify_op_id(field.write.op, instrument_id)
        args = resolve_template(dict(field.write.args), value=value, prev=prev,
                                state=prev_state)
        if field.write.confirm:
            args.setdefault("confirm", True)
        return self.execute(instrument_id, op_id, args, source=source,
                            actor=actor, purpose=purpose or f"设置 {field.label}",
                            ttl_s=ttl_s)

    def run_action(self, instrument_id: str, action_id: str, *,
                   source: str = SOURCE_AGENT,
                   extra_args: Mapping[str, Any] | None = None,
                   actor: Any = None, purpose: str = "",
                   ttl_s: float | None = None) -> OperationResult:
        """按按钮规范触发一次操作（面板上的 action 控件）。"""
        runtime = self.runtime(instrument_id)
        for action in runtime.actions:
            if action.id == action_id:
                args = dict(action.args)
                args.update(extra_args or {})
                if action.confirm:
                    args.setdefault("confirm", True)
                return self.execute(instrument_id,
                                    qualify_op_id(action.op, instrument_id),
                                    args, source=source, actor=actor,
                                    purpose=purpose or action.label, ttl_s=ttl_s)
        raise ValidationError(
            f"{instrument_id} 没有按钮 {action_id!r}",
            details={"available": [a.id for a in runtime.actions]},
        )

    # ------------------------------------------------------------- 健康
    def refresh(self, instrument_id: str, *, source: str = SOURCE_SYSTEM,
                fields: Iterable[str] | None = None,
                actor: Any = None) -> dict[str, Any]:
        """主动读一次状态并写入中控（轮询与"刷新"按钮共用）。"""
        runtime = self.runtime(instrument_id)
        if actor is not None and source in (SOURCE_AGENT, "human"):
            self._touch(runtime, _coerce_actor(actor, source), source)
        started = self._clock()
        try:
            snapshot = runtime.read_state()
        except ConsoleError as exc:
            runtime._consecutive_errors += 1
            self.store.update(instrument_id, None, source=source, op="read.state",
                              ok=False, error=exc.message,
                              health={"reachable": False, "error": exc.message})
            raise
        except Exception as exc:                        # noqa: BLE001
            runtime._consecutive_errors += 1
            message = f"{type(exc).__name__}: {exc}"
            self.store.update(instrument_id, None, source=source, op="read.state",
                              ok=False, error=message,
                              health={"reachable": False, "error": message})
            raise NotReachable(
                f"{instrument_id} 读取失败：{message}",
                hint="先跑 instr_devices 看地址是否还有效；地址会随 DHCP 变化。",
                details={"instrument": instrument_id},
            ) from exc

        flat = runtime.extract(snapshot, fields)
        latency = round((self._clock() - started) * 1000, 1)
        self.store.update(
            instrument_id, runtime.nested(flat), source=source, op="read.state",
            health={"reachable": True, "latency_ms": latency,
                    "idn": snapshot.get("idn") if isinstance(snapshot, Mapping) else None},
        )
        runtime._consecutive_errors = 0
        return flat

    def health(self, instrument_id: str, *, source: str = SOURCE_SYSTEM) -> dict[str, Any]:
        runtime = self.runtime(instrument_id)
        info = runtime.health()
        self.store.update(
            instrument_id, None, source=source, op="health",
            ok=bool(info.get("reachable")),
            error=None if info.get("reachable") else str(info.get("error") or ""),
            health=info,
        )
        return info

    # ------------------------------------------------------------- 内部
    def _touch(self, runtime: InstrumentRuntime, actor: Mapping[str, Any],
               source: str) -> None:
        """真实调用才把仪器加入工作集；健康/目录查询不 touch。"""
        was_active = runtime.spec.id in self.sharing.active_instruments()
        self.sharing.touch(actor, runtime.spec.id)
        if not was_active:
            self.store.update(runtime.spec.id, None, source=source,
                              op="workspace.use", args={"actor": actor["id"]},
                              actor=actor["id"])

    def _emit_new_leases(self, runtime: InstrumentRuntime, actor: Mapping[str, Any],
                         source: str, leases: Iterable[Any],
                         known_ids: set[str]) -> None:
        for lease in leases:
            if lease.id in known_ids:
                continue
            self.store.update(
                runtime.spec.id, None, source=source, op="lease.acquire",
                args={"resource": lease.resource, "purpose": lease.purpose,
                      "lease_id": lease.id, "ttl_s": lease.ttl_s},
                actor=actor["id"], resources=(lease.resource,), lease_ids=(lease.id,))

    def _coupling_warnings(self, runtime: InstrumentRuntime,
                           actor: Mapping[str, Any]) -> list[str]:
        """示波器等"通道可分配、测量条件仍共享"的显式提示。"""
        policy = runtime.klass.sharing
        if policy.strategy != "coupled_channels":
            return []
        others = [item for item in self.sharing.describe().get("leases", [])
                  if item.get("instrument") == runtime.spec.id
                  and item.get("owner") != actor["id"]]
        if not others:
            return []
        occupied = ", ".join(sorted({item["resource"] for item in others}))
        return [f"{policy.note or '本仪器存在整机共享的测量条件'} 当前其它占用：{occupied}。"]

    def _read_if_needed(self, runtime: InstrumentRuntime, keys: Iterable[str],
                        op_info, source: str, *, phase: str
                        ) -> dict[str, Any] | None:
        """按规范在操作前后读状态；读失败**不阻断**操作（只告警）。"""
        keys = tuple(keys)
        if not keys:
            return None
        try:
            snapshot = runtime.read_state()
        except Exception as exc:                        # noqa: BLE001
            self.store.update(
                runtime.spec.id, None, source=source,
                op=f"{op_info.id}:{phase}", ok=False,
                error=f"预读失败：{type(exc).__name__}: {exc}",
                health={"reachable": False},
            )
            return None
        flat = runtime.extract(snapshot, keys)
        self.store.update(
            runtime.spec.id, runtime.nested(flat), source=source,
            op=f"{op_info.id}:{phase}",
            health={"reachable": True},
        )
        return flat

    def _record_failure(self, instrument_id: str, op_id: str, source: str,
                        exc: BaseException, args: Mapping[str, Any], *,
                        actor: str = "", resources: Iterable[str] = (),
                        leases: Iterable[Any] = ()) -> ChangeEvent:
        payload = to_payload(exc)
        try:
            return self.store.update(
                instrument_id, None, source=source, op=op_id, ok=False,
                error=payload.get("error"), args=_safe_args(args),
                actor=actor, resources=tuple(resources),
                lease_ids=tuple(lease.id for lease in leases),
                health={"reachable": payload.get("error_type") != "not_reachable"}
                if payload.get("error_type") == "not_reachable" else None,
            )
        except Exception:                               # noqa: BLE001
            return ChangeEvent(seq=0, instrument=instrument_id, source=source,
                               ts=time.time())


def _require_field(runtime: InstrumentRuntime, field_key: str) -> Field:
    field = runtime.field_map.get(field_key)
    if field is None:
        raise ValidationError(
            f"{runtime.spec.id} 没有字段 {field_key!r}",
            details={"available": sorted(runtime.field_map)},
        )
    return field


def _field_state(runtime: InstrumentRuntime) -> dict[str, Any]:
    """一次读回**全部可读字段**（写字段时的模板上下文）。

    只读一次：`{{output_mode}}` 这类跨字段引用需要同一时刻的一致快照，
    逐字段各读一次既慢又可能跨时刻不一致。
    """
    try:
        return runtime.extract(runtime.read_state())
    except Exception:                                   # noqa: BLE001
        return {}


def _diff(before: Mapping[str, Any], after: Mapping[str, Any]) -> list[dict[str, Any]]:
    from .snapshot import diff_values
    return diff_values(flatten(before), flatten(after))


def _coerce_actor(actor: Any, source: str) -> dict[str, Any]:
    """传输层身份 → 协调身份（不是认证凭证；本地服务不宣称抗恶意进程）。"""
    if isinstance(actor, Mapping):
        out = {key: str(actor.get(key) or "")
               for key in ("id", "label", "workspace", "session")}
    else:
        out = {"id": str(actor or ""), "label": "", "workspace": "", "session": ""}
    if not out["id"]:
        out["id"] = "human:panel" if source == "human" else "agent:unattributed"
    out["source"] = source
    out["attributed"] = not out["id"].endswith(":unattributed")
    return out


def _safe_args(args: Mapping[str, Any]) -> dict[str, Any]:
    """落审计用的入参：去掉超长值（波形数组会撑爆事件日志）。"""
    out: dict[str, Any] = {}
    for key, value in (args or {}).items():
        if isinstance(value, (list, tuple)) and len(value) > 32:
            out[key] = f"<{type(value).__name__}[{len(value)}]>"
        elif isinstance(value, str) and len(value) > 200:
            out[key] = value[:200] + "…"
        else:
            out[key] = value
    return out

