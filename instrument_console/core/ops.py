"""操作目录——**从驱动类推导**，不是手写清单。

旧版本里"有哪些操作"写在 `mcp_instruments/server.py` 的 68 个函数里，而"每个操作的
风险等级"写在 `instrument_runtime/catalog.py` 里，两处靠人工同步（还有专门的配平
测试兜着）。中控这一层不再重复这个错误：

    操作 id   = <instrument_id>.<驱动方法上的 @op 名>
    参数 schema = 驱动方法的签名（类型注解 + 默认值）
    风险/确认  = @op(risk=..., confirm=...)

于是新增一个操作 = **在驱动里加一个方法**，没有第二处要改。UI 的面板绑定、
MCP 桥接层的参数校验、上下文策略的字段引用全部读同一份 catalog。

## 为什么不落 `ops.json`

落盘就要同步、同步就要配平测试、配平测试就只能证明"文件没漂"而不能证明"语义
对"。推导版在加载期就是真相，`dump_ops`（`tools/dump_ops.py`）只在需要给
人看/给 UI 静态引用时导出快照。
"""
from __future__ import annotations

import inspect
import typing
from dataclasses import dataclass
from typing import Any, Callable, Mapping

from .driver import RISK_LEVELS, BaseDriver, OpDecl
from .errors import SpecError, UnknownOperation

__all__ = [
    "OpInfo",
    "OpCatalog",
    "build_catalog",
    "signature_schema",
    "json_type_of",
]

_JSON_TYPES: dict[Any, str] = {
    str: "string",
    int: "integer",
    float: "number",
    bool: "boolean",
    list: "array",
    dict: "object",
}

_READ_ONLY = "read_only"


@dataclass(frozen=True)
class OpInfo:
    """一条规范操作。"""

    id: str                      # "psu.output"
    local: str                  # "output"
    instrument: str             # "psu"
    label: str
    description: str
    risk: str
    confirm: bool
    panel: bool
    schema: Mapping[str, Any]

    @property
    def params(self) -> Mapping[str, Any]:
        return self.schema.get("properties") or {}

    @property
    def required(self) -> tuple[str, ...]:
        return tuple(self.schema.get("required") or ())

    def to_dict(self) -> dict[str, Any]:
        return {
            "id": self.id,
            "local": self.local,
            "instrument": self.instrument,
            "label": self.label,
            "description": self.description,
            "risk": self.risk,
            "confirm": self.confirm,
            "panel": self.panel,
            "schema": dict(self.schema),
        }


class OpCatalog:
    """操作目录的只读视图。"""

    def __init__(self, ops: Mapping[str, OpInfo]):
        self._ops = dict(ops)
        self._by_instrument: dict[str, dict[str, OpInfo]] = {}
        for info in self._ops.values():
            self._by_instrument.setdefault(info.instrument, {})[info.local] = info

    def __contains__(self, op_id: object) -> bool:
        return op_id in self._ops

    def __len__(self) -> int:
        return len(self._ops)

    def __iter__(self):
        return iter(self._ops.values())

    def get(self, op_id: str) -> OpInfo | None:
        return self._ops.get(op_id)

    def require(self, op_id: str) -> OpInfo:
        info = self._ops.get(op_id)
        if info is None:
            raise UnknownOperation(
                f"操作 {op_id!r} 不存在；可用：{sorted(self._ops)[:20]}"
                + ("…" if len(self._ops) > 20 else ""),
                details={"op": op_id},
            )
        return info

    def ids(self) -> tuple[str, ...]:
        return tuple(self._ops)

    def for_instrument(self, instrument: str) -> dict[str, OpInfo]:
        return dict(self._by_instrument.get(instrument, {}))

    def panel_ops(self, instrument: str) -> tuple[OpInfo, ...]:
        return tuple(info for info in self._by_instrument.get(instrument, {}).values()
                     if info.panel)

    def to_dict(self) -> dict[str, Any]:
        return {"ops": [info.to_dict() for info in self._ops.values()]}


