# 仪器中控（Instrument Console）

一台机器上一个常驻进程，给**人类**一个仪器控制面板，给**所有 agent** 一个共享上下文。
人类在面板上的操作与 agent 的调用落在**同一份状态**上——不存在"两头维护"。

| 项目 | 值 |
|---|---|
| 默认地址 | <http://127.0.0.1:8766/ui/> |
| 端口 | `8766`（`8765` 已被 MCP streamable-http 占用） |
| 运维状态 | `instrument_console/run/console.pid`、`console.addr`（由 `run_console.ps1` 写） |
| 服务状态 | `%LOCALAPPDATA%\instrumentControl\console\service.json`（pid / host / port / url，由服务自身写） |
| 日志 | `instrument_console/run/logs/console.log`（上一次运行保留为 `console.prev.log`） |

---

## 1. 启动（双击即用）

双击仓库根目录的 **`start-console.bat`**。

它做两件事：服务没起来就起，已经起来就跳过；然后打开浏览器面板。
**窗口 1 秒后自动关闭**——不需要按键。只有失败时窗口才停下让你看错误。

重复双击是安全的：服务是单例，第二次不会起第二个进程。

```
start-console.bat      # 启动（幂等）+ 打开面板
stop-console.bat       # 停止（幂等）
```

两个脚本都可以从**任意工作目录**调用（内部按脚本自身位置定位仓库），退出码 `0` = 成功，
非 `0` = 失败，可以直接写进别的脚本。

> `start-console.bat` / `stop-console.bat` 内**只有 ASCII**。这是 `cmd.exe` 的解析
> 编码决定的——`.bat` 里写中文会变乱码，中文提示放在本文件和 `.ps1` 里。

## 2. 桌面 / 开始菜单快捷方式

```powershell
# 桌面（默认）
pwsh -File instrument_console\run_console.ps1 shortcut

# 开始菜单
pwsh -File instrument_console\run_console.ps1 shortcut -StartMenu

# 两处都建
pwsh -File instrument_console\run_console.ps1 shortcut -Desktop -StartMenu

# 删除（不传位置开关时两处一起清）
pwsh -File instrument_console\run_console.ps1 shortcut -Remove
```

快捷方式名为 `仪器中控.lnk`，双击等价于运行 `start-console.bat`。

`-Remove` **只删目标指向本仓 `start-console.bat` 的那一个**：若同名 `.lnk` 指向别处，
脚本会打印绝对路径后拒绝删除（退出码仍为 `0`，属"无事可做"）。删除前总是先打印将要
删除的绝对路径。

## 3. 命令行运维

```powershell
pwsh -File instrument_console\run_console.ps1 start      # 启动（幂等）
pwsh -File instrument_console\run_console.ps1 stop       # 停止（只停自己记录的 pid）
pwsh -File instrument_console\run_console.ps1 restart    # 重启
pwsh -File instrument_console\run_console.ps1 status     # 运行中 → 退出码 0；未运行 → 3
pwsh -File instrument_console\run_console.ps1 open       # 没起来就先起，然后开浏览器
pwsh -File instrument_console\run_console.ps1 tray       # 挂系统托盘（右键：开面板/状态/重启/停止）
```

| 子命令 | 说明 |
|---|---|
| `start` | 已在跑就只报告地址与 pid，不重复启动 |
| `stop` | 只终止 `run/console.pid` 记录的进程，**不按进程名批量杀** |
| `status` | 走 `GET /api/health` 真实探活（不是判断 pid 是否存在）；未运行时退出码 `3` |
| `open` | 地址按 `INSTRUMENT_CONSOLE_PORT` / `INSTRUMENT_CONSOLE_HOST` 解析 |
| `tray` | 托盘图标在 = 服务在；退出托盘不会停服务 |

## 4. 开机自启

```powershell
pwsh -File instrument_console\run_console.ps1 install-task     # 注册
pwsh -File instrument_console\run_console.ps1 uninstall-task   # 卸载
```

- 计划任务名 **`instrumentControl-Console`**，触发条件 = **当前用户登录**，无执行时长上限
  （`ExecutionTimeLimit = 0`）、允许用电池时启动。
