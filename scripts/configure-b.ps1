param(
    [string]$OpenCodeCmd = '',
    [switch]$NoRestart,
    [switch]$SkipValidate
)

$ErrorActionPreference = 'Stop'
$appDir = Join-Path $env:LOCALAPPDATA 'agentnet'
$cfgPath = Join-Path $appDir 'config.json'
$installedExe = Join-Path $appDir 'agentnet.exe'
$utf8 = New-Object System.Text.UTF8Encoding($false)

if (-not (Test-Path -LiteralPath $cfgPath)) { throw "config not found: $cfgPath" }
if (-not (Test-Path -LiteralPath $installedExe)) { throw "agentnet.exe not found: $installedExe" }

$cfg = Get-Content -LiteralPath $cfgPath -Raw | ConvertFrom-Json

function Normalize-Candidate([string]$p) {
    if (-not $p) { return $null }
    $p = $p.Trim().Trim('"')
    if (-not (Test-Path -LiteralPath $p)) { return $null }
    if ($p -match '(?i)\.(cmd|bat)$') {
        $sib = Join-Path (Split-Path -Parent $p) 'node_modules\@opencode\cli\bin\opencode.exe'
        if (Test-Path -LiteralPath $sib) { return $sib }
        return $null
    }
    if ($p -match '(?i)\.exe$') { return $p }
    return $null
}

function Test-OpenCodeCandidate([string]$p) {
    if ($SkipValidate) { return $true }
    try {
        $out = & $p api get /api/info 2>$null
        $line = ($out | Where-Object { $_ -is [string] -and $_ -like '{*' } | Select-Object -Last 1)
        if (-not $line) { return $false }
        $j = $line | ConvertFrom-Json
        return [bool]$j.version
    } catch {
        return $false
    }
}

function Resolve-OpenCodeCmd([string]$given) {
    $candidates = New-Object System.Collections.Generic.List[string]
    if ($given) {
        $n = Normalize-Candidate $given
        if (-not $n) { throw "given opencode path not usable: $given (need opencode.exe or opencode.cmd with sibling node_modules\@opencode\cli\bin\opencode.exe)" }
        $candidates.Add($n)
    }
    if ($cfg.opencode_cmd) {
        $n = Normalize-Candidate ([string]$cfg.opencode_cmd)
        if ($n) { $candidates.Add($n) }
    }
    Get-CimInstance Win32_Process -ErrorAction SilentlyContinue | Where-Object {
        $_.Name -match '^opencode' -and $_.ExecutablePath
    } | ForEach-Object { $candidates.Add($_.ExecutablePath) }
    foreach ($n in @('opencode.exe', 'opencode.cmd')) {
        $c = Get-Command $n -ErrorAction SilentlyContinue | Select-Object -First 1
        if ($c -and $c.Source) { $candidates.Add($c.Source) }
    }
    $dirs = @(
        (Join-Path $env:APPDATA 'npm'),
        (Join-Path $env:LOCALAPPDATA 'npm'),
        (Join-Path $env:LOCALAPPDATA 'Programs'),
        (Join-Path $env:LOCALAPPDATA 'Programs\opencode'),
        (Join-Path $env:LOCALAPPDATA 'Microsoft\WinGet\Links'),
        (Join-Path $env:USERPROFILE 'scoop\shims'),
        (Join-Path $env:USERPROFILE '.opencode\bin'),
        (Join-Path $env:USERPROFILE '.bun\bin')
    )
    foreach ($d in $dirs) {
        foreach ($n in @('opencode.exe', 'opencode.cmd')) {
            $p = Join-Path $d $n
            if (Test-Path -LiteralPath $p) { $candidates.Add($p) }
        }
    }
    $seen = @{}
    $tried = @()
    foreach ($raw in $candidates) {
        $p = Normalize-Candidate $raw
        if (-not $p) { continue }
        $key = $p.ToLowerInvariant()
        if ($seen.ContainsKey($key)) { continue }
        $seen[$key] = $true
        $tried += $p
        if (Test-OpenCodeCandidate $p) { return $p }
    }
    Write-Host 'Could not find a working OpenCode CLI automatically.'
    if ($tried.Count -gt 0) { Write-Host ("Tried: " + ($tried -join '; ')) }
    Write-Host 'Run: configure-b.bat "C:\path\to\opencode.exe" (or path to opencode.cmd)'
    return $null
}

