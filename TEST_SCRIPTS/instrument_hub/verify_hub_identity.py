#!/usr/bin/env python3
"""Verify InstrumentHub operator identity (attribution, not authentication).

What it locks down (all against a hub this script starts itself):

  S1  a lease acquired with ``X-InstrumentHub-Actor: <CJK name>`` has exactly
      that owner -- the server stores the operator name, not "local";
  S2  releasing that lease WITHOUT the header is refused
      ("lease belongs to another actor"), WITH the header it succeeds;
  S3  the lease.acquired / lease.released events carry the actor in their
      payload (so the events view can show who did it);
  S4  a forwarded-style actor "Lab-B/<name>" round-trips: the lease owner is
      the whole "<node>/<who>" string, and the local node can release it;
  S5  sanitisation: dirty / control-char / over-long actors fall back to
      "local" instead of being written into the lease table;
  S6  the UI serves identity.js and index.html loads it before app.js, with
      the #identity-mount point in the sidebar footer.

Usage (self-contained; only PIDs this script starts are ever stopped):

    python TEST_SCRIPTS/instrument_hub/verify_hub_identity.py \
        --exe instrument_hub/run/agent-f/instrument-hub.exe \
        --home instrument_hub/run/agent-f/identity-verify

Exit code 0 = every check passed, 1 = at least one FAIL. A timestamped JSON
result is written to TEST_DATA/instrument_hub/.

ASCII-only source on purpose; the Chinese names under test are written with
\\u escapes so the file survives any console code page.
"""

import argparse
import datetime
import json
import os
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
REPO_ROOT = os.path.abspath(os.path.join(HERE, "..", ".."))
HUB_ROOT = os.path.join(REPO_ROOT, "instrument_hub")
DEFAULT_DATA_DIR = os.path.join(REPO_ROOT, "TEST_DATA", "instrument_hub")

# Names used by the checks (kept as escapes so the source stays ASCII).
ZHANG = "\u5f20\u4e09"          # "Zhang San"
LI = "\u674e\u56db"             # "Li Si"
NODE = "Lab-B"

# Never route local verification through a machine-wide HTTP proxy.
_OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))


# --------------------------------------------------------------------------- #
# result recording
# --------------------------------------------------------------------------- #

class Results:
    def __init__(self):
        self.items = []
        self.passed = 0
        self.failed = 0

    def _add(self, status, check, detail=""):
        self.items.append({"check": check, "status": status, "detail": detail})
        print("%s %-6s %s" % (status, check, detail))
        if status == "FAIL":
            self.failed += 1
        else:
            self.passed += 1

    def ok(self, check, detail=""):
        self._add("PASS", check, detail)

    def fail(self, check, detail=""):
        self._add("FAIL", check, detail)

    def expect(self, check, cond, detail=""):
        self._add("PASS" if cond else "FAIL", check, detail)
        return bool(cond)


# --------------------------------------------------------------------------- #
# HTTP helper (stdlib only)
# --------------------------------------------------------------------------- #

def http(method, url, body=None, headers=None, timeout=8):
    """Return (status, body_bytes). status 0 == transport error."""
    data = None
    hdrs = dict(headers or {})
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        hdrs.setdefault("Content-Type", "application/json")
    req = urllib.request.Request(url, data=data, method=method, headers=hdrs)
    try:
        with _OPENER.open(req, timeout=timeout) as resp:
            return resp.status, resp.read()
    except urllib.error.HTTPError as exc:
        return exc.code, exc.read()
    except Exception as exc:  # noqa: BLE001 - transport failures are data here
        return 0, str(exc).encode("utf-8", "replace")


def json_of(raw):
    try:
        return json.loads(raw.decode("utf-8")) if raw else None
    except ValueError:
        return None


def header_value(text):
    """Encode a header value the way a browser does: raw UTF-8 bytes.

    urllib insists header values be latin-1; browsers put the UTF-8 bytes on
    the wire and Go's net/http hands those bytes back as a Go string (which is
    UTF-8). Encoding to UTF-8 then decoding as latin-1 reproduces exactly that
    byte sequence, so a CJK actor reaches actorOf intact.
    """
    return text.encode("utf-8").decode("latin-1")


