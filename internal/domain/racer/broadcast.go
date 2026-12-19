package racer

import (
	"context"
	"encoding/json"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"log"
	"time"
)

const broadcastCapacity = 256

func highPriorityAlertBroadcast(kind string) bool {
	switch kind {
	case "release_unconfirmed", "review_alert", "racer_wait_alert":
		return true
	}
	return false
}

func terminalBroadcast(kind string) bool {
	switch kind {
	case "winner_locked", "task_cancelled", "task_failed", "release_unconfirmed", "review_alert", "racer_wait_alert":
		return true
	}
	return false
}

// 关闭长连接时仍有申请在收尾。等任务结束后再封闭队列，优先送达终态，限时等待广播协程退出。
func (s *Service) finishBroadcasts() {
	s.mu.Lock()
	s.broadcastClosed = true
	done, cancel := s.broadcastDone, s.cancelBroadcast
	s.mu.Unlock()
	if done == nil {
		return
	}
	timer := time.NewTimer(1500 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-done:
		return
	case <-timer.C:
		cancel()
	}
	stopTimer := time.NewTimer(500 * time.Millisecond)
	defer stopTimer.Stop()
	select {
	case <-done:
	case <-stopTimer.C:
		log.Print("抢卡事件广播未按时停止，请检查消息总线")
	}
}

// 只缓存跨进程实时通知。数据库及本机回放不受队列淘汰影响。
func (s *Service) enqueueBroadcastLocked(ev RacerLogEntry) {
	q := s.broadcastPending
	if len(q) >= broadcastCapacity {
		drop := -1
		for i, v := range q {
			if v.Type == "concurrency" {
				drop = i
				break
			}
			if drop == -1 && !terminalBroadcast(v.Type) {
				drop = i
			}
		}
		if drop < 0 {
			if !highPriorityAlertBroadcast(ev.Type) {
				return
			}
			// 队列全部被终态/高危事件占满时，优先淘汰最老的非高危终态，尽量保全高危计费与等待告警。
			drop = 0
			for i, v := range q {
				if !highPriorityAlertBroadcast(v.Type) {
					drop = i
					break
				}
			}
		}
		evicted := q[drop]
		if terminalBroadcast(evicted.Type) {
			log.Printf("[星穹二代] 抢卡广播队列满载，淘汰较早高优事件（任务=%s，类型=%s），请核对任务记录", evicted.TaskID, evicted.Type)
		}
		q = append(q[:drop], q[drop+1:]...)
	}
	s.broadcastPending = append(q, ev)
	if !s.broadcasting {
		s.broadcasting = true
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		s.broadcastDone, s.cancelBroadcast = done, cancel
		go func(target bus.EventBus) { defer close(done); defer cancel(); s.drainBroadcasts(ctx, target) }(s.bus)
	}
}

func (s *Service) drainBroadcasts(ctx context.Context, target bus.EventBus) {
	defer func() {
		if rec := recover(); rec != nil {
			s.mu.Lock()
			s.broadcasting = false
			s.mu.Unlock()
			log.Printf("[星穹二代] 抢卡事件广播协程异常已恢复：%v", rec)
		}
	}()
	for {
		s.mu.Lock()
		if len(s.broadcastPending) == 0 || ctx.Err() != nil {
			s.broadcastPending = nil
			s.broadcasting = false
			s.mu.Unlock()
			return
		}
		ev := s.broadcastPending[0]
		s.broadcastPending[0] = RacerLogEntry{}
		s.broadcastPending = s.broadcastPending[1:]
		s.mu.Unlock()
		if !terminalBroadcast(ev.Type) && s.shutdownContext().Err() != nil {
			continue
		}
		if raw, err := json.Marshal(ev); err == nil {
			deadline, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			if err := target.Publish(deadline, TopicRacerEvents, raw); err != nil && terminalBroadcast(ev.Type) {
				log.Printf("抢卡终态广播失败，事件 %s，请从任务记录核对", ev.Type)
			}
			cancel()
		}
	}
}
