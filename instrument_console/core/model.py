"""规范（spec）的数据模型——**每台仪器接入的唯一入口**。

设计目标（用户需求："使每个仪器的接入变得更规范化更简单"）：

    接入一台新仪器 = 一个**实例** JSON（选一个已有的**类**）
    接入一个新品类   = 一个**类** JSON（面板布局 + 状态读取路径 + 轮询/上下文策略）
                      + 一个驱动类（实现 `read_state` / `apply`）

这里只放**数据**，不放行为：加载/校验在 `spec.py`，执行在 `bus.py`，判据在
`drivers/`。这样"规范本身可以持续维护"——改 JSON 不会碰任何代码，改代码也不会
悄悄改掉面板语义。

三个刻意的取舍：

1. **状态读取用「快照 + 路径」而不是「一字段一次查询」**。仪器侧 `snapshot()` 一次
   拿全量（SCPI 本来就该这么用），字段只是从快照里取路径；否则 20 个字段就是 20
   次串口往返，轮询会把设备打坏（AGENTS.md 明确警告过长轮询）。
2. **写操作只引用操作 id + 参数模板**，不内嵌 SCPI。操作 id 与 MCP 工具表同源
   （`spec/ops.json` 由 registry 生成并受配平测试保护），所以"面板上能点"与
   "agent 能调"永远是同一件事。
3. **策略（轮询/上下文）是数据**，可被实例覆盖。不同设备重要程度不同（用户原话），
   默认全关，按仪器显式打开。
"""
from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any, Iterable, Mapping

from .errors import SpecError

__all__ = [
    "WIDGETS",
    "CONTEXT_MODES",
    "SELF_PLACEHOLDER",
    "GROUP_KINDS",
    "ROW_EMPHASIS",
    "FIELD_SPANS",
    "FORMATS",
    "Pick",
    "Write",
    "Row",
    "Field",
    "Group",
    "Action",
    "PollPolicy",
    "ContextPolicy",
    "CouplingRule",
    "SharingPolicy",
    "ClassSpec",
    "InstrumentSpec",
    "pick",
    "resolve_template",
    "resolve_op_id",
]

#: 操作 id 里的实例占位符。
#:
#: 为什么需要它：类规范被**多台仪器共享**（`scope` 类同时给 sds / dho / mho），
#: 字段里写死 `sds.channel` 就把类绑死在某台机器上，另外两台直接用不了。写成
#: `{self}.channel` 则在解析到具体实例时替换（`resolve_op_id`）。
SELF_PLACEHOLDER = "{self}"

#: 面板控件类型。新增必须同时改 `web/console.js` 的渲染分派，由
#: `verify_console_spec.py` 断言两边一致。
WIDGETS = (
    "switch",     # 布尔（输出开关、通道显示）
    "number",     # 数值 + 单位（电压/电流/档位）
    "select",     # 枚举（耦合/模式/触发源）
    "text",       # 自由文本（标签、SCPI）
    "readonly",   # 只显示（IDN、测量值）
    "gauge",      # 只显示 + 条形（测量值，带量程）
    "action",     # 按钮（截图/自动定标/复位）
)

#: 上下文读取模式。
CONTEXT_MODES = ("never", "config", "always")

#: 卡片形态。
#:
#: * ``card``   —— 带标题栏的正规卡片（一个通道 / 一个子系统一张）
#: * ``banner`` —— 横幅：不放字段，只在条件成立时提示"当前拓扑变了"（串联/跟踪/并联）
#: * ``inline`` —— 裸网格：公共的小控件（刷新间隔之类），不值得占一张卡片
GROUP_KINDS = ("card", "banner", "inline")

#: 一行内字段的强调程度。**这是"重心"的唯一来源**：
#: 回读值（真实测量）比设定值更需要被看见，保护值次之。
ROW_EMPHASIS = ("normal", "strong", "muted")

#: 字段在行内占的宽度。``auto`` 由网格自己排（一行排得下就一行）。
FIELD_SPANS = ("auto", "full", "half", "third")

#: 数值格式。
#:
#: * ``auto``  —— 按量级自动（当前默认；会**省略尾零**）
#: * ``fixed`` —— 固定 ``decimals`` 位（**不省略尾零**：尾零是分辨率信息）
#: * ``si``    —— 带 SI 前缀 + ``decimals`` 位有效数字（时基 / 频率这类跨 9 个
#:                数量级的量，用定点小数会写成 ``0.000001000``，用科学计数法
#:                又不直观；仪表盘惯例是 ``1.000 µs``）
FORMATS = ("auto", "fixed", "si")


