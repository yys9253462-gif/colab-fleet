package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 单条坏记录可以跳过。整批绑定或者提交失败时，必须连同刚创建的账号和命令行目录一起回滚，否则重试会被同邮箱跳过。
func (s *Service) importTransferRows(ctx context.Context, accounts []transferAccount) (CredentialImportOutput, bool, error) {
	out := CredentialImportOutput{Items: make([]CredentialImportItem, 0, len(accounts)), Warnings: []string{}, OAuthClient: "none"}
	rows := make([]preparedTransferAccount, len(accounts))
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		for i := range rows {
			if lease := rows[i].lease; lease != nil {
				if id := rows[i].cliID; id != "" {
					if err := s.removeCLIProfile(id); err == nil {
						_, _ = s.store.SQL.ExecContext(cleanup, "DELETE FROM cli_account_environments WHERE id=? AND result_status='expired'", id)
					}
				}
				lease.Close()
				_ = os.Remove(lease.Name())
			}
		}
	}()
	for i, acc := range accounts {
		if err := ctx.Err(); err != nil {
			return out, false, err
		}
		rows[i].err = s.prepareTransferAccount(ctx, acc, &rows[i])
	}
	var emails []string
	if s.store.Dialect == db.DialectPostgres {
		// 和手工录入共用同一把邮箱锁，按固定次序避免两份相反顺序的迁移文件互相等待。
		emails = make([]string, 0, len(accounts))
		for _, acc := range accounts {
			if email, e := sanitizeEmail(acc.Email); e == nil {
				emails = append(emails, strings.ToLower(email))
			}
		}
		sort.Strings(emails)
	}
	var needClient bool
	err := db.RunWithRetry(ctx, 5, func() error {
		out = CredentialImportOutput{Items: make([]CredentialImportItem, 0, len(accounts)), Warnings: []string{}, OAuthClient: "none"}
		needClient = false
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		for i, email := range emails {
			if i > 0 && emails[i-1] == email {
				continue
			}
			if err := s.lockEmailRegistration(ctx, tx, email); err != nil {
				return err
			}
		}
		for i, acc := range accounts {
			if _, err := tx.ExecContext(ctx, "SAVEPOINT transfer_account"); err != nil {
				return err
			}
			safeAlias, _ := sanitizeAlias(acc.Alias)
			item := CredentialImportItem{Alias: safeAlias, Email: MaskEmail(acc.Email)}
			id, msg, rowErr := s.importTransferAccount(ctx, tx, acc, &rows[i])
			switch {
			case rowErr != nil:
				if _, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT transfer_account"); err != nil {
					return err
				}
				item.Result, item.Message = "failed", "写入账号失败，请检查数据及本机存储后重试"
				if errors.Is(rowErr, ErrInvalidInput) || errors.Is(rowErr, ErrConflict) {
					item.Message = rowErr.Error()
				}
				out.Failed++
			case id == "":
				item.Result, item.Message = "skipped", msg
				out.Skipped++
			default:
				item.Result, item.Message, item.AccountID = "created", msg, id
				needClient = needClient || acc.needsTransferClient()
				out.Created++
			}
			if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT transfer_account"); err != nil {
				return err
			}
			out.Items = append(out.Items, item)
		}
		for i, item := range out.Items {
			addr := strings.TrimSpace(accounts[i].StorageEmail)
			if item.Result != "created" || addr == "" {
				continue
			}
			query := `SELECT id FROM accounts WHERE LOWER(TRIM(email))=LOWER(TRIM(?)) AND role IN ('storage','hybrid')`
			if s.store.Dialect == db.DialectPostgres {
				// PostgreSQL 读已提交下扫描加行共享锁，防止存储号并发降级或删除与导入回填同时提交。
				query += ` FOR SHARE`
			}
			storageRows, qErr := tx.QueryContext(ctx, query, addr)
			if qErr != nil {
				return qErr
			}
			var storageID string
			var matches int
			for storageRows.Next() {
				var cand string
				if scanErr := storageRows.Scan(&cand); scanErr != nil {
					_ = storageRows.Close()
					return scanErr
				}
				matches++
				if matches == 1 {
					storageID = cand
				}
			}
			rowErr := storageRows.Err()
			_ = storageRows.Close()
			if rowErr != nil {
				return rowErr
			}
			if matches != 1 || storageID == item.AccountID {
				out.Warnings = append(out.Warnings, fmt.Sprintf("第 %d 个账号的存储账号不存在、重复或指向自身，请手动确认绑定。", i+1))
				continue
			}
			res, e := tx.ExecContext(ctx, "UPDATE accounts SET storage_account_id = ? WHERE id = ?", storageID, item.AccountID)
			if e != nil {
				return fmt.Errorf("存储关联写入失败，本次导入已回滚: %w", e)
			}
			if n, e := res.RowsAffected(); e != nil {
				return e
			} else if n != 1 {
				return fmt.Errorf("%w：存储关联未写入，本次导入已回滚", ErrConflict)
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return CredentialImportOutput{Items: make([]CredentialImportItem, 0), Warnings: []string{}, OAuthClient: "none"}, false, err
	}
	for i, item := range out.Items {
		if item.Result == "created" {
			rows[i].cliID = "" // 提交成功，目录已归新账号所有。
		}
	}
	return out, needClient, nil
}

