package racer

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
)

func TestZeroCUT4StartAndRetry(t *testing.T) {
	var attempts atomic.Int32
	env := newRacerTestEnv(t, &scriptedAllocator{fn: func(_ context.Context, request AllocateRequest) (*AllocateResult, error) {
		attempts.Add(1)
		if !request.ZeroCUT4 || request.AccountID != "acc-r1" || strings.Join(request.GPUPriority, ",") != "T4-16GB" || !request.IsDirect || request.DialContext != nil {
			t.Errorf("零余额申请被派发至其他目标: %+v", request)
		}
		return nil, errors.New("配额不足：今日的 T4 额度已用尽")
	}}, nil)
	setZeroCUT4Fixture(t, env)

	var req StartRacerRequest
	if err := json.Unmarshal([]byte(`{"zero_cu_t4":true,"account_ids":["acc-r1"],"max_attempts":1,"execute_sync":true}`), &req); err != nil {
		t.Fatal(err)
	}
	task, err := env.svc.StartTask(t.Context(), req, "test")
	if err != nil {
		t.Fatal(err)
	}
	if !task.ZeroCUT4 || task.MaxAttempts != 1 || !task.autoKeepAlive || attempts.Load() != 1 || task.Status != "failed" || !strings.Contains(task.Logs[len(task.Logs)-1].Message, "今日的 T4 额度已用尽") {
		t.Fatalf("预期单次 T4 派发并保留配额提示，收到 %d 次，任务 %+v", attempts.Load(), task)
	}
	listed, err := env.svc.ListTasks(t.Context(), 5)
	if err != nil || len(listed) != 1 || !listed[0].ZeroCUT4 {
		t.Fatalf("任务列表未保留档位: %+v, %v", listed, err)
	}
	if _, err := env.store.SQL.Exec("UPDATE accounts SET cu_balance=10 WHERE id='acc-r1'"); err != nil {
		t.Fatal(err)
	}
	if _, err = env.svc.RetryTask(t.Context(), task.ID, "test"); !errors.Is(err, ErrInvalidRacerInput) {
		t.Fatalf("重试不能变成正余额申请，收到 %v", err)
	}
	if attempts.Load() != 1 {
		t.Fatalf("余额不再为零仍然派发：%d", attempts.Load())
	}
}

func setZeroCUT4Fixture(t *testing.T, env *racerTestEnv) {
	t.Helper()
	registerTestCLIAccount(t, env, "acc-r1")
	for _, sql := range []string{
		"UPDATE accounts SET cu_balance=0 WHERE id='acc-r1'",
		"UPDATE cli_account_environments SET balance_synced=1 WHERE account_id='acc-r1'",
	} {
		if _, err := env.store.SQL.Exec(sql); err != nil {
			t.Fatal(err)
		}
	}
}

func TestZeroCUT4RejectsIncompatibleOptions(t *testing.T) {
	no := false
	for _, test := range []struct {
		name string
		edit func(*StartRacerRequest)
	}{
		{"全池", func(q *StartRacerRequest) { q.AccountIDs = nil }},
		{"空账号", func(q *StartRacerRequest) { q.AccountIDs = []string{" "} }},
		{"多个账号", func(q *StartRacerRequest) { q.AccountIDs = []string{"a", "b"} }},
		{"其他显卡", func(q *StartRacerRequest) { q.GPUPriority = []string{"L4-24GB"} }},
		{"卡型回退", func(q *StartRacerRequest) { q.GPUPriority = []string{"T4-16GB", "L4-24GB"} }},
		{"多地区", func(q *StartRacerRequest) { q.MultiRegionEnabled = true }},
		{"地区列表", func(q *StartRacerRequest) { q.RegionCodes = []string{"US"} }},
		{"关闭直连", func(q *StartRacerRequest) { q.IncludeDirectRegion = &no }},
		{"后台重试", func(q *StartRacerRequest) { q.MaxAttempts = 2 }},
		{"并发", func(q *StartRacerRequest) { q.RegionProbeConcurrency = 2 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := StartRacerRequest{ZeroCUT4: true, AccountIDs: []string{"acc-r1"}}
			test.edit(&req)
			if err := prepareZeroCUT4(&req); !errors.Is(err, ErrInvalidRacerInput) {
				t.Fatalf("应拒绝不兼容的选项，得到 %v", err)
			}
		})
	}
}

