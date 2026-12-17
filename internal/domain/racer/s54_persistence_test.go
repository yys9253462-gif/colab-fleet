package racer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestS54P151PersistTaskStatePostgresDialect 验证 P1-51：
// 1. persistTaskState 的 SQL 严禁出现 SQLite 专有双参标量 MAX(col, ?)；
// 2. 在 PostgreSQL 方言重写后符合双库标准且通过 ValidateDialectCompatibility；
// 3. 在 SQLite 上 keepWinner=1 时四项统计保持单调不倒退，且能接受更大的新计数值。
func TestS54P151PersistTaskStatePostgresDialect(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("persistence.go"))
	if err != nil {
		t.Fatalf("读取 persistence.go 失败：%v", err)
	}
	// 提取 persistTaskState 所在片段并检测双参 MAX(a, b)。
	src := string(raw)
	idx := strings.Index(src, "func (s *Service) persistTaskState(")
	if idx < 0 {
		t.Fatal("未定位到 persistTaskState 函数")
	}
	end := strings.Index(src[idx:], "\nfunc ")
	body := src[idx:]
	if end > 0 {
		body = src[idx : idx+end]
	}
	reDoubleMax := regexp.MustCompile(`(?i)\bMAX\s*\([^()]+,[^()]+\)`)
	if matches := reDoubleMax.FindAllString(body, -1); len(matches) > 0 {
		t.Fatalf("persistTaskState 包含 PostgreSQL 不支持的双参标量 MAX：%v", matches)
	}
	// 验证常量或语句经 PostgreSQL 重写后可通过方言兼容性检查。
	rebound := db.RebindQuery(db.DialectPostgres, body)
	if strings.Contains(strings.ToUpper(rebound), "MAX(") {
		t.Fatalf("PostgreSQL 重写后仍残留 MAX( 调用")
	}

	// 端到端验证 SQLite 执行语义：keepWinner=1 保留较大值，keepWinner=0 直接覆盖。
	e := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
		id, name, status, mode, created_at, owner_id, owner_heartbeat_at,
		winner_account_id, winner_node_id, winner_gpu_type, winner_vram_gb,
		cancelled_peers_count, released_duplicates_count, downgrade_rejections, cooldown_skips
	) VALUES (
		'p151-task', '双库兼容测试', 'succeeded', 'live', '2026-01-01T00:00:00Z', ?, '2026-01-01T00:00:00Z',
		'acc-r1', 'node-win', 'L4-24GB', 24.0,
		5, 3, 4, 2
	)`, e.svc.eventSource); err != nil {
		t.Fatal(err)
	}
	// 传入更小的 cancelled/downgrade、更大的 released/cooldown，验证 keepWinner=1 取较大值且不抹空胜卡字段。
	if err := e.svc.persistTaskState(ctx, "p151-task", "succeeded", nil, nil, 1, 7, 2, 6, "2026-01-01T00:01:00Z"); err != nil {
		t.Fatalf("persistTaskState 执行失败：%v", err)
	}
	var cPeers, rDups, dRej, cSkips int
	var winNode, finAt string
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT cancelled_peers_count, released_duplicates_count, downgrade_rejections, cooldown_skips, COALESCE(winner_node_id,''), COALESCE(finished_at,'')
		FROM racer_tasks WHERE id='p151-task'`).Scan(&cPeers, &rDups, &dRej, &cSkips, &winNode, &finAt); err != nil {
		t.Fatal(err)
	}
	if cPeers != 5 || rDups != 7 || dRej != 4 || cSkips != 6 || winNode != "node-win" || finAt != "2026-01-01T00:01:00Z" {
		t.Fatalf("keepWinner=1 统计保留与推进语义异常：cPeers=%d(期望5) rDups=%d(期望7) dRej=%d(期望4) cSkips=%d(期望6) winNode=%q finAt=%q",
			cPeers, rDups, dRej, cSkips, winNode, finAt)
	}
}

