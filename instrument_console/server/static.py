"""静态资源服务——**零构建**的前端（浏览器直接跑 ES module）。

## 为什么不做构建

中控的 UI 必须能在**任何一台**装了 Python 的机器上起来（MCP 服务器上、实验台
的工控机上、别人的笔记本上）。一旦引入打包步骤（vite/webpack），"先 `pnpm build`
再启动"就变成了新的部署前提，而这恰恰是 `instrumentControl` 这条链路一直在避免
的（对比：MCP 端只用 stdlib）。

所以前端是 **1 个 `index.html` + 若干 `.js`（原生 ES module）+ 1 个 `.css`**，
浏览器直接加载。代价是不能用 JSX/TS——用 `h()` 辅助函数手写 DOM（20 行）。

## 路径安全

`_resolve()` 只允许 `web_root` 下的文件，且**先 `resolve()` 再比较**
（`..\\..\\etc\\passwd` 之类的穿越在 Windows 上还有 `\\?\\` 与短名变体，
只做字符串前缀判断是不够的）。
"""
from __future__ import annotations

import mimetypes
from pathlib import Path

__all__ = ["WEB_ROOT", "content_type", "resolve_static"]

WEB_ROOT = Path(__file__).resolve().parents[1] / "web"

_EXTRA_TYPES = {
    ".js": "text/javascript; charset=utf-8",
    ".mjs": "text/javascript; charset=utf-8",
    ".css": "text/css; charset=utf-8",
    ".html": "text/html; charset=utf-8",
    ".json": "application/json; charset=utf-8",
    ".svg": "image/svg+xml",
    ".png": "image/png",
    ".ico": "image/x-icon",
    ".woff2": "font/woff2",
    ".map": "application/json; charset=utf-8",
}

#: 静态资源缓存策略：开发期**不缓存**（热加载/改完刷新即见），只有带 `?v=` 的
#: 才给长缓存。中控是本地服务，带宽不是瓶颈，正确性优先。
NO_CACHE = "no-cache, no-store, must-revalidate"


def content_type(path: Path) -> str:
    suffix = path.suffix.lower()
    if suffix in _EXTRA_TYPES:
        return _EXTRA_TYPES[suffix]
    guessed, _ = mimetypes.guess_type(path.name)
    return guessed or "application/octet-stream"


def resolve_static(relative: str, *, root: Path | None = None) -> Path | None:
    """把 URL 路径解析成磁盘文件；越界、不存在、是目录（除 index.html）都返回 None。"""
    base = (root or WEB_ROOT).resolve()
    clean = relative.split("?", 1)[0].split("#", 1)[0].lstrip("/")
    if not clean:
        clean = "index.html"
    candidate = (base / clean).resolve()
    if candidate != base and base not in candidate.parents:
        return None
    if candidate.is_dir():
        candidate = candidate / "index.html"
    return candidate if candidate.is_file() else None
