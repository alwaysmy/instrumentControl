"""驱动公共骨架——**连接/身份校验/自愈重解析**都只在这里写一次。

## 为什么有这一层

八种设备库的连接方式各不相同（`SDS(res); s.connect()`、`DH1766(VisaClient(res))`、
`DG832(resource=res)`、3458A 还要走子进程 worker），但**纪律是同一套**：

1. 地址走 `common.resolver`（**禁止**写死 IP / 自己拼协议头）；
2. 连上后**核对 `*IDN?`**——地址可能已被 DHCP 分给别的设备，继续发 SCPI 就是
   "对未知设备操作"（仓库安全红线）；
3. 成功后**回写地址缓存**（下次直连）；
4. 失败时**自愈**：重新解析（探测 + 发现）并在**地址真的变了**时重试一次。

第 4 条是 2026-11-09 架构评审补的缺口——旧版只有 1~3，地址过期后每次调用都在
connect 阶段失败，不会自动重新发现（详见 `common/resolver.py` 的
`resolve_checked` 说明）。

## 自愈为什么放在"连接失败"而不是"每次先探测"

探测本身要连一次设备。放在成功路径上就是**每次操作多一次往返**（串口上 100ms+，
轮询时尤其明显）。放在失败路径上：正常情形零额外开销，异常情形才多花一次探测
——这正是"快路径不变、慢路径自愈"。

显式传 `resource` 时**不**自愈（调用方明确指定，换设备是越权）。可用
`INSTRUMENT_RESOLVE_SELF_HEAL=0` 整体关闭。
"""
from __future__ import annotations

import contextlib
import os
import time
from typing import Any, Callable, Iterator

from ..core.driver import BaseDriver
from ..core.errors import DriverError, NotReachable

__all__ = [
    "DeviceDriver",
    "self_heal_enabled",
    "describe_connection",
]

#: 自愈开关（默认开）。
SELF_HEAL_ENV = "INSTRUMENT_RESOLVE_SELF_HEAL"


def self_heal_enabled() -> bool:
    return os.environ.get(SELF_HEAL_ENV, "").strip().lower() not in (
        "0", "false", "no", "off")


