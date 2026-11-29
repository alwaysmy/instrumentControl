"""SSE 事件流——**唯一的推送通道**。

为什么不用 WebSocket：中控的推送是**单向**的（服务端 → 浏览器），而唯一的反向
需求（人类操作面板）走普通 POST 就够了。SSE 在 stdlib 里 30 行能写完，还能被
`EventSource` 自动重连，不需要任何第三方依赖——**中控必须能在一台只有 Python
标准库的机器上起来**（MCP 服务器也是这个前提）。

## 断线补齐

带 `Last-Event-ID` 重连时从 `since_seq+1` 补发（`events.jsonl` 是持久的），
所以 UI 断线期间发生的人类改动**不会丢**——这正是"人类调了仪器 agent 必须知道"
那条需求在传输层的保证。
"""
from __future__ import annotations

import json
import queue
import threading
import time
from typing import Any, Iterable

from ..core.errors import ConsoleError

__all__ = ["EventHub", "HEARTBEAT_S"]

#: 空闲心跳间隔（秒）。反代/浏览器对空闲连接有超时，心跳同时让 `EventSource`
#: 的 `onerror` 不误报。
HEARTBEAT_S = 15.0


class EventHub:
    """扇出器：一个 `StateStore` 事件流，多个订阅者。"""

    def __init__(self, store: Any, max_queue: int = 1000) -> None:
        self._store = store
        self._max_queue = max_queue
        self._subscribers: set[queue.Queue] = set()
        self._lock = threading.Lock()
        self._seq = 0
        self._stop = threading.Event()
        self._thread: threading.Thread | None = None

    # ------------------------------------------------------------- 生命周期
    def start(self) -> None:
        with self._lock:
            if self._thread is not None:
                return
            self._seq = self._store.last_seq()
            self._thread = threading.Thread(
                target=self._run, name="console-sse", daemon=True)
            self._thread.start()

    def stop(self) -> None:
        self._stop.set()
        with self._lock:
            subs = list(self._subscribers)
            self._subscribers.clear()
        for q in subs:
            q.put(None)

    # ------------------------------------------------------------- 订阅
    def subscribe(self) -> queue.Queue:
        self.start()
        q: queue.Queue = queue.Queue(maxsize=self._max_queue)
        with self._lock:
            self._subscribers.add(q)
        return q

    def unsubscribe(self, q: queue.Queue) -> None:
        with self._lock:
            self._subscribers.discard(q)

    @property
    def subscriber_count(self) -> int:
        with self._lock:
            return len(self._subscribers)

    # ------------------------------------------------------------- 内部
    def _run(self) -> None:
        last_beat = time.monotonic()
        while not self._stop.is_set():
            try:
                events = self._store.events(since_seq=self._seq, limit=200)
            except Exception:                    # noqa: BLE001 存储故障不该杀掉推流
                events = []
            for event in events:
                self._seq = max(self._seq, int(event.seq))
                payload = {"type": "change", **event.to_dict()}
                self._fanout(payload)
            if events:
                last_beat = time.monotonic()
            elif time.monotonic() - last_beat >= HEARTBEAT_S:
                self._fanout({"type": "heartbeat", "seq": self._seq,
                              "ts": time.time(),
                              "subscribers": self.subscriber_count})
                last_beat = time.monotonic()
            self._stop.wait(0.25)

    def _fanout(self, payload: dict[str, Any]) -> None:
        data = json.dumps(payload, ensure_ascii=False, default=str)
        with self._lock:
            subs = list(self._subscribers)
        for q in subs:
            try:
                q.put_nowait(data)
            except queue.Full:
                # 慢消费者：丢掉最旧的一条，保证它看到的是**最新**状态
                # （面板对过时事件没有价值，而 agent 侧还有 events.jsonl 可补）。
                try:
                    q.get_nowait()
                    q.put_nowait(data)
                except queue.Empty:          # pragma: no cover
                    pass

    # ------------------------------------------------------------- 回放
    def backlog(self, since_seq: int) -> Iterable[str]:
        """重连时补发的历史事件（`Last-Event-ID`）。"""
        try:
            events = self._store.events(since_seq=max(0, since_seq), limit=500)
        except Exception:                        # noqa: BLE001
            return []
        return [json.dumps({"type": "change", **event.to_dict()},
                           ensure_ascii=False, default=str) for event in events]

    @staticmethod
    def format_event(data: str, event_id: int | None = None) -> bytes:
        head = f"id: {event_id}\n" if event_id is not None else ""
        return f"{head}event: message\ndata: {data}\n\n".encode("utf-8")

    @staticmethod
    def parse_last_event_id(raw: str | None) -> int:
        try:
            return max(0, int(str(raw).strip()))
        except (TypeError, ValueError):
            return 0


def require_hub(hub: EventHub | None) -> EventHub:
    if hub is None:
        raise ConsoleError("事件推送未启用", hint="中控以 embedded 模式运行时没有 SSE。")
    return hub
