package accounts

import (
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type preparedTransferBatch struct {
	sourceID        string
	grantedCU       float64
	remainingCU     float64
	grantedAt       string
	expiresAt       string
	expiryConfirmed bool
	note            string
}

// 只有基础字段校验通过后才设置 email。凭据和目录的准备错误等事务内查重后再报告，
// 保留已有账号优先跳过、同一文件内前一条失败后仍可导入下一条的语义。
type preparedTransferAccount struct {
	lease                                  *os.File
	alias, email, tier, role, note, status string
	proxyEnc, credsEnc, cliID              string
	proxyMasked                            sql.NullString
	batches                                []preparedTransferBatch
	err                                    error
}

func (s *Service) prepareTransferAccount(ctx context.Context, acc transferAccount, row *preparedTransferAccount) error {
	alias, err := sanitizeAlias(acc.Alias)
	if err != nil {
		return err
	}
	email, err := sanitizeEmail(acc.Email)
	if err != nil {
		return err
	}
	tier, err := normalizeTier(acc.Tier)
	if err != nil {
		return err
	}
	role, err := normalizeRole(acc.Role)
	if err != nil {
		return err
	}
	note, err := sanitizeNote(acc.Note)
	if err != nil {
		return err
	}
	status := acc.Status
	switch status {
	case "active", "frozen", "paused", "expired":
	default:
		status = "active" // 冷却状态与原服务器的请求节奏有关，到新服务器重新开始
	}
	// 有批次时仅限制每次发放量，累计金额可以超过单笔额度。无批次的历史余额仍按单次录入校验。
	for _, v := range []float64{acc.CUBalance, acc.CUTotalGranted} {
		if v < 0 || (len(acc.Batches) == 0 && v > MaxSingleBatchGrantedCU) || math.IsNaN(v) || math.IsInf(v*10000, 0) {
			return fmt.Errorf("%w：计算单元余额无效", ErrInvalidInput)
		}
	}

	row.alias, row.email, row.tier, row.role, row.note, row.status = alias, email, tier, role, note, status
	row.batches = make([]preparedTransferBatch, 0, len(acc.Batches))
	seenBatchIDs := make(map[string]struct{}, len(acc.Batches))
	for _, b := range acc.Batches {
		granted, ok := parseISOUTC(b.GrantedAt)
		expires, valid := parseISOUTC(b.ExpiresAt)
		if !ok || !valid || !expires.After(granted) || b.GrantedCU < 0 || b.GrantedCU > MaxSingleBatchGrantedCU || b.RemainingCU < 0 || b.RemainingCU > b.GrantedCU || math.IsNaN(b.GrantedCU+b.RemainingCU) || math.IsInf(b.GrantedCU+b.RemainingCU, 0) {
			return fmt.Errorf("%w：计算单元批次的发放量、剩余量或有效期无效", ErrInvalidInput)
		}
		cleanNote, noteErr := sanitizeNote(b.Note)
		if noteErr != nil {
			return fmt.Errorf("%w：计算单元批次备注包含非法字符", ErrInvalidInput)
		}
		sourceID := strings.TrimSpace(b.ID)
		if len(sourceID) > 128 || strings.IndexFunc(sourceID, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
			return fmt.Errorf("%w：计算单元批次标识包含非法字符", ErrInvalidInput)
		}
		if sourceID != "" {
			if _, dup := seenBatchIDs[sourceID]; dup {
				return fmt.Errorf("%w：同一账号的计算单元批次标识存在重复", ErrInvalidInput)
			}
			seenBatchIDs[sourceID] = struct{}{}
		}
		row.batches = append(row.batches, preparedTransferBatch{
			sourceID:        sourceID,
			grantedCU:       round4(b.GrantedCU),
			remainingCU:     round4(b.RemainingCU),
			grantedAt:       formatISOUTC(granted),
			expiresAt:       formatISOUTC(expires),
			expiryConfirmed: b.ExpiryConfirmed,
			note:            truncateRunes(cleanNote, 200),
		})
	}
	if strings.TrimSpace(acc.ProxyURL) != "" {
		clean, err := validateProxyURL(acc.ProxyURL)
		if err != nil {
			return err
		}
		if row.proxyEnc, err = s.vault.Encrypt(clean); err != nil {
			return err
		}
		row.proxyMasked = sql.NullString{String: MaskProxyURL(clean), Valid: true}
	}
	if len(acc.Credentials) > 0 {
		if row.credsEnc, err = s.vault.EncryptJSON(acc.Credentials); err != nil {
			return err
		}
	}

	if len(acc.CLIFiles) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	names := make([]string, 0, len(acc.CLIFiles))
	for name := range acc.CLIFiles {
		names = append(names, name)
	}
	sort.Strings(names)
	type decodedCLIFile struct {
		targetRel string
		raw       []byte
	}
	decoded := make([]decodedCLIFile, 0, len(names))
	normalizedEncoded := make(map[string]string, len(names))
	seenTargets := make(map[string]string, len(names))
	remaining := transferMaxCLIBytes
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, ok := safeTransferPath(name)
		encoded := acc.CLIFiles[name]
		if !ok {
			return fmt.Errorf("%w：CLI 环境文件 %q 无效", ErrInvalidInput, name)
		}
		targetRel := targetTransferOSPath(rel)
		targetKey := strings.ToLower(targetRel)
		if prev, dup := seenTargets[targetKey]; dup {
			return fmt.Errorf("%w：CLI 环境文件 %q 与 %q 归一化后路径冲突，已拒绝导入", ErrInvalidInput, prev, name)
		}
		seenTargets[targetKey] = name
		raw, err := decodeTransferCLIFile(encoded, remaining)
		if err != nil || len(raw) > remaining {
			return fmt.Errorf("%w：CLI 环境文件 %q 无效", ErrInvalidInput, name)
		}
		remaining -= len(raw)
		decoded = append(decoded, decodedCLIFile{targetRel: targetRel, raw: raw})
		normalizedEncoded[targetRel] = encoded
	}
	nativeCLI := len(acc.Credentials) == 0 && strings.TrimSpace(acc.BindingMode) == ""
	if !hasNonEmptyCLICredential(normalizedEncoded, nativeCLI) {
		if nativeCLI {
			return fmt.Errorf("%w：CLI 环境缺少非空的密钥环凭据文件（keyring_pass.cfg），已拒绝导入以免生成无法修复的残缺账号", ErrInvalidInput)
		}
		return fmt.Errorf("%w：CLI 环境缺少非空的认证凭据文件（web-adc.json 或 keyring_pass.cfg），已拒绝导入以免失去登录态", ErrInvalidInput)
	}

	root, err := cliProfilesRoot(s.settings.DataDir, true)
	if err != nil {
		return err
	}
	cliID := "cli-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	cliDir := filepath.Join(root, cliID)
	// 先登记可回收记录并持有外部租约。崩溃后未提交的目录由常规过期回收处理。
	lease, ok, err := colab.TryCLIEnvironmentLease(cliDir + ".login.lock")
	if err != nil {
		return err
	}
	if !ok {
		return ErrConflict
	}
	row.lease = lease
	if _, err := s.store.SQL.ExecContext(ctx, `INSERT INTO cli_account_environments(id,alias,expires_at,result_status) VALUES(?,?,?,'expired')`, cliID, cliID, formatISOUTC(s.now())); err != nil {
		return err
	}
	if err := os.Mkdir(cliDir, 0o700); err != nil {
		return err
	}
	// 只接管本次独占创建的目录。调用方统一在释放写连接后清理未提交的目录。
	row.cliID = cliID
	cliRoot, err := os.OpenRoot(cliDir)
	if err != nil {
		return err
	}
	defer cliRoot.Close()

	for _, f := range decoded {
		if err := ctx.Err(); err != nil {
			return err
		}
		parent := path.Dir(f.targetRel)
		if parent != "." && parent != "" {
			if err := cliRoot.MkdirAll(filepath.FromSlash(parent), 0o700); err != nil {
				return err
			}
		}
		if err := cliRoot.WriteFile(filepath.FromSlash(f.targetRel), f.raw, 0o600); err != nil {
			return err
		}
	}
	// 会话清单属于原服务器的在用实例，新环境从空清单开始。
	return cliRoot.WriteFile("sessions.json", []byte("{}"), 0o600)
}

// 标准导出无换行。较长的输入只允许额外包含 Base64 忽略的回车、换行，
// 避免按照整个迁移包的大小分配解码缓冲区。补齐字符的差额由调用方按实际字节核对。
func decodeTransferCLIFile(encoded string, remaining int) ([]byte, error) {
	limit := base64.StdEncoding.EncodedLen(remaining)
	if len(encoded) > limit {
		if len(encoded)-strings.Count(encoded, "\r")-strings.Count(encoded, "\n") > limit {
			return nil, ErrInvalidInput
		}
		var compact strings.Builder
		compact.Grow(limit)
		for i := range len(encoded) {
			if c := encoded[i]; c != '\r' && c != '\n' {
				compact.WriteByte(c)
			}
		}
		encoded = compact.String()
	}
	return base64.StdEncoding.DecodeString(encoded)
}
