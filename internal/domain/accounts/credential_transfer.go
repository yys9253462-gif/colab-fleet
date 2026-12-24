package accounts

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 账号凭证迁移包：所有账号的谷歌授权令牌、独立代理、官方 CLI 环境与本站 OAuth 客户端，便于搬到另一台服务器。
// 默认导出明文文件（按管理员要求不设口令）；调用方传入迁移口令时改用 Argon2id + AES-256-GCM 整体加密。
const (
	transferFormat      = "colab-fleet-accounts"
	transferVersion     = 1
	transferMaxBytes    = 60 << 20 // 与迁移页面的文件限制一致
	transferMaxCLIBytes = 4 << 20  // 单个账号 CLI 环境最多 4 MiB（不含日志与历史）
	transferMinPass     = 12
)

var errTransferPassphrase = errors.New("迁移口令错误，或文件已损坏")

// CredentialExportInput 导出账号凭证。
type CredentialExportInput struct {
	Passphrase string `json:"passphrase,omitempty" maxLength:"256" doc:"可选：给导出文件加密的迁移口令（至少 12 位）；不填则导出明文文件"`
}

// CredentialExportOutput 导出结果：bundle 为明文或加密文件内容。
type CredentialExportOutput struct {
	FileName            string `json:"file_name"`
	Bundle              string `json:"bundle" doc:"迁移文件内容（JSON 文本），请原样保存"`
	Encrypted           bool   `json:"encrypted" doc:"文件是否用迁移口令加密；明文文件含全部账号令牌"`
	Accounts            int    `json:"accounts"`
	CLIAccounts         int    `json:"cli_accounts" doc:"其中官方命令行授权的账号数"`
	IncludesOAuthClient bool   `json:"includes_oauth_client" doc:"是否包含本站谷歌 OAuth 客户端（网页授权账号刷新令牌需要）"`
}

// CredentialImportInput 导入账号凭证。
type CredentialImportInput struct {
	Bundle     string `json:"bundle" minLength:"1" maxLength:"62914560" doc:"导出的迁移文件内容，最多 60 MiB"`
	Passphrase string `json:"passphrase,omitempty" maxLength:"256" doc:"文件加密时导出所设的迁移口令；明文文件不需要"`
}

// CredentialImportItem 单个账号的导入结果。
type CredentialImportItem struct {
	Alias     string `json:"alias"`
	Email     string `json:"email" doc:"已打码的邮箱"`
	Result    string `json:"result" enum:"created,skipped,failed"`
	Message   string `json:"message"`
	AccountID string `json:"account_id,omitempty"`
}

// CredentialImportOutput 导入汇总。
type CredentialImportOutput struct {
	Items       []CredentialImportItem `json:"items" nullable:"false"`
	Created     int                    `json:"created"`
	Skipped     int                    `json:"skipped"`
	Failed      int                    `json:"failed"`
	OAuthClient string                 `json:"oauth_client" enum:"none,saved,same,different,pending" doc:"none=无需采用客户端；saved=本机原未配置，已保存；same=与本机一致；different=与本机不同，网页授权账号可能无法刷新；pending=客户端尚未确认保存，可重试补齐"`
	Warnings    []string               `json:"warnings" nullable:"false"`
}

type transferEnvelope struct {
	Format        string `json:"format"`
	Version       int    `json:"version"`
	CreatedAt     string `json:"created_at"`
	SourceVersion string `json:"source_version"`
	KDF           struct {
		Name      string `json:"name"`
		Time      uint32 `json:"time"`
		MemoryKiB uint32 `json:"memory_kib"`
		Threads   uint8  `json:"threads"`
		Salt      string `json:"salt"`
	} `json:"kdf"`
	Nonce      string           `json:"nonce,omitempty"`
	Ciphertext string           `json:"ciphertext,omitempty"`
	Payload    *transferPayload `json:"payload,omitempty"` // 明文文件
}

