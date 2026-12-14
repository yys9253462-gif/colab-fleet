package gateway

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const (
	requestLogQueueSize  = 4096
	requestLogBatchSize  = 64
	requestLogFlushEvery = 200 * time.Millisecond
)

// requestLogWriter 把网关计量日志攒批后用单个事务写入，请求路径只做一次非阻塞入队。
// 每条 INSERT 要维护 7 棵 B 树并争用 SQLite 唯一写连接，逐条同步写会把写锁等待计入推理延迟。
type requestLogWriter struct {
	ch       chan GatewayRequestLog
	dropped  atomic.Int64
	done     chan struct{}
	stopOnce sync.Once
	stop     chan struct{}
}

// WithAsyncRequestLog 启用计量日志异步批量写入（生产服务启用；测试默认同步写入便于断言）。
func WithAsyncRequestLog() Option {
	return func(s *Service) {
		s.logWriter = &requestLogWriter{
			ch:   make(chan GatewayRequestLog, requestLogQueueSize),
			done: make(chan struct{}),
			stop: make(chan struct{}),
		}
		go s.logWriter.run(s)
	}
}

func (w *requestLogWriter) enqueue(entry GatewayRequestLog) {
	select {
	case w.ch <- entry:
	default:
		// 队列满（写库长时间阻塞）时丢弃计量日志，绝不反压推理请求。
		w.dropped.Add(1)
	}
}

func (w *requestLogWriter) run(s *Service) {
	defer close(w.done)
	batch := make([]GatewayRequestLog, 0, requestLogBatchSize)
	ticker := time.NewTicker(requestLogFlushEvery)
	defer ticker.Stop()
	flush := func() {
		if len(batch) == 0 {
			return
		}
		s.insertRequestLogs(context.Background(), batch)
		batch = batch[:0]
	}
	for {
		select {
		case e := <-w.ch:
			batch = append(batch, e)
			if len(batch) >= requestLogBatchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-w.stop:
			for {
				select {
				case e := <-w.ch:
					batch = append(batch, e)
					if len(batch) >= requestLogBatchSize {
						flush()
					}
				default:
					flush()
					return
				}
			}
		}
	}
}

// FlushRequestLogs 停机时写完队列中剩余的计量日志（最多等待 timeout）。
func (s *Service) FlushRequestLogs(timeout time.Duration) {
	w := s.logWriter
	if w == nil {
		return
	}
	w.stopOnce.Do(func() { close(w.stop) })
	select {
	case <-w.done:
	case <-time.After(timeout):
	}
}

// DroppedRequestLogs 返回因队列满被丢弃的计量日志条数。
func (s *Service) DroppedRequestLogs() int64 {
	if s.logWriter == nil {
		return 0
	}
	return s.logWriter.dropped.Load()
}

func (s *Service) insertRequestLogs(ctx context.Context, entries []GatewayRequestLog) {
	if len(entries) == 0 || s.store == nil || s.store.SQL == nil {
		return
	}
	var fallbackMode string
	for i := range entries {
		entries[i] = sanitizeRequestLogEntry(entries[i])
		if entries[i].Mode == "" {
			if fallbackMode == "" {
				fallbackMode = string(s.RuntimeMode(ctx))
			}
			entries[i].Mode = fallbackMode
		}
		if entries[i].StatusCode != 200 || entries[i].Mode != string(core.ModeLive) {
			entries[i].timings = nativeTimings{}
		}
	}

	batchErr := db.RunWithRetry(ctx, 3, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		for _, entry := range entries {
			if _, err := tx.ExecContext(ctx, insertRequestLogSQL, entry.insertArgs()...); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	if batchErr == nil || len(entries) <= 1 || ctx.Err() != nil {
		return
	}
	// G-03：批写事务因单条坏行报错（如 PG 编码/约束错误）整批回滚时，自动降级逐条独立写入跳过坏行，保留其余正常计量流水。
	for _, entry := range entries {
		if err := db.RunWithRetry(ctx, 2, func() error {
			_, execErr := s.store.SQL.ExecContext(ctx, insertRequestLogSQL, entry.insertArgs()...)
			return execErr
		}); err != nil {
			slog.Warn("单条网关计量日志降级写入失败已跳过", "log_id", entry.ID, "protocol", entry.Protocol, "error", RedactSecretText(err.Error()))
		}
	}
}

const insertRequestLogSQL = `INSERT INTO gateway_requests (
	id, protocol, model, node_id, key_id, routing_strategy,
	status_code, prompt_tokens, completion_tokens, latency_ms,
	mode, error_message, created_at, timings_deployment_id, timings_prompt_tps,
	timings_generation_tps, timings_observed_at
) VALUES (?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, NULLIF(?, ''), ?, ?, NULLIF(?, ''))`

// stripNULAndInvalidUTF8 剥离 PostgreSQL 文本列严禁的 NUL（\x00）字节并修复非法 UTF-8 序列。
func stripNULAndInvalidUTF8(raw string) string {
	if raw == "" {
		return ""
	}
	return strings.ReplaceAll(strings.ToValidUTF8(raw, ""), "\x00", "")
}

// sanitizeLogModel 剥离控制字符与 NUL 字节并按字节上限安全截断（不切破多字节 UTF-8 字符）。
func sanitizeLogModel(raw string) string {
	clean := stripNULAndInvalidUTF8(strings.TrimSpace(raw))
	if clean == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(clean), MaxRequestModelBytes))
	for _, r := range clean {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			continue
		}
		rl := utf8.RuneLen(r)
		if rl < 0 {
			continue
		}
		if b.Len()+rl > MaxRequestModelBytes {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// sanitizeRequestLogEntry 统一清洗所有将进入内存队列及数据库的日志字符串，杜绝大字段撑爆队列或 NUL 字符投毒事务。
func sanitizeRequestLogEntry(entry GatewayRequestLog) GatewayRequestLog {
	entry.ID = stripNULAndInvalidUTF8(strings.TrimSpace(entry.ID))
	entry.Protocol = strings.ToLower(stripNULAndInvalidUTF8(strings.TrimSpace(entry.Protocol)))
	entry.Model = sanitizeLogModel(entry.Model)
	entry.NodeID = stripNULAndInvalidUTF8(strings.TrimSpace(entry.NodeID))
	entry.KeyID = stripNULAndInvalidUTF8(strings.TrimSpace(entry.KeyID))
	entry.RoutingStrategy = stripNULAndInvalidUTF8(strings.TrimSpace(entry.RoutingStrategy))
	entry.Mode = stripNULAndInvalidUTF8(strings.TrimSpace(entry.Mode))
	entry.ErrorMessage = RedactSecretText(entry.ErrorMessage)
	entry.CreatedAt = stripNULAndInvalidUTF8(strings.TrimSpace(entry.CreatedAt))
	entry.timings.deploymentID = stripNULAndInvalidUTF8(strings.TrimSpace(entry.timings.deploymentID))
	entry.timings.observedAt = stripNULAndInvalidUTF8(strings.TrimSpace(entry.timings.observedAt))
	return entry
}

func (e GatewayRequestLog) insertArgs() []any {
	clean := sanitizeRequestLogEntry(e)
	return []any{
		clean.ID, clean.Protocol, clean.Model, clean.NodeID, clean.KeyID, clean.RoutingStrategy, clean.StatusCode,
		clean.PromptTokens, clean.CompletionTokens, clean.LatencyMS, clean.Mode, clean.ErrorMessage,
		clean.CreatedAt, clean.timings.deploymentID, clean.timings.promptTPS, clean.timings.generationTPS, clean.timings.observedAt,
	}
}
