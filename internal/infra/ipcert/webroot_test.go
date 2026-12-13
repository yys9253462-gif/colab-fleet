package ipcert

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

const webToken = "safe-test_challenge"
const webProof = webToken + ".test-proof"

func TestWebrootPresentation(t *testing.T) {
	site := t.TempDir()
	if err := checkWebroot(site); err != nil {
		t.Fatal(err)
	}
	wk := filepath.Join(site, ".well-known")
	dir := filepath.Join(wk, "acme-challenge")
	file := filepath.Join(dir, webToken)
	if _, err := os.Lstat(wk); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("预检不应修改网站")
	}
	cleanup, err := presentWebroot(site, webToken, webProof)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if _, err := presentWebroot(site, webToken, "other"); err == nil {
		t.Fatal("不允许覆盖已有文件")
	}
	if b, err := os.ReadFile(file); err != nil || string(b) != webProof {
		t.Fatal("验证响应异常")
	}
	if runtime.GOOS != "windows" {
		for p, mode := range map[string]os.FileMode{wk: 0755, dir: 0755, file: 0644} {
			if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != mode {
				t.Fatal("验证目录或文件权限不正确")
			}
		}
	}
	cleanup()
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("未清理验证文件")
	}
	if _, err := os.Stat(wk); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("验证完成后应移除本次创建的两级空目录")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("foreign"), 0600); err != nil {
		t.Fatal(err)
	}
	cleanup()
	if b, err := os.ReadFile(file); err != nil || string(b) != "foreign" {
		t.Fatal("重复清理误删其他文件")
	}
}

func TestWebrootPathAndToken(t *testing.T) {
	site := t.TempDir()
	root := filepath.VolumeName(site) + string(filepath.Separator)
	for _, p := range []string{"", root, "relative", filepath.Join(root, "etc"), filepath.Join(site, "missing"), site + string(filepath.Separator) + ".." + string(filepath.Separator) + filepath.Base(site)} {
		if checkWebroot(p) == nil {
			t.Errorf("未拒绝路径 %q", p)
		}
	}
	for _, tok := range []string{"", "..", "../x", "a/b", "a\\b", "x?", "x:y", "a\n", "a.b", "a%2fb"} {
		if _, err := presentWebroot(site, tok, webProof); err == nil {
			t.Errorf("未拒绝挑战文件名 %q", tok)
		}
	}
}

func TestWebrootReplacedEntry(t *testing.T) {
	site := t.TempDir()
	dir := filepath.Join(site, ".well-known", "acme-challenge")
	if err := os.MkdirAll(dir, 0750); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	cleanup, err := presentWebroot(site, webToken, webProof)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	after, err := os.Stat(dir)
	if err != nil || after.Mode() != before.Mode() {
		t.Fatal("改动了已有目录权限")
	}
	file := filepath.Join(dir, webToken)
	if err := os.WriteFile(file, []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	cleanup()
	if b, err := os.ReadFile(file); err != nil || string(b) != "other" {
		t.Fatal("误删了被改写的文件")
	}
}

func TestWebrootDirectorySwap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 不允许重命名正在使用的目录")
	}
	site := t.TempDir()
	cleanup, err := presentWebroot(site, webToken, webProof)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	dir := filepath.Join(site, ".well-known", "acme-challenge")
	if err := os.Rename(dir, dir+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, webToken)
	if err := os.WriteFile(file, []byte(webProof), 0644); err != nil {
		t.Fatal(err)
	}
	cleanup()
	if _, err := os.Stat(file); err != nil {
		t.Fatal("误删替换目录中的同名文件")
	}
	if _, err := os.Stat(filepath.Join(dir+"-old", webToken)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("未按原目录清理")
	}
}

func TestWebrootReplacedFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 不允许重命名正在使用的文件")
	}
	site := t.TempDir()
	cleanup, err := presentWebroot(site, webToken, webProof)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	file := filepath.Join(site, ".well-known", "acme-challenge", webToken)
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(file, file+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(webProof), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	cleanup()
	if _, err := os.Stat(file); err != nil {
		t.Fatal("误删同名同内容的替换文件")
	}
}

