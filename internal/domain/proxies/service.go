// 包 proxies 的订阅源加密托管、远程同步与概览主服务模块。
package proxies

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

// Service 管理多国家代理订阅池、节点测活与面向抢卡引擎的区域拨号器调度。
type Service struct {
	store *db.Store
	vault *core.Vault
	cfg   serviceConfig

	liveOnce sync.Once
	live     *liveDialerRegistry

	invalidCbMu        sync.RWMutex
	onNodesInvalidated func(nodeIDs []string)

	// 并发测活乱序写回防护：按单调测活代际与严格单调微秒时间戳原子配对，拦截先启动、后返回的旧探测覆盖新健康结果。
	probeStampMu       sync.Mutex
	lastProbeUnixMicro int64
	probeSeq           atomic.Uint64
	probeCommitMu      sync.Mutex
	probeCommitted     map[string]uint64

	// 服务级停机根上下文：统一收口后台异步自动测活与自环解析工作协程，避免停机后继续访问已关闭存储。
	rootCtxOnce sync.Once
	rootCtx     context.Context
	rootCancel  context.CancelFunc

	// 服务级测活并发信号量，防止多次并发批量测活无界叠加拖垮资源。
	probeSemOnce     sync.Once
	probeSem         chan struct{}
	fastProbeSemOnce sync.Once
	fastProbeSem     chan struct{}

	// 异步大批量自动测活受控并发槽与优雅等待组，防止导入超 24 节点同步阻塞 HTTP 响应。
	bgAutoTestOnce sync.Once
	bgAutoTestSem  chan struct{}
	bgAutoTestWG   sync.WaitGroup

	// 宿主机同出口自环代理识别器（热路径纯内存查表，零阻塞）。
	selfLoopOnce sync.Once
	selfLoop     atomic.Pointer[selfLoopDetector]
}

// serviceProbeSem 返回全服务共享的并发测活槽位，至少预留默认并发两倍空间以支持批测与定向测活并行。
func (s *Service) serviceProbeSem() chan struct{} {
	s.probeSemOnce.Do(func() {
		single := maxPositive(s.cfg.concurrency, DefaultTestConcurrency)
		limit := single * 2
		if limit < DefaultTestConcurrency*2 {
			limit = DefaultTestConcurrency * 2
		}
		s.probeSem = make(chan struct{}, limit)
	})
	return s.probeSem
}

// fastProbeLane 返回为小批量定向测活预留的独立快槽，防止两次全池批测打满主池饿死单节点交互测活。
func (s *Service) fastProbeLane() chan struct{} {
	s.fastProbeSemOnce.Do(func() {
		s.fastProbeSem = make(chan struct{}, 4)
	})
	return s.fastProbeSem
}

// nextProbeStamp 原子分配严格保序的测活代际号与单调微秒 UTC 时间戳，消除同微秒或调度交叉导致的旧代际反杀。
func (s *Service) nextProbeStamp() (uint64, string) {
	s.probeStampMu.Lock()
	defer s.probeStampMu.Unlock()
	epoch := s.probeSeq.Add(1)
	nowMicro := time.Now().UTC().UnixMicro()
	if nowMicro <= s.lastProbeUnixMicro {
		nowMicro = s.lastProbeUnixMicro + 1
	}
	s.lastProbeUnixMicro = nowMicro
	return epoch, time.UnixMicro(nowMicro).UTC().Format("2006-01-02T15:04:05.000000Z")
}

// rootContext 返回绑定服务生命周期的根上下文，供后台异步自动测活与自环解析工作协程派生。
func (s *Service) rootContext() context.Context {
	s.rootCtxOnce.Do(func() {
		s.rootCtx, s.rootCancel = context.WithCancel(context.Background())
	})
	return s.rootCtx
}

