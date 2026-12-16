// 包 core 实现管理员口令哈希、令牌摘要、一代 Fernet 密文逐字节兼容解密与二代 AES-256-GCM 加密保险箱。
package core

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/pbkdf2"
)

const (
	// PBKDF2Iterations 与一代安全规格保持逐字节一致，支持老口令无缝登录。
	PBKDF2Iterations          = 260_000
	v2CipherPrefix            = "v2gcm:"
	fernetVersion             = byte(0x80)
	vaultTempPrefix           = ".vault-"
	vaultInitLockName         = ".vault.init.lock"
	defaultVaultTempStaleAge  = time.Minute
	defaultVaultLockStaleAge  = 30 * time.Second
	defaultVaultInitWaitLimit = 5 * time.Second
	exclusiveFallbackPollStep = 10 * time.Millisecond
	minMasterKeyFileLen       = 16
)

var (
	// ErrInvalidCiphertext 表示密文签名或认证标签校验失败。
	ErrInvalidCiphertext = errors.New("凭据密文校验失败，可能主密钥不匹配或密文已损坏")
	// ErrEmptyMasterKey 表示保险箱主密钥为空或未初始化，严禁使用空密钥派生公开可复现密钥。
	ErrEmptyMasterKey = errors.New("保险箱主密钥为空或未初始化，禁止执行加解密")

	// linkFileFunc 默认调用 os.Link，单测可替换以真实模拟不支持硬链接的文件系统错误。
	linkFileFunc      = os.Link
	vaultLockFileFunc = tryVaultLock
	// renameFileFunc 默认调用 os.Rename，单测可替换以验证原子重命名失败时不残留损坏主密钥文件。
	renameFileFunc = os.Rename

	// vaultTempStaleAge 控制清理异常退出遗留临时主密钥文件的静默宽限期，避免误删并发冷启动在途文件。
	vaultTempStaleAge = defaultVaultTempStaleAge
	// vaultLockStaleAge 控制清理异常崩溃遗留初始化锁文件的超时阈值。
	vaultLockStaleAge = defaultVaultLockStaleAge
	// vaultInitWaitLimit 控制并发冷启动等待初始化锁释放或主密钥落盘的上限时间。
	vaultInitWaitLimit = defaultVaultInitWaitLimit
)

// UTCNowISO 返回统一协调世界时文本格式（与一代接口格式完全一致）。
func UTCNowISO() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05Z")
}

// HashPassword 使用 PBKDF2-HMAC-SHA256 生成高强度口令哈希与十六进制盐值。
func HashPassword(password, salt string) (hashHex string, usedSalt string, err error) {
	usedSalt = salt
	if usedSalt == "" {
		buf := make([]byte, 16)
		if _, err = io.ReadFull(rand.Reader, buf); err != nil {
			return "", "", fmt.Errorf("生成口令随机盐失败: %w", err)
		}
		usedSalt = hex.EncodeToString(buf)
	}
	dk := pbkdf2.Key([]byte(password), []byte(usedSalt), PBKDF2Iterations, sha256.Size, sha256.New)
	return hex.EncodeToString(dk), usedSalt, nil
}

// VerifyPassword 以常量时间比对校验管理员口令，防范时序攻击。
func VerifyPassword(password, expectedHashHex, salt string) bool {
	if password == "" || expectedHashHex == "" || salt == "" {
		return false
	}
	actual, _, err := HashPassword(password, salt)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(actual), []byte(expectedHashHex)) == 1
}

// HashToken 计算会话令牌或接口密钥的不可逆 SHA-256 十六进制摘要。
func HashToken(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}

// GatewayKeyVersion 返回管理页面用于比较版本的不透明标识。不能作为网关凭据使用。
func GatewayKeyVersion(id, keyHash string) string {
	if id == "" || keyHash == "" {
		return ""
	}
	return HashToken("gateway-key-version:v1\x00" + id + "\x00" + keyHash)[:32]
}

