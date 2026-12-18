package racer

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type fakePeerPreflightSkippedErr struct {
	cause error
}

func (e fakePeerPreflightSkippedErr) Error() string {
	if e.cause != nil {
		return "同批首路预检未通过，本出口未拨号跳过：" + e.cause.Error()
	}
	return "同批首路预检未通过，本出口未拨号跳过"
}

func (e fakePeerPreflightSkippedErr) Unwrap() []error {
	if e.cause != nil {
		return []error{colab.ErrAllocationPeerPreflightSkipped, e.cause}
	}
	return []error{colab.ErrAllocationPeerPreflightSkipped}
}

// TestS54P106AndP216PeerPreflightSkipped 验证 P1-06 与 P2-16 跨组契约：
// 当同伴出口返回实现 PeerPreflightSkipped() bool 的错误时，
// 1. 不触发账号 30 秒冷却与等待告警，不打断同国备胎热切（region_failover），不误清库存隔离；
// 2. 不累加 cooldownSkips、不写库冷却账号，也不对未拨号同伴代理误调 breaker.recordHealthy 或发 probe_error。
func TestS54P106AndP216PeerPreflightSkipped(t *testing.T) {
	t.Run("P1-06_同伴预检跳过不阻塞账号且保障同国备胎热切", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
			jpReturned := make(chan struct{})
			var jpOnce sync.Once
			var backupCalled atomic.Bool
			var usBadCalls atomic.Int32

			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				switch r.CandidateID {
				case "jp-1":
					jpOnce.Do(func() { close(jpReturned) })
					if usBadCalls.Load() >= 1 && !backupCalled.Load() {
						// 第 2 轮（30 秒冷却结束后）放行结束任务，方便断言第 1 轮漏热切与误告警。
						return autoCard(r.AccountID, "win-round2"), nil
					}
					return nil, fakePeerPreflightSkippedErr{cause: colab.ErrAllocationPreflight}
				case "us-bad":
					<-jpReturned
					usBadCalls.Add(1)
					time.Sleep(100 * time.Millisecond)
					return nil, &ProxyRouteError{Message: "测试首路坏代理预检失败"}
				case "us-backup":
					backupCalled.Store(true)
					win := autoCard(r.AccountID, "win-backup")
					win.ManagedCLI = true
					win.CLISessionName = "nexus-backup"
					return win, nil
				default:
					return nil, colab.ErrNoCapacity
				}
			}

			openDialer := func(ctx context.Context) (DialFunc, func() error, error) {
				return func(ctx context.Context, network, addr string) (net.Conn, error) { return nil, nil }, func() error { return nil }, nil
			}
			provider := &fakeMultiRegionProvider{slots: []RegionExitSlot{
				{
					RegionCode:  "US",
					RegionLabel: "美国",
					Candidates: []RegionCandidate{
						{NodeID: "us-bad", NodeName: "美坏", OpenDialer: openDialer},
						{NodeID: "us-backup", NodeName: "美备", OpenDialer: openDialer},
					},
				},
				{
					RegionCode:  "JP",
					RegionLabel: "日本",
					Candidates: []RegionCandidate{
						{NodeID: "jp-1", NodeName: "日一", OpenDialer: openDialer},
					},
				},
			}}
			env := newRacerTestEnv(t, a, provider)
			direct := false
			got := autoRun(t, env, StartRacerRequest{
				MultiRegionEnabled:     true,
				IncludeDirectRegion:    &direct,
				RegionCodes:            []string{"US", "JP"},
				RegionProbeConcurrency: 2,
			})
			if got.Status != "succeeded" {
				t.Fatalf("预期同国备胎热切胜出，实际状态=%s", got.Status)
			}
			if !backupCalled.Load() {
				t.Fatalf("P1-06 复现：同伴预检跳过导致账号被 30 秒冷却，掐断同国备胎 us-backup 热切")
			}
			if !slices.ContainsFunc(got.Logs, func(e RacerLogEntry) bool { return e.Type == "region_failover" }) {
				t.Fatalf("P1-06 复现：缺少 region_failover 热切日志")
			}
			for _, ev := range got.Logs {
				if ev.Type == "racer_wait_alert" {
					t.Fatalf("P1-06 复现：同伴未拨号跳过不应触发等待告警：%s", ev.Message)
				}
				if ev.Type == "probe_error" && strings.Contains(ev.Message, "未拨号跳过") {
					t.Fatalf("P1-06 复现：同伴未拨号跳过不应记为 probe_error：%s", ev.Message)
				}
			}
		})
	})

	t.Run("P2-16_同伴预检跳过即使携带限流或鉴权原因也不累加cooldownSkips且不误标代理健康", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
			var jpRound atomic.Int32
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.CandidateID == "jp-1" {
					n := jpRound.Add(1)
					if n == 1 {
						// 第 1 轮先触发一次代理故障，让 jp-1 留下 1 次熔断退避记录（冷却 30s）。
						return nil, &ProxyRouteError{Message: "测试 jp-1 首次抖动"}
					}
					if n == 2 {
						// 30s 冷却到期后第 2 轮：jp-1 未拨号跳过并携带限流/鉴权原因，绝不能洗白 jp-1 的熔断退避或累加 cooldownSkips。
						return nil, fakePeerPreflightSkippedErr{cause: &RateLimitError{StatusCode: 429, CooldownSeconds: 90}}
					}
					if n == 3 {
						// 第 3 轮再次故障：若第 2 轮未错误洗白 jp-1，则此次退避应升级为 60s（若被洗白则会回落到 30s）。
						return nil, &ProxyRouteError{Message: "测试 jp-1 再次故障"}
					}
					return nil, colab.ErrNoCapacity
				}
				return nil, colab.ErrNoCapacity
			}
			openDialer := func(ctx context.Context) (DialFunc, func() error, error) {
				return func(ctx context.Context, network, addr string) (net.Conn, error) { return nil, nil }, func() error { return nil }, nil
			}
			provider := &fakeMultiRegionProvider{slots: []RegionExitSlot{
				{
					RegionCode:  "JP",
					RegionLabel: "日本",
					Candidates:  []RegionCandidate{{NodeID: "jp-1", NodeName: "日一", OpenDialer: openDialer}},
				},
				{
					RegionCode:  "US",
					RegionLabel: "美国",
					Candidates:  []RegionCandidate{{NodeID: "us-1", NodeName: "美一", OpenDialer: openDialer}},
				},
			}}
			env := newRacerTestEnv(t, a, provider)
			direct := false
			task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
				GPUPriority:            []string{"T4"},
				MultiRegionEnabled:     true,
				IncludeDirectRegion:    &direct,
				RegionCodes:            []string{"JP", "US"},
				RegionProbeConcurrency: 2,
				IntervalSeconds:        1,
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			// 随第一档熔断器基线冷却升级为 90s/180s：
			// t=0 第 1 次 jp-1 故障(90s冷却) -> t=91s 第 2 次 jp-1 收到 PeerPreflightSkipped -> t=92s 第 3 次 jp-1 再故障(应冷却 180s 至 t=272s)。
			// 推进到 t=210s，若被误洗白则 t=182s 就会发起第 4 次探测；未洗白则 jpRound 仍为 3 且 cooldownSkips 为 0。
			time.Sleep(210 * time.Second)
			synctest.Wait()
			if _, err := env.svc.StopTask(t.Context(), task.ID, "test"); err != nil {
				t.Fatal(err)
			}
			env.svc.tasksWG.Wait()
			got, err := env.svc.GetTask(t.Context(), task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.CooldownSkips != 0 {
				t.Fatalf("P2-16 复现：未拨号同伴预检跳过不应累加 cooldownSkips，实际=%d", got.CooldownSkips)
			}
			if calls := jpRound.Load(); calls != 3 {
				t.Fatalf("P2-16 复现：未拨号同伴预检跳过误洗白 jp-1 熔断退避或异常调度，jpRound=%d（应为 3）", calls)
			}
		})
	})

	t.Run("P2-16_有限轮未拨号同伴带ErrAuth不洗白代理健康", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			var calls atomic.Int32
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.CandidateID == "jp-1" {
					switch calls.Add(1) {
					case 1:
						return nil, &ProxyRouteError{Message: "测试首次故障"}
					case 2:
						return nil, fakePeerPreflightSkippedErr{cause: colab.ErrAuth}
					case 3:
						return nil, &ProxyRouteError{Message: "测试再次故障"}
					}
				}
				return nil, colab.ErrNoCapacity
			}
			openDialer := func(ctx context.Context) (DialFunc, func() error, error) {
				return func(ctx context.Context, network, addr string) (net.Conn, error) { return nil, nil }, func() error { return nil }, nil
			}
			provider := &fakeMultiRegionProvider{slots: []RegionExitSlot{
				{RegionCode: "JP", RegionLabel: "日本", Candidates: []RegionCandidate{{NodeID: "jp-1", NodeName: "日一", OpenDialer: openDialer}}},
				{RegionCode: "US", RegionLabel: "美国", Candidates: []RegionCandidate{{NodeID: "us-1", NodeName: "美一", OpenDialer: openDialer}}},
			}}
			env := newRacerTestEnv(t, a, provider)
			direct := false
			task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
				GPUPriority:            []string{"T4"},
				MultiRegionEnabled:     true,
				IncludeDirectRegion:    &direct,
				RegionCodes:            []string{"JP", "US"},
				RegionProbeConcurrency: 2,
				MaxAttempts:            6,
				IntervalSeconds:        95,
				ExecuteSync:            true,
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			// 随第一档熔断器基线冷却升级为 90s + 跳过 2 轮、二次 180s + 跳过 4 轮：
			// 第 1 轮(t=0) jp-1 故障(90s+跳2/3轮)；第 4 轮(t=285s) jp-1 返 PeerPreflightSkipped(ErrAuth)；
			// 第 5 轮(t=380s) jp-1 再故障(升 2 阶 180s+跳4轮)；第 6 轮(t=475s) jp-1 仍在冷却内不应被派发，总调用次数应为 3。
			if got := calls.Load(); got != 3 {
				t.Fatalf("P2-16 复现：有限轮未拨号同伴携带 ErrAuth 洗白了 jp-1 熔断退避，总调用=%d（应为 3）日志=%d", got, len(task.Logs))
			}
			if slices.ContainsFunc(task.Logs, func(e RacerLogEntry) bool {
				return e.Type == "probe_error" && strings.Contains(e.Message, "未拨号跳过")
			}) {
				t.Fatalf("P2-16 复现：有限轮未拨号同伴不应记为 probe_error")
			}
		})
	})
}

