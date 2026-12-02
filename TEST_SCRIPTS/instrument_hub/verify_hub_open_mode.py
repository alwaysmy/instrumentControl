#!/usr/bin/env python3
"""Verify InstrumentHub "open mode" (no bearer token by default) and the tray build.

Two ways to use it:

  1) Against a hub that is already running:
       python verify_hub_open_mode.py --base http://127.0.0.1:18821
     Runs S1..S4 only (API / lease / UI copy / LAN host access).

  2) Self-contained (starts and stops its own instances):
       python verify_hub_open_mode.py --exe run/agent-c/instrument-hub.exe \\
           --home run/agent-c/verify
     Additionally runs S5 (optional token still enforced) and S6 (tray build:
     no console window, log file created, window opens, HTTP works, clean exit).

Only PIDs started by this script are ever terminated (taskkill /T on that exact
PID). It never kills by image name.

Exit code 0 = every check passed (SKIP does not fail the run), 1 = at least one
FAIL. A JSON result file is written to TEST_DATA/instrument_hub/.

ASCII-only source on purpose (the Chinese UI string under test is written with
\\u escapes).
"""

import argparse
import datetime
import json
import os
import re
import shutil
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
# THIS_SCRIPT lives in <repo>/TEST_SCRIPTS/instrument_hub, the Go module is <repo>/instrument_hub.
REPO_ROOT = os.path.abspath(os.path.join(HERE, "..", ".."))
HUB_ROOT = os.path.join(REPO_ROOT, "instrument_hub")
DEFAULT_DATA_DIR = os.path.join(REPO_ROOT, "TEST_DATA", "instrument_hub")

# "\u670d\u52a1\u4ee4\u724c" == the removed login copy ("input the local service token").
FORBIDDEN_COPY = "\u670d\u52a1\u4ee4\u724c"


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
        prefix = {"PASS": "PASS", "FAIL": "FAIL", "SKIP": "SKIP"}[status]
        print("%s %-6s %s" % (prefix, check, detail))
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
# tiny HTTP helper (stdlib only)
# --------------------------------------------------------------------------- #

# Local verification must never go through the machine's HTTP proxy (HTTP_PROXY
# is commonly set for a LAN-wide proxy; a proxy would break Host-header checks).
_OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def http(method, url, body=None, headers=None, timeout=6):
    """Return (status, body_bytes, headers_dict). status 0 == transport error."""
    data = None
    hdrs = dict(headers or {})
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        hdrs.setdefault("Content-Type", "application/json")
    req = urllib.request.Request(url, data=data, method=method, headers=hdrs)
    try:
        with _OPENER.open(req, timeout=timeout) as resp:
            return resp.status, resp.read(), dict(resp.headers)
    except urllib.error.HTTPError as exc:
        return exc.code, exc.read(), dict(exc.headers)
    except Exception as exc:  # noqa: BLE001 - transport failures are data here
        return 0, str(exc).encode("utf-8", "replace"), {}


def get_json(url, headers=None, timeout=6):
    status, raw, hdrs = http("GET", url, headers=headers, timeout=timeout)
    try:
        payload = json.loads(raw.decode("utf-8")) if raw else None
    except ValueError:
        payload = None
    return status, payload, hdrs


# --------------------------------------------------------------------------- #
# process helpers (Windows; only our own PIDs)
# --------------------------------------------------------------------------- #

def run_ps(script, timeout=30):
    """Run a PowerShell snippet and return its stdout ('' on failure)."""
    exe = "powershell"
    try:
        proc = subprocess.run(
            [exe, "-NoProfile", "-NonInteractive", "-Command", script],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=timeout,
        )
    except Exception:  # noqa: BLE001
        return ""
    return proc.stdout.decode("utf-8", "replace")


def ps_json(script, timeout=30):
    text = run_ps(script, timeout=timeout).strip()
    if not text:
        return None
    try:
        return json.loads(text)
    except ValueError:
        return None


