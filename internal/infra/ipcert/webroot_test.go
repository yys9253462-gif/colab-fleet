package ipcert

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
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
