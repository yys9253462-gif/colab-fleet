@echo off
setlocal
if not exist "%~dp0colab-nexus-v2-windows-amd64.exe" goto incomplete
start "" "%~dp0colab-nexus-v2-windows-amd64.exe"
exit /b %errorlevel%

:incomplete
chcp 65001 >nul
echo 找不到同目录的 colab-nexus-v2-windows-amd64.exe。
echo 请右键点击下载的 ZIP，选择「全部解压缩」，再双击压缩包里的 EXE。
pause
exit /b 1