// Shutdown 触发停机取消并等待后台异步自动测活与自环解析协程在预算内优雅收敛。
func (s *Service) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	_ = s.rootContext()
	if s.rootCancel != nil {
		s.rootCancel()
	}
	done := make(chan struct{})
	go func() {
		s.bgAutoTestWG.Wait()
		if det := s.selfLoop.Load(); det != nil {
			det.waitWorkers()
		}
		close(done)
	}()
	if ctx == nil {
		<-done
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// bgAutoTestLimiter 限制后台异步自动测活最大并发任务数。
func (s *Service) bgAutoTestLimiter() chan struct{} {
	s.bgAutoTestOnce.Do(func() {
		s.bgAutoTestSem = make(chan struct{}, 2)
	})
	return s.bgAutoTestSem
}

// pruneProbeCommitted 在节点或订阅删除/差量下线后及时清理内存态测活代际表，杜绝长期运行内存慢泄漏。
func (s *Service) pruneProbeCommitted(nodeIDs ...string) {
	if s == nil || len(nodeIDs) == 0 {
		return
	}
	s.probeCommitMu.Lock()
	if s.probeCommitted != nil {
		for _, id := range nodeIDs {
			if clean := strings.TrimSpace(id); clean != "" {
				delete(s.probeCommitted, clean)
			}
		}
	}
	s.probeCommitMu.Unlock()
}

// NewService 创建代理订阅与节点领域服务实例。
func NewService(store *db.Store, vault *core.Vault, opts ...ServiceOption) *Service {
	cfg := serviceConfig{
		testTargetURL: proxycore.ColabHealthTestURL,
		concurrency:   DefaultTestConcurrency,
	}
	for _, fn := range opts {
		if fn != nil {
			fn(&cfg)
		}
	}
	return &Service{store: store, vault: vault, cfg: cfg}
}

// Overview 只读查询代理池全景概览、按地区聚合健康状态与全量脱敏节点清单。
func (s *Service) Overview(ctx context.Context) (*OverviewOut, error) {
	// 订阅和节点可能随时同步。整份总览使用同一个已提交快照。
	opts := &sql.TxOptions{ReadOnly: true}
	if s.store.Dialect == db.DialectPostgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := s.store.Reader().BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	nodes, err := listNodes(ctx, tx, NodeFilter{})
	if err != nil {
		return nil, err
	}
	stats := make(map[string]*subStat)
	for _, n := range nodes {
		addNodeStat(stats, n.SubscriptionID, n.RegionCode, n.Enabled && n.LastTestOK != nil && *n.LastTestOK)
	}
	subs, err := s.listSubscriptionDetails(ctx, tx, stats)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	s.annotateNodesSelfLoop(nodes)
	regions, enabledTotal, healthyTotal := aggregateRegions(nodes)
	build := proxycore.CurrentBuildInfo()
	return &OverviewOut{
		EngineAvailable:    true,
		EngineName:         build.EngineName,
		EngineVersion:      build.EngineVersion,
		QUICEnabled:        build.QUICEnabled,
		UTLSEnabled:        build.UTLSEnabled,
		TotalSubscriptions: len(subs),
		TotalNodes:         len(nodes),
		EnabledNodes:       enabledTotal,
		HealthyNodes:       healthyTotal,
		Subscriptions:      subs,
		Regions:            regions,
		Nodes:              nodes,
	}, nil
}

// ListSubscriptions 列出全部已托管的代理订阅源（链接全程脱敏零明文）。
func (s *Service) ListSubscriptions(ctx context.Context) ([]SubscriptionOut, error) {
	statMap, err := s.loadSubscriptionStats(ctx)
	if err != nil {
		return nil, err
	}

	return s.listSubscriptionDetails(ctx, s.store.Reader(), statMap)
}

func (s *Service) listSubscriptionDetails(ctx context.Context, reader subscriptionReader, statMap map[string]*subStat) ([]SubscriptionOut, error) {
	subRows, err := reader.QueryContext(ctx, `
		SELECT id, name, source_type, url_encrypted, node_count, region_count,
		       enabled, last_synced_at, last_error, created_at, updated_at
		FROM proxy_subscriptions
		ORDER BY created_at DESC, id DESC
	`)
	if err != nil {
		return nil, fmt.Errorf("查询代理订阅列表失败: %w", err)
	}
	defer subRows.Close()

	out := make([]SubscriptionOut, 0)
	for subRows.Next() {
		var (
			id, name, sourceType, urlEnc, createdAt, updatedAt string
			nodeCount, regionCount, enabledInt                 int
			lastSynced, lastErr                                sql.NullString
		)
		if err := subRows.Scan(
			&id, &name, &sourceType, &urlEnc, &nodeCount, &regionCount,
			&enabledInt, &lastSynced, &lastErr, &createdAt, &updatedAt,
		); err != nil {
			return nil, fmt.Errorf("读取订阅记录失败: %w", err)
		}
		urlMasked := ""
		if strings.TrimSpace(urlEnc) != "" && s.vault != nil {
			if plain, decErr := s.vault.Decrypt(urlEnc); decErr == nil {
				urlMasked = proxycore.MaskSubscriptionURL(plain)
			} else {
				urlMasked = "***"
			}
		}
		st := statMap[id]
		item := SubscriptionOut{
			ID:         id,
			Name:       name,
			SourceType: sourceType,
			URLMasked:  urlMasked,
			Enabled:    enabledInt == 1,
			CreatedAt:  createdAt,
			UpdatedAt:  updatedAt,
		}
		if st != nil {
			item.NodeCount = st.nodes
			item.RegionCount = len(st.regions)
			item.HealthyNodeCount = st.healthy
		}
		if lastSynced.Valid && lastSynced.String != "" {
			v := lastSynced.String
			item.LastSyncedAt = &v
		}
		if lastErr.Valid && strings.TrimSpace(lastErr.String) != "" {
			v := proxycore.SanitizeError(lastErr.String, 220)
			item.LastError = &v
		}
		out = append(out, item)
	}
	return out, subRows.Err()
}

type subscriptionReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// DeleteSubscription 事务级联删除指定订阅源及旗下全部代理节点。
func (s *Service) DeleteSubscription(ctx context.Context, subID string, actor string) error {
	cleanID := strings.TrimSpace(subID)
	var name string
	var subNodeIDs []string
	err := db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		query := "SELECT name FROM proxy_subscriptions WHERE id=?"
		if s.store.Dialect == db.DialectPostgres {
			query += " FOR UPDATE"
		}
		if err := tx.QueryRowContext(ctx, query, cleanID).Scan(&name); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w：指定的代理订阅源不存在", ErrNotFound)
			}
			return err
		}
		if s.store.Dialect == db.DialectPostgres {
			// 与并发测活和批量异常节点治理保持严格一致的子表主键升序行锁序，杜绝 PG 40P01 死锁。
			lockRows, lockErr := tx.QueryContext(ctx, `SELECT id FROM proxy_nodes WHERE subscription_id=? ORDER BY id ASC FOR UPDATE`, cleanID)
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
		rows, err := tx.QueryContext(ctx, `DELETE FROM proxy_nodes WHERE subscription_id=? RETURNING id`, cleanID)
		if err != nil {
			return err
		}
		subNodeIDs = subNodeIDs[:0]
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			subNodeIDs = append(subNodeIDs, id)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM proxy_subscriptions WHERE id = ?`, cleanID); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return fmt.Errorf("删除代理订阅源失败: %w", err)
	}
	s.closeLiveDialers(subNodeIDs...)
	s.pruneProbeCommitted(subNodeIDs...)
	s.pruneDeletedDialerGenerations(subNodeIDs...)
	s.writeAudit(ctx, actor, "proxies.subscription_deleted", "proxy_subscription:"+cleanID,
		fmt.Sprintf("已删除代理订阅源「%s」及旗下全部代理节点", name), nil)
	return nil
}

func (s *Service) writeAudit(ctx context.Context, actor, action, resource, detail string, meta map[string]any) {
	if actor == "" {
		actor = "admin"
	}
	metaJSON := "{}"
	if len(meta) > 0 {
		if b, err := json.Marshal(meta); err == nil {
			metaJSON = string(b)
		}
	}
	_, _ = s.store.SQL.ExecContext(ctx, `
		INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
		VALUES (?, ?, ?, ?, 'ok', ?, ?, ?)
	`, "aud-"+uuid.NewString()[:12], actor, action, resource, detail, metaJSON, core.UTCNowISO())
}
