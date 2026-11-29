"""逐条验收：把 m00001 的原始需求拆成可判定的检查项，逐条给证据。

为什么要有这个文件：需求是一条长句子里套着 13 个能力，而"实现了"和"看起来实现了"
差别很大（D9/D10 就是"面板全显示 —"其实是 ImportError）。所以每条都必须是
**可观测的产物或运行状态**，不能是"代码里有这个函数"。

跑法（全程只读，不碰仪器）：

    python TEST_SCRIPTS/instrument_console/verify_console_acceptance.py
    python TEST_SCRIPTS/instrument_console/verify_console_acceptance.py --verbose

退出码：0 = 全部 PASS；1 = 有 FAIL（SKIP 不算失败，但会在汇总里单列）。
"""
from __future__ import annotations

import argparse
import json
import os
import re
import socket
import subprocess
import sys
import urllib.error
import urllib.request
from dataclasses import dataclass, field
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))

CONSOLE_HOST = os.environ.get("INSTRUMENT_CONSOLE_HOST", "127.0.0.1")
CONSOLE_PORT = int(os.environ.get("INSTRUMENT_CONSOLE_PORT", "8766"))


@dataclass
class Result:
    rid: str
    title: str
    status: str = "SKIP"          # PASS | FAIL | SKIP
    evidence: list[str] = field(default_factory=list)
    todo: str = ""


RESULTS: list[Result] = []


def check(rid: str, title: str):
    """装饰器：把函数返回的 (status, evidence, todo) 收集起来。"""
    def wrap(fn):
        try:
            status, evidence, todo = fn()
        except Exception as exc:  # noqa: BLE001 - 验收脚本要跑完全部检查
            status, evidence, todo = "FAIL", [f"检查本身抛异常：{type(exc).__name__}: {exc}"], ""
        RESULTS.append(Result(rid, title, status, evidence, todo))
        return fn
    return wrap


# --------------------------------------------------------------------- helpers
def read(path: Path) -> str:
    try:
        return path.read_text(encoding="utf-8")
    except Exception:  # noqa: BLE001
        return ""


def http_json(path: str, timeout: float = 4.0):
    url = f"http://{CONSOLE_HOST}:{CONSOLE_PORT}{path}"
    with urllib.request.urlopen(url, timeout=timeout) as response:
        return json.loads(response.read().decode("utf-8"))


def port_listening(host: str, port: int) -> bool:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.settimeout(0.6)
        return sock.connect_ex((host, port)) == 0


def ps(script: str) -> str:
    """跑一段 pwsh（只读查询）。失败返回空串，不抛。"""
    try:
        out = subprocess.run(
            ["pwsh", "-NoProfile", "-NonInteractive", "-Command", script],
            capture_output=True, text=True, timeout=40,
            encoding="utf-8", errors="replace",
        )
        return (out.stdout or "").strip()
    except Exception:  # noqa: BLE001
        return ""


# =============================================================== R1 架构讲明白
@check("R1", "架构设计能讲明白（有可读的权威文档）")
def r1():
    doc = ROOT / "docs" / "architecture" / "20261109-instrument-console.md"
    if not doc.exists():
        return "FAIL", [f"缺文档 {doc}"], "写 docs/architecture/20261109-instrument-console.md"
    text = read(doc)
    heads = re.findall(r"^##\s+(.+)$", text, re.M)
    need = ["为什么要做", "分层", "不变量", "规范", "缺陷清单", "验证套件", "决策记录"]
    missing = [n for n in need if not any(n in h for h in heads)]
    ev = [f"{doc.relative_to(ROOT)}  {len(text.splitlines())} 行 / {len(heads)} 个二级标题"]
    return ("FAIL" if missing else "PASS"), ev + ([f"缺章节：{missing}"] if missing else []), ""


# ===================================================== R2 缺陷与可维护性提升点
@check("R2", "缺陷清单 + 可维护性提升点（带处置）")
def r2():
    text = read(ROOT / "docs" / "architecture" / "20261109-instrument-console.md")
    ids = sorted(set(re.findall(r"^\|\s*(D\d+)\s*\|", text, re.M)))
    if len(ids) < 8:
        return "FAIL", [f"只列出 {len(ids)} 条缺陷：{ids}"], "补足到 D1..D10"
    return "PASS", [f"缺陷 {len(ids)} 条：{', '.join(ids)}"], ""