def _need(cond: bool, message: str) -> None:
    if not cond:
        raise SpecError(message)


@dataclass(frozen=True)
class Pick:
    """从驱动快照里取一个值的路径。

    `path` 形如 `channels.ch1.scale_v_div` 或 `ovp_v.0`（`.` 分隔，整数段当下标）。
    取不到时**不猜**：抛 `SpecError`（规范写错了必须在加载期就炸，而不是让面板
    显示一个假值）。
    """

    path: str
    cast: str | None = None    # float | int | bool | str | None
    scale: float = 1.0         # 乘系数（mA→A 这类单位换算）
    offset: float = 0.0

    def __post_init__(self) -> None:
        _need(bool(self.path), "Pick.path 不能为空")
        if self.cast is not None:
            _need(self.cast in ("float", "int", "bool", "str"),
                  f"Pick.cast 非法：{self.cast!r}")

    def extract(self, snapshot: Mapping[str, Any]) -> Any:
        value = _walk(snapshot, self.path)
        if value is None:
            return None
        if self.cast == "bool":
            return bool(value)
        if self.cast == "int":
            return int(round(float(value)))
        if self.cast == "float":
            return float(value) * self.scale + self.offset
        if self.cast == "str":
            return str(value)
        if self.scale != 1.0 or self.offset:
            return float(value) * self.scale + self.offset
        return value


def _walk(obj: Any, path: str) -> Any:
    """按 `.` 分段取值；缺失抛 SpecError（带完整路径，便于定位规范笔误）。"""
    cur = obj
    for part in path.split("."):
        if part == "":
            continue
        if isinstance(cur, Mapping):
            if part not in cur:
                raise SpecError(f"快照里没有键 {part!r}（路径 {path!r}）")
            cur = cur[part]
            continue
        if isinstance(cur, (list, tuple)):
            try:
                idx = int(part)
            except ValueError as exc:
                raise SpecError(f"路径 {path!r} 的 {part!r} 不是列表下标") from exc
            try:
                cur = cur[idx]
            except IndexError as exc:
                raise SpecError(f"路径 {path!r} 下标越界：{idx}") from exc
            continue
        raise SpecError(f"路径 {path!r} 在 {type(cur).__name__} 上无法继续")
    return cur


def pick(snapshot: Mapping[str, Any], path: str) -> Any:
    """`_walk` 的公开别名（测试与驱动共用）。"""
    return _walk(snapshot, path)


@dataclass(frozen=True)
class Write:
    """一个可写字段对应的操作调用。

    `args` 里的字符串 `"{{value}}"` 会被替换成面板上的新值；`"{{prev}}"` 替换成
    当前快照里的旧值（少数操作需要"从旧值出发"）。其它字符串原样传递——**不做**
    任意表达式求值（可维护性：模板越强，规范越像一门语言，越难审）。
    """

    op: str
    args: Mapping[str, Any] = field(default_factory=dict)
    confirm: bool = False

    def __post_init__(self) -> None:
        _need(bool(self.op), "Write.op 不能为空")
        _need("." in self.op, f"Write.op 必须是规范操作 id（含 '.'）：{self.op!r}")


def resolve_template(template: Any, *, value: Any = None, prev: Any = None,
                     state: Mapping[str, Any] | None = None) -> Any:
    """替换模板占位符（递归处理 dict/list）。

    支持的占位符只有三种，**刻意不做表达式求值**：

    * ``{{value}}`` —— 面板上的新值；
    * ``{{prev}}``  —— 该字段当前的旧值；
    * ``{{<字段key>}}`` —— **同一台仪器**另一个字段的当前值。

    第三种是必需的：电源的 `psu.output` 操作要求 `expect_mode`（防拓扑误判的安全门），
    而面板上"CH1 输出开关"这一个控件并不知道当前模式——它必须从快照里取。
    规范里写 ``"expect_mode": "{{output_mode}}"`` 即可。

    规范越强就越像一门语言、越难审，所以到此为止：不做运算、不做条件、不做函数。
    """
    if isinstance(template, str):
        if template == "{{value}}":
            return value
        if template == "{{prev}}":
            return prev
        if template.startswith("{{") and template.endswith("}}") and len(template) > 4:
            key = template[2:-2].strip()
            if state is None or key not in state:
                raise SpecError(
                    f"模板 {template!r} 引用了当前快照里没有的字段；"
                    f"可用字段：{sorted(state or {})[:12]}"
                )
            return state[key]
        return template
    if isinstance(template, Mapping):
        return {k: resolve_template(v, value=value, prev=prev, state=state)
                for k, v in template.items()}
    if isinstance(template, (list, tuple)):
        return [resolve_template(v, value=value, prev=prev, state=state)
                for v in template]
    return template