type transferOAuthClient struct {
	ClientType   string `json:"client_type"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
}

type transferBatch struct {
	ID              string  `json:"id,omitempty"`
	GrantedCU       float64 `json:"granted_cu"`
	RemainingCU     float64 `json:"remaining_cu"`
	GrantedAt       string  `json:"granted_at"`
	ExpiresAt       string  `json:"expires_at"`
	ExpiryConfirmed bool    `json:"expiry_confirmed,omitempty"`
	Note            string  `json:"note"`
}

type transferAccount struct {
	transferOrigin
	GoogleAIPlan   string            `json:"google_ai_plan,omitempty"`
	Alias          string            `json:"alias"`
	Email          string            `json:"email"`
	Tier           string            `json:"tier"`
	Role           string            `json:"role"`
	Status         string            `json:"status"`
	Note           string            `json:"note"`
	StorageEmail   string            `json:"storage_email,omitempty"`
	ProxyURL       string            `json:"proxy_url,omitempty"`
	Credentials    map[string]any    `json:"credentials,omitempty"`
	CUBalance      float64           `json:"cu_balance"`
	CUTotalGranted float64           `json:"cu_total_granted"`
	Batches        []transferBatch   `json:"batches"`
	CLIFiles       map[string]string `json:"cli_files,omitempty"`
}

type transferPayload struct {
	Accounts    []transferAccount    `json:"accounts"`
	OAuthClient *transferOAuthClient `json:"oauth_client,omitempty"`
}

func transferAAD(env *transferEnvelope) []byte {
	return []byte(fmt.Sprintf("%s|%d|%s", env.Format, env.Version, env.CreatedAt))
}

func transferKey(passphrase string, env *transferEnvelope) ([]byte, error) {
	salt, err := base64.StdEncoding.DecodeString(env.KDF.Salt)
	if err != nil || len(salt) < 16 || env.KDF.Name != "argon2id" || env.KDF.Time < 1 || env.KDF.Time > 10 ||
		env.KDF.MemoryKiB < 8*1024 || env.KDF.MemoryKiB > 256*1024 || env.KDF.Threads < 1 || env.KDF.Threads > 16 {
		return nil, errors.New("迁移文件的加密参数无效")
	}
	return argon2.IDKey([]byte(passphrase), salt, env.KDF.Time, env.KDF.MemoryKiB, env.KDF.Threads, 32), nil
}

func sealTransfer(payload transferPayload, passphrase string, now time.Time) ([]byte, error) {
	plain, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	env := transferEnvelope{Format: transferFormat, Version: transferVersion, CreatedAt: formatISOUTC(now), SourceVersion: core.Version}
	salt := make([]byte, 16)
	nonce := make([]byte, 12)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	env.KDF.Name, env.KDF.Time, env.KDF.MemoryKiB, env.KDF.Threads = "argon2id", 3, 64*1024, 4
	env.KDF.Salt = base64.StdEncoding.EncodeToString(salt)
	key, err := transferKey(passphrase, &env)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	env.Nonce = base64.StdEncoding.EncodeToString(nonce)
	env.Ciphertext = base64.StdEncoding.EncodeToString(gcm.Seal(nil, nonce, plain, transferAAD(&env)))
	return json.MarshalIndent(env, "", "  ")
}

func plainTransfer(payload transferPayload, now time.Time) ([]byte, error) {
	env := transferEnvelope{Format: transferFormat, Version: transferVersion, CreatedAt: formatISOUTC(now), SourceVersion: core.Version, Payload: &payload}
	return json.MarshalIndent(env, "", "  ")
}

func openTransfer(bundle, passphrase string) (transferPayload, error) {
	var env transferEnvelope
	if err := json.Unmarshal([]byte(strings.TrimSpace(bundle)), &env); err != nil || env.Format != transferFormat {
		return transferPayload{}, fmt.Errorf("%w：这不是星穹算力台的账号迁移文件", ErrInvalidInput)
	}
	if env.Version != transferVersion {
		return transferPayload{}, fmt.Errorf("%w：迁移文件版本 %d 不受支持，请升级本机程序后再导入", ErrInvalidInput, env.Version)
	}
	if env.Payload != nil {
		if strings.TrimSpace(env.Ciphertext) != "" || strings.TrimSpace(env.Nonce) != "" {
			return transferPayload{}, fmt.Errorf("%w：迁移文件同时包含明文与密文字段，格式无效", ErrInvalidInput)
		}
		if strings.TrimSpace(passphrase) != "" {
			return transferPayload{}, fmt.Errorf("%w：该迁移文件为明文格式，但输入了迁移口令；为防明文绕过加密校验已拒绝导入，请清空口令后重试", ErrInvalidInput)
		}
		return *env.Payload, nil
	}
	if passphrase == "" {
		return transferPayload{}, fmt.Errorf("%w：这个迁移文件已加密，请输入导出时设置的迁移口令", ErrInvalidInput)
	}
	key, err := transferKey(passphrase, &env)
	if err != nil {
		return transferPayload{}, fmt.Errorf("%w：%s", ErrInvalidInput, err.Error())
	}
	nonce, err1 := base64.StdEncoding.DecodeString(env.Nonce)
	sealed, err2 := base64.StdEncoding.DecodeString(env.Ciphertext)
	if err1 != nil || err2 != nil || len(nonce) != 12 {
		return transferPayload{}, fmt.Errorf("%w：迁移文件已损坏", ErrInvalidInput)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return transferPayload{}, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return transferPayload{}, err
	}
	plain, err := gcm.Open(nil, nonce, sealed, transferAAD(&env))
	if err != nil {
		return transferPayload{}, fmt.Errorf("%w：%s", ErrInvalidInput, errTransferPassphrase.Error())
	}
	var payload transferPayload
	if err := json.Unmarshal(plain, &payload); err != nil {
		return transferPayload{}, fmt.Errorf("%w：迁移文件内容无法解析", ErrInvalidInput)
	}
	return payload, nil
}

// cliTransferSkipped 只迁移登录凭证与设置：日志、历史、锁文件和会话清单（属于原服务器的在用实例）都不带走。
func cliTransferSkipped(rel string) bool {
	lower := strings.ToLower(rel)
	base := path.Base(lower)
	return strings.HasSuffix(base, ".lock") || base == "sessions.json" || base == "colab.log" ||
		strings.Contains(lower, "/history/") || strings.HasPrefix(lower, ".cache/")
}

// allowedTransferPaths 为跨平台官方命令行配置与凭据相对路径白名单（统一按小写键核对，保留原路径大小写落盘）。
var allowedTransferPaths = map[string]struct{}{
	// 根目录配置与网页应用默认凭据
	"settings.json": {},
	"web-adc.json":  {},
	// Linux / XDG 及 Windows 重定向至 .local/share 的配置与密钥环路径
	".config/colab-cli/settings.json":                             {},
	".config/colab/settings.json":                                 {},
	".config/python_keyring/keyring_pass.cfg":                     {},
	".config/python_keyring/crypted_pass.cfg":                     {},
	".config/python_keyring/keyringrc.cfg":                        {},
	".local/share/colab-cli/settings.json":                        {},
	".local/share/colab/settings.json":                            {},
	".local/share/python_keyring/keyring_pass.cfg":                {},
	".local/share/python_keyring/crypted_pass.cfg":                {},
	".local/share/python_keyring/keyringrc.cfg":                   {},
	".local/share/python_keyring/python_keyring/keyring_pass.cfg": {},
	".local/share/python keyring/keyring_pass.cfg":                {},
	".local/share/python keyring/crypted_pass.cfg":                {},
	".local/share/python keyring/keyringrc.cfg":                   {},
	".local/share/python keyring/python keyring/keyring_pass.cfg": {},
	".local/share/keyrings/keyring_pass.cfg":                      {},
	".python_keyring/keyring_pass.cfg":                            {},
	".python_keyring/crypted_pass.cfg":                            {},
	// Windows 标准用户目录配置与密钥环路径
	"appdata/local/python keyring/keyring_pass.cfg":                {},
	"appdata/local/python keyring/crypted_pass.cfg":                {},
	"appdata/local/python keyring/keyringrc.cfg":                   {},
	"appdata/local/python keyring/python keyring/keyring_pass.cfg": {},
	"appdata/local/python_keyring/keyring_pass.cfg":                {},
	"appdata/local/python_keyring/crypted_pass.cfg":                {},
	"appdata/local/python_keyring/keyringrc.cfg":                   {},
	"appdata/local/python_keyring/python_keyring/keyring_pass.cfg": {},
	"appdata/roaming/python keyring/keyring_pass.cfg":              {},
	"appdata/roaming/python keyring/crypted_pass.cfg":              {},
	"appdata/roaming/python keyring/keyringrc.cfg":                 {},
	"appdata/roaming/python_keyring/keyring_pass.cfg":              {},
	"appdata/roaming/python_keyring/crypted_pass.cfg":              {},
	"appdata/roaming/python_keyring/keyringrc.cfg":                 {},
	"appdata/local/colab-cli/settings.json":                        {},
	"appdata/local/colab/settings.json":                            {},
	"appdata/roaming/colab-cli/settings.json":                      {},
	"appdata/roaming/colab/settings.json":                          {},
	// macOS 标准应用支持与偏好设置目录路径
	"library/application support/python_keyring/keyring_pass.cfg": {},
	"library/application support/python_keyring/crypted_pass.cfg": {},
	"library/application support/python_keyring/keyringrc.cfg":    {},
	"library/application support/python keyring/keyring_pass.cfg": {},
	"library/application support/python keyring/crypted_pass.cfg": {},
	"library/application support/python keyring/keyringrc.cfg":    {},
	"library/application support/colab-cli/settings.json":         {},
	"library/application support/colab/settings.json":             {},
	"library/preferences/colab-cli/settings.json":                 {},
	"library/preferences/colab/settings.json":                     {},
}

func readCLIProfileFiles(dir string) (map[string]string, error) {
	lease, ok, err := colab.TryCLIEnvironmentLease(filepath.Join(dir, ".nexus-operation.lock"))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w：命令行环境正在使用，请稍后重试导出", ErrConflict)
	}
	defer lease.Close()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	files := map[string]string{}
	total := 0
	err = filepath.WalkDir(dir, func(walkPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// 严禁跟随任何符号链接（包括目录与文件），防止借导出读取目录外敏感文件。
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, walkPath)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		clean, ok := safeTransferPath(rel)
		if !ok || !d.Type().IsRegular() {
			return nil
		}
		// 通过目录根句柄二次核验非符号链接普通文件并读取，防范遍历与读取间隙的路径替换逃逸。
		nativeRel := filepath.FromSlash(rel)
		info, err := root.Lstat(nativeRel)
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil
		}
		if info.Size() > int64(transferMaxCLIBytes-total) {
			return errors.New("CLI 环境文件过大")
		}
		data, err := root.ReadFile(nativeRel)
		if err != nil {
			return err
		}
		total += len(data)
		if total > transferMaxCLIBytes {
			return errors.New("CLI 环境文件过大")
		}
		for prior, encoded := range files {
			if !strings.EqualFold(targetTransferOSPath(prior), targetTransferOSPath(clean)) {
				continue
			}
			if encoded != base64.StdEncoding.EncodeToString(data) {
				return fmt.Errorf("%w：命令行环境中多个凭据文件映射到同一目标且内容不同，请核实后重新导出", ErrConflict)
			}
			return nil
		}
		if _, exists := files[clean]; !exists || rel == clean {
			files[clean] = base64.StdEncoding.EncodeToString(data)
		}
		return nil
	})
	return files, err
}

func safeTransferPath(rel string) (string, bool) {
	if rel == "" {
		return "", false
	}
	for _, r := range rel {
		if r < 32 || r == 127 {
			return "", false
		}
	}
	if filepath.IsAbs(rel) || strings.ContainsAny(rel, "\\:") {
		return "", false
	}
	clean := path.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "../") ||
		strings.Contains(clean, "/../") || clean != rel || cliTransferSkipped(clean) {
		return "", false
	}
	lower := strings.ToLower(clean)
	if _, ok := allowedTransferPaths[lower]; ok {
		if lower == "web-adc.json" {
			return "web-adc.json", true
		}
		return clean, true
	}
	return "", false
}

// remapTransferPathForOS 按目标操作系统将白名单内的命令行密钥环与配置文件重映射到官方 CLI 实际读取的权威路径。
func remapTransferPathForOS(clean, targetGOOS string) string {
	lower := strings.ToLower(clean)
	if lower == "web-adc.json" {
		return "web-adc.json"
	}
	if lower == "settings.json" {
		return "settings.json"
	}
	base := path.Base(lower)
	switch base {
	case "keyring_pass.cfg", "crypted_pass.cfg", "keyringrc.cfg":
		switch targetGOOS {
		case "windows":
			return ".local/share/Python Keyring/" + base
		case "darwin":
			return "Library/Application Support/python_keyring/" + base
		default:
			return ".local/share/python_keyring/" + base
		}
	case "settings.json":
		appDir := "colab-cli"
		if strings.Contains(lower, "/colab/settings.json") {
			appDir = "colab"
		}
		switch targetGOOS {
		case "windows":
			return ".local/share/" + appDir + "/settings.json"
		case "darwin":
			return "Library/Application Support/" + appDir + "/settings.json"
		default:
			return ".config/" + appDir + "/settings.json"
		}
	}
	return clean
}

// targetTransferOSPath 按当前运行平台重映射白名单内的命令行相对路径。
func targetTransferOSPath(clean string) string {
	return remapTransferPathForOS(clean, runtime.GOOS)
}

// hasNonEmptyCLICredential 校验导出的官方命令行文件中是否包含非空的关键认证凭据文件。
func hasNonEmptyCLICredential(files map[string]string, nativeOnly bool) bool {
	if len(files) == 0 {
		return false
	}
	for rel, encoded := range files {
		lower := strings.ToLower(rel)
		base := path.Base(lower)
		isKeyring := base == "keyring_pass.cfg" || base == "crypted_pass.cfg"
		isWebADC := lower == "web-adc.json"
		if nativeOnly {
			if !isKeyring {
				continue
			}
		} else if !isWebADC && !isKeyring {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(encoded)
		if err == nil && len(bytes.TrimSpace(raw)) > 0 {
			return true
		}
	}
	return false
}

// ExportCredentials 导出全部账号的迁移文件；passphrase 为空时导出明文。
func (s *Service) ExportCredentials(ctx context.Context, passphrase, actor string) (CredentialExportOutput, error) {
	if passphrase != "" && len([]rune(passphrase)) < transferMinPass {
		return CredentialExportOutput{}, fmt.Errorf("%w：迁移口令至少 %d 位", ErrInvalidInput, transferMinPass)
	}
	opts := &sql.TxOptions{ReadOnly: true}
	if s.store.Dialect == db.DialectPostgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	reader, err := s.store.Reader().BeginTx(ctx, opts)
	if err != nil {
		return CredentialExportOutput{}, err
	}
	defer reader.Rollback()
	// ManagedCLIAccountSQL 引用 accounts 表名，这里不给账号表起别名。
	rows, err := reader.QueryContext(ctx, `SELECT accounts.id, accounts.alias, accounts.email, accounts.tier, accounts.google_ai_plan, accounts.role, accounts.status, accounts.note,
		COALESCE(st.email, ''), COALESCE(accounts.proxy_encrypted, ''), COALESCE(accounts.credentials_encrypted, ''),
		accounts.cu_balance, accounts.cu_total_granted, CASE WHEN `+ManagedCLIAccountSQL+` THEN accounts.cli_profile_dir ELSE '' END`+transferOriginColumns+`
		FROM accounts LEFT JOIN accounts st ON st.id = accounts.storage_account_id ORDER BY accounts.created_at, accounts.id`)
	if err != nil {
		return CredentialExportOutput{}, err
	}
	type row struct {
		id, proxyEnc, credsEnc, cliID string
		acc                           transferAccount
	}
	var list []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.acc.Alias, &r.acc.Email, &r.acc.Tier, &r.acc.GoogleAIPlan, &r.acc.Role, &r.acc.Status, &r.acc.Note,
			&r.acc.StorageEmail, &r.proxyEnc, &r.credsEnc, &r.acc.CUBalance, &r.acc.CUTotalGranted, &r.cliID,
			&r.acc.BindingMode, &r.acc.SubjectHash, &r.acc.BalanceSynced, &r.acc.ObservedAt, &r.acc.OfficialSnapshot, &r.acc.ObservedBalance, &r.acc.ObservedRate); err != nil {
			_ = rows.Close()
			return CredentialExportOutput{}, err
		}
		list = append(list, r)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return CredentialExportOutput{}, err
	}
	if len(list) == 0 {
		return CredentialExportOutput{}, fmt.Errorf("%w：当前没有可导出的账号", ErrInvalidInput)
	}
	// 同一快照只读两次。解密和读取命令行目录前释放连接。
	batches, err := loadAllAccountBatchesMap(ctx, reader)
	if err != nil {
		return CredentialExportOutput{}, err
	}
	if err = reader.Commit(); err != nil {
		return CredentialExportOutput{}, err
	}
	payload := transferPayload{Accounts: make([]transferAccount, 0, len(list))}
	out := CredentialExportOutput{Accounts: len(list)}
	needClient := false
	for _, r := range list {
		acc := r.acc
		if r.proxyEnc != "" {
			if acc.ProxyURL, err = s.vault.Decrypt(r.proxyEnc); err != nil {
				return CredentialExportOutput{}, fmt.Errorf("解密账号「%s」的代理失败: %w", acc.Alias, err)
			}
		}
		if r.credsEnc != "" {
			if err := s.vault.DecryptJSON(r.credsEnc, &acc.Credentials); err != nil {
				return CredentialExportOutput{}, fmt.Errorf("解密账号「%s」的授权凭据失败: %w", acc.Alias, err)
			}
		}
		if r.cliID != "" {
			dir, err := checkedCLIProfile(s.settings.DataDir, r.cliID)
			if err != nil {
				return CredentialExportOutput{}, fmt.Errorf("读取账号「%s」的 CLI 环境失败: %w", acc.Alias, err)
			}
			if acc.CLIFiles, err = readCLIProfileFiles(dir); err != nil {
				return CredentialExportOutput{}, fmt.Errorf("读取账号「%s」的 CLI 环境失败: %w", acc.Alias, err)
			}
			nativeCLI := r.credsEnc == "" && acc.BindingMode == ""
			if len(acc.CLIFiles) == 0 {
				return CredentialExportOutput{}, fmt.Errorf("%w：账号「%s」的官方命令行环境未找到可迁移的授权凭据文件，已中止导出以免迁移后退化为无凭据账号，请先检查环境或重新授权", ErrConflict, acc.Alias)
			}
			if !hasNonEmptyCLICredential(acc.CLIFiles, nativeCLI) {
				if nativeCLI {
					return CredentialExportOutput{}, fmt.Errorf("%w：账号「%s」的官方命令行环境缺少非空的密钥环凭据文件（keyring_pass.cfg），已中止导出以免迁移后退化为无凭据账号，请先检查环境或重新授权", ErrConflict, acc.Alias)
				}
				return CredentialExportOutput{}, fmt.Errorf("%w：账号「%s」的官方命令行环境缺少非空的认证凭据文件（web-adc.json 或 keyring_pass.cfg），已中止导出以免迁移后失去登录态，请先检查环境或重新授权", ErrConflict, acc.Alias)
			}
			out.CLIAccounts++
		}
		if acc.needsTransferClient() {
			needClient = true
		}
		acc.Batches = make([]transferBatch, 0, len(batches[r.id]))
		existingBatchIDs := make(map[string]struct{}, len(batches[r.id]))
		for _, b := range batches[r.id] {
			existingBatchIDs[b.id] = struct{}{}
			var manualID string
			if slices.Contains(acc.OfficialSnapshot.ManualBatchIDs, b.id) {
				manualID = b.id
			}
			acc.Batches = append(acc.Batches, transferBatch{ID: manualID, GrantedCU: b.grantedCU, RemainingCU: b.remainingCU, GrantedAt: b.grantedAt, ExpiresAt: b.expiresAt, ExpiryConfirmed: b.expiryConfirmed, Note: b.note})
		}
		if len(acc.OfficialSnapshot.ManualBatchIDs) > 0 {
			acc.OfficialSnapshot.ManualBatchIDs = slices.DeleteFunc(acc.OfficialSnapshot.ManualBatchIDs, func(id string) bool {
				_, ok := existingBatchIDs[id]
				return !ok
			})
		}
		if len(acc.OfficialSnapshot.ManualBatchAmounts) > 0 {
			for id := range acc.OfficialSnapshot.ManualBatchAmounts {
				if _, ok := existingBatchIDs[id]; !ok {
					delete(acc.OfficialSnapshot.ManualBatchAmounts, id)
				}
			}
			if len(acc.OfficialSnapshot.ManualBatchAmounts) == 0 {
				acc.OfficialSnapshot.ManualBatchAmounts = nil
			}
		}
		payload.Accounts = append(payload.Accounts, acc)
	}
	if needClient {
		if cfg := s.resolveOAuthConfig(ctx); strings.TrimSpace(cfg.ClientID) != "" {
			payload.OAuthClient = &transferOAuthClient{ClientType: cfg.ClientType, ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret}
			out.IncludesOAuthClient = true
		}
	}
	now := s.now()
	var bundle []byte
	if passphrase != "" {
		bundle, err = sealTransfer(payload, passphrase, now)
		out.Encrypted = true
	} else {
		bundle, err = plainTransfer(payload, now)
	}
	if err != nil {
		return CredentialExportOutput{}, err
	}
	if len(bundle) > transferMaxBytes {
		return CredentialExportOutput{}, fmt.Errorf("%w：迁移文件超过 60 MiB，无法在新服务器导入，请先精简命令行环境", ErrInvalidInput)
	}
	out.Bundle = string(bundle)
	out.FileName = "colab-fleet-accounts-" + now.In(time.FixedZone("CST", 8*3600)).Format("20060102-150405") + ".json"
	s.writeAuditLog(ctx, actor, "account.credentials_export", "accounts", "ok",
		fmt.Sprintf("导出 %d 个账号的迁移文件（含官方 CLI 环境 %d 个，%s）", out.Accounts, out.CLIAccounts, map[bool]string{true: "已加密", false: "明文"}[out.Encrypted]),
		map[string]any{"accounts": out.Accounts, "cli_accounts": out.CLIAccounts, "oauth_client": out.IncludesOAuthClient, "encrypted": out.Encrypted})
	return out, nil
}

// ImportCredentials 从加密迁移文件导入账号；邮箱已存在的账号跳过，保持原状。
func (s *Service) ImportCredentials(ctx context.Context, in CredentialImportInput, actor string) (CredentialImportOutput, error) {
	if len(in.Bundle) > transferMaxBytes {
		return CredentialImportOutput{}, fmt.Errorf("%w：迁移文件超过 60 MiB", ErrInvalidInput)
	}
	payload, err := openTransfer(in.Bundle, in.Passphrase)
	if err != nil {
		return CredentialImportOutput{}, err
	}
	if len(payload.Accounts) == 0 {
		return CredentialImportOutput{}, fmt.Errorf("%w：迁移文件没有账号，请重新选择导出文件", ErrInvalidInput)
	}
	out, needClient, err := s.importTransferRows(ctx, payload.Accounts)
	if err != nil {
		return CredentialImportOutput{}, err
	}
	// 已提交的账号不可因为客户端写入失败而无法补救。重复导入时仅接受与本机
	// 已导入的网页刷新凭据一致的跳过项，不能仅凭相同邮箱安装无关客户端。
	if !needClient && out.Skipped > 0 && payload.OAuthClient != nil {
		for i, item := range out.Items {
			if item.Result == "skipped" && i < len(payload.Accounts) && s.matchesTransferOAuthRetry(ctx, payload.Accounts[i]) {
				needClient = true
				break
			}
		}
	}
	if needClient && payload.OAuthClient != nil && strings.TrimSpace(payload.OAuthClient.ClientID) != "" {
		state, err := s.adoptTransferOAuthClient(ctx, *payload.OAuthClient)
		if err != nil {
			out.OAuthClient = "pending"
			out.Warnings = append(out.Warnings, "账号已导入，但谷歌 OAuth 客户端尚未确认保存。请重新导入同一迁移文件补齐客户端，不会覆盖已存在账号或客户端；如果本机已有不同或损坏的配置，请先核实。")
		} else {
			out.OAuthClient = state
		}
		if state == "different" && needClient {
			out.Warnings = append(out.Warnings, "本机配置的谷歌 OAuth 客户端与原服务器不同。网页授权方式接入的账号在本机可能无法刷新令牌，需要重新授权，或把本机 .env 的 COLAB_NEXUS_GOOGLE_CLIENT_ID / SECRET 改成原服务器的值。")
		}
	} else if needClient {
		out.OAuthClient = "pending"
		out.Warnings = append(out.Warnings, "迁移文件不含谷歌 OAuth 客户端。网页授权方式接入的账号需要本机配置同一组客户端 ID 和密钥后才能刷新令牌。")
	}
	if out.Created > 0 {
		s.notifyBatchesChanged()
		out.Warnings = append(out.Warnings, "同一个谷歌账号请不要在两台服务器上同时使用：两边都会抢卡、保活和扫描，可能把对方开的卡当成游离卡纳管甚至停掉。确认旧服务器不再使用这些账号后再开始抢卡。")
	}
	s.writeAuditLog(ctx, actor, "account.credentials_import", "accounts", "ok",
		fmt.Sprintf("导入账号迁移文件：新建 %d 个、跳过 %d 个、失败 %d 个", out.Created, out.Skipped, out.Failed),
		map[string]any{"created": out.Created, "skipped": out.Skipped, "failed": out.Failed, "oauth_client": out.OAuthClient})
	return out, nil
}

// matchesTransferOAuthRetry 仅在现有账号仍持有同一刷新凭据时允许重复文件补齐客户端。
func (s *Service) matchesTransferOAuthRetry(ctx context.Context, acc transferAccount) bool {
	if !acc.needsTransferClient() || s.vault == nil {
		return false
	}
	email, err := sanitizeEmail(acc.Email)
	if err != nil {
		return false
	}
	refresh, _ := acc.Credentials["refresh_token"].(string)
	if strings.TrimSpace(refresh) == "" {
		return false
	}
	var count int
	var encrypted string
	if err := s.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(credentials_encrypted), '') FROM accounts WHERE LOWER(TRIM(email)) = LOWER(TRIM(?))`, email).Scan(&count, &encrypted); err != nil || count != 1 || encrypted == "" {
		return false
	}
	var stored map[string]any
	if err := s.vault.DecryptJSON(encrypted, &stored); err != nil {
		return false
	}
	savedRefresh, _ := stored["refresh_token"].(string)
	return subtle.ConstantTimeCompare([]byte(refresh), []byte(savedRefresh)) == 1
}

