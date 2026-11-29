"""真机只读回归：逐台刷新面板数据，抓"驱动与设备库对不上"这类只有真机才暴露的缺陷。

为什么需要它（写在架构文档「待办」里的那条）：
`fake` 驱动只能证明**规范与面板**对得上，证明不了 `drivers/*.py` 调的库方法名、参数、
返回结构在真实设备库上成立。D9（`dh1766_control` src 布局）/ D10（刷新失败被吞）两条
都是这样被发现的：离线全绿，一接真机就崩。

判据（**只读，不改变任何仪器状态**）：
* PASS  —— 刷新成功，且至少一个字段读到非空值；
* OFFLINE —— 错误类型属于"设备不在/不可达/超时"，如实记录，不算缺陷；
* FAIL —— 其余错误（`spec_invalid` / `internal` / `param_validation` …），这才说明代码有问题。

用法：
    python TEST_SCRIPTS/instrument_console/verify_console_live_devices.py
    python TEST_SCRIPTS/instrument_console/verify_console_live_devices.py --only psu,sds
    python TEST_SCRIPTS/instrument_console/verify_console_live_devices.py --url http://127.0.0.1:8766

留痕：TEST_DATA/console/live_devices_<timestamp>.json
"""
from __future__ import annotations

import argparse
import json
import sys
import time
from datetime import datetime
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))

from instrument_console.client import ConsoleClient, ConsoleUnavailable  # noqa: E402

#: 这些错误类型表示"仪器没接/不在线/超时"，不是代码缺陷。
OFFLINE_TYPES = {
    "connection", "not_reachable", "timeout", "device_busy",
    "unknown_instrument",
}
#: `device_error` 里属于"设备不在/打不开"的 VISA 特征。只有命中这些才判 OFFLINE ——
#: 否则会把真正的驱动缺陷（参数/返回值不对）也当成"仪器没开"，那正是这条回归
#: 要抓的东西，不能放过。`VI_ERROR_RSRC_NFOUND` 同时是 D1（缓存地址过期）的症状。
VISA_OFFLINE_MARKERS = (
    "VI_ERROR_RSRC_NFOUND",
    "VI_ERROR_TMO",
    "VI_ERROR_NLISTENERS",
    "VI_ERROR_RSRC_BUSY",
    "VI_ERROR_IO",
    "VI_ERROR_CONN_LOST",
    "ConnectionError_",
)


def classify(error_type: str | None, message: str = "") -> str:
    if not error_type:
        return "PASS"
    if error_type in OFFLINE_TYPES:
        return "OFFLINE"
    if error_type == "device_error" and any(
            marker in message for marker in VISA_OFFLINE_MARKERS):
        return "OFFLINE"
    return "FAIL"


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--url", default=None, help="中控地址（默认按 service.json 解析）")
    parser.add_argument("--only", default="", help="逗号分隔的仪器 id 子集")
    parser.add_argument("--timeout", type=float, default=45.0, help="单台 HTTP 超时（秒）")
    args = parser.parse_args()

    actor = f"live-regression:{datetime.now():%Y%m%d%H%M%S}"
    client = ConsoleClient(args.url, timeout_s=args.timeout, actor=actor)

    catalog = client.describe(view="all")
    wanted = {item.strip() for item in args.only.split(",") if item.strip()}
    rows: list[dict] = []

    print(f"中控 {args.url or client.base_url} · 目录 {len(catalog.get('instruments') or [])} 台")
    print(f"{'仪器':<10}{'结果':<9}{'耗时':>7}  {'地址/错误'}")
    print("-" * 78)

    for instrument in catalog.get("instruments") or []:
        instrument_id = instrument["id"]
        if wanted and instrument_id not in wanted:
            continue
        started = time.monotonic()
        row: dict = {"instrument": instrument_id, "class": instrument["class"],
                     "label": instrument["label"]}
        try:
            state = client.state(instrument_id, refresh=True, source="system", actor=actor)
            if state.get("ok") is False:
                # 中控把业务失败**返回成 dict 不抛异常**（HTTP 与内嵌两种模式一致），
                # 所以这里要显式判 ok，不能靠异常。
                status = classify(state.get("error_type"),
                                  str(state.get("error") or ""))
                row.update({
                    "result": status,
                    "error_type": state.get("error_type"),
                    "error": state.get("error"),
                    "hint": state.get("hint"),
                })
            else:
                values = state.get("values") or {}
                filled = {k: v for k, v in values.items() if v not in (None, "", [], {})}
                row.update({
                    "result": "PASS" if filled else "FAIL",
                    "error_type": None if filled else "no_value",
                    "nonzero_fields": len(filled),
                    "total_fields": len(values),
                    "empty_fields": sorted(set(values) - set(filled)),
                    "sample": dict(list(filled.items())[:6]),
                    "resource": state.get("resource") or instrument.get("resource"),
                    "health": state.get("health"),
                })
                if not filled:
                    row["error"] = ("刷新成功但所有字段都是空值"
                                    "（规范 read.path 与驱动快照可能不符）")
        except ConsoleUnavailable as error:
            row.update({"result": "OFFLINE", "error_type": "not_reachable",
                        "error": str(error)})
        except Exception as error:                      # noqa: BLE001
            row.update({
                "result": "FAIL",
                "error_type": type(error).__name__,
                "error": str(error),
            })
        row["seconds"] = round(time.monotonic() - started, 2)
        rows.append(row)
        detail = row.get("error") or row.get("resource") or ""
        print(f"{instrument_id:<10}{row['result']:<9}{row['seconds']:>6.1f}s  "
              f"{str(detail)[:44]}")

    counts = {key: sum(1 for row in rows if row["result"] == key)
              for key in ("PASS", "OFFLINE", "FAIL")}
    result = {
        "timestamp": datetime.now().isoformat(timespec="seconds"),
        "console": args.url or client.base_url,
        "actor": actor,
        "mode": "read-only (refresh + snapshot)",
        "counts": counts,
        "instruments": rows,
    }
    out_dir = ROOT / "TEST_DATA" / "console"
    out_dir.mkdir(parents=True, exist_ok=True)
    out = out_dir / f"live_devices_{datetime.now():%Y%m%d_%H%M%S}.json"
    out.write_text(json.dumps(result, ensure_ascii=False, indent=2), encoding="utf-8")

    print("-" * 78)
    print(f"PASS {counts['PASS']} · OFFLINE {counts['OFFLINE']} · FAIL {counts['FAIL']}")
    print(f"留痕：{out}")
    for row in rows:
        if row["result"] == "FAIL":
            print(f"\n[FAIL] {row['instrument']}: {row.get('error_type')} — {row.get('error')}")
            if row.get("empty_fields"):
                print(f"       空字段：{row['empty_fields']}")
    return 0 if counts["FAIL"] == 0 else 1


if __name__ == "__main__":
    raise SystemExit(main())
