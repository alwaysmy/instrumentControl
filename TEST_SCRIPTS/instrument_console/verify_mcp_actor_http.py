"""真实 streamable-http MCP 的请求级身份验收（只读 PSU 快照，不写输出）。

前置：`mcp_instruments/run_remote.ps1 start`，共享端点默认 8765。
用法：`python TEST_SCRIPTS/instrument_console/verify_mcp_actor_http.py`

两个独立 HTTP client 分别带 `x-dsh-session-id`，调用同一个 compact `instr_call`，
检查返回的 sharing.actor 不被单例进程或连接吞掉。每次运行保存 JSON 证据。
"""
from __future__ import annotations

import argparse
import json
import os
import sys
from datetime import datetime
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))

# JWT/代理环境的 no_proxy 若含 IPv6 方括号，当前 httpx 会把它误解析成 URL；
# 本测试只访问本机，进程内收窄 bypass，不改用户机器配置。
os.environ["NO_PROXY"] = "localhost,127.0.0.1"
os.environ["no_proxy"] = "localhost,127.0.0.1"

from mcp_instruments.client import call_tool  # noqa: E402


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--url", default="http://127.0.0.1:8765/mcp")
    args = parser.parse_args()
    observations = []
    for actor in ("verify-http-actor-A", "verify-http-actor-B"):
        response = call_tool(
            "instr_call", {"op": "psu_status", "args": {}},
            url=args.url, headers={"x-dsh-session-id": actor})
        try:
            payload = json.loads(response["text"])
        except json.JSONDecodeError:
            payload = {"ok": False, "error_type": "protocol", "error": response["text"]}
        actual = (payload.get("sharing") or {}).get("actor") or {}
        observations.append({
            "expected_actor": actor,
            "actual_actor": actual,
            "ok": payload.get("ok") is True and actual.get("id") == actor,
            "error_type": payload.get("error_type"),
            "error": payload.get("error"),
            "resource": payload.get("resource"),
        })
    result = {
        "timestamp": datetime.now().isoformat(timespec="seconds"),
        "url": args.url,
        "operation": "instr_call(psu_status) — read-only",
        "observations": observations,
        "ok": all(item["ok"] for item in observations),
    }
    out_dir = Path(__file__).resolve().parents[2] / "TEST_DATA" / "console"
    out_dir.mkdir(parents=True, exist_ok=True)
    out = out_dir / f"mcp_actor_{datetime.now():%Y%m%d_%H%M%S}.json"
    out.write_text(json.dumps(result, ensure_ascii=False, indent=2), encoding="utf-8")
    print(json.dumps(result, ensure_ascii=False, indent=2))
    print(f"evidence: {out}")
    return 0 if result["ok"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