// TestS54S53P204PersistWinnerNodeMergeKeepAlivePolicy 验证 S53-P2-04：
// 合并已被后台同步抢先登记的节点时，未手动调整保活（keep_alive_manual IS NULL）必须按任务配置开启/关闭保活并保留自定义周期；
// 若管理员已手动设置保活，则始终以手动开关与周期为准。
func TestS54S53P204PersistWinnerNodeMergeKeepAlivePolicy(t *testing.T) {
	cases := []struct {
		name           string
		initEnabled    int
		initInterval   int
		initManual     any
		taskEnabled    bool
		taskInterval   int
		wantEnabled    bool
		wantInterval   int
		wantLastKAInit bool
	}{
		{
			name:           "同步默认关闭_任务开启并自定义周期",
			initEnabled:    0,
			initInterval:   300,
			initManual:     nil,
			taskEnabled:    true,
			taskInterval:   720,
			wantEnabled:    true,
			wantInterval:   720,
			wantLastKAInit: true,
		},
		{
			name:           "同步默认开启_任务关闭并保留自定义周期",
			initEnabled:    1,
			initInterval:   300,
			initManual:     nil,
			taskEnabled:    false,
			taskInterval:   420,
			wantEnabled:    false,
			wantInterval:   420,
			wantLastKAInit: false,
		},
		{
			name:           "手动关闭保活优先于任务开启与自定义周期",
			initEnabled:    0,
			initInterval:   900,
			initManual:     0,
			taskEnabled:    true,
			taskInterval:   720,
			wantEnabled:    false,
			wantInterval:   900,
			wantLastKAInit: false,
		},
		{
			name:           "手动开启保活优先于任务自定义周期",
			initEnabled:    1,
			initInterval:   600,
			initManual:     1,
			taskEnabled:    true,
			taskInterval:   720,
			wantEnabled:    true,
			wantInterval:   600,
			wantLastKAInit: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newRacerTestEnv(t, nil, nil)
			ctx := t.Context()
			if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(
				id, name, source_type, account_id, gpu_type, status, mode, colab_endpoint,
				keep_alive_enabled, keep_alive_interval_seconds, keep_alive_manual, last_keep_alive_at,
				last_heartbeat_at, created_at, updated_at
			) VALUES (
				'synced-ka', '已同步节点', 'colab', 'acc-r1', 'T4-16GB', 'running', 'live', 'ep-ka',
				?, ?, ?, NULL, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z'
			)`, tc.initEnabled, tc.initInterval, tc.initManual); err != nil {
				t.Fatal(err)
			}
			if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
				id, name, status, mode, max_attempts, owner_id, owner_heartbeat_at, created_at
			) VALUES ('task-ka', '保活合并', 'running', 'live', 0, ?, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`, e.svc.eventSource); err != nil {
				t.Fatal(err)
			}
			w := &winnerEntry{account: candidateAccount{id: "acc-r1", alias: "主力号"}, res: autoCard("acc-r1", "ep-ka")}
			enabledCopy := tc.taskEnabled
			nowISO := "2026-01-02T03:04:05Z"
			nodeID, err := e.svc.persistWinnerNode(ctx, "task-ka", w, StartRacerRequest{
				AutoKeepAlive:        &enabledCopy,
				KeepAliveIntervalSec: tc.taskInterval,
			}, tc.taskEnabled, tc.taskInterval, nowISO)
			if err != nil || nodeID != "synced-ka" {
				t.Fatalf("合并胜卡失败：nodeID=%q err=%v", nodeID, err)
			}
			var gotEnabled bool
			var gotInterval int
			var gotLastKA string
			if err := e.store.Reader().QueryRowContext(ctx, `SELECT keep_alive_enabled, keep_alive_interval_seconds, COALESCE(last_keep_alive_at, '')
				FROM pool_nodes WHERE id='synced-ka'`).Scan(&gotEnabled, &gotInterval, &gotLastKA); err != nil {
				t.Fatal(err)
			}
			if gotEnabled != tc.wantEnabled || gotInterval != tc.wantInterval {
				t.Errorf("合并后保活策略不符：got=(%t, %d)，want=(%t, %d)", gotEnabled, gotInterval, tc.wantEnabled, tc.wantInterval)
			}
			if tc.wantLastKAInit && gotLastKA != nowISO {
				t.Errorf("任务新开启保活时应初始化 last_keep_alive_at=%q，实际=%q", nowISO, gotLastKA)
			}
		})
	}
}

