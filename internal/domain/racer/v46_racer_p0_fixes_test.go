package racer

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestV46P0ClusterPostWinRecheckReleasesAndProtectsHistory 验证 P0-1：
// 集群模式下首胜后延迟补查发现的多余计费卡必须成功双查释放，且补查未完成前跨副本清空历史/删除任务不得误删任务行。
func TestV46P0ClusterPostWinRecheckReleasesAndProtectsHistory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		ready := make(chan struct{})
		recheckEntered := make(chan struct{}, 1)
		recheckProceed := make(chan struct{})
		defer func() {
			select {
			case <-recheckProceed:
			default:
				close(recheckProceed)
			}
		}()
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			if len(q.Claims) == 0 {
				return ReviewSnapshot{Kind: "legacy"}, nil
			}
			select {
			case recheckEntered <- struct{}{}:
			default:
			}
			<-recheckProceed
			c := q.Claims[0]
			late := autoCard(q.AccountID, "late-extra")
			c.Endpoint = "late-extra"
			return ReviewSnapshot{
				Kind:        "legacy",
				Endpoints:   []string{"late-extra"},
				Owned:       []*AllocateResult{late},
				BoundClaims: []ReviewClaim{c},
			}, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.RegionCode == "US" {
				<-ready
				if err := r.OnReviewClaim(ReviewClaim{Kind: "legacy", Endpoint: "won-ep", NotebookHash: "won-hash", PostIntent: true}); err != nil {
					return nil, err
				}
				return autoCard(r.AccountID, "won-ep"), nil
			}
			if err := r.OnReviewClaim(ReviewClaim{Kind: "legacy", NotebookHash: "late-hash", PostIntent: true}); err != nil {
				t.Error(err)
			}
			close(ready)
			<-ctx.Done()
			r.WebRound.Recheck(r.AccountID)
			return nil, ctx.Err()
		}
		p := &fakeMultiRegionProvider{slots: []RegionExitSlot{
			{RegionCode: "JP", RegionLabel: "日本", Candidates: []RegionCandidate{{NodeID: "jp", NodeName: "JP"}}},
			{RegionCode: "US", RegionLabel: "美国", Candidates: []RegionCandidate{{NodeID: "us", NodeName: "US"}}},
		}}
		env := newRacerTestEnv(t, a, p)
		env.svc.clustered = true
		// 构造跨副本服务（不含本机 activeLogs 内存保护），验证清历史与删任务是否误删补查中的任务行。
		peer := NewService(env.store, env.svc.vault, env.memBus, core.ModeLive, a, p)
		peer.clustered = true
		defer peer.Shutdown()

		direct := false
		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			GPUPriority:            []string{"T4"},
			MultiRegionEnabled:     true,
			IncludeDirectRegion:    &direct,
			RegionCodes:            []string{"JP", "US"},
			RegionProbeConcurrency: 2,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		// 等待进入首胜后延迟补查窗口。
		<-recheckEntered
		synctest.Wait()

		clearRes, err := peer.ClearHistory(t.Context(), ClearRacerHistoryRequest{ClearFinishedTasks: true}, "admin")
		if err != nil {
			t.Fatalf("跨副本清空历史失败：%v", err)
		}
		if clearRes.DeletedTasks != 0 {
			t.Fatalf("首胜后补查尚未完成，跨副本清历史误删了 %d 条任务", clearRes.DeletedTasks)
		}
		if err := peer.DeleteTask(t.Context(), task.ID, "admin"); !errors.Is(err, ErrTaskConflict) {
			t.Fatalf("首胜后补查尚未完成，跨副本删任务应返回冲突，实际：%v", err)
		}

		// 放行补查，等待任务彻底收尾。
		close(recheckProceed)
		waitRaceDrain(t, env.svc, task.ID)
		env.svc.tasksWG.Wait()

		released := a.releasedSnapshot()
		if len(released) != 1 || released[0].ColabEndpoint != "late-extra" || !released[0].EnforceDoubleCheck {
			t.Fatalf("集群模式首胜后补查出的多余计费卡必须双查释放，实际释放列表=%+v", released)
		}
		got, err := peer.GetTask(t.Context(), task.ID)
		if err != nil {
			t.Fatalf("补查结束后任务行应完整保留：%v", err)
		}
		if got.Status != "succeeded" || got.FinishedAt == nil || !hasDrainEvent(got.Logs, "duplicate_released") {
			t.Fatalf("任务应写入终态并保留补查释放日志，状态=%s 结束时间=%v 日志数=%d", got.Status, got.FinishedAt, len(got.Logs))
		}
		// 补查完成后，跨副本清理历史应恢复正常可删。
		afterClear, err := peer.ClearHistory(t.Context(), ClearRacerHistoryRequest{ClearFinishedTasks: true}, "admin")
		if err != nil || afterClear.DeletedTasks != 1 {
			t.Fatalf("补查结清后应允许清空历史，删除数=%d 错误=%v", afterClear.DeletedTasks, err)
		}
	})
}

