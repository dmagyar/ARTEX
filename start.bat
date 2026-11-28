@echo off
rem Switch the console to UTF-8, otherwise the text in this file is garbled on a GBK console.
chcp 65001 >nul 2>&1
rem ARTEX supervisor start script (Windows)
rem
rem Usage:
rem   start.bat                  run in the foreground (Ctrl-C stops it)
rem   start.bat -addr :9000      extra arguments passed through to artex verbatim
rem
rem It does one thing: run artex.exe, then decide whether to relaunch it from the exit code.
rem
rem   0      clean stop          -> leave the loop
rem   75     restart requested   -> rerun at once ("one-click update" or "rollback" clicked on the page)
rem   other  crash               -> rerun after a backoff (1->2->4... up to 60s)
rem
rem The download, SHA256 check and binary swap do not happen here; artex does all of it at startup
rem (the selfupdate package). The script stays deliberately simple; see the note at the top of start.sh.

setlocal enabledelayedexpansion
cd /d "%~dp0"

set "BIN=artex.exe"
if not exist "%BIN%" (
	echo [artex] executable not found: %BIN% 1>&2
	exit /b 1
)

set "RESTART_CODE=75"
set "MAX_DELAY=60"
set /a delay=1

:loop
"%BIN%" %*
set "code=!ERRORLEVEL!"

if "!code!"=="0" (
	echo [artex] exited normally
	exit /b 0
)

if "!code!"=="%RESTART_CODE%" (
	rem The update/rollback is staged: once rerun, artex finishes the swap at startup.
	echo [artex] restart requested (applying the new version)...
	set /a delay=1
	goto loop
)

echo [artex] exited abnormally ^(code=!code!^), restarting in !delay!s 1>&2
rem timeout fails on a redirected console, so fall back to ping (an N-second delay takes N+1 pings).
set /a pings=!delay!+1
ping -n !pings! 127.0.0.1 >nul 2>&1
set /a delay=!delay!*2
if !delay! gtr %MAX_DELAY% set /a delay=%MAX_DELAY%
goto loop