class DeviceDriver(BaseDriver):
    """一台真实仪器的驱动基类。

    子类必须声明 `kind`（`common.resolver.DEVICE_KINDS` 的键），并实现
    `_connect(resource)` / `_close(device)` / `read_state()`。

    可选：`_post_connect(device)` 做连接后的会话恢复（如 3458A 的
    `prepare_for_read`），`_timeout_ms` 覆盖默认超时。
    """

    #: 解析层设备类（sds/sdg/dmm/dho/mho/dg/psu/ks3458a）。
    kind: str = ""
    #: 单次连接超时（毫秒）。串口/GPIB 可以调大。
    _timeout_ms: int = 5000
    #: 是否把地址回填给总线（供返回体 `resource` 字段）。
    resource_used: str | None = None

    # ------------------------------------------------------------ 子类实现
    def _connect(self, resource: str) -> Any:
        raise NotImplementedError

    def _close(self, device: Any) -> None:
        close = getattr(device, "close", None)
        if callable(close):
            try:
                close()
            except Exception:                 # noqa: BLE001 关连接失败不影响结果
                pass

    def _post_connect(self, device: Any) -> None:
        """连接后的会话恢复（默认什么都不做）。"""

    # ------------------------------------------------------------ 会话
    @contextlib.contextmanager
    def session(self) -> Iterator[Any]:
        """连上→校验身份→交出设备→关闭（异常一律归一到 `DriverError`）。"""
        from common.resolver import DEVICE_KINDS, remember, resolve, resolve_checked

        if self.kind not in DEVICE_KINDS:
            raise DriverError(
                f"驱动 {type(self).__name__} 声明了未知设备类 {self.kind!r}",
                hint=f"可用：{sorted(DEVICE_KINDS)}",
            )
        token, label, _env = DEVICE_KINDS[self.kind]
        explicit = (self.ctx.resource or "").strip() or None
        try:
            resource = explicit or resolve(self.kind)
        except Exception as exc:                      # noqa: BLE001
            raise NotReachable(
                f"未确定{label}的地址：{exc}",
                hint="先跑 instr_discover 重新发现，或用 config_cli.py 写本机配置。",
                details={"kind": self.kind},
            ) from exc

        device, used = self._open_verified(resource, token, label)


        self.resource_used = used
        try:
            self._post_connect(device)
            yield device
        finally:
            self._close(device)
        remember(self.kind, used)

    def _open_verified(self, resource: str, token: str, label: str) -> tuple[Any, str]:
        """连一次并核身份；失败时（仅非显式地址）自愈重解析后**只重试一次**。"""
        try:
            return self._open_once(resource, token, label), resource
        except _IdentityError:
            raise
        except Exception as first:                    # noqa: BLE001
            if not self.ctx.resource and self_heal_enabled():
                healed = self._heal(resource, token, label, first)
                if healed is not None:
                    return healed
            raise

    def _heal(self, resource: str, token: str, label: str,
              first: BaseException) -> tuple[Any, str] | None:
        """重新解析地址；**只有地址真的变了**才值得重试（否则重试是白等）。"""
        from common.resolver import resolve_checked

        try:
            resolved = resolve_checked(self.kind)
        except Exception:                             # noqa: BLE001 自愈失败保持原错
            return None
        if resolved.resource == resource:
            return None
        try:
            device = self._open_once(resolved.resource, token, label)
        except Exception as exc:                      # noqa: BLE001
            raise NotReachable(
                f"{label}连接失败：原地址 {resource} 不可用（{type(first).__name__}），"
                f"重新发现到 {resolved.resource} 仍失败（{type(exc).__name__}: {exc}）",
                hint="确认设备上电/线缆/网段；USB 卡死可试 usb_reset。",
                details={"kind": self.kind, "stale": resource,
                         "candidate": resolved.resource},
            ) from exc
        return device, resolved.resource

    def _open_once(self, resource: str, token: str, label: str) -> Any:
        started = time.monotonic()
        try:
            device = self._connect(resource)
        except Exception as exc:                      # noqa: BLE001
            raise DriverError(
                f"{label}连接失败（{resource}）：{type(exc).__name__}: {exc}",
                hint="确认设备上电且地址未变；地址会随 DHCP 变化，先跑 instr_discover。",
                details={"kind": self.kind, "resource": resource,
                         "elapsed_ms": round((time.monotonic() - started) * 1000, 1)},
            ) from exc
        idn = _safe_idn(device)
        if idn is not None and token.upper() not in str(idn).upper():
            self._close(device)
            raise _IdentityError(
                f"地址校验失败：{resource} 上的设备 *IDN? = {idn!r}，"
                f"与目标（{label}，期望含 {token!r}）不符——地址可能已被 DHCP "
                f"分配给其它设备。请先跑 instr_discover 重新发现。",
                hint="不要继续下发 SCPI：那是在操作一台未知设备。",
                details={"kind": self.kind, "resource": resource, "idn": str(idn)},
            )
        return device

    # ------------------------------------------------------------ 便捷
    def _query_timeout_s(self) -> float:
        return max(0.5, self._timeout_ms / 1000.0)


class _IdentityError(NotReachable):
    """身份校验失败：**不做自愈**（换设备是越权，必须由人决定）。"""


def _safe_idn(device: Any) -> Any:
    getter = getattr(device, "idn", None)
    if not callable(getter):
        return None
    try:
        return getter()
    except Exception:                                 # noqa: BLE001
        return None


def describe_connection(driver: BaseDriver) -> dict[str, Any]:
    """给 UI/排障用的连接信息。"""
    return {
        "instrument": driver.instrument_id,
        "kind": getattr(driver, "kind", ""),
        "resource": getattr(driver, "resource_used", None),
        "implemented_ops": list(driver.implemented_ops()),
    }


def _unused(_: Callable[..., Any]) -> None:  # pragma: no cover - 保留类型引用
    return None
