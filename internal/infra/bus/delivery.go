// 本文件提供双事件总线共享的优先级保底投递、控制/终态事件识别与可观测接口。
package bus

import (
	"bytes"
	"encoding/json"
	"sync/atomic"
	"time"
)

const (
	defaultChannelBufSize     = 128
	controlChannelBufSize     = 2048
	defaultRedisPubSubBufSize = 64
	controlRedisPubSubBufSize = 256
)

// DiscardedCounter 由支持统计慢消费者丢弃事件数的总线实现提供。
type DiscardedCounter interface {
	DiscardedEvents() uint64
}

// ReconnectNotifier 由支持断线重连观测与补偿回调的分布式总线实现提供。
type ReconnectNotifier interface {
	ReconnectCount() uint64
	OnReconnect(fn func(topic string)) func()
}

func channelBufSizeForTopic(topic string) int {
	if topic == TopicClusterControl {
		return controlChannelBufSize
	}
	return defaultChannelBufSize
}

func redisPubSubBufSizeForTopic(topic string) int {
	if topic == TopicClusterControl {
		return controlRedisPubSubBufSize
	}
	return defaultRedisPubSubBufSize
}

// IsProtectedEvent 判断给定事件是否属于控制指令、终态事件或高危告警。
// 受保护事件在慢消费者通道满载时不会被后续普通日志/进度事件顶掉。
func IsProtectedEvent(topic string, payload []byte) bool {
	if topic == TopicClusterControl {
		return true
	}
	kind := extractEventType(payload)
	switch kind {
	case "winner_locked", "task_cancelled", "task_failed",
		"release_unconfirmed", "review_alert", "racer_wait_alert",
		"done", "failed", "cancelled", "completed", "error", "stopped":
		return true
	default:
		return false
	}
}

func isHighPriorityAlertEvent(topic string, payload []byte) bool {
	if topic == TopicClusterControl {
		return true
	}
	switch extractEventType(payload) {
	case "release_unconfirmed", "review_alert", "racer_wait_alert":
		return true
	default:
		return false
	}
}

func extractEventType(payload []byte) string {
	if len(payload) < 10 || !bytes.Contains(payload, []byte(`"type"`)) {
		return ""
	}
	var head struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(payload, &head) != nil {
		return ""
	}
	return head.Type
}

// deliverEventPriority 将事件非阻塞写入订阅通道：
// 1. 通道未满时直接零额外开销写入；
// 2. 慢消费者通道满载时优先淘汰最旧的普通事件，严禁让普通高频日志顶掉已排队的终态/高危/控制事件；
// 3. 若整个通道已全部被受保护事件占满，普通新事件直接丢弃；若新事件亦受保护，仅在万不得已时优先淘汰最旧的非高危终态。
// 调用方必须持有该订阅通道的唯一发送权（MemoryBus 持 sub.sendMu，RedisBus 为单读协程独占写入）。
func deliverEventPriority(ch chan Event, ev Event, onDiscard func(dropped Event, protected bool)) {
	select {
	case ch <- ev:
		return
	default:
	}

	capacity := cap(ch)
	if capacity <= 0 {
		if onDiscard != nil {
			onDiscard(ev, IsProtectedEvent(ev.Topic, ev.Payload))
		}
		return
	}

	queued := make([]Event, 0, capacity)
	for {
		select {
		case item := <-ch:
			queued = append(queued, item)
		default:
			goto drained
		}
	}

drained:
	// 若排空期间消费者恰好取走了元素，则有空位可直接无损写回全部事件。
	if len(queued) < capacity {
		for _, item := range queued {
			select {
			case ch <- item:
			default:
			}
		}
		select {
		case ch <- ev:
		default:
			if onDiscard != nil {
				onDiscard(ev, IsProtectedEvent(ev.Topic, ev.Payload))
			}
		}
		return
	}

	// 通道确满：先尝试淘汰最旧的非受保护普通事件，保全全部终态/高危/控制事件。
	dropIdx := -1
	for i, item := range queued {
		if !IsProtectedEvent(item.Topic, item.Payload) {
			dropIdx = i
			break
		}
	}

	var next []Event
	if dropIdx >= 0 {
		dropped := queued[dropIdx]
		if onDiscard != nil {
			onDiscard(dropped, false)
		}
		next = make([]Event, 0, capacity)
		next = append(next, queued[:dropIdx]...)
		next = append(next, queued[dropIdx+1:]...)
		next = append(next, ev)
	} else if !IsProtectedEvent(ev.Topic, ev.Payload) {
		// 队列全部为受保护事件，普通新事件直接舍弃，绝不顶掉任何终态或控制指令。
		if onDiscard != nil {
			onDiscard(ev, false)
		}
		next = queued
	} else {
		// 队列与新事件均受保护：优先淘汰最旧的非高危受保护事件，尽量保全控制指令与高危告警。
		dropIdx = 0
		for i, item := range queued {
			if !isHighPriorityAlertEvent(item.Topic, item.Payload) {
				dropIdx = i
				break
			}
		}
		dropped := queued[dropIdx]
		if onDiscard != nil {
			onDiscard(dropped, true)
		}
		next = make([]Event, 0, capacity)
		next = append(next, queued[:dropIdx]...)
		next = append(next, queued[dropIdx+1:]...)
		next = append(next, ev)
	}

	for _, item := range next {
		select {
		case ch <- item:
		default:
		}
	}
}

func shouldLogThrottled(lastUnix *atomic.Int64, minIntervalSec int64) bool {
	now := time.Now().Unix()
	prev := lastUnix.Load()
	if now-prev < minIntervalSec {
		return false
	}
	return lastUnix.CompareAndSwap(prev, now)
}
