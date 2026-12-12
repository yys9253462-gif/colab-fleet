package ledger

import (
	"context"
	"database/sql"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/cu"
)

// AccountBalanceView 仅包含只读余额报表所需的账号字段。
type AccountBalanceView struct {
	ID, Alias, Tier, Role, Status, UpdatedAt string
	CUBalance, BurnRatePerHour               float64
	CUBalanceReported                        bool
}

func accountBalanceQuery(filterStatus bool) string {
	query := `SELECT accounts.id, accounts.alias, accounts.tier, accounts.role, accounts.status,
		accounts.updated_at, accounts.cu_balance, accounts.burn_rate_per_hour, ` + core.AccountBalanceReportedSQL + `,
		b.expires_at, SUM(CASE WHEN b.remaining_cu > 0 THEN b.remaining_cu ELSE 0 END)
		FROM accounts LEFT JOIN cu_batches b ON b.account_id = accounts.id`
	if filterStatus {
		query += " WHERE accounts.status = ?"
	}
	return query + " GROUP BY accounts.id, b.expires_at ORDER BY accounts.id"
}

// ReadAccountBalances 汇集已提交的账号和批次；过期批次仅从本次结果扣除。
// 同账号、同到期时间的额度先由数据库汇总，每个有效期使用与账号页相同的时间解析。
func ReadAccountBalances(ctx context.Context, reader ledgerReader, now time.Time, status string) ([]AccountBalanceView, error) {
	var args []any
	if status != "" {
		args = append(args, status)
	}
	rows, err := reader.QueryContext(ctx, accountBalanceQuery(status != ""), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]AccountBalanceView, 0)
	for rows.Next() {
		var a AccountBalanceView
		var expiry sql.NullString
		var batchCU float64
		if err := rows.Scan(&a.ID, &a.Alias, &a.Tier, &a.Role, &a.Status, &a.UpdatedAt, &a.CUBalance, &a.BurnRatePerHour, &a.CUBalanceReported, &expiry, &batchCU); err != nil {
			return nil, err
		}
		if len(items) == 0 || items[len(items)-1].ID != a.ID {
			if expiry.Valid {
				a.CUBalance = 0 // 有批次时以批次合计为准，包括全部已过期的账号。
			} else {
				a.CUBalance = max(0, a.CUBalance)
			}
			items = append(items, a)
		}
		if expiry.Valid && batchCU > 0 && !cu.Expired(expiry.String, now) {
			items[len(items)-1].CUBalance += batchCU
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range items {
		items[i].CUBalance = cu.Round(items[i].CUBalance)
	}
	return items, nil
}

// SummarizeAccountBalances 与账号页一致，已知、可用的账号计入总余额，计算和混合角色计入可调度余额。
func SummarizeAccountBalances(items []AccountBalanceView) (total, dispatchable float64) {
	for _, a := range items {
		if !a.CUBalanceReported || a.Status == "frozen" || a.Status == "paused" || a.Status == "disabled" || a.Status == "expired" {
			continue
		}
		total += a.CUBalance
		if a.Role == "compute" || a.Role == "hybrid" {
			dispatchable += a.CUBalance
		}
	}
	return RoundFloat(total, 4), RoundFloat(dispatchable, 4)
}
