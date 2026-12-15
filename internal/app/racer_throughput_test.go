package app

import (
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// 同一夹具可在 v2.2.42、v2.2.43 和当前代码运行。测量已准备好账号基线后的五路申请路径，
// 每次 HTTP 往返模拟 250 毫秒，轮间等待 1 秒。统计实际 POST 次数，不按日志行数推算。
func web503Traffic(t *testing.T, minutes int) (int32, []int32) {
	t.Helper()
	var calls atomic.Int32
	rates := make([]int32, max(minutes, 1))
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		client := receiptClient(t, false, func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			elapsed := time.Since(start)
			time.Sleep(time.Second / 4)
			switch r.URL.Path {
			case "/tun/m/assign":
				if r.Method == http.MethodPost {
					if m := int(elapsed / time.Minute); m < len(rates) {
						atomic.AddInt32(&rates[m], 1)
					}
					reply := replyReceipt(`{"error":"UNAVAILABLE"}`)
					reply.StatusCode = http.StatusServiceUnavailable
					return reply, nil
				}
				return replyReceipt(`{"token":"fixture"}`), nil
			case "/tun/m/assignments":
				return replyReceipt(`{"assignments":[]}`), nil
			case "/tun/m/ccu-info":
				return replyReceipt(`{"currentBalance":100,"assignmentsCount":0,"consumptionRateHourly":0}`), nil
			}
			return nil, errors.New("意外请求")
		})
		for {
			var group sync.WaitGroup
			for _, region := range []string{"US", "JP", "KR", "SG", "SE"} {
				group.Go(func() {
					got, err := allocateWithColabClient(t.Context(), client, "fixture", racer.AllocateRequest{
						AccountID: "one", Mode: "live", RegionCode: region, GPUPriority: []string{"G4", "L4", "T4"},
						ReviewBaseline: &racer.ReviewSnapshot{Kind: "legacy"}, OnReviewClaim: func(racer.ReviewClaim) error { return nil },
					})
					if got != nil || !errors.Is(err, colab.ErrNoCapacity) {
						t.Errorf("完整503未换档，区域 %s，错误类别 %T", region, err)
					}
				})
			}
			group.Wait()
			if minutes == 0 {
				break
			}
			time.Sleep(time.Second)
			if time.Since(start) >= time.Duration(minutes)*time.Minute {
				break
			}
		}
	})
	return calls.Load(), rates
}
func TestR44LegacyFiveRegionsThreeTiers(t *testing.T) {
	calls, rates := web503Traffic(t, 0)
	if calls != 30 || rates[0] != 15 {
		t.Fatalf("5 区域 × 3 档发出 %d 次 POST，合计 %d 次 HTTP 请求，应为 30 次", rates[0], calls)
	}
}
func TestR44LegacyTenMinuteThroughput(t *testing.T) {
	const reference = 360 // 同一模拟时钟与传输时延下 v2.2.42 每分钟 24 轮 × 15 次 POST
	_, rates := web503Traffic(t, 10)
	t.Logf("十分钟逐分钟 POST 次数 %v", rates)
	for i, n := range rates {
		if n*10 < reference*9 {
			t.Errorf("第 %d 分钟 %d，低于基准 %d 的 90%%", i+1, n, reference)
		}
	}
}
