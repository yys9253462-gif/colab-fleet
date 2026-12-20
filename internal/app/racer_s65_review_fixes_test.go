package app

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS65_P1_027_CheckOpRequiresLocalSessionBeforeFillingName 验证 P1-027（S64-A10-02）：
// 公开异步操作找回官方命令行卡且旧清单暂未列出时，仅当本地 sessions.json 快照确证存在该会话名且绑定端点一致时
// 才允许回填 CLISessionName；否则必须保持空串交由无名卡拦截直接双查释放，严禁伪造幽灵会话名入池。
func TestS65_P1_027_CheckOpRequiresLocalSessionBeforeFillingName(t *testing.T) {
	t.Run("本地无落盘会话时严禁伪造CLISessionName逃逸无名卡拦截", func(t *testing.T) {
		const (
			realEP  = "gpu-g4-s-ghost01"
			rtID    = "nexus-s65-ghost01"
			opName  = "operations/op-s65-ghost01"
			cliName = "unpersisted-local-alias"
		)
		out := racer.ReviewSnapshot{Kind: "cli"}
		req := racer.ReviewRequest{
			AccountID: "acc-s65-p1027",
			Mode:      "live",
			Baseline:  &racer.ReviewSnapshot{Kind: "cli"},
			Claims: []racer.ReviewClaim{{
				Kind:        "cli",
				Name:        cliName,
				Endpoint:    rtID,
				Operation:   opName,
				Accelerator: "G4",
				ObservedAt:  time.Now().UTC().Add(-20 * time.Second),
			}},
		}
		info := &colab.CCUInfo{CurrentBalance: 500, ConsumptionRateHourly: 0, AssignmentsCount: 0}
		err := reviewCLIWithOpChecker(t.Context(), req, &out, nil, info, cliPublicOpChecker{
			checkOp: func(context.Context, string, string) (colab.PublicOperationStatus, *colab.ListedAssignment, error) {
				return colab.PublicOperationStatusSucceeded, &colab.ListedAssignment{
					Endpoint:        realEP,
					PublicRuntimeID: rtID,
					Accelerator:     "G4",
				}, nil
			},
		})
		if err != nil || len(out.Owned) != 1 {
			t.Fatalf("期望找回 1 张卡，实际 err=%v owned=%d", err, len(out.Owned))
		}
		card := out.Owned[0]
		if card.CLISessionName != "" || !isAnonymousCLICard(card) {
			t.Fatalf("P1-027 复现：本地 sessions.json 无记录却伪造了 CLISessionName=%q (isAnon=%v)", card.CLISessionName, isAnonymousCLICard(card))
		}
	})

	t.Run("本地sessions_json存在且端点一致时合法保留会话名", func(t *testing.T) {
		const (
			realEP  = "gpu-a100-s-persisted01"
			rtID    = "nexus-s65-persisted01"
			opName  = "operations/op-s65-persisted01"
			cliName = "nexus-uuid-persisted01"
		)
		out := racer.ReviewSnapshot{Kind: "cli"}
		req := racer.ReviewRequest{
			AccountID: "acc-s65-p1027-ok",
			Mode:      "live",
			Baseline:  &racer.ReviewSnapshot{Kind: "cli"},
			Claims: []racer.ReviewClaim{{
				Kind:        "cli",
				Name:        cliName,
				Endpoint:    rtID,
				Operation:   opName,
				Accelerator: "A100",
				ObservedAt:  time.Now().UTC().Add(-20 * time.Second),
			}},
		}
		info := &colab.CCUInfo{CurrentBalance: 500, ConsumptionRateHourly: 0, AssignmentsCount: 0}
		err := reviewCLIWithOpChecker(t.Context(), req, &out, nil, info, cliPublicOpChecker{
			localSessions: map[string]colab.CLIListedSession{
				cliName: {Name: cliName, Endpoint: realEP, Accelerator: "A100"},
			},
			checkOp: func(context.Context, string, string) (colab.PublicOperationStatus, *colab.ListedAssignment, error) {
				return colab.PublicOperationStatusSucceeded, &colab.ListedAssignment{
					Endpoint:        realEP,
					PublicRuntimeID: rtID,
					Accelerator:     "A100",
				}, nil
			},
		})
		if err != nil || len(out.Owned) != 1 {
			t.Fatalf("期望找回 1 张卡，实际 err=%v owned=%d", err, len(out.Owned))
		}
		if out.Owned[0].CLISessionName != cliName || isAnonymousCLICard(out.Owned[0]) {
			t.Fatalf("本地已落盘匹配会话应保留 %q，实际=%q", cliName, out.Owned[0].CLISessionName)
		}
	})
}

