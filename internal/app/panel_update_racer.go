package app

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 升级只能跳过已明确交出执行权且不含待登记胜卡的任务，不能用“已请求挂起”代替“已收尾”；
// 另一运行模式已交权、无心跳且不含待登记胜卡的留置补查任务不得阻塞当前模式升级。
func verifyPanelRacesSuspended(ctx context.Context, store *db.Store) error {
	return verifyPanelRacesSuspendedInMode(ctx, store, "")
}

func verifyPanelRacesSuspendedInMode(ctx context.Context, store *db.Store, fallbackMode core.RuntimeMode) error {
	return verifyPanelRacesSuspendedWithUnsettled(ctx, store, fallbackMode, racer.UnsettledTaskSQL)
}

func verifyPanelRacesSuspendedWithUnsettled(ctx context.Context, store *db.Store, fallbackMode core.RuntimeMode, unsettledSQL string) error {
	if store == nil {
		return errors.New("无法核对抢卡任务挂起状态，请稍后重试")
	}
	var pending bool
	err := db.RunWithRetry(ctx, 3, func() error {
		activeMode, modeErr := core.ReadRuntimeMode(ctx, store.Reader(), fallbackMode)
		if modeErr != nil {
			return modeErr
		}
		return store.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM racer_tasks WHERE (`+unsettledSQL+`
 AND NOT (status='queued' AND max_attempts=0 AND zero_cu_t4=0 AND owner_id='' AND suspend_requested>? AND NOT (`+racer.PendingWinnerSQL+`))
 AND NOT (`+crossModeHandedOffRecheckSQL+`))
 OR (`+racer.PendingWinnerSQL+`))`, time.Now().Unix(), string(activeMode)).Scan(&pending)
	})
	if err != nil {
		return err
	}
	if pending {
		return errRacesDraining
	}
	return nil
}

var errRacesDraining = errors.New("正在等待抢卡回执，尚不能切换程序")

const panelRaceSuspendLeaseTTL = 5 * time.Minute

// releasePanelRacesByLease 在升级取消或失败时归还指定租约标记的抢卡挂起请求。
func releasePanelRacesByLease(store *db.Store, until int64) {
	if store == nil || store.SQL == nil || until <= 0 {
		return
	}
	clear, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.RunWithRetry(clear, 3, func() error {
		_, execErr := store.SQL.ExecContext(clear, `UPDATE racer_tasks SET suspend_requested=CASE WHEN status='queued' AND owner_id='' THEN -1 ELSE 0 END WHERE suspend_requested=?`, until)
		return execErr
	}); err != nil {
		log.Print("取消升级后暂未解除抢卡挂起请求，将在租约到期后恢复")
	}
}

// renewPanelRacesSuspension 在挂起收敛完毕、数据库备份快照前将已挂起任务租约续期至当前时间后 5 分钟，
// 覆盖快照备份、优雅停机与更新助手 45 秒就绪窗口，防止慢收尾场景下租约提前到期抢跑建卡。
func renewPanelRacesSuspension(ctx context.Context, store *db.Store) (int64, error) {
	if store == nil || store.SQL == nil {
		return 0, nil
	}
	until := time.Now().Add(panelRaceSuspendLeaseTTL).Unix()
	err := db.RunWithRetry(ctx, 5, func() error {
		_, execErr := store.SQL.ExecContext(
			ctx,
			`UPDATE racer_tasks SET suspend_requested=?
			 WHERE status='queued' AND max_attempts=0 AND zero_cu_t4=0 AND finished_at IS NULL
			   AND owner_id='' AND suspend_requested>0 AND NOT (`+racer.PendingWinnerSQL+`)`,
			until,
		)
		return execErr
	})
	if err != nil {
		return 0, err
	}
	return until, nil
}

// approveSuspendedPanelRaces 在新版或回滚版桌面通过就绪检查后，将已挂起的不限轮数任务
// suspend_requested 重置为 -1，立刻发放恢复许可并解除新任务发起拦截。
func approveSuspendedPanelRaces(ctx context.Context, store *db.Store) (int64, error) {
	if store == nil || store.SQL == nil {
		return 0, nil
	}
	var affected int64
	err := db.RunWithRetry(ctx, 5, func() error {
		res, execErr := store.SQL.ExecContext(
			ctx,
			`UPDATE racer_tasks SET suspend_requested=-1
			 WHERE status='queued' AND max_attempts=0 AND zero_cu_t4=0 AND finished_at IS NULL
			   AND owner_id='' AND suspend_requested>0 AND NOT (`+racer.PendingWinnerSQL+`)`,
		)
		if execErr != nil {
			return execErr
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	return affected, err
}

// Windows 在发行件下载和校验之后才发出请求。升级失败主动解除，崩溃时依靠到期租约恢复。
func suspendPanelRaces(ctx context.Context, store *db.Store) (func(), error) {
	return suspendPanelRacesInMode(ctx, store, "")
}

func suspendPanelRacesInMode(ctx context.Context, store *db.Store, fallbackMode core.RuntimeMode) (func(), error) {
	if err := panelUpdateTasksIdleInMode(ctx, store, fallbackMode); err != nil {
		return nil, err
	}
	until := time.Now().Add(panelRaceSuspendLeaseTTL).Unix()
	err := db.RunWithRetry(ctx, 5, func() error {
		_, execErr := store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET suspend_requested=? WHERE status IN `+racer.ActiveTaskStatusesSQL+`
 AND max_attempts=0 AND zero_cu_t4=0 AND finished_at IS NULL AND NOT (`+racer.PendingWinnerSQL+`)`, until)
		return execErr
	})
	if err != nil {
		return nil, err
	}
	release := func() {
		releasePanelRacesByLease(store, until)
	}
	wait, done := context.WithTimeout(ctx, 4*time.Minute)
	defer done()
	pollTimer := time.NewTimer(250 * time.Millisecond)
	if !pollTimer.Stop() {
		select {
		case <-pollTimer.C:
		default:
		}
	}
	defer pollTimer.Stop()
	for {
		if err := panelUpdateTasksIdleInMode(wait, store, fallbackMode); err != nil {
			release()
			return nil, err
		}
		if err := verifyPanelRacesSuspendedInMode(wait, store, fallbackMode); err == nil {
			return release, nil
		} else if !errors.Is(err, errRacesDraining) {
			release()
			return nil, err
		}
		pollTimer.Reset(250 * time.Millisecond)
		select {
		case <-pollTimer.C:
		case <-wait.Done():
			if !pollTimer.Stop() {
				select {
				case <-pollTimer.C:
				default:
				}
			}
			release()
			return nil, errors.New("等待抢卡收尾超时，已取消本次升级")
		}
	}
}
