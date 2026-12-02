"""对等中控联邦的真机验收：本机中控挂载另一个中控（含级联），逐项核对转发语义。

为什么要单独一个脚本：单测用 httptest 验的是"代码逻辑对"，这里验的是"三个真的
hub 进程之间对不对"——配置落盘、热加载、租约落在对端、远程事件回流，这些只有
真进程才暴露得出来。结果留痕到 TEST_DATA/instrument_hub/，时间戳命名。

前提（脚本不负责起进程，只做检查）：
    A = 被验的本机中控（--base）
    B = 对端的对端（只提供一台 fake-psu）
    C = 对端，已挂载 B（--peer），所以从 A 看过去有一条级联设备

用法：
    python TEST_SCRIPTS/instrument_hub/verify_hub_federation_live.py \
        --base http://127.0.0.1:18766 --token <A 的令牌> \
        --peer http://127.0.0.1:18782 --peer-token <C 的令牌> \
        --peer-of-peer http://127.0.0.1:18781 --peer-of-peer-token <B 的令牌> \
        --config instrument_hub/run/dev/config.json

脚本会在 A 上添加一个远程源 `accept-c`，结束时删除它并把对端状态复原。
"""
from __future__ import annotations

import argparse
import datetime as dt
import json
import pathlib
import sys
import time
import urllib.error
import urllib.request
import uuid

ROOT = pathlib.Path(__file__).resolve().parents[2]
OUT_DIR = ROOT / "TEST_DATA" / "instrument_hub"
REMOTE_ID = "accept-c"

results: list[dict] = []


def check(name: str, ok: bool, detail: str = "") -> None:
    results.append({"name": name, "ok": bool(ok), "detail": detail})
    print(("PASS  " if ok else "FAIL  ") + name + (f"  — {detail}" if detail else ""))


def call(base: str, path: str, token: str = "", method: str = "GET", body=None,
         timeout: float = 40, headers: dict | None = None):
    data = json.dumps(body).encode("utf-8") if body is not None else None
    req = urllib.request.Request(base.rstrip("/") + path, data=data, method=method)
    req.add_header("Content-Type", "application/json")
    if token:
        req.add_header("Authorization", "Bearer " + token)
    for key, value in (headers or {}).items():
        req.add_header(key, value)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8")
            return resp.status, (json.loads(raw) if raw else None)
    except urllib.error.HTTPError as exc:
        raw = exc.read().decode("utf-8", "replace")
        try:
            return exc.code, json.loads(raw)
        except ValueError:
            return exc.code, {"raw": raw}
    except Exception as exc:  # 连接被拒等：不是 HTTP 错误，统一成 (0, {...})
        return 0, {"error": f"{type(exc).__name__}: {exc}"}


def instruments(base: str, token: str) -> dict:
    _, data = call(base, "/v1/instruments", token)
    return {i["id"]: i for i in (data or {}).get("instruments", [])}


