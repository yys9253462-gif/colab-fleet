package workbench_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/workbench"
)

type interruptedSaveExecutor struct {
	workbench.NodeExecutor
	run func(context.Context, string, io.Reader) (workbench.ExecOutput, error)
}

func (e interruptedSaveExecutor) ExecPythonInput(ctx context.Context, _ workbench.NodeTarget, code string, in io.Reader, _ time.Duration) (workbench.ExecOutput, error) {
	return e.run(ctx, code, in)
}
func TestWorkbenchInterruptedSavePreservesPreviousContent(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		python, err = exec.LookPath("python")
	}
	if err != nil {
		t.Skip("未找到 Python，跳过远端文件脚本实测")
	}
	// 与真实节点执行同一段 Python，在首次文件写入后模拟磁盘空间不足。
	const partialWrite = `
import builtins, errno, io, sys
failed = False
class FullDisk:
    def __init__(self, file):
        self.file = file
    def __getattr__(self, name):
        return getattr(self.file, name)
    def __enter__(self):
        return self
    def __exit__(self, *exc):
        self.file.close()
    def write(self, data):
        global failed
        if failed and not sys.argv[1].endswith(":repeat"):
            return self.file.write(data)
        failed = True
        self.file.write(data[:3])
        self.file.flush()
        raise OSError(errno.ENOSPC, "test disk full")
def inject(opener):
    def open_file(file, mode="r", *args, **kwargs):
        stream = opener(file, mode, *args, **kwargs)
        return FullDisk(stream) if mode == sys.argv[1].split(":")[0] else stream
    return open_file
builtins.open = inject(builtins.open)
io.open = inject(io.open)
`
	root := t.TempDir()
	failMode := "wb"
	executor := interruptedSaveExecutor{run: func(ctx context.Context, code string, in io.Reader) (workbench.ExecOutput, error) {
		args := []string{"-I", "-X", "utf8", "-c", code}
		if failMode != "" {
			args = []string{"-I", "-X", "utf8", "-c", partialWrite + code, failMode}
		}
		cmd := exec.CommandContext(ctx, python, args...)
		cmd.Dir = root
		cmd.Stdin = in
		out, runErr := cmd.CombinedOutput()
		if runErr != nil {
			return workbench.ExecOutput{Stderr: string(out), ExitCode: 1}, runErr
		}
		return workbench.ExecOutput{Stdout: string(out)}, nil
	}}
	store, _, _, router, token := setupWorkbenchTest(t, core.ModeLive, executor)
	if _, err := store.SQL.Exec("UPDATE pool_nodes SET source_type='ssh' WHERE id='node-wb-run'"); err != nil {
		t.Fatal(err)
	}
	save := func(path, content string) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(workbench.RemoteFileWriteInput{Path: path, Content: content})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPut, "/api/workbench/node-wb-run/files/content", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	name := "example.py"
	target := filepath.Join(root, name)
	original := "原有工作文件"
	if err := os.WriteFile(target, []byte(original), 0750); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if r := save(name, "新的工作文件"); r.Code == http.StatusOK || !strings.Contains(r.Body.String(), "test disk full") {
		t.Fatalf("应返回磁盘写入失败，得到 %d：%s", r.Code, r.Body.String())
	}
	raw, err := os.ReadFile(target)
	if err != nil || string(raw) != original {
		t.Errorf("保存失败后应保留原内容，实际 %q，错误 %v", raw, err)
	}
	files, err := os.ReadDir(root)
	if err != nil || len(files) != 1 {
		t.Errorf("保存失败后应仅保留原文件，实际 %v，错误 %v", files, err)
	}

	failMode = ""
	if r := save(name, "正常保存"); r.Code != http.StatusOK {
		t.Fatalf("重试保存失败：%d %s", r.Code, r.Body.String())
	}
	raw, err = os.ReadFile(target)
	if err != nil || string(raw) != "正常保存" {
		t.Fatalf("重试保存后内容不完整：%q，错误 %v", raw, err)
	}
	after, err := os.Stat(target)
	if err != nil || after.Mode().Perm() != before.Mode().Perm() {
		t.Fatalf("成功保存后文件权限未保留：%v，错误 %v", after, err)
	}
	t.Run("在新目录创建空文件", func(t *testing.T) {
		if r := save("nested/new.txt", ""); r.Code != http.StatusOK {
			t.Fatal(r.Code, r.Body.String())
		}
		created, err := os.Stat(filepath.Join(root, "nested", "new.txt"))
		if err != nil || !created.Mode().IsRegular() || created.Size() != 0 {
			t.Fatalf("新文件未正确创建：%v，错误 %v", created, err)
		}
	})
	t.Run("保存链接更新其实际文件", func(t *testing.T) {
		link := filepath.Join(root, "linked.py")
		if err := os.Symlink(name, link); err != nil {
			t.Skipf("当前环境无法创建符号链接：%v", err)
		}
		if r := save("linked.py", "通过链接保存"); r.Code != http.StatusOK {
			t.Fatal(r.Code, r.Body.String())
		}
		dest, err := os.Readlink(link)
		if err != nil || dest != name {
			t.Fatalf("原链接被替换：%q，错误 %v", dest, err)
		}
		data, err := os.ReadFile(target)
		if err != nil || string(data) != "通过链接保存" {
			t.Fatalf("链接目标未更新：%q，错误 %v", data, err)
		}
	})
	t.Run("保存硬链接更新所有别名", func(t *testing.T) {
		alias := filepath.Join(root, "alias.py")
		if err := os.Link(target, alias); err != nil {
			t.Skipf("当前环境无法创建硬链接：%v", err)
		}
		if r := save(name, "共享的新内容"); r.Code != http.StatusOK {
			t.Fatal(r.Code, r.Body.String())
		}
		data, err := os.ReadFile(alias)
		if err != nil || string(data) != "共享的新内容" {
			t.Fatalf("硬链接未同步更新：%q，错误 %v", data, err)
		}
		failMode = "r+b"
		defer func() { failMode = "" }()
		if r := save("alias.py", "这次保存会失败"); r.Code == http.StatusOK || !strings.Contains(r.Body.String(), "test disk full") {
			t.Fatalf("应返回磁盘写入失败，得到 %d：%s", r.Code, r.Body.String())
		}
		for _, path := range []string{target, alias} {
			data, err := os.ReadFile(path)
			if err != nil || string(data) != "共享的新内容" {
				t.Fatalf("硬链接未还原：%q，错误 %v", data, err)
			}
		}
		if files, err := filepath.Glob(filepath.Join(root, ".nexus-*")); err != nil || len(files) != 0 {
			t.Fatalf("成功还原后仍有临时文件：%v，错误 %v", files, err)
		}
		failMode = "r+b:repeat"
		r := save("alias.py", "写入与还原都中断")
		backups, err := filepath.Glob(filepath.Join(root, ".nexus-restore-*"))
		if err != nil || len(backups) != 1 {
			t.Fatalf("应保留可恢复的副本，实际 %v，错误 %v", backups, err)
		}
		if r.Code == http.StatusOK || !strings.Contains(r.Body.String(), filepath.Base(backups[0])) {
			t.Fatalf("应提示还原失败并给出备份文件名，得到 %d：%s", r.Code, r.Body.String())
		}
		data, err = os.ReadFile(backups[0])
		if err != nil || string(data) != "共享的新内容" {
			t.Fatalf("保留的备份不完整：%q，错误 %v", data, err)
		}
	})
	t.Run("特殊权限与系统直接写入一致", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("需要 Linux 文件权限语义")
		}
		const bits = 0755 | os.ModeSetuid | os.ModeSetgid
		direct := filepath.Join(root, "direct")
		edited := filepath.Join(root, "edited")
		for _, path := range []string{direct, edited} {
			if err := os.WriteFile(path, []byte("旧"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, bits); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(direct, []byte("新"), 0755); err != nil {
			t.Fatal(err)
		}
		if r := save("edited", "新"); r.Code != http.StatusOK {
			t.Fatal(r.Code, r.Body.String())
		}
		want, err := os.Stat(direct)
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.Stat(edited)
		if err != nil || got.Mode() != want.Mode() {
			t.Fatalf("与直接写入的权限 %v 不一致：%v，错误 %v", want.Mode(), got, err)
		}
	})
	t.Run("保留其他属主及属组", func(t *testing.T) {
		if runtime.GOOS != "linux" || os.Geteuid() != 0 {
			t.Skip("需要可设置测试文件属主的 Linux 环境")
		}
		path := filepath.Join(root, "owned")
		if err := os.WriteFile(path, []byte("旧"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(path, 12345, 12346); err != nil {
			t.Skipf("无法设置测试文件属主：%v", err)
		}
		if r := save("owned", "新"); r.Code != http.StatusOK {
			t.Fatal(r.Code, r.Body.String())
		}
		out, err := exec.Command(python, "-c", "import os,sys; s=os.stat(sys.argv[1]); print(s.st_uid, s.st_gid)", path).Output()
		if err != nil || strings.TrimSpace(string(out)) != "12345 12346" {
			t.Fatalf("保存后属主或属组变化：%q，错误 %v", out, err)
		}
	})
}
