package racer

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type s65ProxyFailedUnconfirmedErr struct {
	cause error
}

func (e *s65ProxyFailedUnconfirmedErr) Error() string { return e.cause.Error() }
func (e *s65ProxyFailedUnconfirmedErr) Unwrap() []error {
	return []error{colab.ErrRuntimeCleanupUnconfirmed, e.cause}
}
func (e *s65ProxyFailedUnconfirmedErr) ProxyFailed() bool { return true }

// TestS65_P1_001_StopAndPostWinnerUnlocatedWritesAudit 验证 P1-001（S64-A1-01）：
// 1）正常手停自动核对失败或释卡失败时，必须落盘 action='racer.winner_unlocated' 持久化审计，防止游离计费卡脱离告警与自动对账；
// 2）首胜后 finishReviews 查出同伴迟到卡但释放失败且无 delayedWeb 时，同样必须写入持久化未定位审计。
func TestS65_P1_001_StopAndPostWinnerUnlocatedWritesAudit(t *testing.T) {
	t.Run("正常手停核对失败写入racer_winner_unlocated审计", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			entered := make(chan struct{})
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			var failReview atomic.Bool
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if failReview.Load() {
					return ReviewSnapshot{}, errors.New("云端核对临时超时")
				}
				return ReviewSnapshot{Kind: "cli", Owner: "owner-" + q.AccountID}, nil
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.OnReviewClaim != nil {
					_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "sess-s65-stop", Endpoint: "ep-s65-stop", Accelerator: "G4"})
				}
				failReview.Store(true)
				select {
				case <-entered:
				default:
					close(entered)
				}
				return nil, colab.ErrRuntimeCleanupUnconfirmed
			}
			e := newRacerTestEnv(t, a, nil)
			seedStaggerCLIAccounts(t, e, "acc-s1")
			out, err := e.svc.StartTask(t.Context(), StartRacerRequest{
				Name:            "s65-p1001-stop-audit",
				AccountIDs:      []string{"acc-s1"},
				IntervalSeconds: 2,
			}, "admin")
			if err != nil {
				t.Fatal(err)
			}
			<-entered
			time.Sleep(100 * time.Millisecond)
			if _, err := e.svc.StopTask(t.Context(), out.ID, "admin"); err != nil {
				t.Fatal(err)
			}
			got := s65WaitTaskDone(t, e.svc, out.ID)
			if got.Status != "cancelled" {
				t.Fatalf("期望任务状态为 cancelled，实际=%s", got.Status)
			}
			var cnt int
			if err := e.store.Reader().QueryRowContext(t.Context(), `
				SELECT COUNT(1) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource=?
			`, out.ID).Scan(&cnt); err != nil {
				t.Fatal(err)
			}
			if cnt == 0 {
				t.Fatalf("P1-001 复现：正常手停核对失败后未写入 racer.winner_unlocated 审计！")
			}
		})
	})

	t.Run("首胜后finishReviews同伴释卡失败写入racer_winner_unlocated审计", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var acc2Isolated atomic.Bool
			var acc1Round atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if q.AccountID == "acc-s2" && acc2Isolated.Load() {
					return ReviewSnapshot{
						Kind:      "cli",
						Owner:     "owner-acc-s2",
						Endpoints: []string{"ep-peer-fail"},
						Owned: []*AllocateResult{{
							Mode:           "live",
							AccountID:      "acc-s2",
							ManagedCLI:     true,
							CLISessionName: "sess-peer-fail",
							ColabEndpoint:  "ep-peer-fail",
							GPUType:        "T4-16GB",
							VRAMTotalGB:    16,
							VerifiedVRAMGB: 16,
						}},
						BoundClaims: []ReviewClaim{{Kind: "cli", Name: "sess-peer-fail", Endpoint: "ep-peer-fail"}},
					}, nil
				}
				return ReviewSnapshot{Kind: "cli", Owner: "owner-" + q.AccountID}, nil
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.AccountID == "acc-s2" {
					if r.OnReviewClaim != nil {
						_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "sess-peer-fail", Accelerator: "T4"})
					}
					acc2Isolated.Store(true)
					return nil, colab.ErrRuntimeCleanupUnconfirmed
				}
				if acc1Round.Add(1) == 1 {
					return nil, colab.ErrNoCapacity
				}
				return autoCard("acc-s1", "ep-win-p1001"), nil
			}
			a.stop = func(req ReleaseRequest) (bool, error) {
				if req.ColabEndpoint == "ep-peer-fail" {
					return false, errors.New("云端释放接口 503 失败")
				}
				return true, nil
			}
			e := newRacerTestEnv(t, a, nil)
			seedStaggerCLIAccounts(t, e, "acc-s1", "acc-s2")
			got := autoRun(t, e, StartRacerRequest{
				Name:            "s65-p1001-peer-release-fail",
				AccountIDs:      []string{"acc-s1", "acc-s2"},
				IntervalSeconds: 2,
			})
			if got.Status != "succeeded" {
				t.Fatalf("期望任务胜出，实际=%s", got.Status)
			}
			var cnt int
			if err := e.store.Reader().QueryRowContext(t.Context(), `
				SELECT COUNT(1) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource=?
			`, got.ID).Scan(&cnt); err != nil {
				t.Fatal(err)
			}
			if cnt == 0 {
				t.Fatalf("P1-001 复现：首胜后 finishReviews 释放同伴迟到卡失败未写入 racer.winner_unlocated 审计！")
			}
		})
	})
}

