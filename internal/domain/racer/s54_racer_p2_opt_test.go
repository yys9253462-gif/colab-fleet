package racer

import (
	"context"
	"encoding/json"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS54P202StoppedResumeMissingWinnerStillSettlesPeerClaims 验证 P2-02：
// 已手动停止且待登记胜卡任务重启恢复后，若原胜卡已停或连续三次消失（recoverWinner 返回 nil, true），
// 必须汇入统一停止自动核对流程释放同检查点同伴账号的迟到卡，绝不得直接落盘退出跳过 settleOpenReviews。
func TestS54P202StoppedResumeMissingWinnerStillSettlesPeerClaims(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		env := newRacerTestEnv(t, a, nil)
		registerTestCLIAccount(t, env, "acc-b")

		const taskID = "task-s54-p202-stopped-resume"
		now := time.Now().UTC().Truncate(time.Second)
		// 模拟账号甲（acc-r1）原胜卡 ep-win 已在 pool_nodes 标记 stopped，
		// 同时同伴账号乙（acc-b）在 review_json 中留有未闭合创建线索 nexus-peer-b。
		if _, err := env.store.SQL.Exec(`INSERT INTO pool_nodes(id,name,account_id,source_type,gpu_type,cu_per_hour,status,colab_endpoint,cli_session_name,mode,last_heartbeat_at,created_at,updated_at)
			VALUES('node-stopped-win','已停胜卡','acc-r1','colab','T4-16GB',2,'stopped','ep-win','nexus-win','live',?,?,?)`,
			now.Format(time.RFC3339), now.Format(time.RFC3339), now.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		cpRaw, err := json.Marshal(reviewCheckpoint{
			Owned: &pendingWinner{
				WonAt:     now,
				AccountID: "acc-r1",
				Claim:     ReviewClaim{Kind: "cli", Name: "nexus-win", Endpoint: "ep-win", Accelerator: "T4"},
				GPUType:   "T4-16GB",
				VRAMGB:    16,
				DiskGB:    100,
				CUPerHour: 1.96,
			},
			Accounts: map[string]*reviewRecord{
				"acc-r1": {
					Baseline: &ReviewSnapshot{Kind: "cli"},
					Claims:   []ReviewClaim{{Kind: "cli", Name: "nexus-win", Endpoint: "ep-win", Accelerator: "T4"}},
				},
				"acc-b": {
					Isolated: true,
					Baseline: &ReviewSnapshot{Kind: "cli"},
					Claims:   []ReviewClaim{{Kind: "cli", Name: "nexus-peer-b", Accelerator: "T4"}},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,account_ids_json,gpu_priority_json,min_vram_gb,max_attempts,interval_seconds,mode,created_at,owner_heartbeat_at,review_json)
			VALUES(?, '手停恢复同伴核对', 'cancelled', '["acc-r1","acc-b"]', '["T4-16GB"]', 0, 0, 1, 'live', ?, '2026-01-01', ?)`,
			taskID, now.Add(-time.Minute).Format(time.RFC3339), string(cpRaw)); err != nil {
			t.Fatal(err)
		}

		var peerChecked atomic.Int32
		var allocCalled atomic.Int32
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			if q.AccountID == "acc-b" {
				peerChecked.Add(1)
				late := autoCard("acc-b", "ep-peer-late")
				late.ManagedCLI = true
				late.CLISessionName = "nexus-peer-b"
				return ReviewSnapshot{
					Kind:        "cli",
					Endpoints:   []string{"ep-peer-late"},
					Owned:       []*AllocateResult{late},
					BoundClaims: []ReviewClaim{{Kind: "cli", Name: "nexus-peer-b", Accelerator: "T4", Endpoint: "ep-peer-late"}},
				}, nil
			}
			return ReviewSnapshot{Kind: "cli"}, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			allocCalled.Add(1)
			return nil, colab.ErrNoCapacity
		}

		if _, err := env.svc.RecoverInterruptedTasks(t.Context()); err != nil {
			t.Fatal(err)
		}
		env.svc.tasksWG.Wait()

		if allocCalled.Load() != 0 {
			t.Fatalf("已手停任务恢复绝不能重新发起申请，allocCalled=%d", allocCalled.Load())
		}
		if peerChecked.Load() == 0 {
			t.Fatalf("P2-02 复现：原胜卡消失后直接落盘退出，完全跳过了同伴账号 acc-b 的停止自动核对")
		}
		releasedPeer := slices.ContainsFunc(a.releasedSnapshot(), func(r ReleaseRequest) bool {
			return r.AccountID == "acc-b" && r.ColabEndpoint == "ep-peer-late" && r.EnforceDoubleCheck
		})
		if !releasedPeer {
			t.Fatalf("P2-02 复现：同伴账号 acc-b 的迟到卡 ep-peer-late 未被双查释放，released=%+v", a.releasedSnapshot())
		}
		got, err := env.svc.GetTask(t.Context(), taskID)
		if err != nil || got.Status != "cancelled" || got.FinishedAt == nil {
			t.Fatalf("预期任务最终以 cancelled 落盘结清，got=%+v err=%v", got, err)
		}
		if !slices.ContainsFunc(got.Logs, func(e RacerLogEntry) bool {
			return e.Type == "task_cancelled" && strings.Contains(e.Message, "已停止")
		}) {
			t.Fatalf("缺少统一停止收尾的 task_cancelled 终态事件")
		}
	})
}

// TestS54P225SettleOpenReviewsProtectsUnresolvedManualEndpoint 验证 P2-25：
// 未定位胜卡转人工核对（ManualEndpoint 非空）且尚未纳管/未关闭审计提示时，
// 停止自动核对不得凭单次清单未见调用 closeReview 清除 ManualEndpoint 并报 clean；
// 若同时释放了另一张迟到卡，亦须标为 uncertain 阻止 closeReview 顺手抹除 ManualEndpoint。
func TestS54P225SettleOpenReviewsProtectsUnresolvedManualEndpoint(t *testing.T) {
	t.Run("单次空读不可清除未解决的ManualEndpoint", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{Kind: "cli"}, nil
		}}
		_, c := reviewFixture(t, a)
		c.records["acc-r1"] = &reviewRecord{
			Isolated:       true,
			ManualEndpoint: "ep-unlocated-winner",
			Baseline:       &ReviewSnapshot{Kind: "cli"},
		}
		if err := c.saveLocked(t.Context()); err != nil {
			t.Fatal(err)
		}
		clean, found := c.settleOpenReviews()
		if slices.Contains(clean, "acc-r1") {
			t.Fatalf("P2-25 复现：未解决的 ManualEndpoint 被单次空读误列为 clean：%v", clean)
		}
		if len(found) != 0 {
			t.Fatalf("预期无迟到卡返回，实际 found=%+v", found)
		}
		if got := c.records["acc-r1"].ManualEndpoint; got != "ep-unlocated-winner" {
			t.Fatalf("P2-25 复现：ManualEndpoint 被单次空读清空，实际=%q", got)
		}
		if !c.records["acc-r1"].Isolated {
			t.Fatalf("P2-25 复现：账号隔离标记被误清")
		}
	})

	t.Run("同账号释放其他迟到卡时若ManualEndpoint未解决仍须标记uncertain", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
			other := autoCard("acc-r1", "ep-other-late")
			return ReviewSnapshot{
				Kind:        "cli",
				Endpoints:   []string{"ep-other-late"},
				Owned:       []*AllocateResult{other},
				BoundClaims: []ReviewClaim{{Kind: "cli", Name: "nexus-other", Endpoint: "ep-other-late"}},
			}, nil
		}}
		_, c := reviewFixture(t, a)
		c.records["acc-r1"] = &reviewRecord{
			Isolated:       true,
			ManualEndpoint: "ep-unlocated-winner",
			Baseline:       &ReviewSnapshot{Kind: "cli"},
			Claims:         []ReviewClaim{{Kind: "cli", Name: "nexus-other"}},
		}
		if err := c.saveLocked(t.Context()); err != nil {
			t.Fatal(err)
		}
		_, found := c.settleOpenReviews()
		if len(found) != 1 || !found[0].uncertain {
			t.Fatalf("P2-25 复现：存在未解决 ManualEndpoint 时 found 项必须置 uncertain=true，实际=%+v", found)
		}
	})
}

// TestS54P226DelayAccountMonotonicAndExpireAccessGate 验证 P2-26：
// 1. delayAccount 必须按 until.After(r.Until) 单调取大，不得缩短已有更长的授权/账单/硬件冷却；
// 2. 隔离期间过期的 AccessGate 必须在 expireCooldowns 与 delayAccount 中清理，避免后续退卡冷却误报「需重新授权」。
func TestS54P226DelayAccountMonotonicAndExpireAccessGate(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	_, c := reviewFixture(t, a)
	now := c.svc.nowUTC()

	// 场景甲：已有 10 分钟授权冷却时，delayAccount(30s) 绝不能将 r.Until 缩短为 30 秒。
	longUntil := now.Add(10 * time.Minute)
	c.records["acc-long"] = &reviewRecord{
		Isolated:   true,
		Until:      longUntil,
		AccessGate: "auth",
	}
	c.delayAccount("acc-long", 30*time.Second)
	if !c.records["acc-long"].Until.Equal(longUntil) {
		t.Fatalf("P2-26 复现：delayAccount 缩短了已有 10 分钟冷却，原=%v 现=%v", longUntil, c.records["acc-long"].Until)
	}

	// 场景乙：隔离账号的授权冷却已过期，expireCooldowns 必须清理过期 AccessGate（且不误列入 resumed），
	// 后续 delayAccount(30s) 后 blockReason 绝不得误报「需重新授权」。
	c.records["acc-expired-iso"] = &reviewRecord{
		Isolated:   true,
		Until:      now.Add(-time.Minute),
		AccessGate: "auth",
	}
	resumed := c.expireCooldowns()
	if slices.Contains(resumed, "acc-expired-iso") {
		t.Fatalf("隔离账号冷却过期不应加入 resumed：%v", resumed)
	}
	if got := c.records["acc-expired-iso"].AccessGate; got != "" {
		t.Fatalf("P2-26 复现：expireCooldowns 未清理隔离账号已过期的 AccessGate，实际=%q", got)
	}

	// 场景丙：未先调 expireCooldowns，直接对冷却已过期的隔离账号调用 delayAccount(30s)，也必须清掉过期 AccessGate。
	c.records["acc-direct-delay"] = &reviewRecord{
		Isolated:   true,
		Until:      now.Add(-time.Minute),
		AccessGate: "billing",
	}
	c.delayAccount("acc-direct-delay", 30*time.Second)
	if reason := c.blockReason("acc-direct-delay"); strings.Contains(reason, "账单限制") || strings.Contains(reason, "重新授权") {
		t.Fatalf("P2-26 复现：过期 AccessGate 滞留致后续退卡冷却误报门禁原因：%s", reason)
	}
}

// TestS54P268ConcurrentWinPeerRetryReleaseClearsUnconfirmed 验证 P2-68：
// 双账号同时首胜时，败方首次异步 reap 释卡因抖动返回未确认，随后在首胜收尾 finishReviews 中二次释卡确认成功；
// 若败方已无剩余未闭合线索与人工端点，必须对称清理 unconfirmedAccounts、cleanupWarning 与 r.Isolated，
// 避免 winner_locked 紧随 duplicate_released 后仍虚假拼接「有 1 条分配或释放回执需要核对」。
func TestS54P268ConcurrentWinPeerRetryReleaseClearsUnconfirmed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		env := newRacerTestEnv(t, a, nil)
		registerTestCLIAccount(t, env, "acc-b")

		var aWon atomic.Bool
		aReady := make(chan struct{})
		var bReleaseAttempts atomic.Int32

		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			if q.AccountID == "acc-b" && len(q.Claims) > 0 {
				epB := autoCard("acc-b", "ep-b-peer")
				epB.ManagedCLI = true
				epB.CLISessionName = "nexus-b-peer"
				return ReviewSnapshot{
					Kind:        "cli",
					Endpoints:   []string{"ep-b-peer"},
					Owned:       []*AllocateResult{epB},
					BoundClaims: []ReviewClaim{{Kind: "cli", Name: "nexus-b-peer", Accelerator: "T4", Endpoint: "ep-b-peer"}},
				}, nil
			}
			return ReviewSnapshot{Kind: "cli"}, nil
		}
		a.stop = func(q ReleaseRequest) (bool, error) {
			if q.ColabEndpoint == "ep-b-peer" {
				if bReleaseAttempts.Add(1) == 1 {
					// 首次异步 reap 释放模拟网络抖动返回未确认。
					return false, context.DeadlineExceeded
				}
				// 首胜收尾 finishReviews 中二次释放确认成功。
				return true, nil
			}
			return true, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.AccountID == "acc-r1" {
				if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-a-win", Endpoint: "ep-a-win", Accelerator: "T4"}); err != nil {
					return nil, err
				}
				win := autoCard("acc-r1", "ep-a-win")
				win.ManagedCLI = true
				win.CLISessionName = "nexus-a-win"
				aWon.Store(true)
				close(aReady)
				return win, nil
			}
			// 账号乙同步拿到第二张合格卡，稍晚于甲返回触发同轮异步 reap。
			<-aReady
			if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-b-peer", Endpoint: "ep-b-peer", Accelerator: "T4"}); err != nil {
				return nil, err
			}
			peer := autoCard("acc-b", "ep-b-peer")
			peer.ManagedCLI = true
			peer.CLISessionName = "nexus-b-peer"
			return peer, nil
		}

		got := autoRun(t, env, StartRacerRequest{
			AccountIDs: []string{"acc-r1", "acc-b"},
		})
		if got.Status != "succeeded" {
			t.Fatalf("预期胜出成功，实际状态=%s", got.Status)
		}
		if bReleaseAttempts.Load() < 2 {
			t.Fatalf("测试前提未命中：期望败方 ep-b-peer 经历首次失败与收尾重试释放，实际次数=%d", bReleaseAttempts.Load())
		}
		var winnerMsg string
		for _, ev := range got.Logs {
			if ev.Type == "winner_locked" {
				winnerMsg = ev.Message
			}
		}
		if strings.Contains(winnerMsg, "需要核对") || strings.Contains(winnerMsg, "回执") {
			t.Fatalf("P2-68 复现：败方迟到卡已在 finishReviews 二次释放确认成功，winner_locked 仍残留虚假待核对文案：%s", winnerMsg)
		}
		// 检查落盘检查点中 acc-b 的隔离标记已被对称清除。
		var raw string
		if err := env.store.SQL.QueryRow(`SELECT review_json FROM racer_tasks WHERE id=?`, got.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var cp reviewCheckpoint
		if err := json.Unmarshal([]byte(raw), &cp); err != nil {
			t.Fatal(err)
		}
		if rec := cp.Accounts["acc-b"]; rec != nil && rec.Isolated {
			t.Fatalf("P2-68 复现：败方迟到卡确认释放且无剩余线索后，acc-b 的 Isolated 标记仍未清理")
		}
	})
}

// TestS54P274RecoverWinnerPreservesDelayedWeb 验证 P2-74：
// 胜卡入池首次遇瞬时失败叠加手动停止触发 recoverWinner 重建 winnerEntry 时，
// 必须继承保留原 winner.delayedWeb，不能丢弃同轮同伴网页延迟补查清单导致漏查漏发告警。
func TestS54P274RecoverWinnerPreservesDelayedWeb(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		env := newRacerTestEnv(t, a, nil)
		registerTestCLIAccount(t, env, "acc-b")

		bReady := make(chan struct{})
		var bClaimed atomic.Bool
		var winRecoverCalls atomic.Int32

		// 用一次性触发器让首次 persistWinnerNode（INSERT INTO pool_nodes）遇瞬时故障，同时在首次入池失败期间手动停止任务。
		if _, err := env.store.SQL.Exec(`CREATE TRIGGER block_pool_once BEFORE INSERT ON pool_nodes BEGIN SELECT RAISE(ABORT,'transient pool busy'); END`); err != nil {
			t.Fatal(err)
		}

		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			if len(q.Claims) == 0 {
				return ReviewSnapshot{Kind: "legacy"}, nil
			}
			if q.AccountID == "acc-r1" {
				// recoverWinner 复核原胜卡 win-ep：确认仍存在，随后撤掉触发器让下轮入池成功。
				winRecoverCalls.Add(1)
				_, _ = env.store.SQL.Exec(`DROP TRIGGER IF EXISTS block_pool_once`)
				w := autoCard("acc-r1", "win-ep")
				return ReviewSnapshot{
					Kind:        "legacy",
					Endpoints:   []string{"win-ep"},
					Owned:       []*AllocateResult{w},
					BoundClaims: []ReviewClaim{{Kind: "legacy", NotebookHash: "win-h", Endpoint: "win-ep", PostIntent: true}},
				}, nil
			}
			return ReviewSnapshot{Kind: "legacy"}, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.AccountID == "acc-b" && bClaimed.CompareAndSwap(false, true) {
				// 账号乙登记网页创建线索后遭遇 429 限流（进入冷却 r.Until>now，不置 r.Isolated），
				// 由 pendingWebReceipts 纳入 winner.delayedWeb；若 recoverWinner 丢弃 delayedWeb，
				// finishReviews 会因 !r.Isolated 跳过它，recheckDelayed 也会因 delayedWeb==nil 完全跳过，零告警漏核对。
				if err := r.OnReviewClaim(ReviewClaim{Kind: "legacy", NotebookHash: "peer-h", PostIntent: true}); err != nil {
					return nil, err
				}
				close(bReady)
				return nil, &RateLimitError{StatusCode: 429, CooldownSeconds: 120}
			}
			<-bReady
			// 等到 acc-b 的 429 限流回执已被主循环写入冷却后再胜出。
			time.Sleep(50 * time.Millisecond)
			if err := r.OnReviewClaim(ReviewClaim{Kind: "legacy", Endpoint: "win-ep", NotebookHash: "win-h", PostIntent: true}); err != nil {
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
		// 等待进入首次 persistWinnerNode 3 次重试窗口期间发起手动停止（触发 stopped && !winner.rechecked -> recoverWinner）。
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		if _, err := env.svc.StopTask(t.Context(), task.ID, "test"); err != nil {
			t.Fatal(err)
		}
		// 推进虚拟时钟完成重试、recoverWinner、再次入池成功以及首胜后 recheckDelayed 延迟补查。
		time.Sleep(30 * time.Second)
		synctest.Wait()
		env.svc.tasksWG.Wait()

		got, err := env.svc.GetTask(t.Context(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "succeeded" || winRecoverCalls.Load() == 0 {
			t.Fatalf("测试前提未命中：期望经 recoverWinner 后胜卡入池成功，status=%s winRecover=%d", got.Status, winRecoverCalls.Load())
		}
		hasPeerAlert := slices.ContainsFunc(got.Logs, func(e RacerLogEntry) bool {
			return e.Type == "review_alert" && e.AccountID == "acc-b" && strings.Contains(e.Message, "首胜时被中断或回执不完整")
		})
		if !hasPeerAlert {
			t.Fatalf("P2-74 复现：recoverWinner 重建 winnerEntry 丢弃 delayedWeb，跳过 recheckDelayed 且漏发 acc-b 的 review_alert 告警")
		}
		hasWinnerHint := slices.ContainsFunc(got.Logs, func(e RacerLogEntry) bool {
			return e.Type == "winner_locked" && strings.Contains(e.Message, "完整回执")
		})
		if !hasWinnerHint {
			t.Fatalf("P2-74 复现：winner_locked 缺失未取得完整回执提示")
		}
	})
}

// TestS54S53P201FinishReviewsClosesClearedQueuedOutcome 验证 S53-P2-01：
// finishReviews 消费队列中已三次稳定核清（it.clear=true）的复核事件时，
// 必须调用 closeReview 闭合 c.records 与数据库检查点中的原线索与隔离标记，
// 防止胜卡入池回退重跑或延迟补查中断重启后残留幽灵未闭合线索。
func TestS54S53P201FinishReviewsClosesClearedQueuedOutcome(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
		t.Error("已三次核清的事件不应再重复发起云端补查")
		return ReviewSnapshot{Kind: "cli"}, nil
	}}
	e, c := reviewFixture(t, a)
	cl := ReviewClaim{Kind: "cli", Name: "nexus-cleared-before-win", Accelerator: "T4"}
	c.records["acc-b"] = &reviewRecord{
		Isolated: true,
		Baseline: &ReviewSnapshot{Kind: "cli"},
		Claims:   []ReviewClaim{cl},
	}
	if err := c.saveLocked(t.Context()); err != nil {
		t.Fatal(err)
	}
	// 后台复核已完成 3 次稳定读数并投递 clear=true 事件到队列，主循环尚未消费即触发胜出收尾。
	c.ready = []reviewOutcome{{id: "acc-b", clear: true, covered: []ReviewClaim{cl}}}
	winner := &winnerEntry{account: candidateAccount{id: "acc-r1"}, res: autoCard("acc-r1", "win-ep")}

	_, unresolved, cleared := c.finishReviews(t.Context(), winner, nil)
	if len(unresolved) != 0 || !slices.Contains(cleared, "acc-b") {
		t.Fatalf("已三次核清账号不应进入 unresolved 且应回传 cleared：unresolved=%v cleared=%v", unresolved, cleared)
	}
	rec := c.records["acc-b"]
	if rec.Isolated || len(rec.Claims) != 0 {
		t.Fatalf("S53-P2-01 复现：finishReviews 消费 it.clear 后未调用 closeReview 闭合原线索与隔离标记，Isolated=%v Claims=%+v", rec.Isolated, rec.Claims)
	}
	// 核验数据库检查点 review_json 亦已同步落盘闭合。
	var raw string
	if err := e.store.SQL.QueryRow(`SELECT review_json FROM racer_tasks WHERE id=?`, c.id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var cp reviewCheckpoint
	if err := json.Unmarshal([]byte(raw), &cp); err != nil {
		t.Fatal(err)
	}
	if dbRec := cp.Accounts["acc-b"]; dbRec != nil && (dbRec.Isolated || len(dbRec.Claims) != 0) {
		t.Fatalf("S53-P2-01 复现：数据库检查点 review_json 中 acc-b 仍残留未闭合线索或隔离标记：%+v", dbRec)
	}
}

type dynamicRegionProvider struct {
	mu    sync.RWMutex
	slots []RegionExitSlot
	calls atomic.Int32
}

func (p *dynamicRegionProvider) PickRegionDialer(ctx context.Context, regionCode string) (DialFunc, *RegionCandidate, error) {
	return nil, nil, nil
}

func (p *dynamicRegionProvider) ResolveRegionSlots(ctx context.Context, regionCodes []string, includeDirect bool) ([]RegionExitSlot, error) {
	p.calls.Add(1)
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]RegionExitSlot, len(p.slots))
	copy(out, p.slots)
	return out, nil
}

func (p *dynamicRegionProvider) setSlots(slots []RegionExitSlot) {
	p.mu.Lock()
	p.slots = slots
	p.mu.Unlock()
}

// TestS54S53P210DirectEnabledPeriodicRefreshesRegionSlots 验证 S53-P2-10：
// 多区域抢卡开启默认「补充本机直连」（includeDirect=true）时，不限轮数任务必须周期性重读多区域槽位快照，
// 及时感知运行期间代理池新增或变更的节点并切入使用，且快照无变化时不关闭现有活跃拨号器。
func TestS54S53P210DirectEnabledPeriodicRefreshesRegionSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		openDialer := func(ctx context.Context) (DialFunc, func() error, error) {
			return func(ctx context.Context, network, addr string) (net.Conn, error) { return nil, nil }, func() error { return nil }, nil
		}
		directSlot := RegionExitSlot{
			RegionCode:  "DIRECT",
			RegionLabel: "本机直连",
			IsDirect:    true,
			Candidates:  []RegionCandidate{{NodeID: "direct", NodeName: "本机直连", RegionCode: "DIRECT", IsDirect: true}},
		}
		provider := &dynamicRegionProvider{slots: []RegionExitSlot{directSlot}}

		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
		var sawNewProxy atomic.Bool
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.CandidateID == "jp-new" {
				sawNewProxy.Store(true)
				return autoCard(r.AccountID, "win-jp-new"), nil
			}
			return nil, colab.ErrNoCapacity
		}

		env := newRacerTestEnv(t, a, provider)
		direct := true
		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			GPUPriority:            []string{"T4-16GB"},
			MultiRegionEnabled:     true,
			IncludeDirectRegion:    &direct,
			RegionCodes:            []string{"JP"},
			RegionProbeConcurrency: 2,
			IntervalSeconds:        1,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = env.svc.StopTask(t.Context(), task.ID, "test"); env.svc.tasksWG.Wait() }()

		// 运行 10 秒后，管理员在代理池中新增了 JP 区域新节点 jp-new。
		time.Sleep(10 * time.Second)
		synctest.Wait()
		provider.setSlots([]RegionExitSlot{
			{
				RegionCode:  "JP",
				RegionLabel: "日本",
				Candidates:  []RegionCandidate{{NodeID: "jp-new", NodeName: "日新", RegionCode: "JP", OpenDialer: openDialer}},
			},
			directSlot,
		})

		// 推进虚拟时钟跨过 60 秒周期刷新窗口，应感知到 jp-new 并胜出。
		time.Sleep(70 * time.Second)
		synctest.Wait()

		if !sawNewProxy.Load() {
			t.Fatalf("S53-P2-10 复现：开启直连的不限轮任务运行期永不重读代理槽位快照，ResolveRegionSlots 调用次数=%d", provider.calls.Load())
		}
		got, err := env.svc.GetTask(t.Context(), task.ID)
		if err != nil || got.Status != "succeeded" {
			t.Fatalf("预期切入新代理节点后胜出，got=%+v err=%v", got, err)
		}
	})
}

// TestS54O01CleanupReviewsSetSkipMeasure 验证 O-01：
// 纯释卡收尾路径（finishReviews、recheckDelayed、settleOpenReviews）发出的 ReviewRequest 必须置 SkipMeasure=true
// 且不透传 MeasureFirst，而运行期 prepare 与后台 review 仍必须保持 SkipMeasure=false（保留胜卡显存实测能力）。
func TestS54O01CleanupReviewsSetSkipMeasure(t *testing.T) {
	var gotFinish, gotDelayed, gotSettle, gotPrepare ReviewRequest
	var sawFinish, sawDelayed, sawSettle, sawPrepare bool
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
		switch q.AccountID {
		case "acc-finish":
			gotFinish = q
			sawFinish = true
		case "acc-delayed":
			gotDelayed = q
			sawDelayed = true
		case "acc-settle":
			gotSettle = q
			sawSettle = true
		case "acc-prepare":
			gotPrepare = q
			sawPrepare = true
		}
		return ReviewSnapshot{Kind: "cli"}, nil
	}}
	_, c := reviewFixture(t, a)
	c.records["acc-finish"] = &reviewRecord{
		Isolated: true,
		Baseline: &ReviewSnapshot{Kind: "cli"},
		Claims:   []ReviewClaim{{Kind: "cli", Name: "n-finish"}},
		Deferred: []string{"ep-a100-1"},
	}
	c.records["acc-delayed"] = &reviewRecord{
		Isolated: true,
		Baseline: &ReviewSnapshot{Kind: "cli"},
		Claims:   []ReviewClaim{{Kind: "legacy", NotebookHash: "h-delayed", PostIntent: true}},
		Deferred: []string{"ep-a100-2"},
	}
	c.records["acc-settle"] = &reviewRecord{
		Isolated: true,
		Baseline: &ReviewSnapshot{Kind: "cli"},
		Claims:   []ReviewClaim{{Kind: "cli", Name: "n-settle"}},
		Deferred: []string{"ep-a100-3"},
	}
	if err := c.saveLocked(t.Context()); err != nil {
		t.Fatal(err)
	}

	winner := &winnerEntry{account: candidateAccount{id: "acc-r1"}, res: autoCard("acc-r1", "win-ep")}
	c.finishReviews(t.Context(), winner, map[string]bool{"acc-delayed": true, "acc-settle": true})
	c.recheckDelayed(map[string]bool{"acc-delayed": true}, winner)
	// 清掉 acc-finish/acc-delayed 仅留 acc-settle 测 settleOpenReviews。
	delete(c.records, "acc-finish")
	delete(c.records, "acc-delayed")
	c.settleOpenReviews()
	if err := c.prepare(t.Context(), "acc-prepare"); err != nil {
		t.Fatal(err)
	}

	if !sawFinish || !gotFinish.SkipMeasure || len(gotFinish.MeasureFirst) != 0 {
		t.Fatalf("O-01 复现：finishReviews 未置 SkipMeasure=true 或仍透传 MeasureFirst：saw=%v req=%+v", sawFinish, gotFinish)
	}
	if !sawDelayed || !gotDelayed.SkipMeasure || len(gotDelayed.MeasureFirst) != 0 {
		t.Fatalf("O-01 复现：recheckDelayed 未置 SkipMeasure=true 或仍透传 MeasureFirst：saw=%v req=%+v", sawDelayed, gotDelayed)
	}
	if !sawSettle || !gotSettle.SkipMeasure || len(gotSettle.MeasureFirst) != 0 {
		t.Fatalf("O-01 复现：settleOpenReviews 未置 SkipMeasure=true 或仍透传 MeasureFirst：saw=%v req=%+v", sawSettle, gotSettle)
	}
	if !sawPrepare || gotPrepare.SkipMeasure {
		t.Fatalf("prepare 不应跳过显存实测：saw=%v req=%+v", sawPrepare, gotPrepare)
	}
}

// TestS54REV106PeerRetryReleaseEmitsAccountResumedAndPreservesOtherUnconfirmed 验证 REV1-06：
//  1. 败方迟到卡收尾二次双查释放并对称解除隔离后，必须补发更晚的 account_resumed（带具体 AccountID），
//     使前端待核对横幅与实时隔离状态栏正确核销；
//  2. 仅按已核清账号扣减未确认计数，当存在另一未核清账号或无账号编号待核对条目时，不得误清 cleanupWarning。
func TestS54REV106PeerRetryReleaseEmitsAccountResumedAndPreservesOtherUnconfirmed(t *testing.T) {
	t.Run("败方二次释卡核清必须补发更晚的account_resumed核销横幅", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			env := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, env, "acc-b")

			aReady := make(chan struct{})
			var bReleaseAttempts atomic.Int32
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if q.AccountID == "acc-b" && len(q.Claims) > 0 {
					epB := autoCard("acc-b", "ep-b-rev106")
					epB.ManagedCLI = true
					epB.CLISessionName = "nexus-b-rev106"
					return ReviewSnapshot{
						Kind:        "cli",
						Endpoints:   []string{"ep-b-rev106"},
						Owned:       []*AllocateResult{epB},
						BoundClaims: []ReviewClaim{{Kind: "cli", Name: "nexus-b-rev106", Accelerator: "T4", Endpoint: "ep-b-rev106"}},
					}, nil
				}
				return ReviewSnapshot{Kind: "cli"}, nil
			}
			a.stop = func(q ReleaseRequest) (bool, error) {
				if q.ColabEndpoint == "ep-b-rev106" && bReleaseAttempts.Add(1) == 1 {
					return false, context.DeadlineExceeded
				}
				return true, nil
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.AccountID == "acc-r1" {
					if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-a-rev106", Endpoint: "ep-a-rev106", Accelerator: "T4"}); err != nil {
						return nil, err
					}
					win := autoCard("acc-r1", "ep-a-rev106")
					win.ManagedCLI = true
					win.CLISessionName = "nexus-a-rev106"
					close(aReady)
					return win, nil
				}
				<-aReady
				if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-b-rev106", Endpoint: "ep-b-rev106", Accelerator: "T4"}); err != nil {
					return nil, err
				}
				peer := autoCard("acc-b", "ep-b-rev106")
				peer.ManagedCLI = true
				peer.CLISessionName = "nexus-b-rev106"
				return peer, nil
			}

			got := autoRun(t, env, StartRacerRequest{AccountIDs: []string{"acc-r1", "acc-b"}})
			if got.Status != "succeeded" {
				t.Fatalf("预期胜出成功，实际状态=%s", got.Status)
			}
			lastUnconfIdx, lastResumedIdx := -1, -1
			for i, ev := range got.Logs {
				if ev.AccountID != "acc-b" {
					continue
				}
				if ev.Type == "release_unconfirmed" {
					lastUnconfIdx = i
				}
				if ev.Type == "account_resumed" {
					lastResumedIdx = i
				}
			}
			if lastUnconfIdx < 0 {
				t.Fatalf("测试前提未命中：缺少 acc-b 的首次 release_unconfirmed 日志")
			}
			if lastResumedIdx <= lastUnconfIdx {
				t.Fatalf("REV1-06 复现：败方迟到卡二次双查确认释放后漏发更晚的 account_resumed（unconfIdx=%d resumedIdx=%d）", lastUnconfIdx, lastResumedIdx)
			}
		})
	})

	t.Run("存在其他未核清账号时仅核清单个账号不得清空全部cleanupWarning", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			env := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, env, "acc-b")
			registerTestCLIAccount(t, env, "acc-c")

			bEntered := make(chan struct{})
			cEntered := make(chan struct{})
			var bOnce, cOnce sync.Once
			var bReleaseAttempts atomic.Int32
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if q.AccountID == "acc-b" && len(q.Claims) > 0 {
					epB := autoCard("acc-b", "ep-b-rev106-2")
					epB.ManagedCLI = true
					epB.CLISessionName = "nexus-b-2"
					return ReviewSnapshot{
						Kind:        "cli",
						Endpoints:   []string{"ep-b-rev106-2"},
						Owned:       []*AllocateResult{epB},
						BoundClaims: []ReviewClaim{{Kind: "cli", Name: "nexus-b-2", Accelerator: "T4", Endpoint: "ep-b-rev106-2"}},
					}, nil
				}
				if q.AccountID == "acc-c" && len(q.Claims) > 0 {
					// acc-c 收尾核对失败，持续保持未确认状态。
					return ReviewSnapshot{}, context.DeadlineExceeded
				}
				return ReviewSnapshot{Kind: "cli"}, nil
			}
			a.stop = func(q ReleaseRequest) (bool, error) {
				if q.ColabEndpoint == "ep-b-rev106-2" && bReleaseAttempts.Add(1) == 1 {
					return false, context.DeadlineExceeded
				}
				return true, nil
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.AccountID == "acc-b" {
					if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-b-2", Endpoint: "ep-b-rev106-2", Accelerator: "T4"}); err != nil {
						return nil, err
					}
					bOnce.Do(func() { close(bEntered) })
					<-ctx.Done()
					peer := autoCard("acc-b", "ep-b-rev106-2")
					peer.ManagedCLI = true
					peer.CLISessionName = "nexus-b-2"
					return peer, nil
				}
				if r.AccountID == "acc-c" {
					if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-c-2", Accelerator: "T4"}); err != nil {
						return nil, err
					}
					cOnce.Do(func() { close(cEntered) })
					<-ctx.Done()
					return nil, colab.ErrRuntimeCleanupUnconfirmed
				}
				// 等待 acc-b 与 acc-c 都进入分配器并登记完线索后再由 acc-r1 胜出。
				<-bEntered
				<-cEntered
				if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-a-2", Endpoint: "ep-a-2", Accelerator: "T4"}); err != nil {
					return nil, err
				}
				win := autoCard("acc-r1", "ep-a-2")
				win.ManagedCLI = true
				win.CLISessionName = "nexus-a-2"
				return win, nil
			}

			got := autoRun(t, env, StartRacerRequest{AccountIDs: []string{"acc-r1", "acc-b", "acc-c"}})
			if got.Status != "succeeded" {
				t.Fatalf("预期胜出成功，实际状态=%s", got.Status)
			}
			var winnerMsg string
			hasBResumed := false
			for _, ev := range got.Logs {
				if ev.Type == "winner_locked" {
					winnerMsg = ev.Message
				}
				if ev.Type == "account_resumed" && ev.AccountID == "acc-b" {
					hasBResumed = true
				}
			}
			if !hasBResumed {
				t.Fatalf("REV1-06 复现：acc-b 二次释卡核清后未补发 account_resumed")
			}
			if !strings.Contains(winnerMsg, "本次有 1 条分配或释放回执需要核对") {
				t.Fatalf("REV1-06 复现：acc-b 核清后剩余未确认条数应精确扣减为 1，实际 winner_locked=%s", winnerMsg)
			}
		})
	})
}

// TestS54REV109UnchangedRegionSlotsClosesPrebuiltDialers 验证 REV1-09：
// 不限轮多区域任务按周期重读代理槽位快照且指纹未变时，若走 PickRegionDialer 回退路径预建了拨号器句柄，
// 丢弃新快照时必须立即调用候选的 c.Close 回收资源，避免每 60 秒周期刷新泄漏拨号器句柄。
func TestS54REV109UnchangedRegionSlotsClosesPrebuiltDialers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var pickCount, closeCount atomic.Int32
		provider := &pickOnlyRegionProvider{
			pickFn: func(_ context.Context, code string) (DialFunc, *RegionCandidate, error) {
				pickCount.Add(1)
				dial := func(context.Context, string, string) (net.Conn, error) { return nil, nil }
				return dial, &RegionCandidate{
					NodeID:      "fb-" + code,
					NodeName:    "回退节点-" + code,
					RegionCode:  code,
					RegionLabel: code,
					Dial:        dial,
					Close: func() error {
						closeCount.Add(1)
						return nil
					},
				}, nil
			},
		}
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			return nil, colab.ErrNoCapacity
		}
		env := newRacerTestEnv(t, a, provider)
		direct := true
		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			GPUPriority:            []string{"T4"},
			MultiRegionEnabled:     true,
			IncludeDirectRegion:    &direct,
			RegionCodes:            []string{"JP"},
			RegionProbeConcurrency: 2,
			IntervalSeconds:        1,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		// 推进 130 秒覆盖启动 + 2 次 60 秒周期重读（槽位指纹未变）。
		time.Sleep(130 * time.Second)
		synctest.Wait()
		pickedBeforeStop := pickCount.Load()
		closedBeforeStop := closeCount.Load()
		if pickedBeforeStop < 3 {
			t.Fatalf("测试前提未命中：期望启动+至少2次周期重读触发 >=3 次 PickRegionDialer，实际=%d", pickedBeforeStop)
		}
		// 除初始正在服役的 1 个句柄外，其余周期重读未采纳快照预建的句柄必须已被立即关闭。
		if closedBeforeStop < pickedBeforeStop-1 {
			t.Fatalf("REV1-09 复现：槽位指纹未变丢弃新快照时泄漏预建拨号器，picked=%d closed=%d（运行期至少应关闭 %d 个）",
				pickedBeforeStop, closedBeforeStop, pickedBeforeStop-1)
		}

		if _, err := env.svc.StopTask(t.Context(), task.ID, "test"); err != nil {
			t.Fatal(err)
		}
		env.svc.tasksWG.Wait()
		if closeCount.Load() != pickCount.Load() {
			t.Fatalf("REV1-09 复现：任务结束后仍有未关闭预建拨号器，picked=%d closed=%d", pickCount.Load(), closeCount.Load())
		}
	})
}
