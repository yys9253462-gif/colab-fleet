package main

import (
	"context"

	"errors"
	"flag"
	"fmt"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/app"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	windowssetup "github.com/yys9253462-gif/colab-nexus-v2/deploy/windows"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"golang.org/x/sys/windows"
)

const desktopCLIUsage = "  desktop               在本机启动 Windows 桌面版并打开浏览器（可加 --no-browser）\n  desktop-wsl2          安装或打开 WSL2 云卡面板（--gui 图形窗口，--check 仅检查环境）\n"

func launchedFromExplorer() bool {
	parent, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(os.Getppid()))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(parent)
	buf := make([]uint16, 32768)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(parent, 0, &buf[0], &size); err != nil {
		return false
	}
	return strings.EqualFold(filepath.Base(windows.UTF16ToString(buf[:size])), "explorer.exe")
}

func handleDesktopLaunch(args []string) (bool, error) {
	if len(args) > 0 && args[0] == "desktop-wsl2" {
		return true, windowssetup.Run(args[1:], false)
	}
	if isWSL2Launcher(os.Args[0]) && (len(args) == 0 || strings.HasPrefix(args[0], "-")) {
		return true, windowssetup.Run(args, true)
	}
	if len(args) > 0 && args[0] == "desktop-apply-update" {
		return true, app.ApplyDesktopUpdate(args[1:])
	}
	doubleClick := len(args) == 0 && launchedFromExplorer()
	// 下载栏也能直接启动发行文件，其父进程可能是浏览器。
	releaseDefault := len(args) == 0 && strings.EqualFold(filepath.Base(os.Args[0]), "colab-nexus-v2-windows-amd64.exe")
	if !doubleClick && !releaseDefault {
		if len(args) == 0 || args[0] != "desktop" {
			return false, nil
		}
		args = args[1:]
	}
	fs := flag.NewFlagSet("desktop", flag.ContinueOnError)
	noBrowser := fs.Bool("no-browser", false, "在控制台显示地址，手动打开浏览器")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return true, nil
		}
		return true, err
	}
	if fs.NArg() > 0 {
		return true, errors.New("用法：colab-nexus desktop [--no-browser]")
	}
	err := runDesktop(*noBrowser)
	if err != nil && doubleClick {
		msg, _ := windows.UTF16PtrFromString(err.Error())
		title, _ := windows.UTF16PtrFromString("星穹算力台")
		_, _ = windows.MessageBox(0, msg, title, windows.MB_OK|windows.MB_ICONERROR)
	}
	return true, err
}

func runDesktop(noBrowser bool) error {
	dataDir := os.Getenv("COLAB_NEXUS_DATA_DIR")
	if dataDir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return fmt.Errorf("获取本机用户目录失败：%w", err)
		}
		dataDir = filepath.Join(base, "ColabNexus", "data")
	}
	dataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return fmt.Errorf("创建桌面数据目录失败：%w", err)
	}
	// 先切换到用户自己的目录，避免从下载目录或解压目录加载配置。
	if err := os.Chdir(dataDir); err != nil {
		return err
	}
	if err := os.Setenv("COLAB_NEXUS_DATA_DIR", dataDir); err != nil {
		return err
	}
	lock, err := os.OpenFile("desktop.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	err = windows.LockFileEx(windows.Handle(lock.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped))
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return fmt.Errorf("该数据目录已有桌面版正在运行，请使用原窗口中显示的网址。数据目录：%s", dataDir)
	}
	if err != nil {
		return fmt.Errorf("锁定桌面数据目录失败：%w", err)
	}

	settings := core.LoadSettings()
	settings.Host, settings.Role = "127.0.0.1", core.RoleAll
	settings.DBPath = filepath.Join(dataDir, "nexus_v2.db")
	// 旧桌面库可能仅靠进程环境维持演练模式，升级时应沿用它的配置。
	if settings.Mode == core.ModeSimulation {
		info, statErr := os.Stat(settings.DBPath)
		switch {
		case errors.Is(statErr, os.ErrNotExist), statErr == nil && info.Size() == 0:
			return errors.New("桌面版首次安装使用真实模式，但当前 COLAB_NEXUS_MODE 为 simulation。请将 COLAB_NEXUS_MODE 设为 live，然后重新打开启动程序。")
		case statErr != nil:
			return fmt.Errorf("无法检查桌面数据库 %s：%w", settings.DBPath, statErr)
		}
	}
	settings.DatabaseURL, settings.RedisURL = "", ""
	settings.PublicBaseURL, settings.RootPath = "", ""
	settings.TrustProxyHeaders = false
	listener, err := desktopListener(settings.Port, os.Getenv("COLAB_NEXUS_PORT") == "")
	if err != nil {
		return fmt.Errorf("监听本机端口失败：%w", err)
	}
	settings.Port = listener.Addr().(*net.TCPAddr).Port
	if err := os.WriteFile("desktop.port", []byte(strconv.Itoa(settings.Port)), 0600); err != nil {
		listener.Close()
		return fmt.Errorf("保存桌面端口失败：%w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings.RequestDesktopShutdown = cancel
	return serveOnListener(ctx, settings, listener, func() {
		url := "http://" + listener.Addr().String() + "/"
		log.Printf("请在本机打开 %s  首次使用请设置管理员口令。数据目录：%s；按 Ctrl+C 退出。", url, dataDir)
		if !noBrowser {
			watchDesktopCloudShortcut()
			target, _ := windows.UTF16PtrFromString(url)
			if err := windows.ShellExecute(0, nil, target, nil, nil, windows.SW_SHOWNORMAL); err != nil {
				log.Printf("打开默认浏览器失败，请手动打开 %s", url)
			}
		}
	})
}

func desktopListener(preferred int, useSavedPort bool) (net.Listener, error) {
	if useSavedPort {
		// 浏览器按来源保存设置；重启后尽量沿用上次实际分配的端口。
		if raw, err := os.ReadFile("desktop.port"); err == nil {
			if port, err := strconv.Atoi(string(raw)); err == nil && port >= 1 && port <= 65535 {
				preferred = port
			}
		}
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(preferred))
	listener, err := net.Listen("tcp4", addr)
	if err != nil && (errors.Is(err, windows.WSAEADDRINUSE) || errors.Is(err, windows.WSAEACCES)) {
		log.Printf("本机端口 %d 已被占用或保留，正在分配空闲端口。", preferred)
		return net.Listen("tcp4", "127.0.0.1:0")
	}
	return listener, err
}
