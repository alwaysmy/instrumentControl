"""DH1766 三路可编程电源驱动。

安全语义（全部**继承自设备库**，驱动不重复实现，也不许绕过）：

* `set_output(ch, on, expect_mode)` —— 开与关都必须声明**当前拓扑**，不符立即拒绝
  （TRAC 下 CH2 跟随 CH1 输出负压；SERI/PARA 通道合并。手册 §3.8）。
* `set_output_mode(mode)` —— 继电器联动，库内**无条件**要求输出全关。
* 收尾默认 `SYST:LOC` 归还面板（远程会话会把面板置 REM）——见 `_close`。

驱动只做三件事：把库的 `snapshot()` 原样交出、把 op 参数转成库调用、把"设值后
回读"的纪律做进返回值（AGENTS.md 一.3：写入 → 查错 → 回读，缺一不可）。
"""
from __future__ import annotations

import sys
import time
from pathlib import Path
from typing import Any

from ..core.driver import op
from .base import DeviceDriver

__all__ = ["PsuDriver"]

#: 输出状态变化后等设备稳定的时间（继电器/电容，见 EXPERIENCE.md 上电过渡态）。
_SETTLE_S = 0.3


def _ensure_src_on_path() -> None:
    """把 `dh1766_control/src` 加进 `sys.path`。

    **为什么必须有这一步**：`dh1766_control` 是 src 布局（包在 `dh1766_control/src/
    dh1766_control/`），只把仓库根放进 `sys.path` 会命中一个**空的命名空间包**，
    `from dh1766_control import DH1766` 报
    `ImportError: cannot import name 'DH1766' from 'dh1766_control' (unknown location)`
    ——"unknown location"就是命名空间包的典型症状，很容易被误读成"库没装"。

    MCP 服务器（`mcp_instruments/server.py`）启动时补过这条路径；**中控是另一个
    进程**，必须自己补。真机实测（2026-11-09）：不补则每台 `psu` 操作都失败
    （`device_error`），而面板上只显示"—"，看不出是路径问题。
    """
    src = Path(__file__).resolve().parents[2] / "dh1766_control" / "src"
    if src.is_dir() and str(src) not in sys.path:
        sys.path.insert(0, str(src))


