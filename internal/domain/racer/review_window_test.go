package racer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func reviewFixture(t *testing.T, a RuntimeAllocator) (*racerTestEnv, *continuousRun) {
	t.Helper()
	e := newRacerTestEnv(t, a, nil)
	_, err := e.store.SQL.Exec("INSERT INTO racer_tasks(id,name,status,mode,owner_id,created_at) VALUES('window','test','running','live',?,?)", e.svc.eventSource, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	c := newContinuousRun(t.Context(), e.svc, "window", "live", e.svc.eventSource)
	t.Cleanup(c.close)
	return e, c
}

func TestNonemptyInventoryBecomesBaseline(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
		return ReviewSnapshot{Kind: "cli", Owner: "identity", Endpoints: []string{"old"}, Rate: 1.96}, nil
	}}
	_, c := reviewFixture(t, a)
	if err := c.prepare(t.Context(), "acc-r1"); err != nil {
		t.Fatal("已有会话无法作为基线", err)
	}
	base := c.request("acc-r1").Baseline
	if base == nil || base.Rate != 1.96 || !slices.Equal(base.Endpoints, []string{"old"}) {
		t.Fatal("未保存完整基线")
	}
}

func TestNonemptyBaselineStabilizesAfterNinetySeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := ReviewSnapshot{Kind: "cli", Owner: "identity", Endpoints: []string{"prior"}, Rate: 2}
		var reads []time.Duration
		start := time.Now()
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			reads = append(reads, time.Since(start))
			return base, nil
		}}
		_, c := reviewFixture(t, a)
		c.records["acc-r1"] = &reviewRecord{Isolated: true, Baseline: &base, Claims: []ReviewClaim{{Kind: "cli", Name: "pending"}}}
		c.startReviews()
		time.Sleep(92 * time.Second)
		synctest.Wait()
		outcomes := c.collect()
		if len(outcomes) != 3 || !outcomes[2].clear || reads[0] < 30*time.Second || reads[2] < 90*time.Second {
			t.Fatalf("与基线相同仍未按时解除隔离，读取时刻 %v", reads)
		}
	})
}

func TestNoDispatchBeforeNinetySeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		first := time.Now()
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.AttemptIndex == 1 {
				first = time.Now()
				if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "uncertain"}); err != nil {
					return nil, err
				}
				return nil, colab.ErrRuntimeCleanupUnconfirmed
			}
			if d := time.Since(first); d < 90*time.Second {
				t.Errorf("仅等待 %v 就再次派发", d)
			}
			return autoCard(r.AccountID, "new"), nil
		}
		if got := autoRun(t, e, StartRacerRequest{}); got.Status != "succeeded" {
			t.Fatal(got.Status)
		}
	})
}

func TestClaimAdmissionFailuresDoNotImplyCreation(t *testing.T) {
	for _, reason := range []string{"挂起", "写库忙"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e, c := reviewFixture(t, nil)
				if reason == "挂起" {
					_, err := e.store.SQL.Exec("UPDATE racer_tasks SET suspend_requested=? WHERE id='window'", time.Now().Unix()+90)
					if err != nil {
						t.Fatal(err)
					}
				} else {
					_, err := e.store.SQL.Exec("CREATE TRIGGER busy_claim BEFORE UPDATE OF review_json ON racer_tasks BEGIN SELECT RAISE(ABORT,'SQLITE_BUSY'); END")
					if err != nil {
						t.Fatal(err)
					}
					time.AfterFunc(800*time.Millisecond, func() { _, _ = e.store.SQL.Exec("DROP TRIGGER busy_claim") })
				}
				err := c.claim("acc-r1", ReviewClaim{Kind: "cli", Name: "new"})
				if errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
					t.Fatalf("尚未申请就报待核对 %v", err)
				}
				if reason == "挂起" && (err == nil || !strings.Contains(err.Error(), "挂起") || len(c.record("acc-r1").Claims) > 0) {
					t.Fatal("挂起后仍允许创建")
				}
				if reason == "写库忙" && (err != nil || len(c.record("acc-r1").Claims) != 1) {
					t.Errorf("忙碌恢复后未写入 %v", err)
				}
			})
		})
	}
}

