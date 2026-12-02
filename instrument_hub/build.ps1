# 构建全部可执行文件（宿主 + 每台仪器一个插件进程）
#
# 为什么必须有这个脚本：插件是**独立进程**，宿主二进制里没有仪器代码。
# 只 `go build ./cmd/instrument-hub` 会留下旧的插件 exe，于是改了 manifest
# （卡片版面、字段、操作）后 UI 看到的还是旧能力——这个坑踩过一次：
# 改完 fake-psu 的小卡版面，UI 里还是老排版，因为 plugins/fake-psu/*.exe 没重编。
#
# 宿主有**两个**构建产物（子系统不同，不能只留一个）：
#   instrument-hub.exe       控制台子系统 —— 给 `--headless` 与命令行调试用，
#                            日志直接打在终端上（行为与以前完全一致）。
#   instrument-hub-tray.exe  windowsgui 子系统 —— 双击启动的桌面版，**不弹黑窗**，
#                            日志写 <home>/logs/hub-YYYYMMDD.log；调试时加
#                            `--console` 会临时分配一个控制台窗口并回显日志。
# 两者代码完全相同，差别只有 `-ldflags "-H windowsgui"`。
param(
    [switch]$SkipHelper,
    # 插件也一起跳过（只重编宿主时用）。
    [switch]$SkipPlugins,
    # 输出目录。默认仓库根（= 就地覆盖线上二进制）。并发/验证时请指到别处，
    # 例如 `-OutDir run/agent-c`，否则会与正在运行的 hub 抢文件锁。
    [string]$OutDir = '.'
)

$ErrorActionPreference = 'Stop'
Set-Location $PSScriptRoot

if (-not (Test-Path $OutDir)) { New-Item -ItemType Directory -Path $OutDir -Force | Out-Null }
$OutDir = (Resolve-Path $OutDir).Path

Write-Host '== 宿主（控制台版：--headless / 调试） =='
go build -o (Join-Path $OutDir 'instrument-hub.exe') ./cmd/instrument-hub
if ($LASTEXITCODE -ne 0) { throw 'host build failed' }

Write-Host '== 宿主（桌面版：无控制台窗口，日志落文件） =='
go build -ldflags '-H windowsgui' -o (Join-Path $OutDir 'instrument-hub-tray.exe') ./cmd/instrument-hub
if ($LASTEXITCODE -ne 0) { throw 'tray host build failed' }

Write-Host '== 配置 CLI =='
go build -o (Join-Path $OutDir 'instrument-hub-config.exe') ./cmd/instrument-hub-config
if ($LASTEXITCODE -ne 0) { throw 'config cli build failed' }

# 插件目录名与 cmd 名不一定一致（cmd/instrument-hub-plugin-fake → plugins/fake-psu）
$plugins = @(
    @{ Cmd = 'fake';      Dir = 'fake-psu' },
    @{ Cmd = 'dmm34465a'; Dir = 'dmm34465a' },
    @{ Cmd = 'hp3458a';   Dir = 'hp3458a' },
    @{ Cmd = 'sdg2122x';  Dir = 'sdg2122x' },
    @{ Cmd = 'sds824xhd'; Dir = 'sds824xhd' }
)

if (-not $SkipPlugins) {
    foreach ($p in $plugins) {
        $dir = Join-Path $OutDir (Join-Path 'plugins' $p.Dir)
        if (-not (Test-Path $dir)) { New-Item -ItemType Directory -Path $dir -Force | Out-Null }
        $out = Join-Path $dir ('instrument-hub-plugin-' + $p.Cmd + '.exe')
        Write-Host "== 插件 $($p.Cmd) =="
        go build -o $out "./cmd/instrument-hub-plugin-$($p.Cmd)"
        if ($LASTEXITCODE -ne 0) { throw "plugin $($p.Cmd) build failed" }
    }
} else {
    Write-Host '（跳过插件构建）'
}

if (-not $SkipHelper) {
    # VISA 原生 helper 只在 GPIB/VXI-11 设备上用到；改 C++ 后需单独重编。
    $gxx = 'D:\MyProgramData\Toolchain\mingw-w64\mingw64\bin\g++.exe'
    if (Test-Path $gxx) {
        Write-Host '== visa-helper =='
        Push-Location 'native/visa-helper'
        & $gxx -O2 -std=c++17 -static -o visa-helper.exe main.cpp -ladvapi32
        Pop-Location
        if ($LASTEXITCODE -eq 0) {
            $hdir = Join-Path $OutDir 'plugins'
            if (-not (Test-Path $hdir)) { New-Item -ItemType Directory -Path $hdir -Force | Out-Null }
            Copy-Item 'native/visa-helper/visa-helper.exe' (Join-Path $hdir 'visa-helper.exe') -Force
        }
        else { Write-Warning 'visa-helper 构建失败（GPIB/VXI-11 设备将不可用）' }
    } else {
        Write-Warning "找不到 g++：$gxx —— 跳过 visa-helper"
    }
}

Write-Host ''
Write-Host '完成。改过 UI（internal/server/web/）或插件 manifest 后需要重启 hub 进程。'
Write-Host '桌面版：instrument-hub-tray.exe（日志在 <home>/logs/，调试加 --console）。'
