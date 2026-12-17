package recipes

import (
	"errors"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

// TestS54S53P245ReloadKeyFallbackCoversUnpinnedAndInFlightFixed 验证原地重配下发窄窗口内：
// 1) 已解绑的受限独立密钥（fixed_mode 非空、fixed_model 为空）被停用或过期时，平滑回退签发新独立密钥，不误杀新进程；
// 2) 预检时为独立密钥、在途被同模型另一卡切换为固定密钥并随后停用/过期时，同样平滑回退签发新独立密钥；
// 3) 跨模型重载在途目标模型新出现固定密钥并随即停用时，同样平滑回退签发新独立密钥。
func TestS54S53P245ReloadKeyFallbackCoversUnpinnedAndInFlightFixed(t *testing.T) {
	t.Run("已解绑受限独立密钥下发期间停用与过期平滑回退", func(t *testing.T) {
		for _, tc := range []struct{ name, change string }{
			{"停用", "enabled=0"},
			{"过期", "expires_at='2001-01-01T00:00:00Z'"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, st, _, dep := modelKeyLiveFixture(t)
				ctx := t.Context()
				// 解除固定密钥，使当前部署持有 fixed_mode='live', fixed_model='' 的受限独立密钥
				if _, err := s.SetFixedModelKey(ctx, dep.ID, false, "", "test"); err != nil {
					t.Fatalf("关闭固定密钥失败: %v", err)
				}
				oldKeyID := *dep.GatewayAccess.APIKeyID
				calls := 0
				s.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
					calls++
					if calls == 1 {
						if _, err := st.SQL.Exec("UPDATE gateway_keys SET rate_limit_rpm=29,"+tc.change+" WHERE id=?", oldKeyID); err != nil {
							t.Fatal(err)
						}
					}
					return "ok", "", 0, nil
				})
				next, err := s.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{
					Params:        map[string]any{"steps": 31},
					ForceOverride: true,
				}, "", "test")
				after := readTuningState(t, st, dep.ID)
				if err != nil || calls != 1 || after.status != "stopped" || next.Deployment.Status != "starting" {
					t.Fatalf("已解绑受限独立密钥在途%s应保留新进程并平滑回退，执行次数=%d 旧状态=%s 错误=%v", tc.name, calls, after.status, err)
				}
				d := next.Deployment
				if d.GatewayAccess == nil || d.GatewayAccess.APIKey == nil || *d.GatewayAccess.APIKeyID == oldKeyID {
					t.Fatalf("应签发新的可用独立密钥，实际 %+v", d.GatewayAccess)
				}
				if !strings.Contains(next.Message, "独立密钥") || !strings.Contains(d.GatewayAccess.KeyNotice, "独立密钥") {
					t.Errorf("返回提示应说明已改用独立密钥: msg=%q notice=%q", next.Message, d.GatewayAccess.KeyNotice)
				}
				live := gateway.NewService(st, gateway.WithDefaultMode(core.ModeLive))
				k, vErr := live.VerifyGatewayKey(ctx, *d.GatewayAccess.APIKey, "videos")
				if vErr != nil || k.FixedMode != dep.Mode || k.RateLimitRPM != 29 {
					t.Fatalf("回退签发的新独立密钥鉴权或策略继承异常: k=%+v err=%v", k, vErr)
				}
				if _, oldErr := live.VerifyGatewayKey(ctx, *dep.GatewayAccess.APIKey, "videos"); !errors.Is(oldErr, gateway.ErrKeyUnauthorized) && !errors.Is(oldErr, gateway.ErrKeyExpired) {
					t.Fatalf("旧已解绑密钥不应被恢复可用，实际 err=%v", oldErr)
				}
			})
		}
	})

	t.Run("预检为独立密钥在途切换为固定密钥后停用平滑回退", func(t *testing.T) {
		s, st, _, dep := modelKeyLiveFixture(t)
		ctx := t.Context()
		// 先关闭固定密钥让 dep 变为独立密钥，再在 b 卡部署同模型独立部署
		if _, err := s.SetFixedModelKey(ctx, dep.ID, false, "", "test"); err != nil {
			t.Fatal(err)
		}
		reqB := modelKeyRequest("b")
		reqB.FixedModelKey = false
		other, err := s.DeployRecipe(ctx, reqB, "", "test")
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		s.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
			calls++
			if calls == 1 {
				// 模拟在途 b 卡开启固定密钥（自动把 dep 切到 b 的固定密钥），紧接着该固定密钥被停用
				fixedOther, pErr := s.SetFixedModelKey(ctx, other.ID, true, "", "test")
				if pErr != nil {
					t.Fatalf("在途开启固定密钥失败: %v", pErr)
				}
				if _, uErr := st.SQL.Exec("UPDATE gateway_keys SET enabled=0 WHERE id=?", *fixedOther.GatewayAccess.APIKeyID); uErr != nil {
					t.Fatal(uErr)
				}
			}
			return "ok", "", 0, nil
		})
		next, err := s.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{
			Params:        map[string]any{"steps": 33},
			ForceOverride: true,
		}, "", "test")
		if err != nil || calls != 1 || next.Deployment.Status != "starting" {
			t.Fatalf("在途切换固定密钥并停用时应平滑回退而不误杀新进程，calls=%d err=%v", calls, err)
		}
		if next.Deployment.FixedModelKey || next.Deployment.GatewayAccess.APIKey == nil {
			t.Fatalf("应回退为可用独立密钥，实际 fixed=%v keyNil=%v", next.Deployment.FixedModelKey, next.Deployment.GatewayAccess.APIKey == nil)
		}
	})

	t.Run("跨模型重载在途目标模型新建固定密钥并停用平滑回退", func(t *testing.T) {
		s, st, _, dep := modelKeyLiveFixture(t)
		ctx := t.Context()
		const nextModel = "fixture/target-v2"
		calls := 0
		s.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
			calls++
			if calls == 1 {
				// 模拟在途另一张卡部署了目标模型 nextModel 并启用了固定密钥，随即被停用
				reqB := modelKeyRequest("b")
				reqB.Params = map[string]any{"model_id": nextModel}
				reqB.FixedModelKey = true
				other, dErr := s.DeployRecipe(ctx, reqB, "", "test")
				if dErr != nil {
					t.Fatalf("在途部署目标模型失败: %v", dErr)
				}
				if _, uErr := st.SQL.Exec("UPDATE gateway_keys SET enabled=0 WHERE id=?", *other.GatewayAccess.APIKeyID); uErr != nil {
					t.Fatal(uErr)
				}
			}
			return "ok", "", 0, nil
		})
		next, err := s.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{
			Params:        map[string]any{"model_id": nextModel},
			ForceOverride: true,
		}, "", "test")
		if err != nil || calls != 2 || next.Deployment.Status != "starting" {
			t.Fatalf("跨模型重载在途目标模型固定密钥停用时应平滑回退（不应触发第3次清理孤儿端口），calls=%d err=%v", calls, err)
		}
		if next.Deployment.ModelName != nextModel || next.Deployment.FixedModelKey || next.Deployment.GatewayAccess.APIKey == nil {
			t.Fatalf("跨模型回退应产出目标模型的可用独立密钥，实际 model=%q fixed=%v", next.Deployment.ModelName, next.Deployment.FixedModelKey)
		}
	})
}