def resolve_op_id(op: str, instrument_id: str) -> str:
    """把 `{self}.channel` 换成 `sds.channel`（无占位符原样返回）。"""
    return op.replace(SELF_PLACEHOLDER, instrument_id) if SELF_PLACEHOLDER in op else op


@dataclass(frozen=True)
class Field:
    """面板上的一个字段（= 一个可观察/可操作的状态点）。"""

    key: str
    label: str
    widget: str
    group: str = "general"
    #: 从驱动快照取值的路径；`action` 控件可以为空。
    read: Pick | None = None
    write: Write | None = None
    unit: str = ""
    min: float | None = None
    max: float | None = None
    step: float | None = None
    options: tuple[Mapping[str, Any], ...] = ()
    dangerous: bool = False
    help: str = ""
    #: 上下文注入时的短名（默认用 label）。
    short: str = ""
    # ---- 展示（2026-11-10 重做面板时新增）--------------------------------
    #: **固定小数位**。``None`` 表示自动（按量级）。
    #:
    #: 为什么必须显式：仪器回读的 `24` 与 `24.0000` 是**不同的分辨率信息**。
    #: 自动省略尾零会让 4 位半的表看起来只有 2 位，人一眼看不出"这台现在是
    #: 4 位还是 3 位分辨率"。所以规范里钉死位数，UI 不做"聪明"的裁剪。
    #: （DH1766-2 是 4 位；DH1766-1A 是 3 位——实例规范覆盖即可。）
    decimals: int | None = None
    #: 数值对齐。``right`` = 数字右对齐（仪表盘习惯，位数不同也能比大小）。
    align: str = ""
    #: 行内跨度。``auto`` 让网格自己排。
    span: str = "auto"
    #: 数值格式（见 `FORMATS`）。
    format: str = "auto"
    #: 可见性条件：``{"output_mode": ["SERI", "PARA"]}`` —— 任一键的当前值
    #: 命中列表即显示。多个键是 **AND**。
    #:
    #: 为什么用数据而不是表达式：规范要能被非程序员维护；条件只做"值在集合里"
    #: 这一种，已经够表达"串联/并联/跟踪三态"和"通道开关"。
    when: Mapping[str, tuple[Any, ...]] = field(default_factory=dict)

    def __post_init__(self) -> None:
        _need(bool(self.key), "Field.key 不能为空")
        _need(self.widget in WIDGETS,
              f"字段 {self.key!r} 的 widget {self.widget!r} 不在 {WIDGETS}")
        _need(self.widget != "action" or self.write is not None,
              f"action 字段 {self.key!r} 必须声明 write")
        if self.widget == "select":
            _need(bool(self.options), f"select 字段 {self.key!r} 必须给 options")
        if self.read is None and self.widget != "action":
            _need(False, f"字段 {self.key!r} 缺 read 路径（只有 action 可省）")
        _need(self.span in FIELD_SPANS,
              f"字段 {self.key!r} 的 span {self.span!r} 不在 {FIELD_SPANS}")
        _need(self.format in FORMATS,
              f"字段 {self.key!r} 的 format {self.format!r} 不在 {FORMATS}")
        if self.decimals is not None:
            _need(0 <= self.decimals <= 15,
                  f"字段 {self.key!r} 的 decimals 必须在 0..15（{self.decimals}）")

    def matches(self, values: Mapping[str, Any]) -> bool:
        """可见性判定（空条件恒真）。"""
        for key, allowed in self.when.items():
            if values.get(key) not in allowed:
                return False
        return True

    @property
    def writable(self) -> bool:
        return self.write is not None

    def context_name(self) -> str:
        return self.short or self.label or self.key


