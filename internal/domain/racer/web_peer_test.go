package racer

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestR44PeerReviewDoesNotDelayWinner(t *testing.T) {
	for _, kind := range []string{"补查429", "补查401", "首胜中断补查", "完整503", "取消未发出"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
				var checks atomic.Int32
				ready := make(chan struct{})
				usClaimed := make(chan struct{})
				var usClaimedOnce sync.Once
				pending := kind != "完整503" && kind != "取消未发出"
				a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
					if len(q.Claims) == 0 {
						return ReviewSnapshot{Kind: "legacy"}, nil
					}
					checks.Add(1)
					time.Sleep(31 * time.Second)
					return ReviewSnapshot{}, errors.New("测试上游暂时不可用")
				}
				a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
					if r.RegionCode == "US" {
						<-ready
						if err := r.OnReviewClaim(ReviewClaim{Kind: "legacy", Endpoint: "won", NotebookHash: "successful", PostIntent: true}); err != nil {
							usClaimedOnce.Do(func() { close(usClaimed) })
							return nil, err
						}
						usClaimedOnce.Do(func() { close(usClaimed) })
						return autoCard(r.AccountID, "won"), nil
					}
					if kind == "取消未发出" {
						close(ready)
						<-ctx.Done()
						return nil, ctx.Err()
					}
					x := ReviewClaim{Kind: "legacy", NotebookHash: "second", PostIntent: true}
					if err := r.OnReviewClaim(x); err != nil {
						t.Error(err)
					}
					close(ready)
					switch kind {
					case "完整503":
						<-ctx.Done()
						x.Resolved = true
						if err := r.OnReviewClaim(x); err != nil {
							t.Error(err)
						}
						return nil, colab.ErrNoCapacity
					case "首胜中断补查":
						<-ctx.Done()
						r.WebRound.Recheck(r.AccountID)
						return nil, ctx.Err()
					case "补查401":
						// 等待 US 协程完成胜卡线索登记再触发同轮补查与 401，消除高并发竞态下的偶发假红。
						select {
						case <-usClaimed:
						case <-ctx.Done():
						}
						r.WebRound.Recheck(r.AccountID)
						return nil, colab.ErrAuth
					default:
						select {
						case <-usClaimed:
						case <-ctx.Done():
						}
						r.WebRound.Recheck(r.AccountID)
						return nil, &RateLimitError{StatusCode: 429, CooldownSeconds: 90}
					}
				}
				p := &fakeMultiRegionProvider{slots: []RegionExitSlot{
					{RegionCode: "JP", RegionLabel: "日本", Candidates: []RegionCandidate{{NodeID: "jp", NodeName: "JP"}}},
					{RegionCode: "US", RegionLabel: "美国", Candidates: []RegionCandidate{{NodeID: "us", NodeName: "US"}}},
				}}
				env := newRacerTestEnv(t, a, p)
				direct := false
				start := time.Now()
				got := autoRun(t, env, StartRacerRequest{MultiRegionEnabled: true, IncludeDirectRegion: &direct, RegionCodes: []string{"JP", "US"}, RegionProbeConcurrency: 2})
				// 首胜中断的创建请求在胜卡入池后必须补查一次；冷却中的账号不读。
				wantChecks := int32(0)
				if kind == "首胜中断补查" {
					wantChecks = 1
				}
				if got.Status != "succeeded" || checks.Load() != wantChecks || len(a.releasedSnapshot()) != 0 {
					t.Errorf("补查 %d 次（应为 %d），胜卡耗时 %v，状态 %s", checks.Load(), wantChecks, time.Since(start), got.Status)
				}
				notice := false
				for _, ev := range got.Logs {
					if ev.Type == "review_alert" && pending && strings.Contains(ev.Message, "首胜时被中断") {
						continue
					}
					if ev.Type == "release_unconfirmed" || ev.Type == "review_alert" || kind != "补查401" && ev.Type == "account_isolated" {
						t.Errorf("误报 %s", ev.Type)
					}
					if ev.Type == "winner_locked" && strings.Contains(ev.Message, "完整回执") {
						notice = true
					}
				}
				if notice != pending {
					t.Errorf("缺失回执提示=%v，应为 %v", notice, pending)
				}
				var raw string
				var cp reviewCheckpoint
				if err := env.store.Reader().QueryRow("SELECT review_json FROM racer_tasks WHERE id=?", got.ID).Scan(&raw); err != nil || json.Unmarshal([]byte(raw), &cp) != nil {
					t.Fatal("无法读取检查点")
				}
				r := cp.Accounts["acc-r1"]
				if r == nil || pending && (len(r.Claims) != 1 || r.Claims[0].NotebookHash != "second") || !pending && len(r.Claims) != 0 {
					t.Fatal("未按实际回执保存未闭合的线索")
				}
				if kind == "首胜中断补查" && r.Isolated {
					t.Error("仅补查被取消就隔离账号")
				}
			})
		})
	}
}

