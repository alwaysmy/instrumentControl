"""Scan the local /24 for LAN instruments and print their identities (read-only).

Uses the project discovery layer: TCP prefilter + multi-protocol *IDN?.
No writes are issued to any device.

Run: python TEST_SCRIPTS/common/scan_lan_instruments_20261116_055100.py [cidr]
"""
import json
import sys
from pathlib import Path

INSTRUMENT_ROOT = json.loads(
    Path(r"D:\MyProjects\AI\instrumentControl\skills\instrument-mcp\config.json").read_text(encoding="utf-8")
)["instrument_control_root"]
sys.path.insert(0, INSTRUMENT_ROOT)

from common import scan_cidr  # noqa: E402

CIDR = sys.argv[1] if len(sys.argv) > 1 else "192.168.31.0/24"

hits = scan_cidr(CIDR, "", timeout_ms=1500)
print(f"==== {len(hits)} device(s) found in {CIDR} ====")
rows = []
for h in hits:
    rows.append(
        {
            "resource": getattr(h, "resource", None),
            "idn": getattr(h, "idn", None),
        }
    )
rows.sort(key=lambda r: str(r.get("resource")))
print(json.dumps(rows, indent=2, ensure_ascii=False))
