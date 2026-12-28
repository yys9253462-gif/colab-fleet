// 本文件验证 pool_adapter 在演练模式下的系统内存模拟观测与实机模式下 poolTelemetry 三字段透传。
package app

import (
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS85PoolTelemetryPassthroughRAM 验证实机遥测转换函数 poolTelemetry 准确透传 RAM 三字段并安全处理空值。
func TestS85PoolTelemetryPassthroughRAM(t *testing.T) {
	if got := poolTelemetry(nil); got != nil {
		t.Fatalf("nil 原始遥测应返回 nil，实际 %+v", got)
	}

	temp := 54.0
	observed := poolTelemetry(&colab.NodeTelemetry{
		VRAMTotalGB:     22.49,
		VRAMUsedGB:      4.5,
		GPUUtilPercent:  25.0,
		GPUTemperatureC: &temp,
		DiskTotalGB:     236.0,
		DiskUsedGB:      41.0,
		RAMTotalGB:      52.0,
		RAMAvailGB:      51.0,
		RAMObserved:     true,
	})
	if observed == nil || observed.RAMTotalGB != 52.0 || observed.RAMAvailGB != 51.0 || !observed.RAMObserved {
		t.Fatalf("poolTelemetry 未正确透传已观测 RAM 字段: %+v", observed)
	}

	unobserved := poolTelemetry(&colab.NodeTelemetry{
		VRAMTotalGB: 22.49,
		DiskTotalGB: 236.0,
		RAMObserved: false,
	})
	if unobserved == nil || unobserved.RAMObserved || unobserved.RAMTotalGB != 0 || unobserved.RAMAvailGB != 0 {
		t.Fatalf("poolTelemetry 未观测 RAM 应保持零值与 false: %+v", unobserved)
	}
}

// TestS85SimulationKeepAliveReturnsTierRAM 验证演练模式 PingKeepAlive 按 GPU 档位返回模拟 RAM 观测，并尊重节点已存总内存。
func TestS85SimulationKeepAliveReturnsTierRAM(t *testing.T) {
	ctx := t.Context()
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	now := core.UTCNowISO()

	cases := []struct {
		nodeID        string
		gpuType       string
		storedRAM     float64
		wantTotalRAM  float64
		wantAvailRAM  float64
	}{
		{"sim-l4", "L4-24GB", 0, 50.0, 42.5},
		{"sim-g4", "G4-Blackwell-96GB", 0, 170.0, 144.5},
		{"sim-custom", "RTX-4090", 128.0, 128.0, 108.8},
	}

	for _, tc := range cases {
		if _, err := a.Store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, disk_total_gb, ram_total_gb, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES (?, ?, 'colab', ?, 24.0, 195.0, ?, 'running', 'simulation', ?, ?, ?)`,
			tc.nodeID, "演练卡-"+tc.nodeID, tc.gpuType, tc.storedRAM, now, now, now,
		); err != nil {
			t.Fatalf("写入演练节点 %s 失败: %v", tc.nodeID, err)
		}

		res, err := a.bridge.PingKeepAlive(ctx, pool.KeepAliveRequest{
			NodeID: tc.nodeID,
			Mode:   string(core.ModeSimulation),
		})
		if err != nil || !res.Alive || res.Telemetry == nil {
			t.Fatalf("演练节点 %s 保活返回异常: res=%+v err=%v", tc.nodeID, res, err)
		}
		if !res.Telemetry.RAMObserved || res.Telemetry.RAMTotalGB != tc.wantTotalRAM || res.Telemetry.RAMAvailGB != tc.wantAvailRAM {
			t.Fatalf("演练节点 %s 模拟 RAM 不符: got=(%.2f, %.2f, %v) want=(%.2f, %.2f, true)",
				tc.nodeID, res.Telemetry.RAMTotalGB, res.Telemetry.RAMAvailGB, res.Telemetry.RAMObserved,
				tc.wantTotalRAM, tc.wantAvailRAM)
		}
	}
}