def process_alive(pid):
    text = run_ps("if (Get-Process -Id %d -ErrorAction SilentlyContinue) { 'yes' } else { 'no' }" % pid, timeout=20)
    return text.strip() == "yes"


def direct_children(pid):
    """Direct child processes as a list of dicts {pid, name}."""
    out = ps_json(
        "Get-CimInstance Win32_Process -Filter \"ParentProcessId=%d\" | "
        "Select-Object ProcessId,Name | ConvertTo-Json -Compress" % pid
    )
    if out is None:
        return []
    if isinstance(out, dict):
        out = [out]
    return [{"pid": int(item.get("ProcessId") or 0), "name": str(item.get("Name") or "")} for item in out]


def main_window(pid):
    out = ps_json(
        "Get-Process -Id %d -ErrorAction SilentlyContinue | "
        "Select-Object MainWindowHandle,MainWindowTitle | ConvertTo-Json -Compress" % pid
    )
    if not out:
        return 0, ""
    return int(out.get("MainWindowHandle") or 0), str(out.get("MainWindowTitle") or "")


def pe_subsystem(path):
    """Return the PE subsystem of an exe (2 = WINDOWS_GUI, 3 = CONSOLE) or None."""
    try:
        with open(path, "rb") as handle:
            data = handle.read(4096)
    except OSError:
        return None
    if len(data) < 0x40 or data[:2] != b"MZ":
        return None
    offset = int.from_bytes(data[0x3C:0x40], "little")
    if offset + 0x48 > len(data) or data[offset:offset + 4] != b"PE\0\0":
        return None
    # Subsystem is a uint16 at optional-header offset 68 for PE32 and PE32+.
    return int.from_bytes(data[offset + 24 + 68:offset + 24 + 70], "little")


def descendants(pid, depth=3):
    """Every process in this pid's tree (bounded depth), as [{pid,name}]."""
    seen = []
    frontier = [pid]
    for _ in range(depth):
        nxt = []
        for parent in frontier:
            for child in direct_children(parent):
                if child["pid"] in {p["pid"] for p in seen} or child["pid"] in (pid,):
                    continue
                seen.append(child)
                nxt.append(child["pid"])
        frontier = nxt
        if not frontier:
            break
    return seen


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


# --------------------------------------------------------------------------- #
# misc helpers
# --------------------------------------------------------------------------- #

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


def local_lan_ip():
    try:
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as sock:
            sock.connect(("8.8.8.8", 80))  # no packet is sent for UDP connect
            ip = sock.getsockname()[0]
            if ip and not ip.startswith("127."):
                return ip
    except OSError:
        pass
    try:
        ip = socket.gethostbyname(socket.gethostname())
        if ip and not ip.startswith("127."):
            return ip
    except OSError:
        pass
    return ""


def local_hostname():
    return socket.gethostname()


def write_home(home, listen, token="", label="verify-open-mode"):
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
    if token:
        cfg["token"] = token
    path = os.path.join(home, "config.json")
    with open(path, "w", encoding="utf-8") as handle:
        json.dump(cfg, handle, indent=2)
        handle.write("\n")
    return path


def start_hub(exe, args, log_path):
    """Start a hub process, capturing its console output to a file."""
    os.makedirs(os.path.dirname(log_path), exist_ok=True)
    handle = open(log_path, "wb")
    proc = subprocess.Popen([exe] + args, stdout=handle, stderr=subprocess.STDOUT,
                            stdin=subprocess.DEVNULL, cwd=HUB_ROOT)
    return proc, handle


def start_tray(exe, args):
    """Start the windowsgui build the way a double-click would (no std handles)."""
    return subprocess.Popen([exe] + args, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                            stdin=subprocess.DEVNULL, cwd=HUB_ROOT)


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

