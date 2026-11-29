"""规范加载与校验：`spec/classes/*.json` + `spec/instruments/*.json` + `spec/ops.json`。

三条纪律（都是为了让"接入一台仪器"变成纯数据工作）：

1. **加载期全量校验**：字段的 `group` / `read` 路径 / `write.op` 引用 / `options`
   枚举、实例引用的类、实例的 `hide` 是否真存在——一律在启动时报错。宁可服务
   起不来，也不要让面板上出现一个点了没反应的按钮。
2. **实例只能覆盖、不能新增语义**：`extra_fields` 是唯一的加法口，其余都是覆盖。
   这样"类"始终是面板语义的真相，实例只描述"这台机器上叫什么、开不开轮询"。
3. **操作 id 必须存在于 `ops.json`**（由 MCP registry 生成）。这样"面板能点的操作"
   与"agent 能调的工具"是同一张表，配平由 `verify_console_spec.py` 断言。
"""
from __future__ import annotations

import json
from dataclasses import dataclass, replace
from pathlib import Path
from typing import Any, Callable, Iterable, Mapping

from .errors import SpecError, UnknownOperation
from .model import (
    CONTEXT_MODES,
    Action,
    ClassSpec,
    ContextPolicy,
    CouplingRule,
    Field,
    Group,
    InstrumentSpec,
    Pick,
    PollPolicy,
    Row,
    SharingPolicy,
    Write,
    resolve_op_id,
    resolve_template,
)
from .ops import OpCatalog, OpInfo, build_catalog

__all__ = [
    "SPEC_ROOT",
    "CLASS_DIR",
    "INSTANCE_DIR",
    "OpInfo",
    "OpCatalog",
    "load_class",
    "load_instrument",
    "load_all",
    "effective_fields",
    "effective_actions",
    "effective_poll",
    "effective_context",
]

SPEC_ROOT = Path(__file__).resolve().parent.parent / "spec"
CLASS_DIR = SPEC_ROOT / "classes"
INSTANCE_DIR = SPEC_ROOT / "instruments"

#: 实例只能改**展示与输入域**，不能借覆盖悄悄换掉驱动的读写语义。
FIELD_OVERRIDE_KEYS = frozenset({
    "label", "short", "unit", "min", "max", "step", "options",
    "decimals", "align", "span", "format", "when", "help",
})


# ------------------------------------------------------------------------ helpers
def _as_dict(value: Any, where: str) -> Mapping[str, Any]:
    if not isinstance(value, Mapping):
        raise SpecError(f"{where} 必须是对象，实际是 {type(value).__name__}")
    return value


def _as_list(value: Any, where: str) -> list[Any]:
    if value is None:
        return []
    if not isinstance(value, list):
        raise SpecError(f"{where} 必须是数组，实际是 {type(value).__name__}")
    return value


def _opt_float(value: Any) -> float | None:
    if value is None:
        return None
    try:
        return float(value)
    except (TypeError, ValueError) as exc:
        raise SpecError(f"期望数值，得到 {value!r}") from exc


def _pick_from(value: Any, where: str) -> Pick | None:
    if value is None:
        return None
    if isinstance(value, str):
        return Pick(path=value)
    raw = _as_dict(value, where)
    return Pick(
        path=str(raw.get("path") or ""),
        cast=raw.get("cast"),
        scale=float(raw.get("scale", 1.0)),
        offset=float(raw.get("offset", 0.0)),
    )


def _write_from(value: Any, where: str) -> Write | None:
    if value is None:
        return None
    raw = _as_dict(value, where)
    return Write(
        op=str(raw.get("op") or ""),
        args=dict(_as_dict(raw.get("args") or {}, f"{where}.args")),
        confirm=bool(raw.get("confirm")),
    )


def _when_from(value: Any, where: str) -> dict[str, tuple[Any, ...]]:
    """解析可见性条件：``{"output_mode": ["SERI", "PARA"]}``。

    值允许写标量（等价于只命中一个值）——手写规范时少敲两层括号。
    """
    if value is None:
        return {}
    data = _as_dict(value, where)
    out: dict[str, tuple[Any, ...]] = {}
    for key, allowed in data.items():
        if isinstance(allowed, (list, tuple, set)):
            out[str(key)] = tuple(allowed)
        else:
            out[str(key)] = (allowed,)
        if not out[str(key)]:
            raise SpecError(f"{where}.{key} 的条件列表不能为空")
    return out


