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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/pbkdf2"
)

const (
	// PBKDF2Iterations 与一代安全规格保持逐字节一致，支持老口令无缝登录。
	PBKDF2Iterations = 260_000
	v2CipherPrefix   = "v2gcm:"
	fernetVersion    = byte(0x80)
)

var (
	// ErrInvalidCiphertext 表示密文签名或认证标签校验失败。
	ErrInvalidCiphertext = errors.New("凭据密文校验失败，可能主密钥不匹配或密文已损坏")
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
	if secret == "" {
		if err := os.MkdirAll(vaultDir, 0o700); err != nil {
			return nil, fmt.Errorf("创建保险箱目录失败: %w", err)
		}
		keyFile := filepath.Join(vaultDir, "master.key")
		existing, err := os.ReadFile(keyFile)
		if errors.Is(err, os.ErrNotExist) {
			if err = publishMasterKey(vaultDir, keyFile); err != nil {
				return nil, err
			}
			existing, err = os.ReadFile(keyFile)
		}
		if err != nil {
			return nil, fmt.Errorf("读取保险箱主密钥失败: %w", err)
		}
		secret = strings.TrimSpace(string(existing))
		if secret == "" {
			return nil, errors.New("保险箱主密钥文件为空，请从原始备份恢复，不要重新生成")
		}
	}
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
func NewVaultWithSecret(vaultDir, rawMasterSecret string) *Vault {
	v := &Vault{
		vaultDir:     vaultDir,
		rawMasterKey: strings.TrimSpace(rawMasterSecret),
	}
	v.fernetKey = sha256.Sum256([]byte(v.rawMasterKey))
	v.gcmKey = sha256.Sum256([]byte("colab-nexus-v2-aes256gcm:" + v.rawMasterKey))
	return v
}

// Encrypt 使用二代 AES-256-GCM 认证加密敏感文本。
func (v *Vault) Encrypt(plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	v.mu.RLock()
	key := v.gcmKey
	v.mu.RUnlock()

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
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("%w: 编码格式异常", ErrInvalidCiphertext)
	}
	v.mu.RLock()
	key := v.gcmKey
	v.mu.RUnlock()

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
	raw, err := decodeFernetBase64(token)
	if err != nil {
		return "", fmt.Errorf("%w: 编码无效", ErrInvalidCiphertext)
	}
	// 最短合法 Fernet 载荷：1(版本) + 8(时间戳) + 16(初始向量) + 16(最少一块密文) + 32(签名) = 73 字节
	if len(raw) < 73 || raw[0] != fernetVersion {
		return "", fmt.Errorf("%w: 版本或长度不合法", ErrInvalidCiphertext)
	}

	v.mu.RLock()
	signingKey := v.fernetKey[:16]
	encKey := v.fernetKey[16:32]
	v.mu.RUnlock()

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
	v.mu.RLock()
	signingKey := v.fernetKey[:16]
	encKey := v.fernetKey[16:32]
	v.mu.RUnlock()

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
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return v.Encrypt(string(raw))
}

// DecryptJSON 解密密文并反序列化至目标对象。
func (v *Vault) DecryptJSON(ciphertext string, dst any) error {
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

// 先写完并同步私有临时文件，再以不可覆盖的方式发布。并发启动者始终使用同一份内容。
func publishMasterKey(dir, path string) error {
	candidate, err := RandomURLToken(48)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".vault-")
	if err != nil {
		return fmt.Errorf("准备保险箱文件失败: %w", err)
	}
	defer os.Remove(f.Name())
	if _, err = f.WriteString(candidate + "\n"); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("保存保险箱文件失败: %w", err)
	}
	if err = os.Link(f.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("发布保险箱文件失败: %w", err)
	}
	return nil
}
