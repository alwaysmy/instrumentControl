"""假驱动——**离线测试与 UI 开发用**（不碰任何真实设备）。

为什么放在产品代码里而不是测试目录：中控的 UI、轮询、上下文注入、MCP 桥接都要
在**没有仪器**的机器上可测（CI、别人的笔记本、会议室）。一个内建的假驱动让
`INSTRUMENT_CONSOLE_FAKE=1` 就能起一个完整面板，比让每个测试各自写桩更容易
保持"测试跑的就是产品那条路径"。

状态是**模块级**的（驱动每次调用都新建实例，状态不能挂在实例上）。
"""
from __future__ import annotations

import copy
import time
from typing import Any, Mapping

from ..core.driver import BaseDriver, op
from ..core.errors import ConsoleError

__all__ = ["FakeDriver", "FAKE_STATE", "reset_fake", "fail_next"]

#: 仪器 id -> 模拟状态。
FAKE_STATE: dict[str, dict[str, Any]] = {}

#: 仪器 id -> 剩余"下一次操作抛错"的次数（测错误分支）。
_FAIL_NEXT: dict[str, int] = {}

_DEFAULTS: dict[str, Any] = {
    "idn": "FakeDriver,SimulatedInstrument,00000001,1.0",
    "output_on": [False, False, False],
    "set_voltage_v": [0.0, 0.0, 0.0],
    "set_current_a": [0.5, 0.5, 0.5],
    "measure_voltage_v": [0.0, 0.0, 0.0],
    "measure_current_a": [0.0, 0.0, 0.0],
    "output_mode": "NORM",
    "channels": {
        "ch1": {"display": True, "scale_v_div": 1.0, "offset_v": 0.0,
                "coupling": "DC"},
        "ch2": {"display": True, "scale_v_div": 1.0, "offset_v": 0.0,
                "coupling": "DC"},
    },
    "timebase_scale_s_div": 1e-3,
    "trigger_mode": "AUTO",
    "edge_source": "C1",
    "edge_level_v": 0.0,
}


def _state(instrument: str) -> dict[str, Any]:
    if instrument not in FAKE_STATE:
        FAKE_STATE[instrument] = copy.deepcopy(_DEFAULTS)
    return FAKE_STATE[instrument]


def reset_fake() -> None:
    """清空所有模拟状态（测试之间必须调用）。"""
    FAKE_STATE.clear()
    _FAIL_NEXT.clear()


def fail_next(instrument: str, times: int = 1) -> None:
    """让该仪器的下一次操作抛错（测错误路径/断路器）。"""
    _FAIL_NEXT[instrument] = max(0, int(times))


class FakeDriver(BaseDriver):
    """内存驱动：行为与真实驱动同构（含 confirm 门与回读）。"""

    kind = "fake"

    # ------------------------------------------------------------- 只读
    def read_state(self) -> dict[str, Any]:
        self._maybe_fail("read_state")
        state = _state(self.instrument_id)
        state["measured_at"] = time.time()
        return copy.deepcopy(state)

    # ------------------------------------------------------------- 操作
    @op("status", risk="read_only", label="状态总览", panel=True,
        description="模拟仪器全量状态")
    def _status(self) -> dict[str, Any]:
        return self.read_state()

    @op("output", risk="output", confirm=True, label="输出开关", panel=True,
        description="模拟输出开关（需 confirm）")
    def _output(self, ch: int, on: bool, expect_mode: str = "NORM",
                confirm: bool = False) -> dict[str, Any]:
        if not confirm:
            raise PermissionError("输出开关需要 confirm=true")
        self._maybe_fail("output")
        state = _state(self.instrument_id)
        if expect_mode != state["output_mode"]:
            raise ConsoleError(
                f"声明的模式 {expect_mode!r} 与实际 {state['output_mode']!r} 不符",
                hint="先 psu_status 查当前模式。",
            )
        flags = list(state["output_on"])
        flags[ch - 1] = bool(on)
        state["output_on"] = flags
        return {"output_on": flags}

    @op("set_voltage", risk="config", label="设定电压", panel=True,
        description="模拟设定电压（写后回读）")
    def _set_voltage(self, ch: int, volts: float) -> dict[str, Any]:
        self._maybe_fail("set_voltage")
        if not (-60.0 <= volts <= 60.0):
            raise ValueError(f"电压 {volts} V 超出量程")
        state = _state(self.instrument_id)
        values = list(state["set_voltage_v"])
        values[ch - 1] = float(volts)
        state["set_voltage_v"] = values
        return {"set_voltage_v": values}

    @op("channel", risk="config", label="通道设置", panel=True,
        description="模拟示波器通道档位/偏置")
    def _channel(self, ch: int, scale: float | None = None,
                 offset: float | None = None) -> dict[str, Any]:
        self._maybe_fail("channel")
        state = _state(self.instrument_id)
        chan = state["channels"][f"ch{ch}"]
        if scale is not None:
            chan["scale_v_div"] = float(scale)
        if offset is not None:
            chan["offset_v"] = float(offset)
        return dict(chan)

    @op("acquire", risk="config", label="采集控制", panel=True,
        description="模拟 run/stop")
    def _acquire(self, action: str) -> dict[str, Any]:
        self._maybe_fail("acquire")
        state = _state(self.instrument_id)
        state["trigger_mode"] = "STOP" if action == "stop" else "AUTO"
        return {"trigger_mode": state["trigger_mode"]}

    @op("screenshot", risk="read_only", label="截图", panel=True,
        description="模拟截图（返回伪路径）")
    def _screenshot(self, save_path: str | None = None) -> dict[str, Any]:
        self._maybe_fail("screenshot")
        return {"path": save_path or "<fake>.png", "bytes": 0, "simulated": True}

    # ------------------------------------------------------------- 内部
    def _maybe_fail(self, where: str) -> None:
        remaining = _FAIL_NEXT.get(self.instrument_id, 0)
        if remaining > 0:
            _FAIL_NEXT[self.instrument_id] = remaining - 1
            raise ConsoleError(
                f"模拟失败（{where}）",
                hint="这是 FakeDriver 的注入故障，不是真实设备问题。",
                details={"where": where},
            )


def update_fake(instrument: str, **changes: Any) -> Mapping[str, Any]:
    """测试里直接改模拟状态（模拟"人类在面板上动了设备"）。"""
    state = _state(instrument)
    state.update(changes)
    return state
