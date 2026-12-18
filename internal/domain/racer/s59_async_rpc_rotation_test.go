package racer

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS59FormatProbeErrorCNPreservesGoogleRPCNoCapacitySemantics 验证生产实测谷歌 RPC 9 无库存报错
// （原文包含 context deadline exceeded）绝不被误翻为「连接目标机房或出口代理超时」，
// 同时保留常规网络/代理超时的中文翻译契约。
func TestS59FormatProbeErrorCNPreservesGoogleRPCNoCapacitySemantics(t *testing.T) {
	const prodRPC9 = "Colab 创建失败 (Google RPC 9): CreateAssignment: generic::resource_exhausted: assignWithRetry: after 1 retries: context deadline exceeded"

	got := FormatProbeErrorCN(prodRPC9)
	if strings.Contains(got, "出口代理超时") || strings.Contains(got, "连接目标机房或出口代理超时") {
		t.Fatalf("谷歌 RPC 9 无库存报错被误翻为代理超时：%q", got)
	}
	if !strings.Contains(got, "Google RPC 9") || !strings.Contains(got, "无库存") {
		t.Fatalf("谷歌 RPC 9 无库存报错缺少清晰云端无库存语义：%q", got)
	}

	// 即使被外层包装或为 RPC 8 / RPC 14 且附带 deadline exceeded，也必须归类为云端无库存而非代理超时。
	for _, tc := range []struct {
		name     string
		raw      string
		wantCode string
	}{
		{
			name:     "外层包装RPC9无库存",
			raw:      "分配失败: " + prodRPC9,
			wantCode: "Google RPC 9",
		},
		{
			name:     "RPC8资源耗尽夹带超时字样",
			raw:      "Colab 创建失败 (Google RPC 8): RESOURCE_EXHAUSTED: context deadline exceeded",
			wantCode: "Google RPC 8",
		},
		{
			name:     "RPC14后端不可用夹带超时字样",
			raw:      "Colab 创建失败 (Google RPC 14): Backend unavailable: context deadline exceeded",
			wantCode: "Google RPC 14",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cn := FormatProbeErrorCN(tc.raw)
			if strings.Contains(cn, "代理超时") {
				t.Fatalf("%s 不应误报代理超时：%q", tc.name, cn)
			}
			if !strings.Contains(cn, tc.wantCode) || !strings.Contains(cn, "无库存") {
				t.Fatalf("%s 缺少预期云端无库存提示（期望含 %s 与 无库存）：%q", tc.name, tc.wantCode, cn)
			}
		})
	}

	// 非无库存的谷歌 RPC 操作报错即使含 deadline exceeded 也绝不误翻为出口代理超时。
	gotRPC4 := FormatProbeErrorCN("Colab 创建失败 (Google RPC 4): CreateAssignment: context deadline exceeded")
	if strings.Contains(gotRPC4, "出口代理超时") || strings.Contains(gotRPC4, "连接目标机房") {
		t.Fatalf("谷歌 RPC 4 操作超时被误翻为代理超时：%q", gotRPC4)
	}
	if !strings.Contains(gotRPC4, "Google RPC 4") {
		t.Fatalf("谷歌 RPC 4 提示应保留 RPC 码：%q", gotRPC4)
	}

	// 非谷歌 RPC 的常规网络/代理超时仍应保持原有中文翻译。
	gotNetTimeout := FormatProbeErrorCN("Post https://colab.example.invalid/tun/m/assign: context deadline exceeded")
	if gotNetTimeout != "连接目标机房或出口代理超时" {
		t.Fatalf("常规网络超时翻译被意外改变：%q", gotNetTimeout)
	}
}

