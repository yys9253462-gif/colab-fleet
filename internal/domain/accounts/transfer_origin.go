package accounts

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// 与账号主查询使用同一快照。两类 CLI 都有独立环境，只有网页授权的 CLI 有绑定记录。
const transferOriginColumns = `,
    COALESCE((SELECT b.mode FROM google_account_bindings b WHERE b.account_id = accounts.id), ''),
    COALESCE((SELECT b.google_subject_hash FROM google_account_bindings b WHERE b.account_id = accounts.id), ''),
    COALESCE((SELECT e.balance_synced FROM cli_account_environments e
        WHERE e.id = accounts.cli_profile_dir AND e.account_id = accounts.id AND e.result_status = 'registered'), 0),
    COALESCE(accounts.last_cu_observed_at, ''), accounts.last_cu_official_snapshot,
    accounts.last_cu_observed_balance, accounts.last_cu_observed_rate`

type transferOrigin struct {
	BindingMode      string                   `json:"binding_mode,omitempty"`
	SubjectHash      string                   `json:"google_subject_hash,omitempty"`
	BalanceSynced    int                      `json:"balance_synced,omitempty"`
	ObservedAt       string                   `json:"last_cu_observed_at,omitempty"`
	OfficialSnapshot transferOfficialSnapshot `json:"official_snapshot,omitzero"`
	ObservedBalance  float64                  `json:"last_cu_observed_balance,omitempty"`
	ObservedRate     float64                  `json:"last_cu_observed_rate,omitempty"`
}

// 旧版快照可能含同步审计的其他字段。只迁移已公开的余额，不带原服务器的停机流水编号。
type transferOfficialSnapshot struct {
	Amount *float64 `json:"current_balance"`
}

func (v *transferOfficialSnapshot) Scan(src any) error {
	var raw sql.NullString
	if err := raw.Scan(src); err != nil {
		return err
	}
	v.Amount = nil
	var saved officialBalanceSnapshot
	if raw.Valid && json.Unmarshal([]byte(raw.String), &saved) == nil && !saved.Unavailable && saved.Amount != nil && *saved.Amount >= 0 {
		v.Amount = saved.Amount
	}
	return nil
}

// 早期 v1 文件未单独保存授权来源，凭据中仍有网页授权标记。
func (a *transferAccount) credentialBindingMode() string {
	switch {
	case a.Credentials["colab_api"] == "public_v1beta" || a.Credentials["type"] == "google_oauth_pkce":
		return string(core.ModeLive)
	case a.Credentials["type"] == "simulation_oauth_pkce":
		return string(core.ModeSimulation)
	}
	return ""
}

func (a *transferAccount) needsTransferClient() bool {
	return a.BindingMode == string(core.ModeLive) || a.credentialBindingMode() == string(core.ModeLive) ||
		(len(a.Credentials) > 0 && len(a.CLIFiles) == 0 && a.BindingMode == "" && a.credentialBindingMode() == "")
}

func (a *transferAccount) restoreTransferOrigin(ctx context.Context, tx *sql.Tx, id, email string) error {
	mode := a.BindingMode
	credentialMode := a.credentialBindingMode()
	if mode == "" {
		mode = credentialMode
	}
	if mode != "" {
		if (mode != string(core.ModeLive) && mode != string(core.ModeSimulation)) || (credentialMode != "" && mode != credentialMode) {
			return fmt.Errorf("%w：迁移文件中的授权来源不一致", ErrInvalidInput)
		}
		if m, _ := a.Credentials["mode"].(string); m != "" && m != mode {
			return fmt.Errorf("%w：迁移文件中的授权模式不一致", ErrInvalidInput)
		}
		if addr, _ := a.Credentials["google_email"].(string); addr != "" && !strings.EqualFold(strings.TrimSpace(addr), email) {
			return fmt.Errorf("%w：原授权邮箱与迁移账号不一致", ErrInvalidInput)
		}
		if a.SubjectHash != "" {
			if raw, err := hex.DecodeString(a.SubjectHash); err != nil || len(raw) != sha256.Size {
				return fmt.Errorf("%w：迁移文件中的身份标识无效", ErrInvalidInput)
			}
		}
		// 身份已经在原服务器哈希过，不能再做一次哈希，否则再次授权时会误判为其他人。
		res, err := tx.ExecContext(ctx, `INSERT INTO google_account_bindings(account_id,mode,email_key,google_subject_hash)
          VALUES(?,?,?,NULLIF(?,'')) ON CONFLICT DO NOTHING`, id, mode, strings.ToLower(strings.TrimSpace(email)), strings.ToLower(a.SubjectHash))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%w：此 Google 身份或邮箱已绑定其他账号", ErrConflict)
		}
	} else if a.SubjectHash != "" {
		return fmt.Errorf("%w：迁移文件中的身份标识缺少授权来源", ErrInvalidInput)
	}

	if a.BalanceSynced < 0 || a.BalanceSynced > 1 || (a.BalanceSynced == 1 && len(a.CLIFiles) == 0) {
		return fmt.Errorf("%w：命令行账号余额同步状态无效", ErrInvalidInput)
	}
	amount := a.OfficialSnapshot.Amount
	if a.ObservedAt == "" && amount == nil {
		return nil
	}
	when, ok := parseISOUTC(a.ObservedAt)
	if !ok || a.ObservedBalance < 0 || a.ObservedRate < 0 || (amount != nil && *amount < 0) {
		return fmt.Errorf("%w：迁移文件中的余额观测无效", ErrInvalidInput)
	}
	var snapshot sql.NullString
	if amount != nil {
		raw, err := json.Marshal(officialBalanceSnapshot{Amount: amount, ObservedStopIDs: []string{}})
		if err != nil {
			return err
		}
		snapshot = sql.NullString{String: string(raw), Valid: true}
	}
	_, err := tx.ExecContext(ctx, `UPDATE accounts SET last_cu_observed_at=?, last_cu_observed_balance=?,
        last_cu_observed_rate=?, last_cu_official_snapshot=? WHERE id=?`,
		formatISOUTC(when), a.ObservedBalance, a.ObservedRate, snapshot, id)
	return err
}
