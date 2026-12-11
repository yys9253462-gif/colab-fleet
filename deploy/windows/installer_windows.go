// Package windowssetup 提供 Windows 云卡启动器随程序发布的安装脚本。
package windowssetup

import "embed"

//go:embed install-wsl2.ps1 install-wsl2-guest.sh wsl2-window.ps1
var Scripts embed.FS