def _field_from(raw: Mapping[str, Any], where: str) -> Field:
    key = str(raw.get("key") or "")
    if not key:
        raise SpecError(f"{where} 缺 key")
    return Field(
        key=key,
        label=str(raw.get("label") or key),
        widget=str(raw.get("widget") or "readonly"),
        group=str(raw.get("group") or "general"),
        read=_pick_from(raw.get("read"), f"{where}.read"),
        write=_write_from(raw.get("write"), f"{where}.write"),
        unit=str(raw.get("unit") or ""),
        min=_opt_float(raw.get("min")),
        max=_opt_float(raw.get("max")),
        step=_opt_float(raw.get("step")),
        options=tuple(_as_dict(o, f"{where}.options[]") for o in _as_list(
            raw.get("options"), f"{where}.options")),
        dangerous=bool(raw.get("dangerous")),
        help=str(raw.get("help") or ""),
        short=str(raw.get("short") or ""),
        decimals=(None if raw.get("decimals") is None else int(raw["decimals"])),
        align=str(raw.get("align") or ""),
        span=str(raw.get("span") or "auto"),
        format=str(raw.get("format") or "auto"),
        when=_when_from(raw.get("when"), f"{where}.when"),
    )


def _row_from(raw: Any, where: str) -> Row:
    # 允许写纯数组（`["a", "b"]`）当无标签的行——常见写法，别逼人写对象
    if isinstance(raw, (list, tuple)):
        return Row(fields=tuple(str(f) for f in raw))
    data = _as_dict(raw, where)
    return Row(
        fields=tuple(str(f) for f in _as_list(data.get("fields"), f"{where}.fields")),
        label=str(data.get("label") or ""),
        emphasis=str(data.get("emphasis") or "normal"),
    )


def _group_from(raw: Mapping[str, Any], where: str) -> Group:
    gid = str(raw.get("id") or "")
    if not gid:
        raise SpecError(f"{where} 缺 id")
    return Group(
        id=gid,
        label=str(raw.get("label") or gid),
        order=int(raw.get("order", 0)),
        description=str(raw.get("description") or ""),
        kind=str(raw.get("kind") or "card"),
        title=str(raw.get("title") or ""),
        subtitle=str(raw.get("subtitle") or ""),
        switch=str(raw.get("switch") or ""),
        accent=str(raw.get("accent") or ""),
        rows=tuple(_row_from(r, f"{where}.rows[]")
                   for r in _as_list(raw.get("rows"), f"{where}.rows")),
        when=_when_from(raw.get("when"), f"{where}.when"),
    )


def _action_from(raw: Mapping[str, Any], where: str) -> Action:
    return Action(
        id=str(raw.get("id") or ""),
        label=str(raw.get("label") or raw.get("id") or ""),
        op=str(raw.get("op") or ""),
        args=dict(_as_dict(raw.get("args") or {}, f"{where}.args")),
        confirm=bool(raw.get("confirm")),
        dangerous=bool(raw.get("dangerous")),
        help=str(raw.get("help") or ""),
    )


def _poll_from(raw: Any, where: str) -> PollPolicy | None:
    if raw is None:
        return None
    data = _as_dict(raw, where)
    return PollPolicy(
        enabled=bool(data.get("enabled", False)),
        interval_ms=int(data.get("interval_ms", 1000)),
        priority=int(data.get("priority", 50)),
        fields=tuple(str(f) for f in _as_list(data.get("fields"), f"{where}.fields")),
        max_consecutive_errors=int(data.get("max_consecutive_errors", 3)),
        idle_stop_ms=int(data.get("idle_stop_ms", 0)),
    )


