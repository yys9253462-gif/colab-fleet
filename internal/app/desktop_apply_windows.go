package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"golang.org/x/sys/windows"
)

// DesktopUpdatingLockMarker 写入 desktop.lock 偏移 1 的 36 字节更新中占位标识，
// 让更新期间被用户顺手双击拉起的桌面实例立刻识别正在升级并迅速退出，避免抢锁或长时间占用程序映像。
const DesktopUpdatingLockMarker = "updating-0000-0000-0000-000000000000"

// desktopStartingLockMarker 与桌面主入口约定的启动中占位标识一致，表示实例已持锁但尚未写入实际端口与实例编号。
const desktopStartingLockMarker = "00000000-0000-0000-0000-000000000000"

const (
	// 替换可执行文件的重试总时长设为 10 秒，覆盖旧版双击唤醒 5 秒轮询窗口与常见杀毒扫描占用期。
	desktopReplaceAttempts = 50
	desktopReplaceDelay    = 200 * time.Millisecond
)

var (
	// 回滚前抢占 desktop.lock 的等待上限，与更新前 5 秒等待窗口对齐，避免瞬时并发占锁打断可自愈回滚。
	desktopRollbackLockWait = 5 * time.Second
	// 等待新版或回滚版桌面就绪的超时上限。
	desktopReadyWaitTimeout = 45 * time.Second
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

func validDesktopUpgrade(current, tag string) bool {
	return officialPanelTag(tag) && comparePanelVersions(canonicalPanelVersion(current), tag) == "available"
}

func desktopHandoffConfirmed(handle windows.Handle) bool {
	result, err := windows.WaitForSingleObject(handle, 0)
	return err == nil && result == windows.WAIT_OBJECT_0
}

// ApplyDesktopUpdate 由旧程序的备份副本执行。等桌面进程完全退出后再持有实例锁替换文件。
func ApplyDesktopUpdate(args []string) error {
	if windows.GetCurrentProcessToken().IsElevated() {
		return errors.New("桌面更新助手需要普通用户权限")
	}
	if len(args) != 7 {
		return errors.New("桌面更新助手仅支持面板发起的更新")
	}
	target, stage, tag, want := args[0], args[1], args[2], args[3]
	if !validDesktopUpgrade(core.Version, tag) {
		return errors.New("只允许安装高于当前版本的正式发行版")
	}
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
	gateNumber, err := strconv.ParseUint(args[6], 10, 64)
	if err != nil || gateNumber == 0 || gateNumber == n {
		return errors.New("无法识别更新移交确认")
	}
	gate := windows.Handle(gateNumber)
	defer windows.CloseHandle(gate)
	helper, err := os.Executable()
	if err != nil {
		return err
	}
	data, err := os.Getwd()
	if err != nil {
		return err
	}
	helper, data, target, stage, trustedHelper, pathErr := validateDesktopUpdatePaths(helper, data, target, stage, want)
	if pathErr != nil {
		// 若已确认当前进程为合法数据目录下的更新助手，记录失败状态、清理暂存与未使用的整库快照，并解除抢卡挂起租约，
		// 避免原面板已关闭后状态卡死在 running、抢卡任务被迫干等租约超时或磁盘残留大体积文件。
		if trustedHelper {
			cleanupTrustedDesktopStage(target, stage)
			abortDesktopUpdateBeforeReplace(data, helper, tag, "更新文件位置不匹配，已取消替换。请重新打开桌面版。")
		}
		return pathErr
	}
	state := func(status, msg string) error { return setDesktopProgress(data, tag, status, msg, 0) }
	wait, err := windows.WaitForSingleObject(parent, 60000)
	if err != nil || wait != windows.WAIT_OBJECT_0 {
		_ = os.Remove(stage)
		abortDesktopUpdateBeforeReplace(data, helper, tag, "原桌面进程尚未退出，已停止更换程序。")
		return errors.New("等待原进程退出失败")
	}
	defer os.Remove(stage)
	if !desktopHandoffConfirmed(gate) {
		abortDesktopUpdateBeforeReplace(data, helper, tag, "未收到更新移交确认，已取消替换。")
		return errors.New("桌面更新未确认，已取消")
	}
	// 原进程退出后立刻独占持有 desktop.lock，全程保护摘要校验与程序替换，杜绝并发双击抢锁启动旧版。
	releaseLock, lockErr := acquireDesktopUpdateLock(data, 5*time.Second)
	if lockErr != nil {
		msg := "更新未能锁定数据目录：" + lockErr.Error()
		abortDesktopUpdateBeforeReplace(data, helper, tag, msg)
		return errors.New(msg)
	}
	defer releaseLock()
	err = applyDesktopCandidate(target, stage, want)
	// 替换完成或失败准备拉起目标进程前显式释放实例锁，让被拉起的桌面进程正常持锁启动。
	releaseLock()
	if err != nil {
		// 程序尚未发生替换，不再需要保留整库备份快照。
		cleanupDesktopBackupDatabase(helper)
		old, restartErr := startManagedDesktop(target, data, port)
		if restartErr == nil {
			restartErr = waitDesktopReady(data, port, core.Version, old.proc)
			if restartErr != nil {
				old.terminate()
			} else {
				old.release()
			}
		}
		approveDesktopSuspendedRaces(data)
		msg := "更新未能替换程序：" + err.Error()
		if restartErr != nil {
			msg += "。请重新打开桌面版。"
		}
		_ = state("failed", msg)
		return errors.New(msg)
	}
	managed, err := startManagedDesktop(target, data, port)
	if err == nil {
		err = waitDesktopReady(data, port, tag, managed.proc)
	}
	if err == nil {
		managed.release()
		approveDesktopSuspendedRaces(data)
		finalizeDesktopBackup(helper, tag)
		return state("succeeded", "桌面版已更新并通过就绪检查。")
	}
	managed.terminate()
	rollbackErr := restorePreviousDesktop(target, helper, data)
	if rollbackErr == nil {
		var old *desktopManagedProcess
		old, rollbackErr = startManagedDesktop(target, data, port)
		if rollbackErr == nil {
			rollbackErr = waitDesktopReady(data, port, core.Version, old.proc)
			if rollbackErr != nil {
				old.terminate()
			} else {
				old.release()
			}
		}
	}
	// 无论回滚或重启是否成功，均立即释放抢卡挂起租约，避免用户重新打开旧版后仍被锁死长达 5 分钟。
	approveDesktopSuspendedRaces(data)
	msg := fmt.Sprintf("新版启动校验失败，旧程序和数据库备份在 %s。", filepath.Dir(helper))
	if rollbackErr != nil {
		msg += "旧版恢复未完成：" + rollbackErr.Error()
	} else {
		msg += "已恢复并启动原版本。"
	}
	_ = state("failed", msg)
	return errors.New(msg)
}

// cleanupDesktopBackupDatabase 在程序未发生替换的早退/中止路径清理临时整库快照，避免备份目录残留数百 MB 副本。
func cleanupDesktopBackupDatabase(helper string) {
	if strings.TrimSpace(helper) == "" {
		return
	}
	_ = os.Remove(filepath.Join(filepath.Dir(helper), "nexus_v2.db"))
}

// abortDesktopUpdateBeforeReplace 统一处理程序尚未替换时的早退收口：解除抢卡挂起租约、清理临时整库快照并记录失败态。
func abortDesktopUpdateBeforeReplace(data, helper, tag, msg string) {
	approveDesktopSuspendedRaces(data)
	cleanupDesktopBackupDatabase(helper)
	_ = setDesktopProgress(data, tag, "failed", msg, 0)
}

func applyDesktopCandidate(target, stage, want string) error {
	stagePtr, err := windows.UTF16PtrFromString(stage)
	if err != nil {
		return err
	}
	// 仅授予 FILE_SHARE_READ 共享位打开暂存文件，阻止校验期间他方并发改写。
	h, err := windows.CreateFile(
		stagePtr,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(h), stage)
	info, statErr := f.Stat()
	if statErr != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return errors.New("待安装文件类型异常")
	}
	sum := sha256.New()
	_, err = io.Copy(sum, f)
	_ = f.Close()
	if err != nil || !strings.EqualFold(hex.EncodeToString(sum.Sum(nil)), want) {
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

// desktopManagedProcess 跟踪待校验的桌面进程及可选 Win32 作业对象（不启用关闭即杀，
// 从而在就绪成功时仅释放作业句柄不误杀健康进程，在启动失败时可一键回收整棵子进程树）。
type desktopManagedProcess struct {
	proc *os.Process
	job  windows.Handle
}

func (m *desktopManagedProcess) release() {
	if m == nil {
		return
	}
	if m.job != 0 {
		_ = windows.CloseHandle(m.job)
		m.job = 0
	}
	if m.proc != nil {
		_ = m.proc.Release()
		m.proc = nil
	}
}

func (m *desktopManagedProcess) terminate() {
	if m == nil {
		return
	}
	if m.job != 0 {
		_ = windows.TerminateJobObject(m.job, 1)
		_ = windows.CloseHandle(m.job)
		m.job = 0
	}
	if m.proc != nil {
		terminateDesktopProcess(m.proc)
		m.proc = nil
	}
}

func startManagedDesktop(exe, data string, port int) (*desktopManagedProcess, error) {
	proc, err := startUpdatedDesktop(exe, data, port)
	if err != nil {
		return nil, err
	}
	managed := &desktopManagedProcess{proc: proc}
	job, jobErr := windows.CreateJobObject(nil, nil)
	if jobErr == nil && job != 0 {
		hProc, openErr := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(proc.Pid))
		if openErr == nil {
			assignErr := windows.AssignProcessToJobObject(job, hProc)
			_ = windows.CloseHandle(hProc)
			if assignErr == nil {
				managed.job = job
			} else {
				_ = windows.CloseHandle(job)
			}
		} else {
			_ = windows.CloseHandle(job)
		}
	}
	return managed, nil
}

func startUpdatedDesktop(exe, data string, port int) (*os.Process, error) {
	cmd := updatedDesktopCommand(exe, data, port)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd.Process, nil
}

// windowsLongPath 使用系统长路径接口将 8.3 短路径还原为规范长路径。
func windowsLongPath(p string) string {
	src, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return p
	}
	buf := make([]uint16, max(len(p)+64, 260))
	for {
		n, err := windows.GetLongPathName(src, &buf[0], uint32(len(buf)))
		if err != nil || n == 0 {
			return p
		}
		if int(n) < len(buf) {
			return windows.UTF16ToString(buf[:n])
		}
		buf = make([]uint16, n+1)
	}
}