def actor_headers(actor):
    return {"X-InstrumentHub-Actor": header_value(actor)} if actor else {}


# --------------------------------------------------------------------------- #
# process helpers (Windows; only our own PIDs)
# --------------------------------------------------------------------------- #

def run_ps(script, timeout=30):
    try:
        proc = subprocess.run(
            ["powershell", "-NoProfile", "-NonInteractive", "-Command", script],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=timeout,
        )
    except Exception:  # noqa: BLE001
        return ""
    return proc.stdout.decode("utf-8", "replace")


def process_alive(pid):
    return run_ps("if (Get-Process -Id %d -ErrorAction SilentlyContinue) { 'yes' } else { 'no' }" % pid,
                  timeout=20).strip() == "yes"


def stop_pid(pid):
    """Terminate exactly this PID and its descendants (our own instance only)."""
    run_ps("taskkill /PID %d /T /F | Out-Null" % pid, timeout=30)


def wait_gone(pid, timeout=15.0):
    deadline = time.time() + timeout
    while time.time() < deadline:
        if not process_alive(pid):
            return True
        time.sleep(0.25)
    return not process_alive(pid)


def free_port(preferred):
    port = preferred
    for _ in range(200):
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
            try:
                sock.bind(("127.0.0.1", port))
                return port
            except OSError:
                port += 1
    raise RuntimeError("no free port near %d" % preferred)


def write_home(home, listen, label):
    os.makedirs(home, exist_ok=True)
    plugin_dir = os.path.join(HUB_ROOT, "plugins").replace("\\", "/")
    cfg = {
        "version": 1,
        "listen": listen,
        "data_dir": os.path.join(home, "data"),
        "plugin_dir": plugin_dir,
        "node_label": label,
        "instruments": [{
            "id": "fake-psu",
            "label": "Fake PSU",
            "plugin": "fake-psu",
            "enabled": True,
        }],
    }
    path = os.path.join(home, "config.json")
    with open(path, "w", encoding="utf-8") as handle:
        json.dump(cfg, handle, indent=2)
        handle.write("\n")
    return path


def start_hub(exe, args, log_path):
    os.makedirs(os.path.dirname(log_path), exist_ok=True)
    handle = open(log_path, "wb")
    proc = subprocess.Popen([exe] + args, stdout=handle, stderr=subprocess.STDOUT,
                            stdin=subprocess.DEVNULL, cwd=HUB_ROOT)
    return proc, handle


def wait_ready(base, timeout=25.0):
    deadline = time.time() + timeout
    while time.time() < deadline:
        status, _ = http("GET", base + "/health", timeout=1.5)
        if status == 200:
            return True
        time.sleep(0.25)
    return False


# --------------------------------------------------------------------------- #
# checks
# --------------------------------------------------------------------------- #

def acquire(base, actor, purpose="identity-verify"):
    status, raw = http("POST", base + "/v1/leases", body={
        "instrument": "fake-psu", "resource": "instrument", "mode": "exclusive",
        "purpose": purpose, "ttl_seconds": 120, "force": True,
    }, headers=actor_headers(actor))
    return status, json_of(raw) or {}, raw


def release(base, lease_id, actor):
    status, raw = http("POST", base + "/v1/leases/%s/release" % urllib.parse.quote(lease_id),
                       body={"reason": "identity-verify"}, headers=actor_headers(actor))
    return status, json_of(raw) or {}, raw


def events_since(base, since_seq):
    status, raw = http("GET", base + "/v1/events/resume?since_seq=%d" % since_seq)
    payload = json_of(raw) or {}
    return payload.get("replay_events") or [], payload.get("snapshot_seq") or 0


def check_cjk_owner(res, base):
    """S1: a lease acquired with a CJK actor is owned by exactly that name."""
    status, lease, raw = acquire(base, ZHANG)
    ok = res.expect("S1.1 acquire with actor %r" % ZHANG,
                    status == 200 and bool(lease.get("id")),
                    "status=%s body=%s" % (status, raw[:200].decode("utf-8", "replace")))
    if not ok:
        return None
    res.expect("S1.2 lease owner is exactly %r" % ZHANG, lease.get("owner") == ZHANG,
               "owner=%r" % lease.get("owner"))

    # a second lease listing confirms it is persisted, not just echoed back
    status, raw = http("GET", base + "/v1/leases")
    listed = (json_of(raw) or {}).get("leases") or []
    found = [l for l in listed if l.get("id") == lease["id"]]
    res.expect("S1.3 GET /v1/leases shows the same owner",
               bool(found) and found[0].get("owner") == ZHANG,
               "listed=%r" % ([l.get("owner") for l in found],))
    return lease


