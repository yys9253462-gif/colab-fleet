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

// saveImageJobReceipt stores only a non-replayable receipt. The terminal
// gateway audit row is idempotent and committed in the same transaction.
// Caller holds the job lock (or is preparing a new, unpublished job).
func (s *Service) saveImageJobReceipt(j *imageJobRecord, statusCode int) error {
	return s.saveImageJobReceiptWithContext(context.Background(), j, statusCode)
}

func (s *Service) saveImageJobReceiptWithContext(parent context.Context, j *imageJobRecord, statusCode int) error {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	cached := 0
	if j.cached {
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
			j.id, j.keyID, j.model, string(j.mode), j.status, j.nodeID, j.delivery, cached, j.errCode,
			j.createdAt.UTC().Format(time.RFC3339Nano), j.updatedAt.UTC().Format(time.RFC3339Nano))
		if err != nil {
			return err
		}
		if statusCode != 0 {
			entry := GatewayRequestLog{ID: "gwr-" + j.id, Protocol: "openai-image", Model: j.model, NodeID: j.nodeID,
				KeyID: j.keyID, Mode: string(j.mode), RoutingStrategy: j.strategy, StatusCode: statusCode,
				ErrorMessage: j.errCode, LatencyMS: j.updatedAt.Sub(j.createdAt).Milliseconds(), CreatedAt: j.updatedAt.UTC().Format(time.RFC3339Nano)}
			// Cached results are gateway-local requests, not a new node inference.
			if j.cached {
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

func (m *imageJobManager) persistTerminalLocked(j *imageJobRecord, statusCode int) {
	if err := m.svc.saveImageJobReceipt(j, statusCode); err != nil {
		slog.Error("Image job terminal receipt unavailable", "job_id", j.id)
		// Do not report a durably confirmed terminal result if its receipt
		// failed. The prior nonterminal row remains for recovery.
		m.releaseResult(j)
		j.status = "uncertain"
		j.errCode = "job_receipt_unavailable"
		j.errText = "Job terminal state was not durably recorded; do not automatically resubmit."
		j.stage = "Terminal receipt unavailable"
		return
	}
	m.maybePruneReceipts(j.updatedAt)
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