// windowsFinalPath 通过 Windows 内核 GetFinalPathNameByHandle 一次性解析 NTFS 目录联接（Junction）、
// 符号链接与 8.3 短路径，弥补 Go 标准库 filepath.EvalSymlinks 不展开挂载点/目录联接的缺口。
func windowsFinalPath(p string) (string, bool) {
	ptr, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return "", false
	}
	h, err := windows.CreateFile(
		ptr,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return "", false
	}
	defer windows.CloseHandle(h)
	// Win32 GetFinalPathNameByHandle 标志：FILE_NAME_NORMALIZED(0x0) | VOLUME_NAME_DOS(0x0) 返回规范化 DOS 长路径。
	const fileNameNormalizedDOS = 0
	buf := make([]uint16, max(len(p)+64, 260))
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), fileNameNormalizedDOS)
		if err != nil || n == 0 {
			return "", false
		}
		if int(n) < len(buf) {
			return stripWindowsExtendedPrefix(windows.UTF16ToString(buf[:n])), true
		}
		buf = make([]uint16, n+1)
	}
}

func stripWindowsExtendedPrefix(p string) string {
	if rest, ok := strings.CutPrefix(p, `\\?\UNC\`); ok {
		return `\\` + rest
	}
	if strings.HasPrefix(p, `\\?\`) && len(p) >= 6 && p[5] == ':' {
		return p[4:]
	}
	return p
}

// canonicalizeWindowsPath 解析 Windows 符号链接、目录联接（Junction）与 8.3 短路径，返回统一可比对的绝对长路径。
func canonicalizeWindowsPath(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("路径为空")
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", err
	}
	clean := filepath.Clean(abs)
	if finalPath, ok := windowsFinalPath(clean); ok {
		return filepath.Clean(finalPath), nil
	}
	// 目标文件尚未落地或临时不可见时，优先解析已存在的父目录（同样穿透目录联接与短路径），再拼回文件名。
	if dirFinal, ok := windowsFinalPath(filepath.Dir(clean)); ok {
		return filepath.Clean(filepath.Join(dirFinal, filepath.Base(clean))), nil
	}
	resolved, evalErr := filepath.EvalSymlinks(clean)
	if evalErr != nil {
		dirResolved, dirErr := filepath.EvalSymlinks(filepath.Dir(clean))
		if dirErr == nil {
			resolved = filepath.Join(dirResolved, filepath.Base(clean))
		} else {
			resolved = clean
		}
	}
	resolved = stripWindowsExtendedPrefix(windowsLongPath(filepath.Clean(resolved)))
	return filepath.Clean(resolved), nil
}

// validateDesktopUpdatePaths 对更新助手、数据目录、目标程序与暂存文件先做规范化，再执行严格位置归属校验。
// 返回的 trustedHelper 为 true 表示已确认助手位于合法数据目录的 desktop-updates/<备份目录>/previous.exe。
func validateDesktopUpdatePaths(helper, data, target, stage, want string) (normHelper, normData, normTarget, normStage string, trustedHelper bool, err error) {
	normHelper, err = canonicalizeWindowsPath(helper)
	if err != nil {
		return helper, data, target, stage, false, errors.New("更新文件位置不匹配")
	}
	normData, err = canonicalizeWindowsPath(data)
	if err != nil {
		return normHelper, data, target, stage, false, errors.New("更新文件位置不匹配")
	}
	trustedHelper = strings.EqualFold(filepath.Base(normHelper), "previous.exe") &&
		strings.EqualFold(filepath.Base(filepath.Dir(filepath.Dir(normHelper))), "desktop-updates") &&
		strings.EqualFold(filepath.Dir(filepath.Dir(filepath.Dir(normHelper))), normData)
	if !trustedHelper {
		return normHelper, normData, target, stage, false, errors.New("更新文件位置不匹配")
	}
	if !filepath.IsAbs(target) || !filepath.IsAbs(stage) {
		return normHelper, normData, target, stage, true, errors.New("更新文件位置不匹配")
	}
	normTarget, err = canonicalizeWindowsPath(target)
	if err != nil {
		return normHelper, normData, target, stage, true, errors.New("更新文件位置不匹配")
	}
	normStage, err = canonicalizeWindowsPath(stage)
	if err != nil {
		return normHelper, normData, normTarget, stage, true, errors.New("更新文件位置不匹配")
	}
	targetInfo, targetErr := os.Lstat(target)
	stageInfo, stageErr := os.Lstat(stage)
	if targetErr != nil || stageErr != nil || !targetInfo.Mode().IsRegular() || !stageInfo.Mode().IsRegular() ||
		!strings.EqualFold(filepath.Ext(normTarget), ".exe") || strings.EqualFold(normTarget, normStage) || os.SameFile(targetInfo, stageInfo) ||
		!strings.EqualFold(filepath.Dir(normTarget), filepath.Dir(normStage)) ||
		!strings.HasPrefix(filepath.Base(normStage), ".colab-fleet-") ||
		!strings.HasSuffix(normStage, ".new") || len(want) != 64 {
		return normHelper, normData, normTarget, normStage, true, errors.New("更新文件位置不匹配")
	}
	if _, hexErr := hex.DecodeString(want); hexErr != nil {
		return normHelper, normData, normTarget, normStage, true, errors.New("更新文件位置不匹配")
	}
	return normHelper, normData, normTarget, normStage, true, nil
}

// cleanupTrustedDesktopStage 仅清理经确认与目标程序同目录且命名符合暂存规则的 .new 文件，绝不删除任意外部路径。
func cleanupTrustedDesktopStage(target, stage string) {
	if !filepath.IsAbs(target) || !filepath.IsAbs(stage) {
		return
	}
	normTarget, err1 := canonicalizeWindowsPath(target)
	normStage, err2 := canonicalizeWindowsPath(stage)
	if err1 != nil || err2 != nil {
		return
	}
	info, err := os.Lstat(stage)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	if !strings.EqualFold(normTarget, normStage) && strings.EqualFold(filepath.Ext(normTarget), ".exe") && strings.EqualFold(filepath.Dir(normTarget), filepath.Dir(normStage)) &&
		strings.HasPrefix(filepath.Base(normStage), ".colab-fleet-") &&
		strings.HasSuffix(normStage, ".new") {
		_ = os.Remove(normStage)
	}
}

// terminateDesktopProcess 强制终止超时或校验失败的子进程及其整棵子进程树并回收句柄，杜绝遗留失控幽灵实例或孤儿窗口。
func terminateDesktopProcess(proc *os.Process) {
	if proc == nil {
		return
	}
	// 先通过系统自带 taskkill /T /F 在父进程消失前按整棵进程树清理子孙进程，再兜底 Kill + Wait 回收句柄。
	if proc.Pid > 0 {
		if sysDir, err := windows.GetSystemDirectory(); err == nil && strings.TrimSpace(sysDir) != "" {
			tkCtx, tkCancel := context.WithTimeout(context.Background(), 5*time.Second)
			tk := exec.CommandContext(tkCtx, filepath.Join(sysDir, "taskkill.exe"), "/PID", strconv.Itoa(proc.Pid), "/T", "/F")
			tk.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
			_ = tk.Run()
			tkCancel()
		}
	}
	_ = proc.Kill()
	_, _ = proc.Wait()
}

// readDesktopPortFile 读取数据目录中最新记录的本机端口，供动态端口回退时跟踪新版实际监听地址。
func readDesktopPortFile(data string) (int, bool) {
	if data == "" {
		return 0, false
	}
	raw, err := os.ReadFile(filepath.Join(data, "desktop.port"))
	if err != nil {
		return 0, false
	}
	text := strings.TrimSpace(string(raw))
	port, err := strconv.Atoi(text)
	if err != nil || port < 1 || port > 65535 || text != strconv.Itoa(port) {
		return 0, false
	}
	return port, true
}

// probeDesktopLockInstance 无创探测数据目录的 desktop.lock 是否已被启动后的桌面实例独占持有，
// 并返回偏移 1 记录的公开实例编号、是否为旧版无编号锁、或是否仍处于启动/更新过渡态。
func probeDesktopLockInstance(data string) (locked bool, instanceID string, legacy bool, transitioning bool) {
	lock, err := os.Open(filepath.Join(data, "desktop.lock"))
	if err != nil {
		return false, "", false, false
	}
	defer lock.Close()
	err = windows.LockFileEx(
		windows.Handle(lock.Fd()),
		windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, new(windows.Overlapped),
	)
	if err == nil {
		// 能够立即拿到共享锁说明当前没有桌面实例独占持锁。
		_ = windows.UnlockFileEx(windows.Handle(lock.Fd()), 0, 1, 0, new(windows.Overlapped))
		return false, "", false, false
	}
	if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, "", false, false
	}
	var stored [len(desktopStartingLockMarker)]byte
	n, readErr := lock.ReadAt(stored[:], 1)
	if n == 0 && errors.Is(readErr, io.EOF) {
		// 旧版未在锁文件偏移 1 写入实例编号，按兼容路径继续核验端口与启动时间。
		return true, "", true, false
	}
	if readErr != nil || n != len(stored) {
		return true, "", false, true
	}
	marker := string(stored[:])
	if marker == desktopStartingLockMarker || marker == DesktopUpdatingLockMarker {
		return true, "", false, true
	}
	if uuid.Validate(marker) != nil {
		return true, "", false, true
	}
	return true, marker, false, false
}

func waitDesktopReady(data string, port int, version string, proc *os.Process) error {
	return waitDesktopReadyWithTimeout(data, port, version, proc, desktopReadyWaitTimeout)
}

func waitDesktopReadyWithTimeout(data string, preferredPort int, version string, proc *os.Process, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = desktopReadyWaitTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	waitStart := time.Now()
	procCreated := processStart(proc.Pid)
	if procCreated == 0 {
		return errors.New("新启动的桌面进程已退出")
	}
	client := &http.Client{Timeout: 1500 * time.Millisecond, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	get := func(base, path string, dest any) bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		if err != nil {
			return false
		}
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 16384)).Decode(dest) == nil
	}
	pollTimer := time.NewTimer(250 * time.Millisecond)
	if !pollTimer.Stop() {
		select {
		case <-pollTimer.C:
		default:
		}
	}
	defer pollTimer.Stop()
	sleep := func() bool {
		pollTimer.Reset(250 * time.Millisecond)
		select {
		case <-ctx.Done():
			if !pollTimer.Stop() {
				select {
				case <-pollTimer.C:
				default:
				}
			}
			return false
		case <-pollTimer.C:
			return true
		}
	}
	for ctx.Err() == nil {
		if cur := processStart(proc.Pid); cur == 0 || cur != procCreated {
			return errors.New("新启动的桌面进程已退出")
		}
		probePort := preferredPort
		wantInstanceID := ""
		legacyLock := false
		if data != "" {
			locked, instID, legacy, transitioning := probeDesktopLockInstance(data)
			if !locked || transitioning {
				if !sleep() {
					break
				}
				continue
			}
			wantInstanceID, legacyLock = instID, legacy
			// 动态重读 desktop.port：新版若因端口占用或系统保留段回退随机空闲端口，可立刻跟踪新端口完成就绪校验。
			if dynamicPort, ok := readDesktopPortFile(data); ok {
				probePort = dynamicPort
			}
		}
		if probePort >= 1 && probePort <= 65535 {
			base := "http://127.0.0.1:" + strconv.Itoa(probePort) + "/api/"
			var h struct {
				Version    string    `json:"version"`
				Status     string    `json:"status"`
				InstanceID string    `json:"instance_id"`
				CheckedAt  time.Time `json:"checked_at"`
				UptimeSec  int64     `json:"uptime_sec"`
			}
			var r struct {
				Ready bool `json:"ready"`
			}
			versionOK := func(got string) bool {
				return got == version || (canonicalPanelVersion(version) != "" && canonicalPanelVersion(got) == canonicalPanelVersion(version))
			}
			identityOK := func() bool {
				if wantInstanceID != "" {
					return h.InstanceID == wantInstanceID
				}
				if legacyLock {
					// 旧版无实例编号时，结合 desktop.port 修改时间或进程启动窗口核对，防止误认占用旧端口的无关老进程。
					if !h.CheckedAt.IsZero() && h.UptimeSec >= 0 && h.UptimeSec <= h.CheckedAt.Unix() {
						booted := time.Unix(h.CheckedAt.Unix()-h.UptimeSec, 0)
						if info, statErr := os.Stat(filepath.Join(data, "desktop.port")); statErr == nil {
							if booted.Sub(info.ModTime()).Abs() > 10*time.Second {
								return false
							}
						} else if booted.Before(waitStart.Add(-10 * time.Second)) {
							return false
						}
					}
				}
				return true
			}
			if get(base, "health", &h) && h.Status == "ok" && versionOK(h.Version) && identityOK() && get(base, "ready", &r) && r.Ready {
				return nil
			}
		}
		if !sleep() {
			break
		}
	}
	return errors.New("桌面版启动超时")
}

func restorePreviousDesktop(target, helper, data string) error {
	releaseLock, err := acquireDesktopUpdateLock(data, desktopRollbackLockWait)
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
	if err = dbPlan.setExecutableDigests(helper, target); err != nil {
		return err
	}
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
	if err = triggerDesktopRecoveryFault("before_replace_exe"); err != nil {
		return dbPlan.undoApplied(err)
	}
	if err = replaceDesktopFile(rollbackName, target); err != nil {
		return dbPlan.undoApplied(err)
	}
	if err = dbPlan.markExeRestored(); err != nil {
		return err
	}
	dbPlan.finish()
	return nil
}

// approveDesktopSuspendedRaces 在新版或回滚版通过桌面就绪检查后，打开既有本地数据库，
// 将升级前挂起的持续抢卡任务 suspend_requested 置为 -1 以立即放行恢复与新任务提交。
func approveDesktopSuspendedRaces(data string) {
	if strings.TrimSpace(data) == "" {
		return
	}
	dbPath := filepath.Join(data, "nexus_v2.db")
	if info, err := os.Lstat(dbPath); err != nil || !info.Mode().IsRegular() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	store, err := db.OpenExisting(ctx, dbPath, "", false)
	if err != nil {
		log.Printf("[星穹二代] 桌面就绪后打开数据库解除抢卡挂起失败（将在租约到期后自动恢复）：%v", err)
		return
	}
	defer store.Close()
	if _, err := approveSuspendedPanelRaces(ctx, store); err != nil {
		log.Printf("[星穹二代] 桌面就绪后解除抢卡挂起失败（将在租约到期后自动恢复）：%v", err)
	}
}
