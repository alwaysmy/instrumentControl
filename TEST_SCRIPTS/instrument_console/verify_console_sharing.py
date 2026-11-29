"""离线自检：多 agent 工作集 + 资源租约（`instrument_console/core/sharing.py`）。

用法：`python TEST_SCRIPTS/instrument_console/verify_console_sharing.py`

全程不碰真实仪器、不起后台线程（并发用例的线程是**测试自己**起的，模块不许起）。
时钟用 `FakeClock` 注入，所以 TTL 过期是确定性判定，不是 `sleep` 出来的。
"""
from __future__ import annotations

import json
import sys
import threading
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))

from instrument_console.core.errors import ConsoleError  # noqa: E402
from instrument_console.core.sharing import (  # noqa: E402
    MODE_EXCLUSIVE,
    MODE_SHARED,
    RESOURCE_INSTRUMENT,
    Actor,
    Conflict,
    Lease,
    LeaseError,
    SharingRegistry,
    channel_resource,
    leases_conflict,
    normalize_resource,
    resources_incompatible,
)

FAILS: list[str] = []


def check(cond: bool, message: str, detail: str = "") -> None:
    if not cond:
        FAILS.append(message)
        print(f"  FAIL {message}" + (f"  — {detail}" if detail else ""))
    else:
        print(f"  ok   {message}" + (f"  — {detail}" if detail else ""))


class FakeClock:
    """可注入时钟：`advance()` 精确推进，过期判定不依赖真实时间。"""

    def __init__(self, start: float = 1_700_000_000.0) -> None:
        self.value = float(start)

    def __call__(self) -> float:
        return self.value

    def advance(self, seconds: float) -> None:
        self.value += float(seconds)


def expect_conflict(registry: SharingRegistry, label: str, **kwargs) -> None:
    """断言这次 acquire 被拒绝，并且错误码是 `resource_busy`。"""
    try:
        lease = registry.acquire(**kwargs)
    except ConsoleError as exc:
        check(exc.error_type == "resource_busy", f"{label}：被拒绝且 error_type=resource_busy",
              f"error_type={exc.error_type} error={exc}")
        check(bool(exc.details.get("conflicts")),
              f"{label}：details 带冲突租约快照",
              str(exc.details)[:160])
        return
    check(False, f"{label}：应当冲突却成功了", f"lease={lease.to_dict()}")


def expect_no_conflict(registry: SharingRegistry, label: str, **kwargs) -> Lease | None:
    try:
        lease = registry.acquire(**kwargs)
    except ConsoleError as exc:
        check(False, f"{label}：应当相容却被拒绝", f"{exc.error_type}: {exc}")
        return None
    check(True, f"{label}：相容", lease.resource)
    return lease