// TestS59RuntimeOperationErrorDoesNotTripHealthyProxyOrReportProxyTimeout 验证抢卡引擎收到
// *colab.RuntimeOperationError（即使错误原文或错误链夹带 context deadline exceeded）时：
// 1. 识别为真实谷歌上游业务回执，绝不熔断健康代理节点或驱逐其拨号器；
// 2. 日志绝不误报「连接目标机房或出口代理超时」或「代理节点探测超时已熔断冷却」；
// 3. 下一轮继续复用该健康代理节点并顺利胜出。
func TestS59RuntimeOperationErrorDoesNotTripHealthyProxyOrReportProxyTimeout(t *testing.T) {
	cases := []struct {
		name   string
		rpcErr error
	}{
		{
			name: "原生RPC9含deadline_exceeded文案",
			rpcErr: &colab.RuntimeOperationError{
				Code:    9,
				Message: "CreateAssignment: generic::resource_exhausted: assignWithRetry: after 1 retries: context deadline exceeded",
			},
		},
		{
			name: "RPC9叠加DeadlineExceeded错误链仍属真实上游回执",
			rpcErr: errors.Join(
				&colab.RuntimeOperationError{
					Code:    9,
					Message: "CreateAssignment: generic::resource_exhausted: assignWithRetry: after 1 retries: context deadline exceeded",
				},
				context.DeadlineExceeded,
			),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var dialerClosed atomic.Bool
				var calls atomic.Int32
				var seenCandidates []string
				a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
				a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
					seenCandidates = append(seenCandidates, r.CandidateID)
					if calls.Add(1) == 1 {
						return nil, tc.rpcErr
					}
					if dialerClosed.Load() {
						t.Errorf("第 2 轮开始前健康代理拨号器被误驱逐关闭")
					}
					win := autoCard(r.AccountID, "win-s59-rpc9-healthy")
					win.GPUType = "G4-Blackwell-96GB"
					win.VRAMTotalGB = 96
					win.VerifiedVRAMGB = 96
					return win, nil
				}
				provider := &fakeMultiRegionProvider{slots: []RegionExitSlot{
					{
						RegionCode:  "US",
						RegionLabel: "美国",
						Candidates: []RegionCandidate{
							{
								NodeID:   "us-healthy-1",
								NodeName: "美国健康主节点",
								OpenDialer: func(ctx context.Context) (DialFunc, func() error, error) {
									return func(ctx context.Context, network, addr string) (net.Conn, error) { return nil, nil },
										func() error { dialerClosed.Store(true); return nil }, nil
								},
							},
							{
								NodeID:   "us-backup-2",
								NodeName: "美国备用节点",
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
					Name:                   "S59 RPC9不误熔断健康代理",
					GPUPriority:            []string{"G4-Blackwell-96GB"},
					MultiRegionEnabled:     true,
					IncludeDirectRegion:    &direct,
					RegionCodes:            []string{"US"},
					RegionProbeConcurrency: 1,
					MaxAttempts:            2,
					IntervalSeconds:        1,
					ExecuteSync:            true,
				}, "test")
				if err != nil {
					t.Fatal(err)
				}
				if task.Status != "succeeded" {
					t.Fatalf("期望第 2 轮复用健康代理胜出，实际状态=%s 日志=%+v", task.Status, task.Logs)
				}
				if !isUpstreamBusinessResponseErr(tc.rpcErr, false) {
					t.Fatalf("RuntimeOperationError 必须被识别为真实谷歌上游业务回执")
				}
				for _, ev := range task.Logs {
					if ev.Type == "region_node_tripped" || ev.Type == "region_failover" {
						t.Fatalf("谷歌 RPC 业务回执不应熔断或热切健康代理：%+v", ev)
					}
					if strings.Contains(ev.Message, "出口代理超时") || strings.Contains(ev.Message, "探测超时已熔断") || strings.Contains(ev.Message, "单路探测超时") {
						t.Fatalf("谷歌 RPC 9 报错被误报为代理或探测超时：%+v", ev)
					}
				}
				if !slices.Equal(seenCandidates, []string{"us-healthy-1", "us-healthy-1"}) {
					t.Fatalf("健康主节点不应被熔断切走，实际两轮命中节点=%v", seenCandidates)
				}
			})
		})
	}
}