$ocPath = Resolve-OpenCodeCmd $OpenCodeCmd
if (-not $ocPath) { exit 1 }
Write-Host "opencode_cmd = $ocPath"

$workspace = Join-Path $env:USERPROFILE 'Documents\.workspace'
if (-not (Test-Path -LiteralPath $workspace)) {
    Write-Host "warning: workspace_dir does not exist yet: $workspace"
}
$datasets = Join-Path $workspace '.datasets'

function Set-Prop($obj, $name, $value) {
    if ($obj.PSObject.Properties[$name]) { $obj.$name = $value }
    else { $obj | Add-Member -NotePropertyName $name -NotePropertyValue $value }
}

Set-Prop $cfg 'opencode_cmd' $ocPath
Set-Prop $cfg 'workspace_dir' $workspace
Set-Prop $cfg 'incoming_dir' (Join-Path $datasets '_incoming')
Set-Prop $cfg 'share_roots' @($datasets)
Set-Prop $cfg 'max_dataset_bytes' ([int64]21474836480)
Set-Prop $cfg 'sessions_file' (Join-Path $appDir 'sessions.json')
[System.IO.File]::WriteAllText($cfgPath, ($cfg | ConvertTo-Json -Depth 12), $utf8)
Write-Host "updated $cfgPath"

$mcpPath = Join-Path $env:USERPROFILE '.config\opencode\opencode.json'
if (Test-Path -LiteralPath $mcpPath) {
    try {
        $oc = Get-Content -LiteralPath $mcpPath -Raw | ConvertFrom-Json
        function Get-OrAddObj($obj, $name) {
            $prop = $obj.PSObject.Properties[$name]
            if ($prop -and $prop.Value) { return $prop.Value }
            $new = New-Object psobject
            if ($prop) { $obj.$name = $new } else { $obj | Add-Member -NotePropertyName $name -NotePropertyValue $new }
            return $new
        }
        $mcp = Get-OrAddObj $oc 'mcp'
        $servers = Get-OrAddObj $mcp 'servers'
        $server = [ordered]@{
            type     = 'local'
            command  = @($installedExe, 'mcp', '-c', $cfgPath)
            protocol = 'legacy'
        }
        if ($servers.PSObject.Properties['agentnet']) { $servers.agentnet = $server }
        else { $servers | Add-Member -NotePropertyName 'agentnet' -NotePropertyValue $server }
        [System.IO.File]::WriteAllText($mcpPath, ($oc | ConvertTo-Json -Depth 30), $utf8)
        Write-Host "updated $mcpPath (mcp.servers.agentnet)"
    } catch {
        Write-Host "warning: could not update ${mcpPath}: $($_.Exception.Message)"
    }
} else {
    Write-Host "warning: OpenCode config not found at $mcpPath; add mcp.servers.agentnet manually"
}

if ($NoRestart) {
    Write-Host 'done (NoRestart)'
    exit 0
}

Get-Process agentnet -ErrorAction SilentlyContinue | Stop-Process -Force
Start-Sleep -Milliseconds 500
& schtasks /Run /TN agentnet | Out-Null
Start-Sleep -Milliseconds 1600
$proc = Get-Process agentnet -ErrorAction SilentlyContinue
if (-not $proc) { throw 'agentnet daemon did not start' }
Write-Host "agentnet daemon running PID $($proc.Id)"

try {
    $ocOut = & $ocPath api get /api/session/active 2>$null
    $line = ($ocOut | Where-Object { $_ -is [string] -and $_ -like '{*' } | Select-Object -Last 1)
    if ($line) {
        $aj = $line | ConvertFrom-Json
        $sid = $null
        if ($aj.data -and $aj.data.PSObject.Properties) {
            $sid = ($aj.data.PSObject.Properties | Select-Object -First 1).Name
        }
        if ($sid) {
            $token = (Get-Content -LiteralPath (Join-Path $appDir 'data\local.token') -Raw).Trim()
            $body = @{ id = $sid } | ConvertTo-Json -Compress
            $res = Invoke-RestMethod -Uri 'http://127.0.0.1:7422/local/v1/call/session_open' -Method Post -Headers @{ Authorization = "Bearer $token" } -ContentType 'application/json' -Body $body
            Write-Host "adopted active session: $($res.session.name) ($($res.session.id)) open=$($res.session.open)"
        }
    }
} catch {
    Write-Host "note: could not adopt active session automatically: $($_.Exception.Message)"
}
Write-Host 'done'