// TestS65_P1_002_UnconfirmedNotShadowedByCLIProxyIdle 验证 P1-002（S64-A1-02）：
// 复合错误同时包含 ErrRuntimeCleanupUnconfirmed 与 ErrCLIProxyIdle 时，
// 绝不可被 ErrCLIProxyIdle 分支遮蔽放行，必须进入最高优先级的待核对隔离分支。
func TestS65_P1_002_UnconfirmedNotShadowedByCLIProxyIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{Kind: "cli", Owner: "owner-" + q.AccountID}, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if calls.Add(1) == 1 {
				return nil, &s65ProxyFailedUnconfirmedErr{cause: colab.ErrCLIProxyIdle}
			}
			return autoCard("acc-s1", "ep-after-review"), nil
		}
		e := newRacerTestEnv(t, a, nil)
		seedStaggerCLIAccounts(t, e, "acc-s1")
		got := autoRun(t, e, StartRacerRequest{
			Name:            "s65-p1002-shadow",
			AccountIDs:      []string{"acc-s1"},
			IntervalSeconds: 2,
		})
		hasUnconfirmed := slices.ContainsFunc(got.Logs, func(l RacerLogEntry) bool {
			return l.Type == "release_unconfirmed"
		})
		if !hasUnconfirmed {
			t.Fatalf("P1-002 复现：复合错误被 ErrCLIProxyIdle 分支遮蔽，未记录 release_unconfirmed 待核对告警！")
		}
		hasWrongFree := slices.ContainsFunc(got.Logs, func(l RacerLogEntry) bool {
			return strings.Contains(l.Message, "账号不冻结继续")
		})
		if hasWrongFree {
			t.Fatalf("P1-002 复现：含 ErrRuntimeCleanupUnconfirmed 的复合错误竟输出了「账号不冻结继续」！")
		}
	})
}

