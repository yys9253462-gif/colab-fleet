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
	AlertRacerWon            = "racer.won"
	AlertRacerFailed         = "racer.failed"
	AlertRacerWaiting        = "racer.waiting"
	AlertNodeSessionGone     = "node.session_gone"
	AlertUnlocatedAssignment = "account.unlocated_assignment"
	alertQueueSize           = 64
	alertDispatchWorkers     = 4
	alertDispatchDeadline    = 30 * time.Second
	// alertDedupTTL 显著大于单条投递超时与队列积压窗口，防止慢回调队头阻塞导致多副本重复推送。
	alertDedupTTL        = 3 * time.Minute
	alertDedupLockPrefix = "alert:dedup:"
)

type alertJob struct {
	event, title, body, dedupKey string
}

// alertDedupKeyFromParts 按业务语义构造稳定去重键，彻底剥离动态时间戳与次要字段抖动。
func alertDedupKeyFromParts(event string, parts ...string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(event))
	for _, p := range parts {
		b.WriteByte('|')
		b.WriteString(strings.TrimSpace(p))
	}
	return alertDedupLockPrefix + core.HashToken(b.String())
}

// alertDedupKey 保留兼容入口：对 JSON 载荷先剥离动态 timestamp/updated_at/created_at/seq 字段再做哈希，防时间戳穿透。
func alertDedupKey(event string, raw []byte) string {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil && len(obj) > 0 {
		delete(obj, "timestamp")
		delete(obj, "time")
		delete(obj, "created_at")
		delete(obj, "updated_at")
		delete(obj, "seq")
		delete(obj, "event_source")
		if canonical, err := json.Marshal(obj); err == nil {
			return alertDedupLockPrefix + core.HashToken(strings.TrimSpace(event)+"|"+string(canonical))
		}
	}
	return alertDedupLockPrefix + core.HashToken(strings.TrimSpace(event)+"|"+strings.TrimSpace(string(raw)))
}

// startAlertDispatcher 订阅抢卡与保活事件总线，把关键事件转成告警，经有界队列以受控小并发投递到已配置的 Webhook 通道。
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
	for i := 0; i < alertDispatchWorkers; i++ {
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
	}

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
	taskID := strings.TrimSpace(ev.TaskID)
	switch ev.Type {
	case "review_alert":
		account := strings.TrimSpace(ev.AccountID)
		if taskID == "" || account == "" || msg == "" {
			return alertJob{}, false
		}
		// 与自动对账按账号去重，避免两条路径对同一个计费缺口重复提醒。
		return alertJob{
			event: AlertUnlocatedAssignment, title: "抢卡申请待核对，可能仍在扣费",
			body:     fmt.Sprintf("任务 %s · %s", taskID, msg),
			dedupKey: alertDedupKeyFromParts(AlertUnlocatedAssignment, account),
		}, true
	case "racer_wait_alert":
		if taskID == "" || msg == "" {
			return alertJob{}, false
		}
		// 引擎控制提醒周期。这里只折叠同一等待原因的跨副本回放，不合并不同账号。
		reason := msg
		for _, category := range []string{"需要重新授权", "账单限制", "等待核对", "等待可用账号", "等待可用代理", "等待数据库恢复", "等待重试入池"} {
			if strings.Contains(msg, category) {
				reason = category
				break
			}
		}
		return alertJob{
			event: AlertRacerWaiting, title: "抢卡正在等待恢复",
			body:     fmt.Sprintf("任务 %s · %s", taskID, msg),
			dedupKey: alertDedupKeyFromParts(AlertRacerWaiting, taskID, ev.AccountID, reason),
		}, true
	case "winner_locked":
		key := alertDedupKey(AlertRacerWon, raw)
		if taskID != "" {
			key = alertDedupKeyFromParts(AlertRacerWon, "task:"+taskID)
		}
		return alertJob{
			event:    AlertRacerWon,
			title:    "抢卡成功",
			body:     fmt.Sprintf("任务 %s：%s", ev.TaskID, msg),
			dedupKey: key,
		}, true
	case "task_failed":
		key := alertDedupKey(AlertRacerFailed, raw)
		if taskID != "" {
			key = alertDedupKeyFromParts(AlertRacerFailed, "task:"+taskID)
		}
		return alertJob{
			event:    AlertRacerFailed,
			title:    "抢卡任务失败",
			body:     fmt.Sprintf("任务 %s：%s", ev.TaskID, msg),
			dedupKey: key,
		}, true
	}
	return alertJob{}, false
}

func poolAlert(raw []byte) (alertJob, bool) {
	var ev struct {
		Type      string `json:"type"`
		NodeID    string `json:"node_id"`
		AccountID string `json:"account_id"`
		NodeName  string `json:"node_name"`
		Message   string `json:"message"`
	}
	if json.Unmarshal(raw, &ev) != nil {
		return alertJob{}, false
	}
	if ev.Type == "unlocated_assignment" && ev.AccountID != "" {
		return alertJob{event: AlertUnlocatedAssignment, title: "云端实例未定位，可能仍在扣费", body: ev.Message, dedupKey: alertDedupKeyFromParts(AlertUnlocatedAssignment, ev.AccountID)}, true
	}
	if ev.Type == "keep_alive_session_gone" {
		msg := strings.TrimSpace(ev.Message)
		nodeID := strings.TrimSpace(ev.NodeID)
		key := alertDedupKey(AlertNodeSessionGone, raw)
		if nodeID != "" {
			key = alertDedupKeyFromParts(AlertNodeSessionGone, "node:"+nodeID)
		} else if strings.TrimSpace(ev.NodeName) != "" || msg != "" {
			key = alertDedupKeyFromParts(AlertNodeSessionGone, "name:"+strings.TrimSpace(ev.NodeName), "msg:"+msg)
		}
		return alertJob{
			event:    AlertNodeSessionGone,
			title:    "算力节点会话已被回收",
			body:     msg,
			dedupKey: key,
		}, true
	}
	return alertJob{}, false
}