// RandomURLToken 生成指定随机字节数对应的安全网址编码令牌。
func RandomURLToken(byteLen int) (string, error) {
	buf := make([]byte, byteLen)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// GenerateSessionToken 生成管理员会话令牌（沿用 nxs_ 前缀）。
func GenerateSessionToken() (string, error) {
	tok, err := RandomURLToken(32)
	if err != nil {
		return "", err
	}
	return "nxs_" + tok, nil
}

// GenerateStreamTicket 生成一次性短时事件流票据（沿用 nxt_ 前缀）。
func GenerateStreamTicket() (string, error) {
	tok, err := RandomURLToken(32)
	if err != nil {
		return "", err
	}
	return "nxt_" + tok, nil
}

// GenerateGatewayAPIKey 生成统一推理网关密钥，返回（明文密钥、不可逆哈希、展示掩码前缀）。
func GenerateGatewayAPIKey() (rawKey, keyHash, keyPrefix string, err error) {
	tok, err := RandomURLToken(24)
	if err != nil {
		return "", "", "", err
	}
	rawKey = "sk-nexus-" + tok
	keyHash = HashToken(rawKey)
	if len(rawKey) >= 18 {
		keyPrefix = rawKey[:14] + "..." + rawKey[len(rawKey)-4:]
	} else {
		keyPrefix = rawKey
	}
	return rawKey, keyHash, keyPrefix, nil
}

// Vault 管理二代本地加密保险箱（写入一律采用 AES-256-GCM，读取透明兼容一代 Fernet 密文）。
type Vault struct {
	mu           sync.RWMutex
	vaultDir     string
	rawMasterKey string
	gcmKey       [32]byte
	fernetKey    [32]byte
}

// OpenVault 加载或原子创建本地主密钥并构造加密保险箱实例。
func OpenVault(vaultDir, envMasterKey string) (*Vault, error) {
	secret := strings.TrimSpace(envMasterKey)
	if secret != "" {
		if vaultDir != "" {
			// 切换至环境变量主密钥模式后，若历史目录已存在仍清理陈旧临时密钥文件，绝不新建目录。
			cleanupStaleVaultTempFiles(vaultDir, filepath.Join(vaultDir, "master.key"))
		}
		return NewVaultWithSecret(vaultDir, secret), nil
	}

	if err := os.MkdirAll(vaultDir, 0o700); err != nil {
		return nil, fmt.Errorf("创建保险箱目录失败: %w", err)
	}
	keyFile := filepath.Join(vaultDir, "master.key")
	cleanupStaleVaultTempFiles(vaultDir, keyFile)

	existing, err := readMasterKeyFile(keyFile)
	if errors.Is(err, os.ErrNotExist) {
		if err = publishMasterKey(vaultDir, keyFile); err != nil {
			return nil, err
		}
		existing, err = readMasterKeyFile(keyFile)
	}
	if err == nil && !isCompleteMasterKeyPayload(existing) && initLockExists(vaultDir) {
		existing, err = waitMasterKeyUntilLockClears(vaultDir, keyFile)
	}
	if err != nil {
		return nil, fmt.Errorf("读取保险箱主密钥失败: %w", err)
	}
	secret, err = parseAndValidateMasterKeyPayload(existing)
	if err != nil {
		return nil, err
	}
	warnInsecureMasterKeyPermissions(keyFile)
	return NewVaultWithSecret(vaultDir, secret), nil
}

// OpaqueRecordID 为旧数据生成跨实例可识别的公开编号，按用途派生独立的 HMAC 密钥。
// 没有可用主密钥时返回空串，调用方仍可展示脱敏数据。
func (v *Vault) OpaqueRecordID(purpose string, record []byte) string {
	if v == nil {
		return ""
	}
	v.mu.RLock()
	secret := v.rawMasterKey
	v.mu.RUnlock()
	if secret == "" {
		return ""
	}
	derive := hmac.New(sha256.New, []byte(secret))
	derive.Write([]byte("colab-nexus-v2-record-id:" + purpose))
	mac := hmac.New(sha256.New, derive.Sum(nil))
	mac.Write(record)
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

// NewVaultWithSecret 使用显式主密钥字符串构造加密保险箱（供迁移器与隔离单测使用）。
// 当传入空主密钥时绝不派生公开可复现密钥，后续任意加解密调用均将返回 ErrEmptyMasterKey。
func NewVaultWithSecret(vaultDir, rawMasterSecret string) *Vault {
	secret := strings.TrimSpace(rawMasterSecret)
	v := &Vault{
		vaultDir:     vaultDir,
		rawMasterKey: secret,
	}
	if secret != "" {
		v.fernetKey = sha256.Sum256([]byte(secret))
		v.gcmKey = sha256.Sum256([]byte("colab-nexus-v2-aes256gcm:" + secret))
	}
	return v
}

func (v *Vault) requireMasterKey() ([32]byte, [32]byte, error) {
	if v == nil {
		return [32]byte{}, [32]byte{}, ErrEmptyMasterKey
	}
	v.mu.RLock()
	secret := v.rawMasterKey
	gcmKey := v.gcmKey
	fernetKey := v.fernetKey
	v.mu.RUnlock()
	if secret == "" {
		return [32]byte{}, [32]byte{}, ErrEmptyMasterKey
	}
	return gcmKey, fernetKey, nil
}

// Encrypt 使用二代 AES-256-GCM 认证加密敏感文本。
func (v *Vault) Encrypt(plaintext string) (string, error) {
	key, _, err := v.requireMasterKey()
	if err != nil {
		return "", err
	}
	if plaintext == "" {
		return "", nil
	}

	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := aead.Seal(nonce, nonce, []byte(plaintext), nil)
	return v2CipherPrefix + base64.RawURLEncoding.EncodeToString(sealed), nil
}

// Decrypt 解密密文：优先解二代 AES-256-GCM，若无二代前缀则自动按一代 Fernet 协议校验解密。
func (v *Vault) Decrypt(ciphertext string) (string, error) {
	if _, _, err := v.requireMasterKey(); err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(ciphertext)
	if trimmed == "" {
		return "", nil
	}
	if strings.HasPrefix(trimmed, v2CipherPrefix) {
		return v.decryptGCM(strings.TrimPrefix(trimmed, v2CipherPrefix))
	}
	return v.DecryptFernet(trimmed)
}

func (v *Vault) decryptGCM(encoded string) (string, error) {
	key, _, err := v.requireMasterKey()
	if err != nil {
		return "", err
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("%w: 编码格式异常", ErrInvalidCiphertext)
	}

	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonceSize := aead.NonceSize()
	if len(raw) < nonceSize+aead.Overhead() {
		return "", fmt.Errorf("%w: 密文长度不足", ErrInvalidCiphertext)
	}
	plain, err := aead.Open(nil, raw[:nonceSize], raw[nonceSize:], nil)
	if err != nil {
		return "", fmt.Errorf("%w", ErrInvalidCiphertext)
	}
	return string(plain), nil
}

// DecryptFernet 逐字节兼容 Python cryptography.fernet.Fernet 密文格式（不校过期时间，与一代保持一致）。
func (v *Vault) DecryptFernet(token string) (string, error) {
	_, fernetKey, err := v.requireMasterKey()
	if err != nil {
		return "", err
	}
	raw, err := decodeFernetBase64(token)
	if err != nil {
		return "", fmt.Errorf("%w: 编码无效", ErrInvalidCiphertext)
	}
	// 最短合法 Fernet 载荷：1(版本) + 8(时间戳) + 16(初始向量) + 16(最少一块密文) + 32(签名) = 73 字节
	if len(raw) < 73 || raw[0] != fernetVersion {
		return "", fmt.Errorf("%w: 版本或长度不合法", ErrInvalidCiphertext)
	}

	signingKey := fernetKey[:16]
	encKey := fernetKey[16:32]

	payload := raw[:len(raw)-32]
	sig := raw[len(raw)-32:]

	mac := hmac.New(sha256.New, signingKey)
	mac.Write(payload)
	expectedSig := mac.Sum(nil)
	if subtle.ConstantTimeCompare(sig, expectedSig) != 1 {
		return "", fmt.Errorf("%w: 消息认证码不匹配", ErrInvalidCiphertext)
	}

	iv := payload[9:25]
	ct := payload[25:]
	if len(ct) == 0 || len(ct)%aes.BlockSize != 0 {
		return "", fmt.Errorf("%w: 块长度非法", ErrInvalidCiphertext)
	}

	block, err := aes.NewCipher(encKey)
	if err != nil {
		return "", err
	}
	plain := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, ct)

	unpadded, err := pkcs7Unpad(plain, aes.BlockSize)
	if err != nil {
		return "", fmt.Errorf("%w: 填充校验失败", ErrInvalidCiphertext)
	}
	return string(unpadded), nil
}

// EncryptFernet 生成标准 Fernet 密文（主要用于迁移器跨格式互操作与反向单元测试）。
func (v *Vault) EncryptFernet(plaintext string) (string, error) {
	_, fernetKey, err := v.requireMasterKey()
	if err != nil {
		return "", err
	}
	signingKey := fernetKey[:16]
	encKey := fernetKey[16:32]

	iv := make([]byte, aes.BlockSize)
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return "", err
	}
	padded := pkcs7Pad([]byte(plaintext), aes.BlockSize)
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return "", err
	}
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, padded)

	var buf bytes.Buffer
	buf.WriteByte(fernetVersion)
	var ts [8]byte
	binary.BigEndian.PutUint64(ts[:], uint64(time.Now().Unix()))
	buf.Write(ts[:])
	buf.Write(iv)
	buf.Write(ct)

	mac := hmac.New(sha256.New, signingKey)
	mac.Write(buf.Bytes())
	buf.Write(mac.Sum(nil))
	return base64.URLEncoding.EncodeToString(buf.Bytes()), nil
}

