#requires -Version 7
<#
.SYNOPSIS
    仪器中控（Instrument Console）单例服务管理：start / stop / restart / status /
    open / tray / install-task / uninstall-task。

.DESCRIPTION
    中控是**一台机器上一个进程**：所有 agent（MCP 客户端、DSH 插件、OpenChamber、
    临时脚本）都连它，而不是各自起一个。这样"agent 改了仪器"和"人类在面板上看到
    的"是**同一份状态**——这是需求里"避免两头维护"的物理前提。

    运维模型对齐 `mcp_instruments/run_remote.ps1`（同一套约定，别发明第二套）：

      * **start 幂等**——已在跑就只报告地址，不重复起；
      * **绝不静默换端口**——端口被占就报错退出，让人显式 `-Port`；
      * **状态文件是唯一事实来源**——`run/service.json` 记录活进程，陈旧残留由
        start 清理；
      * **日志带时间戳**，上一次运行保留为 `*.prev.log`。

    `tray` 把中控挂到**系统托盘**（WinForms NotifyIcon）：需求里"方便核对是否在
    运行"就靠它——托盘图标在=服务在，右键菜单可以直接开面板 / 重启 / 停止。

.PARAMETER Action
    start（默认）| stop | restart | status | open | tray |
    install-task | uninstall-task | shortcut

.PARAMETER Port
    监听端口。默认取环境变量 INSTRUMENT_CONSOLE_PORT，再默认 8766
    （**8765 已被 MCP streamable-http 占用**）。

.PARAMETER HostName
    监听地址，默认 127.0.0.1。改成 0.0.0.0 之前先读 `instrument_console/server/http_api.py`
    的安全模型——这个服务能开关真实电源输出。

.PARAMETER PythonExe
    python 解释器路径。默认探测（计划任务环境 PATH 常不完整）。

.PARAMETER TimeoutSec
    启动后等待健康检查的总秒数（默认 45）。

.PARAMETER Desktop
    `shortcut` 专用：在桌面建快捷方式（默认，**不传任何位置开关时生效**）。

.PARAMETER StartMenu
    `shortcut` 专用：在开始菜单「所有用户程序」目录建快捷方式。

.PARAMETER Remove
    `shortcut` 专用：删除快捷方式而不是创建。不传位置开关时同时清桌面与开始菜单。
    只删**目标指向本仓 `start-console.bat`** 的那一个（别的程序的同名 .lnk 不动）。

.EXAMPLE
    pwsh -File instrument_console\run_console.ps1 start
    pwsh -File instrument_console\run_console.ps1 tray
    pwsh -File instrument_console\run_console.ps1 status

.EXAMPLE
    pwsh -File instrument_console\run_console.ps1 shortcut
    pwsh -File instrument_console\run_console.ps1 shortcut -Desktop -StartMenu
    pwsh -File instrument_console\run_console.ps1 shortcut -Remove
#>
[CmdletBinding()]
param(
    [ValidateSet('start', 'stop', 'restart', 'status', 'open', 'tray',
                 'install-task', 'uninstall-task', 'shortcut')]
    [string]$Action = 'start',
    [int]$Port = 0,
    [string]$HostName = '',
    [string]$PythonExe = '',
    [int]$TimeoutSec = 45,
    [switch]$Fake,
    [switch]$Desktop,
    [switch]$StartMenu,
    [switch]$Remove,
    #: 计划任务连**托盘**一起常驻（推荐）。不加时任务只起服务，机器上没有托盘图标
    #: ——"服务在跑但看不见"是排查时最费时间的一种状态。
    [switch]$WithTray
)

$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [Text.Encoding]::UTF8

# ── 路径锚定到脚本自身（不依赖 CWD）────────────────────────────────────
$ScriptDir = $PSScriptRoot
$RepoRoot  = Split-Path -Parent $ScriptDir
$RunDir    = Join-Path $ScriptDir 'run'
$LogDir    = Join-Path $RunDir 'logs'
$PidFile   = Join-Path $RunDir 'console.pid'
$AddrFile  = Join-Path $RunDir 'console.addr'
$TaskName  = 'instrumentControl-Console'

