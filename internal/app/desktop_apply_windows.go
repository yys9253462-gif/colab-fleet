package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// ApplyDesktopUpdate 由旧程序的备份副本执行。等桌面进程完全退出后再替换文件。
func ApplyDesktopUpdate(args []string) error {
	if windows.GetCurrentProcessToken().IsElevated() {
		return errors.New("桌面更新助手需要普通用户权限")
	}
	if len(args) != 6 {
		return errors.New("桌面更新助手仅支持面板发起的更新")
	}
	target, stage, tag, want := args[0], args[1], args[2], args[3]
	port, err := strconv.Atoi(args[4])
	if err != nil || port < 1 || port > 65535 {
		return errors.New("更新端口无效")
	}
	n, err := strconv.ParseUint(args[5], 10, 64)
	if err != nil || n == 0 {
		return errors.New("无法识别原桌面进程")
	}
	parent := windows.Handle(n)
	defer windows.CloseHandle(parent)
	helper, err := os.Executable()
	if err != nil {
		return err
	}
	data, err := os.Getwd()
	if err != nil {
		return err
	}
	if !strings.EqualFold(filepath.Dir(filepath.Dir(filepath.Dir(helper))), data) || filepath.Base(helper) != "previous.exe" ||
		!strings.EqualFold(filepath.Base(filepath.Dir(filepath.Dir(helper))), "desktop-updates") ||
		!filepath.IsAbs(target) || !filepath.IsAbs(stage) || !strings.EqualFold(filepath.Dir(target), filepath.Dir(stage)) ||
		!strings.HasPrefix(filepath.Base(stage), ".colab-fleet-") || !strings.HasSuffix(stage, ".new") || len(want) != 64 {
		return errors.New("更新文件位置不匹配")
	}
	state := func(status, msg string) error { return setDesktopProgress(data, tag, status, msg, 0) }
	wait, err := windows.WaitForSingleObject(parent, 60000)
	if err != nil || wait != windows.WAIT_OBJECT_0 {
		_ = state("failed", "原桌面进程尚未退出，已停止更换程序。")
		_ = os.Remove(stage)
		return errors.New("等待原进程退出失败")
	}
	defer os.Remove(stage)
	err = applyDesktopCandidate(target, stage, want)
	if err != nil {
		old, restartErr := startUpdatedDesktop(target, data, port)
		if restartErr == nil {
			restartErr = waitDesktopReady(port, core.Version, old)
			_ = old.Release()
		}
		msg := "更新未能替换程序：" + err.Error()
		if restartErr != nil {
			msg += "。请重新打开桌面版。"
		}
		_ = state("failed", msg)
		return errors.New(msg)
	}
	proc, err := startUpdatedDesktop(target, data, port)
	if err == nil {
		err = waitDesktopReady(port, tag, proc)
	}
	if err == nil {
		_ = proc.Release()
		return state("succeeded", "桌面版已更新并通过就绪检查。")
	}
	if proc != nil {
		_ = proc.Kill()
		_, _ = proc.Wait()
	}
	rollbackErr := restorePreviousDesktop(target, helper, data)
	if rollbackErr == nil {
		var old *os.Process
		old, rollbackErr = startUpdatedDesktop(target, data, port)
		if rollbackErr == nil {
			rollbackErr = waitDesktopReady(port, core.Version, old)
			_ = old.Release()
		}
	}
	msg := fmt.Sprintf("新版启动校验失败，旧程序和数据库备份在 %s。", filepath.Dir(helper))
	if rollbackErr != nil {
		msg += "旧版恢复未完成：" + rollbackErr.Error()
	} else {
		msg += "已恢复并启动原版本。"
	}
	_ = state("failed", msg)
	return errors.New(msg)
}

func applyDesktopCandidate(target, stage, want string) error {
	f, err := os.Open(stage)
	if err != nil {
		return err
	}
	sum := sha256.New()
	_, err = io.Copy(sum, f)
	_ = f.Close()
	if err != nil || hex.EncodeToString(sum.Sum(nil)) != want {
		return errors.New("待安装文件 SHA-256 已变化")
	}
	return replaceDesktopFile(stage, target)
}

func replaceDesktopFile(from, to string) error {
	var err error
	for attempt := 0; attempt < 20; attempt++ {
		if err = os.Rename(from, to); err == nil {
			return nil
		}
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return err
		}
		time.Sleep(200 * time.Millisecond)
	}
	return err
}

func updatedDesktopCommand(exe, data string, port int) *exec.Cmd {
	// 新版与回滚版本都要回到原生服务。无参数会切换到 WSL2 图形启动器。
	cmd := exec.Command(exe, "desktop", "--no-browser")
	cmd.Dir = data
	cmd.Env = append(cmd.Environ(), "COLAB_NEXUS_DATA_DIR="+data, "COLAB_NEXUS_PORT="+strconv.Itoa(port), "COLAB_NEXUS_NATIVE_RESUME=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd
}

func startUpdatedDesktop(exe, data string, port int) (*os.Process, error) {
	cmd := updatedDesktopCommand(exe, data, port)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd.Process, nil
}

func waitDesktopReady(port int, version string, proc *os.Process) error {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	base := "http://127.0.0.1:" + strconv.Itoa(port) + "/api/"
	client := &http.Client{Timeout: 1500 * time.Millisecond, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	get := func(path string, dest any) bool {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 16384)).Decode(dest) == nil
	}
	for ctx.Err() == nil {
		if processStart(proc.Pid) == 0 {
			return errors.New("新启动的桌面进程已退出")
		}
		var h struct{ Version, Status string }
		var r struct{ Ready bool }
		if get("health", &h) && h.Status == "ok" && (h.Version == version ||
			(canonicalPanelVersion(version) != "" && canonicalPanelVersion(h.Version) == canonicalPanelVersion(version))) && get("ready", &r) && r.Ready {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return errors.New("桌面版启动超时")
}

func restorePreviousDesktop(target, helper, data string) error {
	lock, err := os.OpenFile(filepath.Join(data, "desktop.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = windows.LockFileEx(windows.Handle(lock.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped)); err != nil {
		return errors.New("另一个桌面实例仍在运行，已保留当前程序和数据")
	}
	// 原程序副本也是当前助手，先拷贝到目标卷，再以重命名恢复。
	rollback, rollbackErr := os.CreateTemp(filepath.Dir(target), ".colab-fleet-*.rollback")
	if rollbackErr == nil {
		name := rollback.Name()
		_ = rollback.Close()
		_ = os.Remove(name)
		defer os.Remove(name)
		rollbackErr = copyDesktopFile(helper, name)
		if rollbackErr == nil {
			rollbackErr = replaceDesktopFile(name, target)
		}
	}
	if rollbackErr != nil {
		return rollbackErr
	}
	return restoreDesktopDatabase(data, filepath.Dir(helper))
}