// EncryptJSON 将任意结构体或映射序列化后加密。
func (v *Vault) EncryptJSON(payload any) (string, error) {
	if _, _, err := v.requireMasterKey(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return v.Encrypt(string(raw))
}

// DecryptJSON 解密密文并反序列化至目标对象。
func (v *Vault) DecryptJSON(ciphertext string, dst any) error {
	if _, _, err := v.requireMasterKey(); err != nil {
		return err
	}
	plain, err := v.Decrypt(ciphertext)
	if err != nil {
		return err
	}
	if strings.TrimSpace(plain) == "" {
		return nil
	}
	return json.Unmarshal([]byte(plain), dst)
}

func decodeFernetBase64(token string) ([]byte, error) {
	cleaned := strings.TrimSpace(token)
	if raw, err := base64.URLEncoding.DecodeString(cleaned); err == nil {
		return raw, nil
	}
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(cleaned, "="))
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	padLen := blockSize - (len(data) % blockSize)
	pad := bytes.Repeat([]byte{byte(padLen)}, padLen)
	return append(append([]byte{}, data...), pad...)
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("数据长度异常")
	}
	padLen := int(data[len(data)-1])
	if padLen <= 0 || padLen > blockSize || padLen > len(data) {
		return nil, errors.New("填充字节越界")
	}
	for i := len(data) - padLen; i < len(data); i++ {
		if int(data[i]) != padLen {
			return nil, errors.New("填充内容不一致")
		}
	}
	return data[:len(data)-padLen], nil
}

