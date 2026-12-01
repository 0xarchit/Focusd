@echo off
setlocal

powershell.exe -NoProfile -File "%~dp0scripts\build-windows.ps1" -Installer
if errorlevel 1 exit /b %errorlevel%

echo Build complete.
exit /b 0
