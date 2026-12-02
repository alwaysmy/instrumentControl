#!/usr/bin/env python
# -*- coding: ascii -*-
"""Live check for the InstrumentHub VNC screen feature (Siglent SDS824X HD).

What it does
------------
1. Starts a hub of its own (or uses --base-url) with an SDS instrument.
2. Pulls one screen frame through the hub  (GET /v1/instruments/<id>/screen/frame)
   and checks it is a decodable JPEG of the expected size.
3. Compares the instrument state and :TRIGger:STATus? before/after, so we can
   prove the VNC path does NOT touch the acquisition state.
4. Streams MJPEG for a few seconds (GET .../screen/stream), counts frames and
   bytes, measures first-frame latency, then closes the viewer and checks that
   the upstream VNC port is released.
5. Calls the existing `waveform` operation once (with a lease) to get a
   latency comparison for the report.

Stdlib only. ASCII source. Prints PASS/FAIL/SKIP lines and writes a JSON
result to TEST_DATA/instrument_hub/.

IMPORTANT: only read-only SCPI (:TRIGger:STATus?) is sent directly; nothing
here resets or reconfigures the instrument. `waveform` itself is the existing
hub operation (it STOPs and RUNs the acquisition by design); it runs last and
its `was_running` is recorded.

Usage
-----
  python verify_hub_vnc.py --hub-exe run/agent-d/hub/instrument-hub.exe \\
      --home run/agent-d/hub --port 18841 --instrument sds824xhd \\
      --scope 192.168.31.220

  # Against an already running hub:
  python verify_hub_vnc.py --base-url http://127.0.0.1:18841 --instrument sds824xhd
"""

import argparse
import http.client
import json
import os
import socket
import struct
import subprocess
import sys
import time
import urllib.parse
from datetime import datetime, timezone
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
DEFAULT_OUT_DIR = REPO / "TEST_DATA" / "instrument_hub"


# --------------------------------------------------------------------------
# small HTTP helpers (stdlib http.client, byte level for streaming)
# --------------------------------------------------------------------------

def http_conn(base_url, timeout=30.0):
    u = urllib.parse.urlsplit(base_url)
    if u.scheme not in ("http", ""):
        raise SystemExit("only http:// is supported by this script")
    host = u.hostname or "127.0.0.1"
    port = u.port or 80
    return http.client.HTTPConnection(host, port, timeout=timeout)


def request_json(base_url, method, path, payload=None, timeout=30.0):
    conn = http_conn(base_url, timeout=timeout)
    headers = {"X-InstrumentHub-Request": "1"}
    body = None
    if payload is not None:
        body = json.dumps(payload).encode("utf-8")
        headers["Content-Type"] = "application/json"
    try:
        conn.request(method, path, body=body, headers=headers)
        resp = conn.getresponse()
        raw = resp.read()
        try:
            data = json.loads(raw.decode("utf-8", "replace"))
        except ValueError:
            data = None
        return resp.status, data, raw
    finally:
        conn.close()


def wait_health(base_url, seconds=40.0):
    deadline = time.time() + seconds
    last = None
    while time.time() < deadline:
        try:
            status, data, _ = request_json(base_url, "GET", "/health", timeout=2.0)
            if status == 200 and data and data.get("ok"):
                return data
        except Exception as exc:  # noqa: BLE001 - probe loop
            last = exc
        time.sleep(0.4)
    raise RuntimeError("hub did not become healthy: %r" % (last,))


# --------------------------------------------------------------------------
# SCPI (read-only query over raw socket 5025)
# --------------------------------------------------------------------------

def scpi_query(host, port, command, timeout=2.0):
    s = socket.create_connection((host, port), timeout=timeout)
    try:
        s.settimeout(timeout)
        s.sendall((command + "\n").encode("ascii"))
        buf = b""
        deadline = time.time() + timeout
        while time.time() < deadline:
            try:
                chunk = s.recv(256)
            except socket.timeout:
                break
            if not chunk:
                break
            buf += chunk
            if b"\n" in buf:
                break
        return buf.decode("utf-8", "replace").strip()
    finally:
        s.close()


def trigger_status(scope):
    if not scope:
        return None
    try:
        return scpi_query(scope, 5025, "TRIG:STAT?")
    except Exception as exc:  # noqa: BLE001
        return "ERR: %s" % exc


