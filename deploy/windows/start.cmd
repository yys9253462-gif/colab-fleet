@echo off
setlocal
if not exist "%~dp0colab-nexus-v2-windows-amd64.exe" goto incomplete
"%~dp0colab-nexus-v2-windows-amd64.exe" desktop
set "desktopExit=%errorlevel%"
if not "%desktopExit%"=="0" pause
exit /b %desktopExit%

:incomplete
chcp 65001 >nul
echo 找不到同目录的 colab-nexus-v2-windows-amd64.exe。
echo 请右键点击下载的 ZIP，选择「全部解压缩」，再在解压后的文件夹里双击启动脚本。
pause
exit /b 1