@dataclass(frozen=True)
class Row:
    """卡片内的**一行**：语义相同的一组字段横排。

    `label` 是这一行的语义（"设定 / 保护 / 回读"），字段自己的 label 只是
    量名（"电压 / 电流"）。两者分开是面板可读性的关键：仪表盘上人先看"哪一组
    量"，再看具体哪一个——平铺成一个字段一个标签时，横向比较反而被标签切碎。

    行内字段顺序 = `fields` 顺序（**不做**按 group 排序，行是显式的）。
    """

    fields: tuple[str, ...] = ()
    label: str = ""
    emphasis: str = "normal"

    def __post_init__(self) -> None:
        _need(bool(self.fields), "Row.fields 不能为空")
        _need(self.emphasis in ROW_EMPHASIS,
              f"Row.emphasis {self.emphasis!r} 不在 {ROW_EMPHASIS}")


@dataclass(frozen=True)
class Group:
    """一块面板区域。默认是**卡片**（一个通道 / 一个子系统一张）。

    `rows` 为空时退化成"该组字段按声明顺序各占一行"——老规范不改也能跑，
    但新规范应当写 `rows`（否则又变回平铺，正是这次要修的问题）。
    """

    id: str
    label: str
    order: int = 0
    description: str = ""
    # ---- 布局（2026-11-10 重做面板时新增）--------------------------------
    kind: str = "card"
    #: 卡片标题（默认 = label；banner 用它当标题）。
    title: str = ""
    #: 标题右侧的一行说明（量程/接线柱/型号）。
    subtitle: str = ""
    #: 卡片头部的**开关**字段 key（输出开关长在标题栏上，不占一行）。
    switch: str = ""
    #: 语义色（``ch1`` / ``ch2`` / ``ch3`` / ``warn`` / ``ok``），CSS 里映射成色条。
    accent: str = ""
    rows: tuple[Row, ...] = ()
    #: 整块区域的显示条件（语义同 `Field.when`）。
    when: Mapping[str, tuple[Any, ...]] = field(default_factory=dict)

    def __post_init__(self) -> None:
        _need(bool(self.id), "Group.id 不能为空")
        _need(self.kind in GROUP_KINDS,
              f"Group {self.id!r} 的 kind {self.kind!r} 不在 {GROUP_KINDS}")

    def matches(self, values: Mapping[str, Any]) -> bool:
        for key, allowed in self.when.items():
            if values.get(key) not in allowed:
                return False
        return True


@dataclass(frozen=True)
class Action:
    """面板上的按钮（截图、自动定标、上下电循环…）。"""

    id: str
    label: str
    op: str
    args: Mapping[str, Any] = field(default_factory=dict)
    confirm: bool = False
    dangerous: bool = False
    help: str = ""

    def __post_init__(self) -> None:
        _need(bool(self.id), "Action.id 不能为空")
        _need("." in self.op, f"Action.op 必须是规范操作 id：{self.op!r}")


@dataclass(frozen=True)
class PollPolicy:
    """轮询策略（**默认全关**——用户明确要求：有的仪器会被长轮询打入异常状态）。

    轮询的作用不是给 agent 看（agent 应当主动 read），而是**人在面板上操作后，
    让 agent 那边看到"人改了东西"**。所以它是可选的便利功能，不是必需品。
    """

    enabled: bool = False
    interval_ms: int = 1000
    #: 轮询**重要程度**（0~100，越大越重要）。用户原话："不同设备可能有不同的
    #: 重要程度"。它只影响**准入与排序**，不改变设备行为：
    #:   * 并发轮询数超过上限时，低优先级的先让位（`poll.evicted` 事件）；
    #:   * 同一轮里多个仪器同时到期，高优先级先刷新（低优先级只会延后，不会饿死）；
    #: 默认 50 = 平手，平手时按仪器 id 稳定排序，不靠字典序"碰运气"。
    priority: int = 50
    #: 轮询哪些字段（空 = 该仪器全部可读字段）。字段少 = 设备压力小。
    fields: tuple[str, ...] = ()
    #: 连续失败多少次后**自动关闭**该仪器的轮询（526 类设备长轮询易异常）。
    max_consecutive_errors: int = 3
    #: 无 UI 订阅者后多久自动停（0 = 一直跑）。避免人走灯不关。
    idle_stop_ms: int = 0

    def __post_init__(self) -> None:
        _need(self.interval_ms >= 50, "poll.interval_ms 不得小于 50ms（会把串口打坏）")
        _need(self.max_consecutive_errors >= 1, "poll.max_consecutive_errors 至少 1")
        _need(0 <= self.priority <= 100,
              f"poll.priority 必须在 0~100：{self.priority!r}")

    def merged(self, other: "PollPolicy | None") -> "PollPolicy":
        if other is None:
            return self
        return PollPolicy(
            enabled=other.enabled,
            interval_ms=other.interval_ms or self.interval_ms,
            priority=other.priority if other.priority != 50 else self.priority,
            fields=other.fields or self.fields,
            max_consecutive_errors=other.max_consecutive_errors
            or self.max_consecutive_errors,
            idle_stop_ms=other.idle_stop_ms or self.idle_stop_ms,
        )


