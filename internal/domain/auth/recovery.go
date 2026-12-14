package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

var ErrRecoveryPassword = errors.New("恢复口令应为有效 UTF-8，不含控制字符，至少 12 个非首尾空白字符，最多 128 个字符")

// CheckAdminRecovery 通过只读快照查询管理员初始化状态与当前活跃会话数。
func CheckAdminRecovery(ctx context.Context, store *db.Store) (initialized bool, active int64, err error) {
	err = store.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM admin_auth WHERE id=1),
		(SELECT COUNT(*) FROM admin_sessions WHERE revoked=0 AND expires_at>?)`, core.UTCNowISO()).Scan(&initialized, &active)
	return
}

// RecoverAdminPassword 执行本机数据库应急重设管理员口令，不签发新会话。
// 事务加锁顺序严格对齐 ChangePassword（admin_auth -> admin_sessions -> control_stream_tickets -> control_login_limits -> audit_logs），
// 消除 PG 下并发改密与 CLI 恢复的 AB-BA 死锁，并兼容尚未执行 0027 迁移的历史库。
func RecoverAdminPassword(ctx context.Context, store *db.Store, password string) (int64, error) {
	if !utf8.ValidString(password) || utf8.RuneCountInString(strings.TrimSpace(password)) < 12 ||
		utf8.RuneCountInString(password) > maxAdminPasswordChars || strings.IndexFunc(password, unicode.IsControl) >= 0 {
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

		now := core.UTCNowISO()
		// 1. 先锁定并更新 admin_auth，未初始化库直接返回 ErrNotInitialized，不触碰其余控制表。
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

		// 2. 吊销所有活跃会话并精确统计活跃吊销数，同时封堵时钟回拨使刚过期会话复活的窗口。
		// 离线恢复命令也能打开未升 0033 的数据库。
		columns, err := tx.QueryContext(ctx, "SELECT * FROM admin_sessions WHERE 1=0")
		if err != nil {
			return err
		}
		names, err := columns.Columns()
		columns.Close()
		if err != nil {
			return err
		}
		revokeSQL := "UPDATE admin_sessions SET revoked=1"
		var args []any
		if slices.Contains(names, "revoked_at") {
			revokeSQL += ",revoked_at=?"
			args = append(args, now)
		}
		revokeSQL += " WHERE revoked=0"
		res, err = tx.ExecContext(ctx, revokeSQL+" AND expires_at>?", append(args, now)...)
		if err != nil {
			return err
		}
		activeRevoked, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, revokeSQL, args...); err != nil {
			return err
		}

		// 3. PG 模式下按统一顺序清理共享流票据与防爆破表（清理前检测表是否存在，兼容未升 0027 的历史库）。
		if store.Dialect == db.DialectPostgres {
			realPG := !isSQLiteDriver(store.SQL)
			if exists, chkErr := controlTableExistsTx(ctx, tx, realPG, "control_stream_tickets"); chkErr != nil {
				return chkErr
			} else if exists {
				if _, err = tx.ExecContext(ctx, "DELETE FROM control_stream_tickets"); err != nil {
					return err
				}
			}
			if exists, chkErr := controlTableExistsTx(ctx, tx, realPG, "control_login_limits"); chkErr != nil {
				return chkErr
			} else if exists {
				if _, err = tx.ExecContext(ctx, "DELETE FROM control_login_limits"); err != nil {
					return err
				}
			}
		}

		// 4. 同事务落盘 CLI 应急恢复审计日志（失败自动整体回滚）。
		if _, err = tx.ExecContext(ctx, `INSERT INTO audit_logs
			(id,actor,action,resource,status,detail,metadata_json,created_at)
			VALUES (?,'cli-ops','auth.password_reset_cli','admin_auth','ok',?,?,?)`,
			"aud-"+uuid.NewString()[:12], "通过本机维护命令重设管理员口令", fmt.Sprintf(`{"revoked_sessions":%d}`, activeRevoked), now); err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		revoked = activeRevoked
		return nil
	})
	return revoked, err
}

func controlTableExistsTx(ctx context.Context, tx *sql.Tx, realPG bool, tableName string) (bool, error) {
	var exists bool
	var err error
	if realPG {
		err = tx.QueryRowContext(ctx, `SELECT to_regclass(?) IS NOT NULL`, tableName).Scan(&exists)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)`, tableName).Scan(&exists)
	}
	if err != nil {
		return false, err
	}
	return exists, nil
}
