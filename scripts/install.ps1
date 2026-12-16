param(
    [string]$Version = '',
    [string]$InstallDir = '',
    [string]$AssetPath = '',
    [string]$SumsPath = '',
    [switch]$NoPath
)

$ErrorActionPreference = 'Stop'
$repo = 'Binary-Adventure/agent-net'
$zipName = 'agentnet-windows-amd64.zip'
if (-not $InstallDir) { $InstallDir = Join-Path $env:LOCALAPPDATA 'agentnet' }
if ($AssetPath -and -not $SumsPath) { throw 'AssetPath requires SumsPath too' }
$tmp = Join-Path ([IO.Path]::GetTempPath()) ('agentnet-install-' + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Force -Path $tmp, $InstallDir | Out-Null
try {
    $zipPath = Join-Path $tmp $zipName
    $sumsFile = Join-Path $tmp 'SHA256SUMS'
    if ($AssetPath) {
        Copy-Item -LiteralPath $AssetPath -Destination $zipPath -Force
        Copy-Item -LiteralPath $SumsPath -Destination $sumsFile -Force
    } else {
        $base = if ($Version) { "https://github.com/$repo/releases/download/$Version" } else { "https://github.com/$repo/releases/latest/download" }
        Write-Host "downloading $base/$zipName"
        Invoke-WebRequest -UseBasicParsing -Uri "$base/$zipName" -OutFile $zipPath
        Invoke-WebRequest -UseBasicParsing -Uri "$base/SHA256SUMS" -OutFile $sumsFile
    }
    $expected = $null
    foreach ($line in Get-Content -LiteralPath $sumsFile) {
        $parts = ($line.Trim() -split '\s+')
        if ($parts.Length -ge 2 -and ($parts[1] -replace '^\*', '') -eq $zipName) {
            $expected = $parts[0].ToLowerInvariant()
            break
        }
    }
    if (-not $expected) { throw "SHA256SUMS has no entry for $zipName" }
    $actual = (Get-FileHash -LiteralPath $zipPath -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($actual -ne $expected) { throw "sha256 mismatch for ${zipName}: expected $expected, got $actual" }
    $extract = Join-Path $tmp 'pkg'
    Expand-Archive -LiteralPath $zipPath -DestinationPath $extract -Force
    Copy-Item -Path (Join-Path $extract '*') -Destination $InstallDir -Recurse -Force
    $exe = Join-Path $InstallDir 'agentnet.exe'
    if (-not (Test-Path -LiteralPath $exe)) { throw "agentnet.exe missing after extraction" }
    if (-not $NoPath) {
        $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
        $parts = @()
        if ($userPath) { $parts = @($userPath -split ';' | Where-Object { $_.Trim() -ne '' }) }
        $exists = $false
        foreach ($old in $parts) {
            if ($old.TrimEnd('\') -ieq $InstallDir.TrimEnd('\')) { $exists = $true; break }
        }
        if (-not $exists) {
            $parts += $InstallDir
            [Environment]::SetEnvironmentVariable('Path', ($parts -join ';'), 'User')
            Write-Host "added to user PATH: $InstallDir"
        }
    }
    $ver = & $exe version 2>$null
    Write-Host "installed $ver to $InstallDir"
    Write-Host "open a new terminal to pick up PATH; next: agentnet join <invite> (creates config) or agentnet info -c <config.json>"
} finally {
    Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue
}
