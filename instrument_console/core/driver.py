"""驱动协议——**仪器接入唯一需要写代码的地方**。

一个驱动只做三件事：

    read_state()  -> dict        只读全量快照（面板与轮询都从它取字段）
    health()      -> dict        轻量可达性探测（不看配置，只证身份）
    <op 方法>                    用 `@op("output", risk="output")` 标注的方法

三条纪律：

* **不在这里做安全判断**。黑名单 / confirm / 回读纪律属于 `instrument_runtime`
  与规范层；驱动只管"把这条操作变成设备库调用"。这样换驱动（mock / 回放 /
  远程）不会绕过任何门。
* **异常统一成 `DriverError`**（带 `error_type`），调用方不需要认识八种设备库的
  异常类型。
* **资源串由外部解析**后传给驱动（`DriverContext.resource`），驱动不猜地址
  （地址解析归 `common.resolver`，见 AGENTS.md 四）。

## 操作 id 与 schema 从哪来

`@op("output")` 只是给方法起个**局部名**；完整操作 id 是
`<instrument_id>.output`（由运行期拼），这样同一份驱动可以给多台同型仪器用。
入参 schema 由**方法签名**推导（`core/ops.py`），所以：

    def _output(self, ch: int, on: bool, expect_mode: str) -> dict

自动得到 `{ch: integer, on: boolean, expect_mode: string}` 三个必填参数——
**签名即契约**，不存在"文档写了参数、代码没实现"的漂移。
"""
from __future__ import annotations

import functools
import time
from dataclasses import dataclass, field
from typing import Any, Callable, Mapping, Protocol, runtime_checkable

from .errors import DriverError, UnknownOperation

__all__ = [
    "RISK_LEVELS",
    "DriverContext",
    "InstrumentDriver",
    "BaseDriver",
    "DRIVERS",
    "op",
    "register_driver",
    "driver_for",
]

#: 风险等级（与 `instrument_runtime.registry.RISK_LEVELS` 同序同义）。
RISK_LEVELS = ("read_only", "config", "output", "destructive")

_OP_ATTR = "__console_ops__"


@dataclass(frozen=True)
class OpDecl:
    """`@op(...)` 的元数据（一个方法可声明多个 op 名）。"""

    name: str
    risk: str = "read_only"
    confirm: bool = False
    label: str = ""
    description: str = ""
    #: 是否允许 UI 面板直接调用（False = 只给 agent/脚本用，例如高危复位）。
    panel: bool = False

    def __post_init__(self) -> None:
        if self.risk not in RISK_LEVELS:
            raise ValueError(f"未知风险等级 {self.risk!r}（可选 {RISK_LEVELS}）")
        if not self.name or "." in self.name:
            raise ValueError(f"op 名必须是局部名（不含 '.'）：{self.name!r}")


def op(name: str, *, risk: str = "read_only", confirm: bool = False,
       label: str = "", description: str = "", panel: bool = False):
    """把一个驱动方法登记为一个规范操作。

        @op("output", risk="output", confirm=True, label="输出开关", panel=True)
        def _output(self, ch: int, on: bool, expect_mode: str) -> dict: ...

    同一个方法可堆叠多个 `@op`（同一个实现暴露成多个名字）。
    """
    def deco(fn: Callable[..., Any]) -> Callable[..., Any]:
        existing = getattr(fn, _OP_ATTR, ())
        decl = OpDecl(name=name, risk=risk, confirm=confirm, label=label,
                      description=description, panel=panel)
        setattr(fn, _OP_ATTR, tuple(existing) + (decl,))
        return fn
    return deco


@dataclass(frozen=True)
class DriverContext:
    """一次驱动调用的上下文（仪器身份 + 解析出的资源串 + 超时）。"""

    instrument: str
    #: 完整 VISA 资源串（`common.resolver` 解析结果）；离线/假驱动可为 None。
    resource: str | None = None
    #: 单次设备 I/O 超时（毫秒）。
    timeout_ms: int = 5000
    #: 操作 id -> 元数据（驱动一般不需要，排障时有用）。
    ops: Mapping[str, Any] = field(default_factory=dict)


@runtime_checkable
class InstrumentDriver(Protocol):
    """驱动协议（结构化类型，不需要继承）。"""

    instrument_id: str

    def read_state(self) -> dict[str, Any]:
        ...

    def health(self) -> dict[str, Any]:
        ...

    def apply(self, op_id: str, args: Mapping[str, Any]) -> Any:
        ...


