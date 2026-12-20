package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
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
	// alertDedupSettingKey 在单机或无 Redis 模式下用于跨重启轻量落盘未过期去重截止时间。
	alertDedupSettingKey = "alert_dedup_state_v1"
	alertDedupMaxEntries = 512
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

// subscribeAlertTopic 优先使用同步就绪订阅，确保调用返回时订阅已生效，消除启动恢复与首次对账漏订阅竞态。
func subscribeAlertTopic(ctx context.Context, eb bus.EventBus, topic string) (<-chan bus.Event, func()) {
	ch, stop, err := bus.SubscribeReady(ctx, eb, topic)
	if err == nil {
		return ch, stop
	}
	if ctx.Err() != nil || errors.Is(err, bus.ErrBusClosed) {
		return ch, stop
	}
	log.Printf("[星穹二代] 同步订阅告警主题 %s 失败，降级异步重连订阅：%v", topic, err)
	return eb.Subscribe(ctx, topic)
}

// startAlertDispatcher 订阅抢卡与保活事件总线，把关键事件转成告警，经有界队列以受控小并发投递到已配置的 Webhook 通道。
// 转发器绑定独立生命周期上下文，不会在 MarkShuttingDown 初段随一般后台协程被提前杀掉，而是等抢卡收尾排水完成后再优雅退出。
// 通过 alertStarting/alertReadyCh 屏障与 drainAlertDispatcher 严格互斥，彻底消除并发 Add/Wait 竞态。
func (a *Application) startAlertDispatcher(ctx context.Context) {
	if a == nil || a.Bus == nil || a.Ledger == nil {
		return
	}
	a.alertMu.Lock()
	if a.alertStarted || a.alertStarting || a.alertDrained || a.shuttingDown.Load() {
		a.alertMu.Unlock()
		return
	}
	alertCtx, alertCancel := context.WithCancel(context.WithoutCancel(ctx))
	drainCh := make(chan struct{})
	readyCh := make(chan struct{})
	a.alertStarting = true
	a.alertReadyCh = readyCh
	a.alertCancel = alertCancel
	a.alertDrainCh = drainCh
	a.alertMu.Unlock()

	racerCh, racerStop := subscribeAlertTopic(alertCtx, a.Bus, racer.TopicRacerEvents)
	poolCh, poolStop := subscribeAlertTopic(alertCtx, a.Bus, pool.TopicPoolEvents)

	jobs := make(chan alertJob, alertQueueSize)
	enqueue := func(j alertJob) {
		select {
		case jobs <- j:
		default:
			log.Printf("[星穹二代] 告警队列已满，丢弃告警：%s", j.title)
		}
	}

	a.alertMu.Lock()
	if a.alertDrained || a.shuttingDown.Load() || alertCtx.Err() != nil {
		a.alertStarting = false
		a.alertReadyCh = nil
		a.alertCancel = nil
		a.alertDrainCh = nil
		a.alertMu.Unlock()
		racerStop()
		poolStop()
		alertCancel()
		close(readyCh)
		return
	}

	for i := 0; i < alertDispatchWorkers; i++ {
		a.alertWG.Go(func() {
			runSafeBackground("alert-dispatch-worker", func() {
				for j := range jobs {
					runSafeBackground("alert-dispatch-item", func() {
						dctx, cancel := context.WithTimeout(alertCtx, alertDispatchDeadline)
						defer cancel()
						if a.claimAlertDedup(dctx, j) {
							a.Ledger.DispatchAlert(dctx, j.event, j.title, j.body)
						}
					})
				}
			})
		})
	}

	a.alertWG.Go(func() {
		runSafeBackground("alert-dispatcher-loop", func() {
			defer close(jobs)
			defer racerStop()
			defer poolStop()
			drainBuffered := func() {
				racerStop()
				poolStop()
				for {
					progressed := false
					if racerCh != nil {
						select {
						case ev, ok := <-racerCh:
							if !ok {
								racerCh = nil
							} else {
								if j, match := racerAlert(ev.Payload); match {
									enqueue(j)
								}
								progressed = true
							}
						default:
						}
					}
					if poolCh != nil {
						select {
						case ev, ok := <-poolCh:
							if !ok {
								poolCh = nil
							} else {
								if j, match := poolAlert(ev.Payload); match {
									enqueue(j)
								}
								progressed = true
							}
						default:
						}
					}
					if !progressed {
						return
					}
				}
			}
			for {
				select {
				case <-alertCtx.Done():
					return
				case <-drainCh:
					drainBuffered()
					return
				case ev, ok := <-racerCh:
					if !ok {
						racerCh = nil
						if poolCh == nil {
							return
						}
						continue
					}
					if j, match := racerAlert(ev.Payload); match {
						enqueue(j)
					}
				case ev, ok := <-poolCh:
					if !ok {
						poolCh = nil
						if racerCh == nil {
							return
						}
						continue
					}
					if j, match := poolAlert(ev.Payload); match {
						enqueue(j)
					}
				}
			}
		})
	})
	a.alertStarted = true
	a.alertStarting = false
	a.alertReadyCh = nil
	a.alertMu.Unlock()
	close(readyCh)
}

