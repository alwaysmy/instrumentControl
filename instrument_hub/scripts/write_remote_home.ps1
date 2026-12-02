# 在 TS-ASTATION 上写 InstrumentHub 的 home 配置（无 BOM）。
#
# 为什么要脚本文件而不是 -Command：WinRM 的 -Command 会经过多层引号转义，
# 写 JSON 里的反斜杠极易被吞（实测：写出来的配置报
# `invalid escape sequence '\M'`）。脚本文件只传一次路径，内容原样落地。
param(
    [string]$Root = 'C:\MySpace\AI\instrumentControl\instrument_hub_v2',
    [string]$Listen = '127.0.0.1:8795',
    # 令牌一律由调用方传入，不在脚本里给默认值：令牌不该进仓库。
    [string]$Token = '',
    [string]$Resource = 'GPIB0::9::INSTR'
)

$ErrorActionPreference = 'Stop'
if ([string]::IsNullOrWhiteSpace($Token)) {
    [Console]::Error.WriteLine('-Token is required (it becomes the hub token; generate one and keep it out of the repo)')
    exit 1
}
$cfgDir = Join-Path $Root 'run\astation'
New-Item -ItemType Directory -Path $cfgDir -Force | Out-Null
New-Item -ItemType Directory -Path (Join-Path $cfgDir 'data') -Force | Out-Null

$cfg = [ordered]@{
    version    = 1
    listen     = $Listen
    token      = $Token
    data_dir   = (Join-Path $cfgDir 'data')
    plugin_dir = (Join-Path $Root 'plugins')
    instruments = @(
        [ordered]@{
            id        = 'hp3458a'
            label     = 'HP/Keysight 3458A'
            plugin    = 'hp3458a'
            enabled   = $true
            transport = [ordered]@{
                kind       = 'visa'
                resource   = $Resource
                timeout_ms = 20000
            }
        }
    )
}

$path = Join-Path $cfgDir 'config.json'
$json = $cfg | ConvertTo-Json -Depth 8
# PowerShell 5.1 的 Set-Content -Encoding UTF8 会写 BOM，Go 的 encoding/json
# 遇到 BOM 直接报 `invalid character '\ufeff'`。必须显式写无 BOM。
[System.IO.File]::WriteAllText($path, $json, (New-Object System.Text.UTF8Encoding($false)))

Write-Output ("wrote " + $path)
Write-Output ("first bytes: " + (([System.IO.File]::ReadAllBytes($path)[0..3]) -join ','))
Write-Output $json
