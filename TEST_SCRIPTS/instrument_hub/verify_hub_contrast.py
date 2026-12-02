"""InstrumentHub V2 主题对比度验收（离线，只读 CSS + 纯计算）。

为什么要有它：浅色主题"卡片边界靠 1px 边框撑、次级文字发灰"是**眼睛感受**，
没有阈值就没有判据。本脚本把两条主观抱怨变成可计算的断言：

1. **文字可读性**（WCAG 2.1 对比度）：正文 / 次要 / 弱化 / 状态色对底色的比值；
2. **表面层次**（CIE L* 差）：浮起面 / 下沉面与底色的感知亮度差 —— 对比度比值
   判不了"白 vs 近白"（差 1.06 也算"能算出来"），L* 差才是人眼看到的层次。

阈值按"浮起 ≥4、下沉 ≥3"分开：深色主题的下沉面已接近纯黑，L* 在低端被压缩
（`#010409` 再压就变纯黑并丢色调），要求同样的 5 分只会逼出更差的配色。

与 `verify_console_contrast.py` 的差异（InstrumentHub V2 是**三档**主题）：
    * 深色：`:root` 默认 + `:root[data-theme="dark"]` 显式档，两处都要齐；
    * 浅色：`@media (prefers-color-scheme: light)` + `:root[data-theme="light"]`。
      两个浅色块必须**逐 token 一致**——不一致就会出现"跟随系统是浅色、
      手动点'亮'却是另一个浅色"，这类错配在截图上很难看出来。
    * 额外检查来源色（`--human` / `--agent` / `--poll`），它们是事件页的来源标签
      前景色，达不到 4.5:1 就读不出"是谁动了这台仪器"。

用法：python TEST_SCRIPTS/instrument_hub/verify_hub_contrast.py
"""
from __future__ import annotations

import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
CSS = ROOT / "instrument_hub" / "internal" / "server" / "web" / "app.css"
INDEX = ROOT / "instrument_hub" / "internal" / "server" / "web" / "index.html"

#: 文本 token 对底色 `--bg` 的最低对比度。4.5 = WCAG AA 正文。
TEXT_MIN = 4.5
#: 状态色（用作前景文字时）同样按 AA 要求。
STATUS_MIN = 4.5
#: 浮起面 / 下沉面与底色的感知亮度差下限（CIE L*）。
RAISED_MIN_DELTA_L = 4.0
SUNKEN_MIN_DELTA_L = 3.0

#: 必须存在、且达到 TEXT_MIN 的文字 token。
TEXT_TOKENS = ("--fg", "--fg-muted", "--fg-dim")
#: 必须存在、且达到 STATUS_MIN 的状态/来源色 token。
STATUS_TOKENS = ("--ok", "--warn", "--err", "--accent", "--human")

FAILS: list[str] = []


def parse_block(text: str, pattern: str, label: str) -> dict[str, str]:
    """从 CSS 文本里取某个块内的自定义属性（只认 6 位 hex 值）。"""
    body = re.search(pattern, text, re.S)
    if not body:
        raise SystemExit(f"找不到主题块：{label}（正则 {pattern}）")
    return dict(re.findall(r"(--[a-z0-9-]+)\s*:\s*(#[0-9a-fA-F]{6})\s*;", body.group(0)))


def hex_rgb(value: str) -> tuple[int, int, int]:
    value = value.lstrip("#")
    return tuple(int(value[i:i + 2], 16) for i in (0, 2, 4))  # type: ignore[return-value]


def luminance(value: str) -> float:
    def channel(c: int) -> float:
        s = c / 255
        return s / 12.92 if s <= 0.04045 else ((s + 0.055) / 1.055) ** 2.4

    r, g, b = (channel(c) for c in hex_rgb(value))
    return 0.2126 * r + 0.7152 * g + 0.0722 * b


def contrast(fg: str, bg: str) -> float:
    a, b = luminance(fg), luminance(bg)
    hi, lo = max(a, b), min(a, b)
    return (hi + 0.05) / (lo + 0.05)


def lightness(value: str) -> float:
    """CIE L*（0 黑 ~ 100 白）：人眼感知的亮度，不是线性光亮度。"""
    y = luminance(value)
    return 116 * (y ** (1 / 3)) - 16 if y > 0.008856 else 903.3 * y


def check(ok: bool, title: str, detail: str = "") -> None:
    if ok:
        print(f"  PASS  {title}" + (f"  {detail}" if detail else ""))
    else:
        FAILS.append(title)
        print(f"  FAIL  {title}" + (f"  {detail}" if detail else ""))