// TestS65_P1_003_StaggerProxyIdleUnblocksAfterWebRoundIncomplete 验证 P1-003（S64-A1-03 / M1）：
// 错峰模式下真实应用层在返回 ErrCLIProxyIdle 前会调用 WebRound.Incomplete(accID) 并闭合线索；
// 当本波所有出口结束后，webRound.finishAccount 必须清除无未闭合线索的 incomplete/recheck 标记并返回 true，
// 使账号在下一波迅速恢复探测，绝不被冻结整段 3 分钟错峰窗口。
func TestS65_P1_003_StaggerProxyIdleUnblocksAfterWebRoundIncomplete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var acc1Calls atomic.Int32
		var acc1Times []time.Time
		var mu sync.Mutex
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{Kind: "cli", Owner: "owner-" + q.AccountID}, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.AccountID == "acc-s1" {
				mu.Lock()
				acc1Times = append(acc1Times, time.Now())
				mu.Unlock()
				if acc1Calls.Add(1) == 1 {
					// 100% 模拟真实应用层 racer_review_claim.go:167-174 的调用顺序
					if r.OnReviewClaim != nil {
						_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "sess-idle-1", Accelerator: "G4"})
					}
					r.WebRound.Incomplete(r.AccountID)
					if r.OnReviewClaim != nil {
						_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "sess-idle-1", Accelerator: "G4", Resolved: true})
					}
					return nil, colab.ErrCLIProxyIdle
				}
				return autoCard("acc-s1", "ep-s65-m1-win"), nil
			}
			timer := time.NewTimer(15 * time.Second)
			defer timer.Stop()
			select {
			case <-timer.C:
				return nil, colab.ErrNoCapacity
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		e := newRacerTestEnv(t, a, nil)
		seedStaggerCLIAccounts(t, e, "acc-s1", "acc-s2")
		got := autoRun(t, e, StartRacerRequest{
			Name:            "s65-p1003-stagger-incomplete",
			AccountIDs:      []string{"acc-s1", "acc-s2"},
			StaggerAccounts: boolPtr(true),
		})
		if got.Status != "succeeded" {
			t.Fatalf("期望任务胜出，实际=%s", got.Status)
		}
		mu.Lock()
		times := slices.Clone(acc1Times)
		mu.Unlock()
		if len(times) < 2 {
			t.Fatalf("acc-s1 应被二次派发，实际仅调用 %d 次", len(times))
		}
		if gap := times[1].Sub(times[0]); gap >= 60*time.Second {
			t.Fatalf("P1-003 复现：WebRound.Incomplete 未在 finishAccount 清零，导致错峰冻结账号长达 %v！", gap)
		}
	})
}

// TestS65_P1_004_ProxyIdleDoesNotSwallowSameRoundRateLimit 验证 P1-004（S64-A1-04）：
// 同账号多区域并发中，一路先返回 ErrCLIProxyIdle（仅禁本轮热切），另一路返回 429 限流时，
// 绝不可被 roundBlockedAccounts 复用吞掉，必须正常落库冷却并记录 rate_limited。
func TestS65_P1_004_ProxyIdleDoesNotSwallowSameRoundRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var roundCalls atomic.Int32
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{Kind: "cli", Owner: "owner-" + q.AccountID}, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			n := roundCalls.Add(1)
			switch n {
			case 1:
				return nil, colab.ErrCLIProxyIdle
			case 2:
				time.Sleep(25 * time.Millisecond)
				return nil, &RateLimitError{StatusCode: 429, CooldownSeconds: 90, Message: "HTTP 429 限流"}
			default:
				return autoCard("acc-s1", "ep-p1004-win"), nil
			}
		}
		reg := &s65StubRegionProvider{slots: []RegionExitSlot{
			{RegionCode: "US", RegionLabel: "美国", Candidates: []RegionCandidate{{NodeID: "n-us", NodeName: "美国节点", RegionCode: "US", RegionLabel: "美国"}}},
			{RegionCode: "JP", RegionLabel: "日本", Candidates: []RegionCandidate{{NodeID: "n-jp", NodeName: "日本节点", RegionCode: "JP", RegionLabel: "日本"}}},
		}}
		e := newRacerTestEnv(t, a, reg)
		seedStaggerCLIAccounts(t, e, "acc-s1")
		got := autoRun(t, e, StartRacerRequest{
			Name:                   "s65-p1004-rate-limit-not-swallowed",
			AccountIDs:             []string{"acc-s1"},
			MultiRegionEnabled:     true,
			IncludeDirectRegion:    boolPtr(false),
			RegionCodes:            []string{"US", "JP"},
			RegionProbeConcurrency: 2,
			IntervalSeconds:        2,
		})
		if got.Status != "succeeded" {
			t.Fatalf("期望任务最终胜出，实际=%s", got.Status)
		}
		if got.CooldownSkips < 1 {
			t.Fatalf("P1-004 复现：同轮 ErrCLIProxyIdle 吞掉了另一路的 429 限流！CooldownSkips=%d", got.CooldownSkips)
		}
		hasRL := slices.ContainsFunc(got.Logs, func(l RacerLogEntry) bool { return l.Type == "rate_limited" })
		if !hasRL {
			t.Fatalf("P1-004 复现：任务日志缺失 rate_limited 事件！")
		}
	})
}

