package accounts

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/argon2"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// 账号凭证迁移包：所有账号的谷歌授权令牌、独立代理、官方 CLI 环境与本站 OAuth 客户端，便于搬到另一台服务器。
// 默认导出明文文件（按管理员要求不设口令）；调用方传入迁移口令时改用 Argon2id + AES-256-GCM 整体加密。
const (
	transferFormat      = "colab-fleet-accounts"
	transferVersion     = 1
	transferMaxCLIBytes = 4 << 20 // 单个账号 CLI 环境最多 4 MiB（不含日志与历史）
	transferMinPass     = 12
)

var errTransferPassphrase = errors.New("迁移口令错误，或文件已损坏")

// CredentialExportInput 导出账号凭证。
type CredentialExportInput struct {
	Passphrase string `json:"passphrase,omitempty" maxLength:"256" doc:"可选：给导出文件加密的迁移口令（至少 12 位）；不填则导出明文文件"`
}

// CredentialExportOutput 导出结果：bundle 为加密后的文件内容。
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
	Bundle     string `json:"bundle" minLength:"1" maxLength:"60000000" doc:"导出的迁移文件内容"`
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
	OAuthClient string                 `json:"oauth_client" enum:"none,saved,same,different" doc:"none=文件不含客户端；saved=本机原未配置，已保存；same=与本机一致；different=与本机不同，网页授权账号可能无法刷新"`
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
	GrantedCU   float64 `json:"granted_cu"`
	RemainingCU float64 `json:"remaining_cu"`
	GrantedAt   string  `json:"granted_at"`
	ExpiresAt   string  `json:"expires_at"`
	Note        string  `json:"note"`
}

type transferAccount struct {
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
	base := filepath.Base(rel)
	return strings.HasSuffix(base, ".lock") || base == "sessions.json" || base == "colab.log" ||
		strings.Contains(rel, "/history/") || strings.HasPrefix(rel, ".cache/")
}

func readCLIProfileFiles(dir string) (map[string]string, error) {
	files := map[string]string{}
	total := 0
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if cliTransferSkipped(rel) || !d.Type().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		total += len(data)
		if total > transferMaxCLIBytes {
			return errors.New("CLI 环境文件过大")
		}
		files[rel] = base64.StdEncoding.EncodeToString(data)
		return nil
	})
	return files, err
}

func safeTransferPath(rel string) (string, bool) {
	clean := filepath.ToSlash(filepath.Clean(rel))
	if clean == "." || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "../") || clean == ".." ||
		strings.Contains(clean, "/../") || filepath.IsAbs(rel) || strings.ContainsAny(rel, "\x00\\:") || cliTransferSkipped(clean) {
		return "", false
	}
	return clean, true
}