// TestS65_P1_028_CheckOpResolvesSidecarPublicRuntimeIDForTunnelEndpoint 验证 P1-028（S64-A10-03）：
// 线索 Endpoint 已转为真实隧道端点（如 gpu-a100-s-...）且保留 Operation 时，
// checkOp 与 confirmAbsent 必须先经旁路映射还原真实 nexus-* 公开运行时编号，绝不可直接拿隧道端点查公开接口恒得 404 漏释计费卡。
func TestS65_P1_028_CheckOpResolvesSidecarPublicRuntimeIDForTunnelEndpoint(t *testing.T) {
	const (
		tunnelEP = "gpu-a100-s-tunnel01"
		pubID    = "nexus-rt-s65-a100"
		opName   = "operations/op-s65-tunnel01"
	)

	t.Run("checkOp使用旁路还原的nexus公开运行时编号找回存活卡", func(t *testing.T) {
		var gotRTID string
		out := racer.ReviewSnapshot{Kind: "cli"}
		req := racer.ReviewRequest{
			AccountID: "acc-s65-p1028",
			Mode:      "live",
			Baseline:  &racer.ReviewSnapshot{Kind: "cli"},
			Claims: []racer.ReviewClaim{{
				Kind:        "cli",
				Name:        "nexus-u-p1028",
				Endpoint:    tunnelEP,
				Operation:   opName,
				Accelerator: "A100",
				ObservedAt:  time.Now().UTC().Add(-6 * time.Minute),
			}},
		}
		info := &colab.CCUInfo{CurrentBalance: 500, ConsumptionRateHourly: 0, AssignmentsCount: 0}
		err := reviewCLIWithOpChecker(t.Context(), req, &out, nil, info, cliPublicOpChecker{
			lookupPubID: func(ep string) string {
				if ep == tunnelEP {
					return pubID
				}
				return ""
			},
			checkOp: func(_ context.Context, _ string, runtimeID string) (colab.PublicOperationStatus, *colab.ListedAssignment, error) {
				gotRTID = runtimeID
				if runtimeID != pubID {
					// 模拟真实谷歌接口：对隧道端点路径返回 404 -> (Succeeded, nil, nil)
					return colab.PublicOperationStatusSucceeded, nil, nil
				}
				return colab.PublicOperationStatusSucceeded, &colab.ListedAssignment{
					Endpoint:        tunnelEP,
					PublicRuntimeID: pubID,
					Accelerator:     "A100",
				}, nil
			},
		})
		if err != nil {
			t.Fatalf("复核失败: %v", err)
		}
		if gotRTID != pubID {
			t.Fatalf("P1-028 复现：checkOp 未还原旁路映射，错误传入 runtimeID=%q want=%q", gotRTID, pubID)
		}
		if len(out.Owned) != 1 || out.Owned[0].ColabEndpoint != tunnelEP {
			t.Fatalf("P1-028 复现：未找回云端存活卡！owned=%d uncertain=%v", len(out.Owned), out.Uncertain)
		}
	})

	t.Run("操作404过期后confirmAbsent使用旁路还原的nexus编号复查", func(t *testing.T) {
		var confirmedRTID string
		out := racer.ReviewSnapshot{Kind: "cli"}
		req := racer.ReviewRequest{
			AccountID: "acc-s65-p1028-404",
			Mode:      "live",
			Baseline:  &racer.ReviewSnapshot{Kind: "cli"},
			Claims: []racer.ReviewClaim{{
				Kind:        "cli",
				Name:        "nexus-u-p1028-404",
				Endpoint:    tunnelEP,
				Operation:   opName,
				Accelerator: "A100",
				ObservedAt:  time.Now().UTC().Add(-6 * time.Minute),
			}},
		}
		info := &colab.CCUInfo{CurrentBalance: 500, ConsumptionRateHourly: 0, AssignmentsCount: 0}
		notFoundErr := &colab.APIError{StatusCode: http.StatusNotFound, Message: "NOT_FOUND: Requested entity was not found"}
		err := reviewCLIWithOpChecker(t.Context(), req, &out, nil, info, cliPublicOpChecker{
			lookupPubID: func(ep string) string {
				if ep == tunnelEP {
					return pubID
				}
				return ""
			},
			checkOp: func(context.Context, string, string) (colab.PublicOperationStatus, *colab.ListedAssignment, error) {
				return 0, nil, notFoundErr
			},
			confirmAbsent: func(_ context.Context, runtimeID string) (bool, error) {
				confirmedRTID = runtimeID
				// 真实公开运行时仍存活，返回 absent=false
				return runtimeID != pubID, nil
			},
		})
		if err != nil {
			t.Fatalf("复核报错: %v", err)
		}
		if confirmedRTID != pubID {
			t.Fatalf("P1-028 复现：confirmAbsent 收到错误 runtimeID=%q want=%q", confirmedRTID, pubID)
		}
		if !out.Uncertain {
			t.Fatalf("P1-028 复现：真实公开运行时仍存活却未置 out.Uncertain=true！")
		}
	})
}

