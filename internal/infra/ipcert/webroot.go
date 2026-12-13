package ipcert

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
)

var (
	webChallengeName      = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,255}$`)
	errWebroot            = errors.New("请选择已有网站的绝对根目录，不能使用系统目录、链接或跳转路径")
	errChallengeDirectory = errors.New("网站验证目录不可用，路径发生变化或没有创建权限")
)

// 网站路径由安装器管理员提供。不能先 Clean 再访问，否则会悄悄越过符号链接和 ..。
func webrootParts(path string) (string, []string, error) {
	path = filepath.FromSlash(path)
	volume := filepath.VolumeName(path)
	sep := string(filepath.Separator)
	if !filepath.IsAbs(path) || len(volume) > 2 || strings.ContainsAny(path, "\r\n\x00") {
		return "", nil, errWebroot
	}
	path = strings.TrimSuffix(path, sep)
	if path == "" || path != filepath.Clean(path) || len(path) <= len(volume)+1 {
		return "", nil, errWebroot
	}
	relative := filepath.ToSlash(path[len(volume)+1:])
	if strings.Contains(relative, "\\") {
		return "", nil, errWebroot
	}
	for _, base := range []string{
		"etc", "proc", "sys", "dev", "run", "root", "boot", "bin", "sbin", "lib", "lib64",
		"opt/colab-nexus-v2", "usr/bin", "usr/lib", "usr/sbin", "usr/local/bin", "usr/local/sbin",
		"var/log", "var/run", "var/lib", "var/backups", "var/cache", "var/spool",
	} {
		if relative == base || strings.HasPrefix(relative, base+"/") {
			return "", nil, errWebroot
		}
	}
	switch relative {
	case "home", "usr", "var", "opt", "tmp", "var/tmp":
		return "", nil, errWebroot
	}
	parts := strings.Split(relative, "/")
	for _, p := range parts {
		switch p {
		case ".ssh", ".gnupg", ".git", ".well-known":
			return "", nil, errWebroot
		}
	}
	return volume + sep, parts, nil
}

// 每一级都以父目录句柄为锚，验证打开后的目录和先前检查的是同一个对象。
func webDirectory(parent *os.Root, name string, create bool) (*os.Root, error) {
	info, err := parent.Lstat(name)
	made := false
	if errors.Is(err, os.ErrNotExist) && create {
		if err := parent.Mkdir(name, 0755); err != nil {
			return nil, errChallengeDirectory
		}
		made = true
		info, err = parent.Lstat(name)
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errWebroot
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, errChallengeDirectory
	}
	current, err := child.Stat(".")
	if err != nil || !os.SameFile(info, current) {
		child.Close()
		return nil, errChallengeDirectory
	}
	if made {
		// 安装器的 umask 是 077，仅修正本次新建的目录，绝不修改原站点权限。
		if err := child.Chmod(".", 0755); err != nil {
			child.Close()
			return nil, errChallengeDirectory
		}
	}
	return child, nil
}

func challengeDirectory(path string, create bool) (*os.Root, error) {
	base, parts, err := webrootParts(path)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, errWebroot
	}
	for i, part := range append(parts, ".well-known", "acme-challenge") {
		managed := i >= len(parts)
		child, err := webDirectory(root, part, managed && create)
		root.Close()
		if err != nil {
			if managed && !create && errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			if managed {
				return nil, errChallengeDirectory
			}
			return nil, errWebroot
		}
		root = child
	}
	return root, nil
}

func checkWebroot(path string) error {
	dir, err := challengeDirectory(path, false)
	if dir != nil {
		dir.Close()
	}
	return err
}

func presentWebroot(path, token, proof string) (func(), error) {
	if !webChallengeName.MatchString(token) || proof == "" || len(proof) > 4096 || strings.ContainsAny(proof, "\r\n\x00") {
		return nil, errors.New("HTTP-01 验证内容无效")
	}
	dir, err := challengeDirectory(path, true)
	if err != nil {
		return nil, err
	}
	f, err := dir.OpenFile(token, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		dir.Close()
		return nil, errors.New("不能独占创建 HTTP-01 验证文件，请检查目录权限或同名文件")
	}
	_, writeErr := f.WriteString(proof)
	if writeErr == nil {
		writeErr = f.Chmod(0644)
	}
	if writeErr == nil {
		writeErr = f.Sync()
	}
	created, statErr := f.Stat()
	cleanup := sync.OnceFunc(func() {
		defer dir.Close()
		// Unix 保持文件句柄直到删除完成，防止旧 inode 被同名新文件复用。
		if runtime.GOOS == "windows" {
			_ = f.Close()
		} else {
			defer f.Close()
		}
		current, err := dir.Lstat(token)
		if err == nil && statErr == nil && current.Mode().IsRegular() && os.SameFile(created, current) &&
			current.Size() == created.Size() && current.ModTime().Equal(created.ModTime()) {
			_ = dir.Remove(token)
		}
	})
	if writeErr != nil || statErr != nil {
		cleanup()
		return nil, errors.New("保存 HTTP-01 验证文件失败")
	}
	// 从网站根重新逐级核实，目录在写入期间被替换时，不通知证书机构开始验证。
	published, err := challengeDirectory(path, false)
	if err != nil || published == nil {
		cleanup()
		return nil, errChallengeDirectory
	}
	defer published.Close()
	visible, err := published.Lstat(token)
	if err != nil || !visible.Mode().IsRegular() || !os.SameFile(created, visible) {
		cleanup()
		return nil, errChallengeDirectory
	}
	return cleanup, nil
}
