"""上下文装配器——把"中控里发生的事"变成**agent 能读的一段话**。

解决的问题（用户原话）："人类操作的时候，应该插入变更信息到上下文，避免人类调整了
仪器之后还需要单独告知 agent。"

实现要点：

* 只注入**人类**发起的、**尚未确认**的改动（`source=human` 且 `acknowledged=False`）。
  轮询与 agent 自己的读取不注入——那是噪音，会污染前缀缓存。
* 注入的是**可执行的下一步**，不是流水账：告诉模型"先读回真实状态再决定"，
  并给出确认入口。
* 没有任何人类改动时**返回空串**（DSH 的 `systemPrompt.section` 对空串贡献为零），
  所以安静时这个功能完全不影响提示词前缀——这对 KV cache 很重要。
* 文本长度硬上限（`max_changes` + 每行截断），防止一次批量操作把上下文撑爆。

为什么不放在 MCP 工具返回体里：工具返回体只在**调用时**出现，而"人在 agent 思考
中途动了设备"这件事需要在下一次**请求**就能看到。系统提示词是唯一每轮都重算的
位置。
"""
from __future__ import annotations

import os
import time
from typing import Any, Iterable, Mapping

from .snapshot import SOURCE_HUMAN, ChangeEvent, StateStore

__all__ = [
    "CONTEXT_ENV",
    "ContextAssembler",
    "context_enabled",
]

#: 设 `0` 可整体关闭上下文注入（排查"模型被提示词带偏"时先试这个）。
CONTEXT_ENV = "INSTRUMENT_CONSOLE_CONTEXT"

#: 每个字段名最多多少字符（仪器标签可能很长）。
_MAX_LABEL = 40
#: 单条改动摘要最多多少字符。
_MAX_LINE = 300


def context_enabled() -> bool:
    raw = os.environ.get(CONTEXT_ENV, "").strip().lower()
    return raw not in ("0", "false", "no", "off")


class ContextAssembler:
    """把中控状态渲染成系统提示词片段。"""

    def __init__(self, store: StateStore, *, base_url: str | None = None,
                 max_changes: int = 12):
        self._store = store
        self._base_url = base_url
        self._max_changes = max(1, int(max_changes))

    # ------------------------------------------------------------- 渲染
    def render(self, *, labels_by_instrument: Mapping[str, Mapping[str, str]] | None = None,
               policies: Mapping[str, Any] | None = None, actor: Any = None) -> str:
        """渲染提示词片段；无事可报时返回**空串**。"""
        if not context_enabled():
            return ""
        labels_by_instrument = labels_by_instrument or {}
        policies = policies or {}

        changes = self._pending_changes(policies, actor=actor)
        unread = self._never_read(policies)
        lines: list[str] = []

        if changes:
            lines.append("### 人类刚在仪器面板上做的改动（尚未同步给你）")
            for event in changes:
                lines.append(f"- {self._format(event, labels_by_instrument)}")
            lines.append(
                "> 这些改动是人直接做的。**继续实验前先读回真实状态**"
                "（如 `psu_status` / `sds_status` / `mho_status`），再决定是否覆盖；"
                "处理完调用 `instr_console_ack` 标记已读，否则会一直提示。"
            )
        if unread:
            lines.append("### 尚未读取过状态的仪器")
            for item in unread:
                lines.append(f"- {item}")
            lines.append("> 这些仪器本次会话还没有读过状态，直接写参数可能基于错误假设。")

        if not lines:
            return ""

        header = ["## 仪器中控（Instrument Console）"]
        if self._base_url:
            header.append(f"实时面板：{self._base_url}（人类可在此操作，改动会出现在下面）")
        return "\n".join(header + [""] + lines)

    # ------------------------------------------------------------- 内部
    def _pending_changes(self, policies: Mapping[str, Any],
                         actor: Any = None) -> list[ChangeEvent]:
        limit = self._max_changes
        for policy in policies.values():
            limit = max(limit, int(getattr(policy, "max_changes", 0) or 0))
        rows = self._store.pending_human_changes(limit=limit, actor=actor)
        # 只保留**这个工作集**里"值真的变了"或"操作失败"的事件。
        return [e for e in rows if e.instrument in policies and (e.changes or not e.ok)]

    def _never_read(self, policies: Mapping[str, Any]) -> list[str]:
        out: list[str] = []
        for instrument in policies:
            snapshot = self._store.snapshot(instrument)
            if snapshot is None or not snapshot.values:
                out.append(f"`{instrument}`")
        return out

    def _format(self, event: ChangeEvent,
                labels: Mapping[str, Mapping[str, str]]) -> str:
        table = labels.get(event.instrument) or {}
        text = event.summary(table)
        if len(text) > _MAX_LINE:
            text = text[:_MAX_LINE] + "…"
        ago = _ago(event.ts)
        return f"{text}（{ago}）"

    # ------------------------------------------------------------- 确认
    def acknowledge(self, *, instrument: str | None = None,
                    upto_seq: int | None = None, actor: Any = None) -> int:
        """标记人类改动已读；返回本次标记的条数。"""
        return self._store.acknowledge(instrument=instrument, upto_seq=upto_seq,
                                       actor=actor)


def _ago(ts: float) -> str:
    delta = max(0.0, time.time() - ts)
    if delta < 60:
        return f"{delta:.0f}s 前"
    if delta < 3600:
        return f"{delta / 60:.0f} 分钟前"
    return f"{delta / 3600:.1f} 小时前"


def labels_for(runtimes: Iterable[Any]) -> dict[str, dict[str, str]]:
    """把各仪器的字段显示名汇总成 `{instrument: {field_key: label}}`。"""
    out: dict[str, dict[str, str]] = {}
    for runtime in runtimes:
        spec = runtime.spec
        out[spec.id] = {key: spec.label_for(key, field.label)
                        for key, field in runtime.field_map.items()}
    return out


def policies_for(runtimes: Iterable[Any]) -> dict[str, Any]:
    return {runtime.spec.id: runtime.context for runtime in runtimes}
