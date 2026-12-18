package accounts

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS59AsyncQuotaReadyResetsStaleSubscriptionCooldown 验证：
//  1. 当账号异步配额项目经自动懒引导或手动设置落库为 ready（且配额项目非空）时，
//     若原订阅探测状态为 api_disabled / permission_denied / unavailable（即 != "ok"），
//     自动清空 SubscriptionAttemptedAt，打破 24 小时冷却，使下次同步或权益巡检立刻刷新真实订阅档位；
//  2. 若原订阅状态已是 "ok"，或引导结果并非 ready（如 tos_required / unavailable），
//     则完整保留原 SubscriptionAttemptedAt，不触发冗余查询。
func TestS59AsyncQuotaReadyResetsStaleSubscriptionCooldown(t *testing.T) {
	now := time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)
	ctx := context.Background()

	readRightsCache := func(t *testing.T, svc *Service, accID string) entitlementCache {
		t.Helper()
		var raw string
		if err := svc.store.SQL.QueryRowContext(ctx, `SELECT colab_entitlements FROM accounts WHERE id = ?`, accID).Scan(&raw); err != nil {
			t.Fatalf("读取账号权益缓存失败：%v", err)
		}
		return decodeEntitlements(raw)
	}

	seedSubscriptionCache := func(t *testing.T, svc *Service, accID, subStatus, subTier string) {
		t.Helper()
		stamp := formatISOUTC(now.Add(-10 * time.Minute))
		raw, err := json.Marshal(entitlementCache{
			AttemptedAt:             stamp,
			SubscriptionTier:        subTier,
			SubscriptionStatus:      subStatus,
			SubscriptionCheckedAt:   stamp,
			SubscriptionAttemptedAt: stamp,
			hardwareSnapshot: hardwareSnapshot{
				HardwareStatus:    "ok",
				HardwareCheckedAt: stamp,
				EligibleGPUs:      []string{"G4", "T4"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements = ? WHERE id = ?`, string(raw), accID); err != nil {
			t.Fatalf("写入历史订阅缓存失败：%v", err)
		}
	}

	t.Run("自动懒引导落库ready清空api_disabled等旧订阅24小时冷却", func(t *testing.T) {
		for _, oldStatus := range []string{"api_disabled", "permission_denied", "unavailable", ""} {
			t.Run("原状态_"+oldStatus, func(t *testing.T) {
				svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
				accID, _ := seedS58CLIAccount(t, svc, store, "A9测试号", "a9-s59@example.invalid", "compute")
				seedSubscriptionCache(t, svc, accID, oldStatus, "")

				before := readRightsCache(t, svc, accID)
				if oldStatus == "api_disabled" && before.subscriptionDue(now) {
					t.Fatal("测试前置条件错误：api_disabled 在 10 分钟前尝试过，引导前应处于 24 小时冷却中")
				}

				svc.SetAsyncQuotaBootstrapper(&s58MockBootstrapper{
					fn: func(ctx context.Context, accountID, preferredProjectID string) (*AsyncQuotaBootstrapResult, error) {
						return &AsyncQuotaBootstrapResult{
							ProjectID: "colab-auto-s5901",
							Source:    AsyncQuotaSourceAuto,
							Status:    AsyncQuotaStatusReady,
							Message:   "懒引导完成",
						}, nil
					},
				})
				out, err := svc.EnsureAccountAsyncQuota(ctx, accID, false)
				if err != nil || out == nil || out.AsyncAPIStatus != AsyncQuotaStatusReady {
					t.Fatalf("懒引导应成功就绪：out=%+v err=%v", out, err)
				}

				after := readRightsCache(t, svc, accID)
				if after.AsyncAPIStatus != AsyncQuotaStatusReady || after.AsyncQuotaProject != "colab-auto-s5901" {
					t.Fatalf("异步配额就绪状态落库异常：%+v", after)
				}
				if after.SubscriptionAttemptedAt != "" {
					t.Fatalf("原订阅状态=%q 在异步配额就绪后应清空 SubscriptionAttemptedAt，实际仍为 %q", oldStatus, after.SubscriptionAttemptedAt)
				}
				if !after.subscriptionDue(now) || !after.refreshDue(now) {
					t.Fatalf("清空冷却后应立即可重新探测真实订阅档位：subDue=%v refreshDue=%v", after.subscriptionDue(now), after.refreshDue(now))
				}
			})
		}
	})

	t.Run("手动set无引导器直存ready同样清空旧api_disabled冷却", func(t *testing.T) {
		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
		accID, _ := seedS58CLIAccount(t, svc, store, "B2手动号", "b2-s59@example.invalid", "compute")
		seedSubscriptionCache(t, svc, accID, "api_disabled", "")

		out, err := svc.SetupAccountAsyncQuota(ctx, accID, AsyncQuotaSetupInputBody{
			Action:         "set",
			QuotaProjectID: "colab-manual-s5902",
		}, "admin")
		if err != nil || out == nil || out.AsyncAPIStatus != AsyncQuotaStatusReady {
			t.Fatalf("手动设置配额项目应返回 ready：out=%+v err=%v", out, err)
		}
		after := readRightsCache(t, svc, accID)
		if after.SubscriptionAttemptedAt != "" || !after.subscriptionDue(now) {
			t.Fatalf("手动设置 ready 后应清空旧 api_disabled 冷却：%+v", after)
		}
	})

	t.Run("原订阅状态为ok或引导非ready时保留冷却不误清", func(t *testing.T) {
		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
		okAccID, _ := seedS58CLIAccount(t, svc, store, "已确认Pro号", "ok-s59@example.invalid", "compute")
		seedSubscriptionCache(t, svc, okAccID, "ok", "pro_plus")
		beforeOK := readRightsCache(t, svc, okAccID)

		tosAccID, _ := seedS58CLIAccount(t, svc, store, "条款待签号", "tos-s59@example.invalid", "compute")
		seedSubscriptionCache(t, svc, tosAccID, "api_disabled", "")
		beforeTOS := readRightsCache(t, svc, tosAccID)

		svc.SetAsyncQuotaBootstrapper(&s58MockBootstrapper{
			fn: func(ctx context.Context, accountID, preferredProjectID string) (*AsyncQuotaBootstrapResult, error) {
				if accountID == okAccID {
					return &AsyncQuotaBootstrapResult{
						ProjectID: "colab-auto-s5903",
						Source:    AsyncQuotaSourceAuto,
						Status:    AsyncQuotaStatusReady,
					}, nil
				}
				return &AsyncQuotaBootstrapResult{
					Status:  AsyncQuotaStatusTOSRequired,
					Message: "请先同意服务条款",
				}, nil
			},
		})

		if _, err := svc.EnsureAccountAsyncQuota(ctx, okAccID, false); err != nil {
			t.Fatalf("已确认订阅号引导失败：%v", err)
		}
		afterOK := readRightsCache(t, svc, okAccID)
		if afterOK.SubscriptionAttemptedAt != beforeOK.SubscriptionAttemptedAt || afterOK.subscriptionDue(now) {
			t.Fatalf("原订阅已为 ok 时不应清空冷却时间：before=%q after=%q", beforeOK.SubscriptionAttemptedAt, afterOK.SubscriptionAttemptedAt)
		}

		if _, err := svc.EnsureAccountAsyncQuota(ctx, tosAccID, false); err != nil {
			t.Fatalf("条款阻塞号引导失败：%v", err)
		}
		afterTOS := readRightsCache(t, svc, tosAccID)
		if afterTOS.SubscriptionAttemptedAt != beforeTOS.SubscriptionAttemptedAt {
			t.Fatalf("非 ready 状态不应清空原订阅冷却时间：before=%q after=%q", beforeTOS.SubscriptionAttemptedAt, afterTOS.SubscriptionAttemptedAt)
		}
	})

	t.Run("P2_3_已持续ready且项目号未变时保留24小时订阅冷却_项目号变更才清空", func(t *testing.T) {
		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
		accID, _ := seedS58CLIAccount(t, svc, store, "持续就绪号", "steady-s59@example.invalid", "compute")

		// 先写入已就绪项目 colab-steady-01 与 10 分钟前尝试过的 api_disabled（处于 24 小时订阅冷却内）。
		subStamp := formatISOUTC(now.Add(-10 * time.Minute))
		oldChecked := formatISOUTC(now.Add(-13 * time.Hour))
		raw, err := json.Marshal(entitlementCache{
			AttemptedAt:             subStamp,
			SubscriptionStatus:      "api_disabled",
			SubscriptionAttemptedAt: subStamp,
			AsyncQuotaProject:       "colab-steady-01",
			AsyncQuotaSource:        AsyncQuotaSourceAuto,
			AsyncAPIStatus:          AsyncQuotaStatusReady,
			AsyncCheckedAt:          oldChecked,
			AsyncAttemptedAt:        oldChecked,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements = ? WHERE id = ?`, string(raw), accID); err != nil {
			t.Fatal(err)
		}

		// 1. 12 小时后例行复检仍返回同一个就绪项目 colab-steady-01：不得清空 SubscriptionAttemptedAt（避免 24h 缩为 12h）。
		targetProj := "colab-steady-01"
		svc.SetAsyncQuotaBootstrapper(&s58MockBootstrapper{
			fn: func(ctx context.Context, accountID, preferredProjectID string) (*AsyncQuotaBootstrapResult, error) {
				return &AsyncQuotaBootstrapResult{
					ProjectID: targetProj,
					Source:    AsyncQuotaSourceAuto,
					Status:    AsyncQuotaStatusReady,
				}, nil
			},
		})
		if _, err := svc.EnsureAccountAsyncQuota(ctx, accID, false); err != nil {
			t.Fatalf("例行复检失败：%v", err)
		}
		afterSteady := readRightsCache(t, svc, accID)
		if afterSteady.SubscriptionAttemptedAt != subStamp || afterSteady.subscriptionDue(now) {
			t.Fatalf("P2-3 复现：已持续 ready 且项目号未变时不应清空 24 小时订阅冷却，before=%q after=%q", subStamp, afterSteady.SubscriptionAttemptedAt)
		}

		// 2. 若配额项目编号切换为新项目 colab-steady-02：应立即清空 SubscriptionAttemptedAt 以便重查订阅档位。
		targetProj = "colab-steady-02"
		if _, err := svc.EnsureAccountAsyncQuota(ctx, accID, true); err != nil {
			t.Fatalf("切换新项目强制引导失败：%v", err)
		}
		afterChanged := readRightsCache(t, svc, accID)
		if afterChanged.AsyncQuotaProject != "colab-steady-02" || afterChanged.SubscriptionAttemptedAt != "" || !afterChanged.subscriptionDue(now) {
			t.Fatalf("配额项目变更后应清空旧订阅冷却以便刷新档位：%+v", afterChanged)
		}
	})
}