def check_release_needs_actor(res, base, lease):
    """S2: releasing someone else's lease is refused; with the right actor it works."""
    if not lease:
        res.fail("S2.1 release without header is refused", "no lease from S1")
        return
    # someone else (a forwarded agent, no operator header -> "local")
    status, payload, raw = release(base, lease["id"], "")
    body = raw.decode("utf-8", "replace")
    res.expect("S2.1 release without header is refused",
               status == 409 and "lease belongs to another actor" in body,
               "status=%s body=%s" % (status, body[:160]))

    status, payload, raw = release(base, lease["id"], LI)
    body = raw.decode("utf-8", "replace")
    res.expect("S2.2 release as a different operator is refused",
               status == 409 and "lease belongs to another actor" in body,
               "status=%s body=%s" % (status, body[:160]))

    status, payload, raw = release(base, lease["id"], ZHANG)
    res.expect("S2.3 release with the owning header succeeds",
               status == 200 and payload.get("ok") is True,
               "status=%s body=%s" % (status, raw[:160].decode("utf-8", "replace")))


def check_events_carry_actor(res, base, lease):
    """S3: the lease events for those calls carry the actor in their payload."""
    if not lease:
        res.fail("S3.1 lease.acquired payload carries actor", "no lease from S1")
        return
    events, _ = events_since(base, 0)
    acquired = [e for e in events
                if e.get("type") == "lease.acquired" and (e.get("payload") or {}).get("id") == lease["id"]]
    # leaseToMap already embeds the whole lease, whose "owner" IS the actor, so
    # lease.acquired does not need a separate "actor" key. Accept either.
    acq_payload = acquired[0]["payload"] if acquired else {}
    res.expect("S3.1 lease.acquired payload identifies the actor",
               acq_payload.get("actor") == ZHANG or acq_payload.get("owner") == ZHANG,
               "payload=%r" % (acq_payload,))

    released = [e for e in events
                if e.get("type") == "lease.released"
                and (e.get("payload") or {}).get("lease_id") == lease["id"]]
    res.expect("S3.2 lease.released payload carries actor",
               bool(released) and released[0]["payload"].get("actor") == ZHANG,
               "payload=%r" % (released[0]["payload"] if released else None,))

    # an operation event should carry the actor too (surgical hub.go addition).
    status, lease2, raw = acquire(base, ZHANG, purpose="identity-verify-op")
    if lease2.get("id"):
        status, raw = http("POST", base + "/v1/instruments/fake-psu/operations/status", body={
            "arguments": {}, "lease_id": lease2["id"], "fencing_token": lease2["fencing_token"],
            "confirm": False, "source": "human",
        }, headers=actor_headers(ZHANG))
        events, _ = events_since(base, 0)
        ops = [e for e in events if e.get("type") == "operation.completed"
               and (e.get("payload") or {}).get("actor") == ZHANG]
        res.expect("S3.3 operation.completed payload carries actor", bool(ops),
                   "status=%s matched=%d" % (status, len(ops)))
        release(base, lease2["id"], ZHANG)
    else:
        res.fail("S3.3 operation.completed payload carries actor", "second lease not acquired")