// TestV46P0WebRoundIncompleteNotSwallowedOnWin 验证 P0-2：
// 账号 B 出现不完整回执（WebRound.Incomplete）后，无论是同轮另一账号首胜，还是下轮 30 秒休眠期内另一账号首胜，
// 只要核对查询失败或因清单滞后返回空，绝不能静默吞掉，必须产生重要告警或纳入延迟补查。
func TestV46P0WebRoundIncompleteNotSwallowedOnWin(t *testing.T) {
	for _, scenario := range []string{"同轮遇首胜", "跨轮30秒内遇首胜"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
				e := newRacerTestEnv(t, a, nil)
				registerTestCLIAccount(t, e, "acc-r2")
				var round atomic.Int32
				bIncompleteDone := make(chan struct{})
				a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
					if q.AccountID == "acc-r2" && len(q.Claims) > 0 {
						// 模拟谷歌清单短暂滞后返回空列表（非 Owned，未确认安全）。
						return ReviewSnapshot{Kind: "legacy"}, nil
					}
					return ReviewSnapshot{Kind: "legacy"}, nil
				}
				a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
					if r.AccountID == "acc-r2" {
						if err := r.OnReviewClaim(ReviewClaim{Kind: "legacy", NotebookHash: "b-inc", PostIntent: true}); err != nil {
							return nil, err
						}
						r.WebRound.Incomplete(r.AccountID)
						select {
						case <-bIncompleteDone:
						default:
							close(bIncompleteDone)
						}
						return nil, errors.New("创建回执不完整，等待复核")
					}
					<-bIncompleteDone
					if scenario == "跨轮30秒内遇首胜" && round.Add(1) == 1 {
						// 第 1 轮先无库存结束，让 acc-r2 进入隔离并启动 30 秒休眠的后台复核，第 2 轮（几秒内）立即首胜。
						return nil, errors.New("本轮暂未分配")
					}
					if err := r.OnReviewClaim(ReviewClaim{Kind: "legacy", Endpoint: "win-a", NotebookHash: "a-win", PostIntent: true}); err != nil {
						return nil, err
					}
					return autoCard(r.AccountID, "win-a"), nil
				}
				got := autoRun(t, e, StartRacerRequest{AccountIDs: []string{"acc-r1", "acc-r2"}, IntervalSeconds: 1})
				if got.Status != "succeeded" {
					t.Fatalf("预期胜出成功，实际状态=%s", got.Status)
				}
				alertFound := false
				warningInWinner := false
				for _, ev := range got.Logs {
					if ev.Type == "review_alert" && ev.AccountID == "acc-r2" {
						alertFound = true
					}
					if ev.Type == "winner_locked" && (strings.Contains(ev.Message, "完整回执") || strings.Contains(ev.Message, "核对")) {
						warningInWinner = true
					}
				}
				if !alertFound || !warningInWinner {
					t.Fatalf("场景[%s] 不完整回执被静默吞掉：review_alert=%v winner提示=%v 日志=%+v", scenario, alertFound, warningInWinner, got.Logs)
				}
			})
		})
	}
}

