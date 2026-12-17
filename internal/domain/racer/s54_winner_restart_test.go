package racer

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// TestS54P217RecoverWinnerRejectsAnonymousCLICard 验证 P2-17：
// 胜卡补登记期间若官方 CLI 实例丢失本地会话别名（ManagedCLI=true, CLISessionName=""），
// recoverWinner 必须拒绝以无名节点入池，改为双查释放、清理胜卡标记并记录告警：
// - 运行中任务释放后继续重新抢卡；
// - 手停任务释放后保持 cancelled 终态且不重新申请；
// - 释放失败时保留胜卡标记继续重试，绝不无名入池也不静默丢弃。
func TestS54P217RecoverWinnerRejectsAnonymousCLICard(t *testing.T) {
	insertPendingCLITask := func(t *testing.T, e *racerTestEnv, taskID, status string) {
		t.Helper()
		now := time.Now().UTC()
		cp := reviewCheckpoint{
			Owned: &pendingWinner{
				WonAt:     now,
				AccountID: "acc-r1",
				Claim: ReviewClaim{
					Kind:        "cli",
					Endpoint:    "winner-anon-ep",
					Name:        "old-alias",
					Accelerator: "T4",
				},
				GPUType:   "T4-16GB",
				VRAMGB:    16,
				DiskGB:    100,
				CUPerHour: 1.96,
			},
			Accounts: map[string]*reviewRecord{
				"acc-r1": {
					Baseline: &ReviewSnapshot{Kind: "cli", Owner: "owner-hash-1"},
					Claims: []ReviewClaim{{
						Kind:        "cli",
						Endpoint:    "winner-anon-ep",
						Name:        "old-alias",
						Accelerator: "T4",
					}},
					Isolated: true,
				},
			},
		}
		raw, err := json.Marshal(cp)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
			id, name, status, mode, max_attempts, zero_cu_t4,
			account_ids_json, gpu_priority_json, region_codes_json,
			owner_id, owner_heartbeat_at, suspend_requested, review_json, created_at
		) VALUES (?, '胜卡恢复无名拦截', ?, 'live', 0, 0, '["acc-r1"]', '["T4-16GB"]', '[]', '', NULL, -1, ?, ?)`,
			taskID, status, string(raw), now.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("运行中任务拒绝无名CLI入池并双查释放后继续抢卡", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var allocs atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if len(q.Claims) > 0 && q.Claims[0].Endpoint == "winner-anon-ep" {
					anon := autoCard("acc-r1", "winner-anon-ep")
					anon.ManagedCLI = true
					anon.CLISessionName = ""
					return ReviewSnapshot{
						Kind:      "cli",
						Owner:     "owner-hash-1",
						Endpoints: []string{"winner-anon-ep"},
						Owned:     []*AllocateResult{anon},
					}, nil
				}
				return ReviewSnapshot{Kind: "cli", Owner: "owner-hash-1"}, nil
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				allocs.Add(1)
				good := autoCard(r.AccountID, "fresh-named-ep")
				good.ManagedCLI = true
				good.CLISessionName = "nexus-fresh"
				return good, nil
			}
			e := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, e, "acc-r1")
			insertPendingCLITask(t, e, "p217-running", "queued")

			next := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
			defer next.Shutdown()
			if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
				t.Fatal(err)
			}
			time.Sleep(3 * time.Minute)
			synctest.Wait()

			// 不得存在无名节点 winner-anon-ep 入池。
			var anonPoolCount int
			if err := e.store.Reader().QueryRow(`SELECT COUNT(*) FROM pool_nodes WHERE colab_endpoint='winner-anon-ep'`).Scan(&anonPoolCount); err != nil {
				t.Fatal(err)
			}
			if anonPoolCount != 0 {
				t.Fatalf("无名官方 CLI 胜卡 winner-anon-ep 绝不得写入 pool_nodes，实际=%d", anonPoolCount)
			}
			released := a.releasedSnapshot()
			matchedRel := slices.ContainsFunc(released, func(r ReleaseRequest) bool {
				return r.ColabEndpoint == "winner-anon-ep" && r.Reviewed && r.EnforceDoubleCheck && r.ManagedCLI && r.CLISessionName == ""
			})
			if !matchedRel {
				t.Fatalf("未对无名官方 CLI 胜卡执行双查释放，释放记录=%+v", released)
			}
			got, err := next.GetTask(t.Context(), "p217-running")
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != "succeeded" || allocs.Load() == 0 {
				t.Fatalf("释放无名胜卡后运行中任务应继续抢新卡成功，status=%s allocs=%d", got.Status, allocs.Load())
			}
			var freshSession string
			if err := e.store.Reader().QueryRow(`SELECT COALESCE(cli_session_name,'') FROM pool_nodes WHERE id=?`, *got.WinnerNodeID).Scan(&freshSession); err != nil || freshSession != "nexus-fresh" {
				t.Fatalf("最终入池节点必须具备有效会话名，got=%q err=%v", freshSession, err)
			}
			if !slices.ContainsFunc(got.Logs, func(l RacerLogEntry) bool {
				return l.Type == "review_alert" && strings.Contains(l.Message, "winner-anon-ep")
			}) {
				t.Errorf("拒绝无名胜卡释放后应记录 review_alert 告警，logs=%+v", got.Logs)
			}
		})
	})

	t.Run("手停任务拒绝无名CLI入池并保持cancelled终态", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var allocs atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				anon := autoCard("acc-r1", "winner-anon-ep")
				anon.ManagedCLI = true
				anon.CLISessionName = ""
				return ReviewSnapshot{
					Kind:      "cli",
					Owner:     "owner-hash-1",
					Endpoints: []string{"winner-anon-ep"},
					Owned:     []*AllocateResult{anon},
				}, nil
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				allocs.Add(1)
				return autoCard(r.AccountID, "should-not-alloc"), nil
			}
			e := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, e, "acc-r1")
			insertPendingCLITask(t, e, "p217-stopped", "cancelled")

			next := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
			defer next.Shutdown()
			if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
				t.Fatal(err)
			}
			time.Sleep(5 * time.Second)
			synctest.Wait()

			got, err := next.GetTask(t.Context(), "p217-stopped")
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != "cancelled" || got.FinishedAt == nil || got.PendingWinner || allocs.Load() != 0 {
				t.Fatalf("手停任务释放无名胜卡后应保持 cancelled 终态且不重新申请，status=%s finished=%v pending=%v allocs=%d",
					got.Status, got.FinishedAt, got.PendingWinner, allocs.Load())
			}
			var poolCount int
			if err := e.store.Reader().QueryRow(`SELECT COUNT(*) FROM pool_nodes`).Scan(&poolCount); err != nil || poolCount != 0 {
				t.Fatalf("不应有残废无名节点入池，poolCount=%d err=%v", poolCount, err)
			}
		})
	})

	t.Run("无名CLI双查释放失败时保留胜卡标记继续重试不丢弃", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var relCalls atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				anon := autoCard("acc-r1", "winner-anon-ep")
				anon.ManagedCLI = true
				anon.CLISessionName = ""
				return ReviewSnapshot{
					Kind:      "cli",
					Owner:     "owner-hash-1",
					Endpoints: []string{"winner-anon-ep"},
					Owned:     []*AllocateResult{anon},
				}, nil
			}
			a.stop = func(r ReleaseRequest) (bool, error) {
				if relCalls.Add(1) == 1 {
					return false, errors.New("测试：首次退卡超时")
				}
				return true, nil
			}
			e := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, e, "acc-r1")
			insertPendingCLITask(t, e, "p217-retry", "cancelled")

			next := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
			defer next.Shutdown()
			if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
				t.Fatal(err)
			}
			time.Sleep(5 * time.Second)
			synctest.Wait()
			// 首次释放失败，仍应保留 PendingWinner，未结清。
			mid, err := next.GetTask(t.Context(), "p217-retry")
			if err != nil {
				t.Fatal(err)
			}
			if !mid.PendingWinner || mid.FinishedAt != nil {
				t.Fatalf("首次释放失败后不应提前清空胜卡或结清：pending=%v finished=%v", mid.PendingWinner, mid.FinishedAt)
			}
			// 推进 35 秒进入第二次重试释放成功。
			time.Sleep(35 * time.Second)
			synctest.Wait()
			final, err := next.GetTask(t.Context(), "p217-retry")
			if err != nil {
				t.Fatal(err)
			}
			if final.PendingWinner || final.Status != "cancelled" || final.FinishedAt == nil || relCalls.Load() < 2 {
				t.Fatalf("第二次释放成功后应清理胜卡并结清：pending=%v status=%s finished=%v relCalls=%d",
					final.PendingWinner, final.Status, final.FinishedAt, relCalls.Load())
			}
		})
	})
}
