package gateway

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// imageJobReceiptData 为异步生图回执的不可变值副本，供释放任务互斥锁后安全落库，避免在锁内执行数据库同步写入。
type imageJobReceiptData struct {
	id        string
	keyID     string
	model     string
	mode      core.RuntimeMode
	strategy  string
	status    string
	nodeID    string
	delivery  string
	cached    bool
	errCode   string
	createdAt time.Time
	updatedAt time.Time
}

func (j *imageJobRecord) receiptSnapshotLocked() imageJobReceiptData {
	return imageJobReceiptData{
		id:        j.id,
		keyID:     j.keyID,
		model:     j.model,
		mode:      j.mode,
		strategy:  j.strategy,
		status:    j.status,
		nodeID:    j.nodeID,
		delivery:  j.delivery,
		cached:    j.cached,
		errCode:   j.errCode,
		createdAt: j.createdAt,
		updatedAt: j.updatedAt,
	}
}

// saveImageJobReceipt 仅落盘不可重放的任务回执，并在同一事务中幂等写入终态网关审计流水。
// 调用方须持有任务锁或正在准备尚未对外发布的任务记录。
func (s *Service) saveImageJobReceipt(j *imageJobRecord, statusCode int) error {
	return s.saveImageJobReceiptDataWithContext(context.Background(), j.receiptSnapshotLocked(), statusCode)
}

func (s *Service) saveImageJobReceiptWithContext(parent context.Context, j *imageJobRecord, statusCode int) error {
	return s.saveImageJobReceiptDataWithContext(parent, j.receiptSnapshotLocked(), statusCode)
}

// saveImageJobReceiptDataWithContext 在不持有任务内存锁的情况下按值副本落盘回执与终态审计记录。
func (s *Service) saveImageJobReceiptDataWithContext(parent context.Context, d imageJobReceiptData, statusCode int) error {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	cached := 0
	if d.cached {
		cached = 1
	}
	return db.RunWithRetry(ctx, 3, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		_, err = tx.ExecContext(ctx, `INSERT INTO gateway_image_job_receipts
            (id,key_id,model,mode,status,node_id,delivery,cached,error_code,created_at,updated_at)
            VALUES(?,?,?,?,?,?,?,?,?,?,?)
            ON CONFLICT(id) DO UPDATE SET status=excluded.status,node_id=excluded.node_id,
            error_code=excluded.error_code,updated_at=excluded.updated_at`,
			d.id, d.keyID, d.model, string(d.mode), d.status, d.nodeID, d.delivery, cached, d.errCode,
			d.createdAt.UTC().Format(time.RFC3339Nano), d.updatedAt.UTC().Format(time.RFC3339Nano))
		if err != nil {
			return err
		}
		if statusCode != 0 {
			entry := GatewayRequestLog{ID: "gwr-" + d.id, Protocol: "openai-image", Model: d.model, NodeID: d.nodeID,
				KeyID: d.keyID, Mode: string(d.mode), RoutingStrategy: d.strategy, StatusCode: statusCode,
				ErrorMessage: d.errCode, LatencyMS: d.updatedAt.Sub(d.createdAt).Milliseconds(), CreatedAt: d.updatedAt.UTC().Format(time.RFC3339Nano)}
			// 缓存命中属于网关本地返回，不归因为单卡节点的推理调用。
			if d.cached {
				entry.NodeID = ""
			}
			if entry.RoutingStrategy == "" {
				entry.RoutingStrategy = DefaultRoutingStrategy
			}
			_, err = tx.ExecContext(ctx, insertRequestLogSQL+" ON CONFLICT(id) DO NOTHING", entry.insertArgs()...)
			if err != nil {
				return err
			}
		}
		return tx.Commit()
	})
}

// Only metadata is restored. A nonterminal receipt from another process (or a
// restarted gateway) is uncertain; it must never start again automatically.
func (s *Service) readImageJobReceipt(ctx context.Context, id string) (*imageJobRecord, error) {
	var j imageJobRecord
	var mode, created, updated string
	var cached int
	err := s.store.Reader().QueryRowContext(ctx, `SELECT id,key_id,model,mode,status,node_id,delivery,cached,error_code,created_at,updated_at
        FROM gateway_image_job_receipts WHERE id=?`, id).Scan(&j.id, &j.keyID, &j.model, &mode, &j.status, &j.nodeID, &j.delivery, &cached, &j.errCode, &created, &updated)
	if err != nil {
		return nil, err
	}
	j.mode = core.RuntimeMode(mode)
	j.cached = cached != 0
	j.createdAt, _ = time.Parse(time.RFC3339Nano, created)
	j.updatedAt, _ = time.Parse(time.RFC3339Nano, updated)
	if !j.isTerminalLocked() {
		j.status = "uncertain"
		j.errCode = "job_state_unconfirmed"
		j.stage = "Job state unavailable on this gateway"
		j.errText = "Remote completion or cancellation is unconfirmed; do not automatically resubmit."
	} else if j.status == "completed" {
		j.progress = 100
		j.stage = "Completed receipt; result no longer retained on this gateway"
		j.errCode = "result_not_retained"
	} else {
		j.stage = "Recorded terminal receipt"
		j.errText = j.errCode
	}
	return &j, nil
}

const (
	// 终态生图回执默认保留 7 天且上限 5000 条，防止长期运行导致回执表无限膨胀；
	// 所有非终态与未确认态（queued/running/cancelling/uncertain）均受保护，严禁自动裁剪。
	defaultImageReceiptRetention     = 7 * 24 * time.Hour
	defaultImageReceiptMaxTerminal   = 5000
	defaultImageReceiptPruneInterval = 10 * time.Minute
)

