package recipes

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

// clearStaleVRAMIfNodeEmptyInTx 在节点最后一个活跃部署下线后清除已失效的陈旧高显存遥测（P1-054）：
// - Colab 专享卡或整卡显存池引擎（vLLM/Drama3）清空后直接归零待下次心跳实测；
// - 自有 SSH 主机停掉非整卡缓存池引擎时按被停模型动态显存扣减，保留外部程序显存占用。
func clearStaleVRAMIfNodeEmptyInTx(ctx context.Context, tx *sql.Tx, nodeID, mode string, stoppedVRAMGB float64, stoppedPoolReserving bool) error {
	var remaining int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM recipe_deployments WHERE node_id=? AND mode=? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)`, nodeID, mode).Scan(&remaining); err != nil {
		return err
	}
	if remaining > 0 {
		return nil
	}
	var sourceType string
	var usedGB float64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(source_type,'colab'), COALESCE(vram_used_gb,0) FROM pool_nodes WHERE id=? AND mode=? AND status IN ('running','warm')`, nodeID, mode).Scan(&sourceType, &usedGB)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	nextUsed := 0.0
	if strings.EqualFold(strings.TrimSpace(sourceType), "ssh") && !stoppedPoolReserving && stoppedVRAMGB > 0 {
		nextUsed = roundTo(maxFloat(0, usedGB-stoppedVRAMGB), 2)
	}
	_, err = tx.ExecContext(ctx, `UPDATE pool_nodes
SET vram_used_gb = ?, vram_used_observed = FALSE, gpu_util_percent = 0, gpu_util_observed = FALSE, gpu_temperature_c = NULL, updated_at = ?
WHERE id = ? AND mode = ? AND status IN ('running','warm')`, nextUsed, core.UTCNowISO(), nodeID, mode)
	return err
}

// 先锁节点，再更新部署和密钥，与算力池停机结算的顺序一致。
// 两列同时跨过所有已签发的探针和心跳票据，不影响心跳令牌、计数及磁盘观测。
func advanceGPURevision(ctx context.Context, tx *sql.Tx, nodeID, mode string) (int64, error) {
	var revision int64
	err := tx.QueryRowContext(ctx, `UPDATE pool_nodes
    SET gpu_revision=gpu_revision+1,gpu_sample_revision=gpu_revision+1
    WHERE id=? AND mode=? AND status IN ('running','warm') RETURNING gpu_revision`, nodeID, mode).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: 显卡已下线或运行模式已变化", ErrConflict)
	}
	return revision, err
}

// 仅在收到远端已变更进程的回执后调用。没有本地部署（如清理残留进程）也要作废旧样本。
func (s *Service) settleGPUChange(ctx context.Context, nodeID, mode string, deps []activeNodeDeployment) (int64, error) {
	s.bumpNodeEpoch(nodeID)
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	var revision int64
	err := db.RunWithRetry(wctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(wctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		revision, err = advanceGPURevision(wctx, tx, nodeID, mode)
		if err != nil {
			return err
		}
		if err = stopReplacedInTx(wctx, tx, deps); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return 0, fmt.Errorf("旧模型进程已清理，但节点或部署状态回写失败，请核对在线模型：%w", err)
	}
	for _, d := range deps {
		s.resetProbeFailure(d.ID)
	}
	return revision, nil
}