def main() -> int:
    # ---------------------------------------------------------------- [1]
    print("\n[1] 默认没有任何仪器活动")
    clock = FakeClock()
    reg = SharingRegistry(clock=clock)
    check(reg.active_instruments() == [], "新实例 active_instruments() 为空",
          str(reg.active_instruments()))
    snapshot = reg.describe()
    check(snapshot["leases"] == [] and snapshot["presences"] == [],
          "describe() 的租约与工作集都为空", str(snapshot))

    # ---------------------------------------------------------------- [2]
    print("\n[2] touch 让仪器可见")
    reg.touch("agent-a", "psu")
    check(reg.active_instruments() == ["psu"], "touch 后 psu 可见",
          str(reg.active_instruments()))
    check(reg.active_instruments("agent-a") == ["psu"], "按 actor 过滤可见")
    check(reg.active_instruments("agent-b") == [], "别的 actor 看不到",
          str(reg.active_instruments("agent-b")))

    # ---------------------------------------------------------------- [3]
    print("\n[3] watch 与 touch 独立")
    reg.watch("agent-a", "sds")
    check(reg.active_instruments() == ["psu", "sds"], "watch 让 sds 可见",
          str(reg.active_instruments()))
    reg.unwatch("agent-a", "sds")
    check(reg.active_instruments() == ["psu"], "unwatch 只撤 watch，touch 保留",
          str(reg.active_instruments()))
    check(reg.unwatch("agent-a", "sds")["removed"] is False,
          "重复 unwatch 是幂等的（removed=False）")

    # ---------------------------------------------------------------- [4]
    print("\n[4] 租约可见，release 后消失")
    lease = reg.acquire("agent-a", "psu", "channel:ch1", purpose="扫频")
    check(isinstance(lease, Lease), "acquire 返回 Lease", type(lease).__name__)
    check(lease.owner == "agent-a" and lease.resource == "channel:ch1",
          "租约字段正确", lease.to_dict(clock()))
    check([item["id"] for item in reg.describe()["leases"]] == [lease.id],
          "describe() 里能看到这条租约")
    check(reg.active_instruments("agent-a") == ["psu"], "只有 psu 有活动")

    released = reg.release("agent-a", lease.id)
    check(released["ok"] and released["released"]["id"] == lease.id,
          "release 返回被释放的租约快照")
    check(reg.describe()["leases"] == [], "release 后租约消失")

    # ---------------------------------------------------------------- [5]
    print("\n[5] TTL 过期（假时钟）")
    clock = FakeClock()
    reg = SharingRegistry(clock=clock)
    lease = reg.acquire("agent-a", "psu", "channel:ch1", ttl_s=30.0)
    clock.advance(29.0)
    check(len(reg.describe()["leases"]) == 1, "29s 时租约仍在",
          str(reg.describe()["leases"]))
    clock.advance(2.0)
    check(reg.describe()["leases"] == [], "31s 时租约自动消失")
    check(reg.active_instruments() == [], "过期后没有任何活动仪器")
    clock.advance(1.0)
    check(reg.expire() == [], "expire() 对已清理的状态返回空列表")
    try:
        reg.release("agent-a", lease.id)
        check(False, "过期租约不应还能释放")
    except ConsoleError as exc:
        check(exc.error_type == "param_validation", "过期租约释放报 param_validation",
              exc.error_type)

    # 过期后可以重新申请（不是永久占用）
    fresh = expect_no_conflict(reg, "过期后可重新申请", actor="agent-b",
                               instrument="psu", resource="channel:ch1")
    check(fresh is not None and fresh.id != lease.id, "新租约 id 与旧的不同")

    # ---------------------------------------------------------------- [6]
    print("\n[6] 双 agent 不同通道相容")
    clock = FakeClock()
    reg = SharingRegistry(clock=clock)
    lease1 = reg.acquire("agent-a", "psu", "channel:ch1", purpose="CH1 扫频")
    lease2 = expect_no_conflict(reg, "另一 agent 占用 CH2", actor="agent-b",
                                instrument="psu", resource="channel:ch2")
    check(lease1.id != (lease2.id if lease2 else ""), "两条租约 id 不同")
    check(len(reg.describe()["leases"]) == 2, "两条租约并存",
          str([item["resource"] for item in reg.describe()["leases"]]))

    # ---------------------------------------------------------------- [7]
    print("\n[7] 同通道冲突")
    expect_conflict(reg, "agent-c 抢 CH1", actor="agent-c", instrument="psu",
                    resource="channel:ch1")
    check(len(reg.describe()["leases"]) == 2, "冲突不产生新租约")
    check(reg.conflicts("psu", "channel:ch1", actor="agent-c") != [],
          "conflicts() 报出占位者")
    check(reg.conflicts("psu", "channel:ch1", actor="agent-a") == [],
          "conflicts() 不把 owner 自己算进来")

    # ---------------------------------------------------------------- [8]
    print("\n[8] 整机与任意通道互斥")
    expect_conflict(reg, "整机 exclusive 被 CH1 挡住", actor="agent-d",
                    instrument="psu", resource=RESOURCE_INSTRUMENT)
    clock = FakeClock()
    reg2 = SharingRegistry(clock=clock)
    reg2.acquire("agent-a", "psu", RESOURCE_INSTRUMENT, purpose="整机 configure")
    expect_conflict(reg2, "整机在用时通道 exclusive 被挡", actor="agent-b",
                    instrument="psu", resource="channel:ch3")
    check(reg2.conflicts("psu", "channel:ch3", actor="agent-b")[0]["resource"]
          == RESOURCE_INSTRUMENT, "冲突来自整机租约")
    check(reg2.conflicts("sds", "channel:ch3", actor="agent-b") == [],
          "别的仪器不受影响")

    # ---------------------------------------------------------------- [9]
    print("\n[9] 同 agent 同资源幂等续租")
    clock = FakeClock()
    reg = SharingRegistry(clock=clock)
    first = reg.acquire("agent-a", "psu", "channel:ch1", purpose="第一段",
                        ttl_s=100.0, metadata={"seq": 1})
    clock.advance(10.0)
    second = reg.acquire("agent-a", "psu", "channel:ch1", purpose="",
                         ttl_s=200.0, metadata={"extra": "x"})
    check(first.id == second.id, "续租保持 lease id 不变", first.id)
    check(second.created_at == first.created_at, "续租保持 created_at 不变",
          f"{first.created_at} -> {second.created_at}")
    check(second.expires_at == clock.value + 200.0,
          "续租把 expires_at 重设为 now + 新 ttl（不是原值）",
          f"{first.expires_at} -> {second.expires_at}（now={clock.value}）")
    check(second.purpose == "第一段", "空 purpose 不覆盖既有值", second.purpose)
    check(dict(second.metadata) == {"seq": 1, "extra": "x"},
          "metadata 按键合并", str(dict(second.metadata)))
    check(len(reg.describe()["leases"]) == 1, "幂等续租只留一条租约")

    # ---------------------------------------------------------------- [10]
    print("\n[10] shared / exclusive 语义")
    clock = FakeClock()
    reg = SharingRegistry(clock=clock)
    shared_a = reg.acquire("agent-a", "sds", "channel:ch1", mode=MODE_SHARED,
                           purpose="只读观测")
    shared_b = expect_no_conflict(reg, "shared vs shared 相容", actor="agent-b",
                                  instrument="sds", resource="channel:ch1",
                                  mode=MODE_SHARED)
    check(shared_a.id != (shared_b.id if shared_b else ""), "两条 shared 租约并存")
    check(len(reg.describe()["leases"]) == 2, "shared 可共存")
    expect_conflict(reg, "exclusive 撞 shared", actor="agent-c", instrument="sds",
                    resource="channel:ch1", mode=MODE_EXCLUSIVE)

    clock = FakeClock()
    reg = SharingRegistry(clock=clock)
    reg.acquire("agent-a", "sds", "channel:ch1", mode=MODE_EXCLUSIVE)
    expect_conflict(reg, "shared 撞 exclusive", actor="agent-b", instrument="sds",
                    resource="channel:ch1", mode=MODE_SHARED)

    # shared 整机 + shared 通道：双方都只读 → 相容（shared 的定义）
    clock = FakeClock()
    reg = SharingRegistry(clock=clock)
    reg.acquire("agent-a", "sds", RESOURCE_INSTRUMENT, mode=MODE_SHARED)
    expect_no_conflict(reg, "shared 整机 + shared 通道相容", actor="agent-b",
                       instrument="sds", resource="channel:ch2", mode=MODE_SHARED)
    # 但只要一方 exclusive，整机与通道就冲突
    expect_conflict(reg, "shared 整机 + exclusive 通道冲突", actor="agent-c",
                    instrument="sds", resource="channel:ch3", mode=MODE_EXCLUSIVE)

    # ---------------------------------------------------------------- [11]
    print("\n[11] 错误释放不能删别人的租约")
    clock = FakeClock()
    reg = SharingRegistry(clock=clock)
    mine = reg.acquire("agent-a", "psu", "channel:ch1")
    other = reg.acquire("agent-b", "psu", "channel:ch2")
    try:
        reg.release("agent-b", mine.id)
        check(False, "别人的 lease_id 应当释放失败")
    except ConsoleError as exc:
        check(exc.error_type == "param_validation", "越权释放报 param_validation",
              exc.error_type)
        check(exc.details.get("owner") == "agent-a", "错误详情指出真实 owner",
              str(exc.details))
    try:
        reg.release("agent-a", "lease-does-not-exist")
        check(False, "不存在的 lease_id 应当失败")
    except ConsoleError as exc:
        check(exc.error_type == "param_validation", "不存在的 id 报 param_validation",
              exc.error_type)
    try:
        reg.release("agent-a", "")
        check(False, "空 lease_id 应当失败")
    except ConsoleError as exc:
        check(exc.error_type == "param_validation", "空 id 报 param_validation",
              exc.error_type)
    remaining = sorted(item["id"] for item in reg.describe()["leases"])
    check(remaining == sorted([mine.id, other.id]), "两条租约都还在（谁都没被误删）",
          str(remaining))
    reg.release("agent-b", other.id)
    check([item["id"] for item in reg.describe()["leases"]] == [mine.id],
          "释放自己的那条后只剩 mine")

    # ---------------------------------------------------------------- [12]
    print("\n[12] 重启后必须是空的（不持久化）")
    clock = FakeClock()
    before = SharingRegistry(clock=clock)
    before.touch("agent-a", "psu")
    before.watch("agent-b", "sds")
    before.acquire("agent-a", "psu", RESOURCE_INSTRUMENT, ttl_s=300.0)
    check(len(before.describe()["leases"]) == 1, "重启前有租约")
    restarted = SharingRegistry(clock=FakeClock())
    check(restarted.describe()["leases"] == [] and restarted.describe()["presences"] == [],
          "新实例看不到任何旧租约/工作集", str(restarted.describe()))
    check(restarted.active_instruments() == [], "重启后没有活动仪器")
    # 重启后同一资源可被任意 owner 立刻占用（旧租约没有残留）
    expect_no_conflict(restarted, "重启后资源可立即占用", actor="agent-z",
                       instrument="psu", resource=RESOURCE_INSTRUMENT)

    # ---------------------------------------------------------------- [13]
    print("\n[13] 并发 acquire 不产生双租约")
    clock = FakeClock()
    reg = SharingRegistry(clock=clock)
    workers = 16
    barrier = threading.Barrier(workers)
    outcomes: list[tuple[str, str]] = []
    outcomes_lock = threading.Lock()

    def racer(index: int) -> None:
        barrier.wait(timeout=30)
        try:
            lease = reg.acquire(f"agent-{index}", "psu", "channel:ch1",
                                purpose=f"racer-{index}")
        except ConsoleError as exc:
            with outcomes_lock:
                outcomes.append(("conflict", exc.error_type))
            return
        with outcomes_lock:
            outcomes.append(("ok", lease.id))

    threads = [threading.Thread(target=racer, args=(index,), daemon=True)
               for index in range(workers)]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join(timeout=60)
    check(all(not thread.is_alive() for thread in threads), "所有并发线程都结束了",
          str([item.name for item in threads if item.is_alive()]))

    winners = [item for item in outcomes if item[0] == "ok"]
    conflicts = [item for item in outcomes if item[0] == "conflict"]
    check(len(outcomes) == workers, "每个线程都有确定结局", f"{len(outcomes)}/{workers}")
    check(len(winners) == 1, "恰好一个赢家", f"winners={len(winners)}")
    check(len(conflicts) == workers - 1, "其余全部冲突",
          f"conflicts={len(conflicts)}")
    check(all(item[1] == "resource_busy" for item in conflicts),
          "冲突错误码统一是 resource_busy",
          str(sorted({item[1] for item in conflicts})))
    leases = reg.describe()["leases"]
    check(len(leases) == 1, "注册表里只有一条租约", str(len(leases)))
    check(len({item["owner"] for item in leases}) == 1, "只有一个 owner")

    # 不同通道并发 → 全部成功
    clock = FakeClock()
    reg = SharingRegistry(clock=clock)
    barrier = threading.Barrier(8)
    done: list[str] = []
    done_lock = threading.Lock()

    def channel_racer(index: int) -> None:
        barrier.wait(timeout=30)
        lease = reg.acquire(f"agent-{index}", "psu", f"channel:ch{index + 1}")
        with done_lock:
            done.append(lease.resource)

    threads = [threading.Thread(target=channel_racer, args=(index,), daemon=True)
               for index in range(8)]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join(timeout=60)
    check(len(done) == 8, "8 个不同通道全部拿到租约", f"{len(done)}/8")
    check(len(set(done)) == 8, "8 个资源各不相干", str(sorted(done)))

    # ---------------------------------------------------------------- [14]
    print("\n[14] 输出 JSON-safe")
    clock = FakeClock()
    reg = SharingRegistry(clock=clock)
    reg.touch(Actor(id="agent-a", label="扫频器", workspace="D:/w",
                    session="s1", source="agent"), "psu")
    lease = reg.acquire("agent-a", "psu", "channel:ch1", purpose="扫频",
                        metadata={"freq_hz": 1000, "nested": {"k": [1, 2]}},
                        ttl_s=42.5)
    payloads = {
        "describe": reg.describe(),
        "describe(actor)": reg.describe("agent-a"),
        "active_instruments": reg.active_instruments(),
        "conflicts": reg.conflicts("psu", "channel:ch1", actor="agent-b"),
        "lease.to_dict": lease.to_dict(clock()),
        "actor.to_dict": Actor.coerce("agent-a").to_dict(),
    }
    for name, payload in payloads.items():
        try:
            dumped = json.dumps(payload, ensure_ascii=False)
        except (TypeError, ValueError) as exc:  # pragma: no cover - 失败即真实缺陷
            check(False, f"{name} 可 json.dumps", str(exc))
            continue
        check(bool(dumped), f"{name} 可 json.dumps", f"{len(dumped)} 字符")
    check(isinstance(payloads["describe"]["now"], float), "时间戳是数字而非对象")
    check("remaining_s" in payloads["lease.to_dict"], "租约快照带 remaining_s")

    # 错误载荷同样 JSON-safe
    try:
        reg.acquire("agent-b", "psu", "channel:ch1")
    except ConsoleError as exc:
        try:
            json.dumps(exc.to_dict(), ensure_ascii=False)
            check(True, "冲突错误载荷可 json.dumps")
        except (TypeError, ValueError) as error:  # pragma: no cover
            check(False, "冲突错误载荷可 json.dumps", str(error))

    # ---------------------------------------------------------------- [15]
    print("\n[15] 资源名与入参校验")
    check(normalize_resource(None) == RESOURCE_INSTRUMENT, "None → 整机")
    check(normalize_resource("") == RESOURCE_INSTRUMENT, "空串 → 整机")
    check(normalize_resource("instrument") == RESOURCE_INSTRUMENT, "instrument → 整机")
    check(normalize_resource("channel:CH1") == "channel:ch1", "通道名归一化小写")
    check(normalize_resource("ch2") == "channel:ch2", "裸 ch2 → channel:ch2")
    check(channel_resource(3) == "channel:ch3", "channel_resource(3) → channel:ch3")
    check(resources_incompatible("instrument", "channel:ch1"), "整机与通道互斥")
    check(not resources_incompatible("channel:ch1", "channel:ch2"), "不同通道相容")
    check(resources_incompatible("channel:ch1", "channel:ch1"), "同通道互斥")

    def expect_validation(label: str, func) -> None:
        try:
            func()
        except ConsoleError as exc:
            check(exc.error_type == "param_validation", f"{label} → param_validation",
                  exc.error_type)
            return
        check(False, f"{label} 应当被拒绝")

    expect_validation("未知资源名", lambda: normalize_resource("bus0"))
    expect_validation("空 instrument", lambda: reg.acquire("agent-a", ""))
    expect_validation("空 actor", lambda: reg.acquire("", "psu"))
    expect_validation("ttl_s=0", lambda: reg.acquire("agent-a", "psu", ttl_s=0))
    expect_validation("ttl_s 非数字", lambda: reg.acquire("agent-a", "psu", ttl_s="x"))
    expect_validation("未知 mode",
                      lambda: reg.acquire("agent-a", "psu", mode="magic"))
    expect_validation("metadata 非对象",
                      lambda: reg.acquire("agent-a", "psu", metadata=["a"]))
    expect_validation("metadata 不可序列化",
                      lambda: reg.acquire("agent-a", "psu", metadata={"x": object()}))

    # ---------------------------------------------------------------- [16]
    print("\n[16] 冲突判据是纯函数（可单独复用/单测）")

    def mk_lease(**kwargs) -> Lease:
        fields = dict(instrument="psu", resource="channel:ch1",
                      mode=MODE_EXCLUSIVE, created_at=0.0, expires_at=100.0,
                      ttl_s=100.0)
        fields.update(kwargs)
        return Lease(id=fields.pop("id", "l"), owner=fields.pop("owner", "a"),
                     **fields)

    check(leases_conflict(mk_lease(owner="a"), mk_lease(owner="b")),
          "同资源双 exclusive 冲突")
    check(not leases_conflict(mk_lease(owner="a", mode=MODE_SHARED),
                              mk_lease(owner="b", mode=MODE_SHARED)),
          "同资源双 shared 相容")
    check(not leases_conflict(mk_lease(resource="channel:ch1", owner="a"),
                              mk_lease(resource="channel:ch2", owner="b")),
          "不同通道相容")
    check(not leases_conflict(mk_lease(owner="a"), mk_lease(owner="a")),
          "同 owner 相容（幂等）")
    check(not leases_conflict(mk_lease(instrument="psu", owner="a"),
                              mk_lease(instrument="sds", owner="b")),
          "不同仪器互不影响")

    # ---------------------------------------------------------------- [17]
    print("\n[17] 多资源申请是原子的（全有或全无）")
    clock = FakeClock()
    reg = SharingRegistry(clock=clock)
    # 别人先占住 CH2
    reg.acquire("agent-x", "psu", "channel:ch2", purpose="别人的实验")
    try:
        reg.acquire_many("agent-a", "psu", ["channel:ch1", "channel:ch2"],
                         purpose="SERI 耦合")
        check(False, "部分冲突时必须整体拒绝")
    except ConsoleError as exc:
        check(exc.error_type == "resource_busy", "多资源冲突报 busy", exc.error_type)
        check(exc.details.get("resources") == ["channel:ch1", "channel:ch2"],
              "details 带请求的资源全集", str(exc.details.get("resources")))
    held = sorted(item["resource"] for item in reg.describe()["leases"])
    check(held == ["channel:ch2"], "整体拒绝后不留下任何部分占用（只剩别人的 CH2）",
          str(held))
    check(reg.conflicts("psu", "channel:ch1", actor="agent-b") == [],
          "CH1 仍是自由的（没有被半途占走）")

    # 资源都空时全部拿到
    clock = FakeClock()
    reg = SharingRegistry(clock=clock)
    granted = reg.acquire_many("agent-a", "psu", ["channel:ch1", "channel:ch2"],
                               purpose="SERI 耦合")
    check(len(granted) == 2, "两条资源都拿到", str(len(granted)))
    check([item.resource for item in granted] == ["channel:ch1", "channel:ch2"],
          "返回按资源名排序", str([item.resource for item in granted]))
    check(len({item.id for item in granted}) == 2, "两条租约 id 不同")
    check(len(reg.describe()["leases"]) == 2, "注册表里两条租约")

    # 重复资源去重
    clock = FakeClock()
    reg = SharingRegistry(clock=clock)
    granted = reg.acquire_many("agent-a", "psu", ["channel:ch1", "ch1",
                                                  "channel:CH1"])
    check(len(granted) == 1, "重叠资源按首次出现去重", str(len(granted)))

    # 多资源幂等续租
    first = reg.acquire_many("agent-a", "psu", ["channel:ch1"], ttl_s=10.0)
    clock.advance(5.0)
    again = reg.acquire_many("agent-a", "psu", ["channel:ch1"], ttl_s=20.0)
    check(first[0].id == again[0].id, "多资源续租保持 id", first[0].id)
    check(again[0].expires_at == clock.value + 20.0, "多资源续租顺延 expires_at",
          str(again[0].expires_at))
    check(len(reg.describe()["leases"]) == 1, "续租不产生第二条租约")

    # 与整机租约的原子互斥
    clock = FakeClock()
    reg = SharingRegistry(clock=clock)
    reg.acquire("agent-x", "psu", RESOURCE_INSTRUMENT)
    try:
        reg.acquire_many("agent-a", "psu", ["channel:ch1", "channel:ch3"])
        check(False, "整机被占时通道批量申请必须整体拒绝")
    except ConsoleError as exc:
        check(exc.error_type == "resource_busy", "整机挡住批量申请 → busy", exc.error_type)
    check(reg.describe()["leases"][0]["resource"] == RESOURCE_INSTRUMENT,
          "只有整机那条租约存在")

    # ---------------------------------------------------------------- [18]
    print("\n[18] fencing / 心跳 / 有界 TTL / 观察与写授权分离")
    clock = FakeClock()
    reg = SharingRegistry(clock=clock)
    granted = reg.acquire_many("agent-a", "psu", ["channel:ch1"], ttl_s=30.0)
    token = granted[0].id
    check(reg.validate("agent-a", [token], instrument="psu",
                       resources=["channel:ch1"])[0].id == token,
          "有效 lease id 可作为 fencing token")
    clock.advance(20.0)
    hb = reg.heartbeat({"id": "agent-a", "workspace": "proj"}, [token])
    check(hb["leases_refreshed"] == 1, "心跳只续显式列出的自有租约")
    clock.advance(20.0)  # 距初次 40s，但距心跳只有 20s
    check(reg.validate("agent-a", [token], instrument="psu",
                       resources=["channel:ch1"]), "心跳后租约仍有效")
    clock.advance(31.0)
    try:
        reg.validate("agent-a", [token], instrument="psu", resources=["channel:ch1"])
        check(False, "过期 fencing token 必须拒绝")
    except ConsoleError as exc:
        check(exc.error_type == "resource_busy" and
              exc.details.get("reason") == "stale_fencing_token",
              "过期 fencing token 拒绝且原因明确", exc.error_type)
    replacement = reg.acquire("agent-b", "psu", "channel:ch1")
    try:
        reg.validate("agent-a", [token], instrument="psu", resources=["channel:ch1"])
        check(False, "旧 token 不能在新 owner 之后复活")
    except ConsoleError:
        check(True, "旧 token 在新 owner 获得资源后仍无效")
    check(reg.validate("agent-b", [replacement.id], instrument="psu",
                       resources=["channel:ch1"]), "新 token 有效")

    # 整机租约覆盖通道；通道不反向覆盖整机
    whole = reg.acquire("agent-c", "sds", RESOURCE_INSTRUMENT)
    check(reg.validate("agent-c", [whole.id], instrument="sds",
                       resources=["channel:ch2"]), "整机租约覆盖通道写")
    try:
        reg.validate("agent-c", [whole.id], instrument="sds",
                     resources=[RESOURCE_INSTRUMENT])
        check(True, "整机租约当然覆盖整机")
    except ConsoleError as exc:
        check(False, "整机覆盖整机", exc.error_type)

    # shared 只允许观察，不许拿它写
    shared = reg.acquire("agent-d", "dg", "channel:ch1", mode=MODE_SHARED)
    try:
        reg.validate("agent-d", [shared.id], instrument="dg", resources=["channel:ch1"])
        check(False, "shared 租约不能授权写")
    except ConsoleError as exc:
        check(exc.details.get("reason") == "shared_lease_cannot_write",
              "shared 租约写授权被拒绝", exc.error_type)

    # 无 lease 列表的心跳不能续租；旧 leave 也不能清掉未列出的租约
    clock2 = FakeClock()
    reg2 = SharingRegistry(clock=clock2)
    lease = reg2.acquire("agent-a", "psu", "channel:ch1", ttl_s=10.0)
    reg2.heartbeat("agent-a")
    clock2.advance(11.0)
    check(reg2.describe()["leases"] == [], "不带 lease_ids 的心跳只保活观察，不续租")
    lease = reg2.acquire("agent-a", "psu", "channel:ch1", ttl_s=30.0)
    left = reg2.leave("agent-a", "psu")
    check(left["released"] == 0 and len(reg2.describe()["leases"]) == 1,
          "leave 不带 lease_ids 时不误释放租约")
    left = reg2.leave("agent-a", "psu", [lease.id])
    check(left["released"] == 1 and reg2.active_instruments() == [],
          "leave 显式释放并移出工作集")

    for bad in (float("inf"), float("nan"), 3601, 0, -1):
        try:
            reg2.acquire("agent-a", "psu", "channel:ch2", ttl_s=bad)
            check(False, f"非法 TTL 应拒绝：{bad}")
        except ConsoleError as exc:
            check(exc.error_type == "param_validation", f"非法 TTL 被拒绝：{bad}")

    # Mapping actor 在 release/conflicts 中必须按 id，而不是 str(dict)
    clock3 = FakeClock()
    reg3 = SharingRegistry(clock=clock3)
    actor = {"id": "agent-map", "label": "工程 A", "workspace": "D:/p"}
    lease = reg3.acquire(actor, "psu", "channel:ch1")
    check(reg3.conflicts("psu", "channel:ch1", actor=actor) == [],
          "Mapping actor 查冲突时不把自己当别人")
    check(reg3.release(actor, lease.id)["released"]["id"] == lease.id,
          "Mapping actor 能释放自己的租约")

    # ---------------------------------------------------------------- 收尾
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
