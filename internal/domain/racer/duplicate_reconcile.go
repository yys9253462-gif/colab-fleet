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
	// 旧网页与公开接口均没有 CLI 会话名，只核对本轮同账号、同端点的无会话名记录。
	if result == nil || result.Mode != string(core.ModeLive) || roundStarted.IsZero() ||
		strings.TrimSpace(result.AccountID) == "" || strings.TrimSpace(result.ColabEndpoint) == "" ||
		(result.ManagedCLI && (result.PublicV1Beta || strings.TrimSpace(result.CLISessionName) == "")) ||
		(!result.ManagedCLI && result.CLISessionName != "") {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return db.RunWithRetry(ctx, 3, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		// 先锁定同一账号。已经发出的旧同步可能看到了云端实例，却尚未将其写入显卡池。
		// 退卡回执占用新序号，即使没有正在执行的账号同步，也能让同时在途的游离卡扫描失效。
		if _, err := tx.ExecContext(ctx, `UPDATE accounts SET sync_applied_revision=sync_revision+1, sync_revision=sync_revision+1 WHERE id=?`, result.AccountID); err != nil {
			return err
		}
		if err := pool.RemoveReleasedPeerInTx(ctx, tx, result.AccountID, result.ColabEndpoint, result.CLISessionName, roundStarted); err != nil {
			return err
		}
		return tx.Commit()
	})
}
