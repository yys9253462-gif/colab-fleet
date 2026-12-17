package racer

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func parseGapPayload(body string) (bool, int64) {
	lines := strings.Split(body, "\n")
	for i := 0; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "event: gap" && i+1 < len(lines) {
			raw, ok := strings.CutPrefix(strings.TrimSpace(lines[i+1]), "data: ")
			if !ok {
				continue
			}
			var payload struct {
				ResyncRequired bool  `json:"resync_required"`
				OldestSeq      int64 `json:"oldest_seq"`
			}
			if json.Unmarshal([]byte(raw), &payload) == nil && payload.ResyncRequired {
				return true, payload.OldestSeq
			}
		}
	}
	return false, 0
}

// TestS54S53P206SSEClearThenOverflowEmitsGap 验证 S53-P2-06：
// 断线期间先清空历史，再产生新事件发生环形覆盖或超出客户端 replay 窗口时，同纪元重连必须补发 gap 断档通知；
// 若清空后未发生新覆盖且全部新事件均可完整回放，则不误发 gap。
func TestS54S53P206SSEClearThenOverflowEmitsGap(t *testing.T) {
	t.Run("清空历史后再发生环形覆盖必须下发gap", func(t *testing.T) {
		env := newRacerTestEnv(t, nil, nil)
		ctx := t.Context()

		first := env.svc.publishEvent(ctx, RacerLogEntry{Mode: "live", Type: "probe", TaskID: "t1", Message: "断线前日志"})
		if _, err := env.svc.ClearHistory(ctx, ClearRacerHistoryRequest{ClearEvents: true, ClearFinishedTasks: false}, "admin"); err != nil {
			t.Fatal(err)
		}

		// 清空后再写入超过 DefaultReplayBufferSize（120）条，触发清空后的新环形覆盖。
		var postEvents []RacerLogEntry
		for i := 0; i < DefaultReplayBufferSize+20; i++ {
			ev := env.svc.publishEvent(ctx, RacerLogEntry{
				Mode: "live", Type: "probe", TaskID: "t1", Message: fmt.Sprintf("清空后新日志-%d", i),
			})
			postEvents = append(postEvents, ev)
		}
		oldestInBuf := postEvents[20].Seq
		oldestLast5 := postEvents[len(postEvents)-5].Seq

		for _, tc := range []struct {
			name       string
			replay     int
			wantOldest int64
			wantCount  int
		}{
			{"全窗replay=120", DefaultReplayBufferSize, oldestInBuf, DefaultReplayBufferSize},
			{"截断replay=5", 5, oldestLast5, 5},
			{"零回放replay=0", 0, oldestInBuf, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				url := fmt.Sprintf("/api/racer/stream?once=1&mode=live&replay=%d", tc.replay)
				req := httptest.NewRequest(http.MethodGet, url, nil)
				req.Header.Set("Authorization", "Bearer "+env.token)
				req.Header.Set("Last-Event-ID", fmt.Sprintf("%d", first.Seq))
				rec := httptest.NewRecorder()
				env.router.ServeHTTP(rec, req)

				hasGap, oldest := parseGapPayload(rec.Body.String())
				if !hasGap {
					t.Fatalf("清空后再发生环形覆盖（%s）漏发 gap 断档通知：%s", tc.name, rec.Body.String())
				}
				if oldest != tc.wantOldest {
					t.Fatalf("%s gap.oldest_seq=%d，期望 %d", tc.name, oldest, tc.wantOldest)
				}
				if got := strings.Count(rec.Body.String(), "event: racer"); got != tc.wantCount {
					t.Fatalf("%s 期望回放 %d 条，实际 %d 条", tc.name, tc.wantCount, got)
				}
			})
		}
	})

	t.Run("清空后未环形覆盖但新事件超出replay上限也必须下发gap", func(t *testing.T) {
		env := newRacerTestEnv(t, nil, nil)
		ctx := t.Context()

		first := env.svc.publishEvent(ctx, RacerLogEntry{Mode: "live", Type: "probe", TaskID: "t2", Message: "断线前"})
		if _, err := env.svc.ClearHistory(ctx, ClearRacerHistoryRequest{ClearEvents: true, ClearFinishedTasks: false}, "admin"); err != nil {
			t.Fatal(err)
		}
		var postEvents []RacerLogEntry
		for i := 0; i < 15; i++ {
			ev := env.svc.publishEvent(ctx, RacerLogEntry{Mode: "live", Type: "probe", TaskID: "t2", Message: fmt.Sprintf("新增-%d", i)})
			postEvents = append(postEvents, ev)
		}

		req := httptest.NewRequest(http.MethodGet, "/api/racer/stream?once=1&mode=live&replay=5", nil)
		req.Header.Set("Authorization", "Bearer "+env.token)
		req.Header.Set("Last-Event-ID", fmt.Sprintf("%d", first.Seq))
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)

		hasGap, oldest := parseGapPayload(rec.Body.String())
		wantOldest := postEvents[len(postEvents)-5].Seq
		if !hasGap || oldest != wantOldest {
			t.Fatalf("清空后新增 15 条但 replay=5 截断时应下发 gap（oldest=%d），实际 hasGap=%v oldest=%d body=%s", wantOldest, hasGap, oldest, rec.Body.String())
		}
		if got := strings.Count(rec.Body.String(), "event: racer"); got != 5 {
			t.Fatalf("期望回放 5 条，实际 %d 条", got)
		}
	})

	t.Run("清空前溢出且清空后少量新事件未超replay不误发gap", func(t *testing.T) {
		env := newRacerTestEnv(t, nil, nil)
		ctx := t.Context()

		// 清空前先制造一次环形覆盖，使 evictedSeq > 0 但 <= clearedSeq。
		var oldCursor int64
		for i := 0; i < DefaultReplayBufferSize+10; i++ {
			ev := env.svc.publishEvent(ctx, RacerLogEntry{Mode: "live", Type: "probe", TaskID: "t3", Message: fmt.Sprintf("旧日志-%d", i)})
			if i == DefaultReplayBufferSize+5 {
				oldCursor = ev.Seq
			}
		}
		if _, err := env.svc.ClearHistory(ctx, ClearRacerHistoryRequest{ClearEvents: true, ClearFinishedTasks: false}, "admin"); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			env.svc.publishEvent(ctx, RacerLogEntry{Mode: "live", Type: "probe", TaskID: "t3", Message: fmt.Sprintf("清空后少量-%d", i)})
		}

		req := httptest.NewRequest(http.MethodGet, "/api/racer/stream?once=1&mode=live&replay=10", nil)
		req.Header.Set("Authorization", "Bearer "+env.token)
		req.Header.Set("Last-Event-ID", fmt.Sprintf("%d", oldCursor))
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)

		if hasGap, _ := parseGapPayload(rec.Body.String()); hasGap {
			t.Fatalf("清空后未发生新覆盖且完整回放全部 3 条新事件，不得误发 gap：%s", rec.Body.String())
		}
		if got := strings.Count(rec.Body.String(), "清空后少量-"); got != 3 {
			t.Fatalf("期望完整回放 3 条新事件，实际 %d 条", got)
		}
	})
}
