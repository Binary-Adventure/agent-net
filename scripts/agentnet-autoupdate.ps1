param(
    [string]$Action = 'install',
    [string]$Exe = '',
    [string]$Config = ''
)

$ErrorActionPreference = 'Stop'
$TaskName = 'agentnet-update'
$AppDir = Join-Path $env:LOCALAPPDATA 'agentnet'
$installedExe = Join-Path $AppDir 'agentnet.exe'
$runScript = Join-Path $AppDir 'run-update.ps1'
$runVbs = Join-Path $AppDir 'run-update.vbs'

switch ($Action.ToLower()) {
    'install' {
        if (-not $Exe) { $Exe = $installedExe }
        if (-not (Test-Path -LiteralPath $Exe)) { throw "exe not found: $Exe" }
        New-Item -ItemType Directory -Force -Path $AppDir | Out-Null
        $srcPath = (Resolve-Path -LiteralPath $Exe).Path
        $dstPath = $installedExe
        if (-not (Test-Path -LiteralPath $dstPath) -or ($srcPath -ine $dstPath)) {
            Copy-Item -LiteralPath $Exe -Destination $installedExe -Force
        }
        $log = Join-Path $AppDir 'update.log'
        $cfgPath = Join-Path $AppDir 'config.json'
        $utf8 = New-Object System.Text.UTF8Encoding($false)
        $lines = @(
            "`$exe = '$installedExe'",
            "`$cfg = '$cfgPath'",
            "`$log = '$log'",
            "& `$exe update -restart -c `$cfg *>> `$log"
        )
        [System.IO.File]::WriteAllText($runScript, ($lines -join [Environment]::NewLine) + [Environment]::NewLine, $utf8)
        # wscript.exe is a GUI-subsystem launcher, so the task starts PowerShell hidden without a console flash.
        $vbs = @(
            'Set sh = CreateObject("WScript.Shell")',
            ('code = sh.Run("powershell.exe -NoProfile -NonInteractive -WindowStyle Hidden -ExecutionPolicy Bypass -File ""' + $runScript + '""", 0, True)'),
            'WScript.Quit code'
        ) -join "`r`n"
        [System.IO.File]::WriteAllText($runVbs, $vbs + "`r`n", $utf8)
        $wscript = Join-Path $env:SystemRoot 'System32\wscript.exe'
        $taskAction = New-ScheduledTaskAction -Execute $wscript -Argument ('//B //Nologo "' + $runVbs + '"')
        $user = "$env:USERDOMAIN\$env:USERNAME"
        $t1 = New-ScheduledTaskTrigger -AtLogOn -User $user
        $t2 = New-ScheduledTaskTrigger -Daily -At 12:00
        $settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable -ExecutionTimeLimit (New-TimeSpan -Minutes 15)
        Register-ScheduledTask -TaskName $TaskName -Action $taskAction -Trigger @($t1, $t2) -Settings $settings -Description 'agent-net auto-update from GitHub releases' -Force | Out-Null
        Write-Output "autoupdate installed: task '$TaskName' runs at logon and daily 12:00 silently"
        Write-Output "launcher: $runVbs"
        Write-Output "log: $log"
    }
    'remove' {
        try {
            Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false -ErrorAction Stop
            Write-Output "autoupdate removed: task '$TaskName'"
        } catch {
            Write-Output "autoupdate task '$TaskName' not found"
        }
    }
    'status' {
        $task = Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
        if (-not $task) {
            Write-Output "autoupdate: task '$TaskName' not installed"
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