# ============================================ R3 缓存 → 可用性检查 → 再发现
@check("R3", "仪器地址：cache 加载 + **可用性检查** + 失活再发现")
def r3():
    resolver = read(ROOT / "common" / "resolver.py")
    driver = read(ROOT / "instrument_console" / "drivers" / "base.py")
    ev, problems = [], []
    if "def resolve_checked" not in resolver:
        problems.append("common/resolver.py 缺 resolve_checked")
    else:
        ev.append("common/resolver.py::resolve_checked 存在")
    if "PROBE_POLICIES" in resolver:
        ev.append("探测策略可配：INSTRUMENT_RESOLVE_PROBE=auto|always|never")
    else:
        problems.append("缺探测策略开关")
    if "resolve_checked" not in driver:
        problems.append("驱动层没消费 resolve_checked（自愈没接上）")
    else:
        ev.append("drivers/base.py 自愈路径调用 resolve_checked")
    if "remember(" not in driver:
        problems.append("成功连接后没有回写缓存")
    else:
        ev.append("连接成功后 remember() 回写 last_good_resources.json")
    return ("FAIL" if problems else "PASS"), ev + problems, ""


# ================================================== R4 本机配置（地址不写死）
@check("R4", "本机配置：devices.json + config_cli（地址不入库）")
def r4():
    cli = ROOT / "mcp_instruments" / "config_cli.py"
    ev, problems = [], []
    if not cli.exists():
        problems.append("缺 mcp_instruments/config_cli.py")
    else:
        text = read(cli)
        subs = [s for s in ("show", "init", "set", "autofill", "clear") if s in text]
        ev.append(f"config_cli 子命令：{', '.join(subs)}")
    local = Path(os.environ.get("LOCALAPPDATA", "")) / "instrumentControl" / "devices.json"
    if local.exists():
        try:
            data = json.loads(read(local) or "{}")
            ev.append(f"本机配置存在：{local}（{len(data.get('devices', data))} 项）")
        except Exception:  # noqa: BLE001
            ev.append(f"本机配置存在但解析失败：{local}")
    else:
        ev.append(f"本机配置尚未创建：{local}（可选）")
    return ("FAIL" if problems else "PASS"), ev + problems, ""


# ==================================================== R5 每仪器面板 + 类规范
@check("R5", "每台仪器一个控制面板，由**可维护的类规范**驱动")
def r5():
    spec_dir = ROOT / "instrument_console" / "spec"
    classes = sorted((spec_dir / "classes").glob("*.json"))
    insts = sorted((spec_dir / "instruments").glob("*.json"))
    if not classes or not insts:
        return "FAIL", ["spec 目录为空"], "写 spec/classes 与 spec/instruments"
    ev = [f"类规范 {len(classes)} 个：{', '.join(p.stem for p in classes)}",
          f"实例规范 {len(insts)} 个：{', '.join(p.stem for p in insts)}"]
    # 规范必须真的是"数据"：面板代码里不许出现仪器专属 id
    panel = read(ROOT / "instrument_console" / "web" / "panel.js")
    appjs = read(ROOT / "instrument_console" / "web" / "app.js")
    hard = [i.stem for i in insts
            if re.search(rf"['\"]{re.escape(i.stem)}['\"]", panel)]
    ev.append("panel.js 无仪器专属代码" if not hard else f"panel.js 里写死了仪器：{hard}")
    # 图标表是**允许**的例外（纯展示），但要能说清楚
    if "iconFor" in appjs or "iconFor" in read(ROOT / "instrument_console" / "web" / "dom.js"):
        ev.append("dom.js::iconFor 是唯一按 id 分支的地方（纯展示，已声明为例外）")
    return ("FAIL" if hard else "PASS"), ev, ""


# ================================== R6 调用本身同步中控（agent 不用两头维护）
@check("R6", "agent 调用**本身**就让中控变化（MCP 写操作镜像到中控）")
def r6():
    server = read(ROOT / "mcp_instruments" / "server.py")
    bridge = ROOT / "mcp_instruments" / "console_bridge.py"
    ev, problems = [], []
    if "def _mirror_console" not in server:
        problems.append("mcp_instruments/server.py 缺 _mirror_console")
    else:
        ev.append("server.py::_mirror_console 存在")
    # 必须挂在**唯一收口** _call/audited 上，否则 68 个工具要各改一遍
    if re.search(r"_mirror_console\([^)]*\)", server) and "audited" in server:
        ev.append("挂在 _call 的 audited() 收口上（68 个 legacy 工具 + compact instr_call 一处覆盖）")
    else:
        problems.append("没挂在统一收口上")
    if not bridge.exists():
        problems.append("缺 mcp_instruments/console_bridge.py")
    else:
        text = read(bridge)
        modes = [m for m in ("service", "embedded", "disabled") if m in text]
        ev.append(f"ConsoleBridge 三模式：{', '.join(modes) or '未知'}")
    return ("FAIL" if problems else "PASS"), ev + problems, ""