@dataclass(frozen=True)
class ContextPolicy:
    """调用前/后自动读取的策略——把 AGENTS.md 的**文档约定**变成**代码强制点**。

    `before` / `after` 是字段 key 列表：非空即表示"调这一类操作前先读这些字段"，
    读到的值随工具返回体回传给 agent（`state_before` / `state_after`），同时写入
    中控状态与 UI。空的元组 = 不读（只读类操作调前后都没意义）。
    """

    #: 哪些风险等级的操作需要"调用前先读"。默认：会改变设备状态的三档。
    before: tuple[str, ...] = ()
    after: tuple[str, ...] = ()
    #: 人在面板上的改动是否注入 agent 上下文（用户明确要求：避免人调完还要单独告知）。
    inject_human_changes: bool = True
    #: 一次注入最多列多少条（防上下文膨胀）。
    max_changes: int = 12

    def __post_init__(self) -> None:
        _need(self.max_changes >= 0, "context.max_changes 不能为负")

    def merged(self, other: "ContextPolicy | None") -> "ContextPolicy":
        if other is None:
            return self
        return ContextPolicy(
            before=other.before or self.before,
            after=other.after or self.after,
            inject_human_changes=other.inject_human_changes,
            max_changes=other.max_changes or self.max_changes,
        )


@dataclass(frozen=True)
class CouplingRule:
    """某些工作模式下，几个逻辑通道实际上是一路资源。

    例：DH1766 的 TRAC/SERI/PARA 下 CH1/CH2 电气耦合。租约必须按这个规则扩展，
    否则"一个 agent 改 CH1、另一个改 CH2"看似不冲突，实际是在抢同一组接线柱。
    """

    when: Mapping[str, tuple[Any, ...]]
    channels: tuple[tuple[str, ...], ...]
    note: str = ""

    def matches(self, values: Mapping[str, Any]) -> bool:
        for key, allowed in self.when.items():
            # 拓扑未知时按**已耦合**处理：租约不是仪器安全门，但协调层也不能在
            # 不知道 SERI/PARA 的情况下假装两路独立。调用方应先 read 取得真实模式。
            if key not in values or values.get(key) is None:
                return True
            if values.get(key) not in allowed:
                return False
        return True