// 首胜时被中断的创建请求事后在云端建成：胜卡入池后补查必须找到并双查释放，不能只留提示。
func TestInterruptedCreationFoundAfterWinIsReleased(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		ready := make(chan struct{})
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			if len(q.Claims) == 0 {
				return ReviewSnapshot{Kind: "legacy"}, nil
			}
			c := q.Claims[0]
			late := autoCard(q.AccountID, "late")
			c.Endpoint = "late"
			return ReviewSnapshot{Kind: "legacy", Endpoints: []string{"late"}, Owned: []*AllocateResult{late}, BoundClaims: []ReviewClaim{c}}, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.RegionCode == "US" {
				<-ready
				if err := r.OnReviewClaim(ReviewClaim{Kind: "legacy", Endpoint: "won", NotebookHash: "successful", PostIntent: true}); err != nil {
					return nil, err
				}
				return autoCard(r.AccountID, "won"), nil
			}
			if err := r.OnReviewClaim(ReviewClaim{Kind: "legacy", NotebookHash: "second", PostIntent: true}); err != nil {
				t.Error(err)
			}
			close(ready)
			<-ctx.Done()
			r.WebRound.Recheck(r.AccountID)
			return nil, ctx.Err()
		}
		p := &fakeMultiRegionProvider{slots: []RegionExitSlot{
			{RegionCode: "JP", RegionLabel: "日本", Candidates: []RegionCandidate{{NodeID: "jp", NodeName: "JP"}}},
			{RegionCode: "US", RegionLabel: "美国", Candidates: []RegionCandidate{{NodeID: "us", NodeName: "US"}}},
		}}
		env := newRacerTestEnv(t, a, p)
		direct := false
		got := autoRun(t, env, StartRacerRequest{MultiRegionEnabled: true, IncludeDirectRegion: &direct, RegionCodes: []string{"JP", "US"}, RegionProbeConcurrency: 2})
		released := a.releasedSnapshot()
		if got.Status != "succeeded" || len(released) != 1 || released[0].ColabEndpoint != "late" || !released[0].EnforceDoubleCheck {
			t.Fatalf("迟到建成的卡应被双查释放，状态 %s，退卡 %+v", got.Status, released)
		}
	})
}

// 同账号一个出口的创建回执不完整后，本轮其他出口不得再发出新的创建请求。
func TestIncompleteReceiptBlocksSameAccountExits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "legacy"}, nil }
		first := make(chan struct{})
		var posts atomic.Int32
		var blocked atomic.Bool
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.RegionCode == "JP" {
				if err := r.OnReviewClaim(ReviewClaim{Kind: "legacy", NotebookHash: "jp", PostIntent: true}); err != nil {
					return nil, err
				}
				posts.Add(1)
				r.WebRound.Incomplete(r.AccountID)
				close(first)
				return nil, errors.New("创建回执不完整，等待按原线索复核")
			}
			<-first
			if err := r.OnReviewClaim(ReviewClaim{Kind: "legacy", NotebookHash: "us", PostIntent: true}); err != nil {
				blocked.Store(errors.Is(err, ErrAccountRechecking))
				return nil, err
			}
			posts.Add(1)
			return nil, colab.ErrNoCapacity
		}
		p := &fakeMultiRegionProvider{slots: []RegionExitSlot{
			{RegionCode: "JP", RegionLabel: "日本", Candidates: []RegionCandidate{{NodeID: "jp", NodeName: "JP"}}},
			{RegionCode: "US", RegionLabel: "美国", Candidates: []RegionCandidate{{NodeID: "us", NodeName: "US"}}},
		}}
		env := newRacerTestEnv(t, a, p)
		direct := false
		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}, MultiRegionEnabled: true, IncludeDirectRegion: &direct, RegionCodes: []string{"JP", "US"}, RegionProbeConcurrency: 2}, "test")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = env.svc.StopTask(t.Context(), task.ID, "test"); env.svc.tasksWG.Wait() }()
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if posts.Load() != 1 || !blocked.Load() {
			t.Errorf("回执不完整后同账号应只发出 1 次创建，实际 %d 次，后续出口被拦截=%v", posts.Load(), blocked.Load())
		}
	})
}
