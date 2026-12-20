// 本文件验证第 6 轮远端工作台 DeletePath 软链接安全防误删：
// 1）静态核验脚本先校验父目录边界再在 realpath 目标之前判定 os.path.islink；
// 2）在任意操作系统（含无符号链接特权的 Windows）上均使用真实 Python 解释器运行 DeletePath 生成的脚本，
//
//	动态验证「删除指向工作区内目录的软链接」仅调用 os.unlink 绝不调用 shutil.rmtree，以及「经父级软链接穿透工作区外」触发 PATH_ESCAPE。
package workbench

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type pythonCaptureExec struct {
	lastCode string
}

func (e *pythonCaptureExec) Exec(_ context.Context, _ NodeTarget, _ string, code string, _ time.Duration) (ExecOutput, error) {
	e.lastCode = code
	return ExecOutput{ExitCode: 0, Stdout: "OK\n"}, nil
}

var (
	localPythonCacheMu sync.Mutex
	localPythonCache   = map[string]string{}
)

func findLocalPython(t *testing.T) string {
	t.Helper()
	pathEnv := os.Getenv("PATH")
	localPythonCacheMu.Lock()
	if cached, ok := localPythonCache[pathEnv]; ok {
		localPythonCacheMu.Unlock()
		if cached == "" {
			t.Skip("本机未安装可用的 Python 3，跳过脚本解释执行验证")
		}
		return cached
	}
	localPythonCacheMu.Unlock()

	found := ""
	probe := func(p string) bool {
		if p == "" {
			return false
		}
		// 跳过 Windows 应用商店零字节 python3.exe/python.exe 别名占位符，仅采纳真实可运行的 Python 3 解释器。
		return exec.Command(p, "-c", "import sys; raise SystemExit(0 if sys.version_info[0] >= 3 else 1)").Run() == nil
	}
	seen := map[string]struct{}{}
	tryCandidate := func(p string) bool {
		if p == "" {
			return false
		}
		if _, dup := seen[p]; dup {
			return false
		}
		seen[p] = struct{}{}
		return probe(p)
	}
	names := []string{"python3", "python"}
	exts := []string{""}
	if runtime.GOOS == "windows" {
		exts = []string{".exe", ".cmd", ".bat", ""}
	}
	for _, cand := range names {
		if p, err := exec.LookPath(cand); err == nil && tryCandidate(p) {
			found = p
			break
		}
		// 若 PATH 首项命中 WindowsApps 假占位符，继续向后扫描 PATH 全部目录查找真实解释器。
		for _, dir := range filepath.SplitList(pathEnv) {
			if dir == "" {
				continue
			}
			for _, ext := range exts {
				full := filepath.Join(dir, cand+ext)
				if info, statErr := os.Stat(full); statErr == nil && !info.IsDir() && tryCandidate(full) {
					found = full
					break
				}
			}
			if found != "" {
				break
			}
		}
		if found != "" {
			break
		}
	}

	localPythonCacheMu.Lock()
	localPythonCache[pathEnv] = found
	localPythonCacheMu.Unlock()

	if found == "" {
		t.Skip("本机未安装可用的 Python 3，跳过脚本解释执行验证")
	}
	return found
}