// drainAlertDispatcher 在抢卡收尾完成后给告警转发器留出短排水窗投递已入队与停机期终态告警，随后取消订阅并回收全部工作协程。
func (a *Application) drainAlertDispatcher(timeout time.Duration) {
	if a == nil {
		return
	}
	a.alertMu.Lock()
	a.alertDrained = true
	readyCh := a.alertReadyCh
	starting := a.alertStarting
	started := a.alertStarted
	cancel := a.alertCancel
	if starting && !started && cancel != nil {
		cancel()
	}
	a.alertMu.Unlock()

	if starting && readyCh != nil {
		<-readyCh
	}

	a.alertMu.Lock()
	started = a.alertStarted
	drainCh := a.alertDrainCh
	cancel = a.alertCancel
	a.alertMu.Unlock()
	if !started {
		return
	}
	a.alertDrainOnce.Do(func() {
		if drainCh != nil {
			close(drainCh)
		}
	})
	done := make(chan struct{})
	go func() {
		a.alertWG.Wait()
		close(done)
	}()
	if timeout <= 0 {
		timeout = closeAlertDrainTimeout
	}
	timer := time.NewTimer(timeout)
	select {
	case <-done:
		timer.Stop()
	case <-timer.C:
		log.Printf("[星穹二代] 告警转发器排水达到 %v 上限，正在强制结束挂起投递", timeout)
		if cancel != nil {
			cancel()
		}
		forceTimer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-done:
			forceTimer.Stop()
		case <-forceTimer.C:
		}
	}
	// 退出前确保转发器独立上下文已取消，释放所有事件总线订阅绑定。
	if cancel != nil {
		cancel()
	}
	a.alertMu.Lock()
	a.alertStarted = false
	a.alertCancel = nil
	a.alertDrainCh = nil
	a.alertMu.Unlock()
}

func (a *Application) claimAlertDedup(ctx context.Context, j alertJob) bool {
	if a == nil || j.dedupKey == "" {
		return true
	}
	isRedis := false
	if a.Bus != nil {
		_, isRedis = a.Bus.(*bus.RedisBus)
		// 短时分布式去重锁有意不提前释放，待租期自然过期，防止先投递完的副本释放锁后被慢副本重复推送。
		_, acquired, err := a.Bus.TryLock(ctx, j.dedupKey, alertDedupTTL)
		if err == nil {
			if !acquired {
				return false
			}
			if isRedis {
				return true
			}
		} else {
			if ctx.Err() != nil {
				return false
			}
			log.Printf("[星穹二代] 告警去重锁申请失败（降级继续检查）：%v", err)
		}
	}
	// 单机（MemoryBus）或外部数据库未配 Redis 时，将未过期去重截止时间轻量落盘至数据库，确保跨重启收敛不重复推送。
	if !isRedis && a.Store != nil && a.Store.SQL != nil {
		return a.claimPersistentAlertDedup(ctx, j.dedupKey)
	}
	return true
}

