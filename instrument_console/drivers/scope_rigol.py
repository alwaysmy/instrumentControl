"""RIGOL DHO / MHO 示波器驱动（共享内核 `rigol_scope`）。

两个家族命令集 97% 重合，差异（清测量、采集第四态、`:ACQuire:BITS`、
`:CHANnel<n>:Impedance`）由 `rigol_scope/families.py` 的 Family 表承载，
**驱动里不写任何家族分支**——那正是共享内核存在的理由。

设备行为（`AGENTS.md` 一.16，MHO984D 实测）：

* 屏幕中心电压 = **−offset**（`snapshot()` 已附算 `center_v` / `window_v`）；
* 改 `SCALe` 会等比缩放 `offset` → 先 scale 后 offset，两者一起回读
  （`configure_channel` 已做对）；
* 通道 OFF 时写 `SCALe`/`OFFSet` 被**静默忽略**（无错误码）→ 要设参数先开通道。
"""
from __future__ import annotations

import time
from pathlib import Path
from typing import Any

from ..core.driver import op
from .base import DeviceDriver

__all__ = ["RigolScopeDriver"]

_REPO_ROOT = Path(__file__).resolve().parents[2]
_SHOT_DIR = _REPO_ROOT / "TEST_DATA" / "console" / "screenshots"


class RigolScopeDriver(DeviceDriver):
    """RIGOL DHO/MHO（kind=dho / mho，由实例规范的 driver 名区分）。"""

    _timeout_ms = 10000
    #: 子类声明：dho_control.DHO / mho_control.MHO。
    _model = ""

    def _connect(self, resource: str) -> Any:
        if self._model == "DHO":
            from dho_control import DHO as _Cls
        elif self._model == "MHO":
            from mho_control import MHO as _Cls
        else:
            raise RuntimeError(f"{type(self).__name__} 未声明 _model")
        device = _Cls(resource)
        device.connect()
        return device

    # ------------------------------------------------------------- 只读
    def read_state(self) -> dict[str, Any]:
        with self.session() as scope:
            return scope.snapshot()

    # ------------------------------------------------------------- 操作
    @op("status", risk="read_only", label="状态总览", panel=True,
        description="通道档位/偏置（附算 center_v 与窗口）+ 时基 + 触发 + 采集")
    def _status(self) -> dict[str, Any]:
        return self.read_state()

    @op("measure", risk="read_only", label="测量", panel=True,
        description="单次测量；超屏时设备读数被钳制在屏界，判削顶请用截图")
    def _measure(self, item: str, ch: int = 1, ch2: int | None = None) -> dict[str, Any]:
        with self.session() as scope:
            src: Any = ch
            value = scope.measure_item(item, src, ch2)
        return {"item": item, "ch": ch, "ch2": ch2, "value": value}

    @op("screenshot", risk="read_only", label="截图", panel=True,
        description="整屏 PNG（原生直出，可直接读图）")
    def _screenshot(self, save_path: str | None = None) -> dict[str, Any]:
        _SHOT_DIR.mkdir(parents=True, exist_ok=True)
        target = Path(save_path) if save_path else (
            _SHOT_DIR / f"{self.instrument_id}_{time.strftime('%Y%m%d_%H%M%S')}.png")
        with self.session() as scope:
            path = scope.screenshot_png(target)
        return {"path": str(path), "bytes": Path(path).stat().st_size}

    @op("channel", risk="config", label="通道设置", panel=True,
        description="档位/偏置/耦合/探头/显示；先 scale 后 offset，两者一起回读")
    def _channel(self, ch: int, scale: float | None = None,
                 offset: float | None = None, coupling: str | None = None,
                 display: bool | None = None) -> dict[str, Any]:
        with self.session() as scope:
            return scope.configure_channel(ch, scale=scale, offset=offset,
                                           coupling=coupling, display=display)

    @op("timebase", risk="config", label="时基", panel=True,
        description="水平档位/位移（两个都回读——只回读被写的那一个等于没回读）")
    def _timebase(self, scale: float | None = None,
                  offset: float | None = None) -> dict[str, Any]:
        with self.session() as scope:
            return scope.configure_timebase(scale=scale, offset=offset)

    @op("trigger", risk="config", label="触发", panel=True,
        description="源/斜率/电平/模式/扫描（枚举非法值直接拒绝）")
    def _trigger(self, source: int | None = None, level: float | None = None,
                 mode: str | None = None, slope: str | None = None,
                 sweep: str | None = None) -> dict[str, Any]:
        with self.session() as scope:
            return scope.configure_trigger(source=source, level=level, mode=mode,
                                           slope=slope, sweep=sweep)

    @op("acquire", risk="config", label="采集控制", panel=True,
        description="run/stop/single（stop 会冻结采集）")
    def _acquire(self, action: str) -> dict[str, Any]:
        action = action.strip().lower()
        with self.session() as scope:
            if action == "run":
                scope.run()
            elif action == "stop":
                scope.stop()
            elif action == "single":
                scope.single()
            else:
                raise ValueError(f"未知采集动作 {action!r}（run/stop/single）")
            time.sleep(0.2)
            return {"trigger_status": scope.trigger_status()}

    @op("fit_channel", risk="config", label="单通道自动定标", panel=True,
        description="只动该通道 scale/offset（不是全局 AUToset），逐档搜索")
    def _fit_channel(self, ch: int, occupancy: float = 0.7,
                     margin: float = 0.08) -> dict[str, Any]:
        with self.session() as scope:
            return scope.fit_channel(ch, occupancy=occupancy, margin=margin)

    @op("autoset", risk="config", confirm=True, label="全局自动设置", panel=True,
        description="⚠ 全局破坏性：重置所有通道档位/时基/触发，多信号台架上勿用")
    def _autoset(self, confirm: bool = False) -> dict[str, Any]:
        if not confirm:
            raise PermissionError("AUToset 是全局破坏性命令，需 confirm=true")
        with self.session() as scope:
            scope.autoset()
            time.sleep(0.5)
            return scope.snapshot()


class DhoDriver(RigolScopeDriver):
    """RIGOL DHO800/900（kind=dho）。"""

    kind = "dho"
    _model = "DHO"


class MhoDriver(RigolScopeDriver):
    """RIGOL MHO900 系列（kind=mho）。"""

    kind = "mho"
    _model = "MHO"
