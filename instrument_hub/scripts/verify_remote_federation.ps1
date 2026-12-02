# Federation acceptance for the real HP 3458A on TS-ASTATION, entirely on that machine's loopback.
#
# Two hubs are started from the delivered binaries:
#   master  127.0.0.1:8795  owns hp3458a (USB-GPIB via 82357B)
#   fed     127.0.0.1:8796  owns nothing, mounts master and picks hp3458a
# Every check goes through fed, so a pass means the whole chain
# (fed -> master -> plugin -> visa-helper -> GPIB) works.
#
# Discipline: nothing here changes the instrument's configuration. The only
# instrument operation is one `read` (TARM SGL,1), which restores TARM afterwards.
# Both hubs are stopped at the end; nothing is left running and no LAN port is opened.
#
# ASCII only: Windows PowerShell 5.1 reads .ps1 files as the ANSI codepage unless
# the file has a BOM, and non-ASCII text turns into parse errors.
param(
    [string]$Root = 'C:\MySpace\AI\instrumentControl\instrument_hub_v2',
    [string]$Resource = 'GPIB0::9::INSTR'
)

$ErrorActionPreference = 'Stop'
$script:fails = 0
$script:passes = 0

function Check([string]$name, [bool]$ok, [string]$detail = '') {
    if ($ok) { $script:passes++ } else { $script:fails++ }
    $tag = 'PASS'; if (-not $ok) { $tag = 'FAIL' }
    $line = '  ' + $tag + '  ' + $name
    if ($detail) { $line = $line + '  -- ' + $detail }
    Write-Output $line
}

function RandHex { -join ((1..64) | ForEach-Object { '{0:x}' -f (Get-Random -Maximum 16) }) }

function WriteJson([string]$path, $obj) {
    # No BOM: the hub's JSON decoder rejects it (same lesson as the config writer).
    [System.IO.File]::WriteAllText($path, ($obj | ConvertTo-Json -Depth 8), (New-Object System.Text.UTF8Encoding($false)))
}

$exe = Join-Path $Root 'instrument-hub.exe'
$masterHome = Join-Path $Root 'run\astation'
$fedHome = Join-Path $Root 'run\fed'
New-Item -ItemType Directory -Force -Path (Join-Path $masterHome 'data') | Out-Null
New-Item -ItemType Directory -Force -Path (Join-Path $fedHome 'data') | Out-Null

$mt = RandHex
$ft = RandHex
$master = [ordered]@{
    version = 1; listen = '127.0.0.1:8795'; token = $mt; node_label = 'TS-ASTATION'
    data_dir = (Join-Path $masterHome 'data'); plugin_dir = (Join-Path $Root 'plugins')
    instruments = @(
        [ordered]@{
            id = 'hp3458a'; label = 'HP/Keysight 3458A'; plugin = 'hp3458a'; enabled = $true
            transport = [ordered]@{ kind = 'visa'; resource = $Resource; timeout_ms = 20000 }
        }
    )
}
$fed = [ordered]@{
    version = 1; listen = '127.0.0.1:8796'; token = $ft; node_label = 'FED-TEST'
    data_dir = (Join-Path $fedHome 'data'); instruments = @()
    remotes = @(
        [ordered]@{
            id = 'astation'; label = 'ASTATION'; badge = 'TS-ASTATION'
            url = 'http://127.0.0.1:8795'; token = $mt; enabled = $true
            instruments = @( [ordered]@{ upstream_id = 'hp3458a'; enabled = $true } )
        }
    )
}
WriteJson (Join-Path $masterHome 'config.json') $master
WriteJson (Join-Path $fedHome 'config.json') $fed

Write-Output '== start both hubs (loopback only) =='
$pm = Start-Process -FilePath $exe -ArgumentList '--headless', '--home', $masterHome -WorkingDirectory $Root `
    -RedirectStandardOutput (Join-Path $masterHome 'run.out.log') -RedirectStandardError (Join-Path $masterHome 'run.err.log') -PassThru -WindowStyle Hidden
Start-Sleep -Seconds 10
$pf = Start-Process -FilePath $exe -ArgumentList '--headless', '--home', $fedHome -WorkingDirectory $Root `
    -RedirectStandardOutput (Join-Path $fedHome 'run.out.log') -RedirectStandardError (Join-Path $fedHome 'run.err.log') -PassThru -WindowStyle Hidden
Start-Sleep -Seconds 6
Write-Output ('  master pid=' + $pm.Id + '  fed pid=' + $pf.Id)

$hm = @{ Authorization = 'Bearer ' + $mt }
$hf = @{ Authorization = 'Bearer ' + $ft }

