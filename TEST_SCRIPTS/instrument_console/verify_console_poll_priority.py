"""轮询"重要程度"分级的离线回归（不碰仪器、不起调度线程）。

用户原始要求里有一条：轮询本身可开关，而且**不同设备可能有不同的重要程度**。
本文件把那条要求钉成可观测的判据：

1. `PollPolicy.priority` 0~100，越界拒绝；
2. 并发上限内直接接纳；超额时**低优先级让位**（`poll.evicted` 事件）；
3. 平手时不打断已在跑的那台——拒绝新来的，并给出当前排名（可执行建议）；
4. 被拒绝的仪器**一次 tick 都没跑过**（准入在置位之前）；
5. 同轮到期时高优先级先刷，同分按 id 稳定排序；
6. `configure(priority=...)` 会同步到运行时策略（`describe()` 读同一个值）。

用法：python TEST_SCRIPTS/instrument_console/verify_console_poll_priority.py
"""
from __future__ import annotations

import sys
from pathlib import Path
from types import SimpleNamespace

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))

from instrument_console.core.errors import PollingDisabled, ValidationError  # noqa: E402
from instrument_console.core.model import PollPolicy  # noqa: E402
from instrument_console.core.poller import PollScheduler  # noqa: E402

FAILS: list[str] = []


def check(ok: bool, title: str, detail: str = "") -> None:
    if ok:
        print(f"  PASS  {title}")
    else:
        FAILS.append(title)
        print(f"  FAIL  {title}" + (f" — {detail}" if detail else ""))


class StubRuntime:
    def __init__(self, instrument: str, priority: int, interval_ms: int = 1000):
        self.spec = SimpleNamespace(id=instrument, label=instrument)
        self.poll = PollPolicy(enabled=False, interval_ms=interval_ms,
                               priority=priority)
        self.field_map: dict[str, object] = {}


class StubStore:
    def __init__(self) -> None:
        self.events: list[dict] = []

    def update(self, instrument, *_args, **kwargs):
        self.events.append({"instrument": instrument, **kwargs})


class StubBus:
    """最小的总线替身：只提供调度器用到的三样东西。"""

    def __init__(self, priorities: dict[str, int]) -> None:
        self._runtime = {name: StubRuntime(name, prio)
                         for name, prio in priorities.items()}
        self.store = StubStore()
        self.refreshed: list[str] = []

    def runtime(self, instrument: str):
        return self._runtime[instrument]

    def refresh(self, instrument: str, **_kwargs):
        self.refreshed.append(instrument)


def make_scheduler(bus: StubBus, max_pollers: int) -> PollScheduler:
    scheduler = PollScheduler(bus, max_pollers=max_pollers, clock=lambda: 1000.0)
    # 不起线程：本文件测的是准入/排序这两个纯决策，真跑线程要等真实时钟。
    scheduler.start = lambda: None  # type: ignore[assignment]
    return scheduler


def main() -> int:
    print("=== 轮询重要程度 ===")

    print("\n[1] priority 的取值域")
    check(PollPolicy(priority=0).priority == 0, "下界 0 合法")
    check(PollPolicy(priority=100).priority == 100, "上界 100 合法")
    for bad in (-1, 101):
        try:
            PollPolicy(priority=bad)
        except Exception:
            check(True, f"{bad} 被拒绝")
        else:
            check(False, f"{bad} 被拒绝", "构造成功，说明没校验")

    print("\n[2] 上限内全部接纳")
    bus = StubBus({"psu": 80, "sds": 60, "dmm": 40})
    sched = make_scheduler(bus, max_pollers=3)
    for name in ("psu", "sds", "dmm"):
        sched.enable(name)
    check(all(sched.status_of(n).enabled for n in ("psu", "sds", "dmm")),
          "三台都开着")
    check(sched.status()["max_pollers"] == 3, "status 暴露上限")

    print("\n[3] 超额时低优先级让位（并留痕）")
    bus = StubBus({"psu": 80, "dmm": 40})
    sched = make_scheduler(bus, max_pollers=1)
    sched.enable("dmm")                    # 低优先级先占位（此时到上限）
    sched.enable("psu")                    # 高优先级进来 → 应把 dmm 挤掉
    check(sched.status_of("psu").enabled, "高优先级被接纳")
    check(not sched.status_of("dmm").enabled, "低优先级被让位")
    check("让位" in (sched.status_of("dmm").disabled_reason or ""),
          "让位原因写进状态", str(sched.status_of("dmm").disabled_reason))
    evicted = [e for e in bus.store.events if e.get("op") == "poll.evicted"]
    check(len(evicted) == 1 and evicted[0]["instrument"] == "dmm",
          "发出 poll.evicted 事件（谁被谁挤掉可追溯）", str(evicted))
    check(sched.status()["ranking"] == ["psu"], "排名只剩 psu", str(sched.status()["ranking"]))

    print("\n[4] 平手不打断已在跑的：拒绝新来的，且一次都没跑")
    bus = StubBus({"a": 50, "b": 50})
    sched = make_scheduler(bus, max_pollers=1)
    sched.enable("a")
    try:
        sched.enable("b")
    except PollingDisabled as exc:
        check(True, "同优先级超额被拒绝")
        details = getattr(exc, "details", None) or {}
        check("ranking" in details,
              "拒绝理由带当前排名（可执行建议）", str(details))
    else:
        check(False, "同优先级超额被拒绝", "居然被接纳了")
    check(not sched.status_of("b").enabled, "被拒的仪器保持关闭")
    check(bus.refreshed == [], "被拒的仪器没有任何 refresh", str(bus.refreshed))

    print("\n[5] 同轮到期的执行顺序")
    bus = StubBus({"psu": 80, "sds": 60, "dmm": 40, "aaa": 60})
    sched = make_scheduler(bus, max_pollers=9)
    order = sched._due_order(["dmm", "sds", "psu", "aaa"])
    check(order == ["psu", "aaa", "sds", "dmm"],
          "高优先级先刷，同分按 id 稳定排序", str(order))
    check(sched._due_order([]) == [], "空集合不炸")

    print("\n[6] 改优先级同步到运行时策略（describe 读同一个值）")
    bus = StubBus({"psu": 80})
    sched = make_scheduler(bus, max_pollers=4)
    sched.status_of("psu")
    sched.configure("psu", priority=95)
    check(bus.runtime("psu").poll.priority == 95,
          "runtime.poll.priority 跟着变", str(bus.runtime("psu").poll.priority))
    check(sched.status_of("psu").priority == 95, "调度器状态跟着变")
    try:
        sched.configure("psu", priority=200)
    except ValidationError:
        check(True, "越界优先级被拒绝（参数错误，不是功能未启用）")
    else:
        check(False, "越界优先级被拒绝", "居然接受了")

    print("\n[7] 类规范里的重要程度是数据，不是 if-else")
    from instrument_console import drivers
    from instrument_console.core.spec import load_all

    drivers.register_all()
    classes, _instruments, _catalog = load_all(
        driver_lookup=drivers.DRIVERS.__getitem__)
    prios = {cid: spec.poll.priority for cid, spec in classes.items()}
    check(prios.get("power", 0) > prios.get("dmm_3458a", 100),
          "电源比八位半万用表重要（电源带不带电影响被测电路）", str(prios))
    check(all(0 <= value <= 100 for value in prios.values()),
          "全部类规范优先级合法", str(prios))
    check(len({value for value in prios.values()}) >= 3,
          "至少三档，说明真的分级了", str(sorted(set(prios.values()))))

    print()
    if FAILS:
        print(f"FAILED {len(FAILS)} 项")
        return 1
    print("PASS 全部通过")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
