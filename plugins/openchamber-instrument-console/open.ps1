#Requires -Version 7
<#
.SYNOPSIS
    在 OpenChamber 里打开仪器中控面板（OpenChamber 适配层的 UI 入口）。

.DESCRIPTION
    OpenChamber 没有通用 UI 插件 API（只有服务端扩展与 opencode 插件），`web-dist`
    是静态构建产物、改了会被升级覆盖。所以这一侧不写插件，只做**两个入口**：

      1. UI 入口 —— 中控自带的 Web UI 在 OpenChamber 的**浏览器面板**里打开；
      2. agent 入口 —— opencode 的 `instrument` MCP 服务器（已注册）→ console_bridge
         → 中控。agent 的写操作会自动让面板里的值变。

    本脚本负责第 1 件事：确保中控在跑，然后打印/打开面板地址。

    为什么用 `Start-Process` 而不是后台常驻：**本脚本不托管服务**。中控是一个独立的
    常驻进程（`instrument_console/run_console.ps1` 管它），本脚本只做"打开一个 URL"
    这种一次性动作——两处都去管进程生命周期，迟早会出现"以为起来了其实没起"。

.PARAMETER Status
    只打印中控状态（不打开浏览器）。退出码 0=在跑，3=没跑。

.PARAMETER Port
    中控端口（默认取 INSTRUMENT_CONSOLE_PORT，再默认 8766）。

.PARAMETER Embed
    用 `?embed=1` 打开（隐藏中控自己的品牌区/底部提示，适合塞进窄面板）。

.PARAMETER InstallPlugin
    把 opencode 插件（人类改动 → agent 上下文）装进全局插件目录。

.PARAMETER UninstallPlugin
    卸载该插件（只删本仓装的这一份）。

.PARAMETER PluginStatus
    只打印插件安装状态。退出码 0=已装，3=未装。

.EXAMPLE
    pwsh -File plugins\openchamber-instrument-console\open.ps1
    pwsh -File plugins\openchamber-instrument-console\open.ps1 -Status
    pwsh -File plugins\openchamber-instrument-console\open.ps1 -InstallPlugin
#>
[CmdletBinding()]
param(
    [switch]$Status,
    [int]$Port = 0,
    [switch]$Embed,
    [switch]$InstallPlugin,
    [switch]$UninstallPlugin,
    [switch]$PluginStatus
)

$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [Text.Encoding]::UTF8

$PluginDir = $PSScriptRoot
$RepoRoot = Split-Path -Parent (Split-Path -Parent $PluginDir)
$Runner = Join-Path $RepoRoot 'instrument_console\run_console.ps1'

if (-not (Test-Path -LiteralPath $Runner)) {
    throw "找不到中控运维脚本：$Runner（本插件必须放在 instrumentControl 仓库的 plugins/ 下）"
}

function Resolve-Port {
    if ($Port -gt 0) { return $Port }
    if ($env:INSTRUMENT_CONSOLE_PORT) {
        $parsed = 0
        if ([int]::TryParse($env:INSTRUMENT_CONSOLE_PORT, [ref]$parsed)) { return $parsed }
    }
    return 8766
}

function Test-Alive([int]$P) {
    try {
        $health = Invoke-RestMethod -Uri "http://127.0.0.1:$P/api/health" -TimeoutSec 2
        return ($health.ok -eq $true -and $health.service -eq 'instrument-console')
    } catch {
        return $false
    }
}

$portNumber = Resolve-Port
$alive = Test-Alive $portNumber

# ── opencode 插件（人类改动 → agent 上下文）────────────────────────────────
# opencode 的发现规则（官方文档 2026-11 / plugin §Discover）：直接放在配置目录下
# `plugins/` 里的 `.ts` / `.js` **单文件**会被自动加载。所以这里装的是一条文件，
# 不是"一个包"——也就不需要 npm、不需要改 opencode.json。
$OpenCodePluginDir = Join-Path $env:USERPROFILE '.config\opencode\plugins'
$OpenCodePluginName = 'instrument-console-context.ts'
$OpenCodePluginSrc = Join-Path $PluginDir "opencode-plugin\$OpenCodePluginName"
$OpenCodePluginDst = Join-Path $OpenCodePluginDir $OpenCodePluginName

function Test-PluginInstalled {
    return (Test-Path -LiteralPath $OpenCodePluginDst)
}