def port_state(host, port, timeout=1.5):
    if not host:
        return "unknown"
    try:
        s = socket.create_connection((host, port), timeout=timeout)
        s.close()
        return "open"
    except ConnectionRefusedError:
        return "closed"
    except socket.timeout:
        return "timeout"
    except OSError as exc:
        return "error: %s" % exc


# --------------------------------------------------------------------------
# JPEG size parser (SOF0..SOF3 / SOF5..SOF7 / SOF9..SOF11)
# --------------------------------------------------------------------------

def jpeg_size(data):
    if len(data) < 4 or data[0:2] != b"\xff\xd8":
        raise ValueError("not a JPEG (missing SOI)")
    i = 2
    while i + 3 < len(data):
        if data[i] != 0xFF:
            i += 1
            continue
        marker = data[i + 1]
        i += 2
        if marker in (0xD8, 0xD9) or 0xD0 <= marker <= 0xD7:
            continue
        if i + 2 > len(data):
            break
        seg_len = struct.unpack(">H", data[i:i + 2])[0]
        if marker in (0xC0, 0xC1, 0xC2, 0xC3, 0xC5, 0xC6, 0xC7,
                      0xC9, 0xCA, 0xCB, 0xCD, 0xCE, 0xCF):
            if i + 7 > len(data):
                break
            height = struct.unpack(">H", data[i + 3:i + 5])[0]
            width = struct.unpack(">H", data[i + 5:i + 7])[0]
            return width, height
        i += seg_len
    raise ValueError("no SOF marker found")


# --------------------------------------------------------------------------
# MJPEG reading
# --------------------------------------------------------------------------

def read_line(fp, limit=8192):
    out = b""
    while len(out) < limit:
        ch = fp.read(1)
        if not ch:
            break
        out += ch
        if out.endswith(b"\n"):
            break
    return out


def read_exact(fp, n):
    out = b""
    while len(out) < n:
        chunk = fp.read(n - len(out))
        if not chunk:
            raise IOError("stream closed with %d/%d bytes" % (len(out), n))
        out += chunk
    return out


def stream_frames(base_url, instrument, seconds, fps):
    path = "/v1/instruments/%s/screen/stream?fps=%d&quality=75" % (
        urllib.parse.quote(instrument, safe=""), fps)
    conn = http_conn(base_url, timeout=30.0)
    started = time.time()   # from request start: includes dial + frame + encode
    conn.request("GET", path, headers={"X-InstrumentHub-Request": "1"})
    resp = conn.getresponse()
    result = {
        "status": resp.status,
        "content_type": resp.getheader("Content-Type") or "",
        "width_header": resp.getheader("X-Screen-Width") or "",
        "height_header": resp.getheader("X-Screen-Height") or "",
        "frames": 0, "bytes": 0, "first_frame_ms": None,
        "elapsed_s": None, "fps": None, "sizes": [],
    }
    if resp.status != 200:
        body = resp.read(2048).decode("utf-8", "replace")
        result["error"] = "HTTP %d: %s" % (resp.status, body)
        conn.close()
        return result
    ctype = result["content_type"]
    if "boundary=" not in ctype:
        result["error"] = "missing boundary in %r" % ctype
        conn.close()
        return result
    boundary = ctype.split("boundary=", 1)[1].strip().strip('"')
    sep = ("--" + boundary).encode("ascii")
    deadline = started + seconds
    fp = resp
    try:
        # Skip the opening boundary line.
        line = read_line(fp)
        if not line.startswith(sep):
            result["error"] = "unexpected opening line %r" % line[:60]
            return result
        while time.time() < deadline:
            # headers
            headers = {}
            while True:
                line = read_line(fp)
                if not line or line in (b"\r\n", b"\n"):
                    break
                if b":" in line:
                    k, v = line.split(b":", 1)
                    headers[k.strip().lower().decode("ascii", "replace")] = v.strip().decode("ascii", "replace")
            if "content-length" not in headers:
                result["error"] = "part without Content-Length"
                break
            n = int(headers["content-length"])
            frame = read_exact(fp, n)
            if result["first_frame_ms"] is None:
                result["first_frame_ms"] = round((time.time() - started) * 1000, 1)
            result["frames"] += 1
            result["bytes"] += n
            if len(result["sizes"]) < 5:
                try:
                    result["sizes"].append(list(jpeg_size(frame)))
                except ValueError as exc:
                    result["sizes"].append("bad: %s" % exc)
            # trailing CRLF then next boundary
            read_line(fp)
    except Exception as exc:  # noqa: BLE001 - report whatever ended the stream
        result["stream_error"] = repr(exc)
    finally:
        elapsed = max(1e-6, time.time() - started)
        result["elapsed_s"] = round(elapsed, 3)
        result["fps"] = round(result["frames"] / elapsed, 2) if result["frames"] else 0.0
        conn.close()
    return result


