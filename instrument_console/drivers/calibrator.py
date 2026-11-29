"""Emoe 校准器驱动（**骨架**：仅发现 + `*IDN?` + 错误队列）。

编程手册尚未提供，业务命令（输出/量程/极性）**严禁猜测**（`AGENTS.md` 一.1）。
所以这台仪器的面板是**只读**的——这恰好是规范设计的一个价值证明：只读仪器不需要
写任何驱动代码分支，只要类规范里所有字段都不带 `write`。

手册到位后的开发流程：`AGENTS.md` 一（命令零猜测 → 只读跑通 → 写验证 → 落库 →
catalog 分类 → 审计器回归）。驱动这边只需要补 `@op(...)` 方法。
"""
from __future__ import annotations

from typing import Any

from ..core.driver import op
from .base import DeviceDriver

__all__ = ["EmoeDriver"]


class EmoeDriver(DeviceDriver):
    """Emoe R&D EmoeCalibrator（kind=emoe）。"""

    kind = "emoe"
    _timeout_ms = 5000

    def _connect(self, resource: str) -> Any:
        from emoe_control import EmoeCalibrator

        device = EmoeCalibrator(resource, timeout_ms=self._timeout_ms)
        device.connect()
        return device

    def read_state(self) -> dict[str, Any]:
        with self.session() as cal:
            return {"idn": cal.idn(), "error": cal.system_error()}

    @op("status", risk="read_only", label="状态总览", panel=True,
        description="*IDN? + 错误队列（业务命令待手册，只读）")
    def _status(self) -> dict[str, Any]:
        return self.read_state()
