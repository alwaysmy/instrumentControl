"""万用表驱动：Keysight 34465A（SCPI）与 HP/Keysight 3458A（**非 SCPI**）。

两者命令体系不同（3458A 用 `ID?` / `ERRSTR?` / `TARM SGL,1`，没有 `*IDN?` 也没有
`SYST:ERR?`），所以是两个驱动类，但对外暴露同一套 op 名（`status` / `measure` /
`configure` / `nplc`），面板因此共用 `dmm` 类规范。

3458A 的两条现场纪律（`AGENTS.md` 四）：

* 必须走 **Keysight VISA 核心 `ktvisa32.dll`**（系统 `visa32.dll` 报
  `VI_ERROR_LIBRARY_NFOUND`）——库已封装，驱动不碰；
* **默认走进程外 worker**（`keysight_3458a.remote.RemoteDMM`）：MCP 进程里别的仪器
  工具用 pyvisa 会把系统 VISA 加载进来，此后 3458A 通路会串味（轻则
  `VI_ERROR_INV_OBJECT`，重则访问违例）。回退进程内用
  `INSTRUMENT_KS3458A_WORKER=0`。
"""
from __future__ import annotations

import os
from typing import Any

from ..core.driver import op
from .base import DeviceDriver

__all__ = ["Dmm3446xDriver", "Dmm3458aDriver"]


class Dmm3446xDriver(DeviceDriver):
    """Keysight 34465A（kind=dmm）。"""

    kind = "dmm"
    _timeout_ms = 20000

    def _connect(self, resource: str) -> Any:
        from keysight_3446x import DMM

        device = DMM(resource)
        device.connect()
        return device

    def read_state(self) -> dict[str, Any]:
        with self.session() as dmm:
            return dmm.snapshot()

    @op("status", risk="read_only", label="状态总览", panel=True,
        description="功能/量程/分辨率/NPLC/错误队列/上次读数")
    def _status(self) -> dict[str, Any]:
        return self.read_state()

    @op("measure", risk="read_only", label="单次测量", panel=True,
        description="按功能测量一次（DCV/ACV/DCI/ACI/RES/FRES/FREQ/PER/CAP…）")
    def _measure(self, function: str) -> dict[str, Any]:
        with self.session() as dmm:
            return {"function": function, "value": dmm.measure(function)}

    @op("configure", risk="config", label="配置测量", panel=True,
        description=":CONF 设定功能/量程/分辨率（不触发测量），写后回读")
    def _configure(self, function: str, range_v: float | None = None,
                   resolution: float | None = None) -> dict[str, Any]:
        with self.session() as dmm:
            dmm.configure(function, range_v=range_v, resolution=resolution)
            return dmm.configuration()

    @op("nplc", risk="config", label="积分时间", panel=True,
        description="电压 DC 积分时间（0.02~100 PLC；越大越慢越准），写后回读")
    def _nplc(self, value: float | None = None) -> dict[str, Any]:
        with self.session() as dmm:
            if value is not None:
                dmm.set_nplc(value)
            return {"nplc": dmm.get_nplc()}


class Dmm3458aDriver(DeviceDriver):
    """HP/Keysight 3458A 八位半（kind=ks3458a，**非 SCPI**）。"""

    kind = "ks3458a"
    _timeout_ms = 30000

    def _connect(self, resource: str) -> Any:
        worker = os.environ.get("INSTRUMENT_KS3458A_WORKER", "1").lower() not in (
            "0", "false", "no")
        device = None
        if worker:
            try:
                from keysight_3458a.remote import RemoteDMM

                device = RemoteDMM(resource, timeout_s=self._timeout_ms / 1000.0,
                                   deadline_s=240.0)
            except Exception:                        # noqa: BLE001 worker 不可用则回退
                device = None
        if device is None:
            from keysight_3458a import DMM3458A

            device = DMM3458A(resource, timeout_s=self._timeout_ms / 1000.0,
                              reset_on_open=False)
        device.connect()
        return device

    def read_state(self) -> dict[str, Any]:
        """3458A **没有** `SYST:ERR?`，错误队列用 `ERRSTR?` 单独读。"""
        with self.session() as dmm:
            state = dmm.state() if hasattr(dmm, "state") else {}
            return {
                "idn": dmm.idn(),
                "state": state,
                "errstr": dmm.error_string(),
                "function": getattr(dmm, "current_range", lambda: None)(),
                "nplc": getattr(dmm, "current_nplc", lambda: None)(),
            }

    @op("status", risk="read_only", label="状态总览", panel=True,
        description="ID/量程/NPLC/ERRSTR（3458A 无 *IDN? 与 SYST:ERR?）")
    def _status(self) -> dict[str, Any]:
        return self.read_state()

    @op("measure", risk="read_only", label="单次测量", panel=True,
        description="DCV 单次读数（`TARM SGL,1`；库已处理 TRIG HOLD）")
    def _measure(self) -> dict[str, Any]:
        with self.session() as dmm:
            dmm.prepare_for_read()
            return {"value": dmm.read_dcv(), "errstr": dmm.error_string()}

    @op("read_avg", risk="read_only", label="平均读数", panel=True,
        description="n 次平均（噪声环境下更稳）")
    def _read_avg(self, n: int = 10) -> dict[str, Any]:
        with self.session() as dmm:
            dmm.prepare_for_read()
            return {"value": dmm.read_avg(n), "n": n, "errstr": dmm.error_string()}

    @op("configure", risk="config", label="配置 DCV", panel=True,
        description="DCV 量程/分辨率（写后 `ERRSTR?` 是设备接受命令的唯一证据）")
    def _configure(self, dcv_range: float | str = 10.0,
                   nplc: float = 10.0) -> dict[str, Any]:
        with self.session() as dmm:
            dmm.configure_dcv(dcv_range=dcv_range, nplc=nplc)
            return {"errstr": dmm.error_string(), "range": dmm.current_range(),
                    "nplc": dmm.current_nplc()}

    @op("prepare", risk="config", label="读前准备", panel=True,
        description="TRIG AUTO + END ALWAYS + INBUF ON（否则 HOLD 时读数永不出数）")
    def _prepare(self) -> dict[str, Any]:
        with self.session() as dmm:
            dmm.prepare_for_read()
            return {"errstr": dmm.error_string()}
