$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
Push-Location $root
try {
    if (-not (Get-Command go -ErrorAction SilentlyContinue)) {
        $goBin = Join-Path $env:LOCALAPPDATA "Programs\go\bin"
        if (Test-Path (Join-Path $goBin "go.exe")) {
            $env:Path = "$goBin;$env:Path"
        } else {
            throw "go.exe not found"
        }
    }
    New-Item -ItemType Directory -Force -Path dist | Out-Null
    Copy-Item scripts\agentnet.bat, scripts\agentnet-autostart.ps1, scripts\agentnet-relay-autostart.ps1, scripts\agentnet-autoupdate.ps1, scripts\add-paths.bat, scripts\configure-b.bat, scripts\configure-b.ps1 dist\ -Force
    go build -trimpath -ldflags "-s -w" -o dist\agentnet.exe .\cmd\agentnet
    if ($LASTEXITCODE -ne 0) { throw "go build failed" }
    Remove-Item dist\agentnet-dist.zip -ErrorAction SilentlyContinue
    Compress-Archive -Path dist\agentnet.exe, dist\agentnet.bat, dist\agentnet-autostart.ps1, dist\agentnet-relay-autostart.ps1, dist\agentnet-autoupdate.ps1, dist\add-paths.bat, dist\configure-b.bat, dist\configure-b.ps1 -DestinationPath dist\agentnet-dist.zip
    $exe = Get-Item dist\agentnet.exe
    $zip = Get-Item dist\agentnet-dist.zip
    Write-Host "built $($exe.FullName) ($($exe.Length) bytes)"
    Write-Host "packed $($zip.FullName) ($($zip.Length) bytes)"
} finally {
    Pop-Location
}
