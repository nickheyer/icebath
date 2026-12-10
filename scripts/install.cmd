@echo off
rem Installs icebath via Windows PowerShell using a local install.ps1 if present, or downloading it from https://icebath.app.
setlocal
set "ICEBATH_INSTALLER=%~dp0install.ps1"
if exist "%ICEBATH_INSTALLER%" goto run
set "ICEBATH_INSTALLER=%TEMP%\icebath-install-%RANDOM%%RANDOM%.ps1"
powershell -NoProfile -ExecutionPolicy Bypass -Command "$ErrorActionPreference = 'Stop'; [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12; Invoke-WebRequest -UseBasicParsing -Uri 'https://icebath.app/install.ps1' -OutFile $env:ICEBATH_INSTALLER"
if errorlevel 1 goto unreached
set "ICEBATH_DOWNLOADED=1"

:run
powershell -NoProfile -ExecutionPolicy Bypass -File "%ICEBATH_INSTALLER%" %*
set "ICEBATH_CODE=%ERRORLEVEL%"
if defined ICEBATH_DOWNLOADED del /q "%ICEBATH_INSTALLER%" >nul 2>&1
if not "%ICEBATH_CODE%"=="0" goto failed
endlocal & exit /b 0

:unreached
echo.
echo  Failed to download the icebath installer from https://icebath.app.
echo  Check your internet connection and retry, or run in PowerShell:
echo    irm https://icebath.app ^| iex
echo.
endlocal & exit /b 1

:failed
echo.
echo  icebath installation failed (see details above).
echo.
endlocal & exit /b %ICEBATH_CODE%
