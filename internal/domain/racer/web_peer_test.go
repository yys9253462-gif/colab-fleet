package racer

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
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
							return nil, err
						}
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
						r.WebRound.Recheck(r.AccountID)
						return nil, colab.ErrAuth
					default:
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
				if got.Status != "succeeded" || checks.Load() != 0 || time.Since(start) >= 5*time.Second || len(a.releasedSnapshot()) != 0 {
					t.Errorf("冷却或取消后仍补查 %d 次，胜卡耗时 %v，状态 %s", checks.Load(), time.Since(start), got.Status)
				}
				notice := false
				for _, ev := range got.Logs {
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