func TestZeroCUT4EligibilityGuards(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	setZeroCUT4Fixture(t, env)
	ordinary := StartRacerRequest{AccountIDs: []string{"acc-r1"}, MaxAttempts: 1, ExecuteSync: true}
	if _, err := env.svc.StartTask(t.Context(), ordinary, "test"); !errors.Is(err, ErrInvalidRacerInput) || !strings.Contains(err.Error(), "余额为 0 CU") {
		t.Fatalf("普通档应正确解释零余额：%v", err)
	}
	for _, test := range []struct{ name, sql, restore string }{
		{"余额未知", "UPDATE cli_account_environments SET balance_synced=0", "UPDATE cli_account_environments SET balance_synced=1"},
		{"已有余额", "UPDATE accounts SET cu_balance=2", "UPDATE accounts SET cu_balance=0"},
		{"纯存储", "UPDATE accounts SET role='storage'", "UPDATE accounts SET role='compute'"},
		{"原生授权缺失", "UPDATE accounts SET cli_profile_dir=''", "UPDATE accounts SET cli_profile_dir='cli-acc-r1'"},
		{"冷却", "UPDATE accounts SET cooldown_until='2099-01-01'", "UPDATE accounts SET cooldown_until=NULL"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := env.store.SQL.Exec(test.sql); err != nil {
				t.Fatal(err)
			}
			if _, err := env.svc.StartTask(t.Context(), StartRacerRequest{ZeroCUT4: true, AccountIDs: []string{"acc-r1"}, ExecuteSync: true}, "test"); !errors.Is(err, ErrInvalidRacerInput) {
				t.Fatalf("意外接受账号：%v", err)
			}
			if _, err := env.store.SQL.Exec(test.restore); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestZeroCUT4WinnerAndWrongGPU(t *testing.T) {
	for _, gpu := range []string{"T4-16GB", "L4-24GB"} {
		t.Run(gpu, func(t *testing.T) {
			alloc := &scriptedAllocator{fn: func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
				return &AllocateResult{AccountID: r.AccountID, GPUType: gpu, VerifiedVRAMGB: 16, ColabEndpoint: "ep-test", CLISessionName: "session", ManagedCLI: true, Mode: "live"}, nil
			}}
			env := newRacerTestEnv(t, alloc, nil)
			setZeroCUT4Fixture(t, env)
			task, err := env.svc.StartTask(t.Context(), StartRacerRequest{ZeroCUT4: true, AccountIDs: []string{"acc-r1"}, ExecuteSync: true}, "test")
			if err != nil {
				t.Fatal(err)
			}
			released := alloc.releasedSnapshot()
			if gpu == "L4-24GB" {
				if task.Status != "failed" || len(released) != 1 || task.WinnerNodeID != nil {
					t.Fatalf("未释放非目标卡或错误入池: %+v, %+v", task, released)
				}
				return
			}
			if task.Status != "succeeded" || task.WinnerNodeID == nil || len(released) != 0 {
				t.Fatalf("标准 T4 未入池: %+v", task)
			}
			var zero, keepAlive bool
			var rate float64
			if err = env.store.Reader().QueryRow("SELECT zero_cu_t4, keep_alive_enabled, cu_per_hour FROM pool_nodes WHERE id=?", *task.WinnerNodeID).Scan(&zero, &keepAlive, &rate); err != nil || !zero || !keepAlive || rate != 0 {
				t.Fatalf("节点策略错误: zero=%t 保活=%t 费率=%g 错误=%v", zero, keepAlive, rate, err)
			}
		})
	}
}

func TestZeroCUT4AdoptsDiscoveredNodeWithObservedRate(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	for _, statement := range []string{
		`INSERT INTO pool_nodes(id,name,account_id,gpu_type,status,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at,cu_per_hour,keep_alive_enabled,keep_alive_interval_seconds,keep_alive_manual)
		  VALUES('found','found','acc-r1','T4-16GB','running','ep-test','live','2026-01-01','2026-01-01','2026-01-01',1.96,1,600,1)`,
	} {
		if _, err := env.store.SQL.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := env.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,owner_id,created_at,zero_cu_t4) VALUES('task-t4','fixture','running',?,'2026-01-01',1)`, env.svc.eventSource); err != nil {
		t.Fatal(err)
	}
	win := winnerEntry{account: candidateAccount{id: "acc-r1", alias: "测试号"}, res: &AllocateResult{GPUType: "T4-16GB", ColabEndpoint: "ep-test", CUPerHour: .12, ManagedCLI: true, CLISessionName: "nexus-zero", Mode: "live"}}
	id, err := env.svc.persistWinnerNode(t.Context(), "task-t4", &win, StartRacerRequest{ZeroCUT4: true}, false, 300, "2026-01-01")
	if err != nil || id != "found" {
		t.Fatalf("未复用原节点: %s %v", id, err)
	}
	var interval int
	var rate float64
	var zero, keepAlive bool
	if err = env.store.Reader().QueryRow("SELECT cu_per_hour, zero_cu_t4, keep_alive_enabled,keep_alive_interval_seconds FROM pool_nodes WHERE id=?", id).Scan(&rate, &zero, &keepAlive, &interval); err != nil || rate != .12 || !zero || !keepAlive || interval != 600 {
		t.Fatalf("已登记节点误用了默认费率或保活策略: 费率=%g 档位=%t 保活=%t 间隔=%d %v", rate, zero, keepAlive, interval, err)
	}
}

func TestZeroCUT4ModeCannotChangeBetweenDisplayAndStartOrRetry(t *testing.T) {
	var calls atomic.Int32
	env := newRacerTestEnv(t, &scriptedAllocator{fn: func(context.Context, AllocateRequest) (*AllocateResult, error) {
		calls.Add(1)
		return nil, errors.New("本次 T4 无可用配额")
	}}, nil)
	setZeroCUT4Fixture(t, env)
	var req StartRacerRequest
	if err := json.Unmarshal([]byte(`{"zero_cu_t4":true,"account_ids":["acc-r1"],"expected_mode":"simulation","execute_sync":true}`), &req); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.StartTask(t.Context(), req, "test"); !errors.Is(err, ErrTaskConflict) || calls.Load() != 0 {
		t.Fatalf("界面演练模式的请求在真实模式下被接受，调用=%d 错误=%v", calls.Load(), err)
	}
	if _, err := env.store.SQL.Exec(`INSERT OR REPLACE INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"','2026-12-11')`); err != nil {
		t.Fatal(err)
	}
	task, err := env.svc.StartTask(t.Context(), req, "test")
	if err != nil || calls.Load() != 1 || task.Mode != "simulation" {
		t.Fatalf("演练请求错误：%+v %v", task, err)
	}
	if _, err := env.store.SQL.Exec(`UPDATE system_settings SET value_json='"live"' WHERE key='runtime_mode'`); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.RetryTask(t.Context(), task.ID, "test"); !errors.Is(err, ErrTaskConflict) || calls.Load() != 1 {
		t.Fatalf("重试演练任务向真实模式派发，调用=%d 错误=%v", calls.Load(), err)
	}
}
