package racer

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestRacerUnavailableModeCannotDispatchOrReadFallbackHistory(t *testing.T) {
	var calls atomic.Int32
	env := newRacerTestEnv(t, &scriptedAllocator{fn: func(context.Context, AllocateRequest) (*AllocateResult, error) {
		calls.Add(1)
		return nil, errors.New("演练执行器未分配任何卡")
	}}, nil)
	setZeroCUT4Fixture(t, env)
	ctx := t.Context()
	if _, err := env.store.SQL.ExecContext(ctx, `INSERT INTO system_settings(key,value_json,updated_at)
		VALUES('runtime_mode','"simulation"','') ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"live", "simulation"} {
		if _, err := env.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(id,name,status,mode,created_at)
			VALUES(?,?,'failed',?,CURRENT_TIMESTAMP)`, "fixture-"+mode, "只读测试记录", mode); err != nil {
			t.Fatal(err)
		}
	}
	list := env.doJSON(t, http.MethodGet, "/api/racer/tasks", nil, true)
	var before struct{ Items []RacerTaskOut }
	if list.Code != http.StatusOK || json.Unmarshal(list.Body.Bytes(), &before) != nil || len(before.Items) != 1 || before.Items[0].ID != "fixture-simulation" {
		t.Fatalf("无法建立真实、演练各一条的测试基线，HTTP %d", list.Code)
	}
	for _, tc := range []struct {
		id   string
		want int
	}{
		{"fixture-simulation", http.StatusOK}, {"fixture-live", http.StatusNotFound},
	} {
		r := env.doJSON(t, http.MethodGet, "/api/racer/tasks/"+tc.id+"/logs", nil, true)
		if r.Code != tc.want {
			t.Fatalf("正常模式读取任务 %s 日志 HTTP %d，期望 %d", tc.id, r.Code, tc.want)
		}
		if r.Code == http.StatusOK {
			var result RacerTaskLogs
			if json.Unmarshal(r.Body.Bytes(), &result) != nil || result.Logs == nil {
				t.Fatal("正常的任务日志未返回可读取的列表")
			}
		}
	}
	if _, err := env.store.SQL.ExecContext(ctx, "ALTER TABLE system_settings RENAME TO fixture_unavailable_settings"); err != nil {
		t.Fatal(err)
	}
	list = env.doJSON(t, http.MethodGet, "/api/racer/tasks", nil, true)
	if list.Code != http.StatusInternalServerError {
		t.Errorf("运行模式不可读时历史返回 %d，应当报错", list.Code)
	}
	if _, err := env.svc.CountTasksSummary(ctx); err == nil {
		t.Error("运行模式不可读时汇总查到了其他模式")
	}
	for _, id := range []string{"fixture-live", "fixture-simulation"} {
		r := env.doJSON(t, http.MethodGet, "/api/racer/tasks/"+id+"/logs", nil, true)
		if r.Code != http.StatusInternalServerError {
			t.Errorf("模式不可读时 %s 的日志返回 HTTP %d，期望 500", id, r.Code)
		}
	}
	req := map[string]any{"zero_cu_t4": true, "account_ids": []string{"acc-r1"}, "max_attempts": 1, "execute_sync": true}
	start := env.doJSON(t, http.MethodPost, "/api/racer/start", req, true)
	if start.Code != http.StatusInternalServerError {
		t.Errorf("运行模式不可读时启动返回 %d，应在登记前报错", start.Code)
	}
	var count int
	if err := env.store.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM racer_tasks").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 || calls.Load() != 0 {
		t.Errorf("模式未知时新增任务 %d 条、触及隔离分配器 %d 次，期望均为 0", count-2, calls.Load())
	}
}