def read_sse_frames(base: str, token: str, want: int = 1, timeout: float = 10,
                    trigger=None, match=None) -> tuple[list[dict], str]:
    """读 /v1/events/stream 的帧，返回 (帧列表, 错误说明)。

    为什么要自己解析：B5 的核心是"帧里有没有 event 字段"，那是**线上格式**，
    用 EventSource 的语义去验等于用同一个假设验自己。这里按 SSE 规范逐行解析。
    只收带 data 的帧；`retry:` 与 `:comment` 帧浏览器会忽略，这里也跳过。
    """
    import http.client
    from urllib.parse import urlsplit

    parts = urlsplit(base)
    conn = http.client.HTTPConnection(parts.hostname, parts.port or 80, timeout=timeout)
    frames: list[dict] = []
    try:
        path = (parts.path or "") + "/v1/events/stream"
        hdrs = {"Accept": "text/event-stream", "Host": parts.netloc}
        # 开放模式没有令牌：不带 Authorization（R3）。
        if token:
            hdrs["Authorization"] = "Bearer " + token
        conn.request("GET", path, headers=hdrs)
        resp = conn.getresponse()
        if resp.status != 200:
            return [], f"status={resp.status}"
        # 订阅已建立，现在触发一条事件（在另一个线程里，避免阻塞读循环）。
        if trigger is not None:
            import threading
            threading.Thread(target=trigger, daemon=True).start()
        current: dict[str, str] = {}
        # 读流有两个终止条件：
        #   * 收满 want 帧；
        #   * 给了 match 时，收到**第一条**满足谓词的帧就停——远程源重新挂载
        #     会先推一串 state.snapshot，不按谓词过滤就会被它们提前结束。
        while True:
            line = resp.fp.readline()
            if not line:
                break
            text = line.decode("utf-8", "replace").rstrip()
            if text == "":
                if current.get("data"):
                    frames.append(current)
                    current = {}
                    if match is not None:
                        if match(frames[-1]):
                            break
                    elif len(frames) >= want:
                        break
                continue
            if text.startswith(":"):
                continue
            key, _, value = text.partition(":")
            current[key.strip()] = value[1:] if value.startswith(" ") else value
    except Exception as exc:  # noqa: BLE001 - 网络异常统一成说明
        return frames, f"{type(exc).__name__}: {exc}"
    finally:
        conn.close()
    return frames, ""


def _sse_payload(frame: dict) -> dict:
    """取一帧 SSE 的 JSON 载荷（解析失败返回空 dict）。"""
    try:
        return json.loads(frame.get("data") or "{}")
    except ValueError:
        return {}


def _sse_instrument(frame: dict) -> str:
    return _sse_payload(frame).get("instrument") or ""


