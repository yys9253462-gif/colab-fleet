package accounts

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 单条坏记录可以跳过。整批绑定或者提交失败时，必须连同刚创建的账号和命令行目录一起回滚，否则重试会被同邮箱跳过。
func (s *Service) importTransferRows(ctx context.Context, accounts []transferAccount) (CredentialImportOutput, bool, error) {
	out := CredentialImportOutput{Items: make([]CredentialImportItem, 0, len(accounts)), Warnings: []string{}, OAuthClient: "none"}
	var dirs []string
	tx, err := s.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		return out, false, err
	}
	defer func() {
		_ = tx.Rollback()
		for _, dir := range dirs {
			_ = os.RemoveAll(dir)
		}
	}()
	if s.store.Dialect == db.DialectPostgres {
		// 和手工录入共用同一把邮箱锁，按固定次序避免两份相反顺序的迁移文件互相等待。
		emails := make([]string, 0, len(accounts))
		for _, acc := range accounts {
			if email, e := sanitizeEmail(acc.Email); e == nil {
				emails = append(emails, strings.ToLower(email))
			}
		}
		sort.Strings(emails)
		for i, email := range emails {
			if i > 0 && emails[i-1] == email {
				continue
			}
			if err = s.lockEmailRegistration(ctx, tx, email); err != nil {
				return out, false, err
			}
		}
	}
	needClient := false
	for _, acc := range accounts {
		if _, err = tx.ExecContext(ctx, "SAVEPOINT transfer_account"); err != nil {
			return out, false, err
		}
		item := CredentialImportItem{Alias: acc.Alias, Email: MaskEmail(acc.Email)}
		id, msg, rowErr := s.importTransferAccount(ctx, tx, acc, &dirs)
		switch {
		case rowErr != nil:
			if _, err = tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT transfer_account"); err != nil {
				return out, false, err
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
		if _, err = tx.ExecContext(ctx, "RELEASE SAVEPOINT transfer_account"); err != nil {
			return out, false, err
		}
		out.Items = append(out.Items, item)
	}
	for i, item := range out.Items {
		addr := strings.TrimSpace(accounts[i].StorageEmail)
		if item.Result != "created" || addr == "" {
			continue
		}
		var storageID string
		var matches int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MIN(id),'') FROM accounts
      WHERE LOWER(TRIM(email))=LOWER(TRIM(?)) AND role IN ('storage','hybrid')`, addr).Scan(&matches, &storageID); err != nil {
			return out, false, err
		}
		if matches != 1 || storageID == item.AccountID {
			out.Warnings = append(out.Warnings, fmt.Sprintf("第 %d 个账号的存储账号不存在、重复或指向自身，请手动确认绑定。", i+1))
			continue
		}
		res, e := tx.ExecContext(ctx, "UPDATE accounts SET storage_account_id = ? WHERE id = ?", storageID, item.AccountID)
		if e != nil {
			return out, false, fmt.Errorf("存储关联写入失败，本次导入已回滚: %w", e)
		}
		if n, e := res.RowsAffected(); e != nil {
			return out, false, e
		} else if n != 1 {
			return out, false, fmt.Errorf("%w：存储关联未写入，本次导入已回滚", ErrConflict)
		}
	}
	if err = tx.Commit(); err != nil {
		return out, false, err
	}
	dirs = nil
	return out, needClient, nil
}
