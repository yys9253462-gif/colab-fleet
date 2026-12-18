package racer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS54P001FinishReviewsMultiBatchAndBindFailure 验证 P0-01：
// 1. 同账号多批迟到卡在 finishReviews 聚合去重，不因前一批删除线索导致后一批 bind 失败而静默漏放第二张计费卡；
// 2. 即使 bind 因检查点写库失败或线索缺失返回假，也严禁跳过释放已查实计费卡，且必须记入未决告警并落盘 review_alert。
func TestS54P001FinishReviewsMultiBatchAndBindFailure(t *testing.T) {
	t.Run("同账号多批迟到卡合并释放不漏第二张", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			env := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, env, "acc-b")

			var bReviewCount atomic.Int32
			bFirstReviewSent := make(chan struct{})
			var aRound atomic.Int32
			var bAttempted atomic.Bool

			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if q.AccountID == "acc-b" && len(q.Claims) > 0 {
					n := bReviewCount.Add(1)
					if n == 1 {
						ep1 := autoCard("acc-b", "ep-1")
						ep1.ManagedCLI = true
						ep1.CLISessionName = "nexus-1"
						return ReviewSnapshot{
							Kind:        "cli",
							Endpoints:   []string{"ep-1"},
							Owned:       []*AllocateResult{ep1},
							BoundClaims: []ReviewClaim{{Kind: "cli", Name: "nexus-1", Accelerator: "T4", Endpoint: "ep-1"}},
						}, nil
					}
					ep1 := autoCard("acc-b", "ep-1")
					ep1.ManagedCLI = true
					ep1.CLISessionName = "nexus-1"
					ep2 := autoCard("acc-b", "ep-2")
					ep2.ManagedCLI = true
					ep2.CLISessionName = "nexus-2"
					return ReviewSnapshot{
						Kind:      "cli",
						Endpoints: []string{"ep-1", "ep-2"},
						Owned:     []*AllocateResult{ep1, ep2},
						BoundClaims: []ReviewClaim{
							{Kind: "cli", Name: "nexus-1", Accelerator: "T4", Endpoint: "ep-1"},
							{Kind: "cli", Name: "nexus-2", Accelerator: "T4", Endpoint: "ep-2"},
						},
					}, nil
				}
				return ReviewSnapshot{Kind: "cli"}, nil
			}

			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.AccountID == "acc-b" && bAttempted.CompareAndSwap(false, true) {
					if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-1", Accelerator: "T4"}); err != nil {
						return nil, err
					}
					if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-2", Accelerator: "T4"}); err != nil {
						return nil, err
					}
					return nil, colab.ErrCLIProxyIdle
				}
				if r.AccountID == "acc-r1" {
					round := aRound.Add(1)
					if round == 1 {
						return nil, colab.ErrNoCapacity
					}
					// 第 2 轮等待到后台复核协程将第 1 批迟到卡 ep-1 投入 c.events 之后再胜出，
					// 使主循环直接进入 finishReviews，同时在队列中有 ep-1、补查中有 [ep-1, ep-2]。
					time.Sleep(35 * time.Second)
					if bReviewCount.Load() >= 1 {
						select {
						case <-bFirstReviewSent:
						default:
							close(bFirstReviewSent)
						}
					}
					win := autoCard("acc-r1", "win-a")
					win.ManagedCLI = true
					win.CLISessionName = "nexus-win"
					return win, nil
				}
				return nil, colab.ErrNoCapacity
			}

			got := autoRun(t, env, StartRacerRequest{
				AccountIDs: []string{"acc-r1", "acc-b"},
			})
			if got.Status != "succeeded" {
				t.Fatalf("预期胜出成功，实际状态=%s", got.Status)
			}
			if bReviewCount.Load() < 2 {
				t.Fatalf("测试前提未命中：期望账号 B 至少经历 2 次复核（队列+补查），实际=%d", bReviewCount.Load())
			}
			released := map[string]bool{}
			for _, rel := range a.releasedSnapshot() {
				released[rel.ColabEndpoint] = true
			}
			if !released["ep-1"] || !released["ep-2"] {
				t.Fatalf("P0-01 复现：第二张已查实计费卡未释放！已释放端点=%v 复核次数=%d", released, bReviewCount.Load())
			}
		})
	})

	t.Run("bind失败时不跳过释卡且必须记录未决告警", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			env := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, env, "acc-b")

			var bAttempted atomic.Bool
			var aRound atomic.Int32
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if q.AccountID == "acc-b" && len(q.Claims) > 0 {
					// 返回一张已查实计费卡，但 BoundClaims 含一条隔离态下不存在的线索名，强制触发 bind 返回 false。
					ep := autoCard("acc-b", "ep-bind-fail")
					ep.ManagedCLI = true
					ep.CLISessionName = "nexus-known"
					return ReviewSnapshot{
						Kind:      "cli",
						Endpoints: []string{"ep-bind-fail"},
						Owned:     []*AllocateResult{ep},
						BoundClaims: []ReviewClaim{
							{Kind: "cli", Name: "nexus-missing-in-checkpoint", Accelerator: "T4", Endpoint: "ep-bind-fail"},
						},
					}, nil
				}
				return ReviewSnapshot{Kind: "cli"}, nil
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.AccountID == "acc-b" && bAttempted.CompareAndSwap(false, true) {
					if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-known", Accelerator: "T4"}); err != nil {
						return nil, err
					}
					return nil, colab.ErrCLIProxyIdle
				}
				if r.AccountID == "acc-r1" {
					if aRound.Add(1) == 1 {
						return nil, colab.ErrNoCapacity
					}
					win := autoCard("acc-r1", "win-a")
					win.ManagedCLI = true
					win.CLISessionName = "nexus-win"
					return win, nil
				}
				return nil, colab.ErrNoCapacity
			}

			got := autoRun(t, env, StartRacerRequest{
				AccountIDs: []string{"acc-r1", "acc-b"},
			})
			if got.Status != "succeeded" {
				t.Fatalf("预期胜出成功，实际状态=%s", got.Status)
			}
			released := false
			for _, rel := range a.releasedSnapshot() {
				if rel.ColabEndpoint == "ep-bind-fail" {
					released = true
				}
			}
			if !released {
				t.Fatalf("P0-01 复现：bind 失败时直接跳过释放已查实计费卡 ep-bind-fail，已释放=%+v", a.releasedSnapshot())
			}
			hasReviewAlert := slices.ContainsFunc(got.Logs, func(e RacerLogEntry) bool {
				return e.Type == "review_alert" && e.AccountID == "acc-b"
			})
			if !hasReviewAlert {
				t.Fatalf("P0-01 复现：bind 失败后缺少账号 acc-b 的持久 review_alert 告警")
			}
			hasWinnerWarn := slices.ContainsFunc(got.Logs, func(e RacerLogEntry) bool {
				return e.Type == "winner_locked" && strings.Contains(e.Message, "未取得完整回执")
			})
			if !hasWinnerWarn {
				t.Fatalf("P0-01 复现：bind 失败后 winner_locked 缺少未确认提示文案")
			}
		})
	})
}