def field(base: str, token: str, inst: str, key: str):
    _, data = call(base, f"/v1/instruments/{inst}/state", token)
    return ((data or {}).get("state") or {}).get(key) or {}


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", required=True)
    # 令牌可选（R3）：开放模式是默认，局域网里没配令牌的对端才是常态。
    # 传了令牌就顺带验"不回传令牌"那几条，没传就跳过。
    ap.add_argument("--token", default="")
    ap.add_argument("--peer", required=True)
    ap.add_argument("--peer-token", default="")
    ap.add_argument("--peer-of-peer", required=True)
    ap.add_argument("--peer-of-peer-token", default="")
    ap.add_argument("--config", required=True, help="A 的 config.json，用来核对落盘")
    ap.add_argument("--keep", action="store_true", help="结束时保留远程源（给后续界面验收用）")
    args = ap.parse_args()
    A, C, B = args.base, args.peer, args.peer_of_peer
    cfg_path = pathlib.Path(args.config)

    # 清场：上次异常退出可能留下同名远程源
    call(A, f"/v1/remotes/{REMOTE_ID}", args.token, "DELETE")
    time.sleep(0.5)

    print("== 1. 探测（不落盘） ==")
    status, disc = call(A, "/v1/remotes/discover", args.token, "POST", {"url": C, "token": args.peer_token})
    found = {i.get("upstream_id"): i for i in (disc or {}).get("instruments", []) or []}
    check("探测返回 200 且 ok", status == 200 and bool((disc or {}).get("ok")), f"status={status}")
    check("探测到对端直管设备 fake-psu", "fake-psu" in found, ", ".join(found))
    check("探测到级联设备 b:fake-psu", "b:fake-psu" in found, ", ".join(found))
    casc = found.get("b:fake-psu") or {}
    hier = casc.get("hierarchy") or []
    # B8：从 A 看过去，级联设备的层级必须**含对端自己**（与挂载后一致）。
    # 旧实现原样透传上游的链，于是"直管设备显示 C、级联设备却不显示 C"。
    peer_label = (disc or {}).get("node_label") or ""
    check("级联设备带层级且至少两级", len(hier) >= 2, f"hierarchy={hier}")
    check("B8 级联层级含对端自己（与挂载视角一致）",
          bool(peer_label) and hier and hier[-1] == peer_label,
          f"hierarchy={hier} peer_label={peer_label!r}")
    check("B8 级联层级首段是上游来源", bool(hier) and hier[0] not in ("", peer_label),
          f"hierarchy={hier}")
    check("探测结果里直管设备标为 local", (found.get("fake-psu") or {}).get("origin") == "local",
          str((found.get("fake-psu") or {}).get("origin")))
    # B6：探测结果必须区分 online 与 reachable。
    direct = found.get("fake-psu") or {}
    check("B6 探测结果带 reachable 字段", "reachable" in direct, str(sorted(direct.keys()))[:200])
    check("B6 可达设备 reachable=true", direct.get("reachable") is True, repr(direct.get("reachable")))
    check("B6 online 仍保留（向后兼容）", "online" in direct, repr(direct.get("online")))
    # B7：探测结果用 upstream_id 标识对端设备。
    check("B7 探测结果用 upstream_id", all("upstream_id" in i for i in (disc or {}).get("instruments", []) or []),
          ", ".join(sorted({k for i in (disc or {}).get("instruments", []) for k in i})))
    if args.peer_token:
        raw = json.dumps(disc, ensure_ascii=False)
        check("探测响应不回传令牌", args.peer_token not in raw)
    else:
        print("SKIP  探测响应不回传令牌（开放模式，没有令牌可泄露）")

    print("== 2. 探测不可达的对端 ==")
    status, bad = call(A, "/v1/remotes/discover", args.token, "POST",
                       {"url": "http://127.0.0.1:18799", "token": "x"}, timeout=20)
    check("不可达时明确报错而不是空列表", not (status == 200 and (bad or {}).get("ok")),
          f"status={status} error={(bad or {}).get('error')}")

    print("== 3. 勾选导入并热加载 ==")
    body = {
        "id": REMOTE_ID, "label": "验收对端C", "badge": "实验室C",
        "url": C, "token": args.peer_token, "enabled": True,
        "instruments": [
            {"upstream_id": "fake-psu", "enabled": True},
            {"upstream_id": "b:fake-psu", "enabled": True, "badge": "台架B(经C)", "label": "B 号电源（经 C）"},
        ],
    }
    status, saved = call(A, "/v1/remotes", args.token, "POST", body)
    check("保存远程源成功", status == 200 and bool((saved or {}).get("ok")), f"status={status} {str(saved)[:160]}")
    time.sleep(1.0)
    inst = instruments(A, args.token)
    local_ids = [i for i in inst if ":" not in i]
    r1, r2 = f"{REMOTE_ID}:fake-psu", f"{REMOTE_ID}:b:fake-psu"
    check("本机设备仍在（没有被远程源顶掉）", len(local_ids) >= 1, f"{len(local_ids)} 台本机设备")
    check("导入的直管设备出现", r1 in inst, r1)
    check("导入的级联设备出现", r2 in inst, r2)
    a = inst.get(r1) or {}
    b = inst.get(r2) or {}
    check("远程设备 origin=remote", a.get("origin") == "remote", str(a.get("origin")))
    check("直管设备徽标取远程源徽标", a.get("badge") == "实验室C", repr(a.get("badge")))
    check("级联设备徽标取单台覆盖值", b.get("badge") == "台架B(经C)", repr(b.get("badge")))
    check("级联设备名称取单台覆盖值", b.get("label") == "B 号电源（经 C）", repr(b.get("label")))
    check("级联设备层级含对端", any("C" in str(x) for x in (b.get("hierarchy") or [])), str(b.get("hierarchy")))
    check("远程设备带完整能力表（操作与卡片）", bool(a.get("operations")) and bool(a.get("cards")),
          f"ops={len(a.get('operations') or [])} cards={sorted((a.get('cards') or {}).keys())}")
    # B7：每台设备（本地与远程）都必须带 upstream_id。
    local_inst = inst.get(local_ids[0]) if local_ids else {}
    check("B7 本地设备带 upstream_id 且等于自身 id",
          local_inst.get("upstream_id") == local_inst.get("id"),
          f"upstream_id={local_inst.get('upstream_id')!r} id={local_inst.get('id')!r}")
    check("B7 远程设备 upstream_id 是对端上的 id", a.get("upstream_id") == "fake-psu",
          repr(a.get("upstream_id")))
    check("B7 级联设备 upstream_id 是上游的级联 id", b.get("upstream_id") == "b:fake-psu",
          repr(b.get("upstream_id")))
    # B6：挂载视图里也要有 reachable。
    check("B6 挂载视图带 reachable", a.get("reachable") is True, repr(a.get("reachable")))

    print("== 3b. B9 已保存的远程源可以只凭 id 重新探测 ==")
    # 编辑页里令牌框是空的（令牌从不回传浏览器）。只传 id 也必须能探测，
    # 且用的是服务端存储的令牌。
    status, byid = call(A, "/v1/remotes/discover", args.token, "POST", {"id": REMOTE_ID})
    check("B9 仅凭 id 探测成功", status == 200 and bool((byid or {}).get("ok")),
          f"status={status} {str(byid)[:140]}")
    byid_ids = {i.get("upstream_id") for i in (byid or {}).get("instruments", []) or []}
    check("B9 仅凭 id 探测返回设备清单", "fake-psu" in byid_ids, ", ".join(sorted(byid_ids)))
    if args.peer_token:
        check("B9 探测响应不回传存储令牌", args.peer_token not in json.dumps(byid, ensure_ascii=False))
    else:
        print("SKIP  B9 探测响应不回传存储令牌（开放模式）")
    status, _ = call(A, "/v1/remotes/discover", args.token, "POST", {"id": "no-such-remote"})
    check("B9 未知 id 明确报错", status != 200, f"status={status}")

    print("== 4. 落盘与令牌不外泄 ==")
    cfg = json.loads(cfg_path.read_text(encoding="utf-8"))
    entry = next((r for r in cfg.get("remotes", []) if r.get("id") == REMOTE_ID), None)
    check("远程源已写入 config.json", entry is not None)
    check("勾选清单已写入 config.json", entry is not None and len(entry.get("instruments") or []) == 2,
          json.dumps((entry or {}).get("instruments"), ensure_ascii=False))
    _, listing = call(A, "/v1/remotes", args.token)
    if args.peer_token:
        check("GET /v1/remotes 不回传令牌", args.peer_token not in json.dumps(listing or {}, ensure_ascii=False))
    else:
        print("SKIP  GET /v1/remotes 不回传令牌（开放模式）")
    listed = next((r for r in (listing or {}).get("remotes", []) if r.get("id") == REMOTE_ID), {})
    check("GET /v1/remotes 报告可达", bool(listed.get("reachable")), str(listed.get("error")))

    print("== 5. 状态经转发读取 ==")
    # 注意：fake-psu **没有** connection 字段（纯内存设备不报连接状态），
    # 所以这里不能要求 connection=='ok'。判据改为：voltage_v 是数值，
    # 且与对端读到的值一致——这才是"经转发读到的是同一台设备"。
    volt = field(A, args.token, r1, "voltage_v")
    v_peer = field(C, args.peer_token, "fake-psu", "voltage_v")
    check("经 A 读到远程设备的数值状态",
          isinstance(volt.get("value"), (int, float)),
          f"voltage_v={volt.get('value')!r}")
    check("经 A 读到的值等于对端的值",
          isinstance(volt.get("value"), (int, float))
          and volt.get("value") == v_peer.get("value"),
          f"A={volt.get('value')!r} C={v_peer.get('value')!r}")

    print("== 6. 租约落在对端 ==")
    actor = {"X-InstrumentHub-Actor": "acceptor"}
    status, lease = call(A, "/v1/leases", args.token, "POST", {
        "instrument": r1, "resource": "instrument", "mode": "exclusive",
        "purpose": "federation acceptance", "ttl_seconds": 120}, headers=actor)
    lease = lease or {}
    lid = lease.get("id") or ""
    check("经 A 取到租约", status == 200 and bool(lid), f"status={status} id={lid}")
    check("租约 ID 带远程源前缀", lid.startswith(REMOTE_ID + ":"), lid)
    _, c_leases = call(C, "/v1/leases", args.peer_token)
    c_ids = {l["id"]: l for l in (c_leases or {}).get("leases", [])}
    upstream_lease = lid.split(":", 1)[1] if ":" in lid else lid
    on_c = c_ids.get(upstream_lease)
    check("对端上存在同一条租约（独占权在对端）", on_c is not None, f"对端租约 {list(c_ids)}")
    check("对端租约指向对端自己的设备 ID", (on_c or {}).get("instrument") == "fake-psu",
          str((on_c or {}).get("instrument")))
    check("对端能看到发起方身份", bool((on_c or {}).get("owner")) and "acceptor" in str((on_c or {}).get("owner")),
          repr((on_c or {}).get("owner")))

    print("== 7. 操作经转发执行 ==")
    ft = lease.get("fencing_token") or ""
    target = 12.5
    req = {"arguments": {"voltage_v": target}, "request_id": uuid.uuid4().hex,
           "lease_id": lid, "fencing_token": ft, "source": "human"}
    status, out = call(A, f"/v1/instruments/{r1}/operations/set_voltage", args.token, "POST", req, headers=actor)
    check("经 A 执行设定成功", status == 200 and bool((out or {}).get("ok")), f"status={status} {str(out)[:160]}")
    check("返回体里的设备 ID 是本机路由 ID", (out or {}).get("instrument") == r1, str((out or {}).get("instrument")))
    v_a = field(A, args.token, r1, "voltage_v").get("value")
    v_c = field(C, args.peer_token, "fake-psu", "voltage_v").get("value")
    check("A 看到的设定值已更新", v_a == target, repr(v_a))
    check("对端上的设定值真的变了（操作在对端执行）", v_c == target, repr(v_c))
    status, again = call(A, f"/v1/instruments/{r1}/operations/set_voltage", args.token, "POST", req, headers=actor)
    check("同一 request_id 重发不报错（幂等）", status == 200 and (again or {}).get("ok") is True,
          f"status={status} error={(again or {}).get('error')}")
    status, noperm = call(A, f"/v1/instruments/{r1}/operations/set_current_limit", args.token, "POST",
                          {"arguments": {"current_limit_a": 0.5}, "request_id": uuid.uuid4().hex})
    check("无租约的写操作被拒（转发不绕过授权）", status != 200 and "lease" in json.dumps(noperm),
          f"status={status} {noperm}")

    print("== 8. 释放租约 ==")
    # 释放必须带**与获取时相同**的 X-InstrumentHub-Actor：租约归属是
    # actor 级的，换一个身份去释放会被拒（"lease belongs to another actor"）。
    status, _ = call(A, f"/v1/leases/{lid}/release", args.token, "POST",
                     {"reason": "acceptance done"}, headers=actor)
    _, c_leases = call(C, "/v1/leases", args.peer_token)
    check("经 A 释放后对端租约消失", status == 200 and upstream_lease not in [l["id"] for l in (c_leases or {}).get("leases", [])],
          f"status={status}")

    print("== 9. 对端自己发生的操作回流到 A 的事件流 ==")
    # 注意：远程事件是**实时转发**到 A 的 SSE 订阅者，**不写 A 的事件表**
    # （A 只索引别人的设备，不复制别人的日志）。所以这里必须读 live stream，
    # 不能读 /v1/events/resume——那是本地表。
    #
    # 顺序很关键：先建立订阅，再触发对端操作，否则事件在订阅之前就发完了。
    def peer_op(v_target):
        """在对端上用独立租约做一次写操作，返回是否成功。"""
        _, cl = call(C, "/v1/leases", args.peer_token, "POST", {
            "instrument": "fake-psu", "resource": "instrument", "mode": "exclusive",
            "purpose": "c-direct", "ttl_seconds": 60}, headers=actor)
        cl = cl or {}
        if not cl.get("id"):
            return False, "对端没发租约"
        st, out = call(C, "/v1/instruments/fake-psu/operations/set_voltage", args.peer_token, "POST", {
            "arguments": {"voltage_v": v_target}, "request_id": uuid.uuid4().hex,
            "lease_id": cl.get("id"), "fencing_token": cl.get("fencing_token"), "source": "human"},
            headers=actor)
        call(C, f"/v1/leases/{cl.get('id')}/release", args.peer_token, "POST",
             {"reason": "done"}, headers=actor)
        return (st == 200 and bool((out or {}).get("ok"))), f"status={st}"

    print("== 9b. B1 经 API 添加的远程源仍能收到事件 ==")
    # 缺陷的复现路径：远程源是**经 POST /v1/remotes 添加**的（走 HTTP 请求
    # 上下文）。旧实现用请求 ctx 派生远程运行上下文，请求一返回 SSE 订阅
    # 就死了 → 一条事件都收不到；而重启后从配置加载（用 hub 自己的 ctx）正常。
    #
    # 这里显式"删掉再经 API 重新添加"，正好落在缺陷路径上。
    call(A, f"/v1/remotes/{REMOTE_ID}", args.token, "DELETE")
    time.sleep(0.5)
    status, _ = call(A, "/v1/remotes", args.token, "POST", body)
    check("B1 远程源经 API 重新添加成功", status == 200, f"status={status}")
    time.sleep(1.0)

    # 订阅 A 的实时事件流，然后在对端触发操作。
    # 用 match 过滤到"属于这台远程设备"的帧为止：重新挂载会先推一串
    # state.snapshot，不按设备过滤会被它们提前结束。
    # 结果先写进容器再让 read_sse_frames 返回：谓词命中时 trigger 线程可能
    # 还在从 peer_op 返回的路上（事件由对端服务端先发出），直接断言 ok_op
    # 会读到 False。这里把"写结果"与"发事件"拆开：先记录结果，再发操作。
    ok_op, op_detail = [False], [""]
    def trigger_b1():
        time.sleep(0.8)
        ok, detail = peer_op(7.5)
        ok_op[0], op_detail[0] = ok, detail
    # 谓词要等到 **operation.completed**：lease.acquired 会先到，那时
    # peer_op 还没返回（ok_op 尚未置位），断言会误报"写操作失败"。
    frames, frame_err = read_sse_frames(
        A, args.token, timeout=20, trigger=trigger_b1,
        match=lambda f: (_sse_instrument(f) == r1
                         and _sse_payload(f).get("type") == "operation.completed"))
    # 事件是服务端推的，可能比 peer_op 的 HTTP 响应先到客户端；给 trigger
    # 线程一点时间把结果写进 ok_op 再断言。
    for _ in range(40):
        if ok_op[0]:
            break
        time.sleep(0.05)
    check("B1 对端写操作成功（事件的前提）", ok_op[0], op_detail[0])
    b1_frames = [f for f in frames if _sse_instrument(f) == r1]
    check("B1 经 API 添加的远程源仍转发事件", bool(b1_frames),
          frame_err or f"{len(frames)} 帧，属于 {r1} 的 {len(b1_frames)} 帧")
    # remote / summary 在 event.payload 里（信封是 seq/type/instrument/...）。
    b1_payloads = [_sse_payload(f).get("payload") or {} for f in b1_frames]
    check("B1 转发事件带 remote 标记",
          any(p.get("remote") == REMOTE_ID for p in b1_payloads),
          str(b1_payloads[0])[:120] if b1_payloads else "无")
    summaries = [p.get("summary") for p in b1_payloads]
    check("B1 转发事件带单行摘要", any(isinstance(x, str) and x for x in summaries),
          str([x for x in summaries if x][:2]))
    check("B1 转发事件载荷不含大数组",
          all(len(json.dumps(_sse_payload(f))) < 4000 for f in frames),
          f"最大载荷 {max([len(json.dumps(_sse_payload(f))) for f in frames] or [0])} 字节")

    print("== 9c. B2 对端改动后本机状态缓存会刷新 ==")
    # 对端自己改值（不经过 A），A 的 /state 必须跟上——UI 每次事件都会重读
    # 状态，缓存不刷新就会一直显示旧值。
    _, cl2 = call(C, "/v1/leases", args.peer_token, "POST", {
        "instrument": "fake-psu", "resource": "instrument", "mode": "exclusive",
        "purpose": "b2-check", "ttl_seconds": 60}, headers=actor)
    cl2 = cl2 or {}
    call(C, "/v1/instruments/fake-psu/operations/set_voltage", args.peer_token, "POST", {
        "arguments": {"voltage_v": 4.0}, "request_id": uuid.uuid4().hex,
        "lease_id": cl2.get("id"), "fencing_token": cl2.get("fencing_token"), "source": "human"},
        headers=actor)
    call(C, f"/v1/leases/{cl2.get('id')}/release", args.peer_token, "POST", {"reason": "done"}, headers=actor)
    refreshed = None
    deadline = time.time() + 6.0
    while time.time() < deadline:
        refreshed = field(A, args.token, r1, "voltage_v").get("value")
        if refreshed == 4.0:
            break
        time.sleep(0.25)
    check("B2 对端改动后 A 的状态缓存已刷新", refreshed == 4.0, f"voltage_v={refreshed!r}")

    print("== 9d. B5 SSE 帧是默认类型（浏览器能收到） ==")
    # 先起一个读流线程，再触发一条事件——事件流只推"之后"发生的事，
    # 不先订阅就会等成超时。
    # 用**本地**设备产生事件：远程帧只在别人动设备时才有，等它容易超时；
    # 这里验的是帧格式（B5），来源无所谓。
    # 取一张本地租约——lease.acquired 一定会写事件（meta 修改不写）。
    def trigger_b5():
        call(A, "/v1/leases", args.token, "POST", {
            "instrument": "fake-psu", "resource": "instrument", "mode": "observe",
            "purpose": "b5-frame-check", "ttl_seconds": 30})
    frames, frame_err = read_sse_frames(A, args.token, want=1, timeout=15, trigger=trigger_b5)
    check("B5 能读到 SSE 帧", frame_err == "" and len(frames) > 0, frame_err or f"{len(frames)} 帧")
    if frames:
        bad = [f for f in frames if f.get("event") not in (None, "", "message")]
        check("B5 帧不带 event 字段（否则 onmessage 永不触发）", not bad,
              str(bad[:2]) if bad else f"{len(frames)} 帧均为默认类型")
        check("B5 帧带 id 与 data", all(f.get("id") and f.get("data") for f in frames),
              str(frames[0])[:160])
        typed = []
        for f in frames:
            try:
                typed.append(json.loads(f.get("data") or "{}").get("type"))
            except ValueError:
                typed.append(None)
        check("B5 data 里自述 type（消费方据此分发）", all(typed), str(typed[:4]))

    print("== 9e. 远程来源的事件写入本机事件库（与本地仪器同等对待） ==")
    # 产品决定（2026-12-01，用户）：远程只是一种来源，事件与本地仪器同等对待——
    # 既要在线转发，也要写进本机事件库，否则重启后事件页看不到别人在对端做了什么，
    # 带游标续传的 agent 也会漏掉这段历史。
    _, ev_before = call(A, "/v1/events/resume?since_seq=0", args.token)
    seq_before = (ev_before or {}).get("snapshot_seq") or 0
    _, cl = call(C, "/v1/leases", args.peer_token, "POST", {
        "instrument": "fake-psu", "resource": "instrument", "mode": "exclusive", "purpose": "persist-check", "ttl_seconds": 60})
    cl = cl or {}
    status, op = call(C, "/v1/instruments/fake-psu/operations/set_voltage", args.peer_token, "POST", {
        "arguments": {"voltage_v": 8.0}, "request_id": uuid.uuid4().hex,
        "lease_id": cl.get("id"), "fencing_token": cl.get("fencing_token"), "source": "human"})
    check("9e 对端直接操作成功（写入事件库的前提）", status == 200 and (op or {}).get("ok") is True,
          f"status={status} err={(op or {}).get('error')}")
    call(C, f"/v1/leases/{cl.get('id')}/release", args.peer_token, "POST", {"reason": "done"})
    time.sleep(2.5)
    _, ev_after = call(A, f"/v1/events/resume?since_seq={seq_before}", args.token)
    mine = [e for e in ((ev_after or {}).get("replay_events") or []) if e.get("instrument") == r1]
    check("9e 远程来源的事件出现在本机事件库", len(mine) > 0, f"{len(mine)} 条属于 {r1}")
    if mine:
        seqs = [e.get("seq") for e in mine]
        check("9e 写入的事件有本机序号（可续传、可分页）", all(isinstance(s, int) and s > seq_before for s in seqs), str(seqs))
        check("9e 保留来源标记", all((e.get("payload") or {}).get("remote") == REMOTE_ID for e in mine),
              str([(e.get("payload") or {}).get("remote") for e in mine]))
        check("9e 带单行摘要", any(isinstance((e.get("payload") or {}).get("summary"), str) for e in mine),
              str((mine[0].get("payload") or {}).get("summary"))[:60])

    print("== 10. 徽标与名称编辑落盘 ==")
    status, upd = call(A, f"/v1/instruments/{r1}/meta", args.token, "POST", {"badge": "C 台电源", "label": "C 号电源（已改名）"})
    inst = instruments(A, args.token)
    got = inst.get(r1) or {}
    check("徽标修改即时生效", (got.get("badge") == "C 台电源") and (got.get("label") == "C 号电源（已改名）"),
          f"badge={got.get('badge')!r} label={got.get('label')!r}")
    cfg = json.loads(cfg_path.read_text(encoding="utf-8"))
    entry = next((r for r in cfg.get("remotes", []) if r.get("id") == REMOTE_ID), {})
    pick = next((p for p in entry.get("instruments", []) if p.get("upstream_id") == "fake-psu"), {})
    check("徽标修改写入 config.json", pick.get("badge") == "C 台电源", json.dumps(pick, ensure_ascii=False))
    call(A, f"/v1/instruments/{r1}/meta", args.token, "POST", {"badge": "实验室C", "label": "C 号电源"})

    if not args.keep:
        print("== 11. 移除远程源 ==")
        status, _ = call(A, f"/v1/remotes/{REMOTE_ID}", args.token, "DELETE")
        inst = instruments(A, args.token)
        check("移除后远程设备消失", status == 200 and r1 not in inst and r2 not in inst, f"status={status}")
        cfg = json.loads(cfg_path.read_text(encoding="utf-8"))
        check("移除后 config.json 不再有该远程源", all(r.get("id") != REMOTE_ID for r in cfg.get("remotes", [])))

    # 复原对端状态
    call(C, "/v1/instruments/fake-psu/operations/set_voltage", args.peer_token, "POST",
         {"arguments": {"voltage_v": 0}, "request_id": uuid.uuid4().hex})

    failed = [r for r in results if not r["ok"]]
    OUT_DIR.mkdir(parents=True, exist_ok=True)
    stamp = dt.datetime.now().strftime("%Y%m%d_%H%M%S")
    out = OUT_DIR / f"{stamp}_federation_live.json"
    out.write_text(json.dumps({"at": dt.datetime.now().isoformat(), "results": results}, ensure_ascii=False, indent=2),
                   encoding="utf-8")
    print(f"\n结果：{len(results) - len(failed)} 通过 / {len(failed)} 失败    留痕：{out}")
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