def _context_from(raw: Any, where: str) -> ContextPolicy | None:
    if raw is None:
        return None
    data = _as_dict(raw, where)
    before = data.get("before", ())
    after = data.get("after", ())
    for name, value in (("before", before), ("after", after)):
        if isinstance(value, str):
            if value not in CONTEXT_MODES:
                raise SpecError(f"{where}.{name} 非法：{value!r}（可选 {CONTEXT_MODES}）")
    return ContextPolicy(
        before=tuple(str(f) for f in _as_list(before, f"{where}.before")),
        after=tuple(str(f) for f in _as_list(after, f"{where}.after")),
        inject_human_changes=bool(data.get("inject_human_changes", True)),
        max_changes=int(data.get("max_changes", 12)),
    )


def _sharing_from(raw: Any, where: str) -> SharingPolicy:
    if raw is None:
        return SharingPolicy()
    data = _as_dict(raw, where)
    rules: list[CouplingRule] = []
    for index, item in enumerate(_as_list(data.get("couplings"), f"{where}.couplings")):
        entry = _as_dict(item, f"{where}.couplings[{index}]")
        groups = tuple(tuple(str(channel) for channel in group)
                       for group in _as_list(entry.get("channels"),
                                             f"{where}.couplings[{index}].channels"))
        rules.append(CouplingRule(
            when=_when_from(entry.get("when"), f"{where}.couplings[{index}].when"),
            channels=groups,
            note=str(entry.get("note") or ""),
        ))
    return SharingPolicy(
        strategy=str(data.get("strategy") or "instrument"),
        channel_arg=str(data.get("channel_arg") or "ch"),
        global_ops=tuple(str(op) for op in _as_list(
            data.get("global_ops"), f"{where}.global_ops")),
        couplings=tuple(rules),
        note=str(data.get("note") or ""),
        dependency_field=str(data.get("dependency_field") or ""),
        dependency_values=_when_from(
            data.get("dependency_values"), f"{where}.dependency_values"),
        dependency_resource=str(data.get("dependency_resource") or "instrument"),
    )


# ------------------------------------------------------------------------- loads
def load_class(path: Path, catalog: OpCatalog | None = None) -> ClassSpec:
    """读一个类规范。`catalog` 给定时顺带校验 `write.op` / `action.op` 引用。

    操作目录必须由**驱动类**推导，而驱动由实例规范指定 → 加载是**两趟**：
    先 parse（本函数 `catalog=None`），建好 catalog 后再用 `validate_references`。
    """
    try:
        raw = json.loads(path.read_text(encoding="utf-8"))
    except FileNotFoundError as exc:
        raise SpecError(f"类规范不存在：{path}") from exc
    except Exception as exc:  # noqa: BLE001
        raise SpecError(f"类规范 {path.name} 不是合法 JSON：{exc}") from exc
    data = _as_dict(raw, str(path))
    where = f"classes/{path.name}"

    groups = tuple(_group_from(_as_dict(g, f"{where}.groups[]"), f"{where}.groups[]")
                   for g in _as_list(data.get("groups"), f"{where}.groups"))
    fields = tuple(_field_from(_as_dict(f, f"{where}.fields[]"), f"{where}.fields[]")
                   for f in _as_list(data.get("fields"), f"{where}.fields"))
    actions = tuple(_action_from(_as_dict(a, f"{where}.actions[]"), f"{where}.actions[]")
                    for a in _as_list(data.get("actions"), f"{where}.actions"))

    spec = ClassSpec(
        id=str(data.get("id") or path.stem),
        label=str(data.get("label") or data.get("id") or path.stem),
        description=str(data.get("description") or ""),
        groups=groups,
        fields=fields,
        actions=actions,
        poll=_poll_from(data.get("poll"), f"{where}.poll") or PollPolicy(),
        context=_context_from(data.get("context"), f"{where}.context") or ContextPolicy(),
        sharing=_sharing_from(data.get("sharing"), f"{where}.sharing"),
        required_ops=tuple(str(o) for o in _as_list(
            data.get("required_ops"), f"{where}.required_ops"))
        or ClassSpec.__dataclass_fields__["required_ops"].default,
    )

    # 轮询字段必须存在
    for key in spec.poll.fields:
        if key not in spec.field_map():
            raise SpecError(f"类 {spec.id!r} 的 poll.fields 引用了不存在的字段 {key!r}")
    for key in spec.context.before + spec.context.after:
        if key not in spec.field_map():
            raise SpecError(f"类 {spec.id!r} 的 context 引用了不存在的字段 {key!r}")
    if catalog is not None:
        validate_references(spec, catalog, where)
    return spec


