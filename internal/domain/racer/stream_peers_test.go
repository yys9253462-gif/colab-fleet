package racer

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// 回放已完成时再投递总线事件，关闭内存总线使处理器同步返回，不需要网络或超时等待。
type replayRecorder struct {
	*httptest.ResponseRecorder
	flushes int
	publish func()
}

func (w *replayRecorder) Flush() {
	w.ResponseRecorder.Flush()
	w.flushes++
	if w.flushes == 2 {
		w.publish()
	}
}

func TestReview28SharedEventOrder(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	MountSSE(env.router, env.svc, env.authSvc)
	ctx := t.Context()
	send := func(s *Service, msg string) RacerLogEntry {
		return s.publishEvent(ctx, RacerLogEntry{TaskID: msg, Message: msg, Mode: "simulation", Type: "probe"})
	}
	first := send(env.svc, "A1")
	peer := NewService(nil, nil, env.memBus, env.svc.mode, nil, nil)
	// 主动制造序号重叠，不能依赖两个实例的初值恰好不同。
	peer.eventSeq = first.Seq - 1
	w := &replayRecorder{ResponseRecorder: httptest.NewRecorder(), publish: func() {
		duplicate := func(e RacerLogEntry) {
			raw, err := json.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}
			if err := env.memBus.Publish(ctx, TopicRacerEvents, raw); err != nil {
				t.Fatal(err)
			}
		}
		duplicate(first)
		second := send(peer, "B1")
		duplicate(second)
		send(env.svc, "A2")
		// 滚动升级时旧实例可能没有来源标识。迟到事件不能被较大序号吞掉。
		late := RacerLogEntry{TaskID: "old", Mode: "simulation", Type: "probe", Message: "old-1", Seq: 1}
		newer := late
		newer.Message, newer.Seq = "old-2", 2
		duplicate(newer)
		duplicate(late)
		duplicate(late)
		if err := env.memBus.Close(); err != nil {
			t.Fatal(err)
		}
	}}
	req := httptest.NewRequest(http.MethodGet, "/api/racer/stream?mode=simulation&replay=10", nil)
	req.Header.Set("Authorization", "Bearer "+env.token)
	env.router.ServeHTTP(w, req)
	var seen []string
	for _, line := range strings.Split(w.Body.String(), "\n") {
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			var ev RacerLogEntry
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				t.Fatal(err)
			}
			if ev.Type == "probe" {
				seen = append(seen, ev.Message)
			}
		}
	}
	if got := strings.Join(seen, ","); got != "A1,B1,A2,old-2,old-1" {
		t.Errorf("回放及实时事件顺序异常，实际 %s", got)
	}
}

func TestStreamResumeAcrossServiceRestart(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	stream := func(s *Service, last string) string {
		r := chi.NewRouter()
		MountSSE(r, s, env.authSvc)
		req := httptest.NewRequest(http.MethodGet, "/api/racer/stream?mode=simulation&once=1", nil)
		req.Header.Set("Authorization", "Bearer "+env.token)
		if last != "" {
			req.Header.Set("Last-Event-ID", last)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("SSE HTTP %d", w.Code)
		}
		return w.Body.String()
	}
	send := func(s *Service, msg string) {
		s.publishEvent(ctx, RacerLogEntry{Mode: "simulation", Type: "probe", Message: msg})
	}
	cursor := func(body string) string {
		var last string
		for _, line := range strings.Split(body, "\n") {
			if value, ok := strings.CutPrefix(line, "id: "); ok {
				last = value
			}
		}
		if last == "" {
			t.Fatalf("缺少 SSE 游标 %s", body)
		}
		return last
	}
	for i := range 3 {
		send(env.svc, fmt.Sprintf("old-%d", i))
	}
	old := cursor(stream(env.svc, ""))
	restarted := NewService(env.store, nil, env.memBus, env.svc.mode, nil, nil)
	send(restarted, "new-1")
	next := stream(restarted, old)
	if !strings.Contains(next, "new-1") {
		t.Fatalf("旧实例游标不能屏蔽新实例消息 %s", next)
	}
	send(restarted, "new-2")
	resumed := stream(restarted, cursor(next))
	if strings.Contains(resumed, "new-1") || !strings.Contains(resumed, "new-2") {
		t.Fatalf("本实例续传出现重复或遗漏 %s", resumed)
	}
}