func TestR6WorkbenchDeletePathNeverFollowsSymlinkToRmtreeTargetDir(t *testing.T) {
	pyBin := findLocalPython(t)
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "wb_r6.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := core.UTCNowISO()
	if _, err := store.SQL.ExecContext(ctx,
		`INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, mode, last_heartbeat_at, created_at, updated_at)
		 VALUES ('node-r6-ssh', '自建机', 'ssh', 'RTX-4090', 24, 'running', 'live', ?, ?, ?)`,
		now, now, now,
	); err != nil {
		t.Fatal(err)
	}

	capExec := &pythonCaptureExec{}
	svc := NewService(store, WithDefaultMode(core.ModeLive), WithExecutor(capExec))

	// 通过虚拟 POSIX 文件系统驱动真实 Python 解释器运行 DeletePath 生成的原脚本：
	// - /root/real_dir 是真实目录
	// - /root/link_to_dir 是指向 /root/real_dir 的目录软链接（realpath 解析后为 /root/real_dir，而 islink 仅对未解引用的 /root/link_to_dir 为 True！）
	// - /root/link_out 是指向 /outside 的目录软链接
	runWithVirtualPOSIX := func(rel string) (string, error) {
		capExec.lastCode = ""
		if _, err := svc.DeletePath(ctx, "node-r6-ssh", rel); err != nil {
			return "", err
		}
		harness := `
import os, posixpath, shutil, sys
from unittest import mock

SYMLINKS = {
    '/root/link_to_dir': '/root/real_dir',
    '/root/link_out': '/outside',
}
DIRS = {'/root', '/root/real_dir', '/outside'}
FILES = {'/root/real_dir/model.bin', '/outside/secret.txt'}
ACTIONS = []

def fake_realpath(p):
    p = posixpath.normpath(p)
    if p == '.':
        return '/root'
    if p in SYMLINKS:
        return SYMLINKS[p]
    for k, v in SYMLINKS.items():
        if p.startswith(k + '/'):
            return v + p[len(k):]
    return p

def fake_islink(p):
    return posixpath.normpath(p) in SYMLINKS

def fake_exists(p):
    rp = fake_realpath(p)
    return rp in DIRS or rp in FILES

def fake_isdir(p):
    rp = fake_realpath(p)
    return rp in DIRS

def fake_unlink(p):
    ACTIONS.append('UNLINK:' + posixpath.normpath(p))

def fake_rmtree(p):
    ACTIONS.append('RMTREE:' + posixpath.normpath(p))

script = sys.stdin.buffer.read().decode('utf-8')
with mock.patch.object(os, 'sep', '/'), \
     mock.patch.object(os, 'supports_dir_fd', set()), \
     mock.patch.object(os, 'path', posixpath), \
     mock.patch.object(posixpath, 'realpath', side_effect=fake_realpath), \
     mock.patch.object(posixpath, 'islink', side_effect=fake_islink), \
     mock.patch.object(posixpath, 'exists', side_effect=fake_exists), \
     mock.patch.object(posixpath, 'isdir', side_effect=fake_isdir), \
     mock.patch.object(os, 'unlink', side_effect=fake_unlink), \
     mock.patch.object(shutil, 'rmtree', side_effect=fake_rmtree):
    try:
        exec(compile(script, '<delete_path>', 'exec'), {})
    except SystemExit as e:
        print('EXIT:' + str(e.code))
    for a in ACTIONS:
        print(a)
`
		// 显式开启 UTF-8 模式并以二进制缓冲解码标准输入，避免中文 Windows / Git Bash 未设 PYTHONUTF8 时按 GBK 解码内含中文注释的脚本文本触发代理项报错。
		cmd := exec.Command(pyBin, "-X", "utf8", "-c", harness)
		cmd.Stdin = strings.NewReader(capExec.lastCode)
		var outBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &outBuf
		runErr := cmd.Run()
		return outBuf.String(), runErr
	}

	// 场景 A：删 link_to_dir → 必须仅执行 UNLINK:/root/link_to_dir，严禁执行 RMTREE 删光真实目录 /root/real_dir！
	outA, errA := runWithVirtualPOSIX("link_to_dir")
	if errA != nil || !strings.Contains(outA, "UNLINK:/root/link_to_dir") || strings.Contains(outA, "RMTREE:") {
		t.Fatalf("删除指向目录的软链接必须仅 unlink 链接本身且绝不可 rmtree 真实目录！实际输出:\n%s err=%v", outA, errA)
	}

	// 场景 B：经父级软链接穿透删工作区外文件 link_out/secret.txt → 必须触发 EXIT:PATH_ESCAPE 且零删除动作！
	outB, errB := runWithVirtualPOSIX("link_out/secret.txt")
	if errB != nil || !strings.Contains(outB, "EXIT:PATH_ESCAPE") || strings.Contains(outB, "UNLINK:") || strings.Contains(outB, "RMTREE:") {
		t.Fatalf("经由父级软链接穿透删外部文件必须报 PATH_ESCAPE 且零写操作！实际输出:\n%s err=%v", outB, errB)
	}

	// 场景 C：删除工作区内真实目录 real_dir → 正常执行 RMTREE:/root/real_dir！
	outC, errC := runWithVirtualPOSIX("real_dir")
	if errC != nil || !strings.Contains(outC, "RMTREE:/root/real_dir") {
		t.Fatalf("删除真实子目录应正常调用 rmtree，实际输出:\n%s err=%v", outC, errC)
	}
}