var _ = errors.Is

type fakeProxyFailedUnconfirmedErr struct{}

func (fakeProxyFailedUnconfirmedErr) Error() string {
	return "代理转发后断流且复核未确认空闲"
}
func (fakeProxyFailedUnconfirmedErr) Unwrap() error     { return colab.ErrRuntimeCleanupUnconfirmed }
func (fakeProxyFailedUnconfirmedErr) ProxyFailed() bool { return true }

// TestS54P110UnconfirmedWithProxyFailedTripsBreakerAndEvicts 验证 P1-10 跨组契约：
// 收到 ErrRuntimeCleanupUnconfirmed 且附带 ProxyFailed() bool 或 ErrCLIProxyFailed 时，
// 在计入待核对与隔离原账号的同时，必须熔断故障非直连代理节点并驱逐坏拨号器，后续轮次健康账号自动改走同国备胎。
func TestS54P110UnconfirmedWithProxyFailedTripsBreakerAndEvicts(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"鸭子类型ProxyFailed", fakeProxyFailedUnconfirmedErr{}},
		{"包装ErrCLIProxyFailed", errors.Join(colab.ErrRuntimeCleanupUnconfirmed, colab.ErrCLIProxyFailed)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
				a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
				env := newRacerTestEnv(t, a, nil)
				registerTestCLIAccount(t, env, "acc-b")

				var badClosed atomic.Bool
				var accBFailedCount atomic.Int32
				var accBUsedBackup atomic.Bool
				var accATriggered atomic.Bool
				var accBDoneRound1 atomic.Bool

				provider := &fakeMultiRegionProvider{slots: []RegionExitSlot{
					{
						RegionCode:  "US",
						RegionLabel: "美国",
						Candidates: []RegionCandidate{
							{
								NodeID:   "us-bad",
								NodeName: "美坏",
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
				env.svc.regionProvider = provider

				a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
					if r.AccountID == "acc-r1" && accATriggered.CompareAndSwap(false, true) {
						if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-bad-proxy", Accelerator: "T4"}); err != nil {
							return nil, err
						}
						return nil, tc.err
					}
					if r.AccountID == "acc-b" {
						if !accBDoneRound1.Swap(true) {
							return nil, colab.ErrNoCapacity
						}
						// 第 2 轮：若 us-bad 未被熔断，acc-b 仍会被派往 us-bad；正确熔断后应走 us-backup 胜出。
						if r.CandidateID == "us-backup" {
							accBUsedBackup.Store(true)
							win := autoCard("acc-b", "win-b-backup")
							win.ManagedCLI = true
							win.CLISessionName = "nexus-win-b"
							return win, nil
						}
						if accBFailedCount.Add(1) >= 2 {
							// 防止旧代码死循环卡死测试：第 2 次仍命中坏节点后直接返回胜卡让断言失败。
							return autoCard("acc-b", "win-b-bad"), nil
						}
						return nil, colab.ErrNoCapacity
					}
					return nil, colab.ErrNoCapacity
				}

				direct := false
				got := autoRun(t, env, StartRacerRequest{
					AccountIDs:             []string{"acc-r1", "acc-b"},
					MultiRegionEnabled:     true,
					IncludeDirectRegion:    &direct,
					RegionCodes:            []string{"US"},
					RegionProbeConcurrency: 1,
				})
				if got.Status != "succeeded" {
					t.Fatalf("预期最终胜出，实际状态=%s", got.Status)
				}
				if !accBUsedBackup.Load() {
					t.Fatalf("P1-10 复现：待核对伴随代理断流未熔断 us-bad，下轮健康账号 acc-b 仍复用坏代理（命中坏代理次数=%d）", accBFailedCount.Load())
				}
				if !badClosed.Load() {
					t.Fatalf("P1-10 复现：坏代理拨号器未被驱逐关闭")
				}
				if !slices.ContainsFunc(got.Logs, func(e RacerLogEntry) bool { return e.Type == "release_unconfirmed" && e.AccountID == "acc-r1" }) {
					t.Fatalf("仍必须保留原账号 acc-r1 的待核对记录")
				}
			})
		})
	}
}

