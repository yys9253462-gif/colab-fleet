package racer

import (
	"context"
	"encoding/json"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// TestS55M0207StoppedPendingWinnerFinishUnlocatedSettlesPeers 验证 S55-P2-07（M02-07）：
// 手停待登记胜卡（status='cancelled' 且 cp.Owned 非空）同时存在同伴账号未闭合线索时：
//  1. 重启恢复中胜卡命中 finishUnlocated（如原账号身份变更/超 30 分钟上限）时，不得直接写死 finished_at 退出，
//     必须清理胜卡标记后汇入统一停止核对 settleOpenReviews，双查释放同伴迟到卡且绝不发起新申请；
//  2. 管理员主动放弃（run==nil）该胜卡时，若剔除胜卡后仍有未闭合同伴线索，同样不得写死 finished_at，
//     留待后台补查释放同伴迟到卡。
func TestS55M0207StoppedPendingWinnerFinishUnlocatedSettlesPeers(t *testing.T) {
	t.Run("手停待登记胜卡命中finishUnlocated后汇入停止核对释放同伴迟到卡", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var allocs atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if q.AccountID == "acc-r1" {
					// 模拟原胜卡账号身份变更，触发 recoverWinner -> finishUnlocated。
					return ReviewSnapshot{Kind: "cli", Owner: "owner-changed-other"}, nil
				}
				if q.AccountID == "acc-r2" {
					late := autoCard("acc-r2", "ep-peer-late-m0207")
					late.ManagedCLI = true
					late.CLISessionName = "peer-late-m0207"
					return ReviewSnapshot{
						Kind:        "cli",
						Owner:       "owner-r2",
						Endpoints:   []string{"ep-peer-late-m0207"},
						Owned:       []*AllocateResult{late},
						BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-late-m0207", Endpoint: "ep-peer-late-m0207"}},
					}, nil
				}
				return ReviewSnapshot{Kind: "cli"}, nil
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				allocs.Add(1)
				return autoCard(r.AccountID, "should-never-alloc"), nil
			}
			e := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, e, "acc-r1")
			registerTestCLIAccount(t, e, "acc-r2")

			now := time.Now().UTC()
			cp := reviewCheckpoint{
				Owned: &pendingWinner{
					WonAt:     now,
					AccountID: "acc-r1",
					Claim:     ReviewClaim{Kind: "cli", Endpoint: "ep-win-m0207", Name: "win-sess"},
					GPUType:   "T4-16GB",
					VRAMGB:    16,
					DiskGB:    100,
					CUPerHour: 1.96,
				},
				Accounts: map[string]*reviewRecord{
					"acc-r1": {
						Baseline: &ReviewSnapshot{Kind: "cli", Owner: "owner-r1"},
						Claims:   []ReviewClaim{{Kind: "cli", Endpoint: "ep-win-m0207", Name: "win-sess"}},
						Isolated: true,
					},
					"acc-r2": {
						Baseline: &ReviewSnapshot{Kind: "cli", Owner: "owner-r2"},
						Claims:   []ReviewClaim{{Kind: "cli", Name: "peer-late-m0207"}},
						Isolated: true,
					},
				},
			}
			raw, _ := json.Marshal(cp)
			if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
				id, name, status, mode, max_attempts, zero_cu_t4,
				account_ids_json, gpu_priority_json, region_codes_json,
				owner_id, owner_heartbeat_at, suspend_requested, review_json, created_at
			) VALUES ('s55-m0207-stop', '手停胜卡带同伴', 'cancelled', 'live', 0, 0,
				'["acc-r1","acc-r2"]', '["T4-16GB"]', '[]', '', NULL, -1, ?, ?)`,
				string(raw), now.Format(time.RFC3339)); err != nil {
				t.Fatal(err)
			}

			next := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
			defer next.Shutdown()
			if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
				t.Fatal(err)
			}
			time.Sleep(10 * time.Second)
			synctest.Wait()

			if allocs.Load() != 0 {
				t.Fatalf("手停任务绝不得重新发起申请，allocs=%d", allocs.Load())
			}
			released := a.releasedSnapshot()
			peerReleased := slices.ContainsFunc(released, func(r ReleaseRequest) bool {
				return r.AccountID == "acc-r2" && r.ColabEndpoint == "ep-peer-late-m0207" && r.EnforceDoubleCheck
			})
			if !peerReleased {
				t.Fatalf("M02-07 复现：手停待登记胜卡命中 finishUnlocated 后直接退出，漏释放同伴迟到卡 ep-peer-late-m0207，实际释放=%+v", released)
			}
			got, err := next.GetTask(t.Context(), "s55-m0207-stop")
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != "cancelled" || got.FinishedAt == nil {
				t.Fatalf("释放同伴迟到卡后任务应保持 cancelled 并落盘 finished_at，status=%s finished=%v", got.Status, got.FinishedAt)
			}
			var winWarns int
			if err := e.store.Reader().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='s55-m0207-stop'`).Scan(&winWarns); err != nil || winWarns != 1 {
				t.Fatalf("原胜卡应保留 1 条未定位告警，winWarns=%d err=%v", winWarns, err)
			}
		})
	})

	t.Run("管理员放弃带同伴未闭合线索的手停胜卡时不写死终态交由补查释放", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			if q.AccountID == "acc-r2" {
				late := autoCard("acc-r2", "ep-peer-admin-abandon")
				late.ManagedCLI = true
				late.CLISessionName = "peer-abandon"
				return ReviewSnapshot{
					Kind:        "cli",
					Owner:       "owner-r2",
					Endpoints:   []string{"ep-peer-admin-abandon"},
					Owned:       []*AllocateResult{late},
					BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-abandon", Endpoint: "ep-peer-admin-abandon"}},
				}, nil
			}
			return ReviewSnapshot{Kind: "cli"}, nil
		}
		e := newRacerTestEnv(t, a, nil)
		registerTestCLIAccount(t, e, "acc-r1")
		registerTestCLIAccount(t, e, "acc-r2")
		ctx := t.Context()
		now := time.Now().UTC()

		cp := reviewCheckpoint{
			Owned: &pendingWinner{
				WonAt:     now,
				AccountID: "acc-r1",
				Claim:     ReviewClaim{Kind: "cli", Endpoint: "ep-win-abandon", Name: "win-ab"},
				GPUType:   "T4-16GB",
			},
			Accounts: map[string]*reviewRecord{
				"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Endpoint: "ep-win-abandon", Name: "win-ab"}}},
				"acc-r2": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-abandon"}}},
			},
		}
		raw, _ := json.Marshal(cp)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, max_attempts, zero_cu_t4,
			account_ids_json, gpu_priority_json, region_codes_json,
			owner_id, owner_heartbeat_at, suspend_requested, review_json, created_at
		) VALUES ('s55-m0207-admin', '管理员放弃带同伴', 'cancelled', 'live', 0, 0,
			'["acc-r1","acc-r2"]', '["T4-16GB"]', '[]', '', NULL, -1, ?, ?)`,
			string(raw), now.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}

		if err := e.svc.endPendingWinner(ctx, "s55-m0207-admin", nil, "管理员手动放弃"); err != nil {
			t.Fatal(err)
		}
		var finNull bool
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT finished_at IS NULL FROM racer_tasks WHERE id='s55-m0207-admin'`).Scan(&finNull); err != nil {
			t.Fatal(err)
		}
		if !finNull {
			t.Fatal("M02-07 复现：管理员放弃胜卡但同伴仍有未闭合线索时，严禁提前写死 finished_at")
		}
		// 随后的后台补查应接力释放同伴迟到卡并结清任务。
		if _, _, err := e.svc.settleRestartedReviews(ctx, false); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(a.releasedSnapshot(), func(r ReleaseRequest) bool {
			return r.AccountID == "acc-r2" && r.ColabEndpoint == "ep-peer-admin-abandon"
		}) {
			t.Fatalf("后续补查应释放同伴迟到卡 ep-peer-admin-abandon，实际=%+v", a.releasedSnapshot())
		}
	})
}