# 快捷方式（shortcut 子命令）：**中文文件名在这里是安全的**——.lnk 由
# WScript.Shell 写，不经过 cmd.exe 的 OEM 代码页解析（AGENTS.md §9 限制的是 .bat）。
$ShortcutName        = '仪器中控.lnk'
$ShortcutDescription = '仪器中控 — 统一仪器面板与 agent 上下文'
$LauncherBat         = Join-Path $RepoRoot 'start-console.bat'

foreach ($dir in @($RunDir, $LogDir)) {
    if (-not (Test-Path -LiteralPath $dir)) {
        New-Item -ItemType Directory -Path $dir -Force | Out-Null
    }
}

function Resolve-Port {
    if ($Port -gt 0) { return $Port }
    if ($env:INSTRUMENT_CONSOLE_PORT) {
        $p = 0
        if ([int]::TryParse($env:INSTRUMENT_CONSOLE_PORT, [ref]$p) -and $p -gt 0 -and $p -lt 65536) {
            return $p
        }
        throw "invalid INSTRUMENT_CONSOLE_PORT='$($env:INSTRUMENT_CONSOLE_PORT)'"
    }
    return 8766
}

function Resolve-HostName {
    if ($HostName) { return $HostName }
    if ($env:INSTRUMENT_CONSOLE_HOST) { return $env:INSTRUMENT_CONSOLE_HOST }
    return '127.0.0.1'
}

function Test-StoreStub {
    <# 判断是不是 Microsoft Store 的 **App Execution Alias** 存根。
       存根是个转发器：它会把真正的解释器作为**子进程**拉起并等它退出
       （2026-11-09 实测：python.exe(WindowsApps) → python.exe(pythoncore) 两层）。
       用它起服务会拿到**错误的 pid**——`Stop-Process` 只杀掉转发器，真正的服务
       变孤儿进程继续占着端口。 #>
    param([string]$Path)
    if (-not $Path) { return $true }
    return ($Path -like '*\Microsoft\WindowsApps\*')
}

function Resolve-Python {
    <# 定位 python 解释器。计划任务/服务环境常常没有用户 PATH。
       优先真实安装目录，**必须**排除 WindowsApps 存根（见 Test-StoreStub）。 #>
    param([string]$Explicit)
    if ($Explicit) {
        if (-not (Test-Path -LiteralPath $Explicit)) { throw "python not found: $Explicit" }
        $resolved = (Resolve-Path -LiteralPath $Explicit).Path
        if (Test-StoreStub -Path $resolved) {
            throw "拒绝使用 Microsoft Store 存根解释器：$resolved（会把真正的 python 起成子进程，pid 不可靠）。请用 -PythonExe 指定真实路径。"
        }
        return $resolved
    }
    # 先找**真实**安装目录（这条顺序是有意的：PATH 上的 python 常常就是存根）
    $globs = @(
        (Join-Path $env:LOCALAPPDATA 'Python\pythoncore-*\python.exe'),
        (Join-Path $env:LOCALAPPDATA 'Programs\Python\Python3*\python.exe'),
        (Join-Path $env:SystemDrive 'Python3*\python.exe'),
        (Join-Path $env:ProgramFiles 'Python3*\python.exe')
    )
    foreach ($g in $globs) {
        $hits = Get-ChildItem -Path $g -ErrorAction SilentlyContinue |
                Where-Object { -not (Test-StoreStub -Path $_.FullName) }
        $hit = $hits | Sort-Object FullName -Descending | Select-Object -First 1
        if ($hit) { return $hit.FullName }
    }
    $cmd = Get-Command python -ErrorAction SilentlyContinue
    if ($cmd -and -not (Test-StoreStub -Path $cmd.Source)) { return $cmd.Source }
    $cmd = Get-Command python3 -ErrorAction SilentlyContinue
    if ($cmd -and -not (Test-StoreStub -Path $cmd.Source)) { return $cmd.Source }
    throw 'python not found（已排除 Microsoft Store 存根）；pass -PythonExe <path>'
}