func TestReviewWindowProtectsRegisteredCard(t *testing.T) {
	for _, kind := range []string{"node-orphan", "node-adopt"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
				env := newRacerTestEnv(t, a, nil)
				var attempts, reads atomic.Int32
				a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
					if attempts.Add(1) == 1 {
						if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "old", Accelerator: "T4"}); err != nil {
							return nil, err
						}
						_, err := env.store.SQL.Exec("INSERT INTO pool_nodes(id,name,account_id,source_type,status,colab_endpoint,gpu_type,mode,created_at,updated_at,last_heartbeat_at) VALUES(?, '原有卡','acc-r1','colab','running','manual','T4','live','','','')", kind)
						if err != nil {
							t.Error(err)
						}
						return nil, colab.ErrRuntimeCleanupUnconfirmed
					}
					return autoCard(r.AccountID, "other"), nil
				}
				a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
					row := ReviewSnapshot{Kind: "cli"}
					if q.Baseline != nil && reads.Add(1) == 1 {
						card := autoCard(q.AccountID, "manual")
						if kind == "node-adopt" {
							card.GPUType = "L4-24GB"
						}
						row.Owned = []*AllocateResult{card}
						row.Endpoints = []string{"manual"}
						row.Rate = 1.96
					}
					return row, nil
				}
				tsk, err := env.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}, IntervalSeconds: 1}, "test")
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(50 * time.Second)
				synctest.Wait()
				got, err := env.svc.GetTask(t.Context(), tsk.ID)
				if err != nil || got.WinnerNodeID != nil || len(a.releasedSnapshot()) != 0 {
					t.Errorf("已登记实例被误认领或误释放，状态 %s，释放 %d 次", got.Status, len(a.releasedSnapshot()))
				}
				_, _ = env.svc.StopTask(t.Context(), tsk.ID, "test")
				env.svc.tasksWG.Wait()
			})
		})
	}
}

type slowMeasurement struct{ *autoAllocator }

func (p slowMeasurement) ReviewAllocation(ctx context.Context, q ReviewRequest) (ReviewSnapshot, error) {
	for _, d := range []time.Duration{24 * time.Second, 10 * time.Second} {
		if !sleepWithCancel(ctx, d) {
			return ReviewSnapshot{}, ctx.Err()
		}
	}
	return ReviewSnapshot{Kind: "cli"}, nil
}
func TestA100ReviewHasSeparateMeasurementBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, c := reviewFixture(t, slowMeasurement{&autoAllocator{scriptedAllocator: &scriptedAllocator{}}})
		if _, err := c.query(t.Context(), ReviewRequest{AccountID: "acc-r1"}); err != nil {
			t.Fatal("清单耗时24秒后，10秒实测未完成", err)
		}
	})
}

func TestA100ReviewKeepsCandidateUntilMeasured(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		env := newRacerTestEnv(t, a, nil)
		var checks, creates atomic.Int32
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			creates.Add(1)
			if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "owned", Accelerator: "A100"}); err != nil {
				return nil, err
			}
			return nil, colab.ErrRuntimeCleanupUnconfirmed
		}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			res := ReviewSnapshot{Kind: "cli"}
			if q.Baseline != nil {
				card := autoCard(q.AccountID, "late")
				card.GPUType = "A100"
				card.VerifiedVRAMGB = 0
				if checks.Add(1) >= 2 {
					card.GPUType = "A100-80GB"
					card.VerifiedVRAMGB = 79.16
				}
				res.Endpoints = []string{"late"}
				res.Owned = []*AllocateResult{card}
			}
			return res, nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		got, err := env.svc.StartTask(ctx, StartRacerRequest{GPUPriority: []string{"A100-80GB"}, ExecuteSync: true, IntervalSeconds: 1}, "test")
		if err != nil || got.Status != "succeeded" || creates.Load() != 1 || len(a.releasedSnapshot()) != 0 {
			t.Fatalf("实测失败就误退候选，状态 %s，创建 %d，释放 %d", got.Status, creates.Load(), len(a.releasedSnapshot()))
		}
	})
}