// TestS65_P1_005_DeferredProxyIdleHandlesWinnerAndDowngradeReap 验证 P1-005（S64-A1-05）：
// 1）同号双出口一路 ErrCLIProxyIdle、另一路抢到达标胜卡时，绝不可对胜卡账号误写 Isolated=true 污损检查点或发 account_isolated；
// 2）同号双出口一路 ErrCLIProxyIdle、另一路降级卡进入异步 reap 释卡时，须待 reap 完成后复判，确认释卡成功不误冻结 94 秒。
func TestS65_P1_005_DeferredProxyIdleHandlesWinnerAndDowngradeReap(t *testing.T) {
	t.Run("一路断流核清且同号另一路胜出不污损胜卡隔离态", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			bothClaimed := make(chan struct{})
			var claimed atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				return ReviewSnapshot{Kind: "cli", Owner: "owner-" + q.AccountID}, nil
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				seq := claimed.Add(1)
				name := "sess-win"
				if seq == 1 {
					name = "sess-idle"
				}
				if r.OnReviewClaim != nil {
					_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: name, Accelerator: "G4"})
				}
				if seq == 2 {
					close(bothClaimed)
				} else {
					<-bothClaimed
				}
				if seq == 1 {
					// 闭合自身线索并早于胜卡返回 ErrCLIProxyIdle（此时胜卡线索仍在 open claims 中）
					if r.OnReviewClaim != nil {
						_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: name, Accelerator: "G4", Resolved: true})
					}
					return nil, colab.ErrCLIProxyIdle
				}
				time.Sleep(30 * time.Millisecond)
				if r.OnReviewClaim != nil {
					_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: name, Endpoint: "ep-p1005-win", Accelerator: "G4"})
				}
				return autoCard("acc-s1", "ep-p1005-win"), nil
			}
			reg := &s65StubRegionProvider{slots: []RegionExitSlot{
				{RegionCode: "US", RegionLabel: "美国", Candidates: []RegionCandidate{{NodeID: "n-us", NodeName: "美国节点", RegionCode: "US", RegionLabel: "美国"}}},
				{RegionCode: "JP", RegionLabel: "日本", Candidates: []RegionCandidate{{NodeID: "n-jp", NodeName: "日本节点", RegionCode: "JP", RegionLabel: "日本"}}},
			}}
			e := newRacerTestEnv(t, a, reg)
			seedStaggerCLIAccounts(t, e, "acc-s1")
			got := autoRun(t, e, StartRacerRequest{
				Name:                   "s65-p1005-winner-clean",
				AccountIDs:             []string{"acc-s1"},
				MultiRegionEnabled:     true,
				IncludeDirectRegion:    boolPtr(false),
				RegionCodes:            []string{"US", "JP"},
				RegionProbeConcurrency: 2,
				IntervalSeconds:        2,
			})
			if got.Status != "succeeded" {
				t.Fatalf("期望任务胜出，实际=%s", got.Status)
			}
			hasIsolatedLog := slices.ContainsFunc(got.Logs, func(l RacerLogEntry) bool {
				return l.Type == "account_isolated" && l.AccountID == "acc-s1"
			})
			if hasIsolatedLog {
				t.Fatalf("P1-005 复现：胜卡账号被 deferredProxyIdle 误发 account_isolated！")
			}
			var reviewRaw string
			if err := e.store.Reader().QueryRowContext(t.Context(), `SELECT COALESCE(review_json,'') FROM racer_tasks WHERE id=?`, got.ID).Scan(&reviewRaw); err != nil {
				t.Fatal(err)
			}
			var cp reviewCheckpoint
			if reviewRaw != "" && json.Unmarshal([]byte(reviewRaw), &cp) == nil {
				if rec := cp.Accounts["acc-s1"]; rec != nil && rec.Isolated {
					t.Fatalf("P1-005 复现：胜卡账号 review_json 被写入脏 Isolated=true！")
				}
			}
		})
	})

	t.Run("一路断流核清且同号另一路降级卡异步释放时不误冻结94秒", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			bothClaimed := make(chan struct{})
			var calls atomic.Int32
			var round2At time.Time
			var round1At time.Time
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				return ReviewSnapshot{Kind: "cli", Owner: "owner-" + q.AccountID}, nil
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				seq := calls.Add(1)
				if seq <= 2 {
					name := "sess-dg-2"
					if seq == 1 {
						round1At = time.Now()
						name = "sess-dg-1"
					}
					if r.OnReviewClaim != nil {
						_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: name, Accelerator: "A100"})
					}
					if seq == 2 {
						close(bothClaimed)
					} else {
						<-bothClaimed
					}
					if seq == 1 {
						if r.OnReviewClaim != nil {
							_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: name, Accelerator: "A100", Resolved: true})
						}
						return nil, colab.ErrCLIProxyIdle
					}
					time.Sleep(20 * time.Millisecond)
					if r.OnReviewClaim != nil {
						_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: name, Endpoint: "ep-dg-t4", Accelerator: "T4"})
					}
					// 返回低显存 T4 触发降级异步 reap
					c := autoCard("acc-s1", "ep-dg-t4")
					c.GPUType = "T4-16GB"
					c.VRAMTotalGB = 16
					c.VerifiedVRAMGB = 16
					return c, nil
				}
				round2At = time.Now()
				c := autoCard("acc-s1", "ep-a100-win")
				c.GPUType = "A100-80GB"
				c.VRAMTotalGB = 80
				c.VerifiedVRAMGB = 80
				return c, nil
			}
			a.stop = func(ReleaseRequest) (bool, error) {
				time.Sleep(50 * time.Millisecond)
				return true, nil
			}
			reg := &s65StubRegionProvider{slots: []RegionExitSlot{
				{RegionCode: "US", RegionLabel: "美国", Candidates: []RegionCandidate{{NodeID: "n-us", NodeName: "美国节点", RegionCode: "US", RegionLabel: "美国"}}},
				{RegionCode: "JP", RegionLabel: "日本", Candidates: []RegionCandidate{{NodeID: "n-jp", NodeName: "日本节点", RegionCode: "JP", RegionLabel: "日本"}}},
			}}
			e := newRacerTestEnv(t, a, reg)
			seedStaggerCLIAccounts(t, e, "acc-s1")
			got, err := e.svc.StartTask(t.Context(), StartRacerRequest{
				Name:                   "s65-p1005-downgrade-reap",
				AccountIDs:             []string{"acc-s1"},
				GPUPriority:            []string{"A100-80GB"},
				MinVRAMGB:              40,
				MultiRegionEnabled:     true,
				IncludeDirectRegion:    boolPtr(false),
				RegionCodes:            []string{"US", "JP"},
				RegionProbeConcurrency: 2,
				IntervalSeconds:        2,
				ExecuteSync:            true,
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != "succeeded" {
				t.Fatalf("期望任务胜出，实际=%s", got.Status)
			}
			if gap := round2At.Sub(round1At); gap >= 30*time.Second {
				t.Fatalf("P1-005 复现：降级卡异步 reap 导致账号被误隔离冻结长达 %v！", gap)
			}
		})
	})
}