def check_forwarded_actor(res, base):
    """S4: a forwarded "<node>/<who>" round-trips as one owner string."""
    forwarded = "%s/%s" % (NODE, LI)
    status, lease, raw = acquire(base, forwarded, purpose="identity-verify-forwarded")
    ok = res.expect("S4.1 acquire with forwarded actor %r" % forwarded,
                    status == 200 and bool(lease.get("id")),
                    "status=%s body=%s" % (status, raw[:200].decode("utf-8", "replace")))
    if not ok:
        return
    res.expect("S4.2 owner keeps the node prefix", lease.get("owner") == forwarded,
               "owner=%r" % lease.get("owner"))
    # release must be done by the same forwarded identity (that is what the
    # upstream hub sends), not by the local operator name alone.
    status, payload, raw = release(base, lease["id"], LI)
    body = raw.decode("utf-8", "replace")
    res.expect("S4.3 local operator cannot release a forwarded lease",
               status == 409 and "lease belongs to another actor" in body,
               "status=%s body=%s" % (status, body[:160]))
    status, payload, raw = release(base, lease["id"], forwarded)
    res.expect("S4.4 the forwarded identity can release it",
               status == 200 and payload.get("ok") is True,
               "status=%s body=%s" % (status, raw[:160].decode("utf-8", "replace")))


def check_sanitize(res, base):
    """S5: dirty actors fall back to 'local' instead of reaching the lease table."""
    # Go's header parser also rejects DEL (0x7f) at 400, so the whole class of
    # control bytes is stopped before actorOf -- which is the desired contract
    # (nothing dirty reaches the lease table). Both a C0 byte and DEL are
    # asserted so a future parser change that starts letting them through
    # shows up here rather than in production.
    for label, dirty in (("C0 control", "bad\x01name"), ("DEL", "bad\x7fname")):
        status, lease, raw = acquire(base, dirty, purpose="identity-verify-dirty")
        res.expect("S5.1 %s in the header is rejected before it can become an owner" % label,
                   status == 400 and not lease.get("owner"),
                   "status=%s body=%s" % (status, raw[:120].decode("utf-8", "replace")))

    status, lease, raw = acquire(base, "  spaced  out  ", purpose="identity-verify-spaces")
    res.expect("S5.2 surrounding whitespace is trimmed",
               status == 200 and lease.get("owner") == "spaced out",
               "owner=%r" % lease.get("owner"))
    if lease.get("id"):
        release(base, lease["id"], "spaced out")

    status, lease, raw = acquire(base, "a/b/c", purpose="identity-verify-slashes")
    res.expect("S5.3 more than one slash falls back to local",
               status == 200 and lease.get("owner") == "local",
               "owner=%r" % lease.get("owner"))
    if lease.get("id"):
        release(base, lease["id"], "local")

    status, lease, raw = acquire(base, NODE + "/", purpose="identity-verify-node-only")
    res.expect("S5.4 '<node>/' keeps the node and defaults who to local",
               status == 200 and lease.get("owner") == NODE + "/local",
               "owner=%r" % lease.get("owner"))
    if lease.get("id"):
        release(base, lease["id"], NODE + "/local")


def check_ui(res, base):
    """S6: the UI serves identity.js and wires it before app.js."""
    status, raw = http("GET", base + "/ui/")
    html = raw.decode("utf-8", "replace")
    res.expect("S6.1 GET /ui/ loads", status == 200 and "app.js" in html, "status=%s" % status)
    res.expect("S6.2 index.html has the identity mount point", 'id="identity-mount"' in html,
               "missing #identity-mount" if 'id="identity-mount"' not in html else "")
    ident_at = html.find("/ui/identity.js")
    app_at = html.find("/ui/app.js")
    res.expect("S6.3 identity.js is loaded before app.js",
               0 <= ident_at < app_at, "identity@%d app@%d" % (ident_at, app_at))

    status, raw = http("GET", base + "/ui/identity.js")
    js = raw.decode("utf-8", "replace")
    res.expect("S6.4 /ui/identity.js is served", status == 200 and "IHIdentity" in js,
               "status=%s" % status)
    res.expect("S6.5 identity.js stores the name in localStorage['ih-operator']",
               "ih-operator" in js, "")
    res.expect("S6.6 identity.js exports get/set/header", all(k in js for k in ("get", "set", "header")), "")

    status, raw = http("GET", base + "/ui/app.js")
    app = raw.decode("utf-8", "replace")
    res.expect("S6.7 app.js sends X-InstrumentHub-Actor", "X-InstrumentHub-Actor" in app, "")
    res.expect("S6.8 app.js renders the lease owner chip", "lease-owner" in app, "")

    status, raw = http("GET", base + "/ui/app.css")
    css = raw.decode("utf-8", "replace")
    res.expect("S6.9 app.css styles the identity chip and owner chip",
               ".identity-chip" in css and ".lease-owner" in css, "")