def check_open_api(res, base):
    """S1: the default hub answers with no Authorization header at all."""
    status, payload, _ = get_json(base + "/v1/instruments")
    ok = status == 200 and isinstance(payload, dict) and payload.get("ok") is True
    res.expect("S1.1 authenticated-free GET /v1/instruments", ok,
               "status=%s instruments=%s" % (status, len((payload or {}).get("instruments") or [])))

    status, payload, hdrs = http("POST", base + "/v1/session", body={}, headers={"Content-Type": "application/json"})
    body = {}
    try:
        body = json.loads(payload.decode("utf-8")) if payload else {}
    except ValueError:
        body = {}
    cookie = ", ".join("%s=%s" % (k, v) for k, v in hdrs.items() if k.lower() == "set-cookie")
    ok = status == 200 and body.get("ok") is True and body.get("mode") == "open" and not cookie
    res.expect("S1.2 POST /v1/session -> mode=open, no cookie", ok,
               "status=%s body=%s cookie=%r" % (status, json.dumps(body), cookie))


def check_lease(res, base):
    """S2: a write-ish POST works with no token and no CSRF header."""
    body = {"instrument": "fake-psu", "resource": "instrument", "purpose": "verify_open_mode", "ttl_seconds": 60}
    status, raw, _ = http("POST", base + "/v1/leases", body=body,
                          headers={"Content-Type": "application/json"})
    payload = {}
    try:
        payload = json.loads(raw.decode("utf-8")) if raw else {}
    except ValueError:
        payload = {}
    lease_id = payload.get("id") or ""
    ok = res.expect("S2.1 POST /v1/leases without token/CSRF header", status == 200 and bool(lease_id),
                    "status=%s id=%s body=%s" % (status, lease_id, raw[:200].decode("utf-8", "replace")))
    if ok:
        status, raw, _ = http("POST", base + "/v1/leases/%s/release" % lease_id,
                              body={"reason": "verify_open_mode done"},
                              headers={"Content-Type": "application/json"})
        res.expect("S2.2 release the lease we created", status == 200,
                   "status=%s body=%s" % (status, raw[:160].decode("utf-8", "replace")))


def check_ui_copy(res, base):
    """S3: the UI loads and never mentions the old service token."""
    status, raw, _ = http("GET", base + "/ui/")
    html = raw.decode("utf-8", "replace")
    res.expect("S3.1 GET /ui/ loads", status == 200 and "app.js" in html, "status=%s" % status)
    res.expect("S3.2 /ui/ HTML has no forbidden token copy", FORBIDDEN_COPY not in html,
               "found %r" % FORBIDDEN_COPY if FORBIDDEN_COPY in html else "clean")

    for asset in ("app.js", "app.css", "index.html"):
        status, raw, _ = http("GET", base + "/ui/" + asset)
        text = raw.decode("utf-8", "replace")
        res.expect("S3.3 /ui/%s has no forbidden token copy" % asset,
                   status == 200 and FORBIDDEN_COPY not in text,
                   "status=%s" % status)

    status, raw, _ = http("GET", base + "/ui/app.js")
    js = raw.decode("utf-8", "replace")
    # Boot path must connect unconditionally (no "else showLogin()").
    boot_ok = "connect(bootToken || state.token || '')" in js
    mode_ok = "mode === 'open'" in js or 'mode:"open"' in js or "mode === \"open\"" in js
    res.expect("S3.4 app.js boots without a token", boot_ok and mode_ok,
               "boot_connect=%s reads_mode=%s" % (boot_ok, mode_ok))