// TestS55M0306RecoverWinnerSkipsVRAMMeasurement 验证 S55-P2-10（M03-06）：
// recoverWinner 恢复补登记已确认胜卡时会以持久化规格覆写显存字段，
// 构造的 ReviewRequest 必须显式置 SkipMeasure=true 并清空 MeasureFirst，避免跨洋显存探测浪费预算。
func TestS55M0306RecoverWinnerSkipsVRAMMeasurement(t *testing.T) {
	var gotReq ReviewRequest
	var called atomic.Int32
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
		gotReq = q
		called.Add(1)
		card := autoCard("acc-r1", "ep-win-a100")
		card.ManagedCLI = true
		card.CLISessionName = "win-a100"
		return ReviewSnapshot{
			Kind:      "cli",
			Owner:     "owner-r1",
			Endpoints: []string{"ep-win-a100"},
			Owned:     []*AllocateResult{card},
		}, nil
	}}
	e := newRacerTestEnv(t, a, nil)
	registerTestCLIAccount(t, e, "acc-r1")

	now := time.Now().UTC()
	c := newContinuousRun(t.Context(), e.svc, "s55-m0306", "live", e.svc.eventSource)
	defer c.close()
	c.owned = &pendingWinner{
		WonAt:     now,
		AccountID: "acc-r1",
		Claim:     ReviewClaim{Kind: "cli", Endpoint: "ep-win-a100", Name: "win-a100"},
		GPUType:   "A100-80GB",
		VRAMGB:    80,
		DiskGB:    200,
		CUPerHour: 13.08,
	}
	c.records["acc-r1"] = &reviewRecord{
		Baseline: &ReviewSnapshot{Kind: "cli", Owner: "owner-r1"},
		Claims:   []ReviewClaim{{Kind: "cli", Endpoint: "ep-win-a100", Name: "win-a100"}},
		Deferred: []string{"ep-old-deferred-a100"},
	}
	cpRaw, _ := json.Marshal(reviewCheckpoint{Owned: c.owned, Accounts: c.records})
	if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
		id, name, status, mode, max_attempts, zero_cu_t4, owner_id, review_json, created_at
	) VALUES ('s55-m0306', '胜卡恢复跳过实测', 'running', 'live', 0, 0, ?, ?, ?)`,
		e.svc.eventSource, string(cpRaw), now.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	w, proceed := c.recoverWinner(func(string, string) {})
	if !proceed || w == nil {
		t.Fatalf("预期 recoverWinner 成功返回胜卡，w=%v proceed=%v", w, proceed)
	}
	if called.Load() != 1 {
		t.Fatalf("预期调用 1 次 ReviewAllocation，实际=%d", called.Load())
	}
	if !gotReq.SkipMeasure {
		t.Fatalf("M03-06 复现：recoverWinner 未将 ReviewRequest.SkipMeasure 置为 true，gotReq=%+v", gotReq)
	}
	if len(gotReq.MeasureFirst) != 0 {
		t.Fatalf("M03-06 复现：recoverWinner 未清空 MeasureFirst，got=%v", gotReq.MeasureFirst)
	}
}
