"""分层边界离线断言 —— **"解耦"这件事必须可测**。

用法：`python TEST_SCRIPTS/instrument_console/verify_console_layering.py`

判据（每一层只能依赖它下面的层）：

    L3  server/      HTTP/JSON + SSE + 静态 UI
    L2  core/        规范/操作目录/总线/轮询/上下文
    L1  drivers/     每台仪器的驱动
    L0  spec/        纯数据（JSON）

为什么要在**子进程**里 import：本仓库的 MCP 服务器会 `import pyvisa`、加载 VISA
运行时、甚至把 `sys.stdout` 重定向。同一个进程里先 import 过设备库，再断言
"core 没有牵入 pyvisa" 就是自欺欺人（`sys.modules` 里已经有了）。子进程从零
开始，`sys.modules` 才能当作真实证据——这条与 `verify_broker_offline.py` 同一
个做法，不是巧合。
"""
from __future__ import annotations

import json
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
FAILS: list[str] = []

#: 设备库（L1 才允许 import）。
DEVICE_LIBS = (
    "sds_control", "sdg_control", "dho_control", "mho_control", "rigol_scope",
    "dh1766_control", "dg832_control", "keysight_3446x", "keysight_3458a",
    "emoe_control",
)
#: 传输/协议层（L3 才允许 import）。
TRANSPORT_MODULES = ("http.server", "socketserver", "fastmcp", "mcp", "pyvisa")
#: 标准库白名单之外**不允许**出现在 core 里的第三方包。
THIRD_PARTY = ("numpy", "yaml", "psutil", "requests", "httpx", "pydantic")


def check(cond: bool, message: str, detail: str = "") -> None:
    if not cond:
        FAILS.append(message)
        print(f"  FAIL {message}" + (f"  — {detail}" if detail else ""))
    else:
        print(f"  ok   {message}" + (f"  — {detail}" if detail else ""))


PROBE = r"""
import json, sys
sys.path.insert(0, {root!r})
module = {module!r}
import importlib
importlib.import_module(module)
forbidden = {forbidden!r}
hits = sorted(name for name in sys.modules
              if any(name == bad or name.startswith(bad + ".") for bad in forbidden))
print(json.dumps({{"hits": hits, "count": len(sys.modules)}}))
"""


def probe(module: str, forbidden: tuple[str, ...]) -> dict:
    script = PROBE.format(root=str(ROOT), module=module, forbidden=forbidden)
    proc = subprocess.run([sys.executable, "-c", script], capture_output=True,
                          text=True, encoding="utf-8", timeout=120)
    if proc.returncode != 0:
        return {"error": (proc.stderr or proc.stdout or "").strip()[-1200:]}
    try:
        return json.loads(proc.stdout.strip().splitlines()[-1])
    except (IndexError, json.JSONDecodeError):
        return {"error": f"probe 输出无法解析：{proc.stdout[:400]!r}"}


def main() -> int:
    print("[1] core/ 只依赖标准库")
    result = probe("instrument_console.core",
                   DEVICE_LIBS + TRANSPORT_MODULES + THIRD_PARTY)
    if "error" in result:
        check(False, "core 可以独立 import", result["error"])
    else:
        check(not result["hits"], "core 不牵入设备库 / 传输层 / 第三方包",
              f"被牵入：{result['hits']}（共 {result['count']} 个模块）")

    print("\n[2] core/ 不 import HTTP")
    result = probe("instrument_console.core", ("http", "socketserver", "urllib.request",
                                               "asyncio", "ssl"))
    if "error" in result:
        check(False, "core import 成功", result["error"])
    else:
        check(not result["hits"], "core 没有 HTTP 依赖（换传输不用改 core）",
              str(result["hits"]))

    print("\n[3] drivers/ 允许 import 设备库，但不 import HTTP")
    result = probe("instrument_console.drivers", ("http.server", "socketserver",
                                                  "fastmcp", "mcp"))
    if "error" in result:
        check(False, "drivers 可以独立 import", result["error"])
    else:
        check(not result["hits"], "drivers 不 import 传输层",
              str(result["hits"]))

    print("\n[4] spec/ 是纯数据（没有 .py 模块）")
    spec_dir = ROOT / "instrument_console" / "spec"
    py_files = sorted(path.name for path in spec_dir.rglob("*.py"))
    check(py_files in ([], ["__init__.py"]),
          "spec 目录里没有可执行代码（除 __init__）", str(py_files))
    json_files = sorted(path.relative_to(spec_dir).as_posix()
                        for path in spec_dir.rglob("*.json"))
    check(len(json_files) >= 18, "规范文件齐全（≥9 类 + ≥10 实例）",
          f"{len(json_files)} 个")

    print("\n[5] 服务端可以独立 import（含静态 UI 路径解析）")
    result = probe("instrument_console.server", ())
    if "error" in result:
        check(False, "server 可以独立 import", result["error"])
    else:
        check(True, "server 可以独立 import", f"{result['count']} 个模块")

    print("\n[6] 客户端不依赖 pyvisa（脚本化调用要能在没装 VISA 的机器上跑）")
    result = probe("instrument_console.client", ("pyvisa",) + DEVICE_LIBS)
    if "error" in result:
        check(False, "client 可以独立 import", result["error"])
    else:
        check(not result["hits"], "client 不牵入设备库 / pyvisa", str(result["hits"]))

    print("\n[7] MCP 桥接不牵入 MCP 框架（它只是 HTTP 客户端）")
    result = probe("mcp_instruments.console_bridge", ("mcp", "fastmcp", "pyvisa"))
    if "error" in result:
        check(False, "console_bridge 可以独立 import", result["error"])
    else:
        check(not result["hits"], "console_bridge 只依赖标准库",
              str(result["hits"]))

    print()
    if FAILS:
        print(f"FAILED {len(FAILS)} 项")
        for item in FAILS:
            print(f"  - {item}")
        return 1
    print("PASS 全部通过")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