@dataclass(frozen=True)
class SharingPolicy:
    """仪器在多个 agent 之间的**任务期占用**语义（与单次 I/O 锁是两回事）。

    * ``instrument``：任何写操作都占整机（万用表等）；
    * ``channels``：带 ``ch`` 参数的写操作默认只占该通道；
    * ``coupled_channels``：同上分通道，但会额外提示"时基/触发/采集是整机共享"
      （示波器）。``global_ops`` 里列出的操作永远占整机。
    """

    strategy: str = "instrument"
    channel_arg: str = "ch"
    global_ops: tuple[str, ...] = ()
    couplings: tuple[CouplingRule, ...] = ()
    note: str = ""
    #: 可选的**状态相关通道依赖**。示波器触发源为 C1 时，改 CH1 的垂直
    #: 档位/偏置也会改触发条件，此时必须升级成整机资源，而不是只拿 CH1。
    dependency_field: str = ""
    dependency_values: Mapping[str, tuple[Any, ...]] = field(default_factory=dict)
    dependency_resource: str = "instrument"

    def __post_init__(self) -> None:
        _need(self.strategy in ("instrument", "channels", "coupled_channels"),
              f"sharing.strategy 非法：{self.strategy!r}")
        _need(bool(self.channel_arg), "sharing.channel_arg 不能为空")
        if self.dependency_field:
            _need(self.dependency_resource == "instrument",
                  "当前共享模型的通道依赖只支持升级为 instrument")
            _need(bool(self.dependency_values),
                  "sharing.dependency_field 必须配 dependency_values")

    def resources_for(self, op_local: str, args: Mapping[str, Any], *,
                      risk: str, values: Mapping[str, Any] | None = None
                      ) -> tuple[str, ...]:
        """计算一次调用需要的资源；只读操作只进入工作集，不申请互斥租约。"""
        if risk == "read_only":
            return ()
        if (self.strategy == "instrument" or op_local in self.global_ops
                or self.channel_arg not in args):
            return ("instrument",)
        channel = args.get(self.channel_arg)
        if isinstance(channel, bool) or not isinstance(channel, int) or channel < 1:
            raise SpecError(
                f"操作 {op_local!r} 的 {self.channel_arg} 必须是正整数，得到 {channel!r}")
        name = f"ch{channel}"
        resources = [f"channel:{name}"]
        for rule in self.couplings:
            if not rule.matches(values or {}):
                continue
            for group in rule.channels:
                if name in group:
                    resources.extend(f"channel:{item}" for item in group
                                     if item != name)
        if self.dependency_field:
            current = (values or {}).get(self.dependency_field)
            allowed = self.dependency_values.get(name, ())
            # 触发源读不到时 fail closed：升级为整机，而不是猜"这路没被触发用"。
            if current is None or any(
                    current == item or str(current).upper() == str(item).upper()
                    for item in allowed):
                return (self.dependency_resource,)
        return tuple(dict.fromkeys(resources))

    def legacy_resource(self, tool_name: str, args: Mapping[str, Any], *,
                        risk: str) -> str | None:
        """既有 MCP 工具的资源映射（工具名与中控 op 名并不总是一致）。

        既有工具保持**保守**：识别不了的一律整机。能明确识别为通道操作时才按通道，
        这样增加协调层不会把原来的全局操作错误降级成通道操作。
        """
        if risk == "read_only":
            return None
        local = tool_name.rsplit(".", 1)[-1]
        if self.strategy == "instrument" or self.channel_arg not in args:
            return "instrument"
        if local in self.global_ops:
            return "instrument"
        # legacy 名称例如 sds_trigger_mode / psu_set_output_all；全局操作名作为
        # 词元命中时按整机，避免 trigger/timebase/autoset 漏成通道租约。
        tokens = set(local.split("_"))
        for name in self.global_ops:
            if name and (name in local or (len(name.split("_")) == 1 and name in tokens)):
                return "instrument"
        return f"channel:ch{args[self.channel_arg]}"


