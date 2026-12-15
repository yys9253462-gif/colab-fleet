package pool

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// BindNodeOwner 只在真实清单确认或新卡入池时固定原始身份。不能用换绑后的账号覆盖已有证据。
func BindNodeOwner(ctx context.Context, tx *sql.Tx, account, endpoint, email string) error {
	if account == "" || endpoint == "" {
		return nil
	}
	if email == "" {
		if err := tx.QueryRowContext(ctx, "SELECT email FROM accounts WHERE id=?", account).Scan(&email); err != nil {
			return err
		}
	}
	if strings.TrimSpace(email) == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE pool_nodes SET account_owner_hash=? WHERE account_id=? AND colab_endpoint=?
 AND source_type='colab' AND mode='live' AND status IN ('running','warm','orphan') AND account_owner_hash=''`, core.HashToken(strings.ToLower(strings.TrimSpace(email))), account, endpoint)
	return err
}

type UnlocatedWinner struct {
	Endpoint  string `json:"endpoint" doc:"需到官方会话核对的实例端点"`
	CreatedAt string `json:"created_at" doc:"登记时间"`
}

// 单独保留补登记失败的端点，不依赖账号或抢卡历史仍存在，且不把待核实记录算入燃速。
func (s *Service) unlocatedWinners(ctx context.Context, nodes []NodeOut) ([]UnlocatedWinner, error) {
	mode := string(s.effectiveMode(ctx))
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT metadata_json,created_at FROM audit_logs WHERE action='racer.winner_unlocated' ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UnlocatedWinner{}
	seen := map[string]bool{}
	for rows.Next() {
		var raw, at string
		if err := rows.Scan(&raw, &at); err != nil {
			return nil, err
		}
		var item struct {
			Mode      string `json:"mode"`
			AccountID string `json:"account_id"`
			Endpoint  string `json:"endpoint"`
		}
		if json.Unmarshal([]byte(raw), &item) != nil || item.Mode != mode || item.Endpoint == "" || seen[item.Endpoint] {
			continue
		}
		seen[item.Endpoint] = true
		if slices.ContainsFunc(nodes, func(n NodeOut) bool {
			return n.AccountID != nil && *n.AccountID == item.AccountID && n.ColabEndpoint != nil && *n.ColabEndpoint == item.Endpoint
		}) {
			continue
		}
		out = append(out, UnlocatedWinner{Endpoint: item.Endpoint, CreatedAt: at})
	}
	return out, rows.Err()
}
