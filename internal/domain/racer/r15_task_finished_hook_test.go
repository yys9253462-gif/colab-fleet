package racer

import (
	"context"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// 抢卡结束（即使失败）必须把实际探测过的账号交给兜底核对，以发现"已在谷歌侧建出但没锁住"的卡。
func TestR15TaskFinishedHookReceivesProbedAccounts(t *testing.T) {
	alloc := &scriptedAllocator{fn: func(context.Context, AllocateRequest) (*AllocateResult, error) {
		return nil, colab.ErrNoCapacity
	}}
	env := newRacerTestEnv(t, alloc, nil)
	got := make(chan []string, 1)
	env.svc.SetOnTaskFinished(func(ids []string) { got <- ids })
	if _, err := env.svc.StartTask(context.Background(), StartRacerRequest{
		Name: "hook", AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"G4-Blackwell-96GB"},
		MaxAttempts: 1, IntervalSeconds: 0.05, ExecuteSync: true,
	}, "admin"); err != nil {
		t.Fatal(err)
	}
	select {
	case ids := <-got:
		if len(ids) != 1 || ids[0] != "acc-r1" {
			t.Fatalf("兜底回调账号异常: %v", ids)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("抢卡失败结束后未触发兜底核对回调")
	}
}