// TestS54P102AnonymousCLIDeleteAdvancesSyncRevision 验证 P1-02：
// 释放无会话名官方 CLI 迟到卡（ManagedCLI=true, CLISessionName=""）时必须推进账号同步版本，
// 阻断并发在途旧游离扫描将已停死卡倒灌重纳管，并清理本轮同端点已被提前纳管的无名副本。
func TestS54P102AnonymousCLIDeleteAdvancesSyncRevision(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	started := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Second)
	at := started.Add(time.Second).Format(time.RFC3339)

	// 场景 1：释放前已被同轮扫描抢先纳管的无名副本，以及一条更早的历史记录（不可误删）。
	insertPeerNode(t, env, "node-colab-anon-peer", "acc-r1", "live", "ep-anon", "", at)
	insertPeerNode(t, env, "node-colab-anon-old", "acc-r1", "live", "ep-anon", "", started.Add(-time.Hour).Format(time.RFC3339))

	var revBefore, appliedBefore int64
	if err := env.store.SQL.QueryRow(`SELECT sync_revision, sync_applied_revision FROM accounts WHERE id='acc-r1'`).Scan(&revBefore, &appliedBefore); err != nil {
		t.Fatal(err)
	}
	res := &AllocateResult{
		ManagedCLI:     true,
		Mode:           string(core.ModeLive),
		AccountID:      "acc-r1",
		ColabEndpoint:  "ep-anon",
		CLISessionName: "",
	}
	if err := env.svc.reconcileReleasedPeer(t.Context(), started, res); err != nil {
		t.Fatal(err)
	}
	var revAfter, appliedAfter int64
	if err := env.store.SQL.QueryRow(`SELECT sync_revision, sync_applied_revision FROM accounts WHERE id='acc-r1'`).Scan(&revAfter, &appliedAfter); err != nil {
		t.Fatal(err)
	}
	if revAfter <= revBefore || appliedAfter <= appliedBefore {
		t.Fatalf("P1-02 复现：无会话名官方 CLI 迟到卡释放未推进同步版本，前=(%d,%d) 后=(%d,%d)", revBefore, appliedBefore, revAfter, appliedAfter)
	}
	var peerLeft, oldLeft int
	if err := env.store.SQL.QueryRow(`SELECT
		(SELECT COUNT(*) FROM pool_nodes WHERE id='node-colab-anon-peer'),
		(SELECT COUNT(*) FROM pool_nodes WHERE id='node-colab-anon-old')`).Scan(&peerLeft, &oldLeft); err != nil {
		t.Fatal(err)
	}
	if peerLeft != 0 || oldLeft != 1 {
		t.Fatalf("无名官方 CLI 同轮副本清理不符：peerLeft=%d oldLeft=%d", peerLeft, oldLeft)
	}

	// 场景 2：在途旧游离扫描读到已停无名卡，但在提交前已被 reconcileReleasedPeer 推进版本，旧扫描必须被版本守卫拦下。
	op := peerScanFixture{scan: func(ctx context.Context, id string) ([]pool.RemoteAssignment, error) {
		if err := env.svc.reconcileReleasedPeer(ctx, started, &AllocateResult{
			ManagedCLI:     true,
			Mode:           string(core.ModeLive),
			AccountID:      id,
			ColabEndpoint:  "ep-anon-race",
			CLISessionName: "",
		}); err != nil {
			t.Fatal(err)
		}
		return []pool.RemoteAssignment{{ColabEndpoint: "ep-anon-race", CLISessionName: "", GPUType: "T4-16GB", CUPerHour: 2}}, nil
	}}
	cards := pool.NewService(env.store, nil, env.memBus, env.memBus, core.ModeLive, op)
	out, err := cards.ScanAccountsForUntracked(t.Context(), []string{"acc-r1"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	var ghost int
	if err := env.store.Reader().QueryRow(`SELECT COUNT(*) FROM pool_nodes WHERE colab_endpoint='ep-anon-race'`).Scan(&ghost); err != nil {
		t.Fatal(err)
	}
	if ghost != 0 || out.OrphansFound != 0 {
		t.Fatalf("P1-02 复现：在途旧游离扫描穿透版本守卫将已停无名卡倒灌入池，ghost=%d orphans=%d", ghost, out.OrphansFound)
	}
}

// TestS54P105ZeroRoundStartedAndCrossRoundRelease 验证 P1-05：
// 1. reconcileReleasedPeer 在 roundStarted 为零值时仍必须原子推进账号同步版本（不误删历史旧节点）；
// 2. 重启恢复后首轮派发前（roundStarted 仍为零值）后台复核释放带名迟到卡时，须以 taskStarted 为下界推进同步版本并清理同任务早先同步入池的副本。
func TestS54P105ZeroRoundStartedAndCrossRoundRelease(t *testing.T) {
	t.Run("零值时间下界仍推进同步版本且不误删历史旧节点", func(t *testing.T) {
		env := newRacerTestEnv(t, nil, nil)
		oldAt := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339)
		insertPeerNode(t, env, "node-colab-hist", "acc-r1", "live", "ep-zero", "nexus-zero", oldAt)

		var rev0, applied0 int64
		if err := env.store.SQL.QueryRow(`SELECT sync_revision, sync_applied_revision FROM accounts WHERE id='acc-r1'`).Scan(&rev0, &applied0); err != nil {
			t.Fatal(err)
		}
		err := env.svc.reconcileReleasedPeer(t.Context(), time.Time{}, &AllocateResult{
			ManagedCLI:     true,
			Mode:           string(core.ModeLive),
			AccountID:      "acc-r1",
			ColabEndpoint:  "ep-zero",
			CLISessionName: "nexus-zero",
		})
		if err != nil {
			t.Fatal(err)
		}
		var rev1, applied1 int64
		var histLeft int
		if err := env.store.SQL.QueryRow(`SELECT sync_revision, sync_applied_revision, (SELECT COUNT(*) FROM pool_nodes WHERE id='node-colab-hist') FROM accounts WHERE id='acc-r1'`).Scan(&rev1, &applied1, &histLeft); err != nil {
			t.Fatal(err)
		}
		if rev1 <= rev0 || applied1 <= applied0 {
			t.Fatalf("P1-05 复现：零值 roundStarted 导致跳过版本推进，前=(%d,%d) 后=(%d,%d)", rev0, applied0, rev1, applied1)
		}
		if histLeft != 1 {
			t.Fatalf("零值时间下界不应越界误删历史节点，histLeft=%d", histLeft)
		}
	})

	t.Run("重启恢复后首轮派发前复核释放迟到卡推进版本并清早先副本", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			env := newRacerTestEnv(t, a, nil)
			const taskID = "task-s54-p105-resume"
			taskCreated := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second)
			peerCreated := taskCreated.Add(10 * time.Second).Format(time.RFC3339)

			// 模拟重启前：任务已落盘隔离账号与未闭合线索，且迟到降级卡已被账号同步提前入池，但随后停机前尚未释卡。
			// 为了让首轮复核路径走到 releaseAllocated（不触发 ErrInPool），先在复核后、释卡期间不在池里——或者在 release 时已入池不行，
			// 因为 continuous.registered 会挡住已在 pool_nodes 的活动卡。
			// 这里重点验证：重启恢复后未派发新轮次前（roundStarted 仍为零值），复核释放迟到卡必须推进 sync_revision，
			// 且若在 release 成功后检查点时间下界非零，跨轮/同任务节点可被正确清理。
			cpRaw, err := json.Marshal(reviewCheckpoint{
				Accounts: map[string]*reviewRecord{
					"acc-r1": {
						Isolated: true,
						Baseline: &ReviewSnapshot{Kind: "cli"},
						Claims:   []ReviewClaim{{Kind: "cli", Name: "nexus-late-before-restart", Accelerator: "L4"}},
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := env.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,account_ids_json,gpu_priority_json,min_vram_gb,max_attempts,interval_seconds,mode,created_at,owner_heartbeat_at,review_json)
				VALUES(?, '恢复复核测试', 'running', '["acc-r1"]', '["L4-24GB"]', 24, 0, 1, 'live', ?, '2026-01-01', ?)`,
				taskID, taskCreated.Format(time.RFC3339), string(cpRaw)); err != nil {
				t.Fatal(err)
			}
			var revBefore, appliedBefore int64
			if err := env.store.SQL.QueryRow(`SELECT sync_revision, sync_applied_revision FROM accounts WHERE id='acc-r1'`).Scan(&revBefore, &appliedBefore); err != nil {
				t.Fatal(err)
			}
			releasedDone := make(chan struct{})
			var releasedOnce atomic.Bool
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if q.AccountID == "acc-r1" && len(q.Claims) > 0 && !releasedOnce.Load() {
					// 返回一张不达标降级卡（T4-16GB < 24GB），引擎在首轮派发前直接释放它。
					late := autoCard("acc-r1", "ep-late-restart")
					late.ManagedCLI = true
					late.CLISessionName = "nexus-late-before-restart"
					return ReviewSnapshot{
						Kind:        "cli",
						Endpoints:   []string{"ep-late-restart"},
						Owned:       []*AllocateResult{late},
						BoundClaims: []ReviewClaim{{Kind: "cli", Name: "nexus-late-before-restart", Accelerator: "L4", Endpoint: "ep-late-restart"}},
					}, nil
				}
				return ReviewSnapshot{Kind: "cli"}, nil
			}
			a.stop = func(q ReleaseRequest) (bool, error) {
				if q.ColabEndpoint == "ep-late-restart" {
					// 模拟在复核放行与双查停机期间，并发扫描刚把迟到卡抢先写进 pool_nodes（时间为 taskCreated+10s），
					// 随后 reconcileReleasedPeer 应以 taskStarted 为下界将其清理并推进版本。
					insertPeerNode(t, env, "node-colab-late-peer", "acc-r1", "live", "ep-late-restart", "nexus-late-before-restart", peerCreated)
					if releasedOnce.CompareAndSwap(false, true) {
						close(releasedDone)
					}
				}
				return true, nil
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				return nil, colab.ErrNoCapacity
			}

			if _, err := env.svc.RecoverInterruptedTasks(t.Context()); err != nil {
				t.Fatal(err)
			}
			defer func() { _, _ = env.svc.StopTask(t.Context(), taskID, "test"); env.svc.tasksWG.Wait() }()

			// 推进虚拟时钟超过 30 秒，触发重启前隔离账号的首次复核与释卡（此时尚未派发任何新一轮探测）。
			time.Sleep(35 * time.Second)
			synctest.Wait()
			select {
			case <-releasedDone:
			default:
				t.Fatal("测试前提未命中：首轮派发前复核尚未触发迟到卡释放")
			}
			var revAfter, appliedAfter int64
			var peerLeft int
			if err := env.store.SQL.QueryRow(`SELECT sync_revision, sync_applied_revision, (SELECT COUNT(*) FROM pool_nodes WHERE id='node-colab-late-peer') FROM accounts WHERE id='acc-r1'`).Scan(&revAfter, &appliedAfter, &peerLeft); err != nil {
				t.Fatal(err)
			}
			if revAfter <= revBefore || appliedAfter <= appliedBefore {
				t.Fatalf("P1-05 复现：重启恢复后首轮派发前释放迟到卡跳过同步版本推进，前=(%d,%d) 后=(%d,%d)", revBefore, appliedBefore, revAfter, appliedAfter)
			}
			if peerLeft != 0 {
				t.Fatalf("P1-05 复现：重启恢复后首轮派发前释放迟到卡未按 taskStarted 清理同任务副本，peerLeft=%d", peerLeft)
			}
		})
	})
}

// TestS54P103StopSettleUncertainAndIsolatedNotFalseClean 验证 P1-03：
//  1. 代理中断账号停止自动核对释放迟到卡后，若快照仍 Uncertain 或存在未归属卡（item.uncertain=true），
//     即使 finishEndpoint 已删空 r.Claims，残余集合也绝不可漏判并反报「没有新增计费」；
//  2. 仍处于创建后隔离态（r.Isolated=true、无未闭合线索、非纯预检库存冷却）的账号在停止时，
//     必须进入停止核对门禁，若核对失败不可误判干净，且不能把纯预检库存冷却误算作创建后待核对。
func TestS54P103StopSettleUncertainAndIsolatedNotFalseClean(t *testing.T) {
	t.Run("代理中断停止核对释放迟到卡但快照仍不确定绝不反报没有新增计费", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			env := newRacerTestEnv(t, a, nil)
			var stopping atomic.Bool
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if stopping.Load() {
					late := autoCard("acc-r1", "ep-a")
					late.ManagedCLI = true
					late.CLISessionName = "nexus-idle-a"
					return ReviewSnapshot{
						Kind:        "cli",
						Endpoints:   []string{"ep-a", "ep-unknown-extra"},
						Owned:       []*AllocateResult{late},
						BoundClaims: []ReviewClaim{{Kind: "cli", Name: "nexus-idle-a", Accelerator: "T4", Endpoint: "ep-a"}},
						Uncertain:   true,
					}, nil
				}
				return ReviewSnapshot{Kind: "cli"}, nil
			}
			var calls atomic.Int32
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if calls.Add(1) == 1 {
					if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-idle-a", Accelerator: "T4"}); err != nil {
						return nil, err
					}
					return nil, colab.ErrCLIProxyIdle
				}
				return nil, colab.ErrNoCapacity
			}
			task, err := env.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}, IntervalSeconds: 1}, "test")
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(5 * time.Second)
			synctest.Wait()
			stopping.Store(true)
			if _, err := env.svc.StopTask(t.Context(), task.ID, "test"); err != nil {
				t.Fatal(err)
			}
			env.svc.tasksWG.Wait()
			final := s53FinalMessage(t, env, task.ID)
			if strings.Contains(final, "没有新增计费") {
				t.Fatalf("P1-03 复现：云端仍有未归属/不确定计费卡时停止终态反报没有新增计费：%s", final)
			}
			if !strings.Contains(final, "未能确认") {
				t.Fatalf("预期停止终态明示仍有账号未能确认，实际：%s", final)
			}
		})
	})

	t.Run("仅剩创建后隔离态无剩余线索时停止门禁必须核对云端", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			env := newRacerTestEnv(t, a, nil)
			var allocated atomic.Bool
			var releasedDeg atomic.Bool
			var stopChecks atomic.Int32
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if !allocated.Load() {
					return ReviewSnapshot{Kind: "cli"}, nil
				}
				if !releasedDeg.Load() {
					// 首次复核找回不达标降级卡（T4-16GB < 24GB），附带用量滞后标记（UsageLagged=true）：
					// 引擎释放后 finishEndpoint 删空 r.Claims，同时因用量滞后不可提前解隔，账号仍处创建后隔离态。
					deg := autoCard("acc-r1", "ep-deg")
					deg.ManagedCLI = true
					deg.CLISessionName = "nexus-idle-deg"
					return ReviewSnapshot{
						Kind:        "cli",
						Endpoints:   []string{"ep-deg"},
						Owned:       []*AllocateResult{deg},
						BoundClaims: []ReviewClaim{{Kind: "cli", Name: "nexus-idle-deg", Accelerator: "L4", Endpoint: "ep-deg"}},
						UsageLagged: true,
					}, nil
				}
				// 释卡后停止门禁触发的复核失败，不可误判干净跳过核对。
				stopChecks.Add(1)
				return ReviewSnapshot{}, errors.New("测试：停止核对查不清")
			}
			a.stop = func(q ReleaseRequest) (bool, error) {
				if q.ColabEndpoint == "ep-deg" {
					releasedDeg.Store(true)
				}
				return true, nil
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if allocated.CompareAndSwap(false, true) {
					if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-idle-deg", Accelerator: "L4"}); err != nil {
						return nil, err
					}
					return nil, colab.ErrCLIProxyIdle
				}
				return nil, colab.ErrNoCapacity
			}
			task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
				GPUPriority:     []string{"L4-24GB"},
				MinVRAMGB:       24,
				IntervalSeconds: 1,
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			// 推进虚拟时钟到首次 30 秒复核释放降级卡之后、下一次 30 秒复核之前（此时 Claims 已空，unconfirmed=0，仅剩 Isolated=true）。
			time.Sleep(35 * time.Second)
			synctest.Wait()
			if !releasedDeg.Load() {
				t.Fatal("测试前提未命中：尚未在运行期释放降级卡清空 Claims")
			}
			if _, err := env.svc.StopTask(t.Context(), task.ID, "test"); err != nil {
				t.Fatal(err)
			}
			env.svc.tasksWG.Wait()
			if stopChecks.Load() == 0 {
				t.Fatalf("P1-03 复现：创建后隔离态账号（Claims已空）停止任务时完全跳过云端核对（stopChecks=0）")
			}
			final := s53FinalMessage(t, env, task.ID)
			if !strings.Contains(final, "未能确认") {
				t.Fatalf("P1-03 复现：创建后隔离态账号停止核对失败后未保留待核对提示：%s", final)
			}
		})
	})

	t.Run("纯预检库存隔离不混入创建后待核对列表", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		_, c := reviewFixture(t, a)
		c.records["acc-preflight"] = &reviewRecord{
			Isolated:  true,
			Inventory: inventoryFailures{Kind: countConflict, Count: 3},
		}
		c.records["acc-release-grace"] = &reviewRecord{
			Isolated:  true,
			Inventory: inventoryFailures{Kind: releaseGrace},
		}
		c.records["acc-isolated-only"] = &reviewRecord{
			Isolated: true,
		}
		got := c.openClaimAccounts()
		if slices.Contains(got, "acc-preflight") {
			t.Fatalf("纯预检未定位库存隔离不应进入 openClaimAccounts：%v", got)
		}
		if !slices.Contains(got, "acc-release-grace") || !slices.Contains(got, "acc-isolated-only") {
			t.Fatalf("创建后隔离/releaseGrace 账号必须纳入 openClaimAccounts：%v", got)
		}
	})
}

// TestS54P119ReleaseGraceNotClearedByStartReviews 验证 P1-19：
// 复核期计费冲突伴随退卡置 releaseGrace 后，startReviews 不得将其误当纯预检隔离直接解隔，
// 必须继续走三次稳定基线复核由 closeReview 原子解隔并同步清出 unconfirmedAccounts，停止时不得反报未确认。
func TestS54P119ReleaseGraceNotClearedByStartReviews(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		env := newRacerTestEnv(t, a, nil)
		var allocCalls atomic.Int32
		var reviewCalls atomic.Int32
		var degReleased atomic.Bool

		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			if allocCalls.Load() == 0 {
				return ReviewSnapshot{Kind: "cli"}, nil
			}
			n := reviewCalls.Add(1)
			if n == 1 {
				// 首次复核找回不达标降级卡（T4-16GB < 24GB），同时伴随计费冲突（BillingConflict=ErrUnlocatedCount）。
				// 释放该降级卡后 finishEndpoint 会把 Inventory 置为 releaseGrace 并删空 Claims。
				deg := autoCard("acc-r1", "ep-grace-deg")
				deg.ManagedCLI = true
				deg.CLISessionName = "nexus-grace"
				return ReviewSnapshot{
					Kind:            "cli",
					Endpoints:       []string{"ep-grace-deg"},
					Rate:            2.0,
					BillingConflict: colab.ErrUnlocatedCount,
					Owned:           []*AllocateResult{deg},
					BoundClaims:     []ReviewClaim{{Kind: "cli", Name: "nexus-grace", Accelerator: "L4", Endpoint: "ep-grace-deg"}},
				}, nil
			}
			// 后续三次稳定读数完全干净，符合申请前基线。
			return ReviewSnapshot{Kind: "cli"}, nil
		}
		a.stop = func(q ReleaseRequest) (bool, error) {
			if q.ColabEndpoint == "ep-grace-deg" {
				degReleased.Store(true)
			}
			return true, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if allocCalls.Add(1) == 1 {
				if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-grace", Accelerator: "L4"}); err != nil {
					return nil, err
				}
				return nil, errors.Join(colab.ErrRuntimeCleanupUnconfirmed, errors.New("测试：回执不明"))
			}
			return nil, colab.ErrNoCapacity
		}

		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			GPUPriority:     []string{"L4-24GB"},
			MinVRAMGB:       24,
			IntervalSeconds: 1,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		// 推进 45 秒（30 秒首次复核释放降级卡后才过 15 秒，尚未完成三次 90 秒稳定复核）。
		// 若错误解隔，账号会在 30~45 秒内立刻重派多次新申请（allocCalls > 1）。
		time.Sleep(45 * time.Second)
		synctest.Wait()
		if !degReleased.Load() {
			t.Fatal("测试前提未命中：降级卡尚未在首次复核中被释放")
		}
		if got := allocCalls.Load(); got > 1 {
			t.Fatalf("P1-19 复现：releaseGrace 被 startReviews 误当纯预检隔离直接解隔，45 秒内重发新申请 allocCalls=%d（应为 1）", got)
		}

		// 再推进至完成 3 次稳定基线复核（约 120 秒后），随后停止任务验证不会反报未确认。
		time.Sleep(150 * time.Second)
		synctest.Wait()
		if _, err := env.svc.StopTask(t.Context(), task.ID, "test"); err != nil {
			t.Fatal(err)
		}
		env.svc.tasksWG.Wait()
		if final := s53FinalMessage(t, env, task.ID); strings.Contains(final, "未能确认") {
			t.Fatalf("P1-19 复现：三次基线复核完成后停止任务仍反报未确认：%s", final)
		}
	})
}

// TestS54P116PrepareErrorDoesNotClearInventoryIsolation 验证 P1-16：
// 未定位计费/用量隔离到期复查若在 prepare 阶段遇到非库存类临时报错（如 ErrAllocationPreflight / RateLimitError），
// 主循环严禁调用 clearInventory 抹除库存隔离退避计数，也绝不得误发「已恢复读取账号清单与用量」。
func TestS54P116PrepareErrorDoesNotClearInventoryIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		env := newRacerTestEnv(t, a, nil)
		var reads atomic.Int32
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			n := reads.Add(1)
			switch {
			case n <= 3:
				// 连续 3 次未定位计费冲突，触发库存隔离（Count=3, 退避 1 分钟）。
				return ReviewSnapshot{Kind: "cli", Rate: 2.0}, nil
			case n == 4:
				// 1 分钟退避到期复查：prepare 返回非库存类临时错误（超时/未知错 -> ErrAllocationPreflight）。
				return ReviewSnapshot{}, errors.New("测试：预检临时超时")
			default:
				// 继续保持未定位冲突，验证退避计数未清零。
				return ReviewSnapshot{Kind: "cli", Rate: 2.0}, nil
			}
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			return nil, colab.ErrNoCapacity
		}

		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			GPUPriority:     []string{"T4"},
			IntervalSeconds: 1,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = env.svc.StopTask(t.Context(), task.ID, "test"); env.svc.tasksWG.Wait() }()

		// 3 次冲突（30s + 30s + 1m = 2m）后第 4 次复查遇到临时错误，推进 130 秒覆盖到第 4 次复查完毕。
		time.Sleep(130 * time.Second)
		synctest.Wait()
		if reads.Load() < 4 {
			t.Fatalf("测试前提未命中：期望至少执行 4 次清单预检，实际=%d", reads.Load())
		}
		for _, ev := range logTypes(t, env, task.ID) {
			if ev.Type == "account_resumed" && strings.Contains(ev.Message, "已恢复读取账号清单与用量") {
				t.Fatalf("P1-16 复现：预检遇非库存临时错误竟误清库存隔离并误发 account_resumed：%s", ev.Message)
			}
		}
		// 检查持久化检查点中的 r.Inventory.Count 必须仍然 >= 3（未被清零）。
		var raw string
		if err := env.store.SQL.QueryRow(`SELECT review_json FROM racer_tasks WHERE id=?`, task.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var cp reviewCheckpoint
		if err := json.Unmarshal([]byte(raw), &cp); err != nil {
			t.Fatal(err)
		}
		rec := cp.Accounts["acc-r1"]
		if rec == nil || rec.Inventory.Kind != rateConflict || rec.Inventory.Count < 3 {
			t.Fatalf("P1-16 复现：库存隔离退避计数被意外抹除，rec=%+v", rec)
		}
	})
}

// TestS54P121DialerPoolReloadPreservesMonotonicGen 验证 P1-21：
// 禁用直连且全代理冷却后重载拨号器池，不得将节点代际 dialerGen 清零回退为 1；
// 冷却到期后持续故障必须再次触发熔断冷却（不死磕），恢复健康后必须正常清零熔断退避计数。
func TestS54P121DialerPoolReloadPreservesMonotonicGen(t *testing.T) {
	t.Run("全代理冷却重载后持续故障必须指数退避而非每轮死磕", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var us1Calls atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				us1Calls.Add(1)
				return nil, &ProxyRouteError{Message: "测试代理节点持续故障"}
			}
			provider := &fakeMultiRegionProvider{slots: []RegionExitSlot{
				{
					RegionCode:  "US",
					RegionLabel: "美国",
					Candidates: []RegionCandidate{
						{
							NodeID:   "us-1",
							NodeName: "美国一号",
							OpenDialer: func(ctx context.Context) (DialFunc, func() error, error) {
								return func(ctx context.Context, network, addr string) (net.Conn, error) { return nil, nil }, func() error { return nil }, nil
							},
						},
					},
				},
			}}
			env := newRacerTestEnv(t, a, provider)
			direct := false
			task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
				GPUPriority:            []string{"T4"},
				MultiRegionEnabled:     true,
				IncludeDirectRegion:    &direct,
				RegionCodes:            []string{"US"},
				RegionProbeConcurrency: 1,
				IntervalSeconds:        1,
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _, _ = env.svc.StopTask(t.Context(), task.ID, "test"); env.svc.tasksWG.Wait() }()

			// 随第一档熔断器基线冷却升级为 90s/180s：
			// 第 1 次故障触发 90 秒冷却，90 秒后重载拨号器池并第 2 次重试仍故障进入 180 秒冷却；
			// 若代际被清零为 1，则会命中 sameGen 跳过 180 秒二次冷却并在 90s~150s 内疯狂死磕空打 ~60 次。
			time.Sleep(150 * time.Second)
			synctest.Wait()
			if calls := us1Calls.Load(); calls != 2 {
				t.Fatalf("P1-21 复现：全代理冷却重载后坏节点跳过二次熔断持续死磕，150 秒内调用次数=%d（应为 2）", calls)
			}
		})
	})

	t.Run("全代理冷却重载后节点恢复健康必须清零熔断退避计数", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var us1Calls atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				n := us1Calls.Add(1)
				switch n {
				case 1:
					// 第 1 次故障：首击 90 秒冷却，触发全代理冷却与拨号器池重载。
					return nil, &ProxyRouteError{Message: "测试代理首次抖动"}
				case 2, 3, 4:
					// 重载后冷却到期连续 3 轮健康（明确 503 无货），将 1 阶熔断衰减归零。若 dialerGen<=trippedGen，则退避次数永不衰减。
					return nil, colab.ErrNoCapacity
				case 5:
					// 恢复健康后再遇一次新故障：若已衰减归零则只冷却 90 秒（而非 2 阶 180 秒）。
					return nil, &ProxyRouteError{Message: "测试代理再次抖动"}
				default:
					return nil, colab.ErrNoCapacity
				}
			}
			provider := &fakeMultiRegionProvider{slots: []RegionExitSlot{
				{
					RegionCode:  "US",
					RegionLabel: "美国",
					Candidates: []RegionCandidate{
						{
							NodeID:   "us-1",
							NodeName: "美国一号",
							OpenDialer: func(ctx context.Context) (DialFunc, func() error, error) {
								return func(ctx context.Context, network, addr string) (net.Conn, error) { return nil, nil }, func() error { return nil }, nil
							},
						},
					},
				},
			}}
			env := newRacerTestEnv(t, a, provider)
			direct := false
			task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
				GPUPriority:            []string{"T4"},
				MultiRegionEnabled:     true,
				IncludeDirectRegion:    &direct,
				RegionCodes:            []string{"US"},
				RegionProbeConcurrency: 1,
				IntervalSeconds:        1,
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _, _ = env.svc.StopTask(t.Context(), task.ID, "test"); env.svc.tasksWG.Wait() }()

			// 时间线：t=0 第 1 次失败(90s冷却) -> t=90/91/92s 连续 3 轮健康衰减归零 -> t=93s 第 5 次失败(应仅 90s 冷却至 t=183s；若未衰减会冷却 180s 至 t=273s)。
			// 推进至 t=200s 验证第 6 次已恢复探测。
			time.Sleep(200 * time.Second)
			synctest.Wait()
			if calls := us1Calls.Load(); calls < 6 {
				t.Fatalf("P1-21 复现：重建后节点恢复健康未衰减清零熔断退避计数，第 5 次故障仍按 180s 冷却导致 200s 内仅调用 %d 次（应 >=6）", calls)
			}
		})
	})

	t.Run("cloneNextGenPool严格单调递增代际且健康回执可清除熔断表项", func(t *testing.T) {
		cand := &RegionCandidate{
			NodeID:   "us-1",
			NodeName: "美国一号",
			OpenDialer: func(ctx context.Context) (DialFunc, func() error, error) {
				return func(ctx context.Context, network, addr string) (net.Conn, error) { return nil, nil }, func() error { return nil }, nil
			},
		}
		now := time.Now().UTC()
		pool1 := newDialerPool()
		defer pool1.closeAll()
		lease1, err := pool1.acquireLease(t.Context(), cand)
		if err != nil {
			t.Fatal(err)
		}
		gen1 := lease1.gen
		lease1.release()

		breaker := newProxyCircuitBreaker()
		cd1, newly1 := breaker.trip("us-1", nil, 1, gen1, now)
		if cd1 != proxyTripBaseCooldown || !newly1 {
			t.Fatalf("首次熔断不符：cd=%v newly=%v", cd1, newly1)
		}
		pool1.evict("us-1", gen1)

		pool2 := pool1.cloneNextGenPool()
		pool1.closeAll()
		defer pool2.closeAll()
		lease2, err := pool2.acquireLease(t.Context(), cand)
		if err != nil {
			t.Fatal(err)
		}
		gen2 := lease2.gen
		lease2.release()
		if gen2 <= gen1 {
			t.Fatalf("重载后代际未严格递增：gen1=%d gen2=%d", gen1, gen2)
		}
		// 冷却时间与最少跳过轮数到期后，连续健康达标应彻底清除熔断表项。
		afterCooldown := now.Add(proxyTripBaseCooldown + time.Second)
		for r := 3; r < 3+proxyHealthyDecayStreak; r++ {
			breaker.recordHealthy("us-1", r, gen2, afterCooldown)
		}
		if _, exists := breaker.entries["us-1"]; exists {
			t.Fatalf("连续健康回执后熔断表项仍滞留：%+v", breaker.entries["us-1"])
		}
	})
}

// TestS54P122AndP146StopSettleUnconfirmedEmitsAlerts 验证 P1-22 与 P1-46：
// 代理中断或重启恢复账号在停止自动核对失败后，必须对每个残余未确认账号逐一补发带具体 AccountID 的
// release_unconfirmed（若本进程未发过）与含「停止任务后自动核对未能确认」的 review_alert。
func TestS54P122AndP146StopSettleUnconfirmedEmitsAlerts(t *testing.T) {
	t.Run("代理中断停止核对失败补发点名release_unconfirmed与review_alert", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			env := newRacerTestEnv(t, a, nil)
			var stopping atomic.Bool
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if stopping.Load() {
					return ReviewSnapshot{}, errors.New("测试：停止核对清单超时")
				}
				return ReviewSnapshot{Kind: "cli"}, nil
			}
			var calls atomic.Int32
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if calls.Add(1) == 1 {
					if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-idle-stop", Accelerator: "T4"}); err != nil {
						return nil, err
					}
					return nil, colab.ErrCLIProxyIdle
				}
				return nil, colab.ErrNoCapacity
			}
			task, err := env.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}, IntervalSeconds: 1}, "test")
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(5 * time.Second)
			synctest.Wait()
			stopping.Store(true)
			if _, err := env.svc.StopTask(t.Context(), task.ID, "test"); err != nil {
				t.Fatal(err)
			}
			env.svc.tasksWG.Wait()

			logs := logTypes(t, env, task.ID)
			hasReleaseUnconfirmed := slices.ContainsFunc(logs, func(e RacerLogEntry) bool {
				return e.Type == "release_unconfirmed" && e.AccountID == "acc-r1"
			})
			hasStopReviewAlert := slices.ContainsFunc(logs, func(e RacerLogEntry) bool {
				return e.Type == "review_alert" && e.AccountID == "acc-r1" && strings.Contains(e.Message, "停止任务后自动核对未能确认")
			})
			if !hasReleaseUnconfirmed {
				t.Fatalf("P1-22/P1-46 复现：停止核对失败后缺少带具体 AccountID 的 release_unconfirmed 事件，logs=%+v", logs)
			}
			if !hasStopReviewAlert {
				t.Fatalf("P1-22 复现：停止核对失败后缺少点名 review_alert 告警，logs=%+v", logs)
			}
		})
	})

	t.Run("运行期已发过release_unconfirmed的账号停止失败时不重复刷release_unconfirmed但仍发终态review_alert", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			env := newRacerTestEnv(t, a, nil)
			var stopping atomic.Bool
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if stopping.Load() {
					return ReviewSnapshot{}, errors.New("测试：停止核对清单失败")
				}
				return ReviewSnapshot{Kind: "cli"}, nil
			}
			var calls atomic.Int32
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if calls.Add(1) == 1 {
					if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-unconf-stop", Accelerator: "T4"}); err != nil {
						return nil, err
					}
					return nil, colab.ErrRuntimeCleanupUnconfirmed
				}
				return nil, colab.ErrNoCapacity
			}
			task, err := env.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}, IntervalSeconds: 1}, "test")
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(5 * time.Second)
			synctest.Wait()
			stopping.Store(true)
			if _, err := env.svc.StopTask(t.Context(), task.ID, "test"); err != nil {
				t.Fatal(err)
			}
			env.svc.tasksWG.Wait()

			logs := logTypes(t, env, task.ID)
			unconfCount := 0
			hasStopReviewAlert := false
			for _, e := range logs {
				if e.Type == "release_unconfirmed" && e.AccountID == "acc-r1" {
					unconfCount++
				}
				if e.Type == "review_alert" && e.AccountID == "acc-r1" && strings.Contains(e.Message, "停止任务后自动核对未能确认") {
					hasStopReviewAlert = true
				}
			}
			if unconfCount != 1 {
				t.Fatalf("已发过 release_unconfirmed 的账号不应重复发送，实际=%d", unconfCount)
			}
			if !hasStopReviewAlert {
				t.Fatalf("P1-22 复现：停止核对失败后未发终态 review_alert")
			}
		})
	})
}

// TestS54P153ShutdownDuringDelayedRecheckKeepsFinishedAtNull 验证 P1-53：
// 首胜入池后的延迟补查（delayedWeb）遭遇优雅停机打断或排水超时落盘后，
// 引擎严禁写死 finished_at，必须改调 persistSucceededLogs 保留 finished_at IS NULL 交由重启补查接管。
func TestS54P153ShutdownDuringDelayedRecheckKeepsFinishedAtNull(t *testing.T) {
	t.Run("优雅停机打断延迟补查不写死finished_at", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		env := newRacerTestEnv(t, a, nil)
		registerTestCLIAccount(t, env, "acc-b")

		recheckEntered := make(chan struct{})
		recheckRelease := make(chan struct{})
		var recheckOnce atomic.Bool
		var bClaimed atomic.Bool
		bReady := make(chan struct{})

		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			if len(q.Claims) == 0 {
				return ReviewSnapshot{Kind: "legacy"}, nil
			}
			// 进入胜出后的 recheckDelayed 补查，阻塞等待触发优雅停机。
			if recheckOnce.CompareAndSwap(false, true) {
				close(recheckEntered)
			}
			<-recheckRelease
			return ReviewSnapshot{}, context.Canceled
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.AccountID == "acc-b" && bClaimed.CompareAndSwap(false, true) {
				if err := r.OnReviewClaim(ReviewClaim{Kind: "legacy", NotebookHash: "peer-web", PostIntent: true}); err != nil {
					return nil, err
				}
				close(bReady)
				<-ctx.Done()
				r.WebRound.Recheck(r.AccountID)
				return nil, ctx.Err()
			}
			<-bReady
			if err := r.OnReviewClaim(ReviewClaim{Kind: "legacy", Endpoint: "win-ep", NotebookHash: "win-web", PostIntent: true}); err != nil {
				return nil, err
			}
			return autoCard(r.AccountID, "win-ep"), nil
		}

		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			AccountIDs:      []string{"acc-r1", "acc-b"},
			GPUPriority:     []string{"T4-16GB"},
			IntervalSeconds: 1,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		select {
		case <-recheckEntered:
		case <-time.After(10 * time.Second):
			t.Fatal("测试前提未命中：未进入首胜后延迟补查")
		}
		// 触发服务优雅停机（不等待超时），并放行阻塞的延迟补查使其因停机返回失败。
		env.svc.CloseStreams()
		close(recheckRelease)
		env.svc.tasksWG.Wait()

		var status string
		var finished sql.NullString
		if err := env.store.SQL.QueryRow(`SELECT status, finished_at FROM racer_tasks WHERE id=?`, task.ID).Scan(&status, &finished); err != nil {
			t.Fatal(err)
		}
		if status != "succeeded" {
			t.Fatalf("预期状态保持 succeeded，实际=%s", status)
		}
		if finished.Valid {
			t.Fatalf("P1-53 复现：优雅停机打断延迟补查后仍写死 finished_at=%s，导致重启补查永久跳过", finished.String)
		}
	})

	t.Run("停机排水超时落盘后在途释放返回不覆写finished_at", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		env := newRacerTestEnv(t, a, nil)
		registerTestCLIAccount(t, env, "acc-b")

		releaseEntered := make(chan struct{})
		releaseContinue := make(chan struct{})
		var releaseOnce atomic.Bool
		var bClaimed atomic.Bool
		bReady := make(chan struct{})

		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			if len(q.Claims) == 0 {
				return ReviewSnapshot{Kind: "legacy"}, nil
			}
			late := autoCard("acc-b", "ep-late-drain")
			return ReviewSnapshot{
				Kind:        "legacy",
				Endpoints:   []string{"ep-late-drain"},
				Owned:       []*AllocateResult{late},
				BoundClaims: []ReviewClaim{{Kind: "legacy", NotebookHash: "peer-web-2", Endpoint: "ep-late-drain", PostIntent: true}},
			}, nil
		}
		a.stop = func(q ReleaseRequest) (bool, error) {
			if q.ColabEndpoint == "ep-late-drain" {
				if releaseOnce.CompareAndSwap(false, true) {
					close(releaseEntered)
				}
				<-releaseContinue
			}
			return true, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.AccountID == "acc-b" && bClaimed.CompareAndSwap(false, true) {
				if err := r.OnReviewClaim(ReviewClaim{Kind: "legacy", NotebookHash: "peer-web-2", PostIntent: true}); err != nil {
					return nil, err
				}
				close(bReady)
				<-ctx.Done()
				r.WebRound.Recheck(r.AccountID)
				return nil, ctx.Err()
			}
			<-bReady
			if err := r.OnReviewClaim(ReviewClaim{Kind: "legacy", Endpoint: "win-ep-2", NotebookHash: "win-web-2", PostIntent: true}); err != nil {
				return nil, err
			}
			return autoCard(r.AccountID, "win-ep-2"), nil
		}

		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			AccountIDs:      []string{"acc-r1", "acc-b"},
			GPUPriority:     []string{"T4-16GB"},
			IntervalSeconds: 1,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		select {
		case <-releaseEntered:
		case <-time.After(10 * time.Second):
			t.Fatal("测试前提未命中：未进入延迟补查后的在途释放")
		}
		// 模拟停机排水超时：先调用 CloseStreams() + finalizeTimedOutTasksOnShutdown 落盘超时留痕（保持 finished_at=NULL），
		// 再放行旧协程在途释放跑至落盘终点。
		env.svc.CloseStreams()
		env.svc.finalizeTimedOutTasksOnShutdown([]string{task.ID})
		close(releaseContinue)
		env.svc.tasksWG.Wait()

		var status string
		var finished sql.NullString
		if err := env.store.SQL.QueryRow(`SELECT status, finished_at FROM racer_tasks WHERE id=?`, task.ID).Scan(&status, &finished); err != nil {
			t.Fatal(err)
		}
		if status != "succeeded" {
			t.Fatalf("预期状态保持 succeeded，实际=%s", status)
		}
		if finished.Valid {
			t.Fatalf("P1-53 复现：停机排水超时后旧协程在途释放返回仍覆写 finished_at=%s", finished.String)
		}
	})
}