func TestWebrootSymlinks(t *testing.T) {
	for _, component := range []string{"site", ".well-known", "acme-challenge", webToken} {
		t.Run(component, func(t *testing.T) {
			base := t.TempDir()
			site := filepath.Join(base, "site")
			dest := filepath.Join(base, "outside")
			if err := os.Mkdir(dest, 0700); err != nil {
				t.Fatal(err)
			}
			target := base
			for _, elem := range []string{"site", ".well-known", "acme-challenge", webToken} {
				target = filepath.Join(target, elem)
				if elem == component {
					break
				}
				if err := os.Mkdir(target, 0755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(dest, target); err != nil {
				t.Skip("当前环境不能创建测试符号链接")
			}
			if component != webToken && checkWebroot(site) == nil {
				t.Fatal("预检未拒绝跳转目录")
			}
			if _, err := presentWebroot(site, webToken, webProof); err == nil {
				t.Fatal("未拦截验证路径跳转")
			}
			if entries, err := os.ReadDir(dest); err != nil || len(entries) != 0 {
				t.Fatal("写入了链接目标")
			}
		})
	}
}

func TestWebrootProbePreservesExistingDirectories(t *testing.T) {
	for _, n := range []int{0, 1, 2} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			site := t.TempDir()
			wk := filepath.Join(site, ".well-known")
			dir := filepath.Join(wk, "acme-challenge")
			paths := []string{site, wk, dir}
			if err := os.MkdirAll(paths[n], 0750); err != nil {
				t.Fatal(err)
			}
			existing, err := os.Stat(paths[n])
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			probe := func() error {
				cleanup, err := presentWebroot(site, webToken, webProof)
				if err != nil {
					return err
				}
				defer cleanup()
				cancel()
				return ctx.Err()
			}
			if err := probe(); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			current, err := os.Stat(paths[n])
			if err != nil || !os.SameFile(existing, current) || current.Mode() != existing.Mode() {
				t.Fatal("已存在的目录被更改")
			}
			if files, err := os.ReadDir(paths[n]); err != nil || len(files) != 0 {
				t.Fatalf("取消探测后残留目录或文件 %v %v", files, err)
			}
		})
	}
}

func TestWebrootProbeConcurrentCleanup(t *testing.T) {
	site := t.TempDir()
	wk := filepath.Join(site, ".well-known")
	dir := filepath.Join(wk, "acme-challenge")
	owner, err := presentWebroot(site, webToken, webProof)
	if err != nil {
		t.Fatal(err)
	}
	defer owner()
	const n = 8
	var cleanups [n]func()
	var group sync.WaitGroup
	for i := range n {
		group.Go(func() {
			cleanup, err := presentWebroot(site, fmt.Sprintf("probe-%d", i), webProof)
			if err != nil {
				t.Error(err)
				return
			}
			cleanups[i] = cleanup
		})
	}
	group.Wait()
	owner()
	if files, err := os.ReadDir(dir); err != nil || len(files) != n {
		t.Errorf("创建者退出时影响了其他并发探测: %v %v", files, err)
	}
	for _, cleanup := range cleanups {
		if cleanup != nil {
			group.Go(cleanup)
		}
	}
	group.Wait()
	if _, err := os.Lstat(wk); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("最后一个并发探测退出后仍有目录残留")
	}
}

func TestWebrootProbeForeignEntries(t *testing.T) {
	for _, rewrite := range []bool{false, true} {
		t.Run(fmt.Sprint(rewrite), func(t *testing.T) {
			site := t.TempDir()
			dir := filepath.Join(site, ".well-known", "acme-challenge")
			cleanup, err := presentWebroot(site, webToken, webProof)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			path := filepath.Join(dir, "other")
			if rewrite {
				path = filepath.Join(dir, webToken)
			}
			before, err := os.Stat(filepath.Join(dir, webToken))
			if err != nil {
				t.Fatal(err)
			}
			content := []byte("!" + webProof[1:])
			if err := os.WriteFile(path, content, 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
				t.Fatal(err)
			}
			cleanup()
			if b, err := os.ReadFile(path); err != nil || string(b) != string(content) {
				t.Fatal("误删其他程序写入的内容")
			}
			if _, err := presentWebroot(site, filepath.Base(path), webProof); err == nil {
				t.Fatal("探测覆盖了其他程序已有的文件")
			}
			if b, err := os.ReadFile(path); err != nil || string(b) != string(content) {
				t.Fatal("创建冲突时更改了其他程序的文件")
			}
		})
	}
}

func TestWebrootProbeReplacedEmptyDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 不允许移走正在使用的目录")
	}
	for _, link := range []bool{false, true} {
		t.Run(fmt.Sprint(link), func(t *testing.T) {
			site := t.TempDir()
			cleanup, err := presentWebroot(site, webToken, webProof)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			wk := filepath.Join(site, ".well-known")
			if err := os.Rename(wk, wk+"-old"); err != nil {
				t.Fatal(err)
			}
			if link {
				if err := os.Symlink(t.TempDir(), wk); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Mkdir(wk, 0755); err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(wk)
			if err != nil {
				t.Fatal(err)
			}
			cleanup()
			if got, err := os.Lstat(wk); err != nil || !os.SameFile(before, got) {
				t.Fatal("误删同名替换项")
			}
			if _, err := os.Lstat(filepath.Join(wk+"-old", "acme-challenge")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("原父目录下新建的空子目录未清理")
			}
		})
	}
}

func TestWebrootProbeMovedBetweenSites(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 不允许移走正在使用的目录")
	}
	first, second := t.TempDir(), t.TempDir()
	cleanup, err := presentWebroot(first, "first", webProof)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	dest := filepath.Join(second, ".well-known")
	if err := os.Mkdir(dest, 0755); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(dest, "acme-challenge")
	if err := os.Rename(filepath.Join(first, ".well-known", "acme-challenge"), moved); err != nil {
		t.Fatal(err)
	}
	other, err := presentWebroot(second, "second", webProof)
	if err != nil {
		t.Fatal(err)
	}
	defer other()
	cleanup()
	other()
	if files, err := os.ReadDir(moved); err != nil || len(files) != 0 {
		t.Fatal("不应把旧站目录的清理权限转给另一个站点")
	}
}
