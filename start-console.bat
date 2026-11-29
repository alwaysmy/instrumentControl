@echo off
rem =====================================================================
rem  Instrument Console -- double-click launcher
rem
rem  This file is ASCII-only on purpose: cmd.exe parses .bat files with
rem  the OEM code page, so non-ASCII text here turns into mojibake.
rem
rem  Idempotent: if the console is already running it is NOT started a
rem  second time -- the panel is just opened. The window closes by
rem  itself after 1 second; it only stays open when something failed.
rem
rem  Exit code: 0 = console is up, 1 = failed.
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
    echo                    install it, or run: pwsh -File "%RUN_PS1%" start
    goto :failed
)

rem --- step 1: start the service (no-op when it is already running)
"%PWSH_EXE%" -NoProfile -ExecutionPolicy Bypass -File "%RUN_PS1%" start
if errorlevel 1 (
    echo.
    echo [instrument-console] start FAILED -- see the message above.
    goto :failed
)

rem --- step 2: open the panel in the default browser
"%PWSH_EXE%" -NoProfile -ExecutionPolicy Bypass -File "%RUN_PS1%" open
if errorlevel 1 (
    echo.
    echo [instrument-console] could not open the panel.
    goto :failed
)

timeout /t 1 >nul 2>nul
exit /b 0

:failed
echo.
pause
exit /b 1
