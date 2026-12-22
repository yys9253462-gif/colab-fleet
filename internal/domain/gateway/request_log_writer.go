package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net"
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
	requestLogQueueSize         = 4096
	requestLogBatchSize         = 64
	requestLogFlushEvery        = 200 * time.Millisecond
	requestLogRPMSweepEvery     = 5 * time.Minute
	requestLogBatchWriteTimeout = 5 * time.Second
	requestLogCancelGrace       = 500 * time.Millisecond
)

// requestLogWriter 把网关计量日志攒批后用单个事务写入，请求路径只做一次非阻塞入队。
// 每条 INSERT 要维护 7 棵 B 树并争用 SQLite 唯一写连接，逐条同步写会把写锁等待计入推理延迟。
type requestLogWriter struct {
	mu               sync.RWMutex
	ch               chan GatewayRequestLog
	dropped          atomic.Int64
	lastDropWarnUnix atomic.Int64
	stopped          atomic.Bool
	done             chan struct{}
	stopOnce         sync.Once
	stop             chan struct{}
	ctx              context.Context
	cancel           context.CancelFunc
	rpmSweepEvery    time.Duration
}

// WithAsyncRequestLog 启用计量日志异步批量写入（生产服务启用；测试默认同步写入便于断言）。
func WithAsyncRequestLog() Option {
	return func(s *Service) {
		runCtx, cancel := context.WithCancel(context.Background())
		s.logWriter = &requestLogWriter{
			ch:     make(chan GatewayRequestLog, requestLogQueueSize),
			done:   make(chan struct{}),
			stop:   make(chan struct{}),
			ctx:    runCtx,
			cancel: cancel,
		}
		go s.logWriter.run(s)
	}
}

// enqueue 将计量日志非阻塞投递至异步批写通道；若已进入停机态则返回 false 由调用方回退同步落盘。
func (w *requestLogWriter) enqueue(entry GatewayRequestLog) bool {
	w.mu.RLock()
	if w.stopped.Load() {
		w.mu.RUnlock()
		return false
	}
	select {
	case w.ch <- entry:
	default:
		// 队列满（写库长时间阻塞）时丢弃计量日志，绝不反压推理请求，同时按 10 秒/每 100 条节流打印告警。
		totalDropped := w.dropped.Add(1)
		nowUnix := time.Now().Unix()
		lastWarn := w.lastDropWarnUnix.Load()
		if totalDropped == 1 || totalDropped%100 == 0 || (nowUnix-lastWarn >= 10 && w.lastDropWarnUnix.CompareAndSwap(lastWarn, nowUnix)) {
			w.lastDropWarnUnix.Store(nowUnix)
			slog.Warn("异步网关计量日志队列已满，已丢弃最新日志", "dropped_total", totalDropped, "queue_size", cap(w.ch))
		}
	}
	w.mu.RUnlock()
	return true
}

func (w *requestLogWriter) run(s *Service) {
	defer close(w.done)
	batch := make([]GatewayRequestLog, 0, requestLogBatchSize)
	ticker := time.NewTicker(requestLogFlushEvery)
	defer ticker.Stop()
	sweepEvery := w.rpmSweepEvery
	if sweepEvery <= 0 {
		sweepEvery = requestLogRPMSweepEvery
	}
	rpmSweepTicker := time.NewTicker(sweepEvery)
	defer rpmSweepTicker.Stop()
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if w.ctx.Err() != nil {
			s.recordDroppedRequestLogs(int64(len(batch)))
			slog.Warn("异步网关计量日志批写因停机超时取消已丢弃", "count", len(batch), "error", w.ctx.Err())
			batch = batch[:0]
			return
		}
		writeCtx, writeCancel := context.WithTimeout(w.ctx, requestLogBatchWriteTimeout)
		s.insertRequestLogs(writeCtx, batch)
		writeCancel()
		batch = batch[:0]
	}
	flushLastUsed := func() {
		if w.ctx.Err() != nil {
			return
		}
		luCtx, luCancel := context.WithTimeout(w.ctx, requestLogBatchWriteTimeout)
		s.flushDirtyLastUsed(luCtx)
		luCancel()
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
			flushLastUsed()
		case <-rpmSweepTicker.C:
			// 周期性主动清理全部 32 个 RPM 分片的过期滑动窗口桶，防止冷门/已吊销高配额密钥长期驻留内存。
			s.SweepExpiredRPMWindows(time.Now())
		case <-w.stop:
			for {
				if w.ctx.Err() != nil {
					remaining := len(batch)
					batch = batch[:0]
				drainCanceled:
					for {
						select {
						case <-w.ch:
							remaining++
						default:
							break drainCanceled
						}
					}
					if remaining > 0 {
						s.recordDroppedRequestLogs(int64(remaining))
						slog.Warn("停机排水超时，剩余异步网关计量日志已放弃落盘", "count", remaining)
					}
					return
				}
				select {
				case e := <-w.ch:
					batch = append(batch, e)
					if len(batch) >= requestLogBatchSize {
						flush()
					}
				default:
					flush()
					flushLastUsed()
					return
				}
			}
		}
	}
}

