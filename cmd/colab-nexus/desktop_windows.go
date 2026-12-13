package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	windowssetup "github.com/yys9253462-gif/colab-nexus-v2/deploy/windows"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/app"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"golang.org/x/sys/windows"
)

const desktopCLIUsage = `
Windows 启动方式：
  无参数                 打开图形启动器，自动检查 WSL2 云卡环境
  --check                只检查 WSL2 环境
  desktop                打开原生自有主机面板（--no-browser 静默运行）
  desktop-wsl2           安装或打开 WSL2 云卡面板（--gui 图形窗口，--check 只检查环境）
`

func handleDesktopLaunch(args []string) (bool, error) {
	if len(args) > 0 {
		attachCommandConsole()
	}
	return dispatchDesktopLaunch(args, windowssetup.Run, startNativeDesktop, app.ApplyDesktopUpdate)
}

// 参数决定入口，不依赖浏览器、资源管理器或下载后的文件名。
func dispatchDesktopLaunch(args []string, setup func([]string, bool) error, native func(bool) error, update func([]string) error) (bool, error) {
	launch := func(options []string, graphical bool) (bool, error) {
		err := setup(options, graphical)
		if errors.Is(err, windowssetup.ErrNativeDesktop) {
			return true, native(false)
		}
		return true, err
	}
	if len(args) == 0 {
		return launch(nil, true)
	}
	switch args[0] {
	case "desktop-apply-update":
		return true, update(args[1:])
	case "desktop-wsl2":
		return launch(args[1:], false)
	case "--check", "-check", "--gui", "-gui":
		return launch(args, true)
	case "desktop":
	default:
		return false, nil
	}
	fs := flag.NewFlagSet("desktop", flag.ContinueOnError)
	noBrowser := fs.Bool("no-browser", false, "仅启动原生服务，不打开浏览器或图形窗口")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return true, nil
		}
		return true, err
	}
	if fs.NArg() > 0 {
		return true, errors.New("用法：colab-nexus desktop [--no-browser]")
	}
	return true, native(*noBrowser)
}

func startNativeDesktop(noBrowser bool) error {
	err := runDesktop(noBrowser)
	// 更新助手持有桌面更新锁期间，重复双击进程必须立刻静默退出释放程序映像锁，不能弹出阻塞对话框卡住文件替换。
	if err != nil && !noBrowser && !errors.Is(err, errDesktopUpdating) {
		msg, _ := windows.UTF16PtrFromString("无法打开自有主机面板。\n" + err.Error())
		title, _ := windows.UTF16PtrFromString("星穹算力台")
		_, _ = windows.MessageBox(0, msg, title, windows.MB_OK|windows.MB_ICONERROR|windows.MB_SETFOREGROUND)
	}
	return err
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
		if isDesktopUpdatingLock(lock) {
			log.Printf("桌面版正在安装更新，本次重复启动已立即避让退出。")
			return errDesktopUpdating
		}
		if noBrowser {
			return fmt.Errorf("该数据目录已有桌面版正在运行。数据目录：%s", dataDir)
		}
		return reopenNativeDesktop(lock)
	}
	if err != nil {
		return fmt.Errorf("锁定桌面数据目录失败：%w", err)
	}
	if _, err := lock.WriteAt([]byte(desktopStarting), 1); err != nil {
		return fmt.Errorf("保存桌面实例状态失败：%w", err)
	}
	defer lock.Truncate(0)

	settings := core.LoadSettings()
	if err := settings.ValidateRuntime(); err != nil {
		return err
	}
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
	var panelDone chan struct{}
	err = serveOnListener(ctx, settings, listener, func() {
		url := "http://" + listener.Addr().String() + "/"
		log.Printf("原生自有主机面板已启动 %s 数据目录：%s", url, dataDir)
		if err := saveDesktopInstance(ctx, lock, url); err != nil {
			log.Printf("无法记录桌面实例编号，重复打开可能受影响：%v", err)
		}
		if !noBrowser || os.Getenv("COLAB_NEXUS_NATIVE_RESUME") == "1" {
			panelDone = make(chan struct{})
			go func() {
				defer close(panelDone)
				windowssetup.ShowNativePanel(ctx, url, cancel, noBrowser)
			}()
		}
	})
	if panelDone != nil {
		// 服务异常退出时也要给状态窗口关闭及释放子进程的机会。
		cancel()
		select {
		case <-panelDone:
		case <-time.After(3 * time.Second):
		}
	}
	return err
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