func TestRacerRetryRemainsInOriginalTaskMode(t *testing.T) {
	for _, tc := range []struct {
		name string
		zero int
	}{{"普通", 0}, {"零计算单元", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			e := newRacerTestEnv(t, &scriptedAllocator{fn: func(context.Context, AllocateRequest) (*AllocateResult, error) {
				calls.Add(1)
				return nil, errors.New("本地演练无卡")
			}}, nil)
			if tc.zero != 0 {
				setZeroCUT4Fixture(t, e)
			} else {
				registerTestCLIAccount(t, e, "acc-r1")
			}
			ctx := t.Context()
			if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks
				(id,name,status,mode,created_at,account_ids_json,gpu_priority_json,zero_cu_t4,max_attempts,region_probe_concurrency,min_vram_gb)
				VALUES ('fixture-sim','合成原任务','failed','simulation',CURRENT_TIMESTAMP,'["acc-r1"]','["T4-16GB"]',?,1,1,0)`, tc.zero); err != nil {
				t.Fatal(err)
			}
			res := e.doJSON(t, http.MethodPost, "/api/racer/tasks/fixture-sim/retry", nil, true)
			if res.Code != http.StatusConflict {
				t.Errorf("当前为真实模式，重试演练任务返回 HTTP %d，期望 409", res.Code)
			}
			e.svc.Shutdown()
			var n int
			if err := e.store.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM racer_tasks").Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 1 || calls.Load() != 0 {
				t.Errorf("跨模式重试新增任务 %d 条，触及内存执行器 %d 次", n-1, calls.Load())
			}
		})
	}
}

func TestRacerLegacyStartAcceptsConfirmedMode(t *testing.T) {
	var calls atomic.Int32
	e := newRacerTestEnv(t, &scriptedAllocator{fn: func(context.Context, AllocateRequest) (*AllocateResult, error) {
		calls.Add(1)
		return nil, errors.New("本地演练无卡")
	}}, nil)
	// 正常的旧客户端只提交原有字段，仍应在当前模式登记任务。
	req := map[string]any{"account_ids": []string{"acc-r1"}, "max_attempts": 1, "execute_sync": true}
	if _, err := e.store.SQL.ExecContext(t.Context(), `INSERT INTO system_settings(key,value_json,updated_at)
		VALUES('runtime_mode','"simulation"','') ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`); err != nil {
		t.Fatal(err)
	}
	res := e.doJSON(t, http.MethodPost, "/api/racer/start", req, true)
	var task RacerTaskOut
	if res.Code != http.StatusCreated || json.Unmarshal(res.Body.Bytes(), &task) != nil || task.Mode != "simulation" || calls.Load() != 1 {
		t.Fatalf("旧客户端同模式单次提交失败，HTTP %d，模式 %q，内存调用 %d", res.Code, task.Mode, calls.Load())
	}
}

func TestRacerWinnerWithoutModeKeepsRegisteredTaskMode(t *testing.T) {
	var e *racerTestEnv
	var allocated atomic.Int32
	e = newRacerTestEnv(t, &scriptedAllocator{fn: func(ctx context.Context, request AllocateRequest) (*AllocateResult, error) {
		allocated.Add(1)
		// 模拟一个已经登记、等待分配器回执的演练任务，期间管理员切换了面板模式。
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE system_settings SET value_json='"live"' WHERE key='runtime_mode'`); err != nil {
			return nil, err
		}
		return &AllocateResult{AccountID: request.AccountID, ColabEndpoint: "fixture-winner", GPUType: "T4-16GB", VerifiedVRAMGB: 16, VRAMTotalGB: 16}, nil
	}}, nil)
	ctx := t.Context()
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO system_settings(key,value_json,updated_at)
		VALUES('runtime_mode','"simulation"','') ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`); err != nil {
		t.Fatal(err)
	}
	req := StartRacerRequest{ExpectedMode: "simulation", AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"}, MaxAttempts: 1, ExecuteSync: true}
	task, err := e.svc.StartTask(ctx, req, "演练")
	if err != nil || task.Status != "succeeded" || task.Mode != "simulation" || allocated.Load() != 1 {
		t.Fatalf("合成分配未完成：任务状态 %q，模式 %q，调用 %d，错误 %v", task.Status, task.Mode, allocated.Load(), err)
	}
	var nodeMode string
	if err := e.store.Reader().QueryRowContext(ctx, "SELECT mode FROM pool_nodes WHERE id=?", task.WinnerNodeID).Scan(&nodeMode); err != nil {
		t.Fatal(err)
	}
	if nodeMode != task.Mode {
		t.Errorf("分配器未回传模式时，%s 任务的胜出节点被登记在 %s", task.Mode, nodeMode)
	}
}

func TestRacerQueuedStartRechecksModeBeforeRegistration(t *testing.T) {
	var calls atomic.Int32
	e := newRacerTestEnv(t, &scriptedAllocator{fn: func(context.Context, AllocateRequest) (*AllocateResult, error) {
		calls.Add(1)
		return nil, errors.New("本地演练无卡")
	}}, nil)
	setZeroCUT4Fixture(t, e)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO system_settings(key,value_json,updated_at)
		VALUES('runtime_mode','"live"','') ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`); err != nil {
		t.Fatal(err)
	}
	gate, err := e.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Rollback()
	if _, err := gate.ExecContext(ctx, `UPDATE system_settings SET value_json='"simulation"' WHERE key='runtime_mode'`); err != nil {
		t.Fatal(err)
	}
	var pid int
	if e.store.Dialect == db.DialectPostgres {
		if _, err := gate.ExecContext(ctx, "LOCK TABLE racer_tasks IN SHARE MODE"); err != nil {
			t.Fatal(err)
		}
		if err := gate.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
			t.Fatal(err)
		}
	}
	before := e.store.SQL.Stats().WaitCount
	done := make(chan error, 1)
	go func() {
		_, err := e.svc.StartTask(ctx, StartRacerRequest{ExpectedMode: "live", ZeroCUT4: true, AccountIDs: []string{"acc-r1"}, MaxAttempts: 1, ExecuteSync: true}, "演练")
		done <- err
	}()
	// 测试独占真实 SQLite 写连接；PG 观测实际阻塞进程。只有确认旧请求
	// 正在等待登记后才提交模式变化，避免依赖协程调度或猜测网络耗时。
	for {
		waiting := e.store.SQL.Stats().WaitCount > before
		if pid != 0 {
			if err := e.store.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
		}
		if waiting {
			break
		}
		select {
		case <-done:
			t.Fatal("等待登记的启动请求提前结束")
		case <-ctx.Done():
			t.Fatal("启动请求没有到达数据库登记边界")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if err := gate.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrTaskConflict) {
			t.Errorf("等待登记期间运行模式切换后未拒绝旧请求，错误 %v", err)
		}
	case <-ctx.Done():
		t.Fatal("模式提交后启动请求仍未返回")
	}
	var n int
	if err := e.store.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM racer_tasks").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 || calls.Load() != 0 {
		t.Errorf("模式已切换，但仍登记 %d 个任务、触及隔离分配器 %d 次", n, calls.Load())
	}
}