// TestS65_P2_001_WaitForUpdateDoesNotSleepWhenReadyNonEmpty 验证 P2-001（S64-A1-06）。
func TestS65_P2_001_WaitForUpdateDoesNotSleepWhenReadyNonEmpty(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newRacerTestEnv(t, &autoAllocator{scriptedAllocator: &scriptedAllocator{}}, nil)
		c := newContinuousRun(t.Context(), e.svc, "t-p2001", "live", e.svc.eventSource)
		defer c.close()
		c.ready = append(c.ready, reviewOutcome{id: "acc-1", clear: true})
		start := time.Now()
		ok := c.wait(30 * time.Second)
		elapsed := time.Since(start)
		if !ok || elapsed >= time.Second {
			t.Fatalf("P2-001 复现：ready 非空时 wait 仍盲睡了 %v (ok=%v)", elapsed, ok)
		}
	})
}

// TestS65_P2_017_WebRoundFinishExcludesWinnerClaim 验证 P2-017（s64-a-5-02）。
func TestS65_P2_017_WebRoundFinishExcludesWinnerClaim(t *testing.T) {
	e := newRacerTestEnv(t, &autoAllocator{scriptedAllocator: &scriptedAllocator{}}, nil)
	c := newContinuousRun(t.Context(), e.svc, "t-p2017", "live", e.svc.eventSource)
	defer c.close()
	c.records["acc-1"] = &reviewRecord{
		PostCreateReview: true,
		Claims:           []ReviewClaim{{Kind: "cli", Name: "us", Endpoint: "ep-win"}},
	}
	w := &WebRound{}
	w.Incomplete("acc-1")
	winner := &winnerEntry{
		account: candidateAccount{id: "acc-1"},
		res:     autoCard("acc-1", "ep-win"),
	}
	w.finishWithWinner(c, winner)
	if c.records["acc-1"].Isolated {
		t.Fatalf("P2-017 复现：WebRound.finish 未排除胜卡自身线索，将胜卡账号误置 Isolated=true！")
	}
}

