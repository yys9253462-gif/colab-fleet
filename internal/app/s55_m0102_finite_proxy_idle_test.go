package app

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS55M0102FiniteRoundPreservesCLIProxyIdleAndNoFailover 验证 S55-P2-01（M01-02/M11-03/X3-04）：
// 1）有限轮模式下底层返回 colab.ErrCLIProxyIdle（已三次核清无新增）时，桥接层必须保留 ErrCLIProxyIdle 错误链，
//
//	不再被 classifyCLIProxyRouteFailure 剥离成无 Unwrap 的 *racer.ProxyRouteError；
//
// 2）stopRetry=true 时返回同时保留 ErrCLIProxyIdle 与 NoFailover()==true 的包装错误，使引擎 engine.go:1515-1545
//
//	的有限轮专属分支与 !isNoFailover(out.err) 守卫在真实生产桥接下真正可达；
//
// 3）真实 colabRuntimeBridge 端到端集成测试确认有限轮命中「断流且已核清无新增」热切与禁热切事件。
func TestS55M0102FiniteRoundPreservesCLIProxyIdleAndNoFailover(t *testing.T) {
	t.Run("分流函数保留ErrCLIProxyIdle错误链并按stopRetry精确附加NoFailover", func(t *testing.T) {
		finReq := racer.AllocateRequest{AccountID: "acc-m0102-fin"}

		errAllow := classifyCLIProxyRouteFailure(finReq, false, colab.ErrCLIProxyIdle)
		if !errors.Is(errAllow, colab.ErrCLIProxyIdle) {
			t.Fatalf("有限轮 !stopRetry 必须保留 colab.ErrCLIProxyIdle 错误链，实际：%T %v", errAllow, errAllow)
		}
		var nf interface{ NoFailover() bool }
		if errors.As(errAllow, &nf) && nf.NoFailover() {
			t.Fatalf("有限轮 !stopRetry 不得附带 NoFailover()，实际：%T %v", errAllow, errAllow)
		}

		errNoFailover := classifyCLIProxyRouteFailure(finReq, true, colab.ErrCLIProxyIdle)
		if !errors.Is(errNoFailover, colab.ErrCLIProxyIdle) {
			t.Fatalf("有限轮 stopRetry 必须保留 colab.ErrCLIProxyIdle 错误链，实际：%T %v", errNoFailover, errNoFailover)
		}
		if !errors.As(errNoFailover, &nf) || !nf.NoFailover() {
			t.Fatalf("有限轮 stopRetry 必须实现 NoFailover()==true 阻止热切备胎，实际：%T %v", errNoFailover, errNoFailover)
		}
	})

	t.Run("真实colabRuntimeBridge有限轮转发后代理断流三次核清保留ErrCLIProxyIdle并驱动引擎热切", func(t *testing.T) {
		app, dir := cliRuntimeFixture(t)
		if err := os.WriteFile(filepath.Join(dir, "fixture-new-mode"), []byte("proxy-dial-fail"), 0o600); err != nil {
			t.Fatal(err)
		}
		bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)

		// 模拟已建连并转发 TLS ClientHello 字节后中途断流的坏代理，触发底层 cli_concurrent 三次核清返回 ErrCLIProxyIdle。
		midDropDial := func(context.Context, string, string) (net.Conn, error) {
			clientConn, serverConn := net.Pipe()
			go func() {
				defer serverConn.Close()
				buf := make([]byte, 64)
				_ = serverConn.SetReadDeadline(time.Now().Add(2 * time.Second))
				_, _ = serverConn.Read(buf)
			}()
			return clientConn, nil
		}

		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()
		_, bridgeErr := bridge.Allocate(ctx, racer.AllocateRequest{
			Mode:          string(core.ModeLive),
			AccountID:     "acc-cli-rt",
			IsDirect:      false,
			DialContext:   midDropDial,
			ConcurrentCLI: true,
			GPUPriority:   []string{"G4", "T4"},
			// 有限轮模式：OnReviewClaim 为 nil。
			OnReviewClaim: nil,
		})
		if !errors.Is(bridgeErr, colab.ErrCLIProxyIdle) {
			t.Fatalf("真实桥接有限轮转发后断流核清必须返回 ErrCLIProxyIdle 链，实际：%T %v", bridgeErr, bridgeErr)
		}

		// 将桥接真实返回的 ErrCLIProxyIdle 接入真实有限轮抢卡引擎：验证命中 engine.go:1515-1535 专属热切分支。
		regProv := &r5FixedRegionProvider{
			slots: []racer.RegionExitSlot{{
				RegionCode: "US", RegionLabel: "美国", RegionFlag: "🇺🇸",
				Candidates: []racer.RegionCandidate{
					{NodeID: "node-us-idle-1", NodeName: "美国主节点", RegionCode: "US", RegionLabel: "美国"},
					{NodeID: "node-us-idle-2", NodeName: "美国备胎", RegionCode: "US", RegionLabel: "美国"},
				},
			}},
		}
		alloc := &r5AllocStub{
			fn: func(_ context.Context, req racer.AllocateRequest) (*racer.AllocateResult, error) {
				if req.CandidateID == "node-us-idle-1" {
					return nil, bridgeErr
				}
				return &racer.AllocateResult{
					ManagedCLI: true, RuntimeID: "node-m0102-win", AccountID: req.AccountID,
					GPUType: "G4-Blackwell-96GB", VRAMTotalGB: 96, VerifiedVRAMGB: 96,
					DiskTotalGB: 195, CUPerHour: 12.35, Mode: string(core.ModeLive),
					CLISessionName: "nexus-m0102", ColabEndpoint: "m-s-m0102", AllocatedRegion: req.RegionLabel,
				}, nil
			},
		}
		svc := racer.NewService(app.Store, app.Vault, app.Bus, core.ModeLive, alloc, regProv)
		defer svc.Shutdown()
		includeDirect := false
		task, startErr := svc.StartTask(ctx, racer.StartRacerRequest{
			Name: "M01-02有限轮代理核清热切验证", AccountIDs: []string{"acc-cli-rt"},
			GPUPriority: []string{"G4-Blackwell-96GB"}, MultiRegionEnabled: true,
			RegionCodes: []string{"US"}, RegionProbeConcurrency: 1, IncludeDirectRegion: &includeDirect,
			MaxAttempts: 1, IntervalSeconds: 0.05, ExecuteSync: true,
		}, "m0102-tester")
		if startErr != nil || task.Status != "succeeded" {
			t.Fatalf("期望热切备胎后成功，实际 err=%v status=%s", startErr, task.Status)
		}
		var sawIdleFailover bool
		for _, entry := range task.Logs {
			if entry.Type == "region_failover" && strings.Contains(entry.Message, "断流且已核清无新增") {
				sawIdleFailover = true
				break
			}
		}
		if !sawIdleFailover {
			t.Fatalf("有限轮未命中 engine.go 专属 ErrCLIProxyIdle 热切分支（缺少「断流且已核清无新增」事件）：%+v", task.Logs)
		}
	})

	t.Run("有限轮stopRetry携带NoFailover的ErrCLIProxyIdle熔断且不热切备胎", func(t *testing.T) {
		app, _ := cliRuntimeFixture(t)
		noFailoverErr := classifyCLIProxyRouteFailure(
			racer.AllocateRequest{AccountID: "acc-cli-rt"}, true, colab.ErrCLIProxyIdle,
		)
		regProv := &r5FixedRegionProvider{
			slots: []racer.RegionExitSlot{{
				RegionCode: "US", RegionLabel: "美国", RegionFlag: "🇺🇸",
				Candidates: []racer.RegionCandidate{
					{NodeID: "node-us-nf-1", NodeName: "美国主节点", RegionCode: "US", RegionLabel: "美国"},
					{NodeID: "node-us-nf-2", NodeName: "美国备胎", RegionCode: "US", RegionLabel: "美国"},
				},
			}},
		}
		alloc := &r5AllocStub{
			fn: func(_ context.Context, _ racer.AllocateRequest) (*racer.AllocateResult, error) {
				return nil, noFailoverErr
			},
		}
		svc := racer.NewService(app.Store, app.Vault, app.Bus, core.ModeLive, alloc, regProv)
		defer svc.Shutdown()
		includeDirect := false
		task, startErr := svc.StartTask(t.Context(), racer.StartRacerRequest{
			Name: "M01-02有限轮NoFailover守卫验证", AccountIDs: []string{"acc-cli-rt"},
			GPUPriority: []string{"G4-Blackwell-96GB"}, MultiRegionEnabled: true,
			RegionCodes: []string{"US"}, RegionProbeConcurrency: 1, IncludeDirectRegion: &includeDirect,
			MaxAttempts: 1, IntervalSeconds: 0.05, ExecuteSync: true,
		}, "m0102-nf-tester")
		if startErr != nil {
			t.Fatalf("启动任务失败：%v", startErr)
		}
		if len(alloc.seenIDs) != 1 || alloc.seenIDs[0] != "node-us-nf-1" {
			t.Fatalf("携带 NoFailover 的 ErrCLIProxyIdle 不得热切备胎，实际调用节点=%v", alloc.seenIDs)
		}
		var sawIdleTripped bool
		for _, entry := range task.Logs {
			if entry.Type == "region_node_tripped" && strings.Contains(entry.Message, "断流且已核清无新增") {
				sawIdleTripped = true
				break
			}
		}
		if !sawIdleTripped {
			t.Fatalf("有限轮 NoFailover 守卫应发出「断流且已核清无新增」熔断事件：%+v", task.Logs)
		}
	})
}