try {
    Write-Output '== checks (all through fed) =='
    $h = Invoke-RestMethod -Uri 'http://127.0.0.1:8795/health' -TimeoutSec 20
    Check 'master hub healthy' ($h.ok -eq $true) ('node=' + $h.node_label)
    $h2 = Invoke-RestMethod -Uri 'http://127.0.0.1:8796/health' -TimeoutSec 20
    Check 'fed hub healthy' ($h2.ok -eq $true) ''

    $inst = (Invoke-RestMethod -Uri 'http://127.0.0.1:8796/v1/instruments' -Headers $hf -TimeoutSec 60).instruments
    $ids = @($inst | ForEach-Object { $_.id })
    Check 'fed lists the remote instrument as <remote>:<id>' ($ids -contains 'astation:hp3458a') ($ids -join ',')
    $r = $inst | Where-Object { $_.id -eq 'astation:hp3458a' } | Select-Object -First 1
    Check 'badge comes from the remote source' ($r.badge -eq 'TS-ASTATION') ('badge=' + $r.badge)
    Check 'capability table is complete (11 operations)' (@($r.operations).Count -eq 11) ('ops=' + @($r.operations).Count)

    $state = (Invoke-RestMethod -Uri 'http://127.0.0.1:8796/v1/instruments/astation:hp3458a/state' -Headers $hf -TimeoutSec 90).state
    Check 'identity read through the chain' ($state.id.value -match '3458A') ('id=' + $state.id.value)
    Check 'connection reported ok through the chain' ($state.connection.value -eq 'ok') ('connection=' + $state.connection.value)
    Check 'fields are aligned (function is a name, not the previous field)' ($state.function.value -match '^(DCV|ACV|DCI|OHM|OHMF)$') ('function=' + $state.function.value + ' nplc=' + $state.nplc.value + ' range=' + $state.range.value)
    $tarmBefore = $state.tarm.value

    $body = @{ instrument = 'astation:hp3458a'; resource = 'instrument'; mode = 'exclusive'; purpose = 'federation acceptance'; ttl_seconds = 120 } | ConvertTo-Json
    $lease = Invoke-RestMethod -Uri 'http://127.0.0.1:8796/v1/leases' -Method Post -Headers $hf -ContentType 'application/json' -Body $body -TimeoutSec 60
    Check 'lease id carries the remote prefix' ($lease.id -like 'astation:*') ('lease=' + $lease.id)
    $up = $lease.id.Substring('astation:'.Length)
    $masterLeases = (Invoke-RestMethod -Uri 'http://127.0.0.1:8795/v1/leases' -Headers $hm -TimeoutSec 30).leases
    $onMaster = @($masterLeases | Where-Object { $_.id -eq $up })
    Check 'lease exists on the master (exclusive right lives there)' ($onMaster.Count -eq 1) ('owner=' + ($onMaster | Select-Object -First 1).owner)

    $opBody = @{ arguments = @{}; request_id = [guid]::NewGuid().ToString(); lease_id = $lease.id; fencing_token = $lease.fencing_token; source = 'human' } | ConvertTo-Json -Depth 4
    $res = Invoke-RestMethod -Uri 'http://127.0.0.1:8796/v1/instruments/astation:hp3458a/operations/read' -Method Post -Headers $hf -ContentType 'application/json' -Body $opBody -TimeoutSec 180
    $reading = $res.result.reading
    Check 'reading obtained through the chain' ($null -ne $reading) ('reading=' + $reading + ' V')

    $after = (Invoke-RestMethod -Uri 'http://127.0.0.1:8796/v1/instruments/astation:hp3458a/state' -Headers $hf -TimeoutSec 90).state
    Check 'TARM unchanged after the read' ($after.tarm.value -eq $tarmBefore) ('tarm ' + $tarmBefore + ' -> ' + $after.tarm.value)
    $drift = @()
    foreach ($k in 'function', 'range', 'nplc', 'azero', 'trigger', 'tarm', 'nrdgs', 'oformat', 'mformat') {
        $b = $state.$k.value; $a = $after.$k.value
        if ("$b" -ne "$a") { $drift += ($k + ': ' + $b + ' -> ' + $a) }
    }
    Check 'no configuration drift' ($drift.Count -eq 0) ($drift -join '; ')

    Invoke-RestMethod -Uri ('http://127.0.0.1:8796/v1/leases/' + $lease.id + '/release') -Method Post -Headers $hf -ContentType 'application/json' -Body '{"reason":"acceptance"}' -TimeoutSec 30 | Out-Null
    $masterLeases2 = (Invoke-RestMethod -Uri 'http://127.0.0.1:8795/v1/leases' -Headers $hm -TimeoutSec 30).leases
    Check 'lease released on the master too' (@($masterLeases2 | Where-Object { $_.id -eq $up }).Count -eq 0) ''
}
catch {
    Check 'no exception during the run' $false $_.Exception.Message
}
finally {
    Write-Output '== stop both hubs =='
    foreach ($p in @($pf, $pm)) {
        if ($p -and -not $p.HasExited) { Stop-Process -Id $p.Id -Force -ErrorAction SilentlyContinue; Write-Output ('  stopped pid ' + $p.Id) }
    }
}

Write-Output ''
Write-Output ('RESULT: ' + $script:passes + ' passed / ' + $script:fails + ' failed')
if ($script:fails -gt 0) { exit 1 }
