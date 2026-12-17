package racer

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS54S53P208VacancySnapshotGuardsEmptyOwnerAndUncertain 验证 S53-P2-08（cli_vacancy.go 防御边界）：
// 空归属指纹、快照不确定或仍有 Owned 归属实例时，vacantSnapshot 绝不得误判为空置放行。
func TestS54S53P208VacancySnapshotGuardsEmptyOwnerAndUncertain(t *testing.T) {
	accEmpty := candidateAccount{vacancyOwner: ""}
	if accEmpty.vacantSnapshot(&ReviewSnapshot{Kind: "cli", Owner: ""}) {
		t.Fatal("缺少账号归属指纹时 vacantSnapshot 不得与空 Owner 相等而误判空置")
	}

	acc := candidateAccount{
		vacancyOwner: "owner-hash-1",
		vacancyRows:  []poolIdentity{{id: "n1", endpoint: "ep-old"}},
	}
	if acc.vacantSnapshot(&ReviewSnapshot{Kind: "cli", Owner: "owner-hash-1", Registered: []string{"ep-old"}, Uncertain: true}) {
		t.Fatal("快照 Uncertain=true 时 vacantSnapshot 不得判定为空置")
	}
	if acc.vacantSnapshot(&ReviewSnapshot{Kind: "cli", Owner: "owner-hash-1", Registered: []string{"ep-old"}, Owned: []*AllocateResult{{ColabEndpoint: "ep-new"}}}) {
		t.Fatal("快照仍有 Owned 实例时 vacantSnapshot 不得判定为空置")
	}
	if !acc.vacantSnapshot(&ReviewSnapshot{Kind: "cli", Owner: "owner-hash-1", Registered: []string{"ep-old"}}) {
		t.Fatal("身份一致、已纳管记录一致且云端无实例零费率时应判定为空置")
	}
}

// TestS54S53P208VacancyIdentityMismatchFlow 验证 S53-P2-08：
// 1. 启动前预检遇 colab.ErrCLIIdentityMismatch 拦截并广播换绑提醒；
// 2. 运行期持卡原生 CLI 账号出现身份变更时进入 errVacancyChangedOwner 专属 30 分钟换绑隔离与广播提醒。
func TestS54S53P208VacancyIdentityMismatchFlow(t *testing.T) {
	t.Run("启动前预检识别ErrCLIIdentityMismatch拦截并广播", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		registerTestCLIAccount(t, e, "acc-r1")
		if _, err := e.store.SQL.Exec(insertOccupiedGPU, "live"); err != nil {
			t.Fatal(err)
		}
		owner := core.HashToken("r1@example.test")
		if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET colab_endpoint='old',account_owner_hash=?,created_at='2025-01-01',last_heartbeat_at='2025-01-01' WHERE id='held-gpu'", owner); err != nil {
			t.Fatal(err)
		}
		events, unsub := e.memBus.Subscribe(t.Context(), pool.TopicPoolEvents)
		defer unsub()

		a.read = func(ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{}, colab.ErrCLIIdentityMismatch
		}
		a.fn = func(context.Context, AllocateRequest) (*AllocateResult, error) {
			t.Error("身份不匹配不应发出申请")
			return nil, errors.New("不应执行")
		}
		_, err := e.svc.StartTask(t.Context(), StartRacerRequest{
			AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4"}, ExecuteSync: true,
		}, "test")
		if !errors.Is(err, ErrTaskConflict) || !strings.Contains(err.Error(), changedOwner) {
			t.Fatalf("启动前 ErrCLIIdentityMismatch 应按换绑拒绝，实际 err=%v", err)
		}
		select {
		case ev := <-events:
			if !strings.Contains(string(ev.Payload), changedOwner) {
				t.Fatalf("换绑广播内容不符：%s", string(ev.Payload))
			}
		case <-time.After(time.Second):
			t.Fatal("未收到换绑池事件广播")
		}
	})

	t.Run("运行期换绑进入专属30分钟隔离与告警且不发申请", func(t *testing.T) {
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
			events, unsub := e.memBus.Subscribe(t.Context(), pool.TopicPoolEvents)
			defer unsub()

			var reads, creates atomic.Int32
			a.read = func(ReviewRequest) (ReviewSnapshot, error) {
				if reads.Add(1) == 1 {
					return ReviewSnapshot{Kind: "cli", Owner: owner, Registered: []string{"gone"}}, nil
				}
				return ReviewSnapshot{Kind: "cli", Owner: core.HashToken("other@example.test"), Registered: []string{"gone"}}, nil
			}
			a.fn = func(context.Context, AllocateRequest) (*AllocateResult, error) {
				creates.Add(1)
				return nil, errors.New("换绑后不应申请")
			}

			task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
				AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4"}, IntervalSeconds: 1,
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(5 * time.Minute)
			synctest.Wait()

			got, err := e.svc.GetTask(t.Context(), task.ID)
			if err != nil {
				t.Fatal(err)
			}
			var isolated, alerted bool
			for _, ev := range got.Logs {
				if ev.Type == "account_isolated" && strings.Contains(ev.Message, changedOwner) {
					isolated = true
				}
				if ev.Type == "review_alert" && strings.Contains(ev.Message, changedOwner) {
					alerted = true
				}
			}
			if !isolated || !alerted || creates.Load() != 0 || reads.Load() != 2 {
				t.Fatalf("换绑未触发专属 30 分钟隔离：isolated=%v alerted=%v creates=%d reads=%d", isolated, alerted, creates.Load(), reads.Load())
			}
			select {
			case ev := <-events:
				if !strings.Contains(string(ev.Payload), changedOwner) {
					t.Fatalf("广播告警不符：%s", string(ev.Payload))
				}
			default:
				t.Fatal("运行期换绑未发送 pool 事件广播")
			}
			_, _ = e.svc.StopTask(t.Context(), task.ID, "test")
			e.svc.tasksWG.Wait()
		})
	})

	t.Run("vacancyPrepareIdentityError转换身份不匹配并限频广播", func(t *testing.T) {
		e, c := reviewFixture(t, nil)
		events, unsub := e.memBus.Subscribe(t.Context(), pool.TopicPoolEvents)
		defer unsub()

		if got := vacancyPrepareIdentityError(t.Context(), c, "acc-r1", errors.New("普通网络超时")); got != nil {
			t.Fatalf("非身份不匹配错误不应转换：%v", got)
		}
		if got := vacancyPrepareIdentityError(t.Context(), c, "acc-r1", colab.ErrCLIIdentityMismatch); !errors.Is(got, errVacancyChangedOwner) {
			t.Fatalf("身份不匹配应返回 errVacancyChangedOwner，实际 %v", got)
		}
		// 第二次连续触发应受 dueAlert 频控不重复刷池广播，但仍返回 errVacancyChangedOwner。
		if got := vacancyPrepareIdentityError(t.Context(), c, "acc-r1", colab.ErrCLIIdentityMismatch); !errors.Is(got, errVacancyChangedOwner) {
			t.Fatalf("重复身份不匹配仍应返回 errVacancyChangedOwner，实际 %v", got)
		}
		select {
		case ev := <-events:
			if !strings.Contains(string(ev.Payload), changedOwner) {
				t.Fatalf("换绑广播内容不符：%s", string(ev.Payload))
			}
		case <-time.After(time.Second):
			t.Fatal("未收到换绑广播")
		}
		select {
		case dup := <-events:
			t.Fatalf("同频控窗内不应重复广播换绑事件：%s", string(dup.Payload))
		case <-time.After(50 * time.Millisecond):
		}
	})
}
