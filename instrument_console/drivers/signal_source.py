"""信号源驱动：Siglent SDG2000X 与 RIGOL DG800 系列（DG832 基准）。

两者命令形式完全不同（SDG 用 `:BSWV` **键值对**；DG 用 `:APPL` **逗号模板**），
所以是两个驱动类，但对外暴露同一套 op 名（`output` / `set_wave` / `basic_wave` /
`counter`），面板因此可以共用同一个 `signal_source` 类规范。

安全语义（继承自设备库，不许绕过）：

* **SDG：输出开关必须声明负载**（`expect_load` = HZ | 50）。50Ω 下实际幅度减半，
  声明错了就会拿错幅度做实验。
* **DG832：开输出前必须已开电压保护**（库内联锁 `protect_required`），
  设幅度/偏移前同样。
"""
from __future__ import annotations

from typing import Any

from ..core.driver import op
from .base import DeviceDriver

__all__ = ["SdgDriver", "Dg832Driver"]


class SdgDriver(DeviceDriver):
    """Siglent SDG2000X（kind=sdg）。"""

    kind = "sdg"
    _timeout_ms = 5000

    def _connect(self, resource: str) -> Any:
        from sdg_control import SDG

        device = SDG(resource)
        device.connect()
        return device

    def read_state(self) -> dict[str, Any]:
        with self.session() as src:
            return src.snapshot()

    @op("status", risk="read_only", label="状态总览", panel=True,
        description="两路输出状态 + 基础波形 + 调制 + 错误队列")
    def _status(self) -> dict[str, Any]:
        return self.read_state()

    @op("set_wave", risk="config", label="波形设置", panel=True,
        description="基础波形键值对（WVTP/FRQ/AMP/OFF/PHAS），写后回读")
    def _set_wave(self, ch: int, wvtp: str | None = None, freq_hz: float | None = None,
                  amp_v: float | None = None, offset_v: float | None = None,
                  phase_deg: float | None = None) -> dict[str, Any]:
        params: dict[str, Any] = {}
        if wvtp is not None:
            params["WVTP"] = wvtp.upper()
        if freq_hz is not None:
            params["FRQ"] = f"{freq_hz}HZ"
        if amp_v is not None:
            params["AMP"] = f"{amp_v}V"
        if offset_v is not None:
            params["OFST"] = f"{offset_v}V"
        if phase_deg is not None:
            params["PHSE"] = f"{phase_deg}"
        with self.session() as src:
            if params:
                src.set_basic_wave(ch, **params)
            return src.basic_wave(ch)

    @op("output", risk="output", confirm=True, label="输出开关", panel=True,
        description="开/关都需 confirm，且必须声明负载（HZ 高阻 / 50 欧）")
    def _output(self, ch: int, on: bool, expect_load: str,
                confirm: bool = False) -> dict[str, Any]:
        if not confirm:
            raise PermissionError("输出开关需要 confirm=true")
        with self.session() as src:
            src.set_output(ch, on, expect_load)
            return {"output": src.output_state(ch), "wave": src.basic_wave(ch)}

    @op("counter", risk="config", label="频率计", panel=True,
        description="FCNT 频率计开关（SDG2000X 用 FCNT；改状态故属 config）")
    def _counter(self, on: bool | None = None) -> dict[str, Any]:
        with self.session() as src:
            return {"counter": src.counter(on)}

    @op("snapshot", risk="read_only", label="全量快照", panel=False,
        description="两路完整配置（供脚本/离线分析）")
    def _snapshot(self) -> dict[str, Any]:
        return self.read_state()


class Dg832Driver(DeviceDriver):
    """RIGOL DG800 系列（DG832 基准，kind=dg）。"""

    kind = "dg"
    _timeout_ms = 5000

    def _connect(self, resource: str) -> Any:
        from dg832_control import DG832

        device = DG832(resource=resource)
        device.connect()
        return device

    def read_state(self) -> dict[str, Any]:
        with self.session() as src:
            return src.status()

    @op("status", risk="read_only", label="状态总览", panel=True,
        description="两路输出 + 波形 + 电压保护 + 负载")
    def _status(self) -> dict[str, Any]:
        return self.read_state()

    @op("set_wave", risk="config", label="波形设置", panel=True,
        description="快速设波形（省略参数保持当前值，不从默认值重置）")
    def _set_wave(self, ch: int, shape: str, freq: float | None = None,
                  amp: float | None = None, offset: float | None = None,
                  phase: float | None = None) -> dict[str, Any]:
        with self.session() as src:
            src.set_wave(ch, shape, freq=freq, amp=amp, offset=offset, phase=phase)
            return src.get_wave_config(ch)

    @op("set_load", risk="config", label="负载阻抗", panel=True,
        description="设置负载（高阻/50Ω）；写后检测设备对幅度/偏移的自动调整")
    def _set_load(self, ch: int, ohms: float | None = None) -> dict[str, Any]:
        with self.session() as src:
            result = src.set_load(ch, ohms)
            return {"load": result, "wave": src.get_wave_config(ch)}

    @op("protect", risk="config", label="电压保护", panel=True,
        description="幅度/输出前必须先设有效保护（库内联锁）")
    def _protect(self, ch: int, high: float | None = None,
                 low: float | None = None) -> dict[str, Any]:
        with self.session() as src:
            if high is not None or low is not None:
                src.set_voltage_limit(ch, high=high, low=low)
            return {"protect": src.get_voltage_limit(ch)}

    @op("output", risk="output", confirm=True, label="输出开关", panel=True,
        description="开/关都需 confirm；开输出前必须已有有效电压保护")
    def _output(self, ch: int, on: bool, confirm: bool = False) -> dict[str, Any]:
        if not confirm:
            raise PermissionError("输出开关需要 confirm=true")
        with self.session() as src:
            raw = src.output(ch, on)
            return {"raw": raw, "wave": src.get_wave_config(ch)}

    @op("counter", risk="config", label="频率计", panel=True,
        description="频率计开关/读数")
    def _counter(self, on: bool | None = None) -> dict[str, Any]:
        with self.session() as src:
            if on is not None:
                src.counter_on(on)
            return {"measure": src.counter_measure()}