// TestS59MultiRegionLaunchOrderRotatesPerRoundAndKeepsFirstRoundFastest 验证多区域并发起飞顺序：
// 1. 第 1 轮严格保持「直连优先、低延迟升序」，兼容有限轮批组预检由最快健康路承担的契约；
// 2. 后续轮次按账号维度轻量左旋出口区域顺序，让同号每分钟仅有 1 个异步名额时轮流命中美国/日本/新加坡等不同区域；
// 3. 多账号同波或错峰波次各自独立轮转，不被偶数组合或全局轮次奇偶锁死。
func TestS59MultiRegionLaunchOrderRotatesPerRoundAndKeepsFirstRoundFastest(t *testing.T) {
	makeTarget := func(accID, code string, direct bool, latency int) DispatchTarget {
		return DispatchTarget{
			Account: candidateAccount{id: accID, alias: accID},
			Slot:    &RegionExitSlot{RegionCode: code, RegionLabel: code, IsDirect: direct},
			Candidate: &RegionCandidate{
				NodeID:     "node-" + code,
				RegionCode: code,
				IsDirect:   direct,
				LatencyMs:  latency,
			},
		}
	}
	regionOrder := func(targets []DispatchTarget) []string {
		out := make([]string, 0, len(targets))
		for _, tg := range targets {
			out = append(out, tg.Account.id+":"+tg.Slot.RegionCode)
		}
		return out
	}

	t.Run("单账号三代理区域第1轮最快优先且后续轮流排头", func(t *testing.T) {
		rot := make(map[string]int)
		wave := []DispatchTarget{
			makeTarget("a1", "SG", false, 300),
			makeTarget("a1", "US", false, 100),
			makeTarget("a1", "JP", false, 200),
		}
		got1 := regionOrder(orderTargetsForLaunch(wave, rot))
		got2 := regionOrder(orderTargetsForLaunch(wave, rot))
		got3 := regionOrder(orderTargetsForLaunch(wave, rot))
		got4 := regionOrder(orderTargetsForLaunch(wave, rot))

		if !slices.Equal(got1, []string{"a1:US", "a1:JP", "a1:SG"}) {
			t.Fatalf("第 1 轮应按低延迟升序（US 最快首发），实际=%v", got1)
		}
		if !slices.Equal(got2, []string{"a1:JP", "a1:SG", "a1:US"}) {
			t.Fatalf("第 2 轮应轮转至 JP 首发，实际=%v", got2)
		}
		if !slices.Equal(got3, []string{"a1:SG", "a1:US", "a1:JP"}) {
			t.Fatalf("第 3 轮应轮转至 SG 首发，实际=%v", got3)
		}
		if !slices.Equal(got4, []string{"a1:US", "a1:JP", "a1:SG"}) {
			t.Fatalf("第 4 轮应循环回到 US 首发，实际=%v", got4)
		}
	})

	t.Run("含直连与多代理区域轮流命中直连及各国家", func(t *testing.T) {
		rot := make(map[string]int)
		wave := []DispatchTarget{
			makeTarget("a1", "JP", false, 180),
			makeTarget("a1", "DIRECT", true, 0),
			makeTarget("a1", "US", false, 90),
		}
		firsts := make([]string, 0, 3)
		for range 3 {
			ordered := orderTargetsForLaunch(wave, rot)
			firsts = append(firsts, ordered[0].Slot.RegionCode)
		}
		if !slices.Equal(firsts, []string{"DIRECT", "US", "JP"}) {
			t.Fatalf("3 轮首发起飞区域期望 [DIRECT US JP]，实际=%v", firsts)
		}
	})

	t.Run("多账号同波各自独立轮转且各账号首选位靠前", func(t *testing.T) {
		rot := make(map[string]int)
		wave := []DispatchTarget{
			makeTarget("a1", "JP", false, 200),
			makeTarget("a1", "US", false, 100),
			makeTarget("a2", "JP", false, 200),
			makeTarget("a2", "US", false, 100),
		}
		r1 := regionOrder(orderTargetsForLaunch(wave, rot))
		r2 := regionOrder(orderTargetsForLaunch(wave, rot))
		if !slices.Equal(r1, []string{"a1:US", "a2:US", "a1:JP", "a2:JP"}) {
			t.Fatalf("第 1 轮多账号交错起飞顺序异常：%v", r1)
		}
		if !slices.Equal(r2, []string{"a1:JP", "a2:JP", "a1:US", "a2:US"}) {
			t.Fatalf("第 2 轮多账号应各自独立轮转至 JP 首发：%v", r2)
		}
	})
}