if ($PluginStatus) {
    if (Test-PluginInstalled) {
        $item = Get-Item -LiteralPath $OpenCodePluginDst
        $kind = if ($item.LinkType) { $item.LinkType } else { 'file' }
        Write-Host "opencode 插件：已安装（$kind）" -ForegroundColor Green
        Write-Host "  $OpenCodePluginDst" -ForegroundColor DarkGray
        exit 0
    }
    Write-Host "opencode 插件：未安装" -ForegroundColor Yellow
    Write-Host "安装：pwsh -File plugins\openchamber-instrument-console\open.ps1 -InstallPlugin"
    exit 3
}

if ($UninstallPlugin) {
    if (-not (Test-PluginInstalled)) {
        Write-Host "opencode 插件未安装，无需卸载。" -ForegroundColor DarkGray
        exit 0
    }
    # 只删**本仓装的那一份**：符号链接直接删；真实文件先核对内容来源再删。
    $item = Get-Item -LiteralPath $OpenCodePluginDst -Force
    $owned = $false
    if ($item.LinkType) {
        $owned = ($item.Target -join '') -like "*$OpenCodePluginName"
    } else {
        $owned = (Get-Content -LiteralPath $OpenCodePluginDst -Raw -ErrorAction SilentlyContinue) `
            -match 'InstrumentConsoleContext'
    }
    if (-not $owned) {
        Write-Host "拒绝删除：$OpenCodePluginDst 不是本工具装的（内容/目标不匹配）" -ForegroundColor Red
        exit 1
    }
    Write-Host "将删除：$OpenCodePluginDst" -ForegroundColor DarkYellow
    Remove-Item -LiteralPath $OpenCodePluginDst -Force
    Write-Host "已卸载。opencode 会自动重载（或 opencode service restart）。" -ForegroundColor Green
    exit 0
}

if ($InstallPlugin) {
    if (-not (Test-Path -LiteralPath $OpenCodePluginSrc)) {
        throw "插件源不存在：$OpenCodePluginSrc"
    }
    New-Item -ItemType Directory -Path $OpenCodePluginDir -Force | Out-Null
    if (Test-PluginInstalled) { Remove-Item -LiteralPath $OpenCodePluginDst -Force }
    try {
        # 优先符号链接：仓库是唯一真源，改仓库立即生效（与 DSH 插件的 link: 同构）。
        New-Item -ItemType SymbolicLink -Path $OpenCodePluginDst -Target $OpenCodePluginSrc -ErrorAction Stop | Out-Null
        Write-Host "已安装（符号链接）：$OpenCodePluginDst" -ForegroundColor Green
    } catch {
        Copy-Item -LiteralPath $OpenCodePluginSrc -Destination $OpenCodePluginDst -Force
        Write-Host "已安装（复制；建符号链接需要开发者模式）：$OpenCodePluginDst" -ForegroundColor Yellow
    }
    Write-Host "opencode 会在配置目录变更时自动重载；没生效就 opencode service restart。" -ForegroundColor DarkGray
    exit 0
}

if ($Status) {
    if ($alive) {
        $health = Invoke-RestMethod -Uri "http://127.0.0.1:$portNumber/api/health" -TimeoutSec 5
        Write-Host "中控：运行中  http://127.0.0.1:$portNumber/ui/" -ForegroundColor Green
        $health | ConvertTo-Json -Depth 4
        exit 0
    }
    Write-Host "中控：未运行（端口 $portNumber）" -ForegroundColor Yellow
    Write-Host "启动：pwsh -File instrument_console\run_console.ps1 start"
    exit 3
}

if (-not $alive) {
    Write-Host "中控未运行，先启动（幂等）..." -ForegroundColor DarkYellow
    & pwsh -NoProfile -File $Runner start -Port $portNumber
    # 启动器自己会做健康检查；这里再确认一次，避免"启动了但没起来"被当成成功
    if (-not (Test-Alive $portNumber)) {
        throw "中控启动失败（端口 $portNumber 未通过健康检查）。看日志：instrument_console\run\logs\console.log.err"
    }
}

$url = "http://127.0.0.1:$portNumber/ui/"
if ($Embed) { $url += '?embed=1' }

Write-Host "仪器中控：$url" -ForegroundColor Green
Write-Host "提示：在 OpenChamber 的浏览器面板里打开上面的地址即可；" -ForegroundColor DarkGray
Write-Host "      只读不需要额外配置；写操作需要把前端来源加进 INSTRUMENT_CONSOLE_ALLOWED_ORIGINS。" -ForegroundColor DarkGray

Start-Process $url