type fakeVerifiedNoExtraErr struct {
	cause error
}

func (e fakeVerifiedNoExtraErr) Error() string         { return "同批已三次核清无新增实例" }
func (e fakeVerifiedNoExtraErr) Unwrap() error         { return e.cause }
func (e fakeVerifiedNoExtraErr) VerifiedNoExtra() bool { return true }

// TestS54P101ProxyIdleAndVerifiedNoExtra 验证 P1-01 跨组契约：
// 1. 有限轮数下收到 ErrCLIProxyIdle（含同批降级卡后断流场景）必须熔断坏代理、驱逐拨号器并支持热切备胎，不得当作普通报错跳过熔断；
// 2. 收到实现 VerifiedNoExtra() bool 的错误时，不计入 interrupted、不触发待核对告警、不误报探测中断。
func TestS54P101ProxyIdleAndVerifiedNoExtra(t *testing.T) {
	t.Run("有限轮ErrCLIProxyIdle必须熔断坏代理并热切同国备胎", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			var badClosed atomic.Bool
			var backupCalled atomic.Bool
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				switch r.CandidateID {
				case "us-bad":
					return nil, colab.ErrCLIProxyIdle
				case "us-backup":
					backupCalled.Store(true)
					return autoCard(r.AccountID, "win-backup"), nil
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
							NodeID:   "us-bad",
							NodeName: "美坏",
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
				GPUPriority:            []string{"T4-16GB"},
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
				t.Fatalf("P1-01 复现：有限轮 ErrCLIProxyIdle 未熔断坏代理并热切同国备胎，status=%s backupCalled=%v", task.Status, backupCalled.Load())
			}
			if !badClosed.Load() {
				t.Fatalf("P1-01 复现：有限轮 ErrCLIProxyIdle 未驱逐关闭坏代理拨号器")
			}
		})
	})

	t.Run("VerifiedNoExtra不触发待核对不计入interrupted且未取消时不误报probe_error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			var reviewReads atomic.Int32
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if len(q.Claims) > 0 {
					reviewReads.Add(1)
				}
				return ReviewSnapshot{Kind: "cli"}, nil
			}
			jpClaimed := make(chan struct{})
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.RegionCode == "JP" {
					cl := ReviewClaim{Kind: "cli", Name: "nexus-jp-peer", Accelerator: "T4"}
					if err := r.OnReviewClaim(cl); err != nil {
						return nil, err
					}
					close(jpClaimed)
					// 模拟同批胜出或核清后 app 层已闭合原线索并返回 VerifiedNoExtra（包装 context.Canceled），
					// 即使在 roundCancel 前抢先返回也不得触发 probe_error、待核对或 delayedWeb 补查。
					cl.Resolved = true
					if err := r.OnReviewClaim(cl); err != nil {
						return nil, err
					}
					return nil, fakeVerifiedNoExtraErr{cause: context.Canceled}
				}
				<-jpClaimed
				time.Sleep(50 * time.Millisecond)
				if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-us-win", Endpoint: "win-ep", Accelerator: "T4"}); err != nil {
					return nil, err
				}
				win := autoCard(r.AccountID, "win-ep")
				win.ManagedCLI = true
				win.CLISessionName = "nexus-us-win"
				return win, nil
			}
			provider := &fakeMultiRegionProvider{slots: []RegionExitSlot{
				{RegionCode: "JP", RegionLabel: "日本", Candidates: []RegionCandidate{{NodeID: "jp", NodeName: "JP"}}},
				{RegionCode: "US", RegionLabel: "美国", Candidates: []RegionCandidate{{NodeID: "us", NodeName: "US"}}},
			}}
			env := newRacerTestEnv(t, a, provider)
			direct := false
			got := autoRun(t, env, StartRacerRequest{
				MultiRegionEnabled:     true,
				IncludeDirectRegion:    &direct,
				RegionCodes:            []string{"JP", "US"},
				RegionProbeConcurrency: 2,
			})
			if got.Status != "succeeded" {
				t.Fatalf("预期胜出成功，实际状态=%s", got.Status)
			}
			if reviewReads.Load() != 0 {
				t.Fatalf("P1-01 复现：VerifiedNoExtra 核清取消不应触发额外云端补查，reads=%d", reviewReads.Load())
			}
			for _, ev := range got.Logs {
				if ev.Type == "release_unconfirmed" || ev.Type == "review_alert" || ev.Type == "probe_error" {
					t.Fatalf("P1-01 复现：VerifiedNoExtra 不应触发 %s：%s", ev.Type, ev.Message)
				}
				if ev.Type == "winner_locked" && strings.Contains(ev.Message, "完整回执") {
					t.Fatalf("P1-01 复现：VerifiedNoExtra 导致胜出文案污染：%s", ev.Message)
				}
			}
		})
	})

	t.Run("不限轮ErrCLIProxyIdle合并context.Canceled保留静默复查不误报待核对", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			env := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, env, "acc-b")
			var bEntered atomic.Bool
			bReady := make(chan struct{})
			a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.AccountID == "acc-b" && bEntered.CompareAndSwap(false, true) {
					if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-b-idle", Accelerator: "T4"}); err != nil {
						return nil, err
					}
					close(bReady)
					<-ctx.Done()
					return nil, errors.Join(context.Canceled, colab.ErrCLIProxyIdle)
				}
				<-bReady
				return autoCard(r.AccountID, "win-a"), nil
			}
			got := autoRun(t, env, StartRacerRequest{AccountIDs: []string{"acc-r1", "acc-b"}})
			if got.Status != "succeeded" {
				t.Fatalf("预期胜出成功，实际状态=%s", got.Status)
			}
			for _, ev := range got.Logs {
				if ev.Type == "release_unconfirmed" {
					t.Fatalf("P1-01 复现：errors.Join(context.Canceled, ErrCLIProxyIdle) 不应触发 release_unconfirmed：%s", ev.Message)
				}
			}
		})
	})
}