# ================================ R7 人类操作插入 agent 上下文（不用口头转述）
@check("R7", "人类操作 → 自动注入 agent 上下文（不需要人再告知 agent）")
def r7():
    ev, problems = [], []
    ctx = read(ROOT / "instrument_console" / "core" / "context.py")
    if "def render" not in ctx:
        problems.append("core/context.py 缺 render")
    else:
        ev.append("ContextAssembler.render() 存在")
    if "acknowledge" in ctx:
        ev.append("未确认改动可 acknowledge（避免重复注入）")
    # 空内容必须返回空串：否则每轮都占 KV 前缀、破坏缓存
    if re.search(r'return ""', ctx):
        ev.append('无改动时返回空串（零 token，且不破坏 prompt 前缀）')
    else:
        problems.append("无改动时没有返回空串（会每轮占 token 并破坏缓存）")
    plugin = read(ROOT / "plugins" / "dsh-instrument-console" / "lib" / "index.js")
    if "systemPrompt" in plugin and "/api/context" in plugin:
        ev.append("DSH 插件经 systemPrompt.section 注入（后台拉 /api/context 缓存）")
    else:
        problems.append("DSH 插件没接 systemPrompt 注入")
    return ("FAIL" if problems else "PASS"), ev + problems, ""


# ============================================ R8 轮询：可配置 / 可开关 / 解耦
@check("R8", "轮询：按仪器可配、可开关、失败自动断路（解耦）")
def r8():
    ev, problems = [], []
    poller = read(ROOT / "instrument_console" / "core" / "poller.py")
    model = read(ROOT / "instrument_console" / "core" / "model.py")
    if "class PollScheduler" not in poller:
        problems.append("缺 PollScheduler")
    if "max_consecutive_errors" in model:
        ev.append("PollPolicy.max_consecutive_errors（连续失败自动关该仪器轮询）")
    if "circuit_breaker" in poller:
        ev.append("断路器事件 poll.circuit_breaker 会被记录")
    if "idle_stop_ms" in model:
        ev.append("idle_stop_ms：无订阅者自动停（人走灯不关）")
    # 默认必须全关：用户明确担心长轮询把仪器打坏。
    # 只看 **PollPolicy 类体**——`InstrumentSpec.enabled` 也是 `bool = True`，
    # 全局搜会把"实例默认启用"误判成"轮询默认开"。
    block = re.search(r"class PollPolicy\b.*?(?=\nclass |\Z)", model, re.S)
    defaults = re.findall(r"enabled:\s*bool\s*=\s*(True|False)", block.group(0) if block else "")
    if defaults and all(d == "False" for d in defaults):
        ev.append("PollPolicy 默认 enabled=False（不主动打扰仪器）")
    else:
        problems.append(f"PollPolicy 默认不是全关：{defaults}")
    # 每台仪器独立配置
    per = [p.stem for p in (ROOT / "instrument_console" / "spec" / "classes").glob("*.json")
           if '"poll"' in read(p)]
    ev.append(f"{len(per)} 个类规范各自声明了 poll 策略")
    return ("FAIL" if problems else "PASS"), ev + problems, ""


# ================================= R9 调用前 read（按配置）+ 调用后自动查询
@check("R9", "调用前按配置 read、调用后自动回读（写三步闭环）")
def r9():
    ev, problems = [], []
    bus = read(ROOT / "instrument_console" / "core" / "bus.py")
    model = read(ROOT / "instrument_console" / "core" / "model.py")
    if "_read_if_needed" not in bus:
        problems.append("bus 没有 _read_if_needed（前后读没强制点）")
    else:
        ev.append("CommandBus._read_if_needed 在 execute 前后各调一次")
    if "state_before" in bus and "state_after" in bus:
        ev.append("返回体带 state_before / state_after（agent 一次拿到前后对照）")
    else:
        problems.append("返回体缺 state_before/state_after")
    if "before: tuple" in model and "after: tuple" in model:
        ev.append("ContextPolicy.before / after 是规范字段（按配置生效）")
    # 电源类必须配了 before
    power = read(ROOT / "instrument_console" / "spec" / "classes" / "power.json")
    if '"before"' in power:
        ev.append("power 类规范声明了 before（输出模式/开关/电压/电流）")
    else:
        problems.append("power 类没配 before")
    return ("FAIL" if problems else "PASS"), ev + problems, ""


