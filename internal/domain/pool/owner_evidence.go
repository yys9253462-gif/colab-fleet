package pool

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// BindNodeOwner 只在真实清单确认或新卡入池时固定原始身份。不能用换绑后的账号覆盖已有证据。
func BindNodeOwner(ctx context.Context, tx *sql.Tx, account, endpoint, email string) error {
	cleanEndpoint := strings.TrimSpace(endpoint)
	if account == "" || cleanEndpoint == "" {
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
	_, err := tx.ExecContext(ctx, `UPDATE pool_nodes SET account_owner_hash=? WHERE account_id=? AND TRIM(colab_endpoint)=?
 AND source_type='colab' AND mode='live' AND status IN ('running','warm','orphan') AND account_owner_hash=''`, core.HashToken(strings.ToLower(strings.TrimSpace(email))), account, cleanEndpoint)
	return err
}

type UnlocatedWinner struct {
	NoticeID  string `json:"notice_id" doc:"仅用于确认此条提示的审计编号"`
	Endpoint  string `json:"endpoint" doc:"需到官方会话核对的实例端点"`
	CreatedAt string `json:"created_at" doc:"登记时间"`
}

type winnerNotice struct {
	UnlocatedWinner
	Mode      string `json:"mode"`
	AccountID string `json:"account_id"`
	Owner     string `json:"owner"`
}

type noticeReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// 原告警始终保留。按唯一告警编号关联确认记录，后来出现的同端点新告警不受影响。
func pendingWinnerNotices(ctx context.Context, reader noticeReader, mode, account string, now time.Time) ([]winnerNotice, error) {
	const base = `SELECT a.id,a.metadata_json,a.created_at FROM audit_logs a
 WHERE a.action='racer.winner_unlocated' AND a.created_at>=?
 AND NOT EXISTS(SELECT 1 FROM audit_logs r WHERE r.id='wack-' || a.id)
 AND a.metadata_json LIKE ?`
	q := base
	args := []any{now.UTC().Add(-7 * 24 * time.Hour).Format(time.RFC3339Nano), `%"mode":"` + mode + `"%`}
	if account != "" {
		q += ` AND a.metadata_json LIKE ?`
		args = append(args, `%"account_id":"`+account+`"%`)
	}
	rows, err := reader.QueryContext(ctx, q+" ORDER BY a.created_at DESC,a.id DESC LIMIT 100", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []winnerNotice
	for rows.Next() {
		var n winnerNotice
		var raw, id, at string
		if err := rows.Scan(&id, &raw, &at); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(raw), &n) != nil || n.Mode != mode || n.Endpoint == "" || n.AccountID == "" || account != "" && n.AccountID != account {
			continue
		}
		n.NoticeID, n.CreatedAt = id, at
		result = append(result, n)
	}
	return result, rows.Err()
}

func (s *Service) unlocatedWinners(ctx context.Context, nodes []NodeOut) ([]UnlocatedWinner, error) {
	notices, err := pendingWinnerNotices(ctx, s.store.Reader(), string(s.effectiveMode(ctx)), "", s.nowUTC())
	if err != nil {
		return nil, err
	}
	out := make([]UnlocatedWinner, 0, len(notices))
	seen := map[[2]string]bool{}
	for _, n := range notices {
		wantAccount := strings.TrimSpace(n.AccountID)
		wantEndpoint := strings.TrimSpace(n.Endpoint)
		key := [2]string{wantAccount, wantEndpoint}
		if seen[key] {
			continue
		}
		seen[key] = true
		// 仅将仍在用活跃云卡视为已入池并过滤，防止 72 小时停机留痕卡或非云端节点吞掉新的未定位胜卡告警。
		if slices.ContainsFunc(nodes, func(node NodeOut) bool {
			if node.SourceType != "colab" {
				return false
			}
			switch node.Status {
			case "running", "warm", "orphan":
			default:
				return false
			}
			return node.AccountID != nil && strings.TrimSpace(*node.AccountID) == wantAccount &&
				node.ColabEndpoint != nil && strings.TrimSpace(*node.ColabEndpoint) == wantEndpoint
		}) {
			continue
		}
		out = append(out, n.UnlocatedWinner)
	}
	return out, nil
}

func acknowledgeNotice(ctx context.Context, tx *sql.Tx, n UnlocatedWinner, actor, reason string, at time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO audit_logs(id,actor,action,resource,status,detail,created_at)
 VALUES(?,?,'pool.winner_reviewed',?,'ok',?,?) ON CONFLICT(id) DO NOTHING`, "wack-"+n.NoticeID, actor, n.NoticeID, reason, at.UTC().Format(time.RFC3339Nano))
	return err
}

func (s *Service) acknowledgeWinner(ctx context.Context, id string) error {
	return db.RunWithRetry(ctx, 4, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		mode, err := core.ReadRuntimeMode(ctx, tx, s.mode)
		if err != nil {
			return err
		}
		now := s.nowUTC()
		records, err := pendingWinnerNotices(ctx, tx, string(mode), "", now)
		if err != nil {
			return err
		}
		index := slices.IndexFunc(records, func(n winnerNotice) bool { return n.NoticeID == id })
		if index < 0 {
			return fmt.Errorf("%w，提示已关闭或不存在", ErrNodeNotFound)
		}
		target := records[index]
		for _, n := range records[index:] {
			if n.AccountID == target.AccountID && n.Endpoint == target.Endpoint {
				if err := acknowledgeNotice(ctx, tx, n.UnlocatedWinner, "admin", "管理员已核对并关闭未定位实例提示，未执行停机", now); err != nil {
					return err
				}
			}
		}
		return tx.Commit()
	})
}

// WinnerNoticesForSync 在发起云端请求前冻结本轮可核实的告警。原身份不明的旧告警
// 仅在之后没有发生登记邮箱变更时允许自动关闭。
func WinnerNoticesForSync(ctx context.Context, reader noticeReader, id, email string, started time.Time) ([]UnlocatedWinner, error) {
	entries, err := pendingWinnerNotices(ctx, reader, "live", id, started)
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	var changed time.Time
	if slices.ContainsFunc(entries, func(n winnerNotice) bool { return n.Owner == "" }) {
		var raw string
		err = reader.QueryRowContext(ctx, `SELECT created_at FROM audit_logs WHERE action='account.registered_email_changed' AND resource=? AND status='ok' ORDER BY created_at DESC LIMIT 1`, id).Scan(&raw)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		if err == nil {
			changed, err = time.Parse(time.RFC3339Nano, raw)
			if err != nil {
				changed = started
			}
		}
	}
	owner := core.HashToken(strings.ToLower(strings.TrimSpace(email)))
	var result []UnlocatedWinner
	for _, n := range entries {
		stamp, err := time.Parse(time.RFC3339Nano, n.CreatedAt)
		if err != nil || !stamp.Before(started) || n.Owner != "" && n.Owner != owner || n.Owner == "" && !stamp.After(changed) {
			continue
		}
		result = append(result, n.UnlocatedWinner)
	}
	return result, nil
}

// CloseMissingWinnerNotices 只确认本轮请求之前的同身份告警，不触及查询期间新产生的告警。
func CloseMissingWinnerNotices(ctx context.Context, tx *sql.Tx, id, email string, entries []UnlocatedWinner, visible map[string]bool, at time.Time) error {
	if len(entries) == 0 {
		return nil
	}
	var current string
	if err := tx.QueryRowContext(ctx, "SELECT email FROM accounts WHERE id=?", id).Scan(&current); err != nil {
		return err
	}
	if !strings.EqualFold(strings.TrimSpace(current), strings.TrimSpace(email)) {
		return nil
	}
	for _, n := range entries {
		if visible[n.Endpoint] {
			continue
		}
		if err := acknowledgeNotice(ctx, tx, n, "system", "账号同步确认端点已不在官方清单，自动关闭提示", at); err != nil {
			return err
		}
	}
	return nil
}

// ResolveWinnerNoticesForEndpoint 在显卡池已定位（纳管、复活或清单确认在池）或已确认停机该端点时，
// 持久关闭同账号同端点、不晚于本次核实时刻的未定位胜卡提示。只靠在池活跃卡做内存过滤时，
// 节点一旦停机或被清除，旧提示会重新弹出，不限轮数抢卡也无法据此解除隔离。
func ResolveWinnerNoticesForEndpoint(ctx context.Context, tx *sql.Tx, mode, account, endpoint, reason string, at time.Time) error {
	account, endpoint = strings.TrimSpace(account), strings.TrimSpace(endpoint)
	if mode == "" || account == "" || endpoint == "" {
		return nil
	}
	notices, err := pendingWinnerNotices(ctx, tx, mode, account, at)
	if err != nil {
		return err
	}
	for _, n := range notices {
		if strings.TrimSpace(n.Endpoint) != endpoint {
			continue
		}
		stamp, err := time.Parse(time.RFC3339Nano, n.CreatedAt)
		if err != nil || stamp.After(at) {
			continue
		}
		if err := acknowledgeNotice(ctx, tx, n.UnlocatedWinner, "system", reason, at); err != nil {
			return err
		}
	}
	return nil
}
