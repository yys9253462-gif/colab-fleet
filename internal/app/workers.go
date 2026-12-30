package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/workbench"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// runSafeBackground 为长期后台协程提供统一未捕获异常拦截与堆栈落日志纵深防护，防止单路异常击穿主进程。
func runSafeBackground(name string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[星穹二代] 后台协程 %s 发生未捕获异常已拦截：%v\n%s", name, r, string(debug.Stack()))
		}
	}()
	fn()
}

var _ interface {
	PruneOrphanExecutions(ctx context.Context) (int64, error)
} = (*workbench.Service)(nil)

// launchWorker 在排水前原子登记任务并挂载统一异常恢复纵深防护，避免 Wait 与最后一次 Add 交错。
func (a *Application) launchWorker(fn func()) bool {
	a.workerMu.Lock()
	defer a.workerMu.Unlock()
	if a.shuttingDown.Load() {
		return false
	}
	a.workerWG.Go(func() {
		runSafeBackground("app-worker", fn)
	})
	return true
}

// StartWorkers 在后台任务角色（all / worker）下启动账单对账、节点保活与配方启动态巡检协程。
func (a *Application) StartWorkers(ctx context.Context) {
	a.workerMu.Lock()
	if a.workerCancel != nil || a.shuttingDown.Load() {
		a.workerMu.Unlock()
		return
	}
	workerCtx, cancel := context.WithCancel(ctx)
	a.workerCancel = cancel
	a.workerWG.Add(1)
	defer a.workerWG.Done()
	a.workerMu.Unlock()

	clustered := a.isClustered()
	if a.Racer != nil {
		a.Racer.SetClustered(clustered)
	}
	// 先通过同步就绪订阅启动告警转发器，确保随后单机恢复遗留任务、恢复巡检与首次账单对账发出的唯一告警不因订阅竞态丢失。
	if a.Settings.HasWorker() {
		a.startAlertDispatcher(ctx)
	}
	// 仅单机控制面启动时同步回收上次进程遗留任务；外部 PostgreSQL 或 Redis 集群走失联心跳回收，绝不强杀其他存活副本任务。
	if a.Racer != nil && a.Settings.HasControl() && !clustered {
		if n, rErr := a.Racer.RecoverInterruptedTasks(workerCtx); rErr != nil {
			log.Printf("[星穹二代] 回收上次遗留的抢卡任务失败：%v", rErr)
		} else if n > 0 {
			log.Printf("[星穹二代] 已处理上次进程遗留的 %d 个抢卡任务", n)
		}
	}
	if a.Settings.HasControl() && a.updates != nil {
		runMode := a.Settings.Mode
		if a.Store != nil && a.Store.SQL != nil {
			runMode = core.ResolveRuntimeMode(workerCtx, a.Store.Reader(), runMode)
		}
		// 演练模式（simulation）禁止后台自动外连 GitHub 并落盘更新缓存，保持完全离线无外网副作用。
		if runMode != core.ModeSimulation {
			a.launchWorker(func() { a.updates.run(workerCtx) })
		}
	}
	if a.Racer != nil && a.Settings.HasControl() {
		a.launchWorker(func() { a.Racer.RunSuspendedRecovery(workerCtx) })
	}
	if a.Racer != nil && clustered && (a.Settings.HasControl() || a.Settings.HasWorker()) {
		a.launchWorker(func() { a.Racer.RunOwnerRecovery(workerCtx) })
	}
	// 训练由持有分布式协调锁的单一控制面副本恢复与接管，避免多控制面副本重启误杀它机进行中的准备任务。
	if a.Training != nil && a.Settings.HasControl() {
		a.startTrainingCoordinator(workerCtx)
	}
	if !a.Settings.HasWorker() {
		return
	}
	if a.Accounts != nil {
		a.launchWorker(func() { a.Accounts.StartBillingReconciler(workerCtx) })
		a.launchWorker(func() { a.Accounts.StartEntitlementRefresh(workerCtx) })
	}
	if a.Pool != nil {
		a.launchWorker(func() { a.Pool.StartKeepAliveWorker(workerCtx, 30*time.Second) })
		log.Println("算力池节点自动保活后台协程已启动")
		a.launchWorker(func() { a.Pool.StartUnlocatedVerifier(workerCtx) })
		log.Println("算力池未定位云端实例全自动核对后台协程已启动")
	}
	if a.Recipes != nil {
		a.launchWorker(func() { a.Recipes.RunStartingWatcher(workerCtx) })
		log.Println("配方启动态后台自动巡检协程已启动")
	}
	if a.Auth != nil {
		a.launchWorker(func() { a.Auth.StartSessionCleanupWorker(workerCtx, time.Hour) })
		log.Println("管理员过期与历史吊销会话定时清理协程已启动")
	}
	if a.Store != nil {
		a.launchWorker(func() { a.startStorageMaintenanceWorker(workerCtx, 30*time.Minute) })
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
	if err := a.pruneWorkbenchOrphans(ctx); err != nil && ctx.Err() == nil {
		log.Printf("[星穹二代] 清理工作台孤儿执行历史失败：%v", err)
	}
	return true
}

func (a *Application) pruneWorkbenchOrphans(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if a == nil || a.Workbench == nil {
		return nil
	}
	_, err := a.Workbench.PruneOrphanExecutions(ctx)
	return err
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
		{`DELETE FROM audit_logs WHERE id IN (SELECT id FROM audit_logs WHERE action IN ('pool.node_heartbeat', 'pool.scan_orphans', 'pool.orphan_scanned') AND created_at < ? LIMIT ` + fmt.Sprint(pruneBatchSize) + `)`,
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
			if err != nil {
				log.Printf("[星穹二代] 周期性清理高频历史记录告警：%v", err)
				break
			}
			if n < pruneBatchSize {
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
	trainingCoordinatorScanInterval  = time.Minute
)

// startTrainingCoordinator 异步启动训练分布式协调循环：
// 1. 通过独立协程异步抢锁，绝不阻塞服务启动与监听端口就绪；
// 2. 使用 bus.TryLockLease 自动续租并实时监听 lease.Lost()，一旦失锁立即取消训练主控循环防双主脑裂，随后降级重试抢锁；
// 3. 协调锁绑定独立上下文，直到停机排水末段训练协程收尾后由 releaseTrainingCoordinator 统一释放，防止提前交锁引发竞态。
func (a *Application) startTrainingCoordinator(ctx context.Context) {
	if a.Training == nil || !a.Settings.HasControl() {
		return
	}
	a.workerMu.Lock()
	if a.shuttingDown.Load() || a.trainingCoordCancel != nil {
		a.workerMu.Unlock()
		return
	}
	coordCtx, coordCancel := context.WithCancel(context.WithoutCancel(ctx))
	a.trainingCoordCancel = coordCancel
	// 在启动登记与等待之间建立互斥边界，避免空组开始等待后才增加协程。
	defer a.workerMu.Unlock()

	if a.Bus == nil {
		a.trainingCoordWG.Go(func() {
			runSafeBackground("training-coordinator-standalone", func() {
				a.Training.Start(coordCtx)
			})
		})
		return
	}

	retry := a.trainingCoordRetry
	if retry <= 0 {
		retry = trainingCoordinatorRetryInterval
	}
	scanInterval := a.trainingCoordScanInterval
	if scanInterval <= 0 {
		scanInterval = trainingCoordinatorScanInterval
	}
	lockTTL := a.trainingCoordTTL
	if lockTTL <= 0 {
		lockTTL = trainingCoordinatorLockTTL
	}

	a.trainingCoordWG.Go(func() {
		runSafeBackground("training-coordinator", func() {
			for {
				if coordCtx.Err() != nil {
					return
				}
				lease, acquired, err := bus.TryLockLease(coordCtx, a.Bus, trainingCoordinatorLockKey, lockTTL, 0)
				if err != nil {
					if coordCtx.Err() != nil || errors.Is(err, bus.ErrBusClosed) {
						return
					}
					log.Printf("[星穹二代] 训练协调锁申请失败，将在下轮重试：%v", err)
				}
				if !acquired || err != nil || lease == nil {
					timer := time.NewTimer(retry)
					select {
					case <-coordCtx.Done():
						timer.Stop()
						return
					case <-timer.C:
					}
					continue
				}

				// 成功持有协调租约：实时监听 lease.Lost()，失锁瞬间取消主控上下文，彻底阻断双主脑裂。
				leadCtx, leadCancel := context.WithCancel(coordCtx)
				watchDone := make(chan struct{})
				go func() {
					defer close(watchDone)
					runSafeBackground("training-coordinator-lease-watch", func() {
						select {
						case <-lease.Lost():
							leadCancel()
						case <-leadCtx.Done():
						}
					})
				}()

				a.runTrainingCoordinatorLeadLoop(leadCtx, scanInterval)
				leadCancel()
				<-watchDone
				lease.Release()

				if coordCtx.Err() != nil {
					return
				}
				log.Printf("[星穹二代] 训练协调锁已失锁，已立即取消本副本训练协调主控循环并降级待命")
				timer := time.NewTimer(retry)
				select {
				case <-coordCtx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
		})
	})
}

func (a *Application) runTrainingCoordinatorLeadLoop(leadCtx context.Context, scanInterval time.Duration) {
	if leadCtx.Err() != nil {
		return
	}
	// 正常启动（总线非空）同样在夺锁首轮触发 Training.Start 以清理孤儿暂存文件与原录音并完成首轮滞留恢复；
	// 随后立即取消短子上下文退出 Start 内部冗余定时协程，由下方受 lease.Lost() 实时守护的循环接管周期扫描。
	startCtx, startCancel := context.WithCancel(leadCtx)
	a.Training.Start(startCtx)
	startCancel()
	if leadCtx.Err() != nil {
		return
	}
	ticker := time.NewTicker(scanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-leadCtx.Done():
			return
		case <-ticker.C:
			if leadCtx.Err() != nil {
				return
			}
			a.Training.RecoverStaleJobs(leadCtx)
		}
	}
}

// releaseTrainingCoordinator 在停机排水末段训练协程收敛后取消协调循环并等待协调锁安全释放。
func (a *Application) releaseTrainingCoordinator() {
	if a == nil {
		return
	}
	a.workerMu.Lock()
	cancel := a.trainingCoordCancel
	a.workerMu.Unlock()
	if cancel != nil {
		cancel()
	}
	a.trainingCoordWG.Wait()
	a.workerMu.Lock()
	a.trainingCoordCancel = nil
	a.workerMu.Unlock()
}
