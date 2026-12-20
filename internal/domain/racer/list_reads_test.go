package racer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func seedListReadTasks(t *testing.T, env *racerTestEnv) {
	t.Helper()
	logs := make([]RacerLogEntry, 75)
	for i := range logs {
		logs[i].Seq = int64(i + 1)
	}
	full, err := json.Marshal(logs)
	if err != nil {
		t.Fatal(err)
	}
	tail, err := json.Marshal(logs[len(logs)-12:])
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.store.SQL.Exec(`INSERT INTO racer_tasks
			(id, name, status, mode, created_at, logs_json, logs_tail_json) VALUES
		('sim-new','新演练任务','succeeded','simulation','2026-12-10T10:00:00Z',?1,?2),
		('sim-old','旧演练任务','failed','simulation','2026-12-10T09:00:00Z',?1,?2),
		('sim-busy','进行中','pending','simulation','2026-12-10T08:00:00Z',?1,?2),
		('live-old','旧真实任务','failed','live','2026-12-10T11:00:00Z',?1,?2)`, string(full), string(tail))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.Exec(`INSERT OR REPLACE INTO system_settings(key,value_json,updated_at)
		VALUES('runtime_mode','"simulation"','2026-12-10T12:00:00Z')`); err != nil {
		t.Fatal(err)
	}
}

func TestRacerListAndSummaryReadWhileWriterIsBusy(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	seedListReadTasks(t, env)
	tx, err := env.store.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// 唯一写连接有另一个事务。面板应立即显示最后一次提交的演练任务。
	if _, err := tx.Exec(`UPDATE racer_tasks SET status='failed' WHERE id='sim-busy'`); err != nil {
		t.Fatal(err)
	}
	t.Run("列表与日志", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		start := time.Now()
		items, err := env.svc.ListTasks(ctx, 2)
		t.Logf("写事务进行中，列表读取用时 %s", time.Since(start))
		if err != nil {
			t.Fatal(err)
		}
		if len(items) != 2 || items[0].ID != "sim-busy" || items[1].ID != "sim-new" {
			t.Fatalf("任务范围或顺序错误：%+v", items)
		}
		for i, count := range []int{60, 60} {
			got := items[i].Logs
			if len(got) != count || got[0].Seq != int64(76-count) || got[count-1].Seq != 75 {
				t.Errorf("%s 的日志尾部错误，预期最后 %d 条，实际 %+v", items[i].ID, count, got)
			}
		}
	})
	t.Run("汇总", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		start := time.Now()
		counts, err := env.svc.CountTasksSummary(ctx)
		t.Logf("写事务进行中，汇总读取用时 %s", time.Since(start))
		if err != nil {
			t.Fatal(err)
		}
		if counts != (RacerTaskCounts{Total: 3, WonCount: 1, RunningCount: 1}) {
			t.Errorf("汇总应统计当前模式所有已提交的任务，实际 %+v", counts)
		}
	})
	t.Run("面板轮询", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		req := httptest.NewRequest(http.MethodGet, "/api/racer/tasks?limit=2", nil).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+env.token)
		rec := httptest.NewRecorder()
		start := time.Now()
		env.router.ServeHTTP(rec, req)
		t.Logf("写事务进行中，面板请求用时 %s，HTTP %d", time.Since(start), rec.Code)
		if rec.Code != http.StatusOK {
			t.Errorf("面板读取失败：%s", rec.Body)
		}
	})
}

func TestRacerPresetsReadCommittedPlanWhileWriterIsBusy(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	plan, err := env.svc.CreatePreset(t.Context(), CreatePresetRequest{Name: "原策略", GPUTiers: []string{"T4"}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := env.store.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE racer_presets SET name='未提交的名称' WHERE id=?", plan.ID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/racer/presets", nil)
	req.Header.Set("Authorization", "Bearer "+env.token)
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, req)
	var result struct{ Items []PresetOut }
	if w.Code != http.StatusOK {
		t.Fatalf("写事务期间读取预设失败，HTTP %d", w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Items) != 1 || result.Items[0].ID != plan.ID || result.Items[0].Name != "原策略" {
		t.Fatal("未读到最后一次提交的预设")
	}
}

func TestRacerListReturnsHistoryReadError(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	seedListReadTasks(t, env)
	// 让 SQLite 仍能读取历史尾部，但在请求完整日志时返回真实的执行错误。
	if _, err := env.store.SQL.Exec(`ALTER TABLE racer_tasks RENAME TO source_tasks;
		ALTER TABLE source_tasks RENAME COLUMN logs_json TO source_logs;
		CREATE VIEW racer_tasks AS SELECT source_tasks.*,
			CASE WHEN id='sim-new' THEN abs(-9223372036854775808) ELSE source_logs END AS logs_json FROM source_tasks`); err != nil {
		t.Fatal(err)
	}
	items, err := env.svc.ListTasks(context.Background(), 2)
	if err == nil || !strings.Contains(err.Error(), "integer overflow") || items != nil {
		t.Fatalf("完整日志读取失败应返回数据库错误，实际返回 %d 个任务，错误 %v", len(items), err)
	}
}

func TestRacerSummaryReturnsTaskReadError(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	if _, err := env.store.SQL.Exec(`ALTER TABLE racer_tasks RENAME TO source_tasks`); err != nil {
		t.Fatal(err)
	}
	_, err := env.svc.CountTasksSummary(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no such table") {
		t.Errorf("任务表不可读时应返回数据库错误，实际 %v", err)
	}
}