def validate_references(spec: ClassSpec, catalog: OpCatalog,
                        instances: Iterable[InstrumentSpec] = ()) -> None:
    """校验类规范引用的操作 id 存在，且**确认门不会漏**。

    类规范被多台仪器共享（`scope` 类同时给 sds / dho / mho），所以每个操作引用
    都要对**该类下的每一个实例**解析一次（`{self}` → 实例 id）——一处写死就绑死
    一台机器，另外两台会在运行期报"操作不存在"，那是最晚才发现的失败。

    最后一条最容易忘：字段/按钮写了一个 `@op(confirm=True)` 的操作，但自己没声明
    `confirm` → 面板上点一下就会**静默补一个 confirm=true**（等于绕过确认门）。
    这里直接拒绝启动。
    """
    instances = tuple(instances)
    # 只校验**启用**的实例：`build_catalog` 同样只给启用的实例建操作（禁用的仪器
    # 不该在操作目录里出现）。两边口径必须一致，否则"把某台仪器 enabled 设为 false"
    # 会在启动期炸出"规范引用了不存在的操作"——那是**禁用**的正常结果，不是错误。
    targets = tuple(inst for inst in instances if getattr(inst, "enabled", True))
    label = f"类 {spec.id}"
    for field in spec.fields:
        if field.write is None:
            continue
        for inst in targets:
            op_id = qualify_op_id(field.write.op, inst.id)
            info = _require_op(catalog, op_id)
            if info.confirm and not field.write.confirm:
                raise SpecError(
                    f"{label}（实例 {inst.id}）的字段 {field.key!r} 用了需要确认的"
                    f"操作 {op_id!r}，但 Write 未声明 confirm=true"
                )
            if info.risk == "destructive" and not field.dangerous:
                raise SpecError(
                    f"{label}（实例 {inst.id}）的字段 {field.key!r} 绑定了破坏性操作 "
                    f"{op_id!r}，必须标记 dangerous=true（UI 会二次确认）"
                )
    for action in spec.actions:
        for inst in targets:
            op_id = qualify_op_id(action.op, inst.id)
            info = _require_op(catalog, op_id)
            if info.confirm and not action.confirm:
                raise SpecError(
                    f"{label}（实例 {inst.id}）的按钮 {action.id!r} 用了需要确认的操作 "
                    f"{op_id!r}，但 Action 未声明 confirm"
                )
    for required in spec.required_ops:
        for inst in targets:
            _require_op(catalog, qualify_op_id(required, inst.id))


def _require_op(catalog: OpCatalog, op_id: str):
    """规范期取操作：不存在时归 `spec_invalid`（**不是**运行期的 `unknown_operation`）。

    两者要分开：加载期引用错误是"规范写错了，服务不该起来"；运行期调用不存在的
    操作是"调用方传错了 id，服务照常"。合成一个错误码会让启动失败看起来像用户
    输入错误（历史上排查过 20 分钟）。
    """
    try:
        return catalog.require(op_id)
    except UnknownOperation as exc:
        raise SpecError(
            f"规范引用了不存在的操作 {op_id!r}；先看该仪器暴露了哪些操作",
            details={"op": op_id},
        ) from exc


def qualify_op_id(op_id: str, instrument_id: str) -> str:
    """把类规范里的操作引用解析成完整 id。

    支持三种写法：`{self}.output`（占位符）、`psu.output`（显式完整 id）、
    `output`（局部名，补成 `<instrument>.output`）。
    """
    resolved = resolve_op_id(op_id, instrument_id)
    return resolved if "." in resolved else f"{instrument_id}.{resolved}"