- 任务动作 = 真实 `python.exe` + `instrument_console\serve_entry.py`，工作目录 = 仓库根。
- 解释器**排除 Microsoft Store 的 App Execution Alias**（`\Microsoft\WindowsApps\`）：
  那是转发器，会让记录的 pid 与实际服务进程不一致，`stop` 只杀转发器、真服务变孤儿继续
  占端口。`install-task` 与 `start` 走同一个 `Resolve-Python`，两侧行为一致。
- `install-task` 同时把 `INSTRUMENT_CONSOLE_HOST` / `PORT` / `FAKE` 写入**用户级**环境变量
  （登录触发的任务不继承当前会话的进程环境）。

核对注册结果：

```powershell
Get-ScheduledTask -TaskName 'instrumentControl-Console' | Select-Object TaskName, State
(Get-ScheduledTask -TaskName 'instrumentControl-Console').Actions[0] |
    Select-Object Execute, Arguments, WorkingDirectory
```

## 5. 端口与地址

```powershell
$env:INSTRUMENT_CONSOLE_PORT = '8766'         # 或 -Port <n>
$env:INSTRUMENT_CONSOLE_HOST = '127.0.0.1'    # 或 -HostName
```

**端口被占用时不会静默换端口**——直接报错退出。改端口后记得同步 DSH 插件的
`INSTRUMENT_CONSOLE_URL`。

把监听地址改成 `0.0.0.0` 之前先读 `instrument_console/server/http_api.py` 的安全模型：
这个服务能开关真实电源输出，写操作只接受 `application/json` 并校验 `Origin`。

## 6. 脚本化调用

```powershell
# 以下命令在仓库根目录执行
python -m instrument_console.client health
python -m instrument_console.client describe
python -m instrument_console.client state psu
python -m instrument_console.client op psu psu.status
python -m instrument_console.client op psu psu.output --args '{"ch": 1, "on": false, "expect_mode": "NORM", "confirm": true}'
python -m instrument_console.client context          # 注入 agent 的上下文文本
```

`op` 的第二个参数是**完整的操作 id**（如 `psu.status`、`sds.auto_scale`），不是局部名；
传错时返回 `unknown_operation` 并附可用操作清单。

退出码：`0` 成功、`1` 业务失败（`ok=false`）、`3` 中控不可达。
地址按 `INSTRUMENT_CONSOLE_URL` → `service.json` 的 `url` → 默认 `http://127.0.0.1:8766` 解析。

写操作的风险等级与 `confirm` 要求见 `GET /api/instruments/<id>` 返回的 `operations[].risk`
——开关输出、上下电循环属 `output` 级，必须带 `confirm: true` 并声明 `expect_mode`
（当前拓扑从 `state` 取），否则直接拒绝。

Python 里用 `ConsoleClient`：

```python
from instrument_console.client import ConsoleClient

with ConsoleClient() as console:
    print(console.state("psu"))
    result = console.write_field("psu", "ch1.voltage_v", 5.0)
    if not result["ok"]:
        print("失败：", result["error_type"], result["hint"])
```

## 7. HTTP 接口

```
GET  /api/health                         探活（pid / 模式 / 仪器数）
GET  /api/describe                       全量规范 + 状态
GET  /api/instruments                    仪器清单
GET  /api/instruments/<id>               单台规范
GET  /api/instruments/<id>/state         单台状态
POST /api/instruments/<id>/refresh       重新读取
POST /api/instruments/<id>/field         写字段（source=human）
POST /api/instruments/<id>/action        面板动作
POST /api/instruments/<id>/op            设备操作
GET  /api/events                         最近事件
GET  /api/events/stream                  SSE 推送
POST /api/acknowledge                    确认人类改动已同步
GET  /api/context                        上下文字符串
POST /api/poll                           轮询（默认关）
```

未匹配的 `/api/*` 会返回 `unknown_operation` 并附完整路由表。

## 8. 常见问题

**`start` 报"端口已被占用"** — 有别的进程占着 8766。先 `status` 看是不是中控自己；
是别人的服务就换端口（`-Port`），不要杀不认识的进程。

**`status` 退出码 3 但 pid 文件还在** — 说明服务没在监听（崩溃或被杀），
`start` 会清掉陈旧状态文件后重新拉起。

**面板能开但仪器全红** — 服务活着，问题在设备侧。用
`python -m instrument_console.client state <id>` 看具体错误，再按 `AGENTS.md` 排查
VISA/地址（地址走解析层，不要写死）。

**托盘图标点了没反应** — 托盘进程与服务的生命周期独立：关掉托盘不会停服务，
重新 `tray` 即可。