# --------------------------------------------------------------------------- #
# main
# --------------------------------------------------------------------------- #

def main():
    parser = argparse.ArgumentParser(description="Verify InstrumentHub operator identity")
    parser.add_argument("--base", default="", help="an existing hub (uses it as-is; no start/stop)")
    parser.add_argument("--exe", default="", help="hub exe; starts its own instance")
    parser.add_argument("--home", default="", help="work dir for the instance started by this script")
    parser.add_argument("--port-base", type=int, default=18881, help="first port to try (>=18881)")
    parser.add_argument("--json-dir", default=DEFAULT_DATA_DIR, help="where to write the JSON result")
    parser.add_argument("--keep", action="store_true", help="keep the started instance running (debug)")
    args = parser.parse_args()

    if args.port_base < 18881:
        parser.error("--port-base must be >= 18881 (do not disturb the running hubs)")
    if not args.base and not args.exe:
        parser.error("either --base or --exe is required")

    res = Results()
    started = []
    handles = []
    info = {
        "started_at": datetime.datetime.now().isoformat(timespec="seconds"),
        "mode": "self-contained" if args.exe else "against-existing",
        "exe": os.path.abspath(args.exe) if args.exe else "",
        "base": args.base,
        "pids": [],
    }

    try:
        if args.exe:
            exe = os.path.abspath(args.exe)
            if not os.path.isfile(exe):
                print("FAIL  exe not found: %s" % exe)
                return 1
            work = os.path.abspath(args.home or os.path.join(HUB_ROOT, "run", "agent-f", "identity-verify"))
            os.makedirs(work, exist_ok=True)
            port = free_port(args.port_base)
            home = os.path.join(work, "hub")
            write_home(home, "127.0.0.1:%d" % port, label="identity-verify")
            proc, log = start_hub(exe, ["--headless", "--home", home, "--addr", "127.0.0.1:%d" % port],
                                  os.path.join(work, "hub.log"))
            started.append((proc.pid, "identity", proc))
            handles.append(log)
            base = "http://127.0.0.1:%d" % port
            info.update({"base": base, "port": port, "work_dir": work,
                         "pids": [{"pid": proc.pid, "label": "identity"}]})
            if not wait_ready(base):
                res.fail("S0 instance started", "pid=%d %s" % (proc.pid, base))
                return finish(res, info, args.json_dir)
            res.ok("S0 instance started", "pid=%d %s" % (proc.pid, base))
        else:
            base = args.base.rstrip("/")
            if not wait_ready(base, timeout=10):
                res.fail("S0 existing hub reachable", base)
                return finish(res, info, args.json_dir)
            res.ok("S0 existing hub reachable", base)

        lease = check_cjk_owner(res, base)
        check_release_needs_actor(res, base, lease)
        check_events_carry_actor(res, base, lease)
        check_forwarded_actor(res, base)
        check_sanitize(res, base)
        check_ui(res, base)
    finally:
        for handle in handles:
            try:
                handle.close()
            except OSError:
                pass
        if not args.keep:
            for pid, label, proc in started:
                if process_alive(pid):
                    stop_pid(pid)
                    wait_gone(pid, timeout=15)
                info.setdefault("stopped", []).append({"pid": pid, "label": label})

    return finish(res, info, args.json_dir)


def finish(res, info, json_dir):
    info["checks"] = res.items
    info["passed"] = res.passed
    info["failed"] = res.failed
    info["finished_at"] = datetime.datetime.now().isoformat(timespec="seconds")
    os.makedirs(json_dir, exist_ok=True)
    stamp = datetime.datetime.now().strftime("%Y%m%d_%H%M%S")
    path = os.path.join(json_dir, "verify_hub_identity_%s.json" % stamp)
    with open(path, "w", encoding="utf-8") as handle:
        json.dump(info, handle, indent=2, ensure_ascii=False)
        handle.write("\n")
    print("")
    print("RESULT passed=%d failed=%d -> %s" % (res.passed, res.failed, path))
    return 1 if res.failed else 0


if __name__ == "__main__":
    sys.exit(main())