// ExportCredentials 导出全部账号的迁移文件；passphrase 为空时导出明文。
func (s *Service) ExportCredentials(ctx context.Context, passphrase, actor string) (CredentialExportOutput, error) {
	if passphrase != "" && len([]rune(passphrase)) < transferMinPass {
		return CredentialExportOutput{}, fmt.Errorf("%w：迁移口令至少 %d 位", ErrInvalidInput, transferMinPass)
	}
	reader := s.store.Reader()
	// ManagedCLIAccountSQL 引用 accounts 表名，这里不给账号表起别名。
	rows, err := reader.QueryContext(ctx, `SELECT accounts.id, accounts.alias, accounts.email, accounts.tier, accounts.role, accounts.status, accounts.note,
		COALESCE(st.email, ''), COALESCE(accounts.proxy_encrypted, ''), COALESCE(accounts.credentials_encrypted, ''),
		accounts.cu_balance, accounts.cu_total_granted, CASE WHEN `+ManagedCLIAccountSQL+` THEN accounts.cli_profile_dir ELSE '' END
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
		if err := rows.Scan(&r.id, &r.acc.Alias, &r.acc.Email, &r.acc.Tier, &r.acc.Role, &r.acc.Status, &r.acc.Note,
			&r.acc.StorageEmail, &r.proxyEnc, &r.credsEnc, &r.acc.CUBalance, &r.acc.CUTotalGranted, &r.cliID); err != nil {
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
			if r.cliID == "" {
				needClient = true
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
			out.CLIAccounts++
		}
		batches, err := reader.QueryContext(ctx, `SELECT granted_cu, remaining_cu, granted_at, expires_at, note FROM cu_batches WHERE account_id = ? ORDER BY granted_at, id`, r.id)
		if err != nil {
			return CredentialExportOutput{}, err
		}
		acc.Batches = []transferBatch{}
		for batches.Next() {
			var b transferBatch
			if err := batches.Scan(&b.GrantedCU, &b.RemainingCU, &b.GrantedAt, &b.ExpiresAt, &b.Note); err != nil {
				_ = batches.Close()
				return CredentialExportOutput{}, err
			}
			acc.Batches = append(acc.Batches, b)
		}
		_ = batches.Close()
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
	out.Bundle = string(bundle)
	out.FileName = "colab-fleet-accounts-" + now.In(time.FixedZone("CST", 8*3600)).Format("20060102-150405") + ".json"
	s.writeAuditLog(ctx, actor, "account.credentials_export", "accounts", "ok",
		fmt.Sprintf("导出 %d 个账号的迁移文件（含官方 CLI 环境 %d 个，%s）", out.Accounts, out.CLIAccounts, map[bool]string{true: "已加密", false: "明文"}[out.Encrypted]),
		map[string]any{"accounts": out.Accounts, "cli_accounts": out.CLIAccounts, "oauth_client": out.IncludesOAuthClient, "encrypted": out.Encrypted})
	return out, nil
}

// ImportCredentials 从加密迁移文件导入账号；邮箱已存在的账号跳过，保持原状。
func (s *Service) ImportCredentials(ctx context.Context, in CredentialImportInput, actor string) (CredentialImportOutput, error) {
	payload, err := openTransfer(in.Bundle, in.Passphrase)
	if err != nil {
		return CredentialImportOutput{}, err
	}
	out := CredentialImportOutput{Items: []CredentialImportItem{}, Warnings: []string{}, OAuthClient: "none"}
	needClient := false
	created := map[string]string{} // email(lower) -> 新账号编号
	for _, acc := range payload.Accounts {
		item := CredentialImportItem{Alias: acc.Alias, Email: MaskEmail(acc.Email)}
		id, msg, err := s.importTransferAccount(ctx, acc)
		switch {
		case err != nil:
			item.Result, item.Message = "failed", err.Error()
			out.Failed++
		case id == "":
			item.Result, item.Message = "skipped", msg
			out.Skipped++
		default:
			item.Result, item.Message, item.AccountID = "created", msg, id
			created[strings.ToLower(strings.TrimSpace(acc.Email))] = id
			out.Created++
			if len(acc.Credentials) > 0 && len(acc.CLIFiles) == 0 {
				needClient = true
			}
		}
		out.Items = append(out.Items, item)
	}
	// 存储账号绑定按邮箱对应，放在全部账号建好之后。
	for _, acc := range payload.Accounts {
		id := created[strings.ToLower(strings.TrimSpace(acc.Email))]
		if id == "" || strings.TrimSpace(acc.StorageEmail) == "" {
			continue
		}
		var storageID string
		if err := s.store.Reader().QueryRowContext(ctx, `SELECT id FROM accounts WHERE LOWER(TRIM(email)) = LOWER(TRIM(?)) AND role IN ('storage','hybrid')`, acc.StorageEmail).Scan(&storageID); err == nil && storageID != id {
			_, _ = s.store.SQL.ExecContext(ctx, `UPDATE accounts SET storage_account_id = ? WHERE id = ?`, storageID, id)
		} else {
			out.Warnings = append(out.Warnings, fmt.Sprintf("账号「%s」原绑定的存储账号不在本机，已不绑定存储账号。", acc.Alias))
		}
	}
	if payload.OAuthClient != nil && strings.TrimSpace(payload.OAuthClient.ClientID) != "" {
		state, err := s.adoptTransferOAuthClient(ctx, *payload.OAuthClient)
		if err != nil {
			out.Warnings = append(out.Warnings, "保存谷歌 OAuth 客户端失败："+err.Error())
		} else {
			out.OAuthClient = state
		}
		if state == "different" && needClient {
			out.Warnings = append(out.Warnings, "本机配置的谷歌 OAuth 客户端与原服务器不同。网页授权方式接入的账号在本机可能无法刷新令牌，需要重新授权，或把本机 .env 的 COLAB_NEXUS_GOOGLE_CLIENT_ID / SECRET 改成原服务器的值。")
		}
	} else if needClient {
		out.Warnings = append(out.Warnings, "迁移文件不含谷歌 OAuth 客户端。网页授权方式接入的账号需要本机配置同一组客户端 ID 和密钥后才能刷新令牌。")
	}
	if out.Created > 0 {
		out.Warnings = append(out.Warnings, "同一个谷歌账号请不要在两台服务器上同时使用：两边都会抢卡、保活和扫描，可能把对方开的卡当成游离卡纳管甚至停掉。确认旧服务器不再使用这些账号后再开始抢卡。")
	}
	s.writeAuditLog(ctx, actor, "account.credentials_import", "accounts", "ok",
		fmt.Sprintf("导入账号迁移文件：新建 %d 个、跳过 %d 个、失败 %d 个", out.Created, out.Skipped, out.Failed),
		map[string]any{"created": out.Created, "skipped": out.Skipped, "failed": out.Failed, "oauth_client": out.OAuthClient})
	return out, nil
}

func (s *Service) importTransferAccount(ctx context.Context, acc transferAccount) (string, string, error) {
	alias, err := sanitizeAlias(acc.Alias)
	if err != nil {
		return "", "", err
	}
	email, err := sanitizeEmail(acc.Email)
	if err != nil {
		return "", "", err
	}
	tier, err := normalizeTier(acc.Tier)
	if err != nil {
		return "", "", err
	}
	role, err := normalizeRole(acc.Role)
	if err != nil {
		return "", "", err
	}
	note, err := sanitizeNote(acc.Note)
	if err != nil {
		return "", "", err
	}
	status := acc.Status
	switch status {
	case "active", "frozen", "paused", "expired":
	default:
		status = "active" // 冷却状态与原服务器的请求节奏有关，到新服务器重新开始
	}
	for _, v := range []float64{acc.CUBalance, acc.CUTotalGranted} {
		if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return "", "", fmt.Errorf("%w：计算单元余额无效", ErrInvalidInput)
		}
	}
	var exists bool
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM accounts WHERE LOWER(TRIM(email)) = LOWER(TRIM(?)))`, email).Scan(&exists); err != nil {
		return "", "", err
	}
	if exists {
		return "", "本机已有同一邮箱的账号，保持原样未覆盖", nil
	}
	var proxyEnc string
	var proxyMasked sql.NullString
	if strings.TrimSpace(acc.ProxyURL) != "" {
		clean, err := validateProxyURL(acc.ProxyURL)
		if err != nil {
			return "", "", err
		}
		if proxyEnc, err = s.vault.Encrypt(clean); err != nil {
			return "", "", err
		}
		proxyMasked = sql.NullString{String: MaskProxyURL(clean), Valid: true}
	}
	credsEnc := ""
	if len(acc.Credentials) > 0 {
		if credsEnc, err = s.vault.EncryptJSON(acc.Credentials); err != nil {
			return "", "", err
		}
	}
	// 官方 CLI 环境：先在本机写好目录，事务提交失败再删除。
	cliID, cliDir := "", ""
	if len(acc.CLIFiles) > 0 {
		root, err := cliProfilesRoot(s.settings.DataDir, true)
		if err != nil {
			return "", "", err
		}
		cliID = "cli-" + strings.ReplaceAll(uuid.NewString(), "-", "")
		cliDir = filepath.Join(root, cliID)
		if err := os.Mkdir(cliDir, 0o700); err != nil {
			return "", "", err
		}
		names := make([]string, 0, len(acc.CLIFiles))
		for name := range acc.CLIFiles {
			names = append(names, name)
		}
		sort.Strings(names)
		total := 0
		for _, name := range names {
			rel, ok := safeTransferPath(name)
			raw, decErr := base64.StdEncoding.DecodeString(acc.CLIFiles[name])
			total += len(raw)
			if !ok || decErr != nil || total > transferMaxCLIBytes {
				_ = os.RemoveAll(cliDir)
				return "", "", fmt.Errorf("%w：CLI 环境文件 %q 无效", ErrInvalidInput, name)
			}
			target := filepath.Join(cliDir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				_ = os.RemoveAll(cliDir)
				return "", "", err
			}
			if err := os.WriteFile(target, raw, 0o600); err != nil {
				_ = os.RemoveAll(cliDir)
				return "", "", err
			}
		}
		// 会话清单属于原服务器的在用实例，新环境从空清单开始。
		if err := os.WriteFile(filepath.Join(cliDir, "sessions.json"), []byte("{}"), 0o600); err != nil {
			_ = os.RemoveAll(cliDir)
			return "", "", err
		}
	}
	now := s.now()
	nowISO := formatISOUTC(now)
	accID := "acc-" + uuid.NewString()[:10]
	err = func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM accounts WHERE LOWER(TRIM(email)) = LOWER(TRIM(?)))`, email).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return errTransferDuplicate
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO accounts (
				id, alias, email, tier, role, status, note, proxy_encrypted, proxy_url_masked, credentials_encrypted,
				cu_balance, cu_total_granted, burn_rate_per_hour, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0.0, ?, ?)`,
			accID, alias, email, tier, role, status, note, proxyEnc, proxyMasked, credsEnc,
			round4(acc.CUBalance), round4(acc.CUTotalGranted), nowISO, nowISO); err != nil {
			return err
		}
		for _, b := range acc.Batches {
			if b.GrantedCU < 0 || b.RemainingCU < 0 || math.IsNaN(b.GrantedCU+b.RemainingCU) || math.IsInf(b.GrantedCU+b.RemainingCU, 0) ||
				strings.TrimSpace(b.GrantedAt) == "" || strings.TrimSpace(b.ExpiresAt) == "" {
				return fmt.Errorf("%w：计算单元批次无效", ErrInvalidInput)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				"batch-"+uuid.NewString()[:10], accID, round4(b.GrantedCU), round4(b.RemainingCU), b.GrantedAt, b.ExpiresAt, truncateRunes(b.Note, 200)); err != nil {
				return err
			}
		}
		if cliID != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO cli_account_environments (id, alias, expires_at, result_status, account_id) VALUES (?, ?, ?, 'registered', ?)`,
				cliID, cliID, nowISO, accID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE accounts SET cli_profile_dir = ? WHERE id = ?`, cliID, accID); err != nil {
				return err
			}
		}
		return tx.Commit()
	}()
	if err != nil {
		if cliDir != "" {
			_ = os.RemoveAll(cliDir)
		}
		if errors.Is(err, errTransferDuplicate) {
			return "", "本机已有同一邮箱的账号，保持原样未覆盖", nil
		}
		return "", "", err
	}
	msg := "已导入"
	switch {
	case cliID != "":
		msg = "已导入官方命令行授权环境，可直接同步余额和抢卡"
	case credsEnc != "":
		msg = "已导入网页授权令牌"
	default:
		msg = "已导入（原账号没有授权凭据，需要重新授权后才能使用）"
	}
	return accID, msg, nil
}

