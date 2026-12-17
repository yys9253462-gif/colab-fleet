package app

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// S53 P0-01：停止任务取消了在途的公开接口创建，分配器已报告待核对时不能抹成纯取消。
func TestS53P0_01ResolveWebKeepsUnconfirmedOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := racer.AllocateRequest{AccountID: "acc", OnReviewClaim: func(racer.ReviewClaim) error { return nil },
		ReviewBaseline: &racer.ReviewSnapshot{Kind: "public"}}
	claim := &allocationClaim{claim: racer.ReviewClaim{Kind: "public", Endpoint: "nexus-x", Operation: "operations/x"}, recorded: true}
	receipt := colab.AllocationReceipt{Started: true, HTTPStatus: http.StatusOK, HTTPComplete: true}
	err := claim.resolveWeb(ctx, nil, "", req, receipt, errors.Join(context.Canceled, colab.ErrRuntimeCleanupUnconfirmed))
	if !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) || !errors.Is(err, context.Canceled) {
		t.Fatalf("取消时吞掉了待核对，实际 %v", err)
	}
}
