@echo off
rem Installs icebath from the Command Prompt: runs install.ps1 with Windows PowerShell and every option given here, the one beside this
rem file when there is one, else the one of the site, which is downloaded to the temporary folder first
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
echo  The installer of icebath could not be downloaded from https://icebath.app.
echo  Check the network of this computer, then run this again, or run in PowerShell:
echo    irm https://icebath.app ^| iex
echo.
endlocal & exit /b 1

:failed
echo.
echo  icebath was not installed; what went wrong is said above.
echo.
endlocal & exit /b %ICEBATH_CODE%