def json_type_of(annotation: Any) -> tuple[str, tuple[Any, ...]]:
    """Python 类型注解 → (JSON Schema type, enum 候选)。"""
    if annotation is inspect.Parameter.empty or annotation is None:
        return "string", ()
    origin = typing.get_origin(annotation)
    if origin is typing.Literal:
        values = typing.get_args(annotation)
        kinds = {_JSON_TYPES.get(type(v), "string") for v in values}
        return (kinds.pop() if len(kinds) == 1 else "string"), values
    if origin is typing.Union:                       # Optional[X] / X | None
        args = [a for a in typing.get_args(annotation) if a is not type(None)]
        if len(args) == 1:
            return json_type_of(args[0])
        return "string", ()
    if origin in (list, tuple):
        return "array", ()
    if origin is dict:
        return "object", ()
    base = _JSON_TYPES.get(annotation)
    if base:
        return base, ()
    return "string", ()


def signature_schema(fn: Callable[..., Any]) -> dict[str, Any]:
    """**签名即 schema**：从驱动方法推导 `{"type": "object", "properties", "required"}`。

    只做三件必要的事：类型映射、`Literal` → `enum`、无默认值 → `required`。
    刻意不支持嵌套对象/数组元素（仪器入参都是标量，加了只会让驱动写起来更绕）。
    """
    try:
        hints = typing.get_type_hints(fn)
    except Exception:                                 # noqa: BLE001 前向引用等
        hints = {}
    properties: dict[str, Any] = {}
    required: list[str] = []
    for name, param in inspect.signature(fn).parameters.items():
        if name == "self" or param.kind in (param.VAR_POSITIONAL, param.VAR_KEYWORD):
            continue
        annotation = hints.get(name, param.annotation)
        if annotation is inspect.Parameter.empty and param.default is not inspect.Parameter.empty:
            annotation = type(param.default)
        json_type, enum = json_type_of(annotation)
        prop: dict[str, Any] = {"type": json_type}
        if enum:
            prop["enum"] = list(enum)
        if param.default is not inspect.Parameter.empty:
            prop["default"] = param.default
        else:
            required.append(name)
        properties[name] = prop
    return {"type": "object", "properties": properties, "required": required}


def build_catalog(instruments: Mapping[str, Any],
                  driver_lookup: Callable[[str], type[BaseDriver]],
                  ) -> OpCatalog:
    """按实例规范 + 驱动类推导完整操作目录。

    这是"加载期全量校验"的另一半：`write.op` 引用的 id 必须在这里出现，否则
    `spec.load_class` 会拒绝启动——**面板上永远不会出现点了没反应的按钮**。
    """
    ops: dict[str, OpInfo] = {}
    for inst_id, inst in instruments.items():
        if not getattr(inst, "enabled", True):
            continue
        driver_cls = driver_lookup(inst.driver)
        declarations: dict[str, OpDecl] = driver_cls.op_declarations()
        functions = driver_cls.op_functions()
        if not declarations:
            raise SpecError(
                f"仪器 {inst_id!r} 的驱动 {inst.driver!r} 没有声明任何操作"
                f"（用 @op(...) 标注实现方法）"
            )
        for local, decl in declarations.items():
            op_id = f"{inst_id}.{local}"
            if op_id in ops:
                raise SpecError(f"操作 id 重复：{op_id!r}")
            fn = functions[local]
            doc = inspect.getdoc(fn) or ""
            ops[op_id] = OpInfo(
                id=op_id,
                local=local,
                instrument=inst_id,
                label=decl.label or local.replace("_", " "),
                description=decl.description or doc.splitlines()[0] if (decl.description or doc) else "",
                risk=decl.risk,
                confirm=decl.confirm,
                panel=decl.panel,
                schema=signature_schema(fn),
            )
    return OpCatalog(ops)


def validate_risk(op_id: str, risk: str) -> None:
    if risk not in RISK_LEVELS:
        raise SpecError(f"操作 {op_id!r} 的风险等级 {risk!r} 不在 {RISK_LEVELS}")
