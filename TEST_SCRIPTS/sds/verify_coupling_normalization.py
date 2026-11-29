"""SDS 通道耦合回读归一的离线回归（不碰仪器）。

为什么需要它：手册 CN11G §:CHANnel<n>:COUPling 写"返回格式 {AC|DC|GND}"，但真机
（SDS824X HD，fw 4.8.12.1.1.6.5）实测回读是**面板显示串** `D1M`（DC 1MΩ）/ `A1M`。
不归一时控制面板会多出"D1M (设备回读)"这种陌生选项，用户会以为设置没生效。

判据：
* `D*` → DC、`A*` → AC、`G*` → GND（阻抗后缀被忽略）；
* 认不出的字符串**原样返回**，不许伪造成 DC；
* 空串原样返回。

用法：python TEST_SCRIPTS/sds/verify_coupling_normalization.py
"""
from __future__ import annotations

import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))

from sds_control import normalize_coupling  # noqa: E402

CASES = [
    # (设备回读, 期望)
    ("D1M", "DC"),      # 真机实测：DC + 1MΩ
    ("A1M", "AC"),
    ("GND", "GND"),
    ("DC", "DC"),
    ("AC", "AC"),
    ("d1m", "DC"),      # 大小写不敏感
    ("D50", "DC"),      # 50Ω 时阻抗后缀不同，耦合仍是 DC
    ("", ""),
    ("  D1M  ", "DC"),  # 前后空白
    ("WEIRD", "WEIRD"), # 认不出 → 原样，绝不猜
    ("X", "X"),
]

fails = 0
print("=== SDS 耦合回读归一 ===")
for raw, expected in CASES:
    actual = normalize_coupling(raw)
    ok = actual == expected
    fails += 0 if ok else 1
    print(f"  {'PASS' if ok else 'FAIL'}  {raw!r:>12} -> {actual!r}"
          + ("" if ok else f"（期望 {expected!r}）"))

print()
if fails:
    print(f"FAILED {fails} 项")
    raise SystemExit(1)
print(f"PASS 全部通过（{len(CASES)} 项）")