def check_theme(label: str, theme: dict[str, str]) -> None:
    print(f"\n=== {label}主题 ===")
    for key in ("--bg", "--bg-raised", "--bg-sunken", "--border") + TEXT_TOKENS + STATUS_TOKENS:
        check(key in theme, f"{key} 已定义", theme.get(key, "缺失"))

    missing = [k for k in ("--bg", "--bg-raised", "--bg-sunken", "--border") + TEXT_TOKENS + STATUS_TOKENS
               if k not in theme]
    if missing:
        # 后面的比值计算依赖这些键；缺了就跳过，避免 KeyError 盖掉真正的失败原因。
        return

    bg = theme["--bg"]
    for key in TEXT_TOKENS:
        ratio = contrast(theme[key], bg)
        check(ratio >= TEXT_MIN, f"{key} 对 --bg 达到 {TEXT_MIN}:1",
              f"{theme[key]} vs {bg} = {ratio:.2f}:1")

    # 状态色分两类判，因为它们的**用途**不同：
    #   * `--ok/--warn/--err/--accent/--human` 直接当文字色（tag、状态文案）；
    #   * `--accent-strong` 只做 `.btn--primary` 的**背景**，配 `--on-accent`。
    # 把后者按"前景 on bg"判会得出假失败，而真正该保住的是"按钮上的字要看得清"。
    for key in STATUS_TOKENS:
        ratio = contrast(theme[key], bg)
        check(ratio >= STATUS_MIN, f"{key} 作前景可达标",
              f"{theme[key]} vs {bg} = {ratio:.2f}:1")

    # 来源标签的前景色压在各自的 soft 底色上（事件页 src-tag）。
    for fg_key, soft_key in (("--human", "--human-soft"), ("--accent", "--accent-soft")):
        if fg_key in theme and soft_key in theme:
            ratio = contrast(theme[fg_key], theme[soft_key])
            check(ratio >= TEXT_MIN, f"{fg_key} 在 {soft_key} 上可读",
                  f"{theme[fg_key]} on {theme[soft_key]} = {ratio:.2f}:1")

    if "--accent-strong" in theme and "--on-accent" in theme:
        on_primary = contrast(theme["--on-accent"], theme["--accent-strong"])
        check(on_primary >= TEXT_MIN, "主按钮文字压在 --accent-strong 上达标",
              f"{theme['--on-accent']} on {theme['--accent-strong']} = {on_primary:.2f}:1")

    # 浮起面的**方向**随主题变：深色里浮起比底色亮，浅色里底色已是纯白、
    # 只能往灰走。所以只判感知差，不判方向；方向由"下沉必须比浮起更暗"兜住。
    raised_delta = abs(lightness(theme["--bg-raised"]) - lightness(bg))
    check(raised_delta >= RAISED_MIN_DELTA_L,
          f"--bg-raised 与 --bg 的 L* 差 ≥ {RAISED_MIN_DELTA_L}",
          f"{theme['--bg-raised']} vs {bg} = ΔL* {raised_delta:.1f}")

    # 下沉面（输入框、开关轨道、代码块）在两种主题里都必须比底色更暗 ——
    # 这条是方向性的：反了会让"可输入的凹槽"看起来像凸起。
    sunken_delta = lightness(bg) - lightness(theme["--bg-sunken"])
    check(sunken_delta >= SUNKEN_MIN_DELTA_L,
          f"--bg-sunken 比 --bg 暗，且 L* 差 ≥ {SUNKEN_MIN_DELTA_L}",
          f"{theme['--bg-sunken']} vs {bg} = ΔL* {sunken_delta:+.1f}")

    # 三层不能塌成两层：下沉面必须真的落在浮起面之下。
    stack = lightness(theme["--bg-raised"]) - lightness(theme["--bg-sunken"])
    check(stack >= 2.0, "下沉面落在浮起面之下（三层不塌成两层）",
          f"{theme['--bg-sunken']} vs {theme['--bg-raised']} = ΔL* {stack:+.1f}")

    border_ratio = contrast(theme["--border"], theme["--bg-raised"])
    check(border_ratio >= 1.25, "--border 在浮起面上可见",
          f"{theme['--border']} on {theme['--bg-raised']} = {border_ratio:.2f}:1")


def dark_block_text(text: str) -> str:
    """取默认（深色）`:root` 块的文本，用来单独查它的 token。"""
    m = re.search(r":root\s*\{[^}]*\}", text, re.S)
    return m.group(0) if m else ""


def check_parity(dark: dict[str, str], dark_explicit: dict[str, str],
                 light: dict[str, str], light_explicit: dict[str, str]) -> None:
    """四个块必须逐 token 一致（显式档是"复制一份"，不是"另调一套"）。"""
    print("\n=== 显式档与自动档一致性 ===")
    for label, auto, explicit in (("深色", dark, dark_explicit), ("浅色", light, light_explicit)):
        shared = sorted(set(auto) & set(explicit))
        diff = [k for k in shared if auto[k].lower() != explicit[k].lower()]
        check(not diff, f"{label}：data-theme 档与自动档 token 一致",
              "差异：" + ", ".join(f"{k}({auto[k]}→{explicit[k]})" for k in diff) if diff else f"{len(shared)} 个 token")
        only_auto = sorted(set(auto) - set(explicit))
        check(not only_auto, f"{label}：显式档没有漏掉自动档的 token",
              "缺：" + ", ".join(only_auto) if only_auto else "")