// TestS54P201AtomicClaimIsolationAndNoPeerRace 验证 P2-01：
// 1. 隔离态账号登记新线索在 c.mu 锁内必须原子返回 ErrAccountRechecking（而非 ErrRuntimeCleanupUnconfirmed），彻底消除 TOCTOU 错报待核对；
// 2. 出口甲返回 ErrCLIProxyIdle 后零等待放行同伴出口乙换档登记新线索（不依赖任何 time.Sleep），同伴乙必须立即被拦截返回 ErrAccountRechecking 且零待核对告警。
func TestS54P201AtomicClaimIsolationAndNoPeerRace(t *testing.T) {
	t.Run("锁内隔离态新线索返回ErrAccountRechecking而非待核对", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		_, c := reviewFixture(t, a)
		c.records["acc-r1"] = &reviewRecord{
			Isolated: true,
			Claims:   []ReviewClaim{{Kind: "cli", Name: "nexus-orig", Accelerator: "T4"}},
		}
		err := c.claim("acc-r1", ReviewClaim{Kind: "cli", Name: "nexus-peer-new", Accelerator: "L4"})
		if !errors.Is(err, ErrAccountRechecking) {
			t.Fatalf("P2-01 复现：隔离态在 c.mu 锁内拒绝新线索应返回 ErrAccountRechecking，实际=%v（isUnconfirmed=%v）",
				err, errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed))
		}
		if errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("P2-01 复现：隔离态新线索不应返回 ErrRuntimeCleanupUnconfirmed：%v", err)
		}
	})

	t.Run("并发隔离与登记新线索零TOCTOU误报待核对", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		_, c := reviewFixture(t, a)
		if err := c.claimForRound("acc-r1", ReviewClaim{Kind: "cli", Name: "nexus-seed", Accelerator: "T4"}, false); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var sawUnconfirmed atomic.Bool
		start := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			c.isolate("acc-r1", time.Time{})
		}()
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				err := c.claimForRound("acc-r1", ReviewClaim{Kind: "cli", Name: "nexus-peer-" + string(rune('a'+idx)), Accelerator: "L4"}, false)
				if errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
					sawUnconfirmed.Store(true)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		if sawUnconfirmed.Load() {
			t.Fatalf("P2-01 复现：并发 isolate 与 claimForRound 出现 TOCTOU 误报 ErrRuntimeCleanupUnconfirmed")
		}
	})

	t.Run("代理中断返回后同轮立即阻断同伴换档且零待核对告警", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			regions, req := cliRegionFixture()
			req.RegionCodes = []string{"US", "JP"}
			req.MaxAttempts = 0
			req.ExecuteSync = false
			req.IntervalSeconds = 1
			req.GPUPriority = []string{"T4"}
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
			env := newRacerTestEnv(t, a, regions)
			registerTestCLIAccount(t, env, "acc-r1")

			var usFirst, jpFirst atomic.Bool
			jpEntered := make(chan struct{})
			idleDone := make(chan struct{})
			peerChecked := make(chan error, 1)

			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.RegionCode == "US" && usFirst.CompareAndSwap(false, true) {
					if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-us-idle", Accelerator: "T4"}); err != nil {
						return nil, err
					}
					// 先等同伴出口真正进入同轮 Allocate，避免高负载下 US 提前隔离导致 JP 在入场前即被 continuous.blocked 拦截。
					select {
					case <-jpEntered:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					defer close(idleDone)
					return nil, colab.ErrCLIProxyIdle
				}
				if r.RegionCode == "JP" {
					if jpFirst.CompareAndSwap(false, true) {
						close(jpEntered)
					}
					select {
					case <-idleDone:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					// 等待出口甲协程返回至 engine.go 并完成同轮阻断写入（无需长达 1 秒睡眠）。
					synctest.Wait()
					err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-jp-tier2", Accelerator: "L4"})
					select {
					case peerChecked <- err:
					default:
					}
					if err != nil {
						return nil, err
					}
				}
				return nil, colab.ErrNoCapacity
			}

			task, err := env.svc.StartTask(t.Context(), req, "test")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _, _ = env.svc.StopTask(t.Context(), task.ID, "test"); env.svc.tasksWG.Wait() }()

			var gotErr error
			select {
			case gotErr = <-peerChecked:
			case <-time.After(10 * time.Second):
				t.Fatal("测试前提未命中：同伴出口未执行到换档线索登记")
			}
			if !errors.Is(gotErr, ErrAccountRechecking) {
				t.Fatalf("P2-01 复现：出口甲返回 ErrCLIProxyIdle 后同伴换档未被拦为 ErrAccountRechecking，实际=%v", gotErr)
			}
			time.Sleep(5 * time.Second)
			synctest.Wait()
			for _, ev := range logTypes(t, env, task.ID) {
				if ev.Type == "release_unconfirmed" || ev.Type == "review_alert" {
					t.Fatalf("P2-01 复现：同伴拦截不应触发待核对告警：%s %s", ev.Type, ev.Message)
				}
			}
		})
	})
}