// adoptTransferOAuthClient 本机未配置谷歌 OAuth 客户端时保存迁移文件里的客户端（加密存入系统设置）。
func (s *Service) adoptTransferOAuthClient(ctx context.Context, client transferOAuthClient) (string, error) {
	inType := strings.ToLower(strings.TrimSpace(client.ClientType))
	switch inType {
	case "", "web", "desktop":
	default:
		return "", fmt.Errorf("%w：迁移文件中的 OAuth 客户端类型 %q 不受支持", ErrInvalidInput, client.ClientType)
	}
	inID := strings.TrimSpace(client.ClientID)
	inSecret := strings.TrimSpace(client.ClientSecret)
	if inID == "" {
		return "", fmt.Errorf("%w：迁移文件中的 OAuth 客户端编号为空", ErrInvalidInput)
	}
	compare := func(cfg colab.OAuthConfig) string {
		current := strings.TrimSpace(cfg.ClientID)
		if current == "" {
			return ""
		}
		curType := strings.ToLower(strings.TrimSpace(cfg.ClientType))
		if curType == "" {
			curType = "web"
		}
		normInType := inType
		if normInType == "" {
			normInType = "web"
		}
		sameSecret := strings.TrimSpace(cfg.ClientSecret) == inSecret || (curType == "desktop" && normInType == "desktop")
		if current == inID && curType == normInType && sameSecret {
			return "same"
		}
		return "different"
	}
	if state := compare(s.resolveOAuthConfig(ctx)); state != "" {
		return state, nil
	}
	secretEnc := ""
	if inSecret != "" {
		if s.vault == nil {
			return "", fmt.Errorf("%w：加密保险库尚未就绪", ErrConflict)
		}
		enc, err := s.vault.Encrypt(inSecret)
		if err != nil {
			return "", err
		}
		secretEnc = enc
	}
	raw, err := json.Marshal(map[string]string{
		"client_type": inType, "client_id": inID,
		"client_secret_encrypted": secretEnc, "redirect_uri": "",
	})
	if err != nil {
		return "", err
	}
	var inserted bool
	err = db.RunWithRetry(ctx, 5, func() error {
		// 无配置只允许创建，绝不以读到空配置为理由覆写并发保存的客户端。
		res, execErr := s.store.SQL.ExecContext(ctx, `INSERT INTO system_settings (key, value_json, updated_at) VALUES ('google_oauth_client', ?, ?)
			ON CONFLICT (key) DO NOTHING`, string(raw), formatISOUTC(s.now()))
		if execErr != nil {
			return execErr
		}
		n, rowsErr := res.RowsAffected()
		inserted = n == 1
		return rowsErr
	})
	if err != nil {
		return "", err
	}
	// 无论谁赢得插入，重新读取实际生效的配置；冲突或不可读的现有记录不得被覆盖。
	state := compare(s.resolveOAuthConfig(ctx))
	if inserted && state == "same" {
		return "saved", nil
	}
	if state == "" {
		return "", fmt.Errorf("%w：本机 OAuth 客户端配置尚无法确认，已保留现有记录", ErrConflict)
	}
	return state, nil
}
