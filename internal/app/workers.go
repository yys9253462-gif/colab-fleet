package app

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// launchWorker 在排水前原子登记任务，避免 Wait 与最后一次 Add 交错。
func (a *Application) launchWorker(fn func()) bool {
	a.workerMu.Lock()
	defer a.workerMu.Unlock()
	if a.shuttingDown.Load() {
		return false
	}
	a.workerWG.Go(fn)
	return true
}

// StartWorkers 在后台任务角色（all / worker）下启动账单对账、节点保活与配方启动态巡检协程。
func (a *Application) StartWorkers(ctx context.Context) {
	a.workerMu.Lock()
	if a.workerCancel != nil || a.shuttingDown.Load() {
		a.workerMu.Unlock()
		return
	}
	ctx, a.workerCancel = context.WithCancel(ctx)
	a.workerWG.Add(1)
	defer a.workerWG.Done()
	a.workerMu.Unlock()
	if a.Settings.HasControl() && a.updates != nil {
		a.launchWorker(func() { a.updates.run(ctx) })
	}
	if a.Racer != nil && strings.TrimSpace(a.Settings.RedisURL) != "" && (a.Settings.HasControl() || a.Settings.HasWorker()) {
		a.launchWorker(func() { a.Racer.RunOwnerRecovery(ctx) })
	}
	// 训练由持有分布式协调锁的单一控制面副本恢复与接管，避免多控制面副本重启误杀它机进行中的准备任务。
	if a.Training != nil && a.Settings.HasControl() {
		a.startTrainingCoordinator(ctx)
	}
	if !a.Settings.HasWorker() {
		return
	}
	if a.Accounts != nil {
		a.launchWorker(func() { a.Accounts.StartBillingReconciler(ctx) })
	}
	if a.Pool != nil {
		a.launchWorker(func() { a.Pool.StartKeepAliveWorker(ctx, 30*time.Second) })
		log.Println("算力池节点自动保活后台协程已启动")
	}
	if a.Recipes != nil {
		a.launchWorker(func() { a.Recipes.RunStartingWatcher(ctx) })
		log.Println("配方启动态后台自动巡检协程已启动")
	}
	if a.Auth != nil {
		a.launchWorker(func() { a.Auth.StartSessionCleanupWorker(ctx, time.Hour) })
		log.Println("管理员过期与历史吊销会话定时清理协程已启动")
	}
	a.startAlertDispatcher(ctx)
	if a.Store != nil {
		a.launchWorker(func() { a.startStorageMaintenanceWorker(ctx, 30*time.Minute) })
		log.Println("存储层 WAL 非阻塞检查点与过期授权会话周期清理协程已启动")
	}
}

// runStorageMaintenanceOnce 在分布式互斥锁保护下执行单轮存储维护（SQLite 非阻塞 WAL 检查点 + 清理过期 OAuth PKCE 会话）。
func (a *Application) runStorageMaintenanceOnce(ctx context.Context) bool {
	if a.Store == nil {
		return false
	}
	if a.Bus != nil {
		release, acquired, lockErr := bus.TryLockRenewing(ctx, a.Bus, "storage:maintenance", 2*time.Minute, 10*time.Minute)
		if lockErr != nil || !acquired {
			return false
		}
		defer release()
	}
	if err := a.Store.CheckpointWALPassive(ctx); err != nil && ctx.Err() == nil {
		log.Printf("[星穹二代] 存储层非阻塞检查点执行失败：%v", err)
	}
	cutoffExpired := time.Now().UTC().Add(-1 * time.Hour).Format(time.RFC3339)
	cutoffConsumed := time.Now().UTC().Add(-24 * time.Hour).Format(time.RFC3339)
	if err := db.RunWithRetry(ctx, 3, func() error {
		_, err := a.Store.SQL.ExecContext(
			ctx,
			`DELETE FROM oauth_pkce_sessions WHERE expires_at < ? OR (consumed = 1 AND created_at < ?)`,
			cutoffExpired, cutoffConsumed,
		)
		return err
	}); err != nil && ctx.Err() == nil {
		log.Printf("[星穹二代] 清理过期授权会话失败：%v", err)
	}
	a.pruneHighVolumeHistory(ctx)
	return true
}