function Get-ConsoleUrl {
    param([int]$P, [string]$H)
    return "http://${H}:${P}"
}

function Test-ConsoleAlive {
    <# 走**真实**健康探针（不是 pid 存活判断）——pid 活着但端口没起来是常见故障。 #>
    param([string]$Url, [int]$TimeoutMs = 700)
    try {
        $resp = Invoke-RestMethod -Uri "$Url/api/health" -TimeoutSec ([Math]::Max(1, $TimeoutMs / 1000))
        return ($resp.ok -eq $true -and $resp.service -eq 'instrument-console')
    } catch {
        return $false
    }
}

function Get-ConsoleHealth {
    param([string]$Url)
    try { return Invoke-RestMethod -Uri "$Url/api/health" -TimeoutSec 3 }
    catch { return $null }
}

function Stop-Existing {
    <# 只杀**我们记录过**的 pid（AGENTS.md 一：禁止按进程名批量终止）。 #>
    if (-not (Test-Path -LiteralPath $PidFile)) { return $false }
    $raw = (Get-Content -LiteralPath $PidFile -Raw).Trim()
    $procId = 0
    if (-not [int]::TryParse($raw, [ref]$procId)) {
        Remove-Item -LiteralPath $PidFile -Force -ErrorAction SilentlyContinue
        return $false
    }
    $proc = Get-Process -Id $procId -ErrorAction SilentlyContinue
    if ($proc) {
        Write-Host "停止中控进程 pid=$procId..."
        try { Stop-Process -Id $procId -Force -ErrorAction Stop }
        catch { Write-Warning "无法停止 pid=$procId：$($_.Exception.Message)" }
        $deadline = (Get-Date).AddSeconds(10)
        while ((Get-Date) -lt $deadline) {
            if (-not (Get-Process -Id $procId -ErrorAction SilentlyContinue)) { break }
            Start-Sleep -Milliseconds 150
        }
    }
    Remove-Item -LiteralPath $PidFile -Force -ErrorAction SilentlyContinue
    Remove-Item -LiteralPath $AddrFile -Force -ErrorAction SilentlyContinue
    return $true
}