// TestV46P0ContinuousRecordsConcurrentAccessSafe 验证 P0-3：
// 后台序列化检查点与主循环 startReviews/pending/limitDelay/waitingInventory/delayAccount 并发执行时，
// 全程持 c.mu 保护，绝不发生并发迭代与写入映射表崩溃或数据竞态。
func TestV46P0ContinuousRecordsConcurrentAccessSafe(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	owner := e.svc.eventSource
	if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,mode,max_attempts,owner_id,owner_heartbeat_at,created_at) VALUES('race-concurrent','并发锁测试','running','live',0,?,'2026-01-01','2026-01-01')`, owner); err != nil {
		t.Fatal(err)
	}
	c := newContinuousRun(t.Context(), e.svc, "race-concurrent", "live", owner)
	defer c.close()

	eligible := []candidateAccount{{id: "acc-0"}, {id: "acc-1"}, {id: "acc-2"}}
	var wg sync.WaitGroup
	stop := make(chan struct{})

	// 协程 1：高频持锁新增不同账号键并保存检查点（写 c.records）。
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 2000; i++ {
			id := "dyn-" + string(rune('a'+(i%26))) + "-" + string(rune('0'+(i/26)%10))
			c.cooldown(id, time.Second)
		}
		close(stop)
	}()

	// 协程 2：高频调用主循环方法遍历 c.records（无锁时会直接触发 Go 运行时 concurrent map iteration and map write 崩溃）。
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = c.pending()
				_ = c.limitDelay(time.Minute)
				_, _ = c.waitingInventory(eligible)
				c.startReviews()
			}
		}
	}()

	wg.Wait()
}

// TestV46P0SuspendedStoppedPendingWinnerProtectedAndRollbackReleasesOwner 验证 P0-4：
//  1. 挂起后被手动停止且带有待登记胜卡（无心跳）的任务必须命中 UnsettledTaskSQL：
//     ClearHistory/DeleteTask 严禁删除，StartTask 同账号防重不得穿透；
//  2. resumeTask 接管已手停待登记胜卡任务后遭遇瞬间停机回滚，必须立即释放 owner_id 并置 suspend_requested=-1。
func TestV46P0SuspendedStoppedPendingWinnerProtectedAndRollbackReleasesOwner(t *testing.T) {
	if strings.TrimSpace(PendingWinnerSQL) == "" {
		t.Fatal("PendingWinnerSQL 必须导出且非空")
	}
	e := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	// 构造挂起后被手动停止的待登记胜卡任务：status='cancelled', finished_at IS NULL, owner_id='', owner_heartbeat_at IS NULL, review_json 含 Owned。
	reviewJSON := `{"Owned":{"WonAt":"2026-01-01T00:00:00Z","AccountID":"acc-r1","Claim":{"Kind":"cli","Endpoint":"pending-ep"}},"Accounts":{"acc-r1":{"Isolated":true}}}`
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(id,name,status,mode,max_attempts,zero_cu_t4,account_ids_json,owner_id,owner_heartbeat_at,suspend_requested,review_json,created_at)
		VALUES('pw-stopped','挂起手停胜卡','cancelled','live',0,0,'["acc-r1"]','',NULL,-1,?,'2026-01-01T00:00:00Z')`, reviewJSON); err != nil {
		t.Fatal(err)
	}

	// 1. ClearHistory 严禁删除该待登记胜卡任务。
	clearRes, err := e.svc.ClearHistory(ctx, ClearRacerHistoryRequest{ClearFinishedTasks: true}, "admin")
	if err != nil {
		t.Fatalf("清历史执行失败：%v", err)
	}
	if clearRes.DeletedTasks != 0 || clearRes.KeptRunningTasks != 1 {
		t.Fatalf("挂起手停待登记胜卡被清历史误删或未计入保留：%+v", clearRes)
	}

	// 2. DeleteTask 必须返回冲突拦截。
	if err := e.svc.DeleteTask(ctx, "pw-stopped", "admin"); !errors.Is(err, ErrTaskConflict) {
		t.Fatalf("DeleteTask 必须拦截挂起手停待登记胜卡，实际错误=%v", err)
	}

	// 3. StartTask 同账号防重不得穿透。
	if _, err := e.svc.StartTask(ctx, StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4"}, MaxAttempts: 1}, "admin"); !errors.Is(err, ErrTaskConflict) {
		t.Fatalf("挂起手停待登记胜卡存在时同账号启动应被拦截，实际错误=%v", err)
	}

	// 4. 验证接管已手停待登记胜卡瞬间遭遇停机回滚时同步释放 owner_id、清空心跳并置 suspend_requested=-1。
	peer := NewService(e.store, e.svc.vault, e.memBus, core.ModeLive, nil, nil)
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET owner_id=?, owner_heartbeat_at='2026-01-01T00:05:00Z', suspend_requested=0 WHERE id='pw-stopped'`, peer.eventSource); err != nil {
		t.Fatal(err)
	}
	peer.CloseStreams()
	peer.rollbackShutdownResume("pw-stopped", nil)
	var owner string
	var hb *string
	var susp int64
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT owner_id, owner_heartbeat_at, suspend_requested FROM racer_tasks WHERE id='pw-stopped'`).Scan(&owner, &hb, &susp); err != nil {
		t.Fatal(err)
	}
	if owner != "" || hb != nil || susp != -1 {
		t.Fatalf("手停待登记胜卡停机回滚必须释放 owner_id 并置 suspend_requested=-1，实际 owner=%q hb=%v suspend_requested=%d", owner, hb, susp)
	}
}
