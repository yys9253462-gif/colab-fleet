package proxies

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const maxFailedBatchNodeIDs = 2000

type FailedNodeBatchInput struct {
	Action  string   `json:"action" enum:"disable,delete" doc:"只停用或删除提交时仍测活失败的节点"`
	NodeIDs []string `json:"node_ids" minItems:"1" maxItems:"2000" doc:"界面确认的目标节点编号，重复编号只计算一次"`
}

type FailedNodeBatchResult struct {
	UpdatedCount int `json:"updated_count" doc:"实际停用或删除的节点数"`
	SkippedCount int `json:"skipped_count" doc:"已恢复、未测活、已不存在或已处于目标状态的节点数"`
}

// 对用户选择的编号去重；状态判断必须在写语句内完成，不能信任弹窗打开时的列表。
func (s *Service) ApplyFailedNodeBatch(ctx context.Context, in FailedNodeBatchInput, actor string) (FailedNodeBatchResult, error) {
	var result FailedNodeBatchResult
	if len(in.NodeIDs) == 0 || (in.Action != "disable" && in.Action != "delete") {
		return result, fmt.Errorf("%w：请选择异常节点并指定停用或删除", ErrInvalidInput)
	}
	if len(in.NodeIDs) > maxFailedBatchNodeIDs {
		return result, fmt.Errorf("%w：单次批量治理节点数不能超过 %d 个", ErrInvalidInput, maxFailedBatchNodeIDs)
	}
	ids := make([]string, 0, len(in.NodeIDs))
	for _, raw := range in.NodeIDs {
		id := strings.TrimSpace(raw)
		if id == "" || len(id) > 64 {
			return result, fmt.Errorf("%w：代理节点编号无效", ErrInvalidInput)
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	var changed []string
	err := db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		// 与订阅刷新、逐条删除、批量测活采用相同锁顺序（先父订阅，再子表按主键 id ASC FOR UPDATE），杜绝 PG 40P01 死锁。
		if s.store.Dialect == db.DialectPostgres {
			if err = lockBatchSubscriptions(ctx, tx, ids); err != nil {
				return err
			}
			for group := range slices.Chunk(ids, 256) {
				placeholders, args := batchArgs(group)
				lockRows, lockErr := tx.QueryContext(ctx, "SELECT id FROM proxy_nodes WHERE id IN ("+placeholders+") ORDER BY id ASC FOR UPDATE", args...)
				if lockErr != nil {
					return lockErr
				}
				for lockRows.Next() {
					var dummy string
					if scanErr := lockRows.Scan(&dummy); scanErr != nil {
						_ = lockRows.Close()
						return scanErr
					}
				}
				if closeErr := lockRows.Close(); closeErr != nil {
					return closeErr
				}
				if rowsErr := lockRows.Err(); rowsErr != nil {
					return rowsErr
				}
			}
		}
		now := core.UTCNowISO()
		var updated []string
		subscriptions := map[string]bool{}
		for group := range slices.Chunk(ids, 256) {
			placeholders, args := batchArgs(group)
			stmt := "DELETE FROM proxy_nodes WHERE last_test_ok=0 AND id IN (" + placeholders + ")"
			if in.Action == "disable" {
				stmt = "UPDATE proxy_nodes SET enabled=0, updated_at=? WHERE enabled=1 AND last_test_ok=0 AND id IN (" + placeholders + ")"
				args = append([]any{now}, args...)
			}
			rows, e := tx.QueryContext(ctx, stmt+" RETURNING id, subscription_id", args...)
			if e != nil {
				return e
			}
			for rows.Next() {
				var id, sub string
				if e = rows.Scan(&id, &sub); e != nil {
					_ = rows.Close()
					return e
				}
				updated = append(updated, id)
				subscriptions[sub] = true
			}
			if e = rows.Close(); e != nil {
				return e
			}
			if e = rows.Err(); e != nil {
				return e
			}
		}
		if in.Action == "delete" {
			for sub := range subscriptions {
				if err = recountSubscription(ctx, tx, sub, now); err != nil {
					return err
				}
			}
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		changed = updated
		return nil
	})
	if err != nil {
		return result, fmt.Errorf("批量治理异常代理节点失败: %w", err)
	}
	result.UpdatedCount = len(changed)
	result.SkippedCount = len(ids) - len(changed)
	if len(changed) > 0 {
		s.closeLiveDialers(changed...)
		if in.Action == "delete" {
			s.pruneProbeCommitted(changed...)
			s.pruneDeletedDialerGenerations(changed...)
		}
	}
	verb := "停用"
	if in.Action == "delete" {
		verb = "删除"
	}
	s.writeAudit(ctx, actor, "proxies.failed_batch", "proxy_pool", fmt.Sprintf("批量%s测活异常节点 %d 个，跳过 %d 个", verb, result.UpdatedCount, result.SkippedCount), map[string]any{"action": in.Action, "updated_count": result.UpdatedCount, "skipped_count": result.SkippedCount})
	return result, nil
}

func batchArgs(ids []string) (string, []any) {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return strings.Repeat("?,", len(ids)-1) + "?", args
}

func lockBatchSubscriptions(ctx context.Context, tx *sql.Tx, ids []string) error {
	var parents []string
	for group := range slices.Chunk(ids, 256) {
		slots, args := batchArgs(group)
		rows, err := tx.QueryContext(ctx, "SELECT DISTINCT subscription_id FROM proxy_nodes WHERE id IN ("+slots+")", args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var sub string
			if err = rows.Scan(&sub); err != nil {
				_ = rows.Close()
				return err
			}
			parents = append(parents, sub)
		}
		if err = rows.Close(); err != nil {
			return err
		}
		if err = rows.Err(); err != nil {
			return err
		}
	}
	slices.Sort(parents)
	for _, sub := range slices.Compact(parents) {
		var locked string
		err := tx.QueryRowContext(ctx, "SELECT id FROM proxy_subscriptions WHERE id=? FOR UPDATE", sub).Scan(&locked)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
	}
	return nil
}
