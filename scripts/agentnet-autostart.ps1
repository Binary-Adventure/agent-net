param(
    [string]$Action = 'install',
    [string]$Exe = '',
    [string]$Config = ''
)

$ErrorActionPreference = 'Stop'
$TaskName = 'agentnet'
$AppDir = Join-Path $env:LOCALAPPDATA 'agentnet'
$installedExe = Join-Path $AppDir 'agentnet.exe'
$startScript = Join-Path $AppDir 'start-agentnet.ps1'
$startVbs = Join-Path $AppDir 'start-agentnet.vbs'

switch ($Action.ToLower()) {
    'install' {
        if (-not (Test-Path -LiteralPath $Exe)) { throw "exe not found: $Exe" }
        if (-not (Test-Path -LiteralPath $Config)) { throw "config not found: $Config; run setup first" }
        New-Item -ItemType Directory -Force -Path $AppDir | Out-Null
        $srcPath = (Resolve-Path -LiteralPath $Exe).Path
        if (-not (Test-Path -LiteralPath $installedExe) -or ($srcPath -ine $installedExe)) {
            Copy-Item -LiteralPath $Exe -Destination $installedExe -Force
        }
        $log = Join-Path $AppDir 'agentnet.log'
        $lines = @(
            "`$exe = '$installedExe'",
            "`$cfg = '$Config'",
            "`$log = '$log'",
            "Start-Process -FilePath `$exe -ArgumentList @('run', '-c', `$cfg) -WindowStyle Hidden -RedirectStandardError `$log"
        )
        $utf8 = New-Object System.Text.UTF8Encoding($false)
        [System.IO.File]::WriteAllText($startScript, ($lines -join [Environment]::NewLine) + [Environment]::NewLine, $utf8)
        # wscript.exe is a GUI-subsystem launcher, so the task starts PowerShell hidden without a console flash.
        $vbs = @(
            'Set sh = CreateObject("WScript.Shell")',
            ('code = sh.Run("powershell.exe -NoProfile -NonInteractive -WindowStyle Hidden -ExecutionPolicy Bypass -File ""' + $startScript + '""", 0, True)'),
            'WScript.Quit code'
        ) -join "`r`n"
        [System.IO.File]::WriteAllText($startVbs, $vbs + "`r`n", $utf8)
        $wscript = Join-Path $env:SystemRoot 'System32\wscript.exe'
        $taskAction = New-ScheduledTaskAction -Execute $wscript -Argument ('//B //Nologo "' + $startVbs + '"')
        $user = "$env:USERDOMAIN\$env:USERNAME"
        $trigger = New-ScheduledTaskTrigger -AtLogOn -User $user
        $settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1)
        Register-ScheduledTask -TaskName $TaskName -Action $taskAction -Trigger $trigger -Settings $settings -Description 'agent-net daemon' -Force | Out-Null
        Write-Output "autostart installed: task '$TaskName' runs at logon silently"
        Write-Output "installed exe: $installedExe"
        Write-Output "launcher: $startVbs"
        Write-Output "log: $log"
        Write-Output "start now without relogon: schtasks /Run /TN $TaskName"
    }
    'remove' {
        try {
            Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false -ErrorAction Stop
            Write-Output "autostart removed: task '$TaskName'"
        } catch {
            Write-Output "autostart task '$TaskName' not found"
        }
    }
    'status' {
        $task = Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
        if (-not $task) {
            Write-Output "autostart: task '$TaskName' not installed"
            exit 1
        }
        $info = Get-ScheduledTaskInfo -TaskName $TaskName
        Write-Output "task: $($task.TaskName) state=$($task.State)"
        Write-Output "last_run=$($info.LastRunTime) last_result=$($info.LastTaskResult) next_run=$($info.NextRunTime)"
        Write-Output "action: $($task.Actions[0].Execute) $($task.Actions[0].Arguments)"
    }
    default {
        Write-Output "unknown action: $Action (use install|remove|status)"
        exit 2
    }
}
