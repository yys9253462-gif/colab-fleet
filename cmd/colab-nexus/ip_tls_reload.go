package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// 证书由安装器验证信任链并原子替换。只在证书或私钥文件变更时重新加载，握手期间不修改已发布的证书。
type ipCertificates struct {
	mu      sync.Mutex
	dir     string
	seen    os.FileInfo
	seenKey os.FileInfo
	current *tls.Certificate
	retry   time.Time
}

func readIPPair(dir string) (*tls.Certificate, error) {
	for _, name := range []string{"key.pem", "cert.pem"} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil || !info.Mode().IsRegular() {
			return nil, errors.New("IP 证书和私钥必须是普通文件")
		}
	}
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"))
	if err != nil {
		return nil, errors.New("无法加载 IP 证书和匹配的私钥")
	}
	if pair.Leaf == nil {
		pair.Leaf, err = x509.ParseCertificate(pair.Certificate[0])
	}
	if err != nil || len(pair.Leaf.IPAddresses) == 0 {
		return nil, errors.New("IP 证书无效")
	}
	return &pair, nil
}

func loadIPCertificates(dir string) (*ipCertificates, error) {
	info, err := os.Lstat(filepath.Join(dir, "cert.pem"))
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("缺少有效的 IP 证书文件")
	}
	keyInfo, err := os.Lstat(filepath.Join(dir, "key.pem"))
	if err != nil || !keyInfo.Mode().IsRegular() {
		return nil, errors.New("缺少有效的 IP 私钥文件")
	}
	pair, err := readIPPair(dir)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if now.Before(pair.Leaf.NotBefore) {
		return nil, errors.New("IP 证书尚未生效")
	}
	if !now.Before(pair.Leaf.NotAfter) {
		// 主机离线太久时保留监听，让定时器换证后能直接恢复。握手时仍严格检查有效期。
		marker, err := os.Lstat(filepath.Join(dir, "auto-renew"))
		if err != nil || !marker.Mode().IsRegular() {
			return nil, errors.New("IP 证书已过期")
		}
	}
	return &ipCertificates{dir: dir, seen: info, seenKey: keyInfo, current: pair}, nil
}

func sameIPIdentity(old, next *x509.Certificate) bool {
	if !bytes.Equal(old.RawSubjectPublicKeyInfo, next.RawSubjectPublicKeyInfo) || len(old.IPAddresses) != len(next.IPAddresses) {
		return false
	}
	for _, ip := range old.IPAddresses {
		if next.VerifyHostname(ip.String()) != nil {
			return false
		}
	}
	// 原证书即使包含重复 SAN，也不能以其中一条替换为新的 IP。
	for _, ip := range next.IPAddresses {
		if old.VerifyHostname(ip.String()) != nil {
			return false
		}
	}
	return true
}

func fileInfoChanged(prev, cur os.FileInfo) bool {
	if prev == nil || cur == nil {
		return prev != cur
	}
	return !os.SameFile(cur, prev) || cur.Size() != prev.Size() || !cur.ModTime().Equal(prev.ModTime())
}

func (c *ipCertificates) get(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	info, err := os.Lstat(filepath.Join(c.dir, "cert.pem"))
	keyInfo, keyErr := os.Lstat(filepath.Join(c.dir, "key.pem"))
	now := time.Now()
	if err == nil && info.Mode().IsRegular() && keyErr == nil && keyInfo.Mode().IsRegular() {
		// 回滚或单独轮换私钥时原文件名不变、甚至可能保留时间戳，需同时核对 cert.pem 与 key.pem 文件身份。
		changed := fileInfoChanged(c.seen, info) || fileInfoChanged(c.seenKey, keyInfo)
		if changed || (!c.retry.IsZero() && !now.Before(c.retry)) {
			c.seen = info
			c.seenKey = keyInfo
			c.retry = time.Time{}
			next, err := readIPPair(c.dir)
			switch {
			case err != nil:
				// 瞬时读取失败不应卡住后续续期，也不能让每次握手都重读私钥。
				c.retry = now.Add(5 * time.Second)
			case !sameIPIdentity(c.current.Leaf, next.Leaf):
				// 身份不符只能等待文件被替换。
			case now.Before(next.Leaf.NotBefore):
				c.retry = next.Leaf.NotBefore
			case now.Before(next.Leaf.NotAfter):
				c.current = next
			}
			if changed && c.current != next {
				log.Print("未加载新的 IP 证书，请检查证书文件、私钥配对、IP 和有效期")
			}
		}
	}
	if now.Before(c.current.Leaf.NotBefore) || !now.Before(c.current.Leaf.NotAfter) {
		return nil, errors.New("IP 证书不在有效期内，等待自动续期")
	}
	return c.current, nil
}
