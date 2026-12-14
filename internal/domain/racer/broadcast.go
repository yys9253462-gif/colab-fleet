package racer

import (
	"context"
	"encoding/json"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"time"
)

const broadcastCapacity = 256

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
			if drop == -1 && v.Type != "release_unconfirmed" && v.Type != "winner" && v.Type != "task_failed" && v.Type != "task_cancelled" {
				drop = i
			}
		}
		if drop < 0 {
			if ev.Type != "release_unconfirmed" {
				return
			}
			drop = 0
		}
		q = append(q[:drop], q[drop+1:]...)
	}
	s.broadcastPending = append(q, ev)
	if !s.broadcasting {
		s.broadcasting = true
		go s.drainBroadcasts(s.shutdownContext(), s.bus)
	}
}

func (s *Service) drainBroadcasts(ctx context.Context, target bus.EventBus) {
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
		if raw, err := json.Marshal(ev); err == nil {
			deadline, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			_ = target.Publish(deadline, TopicRacerEvents, raw)
			cancel()
		}
	}
}
