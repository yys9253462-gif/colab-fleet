package app

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 升级只能跳过已明确交出执行权的任务，不能用“已请求挂起”代替“已收尾”。
func verifyPanelRacesSuspended(ctx context.Context, store *db.Store) error {
	var pending bool
	err := store.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM racer_tasks WHERE `+racer.UnsettledTaskSQL+`
 AND NOT (status='queued' AND max_attempts=0 AND zero_cu_t4=0 AND owner_id='' AND suspend_requested>?))`, time.Now().Unix()).Scan(&pending)
	if err != nil {
		return err
	}
	if pending {
		return errRacesDraining
	}
	return nil
}

var errRacesDraining = errors.New("正在等待抢卡回执，尚不能切换程序")

// Windows 在发行件下载和校验之后才发出请求。升级失败主动解除，崩溃时依靠到期租约恢复。
func suspendPanelRaces(ctx context.Context, store *db.Store) (func(), error) {
	if err := panelUpdateTasksIdle(ctx, store); err != nil {
		return nil, err
	}
	until := time.Now().Add(5 * time.Minute).Unix()
	_, err := store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET suspend_requested=? WHERE status IN `+racer.ActiveTaskStatusesSQL+`
 AND max_attempts=0 AND zero_cu_t4=0 AND finished_at IS NULL`, until)
	if err != nil {
		return nil, err
	}
	release := func() {
		clear, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := store.SQL.ExecContext(clear, `UPDATE racer_tasks SET suspend_requested=CASE WHEN status='queued' AND owner_id='' THEN -1 ELSE 0 END WHERE suspend_requested=?`, until); err != nil {
			log.Print("取消升级后暂未解除抢卡挂起请求，将在租约到期后恢复")
		}
	}
	wait, done := context.WithTimeout(ctx, 4*time.Minute)
	defer done()
	for {
		if err := panelUpdateTasksIdle(wait, store); err != nil {
			release()
			return nil, err
		}
		if err := verifyPanelRacesSuspended(wait, store); err == nil {
			return release, nil
		} else if !errors.Is(err, errRacesDraining) {
			release()
			return nil, err
		}
		select {
		case <-time.After(250 * time.Millisecond):
		case <-wait.Done():
			release()
			return nil, errors.New("等待抢卡收尾超时，已取消本次升级")
		}
	}
}
