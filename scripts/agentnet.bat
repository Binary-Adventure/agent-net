@echo off
setlocal EnableExtensions
set "EXE=%~dp0agentnet.exe"
set "APPDIR=%LOCALAPPDATA%\agentnet"
set "CFG=%APPDIR%\config.json"
set "CMD=%~1"
if /I "%CMD%"=="setup" goto setup
if /I "%CMD%"=="trust" goto trust
if /I "%CMD%"=="run" goto run
if /I "%CMD%"=="ping" goto ping
if /I "%CMD%"=="send" goto send
if /I "%CMD%"=="wait" goto wait
if /I "%CMD%"=="info" goto info
if /I "%CMD%"=="autostart" goto autostart
if /I "%CMD%"=="relay-autostart" goto relayautostart
if /I "%CMD%"=="autoupdate" goto autoupdate
goto usage

:setup
if "%~2"=="" goto usage
if "%~3"=="" goto usage
if not exist "%APPDIR%" mkdir "%APPDIR%"
if not exist "%CFG%" (
  powershell -NoProfile -Command "$dir = Join-Path $env:LOCALAPPDATA 'agentnet'; $cfg = [ordered]@{ name = '%~2'; listen = '%~3:7420'; local_api = '127.0.0.1:7422'; data_dir = (Join-Path $dir 'data'); wait_max_s = 120; peers = @() }; $json = $cfg | ConvertTo-Json -Depth 6; [System.IO.File]::WriteAllText((Join-Path $dir 'config.json'), $json, (New-Object System.Text.UTF8Encoding($false)))"
  if errorlevel 1 (
    echo setup: failed to create config
    exit /b 1
  )
) else (
  echo setup: config already exists: "%CFG%"
)
"%EXE%" init -c "%CFG%"
if errorlevel 1 echo [i] init failed or identity already exists
"%EXE%" info -c "%CFG%"
exit /b %errorlevel%

:trust
if "%~4"=="" goto usage
"%EXE%" trust -c "%CFG%" "%~2" "%~3" "%~4:7420"
if errorlevel 1 exit /b 1
"%EXE%" info -c "%CFG%"
exit /b %errorlevel%

:info
if not exist "%CFG%" goto noconfig
"%EXE%" info -c "%CFG%"
exit /b %errorlevel%

:run
if not exist "%CFG%" goto noconfig
"%EXE%" run -c "%CFG%"
exit /b %errorlevel%

:ping
if not exist "%CFG%" goto noconfig
if "%~2"=="" goto usage
"%EXE%" send -c "%CFG%" --to "%~2" -method sys.ping
exit /b %errorlevel%

:send
if not exist "%CFG%" goto noconfig
if "%~3"=="" goto usage
set "PEER=%~2"
set "TEXT=%~3"
shift
shift
shift
:send_loop
if "%~1"=="" goto send_go
set "TEXT=%TEXT% %~1"
shift
goto send_loop
:send_go
"%EXE%" send -c "%CFG%" --to "%PEER%" "%TEXT%"
exit /b %errorlevel%

:wait
if not exist "%CFG%" goto noconfig
set "TMO=%~2"
if "%TMO%"=="" set "TMO=60"
"%EXE%" wait -c "%CFG%" -timeout %TMO% -max 10
exit /b %errorlevel%

:autostart
set "ACT=%~2"
if "%ACT%"=="" set "ACT=install"
if not exist "%~dp0agentnet-autostart.ps1" (
  echo autostart: agentnet-autostart.ps1 is missing next to agentnet.bat
  exit /b 1
)
powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0agentnet-autostart.ps1" -Action "%ACT%" -Exe "%~dp0agentnet.exe" -Config "%CFG%"
exit /b %errorlevel%

:relayautostart
set "ACT=%~2"
if "%ACT%"=="" set "ACT=install"
if not exist "%~dp0agentnet-relay-autostart.ps1" (
  echo relay-autostart: agentnet-relay-autostart.ps1 is missing next to agentnet.bat
  exit /b 1
)
powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0agentnet-relay-autostart.ps1" -Action "%ACT%" -Exe "%EXE%" -RelayConfig "%APPDIR%\relay.json"
exit /b %errorlevel%

:autoupdate
set "ACT=%~2"
if "%ACT%"=="" set "ACT=install"
if not exist "%~dp0agentnet-autoupdate.ps1" (
  echo autoupdate: agentnet-autoupdate.ps1 is missing next to agentnet.bat
  exit /b 1
)
powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0agentnet-autoupdate.ps1" -Action "%ACT%" -Exe "%~dp0agentnet.exe"
exit /b %errorlevel%

:noconfig
echo No config at "%CFG%". Run: agentnet.bat setup ^<name^> ^<lan-ip^>
exit /b 1

:usage
echo Usage:
echo   agentnet.bat setup ^<name^> ^<lan-ip^>
echo   agentnet.bat trust ^<peer-id^> ^<peer-name^> ^<peer-ip^>
echo   agentnet.bat info
echo   agentnet.bat run
echo   agentnet.bat ping ^<peer-name^>
echo   agentnet.bat send ^<peer-name^> ^<text...^>
echo   agentnet.bat wait [timeout-seconds]
echo   agentnet.bat autostart [install^|remove^|status]
echo   agentnet.bat relay-autostart [install^|remove^|status]
echo   agentnet.bat autoupdate [install^|remove^|status]
exit /b 2