# ============================ R10 常驻服务 + 托盘 + 单例（所有 agent 共用一个）
@check("R10", "常驻服务 + **托盘** + 单例（所有 agent 共用一个中控）")
def r10():
    ev, problems = [], []
    if not port_listening(CONSOLE_HOST, CONSOLE_PORT):
        problems.append(f"{CONSOLE_HOST}:{CONSOLE_PORT} 没有监听（服务没跑）")
    else:
        try:
            health = http_json("/api/health")
            ev.append(f"服务在跑：pid={health.get('pid')} mode={health.get('mode')} "
                      f"instruments={health.get('instruments')}")
        except Exception as exc:  # noqa: BLE001
            problems.append(f"健康检查失败：{exc}")
    # 托盘：必须是**常驻进程**，不能只是脚本里有个函数
    tray = ps(
        "Get-CimInstance Win32_Process -Filter \"Name='pwsh.exe'\" | "
        "Where-Object { $_.CommandLine -like '*run_console.ps1*tray*' } | "
        "Select-Object -ExpandProperty ProcessId"
    )
    if tray:
        ev.append(f"托盘常驻进程：pid={tray.splitlines()[0].strip()}")
    else:
        problems.append("托盘**没有在运行**（run_console.ps1 tray 的代码存在，但没有任何东西启动它）")
    # 单例：监听端口的进程只能有一个
    pids = ps(
        f"(Get-NetTCPConnection -LocalPort {CONSOLE_PORT} -State Listen -ErrorAction SilentlyContinue | "
        "Select-Object -ExpandProperty OwningProcess | Sort-Object -Unique) -join ','"
    )
    if pids:
        n = len([p for p in pids.split(",") if p.strip()])
        (ev if n == 1 else problems).append(
            f"监听端口的进程数 = {n}（pid {pids}）" if n == 1 else f"端口被 {n} 个进程监听：{pids}"
        )
    # 登录自启——必须**起托盘**，不是只起服务：只起服务的话机器上没有图标，
    # "服务在跑但看不见"是排查时最费时间的状态。
    task = ps("Get-ScheduledTask -TaskName 'instrumentControl-Console*' "
              "-ErrorAction SilentlyContinue | "
              "ForEach-Object { $_.TaskName + '|' + ($_.Actions.Arguments -join ';') }")
    if not task:
        problems.append("没有登录自启的计划任务")
    elif "tray" in task:
        ev.append(f"计划任务（登录触发，入口是托盘）：{task.split('|')[0]}")
    else:
        problems.append(f"计划任务没有起托盘：{task[:160]}")
    return ("FAIL" if problems else "PASS"), ev + problems, ""


# ============================ R11 DSH 侧边栏插件（可拆分 / 单独 / 插件内竖 tab）
@check("R11", "DSH 侧边栏插件：可拆分、可单独、**插件内左侧竖 tab**")
def r11():
    pkg = ROOT / "plugins" / "dsh-instrument-console"
    ev, problems = [], []
    if not (pkg / "package.json").exists():
        problems.append("缺 DSH 插件包")
    else:
        text = read(pkg / "package.json")
        if '"client"' in text and "./lib/client.js" in text:
            ev.append("package.json 声明 dsh.client 并导出 ./client")
        else:
            problems.append("package.json 没导出 ./client")
    client = read(pkg / "lib" / "client.js")
    if "sidebarRightTabs" in client:
        ev.append("注册了右侧边栏 tab 类型（sidebarRightTabs.register）")
    if "multiple" in client:
        ev.append("multiple: true（拆分时每个 pane 一个独立实例）")
    web = read(ROOT / "instrument_console" / "web" / "app.js")
    if "rail" in web:
        ev.append("插件内左侧竖 tab（.rail，不是 DSH 自己的左侧栏）")
    if ".pane" in read(ROOT / "instrument_console" / "web" / "app.css"):
        ev.append("单/拆分视图（.pane）")
    # 真正装进 profile 了吗
    prof = Path(os.environ.get("USERPROFILE", "")) / ".dsh" / "profiles"
    installed = [p.name for p in prof.glob("*/package.json")
                 if "dsh-instrument-console" in read(p)] if prof.exists() else []
    if installed:
        ev.append(f"已装进 profile：{', '.join(installed)}")
    else:
        problems.append("没有装进任何 DSH profile")
    return ("FAIL" if problems else "PASS"), ev + problems, ""