func stressRestartWithPoolCard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		env, c := reviewFixture(t, a)
		if _, err := env.store.SQL.Exec(insertOccupiedGPU, "live"); err != nil {
			t.Fatal(err)
		}
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{"acc-r1": {Baseline: &ReviewSnapshot{Kind: "cli"}, Isolated: true}}}
		raw, _ := json.Marshal(cp)
		if _, err := env.store.SQL.Exec("UPDATE racer_tasks SET max_attempts=0, review_json=? WHERE id='window'", string(raw)); err != nil {
			t.Fatal(err)
		}
		if err := c.restore(StartRacerRequest{ResumeFrom: &RacerTaskOut{ID: "window"}}); err != nil {
			t.Fatal(err)
		}
		if c.blocked("acc-r1") {
			t.Error("无未闭合线索的持卡账号重启后错误隔离")
		}
		var billed atomic.Int32
		billed.Store(1)
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			if billed.Load() == 1 {
				return ReviewSnapshot{Kind: "cli", Endpoints: []string{"held"}, Rate: 1.96}, nil
			}
			return ReviewSnapshot{Kind: "cli"}, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if billed.Add(1) != 1 {
				t.Error("重复计费")
			}
			return autoCard(r.AccountID, "new"), nil
		}
		if _, err := env.svc.RecoverInterruptedTasks(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(12 * time.Second)
		synctest.Wait()
		state, _ := env.svc.GetTask(t.Context(), "window")
		if hasDrainEvent(state.Logs, "review_alert") {
			t.Error("已有卡误发待核对告警")
		}
		if _, err := env.store.SQL.Exec("UPDATE pool_nodes SET status='stopped',verified_stopped=1"); err != nil {
			t.Fatal(err)
		}
		billed.Store(0)
		time.Sleep(76 * time.Second)
		synctest.Wait()
		got, err := env.svc.GetTask(t.Context(), "window")
		if err != nil || got.Status != "succeeded" || billed.Load() != 1 {
			t.Errorf("90秒内未恢复，状态 %s", got.Status)
		}
		_, _ = env.svc.StopTask(t.Context(), "window", "test")
		env.svc.tasksWG.Wait()
	})
}

func stressManualAfterStable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		var checks, creates atomic.Int32
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if creates.Add(1) == 1 {
				if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "expired", Accelerator: "T4"}); err != nil {
					return nil, err
				}
				return nil, colab.ErrRuntimeCleanupUnconfirmed
			}
			return autoCard(r.AccountID, "confirmed"), nil
		}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			s := ReviewSnapshot{Kind: "cli"}
			if q.Baseline != nil && checks.Add(1) > 3 && len(q.Claims) > 0 {
				s.Endpoints = []string{"manual"}
				s.Owned = []*AllocateResult{autoCard(q.AccountID, "manual")}
			}
			return s, nil
		}
		got := autoRun(t, e, StartRacerRequest{})
		if got.Status != "succeeded" || creates.Load() != 2 || len(a.releasedSnapshot()) != 0 {
			t.Errorf("旧线索认领了用户手开实例，真实申请次数 %d", creates.Load())
		}
		var raw string
		if err := e.store.Reader().QueryRow("SELECT review_json FROM racer_tasks WHERE id=?", got.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(raw, "expired") {
			t.Error("已闭合的线索仍在数据库")
		}
	})
}

