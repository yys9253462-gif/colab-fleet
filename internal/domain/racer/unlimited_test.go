package racer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type autoAllocator struct {
	*scriptedAllocator
	read func(ReviewRequest) (ReviewSnapshot, error)
	stop func(ReleaseRequest) (bool, error)
}

func (a *autoAllocator) ReviewAllocation(_ context.Context, q ReviewRequest) (ReviewSnapshot, error) {
	if a.read != nil {
		return a.read(q)
	}
	return ReviewSnapshot{Kind: "cli"}, nil
}
func (a *autoAllocator) Release(ctx context.Context, q ReleaseRequest) (bool, error) {
	ok, err := a.scriptedAllocator.Release(ctx, q)
	if a.stop != nil {
		return a.stop(q)
	}
	return ok, err
}
func autoCard(id, ep string) *AllocateResult {
	return &AllocateResult{Mode: "live", AccountID: id, RuntimeID: ep, ColabEndpoint: ep, GPUType: "T4-16GB", VerifiedVRAMGB: 16, VRAMTotalGB: 16, CUPerHour: 1.96}
}
func autoRun(t *testing.T, e *racerTestEnv, r StartRacerRequest) RacerTaskOut {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Minute)
	defer cancel()
	r.ExecuteSync = true
	r.IntervalSeconds = 1
	r.GPUPriority = []string{"T4-16GB"}
	task, err := e.svc.StartTask(ctx, r, "test")
	if err != nil {
		t.Fatal(err)
	}
	return task
}
func TestUnlimitedReviewRecovery(t *testing.T) {
	for _, kind := range []string{"稳定无卡", "迟到胜者", "两账号", "待核对时手动停止", "迟到降级卡"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
				env := newRacerTestEnv(t, a, nil)
				ids := []string{"acc-r1"}
				if kind == "两账号" {
					registerTestCLIAccount(t, env, "second")
					ids = append(ids, "second")
				}
				var calls, checks atomic.Int32
				var once sync.Once
				reported := make(chan struct{})
				start := time.Now()
				a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
					if r.AccountID == "second" {
						<-reported
						select {
						case <-ctx.Done():
							return nil, ctx.Err()
						case <-time.After(2 * time.Second):
							return autoCard("second", "other"), nil
						}
					}
					n := calls.Add(1)
					if n == 1 {
						if r.OnReviewClaim != nil {
							if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "mine", Accelerator: "T4"}); err != nil {
								return nil, err
							}
						}
						once.Do(func() { close(reported) })
						return nil, colab.ErrRuntimeCleanupUnconfirmed
					}
					if kind == "稳定无卡" && n == 2 {
						if time.Since(start) < 60*time.Second {
							t.Error("未等待连续复核")
						}
						return nil, colab.ErrNoCapacity
					}
					return autoCard("acc-r1", "normal"), nil
				}
				a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
					res := ReviewSnapshot{Kind: "cli"}
					if q.Baseline != nil && q.AccountID == "acc-r1" && calls.Load() > 0 {
						n := checks.Add(1)
						if kind == "待核对时手动停止" || kind == "两账号" {
							res.Uncertain = true
						}
						if (kind == "迟到胜者" || kind == "迟到降级卡") && n == 2 {
							card := autoCard(q.AccountID, "late")
							if kind == "迟到降级卡" {
								card.GPUType = "L4-24GB"
							}
							res.Endpoints = []string{"late"}
							res.Owned = []*AllocateResult{card}
							res.Rate = 2
						}
					}
					return res, nil
				}
				if kind == "待核对时手动停止" {
					row, err := env.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: ids, GPUPriority: []string{"T4-16GB"}}, "test")
					if err != nil {
						t.Fatal(err)
					}
					time.Sleep(125 * time.Second)
					synctest.Wait()
					state, err := env.svc.GetTask(t.Context(), row.ID)
					if err != nil || state.Status != "running" || calls.Load() != 1 || !hasDrainEvent(state.Logs, "review_alert") || !hasDrainEvent(state.Logs, "round_waiting") {
						t.Errorf("未持续隔离：状态 %s，申请 %d，核对 %d", state.Status, calls.Load(), checks.Load())
					}
					_, err = env.svc.StopTask(t.Context(), row.ID, "test")
					if err != nil {
						t.Fatal(err)
					}
					env.svc.tasksWG.Wait()
					state, _ = env.svc.GetTask(t.Context(), row.ID)
					if state.Status != "cancelled" || state.FinishedAt == nil {
						t.Error("未响应手动停止")
					}
					return
				}
				task := autoRun(t, env, StartRacerRequest{AccountIDs: ids})
				if task.Status != "succeeded" {
					t.Fatalf("未自动恢复，状态 %s，申请 %d，核对 %d", task.Status, calls.Load(), checks.Load())
				}
				if kind == "稳定无卡" && (calls.Load() != 3 || checks.Load() < 3 || !hasDrainEvent(task.Logs, "account_resumed")) {
					t.Error("无分配后未恢复到第三次申请")
				}
				if kind == "迟到胜者" && (calls.Load() != 1 || len(a.releasedSnapshot()) != 0) {
					t.Error("误释放迟到的合格卡")
				}
				if kind == "两账号" && (task.WinnerAccountID == nil || *task.WinnerAccountID != "second" || !hasDrainEvent(task.Logs, "release_unconfirmed")) {
					t.Error("另一账号未正常胜出")
				}
				if kind == "迟到降级卡" {
					rel := a.releasedSnapshot()
					if len(rel) != 1 || !rel[0].EnforceDoubleCheck || !rel[0].Reviewed {
						t.Fatal("迟到降级卡未双重核对")
					}
				}
			})
		})
	}
}

