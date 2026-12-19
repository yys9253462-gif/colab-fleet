package ipcert

import (
	"bytes"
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

// 自动发现和手动输入都必须检查原始路径。不能先 Clean 再访问，否则会越过符号链接和 ..。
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
		"opt/colab-nexus", "opt/colab-nexus-v2", "usr/bin", "usr/lib", "usr/sbin", "usr/local/bin", "usr/local/sbin",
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

// 同一进程的多个探测可同时使用新建的目录。按文件身份计数，不按可被替换的路径计数。
// 锁只覆盖本地目录打开、登记和清理，不覆盖等待验证结果的时间。
type webDirOwner struct {
	info, parent os.FileInfo
	refs         int
}

var webDirs = struct {
	sync.Mutex
	owners map[*webDirOwner]struct{}
}{owners: make(map[*webDirOwner]struct{})}

type webDirLevel struct {
	parent *os.Root
	name   string
	owner  *webDirOwner
}

type webChallengeDir struct {
	*os.Root
	levels []webDirLevel
}

func (d *webChallengeDir) Close() {
	webDirs.Lock()
	defer webDirs.Unlock()
	d.closeLocked()
}

func (d *webChallengeDir) closeLocked() {
	for i := len(d.levels) - 1; i >= 0; i-- {
		level := d.levels[i]
		child := d.Root
		d.Root = level.parent
		// Unix 持有句柄防止 inode 复用，Windows 则必须先关句柄才能移除目录。
		if runtime.GOOS == "windows" {
			child.Close()
		}
		if owner := level.owner; owner != nil {
			owner.refs--
			if owner.refs == 0 {
				delete(webDirs.owners, owner)
				current, err := level.parent.Lstat(level.name)
				if err == nil && current.IsDir() && current.Mode()&os.ModeSymlink == 0 && os.SameFile(owner.info, current) {
					// Remove 不递归，若其他进程已经写入任何内容，目录将原样保留。
					_ = level.parent.Remove(level.name)
				}
			}
		}
		if runtime.GOOS != "windows" {
			child.Close()
		}
	}
	d.Root.Close()
	d.levels = nil
}

// 每一级都以父目录句柄为锚，验证打开后的目录和先前检查的是同一个对象。
func webDirectory(parent *os.Root, name string, create bool) (*os.Root, error) {
	child, _, err := openWebDirectory(parent, name, create)
	return child, err
}

func openWebDirectory(parent *os.Root, name string, create bool) (*os.Root, bool, error) {
	info, err := parent.Lstat(name)
	made := false
	if errors.Is(err, os.ErrNotExist) && create {
		err = parent.Mkdir(name, 0755)
		if err != nil && !errors.Is(err, os.ErrExist) {
			return nil, false, errChallengeDirectory
		}
		made = err == nil
		info, err = parent.Lstat(name)
	}
	if err != nil {
		return nil, false, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, false, errWebroot
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, false, errChallengeDirectory
	}
	current, err := child.Stat(".")
	if err != nil || !os.SameFile(info, current) {
		child.Close()
		return nil, false, errChallengeDirectory
	}
	return child, made, nil
}

func registerWebDir(parent, current os.FileInfo, made bool) *webDirOwner {
	if made {
		owner := &webDirOwner{parent: parent, info: current, refs: 1}
		webDirs.owners[owner] = struct{}{}
		return owner
	}
	for owner := range webDirs.owners {
		// 目录被移入另一个站点后，第二个站点不能继承旧目录的移除权限。
		if os.SameFile(owner.info, current) && os.SameFile(owner.parent, parent) {
			owner.refs++
			return owner
		}
	}
	return nil
}

func challengeDirectory(path string, create bool) (*webChallengeDir, error) {
	base, parts, err := webrootParts(path)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, errWebroot
	}
	webDirs.Lock()
	defer webDirs.Unlock()
	dir := &webChallengeDir{Root: root}
	for i, part := range append(parts, ".well-known", "acme-challenge") {
		managed := i >= len(parts)
		child, made, err := openWebDirectory(dir.Root, part, managed && create)
		if err != nil {
			dir.closeLocked()
			if managed && !create && errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			if managed {
				return nil, errChallengeDirectory
			}
			return nil, errWebroot
		}
		if managed {
			parent, parentErr := dir.Root.Stat(".")
			current, err := child.Stat(".")
			if err != nil || parentErr != nil {
				child.Close()
				dir.closeLocked()
				return nil, errChallengeDirectory
			}
			owner := registerWebDir(parent, current, made)
			dir.levels = append(dir.levels, webDirLevel{parent: dir.Root, name: part, owner: owner})
		} else {
			dir.Root.Close()
		}
		dir.Root = child
		// 安装器的 umask 是 077，仅修正刚创建的目录，失败也会回收创建记录。
		if made {
			if err := child.Chmod(".", 0755); err != nil {
				dir.closeLocked()
				return nil, errChallengeDirectory
			}
		}
	}
	return dir, nil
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
	f, err := dir.OpenFile(token, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		dir.Close()
		return nil, errors.New("不能独占创建 HTTP-01 验证文件，请检查目录权限或同名文件")
	}
	n, writeErr := f.WriteString(proof)
	if writeErr == nil {
		writeErr = f.Chmod(0644)
	}
	if writeErr == nil {
		writeErr = f.Sync()
	}
	created, statErr := f.Stat()
	cleanup := sync.OnceFunc(func() {
		defer dir.Close()
		content := make([]byte, n)
		if _, err := f.ReadAt(content, 0); err != nil || !bytes.Equal(content, []byte(proof[:n])) {
			_ = f.Close()
			return
		}
		// Unix 保持文件句柄直到删除完成，防止旧 inode 被同名新文件复用。
		if runtime.GOOS == "windows" {
			_ = f.Close()
		} else {
			defer f.Close()
		}
		current, err := dir.Lstat(token)
		if err == nil && statErr == nil && created.Size() == int64(n) && current.Mode().IsRegular() && os.SameFile(created, current) &&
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