// TestS65_P2_003_WinnerAllocatedAtUsesAttemptStart 验证 P2-003（S64-A1-08）：
// 胜卡在慢回执期间（申请起点 T0 之后、回执到达 T0+5s 之前）若用户并发手动停卡写入 stopped_at=T0+2s，
// allocatedAt 必须回溯至申请起点 T0，使 persistWinnerNode 准确识别本轮停卡返回 errWinnerStopped，绝不复活死卡。
func TestS65_P2_003_WinnerAllocatedAtUsesAttemptStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		var e *racerTestEnv
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{Kind: "cli", Owner: "owner-" + q.AccountID}, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if calls.Add(1) == 1 {
				// 发起后 2 秒，模拟在慢回执窗内管理员手动停了该端点（verified_stopped=1, stopped_at=T0+2s）
				time.Sleep(2 * time.Second)
				stoppedAt := time.Now().UTC().Format(time.RFC3339)
				_, _ = e.store.SQL.ExecContext(context.Background(), `
					INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, status, colab_endpoint, mode, verified_stopped, stopped_at, last_heartbeat_at, created_at, updated_at)
					VALUES ('node-manual-stop', '已停旧卡', 'colab', 'acc-s1', 'G4-Blackwell', 96, 'stopped', 'ep-p2003-stopped', 'live', 1, ?, ?, ?, ?)
				`, stoppedAt, stoppedAt, stoppedAt, stoppedAt)
				time.Sleep(3 * time.Second)
				return autoCard("acc-s1", "ep-p2003-stopped"), nil
			}
			return autoCard("acc-s1", "ep-p2003-fresh-win"), nil
		}
		e = newRacerTestEnv(t, a, nil)
		seedStaggerCLIAccounts(t, e, "acc-s1")
		got := autoRun(t, e, StartRacerRequest{
			Name:            "s65-p2003-allocated-at",
			AccountIDs:      []string{"acc-s1"},
			IntervalSeconds: 2,
		})
		if got.Status != "succeeded" {
			t.Fatalf("期望放弃已停死卡后继续抢出新胜卡成功，实际=%s", got.Status)
		}
		if calls.Load() < 2 {
			t.Fatalf("P2-003 复现：慢回执期间已手停的卡因 allocatedAt 取回执到达时刻被误判为 72h 历史留痕复活入池！(calls=%d)", calls.Load())
		}
	})
}