func (s *Service) importTransferAccount(ctx context.Context, tx *sql.Tx, acc transferAccount, row *preparedTransferAccount) (string, string, error) {
	if row.email == "" {
		return "", "", row.err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM accounts WHERE LOWER(TRIM(email)) = LOWER(TRIM(?))
		UNION ALL
		SELECT 1 FROM google_account_bindings WHERE LOWER(TRIM(email_key)) = LOWER(TRIM(?))
	)`, row.email, row.email).Scan(&exists); err != nil {
		return "", "", err
	}
	if exists {
		return "", "本机已有同一邮箱的账号，保持原样未覆盖", nil
	}
	if row.err != nil {
		return "", "", row.err
	}
	now := s.now()
	nowISO := formatISOUTC(now)
	// 保留用户的套餐标注，权限清单和订阅探测结果须在目的环境重新验证。
	var plan string
	if acc.GoogleAIPlan != "" {
		v, err := normalizePlan(acc.GoogleAIPlan)
		if err != nil {
			return "", "", err
		}
		plan = v
	}
	accID := "acc-" + uuid.NewString()[:10]
	if _, err := tx.ExecContext(ctx, `INSERT INTO accounts (
			id, alias, email, tier, role, status, note, proxy_encrypted, proxy_url_masked, credentials_encrypted,
			cu_balance, cu_total_granted, burn_rate_per_hour, created_at, updated_at, google_ai_plan
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0.0, ?, ?, ?)`,
		accID, row.alias, row.email, row.tier, row.role, row.status, row.note, row.proxyEnc, row.proxyMasked, row.credsEnc,
		round4(acc.CUBalance), round4(acc.CUTotalGranted), nowISO, nowISO, plan); err != nil {
		return "", "", err
	}
	batchIDMap := make(map[string]string, len(row.batches))
	for _, b := range row.batches {
		newBatchID := "batch-" + uuid.NewString()[:10]
		confirmedInt := 0
		if b.expiryConfirmed {
			confirmedInt = 1
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			newBatchID, accID, b.grantedCU, b.remainingCU, b.grantedAt, b.expiresAt, b.note, confirmedInt); err != nil {
			return "", "", err
		}
		if b.sourceID != "" {
			batchIDMap[b.sourceID] = newBatchID
		}
	}
	if row.cliID != "" {
		result, err := tx.ExecContext(ctx, `UPDATE cli_account_environments SET result_status='registered',account_id=?,balance_synced=?,expires_at=? WHERE id=? AND result_status='expired' AND account_id IS NULL`, accID, acc.BalanceSynced, nowISO, row.cliID)
		if err != nil {
			return "", "", err
		}
		if n, err := result.RowsAffected(); err != nil {
			return "", "", err
		} else if n != 1 {
			return "", "", ErrConflict
		}
		if _, err := tx.ExecContext(ctx, `UPDATE accounts SET cli_profile_dir = ? WHERE id = ?`, row.cliID, accID); err != nil {
			return "", "", err
		}
	}
	if err := acc.restoreTransferOrigin(ctx, tx, accID, row.email, batchIDMap); err != nil {
		return "", "", err
	}
	msg := "已导入"
	switch {
	case row.cliID != "" && acc.BalanceSynced == 0 && !acc.needsTransferClient():
		msg = "已导入官方命令行环境，余额未确认，请先同步再抢卡"
	case row.cliID != "":
		msg = "已导入官方命令行授权环境，可直接同步余额和抢卡"
	case row.credsEnc != "":
		msg = "已导入网页授权令牌"
	default:
		msg = "已导入（原账号没有授权凭据，需要重新授权后才能使用）"
	}
	return accID, msg, nil
}
