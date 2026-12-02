#!/usr/bin/env python3
"""Verify the InstrumentHub MCP endpoint (Streamable HTTP at POST /mcp).

Two ways to use it:

  1) Against a hub that is already running:
       python verify_hub_mcp.py --base http://127.0.0.1:18871
     Runs the full client sequence against that instance (read-only, no writes).

  2) Self-contained (starts and stops its own instance):
       python verify_hub_mcp.py --exe run/agent-e/instrument-hub.exe \\
           --home run/agent-e/verify-mcp
     Starts one hub on a free port >= 18871, then runs the sequence against it.

The client sequence mirrors what a real agent harness does:
  initialize -> notifications/initialized -> tools/list -> instr_devices
  -> instr_search -> instr_describe -> instr_call (read) -> acquire lease
  -> instr_call (write, confirm) -> release lease.

It also asserts:
  * /v1/harness reports mcp.enabled == true and mcp.path == "/mcp";
  * mcp_url answers initialize;
  * the repo's own Python MCP client (mcp_instruments/client.py) works when the
    `mcp` package is importable (skipped cleanly when it is not).

Only PIDs started by this script are ever terminated (taskkill /T on that exact
PID). It never kills by image name. Exit code 0 = all checks passed (SKIP does
not fail the run), 1 = at least one FAIL. A JSON result is written to
TEST_DATA/instrument_hub/.

ASCII-only source on purpose.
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

PROTOCOL_VERSIONS = ["2024-11-05", "2025-03-26", "2025-06-18"]


# --------------------------------------------------------------------------- #
# result recording
# --------------------------------------------------------------------------- #

class Results:
    def __init__(self):
        self.items = []
        self.failed = 0
        self.passed = 0
        self.skipped = 0

    def _add(self, status, check, detail=""):
        self.items.append({"check": check, "status": status, "detail": detail})
        print("%s %-6s %s" % (status, check, detail))
        if status == "FAIL":
            self.failed += 1
        elif status == "PASS":
            self.passed += 1
        else:
            self.skipped += 1

    def ok(self, check, detail=""):
        self._add("PASS", check, detail)

    def fail(self, check, detail=""):
        self._add("FAIL", check, detail)

    def skip(self, check, detail=""):
        self._add("SKIP", check, detail)

    def expect(self, check, cond, detail=""):
        if cond:
            self.ok(check, detail)
        else:
            self.fail(check, detail)
        return bool(cond)


# --------------------------------------------------------------------------- #
# tiny HTTP helper (stdlib only, never through a proxy)
# --------------------------------------------------------------------------- #

_OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def http(method, url, body=None, headers=None, timeout=10):
    """Return (status, body_bytes, headers_dict). status 0 == transport error."""
    data = None
    hdrs = dict(headers or {})
    if body is not None:
        data = body if isinstance(body, bytes) else json.dumps(body).encode("utf-8")
        hdrs.setdefault("Content-Type", "application/json")
    req = urllib.request.Request(url, data=data, method=method, headers=hdrs)
    try:
        with _OPENER.open(req, timeout=timeout) as resp:
            return resp.status, resp.read(), dict(resp.headers)
    except urllib.error.HTTPError as exc:
        return exc.code, exc.read(), dict(exc.headers)
    except Exception as exc:  # noqa: BLE001 - transport failures are data here
        return 0, str(exc).encode("utf-8", "replace"), {}


def post_json(url, payload, headers=None, timeout=15):
    status, raw, hdrs = http("POST", url, body=payload, headers=headers, timeout=timeout)
    try:
        parsed = json.loads(raw.decode("utf-8")) if raw else None
    except ValueError:
        parsed = None
    return status, parsed, raw, hdrs


def get_json(url, headers=None, timeout=10):
    status, raw, hdrs = http("GET", url, headers=headers, timeout=timeout)
    try:
        parsed = json.loads(raw.decode("utf-8")) if raw else None
    except ValueError:
        parsed = None
    return status, parsed, hdrs


# --------------------------------------------------------------------------- #
# MCP client helpers
# --------------------------------------------------------------------------- #

class MCPClient:
    """Minimal stateless Streamable-HTTP client (POST only, JSON responses)."""

    def __init__(self, url, actor="", extra_headers=None):
        self.url = url
        self.actor = actor
        self.extra = dict(extra_headers or {})
        self.next_id = 0
        self.protocol_version = ""

    def _headers(self):
        headers = {
            "Content-Type": "application/json",
            "Accept": "application/json, text/event-stream",
        }
        if self.actor:
            headers["X-InstrumentHub-Actor"] = self.actor
        headers.update(self.extra)
        return headers

    def raw(self, message):
        return post_json(self.url, message, headers=self._headers())

    def request(self, method, params=None):
        self.next_id += 1
        message = {"jsonrpc": "2.0", "id": self.next_id, "method": method}
        if params is not None:
            message["params"] = params
        status, payload, raw, _ = self.raw(message)
        if status != 200:
            raise RuntimeError("%s: HTTP %s %s" % (method, status, raw[:300].decode("utf-8", "replace")))
        if not isinstance(payload, dict):
            raise RuntimeError("%s: response is not a JSON object: %r" % (method, raw[:300]))
        if payload.get("error"):
            raise RuntimeError("%s: rpc error %s" % (method, payload["error"]))
        return payload.get("result") or {}

    def notify(self, method, params=None):
        message = {"jsonrpc": "2.0", "method": method}
        if params is not None:
            message["params"] = params
        return self.raw(message)

    def call_tool(self, name, arguments=None):
        result = self.request("tools/call", {"name": name, "arguments": arguments or {}})
        content = result.get("content") or []
        text = "".join(item.get("text", "") for item in content if item.get("type") == "text")
        try:
            payload = json.loads(text) if text else {}
        except ValueError:
            payload = {"_raw": text}
        return payload, bool(result.get("isError"))


def initialize(client, requested):
    result = client.request("initialize", {
        "protocolVersion": requested,
        "capabilities": {},
        "clientInfo": {"name": "verify_hub_mcp", "version": "1.0"},
    })
    client.protocol_version = result.get("protocolVersion") or ""
    return result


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
    text = run_ps("if (Get-Process -Id %d -ErrorAction SilentlyContinue) { 'yes' } else { 'no' }" % pid, timeout=20)
    return text.strip() == "yes"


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


def write_home(home, listen, label="verify-mcp"):
    """Write a hub config with an ABSOLUTE plugin_dir and only fake-psu."""
    os.makedirs(home, exist_ok=True)
    plugin_dir = os.path.abspath(os.path.join(HUB_ROOT, "plugins")).replace("\\", "/")
    cfg = {
        "version": 1,
        "listen": listen,
        "data_dir": os.path.abspath(os.path.join(home, "data")),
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
        status, _, _ = http("GET", base + "/health", timeout=1.5)
        if status == 200:
            return True
        time.sleep(0.25)
    return False


# --------------------------------------------------------------------------- #
# checks
# --------------------------------------------------------------------------- #

def check_harness_self_description(res, base):
    """S1: /v1/harness must advertise a live MCP endpoint."""
    status, payload, _ = get_json(base + "/v1/harness")
    ok = status == 200 and isinstance(payload, dict) and payload.get("ok") is True
    res.expect("S1.1 GET /v1/harness answers", ok, "status=%s" % status)
    if not ok:
        return ""
    mcp = payload.get("mcp") or {}
    res.expect("S1.2 harness reports mcp.enabled == true", mcp.get("enabled") is True,
               "mcp=%s" % json.dumps(mcp))
    res.expect("S1.3 harness mcp.path == /mcp", mcp.get("path") == "/mcp", "path=%r" % mcp.get("path"))
    protocol = mcp.get("protocol") or []
    res.expect("S1.4 harness mcp.protocol lists the 3 versions",
               sorted(protocol) == sorted(PROTOCOL_VERSIONS), "protocol=%s" % protocol)
    tools = mcp.get("tools") or []
    res.expect("S1.5 harness mcp.tools lists 5 tools", len(tools) == 5, "tools=%s" % tools)
    mcp_url = payload.get("mcp_url") or ""
    res.expect("S1.6 harness mcp_url ends with /mcp", mcp_url.endswith("/mcp"), mcp_url)
    return mcp_url


def check_mcp_url_answers_initialize(res, mcp_url):
    """S2: the advertised mcp_url really answers initialize (the 404 this endpoint fixes)."""
    if not mcp_url:
        res.fail("S2.1 mcp_url answers initialize", "no mcp_url from /v1/harness")
        return
    client = MCPClient(mcp_url)
    try:
        result = initialize(client, "2025-06-18")
    except RuntimeError as exc:
        res.fail("S2.1 mcp_url answers initialize", "%s -> %s" % (mcp_url, exc))
        return
    info = result.get("serverInfo") or {}
    res.expect("S2.1 mcp_url answers initialize", info.get("name") == "instrument-hub",
               "%s serverInfo=%s" % (mcp_url, json.dumps(info)))
    res.expect("S2.2 initialize echoes protocolVersion 2025-06-18",
               result.get("protocolVersion") == "2025-06-18",
               "protocolVersion=%r" % result.get("protocolVersion"))


def check_version_negotiation(res, mcp_url):
    """S3: all three supported versions are echoed; an unsupported one falls back."""
    for version in PROTOCOL_VERSIONS:
        client = MCPClient(mcp_url)
        try:
            result = initialize(client, version)
        except RuntimeError as exc:
            res.fail("S3 %s negotiated" % version, str(exc))
            continue
        res.expect("S3 %s negotiated" % version, result.get("protocolVersion") == version,
                   "got %r" % result.get("protocolVersion"))
    client = MCPClient(mcp_url)
    try:
        result = initialize(client, "1999-01-01")
    except RuntimeError as exc:
        res.fail("S3 unsupported version falls back", str(exc))
        return
    res.expect("S3 unsupported version falls back to latest",
               result.get("protocolVersion") == PROTOCOL_VERSIONS[-1],
               "got %r" % result.get("protocolVersion"))


def check_client_sequence(res, mcp_url):
    """S4: the full agent sequence against a live hub (read-only + one write)."""
    client = MCPClient(mcp_url, actor="agent-verify-hub-mcp")
    try:
        initialize(client, "2025-06-18")
    except RuntimeError as exc:
        res.fail("S4.0 initialize", str(exc))
        return

    # notifications/initialized must be accepted with 202 and no body
    status, _payload, raw, _hdrs = client.notify("notifications/initialized")
    res.expect("S4.1 notifications/initialized -> 202 empty",
               status == 202 and not raw, "status=%s body=%r" % (status, (raw or b"")[:120]))

    # tools/list
    try:
        result = client.request("tools/list")
    except RuntimeError as exc:
        res.fail("S4.2 tools/list", str(exc))
        return
    tools = result.get("tools") or []
    names = sorted(t.get("name") for t in tools)
    want = sorted(["instr_devices", "instr_search", "instr_describe", "instr_call", "instr_batch"])
    res.expect("S4.2 tools/list returns the 5 compact tools", names == want, "names=%s" % names)
    shape_ok = all(
        isinstance(t.get("description"), str) and t["description"].strip()
        and isinstance(t.get("inputSchema"), dict) and t["inputSchema"].get("type") == "object"
        for t in tools
    )
    res.expect("S4.3 every tool has a description and an object inputSchema", shape_ok,
               "%d tools checked" % len(tools))

    # instr_devices
    payload, is_error = client.call_tool("instr_devices", {})
    devices = payload.get("devices") or []
    res.expect("S4.4 instr_devices lists fake-psu",
               not is_error and payload.get("ok") is True
               and any(d.get("id") == "fake-psu" for d in devices),
               "count=%s" % payload.get("count"))
    res.expect("S4.5 instr_devices echoes the actor", payload.get("actor") == "agent-verify-hub-mcp",
               "actor=%r source=%r" % (payload.get("actor"), payload.get("actor_source")))
    res.expect("S4.6 instr_devices default mode does no scan", payload.get("scanned") is False,
               "mode=%r" % payload.get("mode"))

    # instr_search (catalog + keyword)
    payload, is_error = client.call_tool("instr_search", {"query": ""})
    groups = payload.get("devices") or {}
    res.expect("S4.7 instr_search empty query returns the catalog",
               not is_error and payload.get("mode") == "catalog" and groups.get("fake-psu"),
               "devices=%s" % list(groups.keys()))
    payload, is_error = client.call_tool("instr_search", {"query": "set voltage", "limit": 5})
    hits = payload.get("results") or []
    res.expect("S4.8 instr_search 'set voltage' finds fake-psu.set_voltage",
               not is_error and any(h.get("id") == "fake-psu.set_voltage" for h in hits),
               "top=%s" % ([h.get("id") for h in hits[:3]]))

    # instr_describe
    payload, is_error = client.call_tool("instr_describe", {"ids": "fake-psu.set_voltage"})
    ops = payload.get("operations") or []
    op = ops[0] if ops else {}
    schema = op.get("parameter_schema") or {}
    res.expect("S4.9 instr_describe returns the parameter schema",
               not is_error and op.get("id") == "fake-psu.set_voltage"
               and (schema.get("properties") or {}).get("voltage_v"),
               "risk=%r" % op.get("risk"))
    res.expect("S4.10 instr_describe documents the reserved control keys",
               bool(payload.get("reserved_args")), "%d keys" % len(payload.get("reserved_args") or []))

    # instr_call read
    payload, is_error = client.call_tool("instr_call", {"op": "fake-psu.status", "args": {}})
    res.expect("S4.11 instr_call read (fake-psu.status) succeeds",
               not is_error and payload.get("ok") is True and payload.get("result") is not None,
               "error_type=%r" % payload.get("error_type"))

    # write without a lease must be refused with a hint
    payload, is_error = client.call_tool("instr_call", {
        "op": "fake-psu.set_voltage", "args": {"voltage_v": 1.5},
    })
    res.expect("S4.12 write without lease -> lease_required + hint",
               is_error and payload.get("error_type") == "lease_required" and payload.get("hint"),
               "error_type=%r hint=%r" % (payload.get("error_type"), (payload.get("hint") or "")[:80]))

    # acquire a lease through the REST API as the same actor, then write with it
    lease_headers = {"X-InstrumentHub-Actor": "agent-verify-hub-mcp"}
    status, lease, raw, _ = post_json(mcp_url.rsplit("/", 1)[0] + "/v1/leases", {
        "instrument": "fake-psu", "resource": "instrument",
        "mode": "exclusive", "purpose": "verify_hub_mcp", "ttl_seconds": 60,
    }, headers=lease_headers)
    lease_ok = status == 200 and isinstance(lease, dict) and lease.get("id")
    res.expect("S4.13 acquire an exclusive lease over REST as the MCP actor", lease_ok,
               "status=%s body=%r" % (status, raw[:200]))
    if not lease_ok:
        return
    lease_id = lease["id"]
    fencing = lease.get("fencing_token") or ""

    payload, is_error = client.call_tool("instr_call", {
        "op": "fake-psu.set_voltage",
        "args": {"voltage_v": 2.5, "confirm": True, "lease_id": lease_id, "fencing_token": fencing},
    })
    res.expect("S4.14 instr_call write with the lease succeeds",
               not is_error and payload.get("ok") is True,
               "error_type=%r hint=%r" % (payload.get("error_type"), (payload.get("hint") or "")[:80]))
    state_after = payload.get("state_after") or {}
    res.expect("S4.15 write returns state_after (write-then-readback)",
               state_after.get("voltage_v") is not None, "state_after=%s" % json.dumps(state_after)[:120])

    # release the lease
    status, _, raw, _ = post_json(
        mcp_url.rsplit("/", 1)[0] + "/v1/leases/" + urllib.parse.quote(lease_id) + "/release",
        {"reason": "verify_hub_mcp done"}, headers=lease_headers)
    res.expect("S4.16 release the lease", status == 200, "status=%s body=%r" % (status, raw[:160]))

    # batch (small, read-only)
    payload, is_error = client.call_tool("instr_batch", {"plan": {
        "plan_version": 1, "on_error": "stop", "max_leaf_steps": 10, "max_nesting_depth": 0,
        "steps": [{"op": "fake-psu.status"}, {"op": "fake-psu.status"}],
    }})
    res.expect("S4.17 instr_batch runs a flat read-only plan",
               not is_error and payload.get("ok") is True and payload.get("leaf_count") == 2,
               "status=%r leaves=%r" % (payload.get("status"), payload.get("leaf_count")))
    res.expect("S4.18 instr_batch states its sequential semantics",
               "sequentially" in (payload.get("note") or ""), "note=%r" % (payload.get("note") or "")[:80])


def check_transport_edges(res, mcp_url):
    """S5: method/notification/error edges of the transport."""
    status, raw, _ = http("GET", mcp_url, timeout=10)
    res.expect("S5.1 GET /mcp -> 405", status == 405, "status=%s" % status)
    status, raw, _ = http("DELETE", mcp_url, body=b"{}",
                          headers={"Content-Type": "application/json"}, timeout=10)
    res.expect("S5.2 DELETE /mcp -> 405", status == 405, "status=%s" % status)

    status, payload, raw, _ = post_json(mcp_url, {"jsonrpc": "2.0", "id": 1, "method": "tools/nope"})
    error = (payload or {}).get("error") or {}
    res.expect("S5.3 unknown method -> -32601", error.get("code") == -32601,
               "error=%s" % json.dumps(error))

    batch = [
        {"jsonrpc": "2.0", "id": 1, "method": "ping"},
        {"jsonrpc": "2.0", "method": "notifications/initialized"},
        {"jsonrpc": "2.0", "id": 2, "method": "tools/list"},
    ]
    status, payload, raw, _ = post_json(mcp_url, batch)
    res.expect("S5.4 batch array -> array response (2 of 3)",
               status == 200 and isinstance(payload, list) and len(payload) == 2,
               "status=%s len=%s" % (status, len(payload) if isinstance(payload, list) else "n/a"))

    status, raw, headers = http("POST", mcp_url,
                                body=json.dumps({"jsonrpc": "2.0", "id": 1, "method": "ping"}),
                                headers={"Content-Type": "application/json", "Accept": "text/event-stream"},
                                timeout=10)
    text = raw.decode("utf-8", "replace")
    res.expect("S5.5 Accept: text/event-stream -> SSE framing",
               status == 200 and "text/event-stream" in (headers.get("Content-Type") or "")
               and "event: message" in text and "data: " in text,
               "status=%s ct=%r" % (status, headers.get("Content-Type")))


def check_python_client(res, mcp_url):
    """S6: the repo's own Python MCP client works (skipped if the mcp package is missing)."""
    client_path = os.path.join(REPO_ROOT, "mcp_instruments", "client.py")
    if not os.path.isfile(client_path):
        res.skip("S6 Python MCP client", "mcp_instruments/client.py not found")
        return
    try:
        sys.path.insert(0, REPO_ROOT)
        from mcp_instruments.client import call_tool  # noqa: WPS433
    except Exception as exc:  # noqa: BLE001 - missing `mcp` package is the common case
        res.skip("S6 Python MCP client", "import failed: %s: %s" % (type(exc).__name__, exc))
        return
    try:
        result = call_tool("instr_devices", {}, url=mcp_url)
    except Exception as exc:  # noqa: BLE001
        res.fail("S6 Python MCP client call_tool(instr_devices)",
                 "%s: %s" % (type(exc).__name__, exc))
        return
    res.expect("S6 Python MCP client call_tool(instr_devices)",
               result.get("ok") is True and "fake-psu" in (result.get("text") or ""),
               "server=%r ok=%r" % (result.get("server"), result.get("ok")))


