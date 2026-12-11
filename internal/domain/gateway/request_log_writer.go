package gateway

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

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
	_ = db.RunWithRetry(ctx, 3, func() error {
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

const insertRequestLogSQL = `INSERT INTO gateway_requests (
	id, protocol, model, node_id, key_id, routing_strategy,
	status_code, prompt_tokens, completion_tokens, latency_ms,
	mode, error_message, created_at, timings_deployment_id, timings_prompt_tps,
	timings_generation_tps, timings_observed_at
) VALUES (?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, NULLIF(?, ''), ?, ?, NULLIF(?, ''))`

func (e GatewayRequestLog) insertArgs() []any {
	return []any{
		e.ID, e.Protocol, e.Model, e.NodeID, e.KeyID, e.RoutingStrategy, e.StatusCode,
		e.PromptTokens, e.CompletionTokens, e.LatencyMS, e.Mode, RedactSecretText(e.ErrorMessage),
		e.CreatedAt, e.timings.deploymentID, e.timings.promptTPS, e.timings.generationTPS, e.timings.observedAt,
	}
}
