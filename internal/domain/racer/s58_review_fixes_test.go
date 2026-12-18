package racer

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS58VerifiedNoExtraDoesNotSwallowNonCanceledErrors 验证审查项 P1-1：
//  1. 仅包装 context.Canceled 的 VerifiedNoExtra 错误才按“他路胜出已核清取消”静默返回；
//  2. 包装非取消错误（如异步超时 context.DeadlineExceeded 或响应畸形）即使实现了 VerifiedNoExtra()，
//     绝不可在引擎中被静默吞掉，必须按常规路径触发坏代理熔断、同国备胎热切或输出 probe_error 日志。
func TestS58VerifiedNoExtraDoesNotSwallowNonCanceledErrors(t *testing.T) {
	t.Run("非取消超时VerifiedNoExtra触发坏代理熔断与同国备胎热切", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			var badClosed atomic.Bool
			var backupCalled atomic.Bool
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				switch r.CandidateID {
				case "us-timeout":
					// 模拟异步分配超时后经删卡核清返回带 VerifiedNoExtra() 的超时错误，未收到上游 HTTP 正常回执。
					return nil, fakeVerifiedNoExtraErr{cause: context.DeadlineExceeded}
				case "us-backup":
					backupCalled.Store(true)
					win := autoCard(r.AccountID, "win-backup-s58")
					win.GPUType = "G4"
					return win, nil
				default:
					return nil, colab.ErrNoCapacity
				}
			}
			provider := &fakeMultiRegionProvider{slots: []RegionExitSlot{
				{
					RegionCode:  "US",
					RegionLabel: "美国",
					Candidates: []RegionCandidate{
						{
							NodeID:   "us-timeout",
							NodeName: "美超",
							OpenDialer: func(ctx context.Context) (DialFunc, func() error, error) {
								return func(ctx context.Context, network, addr string) (net.Conn, error) { return nil, nil },
									func() error { badClosed.Store(true); return nil }, nil
							},
						},
						{
							NodeID:   "us-backup",
							NodeName: "美备",
							OpenDialer: func(ctx context.Context) (DialFunc, func() error, error) {
								return func(ctx context.Context, network, addr string) (net.Conn, error) { return nil, nil },
									func() error { return nil }, nil
							},
						},
					},
				},
			}}
			env := newRacerTestEnv(t, a, provider)
			direct := false
			task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
				GPUPriority:            []string{"G4-Blackwell-96GB"},
				MultiRegionEnabled:     true,
				IncludeDirectRegion:    &direct,
				RegionCodes:            []string{"US"},
				RegionProbeConcurrency: 1,
				MaxAttempts:            1,
				IntervalSeconds:        1,
				ExecuteSync:            true,
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			if task.Status != "succeeded" || !backupCalled.Load() {
				t.Fatalf("P1-1 复现：非取消超时 VerifiedNoExtra 被静默吞掉，未熔断坏代理并热切备胎，status=%s backupCalled=%v", task.Status, backupCalled.Load())
			}
			if !badClosed.Load() {
				t.Fatalf("P1-1 复现：非取消超时 VerifiedNoExtra 未驱逐坏代理拨号器")
			}
			sawFailover := false
			for _, ev := range task.Logs {
				if ev.Type == "region_failover" {
					sawFailover = true
					break
				}
			}
			if !sawFailover {
				t.Fatalf("P1-1 复现：预期记录 region_failover 备胎热切事件，实际日志=%+v", task.Logs)
			}
		})
	})

	t.Run("非取消异常回复VerifiedNoExtra必须输出probe_error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				return nil, fakeVerifiedNoExtraErr{cause: errors.New("异步接口返回畸形回执")}
			}
			env := newRacerTestEnv(t, a, nil)
			task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
				GPUPriority:     []string{"G4-Blackwell-96GB"},
				MaxAttempts:     1,
				IntervalSeconds: 1,
				ExecuteSync:     true,
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			sawProbeErr := false
			for _, ev := range task.Logs {
				if ev.Type == "probe_error" && strings.Contains(ev.Message, "同批已三次核清无新增实例") {
					sawProbeErr = true
					break
				}
			}
			if !sawProbeErr {
				t.Fatalf("P1-1 复现：非取消异常回复 VerifiedNoExtra 被静默吞掉，未记录 probe_error，日志=%+v", task.Logs)
			}
		})
	})

	t.Run("包装Canceled的VerifiedNoExtra仍静默不误报", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.RegionCode == "JP" {
					return nil, fakeVerifiedNoExtraErr{cause: context.Canceled}
				}
				win := autoCard(r.AccountID, "win-us-s58")
				win.GPUType = "G4"
				return win, nil
			}
			provider := &fakeMultiRegionProvider{slots: []RegionExitSlot{
				{RegionCode: "JP", RegionLabel: "日本", Candidates: []RegionCandidate{{NodeID: "jp-1", NodeName: "日1"}}},
				{RegionCode: "US", RegionLabel: "美国", Candidates: []RegionCandidate{{NodeID: "us-1", NodeName: "美1"}}},
			}}
			env := newRacerTestEnv(t, a, provider)
			direct := false
			task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
				GPUPriority:            []string{"G4-Blackwell-96GB"},
				MultiRegionEnabled:     true,
				IncludeDirectRegion:    &direct,
				RegionCodes:            []string{"JP", "US"},
				RegionProbeConcurrency: 2,
				MaxAttempts:            1,
				IntervalSeconds:        1,
				ExecuteSync:            true,
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			if task.Status != "succeeded" {
				t.Fatalf("预期胜出成功，实际=%s", task.Status)
			}
			for _, ev := range task.Logs {
				if ev.Type == "probe_error" || ev.Type == "release_unconfirmed" || ev.Type == "region_node_tripped" {
					t.Fatalf("核清取消不应误报 %s：%s", ev.Type, ev.Message)
				}
			}
		})
	})
}