// publishMasterKey 先写完并同步私有临时文件，再优先以不可覆盖硬链接原子发布；
// 遇不支持硬链接的文件系统时改用独立初始化锁文件 + 已同步临时文件原子重命名，彻底消除空读、半写可见与视窗删除共享冲突。
func publishMasterKey(dir, path string) error {
	candidate, err := RandomURLToken(48)
	if err != nil {
		return err
	}
	payload := candidate + "\n"
	f, err := os.CreateTemp(dir, vaultTempPrefix)
	if err != nil {
		return fmt.Errorf("准备保险箱文件失败: %w", err)
	}
	tmpPath := f.Name()
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
		_ = os.Remove(tmpPath)
	}()

	if _, err = f.WriteString(payload); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	closed = true
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("保存保险箱文件失败: %w", err)
	}

	linkErr := linkFileFunc(tmpPath, path)
	if linkErr == nil {
		syncDirBestEffort(dir)
		return nil
	}
	if errors.Is(linkErr, os.ErrExist) {
		if initLockExists(dir) {
			if _, waitErr := waitMasterKeyUntilLockClears(dir, path); waitErr != nil {
				return waitErr
			}
		}
		return nil
	}
	if !isHardLinkUnsupported(linkErr) {
		return fmt.Errorf("发布保险箱文件失败: %w", linkErr)
	}
	return publishMasterKeyLockedRename(dir, path, tmpPath)
}

