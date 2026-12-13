package ipcert

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"path/filepath"
)

const accountFile = "account.pem"

// 使用申请和续期共用的专属账号，不能在已有文件不可读或损坏时另行注册。
func accountKey(dir string) (*ecdsa.PrivateKey, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("证书账号目录必须使用绝对路径")
	}
	dir = filepath.Clean(dir)
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || !privateAccountPath(dir, info) {
		return nil, errors.New("证书账号目录必须是独立私有目录，权限为 0700")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, errors.New("无法打开证书账号目录")
	}
	defer root.Close()
	old, err := root.Lstat(accountFile)
	if errors.Is(err, os.ErrNotExist) {
		return createAccount(root)
	}
	if err != nil || !old.Mode().IsRegular() || !privateAccountPath(filepath.Join(dir, accountFile), old) || old.Size() > 4096 {
		return nil, errors.New("证书账号文件异常，请检查文件归属和权限")
	}
	f, err := root.Open(accountFile)
	if err != nil {
		return nil, errors.New("无法打开已有的证书账号文件")
	}
	defer f.Close()
	if current, err := f.Stat(); err != nil || !os.SameFile(old, current) || !privateAccountPath(filepath.Join(dir, accountFile), current) {
		return nil, errors.New("证书账号文件发生变化，已停止申请")
	}
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	block, rest := pem.Decode(data)
	if err == nil && block != nil && len(rest) == 0 && block.Type == "EC PRIVATE KEY" {
		if key, err := x509.ParseECPrivateKey(block.Bytes); err == nil && key.Curve == elliptic.P256() {
			return key, nil
		}
	}
	return nil, errors.New("已有证书账号无法解析，请恢复原账号文件")
}

func createAccount(root *os.Root) (*ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, errors.New("无法生成证书账号")
	}
	raw, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, errors.New("无法编码证书账号")
	}
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return nil, errors.New("无法生成临时账号文件名")
	}
	stage := ".account-" + hex.EncodeToString(suffix) + ".tmp"
	f, err := root.OpenFile(stage, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, errors.New("无法独占创建证书账号临时文件")
	}
	defer func() { _ = root.Remove(stage) }()
	err = pem.Encode(f, &pem.Block{Type: "EC PRIVATE KEY", Bytes: raw})
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return nil, errors.New("证书账号保存失败，请检查磁盘空间和写入权限")
	}
	// Linux 上按目录句柄执行不覆盖的原子改名并同步目录，其他平台原子链接。
	if err = publishAccount(root, stage); err != nil {
		return nil, errors.New("证书账号已存在或无法写入，已停止申请")
	}
	return key, nil
}
