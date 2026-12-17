package racer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestR43PoolSkipsAllOccupiedCLIReads(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	e := newRacerTestEnv(t, a, nil)
	registerTestCLIAccount(t, e, "acc-r1")
	for i := 1; i <= 3; i++ {
		id := fmt.Sprintf("busy-%d", i)
		registerTestCLIAccount(t, e, id)
		if _, err := e.store.SQL.Exec(`INSERT INTO pool_nodes (id,name,source_type,account_id,gpu_type,status,mode,created_at,updated_at,last_heartbeat_at,colab_endpoint) VALUES(?,?,'colab',?,'G4','running','live','2025-01-01','2025-01-01','2025-01-01',?)`, id, id, id, "ep-"+id); err != nil {
			t.Fatal(err)
		}
	}
	var reads, allocated atomic.Int32
	a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
		if q.AccountID != "acc-r1" {
			reads.Add(1)
			return ReviewSnapshot{}, errors.New("不应打扰持卡账号")
		}
		return ReviewSnapshot{Kind: "cli", Owner: core.HashToken("r1@example.test")}, nil
	}
	a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		allocated.Add(1)
		if r.AccountID != "acc-r1" {
			t.Error("错误派发给持卡账号")
		}
		return autoCard(r.AccountID, "new"), nil
	}
	got := autoRun(t, e, StartRacerRequest{})
	if got.Status != "succeeded" || reads.Load() != 0 || allocated.Load() != 1 {
		t.Fatalf("持卡账号读取 %d 次，派发 %d 次，状态 %s", reads.Load(), allocated.Load(), got.Status)
	}
}

func TestR43VacancyReasonsAndIdentity(t *testing.T) {
	for _, kind := range []string{"云端仍有实例", "仍有消费", "清单为空但仍有消费", "官方报告的实例数超过清单", "读取失败", "90 秒", "账号换绑后旧邮箱可能仍有计费实例"} {
		t.Run(kind, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			e := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, e, "acc-r1")
			if _, err := e.store.SQL.Exec(insertOccupiedGPU, "live"); err != nil {
				t.Fatal(err)
			}
			stamp := "2025-01-01"
			if kind == "90 秒" {
				stamp = time.Now().UTC().Format(time.RFC3339)
			}
			if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET colab_endpoint='old',account_owner_hash=?,created_at=? WHERE id='held-gpu'", core.HashToken("r1@example.test"), stamp); err != nil {
				t.Fatal(err)
			}
			events, unsub := e.memBus.Subscribe(t.Context(), pool.TopicPoolEvents)
			defer unsub()
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				snap := ReviewSnapshot{Kind: "cli", Owner: core.HashToken("r1@example.test"), Registered: []string{"old"}}
				switch kind {
				case "云端仍有实例":
					snap.Endpoints = []string{"old"}
					snap.Rate = 1
				case "仍有消费":
					snap.Rate = 1
				case "清单为空但仍有消费":
					snap.BillingConflict = colab.ErrUnlocatedRate
					return snap, errors.New("清单不一致")
				case "官方报告的实例数超过清单":
					snap.BillingConflict = colab.ErrUnlocatedCount
					return snap, errors.New("清单不一致")
				case "读取失败":
					return snap, errors.New("临时无法连通")
				case "90 秒":
					t.Error("新卡不应访问上游")
				default:
					snap.Owner = core.HashToken("different@example.test")
				}
				return snap, nil
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				t.Error("不应放行")
				return autoCard(r.AccountID, "bad"), nil
			}
			_, err := e.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4"}, ExecuteSync: true}, "test")
			if !errors.Is(err, ErrTaskConflict) || !strings.Contains(err.Error(), kind) {
				t.Fatalf("没有给出具体原因 %s，错误 %v", kind, err)
			}
			if strings.Contains(kind, "换绑") {
				select {
				case ev := <-events:
					if !strings.Contains(string(ev.Payload), kind) || strings.Contains(string(ev.Payload), "@") {
						t.Error("换绑风险告警不匹配")
					}
				case <-time.After(time.Second):
					t.Fatal("未发换绑告警")
				}
			}
		})
	}
}