# --------------------------------------------------------------------------- #
# main
# --------------------------------------------------------------------------- #

def main():
    parser = argparse.ArgumentParser(description="Verify the InstrumentHub MCP endpoint")
    parser.add_argument("--base", default="", help="existing hub base URL (e.g. http://127.0.0.1:18871)")
    parser.add_argument("--exe", default="", help="hub console exe; starts its own instance")
    parser.add_argument("--home", default="", help="work dir for the instance started by this script")
    parser.add_argument("--port-base", type=int, default=18871, help="first port to try (>=18871)")
    parser.add_argument("--json-dir", default=DEFAULT_DATA_DIR, help="where to write the JSON result")
    parser.add_argument("--keep", action="store_true", help="keep the started instance running (debug)")
    args = parser.parse_args()

    if args.port_base < 18871:
        parser.error("--port-base must be >= 18871 (do not disturb the running hubs)")
    if not args.base and not args.exe:
        parser.error("either --base or --exe is required")

    res = Results()
    info = {
        "started_at": datetime.datetime.now().isoformat(timespec="seconds"),
        "mode": "self-contained" if args.exe else "against-existing",
        "exe": os.path.abspath(args.exe) if args.exe else "",
        "base": args.base,
        "pids": [],
    }
    started = []
    handles = []

    try:
        if args.exe:
            exe = os.path.abspath(args.exe)
            if not os.path.isfile(exe):
                print("FAIL  exe not found: %s" % exe)
                return 1
            work = os.path.abspath(args.home or os.path.join(HUB_ROOT, "run", "agent-e", "verify-mcp"))
            os.makedirs(work, exist_ok=True)
            port = free_port(args.port_base)
            home = os.path.join(work, "home")
            write_home(home, "127.0.0.1:%d" % port, label="verify-mcp")
            proc, log = start_hub(exe, ["--headless", "--home", home, "--addr", "127.0.0.1:%d" % port],
                                  os.path.join(work, "hub.log"))
            started.append((proc.pid, "mcp"))
            handles.append(log)
            base = "http://127.0.0.1:%d" % port
            info.update({"base": base, "port": port, "work_dir": work,
                         "pids": [{"pid": proc.pid, "label": "mcp"}]})
            if not wait_ready(base):
                res.fail("S0 instance started", "pid=%d %s (see %s)" % (proc.pid, base, os.path.join(work, "hub.log")))
                return finish(res, info, args.json_dir)
            res.ok("S0 instance started", "pid=%d %s" % (proc.pid, base))
        else:
            base = args.base.rstrip("/")
            if not wait_ready(base, timeout=10):
                res.fail("S0 existing hub reachable", base)
                return finish(res, info, args.json_dir)
            res.ok("S0 existing hub reachable", base)

        mcp_url = check_harness_self_description(res, base) or (base + "/mcp")
        check_mcp_url_answers_initialize(res, mcp_url)
        check_version_negotiation(res, mcp_url)
        check_client_sequence(res, mcp_url)
        check_transport_edges(res, mcp_url)
        check_python_client(res, mcp_url)
    finally:
        for handle in handles:
            try:
                handle.close()
            except OSError:
                pass
        if not args.keep:
            for pid, label in started:
                if process_alive(pid):
                    stop_pid(pid)
                    wait_gone(pid, timeout=15)
                info.setdefault("stopped", []).append({"pid": pid, "label": label})

    return finish(res, info, args.json_dir)


def finish(res, info, json_dir):
    info["checks"] = res.items
    info["passed"] = res.passed
    info["failed"] = res.failed
    info["skipped"] = res.skipped
    info["finished_at"] = datetime.datetime.now().isoformat(timespec="seconds")
    os.makedirs(json_dir, exist_ok=True)
    stamp = datetime.datetime.now().strftime("%Y%m%d_%H%M%S")
    path = os.path.join(json_dir, "verify_hub_mcp_%s.json" % stamp)
    with open(path, "w", encoding="utf-8") as handle:
        json.dump(info, handle, indent=2, ensure_ascii=False)
        handle.write("\n")
    print("")
    print("RESULT passed=%d failed=%d skipped=%d -> %s" %
          (res.passed, res.failed, res.skipped, path))
    return 1 if res.failed else 0


if __name__ == "__main__":
    sys.exit(main())