// TestS65_P2_018_StaggerPreservesNextReadyAndSkipsPausedAccount 验证 P2-018（s64-a-5-03）。
func TestS65_P2_018_StaggerPreservesNextReadyAndSkipsPausedAccount(t *testing.T) {
	t.Run("跨错峰窗口继承单号nextReadyAt不击穿长轮询间隔", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var mu sync.Mutex
			starts := map[string][]time.Time{}
			finishes := map[string][]time.Time{}
			var total atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				return ReviewSnapshot{Kind: "cli", Owner: "owner-" + q.AccountID}, nil
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				mu.Lock()
				starts[r.AccountID] = append(starts[r.AccountID], time.Now())
				mu.Unlock()
				time.Sleep(3 * time.Second)
				if total.Add(1) >= 4 {
					return autoCard(r.AccountID, "ep-p2018-win"), nil
				}
				mu.Lock()
				finishes[r.AccountID] = append(finishes[r.AccountID], time.Now())
				mu.Unlock()
				return nil, colab.ErrNoCapacity
			}
			e := newRacerTestEnv(t, a, nil)
			e.svc.staggerPipelineWindow = 18 * time.Second
			seedStaggerCLIAccounts(t, e, "acc-s1", "acc-s2")
			got, err := e.svc.StartTask(t.Context(), StartRacerRequest{
				Name:            "s65-p2018-interval",
				AccountIDs:      []string{"acc-s1", "acc-s2"},
				GPUPriority:     []string{"T4-16GB"},
				IntervalSeconds: 60,
				StaggerAccounts: boolPtr(true),
				ExecuteSync:     true,
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != "succeeded" {
				t.Fatalf("期望任务胜出，实际=%s", got.Status)
			}
			mu.Lock()
			defer mu.Unlock()
			for _, id := range []string{"acc-s1", "acc-s2"} {
				if len(starts[id]) >= 2 && len(finishes[id]) >= 1 {
					gap := starts[id][1].Sub(finishes[id][0])
					if gap < 58*time.Second {
						t.Fatalf("P2-018 复现：账号 %s 跨窗口击穿 60s 轮询间隔！实际间隔=%v", id, gap)
					}
				}
			}
		})
	})

	t.Run("错峰窗口内停用账号立即停止后续波次派发", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var acc1Calls, acc2Calls atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				return ReviewSnapshot{Kind: "cli", Owner: "owner-" + q.AccountID}, nil
			}
			var e *racerTestEnv
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.AccountID == "acc-s1" {
					if acc1Calls.Add(1) == 1 {
						// 第 1 波结束后立即将 acc-s1 在库中改为 paused
						_, _ = e.store.SQL.ExecContext(context.Background(), `UPDATE accounts SET status='paused' WHERE id='acc-s1'`)
					}
					return nil, colab.ErrNoCapacity
				}
				if acc2Calls.Add(1) >= 3 {
					return autoCard("acc-s2", "ep-p2018-acc2-win"), nil
				}
				return nil, colab.ErrNoCapacity
			}
			e = newRacerTestEnv(t, a, nil)
			seedStaggerCLIAccounts(t, e, "acc-s1", "acc-s2")
			got := autoRun(t, e, StartRacerRequest{
				Name:            "s65-p2018-paused",
				AccountIDs:      []string{"acc-s1", "acc-s2"},
				IntervalSeconds: 2,
				StaggerAccounts: boolPtr(true),
			})
			if got.Status != "succeeded" {
				t.Fatalf("期望任务胜出，实际=%s", got.Status)
			}
			if acc1Calls.Load() > 1 {
				t.Fatalf("P2-018 复现：acc-s1 在错峰窗口内已停用(paused)，仍被继续派发了 %d 次！", acc1Calls.Load())
			}
		})
	})
}

