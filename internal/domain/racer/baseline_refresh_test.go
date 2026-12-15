package racer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestR42RefreshBaselinePerRound(t *testing.T) {
	for _, name := range []string{"用户关闭会话", "保活释放池卡", "费率更新"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cloud := ReviewSnapshot{Kind: "cli", Owner: "same", Rate: 2, Endpoints: []string{"U"}}
				a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
				a.read = func(q ReviewRequest) (ReviewSnapshot, error) { return cloud, nil }
				e := newRacerTestEnv(t, a, nil)
				registerTestCLIAccount(t, e, "acc-r1")
				calls := 0
				a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
					calls++
					if r.ReviewBaseline == nil || !slices.Equal(r.ReviewBaseline.Endpoints, cloud.Endpoints) || r.ReviewBaseline.Rate != cloud.Rate {
						t.Errorf("第 %d 轮仍向 CLI 传递旧基线", calls)
					}
					if calls == 1 {
						if name == "保活释放池卡" {
							if _, err := e.store.SQL.Exec(insertOccupiedGPU, "live"); err != nil {
								t.Error(err)
							}
							if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET colab_endpoint='U',status='stopped',verified_stopped=1"); err != nil {
								t.Error(err)
							}
						}
						if name == "费率更新" {
							cloud.Rate = 1.5
						} else {
							cloud.Rate = 0
							cloud.Endpoints = nil
						}
						return nil, colab.ErrNoCapacity
					}
					return autoCard(r.AccountID, "won"), nil
				}
				if got := autoRun(t, e, StartRacerRequest{}); got.Status != "succeeded" || calls != 2 {
					t.Fatal(got.Status, calls)
				}
			})
		})
	}
}

func TestR42ReviewAllowsDisappearedBaseline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := ReviewSnapshot{Kind: "cli", Owner: "same", Rate: 4, Endpoints: []string{"U", "V"}}
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{Kind: "cli", Owner: "same", Rate: 2, Endpoints: []string{"V"}}, nil
		}}
		_, c := reviewFixture(t, a)
		c.records["acc-r1"] = &reviewRecord{Baseline: &base, Claims: []ReviewClaim{{Kind: "cli", Name: "pending"}}, Isolated: true}
		c.startReviews()
		time.Sleep(91 * time.Second)
		synctest.Wait()
		out := c.collect()
		if len(out) != 3 || !out[2].clear || !c.closeReview(out[2]) {
			t.Fatal("旧端点消失且连续三次稳定后仍被隔离")
		}
		for _, bad := range []ReviewSnapshot{
			{Owner: "same", Kind: "cli", Endpoints: []string{"unknown"}},
			{Owner: "same", Kind: "cli", Rate: 2},
			{Owner: "other", Kind: "cli"},
		} {
			if matchesBaseline(bad, &base) {
				t.Fatal("放过了无法归属的新端点、隐藏消费或账号变更")
			}
		}
	})
}

func TestR42StalePoolCannotBlockOrBypassCLI(t *testing.T) {
	for _, name := range []string{"云端已消失", "云端仍在", "清单异常", "仅剩消费"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
				a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
					snap := ReviewSnapshot{Owner: core.HashToken("r1@example.test"), Kind: "cli", Registered: []string{"gone"}}
					switch name {
					case "云端仍在":
						snap.Endpoints = []string{"gone"}
						snap.Rate = 1.96
					case "清单异常":
						return snap, errors.New("清单读取失败")
					case "仅剩消费":
						snap.Rate = 1.96
					}
					return snap, nil
				}
				e := newRacerTestEnv(t, a, nil)
				registerTestCLIAccount(t, e, "acc-r1")
				if _, err := e.store.SQL.Exec(insertOccupiedGPU, "live"); err != nil {
					t.Fatal(err)
				}
				if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET colab_endpoint='gone',account_owner_hash=?,created_at=?,last_heartbeat_at=? WHERE id='held-gpu'", core.HashToken("r1@example.test"), time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)); err != nil {
					t.Fatal(err)
				}
				var calls atomic.Int32
				a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
					calls.Add(1)
					if r.ReviewBaseline == nil || len(r.ReviewBaseline.Endpoints) > 0 {
						t.Error("派发基线不得包含已消失的池端点")
					}
					return autoCard(r.AccountID, "won"), nil
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				got, err := e.svc.StartTask(ctx, StartRacerRequest{GPUPriority: []string{"T4"}, AccountIDs: []string{"acc-r1"}, ExecuteSync: true}, "test")
				if name == "云端已消失" {
					if err != nil || got.Status != "succeeded" || calls.Load() != 1 {
						t.Fatalf("过期池行拦截派发，申请 %d 次，%v", calls.Load(), err)
					}
				} else if calls.Load() != 0 || !errors.Is(err, ErrTaskConflict) {
					t.Fatalf("在用或无法核实的卡不应启动，调用 %d，%v", calls.Load(), err)
				}
				var status string
				if err = e.store.Reader().QueryRow("SELECT status FROM pool_nodes WHERE id='held-gpu'").Scan(&status); err != nil || status != "running" {
					t.Fatal("过期行应留给显卡池对账")
				}
			})
		})
	}
}