// 守护文件的路径稳定，进程退出由操作系统释放占用。发布和清理不能同时替换占位文件。
func openVaultGuard(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, ".vault.init.guard"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	ok, err := vaultLockFileFunc(f)
	// 某些卷支持独占创建但不支持文件锁。只有明确缺少锁能力时继续使用
	// 下层 O_EXCL 占位与原子改名；占用、权限和其他 I/O 故障仍按原规则处理。
	if errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.ENOLCK) ||
		errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) ||
		(runtime.GOOS == "windows" && (errors.Is(err, syscall.Errno(1)) || errors.Is(err, syscall.Errno(50)))) {
		return f, nil
	}
	if !ok || err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Windows 的 Lstat 和目录项可能延迟到 SameFile 才按路径读取文件编号。
// 在取得快照时即固定句柄身份，避免旧快照误指向随后创建的同名新文件。
func vaultMarkerSnapshot(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return info, err
	}
	if runtime.GOOS != "windows" {
		return info, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Stat()
}

const vaultRetireDirSuffix = ".retire-"

// reclaimStaleVaultRetireDir 安全回收超龄的崩溃残留回收目录：
// 先校验目录修改时间确已超过阈值，再通过原子改名为唯一垃圾目录名后 RemoveAll，避免并发删掉其他节点刚重建的活跃回收目录。
func reclaimStaleVaultRetireDir(claimPath string, staleAge time.Duration) bool {
	if staleAge < 0 {
		staleAge = 0
	}
	info, err := os.Lstat(claimPath)
	if err != nil || !info.IsDir() {
		return false
	}
	if time.Since(info.ModTime()) < staleAge {
		return false
	}
	suffix, randErr := RandomURLToken(6)
	if randErr != nil {
		suffix = strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	trashPath := claimPath + ".gc-" + suffix
	if err := os.Rename(claimPath, trashPath); err != nil {
		return false
	}
	_ = os.RemoveAll(trashPath)
	return true
}

// 文件锁可能只在单机生效。对同代占位用目录的独占创建串行化回收和正常释放，
// 再复核原文件身份和时刻。只删除已转移到本次私有目录的文件，避免删除新发布者的锁。
func retireVaultInitMarker(path string, observed os.FileInfo, staleAge time.Duration) bool {
	if observed == nil || !observed.Mode().IsRegular() {
		return false
	}
	claim := fmt.Sprintf("%s%s%x", path, vaultRetireDirSuffix, observed.ModTime().UnixNano())
	if err := os.Mkdir(claim, 0700); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return false
		}
		// 若上次进程在创建回收目录后、重命名锁文件前崩溃，残留超龄回收目录会导致永久死锁；
		// 核验目录确已超龄后将其原子移出并清理，随后重试独占创建。
		retireAge := staleAge
		if retireAge <= 0 {
			retireAge = vaultLockStaleAge
		}
		if !reclaimStaleVaultRetireDir(claim, retireAge) {
			return false
		}
		if retryErr := os.Mkdir(claim, 0700); retryErr != nil {
			return false
		}
	}
	defer os.RemoveAll(claim)
	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(observed, current) || !current.ModTime().Equal(observed.ModTime()) ||
		(staleAge > 0 && time.Since(current.ModTime()) < staleAge) {
		return false
	}
	retired := filepath.Join(claim, "marker")
	if err := os.Rename(path, retired); err != nil {
		return false
	}
	_ = os.Remove(retired)
	return true
}

// releaseOwnVaultInitMarker 释放本进程持有的初始化锁，遇其他节点瞬时竞争同回收目录时执行有界短重试，
// 避免直接放弃释锁而遗留新鲜锁阻塞后续启动。
func releaseOwnVaultInitMarker(lockPath string, owned os.FileInfo) {
	const maxAttempts = 5
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if retireVaultInitMarker(lockPath, owned, 0) {
			return
		}
		cur, err := os.Lstat(lockPath)
		if err != nil || !os.SameFile(owned, cur) {
			return
		}
		if attempt+1 < maxAttempts {
			time.Sleep(exclusiveFallbackPollStep)
		}
	}
}

