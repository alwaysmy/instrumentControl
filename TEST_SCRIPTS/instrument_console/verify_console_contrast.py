"""主题对比度验收（离线，只读 CSS + 纯计算）。

为什么要有它：浅色主题"卡片边界靠 1px 边框撑、次级文字发灰"是**眼睛感受**，
没有阈值就没有判据，改完也只能靠感觉说"好像强了点"。这里把两条主观抱怨变成
可计算的断言：

1. **文字可读性**（WCAG 2.1 对比度）：正文 / 次要 / 弱化 / 状态色对底色的比值；
2. **表面层次**（CIE L* 差，star 即 LaTeX 星号）：`--bg-raised` 与 `--bg` 的感知
   亮度差 —— 对比度比值判不了"白 vs 近白"（差 1.06 也算"能算出来"），L* 差才是
   人眼看到的层次。

阈值为什么按"浮起 ≥4、下沉 ≥3"分开：深色主题的下沉面已经接近纯黑，L* 在低端
被压缩（`#010409` 再压就要变纯黑并丢掉色调），要求同样的 5 分只会逼出更差的配色。
浮起面（卡片/输入框）在两种主题下都跟底色正面竞争，所以都是 4。

用法：python TEST_SCRIPTS/instrument_console/verify_console_contrast.py
"""
from __future__ import annotations

import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
CSS = ROOT / "instrument_console" / "web" / "app.css"

#: 文本 token 对底色 `--bg` 的最低对比度。4.5 = WCAG AA 正文。
TEXT_MIN = 4.5
#: 状态色（用作前景文字时）同样按 AA 要求。
STATUS_MIN = 4.5
#: 浮起面 / 下沉面与底色的感知亮度差下限（CIE L*）。
RAISED_MIN_DELTA_L = 4.0
SUNKEN_MIN_DELTA_L = 3.0

FAILS: list[str] = []


def parse_theme(text: str, selector_block: str) -> dict[str, str]:
    """从 CSS 文本里取某个块内的自定义属性。"""
    body = re.search(selector_block, text, re.S)
    if not body:
        raise SystemExit(f"找不到主题块：{selector_block}")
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


def main() -> int:
    text = CSS.read_text(encoding="utf-8")
    dark = parse_theme(text, r":root\s*\{[^}]*\}")
    light = parse_theme(text, r"@media\s*\(prefers-color-scheme:\s*light\)\s*\{.*?\n\}")

    for label, theme in (("深色", dark), ("浅色", light)):
        print(f"\n=== {label}主题 ===")
        for key in ("--bg", "--bg-raised", "--fg", "--fg-muted", "--fg-dim"):
            check(key in theme, f"{key} 已定义", theme.get(key, "缺失"))

        bg = theme["--bg"]
        for key, minimum in (("--fg", TEXT_MIN), ("--fg-muted", TEXT_MIN),
                             ("--fg-dim", TEXT_MIN)):
            ratio = contrast(theme[key], bg)
            check(ratio >= minimum,
                  f"{key} 对 --bg 达到 {minimum}:1",
                  f"{theme[key]} vs {bg} = {ratio:.2f}:1")

        # 状态色分两类判，因为它们的**用途**不同：
        #   * `--ok/--warn/--err/--accent/--human` 直接当文字色（tag、状态文案）；
        #   * `--accent-strong` 只做 `.btn--primary` 的**背景**，配 `color:#fff`。
        # 把后者按"前景 on bg"判会得出 4.08 这种假失败，而真正该保住的是
        # "白字在按钮上要看得清"。
        for key in ("--ok", "--warn", "--err", "--accent", "--human"):
            ratio = contrast(theme[key], bg)
            check(ratio >= STATUS_MIN, f"{key} 作前景可达标",
                  f"{theme[key]} vs {bg} = {ratio:.2f}:1")

        on_primary = contrast("#ffffff", theme["--accent-strong"])
        check(on_primary >= TEXT_MIN, "主按钮白字压在 --accent-strong 上达标",
              f"#ffffff on {theme['--accent-strong']} = {on_primary:.2f}:1")

        # 浮起面的**方向**随主题变：深色里浮起比底色亮，浅色里底色已经是纯白、
        # 只能往灰走（Primer 的 canvas-default/selttle 就是"白底 + 灰卡片"）。
        # 所以这里只判感知差，不判方向；方向由下面"下沉必须比浮起更暗"兜住。
        raised_delta = abs(lightness(theme["--bg-raised"]) - lightness(theme["--bg"]))
        check(raised_delta >= RAISED_MIN_DELTA_L,
              f"--bg-raised 与 --bg 的 L* 差 ≥ {RAISED_MIN_DELTA_L}",
              f"{theme['--bg-raised']} vs {theme['--bg']} = ΔL* {raised_delta:.1f}")

        # 下沉面（输入框、开关轨道、代码块）在两种主题里都必须比底色更暗 ——
        # 这条是方向性的，不是装饰性：反了会让"可输入的凹槽"看起来像凸起。
        sunken_delta = lightness(theme["--bg"]) - lightness(theme["--bg-sunken"])
        check(sunken_delta >= SUNKEN_MIN_DELTA_L,
              f"--bg-sunken 比 --bg 暗，且 L* 差 ≥ {SUNKEN_MIN_DELTA_L}",
              f"{theme['--bg-sunken']} vs {theme['--bg']} = ΔL* {sunken_delta:+.1f}")

        # 三层不能塌成两层：下沉面必须真的落在浮起面之下。
        stack = lightness(theme["--bg-raised"]) - lightness(theme["--bg-sunken"])
        check(stack >= 2.0, "下沉面落在浮起面之下（三层不塌成两层）",
              f"{theme['--bg-sunken']} vs {theme['--bg-raised']} = ΔL* {stack:+.1f}")

        border_ratio = contrast(theme["--border"], theme["--bg-raised"])
        check(border_ratio >= 1.25, "--border 在浮起面上可见",
              f"{theme['--border']} on {theme['--bg-raised']} = {border_ratio:.2f}:1")

    print("\n=== 浅色卡片层次（除底色差还要有投影兜住）===")
    # 只在**浅色媒体块内部**找：跨出块外的 `[\s\S]*?` 会把文档后面任意一条
    # box-shadow 都算进来，等于什么都没断言。
    light_block = re.search(
        r"@media\s*\(prefers-color-scheme:\s*light\)\s*\{[\s\S]*?\n\}", text)
    shadow = bool(light_block and re.search(r"box-shadow", light_block.group(0)))
    check(shadow, "浅色媒体块内给浮起面加了投影（1px 边框单独撑不够）")

    print()
    if FAILS:
        print(f"FAILED {len(FAILS)} 项")
        return 1
    print("PASS 全部通过")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