function Invoke-Start {
    $p = Resolve-Port
    $h = Resolve-HostName
    $url = Get-ConsoleUrl -P $p -H $h
    $py = Resolve-Python -Explicit $PythonExe

    if (Test-ConsoleAlive -Url $url) {
        Write-Host "中控已在运行：$url/ui/" -ForegroundColor Green
        $health = Get-ConsoleHealth -Url $url
        if ($health) { Write-Host ("  模式={0}  仪器={1} 台  pid={2}" -f $health.mode, $health.instruments, $health.pid) }
        return
    }

    # 端口占用：**绝不静默换端口**
    $inUse = Get-NetTCPConnection -LocalPort $p -State Listen -ErrorAction SilentlyContinue
    if ($inUse) {
        $owner = ($inUse | Select-Object -First 1).OwningProcess
        throw "端口 $p 已被 pid=$owner 占用；换端口：-Port <n>（记得同步 DSH 插件的 INSTRUMENT_CONSOLE_URL）"
    }

    Stop-Existing | Out-Null

    $log = Join-Path $LogDir 'console.log'
    $prev = Join-Path $LogDir 'console.prev.log'
    if (Test-Path -LiteralPath $log) { Copy-Item -LiteralPath $log -Destination $prev -Force }

    Write-Host "启动中控：$url/ui/"

    # 启动方式（复用 mcp_instruments 的既有结论）：**python 全脱离启动器**。
    # 不要换成 Start-Process -RedirectStandard* / cmd start /b——两者都让服务与
    # 本脚本共享 console/句柄，服务永不退出 → 调用方 shell 的输出捕获等到超时
    # （实测 3 分钟+，start 逻辑其实早就完成了）。DETACHED 从根上断开：脚本秒退。
    $env:INSTRUMENT_CONSOLE_HOST = $h
    $env:INSTRUMENT_CONSOLE_PORT = "$p"
    $env:INSTRUMENT_CONSOLE_FAKE = if ($Fake) { '1' } else { '' }
    $env:PYTHONUTF8 = '1'
    $env:PYTHONUNBUFFERED = '1'
    $launcher = Join-Path $RepoRoot 'mcp_instruments\spawn_detached.py'
    $entry = Join-Path $ScriptDir 'serve_entry.py'
    if (-not (Test-Path -LiteralPath $launcher)) { throw "detached launcher missing: $launcher" }

    $servicePid = & $py $launcher $py $entry $log "$log.err"
    if ($LASTEXITCODE -ne 0 -or -not $servicePid) {
        throw "detached launcher failed (exit=$LASTEXITCODE, pid='$servicePid')"
    }
    $servicePid = [int]("$servicePid".Trim())
    $recordedPid = $servicePid
    Set-Content -LiteralPath $PidFile -Value $recordedPid -Encoding ascii
    Set-Content -LiteralPath $AddrFile -Value $url -Encoding ascii

    $deadline = (Get-Date).AddSeconds($TimeoutSec)
    while ((Get-Date) -lt $deadline) {
        if (Test-ConsoleAlive -Url $url) {
            $health = Get-ConsoleHealth -Url $url
            # **以监听端口上的 pid 为准**：启动器打印的是它拉起的那个进程，而任何
            # 转发层（Store 存根、包装器、反代）都会让那个 pid 不是真正干活的 pid。
            # 记错 pid 的后果是 stop 时杀错进程、真服务变孤儿继续占端口。
            if ($health -and $health.pid) { $recordedPid = [int]$health.pid }
            Set-Content -LiteralPath $PidFile -Value $recordedPid -Encoding ascii
            Write-Host ("已启动：{0}/ui/  pid={1}  仪器={2} 台" -f $url, $recordedPid, $health.instruments) -ForegroundColor Green
            return
        }
        if (-not (Get-Process -Id $servicePid -ErrorAction SilentlyContinue)) {
            $err = Get-Content -LiteralPath "$log.err" -Raw -ErrorAction SilentlyContinue
            throw "中控进程启动后立即退出（pid=$servicePid）。`n$err"
        }
        Start-Sleep -Milliseconds 200
    }
    throw "中控在 $TimeoutSec 秒内未通过健康检查；看日志：$log.err"
}

function Invoke-Stop {
    $stopped = Stop-Existing
    if ($stopped) {
        Write-Host '中控已停止。' -ForegroundColor Green
    } else {
        Write-Host '中控未在运行（无 pid 记录）。'
    }
    # 兜底：pid 文件丢了但端口还在监听
    $p = Resolve-Port
    $inUse = Get-NetTCPConnection -LocalPort $p -State Listen -ErrorAction SilentlyContinue
    if ($inUse) {
        $owner = ($inUse | Select-Object -First 1).OwningProcess
        Write-Warning "端口 $p 仍被 pid=$owner 监听（不是本脚本起的，按规则不代为终止）。"
    }
}

function Invoke-Status {
    $p = Resolve-Port
    $h = Resolve-HostName
    $url = Get-ConsoleUrl -P $p -H $h
    $alive = Test-ConsoleAlive -Url $url
    if (-not $alive) {
        Write-Host "中控：未运行（$url）" -ForegroundColor Yellow
        exit 3
    }
    $health = Get-ConsoleHealth -Url $url
    Write-Host "中控：运行中  $url/ui/" -ForegroundColor Green
    $health | ConvertTo-Json -Depth 4
    exit 0
}

function Invoke-Open {
    $p = Resolve-Port
    $h = Resolve-HostName
    $url = Get-ConsoleUrl -P $p -H $h
    if (-not (Test-ConsoleAlive -Url $url)) {
        Write-Host '中控未运行，先启动...'
        Invoke-Start
    }
    Start-Process "$url/ui/"
}