class BaseDriver:
    """驱动的公共骨架：op 分派 + 异常归一 + 计时。

    子类实现 `read_state()` / `health()`，用 `@op(...)` 标注操作方法。
    操作方法的**签名即 schema**（参数名与类型），`**args` 展开调用。
    """

    instrument_id: str = ""

    def __init__(self, ctx: DriverContext):
        self.ctx = ctx
        self.instrument_id = ctx.instrument
        self._op_map = _collect_ops(type(self))

    # ------------------------------------------------------------- 子类实现
    def read_state(self) -> dict[str, Any]:
        raise NotImplementedError

    def health(self) -> dict[str, Any]:
        try:
            started = time.monotonic()
            state = self.read_state()
            elapsed = (time.monotonic() - started) * 1000
            return {"reachable": True, "latency_ms": round(elapsed, 1),
                    "idn": (state or {}).get("idn")}
        except Exception as exc:                       # noqa: BLE001
            return {"reachable": False, "error": f"{type(exc).__name__}: {exc}"}

    # ------------------------------------------------------------- 分派
    @staticmethod
    def local_name(op_id: str) -> str:
        """`psu.output` -> `output`；已局部名原样返回。"""
        return op_id.split(".", 1)[1] if "." in op_id else op_id

    def apply(self, op_id: str, args: Mapping[str, Any]) -> Any:
        fn = self._op_map.get(self.local_name(op_id))
        if fn is None:
            raise UnknownOperation(
                f"{self.instrument_id} 的驱动没有实现操作 {op_id!r}",
                hint="检查实例规范的 driver 是否选对，或该 op 是否属于别的仪器。",
                details={"instrument": self.instrument_id, "op": op_id,
                         "implemented": self.implemented_ops()},
            )
        try:
            return fn(self, **dict(args))
        except TypeError as exc:
            raise DriverError(
                f"{op_id} 参数不匹配：{exc}",
                hint="入参名必须与驱动方法签名一致（签名即 ops.json 的 schema）。",
                details={"op": op_id, "args": dict(args),
                         "signature": str(_signature(fn))},
            ) from exc
        except Exception as exc:                       # noqa: BLE001
            raise DriverError(f"{op_id} 执行失败：{type(exc).__name__}: {exc}",
                              details={"op": op_id}) from exc

    # ------------------------------------------------------------- 自检
    def implemented_ops(self) -> tuple[str, ...]:
        return tuple(sorted(self._op_map))

    @classmethod
    def op_declarations(cls) -> dict[str, OpDecl]:
        """局部名 -> 声明（供 `core/ops.py` 生成 catalog）。"""
        out: dict[str, OpDecl] = {}
        for name, fn in _collect_ops(cls).items():
            for decl in getattr(fn, _OP_ATTR, ()):
                out[decl.name] = decl
        return out

    @classmethod
    def op_functions(cls) -> dict[str, Callable[..., Any]]:
        return dict(_collect_ops(cls))


def _signature(fn: Callable[..., Any]):
    import inspect
    return inspect.signature(fn)


def _collect_ops(cls: type) -> dict[str, Callable[..., Any]]:
    """收集类（含基类）上所有 `@op(...)` 标记的方法（局部名 → 未绑定函数）。"""
    found: dict[str, Callable[..., Any]] = {}
    for name in dir(cls):
        attr = getattr(cls, name, None)
        decls = getattr(attr, _OP_ATTR, ()) or ()
        for decl in decls:
            if decl.name in found and found[decl.name] is not attr:
                raise RuntimeError(
                    f"驱动 {cls.__name__} 重复实现操作 {decl.name!r}"
                    f"（{found[decl.name].__name__} 与 {name}）"
                )
            found[decl.name] = _unbound(attr)
    return found


def _unbound(attr: Callable[..., Any]) -> Callable[..., Any]:
    """拿到底层函数（去掉可能存在的绑定），并保留元数据。"""
    return functools.partial(attr) if hasattr(attr, "__self__") else attr


#: 驱动名 -> 驱动类。由 `drivers/__init__.py` 填充（避免 core 反向依赖）。
DRIVERS: dict[str, type[BaseDriver]] = {}


def register_driver(name: str, cls: type[BaseDriver]) -> None:
    if name in DRIVERS and DRIVERS[name] is not cls:
        raise RuntimeError(f"驱动名重复：{name!r}")
    DRIVERS[name] = cls


def driver_for(name: str) -> type[BaseDriver]:
    try:
        return DRIVERS[name]
    except KeyError:
        raise DriverError(
            f"未知驱动 {name!r}；已注册：{sorted(DRIVERS)}",
            hint="在实例规范里把 driver 改成已注册的名字，或在 drivers/ 里新增实现。",
        ) from None