func TestUnlimitedRecoverablePaths(t *testing.T) {
	for _, kind := range []string{"账号暂停", "代理全部熔断", "数据库暂不可用", "未知卡型", "显存缺失", "入池失败", "入池失败后释放未确认", "认证失败", "账单异常"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var n atomic.Int32
				a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
				slots := &fakeMultiRegionProvider{slots: []RegionExitSlot{{RegionCode: "JP", Candidates: []RegionCandidate{{NodeID: "jp", RegionCode: "JP"}}}}}
				e := newRacerTestEnv(t, a, slots)
				sql := func(query string) {
					if _, err := e.store.SQL.Exec(query); err != nil {
						t.Error(err)
					}
				}
				start := time.Now()
				a.stop = func(q ReleaseRequest) (bool, error) {
					if strings.HasPrefix(kind, "入池失败") {
						sql("DROP TRIGGER block_first")
					}
					if kind == "入池失败后释放未确认" {
						return false, errors.New("无回执")
					}
					return true, nil
				}
				a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
					attempt := n.Add(1)
					card := autoCard(r.AccountID, fmt.Sprintf("ep%d", attempt))
					if attempt == 1 {
						switch kind {
						case "账号暂停":
							sql("UPDATE accounts SET status='paused'")
							time.AfterFunc(12*time.Second, func() { sql("UPDATE accounts SET status='active'") })
							return nil, colab.ErrNoCapacity
						case "代理全部熔断":
							return nil, &ProxyRouteError{Message: "暂时不可达"}
						case "数据库暂不可用":
							sql("ALTER TABLE accounts RENAME TO accounts_wait")
							time.AfterFunc(8*time.Second, func() { sql("ALTER TABLE accounts_wait RENAME TO accounts") })
							return nil, colab.ErrNoCapacity
						case "未知卡型":
							card.GPUType = ""
						case "显存缺失":
							card.GPUType = "A100"
							card.VerifiedVRAMGB = 0
						case "入池失败", "入池失败后释放未确认":
							sql("CREATE TRIGGER block_first BEFORE INSERT ON pool_nodes BEGIN SELECT RAISE(ABORT,'fixture'); END")
						case "认证失败":
							return nil, colab.ErrAuth
						case "账单异常":
							return nil, colab.ErrBillingRestricted
						}
					}
					return card, nil
				}
				direct := false
				task := autoRun(t, e, StartRacerRequest{MultiRegionEnabled: true, IncludeDirectRegion: &direct, RegionCodes: []string{"JP"}})
				if task.Status != "succeeded" || n.Load() != 2 {
					t.Fatalf("预期恢复并成功，实际 %s，申请 %d 次", task.Status, n.Load())
				}
				if kind == "认证失败" || kind == "账单异常" {
					if time.Since(start) < 10*time.Minute || !hasDrainEvent(task.Logs, "racer_wait_alert") {
						t.Errorf("未冷却或未告警，间隔 %v", time.Since(start))
					}
				}
				if (kind == "未知卡型" || kind == "显存缺失") && (time.Since(start) < 30*time.Second || len(a.releasedSnapshot()) != 1) {
					t.Error("应先退卡并冷却")
				}
				if strings.HasPrefix(kind, "入池失败") && (len(a.releasedSnapshot()) != 1 || !hasDrainEvent(task.Logs, "winner_retry")) {
					t.Error("未重试入池或未退卡")
				}
				if kind == "入池失败后释放未确认" && time.Since(start) < 60*time.Second {
					t.Error("未核对释放就再次申请")
				}
				if !hasDrainEvent(task.Logs, "round_waiting") && !strings.HasPrefix(kind, "入池失败") {
					t.Error("缺少等待原因")
				}
			})
		})
	}
}