// TestS65_P2_019_NoDirectRejectsDirectRegionAndFiltersSelfLoop 验证 P2-019（s64-a-5-04）。
func TestS65_P2_019_NoDirectRejectsDirectRegionAndFiltersSelfLoop(t *testing.T) {
	e := newRacerTestEnv(t, &autoAllocator{scriptedAllocator: &scriptedAllocator{}}, nil)
	seedStaggerCLIAccounts(t, e, "acc-s1")

	// 1) StartTask 禁止 include_direct_region=false 时传入 DIRECT
	_, err := e.svc.StartTask(t.Context(), StartRacerRequest{
		Name:                "s65-p2019-no-direct",
		AccountIDs:          []string{"acc-s1"},
		MultiRegionEnabled:  true,
		IncludeDirectRegion: boolPtr(false),
		RegionCodes:         []string{"DIRECT"},
		MaxAttempts:         1,
	}, "admin")
	if !errors.Is(err, ErrInvalidRacerInput) {
		t.Fatalf("P2-019 复现：include_direct_region=false 且 region_codes=[DIRECT] 未拒绝，err=%v", err)
	}

	// 2) resolveRegionSlotsFallback 不得在 includeDirect=false 时把 DIRECT 翻转为直连
	if slots := e.svc.resolveRegionSlotsFallback(t.Context(), []string{"DIRECT"}, false); len(slots) != 0 {
		t.Fatalf("P2-019 复现：resolveRegionSlotsFallback 在 includeDirect=false 时仍返回了直连槽位：%d", len(slots))
	}

	// 3) filterSelfLoopSlots 只要槽位集合实际包含 DIRECT 槽就必须去重自环代理
	seLoop := RegionExitSlot{
		RegionCode:  "SE",
		RegionLabel: "瑞典",
		Candidates:  []RegionCandidate{{NodeID: "se-loop", NodeName: "瑞典自环", RegionCode: "SE", SelfLoop: true}},
	}
	directSlot := RegionExitSlot{
		RegionCode:  "DIRECT",
		RegionLabel: "本机直连",
		IsDirect:    true,
		Candidates:  []RegionCandidate{{NodeID: "direct", NodeName: "本机直连", RegionCode: "DIRECT", IsDirect: true}},
	}
	filtered, skipped, _ := filterSelfLoopSlots([]RegionExitSlot{seLoop, directSlot}, false)
	if len(filtered) != 1 || !filtered[0].IsDirect || len(skipped) != 1 {
		t.Fatalf("P2-019 复现：槽位含 DIRECT 时 filterSelfLoopSlots 未剔除自环节点：filtered=%d skipped=%v", len(filtered), skipped)
	}
}

func s65WaitTaskDone(t *testing.T, svc *Service, id string) RacerTaskOut {
	t.Helper()
	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		got, err := svc.GetTask(t.Context(), id)
		if err == nil && got.FinishedAt != nil {
			return got
		}
		time.Sleep(50 * time.Millisecond)
	}
	got, _ := svc.GetTask(t.Context(), id)
	return got
}

type s65StubRegionProvider struct {
	slots []RegionExitSlot
}

func (p *s65StubRegionProvider) PickRegionDialer(context.Context, string) (DialFunc, *RegionCandidate, error) {
	return nil, nil, errors.New("unused")
}

func (p *s65StubRegionProvider) ResolveRegionSlots(_ context.Context, regionCodes []string, includeDirect bool) ([]RegionExitSlot, error) {
	var out []RegionExitSlot
	for _, sl := range p.slots {
		if len(regionCodes) == 0 || slices.Contains(regionCodes, sl.RegionCode) {
			out = append(out, sl)
		}
	}
	if includeDirect {
		out = append(out, RegionExitSlot{
			RegionCode:  "DIRECT",
			RegionLabel: "本机直连",
			IsDirect:    true,
			Candidates:  []RegionCandidate{{NodeID: "direct", NodeName: "本机直连", RegionCode: "DIRECT", IsDirect: true}},
		})
	}
	return out, nil
}