def check_lan_access(res, base, lan_ip, hostname):
    """S4: LAN access by IP literal and by hostname both work."""
    port = urllib.parse.urlsplit(base).port
    if not lan_ip:
        res.skip("S4.1 LAN IP health", "no non-loopback IPv4 address found")
        return
    url = "http://%s:%d/health" % (lan_ip, port)
    status, payload, _ = get_json(url, headers={"Host": "%s:%d" % (lan_ip, port)})
    res.expect("S4.1 LAN IP health %s" % url, status == 200 and (payload or {}).get("ok") is True,
               "status=%s" % status)

    status, payload, _ = get_json("http://%s:%d/v1/instruments" % (lan_ip, port),
                                  headers={"Host": "%s:%d" % (lan_ip, port)})
    res.expect("S4.2 LAN IP GET /v1/instruments (no auth)", status == 200 and (payload or {}).get("ok") is True,
               "status=%s" % status)

    if not hostname:
        res.skip("S4.3 hostname access", "no hostname")
        return
    status, payload, _ = get_json("http://%s:%d/health" % (lan_ip, port),
                                  headers={"Host": "%s:%d" % (hostname, port)})
    res.expect("S4.3 hostname Host header accepted in open mode",
               status == 200 and (payload or {}).get("ok") is True,
               "Host=%s:%d status=%s" % (hostname, port, status))


def check_token_mode(res, base, token):
    """S5: the optional token switch still enforces authentication."""
    status, payload, _ = get_json(base + "/v1/instruments")
    res.expect("S5.1 token hub rejects without token", status == 401,
               "status=%s body=%s" % (status, payload))
    status, payload, _ = get_json(base + "/v1/instruments",
                                  headers={"Authorization": "Bearer " + token})
    res.expect("S5.2 token hub accepts Bearer token", status == 200 and (payload or {}).get("ok") is True,
               "status=%s" % status)
    status, payload, _ = get_json(base + "/v1/instruments",
                                  headers={"Authorization": "Bearer wrong-token"})
    res.expect("S5.3 token hub rejects a wrong token", status == 401, "status=%s" % status)
    status, raw, _ = http("POST", base + "/v1/session", body={"token": token},
                          headers={"Content-Type": "application/json"})
    body = {}
    try:
        body = json.loads(raw.decode("utf-8")) if raw else {}
    except ValueError:
        body = {}
    res.expect("S5.4 POST /v1/session -> mode=token", status == 200 and body.get("mode") == "token",
               "status=%s body=%s" % (status, json.dumps(body)))


