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
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// DesktopUpdatingLockMarker 写入 desktop.lock 偏移 1 的 36 字节更新中占位标识，
// 让更新期间被用户顺手双击拉起的桌面实例立刻识别正在升级并迅速退出，避免抢锁或长时间占用程序映像。
const DesktopUpdatingLockMarker = "updating-0000-0000-0000-000000000000"

const (
	// 替换可执行文件的重试总时长设为 10 秒，覆盖旧版双击唤醒 5 秒轮询窗口与常见杀毒扫描占用期。
	desktopReplaceAttempts = 50
	desktopReplaceDelay    = 200 * time.Millisecond
)

// acquireDesktopUpdateLock 独占锁定数据目录的 desktop.lock 首字节并写入更新中标识，
// 返回可幂等调用的释放函数（先清空标识再关闭句柄释放文件锁）。
func acquireDesktopUpdateLock(data string, wait time.Duration) (func(), error) {
	lockPath := filepath.Join(data, "desktop.lock")
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		err = windows.LockFileEx(
			windows.Handle(lock.Fd()),
			windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
			0, 1, 0, new(windows.Overlapped),
		)
		if err == nil {
			break
		}
		if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) || time.Now().After(deadline) {
			_ = lock.Close()
			if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
				return nil, errors.New("另一个桌面实例仍在运行，已保留当前程序和数据")
			}
			return nil, err
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err = lock.WriteAt([]byte(DesktopUpdatingLockMarker), 1); err != nil {
		_ = lock.Truncate(0)
		_ = lock.Close()
		return nil, fmt.Errorf("写入桌面更新锁标识失败：%w", err)
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			_ = lock.Truncate(0)
			_ = lock.Close()
		})
	}
	return release, nil
}

// ApplyDesktopUpdate 由旧程序的备份副本执行。等桌面进程完全退出后再持有实例锁替换文件。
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
	if !strings.EqualFold(filepath.Dir(filepath.Dir(filepath.Dir(helper))), data) || !strings.EqualFold(filepath.Base(helper), "previous.exe") ||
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
	// 原进程退出后立刻独占持有 desktop.lock，全程保护摘要校验与程序替换，杜绝并发双击抢锁启动旧版。
	releaseLock, lockErr := acquireDesktopUpdateLock(data, 5*time.Second)
	if lockErr != nil {
		msg := "更新未能锁定数据目录：" + lockErr.Error()
		_ = state("failed", msg)
		return errors.New(msg)
	}
	defer releaseLock()
	err = applyDesktopCandidate(target, stage, want)
	// 替换完成或失败准备拉起目标进程前显式释放实例锁，让被拉起的桌面进程正常持锁启动。
	releaseLock()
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
	return renameDesktopFileWithRetry(from, to, desktopReplaceAttempts, desktopReplaceDelay)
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
	releaseLock, err := acquireDesktopUpdateLock(data, 300*time.Millisecond)
	if err != nil {
		return err
	}
	defer releaseLock()
	// 回滚顺序必须先验证数据库快照本身完整可用并准备恢复文件，再隔离坏库并恢复旧程序，
	// 防止快照异常时提前换回旧程序造成“旧程序 + 新库/坏库”撕裂，也确保当前坏库不会阻断快照恢复。
	dbPlan, err := prepareDesktopDatabaseRestore(data, filepath.Dir(helper))
	if err != nil {
		return err
	}
	defer dbPlan.cleanup()
	// 原程序副本即当前更新助手，先拷贝到目标卷临时文件，确保后续重命名具备原子性。
	rollback, err := os.CreateTemp(filepath.Dir(target), ".colab-fleet-*.rollback")
	if err != nil {
		return err
	}
	rollbackName := rollback.Name()
	defer os.Remove(rollbackName)
	if err = copyDesktopFileToHandle(helper, rollback); err != nil {
		return err
	}
	if err = dbPlan.apply(); err != nil {
		return err
	}
	if err = replaceDesktopFile(rollbackName, target); err != nil {
		return dbPlan.undoApplied(err)
	}
	dbPlan.finish()
	return nil
}
