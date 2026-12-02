# Closed-loop verification of the 3458A via the remote InstrumentHub.
#
# Why a script file instead of -Command: WinRM's -Command goes through several
# layers of quote escaping and silently eats backslashes inside JSON (observed:
# config written with `invalid escape sequence '\M'`).
#
# Why ASCII only: Windows PowerShell 5.1 reads .ps1 files as the ANSI codepage
# (GBK here) unless the file has a BOM. UTF-8 Chinese comments get mangled into
# parse errors. Keep this file ASCII, or write it with a BOM.
#
# Discipline (matches repo AGENTS.md):
#   * snapshot first, restore afterwards;
#   * only read state and take one reading; no range/function/NPLC changes;
#   * never RESET (3458A RESET wipes user settings).
param(
    [string]$Base = 'http://127.0.0.1:8795',
    # The master hub token is passed in, never defaulted: tokens do not belong in the repo.
    [string]$Token = ''
)

$ErrorActionPreference = 'Stop'
if ([string]::IsNullOrWhiteSpace($Token)) {
    [Console]::Error.WriteLine('-Token is required (the hub token, found in that hub''s config.json)')
    exit 1
}
$headers = @{ Authorization = "Bearer $Token" }
$jsonHeaders = @{ Authorization = "Bearer $Token"; 'Content-Type' = 'application/json' }

$keys = @('id', 'function', 'range', 'nplc', 'azero', 'trigger', 'tarm', 'nrdgs', 'oformat', 'mformat', 'temperature')

function Get-State {
    (Invoke-RestMethod -Uri "$Base/v1/instruments/hp3458a/state" -Headers $headers -TimeoutSec 120).state
}

function Invoke-Op([string]$op, $opArgs = @{}) {
    $body = @{
        request_id    = [guid]::NewGuid().ToString()
        arguments     = $opArgs
        lease_id      = $script:leaseId
        fencing_token = $script:fencingToken
    } | ConvertTo-Json -Depth 6
    Invoke-RestMethod -Uri "$Base/v1/instruments/hp3458a/operations/$op" -Method Post `
        -Headers $jsonHeaders -Body $body -TimeoutSec 240
}

# Write operations require an exclusive lease (hub fencing discipline).
# Take a short lease up front, release it at the end.
Write-Output '== 0. acquire lease =='
$leaseBody = @{
    instrument  = 'hp3458a'
    resource    = 'instrument'
    mode        = 'exclusive'
    purpose     = 'v2 verification'
    ttl_seconds = 300
} | ConvertTo-Json
$lease = Invoke-RestMethod -Uri "$Base/v1/leases" -Method Post -Headers $jsonHeaders -Body $leaseBody -TimeoutSec 60
$script:leaseId = $lease.id
$script:fencingToken = $lease.fencing_token
Write-Output ("  lease " + $lease.id + " token " + $lease.fencing_token)

$results = [ordered]@{}
$drift = New-Object System.Collections.ArrayList

Write-Output '== 1. initial state =='
$before = Get-State
$results.before = [ordered]@{}
foreach ($k in $keys) {
    $v = $before.$k.value
    $results.before[$k] = $v
    Write-Output ("  {0} = {1}" -f $k, $v)
}

Write-Output '== 2. snapshot (front-panel trio backup) =='
try {
    $snap = Invoke-Op 'snapshot'
    $results.snapshot = $snap.result
    Write-Output ($snap.result | ConvertTo-Json -Depth 6 -Compress)
} catch {
    Write-Output ("  snapshot failed (continuing, changing nothing): " + $_.Exception.Message)
}

Write-Output '== 3. read (one real reading) =='
$read = Invoke-Op 'read'
$results.read = $read.result
Write-Output ($read.result | ConvertTo-Json -Depth 6 -Compress)

Write-Output '== 4. state after =='
$after = Get-State
$results.after = [ordered]@{}
foreach ($k in $keys) {
    $av = $after.$k.value
    $results.after[$k] = $av
    $bv = $results.before[$k]
    if (("$bv") -ne ("$av")) {
        [void]$drift.Add(("{0}: {1} -> {2}" -f $k, $bv, $av))
    }
}
$results.drift = @($drift)
if ($drift.Count -eq 0) { Write-Output '  no drift: settings unchanged' }
else { foreach ($d in $drift) { Write-Output ("  DRIFT " + $d) } }

Write-Output '== 5. release lease =='
try {
    $relBody = @{ reason = 'verification done' } | ConvertTo-Json
    Invoke-RestMethod -Uri "$Base/v1/leases/$($script:leaseId)/release" -Method Post -Headers $jsonHeaders -Body $relBody -TimeoutSec 60 | Out-Null
    Write-Output '  released'
} catch {
    Write-Output ("  release failed: " + $_.Exception.Message)
}

$out = 'C:\MySpace\AI\instrumentControl\instrument_hub_v2\run\astation\verify_3458a.json'
$results | ConvertTo-Json -Depth 8 | Set-Content -Path $out -Encoding UTF8
Write-Output ("saved: " + $out)