var errTransferDuplicate = errors.New("duplicate")

// adoptTransferOAuthClient 本机未配置谷歌 OAuth 客户端时保存迁移文件里的客户端（加密存入系统设置）。
func (s *Service) adoptTransferOAuthClient(ctx context.Context, client transferOAuthClient) (string, error) {
	cfg := s.resolveOAuthConfig(ctx)
	if current := strings.TrimSpace(cfg.ClientID); current != "" {
		if current == strings.TrimSpace(client.ClientID) {
			return "same", nil
		}
		return "different", nil
	}
	secretEnc := ""
	if strings.TrimSpace(client.ClientSecret) != "" {
		enc, err := s.vault.Encrypt(strings.TrimSpace(client.ClientSecret))
		if err != nil {
			return "", err
		}
		secretEnc = enc
	}
	raw, err := json.Marshal(map[string]string{
		"client_type": strings.TrimSpace(client.ClientType), "client_id": strings.TrimSpace(client.ClientID),
		"client_secret_encrypted": secretEnc, "redirect_uri": "",
	})
	if err != nil {
		return "", err
	}
	_, err = s.store.SQL.ExecContext(ctx, `INSERT INTO system_settings (key, value_json, updated_at) VALUES ('google_oauth_client', ?, ?)
		ON CONFLICT (key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`, string(raw), formatISOUTC(s.now()))
	if err != nil {
		return "", err
	}
	return "saved", nil
}