function Invoke-Tray {
    <# 系统托盘常驻：图标在=服务在；右键 = 打开面板 / 状态 / 重启 / 停止 / 退出。 #>
    Add-Type -AssemblyName System.Windows.Forms
    Add-Type -AssemblyName System.Drawing

    $p = Resolve-Port
    $h = Resolve-HostName
    $url = Get-ConsoleUrl -P $p -H $h

    if (-not (Test-ConsoleAlive -Url $url)) { Invoke-Start | Out-Null }

    $icon = New-Object System.Windows.Forms.NotifyIcon
    $icon.Icon = [System.Drawing.SystemIcons]::Application
    $icon.Text = '仪器中控'
    $icon.Visible = $true

    $menu = New-Object System.Windows.Forms.ContextMenuStrip
    $itemOpen = $menu.Items.Add('打开面板')
    $itemStatus = $menu.Items.Add('状态')
    $menu.Items.Add([System.Windows.Forms.ToolStripSeparator]::new()) | Out-Null
    $itemRestart = $menu.Items.Add('重启')
    $itemStop = $menu.Items.Add('停止')
    $menu.Items.Add([System.Windows.Forms.ToolStripSeparator]::new()) | Out-Null
    $itemExit = $menu.Items.Add('退出托盘（不停止服务）')

    $icon.ContextMenuStrip = $menu

    $script:trayLog = Join-Path $LogDir 'tray.log'
    function Write-TrayLog([string]$Message) {
        $line = '{0} {1}' -f (Get-Date -Format 'yyyy-MM-dd HH:mm:ss'), $Message
        Add-Content -LiteralPath $script:trayLog -Value $line -Encoding utf8
    }

    $itemOpen.Add_Click({
        Start-Process "$url/ui/"
        Write-TrayLog 'open'
    })
    $itemStatus.Add_Click({
        $health = Get-ConsoleHealth -Url $url
        if ($health) {
            [System.Windows.Forms.MessageBox]::Show(
                ("运行中`n地址：{0}/ui/`n模式：{1}`n仪器：{2} 台`npid：{3}" -f $url, $health.mode, $health.instruments, $health.pid),
                '仪器中控', 'OK', 'Information') | Out-Null
        } else {
            [System.Windows.Forms.MessageBox]::Show('未运行', '仪器中控', 'OK', 'Warning') | Out-Null
        }
    })
    $itemRestart.Add_Click({
        try {
            Invoke-Stop
            Start-Sleep -Milliseconds 400
            Invoke-Start
            $icon.Text = '仪器中控（运行中）'
        } catch {
            [System.Windows.Forms.MessageBox]::Show($_.Exception.Message, '重启失败', 'OK', 'Error') | Out-Null
        }
        Write-TrayLog 'restart'
    })
    $itemStop.Add_Click({
        Invoke-Stop
        $icon.Text = '仪器中控（已停止）'
        Write-TrayLog 'stop'
    })
    $itemExit.Add_Click({
        $icon.Visible = $false
        [System.Windows.Forms.Application]::Exit()
    })
    $icon.Add_DoubleClick({ Start-Process "$url/ui/" })

    Write-TrayLog "tray started url=$url"
    [System.Windows.Forms.Application]::Run()
    $icon.Visible = $false
    $icon.Dispose()
}

function Get-ShortcutLocations {
    <# 快捷方式的候选位置。文件名含中文是允许的（见 $ShortcutName 处说明）。 #>
    return [ordered]@{
        Desktop   = Join-Path ([Environment]::GetFolderPath('Desktop'))  $ShortcutName
        StartMenu = Join-Path ([Environment]::GetFolderPath('Programs')) $ShortcutName
    }
}

function Resolve-CmdExe {
    <# 快捷方式的 TargetPath。优先 %ComSpec%，缺失时退回 System32 下的固定路径。 #>
    if ($env:ComSpec -and (Test-Path -LiteralPath $env:ComSpec)) {
        return (Resolve-Path -LiteralPath $env:ComSpec).Path
    }
    $fallback = Join-Path $env:SystemRoot 'System32\cmd.exe'
    if (Test-Path -LiteralPath $fallback) { return (Resolve-Path -LiteralPath $fallback).Path }
    throw '找不到 cmd.exe，无法创建快捷方式'
}

