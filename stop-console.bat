@echo off
rem =====================================================================
rem  Instrument Console -- stop the singleton service
rem
rem  ASCII-only on purpose (see start-console.bat).
rem  Idempotent: stopping a console that is not running is not an error.
rem  Only the pid recorded by run_console.ps1 is stopped -- processes are
rem  never matched by name.
rem
rem  Exit code: 0 = stopped or was not running, 1 = failed.
rem  Safe to run from any working directory.
rem =====================================================================

setlocal EnableExtensions

set "REPO_ROOT=%~dp0"
set "RUN_PS1=%REPO_ROOT%instrument_console\run_console.ps1"

if not exist "%RUN_PS1%" (
    echo [instrument-console] run_console.ps1 not found: %RUN_PS1%
    goto :failed
)

rem --- locate PowerShell 7: PATH first, then the standard install dir.
set "PWSH_EXE="
where pwsh.exe >nul 2>nul
if not errorlevel 1 set "PWSH_EXE=pwsh.exe"
if not defined PWSH_EXE if exist "%ProgramFiles%\PowerShell\7\pwsh.exe" set "PWSH_EXE=%ProgramFiles%\PowerShell\7\pwsh.exe"
if not defined PWSH_EXE (
    echo [instrument-console] PowerShell 7 pwsh.exe not found.
    goto :failed
)

"%PWSH_EXE%" -NoProfile -ExecutionPolicy Bypass -File "%RUN_PS1%" stop
if errorlevel 1 (
    echo.
    echo [instrument-console] stop FAILED -- see the message above.
    goto :failed
)

timeout /t 1 >nul 2>nul
exit /b 0

:failed
echo.
pause
exit /b 1