// TestS54S53P208PrepareCLIIdentityMismatchReturnsChangedOwner 验证 S53-P2-08 跨组配合：
// continuous.prepare 在 len(q.Claims)==0 收到 colab.ErrCLIIdentityMismatch 时，
// 必须返回 errVacancyChangedOwner（触发 30 分钟换绑隔离与 review_alert）并广播 unlocated_assignment 事件。
func TestS54S53P208PrepareCLIIdentityMismatchReturnsChangedOwner(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
		return ReviewSnapshot{}, colab.ErrCLIIdentityMismatch
	}}
	env, c := reviewFixture(t, a)
	ch, unsub := env.memBus.Subscribe(t.Context(), pool.TopicPoolEvents)
	defer unsub()

	err := c.prepare(t.Context(), "acc-r1")
	if !errors.Is(err, errVacancyChangedOwner) {
		t.Fatalf("S53-P2-08 复现：prepare 遇到 ErrCLIIdentityMismatch 应返回 errVacancyChangedOwner，实际=%v", err)
	}
	select {
	case ev := <-ch:
		if !strings.Contains(string(ev.Payload), "unlocated_assignment") || !strings.Contains(string(ev.Payload), "acc-r1") {
			t.Fatalf("广播事件内容不符：%s", string(ev.Payload))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("S53-P2-08 复现：未发布 pool unlocated_assignment 广播告警")
	}
}

