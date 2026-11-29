# 2026-11-17 真机只读回归 + 主题对比度

> 过程记录（决策依据与失败模式），不是交付物文案。设计权威仍是
> `20261109-instrument-console.md`。

## 一、真机只读回归为什么必须有

离线套件全部基于 `fake` 驱动，它**不 import 设备库**、也不会因为设备断电而失败。
第一次真机跑（`verify_console_live_devices.py`）立刻抓到两个离线套件结构上测不出的
缺陷：

| 缺陷 | 现象 | 根因 |
|---|---|---|
| D11 | `emoe` 面板永远 `device_error`，其他 8 台各有各的原因 | `EmoeDriver.kind="emoe"` 不在 `common/resolver.DEVICE_KINDS` 里 → `DeviceDriver.session()` 直接抛 |
| D12 | SDS 面板每块多出一个"D1M (设备回读)"选项 | 手册写 `:CHANnel<n>:COUPling?` 返回 `{AC\|DC\|GND}`，真机（SDS824X HD fw 4.8.12.1.1.6.5）返回**面板显示串** `D1M`（阻抗拼进耦合串） |

两条都不是"设备没开"，而是**代码把设备的实际回答当成规范里的枚举值**。判据也因此
定下来：`DEAD`/`OFFLINE` 只能由 `VI_ERROR_RSRC_NFOUND`/`VI_ERROR_TMO`/
`ConnectionError_` 这类**连接层**标记决定，`device_error` 一律算 FAIL——放宽它等于让
真缺陷冒充"仪器没开"。

D12 的修法按仓库既有纪律（AGENTS.md §八「响应头归一化在驱动里做」）：写侧仍发
`AC/DC/GND`（手册参数域），**读侧**`normalize_coupling()` 把 `D*`→DC、`A*`→AC、
`G*`→GND，认不出的原样返回。离线钉住 11 个用例（含 `WEIRD` 必须原样）。

## 二、真机可用性快照（2026-11-17）

| 仪器 | 地址 | 现象 | 判定 |
|---|---|---|---|
| `sds` | `192.168.1.223` | 23/23 字段，75 ms | 在线 |
| `psu` | `192.168.1.51` | `ping` 不通 | 断电/拔线 |
| `mho` | `192.168.1.55` | `ping` 不通 | 断电/拔线 |
| `dg` | USB | `VI_ERROR_RSRC_NFOUND` | 未接 |
| `dho`/`sdg`/`dmm`/`ks3458a`/`emoe` | — | 从未配置地址 | 需要 `config_cli set` 或重新发现 |

结论：`PASS 1 · OFFLINE 8 · FAIL 0`。**"OFFLINE 8" 不是通过**，只是没有代码侧证据说明
它们坏了；仪器上电后要重跑同一个脚本才算回归完成。

## 三、亮色主题：先量化再改色

主观描述"卡片边界靠 1px 边框撑、次级文字发灰"无法验收，所以先建
`verify_console_contrast.py`，把两条抱怨变成：

* 文字对底色 ≥4.5:1（WCAG AA）；
* 浮起面与底色的 **CIE L\* 差** ≥4（对比度比值判不了"白 vs 近白"，1.06 也算"算得出"）；
* 下沉面必须**比底色暗**且**落在浮起面之下**（方向错了，输入框会看成凸起块）。

改前基线 6 项 FAIL：浅色 `--fg-dim` 3.04:1、浅色浮起面 ΔL* 仅 2.5、深色 `--fg-dim`
4.12:1，以及两条阈值用错对象（`--accent-strong` 只做按钮背景）的假失败。

改后：

| token | 深色 | 浅色 |
|---|---|---|
| `--bg-raised` | `#161b22`（ΔL* 4.6） | `#f6f8fa` → `#eef1f5`（ΔL* 2.5 → **5.0**） |
| `--bg-sunken` | `#010409` | `#eaeef2` → `#e6ebf1` |
| `--fg-dim` | `#6e7681` → `#7d8590`（4.12 → **5.07:1**） | `#8c959f` → `#6b7480`（3.04 → **4.74:1**） |
| `--fg-muted` | `#8b949e` 不变 | `#656d76` → `#5a636d`（5.25 → 6.10:1） |

另外在浅色媒体块内给 `.pane/.rail/.card` 加了 `box-shadow`：浅色下 `--bg` 是纯白，
浮起面的对比度比值天生只能到 1.06，层次必须由投影承担——这条是**主题专属**的，
不放进 `:root`。

## 四、当前状态

* 离线批次 39 → 41 个套件全 exit 0（新增 `console_poll_priority`、`console_contrast`、
  `sds_coupling_normalize`）；
* 需求逐条验收 R1–R13 仍全 PASS；
* 剩两条硬外部条件：8 台仪器上电/配地址、DSH 逐 Agent 身份需在 Host 环境设
  `INSTRUMENT_CONSOLE_DSH_AGENT_MCP=1` 并重启 DSH（会中断会话，由傅师傅决定）。