const (
	gatewayRequestRetention = 90 * 24 * time.Hour
	noisyAuditRetention     = 30 * 24 * time.Hour
	pruneBatchSize          = 5000
	pruneMaxBatches         = 20
)

// pruneHighVolumeHistory 分批清理只增不减的高频历史：超过 90 天的网关调用流水，以及超过 30 天的心跳与孤儿扫描审计。
// 登录、安全、账务与操作类审计不在此清理范围（account.sync_live 还被余额观测回溯引用）。
// 分批小事务删除，避免长时间占住 SQLite 唯一写连接。
func (a *Application) pruneHighVolumeHistory(ctx context.Context) {
	now := time.Now().UTC()
	jobs := []struct {
		query  string
		cutoff string
	}{
		{`DELETE FROM gateway_requests WHERE id IN (SELECT id FROM gateway_requests WHERE created_at < ? LIMIT ` + fmt.Sprint(pruneBatchSize) + `)`,
			now.Add(-gatewayRequestRetention).Format("2006-01-02T15:04:05Z")},
		{`DELETE FROM audit_logs WHERE id IN (SELECT id FROM audit_logs WHERE action IN ('pool.node_heartbeat', 'pool.scan_orphans') AND created_at < ? LIMIT ` + fmt.Sprint(pruneBatchSize) + `)`,
			now.Add(-noisyAuditRetention).Format("2006-01-02T15:04:05Z")},
	}
	for _, job := range jobs {
		for i := 0; i < pruneMaxBatches && ctx.Err() == nil; i++ {
			var n int64
			err := db.RunWithRetry(ctx, 3, func() error {
				res, e := a.Store.SQL.ExecContext(ctx, job.query, job.cutoff)
				if e != nil {
					return e
				}
				n, _ = res.RowsAffected()
				return nil
			})
			if err != nil || n < pruneBatchSize {
				break
			}
		}
	}
}

// startStorageMaintenanceWorker 在 worker 角色下周期性执行 SQLite 非阻塞 WAL 合并与过期 OAuth PKCE 会话清理。
func (a *Application) startStorageMaintenanceWorker(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.runStorageMaintenanceOnce(ctx)
		}
	}
}

const (
	trainingCoordinatorLockKey       = "training:coordinator"
	trainingCoordinatorLockTTL       = 30 * time.Second
	trainingCoordinatorRetryInterval = 15 * time.Second
)

// 每轮巡检必须重新取锁，最长不超过一份租约。任务本身的归属和续约独立于巡检。
func (a *Application) startTrainingCoordinator(ctx context.Context) {
	if a.Training == nil || !a.Settings.HasControl() {
		return
	}
	if a.Bus == nil {
		a.Training.Start(ctx)
		return
	}
	retry := a.trainingCoordRetry
	if retry <= 0 {
		retry = trainingCoordinatorRetryInterval
	}
	scan := func() func() {
		scanCtx, cancel := context.WithTimeout(ctx, trainingCoordinatorLockTTL*2/3)
		defer cancel()
		release, ok, err := a.Bus.TryLock(scanCtx, trainingCoordinatorLockKey, trainingCoordinatorLockTTL)
		if err != nil && ctx.Err() == nil {
			log.Printf("[星穹二代] 训练巡检锁申请失败，将在下轮重试：%v", err)
		}
		if !ok || err != nil {
			return func() {}
		}
		if scanCtx.Err() == nil {
			a.Training.RecoverStaleJobs(scanCtx)
		}
		return release
	}
	release := scan()
	if !a.launchWorker(func() {
		defer func() { release() }()
		ticker := time.NewTicker(retry)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				release()
				release = scan()
			}
		}
	}) {
		release()
	}
}