def check_tray(res, tray_exe, tray_home, tray_port, lan_ip, pids):
    """S6: desktop build - no console window, log file, window, HTTP, clean exit."""
    if not os.path.isfile(tray_exe):
        res.skip("S6 tray build", "missing %s" % tray_exe)
        return

    # Static proof first: a WINDOWS_GUI image never gets a console from Windows.
    subsystem = pe_subsystem(tray_exe)
    res.expect("S6.0 tray exe is a WINDOWS_GUI image", subsystem == 2,
               "PE subsystem=%s (2=windowsgui, 3=console)" % subsystem)

    # Start from a clean home so the log file we find is provably created by this run.
    shutil.rmtree(os.path.join(tray_home, "logs"), ignore_errors=True)
    write_home(tray_home, "127.0.0.1:%d" % tray_port, label="verify-tray")
    proc = start_tray(tray_exe, ["--home", tray_home, "--addr", "127.0.0.1:%d" % tray_port])
    pid = proc.pid
    pids.append({"pid": pid, "label": "tray"})
    try:
        base = "http://127.0.0.1:%d" % tray_port
        ready = wait_ready(base, timeout=30)
        res.expect("S6.1 tray instance serves HTTP", ready, "pid=%d base=%s" % (pid, base))
        if not ready:
            return

        # the window really opens (checked before the console check so that the
        # WebView child processes are guaranteed to exist by then)
        handle, title = 0, ""
        deadline = time.time() + 25
        while time.time() < deadline:
            handle, title = main_window(pid)
            if handle:
                break
            time.sleep(0.4)
        res.expect("S6.2 tray window is created", bool(handle), "hwnd=%s title=%r" % (handle, title))

        # No console window: the tray image is windowsgui, so Windows never
        # allocates a console for it. A console-subsystem *plugin* child still
        # gets an (invisible) conhost of its own -- its std handles are pipes --
        # so the check is "nothing in our tree owns a visible console window".
        tree = []
        deadline = time.time() + 8
        while time.time() < deadline:
            tree = descendants(pid)
            if tree:
                break
            time.sleep(0.3)
        conhosts = [p for p in tree if "conhost" in p["name"].lower()]
        visible = [(p["pid"], main_window(p["pid"])) for p in conhosts]
        visible = [item for item in visible if item[1][0]]
        res.expect("S6.3 no visible console window in the process tree", not visible,
                   "tree=%s visible=%s" % (", ".join("%s(%d)" % (p["name"], p["pid"]) for p in tree) or "empty",
                                           visible or "none"))

        # log file: <home>/logs/hub-YYYYMMDD.log, non-empty, timestamped lines
        log_dir = os.path.join(tray_home, "logs")
        expected = os.path.join(log_dir, "hub-%s.log" % datetime.date.today().strftime("%Y%m%d"))
        log_ok = False
        deadline = time.time() + 10
        text = ""
        while time.time() < deadline:
            if os.path.isfile(expected) and os.path.getsize(expected) > 0:
                try:
                    with open(expected, "r", encoding="utf-8", errors="replace") as handle:
                        text = handle.read()
                except OSError:
                    text = ""
                if text.strip():
                    log_ok = True
                    break
            time.sleep(0.2)
        res.expect("S6.4 log file created and non-empty", log_ok, expected)
        first = text.strip().splitlines()[0] if text.strip() else ""
        res.expect("S6.5 log lines carry a timestamp",
                   bool(re.match(r"^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} ", first)), repr(first[:80]))

        status, payload, _ = get_json(base + "/v1/instruments")
        res.expect("S6.6 tray HTTP in open mode", status == 200 and (payload or {}).get("ok") is True,
                   "status=%s" % status)

        # clean teardown of OUR pid tree only
        stop_pid(pid)
        gone = wait_gone(pid, timeout=20)
        res.expect("S6.8 process tree gone after stop", gone, "pid=%d" % pid)
        leftover = direct_children(pid)
        res.expect("S6.9 no leftover children", not leftover,
                   ", ".join("%s(%d)" % (k["name"], k["pid"]) for k in leftover) or "none")
    finally:
        if process_alive(pid):
            stop_pid(pid)


# --------------------------------------------------------------------------- #
# main
# --------------------------------------------------------------------------- #