func TestR42StopExplainsWinnerRetention(t *testing.T) {
	for _, id := range []string{"window", ""} {
		e, _ := reviewFixture(t, nil)
		if _, err := e.store.SQL.Exec(`UPDATE racer_tasks SET owner_heartbeat_at='2026-01-01',max_attempts=0,auto_keep_alive=1,review_json='{"Owned":{"AccountID":"acc-r1","Claim":{"Endpoint":"winner"}}}' WHERE id='window'`); err != nil {
			t.Fatal(err)
		}
		res, err := e.svc.StopTask(t.Context(), id, "test")
		if err != nil || res.StoppedCount != 1 || !strings.Contains(res.Message, "停止前已抢到的卡会入池。保活优先沿用显卡池的手动设置") {
			t.Errorf("缺少胜卡去向提示 %q %v", res.Message, err)
		}
	}
}

func TestR42PooledReleaseNotice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.AttemptIndex == 1 {
				card := autoCard(r.AccountID, "already")
				card.GPUType = "L4"
				return card, nil
			}
			return autoCard(r.AccountID, "won"), nil
		}
		a.stop = func(r ReleaseRequest) (bool, error) { return false, fmt.Errorf("释放拦截 %w", ErrInPool) }
		got := autoRun(t, e, StartRacerRequest{})
		for _, line := range got.Logs {
			if strings.Contains(line.Message, "该实例已由显卡池纳管，未停止") {
				return
			}
		}
		t.Fatal("缺少已纳管实例未停止的提示")
	})
}

// 整个六小时都由 synctest 推进，池对账不必先删除过期行才能恢复。
func TestR42SixHoursOfChangingInventory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		registerTestCLIAccount(t, e, "acc-r1")
		started := time.Now()
		var calls, charged, reads atomic.Int32
		var isolated time.Time
		var cloud ReviewSnapshot
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			reads.Add(1)
			snap := ReviewSnapshot{Owner: core.HashToken("r1@example.test"), Kind: "cli"}
			hour := int(time.Since(started) / time.Hour)
			if hour == 1 || hour == 2 {
				snap.Endpoints = []string{"user"}
				snap.Rate = 1 + float64(hour)
				charged.Store(1)
			} else {
				charged.Store(0)
			}
			if hour >= 3 {
				snap.Registered = []string{"stale"}
			}
			cloud = snap
			return snap, nil
		}
		var phases [7]int
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			n := calls.Add(1)
			elapsed := time.Since(started)
			hour := int(elapsed / time.Hour)
			if hour > 6 {
				t.Error("迟迟不能派发")
				return autoCard(r.AccountID, "late"), nil
			}
			phases[hour]++
			if r.ReviewBaseline == nil || !slices.Equal(r.ReviewBaseline.Endpoints, cloud.Endpoints) || r.ReviewBaseline.Rate != cloud.Rate || (hour == 1 && len(cloud.Endpoints) != 1) {
				if phases[hour] == 1 {
					t.Errorf("第 %d 小时没有刷新申请前基线", hour)
				}
				return nil, colab.ErrNoCapacity
			}
			if n == 5 {
				isolated = time.Now()
				if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "flaky-route"}); err != nil {
					t.Error(err)
				}
				return nil, colab.ErrRuntimeCleanupUnconfirmed
			}
			if n == 6 && time.Since(isolated) < 90*time.Second {
				t.Error("代理回执未核实就又申请")
			}
			if hour == 3 && phases[3] == 1 {
				if _, err := e.store.SQL.Exec(insertOccupiedGPU, "live"); err != nil {
					t.Error(err)
				}
				if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET colab_endpoint='stale',account_owner_hash=?,created_at=?,last_heartbeat_at=? WHERE id='held-gpu'", core.HashToken("r1@example.test"), time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)); err != nil {
					t.Error(err)
				}
			}
			if hour == 4 && phases[4] == 1 {
				if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET status='stopped',verified_stopped=1 WHERE id='held-gpu'"); err != nil {
					t.Error(err)
				}
			}
			if elapsed < 6*time.Hour {
				return nil, colab.ErrNoCapacity
			}
			if charged.Add(1) != 1 {
				t.Error("重复计费")
			}
			return autoCard(r.AccountID, "last"), nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Hour+12*time.Minute)
		defer cancel()
		got, err := e.svc.StartTask(ctx, StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4"}, ExecuteSync: true, IntervalSeconds: 300}, "test")
		if err != nil || got.Status != "succeeded" || charged.Load() != 1 || !hasDrainEvent(got.Logs, "account_resumed") {
			t.Fatalf("长时间抢卡未稳定恢复，状态 %s 派发 %d 清单 %d 分时 %v 错误 %v", got.Status, calls.Load(), reads.Load(), phases, err)
		}
		for _, n := range phases[:6] {
			if n < 5 {
				t.Fatalf("派发中断 %v", phases)
			}
		}
		t.Logf("6小时各时段派发 %v，最终计费 %d 张", phases, charged.Load())
	})
}
