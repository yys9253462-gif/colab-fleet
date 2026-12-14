package accounts

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type oauthBinding struct {
	sessionID, targetID, subject string
	mode                         core.RuntimeMode
	web                          *cliWebBinding
}

func scopesForRole(role string) string {
	switch role {
	case "storage":
		return colab.GoogleIdentityScopes + " " + colab.GoogleDriveFileScope
	case "hybrid":
		return colab.DefaultGoogleScopes + " " + colab.GoogleDriveFileScope
	default:
		return colab.DefaultGoogleScopes
	}
}

func validateGrantedRoleScopes(role, granted string) error {
	// RFC 6749 section 5.1 allows omission when the grant exactly matches the requested scopes.
	if strings.TrimSpace(granted) == "" {
		return nil
	}
	grants := strings.Fields(granted)
	if role != "storage" && !slices.Contains(grants, colab.GoogleColabScope) {
		return fmt.Errorf("%w：Google 返回的授权缺少 Colab 计算权限", ErrInvalidInput)
	}
	if role != "compute" && !slices.Contains(grants, colab.GoogleDriveFileScope) {
		return fmt.Errorf("%w：Google 返回的授权缺少 Drive 文件权限", ErrInvalidInput)
	}
	return nil
}

type reauthRecord struct{ alias, email, role, tier, subjectHash string }

func (s *Service) reauthorizationTarget(ctx context.Context, exec sqlExecutor, id string, mode core.RuntimeMode, lock bool) (reauthRecord, error) {
	var r reauthRecord
	var cliManaged bool
	if err := exec.QueryRowContext(ctx, "SELECT "+ManagedCLIAccountSQL+" AND NOT "+publicAccountBindingSQL+" FROM accounts WHERE id=?", id).Scan(&cliManaged); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return r, ErrNotFound
		}
		return r, err
	}
	if cliManaged {
		return r, fmt.Errorf("%w：此账号由官方 CLI 环境管理", ErrConflict)
	}
	var storedMode, encrypted string
	query := `SELECT a.alias,a.email,a.role,a.tier,a.credentials_encrypted,COALESCE(b.mode,''),COALESCE(b.google_subject_hash,'')
		FROM accounts a LEFT JOIN google_account_bindings b ON b.account_id=a.id WHERE a.id=?`
	if lock && s.store.Dialect == db.DialectPostgres {
		query += " FOR UPDATE OF a"
	}
	err := exec.QueryRowContext(ctx, query, id).Scan(&r.alias, &r.email, &r.role, &r.tier, &encrypted, &storedMode, &r.subjectHash)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	if storedMode == "" {
		// 旧账号缺少来源字段。只有明确标记演练的凭据可被演练流程更新。
		storedMode = string(core.ModeLive)
		if encrypted != "" {
			var origin struct {
				Mode  string `json:"mode"`
				Type  string `json:"type"`
				Email string `json:"google_email"`
			}
			if err := s.vault.DecryptJSON(encrypted, &origin); err != nil {
				return r, fmt.Errorf("%w：无法核实原账号的授权来源", ErrConflict)
			}
			if origin.Mode == "simulation" || origin.Type == "simulation_oauth_pkce" {
				storedMode = string(core.ModeSimulation)
			}
			if origin.Email != "" && !strings.EqualFold(strings.TrimSpace(origin.Email), strings.TrimSpace(r.email)) {
				return r, fmt.Errorf("%w：原授权邮箱与账号资料不同，请先核对原记录", ErrConflict)
			}
		}
	}
	if storedMode != string(mode) {
		return r, fmt.Errorf("%w：不能跨演练和真实模式重新授权原账号", ErrConflict)
	}
	return r, nil
}

func (s *Service) checkOAuthIdentity(ctx context.Context, tx *sql.Tx, binding *oauthBinding, email, role string) error {
	key := strings.ToLower(strings.TrimSpace(email))
	var count int
	var existingID string
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MIN(id),'') FROM accounts WHERE LOWER(TRIM(email))=?`, key).Scan(&count, &existingID); err != nil {
		return err
	}
	if count > 1 {
		return fmt.Errorf("%w：同一邮箱有多条历史账号，请管理员核对账务及关联后再授权", ErrConflict)
	}
	if binding.targetID == "" {
		if count != 0 {
			return fmt.Errorf("%w：此邮箱已有账号，请在原账号上选择「重新授权」", ErrConflict)
		}
		return nil
	}
	target, err := s.reauthorizationTarget(ctx, tx, binding.targetID, binding.mode, true)
	if err != nil {
		return err
	}
	if count != 1 || existingID != binding.targetID || !strings.EqualFold(strings.TrimSpace(target.email), email) {
		return fmt.Errorf("%w：Google 已核实的邮箱与所选原账号不一致", ErrConflict)
	}
	if role != target.role {
		return fmt.Errorf("%w：原账号角色已改变，请重新开始授权", ErrConflict)
	}
	if target.subjectHash != "" && target.subjectHash != binding.subjectHash() {
		return fmt.Errorf("%w：Google 身份标识与原授权不一致", ErrConflict)
	}
	return nil
}

func (b *oauthBinding) subjectHash() string {
	if b.subject == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(b.subject))
	return hex.EncodeToString(digest[:])
}

func (b *oauthBinding) register(ctx context.Context, tx *sql.Tx, accountID, email string) error {
	key, subject := strings.ToLower(strings.TrimSpace(email)), b.subjectHash()
	res, err := tx.ExecContext(ctx, `INSERT INTO google_account_bindings(account_id,mode,email_key,google_subject_hash)
		VALUES(?,?,?,NULLIF(?,'')) ON CONFLICT DO NOTHING`, accountID, string(b.mode), key, subject)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 1 {
		return nil
	}
	if b.targetID != "" {
		var same int
		err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM google_account_bindings WHERE account_id=? AND mode=? AND email_key=? AND COALESCE(google_subject_hash,'')=?`, accountID, string(b.mode), key, subject).Scan(&same)
		if err != nil {
			return err
		}
		if same == 1 {
			return nil
		}
		// 早期迁移或历史绑定行缺失 google_subject_hash（库内为 NULL 或空串）时，
		// 核验新主体哈希未被同模式其他账号占用后原子回填，解除定向重授权死锁。
		if subject != "" {
			var usedByOther bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM google_account_bindings WHERE account_id<>? AND mode=? AND google_subject_hash=?)`, accountID, string(b.mode), subject).Scan(&usedByOther); err != nil {
				return err
			}
			if usedByOther {
				return fmt.Errorf("%w：此 Google 身份或邮箱已绑定，请在原账号上选择「重新授权」", ErrConflict)
			}
			upRes, err := tx.ExecContext(ctx, `UPDATE google_account_bindings SET google_subject_hash=?
				WHERE account_id=? AND mode=? AND email_key=? AND COALESCE(google_subject_hash,'')=''`,
				subject, accountID, string(b.mode), key)
			if err != nil {
				return err
			}
			if updated, err := upRes.RowsAffected(); err != nil {
				return err
			} else if updated == 1 {
				return nil
			}
		}
	}
	return fmt.Errorf("%w：此 Google 身份或邮箱已绑定，请在原账号上选择「重新授权」", ErrConflict)
}