func TestUnlimitedOtherWinnerReapsVerifiedPeer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		registerTestCLIAccount(t, e, "other")
		gate := make(chan struct{})
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.AccountID == "other" {
				<-gate
				time.Sleep(2 * time.Second)
				return autoCard("other", "win"), nil
			}
			if r.OnReviewClaim != nil {
				if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "late", Accelerator: "T4"}); err != nil {
					return nil, err
				}
			}
			close(gate)
			return nil, colab.ErrRuntimeCleanupUnconfirmed
		}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			snapshot := ReviewSnapshot{Kind: "cli"}
			if len(q.Claims) > 0 {
				c := q.Claims[0]
				c.Endpoint = "late-ep"
				card := autoCard(q.AccountID, c.Endpoint)
				card.ManagedCLI, card.CLISessionName = true, c.Name
				snapshot.Endpoints = []string{c.Endpoint}
				snapshot.Owned = []*AllocateResult{card}
				snapshot.BoundClaims = []ReviewClaim{c}
			}
			return snapshot, nil
		}
		task := autoRun(t, e, StartRacerRequest{AccountIDs: []string{"acc-r1", "other"}})
		rel := a.releasedSnapshot()
		if task.Status != "succeeded" || task.ReleasedDuplicatesCount != 1 || len(rel) != 1 || rel[0].ColabEndpoint != "late-ep" || !rel[0].Reviewed {
			t.Errorf("另一账号胜出后未回收迟到卡，结果 %s，释放 %d，核销 %d", task.Status, len(rel), task.ReleasedDuplicatesCount)
		}
	})
}

func TestWaitingAlertSurvivesTaskRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			_, err := e.store.SQL.Exec("UPDATE accounts SET status='paused'")
			if err != nil {
				t.Error(err)
			}
			return nil, colab.ErrNoCapacity
		}
		row, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}, IntervalSeconds: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Second)
		synctest.Wait()
		e.svc.Shutdown()
		next := NewService(e.store, e.svc.vault, e.memBus, core.ModeLive, a, nil)
		defer next.Shutdown()
		if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		state, err := next.GetTask(t.Context(), row.ID)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, ev := range state.Logs {
			if ev.Type == "racer_wait_alert" && strings.Contains(ev.Message, "等待可用账号") {
				n++
			}
		}
		if n != 1 {
			t.Errorf("重启前后不到一小时，不可用账号重要告警 %d 次", n)
		}
		_, _ = next.StopTask(t.Context(), row.ID, "test")
		next.tasksWG.Wait()
	})
}
func TestRepeatedUnknownGPUQuarantinesOnlyAfterThree(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		var calls atomic.Int32
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			n := calls.Add(1)
			c := autoCard(r.AccountID, fmt.Sprintf("ep%d", n))
			if n <= 3 {
				c.GPUType = "A100"
				c.VerifiedVRAMGB = 0
			}
			return c, nil
		}
		got := autoRun(t, e, StartRacerRequest{})
		if got.Status != "succeeded" || calls.Load() != 4 || len(a.releasedSnapshot()) != 3 {
			t.Fatal("未安全回收并恢复申请")
		}
		n := 0
		for _, ev := range got.Logs {
			if ev.Type == "review_alert" {
				n++
				if ev.Attempt != 3 || !strings.Contains(ev.Message, "显存") {
					t.Errorf("错误隔离时机 %d", ev.Attempt)
				}
			}
		}
		if n != 1 {
			t.Errorf("连续三次异常后预期一次重要告警，实际 %d", n)
		}
	})
}

func TestUpgradeRequestFencesNextCreate(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	owner := e.svc.eventSource
	_, err := e.store.SQL.Exec("INSERT INTO racer_tasks(id,name,status,owner_id,mode,created_at) VALUES('pause','pause','running',?,'live','2026-01-01')", owner)
	if err != nil {
		t.Fatal(err)
	}
	c := newContinuousRun(t.Context(), e.svc, "pause", "live", owner)
	defer c.close()
	first := ReviewClaim{Kind: "cli", Name: "first", Accelerator: "T4"}
	if err := c.claim("acc-r1", first); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.Exec("UPDATE racer_tasks SET suspend_requested=? WHERE id='pause'", time.Now().Unix()+300); err != nil {
		t.Fatal(err)
	}
	first.Endpoint = "owned"
	if err := c.claim("acc-r1", first); err != nil {
		t.Errorf("收尾回执仍应允许保存 %v", err)
	}
	if err := c.claim("acc-r1", ReviewClaim{Kind: "cli", Name: "blocked", Accelerator: "G4"}); err == nil {
		t.Error("升级请求发出后仍允许创建新实例")
	}
}