func (s *Service) pruneImageJobReceipts(ctx context.Context, now time.Time, retention time.Duration, maxTerminal int) (int64, error) {
	if s == nil || s.store == nil || s.store.SQL == nil {
		return 0, nil
	}
	if retention <= 0 {
		retention = defaultImageReceiptRetention
	}
	if maxTerminal <= 0 {
		maxTerminal = defaultImageReceiptMaxTerminal
	}
	pruneCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cutoff := now.UTC().Add(-retention).Format(time.RFC3339Nano)
	var totalDeleted int64
	err := db.RunWithRetry(pruneCtx, 3, func() error {
		totalDeleted = 0
		tx, err := s.store.SQL.BeginTx(pruneCtx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		resAge, err := tx.ExecContext(pruneCtx, `DELETE FROM gateway_image_job_receipts
            WHERE status IN ('completed', 'failed', 'cancelled')
              AND updated_at < ?`, cutoff)
		if err != nil {
			return err
		}
		if n, err := resAge.RowsAffected(); err == nil {
			totalDeleted += n
		}
		resCap, err := tx.ExecContext(pruneCtx, `DELETE FROM gateway_image_job_receipts
            WHERE status IN ('completed', 'failed', 'cancelled')
              AND id NOT IN (
                  SELECT id FROM gateway_image_job_receipts
                  WHERE status IN ('completed', 'failed', 'cancelled')
                  ORDER BY updated_at DESC, id DESC
                  LIMIT ?
              )`, maxTerminal)
		if err != nil {
			return err
		}
		if n, err := resCap.RowsAffected(); err == nil {
			totalDeleted += n
		}
		return tx.Commit()
	})
	return totalDeleted, err
}

func (m *imageJobManager) maybePruneReceipts(now time.Time) {
	if m == nil || m.svc == nil || m.svc.store == nil || m.svc.store.SQL == nil {
		return
	}
	if m.stopCh != nil {
		select {
		case <-m.stopCh:
			return
		default:
		}
	}
	m.budgetMu.Lock()
	if !m.receiptPruneAt.IsZero() && now.Sub(m.receiptPruneAt) < defaultImageReceiptPruneInterval {
		m.budgetMu.Unlock()
		return
	}
	m.receiptPruneAt = now
	m.budgetMu.Unlock()
	if _, err := m.svc.pruneImageJobReceipts(context.Background(), now, defaultImageReceiptRetention, defaultImageReceiptMaxTerminal); err != nil {
		slog.Warn("定期裁剪过期生图终态回执失败（不影响当前任务回执）", "error", err)
	}
}

// finishPreparedTerminal 在不持有任务内存锁 j.mu 的条件下，通过单任务回执顺序锁 j.receiptMu 先落盘终态回执；
// 落盘成功后再原子发布目标终态并通知订阅者；落盘失败则释放预占结果并单调发布 uncertain，
// 确保外部 GET/SSE/WS 与重复取消绝不会在持久化成功前提前观察到未落盘的终态或结果。
func (m *imageJobManager) finishPreparedTerminal(
	j *imageJobRecord,
	parentCtx context.Context,
	snap imageJobReceiptData,
	targetStage, targetErrCode, targetErrText string,
	targetProgress, statusCode int,
	failStage string,
) bool {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if failStage == "" {
		failStage = "Terminal receipt unavailable"
	}
	j.receiptMu.Lock()
	err := m.svc.saveImageJobReceiptDataWithContext(parentCtx, snap, statusCode)
	j.receiptMu.Unlock()

	if err != nil {
		slog.Error("异步生图终态回执落盘失败，已单调发布未确认态", "job_id", snap.id, "error", err)
		j.mu.Lock()
		m.releaseResult(j)
		j.finalizing = false
		j.status = "uncertain"
		j.nodeID = snap.nodeID
		j.errCode = "job_receipt_unavailable"
		j.errText = "Job terminal state was not durably recorded; do not automatically resubmit."
		j.stage = failStage
		j.updatedAt = snap.updatedAt
		j.receiptSeq++
		j.notifyLocked()
		j.mu.Unlock()
		return false
	}

	j.mu.Lock()
	j.finalizing = false
	j.status = snap.status
	j.nodeID = snap.nodeID
	j.stage = targetStage
	j.progress = targetProgress
	j.errCode = targetErrCode
	j.errText = targetErrText
	j.updatedAt = snap.updatedAt
	j.receiptSeq++
	j.notifyLocked()
	j.mu.Unlock()
	m.maybePruneReceipts(snap.updatedAt)
	return true
}

// persistTerminal 兼容保留入口：以当前任务状态为目标执行先落库再通知的终态提交。
func (m *imageJobManager) persistTerminal(j *imageJobRecord, statusCode int) {
	j.mu.Lock()
	snap := j.receiptSnapshotLocked()
	stage := j.stage
	errCode := j.errCode
	errText := j.errText
	progress := j.progress
	j.mu.Unlock()
	m.finishPreparedTerminal(j, context.Background(), snap, stage, errCode, errText, progress, statusCode, "Terminal receipt unavailable")
}

func (m *imageJobManager) lookup(ctx context.Context, id string) (*imageJobRecord, error) {
	if j, ok := m.get(id); ok {
		return j, nil
	}
	j, err := m.svc.readImageJobReceipt(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sql.ErrNoRows
	}
	return j, err
}

func imageJobAccessAllowed(key GatewayKey, j *imageJobRecord) bool {
	if key.ID == "" || j.keyID != key.ID || !keyAllowsModelName(key.AllowedModels, j.model) {
		return false
	}
	if model := key.restrictedModel(); model != "" && (model != j.model || key.FixedMode != string(j.mode)) {
		return false
	}
	return true
}