// publishMasterKeyLockedRename 在不支持硬链接的挂载卷上通过独立锁文件串行保护，再将已落盘的完整临时文件原子重命名为 master.key。
// 任何写盘或重命名失败均只清理临时文件与锁文件，绝不触碰或残留空/半截 master.key。
func publishMasterKeyLockedRename(dir, path, tmpPath string) error {
	lockPath := filepath.Join(dir, vaultInitLockName)
	deadline := time.Now().Add(vaultInitWaitLimit)
	for {
		guard, err := openVaultGuard(dir)
		if err != nil {
			return err
		}
		if guard != nil {
			defer guard.Close()
			break
		}
		// 其他进程可能已原子发布，仍在同步目录或清理自己的占位。读取完整文件
		// 无需排队争夺发布权，只有通过与首次读取相同的完整性检查才可提前返回。
		if data, readErr := os.ReadFile(path); readErr == nil && isCompleteMasterKeyPayload(data) {
			return nil
		}
		if !time.Now().Before(deadline) {
			return errors.New("等待保险箱发布保护锁超时")
		}
		time.Sleep(exclusiveFallbackPollStep)
	}
	for {
		if data, err := os.ReadFile(path); err == nil {
			if isCompleteMasterKeyPayload(data) || !initLockExists(dir) {
				return nil
			}
		}

		lockFile, lockErr := os.OpenFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if lockErr == nil {
			_, _ = lockFile.WriteString(strconv.Itoa(os.Getpid()) + " " + time.Now().UTC().Format(time.RFC3339Nano) + "\n")
			owned, statErr := lockFile.Stat()
			_ = lockFile.Close()
			if statErr != nil {
				return fmt.Errorf("读取保险箱初始化标识失败: %w", statErr)
			}
			// Windows 在关闭写句柄时才确定最后修改时间。
			if after, e := os.Lstat(lockPath); e == nil && os.SameFile(owned, after) {
				owned = after
			} else {
				return errors.New("保险箱初始化锁已变更")
			}
			defer releaseOwnVaultInitMarker(lockPath, owned)

			if _, statErr := os.Stat(path); statErr == nil {
				return nil
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return fmt.Errorf("检查保险箱文件状态失败: %w", statErr)
			}

			if current, err := os.Lstat(lockPath); err != nil || !os.SameFile(owned, current) {
				return errors.New("保险箱初始化锁已被回收")
			}
			if renameErr := renameFileFunc(tmpPath, path); renameErr != nil {
				if data, rErr := os.ReadFile(path); rErr == nil && isCompleteMasterKeyPayload(data) {
					return nil
				}
				return fmt.Errorf("发布保险箱文件失败: %w", renameErr)
			}
			syncDirBestEffort(dir)
			return nil
		}

		if !errors.Is(lockErr, os.ErrExist) {
			return fmt.Errorf("创建保险箱初始化锁失败: %w", lockErr)
		}

		if info, statErr := os.Lstat(lockPath); statErr == nil && time.Since(info.ModTime()) >= vaultLockStaleAge {
			if snapshot, err := vaultMarkerSnapshot(lockPath); err == nil && retireVaultInitMarker(lockPath, snapshot, vaultLockStaleAge) {
				continue
			}
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("等待保险箱主密钥初始化锁超时（锁文件 %s 未释放，请检查存储卷状态）", vaultInitLockName)
		}
		time.Sleep(exclusiveFallbackPollStep)
	}
}

func initLockExists(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, vaultInitLockName))
	return err == nil
}

// waitMasterKeyUntilLockClears 在初始化锁存在期间轮询等待 master.key 完整落盘，超时必须显式报错绝不静默放行。
func waitMasterKeyUntilLockClears(dir, path string) ([]byte, error) {
	deadline := time.Now().Add(vaultInitWaitLimit)
	for {
		if data, err := os.ReadFile(path); err == nil && isCompleteMasterKeyPayload(data) {
			return data, nil
		}
		if !initLockExists(dir) {
			return readMasterKeyFile(path)
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("等待保险箱主密钥落盘超时（初始化锁 %s 仍被占用）", vaultInitLockName)
		}
		time.Sleep(exclusiveFallbackPollStep)
	}
}

func isCompleteMasterKeyPayload(data []byte) bool {
	if !bytes.Contains(data, []byte("\n")) {
		return false
	}
	_, err := parseAndValidateMasterKeyPayload(data)
	return err == nil
}

