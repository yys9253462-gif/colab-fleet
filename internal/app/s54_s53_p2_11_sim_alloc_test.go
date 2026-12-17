package app

import (
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
)

// TestS54S53P211SimulationAllocatorMatchesAdmissionRules 验证 S53-P2-11：
// 演练模式分配器必须与抢卡准入规则一致：
// 1）不限容量 A100 在 MinVRAMGB > 40 时分配 A100-80GB 而非固定 40GB；
// 2）TPU 档位保留 TPU 型号绝不回退 L4-24GB；
// 3）多档列表中首档显存低于下限时跳过并选用满足下限的后续档位。
func TestS54S53P211SimulationAllocatorMatchesAdmissionRules(t *testing.T) {
	ctx := t.Context()
	app := newTestApp(t, core.RoleAll, core.ModeSimulation)
	now := core.UTCNowISO()
	if _, err := app.Store.SQL.ExecContext(ctx, `INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES
			('acc-sim-p211', '演练号', 'sim-p211@example.invalid', 'pro_plus', 'compute', 'active', 200, 200, ?, ?),
			('acc-sim-p211-tpu', '演练号TPU', 'sim-p211-tpu@example.invalid', 'pro_plus', 'compute', 'active', 200, 200, ?, ?)`, now, now, now, now); err != nil {
		t.Fatal(err)
	}
	bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)

	t.Run("不限容量A100加60GB下限分配A100-80GB且演练1轮入池", func(t *testing.T) {
		res, err := bridge.Allocate(ctx, racer.AllocateRequest{
			Mode:        string(core.ModeSimulation),
			AccountID:   "acc-sim-p211",
			GPUPriority: []string{"A100"},
			MinVRAMGB:   60,
		})
		if err != nil || res == nil {
			t.Fatalf("演练分配失败：err=%v res=%+v", err, res)
		}
		if res.GPUType != "A100-80GB" || res.VerifiedVRAMGB < 60 {
			t.Fatalf("不限容量 A100 在 60GB 下限时应分出 A100-80GB，实际 GPUType=%q VRAM=%.1f", res.GPUType, res.VerifiedVRAMGB)
		}

		task, err := app.Racer.StartTask(ctx, racer.StartRacerRequest{
			Name:            "演练A100-60GB",
			AccountIDs:      []string{"acc-sim-p211"},
			GPUPriority:     []string{"A100"},
			MinVRAMGB:       60,
			MaxAttempts:     2,
			IntervalSeconds: 0.05,
			ExecuteSync:     true,
		}, "sim-tester")
		if err != nil || task.Status != "succeeded" || task.DowngradeRejections != 0 {
			t.Fatalf("演练不限容量 A100（MinVRAMGB=60）应 1 轮直过且零降级拦截，实际 err=%v status=%s downgrades=%d", err, task.Status, task.DowngradeRejections)
		}
	})

	t.Run("TPU档位不回退L4且演练1轮入池", func(t *testing.T) {
		res, err := bridge.Allocate(ctx, racer.AllocateRequest{
			Mode:        string(core.ModeSimulation),
			AccountID:   "acc-sim-p211",
			GPUPriority: []string{"V5E1"},
		})
		if err != nil || res == nil {
			t.Fatalf("演练分配 TPU 失败：err=%v res=%+v", err, res)
		}
		if res.GPUType != "V5E1" {
			t.Fatalf("TPU 档位 V5E1 绝不可回退 L4，实际 GPUType=%q", res.GPUType)
		}

		task, err := app.Racer.StartTask(ctx, racer.StartRacerRequest{
			Name:            "演练TPU-V5E1",
			AccountIDs:      []string{"acc-sim-p211-tpu"},
			GPUPriority:     []string{"V5E1"},
			MaxAttempts:     2,
			IntervalSeconds: 0.05,
			ExecuteSync:     true,
		}, "sim-tester")
		if err != nil || task.Status != "succeeded" || task.DowngradeRejections != 0 {
			t.Fatalf("演练 TPU V5E1 应 1 轮直过且零降级拦截，实际 err=%v status=%s downgrades=%d", err, task.Status, task.DowngradeRejections)
		}
	})

	t.Run("多档列表首档低于下限时跳过并选用满足下限的后续档位", func(t *testing.T) {
		res, err := bridge.Allocate(ctx, racer.AllocateRequest{
			Mode:        string(core.ModeSimulation),
			AccountID:   "acc-sim-p211",
			GPUPriority: []string{"T4-16GB", "A100-80GB"},
			MinVRAMGB:   48,
		})
		if err != nil || res == nil {
			t.Fatalf("演练分配失败：err=%v", err)
		}
		if res.GPUType != "A100-80GB" || res.VerifiedVRAMGB < 48 {
			t.Fatalf("首档 T4 低于 48GB 下限时应选用 A100-80GB，实际 GPUType=%q VRAM=%.1f", res.GPUType, res.VerifiedVRAMGB)
		}
	})
}