def load_instrument(path: Path, classes: Mapping[str, ClassSpec]) -> InstrumentSpec:
    try:
        raw = json.loads(path.read_text(encoding="utf-8"))
    except FileNotFoundError as exc:
        raise SpecError(f"实例规范不存在：{path}") from exc
    except Exception as exc:  # noqa: BLE001
        raise SpecError(f"实例规范 {path.name} 不是合法 JSON：{exc}") from exc
    data = _as_dict(raw, str(path))
    where = f"instruments/{path.name}"

    klass = str(data.get("klass") or "")
    if klass not in classes:
        raise SpecError(
            f"{where} 引用了未知类 {klass!r}；可选的类：{sorted(classes)}"
        )
    inst = InstrumentSpec(
        id=str(data.get("id") or path.stem),
        label=str(data.get("label") or data.get("id") or path.stem),
        klass=klass,
        driver=str(data.get("driver") or ""),
        resolver_kind=data.get("resolver_kind"),
        resource=data.get("resource"),
        enabled=bool(data.get("enabled", True)),
        order=int(data.get("order", 100)),
        poll=_poll_from(data.get("poll"), f"{where}.poll"),
        context=_context_from(data.get("context"), f"{where}.context"),
        labels={str(k): str(v) for k, v in
                _as_dict(data.get("labels") or {}, f"{where}.labels").items()},
        hide=tuple(str(h) for h in _as_list(data.get("hide"), f"{where}.hide")),
        short=str(data.get("short") or ""),
        extra_fields=tuple(
            _field_from(_as_dict(f, f"{where}.extra_fields[]"), f"{where}.extra_fields[]")
            for f in _as_list(data.get("extra_fields"), f"{where}.extra_fields")),
        field_overrides={
            str(key): dict(_as_dict(value, f"{where}.field_overrides.{key}"))
            for key, value in _as_dict(
                data.get("field_overrides") or {}, f"{where}.field_overrides"
            ).items()
        },
        note=str(data.get("note") or ""),
    )
    known = classes[klass].field_map()
    for key in inst.hide:
        if key not in known:
            raise SpecError(f"{where} 的 hide 引用了类里不存在的字段 {key!r}")
    for f in inst.extra_fields:
        if f.key in known:
            raise SpecError(
                f"{where} 的 extra_fields 与类字段重名：{f.key!r}（要改语义请用 hide+extra）"
            )
        if f.group not in {g.id for g in classes[klass].groups}:
            raise SpecError(f"{where} 的 extra_field {f.key!r} 的 group 未在类里声明")
    known = {**known, **{f.key: f for f in inst.extra_fields}}
    for key, override in inst.field_overrides.items():
        if key not in known:
            raise SpecError(f"{where} 的 field_overrides 引用了不存在的字段 {key!r}")
        unknown = set(override) - FIELD_OVERRIDE_KEYS
        if unknown:
            raise SpecError(
                f"{where} 的 field_overrides.{key} 含禁止/未知键 {sorted(unknown)}；"
                f"只允许 {sorted(FIELD_OVERRIDE_KEYS)}，read/write 必须留在类规范"
            )
        # 加载期就构造一次，让 decimals/format/options/when 等错误在启动时暴露。
        _override_field(known[key], override, f"{where}.field_overrides.{key}")
    return inst


