package accounts

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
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

// 旧版快照可能含同步审计的其他字段。只迁移已公开的余额与未消化手工批次净变动、编号及追加额，不带原服务器的停机流水编号。
type transferOfficialSnapshot struct {
	Amount             *float64           `json:"current_balance"`
	ManualBatchDeltaCU float64            `json:"manual_batch_delta_cu,omitempty"`
	ManualBatchIDs     []string           `json:"manual_batch_ids,omitempty"`
	ManualBatchAmounts map[string]float64 `json:"manual_batch_amounts,omitempty"`
}

func (v *transferOfficialSnapshot) Scan(src any) error {
	var raw sql.NullString
	if err := raw.Scan(src); err != nil {
		return err
	}
	*v = transferOfficialSnapshot{}
	var saved officialBalanceSnapshot
	if !raw.Valid || json.Unmarshal([]byte(raw.String), &saved) != nil {
		return nil
	}
	if !saved.Unavailable && saved.Amount != nil && *saved.Amount >= 0 && !math.IsNaN(*saved.Amount) && !math.IsInf(*saved.Amount, 0) {
		v.Amount = saved.Amount
	}
	// Manual grants can exist before any provider has reported a balance.
	// Their tracking is independent of official balance availability.
	if !math.IsNaN(saved.ManualBatchDeltaCU) && !math.IsInf(saved.ManualBatchDeltaCU, 0) {
		v.ManualBatchDeltaCU = round4(saved.ManualBatchDeltaCU)
	}
	if len(saved.ManualBatchIDs) > 0 {
		seen := make(map[string]struct{}, len(saved.ManualBatchIDs))
		for _, rawID := range saved.ManualBatchIDs {
			clean := strings.TrimSpace(rawID)
			if clean == "" || len(clean) > 128 {
				continue
			}
			if _, dup := seen[clean]; !dup {
				seen[clean] = struct{}{}
				v.ManualBatchIDs = append(v.ManualBatchIDs, clean)
			}
		}
	}
	if len(saved.ManualBatchAmounts) > 0 {
		amts := make(map[string]float64, len(saved.ManualBatchAmounts))
		for rawID, amt := range saved.ManualBatchAmounts {
			clean := strings.TrimSpace(rawID)
			if clean == "" || len(clean) > 128 || amt <= 0 || math.IsNaN(amt) || math.IsInf(amt, 0) {
				continue
			}
			amts[clean] = round4(amt)
		}
		if len(amts) > 0 {
			v.ManualBatchAmounts = amts
		}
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

func (a *transferAccount) restoreTransferOrigin(ctx context.Context, tx *sql.Tx, id, email string, batchIDMap map[string]string) error {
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
	manualDelta := a.OfficialSnapshot.ManualBatchDeltaCU
	if math.IsNaN(manualDelta) || math.IsInf(manualDelta, 0) {
		return fmt.Errorf("%w：迁移文件中的余额观测无效", ErrInvalidInput)
	}
	hasManual := round4(manualDelta) != 0 || len(a.OfficialSnapshot.ManualBatchIDs) > 0 || len(a.OfficialSnapshot.ManualBatchAmounts) > 0
	if a.ObservedAt == "" && amount == nil && !hasManual {
		return nil
	}
	when, ok := parseISOUTC(a.ObservedAt)
	if (!ok && (a.ObservedAt != "" || amount != nil)) || a.ObservedBalance < 0 || a.ObservedRate < 0 ||
		math.IsNaN(a.ObservedBalance) || math.IsInf(a.ObservedBalance, 0) ||
		math.IsNaN(a.ObservedRate) || math.IsInf(a.ObservedRate, 0) ||
		(amount != nil && (*amount < 0 || math.IsNaN(*amount) || math.IsInf(*amount, 0))) {
		return fmt.Errorf("%w：迁移文件中的余额观测无效", ErrInvalidInput)
	}
	var snapshot sql.NullString
	if amount != nil || hasManual {
		var restoredManualIDs []string
		if len(a.OfficialSnapshot.ManualBatchIDs) > 0 {
			seen := make(map[string]struct{}, len(a.OfficialSnapshot.ManualBatchIDs))
			for _, rawID := range a.OfficialSnapshot.ManualBatchIDs {
				clean := strings.TrimSpace(rawID)
				if clean == "" {
					continue
				}
				if len(clean) > 128 || strings.IndexFunc(clean, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
					return fmt.Errorf("%w：迁移文件中的余额观测无效", ErrInvalidInput)
				}
				// 仅保留在 batchIDMap 中命中目标库新批号的条目，丢弃源库悬空旧批号，严防写入无效编号。
				mapped, ok := batchIDMap[clean]
				if !ok || mapped == "" {
					continue
				}
				if _, dup := seen[mapped]; !dup {
					seen[mapped] = struct{}{}
					restoredManualIDs = append(restoredManualIDs, mapped)
				}
			}
		}
		var restoredManualAmounts map[string]float64
		if len(a.OfficialSnapshot.ManualBatchAmounts) > 0 {
			amts := make(map[string]float64, len(a.OfficialSnapshot.ManualBatchAmounts))
			for rawID, val := range a.OfficialSnapshot.ManualBatchAmounts {
				clean := strings.TrimSpace(rawID)
				if clean == "" {
					continue
				}
				if len(clean) > 128 || strings.IndexFunc(clean, func(r rune) bool { return r < 32 || r == 127 }) >= 0 ||
					val < 0 || math.IsNaN(val) || math.IsInf(val, 0) {
					return fmt.Errorf("%w：迁移文件中的余额观测无效", ErrInvalidInput)
				}
				mapped, ok := batchIDMap[clean]
				if !ok || mapped == "" || round4(val) <= 0 {
					continue
				}
				amts[mapped] = round4(val)
			}
			if len(amts) > 0 {
				restoredManualAmounts = amts
			}
		}
		raw, err := json.Marshal(officialBalanceSnapshot{
			Amount:             amount,
			ObservedStopIDs:    []string{},
			ManualBatchDeltaCU: round4(manualDelta),
			ManualBatchIDs:     restoredManualIDs,
			ManualBatchAmounts: restoredManualAmounts,
		})
		if err != nil {
			return err
		}
		snapshot = sql.NullString{String: string(raw), Valid: true}
	}
	// Preserve unobserved local manual tracking without inventing an official
	// observation timestamp or making an unavailable balance appear known.
	if a.ObservedAt == "" {
		_, err := tx.ExecContext(ctx, `UPDATE accounts SET last_cu_official_snapshot=? WHERE id=?`, snapshot, id)
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE accounts SET last_cu_observed_at=?, last_cu_observed_balance=?,
        last_cu_observed_rate=?, last_cu_official_snapshot=? WHERE id=?`,
		formatISOUTC(when), a.ObservedBalance, a.ObservedRate, snapshot, id)
	return err
}
