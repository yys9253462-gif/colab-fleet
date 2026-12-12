package accounts

import (
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/google/uuid"
)

// 只有基础字段校验通过后才设置 email。凭据和目录的准备错误等事务内查重后再报告，
// 保留已有账号优先跳过、同一文件内前一条失败后仍可导入下一条的语义。
type preparedTransferAccount struct {
	alias, email, tier, role, note, status string
	proxyEnc, credsEnc, cliID              string
	proxyMasked                            sql.NullString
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
	for _, v := range []float64{acc.CUBalance, acc.CUTotalGranted} {
		if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("%w：计算单元余额无效", ErrInvalidInput)
		}
	}

	row.alias, row.email, row.tier, row.role, row.note, row.status = alias, email, tier, role, note, status
	for _, b := range acc.Batches {
		granted, ok := parseISOUTC(b.GrantedAt)
		expires, valid := parseISOUTC(b.ExpiresAt)
		if !ok || !valid || !expires.After(granted) || b.GrantedCU < 0 || b.RemainingCU < 0 || b.RemainingCU > b.GrantedCU || math.IsNaN(b.GrantedCU+b.RemainingCU) || math.IsInf(b.GrantedCU+b.RemainingCU, 0) {
			return fmt.Errorf("%w：计算单元批次的发放量、剩余量或有效期无效", ErrInvalidInput)
		}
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
	root, err := cliProfilesRoot(s.settings.DataDir, true)
	if err != nil {
		return err
	}
	cliID := "cli-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	cliDir := filepath.Join(root, cliID)
	if err := os.Mkdir(cliDir, 0o700); err != nil {
		return err
	}
	// 只接管本次独占创建的目录。调用方统一在释放写连接后清理未提交的目录。
	row.cliID = cliID
	names := make([]string, 0, len(acc.CLIFiles))
	for name := range acc.CLIFiles {
		names = append(names, name)
	}
	sort.Strings(names)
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
		raw, err := decodeTransferCLIFile(encoded, remaining)
		if err != nil || len(raw) > remaining {
			return fmt.Errorf("%w：CLI 环境文件 %q 无效", ErrInvalidInput, name)
		}
		remaining -= len(raw)
		target := filepath.Join(cliDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(target, raw, 0o600); err != nil {
			return err
		}
	}
	// 会话清单属于原服务器的在用实例，新环境从空清单开始。
	return os.WriteFile(filepath.Join(cliDir, "sessions.json"), []byte("{}"), 0o600)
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