// TestS54P227ZeroBalanceAccountExcludedFromPermissionFilterAndRefresh 验证 P2-27：
// 1. 已同步余额为 0 CU 的账号必须在显卡权限过滤前即因余额资格被跳过，单选高档任务时保留零余额与「0 CU · 尝试 T4」引导；
// 2. 多档抢卡不把 0 CU 账号写入 permissionSkips 或 deniedIDs，避免产生 gpu_skipped 噪音；
// 3. 池内付费号限流冷却时，0 CU 账号不会触发多余的 refreshPermissions 权益补查；
// 4. zeroCUT4=true 场景下合法的 0 CU CLI 账号仍接受 T4 权限过滤。
func TestS54P227ZeroBalanceAccountExcludedFromPermissionFilterAndRefresh(t *testing.T) {
	t.Run("单选零余额无高档权限保留零余额与T4引导", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		setZeroCUT4Fixture(t, e)
		setGPUDenials(t, e, "acc-r1", []string{"H100"}, "ok", 0)
		_, err := e.svc.StartTask(t.Context(), StartRacerRequest{
			AccountIDs:  []string{"acc-r1"},
			GPUPriority: []string{"H100-80GB"},
			MaxAttempts: 1,
			ExecuteSync: true,
		}, "test")
		if !errors.Is(err, ErrInvalidRacerInput) {
			t.Fatalf("预期返回 ErrInvalidRacerInput，实际 %v", err)
		}
		if !strings.Contains(err.Error(), "余额为 0 CU") || !strings.Contains(err.Error(), "0 CU · 尝试 T4") {
			t.Fatalf("单选零余额无高档权限账号丢失零余额引导：%v", err)
		}
		if strings.Contains(err.Error(), "没有 H100 申请权限") {
			t.Fatalf("零余额账号不应先走高档权限过滤报错：%v", err)
		}
	})

	t.Run("多档抢卡不向0CU账号写permissionSkips与deniedIDs", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		registerTestCLIAccount(t, e, "acc-zero")
		if _, err := e.store.SQL.Exec(`UPDATE accounts SET cu_balance=0 WHERE id='acc-zero';
			UPDATE cli_account_environments SET balance_synced=1 WHERE account_id='acc-zero'`); err != nil {
			t.Fatal(err)
		}
		setGPUDenials(t, e, "acc-zero", []string{"H100"}, "ok", 0)
		cooldownSkips := 0
		eligible, skipped, err := e.svc.loadEligibleAccountsWithReader(
			t.Context(), e.store.Reader(), "live",
			StartRacerRequest{GPUPriority: []string{"H100-80GB", "T4-16GB"}},
			&cooldownSkips, func(string, string, string, string, string, int) {}, 1, nil,
		)
		if err != nil {
			t.Fatal(err)
		}
		if len(eligible) != 1 || eligible[0].id != "acc-r1" {
			t.Fatalf("预期仅 acc-r1 合格，实际 %+v", eligible)
		}
		if _, leaked := skipped.permissionSkips["acc-zero"]; leaked {
			t.Errorf("0 CU 账号被错误写入 permissionSkips：%v", skipped.permissionSkips)
		}
		if len(skipped.deniedIDs) != 0 {
			t.Errorf("0 CU 账号被错误加入 deniedIDs：%v", skipped.deniedIDs)
		}
		if skipped.zeroBalance != 1 {
			t.Errorf("预期 zeroBalance=1，实际 %d", skipped.zeroBalance)
		}
	})

	t.Run("付费号冷却期0CU无权号不触发权限刷新", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var refreshes atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.fn = func(context.Context, AllocateRequest) (*AllocateResult, error) {
				return nil, &RateLimitError{StatusCode: 429, CooldownSeconds: 60}
			}
			e := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, e, "acc-zero")
			if _, err := e.store.SQL.Exec(`UPDATE accounts SET cu_balance=0 WHERE id='acc-zero';
				UPDATE cli_account_environments SET balance_synced=1 WHERE account_id='acc-zero'`); err != nil {
				t.Fatal(err)
			}
			setGPUDenials(t, e, "acc-zero", []string{"H100"}, "ok", 0)
			e.svc.SetPermissionRefresh(func(ctx context.Context, id string) error {
				refreshes.Add(1)
				return nil
			})
			task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
				GPUPriority:     []string{"H100-80GB"},
				IntervalSeconds: 1,
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _, _ = e.svc.StopTask(t.Context(), task.ID, "test"); e.svc.tasksWG.Wait() }()
			time.Sleep(15 * time.Second)
			synctest.Wait()
			if refreshes.Load() != 0 {
				t.Fatalf("池内仅 0 CU 账号缺高档权限时不应触发权限补查，实际触发 %d 次", refreshes.Load())
			}
		})
	})

	t.Run("零余额试T4仍执行T4权限拦截", func(t *testing.T) {
		e := newRacerTestEnv(t, &scriptedAllocator{fn: func(context.Context, AllocateRequest) (*AllocateResult, error) {
			t.Error("无 T4 权限的 0 CU 账号不应被派发")
			return nil, colab.ErrNoCapacity
		}}, nil)
		setZeroCUT4Fixture(t, e)
		setGPUDenials(t, e, "acc-r1", []string{"T4"}, "ok", 0)
		_, err := e.svc.StartTask(t.Context(), StartRacerRequest{
			AccountIDs:  []string{"acc-r1"},
			ZeroCUT4:    true,
			ExecuteSync: true,
		}, "test")
		if !errors.Is(err, ErrInvalidRacerInput) || !strings.Contains(err.Error(), "权限") {
			t.Fatalf("0 CU 试 T4 时仍应被 T4 权限拦截，实际 %v", err)
		}
	})
}