func stressUnknownA100Backoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		var times []time.Time
		var billed atomic.Int32
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if billed.Add(1) != 1 {
				t.Error("未确认退卡就再次申请")
			}
			times = append(times, time.Now())
			card := autoCard(r.AccountID, fmt.Sprintf("gpu%d", len(times)))
			if len(times) <= 8 {
				card.GPUType = "A100"
				card.VerifiedVRAMGB = 0
			}
			return card, nil
		}
		a.stop = func(r ReleaseRequest) (bool, error) { billed.Add(-1); return true, nil }
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Hour)
		defer cancel()
		got, err := e.svc.StartTask(ctx, StartRacerRequest{GPUPriority: []string{"T4", "A100-80GB"}, ExecuteSync: true, IntervalSeconds: 1}, "test")
		if err != nil || got.Status != "succeeded" || len(times) != 9 || billed.Load() != 1 {
			t.Fatalf("未安全收尾 %v，%d 次", err, len(times))
		}
		for i := 1; i < len(times); i++ {
			diff := times[i].Sub(times[i-1])
			if diff < min(30*time.Second<<(i-1), 30*time.Minute) || diff > 31*time.Minute {
				t.Errorf("第 %d 次间隔异常 %v", i, diff)
			}
		}
		if !hasDrainEvent(got.Logs, "racer_wait_alert") {
			t.Error("首次异常未发出重要告警")
		}
	})
}

func TestRegisteredDuringReviewIsNotMissing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{Kind: "cli", Owner: "same", Endpoints: []string{"adopted"}, Registered: []string{"adopted"}, Rate: 1.96}, nil
		}}
		_, c := reviewFixture(t, a)
		c.records["acc-r1"] = &reviewRecord{Isolated: true, Baseline: &ReviewSnapshot{Kind: "cli", Owner: "same"}, Claims: []ReviewClaim{{Kind: "cli", Name: "old"}}}
		c.startReviews()
		time.Sleep(92 * time.Second)
		synctest.Wait()
		items := c.collect()
		if len(items) != 3 || !items[2].clear {
			t.Fatalf("新增已登记端点不能被当成未定位的付费实例，读数 %d", len(items))
		}
	})
}

func TestReviewClosesOnlyCoveredClaims(t *testing.T) {
	_, c := reviewFixture(t, nil)
	rec := c.record("acc-r1")
	rec.Isolated = true
	for i := 0; i < 512; i++ {
		rec.Claims = append(rec.Claims, ReviewClaim{Kind: "cli", Name: fmt.Sprintf("r%d", i)})
	}
	item := reviewOutcome{id: "acc-r1", covered: slices.Clone(rec.Claims), clear: true}
	rec.Claims[511].Endpoint = "arrived-after-check"
	if c.closeReview(item) || !rec.Isolated || len(rec.Claims) != 1 || rec.Claims[0].Endpoint == "" {
		t.Fatal("不能删除复核后才绑定端点的申请")
	}
	item.covered = slices.Clone(rec.Claims)
	if !c.closeReview(item) || len(rec.Claims) != 0 || c.claim(item.id, ReviewClaim{Kind: "cli", Name: "next"}) != nil {
		t.Fatal("旧记录占满容量后仍不能派发")
	}
}
func TestClaimFinishAfterUserStop(t *testing.T) {
	e, c := reviewFixture(t, nil)
	first := ReviewClaim{Kind: "cli", Name: "mine"}
	if err := c.claim("acc-r1", first); err != nil {
		t.Fatal(err)
	}
	original := c.request("acc-r1").Claims[0].ObservedAt
	if _, err := e.store.SQL.Exec("UPDATE racer_tasks SET status='cancelled' WHERE id='window'"); err != nil {
		t.Fatal(err)
	}
	c.stop()
	first.Endpoint = "owned"
	first.ObservedAt = time.Now().Add(time.Hour)
	if err := c.claim("acc-r1", first); err != nil {
		t.Fatal("收尾回执被取消", err)
	}
	if x := c.request("acc-r1").Claims[0]; x.Endpoint != "owned" || x.ObservedAt.IsZero() || !x.ObservedAt.Equal(original) {
		t.Fatal("收尾回执的端点或时间错误")
	}
}
