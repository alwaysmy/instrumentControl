"""离线自检：规范加载 + 目录推导 + 假驱动全链路。

用法：`python TEST_SCRIPTS/instrument_console/verify_console_spec.py`
"""
from __future__ import annotations

import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))

from instrument_console import drivers  # noqa: E402
from instrument_console.core.spec import load_all  # noqa: E402

FAILS: list[str] = []


def check(cond: bool, message: str) -> None:
    if not cond:
        FAILS.append(message)
        print(f"  FAIL {message}")


def main() -> int:
    classes, insts, catalog = load_all(driver_lookup=drivers.DRIVERS.__getitem__,
                                      force_enable=("fake",))
    print(f"classes={len(classes)} instruments={len(insts)} ops={len(catalog)}")

    print("\n[1] 每个实例至少有一个 panel 可用操作")
    for inst_id, inst in sorted(insts.items()):
        if not inst.enabled:
            continue
        ops = catalog.for_instrument(inst_id)
        check(bool(ops), f"{inst_id} 没有任何操作")
        print(f"  {inst_id:10s} class={inst.klass:18s} ops={len(ops):2d} "
              f"panel={len(catalog.panel_ops(inst_id)):2d}")

    print("\n[2] 每个类字段都能从假驱动快照取到值")
    from instrument_console.core.bus import CommandBus
    from instrument_console.core.snapshot import StateStore
    from instrument_console.drivers import fake as fake_mod

    fake_mod.reset_fake()
    # 只保留 fake 实例，避免连真实设备
    fake_insts = {k: v for k, v in insts.items() if v.driver == "fake"}
    bus = CommandBus({c: classes[c] for c in {i.klass for i in fake_insts.values()}},
                     fake_insts, catalog, StateStore())
    flat = bus.refresh("fake")
    print(f"  fake 字段值: {flat}")
    for key, value in flat.items():
        check(not (isinstance(value, str) and value.startswith("<spec error")),
              f"字段 {key} 取值失败：{value}")

    print("\n[3] 写字段走总线（含 confirm + expect_mode 模板）")
    result = bus.write_field("fake", "ch1.voltage_v", 12.0, source="human")
    check(result.ok, f"写电压失败：{result.error}")
    check(result.state_after is not None and
          abs(float(result.state_after.get("ch1.voltage_v") or 0) - 12.0) < 1e-9,
          f"写后回读不对：{result.state_after}")
    print(f"  写电压 ok={result.ok} changes={result.changes}")

    print("\n[4] 危险操作必须有 confirm")
    result = bus.execute("fake", "fake.output", {"ch": 1, "on": True,
                                                 "expect_mode": "NORM"})
    check(not result.ok and result.error_type == "confirm_required",
          f"未拦截缺 confirm 的输出开关：{result.error_type}")
    print(f"  缺 confirm → {result.error_type}")

    print("\n[5] 未知参数必须拒绝（防拼错参数名被静默忽略）")
    result = bus.execute("fake", "fake.set_voltage", {"ch": 1, "volt": 1.0})
    check(not result.ok and result.error_type == "param_validation",
          f"未拦截未知参数：{result.error_type}")
    print(f"  未知参数 → {result.error_type}")

    print("\n[6] 操作 id 必须带仪器前缀")
    result = bus.execute("fake", "psu.output", {"ch": 1, "on": True,
                                                "expect_mode": "NORM",
                                                "confirm": True})
    check(not result.ok, "跨仪器操作未被拒绝")
    print(f"  跨仪器 → {result.error_type}: {result.error}")

    print("\n[7] 实例展示覆盖不改变读写契约")
    from dataclasses import replace
    from instrument_console.core.spec import effective_fields

    legacy_psu = replace(insts["psu"], field_overrides={
        "ch1.voltage_v": {"decimals": 3, "format": "fixed"},
    })
    overridden = {f.key: f for f in effective_fields(legacy_psu, classes[legacy_psu.klass])}
    original = {f.key: f for f in effective_fields(insts["psu"], classes[insts["psu"].klass])}
    changed = overridden["ch1.voltage_v"]
    check(changed.decimals == 3 and changed.format == "fixed",
          f"DH1766-1A 三位小数覆盖未生效：{changed.decimals}/{changed.format}")
    check(changed.read == original["ch1.voltage_v"].read and
          changed.write == original["ch1.voltage_v"].write,
          "实例展示覆盖意外改变了 read/write")
    check(all(f.format == "fixed" and f.decimals == 4
              for key, f in original.items() if f.decimals is not None),
          "DH1766-2 默认四位小数/尾零显示不完整")

    print()
    if FAILS:
        print(f"FAILED {len(FAILS)} 项")
        return 1
    print("PASS 全部通过")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
