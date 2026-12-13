package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

var ErrRecoveryPassword = errors.New("恢复口令应为有效 UTF-8，不含控制字符，至少 12 个非首尾空白字符，最多 128 个字符")

// CheckAdminRecovery reads the two counts in one database snapshot.
func CheckAdminRecovery(ctx context.Context, store *db.Store) (initialized bool, active int64, err error) {
	err = store.SQL.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM admin_auth WHERE id=1),
		(SELECT COUNT(*) FROM admin_sessions WHERE revoked=0 AND expires_at>?)`, core.UTCNowISO()).Scan(&initialized, &active)
	return
}

// RecoverAdminPassword is a local database-maintenance operation. It does not issue a session.
func RecoverAdminPassword(ctx context.Context, store *db.Store, password string) (int64, error) {
	if !utf8.ValidString(password) || utf8.RuneCountInString(strings.TrimSpace(password)) < 12 ||
		utf8.RuneCountInString(password) > 128 || strings.IndexFunc(password, unicode.IsControl) >= 0 {
		return 0, ErrRecoveryPassword
	}
	hash, salt, err := core.HashPassword(password, "")
	if err != nil {
		return 0, err
	}
	var revoked int64
	err = db.RunWithRetry(ctx, 5, func() error {
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		if store.Dialect == db.DialectPostgres {
			if _, err = tx.ExecContext(ctx, "DELETE FROM control_login_limits"); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "DELETE FROM control_stream_tickets"); err != nil {
				return err
			}
		}
		now := core.UTCNowISO()
		res, err := tx.ExecContext(ctx, `UPDATE admin_auth SET password_hash=?,password_salt=?,
			using_default_password=0,updated_at=? WHERE id=1`, hash, salt, now)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotInitialized
		}
		res, err = tx.ExecContext(ctx, `UPDATE admin_sessions SET revoked=1 WHERE revoked=0 AND expires_at>?`, now)
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO audit_logs
			(id,actor,action,resource,status,detail,metadata_json,created_at)
			VALUES (?,'cli-ops','auth.password_reset_cli','admin_auth','ok',?,?,?)`,
			uuid.NewString(), "通过本机维护命令重设管理员口令", fmt.Sprintf(`{"revoked_sessions":%d}`, n), now); err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		revoked = n
		return nil
	})
	return revoked, err
}
