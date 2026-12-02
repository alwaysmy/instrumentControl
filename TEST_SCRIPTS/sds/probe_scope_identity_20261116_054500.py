"""Read-only identity probe for registered oscilloscopes.

Prints resolved resource plus *IDN? for each known scope kind.
No device state is changed (query only).

Run: python TEST_SCRIPTS/sds/probe_scope_identity_20261116_054500.py
"""
import json
import sys
from pathlib import Path

INSTRUMENT_ROOT = json.loads(
    Path(r"D:\MyProjects\AI\instrumentControl\skills\instrument-mcp\config.json").read_text(encoding="utf-8")
)["instrument_control_root"]
sys.path.insert(0, INSTRUMENT_ROOT)

from common import resolve  # noqa: E402


def probe(kind: str) -> None:
    try:
        res = resolve(kind)
    except Exception as exc:  # noqa: BLE001
        print(f"[{kind}] resolve failed: {type(exc).__name__}: {exc}")
        return
    print(f"[{kind}] resource = {res}")
    try:
        if kind == "sds":
            from sds_control import SDS

            scope = SDS(resource=res, timeout_ms=8000)
        elif kind == "dho":
            from dho_control import DHO

            scope = DHO(resource=res, timeout_ms=8000)
        elif kind == "mho":
            from mho_control import MHO

            scope = MHO(resource=res, timeout_ms=8000)
        else:
            print(f"[{kind}] unsupported kind")
            return
        with scope:
            print(f"[{kind}] IDN = {scope.idn()}")
    except Exception as exc:  # noqa: BLE001
        print(f"[{kind}] connect/query failed: {type(exc).__name__}: {exc}")


if __name__ == "__main__":
    for k in ("sds", "dho", "mho"):
        probe(k)
