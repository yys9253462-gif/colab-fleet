package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
)

// 告警事件类型（Webhook 通道的 events 订阅填写这些值，或留空 / "*" 订阅全部）。
const (
	AlertRacerWon         = "racer.won"
	AlertRacerFailed      = "racer.failed"
	AlertNodeSessionGone  = "node.session_gone"
	alertQueueSize        = 64
	alertDispatchDeadline = 30 * time.Second
	alertDedupTTL         = 30 * time.Second
	alertDedupLockPrefix  = "alert:dedup:"
)

type alertJob struct {
	event, title, body, dedupKey string
}

func alertDedupKey(event string, raw []byte) string {
	return alertDedupLockPrefix + core.HashToken(event+"|"+strings.TrimSpace(string(raw)))
}

// startAlertDispatcher 订阅抢卡与保活事件总线，把关键事件转成告警，经有界队列串行投递到已配置的 Webhook 通道。
// 队列满时丢弃（告警不能反压业务流程），每条投递有总超时。
func (a *Application) startAlertDispatcher(ctx context.Context) {
	if a.Bus == nil || a.Ledger == nil {
		return
	}
	jobs := make(chan alertJob, alertQueueSize)
	enqueue := func(j alertJob) {
		select {
		case jobs <- j:
		default:
			log.Printf("[星穹二代] 告警队列已满，丢弃告警：%s", j.title)
		}
	}
	a.launchWorker(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case j := <-jobs:
				dctx, cancel := context.WithTimeout(ctx, alertDispatchDeadline)
				if a.claimAlertDedup(dctx, j) {
					a.Ledger.DispatchAlert(dctx, j.event, j.title, j.body)
				}
				cancel()
			}
		}
	})

	racerCh, racerStop := a.Bus.Subscribe(ctx, racer.TopicRacerEvents)
	poolCh, poolStop := a.Bus.Subscribe(ctx, pool.TopicPoolEvents)
	if !a.launchWorker(func() {
		defer racerStop()
		defer poolStop()
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-racerCh:
				if !ok {
					racerCh = nil
					continue
				}
				if j, match := racerAlert(ev.Payload); match {
					enqueue(j)
				}
			case ev, ok := <-poolCh:
				if !ok {
					poolCh = nil
					continue
				}
				if j, match := poolAlert(ev.Payload); match {
					enqueue(j)
				}
			}
		}
	}) {
		racerStop()
		poolStop()
	}
}

func (a *Application) claimAlertDedup(ctx context.Context, j alertJob) bool {
	if a == nil || a.Bus == nil || j.dedupKey == "" {
		return true
	}
	// 短时分布式去重锁有意不提前释放，待租期自然过期，防止先投递完的副本释放锁后被慢副本重复推送。
	_, acquired, err := a.Bus.TryLock(ctx, j.dedupKey, alertDedupTTL)
	if err == nil {
		return acquired
	}
	if ctx.Err() != nil {
		return false
	}
	log.Printf("[星穹二代] 告警去重锁申请失败（降级继续投递）：%v", err)
	return true
}

func racerAlert(raw []byte) (alertJob, bool) {
	var ev racer.RacerLogEntry
	if json.Unmarshal(raw, &ev) != nil {
		return alertJob{}, false
	}
	msg := strings.TrimSpace(ev.Message)
	switch ev.Type {
	case "winner_locked":
		return alertJob{
			event:    AlertRacerWon,
			title:    "抢卡成功",
			body:     fmt.Sprintf("任务 %s：%s", ev.TaskID, msg),
			dedupKey: alertDedupKey(AlertRacerWon, raw),
		}, true
	case "task_failed":
		return alertJob{
			event:    AlertRacerFailed,
			title:    "抢卡任务失败",
			body:     fmt.Sprintf("任务 %s：%s", ev.TaskID, msg),
			dedupKey: alertDedupKey(AlertRacerFailed, raw),
		}, true
	}
	return alertJob{}, false
}

func poolAlert(raw []byte) (alertJob, bool) {
	var ev struct {
		Type     string `json:"type"`
		NodeName string `json:"node_name"`
		Message  string `json:"message"`
	}
	if json.Unmarshal(raw, &ev) != nil {
		return alertJob{}, false
	}
	if ev.Type == "keep_alive_session_gone" {
		return alertJob{
			event:    AlertNodeSessionGone,
			title:    "算力节点会话已被回收",
			body:     strings.TrimSpace(ev.Message),
			dedupKey: alertDedupKey(AlertNodeSessionGone, raw),
		}, true
	}
	return alertJob{}, false
}
