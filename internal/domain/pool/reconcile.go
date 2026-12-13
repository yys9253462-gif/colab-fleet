package pool

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type ReconcileNodeResult struct {
	Removed bool   `json:"removed" doc:"已清理本地记录"`
	Online  bool   `json:"online" doc:"云端仍列有该实例"`
	Message string `json:"message" doc:"本次核对结果"`
}

// 只有能核实账号归属和云端实例消失的驱动才能执行清理。不能以心跳失败推断停机。
type runtimeAbsenceChecker interface {
	ConfirmRuntimeAbsent(ctx context.Context, accountID, endpoint string) (bool, error)
}

// ReconcileNode 不主动停机。云端实际停止时间未知，不将核对时刻当作计费截止时间。
func (s *Service) ReconcileNode(ctx context.Context, id, actor string) (ReconcileNodeResult, error) {
	mode := string(s.effectiveMode(ctx))
	var source, account, endpoint, state, created string
	var revision int64
	var verified, accountExists bool
	err := s.store.Reader().QueryRowContext(ctx, `SELECT n.source_type, COALESCE(n.account_id,''), TRIM(COALESCE(n.colab_endpoint,'')),
		n.status, n.created_at, n.colab_presence_revision, n.verified_stopped, (a.id IS NOT NULL)
		FROM pool_nodes n LEFT JOIN accounts a ON a.id = n.account_id WHERE n.id=? AND n.mode=?`, id, mode).
		Scan(&source, &account, &endpoint, &state, &created, &revision, &verified, &accountExists)
	if errors.Is(err, sql.ErrNoRows) {
		return ReconcileNodeResult{}, ErrNodeNotFound
	}
	if err != nil {
		return ReconcileNodeResult{}, err
	}
	if source != "colab" {
		return ReconcileNodeResult{}, fmt.Errorf("%w：仅支持云端显卡", ErrNodeStateConflict)
	}
	absent := state == "stopped" && verified
	if mode == string(core.ModeSimulation) {
		absent = state == "stopped"
	} else if !absent {
		if strings.TrimSpace(account) == "" || !accountExists {
			return ReconcileNodeResult{}, fmt.Errorf("%w：所属账号已不存在，无法联动云端核对；请确认云端实例状态后使用「移除本地记录」清理", ErrNodeStateConflict)
		}
		checker, ok := s.operator.(runtimeAbsenceChecker)
		if !ok || endpoint == "" {
			return ReconcileNodeResult{}, fmt.Errorf("%w：无法核实账号或实例，记录已保留，请先同步账号", ErrNodeStateConflict)
		}
		checkCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		absent, err = checker.ConfirmRuntimeAbsent(checkCtx, account, endpoint)
		if err != nil {
			return ReconcileNodeResult{}, fmt.Errorf("%w：请检查账号授权和网络后重试，记录已保留", ErrStopNotVerified)
		}
	}
	if !absent {
		return ReconcileNodeResult{Online: true, Message: "实例仍在线，记录已保留。如需停止计费，请使用「释放显卡」。"}, nil
	}

	now := s.nowISO()
	err = db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		// 等待官方清单时可能刚完成一次心跳、换绑或重新纳管，晚到的结论不能覆盖更新的在线证据。
		var name string
		err = tx.QueryRowContext(ctx, `DELETE FROM pool_nodes WHERE id=? AND mode=? AND source_type='colab'
			AND COALESCE(account_id,'')=? AND TRIM(COALESCE(colab_endpoint,''))=?
			AND status=? AND created_at=? AND colab_presence_revision=? RETURNING name`,
			id, mode, account, endpoint, state, created, revision).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w：核对期间显卡状态已变化，请刷新后重试", ErrNodeStateConflict)
		}
		if err != nil {
			return err
		}
		if err := recordNodeRemovalInTx(ctx, tx, actor, id, name, source, now); err != nil {
			return err
		}
		if mode == string(core.ModeLive) && account != "" {
			if err := RecalculateAccountBurnRateInTx(ctx, tx, account, mode, now); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return ReconcileNodeResult{}, err
	}
	s.invalidateNodeTunnel(id)
	s.InvalidateRemoteNode(id)
	s.publishPoolEvent(ctx, map[string]any{"node_id": id, "status": "stopped", "removed": true})
	return ReconcileNodeResult{Removed: true, Message: "已核实实例不在线，已清理本地记录。未发送停卡请求，未补扣计算点。"}, nil
}