function Get-ShortcutTargetInfo {
    <# 读回 .lnk 的目标信息；不是快捷方式/读不出时返回 $null（不猜）。 #>
    param([string]$Path)
    $shell = $null
    $sc = $null
    try {
        $shell = New-Object -ComObject WScript.Shell
        $sc = $shell.CreateShortcut($Path)
        return [pscustomobject]@{
            TargetPath       = [string]$sc.TargetPath
            Arguments        = [string]$sc.Arguments
            WorkingDirectory = [string]$sc.WorkingDirectory
        }
    } catch {
        return $null
    } finally {
        if ($sc)    { [void][Runtime.InteropServices.Marshal]::ReleaseComObject($sc) }
        if ($shell) { [void][Runtime.InteropServices.Marshal]::ReleaseComObject($shell) }
    }
}

function Test-ShortcutOwned {
    <# 删除判据：TargetPath 是命令行解释器，且参数里指向**本仓**的 start-console.bat。
       不满足就拒绝删除——同名 .lnk 可能是别的工具/别的仓库建的（AGENTS.md §1）。 #>
    param([string]$Path)
    $info = Get-ShortcutTargetInfo -Path $Path
    if (-not $info -or -not $info.TargetPath) { return $false }
    $leaf = Split-Path -Leaf $info.TargetPath
    if ($leaf -notin @('cmd.exe', 'pwsh.exe', 'powershell.exe')) { return $false }
    # 用转义后的通配符比较：$LauncherBat 里可能有 [ ] 之类的通配符字符
    $pattern = '*' + [Management.Automation.WildcardPattern]::Escape($LauncherBat) + '*'
    return ($info.Arguments -like $pattern)
}

function Invoke-Shortcut {
    <# 桌面/开始菜单快捷方式。默认建在桌面；-Remove 删（只删自己建的那个）。 #>
    $locations = Get-ShortcutLocations

    # 位置选择：显式开关优先；创建时默认桌面，删除时默认两处都清（幂等清理）。
    $want = @()
    if ($Desktop)   { $want += 'Desktop' }
    if ($StartMenu) { $want += 'StartMenu' }
    if ($want.Count -eq 0) {
        $want = if ($Remove) { @('Desktop', 'StartMenu') } else { @('Desktop') }
    }

    if ($Remove) {
        $removed = 0
        foreach ($where in $want) {
            $lnk = $locations[$where]
            if (-not (Test-Path -LiteralPath $lnk)) {
                Write-Host "不存在，跳过：$lnk" -ForegroundColor DarkGray
                continue
            }
            $abs = (Resolve-Path -LiteralPath $lnk).Path
            # 删除前先打印将删除的绝对路径（AGENTS.md §1）
            Write-Host "将删除快捷方式：$abs"
            if (-not (Test-ShortcutOwned -Path $abs)) {
                Write-Warning "目标不是本仓 start-console.bat（非本工具创建），拒绝删除：$abs"
                continue
            }
            Remove-Item -LiteralPath $abs -Force
            Write-Host "已删除：$abs" -ForegroundColor Green
            $removed++
        }
        if ($removed -eq 0) { Write-Host '没有需要删除的快捷方式。' }
        return
    }

    if (-not (Test-Path -LiteralPath $LauncherBat)) {
        throw "start-console.bat not found: $LauncherBat"
    }
    $cmdExe = Resolve-CmdExe
    # 参数外侧再套一层引号：路径含空格时 cmd /c 才不会被拆开（无空格时同样成立）。
    $arguments = '/c ""' + $LauncherBat + '""'

    $shell = $null
    try {
        $shell = New-Object -ComObject WScript.Shell
        foreach ($where in $want) {
            $lnk = $locations[$where]
            $parent = Split-Path -Parent $lnk
            if (-not (Test-Path -LiteralPath $parent)) {
                New-Item -ItemType Directory -Path $parent -Force | Out-Null
            }
            $sc = $shell.CreateShortcut($lnk)
            $sc.TargetPath       = $cmdExe
            $sc.Arguments        = $arguments
            $sc.WorkingDirectory = $RepoRoot
            $sc.Description      = $ShortcutDescription
            # 仓库里没有 .ico：按需求"没有就省略"，不编一个不存在的图标路径。
            # 省略后资源管理器自动取 TargetPath（cmd.exe）的图标。
            $sc.Save()
            [void][Runtime.InteropServices.Marshal]::ReleaseComObject($sc)
            Write-Host "已创建快捷方式（$where）：$lnk" -ForegroundColor Green
            Write-Host "  目标：$cmdExe $arguments" -ForegroundColor DarkGray
        }
    } finally {
        if ($shell) { [void][Runtime.InteropServices.Marshal]::ReleaseComObject($shell) }
    }
}