// FlushRequestLogs 停机时停止接收新异步日志并写完队列中剩余的计量日志（最多等待 timeout，超时取消在途写库防关库竞态）。
func (s *Service) FlushRequestLogs(timeout time.Duration) {
	if s != nil && s.imageJobs != nil {
		s.imageJobs.close()
	}
	w := s.logWriter
	if w == nil {
		return
	}
	w.stopOnce.Do(func() {
		w.mu.Lock()
		w.stopped.Store(true)
		close(w.stop)
		w.mu.Unlock()
	})
	if timeout <= 0 {
		w.cancel()
		<-w.done
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-w.done:
		w.cancel()
	case <-timer.C:
		w.cancel()
		grace := time.NewTimer(requestLogCancelGrace)
		defer grace.Stop()
		select {
		case <-w.done:
		case <-grace.C:
		}
	}
}

func (s *Service) recordDroppedRequestLogs(n int64) {
	if n <= 0 {
		return
	}
	if s.logWriter != nil {
		s.logWriter.dropped.Add(n)
		return
	}
	s.syncDroppedLogs.Add(n)
}

// DroppedRequestLogs 返回因队列满、写库失败或停机超时被丢弃的计量日志总条数。
func (s *Service) DroppedRequestLogs() int64 {
	if s.logWriter != nil {
		return s.logWriter.dropped.Load()
	}
	return s.syncDroppedLogs.Load()
}

// isBatchTransientDBError 判断批写失败是否由锁忙、死锁、超时或连接中断引起，
// 此类错误拆分为 64 次逐条重试只会放大写锁雪崩，严禁走逐条降级。
func isBatchTransientDBError(err error) bool {
	if err == nil {
		return false
	}
	if db.IsRetryableDBError(err) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	low := strings.ToLower(err.Error())
	for _, kw := range []string{
		"connection refused", "connection reset", "broken pipe",
		"bad connection", "unexpected eof", "driver: bad connection",
		"database is closed", "server closed", "timeout",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func (s *Service) insertRequestLogs(ctx context.Context, entries []GatewayRequestLog) {
	if len(entries) == 0 || s.store == nil || s.store.SQL == nil {
		return
	}
	var fallbackMode string
	for i := range entries {
		if !entries[i].sanitized {
			entries[i] = sanitizeRequestLogEntry(entries[i])
		}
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

	execBatch := func() error {
		return db.RunWithRetry(ctx, 3, func() error {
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
	}

	batchErr := execBatch()
	if batchErr == nil {
		return
	}
	if len(entries) <= 1 || ctx.Err() != nil || isBatchTransientDBError(batchErr) {
		// 锁忙/断连类故障最多退避 100ms 整批再试一次，严禁无差别拆成 64×3=192 次逐条抢锁制造写锁雪崩。
		if ctx.Err() == nil && isBatchTransientDBError(batchErr) {
			timer := time.NewTimer(100 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
				if retryErr := execBatch(); retryErr == nil {
					return
				} else {
					batchErr = retryErr
				}
			}
		}
		s.recordDroppedRequestLogs(int64(len(entries)))
		slog.Warn("网关计量日志批写失败已丢弃",
			"count", len(entries),
			"log_id", entries[0].ID,
			"protocol", entries[0].Protocol,
			"error", RedactSecretText(batchErr.Error()),
		)
		return
	}
	// G-03：仅当批写事务因单条坏行数据/编码/约束错误整批回滚时，才降级逐条独立写入跳过坏行，保留其余正常计量流水。
	var failed int64
	for _, entry := range entries {
		if ctx.Err() != nil {
			failed++
			continue
		}
		if err := db.RunWithRetry(ctx, 2, func() error {
			_, execErr := s.store.SQL.ExecContext(ctx, insertRequestLogSQL, entry.insertArgs()...)
			return execErr
		}); err != nil {
			failed++
			slog.Warn("单条网关计量日志降级写入失败已跳过", "log_id", entry.ID, "protocol", entry.Protocol, "error", RedactSecretText(err.Error()))
		}
	}
	if failed > 0 {
		s.recordDroppedRequestLogs(failed)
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

// sanitizeRequestLogEntry 统一清洗所有将进入内存队列及数据库的日志字符串，杜绝大字段撑爆队列或 NUL 字符投毒事务；
// 已清洗条目直接短路返回，消除 LogRequest -> insertRequestLogs -> insertArgs 三次重复正则脱敏开销。
func sanitizeRequestLogEntry(entry GatewayRequestLog) GatewayRequestLog {
	if entry.sanitized {
		return entry
	}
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
	entry.sanitized = true
	return entry
}

func (e GatewayRequestLog) insertArgs() []any {
	clean := e
	if !clean.sanitized {
		clean = sanitizeRequestLogEntry(clean)
	}
	return []any{
		clean.ID, clean.Protocol, clean.Model, clean.NodeID, clean.KeyID, clean.RoutingStrategy, clean.StatusCode,
		clean.PromptTokens, clean.CompletionTokens, clean.LatencyMS, clean.Mode, clean.ErrorMessage,
		clean.CreatedAt, clean.timings.deploymentID, clean.timings.promptTPS, clean.timings.generationTPS, clean.timings.observedAt,
	}
}
