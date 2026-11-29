"""中控的错误类型与错误码（跨 HTTP / 进程内两种传输共用同一套）。

为什么单独一个模块：错误**语义**必须与传输无关——同一个失败在 embedded 模式下
抛异常、在 HTTP 模式下序列化成 `{"error_type": ..., "error": ...}`，两者的
`error_type` 必须逐字一致，否则客户端要写两套判断（正是本仓旧版本"换 profile 后
语义变了"那类难查差异的翻版）。
"""
from __future__ import annotations

__all__ = [
    "ERROR_TYPES",
    "ConsoleError",
    "SpecError",
    "DriverError",
    "UnknownInstrument",
    "UnknownOperation",
    "ValidationError",
    "ConfirmRequired",
    "NotReachable",
    "Busy",
    "PollingDisabled",
    "to_payload",
]

#: 稳定的错误码集合（新增必须在此登记，测试会断言没有野生码）。
ERROR_TYPES = (
    "spec_invalid",        # 规范文件本身有问题（加载期就该失败）
    "unknown_instrument",  # 仪器 id 不存在或未启用
    "unknown_operation",   # 操作 id 未在该仪器上暴露
    "param_validation",    # 入参不满足 schema
    "confirm_required",    # 危险操作缺 confirm
    "not_reachable",       # 仪器不可达（VISA 连接失败）
    "device_error",        # 仪器返回错误（SYST:ERR? 非空 / 库异常）
    "busy",                # 该仪器正被另一操作占用（即时 I/O 锁）
    "resource_busy",       # 任务期仪器/通道租约被其它 agent 持有
    "polling_disabled",    # 该仪器未开启轮询
    "timeout",             # 操作超时（可能仍在执行）
    "internal",            # 未分类异常（要修）
)


class ConsoleError(Exception):
    """中控错误的基类：`error_type` 必须是 `ERROR_TYPES` 之一。

    `error_type` 可以按类指定（子类），也可以按实例覆盖（`error_type=...`）——
    后者给的是"同一种失败在不同上下文里该报不同的码"这类场景，例如
    安全门拒绝既可能是 `confirm_required` 也可能是 `param_validation`。
    传非法值**立即**抛 `ValueError`：错误的错误码比没有错误码更难查。
    """

    error_type = "internal"
    #: 供客户端直接展示的**可执行**建议（不是复述错误）。
    hint = ""

    def __init__(self, message: str, *, hint: str = "", details: dict | None = None,
                 error_type: str | None = None):
        if error_type is not None:
            if error_type not in ERROR_TYPES:
                raise ValueError(
                    f"未知错误码 {error_type!r}；可用：{', '.join(ERROR_TYPES)}")
            self.error_type = error_type
        super().__init__(message)
        self.message = message
        if hint:
            self.hint = hint
        self.details = details or {}

    def to_dict(self) -> dict:
        payload = {
            "ok": False,
            "error_type": self.error_type,
            "error": self.message,
        }
        if self.hint:
            payload["hint"] = self.hint
        if self.details:
            payload["details"] = self.details
        return payload

    def __str__(self) -> str:  # pragma: no cover - 展示用
        return f"[{self.error_type}] {self.message}"


class SpecError(ConsoleError):
    """规范文件不合法（缺字段 / 类型错 / 引用不存在的操作）。"""

    error_type = "spec_invalid"


class DriverError(ConsoleError):
    """驱动层失败（设备库抛出的异常统一包成这个）。"""

    error_type = "device_error"


class UnknownInstrument(ConsoleError):
    error_type = "unknown_instrument"


class UnknownOperation(ConsoleError):
    error_type = "unknown_operation"


class ValidationError(ConsoleError):
    error_type = "param_validation"


class ConfirmRequired(ConsoleError):
    error_type = "confirm_required"


class NotReachable(ConsoleError):
    error_type = "not_reachable"


class Busy(ConsoleError):
    error_type = "busy"


class PollingDisabled(ConsoleError):
    error_type = "polling_disabled"


def to_payload(exc: BaseException) -> dict:
    """任意异常 → 稳定的错误载荷（未知异常归 `internal`，绝不透出裸 traceback 文本）。"""
    if isinstance(exc, ConsoleError):
        return exc.to_dict()
    return {
        "ok": False,
        "error_type": "internal",
        "error": f"{type(exc).__name__}: {exc}",
    }
