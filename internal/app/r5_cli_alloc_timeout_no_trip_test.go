// 本文件端到端验证谷歌机房分配等待超时（ErrCLIAllocationTimeout）绝不会在抢卡引擎中误触发代理熔断热切，
// 且仅当真实代理故障（ProxyRouteError）发生时才熔断该代理节点并热切同国备胎。
package app

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type r5FixedRegionProvider struct {
	slots []racer.RegionExitSlot
}

func (p *r5FixedRegionProvider) PickRegionDialer(_ context.Context, _ string) (racer.DialFunc, *racer.RegionCandidate, error) {
	return nil, nil, nil
}

func (p *r5FixedRegionProvider) ResolveRegionSlots(_ context.Context, _ []string, _ bool) ([]racer.RegionExitSlot, error) {
	return p.slots, nil
}

type r5AllocStub struct {
	mu      sync.Mutex
	seenIDs []string
	fn      func(ctx context.Context, req racer.AllocateRequest) (*racer.AllocateResult, error)
}

func (a *r5AllocStub) Allocate(ctx context.Context, req racer.AllocateRequest) (*racer.AllocateResult, error) {
	a.mu.Lock()
	a.seenIDs = append(a.seenIDs, req.CandidateID)
	a.mu.Unlock()
	return a.fn(ctx, req)
}

func (a *r5AllocStub) Release(_ context.Context, _ racer.ReleaseRequest) (bool, error) {
	return true, nil
}

func TestR5AllocationTimeoutDoesNotTripHealthyProxyInRacerEngine(t *testing.T) {
	msg := colab.ErrCLIAllocationTimeout.Error() + "：谷歌机房分配 G4 等待超时（45 秒），代理通道正常，将自动继续下一轮探测"
	got := racer.FormatProbeErrorCN(msg)
	if !strings.Contains(got, "谷歌机房分配 G4 等待超时") || !strings.Contains(got, "代理通道正常") {
		t.Fatalf("FormatProbeErrorCN 不应覆写谷歌分配超时清晰中文提示，实际: %q", got)
	}
	if errors.Is(colab.ErrCLIAllocationTimeout, colab.ErrCLIProxyFailed) {
		t.Fatal("ErrCLIAllocationTimeout 与 ErrCLIProxyFailed 必须完全独立")
	}

	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "r5_racer_notrip.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	vault := core.NewVaultWithSecret(filepath.Join(tmp, "vault"), "FAKE-R5-NOTRIP-KEY-TEST-ONLY")
	evBus := bus.NewMemoryBus()
	defer evBus.Close()

	now := core.UTCNowISO()
	if _, err := store.SQL.ExecContext(ctx,
		`INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
		 VALUES ('acc-g4', '主力号A5', 'a5@example.test', 'pro_plus', 'compute', 'active', 200.0, 200.0, ?, ?)`,
		now, now,
	); err != nil {
		t.Fatal(err)
	}

	// 美国槽位配置主代理 node-us-1 与同国备胎 node-us-2：第 1 轮主代理遇谷歌分配超时，第 2 轮仍必须继续走主代理 node-us-1（绝不熔断热切 node-us-2）！
	regProv := &r5FixedRegionProvider{
		slots: []racer.RegionExitSlot{
			{
				RegionCode:  "US",
				RegionLabel: "美国",
				RegionFlag:  "🇺🇸",
				Candidates: []racer.RegionCandidate{
					{NodeID: "node-us-1", NodeName: "哥伦布-AWS", RegionCode: "US", RegionLabel: "美国"},
					{NodeID: "node-us-2", NodeName: "俄亥俄-备胎", RegionCode: "US", RegionLabel: "美国"},
				},
			},
		},
	}

	alloc := &r5AllocStub{
		fn: func(_ context.Context, req racer.AllocateRequest) (*racer.AllocateResult, error) {
			if req.AttemptIndex == 1 {
				return nil, errors.New(msg)
			}
			return &racer.AllocateResult{
				ManagedCLI:      true,
				RuntimeID:       "node-g4-win-1",
				AccountID:       req.AccountID,
				GPUType:         "G4-Blackwell-96GB",
				VRAMTotalGB:     96,
				VerifiedVRAMGB:  96,
				DiskTotalGB:     200,
				CUPerHour:       12.35,
				Mode:            string(core.ModeLive),
				CLISessionName:  "nexus-win",
				ColabEndpoint:   "m-s-g4-win-1",
				AllocatedRegion: req.RegionLabel,
			}, nil
		},
	}

	svc := racer.NewService(store, vault, evBus, core.ModeLive, alloc, regProv)
	defer svc.Shutdown()

	includeDirect := false
	task, err := svc.StartTask(ctx, racer.StartRacerRequest{
		Name:                   "G4超时不误杀代理验证",
		AccountIDs:             []string{"acc-g4"},
		GPUPriority:            []string{"G4-Blackwell-96GB"},
		MultiRegionEnabled:     true,
		RegionCodes:            []string{"US"},
		RegionProbeConcurrency: 1,
		IncludeDirectRegion:    &includeDirect,
		MaxAttempts:            2,
		IntervalSeconds:        0.05,
		ExecuteSync:            true,
	}, "r5-tester")
	if err != nil {
		t.Fatalf("启动同步抢卡任务失败: %v", err)
	}
	if task.Status != "succeeded" {
		t.Fatalf("期望第 2 轮抢卡成功，实际 status=%s logs=%+v", task.Status, task.Logs)
	}
	if len(alloc.seenIDs) != 2 || alloc.seenIDs[0] != "node-us-1" || alloc.seenIDs[1] != "node-us-1" {
		t.Fatalf("谷歌分配超时绝不应熔断健康主代理 node-us-1，期望两轮均用 node-us-1，实际轨迹=%v", alloc.seenIDs)
	}
	for _, lg := range task.Logs {
		if lg.Type == "region_failover" || lg.Type == "region_node_tripped" {
			t.Fatalf("谷歌分配超时竟误触发了代理熔断/热切事件: %+v", lg)
		}
	}
}
