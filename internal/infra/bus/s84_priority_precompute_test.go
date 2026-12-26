// 本文件验证 OPT-02：priorityPipe 预计算事件优先级，锁内淘汰仅做字节整数比较，
// 严格保持三层优先级淘汰（普通日志 < 受保护终态 < 控制/高危告警）与 FIFO 语义。
package bus

import (
	"fmt"
	"testing"
)

func TestS84Opt02PriorityPipePrecomputesPriorityBeforeLock(t *testing.T) {
	// 1. 验证三层优先级分类准确且与 IsProtectedEvent / isHighPriorityAlertEvent 完全一致。
	cases := []struct {
		topic   string
		payload string
		want    uint8
	}{
		{"racer:1", `{"type":"progress","seq":1}`, eventPriorityNormal},
		{"racer:1", `{"type":"done","task_id":"t1"}`, eventPriorityProtected},
		{"racer:1", `{"type":"winner_locked","node_id":"n1"}`, eventPriorityProtected},
		{"pool.events", `{"type":"unlocated_assignment","account_id":"a1"}`, eventPriorityHighAlert},
		{TopicClusterControl, `{"action":"reload"}`, eventPriorityHighAlert},
		{"racer.winner.settled", `{"task_id":"t1"}`, eventPriorityHighAlert},
	}
	for _, tc := range cases {
		got := classifyEventPriority(tc.topic, []byte(tc.payload))
		if got != tc.want {
			t.Fatalf("classifyEventPriority(%q, %s)=%d，期望 %d", tc.topic, tc.payload, got, tc.want)
		}
		if IsProtectedEvent(tc.topic, []byte(tc.payload)) != (tc.want >= eventPriorityProtected) {
			t.Fatalf("IsProtectedEvent 与 classifyEventPriority 不一致: %+v", tc)
		}
		if isHighPriorityAlertEvent(tc.topic, []byte(tc.payload)) != (tc.want >= eventPriorityHighAlert) {
			t.Fatalf("isHighPriorityAlertEvent 与 classifyEventPriority 不一致: %+v", tc)
		}
	}

	// 2. 直接验证锁内淘汰完全依赖入队前预计算的 prio 字段（不重新解析 JSON）：
	//    即使队列内已存元素的 payload 后续被原地破坏为非 JSON，淘汰仍严格依据预计算 prio 保留高危与终态事件。
	p := &priorityPipe{
		pending: make([]queuedEvent, 0, 4),
		bufCap:  4,
	}
	p1Payload := []byte(`{"type":"done","seq":1}`)
	p2Payload := []byte(`{"type":"unlocated_assignment","seq":2}`)
	n1Payload := []byte(`{"type":"progress","seq":3}`)
	p3Payload := []byte(`{"type":"completed","seq":4}`)

	p.pending = append(p.pending,
		queuedEvent{ev: Event{Topic: "t", Payload: p1Payload}, prio: classifyEventPriority("t", p1Payload)},
		queuedEvent{ev: Event{Topic: "t", Payload: p2Payload}, prio: classifyEventPriority("t", p2Payload)},
		queuedEvent{ev: Event{Topic: "t", Payload: n1Payload}, prio: classifyEventPriority("t", n1Payload)},
		queuedEvent{ev: Event{Topic: "t", Payload: p3Payload}, prio: classifyEventPriority("t", p3Payload)},
	)
	// 将已入队元素 payload 原地改写为非法 JSON：若淘汰仍重复反序列化 JSON，将把受保护/高危事件误判为普通事件。
	copy(p1Payload, []byte("corrupted-not-json-0000"))
	copy(p2Payload, []byte("corrupted-not-json-00000000000000000"))

	// (a) 新普通事件到来：应优先淘汰唯一的普通事件 n1，保全 p1/p2/p3。
	var dropped []Event
	var droppedProt []bool
	onDrop := func(ev Event, prot bool) {
		dropped = append(dropped, ev)
		droppedProt = append(droppedProt, prot)
	}
	n2 := Event{Topic: "t", Payload: []byte(`{"type":"progress","seq":5}`)}
	p.evictAndAppendLocked(queuedEvent{ev: n2, prio: classifyEventPriority(n2.Topic, n2.Payload)}, 4, onDrop)
	if len(dropped) != 1 || string(dropped[0].Payload) != string(n1Payload) || droppedProt[0] {
		t.Fatalf("应淘汰最旧普通事件 n1，实际 dropped=%+v prot=%v", dropped, droppedProt)
	}

	// (b) 此时队列含 [p1(prio=1), p2(prio=2), p3(prio=1), n2(prio=0)]；再来一个高危告警应淘汰 n2。
	a3 := Event{Topic: "t", Payload: []byte(`{"type":"review_alert","seq":6}`)}
	p.evictAndAppendLocked(queuedEvent{ev: a3, prio: classifyEventPriority(a3.Topic, a3.Payload)}, 4, onDrop)
	if len(dropped) != 2 || string(dropped[1].Payload) != string(n2.Payload) || droppedProt[1] {
		t.Fatalf("应淘汰普通事件 n2，实际 dropped=%+v prot=%v", dropped, droppedProt)
	}

	// (c) 此时队列全受保护 [p1(1), p2(2), p3(1), a3(2)]；新普通事件必须直接被丢弃，不动队列。
	n3 := Event{Topic: "t", Payload: []byte(`{"type":"progress","seq":7}`)}
	p.evictAndAppendLocked(queuedEvent{ev: n3, prio: classifyEventPriority(n3.Topic, n3.Payload)}, 4, onDrop)
	if len(dropped) != 3 || string(dropped[2].Payload) != string(n3.Payload) || droppedProt[2] {
		t.Fatalf("满受保护队列应直接丢弃普通新事件 n3，实际 dropped=%+v prot=%v", dropped, droppedProt)
	}

	// (d) 新高危告警到来：必须优先淘汰最旧的非高危终态 p1(prio=1)，绝不误删高危 p2(prio=2)。
	a4 := Event{Topic: "t", Payload: []byte(`{"type":"keep_alive_session_gone","seq":8}`)}
	p.evictAndAppendLocked(queuedEvent{ev: a4, prio: classifyEventPriority(a4.Topic, a4.Payload)}, 4, onDrop)
	if len(dropped) != 4 || !droppedProt[3] || p.pending[0].prio != eventPriorityHighAlert {
		t.Fatalf("全受保护队列淘汰应优先移除 p1(prio=1) 并保留队首高危 p2(prio=2)，实际 pending=%+v", p.pending)
	}
	if len(p.pending) != 4 || p.pending[3].prio != eventPriorityHighAlert {
		t.Fatalf("队尾应追加最新高危事件 a4，实际 pending=%+v", p.pending)
	}
	_ = fmt.Sprintf("verified %d pending items", len(p.pending))
}
