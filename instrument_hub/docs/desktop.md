# 桌面形态（托盘）构建与日志

> 本文是给 `build.ps1` / `cmd/instrument-hub` 的说明，**待合并进 README 的“运行”一节**。
> 涉及的文件：`build.ps1`、`cmd/instrument-hub/main.go`、`internal/logging/`。

## 为什么有两个 exe

宿主默认是**控制台子系统**的可执行文件。双击它，Windows 会为它分配一个控制台 →
桌面上多一个黑窗口（以及一个 `conhost.exe`）。托盘形态不需要那个窗口，但
`-H windowsgui` 构建**没有** stdout/stderr，`fmt.Print` 与标准库 `log` 的写入会
静默丢失——出问题时一行痕迹都留不下。所以：

| 产物 | 子系统 | 用途 | 日志 |
|---|---|---|---|
| `instrument-hub.exe` | console | `--headless`、命令行调试、脚本调用 | 直接打到终端（行为与以前完全一致） |
| `instrument-hub-tray.exe` | windowsgui | 双击启动的桌面版 | 写文件 `<home>/logs/hub-YYYYMMDD.log` |

两者是**同一份代码**，差别只有链接参数 `-ldflags "-H windowsgui"`。

## 构建

```powershell
pwsh -File build.ps1                      # 宿主两版 + 配置 CLI + 插件 + visa-helper
pwsh -File build.ps1 -SkipHelper -SkipPlugins   # 只重编宿主与 CLI
pwsh -File build.ps1 -OutDir run/agent-c        # 输出到别的目录（不覆盖线上二进制）
```

`-OutDir` 是为了**不覆盖正在运行的二进制**：Windows 不允许替换被进程占用的 exe，
把产物放到 `run/<agent>/` 再跑，既不影响线上实例也能验证构建。

## 运行

```powershell
# 桌面（托盘）形态：无控制台窗口，日志落文件
.\instrument-hub-tray.exe

# 桌面形态 + 临时控制台：分配一个控制台窗口并把日志同时回显到它（排障用）
.\instrument-hub-tray.exe --console

# 指定日志目录（相对路径按当前工作目录解析成绝对路径）
.\instrument-hub-tray.exe --log-dir D:\logs\instrumenthub

# headless：与以前完全一致，日志走 stdout，不写文件
.\instrument-hub.exe --headless --addr 127.0.0.1:8766
```

其它开关与以前相同：`--home <dir>`（配置目录）、`--addr <host:port>`（监听地址）。

## 日志

- 位置：`<home>/logs/hub-YYYYMMDD.log`（`<home>` 默认 `%LOCALAPPDATA%\InstrumentHub`，
  可用 `--home` 或环境变量 `INSTRUMENT_HUB_HOME` 覆盖；`--log-dir` 可再单独改目录）。
- 形态：**追加**写；每行前缀 `YYYY-MM-DD HH:MM:SS `（本地时间）。同时写入标准库
  `log` 的输出与子进程（插件）继承的 stderr。
- 滚动：跨过午夜自动换到新日期的文件。
- 保留：启动时（以及滚动时）删除 **14 天以前**的文件；删除失败只忽略。
- 有控制台时（`--console`，或本来就在终端里跑控制台版）日志**同时**回显给控制台，
  否则只写文件——写失败绝不崩溃，也不影响服务本身。

实现要点（改之前先看）：`internal/logging` 用 `os.Pipe` 接管 `os.Stdout`/`os.Stderr`
与进程标准句柄，后台协程按行取出后经 `io.MultiWriter` 写「文件 + 控制台」。
这样做是因为 Go 的 `os.Stdout` 是 `*os.File` 变量、标准库 `log` 在包初始化时就抓了
当时的 `os.Stderr`——只重定向其中一半会留下写不进日志的通道。

## 已知边界

- `--console` 只在**桌面形态**需要：它通过 `AllocConsole` 给 windowsgui 进程开控制台，
  再把 `os.Stdout`/`os.Stderr` 指到 `CONOUT$`。控制台版本来就有控制台，这个开关是空操作。
- windowsgui 进程的控制台窗口不会出现在 `Get-Process` 的 `MainWindowHandle` 之外——
  排查“有没有黑窗”看 `conhost.exe` 是否是它的子进程即可。
- 控制台子系统的**插件**子进程在“父进程没有控制台”时会被系统分配一个**不可见**的
  `conhost.exe`（它的三个标准句柄都是管道）。这不产生可见窗口；若要连这个隐藏的
  conhost 也去掉，可在 `internal/plugin/ipc.go` 的 `exec.Command` 上设
  `SysProcAttr{CreationFlags: 0x08000000 /* CREATE_NO_WINDOW */}`。
