// 本文件提供双事件总线共享的严格 FIFO 优先级投递管道、控制/终态/高危事件识别与可观测接口。
package bus

import (
	"bytes"
	"encoding/json"
	"sync"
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

const (
	eventPriorityNormal    uint8 = 0 // 普通日志/进度事件
	eventPriorityProtected uint8 = 1 // 受保护终态事件
	eventPriorityHighAlert uint8 = 2 // 控制指令与高危告警事件
)

type queuedEvent struct {
	ev   Event
	prio uint8
}

// classifyEventPriority 在加锁入队前一次性完成事件优先级分类，避免慢消费者淘汰时在持锁区间重复反序列化 JSON。
func classifyEventPriority(topic string, payload []byte) uint8 {
	switch topic {
	case TopicClusterControl, "racer.history.cleared", "racer.winner.settled":
		return eventPriorityHighAlert
	}
	switch extractEventType(payload) {
	case "release_unconfirmed", "review_alert", "racer_wait_alert",
		"unlocated_assignment", "keep_alive_session_gone":
		return eventPriorityHighAlert
	case "winner_locked", "task_cancelled", "task_failed",
		"done", "failed", "cancelled", "completed", "error", "stopped":
		return eventPriorityProtected
	default:
		return eventPriorityNormal
	}
}

// IsProtectedEvent 判断给定事件是否属于控制指令、终态事件或高危告警（含 F-03 算力池扣费/失联告警与抢卡控制主题）。
// 受保护事件在慢消费者通道满载时不会被后续普通日志/进度事件顶掉。
func IsProtectedEvent(topic string, payload []byte) bool {
	return classifyEventPriority(topic, payload) >= eventPriorityProtected
}

func isHighPriorityAlertEvent(topic string, payload []byte) bool {
	return classifyEventPriority(topic, payload) >= eventPriorityHighAlert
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

// priorityPipe 将「受互斥锁保护的有界优先队列」与「向消费者单向吐出的通道 out」彻底解耦（修复 F-01）：
//  1. 绝不从消费者读取的 out 逆向抽空或重放，从根源消除并发消费者 FIFO 乱序、丢回塞与假空通道；
//  2. 总缓冲容量严格守恒为 totalCap（out 占半数直出槽，pending + 唯一在途泵占剩余槽位）；
//  3. 慢消费者积压时在锁内精确淘汰最旧普通事件、保全全部受保护/高危事件并保留最新事件；
//  4. 关闭时毫秒级中断泵协程、将可容纳余量按序冲刷入 out 后关闭通道，零协程泄漏、零停机假空。
type priorityPipe struct {
	mu        sync.Mutex
	out       chan Event
	pending   []queuedEvent
	bufCap    int
	inFlight  bool
	closed    bool
	notify    chan struct{}
	stopCh    chan struct{}
	pumpDone  chan struct{}
	closeOnce sync.Once
}

func newPriorityPipe(totalCap int) *priorityPipe {
	if totalCap < 2 {
		totalCap = 2
	}
	outCap := totalCap / 2
	bufCap := totalCap - outCap
	p := &priorityPipe{
		out:      make(chan Event, outCap),
		pending:  make([]queuedEvent, 0, min(bufCap, 64)),
		bufCap:   bufCap,
		notify:   make(chan struct{}, 1),
		stopCh:   make(chan struct{}),
		pumpDone: make(chan struct{}),
	}
	go p.pump()
	return p
}

func (p *priorityPipe) channel() <-chan Event {
	return p.out
}

func (p *priorityPipe) enqueue(ev Event, onDiscard func(dropped Event, protected bool)) {
	prio := classifyEventPriority(ev.Topic, ev.Payload)
	p.enqueueWithPriority(ev, prio, onDiscard)
}

func (p *priorityPipe) enqueueWithPriority(ev Event, prio uint8, onDiscard func(dropped Event, protected bool)) {
	item := queuedEvent{ev: ev, prio: prio}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	// 快路径：仅当 pending 为空且泵协程手中无在途元素时才直写 out，严格保证全链路单调 FIFO。
	if len(p.pending) == 0 && !p.inFlight {
		select {
		case p.out <- ev:
			p.mu.Unlock()
			return
		default:
		}
	}
	maxPending := p.bufCap
	if p.inFlight && maxPending > 0 {
		maxPending--
	}
	if len(p.pending) < maxPending {
		p.pending = append(p.pending, item)
	} else {
		p.evictAndAppendLocked(item, maxPending, onDiscard)
	}
	p.mu.Unlock()

	select {
	case p.notify <- struct{}{}:
	default:
	}
}

func (p *priorityPipe) evictAndAppendLocked(item queuedEvent, maxPending int, onDiscard func(dropped Event, protected bool)) {
	if maxPending <= 0 {
		if onDiscard != nil {
			onDiscard(item.ev, item.prio >= eventPriorityProtected)
		}
		return
	}
	// 优先淘汰队列中最旧的非受保护普通事件，保全全部终态/高危/控制事件（纯字节整数比较，锁内零 JSON 解析）。
	dropIdx := -1
	for i := range p.pending {
		if p.pending[i].prio == eventPriorityNormal {
			dropIdx = i
			break
		}
	}
	if dropIdx >= 0 {
		dropped := p.pending[dropIdx].ev
		if onDiscard != nil {
			onDiscard(dropped, false)
		}
		copy(p.pending[dropIdx:], p.pending[dropIdx+1:])
		p.pending[len(p.pending)-1] = item
		return
	}
	// 队列全部为受保护事件：若新事件普通则直接丢弃，绝不顶掉任何受保护事件。
	if item.prio == eventPriorityNormal {
		if onDiscard != nil {
			onDiscard(item.ev, false)
		}
		return
	}
	// 队列与新事件均受保护：优先淘汰最旧的非高危受保护事件，尽量保全控制指令与高危扣费/失联告警。
	dropIdx = 0
	for i := range p.pending {
		if p.pending[i].prio < eventPriorityHighAlert {
			dropIdx = i
			break
		}
	}
	dropped := p.pending[dropIdx].ev
	if onDiscard != nil {
		onDiscard(dropped, true)
	}
	copy(p.pending[dropIdx:], p.pending[dropIdx+1:])
	p.pending[len(p.pending)-1] = item
}

func (p *priorityPipe) pump() {
	defer close(p.pumpDone)
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return
		}
		if len(p.pending) == 0 {
			p.inFlight = false
			p.mu.Unlock()
			select {
			case <-p.stopCh:
				return
			case <-p.notify:
				continue
			}
		}
		head := p.pending[0]
		copy(p.pending, p.pending[1:])
		p.pending[len(p.pending)-1] = queuedEvent{}
		p.pending = p.pending[:len(p.pending)-1]
		p.inFlight = true
		p.mu.Unlock()

		select {
		case p.out <- head.ev:
			p.mu.Lock()
			if len(p.pending) == 0 {
				p.inFlight = false
			}
			p.mu.Unlock()
		case <-p.stopCh:
			// 停机/退订瞬间将未发出的队头事件放回 pending 队头，由 close() 尽量非阻塞冲刷至 out 后关闭通道。
			p.mu.Lock()
			p.inFlight = false
			restored := make([]queuedEvent, 0, len(p.pending)+1)
			restored = append(restored, head)
			restored = append(restored, p.pending...)
			p.pending = restored
			p.mu.Unlock()
			return
		}
	}
}

func (p *priorityPipe) close() {
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		close(p.stopCh)
		p.mu.Unlock()

		<-p.pumpDone

		// 泵协程已退出，无任何并发写者：将 pending 中可容纳余量按严格 FIFO 冲刷入 out，随后关闭通道。
		p.mu.Lock()
		remaining := p.pending
		p.pending = nil
		p.mu.Unlock()
		for _, item := range remaining {
			select {
			case p.out <- item.ev:
			default:
				// 消费者已放弃读取导致 out 仍满时立即停止，绝不阻塞退订或泄漏协程。
				goto doneFlush
			}
		}
	doneFlush:
		close(p.out)
	})
}

func shouldLogThrottled(lastUnix *atomic.Int64, minIntervalSec int64) bool {
	now := time.Now().Unix()
	prev := lastUnix.Load()
	if now-prev < minIntervalSec {
		return false
	}
	return lastUnix.CompareAndSwap(prev, now)
}