func (a *Application) claimPersistentAlertDedup(ctx context.Context, dedupKey string) bool {
	a.alertDedupMu.Lock()
	defer a.alertDedupMu.Unlock()

	now := time.Now().UTC()
	nowUnix := now.Unix()
	expiresUnix := now.Add(alertDedupTTL).Unix()
	nowISO := now.Format(time.RFC3339)

	acquired := true
	err := db.RunWithRetry(ctx, 3, func() error {
		acquired = true
		tx, err := a.Store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()

		if _, err := tx.ExecContext(ctx,
			`INSERT INTO system_settings(key, value_json, updated_at) VALUES (?, '{}', ?) ON CONFLICT(key) DO NOTHING`,
			alertDedupSettingKey, nowISO,
		); err != nil {
			return err
		}
		selectSQL := `SELECT value_json FROM system_settings WHERE key = ?`
		if a.Store.Dialect == db.DialectPostgres {
			selectSQL += ` FOR UPDATE`
		}
		var raw string
		if err := tx.QueryRowContext(ctx, selectSQL, alertDedupSettingKey).Scan(&raw); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		state := make(map[string]int64)
		if strings.TrimSpace(raw) != "" {
			_ = json.Unmarshal([]byte(raw), &state)
		}
		for k, exp := range state {
			if exp <= nowUnix {
				delete(state, k)
			}
		}
		if exp, exists := state[dedupKey]; exists && exp > nowUnix {
			acquired = false
			return nil
		}
		state[dedupKey] = expiresUnix
		if len(state) > alertDedupMaxEntries {
			type entry struct {
				key string
				exp int64
			}
			items := make([]entry, 0, len(state))
			for k, exp := range state {
				items = append(items, entry{key: k, exp: exp})
			}
			sort.Slice(items, func(i, j int) bool {
				if items[i].exp == items[j].exp {
					return items[i].key < items[j].key
				}
				return items[i].exp < items[j].exp
			})
			for i := 0; i < len(items)-alertDedupMaxEntries; i++ {
				if items[i].key == dedupKey {
					continue
				}
				delete(state, items[i].key)
			}
		}
		encoded, err := json.Marshal(state)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE system_settings SET value_json = ?, updated_at = ? WHERE key = ?`,
			string(encoded), nowISO, alertDedupSettingKey,
		); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		if ctx.Err() != nil {
			return false
		}
		log.Printf("[星穹二代] 持久化告警去重写入失败（降级继续投递）：%v", err)
		return true
	}
	return acquired
}

// extractEndpointAfterPrefix 从固定中文前缀后提取紧随其后的端点标识（截断于中英文标点与空白）。
func extractEndpointAfterPrefix(msg, prefix string) string {
	idx := strings.Index(msg, prefix)
	if idx < 0 {
		return ""
	}
	rest := strings.TrimSpace(msg[idx+len(prefix):])
	if rest == "" {
		return ""
	}
	for i, r := range rest {
		if r == ' ' || r == '\t' || r == '，' || r == ',' || r == '。' || r == '）' || r == ')' || r == '；' || r == ';' {
			return strings.TrimSpace(rest[:i])
		}
	}
	return rest
}

// classifyReviewAlert 区分一次性终态胜卡扣费告警、重启补查告警、胜卡合并失败告警、首胜中断/延迟补查告警、记录损坏告警与普通过程核对提醒，
// 防止同账号普通核对/隔离提醒占锁 3 分钟后静默吞掉一次性终态扣费告警，也防止无账号重启补查告警被丢弃。
func classifyReviewAlert(msg string) (kind string, scope string) {
	switch {
	case strings.Contains(msg, "核对记录损坏"):
		return "restore_corrupt", ""
	case strings.Contains(msg, "补查其他创建请求前中断") || strings.Contains(msg, "重启后仍有") || strings.Contains(msg, "重启补查"):
		return "restart_peer_recheck", ""
	case strings.Contains(msg, "停止任务后自动核对未能确认") || strings.Contains(msg, "停止自动核对未能确认") || strings.Contains(msg, "停止后自动核对未能确认") || strings.Contains(msg, "停止后核对未闭合创建请求时"):
		return "stop_recheck", ""
	case strings.Contains(msg, "任务状态多次未能合并提交"):
		return "winner_merge_failed", ""
	case strings.Contains(msg, "已复核胜卡归属，重试仍无法入池"):
		return "winner_pool_retry_failed", ""
	case strings.HasPrefix(msg, "恢复胜卡端点 ") && strings.Contains(msg, "双查释放尚未确认"):
		return "winner_recover_release_retry", extractEndpointAfterPrefix(msg, "恢复胜卡端点 ")
	case strings.HasPrefix(msg, "恢复胜卡端点 ") && strings.Contains(msg, "完成双重核对释放"):
		return "winner_recover_released", extractEndpointAfterPrefix(msg, "恢复胜卡端点 ")
	case strings.HasPrefix(msg, "恢复胜卡端点 ") || strings.HasPrefix(msg, "胜卡端点 ") || strings.Contains(msg, "未确认云端已停止") || strings.Contains(msg, "人工核对计费"):
		ep := extractEndpointAfterPrefix(msg, "恢复胜卡端点 ")
		if ep == "" {
			ep = extractEndpointAfterPrefix(msg, "胜卡端点 ")
		}
		return "winner_terminal", ep
	case strings.Contains(msg, "已结束本次补登记"):
		ep := extractEndpointAfterPrefix(msg, "原胜卡端点 ")
		return "winner_terminal_ended", ep
	case strings.Contains(msg, "首胜后补查"):
		ep := ""
		if idx := strings.Index(msg, "首胜后补查"); idx >= 0 {
			after := msg[idx+len("首胜后补查"):]
			ep = extractEndpointAfterPrefix(after, "（")
			if ep == "" {
				ep = extractEndpointAfterPrefix(after, "(")
			}
		}
		return "post_winner_release", ep
	case strings.Contains(msg, "首胜时被中断") || strings.Contains(msg, "胜出收尾核对") || strings.Contains(msg, "未闭合的创建回执"):
		return "post_winner_recheck", ""
	default:
		return "", ""
	}
}

func racerAlert(raw []byte) (alertJob, bool) {
	var ev racer.RacerLogEntry
	if json.Unmarshal(raw, &ev) != nil {
		return alertJob{}, false
	}
	msg := strings.TrimSpace(ev.Message)
	taskID := strings.TrimSpace(ev.TaskID)
	switch ev.Type {
	case "release_unconfirmed":
		if msg == "" {
			return alertJob{}, false
		}
		account := strings.TrimSpace(ev.AccountID)
		nodeRef := strings.TrimSpace(ev.NodeID)
		scope := nodeRef
		if scope == "" {
			scope = core.HashToken(msg)
		}
		body := msg
		if taskID != "" {
			body = fmt.Sprintf("任务 %s · %s", taskID, msg)
		}
		return alertJob{
			event:    AlertUnlocatedAssignment,
			title:    "云端算力卡释放未确认，可能仍在扣费",
			body:     body,
			dedupKey: alertDedupKeyFromParts(AlertUnlocatedAssignment, "release_unconfirmed", taskID, account, scope),
		}, true
	case "review_alert":
		account := strings.TrimSpace(ev.AccountID)
		if taskID == "" || msg == "" {
			return alertJob{}, false
		}
		kind, scope := classifyReviewAlert(msg)
		var dedupKey string
		switch {
		case kind != "":
			// 一次性终态扣费告警、重启补查告警与首胜中断补查告警独立去重，不与普通账号级核对/隔离提醒互斥。
			dedupKey = alertDedupKeyFromParts(AlertUnlocatedAssignment, kind, taskID, account, scope)
		case account != "":
			// 未命中固定文案分类时纳入任务编号与文案摘要，避免同账号不同任务或不同异常被单账号桶静默吞没。
			dedupKey = alertDedupKeyFromParts(AlertUnlocatedAssignment, "task_review", taskID, account, core.HashToken(msg))
		default:
			// 无账号且未命中固定分类时按任务与文案摘要兜底去重放行，避免文案漂移导致告警被静默丢弃。
			dedupKey = alertDedupKeyFromParts(AlertUnlocatedAssignment, "task_review", taskID, core.HashToken(msg))
		}
		return alertJob{
			event:    AlertUnlocatedAssignment,
			title:    "抢卡申请待核对，可能仍在扣费",
			body:     fmt.Sprintf("任务 %s · %s", taskID, msg),
			dedupKey: dedupKey,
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
		Type         string `json:"type"`
		NodeID       string `json:"node_id"`
		AccountID    string `json:"account_id"`
		NodeName     string `json:"node_name"`
		Endpoint     string `json:"endpoint"`
		AssignmentID string `json:"assignment_id"`
		Message      string `json:"message"`
	}
	if json.Unmarshal(raw, &ev) != nil {
		return alertJob{}, false
	}
	if ev.Type == "unlocated_assignment" && strings.TrimSpace(ev.AccountID) != "" {
		acc := strings.TrimSpace(ev.AccountID)
		instanceKey := strings.TrimSpace(ev.NodeID)
		if instanceKey == "" {
			instanceKey = strings.TrimSpace(ev.Endpoint)
		}
		if instanceKey == "" {
			instanceKey = strings.TrimSpace(ev.AssignmentID)
		}
		dedupKey := alertDedupKeyFromParts(AlertUnlocatedAssignment, acc)
		if instanceKey != "" {
			dedupKey = alertDedupKeyFromParts(AlertUnlocatedAssignment, acc, "instance:"+instanceKey)
		}
		return alertJob{event: AlertUnlocatedAssignment, title: "云端实例未定位，可能仍在扣费", body: ev.Message, dedupKey: dedupKey}, true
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