@dataclass(frozen=True)
class ClassSpec:
    """设备**类**规范：同品类仪器共享的面板/策略。"""

    id: str
    label: str
    description: str
    groups: tuple[Group, ...]
    fields: tuple[Field, ...]
    actions: tuple[Action, ...] = ()
    poll: PollPolicy = field(default_factory=PollPolicy)
    context: ContextPolicy = field(default_factory=ContextPolicy)
    sharing: SharingPolicy = field(default_factory=SharingPolicy)
    #: 该类仪器**必须**提供的操作 id（驱动必须全部实现，否则加载期报错）。
    #: 这是"类"与"驱动"之间的契约，缺一个就不许上线。
    required_ops: tuple[str, ...] = (
        "read.state",
        "read.health",
    )

    def __post_init__(self) -> None:
        _need(bool(self.id), "ClassSpec.id 不能为空")
        keys = [f.key for f in self.fields]
        _need(len(keys) == len(set(keys)), f"类 {self.id!r} 的字段 key 有重复")
        group_ids = {g.id for g in self.groups}
        _need(len(group_ids) == len(self.groups), f"类 {self.id!r} 的 group id 有重复")
        _need(bool(group_ids), f"类 {self.id!r} 至少要有一个 group")
        for f in self.fields:
            _need(f.group in group_ids,
                  f"字段 {f.key!r} 的 group {f.group!r} 未在 groups 里声明")
        # 布局引用的静态校验：行/开关/条件引用了不存在的字段，面板上就是"少了一块"，
        # 而 UI 是数据驱动的、不会报错——只能在加载期炸。
        by_key = {f.key: f for f in self.fields}
        for group in self.groups:
            if group.switch:
                target = by_key.get(group.switch)
                _need(target is not None,
                      f"group {group.id!r} 的 switch 引用了不存在的字段 {group.switch!r}")
                _need(target.widget == "switch",
                      f"group {group.id!r} 的 switch 必须是 switch 控件"
                      f"（{group.switch!r} 是 {target.widget!r}）")
                _need(target.group == group.id,
                      f"group {group.id!r} 的 switch {group.switch!r} 属于别的 group"
                      f"（{target.group!r}）——标题栏开关不能跨卡片")
            for row in group.rows:
                for key in row.fields:
                    _need(key in by_key,
                          f"group {group.id!r} 的 rows 引用了不存在的字段 {key!r}")
                    _need(by_key[key].group == group.id,
                          f"group {group.id!r} 的 rows 里的 {key!r} 属于 group "
                          f"{by_key[key].group!r}（行不能跨卡片）")
                _need(len(set(row.fields)) == len(row.fields),
                      f"group {group.id!r} 的 rows 里有重复字段")
            for key in group.when:
                _need(key in by_key,
                      f"group {group.id!r} 的 when 引用了不存在的字段 {key!r}")
        if self.sharing.dependency_field:
            _need(self.sharing.dependency_field in by_key,
                  "sharing.dependency_field 引用了不存在的字段 "
                  f"{self.sharing.dependency_field!r}")
        for rule in self.sharing.couplings:
            for key in rule.when:
                _need(key in by_key,
                      f"sharing.couplings 的 when 引用了不存在的字段 {key!r}")
            _need(bool(rule.channels), "sharing.couplings 至少要有一组通道")
            for channels in rule.channels:
                _need(len(channels) >= 2,
                      f"sharing.couplings 的通道组至少要有两路：{channels}")
        # 每块字段必须**恰好**出现在 rows 里 0 或 1 次；写了 rows 就必须覆盖全（否则
        # 那些字段在 UI 上根本不出现，而且没有任何报错）。
        for group in self.groups:
            if not group.rows:
                continue
            in_rows = [key for row in group.rows for key in row.fields]
            _need(len(in_rows) == len(set(in_rows)),
                  f"group {group.id!r} 的字段在 rows 里出现了多次：{in_rows}")
            # 标题栏开关（`switch`）画在卡头上，不占行——所以它是**唯一**允许
            # 不出现在 rows 里的字段。
            missing = [f.key for f in self.fields
                       if f.group == group.id and f.key not in in_rows
                       and f.key != group.switch]
            _need(not missing,
                  f"group {group.id!r} 声明了 rows，但字段没被任何行覆盖：{missing}"
                  "（写了 rows 就要覆盖该组全部字段；只有 title 栏开关可以例外）")

    def field_map(self) -> dict[str, Field]:
        return {f.key: f for f in self.fields}

    def readable_keys(self) -> tuple[str, ...]:
        return tuple(f.key for f in self.fields if f.read is not None)


@dataclass(frozen=True)
class InstrumentSpec:
    """仪器**实例**规范：这台机器上的这一台。"""

    id: str
    label: str
    klass: str
    driver: str
    #: 竖 tab / 标签上的**短名**（`label` 太长，128px 的竖 tab 里会被截成
    #: "Siglent SD..."，反而认不出来）。留空则退化为 `label`。
    short: str = ""
    resolver_kind: str | None = None
    resource: str | None = None
    enabled: bool = True
    order: int = 100
    #: 实例级覆盖（None = 继承类）。
    poll: PollPolicy | None = None
    context: ContextPolicy | None = None
    #: 通道显示名覆盖：{"ch1": "DUT VDD"}。
    labels: Mapping[str, str] = field(default_factory=dict)
    #: 隐藏继承来的字段（面板太杂时用）。
    hide: tuple[str, ...] = ()
    #: 实例特有字段（追加到类字段之后）。
    extra_fields: tuple[Field, ...] = ()
    #: 实例级**展示**覆盖，例如 DH1766-1A 的三位小数。禁止在这里改 read/write。
    field_overrides: Mapping[str, Mapping[str, Any]] = field(default_factory=dict)
    #: 备注（会显示在 UI 的仪器标题下）。
    note: str = ""

    def __post_init__(self) -> None:
        _need(bool(self.id), "InstrumentSpec.id 不能为空")
        _need(bool(self.klass), f"仪器 {self.id!r} 缺 klass")
        _need(bool(self.driver), f"仪器 {self.id!r} 缺 driver")

    def label_for(self, key: str, fallback: str) -> str:
        return self.labels.get(key, fallback)


def iter_field_keys(fields: Iterable[Field]) -> tuple[str, ...]:
    return tuple(f.key for f in fields)