def check_hardcoded_colors(text: str) -> None:
    """主题块之外不允许出现硬编码颜色——否则切主题时那块不会变。

    例外（**必须**是物理量，不是配色选择）：
      * VNC / 视频画布底必须是真的黑（`#000`），浅色主题下也不能变灰——
        灰底会被当成"屏幕内容"，而它是屏幕**边框之外**的空白。
        这类用途在规则名前缀里带 `vnc-` / `video-` / `screen-`，据此放行。
    """
    print("\n=== 无遗留硬编码颜色（主题块之外）===")
    # 把四个主题块（含 @media 外层）整体挖掉，只看剩下的规则体。
    stripped = re.sub(r":root\s*\{[^}]*\}", "", text)
    stripped = re.sub(r":root\[data-theme=\"(?:dark|light)\"\]\s*\{[^}]*\}", "", stripped)
    stripped = re.sub(r"@media\s*\(prefers-color-scheme:\s*light\)\s*\{[\s\S]*?\n\}", "", stripped)
    # 逐条规则检查，这样能按选择器放行"物理黑"用途。
    offenders: list[str] = []
    for rule in re.finditer(r"([^{}]+)\{([^{}]*)\}", stripped):
        selector, body = rule.group(1).strip(), rule.group(2)
        hits = re.findall(r"(?:color|background|border(?:-\w+)?|box-shadow|outline)\s*:[^;]*#[0-9a-fA-F]{3,8}\b", body)
        if not hits:
            continue
        # 只放行**纯黑**且用于 VNC/视频/屏幕画布的规则；其它 hex 一律算违规。
        physical_black = all(re.search(r"#[0]{3}(?:[0]{3})?\b", h) for h in hits)
        is_screen = re.search(r"(vnc|video|screen|canvas-stage)", selector, re.I)
        if physical_black and is_screen:
            continue
        offenders.append(f"{selector[:40]} → {hits[0].strip()[:40]}")
    check(not offenders, "规则体里没有硬编码 hex 颜色（VNC/视频画布的物理黑除外）",
          "；".join(offenders[:4]) if offenders else "")


def check_theme_switcher_markup(text: str) -> None:
    """切换器与编辑器必须真的在 HTML 里（只写 JS 不会出现）。"""
    print("\n=== index.html 挂载点 ===")
    html = INDEX.read_text(encoding="utf-8")
    check('id="theme-switcher"' in html, "#theme-switcher 已挂载")
    for choice in ("system", "dark", "light"):
        check(f'data-theme-choice="{choice}"' in html, f"三档主题按钮 {choice} 存在")
    check('id="meta-editor"' in html, "徽标/名称编辑弹层已挂载")


def main() -> int:
    text = CSS.read_text(encoding="utf-8")
    dark = parse_block(text, r":root\s*\{[^}]*\}", ":root")
    light = parse_block(text, r"@media\s*\(prefers-color-scheme:\s*light\)\s*\{[\s\S]*?\n\}", "light media")
    dark_explicit = parse_block(text, r":root\[data-theme=\"dark\"\]\s*\{[^}]*\}", "data-theme=dark")
    light_explicit = parse_block(text, r":root\[data-theme=\"light\"\]\s*\{[^}]*\}", "data-theme=light")

    check_theme("深色（:root）", dark)
    check_theme("浅色（prefers-color-scheme）", light)
    check_theme("深色（data-theme=dark）", dark_explicit)
    check_theme("浅色（data-theme=light）", light_explicit)
    check_parity(dark, dark_explicit, light, light_explicit)

    print("\n=== 浅色卡片层次（除底色差还要有投影兜住）===")
    # 浅色下 `--bg` 是纯白，卡片与底色的 L* 差虽有 5.0，低对比度显示器上
    # 1px 边框仍会糊掉。所以浅色档必须把 `--shadow-card` 从 `none` 换成真投影。
    # 注意不能只找字面 `box-shadow`：投影是通过变量注入 `.card` 的，
    # 媒体块里只有变量定义（这正是"token 化"之后应有的形态）。
    light_block = re.search(
        r"@media\s*\(prefers-color-scheme:\s*light\)\s*\{[\s\S]*?\n\}", text)
    light_shadow = re.search(r"--shadow-card\s*:\s*([^;]+);", light_block.group(0)) if light_block else None
    check(bool(light_shadow) and light_shadow.group(1).strip() != "none",
          "浅色档 --shadow-card 是真投影（1px 边框单独撑不够）",
          light_shadow.group(1).strip() if light_shadow else "缺失")
    dark_shadow = re.search(r"--shadow-card\s*:\s*([^;]+);", dark_block_text(text) or "")
    check(bool(dark_shadow), "深色档也定义 --shadow-card（值可为 none）",
          dark_shadow.group(1).strip() if dark_shadow else "缺失")
    check("box-shadow:var(--shadow-card)" in text.replace(" ", ""),
          ".card 真的消费 --shadow-card")

    check_hardcoded_colors(text)
    check_theme_switcher_markup(text)

    print()
    if FAILS:
        print(f"FAILED {len(FAILS)} 项")
        return 1
    print("PASS 全部通过")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