function Invoke-InstallTask {
    <# 计划任务本身就是脱离的，直接把 serve_entry.py 交给 python 即可（不需要 launcher）。 #>
    $p = Resolve-Port
    $h = Resolve-HostName
    $py = Resolve-Python -Explicit $PythonExe
    $entry = Join-Path $ScriptDir 'serve_entry.py'
    if (-not (Test-Path -LiteralPath $entry)) { throw "serve_entry.py not found: $entry" }
    $fakeFlag = if ($Fake) { '1' } else { '' }
    # 环境变量内联到任务里（任务环境没有用户 PATH，也不该继承当前会话的变量）
    $argList = "`"$entry`""
    $action = New-ScheduledTaskAction -Execute $py -Argument $argList -WorkingDirectory $RepoRoot
    if ($WithTray) {
        # 托盘本身就会 `Invoke-Start`（见 Invoke-Tray），所以让它当任务入口即可：
        # 服务是脱离的子进程，托盘退出/崩溃都不影响服务。
        # 解释器必须用**当前 pwsh 的绝对路径**：计划任务的环境没有用户 PATH。
        $trayScript = Join-Path $ScriptDir 'run_console.ps1'
        $pwshExe = (Get-Process -Id $PID).Path
        $argList = "-NoProfile -NonInteractive -WindowStyle Hidden -ExecutionPolicy Bypass -File `"$trayScript`" tray"
        $action = New-ScheduledTaskAction -Execute $pwshExe -Argument $argList -WorkingDirectory $RepoRoot
    }
    $trigger = New-ScheduledTaskTrigger -AtLogOn
    $settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries `
        -DontStopIfGoingOnBatteries -StartWhenAvailable -ExecutionTimeLimit ([TimeSpan]::Zero)
    Register-ScheduledTask -TaskName $TaskName -Action $action -Trigger $trigger `
        -Settings $settings -Description "仪器中控常驻服务（登录时启动 $h`:$p）" -Force | Out-Null
    # 端口/地址/假模式写进机器级环境变量，任务启动时由 serve_entry.py 读取
    [Environment]::SetEnvironmentVariable('INSTRUMENT_CONSOLE_HOST', $h, 'User')
    [Environment]::SetEnvironmentVariable('INSTRUMENT_CONSOLE_PORT', "$p", 'User')
    [Environment]::SetEnvironmentVariable('INSTRUMENT_CONSOLE_FAKE', $fakeFlag, 'User')
    Write-Host "已注册计划任务：$TaskName（登录时启动 $h`:$p）" -ForegroundColor Green
    Write-Host "  环境变量已写入用户级：INSTRUMENT_CONSOLE_HOST/PORT/FAKE" -ForegroundColor DarkGray
}

function Invoke-UninstallTask {
    $task = Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    if (-not $task) { Write-Host "计划任务 $TaskName 不存在。"; return }
    Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false
    Write-Host "已删除计划任务：$TaskName" -ForegroundColor Green
}

switch ($Action) {
    'start'            { Invoke-Start }
    'stop'             { Invoke-Stop }
    'restart'          { Invoke-Stop; Start-Sleep -Milliseconds 400; Invoke-Start }
    'status'           { Invoke-Status }
    'open'             { Invoke-Open }
    'tray'             { Invoke-Tray }
    'install-task'     { Invoke-InstallTask }
    'uninstall-task'   { Invoke-UninstallTask }
    'shortcut'         { Invoke-Shortcut }
    default            { throw "未知 Action: $Action" }
}
