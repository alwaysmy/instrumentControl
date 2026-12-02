"""Capture the oscilloscope web UI (incl. noVNC remote panel) with a real browser.

Uses Playwright + installed Edge (channel="msedge") in headless mode, so it does
not disturb the user's own browser session. Read-only: it only loads pages.

Wait discipline: instead of a fixed sleep, poll (bounded) until the noVNC canvas
actually has non-blank pixels, then screenshot.

Run: python TEST_SCRIPTS/sds/capture_web_ui_20261116_054600.py
"""
import json
import sys
import time
from pathlib import Path

from playwright.sync_api import sync_playwright

BASE = "http://192.168.31.220"
OUT_DIR = Path(r"D:\MyProjects\AI\instrumentControl\TEST_DATA\sds\web_ui_20261116")
OUT_DIR.mkdir(parents=True, exist_ok=True)

CANVAS_READY_JS = """
(() => {
  const c = document.getElementById('noVNC_canvas');
  if (!c || !c.width || !c.height) return {ready: false, reason: 'no-canvas'};
  const ctx = c.getContext('2d');
  const d = ctx.getImageData(0, 0, c.width, c.height).data;
  let nonBlack = 0;
  for (let i = 0; i < d.length; i += 4) {
    if (d[i] + d[i+1] + d[i+2] > 30) nonBlack++;
  }
  const ratio = nonBlack / (d.length / 4);
  return {ready: ratio > 0.02, ratio: ratio, w: c.width, h: c.height};
})()
"""


def wait_canvas(page, timeout_s: float = 30.0) -> dict:
    deadline = time.monotonic() + timeout_s
    last = {}
    while time.monotonic() < deadline:
        try:
            last = page.evaluate(CANVAS_READY_JS)
        except Exception as exc:  # noqa: BLE001
            last = {"ready": False, "reason": f"eval-error: {exc}"}
        if last.get("ready"):
            return last
        page.wait_for_timeout(500)
    return last


def main() -> int:
    results = []
    with sync_playwright() as p:
        browser = p.chromium.launch(channel="msedge", headless=True)
        page = browser.new_page(viewport={"width": 1600, "height": 1000})

        # 1) home / info page
        page.goto(f"{BASE}/", wait_until="load", timeout=25000)
        page.wait_for_selector(".device_mode", timeout=15000)
        page.wait_for_timeout(800)
        home_png = OUT_DIR / "sds824x_web_home_pw_20261116.png"
        page.screenshot(path=str(home_png))
        model = page.evaluate("(() => { const e = document.querySelector('.device_mode'); return e ? e.value : null; })()")
        ip = page.evaluate("(() => { const t = document.querySelector('.f_ip'); return t ? t.innerText.trim() : null; })()")
        results.append({"page": "home", "png": str(home_png), "model": model, "ip": ip})

        # 2) noVNC remote panel
        page.goto(f"{BASE}/Instrument/novnc/vnc_auto.php", wait_until="load", timeout=25000)
        state = wait_canvas(page, timeout_s=30)
        vnc_png = OUT_DIR / "sds824x_web_novnc_pw_20261116.png"
        page.screenshot(path=str(vnc_png))
        title = page.title()
        results.append({"page": "novnc", "png": str(vnc_png), "title": title, "canvas": state})

        # 3) SCPI page
        page.goto(f"{BASE}/SCPI_control.php", wait_until="load", timeout=25000)
        page.wait_for_selector("textarea", timeout=15000)
        scpi_png = OUT_DIR / "sds824x_web_scpi_pw_20261116.png"
        page.screenshot(path=str(scpi_png))
        results.append({"page": "scpi", "png": str(scpi_png), "title": page.title()})

        browser.close()

    print(json.dumps(results, indent=2, ensure_ascii=True))
    return 0


if __name__ == "__main__":
    sys.exit(main())
