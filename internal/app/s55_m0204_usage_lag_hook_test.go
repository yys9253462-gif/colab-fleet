package app

import (
	"errors"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS55M0204CLIUsageLaggedBoundary 验证 S55-P1-05（M02-04）应用层用量滞后判定与接线边界：
// 1）cliUsageLagged 准确识别官方用量实例计数落后于可见会话清单的场景；
// 2）滞后快照认领到准确同名迟到卡时仍交付 Owned 供引擎回收，且未认领出任何卡时必标 Uncertain=true 并报错；
// 3）待主代理合入 s55-racer 后，在 reviewCLI 补齐 1 行 out.UsageLagged = lagged 即可同步在下方断言 out.UsageLagged == true。
func TestS55M0204CLIUsageLaggedBoundary(t *testing.T) {
	if !cliUsageLagged(&colab.CCUInfo{AssignmentsCount: 0}, 1) {
		t.Fatal("官方计数小于清单行数时必须判定为用量滞后")
	}
	if cliUsageLagged(&colab.CCUInfo{AssignmentsCount: 1}, 1) {
		t.Fatal("官方计数等于清单行数时不应判定为用量滞后")
	}
	if cliUsageLagged(nil, 1) {
		t.Fatal("空用量对象不应判定为滞后")
	}

	req := racer.ReviewRequest{
		AccountID: "acc-m0204",
		Mode:      "live",
		Baseline:  &racer.ReviewSnapshot{Kind: "cli"},
		Claims: []racer.ReviewClaim{{
			Kind: "cli", Name: "nexus-m0204", Accelerator: "G4", Region: "JP", ObservedAt: time.Now().UTC(),
		}},
	}

	t.Run("滞后快照命中准确同名迟到卡时仍认领出Owned供引擎回收", func(t *testing.T) {
		var out racer.ReviewSnapshot
		rows := []colab.CLIListedSession{{Name: "nexus-m0204", Endpoint: "ep-m0204", Accelerator: "G4"}}
		info := &colab.CCUInfo{AssignmentsCount: 0, ConsumptionRateHourly: 0}
		if err := reviewCLI(req, &out, rows, info); err != nil {
			t.Fatalf("滞后快照认领同名卡不应报错：%v", err)
		}
		if len(out.Owned) != 1 || out.Owned[0].ColabEndpoint != "ep-m0204" {
			t.Fatalf("滞后快照应认领出同名卡 ep-m0204，实际 owned=%d", len(out.Owned))
		}
		if !out.UsageLagged {
			t.Fatal("滞后快照认领同名卡后必须同步设置 out.UsageLagged=true，禁止引擎误解除待核对隔离")
		}
	})

	t.Run("滞后快照未认领到同名卡时必须标Uncertain并报预检用量滞后错", func(t *testing.T) {
		var out racer.ReviewSnapshot
		rows := []colab.CLIListedSession{{Name: "foreign-session", Endpoint: "ep-foreign", Accelerator: "G4"}}
		info := &colab.CCUInfo{AssignmentsCount: 0, ConsumptionRateHourly: 0}
		err := reviewCLI(req, &out, rows, info)
		if !out.Uncertain || !errors.Is(err, colab.ErrAllocationPreflight) || !errors.Is(err, colab.ErrCLIUsageRead) {
			t.Fatalf("滞后快照无认领卡时必须标 Uncertain 且返回预检与用量读错，实际 uncertain=%v err=%v", out.Uncertain, err)
		}
	})
}
