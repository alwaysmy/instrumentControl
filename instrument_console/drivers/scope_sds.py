"""Siglent SDS800X HD 示波器驱动（kind=sds）。

面板语义遵循 `AGENTS.md` 一.16 的三条设备行为：

* **屏幕中心电压 = −offset**（不是 +offset）；
* **改 `SCALe` 会等比缩放 `offset`** → 设置序列必须"先 scale 后 offset"，且两者
  一起回读（`configure_channel` 已经做对，驱动只调用它）；
* **通道 OFF 时写 `SCALe`/`OFFSet` 被静默忽略** → 要设参数先开通道。

`auto_scale` 默认走 SCPI 闭环（只动目标通道）；`:AUToset` 是**全局破坏性**命令，
必须显式 `use_autoset=True`（`AGENTS.md` 一.15.e）。
"""
from __future__ import annotations

import re
import time
from pathlib import Path
from typing import Any

from ..core.driver import op
from .base import DeviceDriver

__all__ = ["SdsDriver"]

_REPO_ROOT = Path(__file__).resolve().parents[2]
_SHOT_DIR = _REPO_ROOT / "TEST_DATA" / "console" / "screenshots"

#: 响应头形态：`命令 值`（命令只含大写字母/数字/冒号/下划线）。
_HEADER = re.compile(r"^[A-Z][A-Z0-9:_]*\s+(.+)$")


def _strip(value: Any) -> Any:
    if not isinstance(value, str):
        return value
    match = _HEADER.match(value.strip())
    return match.group(1).strip() if match else value.strip()


def _strip_headers(node: Any) -> Any:
    """递归剥掉 SDS 查询响应里的命令头（见 `read_state` 说明）。"""
    if isinstance(node, dict):
        return {k: _strip_headers(v) for k, v in node.items()}
    if isinstance(node, list):
        return [_strip_headers(v) for v in node]
    return _strip(node)


class SdsDriver(DeviceDriver):
    """Siglent SDS（kind=sds）。"""

    kind = "sds"
    _timeout_ms = 8000

    def _connect(self, resource: str) -> Any:
        from sds_control import SDS

        device = SDS(resource)
        device.connect()
        return device

    # ------------------------------------------------------------- 只读
    def read_state(self) -> dict[str, Any]:
        """只读快照 + **响应头归一化**。

        SDS 的查询响应带命令头回显（`TRIG:MODE AUTO`、`ACQ:MDEP 10K`），而面板
        的下拉选项是 `AUTO` 这种短值——不剥掉头，面板永远匹配不上（看起来像
        "设了不生效"）。这是**响应形态因厂而异**（AGENTS.md 一.16）的适配点，
        放在驱动里而不是规范里：规范不该知道某台仪器回显什么。
        """
        with self.session() as scope:
            snap = scope.snapshot()
        return _strip_headers(snap)

    # ------------------------------------------------------------- 操作
    @op("status", risk="read_only", label="状态总览", panel=True,
        description="通道档位/偏置/耦合 + 时基 + 触发 + 采集参数")
    def _status(self) -> dict[str, Any]:
        return self.read_state()

    @op("diagnose", risk="read_only", label="触发诊断", panel=True,
        description="触发源/电平/模式/通道开关/时基（'无波形'的第一嫌疑）")
    def _diagnose(self) -> dict[str, Any]:
        with self.session() as scope:
            return scope.diagnose_trigger()

    @op("measure", risk="read_only", label="测量", panel=True,
        description="单次测量（PKPK/FREQ/RMS…）；超屏时读数被钳制，用截图判断")
    def _measure(self, item: str, ch: int = 1) -> dict[str, Any]:
        with self.session() as scope:
            return {"item": item, "ch": ch, "value": scope.measure_item(item, ch)}

    @op("screenshot", risk="read_only", label="截图", panel=True,
        description="整屏 PNG（可直接读图判断削顶/居中/有无波形）")
    def _screenshot(self, save_path: str | None = None) -> dict[str, Any]:
        _SHOT_DIR.mkdir(parents=True, exist_ok=True)
        target = Path(save_path) if save_path else (
            _SHOT_DIR / f"sds_{time.strftime('%Y%m%d_%H%M%S')}.png")
        with self.session() as scope:
            path = scope.screenshot_png(target)
        return {"path": str(path), "bytes": Path(path).stat().st_size}

    @op("channel", risk="config", label="通道设置", panel=True,
        description="垂直档位/偏置/耦合/显示；先 scale 后 offset，两者一起回读")
    def _channel(self, ch: int, scale: float | None = None,
                 offset: float | None = None, coupling: str | None = None,
                 display: bool | None = None) -> dict[str, Any]:
        with self.session() as scope:
            if display is not None:
                scope.channel_display(ch, display)
            if scale is not None:
                scope.channel_scale(ch, scale)
            if offset is not None:
                scope.channel_offset(ch, offset)
            if coupling is not None:
                scope.channel_coupling(ch, coupling)
            return {
                "scale_v_div": scope.channel_scale(ch),
                "offset_v": scope.channel_offset(ch),
                "display": scope.channel_display(ch),
                "coupling": scope.channel_coupling(ch),
            }

    @op("timebase", risk="config", label="时基", panel=True,
        description="水平档位/位移（写后回读）")
    def _timebase(self, scale: float | None = None,
                  offset: float | None = None) -> dict[str, Any]:
        with self.session() as scope:
            if scale is not None:
                scope.timebase_scale(scale)
            if offset is not None:
                scope.trigger_delay(offset)
            return {"scale_s_div": scope.timebase_scale(),
                    "offset_s": scope.trigger_delay()}

    @op("trigger", risk="config", label="触发", panel=True,
        description="源/电平/模式/斜率（写后回读；电平应落在信号窗口内）")
    def _trigger(self, source: str | None = None, level: float | None = None,
                 mode: str | None = None, slope: str | None = None) -> dict[str, Any]:
        with self.session() as scope:
            if source is not None:
                scope.edge_source(source)
            if level is not None:
                scope.edge_level(level)
            if mode is not None:
                scope.trigger_mode(mode)
            if slope is not None:
                scope.edge_slope(slope)
            return {"source": scope.edge_source(), "level_v": scope.edge_level(),
                    "mode": scope.trigger_mode(), "slope": scope.edge_slope()}

    @op("acquire", risk="config", label="采集控制", panel=True,
        description="run/stop/single（stop 会冻结采集，共享台架慎用）")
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

    @op("auto_scale", risk="config", label="自动定标（单通道）", panel=True,
        description="SCPI 闭环只动目标通道（多信号安全）；use_autoset 才走全局 AUToset")
    def _auto_scale(self, ch: int, use_autoset: bool = False) -> dict[str, Any]:
        with self.session() as scope:
            return scope.auto_scale(ch, use_autoset=use_autoset)

    @op("autoset", risk="config", confirm=True, label="全局自动设置", panel=True,
        description="⚠ 全局破坏性：重置所有通道档位/时基/触发，多信号台架上勿用")
    def _autoset(self, confirm: bool = False) -> dict[str, Any]:
        if not confirm:
            raise PermissionError("AUToset 是全局破坏性命令，需 confirm=true")
        with self.session() as scope:
            scope.autoset()
            time.sleep(0.5)
            return scope.snapshot()
