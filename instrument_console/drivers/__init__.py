"""驱动注册表——**仪器接入清单**（唯一需要改的地方）。

新增一台仪器：
    1. 在 `spec/instruments/<id>.json` 写实例规范（选一个已有的类）；
    2. 若品类是新的，在 `spec/classes/<class>.json` 写类规范；
    3. 若这台仪器的命令体系还没有驱动，在这里加一个驱动类并 `register_driver`
       （已有驱动能复用就不必写代码——例如第二台 SDS 只要第 1 步）。

驱动名是**实例规范里的 `driver` 字段**，与仪器 id 解耦：同一份驱动可以服务多台
同型仪器（`sds` 驱动给 `sds` 与将来的 `sds2` 用）。

注意：本模块**只做注册**，真正的设备库 import 全部发生在驱动方法的函数体内
（`_connect` 里），所以导入本模块不会拉起 pyvisa——`verify_console_layering.py`
会断言"导入 instrument_console.drivers 不引入 pyvisa"。
"""
from __future__ import annotations

from ..core.driver import DRIVERS, register_driver
from .base import DeviceDriver
from .calibrator import EmoeDriver
from .dmm import Dmm3446xDriver, Dmm3458aDriver
from .fake import FakeDriver, reset_fake
from .psu import PsuDriver
from .scope_rigol import DhoDriver, MhoDriver
from .scope_sds import SdsDriver
from .signal_source import Dg832Driver, SdgDriver

__all__ = [
    "DRIVERS",
    "DeviceDriver",
    "Dg832Driver",
    "DhoDriver",
    "Dmm3446xDriver",
    "Dmm3458aDriver",
    "EmoeDriver",
    "FakeDriver",
    "MhoDriver",
    "PsuDriver",
    "SdgDriver",
    "SdsDriver",
    "register_all",
    "reset_fake",
]

#: 驱动名 -> 驱动类。**按驱动名（= 实例规范的 driver 字段）注册**。
_REGISTRATIONS: tuple[tuple[str, type], ...] = (
    ("psu", PsuDriver),
    ("sds", SdsDriver),
    ("dho", DhoDriver),
    ("mho", MhoDriver),
    ("sdg", SdgDriver),
    ("dg832", Dg832Driver),
    ("dmm3446x", Dmm3446xDriver),
    ("dmm3458a", Dmm3458aDriver),
    ("emoe", EmoeDriver),
    ("fake", FakeDriver),
)


def register_all() -> dict[str, type]:
    """幂等注册（重复调用不会报错，便于测试之间重置）。"""
    for name, cls in _REGISTRATIONS:
        if DRIVERS.get(name) is not cls:
            register_driver(name, cls)
    return dict(DRIVERS)


register_all()