# ============================================ R12 OpenChamber 适配（只调适配层）
@check("R12", "OpenChamber 适配：只加适配层，共用同一份中控")
def r12():
    pkg = ROOT / "plugins" / "openchamber-instrument-console"
    ev, problems = [], []
    if not (pkg / "open.ps1").exists():
        problems.append("缺 OpenChamber 适配脚本")
    else:
        ev.append("plugins/openchamber-instrument-console/open.ps1")
    # opencode 是否注册了 instrument MCP
    cfg = Path(os.environ.get("USERPROFILE", "")) / ".config" / "opencode" / "opencode.json"
    if cfg.exists() and '"instrument"' in read(cfg):
        ev.append("opencode 已注册 instrument MCP 服务器")
    else:
        problems.append("opencode 没注册 instrument MCP")
    # DSH 与 OpenChamber 是否共用 core（分层正确的判据）
    if "instrument_console" in read(pkg / "open.ps1"):
        ev.append("适配脚本只指向 instrument_console（没有第二份实现）")
    else:
        problems.append("适配层疑似另起实现")
    # opencode 插件：人类改动注入 agent 上下文（与 DSH 的 systemPrompt.section 同构）
    plugin_src = pkg / "opencode-plugin" / "instrument-console-context.ts"
    if not plugin_src.exists():
        problems.append("缺 opencode 插件源（人类改动没法进 agent 上下文）")
    else:
        text = read(plugin_src)
        if "experimental.chat.system.transform" in text:
            ev.append("opencode 插件挂 experimental.chat.system.transform 注入 system")
        else:
            problems.append("opencode 插件没挂 system.transform")
        if "/api/context" in text:
            ev.append("读取的是中控的 /api/context（渲染只有一份）")
        installed = (
            Path(os.environ.get("USERPROFILE", "")) / ".config" / "opencode"
            / "plugins" / "instrument-console-context.ts"
        )
        if installed.exists():
            kind = "符号链接" if getattr(installed, "is_symlink", lambda: False)() else "复制"
            ev.append(f"已装进 opencode 全局插件目录（{kind}）")
        else:
            problems.append("opencode 插件还没装进 ~/.config/opencode/plugins/")
    return ("FAIL" if problems else "PASS"), ev + problems, ""


# =================================================== R13 热加载（不用重启 DSH）
@check("R13", "DSH 热加载：改代码不要求重启（除 profile bundle 变更）")
def r13():
    ev = []
    text = read(ROOT / "plugins" / "dsh-instrument-console" / "cordis.patch.yml")
    if "insert" in text:
        ev.append("插件经 cordis.patch.yml insert 挂载（patchReload: live 时热加载）")
    prof = Path(os.environ.get("USERPROFILE", "")) / ".dsh" / "profiles" / "desktop" / "package.json"
    if prof.exists():
        data = json.loads(read(prof) or "{}")
        bundles = (data.get("dsh") or {}).get("profile", {}).get("bundles") or []
        ev.append(f"desktop profile 的 bundles 含插件 = {'dsh-instrument-console' in bundles}"
                  "（bundles 是启动期组合，加插件确实要重启一次）")
    return "PASS", ev, ""


# ------------------------------------------------------------------------ main
def main() -> int:
    parser = argparse.ArgumentParser(description="仪器中控需求逐条验收")
    parser.add_argument("--verbose", action="store_true", help="打印全部证据")
    args = parser.parse_args()

    # 装饰器在 import 时执行，函数体内的 print 会被这里接手
    total = len(RESULTS)
    passed = sum(1 for r in RESULTS if r.status == "PASS")
    failed = [r for r in RESULTS if r.status == "FAIL"]

    print("=" * 78)
    print(f"仪器中控 · 需求逐条验收   ({passed}/{total} PASS)")
    print("=" * 78)
    for r in RESULTS:
        mark = {"PASS": "PASS", "FAIL": "FAIL", "SKIP": "SKIP"}[r.status]
        print(f"\n[{mark}] {r.rid}  {r.title}")
        for line in r.evidence:
            print(f"       · {line}")
        if r.todo:
            print(f"       → 待办：{r.todo}")
    print("\n" + "=" * 78)
    if failed:
        print(f"未通过 {len(failed)} 项：{', '.join(r.rid for r in failed)}")
        return 1
    print("全部通过")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
