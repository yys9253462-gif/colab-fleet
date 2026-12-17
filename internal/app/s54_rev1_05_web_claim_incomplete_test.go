package app

import (
	"errors"
	"net/http"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS54REV105WebClaimUnconfirmedMarksWebRoundIncomplete 验证 REV1-05：
// 旧网页（legacy）与公开接口（public）在 resolveWeb、resolve、confirm 任意路径返回待核对错误前，
// 都必须同步调用 req.WebRound.Incomplete(req.AccountID)，阻断同账号本轮其余并发出口抢跑下档。
func TestS54REV105WebClaimUnconfirmedMarksWebRoundIncomplete(t *testing.T) {
	t.Run("resolveWeb基线缺失或不确定时同步阻断同账号本轮出口", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			base *racer.ReviewSnapshot
		}{
			{"基线缺失", nil},
			{"基线不确定", &racer.ReviewSnapshot{Kind: "legacy", Uncertain: true}},
			{"基线类型不一致", &racer.ReviewSnapshot{Kind: "public"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				round := &racer.WebRound{}
				req := racer.AllocateRequest{
					AccountID:      "acc-rev105-base",
					Mode:           "live",
					WebRound:       round,
					ReviewBaseline: tc.base,
					OnReviewClaim:  func(racer.ReviewClaim) error { return nil },
				}
				mark := &allocationClaim{
					recorded: true,
					claim:    racer.ReviewClaim{Kind: "legacy", NotebookHash: "nbh-1", Accelerator: "T4"},
				}
				err := mark.resolveWeb(t.Context(), nil, "", req, colab.AllocationReceipt{Started: true}, errors.New("连接中断"))
				if !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
					t.Fatalf("期望返回待核对错误，实际：%v", err)
				}
				if !round.Blocked("acc-rev105-base") {
					t.Fatalf("resolveWeb（%s）返回待核对时未同步置 WebRound.Incomplete，存在同账号抢跑窗口", tc.name)
				}
			})
		}
	})

	t.Run("resolveWeb补查报错或查出新建卡时同步阻断同账号本轮出口", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			reply *http.Response
		}{
			{"补查返回500错误", &http.Response{StatusCode: http.StatusInternalServerError, Body: replyReceipt(`{"error":{"code":500,"message":"boom"}}`).Body, Header: make(http.Header)}},
			{"补查发现已新建实例", replyReceipt(`{"runtimes":[{"name":"runtimes/m-s-new-1","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"T4"}}]}`)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cli := receiptClient(t, true, func(r *http.Request) (*http.Response, error) {
					return tc.reply, nil
				})
				round := &racer.WebRound{}
				req := racer.AllocateRequest{
					AccountID:      "acc-rev105-check",
					Mode:           "live",
					WebRound:       round,
					ReviewBaseline: &racer.ReviewSnapshot{Kind: "public"},
					OnReviewClaim:  func(racer.ReviewClaim) error { return nil },
				}
				mark := &allocationClaim{
					recorded: true,
					claim:    racer.ReviewClaim{Kind: "public", NotebookHash: "nbh-2", Accelerator: "T4"},
				}
				err := mark.resolveWeb(t.Context(), cli, "fake-token-test-only", req, colab.AllocationReceipt{Started: true}, errors.New("响应截断"))
				if !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
					t.Fatalf("期望返回待核对错误，实际：%v", err)
				}
				if !round.Blocked("acc-rev105-check") {
					t.Fatalf("resolveWeb（%s）返回待核对时未同步置 WebRound.Incomplete，存在同账号抢跑窗口", tc.name)
				}
			})
		}
	})

	t.Run("resolve旧网页与公开接口已发出非完整拒绝时同步阻断同账号本轮出口", func(t *testing.T) {
		for _, kind := range []string{"legacy", "public"} {
			t.Run(kind, func(t *testing.T) {
				round := &racer.WebRound{}
				req := racer.AllocateRequest{
					AccountID:     "acc-rev105-" + kind,
					Mode:          "live",
					WebRound:      round,
					OnReviewClaim: func(racer.ReviewClaim) error { return nil },
				}
				mark := &allocationClaim{
					recorded: true,
					claim:    racer.ReviewClaim{Kind: kind, NotebookHash: "nbh-3", Accelerator: "T4"},
				}
				err := mark.resolve(req, colab.AllocationReceipt{Started: true, HTTPComplete: false}, errors.New("流式响应截断"))
				if !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
					t.Fatalf("期望返回待核对错误，实际：%v", err)
				}
				if !round.Blocked("acc-rev105-" + kind) {
					t.Fatalf("resolve（%s）返回待核对时未同步置 WebRound.Incomplete，存在同账号抢跑窗口", kind)
				}
			})
		}
	})

	t.Run("confirm写库失败返回待核对时同步阻断同账号本轮出口", func(t *testing.T) {
		round := &racer.WebRound{}
		req := racer.AllocateRequest{
			AccountID: "acc-rev105-confirm",
			Mode:      "live",
			WebRound:  round,
			OnReviewClaim: func(racer.ReviewClaim) error {
				return errors.New("模拟写库失败")
			},
		}
		mark := &allocationClaim{
			recorded: true,
			claim:    racer.ReviewClaim{Kind: "public", NotebookHash: "nbh-4", Accelerator: "T4"},
		}
		err := mark.confirm(req, "m-s-confirmed-1")
		if !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("期望 confirm 写库失败返回待核对错误，实际：%v", err)
		}
		if !round.Blocked("acc-rev105-confirm") {
			t.Fatal("confirm 写库失败返回待核对时未同步置 WebRound.Incomplete")
		}
	})
}