type fakeNoFailoverProxyErr struct {
	cause *ProxyRouteError
}

func (e fakeNoFailoverProxyErr) Error() string    { return e.cause.Error() }
func (e fakeNoFailoverProxyErr) Unwrap() error    { return e.cause }
func (e fakeNoFailoverProxyErr) NoFailover() bool { return true }

// TestS54REV103NoFailoverProxyRouteErrorTripsWithoutBackup 验证 REV1-03 跨组配合：
// 当代理路由错附带 NoFailover() bool { return true } 时，引擎仍须熔断并驱逐死代理，
// 但严禁在本轮立即热切同国备胎（launchTarget），避免同批胜卡实测或限流期间对同账号并发追加新申请。
func TestS54REV103NoFailoverProxyRouteErrorTripsWithoutBackup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var deadClosed atomic.Bool
		var round1BackupCalled atomic.Bool
		var round2BackupCalled atomic.Bool

		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.AttemptIndex == 1 {
				if r.CandidateID == "us-dead" {
					return nil, fakeNoFailoverProxyErr{cause: &ProxyRouteError{Message: "零字节死代理，同批已停止换档"}}
				}
				if r.CandidateID == "us-backup" {
					round1BackupCalled.Store(true)
					return autoCard(r.AccountID, "bad-round1-backup"), nil
				}
			}
			if r.AttemptIndex == 2 && r.CandidateID == "us-backup" {
				round2BackupCalled.Store(true)
				return autoCard(r.AccountID, "win-round2-backup"), nil
			}
			return nil, colab.ErrNoCapacity
		}

		provider := &fakeMultiRegionProvider{slots: []RegionExitSlot{
			{
				RegionCode:  "US",
				RegionLabel: "美国",
				Candidates: []RegionCandidate{
					{
						NodeID:   "us-dead",
						NodeName: "美死",
						OpenDialer: func(ctx context.Context) (DialFunc, func() error, error) {
							return func(ctx context.Context, network, addr string) (net.Conn, error) { return nil, nil },
								func() error { deadClosed.Store(true); return nil }, nil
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
		got := autoRun(t, env, StartRacerRequest{
			MultiRegionEnabled:     true,
			IncludeDirectRegion:    &direct,
			RegionCodes:            []string{"US"},
			RegionProbeConcurrency: 1,
		})
		if got.Status != "succeeded" {
			t.Fatalf("预期第 2 轮改用同国备胎胜出，实际状态=%s", got.Status)
		}
		if round1BackupCalled.Load() {
			t.Fatalf("REV1-03 复现：携带 NoFailover() 的死代理错仍在第 1 轮热切了同国备胎 us-backup")
		}
		if slices.ContainsFunc(got.Logs, func(e RacerLogEntry) bool { return e.Type == "region_failover" }) {
			t.Fatalf("REV1-03 复现：禁止热切时不应发出 region_failover 事件")
		}
		if !deadClosed.Load() || !round2BackupCalled.Load() {
			t.Fatalf("死代理仍须被驱逐熔断并于第 2 轮切至备胎：deadClosed=%v round2Backup=%v", deadClosed.Load(), round2BackupCalled.Load())
		}
	})
}