func TestR43VacancyReboundSinceWinning(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	e := newRacerTestEnv(t, a, nil)
	registerTestCLIAccount(t, e, "acc-r1")
	email := "r1@example.test"
	a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
		return ReviewSnapshot{Kind: "cli", Owner: core.HashToken(email), Registered: []string{"old"}}, nil
	}
	a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		v := autoCard(r.AccountID, "old")
		v.ManagedCLI, v.CLISessionName = true, "nexus-old"
		return v, nil
	}
	if got := autoRun(t, e, StartRacerRequest{AccountIDs: []string{"acc-r1"}}); got.Status != "succeeded" {
		t.Fatal("未创建首张卡")
	}
	email = "new@example.test"
	if _, err := e.store.SQL.Exec("UPDATE accounts SET email=? WHERE id='acc-r1'", email); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET created_at='2025-01-01',last_heartbeat_at='2025-01-01'"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.Exec("DELETE FROM racer_tasks WHERE status='succeeded'"); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4"}, ExecuteSync: true}, "test")
	if !errors.Is(err, ErrTaskConflict) || !strings.Contains(err.Error(), "账号换绑后旧邮箱可能仍有计费实例") {
		t.Fatalf("清理抢卡历史后未拦截已换绑的账号 %v", err)
	}
}

func TestR43NoWinnerNoRetentionMessage(t *testing.T) {
	for _, zero := range []int{0, 1} {
		e, _ := reviewFixture(t, nil)
		if _, err := e.store.SQL.Exec("UPDATE racer_tasks SET max_attempts=0,zero_cu_t4=? WHERE id='window'", zero); err != nil {
			t.Fatal(err)
		}
		res, err := e.svc.StopTask(t.Context(), "window", "test")
		if err != nil || strings.Contains(res.Message, "会入池") {
			t.Errorf("尚未胜出或试用档不应承诺入池，试用档=%d", zero)
		}
	}
}

func TestR43VacantCLIBlockedByUnlocatedUsage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		registerTestCLIAccount(t, e, "acc-r1")
		if _, err := e.store.SQL.Exec(insertOccupiedGPU, "live"); err != nil {
			t.Fatal(err)
		}
		owner := core.HashToken("r1@example.test")
		stale := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
		if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET colab_endpoint='gone',account_owner_hash=?,created_at=?,last_heartbeat_at=?", owner, stale, stale); err != nil {
			t.Fatal(err)
		}
		var reads, creates atomic.Int32
		a.read = func(r ReviewRequest) (ReviewSnapshot, error) {
			snap := ReviewSnapshot{Owner: owner, Kind: "cli", Registered: []string{"gone"}}
			if reads.Add(1) == 1 {
				return snap, nil
			}
			snap.BillingConflict = colab.ErrUnlocatedRate
			return snap, errors.New("用量冲突")
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			creates.Add(1)
			return autoCard(r.AccountID, "unexpected"), nil
		}
		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4"}, IntervalSeconds: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		got, err := e.svc.GetTask(t.Context(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		alerts, manual := 0, false
		for _, ev := range got.Logs {
			if ev.Type == "review_alert" && strings.Contains(ev.Message, "云端存在未列出的计费实例") {
				alerts++
			}
			if ev.Type == "round_waiting" && strings.Contains(ev.Message, "等待人工处理未定位实例") {
				manual = true
			}
		}
		if alerts != 1 || !manual || reads.Load() > 14 || creates.Load() != 0 {
			t.Errorf("持卡核对未隔离，读取 %d，创建 %d，告警 %d，人工状态 %v", reads.Load(), creates.Load(), alerts, manual)
		}
		_, _ = e.svc.StopTask(t.Context(), task.ID, "test")
		e.svc.tasksWG.Wait()
	})
}
