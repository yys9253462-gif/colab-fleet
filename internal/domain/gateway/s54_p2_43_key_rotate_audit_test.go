package gateway

import (
	"errors"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54S53P243RotateKeyProtectsHistoryPrefixRateLimitAndCipherReadback 验证 S53-P2-43：
// 1) 普通密钥与已解绑受限密钥原地轮换时，仅同步活跃部署的 api_key_prefix，绝不篡改 stopped/failed 历史部署前缀；
// 2) 原地轮换同一密钥 ID 时保留单机本分钟限流窗口计数（与固定密钥和共享限流器一致）；
// 3) 已解绑受限密钥（fixed_model=” && fixed_mode!=”）同样强制静态加密回读校验，缺 Vault 时回滚保留旧密钥。
func TestS54S53P243RotateKeyProtectsHistoryPrefixRateLimitAndCipherReadback(t *testing.T) {
	t.Run("普通密钥与已解绑受限密钥轮换保留历史前缀与本分钟限流", func(t *testing.T) {
		for _, kind := range []string{"ordinary", "unpinned_restricted"} {
			t.Run(kind, func(t *testing.T) {
				svc, store, _, _, _ := openPhase2GatewayEnv(t, core.ModeSimulation)
				WithVault(core.NewVaultWithSecret(t.TempDir(), "FAKE-S54-P243-KEY-TEST-ONLY"))(svc)
				ctx := t.Context()

				created, err := svc.CreateKey(ctx, GatewayKeyCreateInput{
					Name:          "轮换审计测试密钥-" + kind,
					Scopes:        []string{"chat"},
					AllowedModels: []string{"org/demo"},
					RateLimitRPM:  1,
				})
				if err != nil {
					t.Fatal(err)
				}
				if kind == "unpinned_restricted" {
					if _, err := store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET fixed_mode='simulation', fixed_model='' WHERE id=?`, created.Key.ID); err != nil {
						t.Fatal(err)
					}
				}

				for _, status := range []string{"running", "starting", "stopped", "failed"} {
					nid := kind + "-" + status
					seedR29NodeAndDep(t, svc, nid, "http://example.test", "org/demo", "openai-chat", "simulation", "{}", core.UTCNowISO(), false)
					if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET api_key_id=?, api_key_prefix=?, status=? WHERE node_id=?`,
						created.Key.ID, created.Key.KeyPrefix, status, nid); err != nil {
						t.Fatal(err)
					}
				}

				// 先消耗本分钟唯一的 1 次限流配额
				if _, err := svc.VerifyGatewayKey(ctx, created.RawKey, "chat"); err != nil {
					t.Fatalf("首次鉴权应成功: %v", err)
				}

				rotated, err := svc.RotateKey(ctx, created.Key.ID)
				if err != nil {
					t.Fatalf("轮换密钥失败: %v", err)
				}
				if rotated.RawKey == "" || rotated.RawKey == created.RawKey {
					t.Fatalf("轮换未产生新明文密钥: %+v", rotated)
				}

				// 产品约定：启用态轮换后 GetKey 仍明文回显新密钥
				if got, err := svc.GetKey(ctx, created.Key.ID); err != nil || got.RawKey != rotated.RawKey {
					t.Fatalf("轮换后启用密钥应明文回显新密钥: got=%q want=%q err=%v", got.RawKey, rotated.RawKey, err)
				}

				// 校验 1：仅活跃部署（running/starting）更新为新前缀，已停服历史部署（stopped/failed）完整保留旧前缀
				var matched int
				if err := store.Reader().QueryRowContext(
					ctx,
					`SELECT COUNT(*) FROM recipe_deployments
					 WHERE api_key_id = ?
					   AND api_key_prefix = CASE WHEN status IN ('running','starting') THEN ? ELSE ? END`,
					created.Key.ID, rotated.Key.KeyPrefix, created.Key.KeyPrefix,
				).Scan(&matched); err != nil || matched != 4 {
					t.Fatalf("%s 轮换应仅更新活跃部署前缀并保留历史部署前缀，匹配 %d/4，err=%v", kind, matched, err)
				}

				// 校验 2：旧密钥即刻失效，新密钥仍继承同一密钥 ID 本分钟已消耗限流额度
				if _, err := svc.VerifyGatewayKey(ctx, created.RawKey, "chat"); !errors.Is(err, ErrKeyUnauthorized) {
					t.Fatalf("旧密钥应立即失效，实际 %v", err)
				}
				if _, err := svc.VerifyGatewayKey(ctx, rotated.RawKey, "chat"); !errors.Is(err, ErrRateLimited) {
					t.Fatalf("%s 原地轮换不得清空单机本分钟限流窗口，期望 ErrRateLimited，实际 %v", kind, err)
				}
			})
		}
	})

	t.Run("已解绑受限密钥缺少加密保险箱时拒绝轮换并保留旧密钥", func(t *testing.T) {
		svc, store, _, _, _ := openPhase2GatewayEnv(t, core.ModeSimulation)
		// 刻意不注入 Vault
		ctx := t.Context()

		created, err := svc.CreateKey(ctx, GatewayKeyCreateInput{
			Name:          "无Vault受限密钥",
			Scopes:        []string{"chat"},
			AllowedModels: []string{"org/demo"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET fixed_mode='simulation', fixed_model='' WHERE id=?`, created.Key.ID); err != nil {
			t.Fatal(err)
		}

		rotated, err := svc.RotateKey(ctx, created.Key.ID)
		if !errors.Is(err, ErrInvalidRequest) || rotated.RawKey != "" {
			t.Fatalf("已解绑受限密钥缺静态加密回读时应拒绝轮换，实际 raw=%q err=%v", rotated.RawKey, err)
		}
		if _, err := svc.VerifyGatewayKey(ctx, created.RawKey, "chat"); err != nil {
			t.Fatalf("轮换失败回滚后原受限密钥必须保持有效，实际 %v", err)
		}
	})
}