class PsuDriver(DeviceDriver):
    """DH1766（kind=psu）。"""

    kind = "psu"
    _timeout_ms = 5000

    # ------------------------------------------------------------- 连接
    def _connect(self, resource: str) -> Any:
        # 收尾必须走 DH1766.close()（内含 SYST:LOC 归还面板），所以这里用库自己的
        # VisaClient 构造，而不是 common.VisaClient——两者语义不同，不要混。
        # `VisaClient.__init__` 自己就打开连接（`open_resource`），所以不用再 connect()。
        _ensure_src_on_path()
        from dh1766_control import DH1766
        from dh1766_control.visa import VisaClient

        return DH1766(VisaClient(resource, timeout_ms=self._timeout_ms))

    def _close(self, device: Any) -> None:
        """默认把面板控制权还给现场（`INSTRUMENT_PSU_KEEP_REMOTE=1` 可保留远程态）。"""
        import os

        keep_remote = os.environ.get("INSTRUMENT_PSU_KEEP_REMOTE", "").strip().lower() in (
            "1", "true", "yes", "on")
        try:
            device.close(release_panel=not keep_remote)
        except Exception:                            # noqa: BLE001 关连接失败不掩盖原错
            pass

    # ------------------------------------------------------------- 只读
    def read_state(self) -> dict[str, Any]:
        """只读快照（**不做** `pre_power_check` 的 QUES 查询——那要额外几次往返，
        轮询时会被放大；上电安全检查是独立 op `check`）。"""
        with self.session() as psu:
            return psu.snapshot()

    # ------------------------------------------------------------- 操作
    @op("status", risk="read_only", label="状态总览", panel=True,
        description="三路电压/电流/功率/设定值/保护值/输出状态/模式")
    def _status(self) -> dict[str, Any]:
        return self.read_state()

    @op("check", risk="read_only", label="上电安全检查", panel=True,
        description="模式/带电状态/保护值/QUES 寄存器告警（开输出前先看）")
    def _check(self) -> dict[str, Any]:
        with self.session() as psu:
            check = psu.pre_power_check()
        return {"safe": check.get("safe"), "warnings": list(check.get("warnings") or [])}

    @op("mode", risk="read_only", label="输出模式", panel=True,
        description="NORM/TRAC/SERI/PARA（只读，轻量）")
    def _mode(self) -> dict[str, Any]:
        with self.session() as psu:
            return {"output_mode": psu.output_mode()}

    @op("output", risk="output", confirm=True, label="输出开关", panel=True,
        description="单通道输出开关；开/关都需 confirm，且必须声明当前模式")
    def _output(self, ch: int, on: bool, expect_mode: str,
                confirm: bool = False) -> dict[str, Any]:
        if not confirm:                              # 双保险：总线已拦，驱动再拦
            raise PermissionError("输出开关需要 confirm=true")
        with self.session() as psu:
            psu.set_output(ch, on, expect_mode)
            time.sleep(_SETTLE_S)
            return {
                "output_on": psu.get_output_state(),
                "output_mode": psu.output_mode(),
                "measured_v": psu.measure_voltage_all(),
                "measured_a": psu.measure_current_all(),
            }

    @op("set_mode", risk="config", label="切换输出模式", panel=True,
        description="NORM/TRAC/SERI/PARA；输出必须全关（库内强制），写后回读")
    def _set_mode(self, mode: str) -> dict[str, Any]:
        with self.session() as psu:
            psu.set_output_mode(mode)
            return {"output_mode": psu.output_mode()}

    @op("set_voltage", risk="config", label="设定电压", panel=True,
        description="单通道设定电压（V），写后回读实际值")
    def _set_voltage(self, ch: int, volts: float) -> dict[str, Any]:
        with self.session() as psu:
            psu.set_voltage(ch, volts)
            return {"set_voltage_v": psu.apply_voltage()}

    @op("set_current", risk="config", label="设定电流", panel=True,
        description="单通道设定电流（A），写后回读实际值")
    def _set_current(self, ch: int, amps: float) -> dict[str, Any]:
        with self.session() as psu:
            psu.set_current(ch, amps)
            return {"set_current_a": psu.apply_current()}

    @op("set_ovp", risk="config", label="过压保护", panel=True,
        description="单通道过压保护值（V），写后回读")
    def _set_ovp(self, ch: int, volts: float) -> dict[str, Any]:
        with self.session() as psu:
            psu.set_ovp(ch, volts)
            return {"ovp_v": [psu.get_ovp(i) for i in (1, 2, 3)]}

    @op("set_ocp", risk="config", label="过流保护", panel=True,
        description="单通道过流保护值（A），写后回读")
    def _set_ocp(self, ch: int, amps: float) -> dict[str, Any]:
        with self.session() as psu:
            psu.set_ocp(ch, amps)
            return {"ocp_a": [psu.get_ocp(i) for i in (1, 2, 3)]}

    @op("power_cycle", risk="output", confirm=True, label="上下电循环", panel=True,
        description="关断→延迟→开启→延迟，重复 cycles 次；需 confirm")
    def _power_cycle(self, ch: int, expect_mode: str, cycles: int = 1,
                     off_delay_s: float = 1.0, on_delay_s: float = 1.0,
                     confirm: bool = False) -> dict[str, Any]:
        if not confirm:
            raise PermissionError("上下电循环需要 confirm=true")
        with self.session() as psu:
            return psu.power_cycle(ch, expect_mode, off_delay_s=off_delay_s,
                                   on_delay_s=on_delay_s, cycles=cycles)

    @op("measure", risk="read_only", label="测量值", panel=True,
        description="三路实测电压/电流/功率（只读）")
    def _measure(self) -> dict[str, Any]:
        with self.session() as psu:
            return {
                "measured_v": psu.measure_voltage_all(),
                "measured_a": psu.measure_current_all(),
                "measured_w": psu.measure_power_all(),
            }