def main():
    parser = argparse.ArgumentParser(description="Verify InstrumentHub open mode and tray build")
    parser.add_argument("--base", default="", help="existing hub base URL (runs S1..S4 only)")
    parser.add_argument("--exe", default="", help="hub console exe; starts its own instances")
    parser.add_argument("--tray-exe", default="", help="windowsgui exe (default: sibling instrument-hub-tray.exe)")
    parser.add_argument("--home", default="", help="work dir for the instances started by this script")
    parser.add_argument("--port-base", type=int, default=18821, help="first port to try (>=18821)")
    parser.add_argument("--token", default="verify-open-mode-token", help="token for the S5 instance")
    parser.add_argument("--lan-ip", default="", help="override the LAN IPv4 address")
    parser.add_argument("--json-dir", default=DEFAULT_DATA_DIR, help="where to write the JSON result")
    parser.add_argument("--keep", action="store_true", help="keep started instances running (debug)")
    args = parser.parse_args()

    if args.port_base < 18821:
        parser.error("--port-base must be >= 18821 (do not disturb the running hubs)")
    if not args.base and not args.exe:
        parser.error("either --base or --exe is required")

    started = []      # (pid, label, process)
    handles = []
    res = Results()
    info = {
        "started_at": datetime.datetime.now().isoformat(timespec="seconds"),
        "mode": "self-contained" if args.exe else "against-existing",
        "exe": os.path.abspath(args.exe) if args.exe else "",
        "base": args.base,
        "lan_ip": args.lan_ip or local_lan_ip(),
        "hostname": local_hostname(),
        "pids": [],
    }

    try:
        if args.exe:
            exe = os.path.abspath(args.exe)
            if not os.path.isfile(exe):
                print("FAIL  exe not found: %s" % exe)
                return 1
            work = os.path.abspath(args.home or os.path.join(HUB_ROOT, "run", "agent-c", "verify"))
            os.makedirs(work, exist_ok=True)
            open_port = free_port(args.port_base)
            token_port = free_port(open_port + 1)
            tray_port = free_port(token_port + 1)

            open_home = os.path.join(work, "open-home")
            token_home = os.path.join(work, "token-home")
            tray_home = os.path.join(work, "tray-home")
            write_home(open_home, "0.0.0.0:%d" % open_port, label="verify-open")
            write_home(token_home, "127.0.0.1:%d" % token_port, token=args.token, label="verify-token")

            open_proc, open_log = start_hub(exe, ["--headless", "--home", open_home,
                                                  "--addr", "0.0.0.0:%d" % open_port],
                                            os.path.join(work, "open.log"))
            started.append((open_proc.pid, "open", open_proc))
            handles.append(open_log)
            token_proc, token_log = start_hub(exe, ["--headless", "--home", token_home,
                                                    "--addr", "127.0.0.1:%d" % token_port],
                                              os.path.join(work, "token.log"))
            started.append((token_proc.pid, "token", token_proc))
            handles.append(token_log)

            open_base = "http://127.0.0.1:%d" % open_port
            token_base = "http://127.0.0.1:%d" % token_port
            info.update({
                "open_base": open_base, "token_base": token_base,
                "ports": {"open": open_port, "token": token_port, "tray": tray_port},
                "work_dir": work,
                # Everything this script started; teardown only touches these.
                "pids": [{"pid": pid, "label": label} for pid, label, _ in started],
            })

            if not wait_ready(open_base):
                res.fail("S0 open-mode instance started", "pid=%d %s" % (open_proc.pid, open_base))
                return finish(res, info, args.json_dir)
            res.ok("S0 open-mode instance started", "pid=%d %s" % (open_proc.pid, open_base))
            if not wait_ready(token_base):
                res.fail("S0 token instance started", "pid=%d %s" % (token_proc.pid, token_base))
                return finish(res, info, args.json_dir)
            res.ok("S0 token instance started", "pid=%d %s" % (token_proc.pid, token_base))

            check_open_api(res, open_base)
            check_lease(res, open_base)
            check_ui_copy(res, open_base)
            check_lan_access(res, open_base, info["lan_ip"], info["hostname"])
            check_token_mode(res, token_base, args.token)

            tray_exe = args.tray_exe or os.path.join(os.path.dirname(exe), "instrument-hub-tray.exe")
            check_tray(res, os.path.abspath(tray_exe), tray_home, tray_port, info["lan_ip"],
                       info.setdefault("pids", []))
        else:
            base = args.base.rstrip("/")
            if not wait_ready(base, timeout=10):
                res.fail("S0 existing hub reachable", base)
                return finish(res, info, args.json_dir)
            res.ok("S0 existing hub reachable", base)
            check_open_api(res, base)
            check_lease(res, base)
            check_ui_copy(res, base)
            check_lan_access(res, base, info["lan_ip"], info["hostname"])
            res.skip("S5 optional token mode", "needs --exe (starts its own instance)")
            res.skip("S6 tray build", "needs --exe (starts its own instance)")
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
    info["skipped"] = res.skipped
    info["finished_at"] = datetime.datetime.now().isoformat(timespec="seconds")
    os.makedirs(json_dir, exist_ok=True)
    stamp = datetime.datetime.now().strftime("%Y%m%d_%H%M%S")
    path = os.path.join(json_dir, "verify_hub_open_mode_%s.json" % stamp)
    with open(path, "w", encoding="utf-8") as handle:
        json.dump(info, handle, indent=2, ensure_ascii=False)
        handle.write("\n")
    print("")
    print("RESULT passed=%d failed=%d skipped=%d -> %s" %
          (res.passed, res.failed, res.skipped, path))
    return 1 if res.failed else 0


if __name__ == "__main__":
    sys.exit(main())