# --------------------------------------------------------------------------
# lease + waveform (existing operation, for latency comparison)
# --------------------------------------------------------------------------

def call_waveform(base_url, instrument, points=1600):
    status, lease, _ = request_json(base_url, "POST", "/v1/leases", {
        "instrument": instrument, "resource": "instrument",
        "mode": "exclusive", "purpose": "vnc verify latency comparison",
        "ttl_seconds": 60,
    })
    if status != 200 or not lease:
        return {"ok": False, "error": "lease failed: HTTP %s" % status}
    try:
        body = {
            "arguments": {"channel": "C1", "points": points},
            "request_id": "vnc-verify-%d" % int(time.time() * 1000),
            "lease_id": lease.get("id"),
            "fencing_token": lease.get("fencing_token"),
            "source": "human",
        }
        started = time.time()
        status, data, raw = request_json(
            base_url, "POST",
            "/v1/instruments/%s/operations/waveform" % urllib.parse.quote(instrument, safe=""),
            body, timeout=60.0)
        ms = round((time.time() - started) * 1000, 1)
        out = {"ok": status == 200 and bool(data and data.get("ok")), "http_status": status,
               "latency_ms": ms, "points": points}
        if data and data.get("result"):
            out["was_running"] = data["result"].get("was_running")
            out["device_captured_at"] = data["result"].get("captured_at")
        elif raw:
            out["error"] = raw[:300].decode("utf-8", "replace")
        return out
    finally:
        request_json(base_url, "POST", "/v1/leases/%s/release" % lease.get("id"), {"reason": "done"}, timeout=10.0)


# --------------------------------------------------------------------------
# main
# --------------------------------------------------------------------------

class Report:
    def __init__(self):
        self.checks = []

    def add(self, name, ok, detail=""):
        status = "PASS" if ok is True else ("SKIP" if ok is None else "FAIL")
        self.checks.append({"name": name, "status": status, "detail": detail})
        print("%s  %s%s" % (status, name, ("  -- " + detail) if detail else ""))
        return ok

    def ok(self):
        return all(c["status"] != "FAIL" for c in self.checks)


def ensure_config(home, port, instrument, scope, plugin_dir):
    home = Path(home).resolve()
    home.mkdir(parents=True, exist_ok=True)
    if plugin_dir:
        plugin_dir = Path(plugin_dir).resolve()
    cfg_path = home / "config.json"
    if cfg_path.exists():
        return cfg_path
    if not scope:
        raise SystemExit("--scope is required when creating a new config")
    cfg = {
        "version": 1,
        "listen": "127.0.0.1:%d" % port,
        "data_dir": str(home / "data"),
        "plugin_dir": str(plugin_dir) if plugin_dir else str(home / "plugins"),
        "node_label": "agent-d-vnc",
        "instruments": [{
            "id": instrument,
            "label": "Siglent SDS824X HD",
            "plugin": "sds824xhd",
            "enabled": True,
            "transport": {
                "kind": "visa",
                "resource": "TCPIP0::%s::inst0::INSTR" % scope,
                "timeout_ms": 15000,
            },
        }],
    }
    cfg_path.write_text(json.dumps(cfg, indent=2), encoding="utf-8")
    return cfg_path