def load_all(root: Path | None = None,
             driver_lookup: Callable[[str], type] | None = None,
             *,
             force_enable: Iterable[str] = (),
             ) -> tuple[dict[str, ClassSpec], dict[str, InstrumentSpec], OpCatalog]:
    """一次加载全部规范（类 + 实例 + 操作目录），返回 (classes, instruments, catalog)。

    `driver_lookup` 必须是 `core.driver.driver_for` 的等价物——**由调用方注入**，
    因为 `core` 不许 import `drivers`（那会牵入 pyvisa，破坏"内核只依赖标准库"的
    分层断言）。不传时退化成 `core.driver.driver_for`（测试里注册假驱动即可）。

    `force_enable` 是**驱动名**的白名单：命中的实例强制 `enabled=True`。
    用途只有一个——假驱动（`fake`）在规范里默认关着（真实面板上不该多一台假设备），
    而 `--fake` 模式要把它打开。必须在 `build_catalog` **之前**生效，否则操作目录
    里没有它的操作，表现为"假模式启动成功但什么都调不了"。
    """
    base = root or SPEC_ROOT
    class_dir = base / "classes"
    inst_dir = base / "instruments"
    if driver_lookup is None:
        from .driver import driver_for as driver_lookup  # type: ignore[assignment]
    forced = {str(name) for name in force_enable}

    # 第一趟：parse（此时还没有 catalog，引用校验留到第二趟）
    classes: dict[str, ClassSpec] = {}
    for path in sorted(class_dir.glob("*.json")):
        spec = load_class(path)
        if spec.id in classes:
            raise SpecError(f"类 id 重复：{spec.id!r}（{path.name}）")
        classes[spec.id] = spec

    instruments: dict[str, InstrumentSpec] = {}
    for path in sorted(inst_dir.glob("*.json")):
        inst = load_instrument(path, classes)
        if forced and inst.driver in forced:
            inst = replace(inst, enabled=True)
        if inst.id in instruments:
            raise SpecError(f"仪器 id 重复：{inst.id!r}（{path.name}）")
        instruments[inst.id] = inst

    # 第二趟：从驱动推导 catalog，再回校类规范的引用
    catalog = build_catalog(instruments, driver_lookup)  # type: ignore[arg-type]
    by_class: dict[str, list[InstrumentSpec]] = {}
    for inst in instruments.values():
        by_class.setdefault(inst.klass, []).append(inst)
    for class_id, spec in classes.items():
        instances = by_class.get(class_id, [])
        if not instances:
            raise SpecError(f"类 {class_id!r} 没有任何实例规范（死规范）")
        validate_references(spec, catalog, instances)
    return classes, instruments, catalog


# ------------------------------------------------------------------- effective
def _override_field(base: Field, raw: Mapping[str, Any], where: str) -> Field:
    """应用实例展示覆盖，同时把 JSON 数组恢复成模型需要的 tuple。"""
    changes = dict(raw)
    if "when" in changes:
        conditions = _as_dict(changes["when"], f"{where}.when")
        changes["when"] = {
            str(key): tuple(_as_list(value, f"{where}.when.{key}"))
            for key, value in conditions.items()
        }
    if "options" in changes:
        changes["options"] = tuple(
            _as_dict(item, f"{where}.options[]")
            for item in _as_list(changes["options"], f"{where}.options")
        )
    for key in ("min", "max", "step"):
        if key in changes and changes[key] is not None:
            changes[key] = float(changes[key])
    if "decimals" in changes and changes["decimals"] is not None:
        changes["decimals"] = int(changes["decimals"])
    return replace(base, **changes)


def effective_fields(inst: InstrumentSpec, klass: ClassSpec) -> tuple[Field, ...]:
    """类字段 − hide + 实例追加 + 实例展示覆盖，保持声明顺序。"""
    hidden = set(inst.hide)
    fields = [f for f in klass.fields if f.key not in hidden] + list(inst.extra_fields)
    return tuple(
        _override_field(f, inst.field_overrides[f.key],
                        f"instruments/{inst.id}.field_overrides.{f.key}")
        if f.key in inst.field_overrides else f
        for f in fields
    )


def effective_actions(inst: InstrumentSpec, klass: ClassSpec) -> tuple[Action, ...]:
    return klass.actions


def effective_poll(inst: InstrumentSpec, klass: ClassSpec) -> PollPolicy:
    return klass.poll.merged(inst.poll)


def effective_context(inst: InstrumentSpec, klass: ClassSpec) -> ContextPolicy:
    return klass.context.merged(inst.context)


def field_map_of(fields: Iterable[Field]) -> dict[str, Field]:
    return {f.key: f for f in fields}


def apply_write(write: Write, *, instrument_id: str, value: Any, prev: Any,
                state: Mapping[str, Any] | None = None
                ) -> tuple[str, dict[str, Any]]:
    """把一个字段的新值展开成 (op_id, args)（`{self}` 已按实例解析）。"""
    return (resolve_op_id(write.op, instrument_id),
            resolve_template(dict(write.args), value=value, prev=prev, state=state))