// TestS65_P1_029_CheckOpRunsBeforeLegacyInventoryCountCheck 验证 P1-029（S64-A10-04）：
// 当 /tun/m/ccu-info 先于 /tun/m/assignments 更新（AssignmentsCount=1, rows=0）时，
// reviewCLIWithOpChecker 必须先执行 checkOp 找回异步卡并合并后再核对计数与燃速，绝不可前置提前退出阻断止损释卡。
func TestS65_P1_029_CheckOpRunsBeforeLegacyInventoryCountCheck(t *testing.T) {
	const (
		realEP  = "gpu-g4-s-lagged01"
		rtID    = "nexus-s65-lagged01"
		opName  = "operations/op-s65-lagged01"
		cliName = "nexus-u-lagged01"
	)

	t.Run("ccu-info先更新为1而rows暂为空时由checkOp找回并消除冲突", func(t *testing.T) {
		checkOpCalls := 0
		out := racer.ReviewSnapshot{Kind: "cli"}
		req := racer.ReviewRequest{
			AccountID: "acc-s65-p1029",
			Mode:      "live",
			Baseline:  &racer.ReviewSnapshot{Kind: "cli"},
			Claims: []racer.ReviewClaim{{
				Kind:        "cli",
				Name:        cliName,
				Endpoint:    rtID,
				Operation:   opName,
				Accelerator: "G4",
				ObservedAt:  time.Now().UTC().Add(-15 * time.Second),
			}},
		}
		info := &colab.CCUInfo{
			CurrentBalance:        500,
			ConsumptionRateHourly: 12.35,
			AssignmentsCount:      1,
		}
		err := reviewCLIWithOpChecker(t.Context(), req, &out, nil, info, cliPublicOpChecker{
			checkOp: func(context.Context, string, string) (colab.PublicOperationStatus, *colab.ListedAssignment, error) {
				checkOpCalls++
				return colab.PublicOperationStatusSucceeded, &colab.ListedAssignment{
					Endpoint:        realEP,
					PublicRuntimeID: rtID,
					Accelerator:     "G4",
				}, nil
			},
		})
		if checkOpCalls != 1 {
			t.Fatalf("P1-029 复现：LegacyInventoryEndpoints 前置拦截导致 checkOpCalls=%d want=1 (err=%v)", checkOpCalls, err)
		}
		if err != nil {
			t.Fatalf("合并 checkOp 找回实例后计数一致，不应报错：%v", err)
		}
		if len(out.Owned) != 1 || out.Owned[0].ColabEndpoint != realEP {
			t.Fatalf("期望通过 checkOp 找回 1 张卡，实际 owned=%d", len(out.Owned))
		}
		if out.BillingConflict != nil {
			t.Fatalf("合并找回后不应残留 BillingConflict：%v", out.BillingConflict)
		}
	})

	t.Run("找回1张卡后计数仍多1张时既保留已找回卡供止损又保留BillingConflict与Uncertain", func(t *testing.T) {
		out := racer.ReviewSnapshot{Kind: "cli"}
		req := racer.ReviewRequest{
			AccountID: "acc-s65-p1029-extra",
			Mode:      "live",
			Baseline:  &racer.ReviewSnapshot{Kind: "cli"},
			Claims: []racer.ReviewClaim{{
				Kind:        "cli",
				Name:        cliName,
				Endpoint:    rtID,
				Operation:   opName,
				Accelerator: "G4",
				ObservedAt:  time.Now().UTC().Add(-15 * time.Second),
			}},
		}
		info := &colab.CCUInfo{
			CurrentBalance:        500,
			ConsumptionRateHourly: 24.70,
			AssignmentsCount:      2,
		}
		err := reviewCLIWithOpChecker(t.Context(), req, &out, nil, info, cliPublicOpChecker{
			checkOp: func(context.Context, string, string) (colab.PublicOperationStatus, *colab.ListedAssignment, error) {
				return colab.PublicOperationStatusSucceeded, &colab.ListedAssignment{
					Endpoint:        realEP,
					PublicRuntimeID: rtID,
					Accelerator:     "G4",
				}, nil
			},
		})
		if err != nil {
			t.Fatalf("已找回可止损卡时不应报错丢弃 Owned（应对标 reviewWebWithPeers 置 BillingConflict+Uncertain）：err=%v", err)
		}
		if len(out.Owned) != 1 || out.BillingConflict == nil || !out.Uncertain {
			t.Fatalf("期望保留 1 张可止损卡且同时标记 BillingConflict 与 Uncertain：owned=%d conflict=%v uncertain=%v", len(out.Owned), out.BillingConflict, out.Uncertain)
		}
	})
}