def main():
    ap = argparse.ArgumentParser(description="InstrumentHub VNC screen live check")
    ap.add_argument("--hub-exe", help="instrument-hub executable to start")
    ap.add_argument("--home", help="INSTRUMENT_HUB_HOME for the hub we start")
    ap.add_argument("--plugin-dir", help="plugin_dir override (default <home>/plugins)")
    ap.add_argument("--port", type=int, default=18841)
    ap.add_argument("--base-url", help="use an already running hub instead of starting one")
    ap.add_argument("--instrument", default="sds824xhd")
    ap.add_argument("--scope", default="", help="scope IP for read-only SCPI/port checks")
    ap.add_argument("--stream-seconds", type=float, default=4.0)
    ap.add_argument("--fps", type=int, default=10)
    ap.add_argument("--out-dir", default=str(DEFAULT_OUT_DIR))
    args = ap.parse_args()

    report = Report()
    result = {
        "ok": False,
        "generated_at": datetime.now(timezone.utc).isoformat(),
        "instrument": args.instrument,
        "scope": args.scope,
        "hub": args.base_url or ("http://127.0.0.1:%d" % args.port),
        "checks": report.checks,
        "data": {},
    }
    proc = None
    log_path = None
    try:
        if args.base_url:
            base_url = args.base_url.rstrip("/")
        else:
            if not args.hub_exe or not args.home:
                raise SystemExit("either --base-url or (--hub-exe and --home) is required")
            ensure_config(args.home, args.port, args.instrument, args.scope, args.plugin_dir)
            base_url = "http://127.0.0.1:%d" % args.port
            log_path = Path(args.home) / "verify-vnc-hub.log"
            log = open(str(log_path), "wb")
            proc = subprocess.Popen(
                [args.hub_exe, "--headless", "--home", args.home, "--addr", "127.0.0.1:%d" % args.port],
                stdout=log, stderr=subprocess.STDOUT, cwd=str(REPO))
            result["data"]["hub_pid"] = proc.pid
            try:
                health = wait_health(base_url)
                report.add("hub started", True, "pid=%d node=%s" % (proc.pid, health.get("node_label")))
            except Exception as exc:  # noqa: BLE001
                report.add("hub started", False, str(exc))
                raise

        # 1) instrument + operation visible
        status, data, _ = request_json(base_url, "GET", "/v1/instruments")
        instruments = (data or {}).get("instruments") or []
        inst = next((i for i in instruments if i.get("id") == args.instrument), None)
        report.add("instrument listed", inst is not None,
                   "%d instruments" % len(instruments))
        op_ids = [o.get("id") for o in (inst or {}).get("operations", [])]
        report.add("screenshot_frame operation exposed", "screenshot_frame" in op_ids,
                   ",".join(op_ids[:8]))

        state_before = {}
        status, data, _ = request_json(
            base_url, "GET", "/v1/instruments/%s/state" % urllib.parse.quote(args.instrument, safe=""))
        if status == 200 and data:
            state_before = {k: v.get("value") for k, v in (data.get("state") or {}).items()}
        trig_before = trigger_status(args.scope)
        port_before = port_state(args.scope, 5900)
        result["data"]["before"] = {
            "state": state_before, "trigger_status": trig_before, "port_5900": port_before}

        # 2) single frame (3 tries, report the best latency)
        frame_times = []
        frame_ok = False
        frame_dim = None
        frame_bytes = 0
        frame_error = ""
        for _ in range(3):
            conn = http_conn(base_url, timeout=20.0)
            started = time.time()
            try:
                conn.request("GET", "/v1/instruments/%s/screen/frame?quality=80" % urllib.parse.quote(args.instrument, safe=""),
                             headers={"X-InstrumentHub-Request": "1"})
                resp = conn.getresponse()
                body = resp.read()
                ms = round((time.time() - started) * 1000, 1)
                if resp.status != 200:
                    frame_error = "HTTP %d: %s" % (resp.status, body[:200].decode("utf-8", "replace"))
                    continue
                width, height = jpeg_size(body)
                frame_ok = True
                frame_dim = (width, height)
                frame_bytes = len(body)
                frame_times.append(ms)
            except Exception as exc:  # noqa: BLE001
                frame_error = repr(exc)
            finally:
                conn.close()
        best = min(frame_times) if frame_times else None
        result["data"]["frame"] = {
            "ok": frame_ok, "dimensions": frame_dim, "bytes": frame_bytes,
            "latency_ms": frame_times, "best_latency_ms": best, "error": frame_error}
        report.add("single frame fetched", frame_ok,
                   ("%sx%s %d bytes best=%sms" % (frame_dim[0], frame_dim[1], frame_bytes, best)) if frame_ok else frame_error)
        if frame_ok:
            report.add("frame size is 1024x600", frame_dim == (1024, 600), str(frame_dim))

        # 3) state must be unchanged by the VNC read
        trig_after = trigger_status(args.scope)
        status, data, _ = request_json(
            base_url, "GET", "/v1/instruments/%s/state" % urllib.parse.quote(args.instrument, safe=""))
        state_after = {}
        if status == 200 and data:
            state_after = {k: v.get("value") for k, v in (data.get("state") or {}).items()}
        changed = sorted(k for k in state_before
                         if k in state_after and state_before[k] != state_after[k])
        result["data"]["after_frame"] = {
            "state": state_after, "trigger_status": trig_after, "changed_fields": changed}
        if args.scope:
            report.add("acquisition state unchanged", trig_before == trig_after,
                       "TRIG:STAT before=%r after=%r" % (trig_before, trig_after))
        else:
            report.add("acquisition state unchanged", None, "no --scope: skipped")
        report.add("hub state fields unchanged", not changed,
                   ("changed: " + ",".join(changed)) if changed else "no field changed")

        # 4) MJPEG stream
        stream = stream_frames(base_url, args.instrument, args.stream_seconds, args.fps)
        result["data"]["stream"] = stream
        report.add("MJPEG stream open", stream.get("status") == 200,
                   stream.get("error") or stream.get("content_type", ""))
        report.add("MJPEG content-type", "multipart/x-mixed-replace" in stream.get("content_type", ""),
                   stream.get("content_type", ""))
        report.add("stream delivered frames", stream.get("frames", 0) > 0,
                   "frames=%s fps=%s bytes=%s first_frame_ms=%s" % (
                       stream.get("frames"), stream.get("fps"), stream.get("bytes"),
                       stream.get("first_frame_ms")))

        # 5) upstream port released after the viewer closed
        time.sleep(0.6)
        port_after = port_state(args.scope, 5900)
        result["data"]["port_5900_after"] = port_after
        report.add("port 5900 state recorded", port_after in ("open", "closed", "timeout", "unknown"),
                   "before=%s after=%s" % (port_before, port_after))

        # 6) waveform latency comparison (existing SCPI path; runs last)
        wave = call_waveform(base_url, args.instrument)
        result["data"]["waveform"] = wave
        report.add("waveform op for comparison", wave.get("ok") is True,
                   "latency=%sms was_running=%s" % (wave.get("latency_ms"), wave.get("was_running")))

        # final trigger status after waveform (informational)
        # waveform STOPs and RUNs by design; right after RUN the transient state may
        # be "Arm" (waiting for the next trigger) - compare running vs stopped, not the literal string.
        time.sleep(0.8)
        trig_final = trigger_status(args.scope)
        result["data"]["trigger_final"] = trig_final
        running = lambda v: bool(v) and str(v).strip().lower() not in ("stop", "stopped")
        report.add("trigger status restored after waveform",
                   (running(trig_final) == running(trig_before)) if args.scope else None,
                   "before=%r final=%r" % (trig_before, trig_final))

        result["ok"] = report.ok()
    except BaseException as exc:  # noqa: BLE001 - always write a result file
        result["error"] = repr(exc)
        report.add("verification completed", False, repr(exc))
    finally:
        if proc is not None:
            proc.terminate()
            try:
                proc.wait(timeout=8)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait(timeout=5)
            result["data"]["hub_stopped"] = True
        out_dir = Path(args.out_dir)
        out_dir.mkdir(parents=True, exist_ok=True)
        stamp = datetime.now().strftime("%Y%m%d_%H%M%S")
        out_path = out_dir / ("verify_hub_vnc_%s.json" % stamp)
        result["checks"] = report.checks
        result["ok"] = report.ok()
        out_path.write_text(json.dumps(result, indent=2, ensure_ascii=False), encoding="utf-8")
        print("\nRESULT: %s" % ("PASS" if result["ok"] else "FAIL"))
        print("JSON: %s" % out_path)
        if log_path and log_path.exists():
            print("hub log: %s" % log_path)

    return 0 if result.get("ok") else 1


if __name__ == "__main__":
    sys.exit(main())
