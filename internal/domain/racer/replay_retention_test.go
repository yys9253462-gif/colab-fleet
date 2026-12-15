package racer

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSSEReplayFullModeWindow(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	for i := 0; i < DefaultReplayBufferSize; i++ {
		for _, mode := range []string{"live", "simulation"} {
			env.svc.publishEvent(t.Context(), RacerLogEntry{Mode: mode, Type: "probe", TaskID: "test", Message: "日志-" + mode})
		}
	}
	for _, mode := range []string{"live", "simulation"} {
		req := httptest.NewRequest(http.MethodGet, "/api/racer/stream?once=1&mode="+mode+"&replay=120", nil)
		req.Header.Set("Authorization", "Bearer "+env.token)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if n := strings.Count(rec.Body.String(), "日志-"+mode); n != 120 || strings.Count(rec.Body.String(), "日志-") != n {
			t.Errorf("%s 应按模式回放 120 条，实际 %d", mode, n)
		}
	}
}

func TestTaskLogTruncationIndependentOfSequence(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	for _, tc := range []struct {
		n    int
		lost bool
	}{{1, false}, {65, false}, {500, false}, {500, true}} {
		logs := make([]RacerLogEntry, tc.n)
		for i := range logs {
			logs[i] = RacerLogEntry{TaskID: "history", Type: "probe", Seq: (1 << 48) + int64(3*i)}
		}
		if !tc.lost {
			logs[0].Type = "task_started"
		}
		logs[len(logs)-1].Type = "release_unconfirmed"
		raw, _ := json.Marshal(logs)
		if _, err := env.store.SQL.Exec(`INSERT OR REPLACE INTO racer_tasks(id,name,status,mode,created_at,logs_json) VALUES('history','history','failed',?,'2026-01-01',?)`, env.svc.effectiveMode(ctx), string(raw)); err != nil {
			t.Fatal(err)
		}
		got, err := env.svc.readTaskLogs(ctx, "history")
		if err != nil {
			t.Fatal(err)
		}
		rows, err := env.svc.ListTasks(ctx, 5)
		if err != nil || len(rows) != 1 {
			t.Fatal("列表", err)
		}
		for _, v := range []struct {
			name string
			data any
			want bool
		}{{"详情", got, tc.lost}, {"列表", rows[0], tc.n > 60}} {
			raw, _ = json.Marshal(v.data)
			var obj struct {
				Truncated *bool `json:"truncated"`
			}
			if err := json.Unmarshal(raw, &obj); err != nil || obj.Truncated == nil || *obj.Truncated != v.want {
				t.Errorf("%s %d 条，截断标志缺失或不正确，预期 %t", v.name, tc.n, v.want)
			}
		}
	}
}