func parseAndValidateMasterKeyPayload(data []byte) (string, error) {
	if bytes.IndexByte(data, 0) >= 0 {
		return "", errors.New("保险箱主密钥文件包含非法空字节已损坏，请从原始备份恢复，不要重新生成")
	}
	for _, b := range data {
		if b < 0x20 && b != '\n' && b != '\r' && b != '\t' {
			return "", errors.New("保险箱主密钥文件包含非法控制字符已损坏，请从原始备份恢复，不要重新生成")
		}
		if b == 0x7f {
			return "", errors.New("保险箱主密钥文件包含非法控制字符已损坏，请从原始备份恢复，不要重新生成")
		}
	}
	nonEmptyLines := 0
	var secret string
	for _, rawLine := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			continue
		}
		nonEmptyLines++
		secret = trimmed
	}
	if nonEmptyLines == 0 {
		return "", errors.New("保险箱主密钥文件为空，请从原始备份恢复，不要重新生成")
	}
	if nonEmptyLines > 1 {
		return "", errors.New("保险箱主密钥文件包含多行异常内容已损坏，请从原始备份恢复，不要重新生成")
	}
	if len(secret) < minMasterKeyFileLen {
		return "", errors.New("保险箱主密钥文件长度异常或已截断损坏，请从原始备份恢复，不要重新生成")
	}
	return secret, nil
}

func warnInsecureMasterKeyPermissions(keyFile string) {
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(keyFile)
	if err != nil {
		return
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		slog.Warn("保险箱主密钥文件权限过宽，建议收紧为 0600", "path", keyFile, "mode", fmt.Sprintf("%04o", perm))
	}
}

// isHardLinkUnsupported 判定硬链接失败是否由底层文件系统或挂载卷不支持硬链接引起。
func isHardLinkUnsupported(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errors.ErrUnsupported) ||
		errors.Is(err, os.ErrPermission) ||
		errors.Is(err, syscall.EXDEV) ||
		errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.EINVAL) ||
		errors.Is(err, syscall.ENOSYS) {
		return true
	}
	if runtime.GOOS == "windows" {
		var errno syscall.Errno
		if errors.As(err, &errno) && (errno == 1 || errno == 50 || errno == 87 || errno == 120) {
			// 视窗系统下 FAT32/exFAT、虚拟卷及网络挂载卷常返回错误码 1/50/87/120。
			return true
		}
	}
	return false
}

// cleanupStaleVaultTempFiles 清理此前异常退出或强杀遗留的 .vault-* 临时主密钥文件与过期初始化锁，避免明文候选密钥滞留磁盘。
func cleanupStaleVaultTempFiles(dir, keyFile string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	now := time.Now()
	staleAge := vaultTempStaleAge
	if staleAge < 0 {
		staleAge = 0
	}
	lockStaleAge := vaultLockStaleAge
	if lockStaleAge < 0 {
		lockStaleAge = 0
	}
	keySettled := false
	if keyInfo, statErr := os.Stat(keyFile); statErr == nil && keyInfo.Mode().IsRegular() && keyInfo.Size() > 0 {
		if now.Sub(keyInfo.ModTime()) >= staleAge {
			keySettled = true
		}
	}
	retirePrefix := vaultInitLockName + vaultRetireDirSuffix
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() {
			// 清理崩溃残留的超龄 .vault.init.lock.retire-* 回收目录（含中途垃圾目录），防止冷启动死锁与目录堆积。
			if strings.HasPrefix(name, retirePrefix) {
				if info, infoErr := entry.Info(); infoErr == nil && now.Sub(info.ModTime()) >= lockStaleAge {
					if guard, _ := openVaultGuard(dir); guard != nil {
						reclaimStaleVaultRetireDir(filepath.Join(dir, name), lockStaleAge)
						guard.Close()
					}
				}
			}
			continue
		}
		if name == vaultInitLockName {
			if info, infoErr := entry.Info(); infoErr == nil && info.Mode().IsRegular() && now.Sub(info.ModTime()) >= lockStaleAge {
				if guard, _ := openVaultGuard(dir); guard != nil {
					lockPath := filepath.Join(dir, name)
					if snapshot, err := vaultMarkerSnapshot(lockPath); err == nil {
						retireVaultInitMarker(lockPath, snapshot, lockStaleAge)
					}
					guard.Close()
				}
			}
			continue
		}
		if !strings.HasPrefix(name, vaultTempPrefix) {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil || !info.Mode().IsRegular() {
			continue
		}
		if keySettled || now.Sub(info.ModTime()) >= staleAge {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// syncDirBestEffort 在支持目录同步的平台上尽量落盘父目录元数据。
func syncDirBestEffort(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
