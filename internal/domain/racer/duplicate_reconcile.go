package racer

import (
	"context"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// reconcileReleasedPeer 只接收已核实释放的申请回执。取消竞速后仍须完成本地收尾，
// 此处不再请求停机，也不按刚刚同步的实例补扣计算点。
func (s *Service) reconcileReleasedPeer(ctx context.Context, roundStarted time.Time, result *AllocateResult) error {
	return s.reconcileReleasedPeerWithMode(ctx, roundStarted, result, false)
}

// reconcileReleasedPeerWithMode 在普通迟到/重复卡回收之外，对本轮显存不达标触发降级退卡（downgradeReclaim=true）的实例，
// 放行原生 CLI + 公开异步通道组合，推进同步版本并按六项严格安全条件清理同轮内被定时同步抢先纳管的误登记节点。
func (s *Service) reconcileReleasedPeerWithMode(ctx context.Context, roundStarted time.Time, result *AllocateResult, downgradeReclaim bool) error {
	// 旧网页、公开接口以及无会话名官方 CLI 迟到卡均没有 CLI 会话名，
	// 仍必须推进账号同步版本号阻断在途旧扫描重纳管；时间下界非零时再按时间下界清理同端点副本。
	if result == nil || result.Mode != string(core.ModeLive) ||
		strings.TrimSpace(result.AccountID) == "" || strings.TrimSpace(result.ColabEndpoint) == "" {
		return nil
	}
	sessionName := strings.TrimSpace(result.CLISessionName)
	if !downgradeReclaim && ((result.ManagedCLI && result.PublicV1Beta) || (!result.ManagedCLI && sessionName != "")) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var removedIDs []string
	err := db.RunWithRetry(ctx, 3, func() error {
		removedIDs = nil
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		// 先锁定同一账号。已经发出的旧同步可能看到了云端实例，却尚未将其写入显卡池。
		// 退卡回执占用新序号，即使没有正在执行的账号同步或时间下界缺失，也能让同时在途的游离卡扫描失效。
		if _, err := tx.ExecContext(ctx, `UPDATE accounts SET sync_applied_revision=sync_revision+1, sync_revision=sync_revision+1 WHERE id=?`, result.AccountID); err != nil {
			return err
		}
		if !roundStarted.IsZero() {
			var ids []string
			if downgradeReclaim {
				ids, err = pool.RemoveReclaimedDowngradeNodesInTxWithIDs(ctx, tx, result.AccountID, result.ColabEndpoint, result.RuntimeID, roundStarted)
			} else {
				ids, err = pool.RemoveReleasedPeerWithAltInTxWithIDs(ctx, tx, result.AccountID, result.ColabEndpoint, result.RuntimeID, sessionName, roundStarted)
			}
			if err != nil {
				return err
			}
			removedIDs = ids
		}
		return tx.Commit()
	})
	if err != nil {
		return err
	}
	if len(removedIDs) > 0 {
		s.mu.RLock()
		onInvalidated := s.onNodeInvalidated
		s.mu.RUnlock()
		if onInvalidated != nil {
			for _, id := range removedIDs {
				if trimmed := strings.TrimSpace(id); trimmed != "" {
					onInvalidated(trimmed)
				}
			}
		}
	}
	return nil
}
