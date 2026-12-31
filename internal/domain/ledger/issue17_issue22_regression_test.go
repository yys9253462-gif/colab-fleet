// 本文件为议题 #17（逐卡在途估算与续航同源）及议题 #22（今日已耗官方实扣与本地停机估算结构化拆分及导出口径）回归测试。
package ledger

import (
	"context"
	"encoding/csv"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestIssue17_PoolRunwayOverviewAndAccountRunwayParity(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return now })

	nowISO := now.Format(time.RFC3339)
	obs4hAgo := now.Add(-4 * time.Hour).Format(time.RFC3339)
	start10mAgo := now.Add(-10 * time.Minute).Format(time.RFC3339)
	start3hAgo := now.Add(-3 * time.Hour).Format(time.RFC3339)

	// 1. 核心场景：余额 5 CU、4 小时前观测、刚开卡 10 分钟 L4（2.73 CU/h）+ 零费率免费 T4 混跑。
	// 2. 错峰与未确认停机场景：账号 2 余额 10 CU、4 小时前观测、老卡 3h 前开（2.0，停机未确认）+ 新卡 10m 前开（2.73）。
	// 3. 起点不明场景：账号 3 余额 5 CU、4 小时前观测、游离卡 10m 前才发现且无官方开卡时间。
	// 4. 起点不明但余额已归零场景：账号 4 余额 0 CU、4 小时前观测、游离卡 10m 前发现。
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, last_cu_observed_at, created_at, updated_at) VALUES
		('acc-17-core', '刚开卡号', 'core17@example.invalid', 'pro', 'compute', 'active', 5.0, 5.0, ?, ?, ?),
		('acc-17-stagger', '错峰停机未确认号', 'stagger17@example.invalid', 'pro', 'compute', 'active', 10.0, 10.0, ?, ?, ?),
		('acc-17-unknown', '起点不明有余号', 'unk17@example.invalid', 'pro', 'compute', 'active', 5.0, 5.0, ?, ?, ?),
		('acc-17-unknown-zero', '起点不明零余号', 'unkzero17@example.invalid', 'pro', 'compute', 'active', 0.0, 5.0, ?, ?, ?)`,
		obs4hAgo, obs4hAgo, nowISO,
		obs4hAgo, obs4hAgo, nowISO,
		obs4hAgo, obs4hAgo, nowISO,
		obs4hAgo, obs4hAgo, nowISO,
	); err != nil {
		t.Fatalf("写入测试账号失败：%v", err)
	}

	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, cu_per_hour, zero_cu_t4, status, verified_stopped, mode, last_heartbeat_at, created_at, updated_at, runtime_started_at) VALUES
		('node-race-17-l4', '刚开L4', 'colab', 'acc-17-core', 'L4-24GB', 2.73, 0, 'running', 0, 'live', ?, ?, ?, ?),
		('node-race-17-free', '免费T4', 'colab', 'acc-17-core', 'T4-16GB', 0.0, 1, 'running', 0, 'live', ?, ?, ?, ?),
		('node-race-17-unverified', '未确认停机卡', 'colab', 'acc-17-stagger', 'T4-16GB', 2.0, 0, 'stopped', 0, 'live', ?, ?, ?, ?),
		('node-adopt-17-new', '新开卡', 'colab', 'acc-17-stagger', 'L4-24GB', 2.73, 0, 'running', 0, 'live', ?, ?, ?, ?),
		('node-orphan-17-unk', '游离起点不明卡', 'colab', 'acc-17-unknown', 'L4-24GB', 2.73, 0, 'running', 0, 'live', ?, ?, ?, NULL),
		('node-orphan-17-unk0', '游离零余卡', 'colab', 'acc-17-unknown-zero', 'L4-24GB', 2.73, 0, 'running', 0, 'live', ?, ?, ?, NULL)`,
		nowISO, start10mAgo, nowISO, start10mAgo,
		nowISO, start3hAgo, nowISO, start3hAgo,
		nowISO, start3hAgo, nowISO, start3hAgo,
		nowISO, start10mAgo, nowISO, start10mAgo,
		nowISO, start10mAgo, nowISO,
		nowISO, start10mAgo, nowISO,
	); err != nil {
		t.Fatalf("写入测试节点失败：%v", err)
	}

	overview, err := ComputePoolRunwayOverview(ctx, env.store.Reader(), "live", now)
	if err != nil {
		t.Fatalf("ComputePoolRunwayOverview 失败：%v", err)
	}

	// 核验账号 1（核心用例）：5 CU，刚开 10 分钟 L4（2.73 CU/h）=> 在途 0.455 CU，预计可用 4.545 CU，续航 1.7h（绝非 0h）。
	dCore := overview.AccountDetails["acc-17-core"]
	if math.Abs(dCore.InflightCU-0.455) > 1e-4 || math.Abs(dCore.EstimatedAvailableCU-4.545) > 1e-4 {
		t.Fatalf("刚开 10 分钟单卡在途/预计可用异常：inflight=%.4f avail=%.4f（期望 0.455 / 4.545）", dCore.InflightCU, dCore.EstimatedAvailableCU)
	}
	if dCore.CurrentRunwayHours == nil || *dCore.CurrentRunwayHours != 1.7 {
		t.Fatalf("刚开 10 分钟单卡续航应为 1.7h（精确 1.665h，而非 0h），实际 %+v", dCore.CurrentRunwayHours)
	}

	// 验证单账号接口 ComputeAccountRunway 与全池 ComputePoolRunwayOverview 100% 同源。
	singleCore, err := ComputeAccountRunway(ctx, env.store.Reader(), "acc-17-core", "live", nil, 5.0, obs4hAgo, 2.73, true, now)
	if err != nil {
		t.Fatalf("ComputeAccountRunway 失败：%v", err)
	}
	if singleCore.CurrentRunwayHours == nil || *singleCore.CurrentRunwayHours != *dCore.CurrentRunwayHours ||
		math.Abs(singleCore.InflightCU-dCore.InflightCU) > 1e-4 {
		t.Fatalf("单账号续航与全池视图不一致：single=%+v pool=%+v", singleCore, dCore)
	}

	// 核验账号 2（错峰 + 未确认停机保守计费）：2.0*2h(封顶) + 2.73*(10/60)h = 4.455 CU，可用 5.545 / 4.73 = 1.1723h => 1.2h。
	dStagger := overview.AccountDetails["acc-17-stagger"]
	if math.Abs(dStagger.InflightCU-4.455) > 1e-4 || math.Abs(dStagger.EstimatedAvailableCU-5.545) > 1e-4 {
		t.Fatalf("多卡错峰+未确认停机在途/预计可用异常：inflight=%.4f avail=%.4f（期望 4.455 / 5.545）", dStagger.InflightCU, dStagger.EstimatedAvailableCU)
	}
	if dStagger.CurrentRunwayHours == nil || *dStagger.CurrentRunwayHours != 1.2 {
		t.Fatalf("多卡错峰+未确认停机续航应为 1.2h，实际 %+v", dStagger.CurrentRunwayHours)
	}

	// 核验账号 3（观测后新发现且无官方开卡时间）：明确标记 HasUnknownInflightStart 且续航返回 nil。
	dUnk := overview.AccountDetails["acc-17-unknown"]
	if !dUnk.HasUnknownInflightStart || dUnk.CurrentRunwayHours != nil {
		t.Fatalf("上次观测后才发现且起点不明的游离卡必须明确未知续航，实际=%+v", dUnk)
	}

	// 核验账号 4（起点不明但账面余额本身已为 0）：确定返回 0.0h。
	dUnk0 := overview.AccountDetails["acc-17-unknown-zero"]
	if !dUnk0.HasUnknownInflightStart || dUnk0.CurrentRunwayHours == nil || *dUnk0.CurrentRunwayHours != 0.0 {
		t.Fatalf("账面余额已为 0 时续航应明确为 0.0h，实际=%+v", dUnk0)
	}
}

func TestIssue22_LedgerSummaryOfficialVsEstimatedSplitAndExport(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	todayISO := now.Format(time.RFC3339)
	todayNonCanon := "2026-12-31T20:00:00+08:00" // 对应 UTC 12:00，覆盖精确 UTC 聚合路径

	seedAcc := func(t *testing.T, env *ledgerTestEnv) {
		t.Helper()
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
			VALUES ('acc-22', '对账测试号', 'acc22@example.invalid', 'pro', 'compute', 'active', 50.0, 50.0, ?, ?)`,
			todayISO, todayISO); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name      string
		timestamp string
	}{
		{"标准UTC快路径", todayISO},
		{"带时区偏移精确UTC路径", todayNonCanon},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 场景 A：当天仅有本地停机估算 1.0 CU（无官方实扣）。
			t.Run("仅本地停机估算1CU不标为纯官方实扣", func(t *testing.T) {
				env := newLedgerTestEnv(t)
				env.svc.SetNowFunc(func() time.Time { return now })
				seedAcc(t, env)
				if _, err := env.store.SQL.ExecContext(ctx, `
					INSERT INTO ledger_records (id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at)
					VALUES ('led-est-1', 'acc-22', '对账测试号', 'node-1', 'L4-24GB', 22, 1.0, 0, 'live', '节点停机估算补记：测试卡（手动停机）', ?)`,
					tc.timestamp); err != nil {
					t.Fatal(err)
				}
				sum, err := env.svc.GetSummary(ctx, "live", 7)
				if err != nil {
					t.Fatalf("GetSummary 失败：%v", err)
				}
				if sum.TodayConsumedCU != 1.0 || sum.TodayOfficialConsumedCU != 0 || sum.TodayEstimatedConsumedCU != 1.0 || !sum.TodayIncludesEstimate {
					t.Fatalf("仅停机估算场景拆分错误：total=%.4f official=%.4f est=%.4f includes=%v",
						sum.TodayConsumedCU, sum.TodayOfficialConsumedCU, sum.TodayEstimatedConsumedCU, sum.TodayIncludesEstimate)
				}
				lastPt := sum.DailyCurve[len(sum.DailyCurve)-1]
				if lastPt.ConsumedCU != 1.0 || lastPt.OfficialConsumedCU != 0 || lastPt.EstimatedConsumedCU != 1.0 {
					t.Fatalf("每日曲线当日点拆分错误：%+v", lastPt)
				}
				if !strings.Contains(sum.ConsumptionBasisNote, "待官方对账") {
					t.Fatalf("口径说明未明示含待官方对账停机估算：%q", sum.ConsumptionBasisNote)
				}
			})

			// 场景 B：当天仅有官方确认消耗 2.5 CU。
			t.Run("仅官方确认实扣2.5CU", func(t *testing.T) {
				env := newLedgerTestEnv(t)
				env.svc.SetNowFunc(func() time.Time { return now })
				seedAcc(t, env)
				if _, err := env.store.SQL.ExecContext(ctx, `
					INSERT INTO ledger_records (id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at)
					VALUES ('led-off-1', 'acc-22', '对账测试号', 'node-1', 'L4-24GB', 55, 2.5, 0, 'live', '谷歌官方账单余额同步实扣：L4-24GB', ?)`,
					tc.timestamp); err != nil {
					t.Fatal(err)
				}
				sum, err := env.svc.GetSummary(ctx, "live", 7)
				if err != nil {
					t.Fatalf("GetSummary 失败：%v", err)
				}
				if sum.TodayConsumedCU != 2.5 || sum.TodayOfficialConsumedCU != 2.5 || sum.TodayEstimatedConsumedCU != 0 || sum.TodayIncludesEstimate {
					t.Fatalf("纯官方实扣场景拆分错误：total=%.4f official=%.4f est=%.4f includes=%v",
						sum.TodayConsumedCU, sum.TodayOfficialConsumedCU, sum.TodayEstimatedConsumedCU, sum.TodayIncludesEstimate)
				}
			})

			// 场景 C：停机估算 1.0 + 官方实扣 1.2 + 全额冲回 -1.0（已完全结清）与部分冲回差额。
			t.Run("停机估算与后续冲回及部分差额精准拆账", func(t *testing.T) {
				env := newLedgerTestEnv(t)
				env.svc.SetNowFunc(func() time.Time { return now })
				seedAcc(t, env)
				if _, err := env.store.SQL.ExecContext(ctx, `
					INSERT INTO ledger_records (id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at) VALUES
					('led-est', 'acc-22', '对账测试号', 'node-1', 'L4-24GB', 22, 1.0, 0, 'live', '节点停机估算补记：测试卡', ?),
					('led-off', 'acc-22', '对账测试号', 'node-1', 'L4-24GB', 26, 1.2, 0, 'live', '谷歌官方账单余额同步实扣：L4-24GB', ?),
					('led-rev', 'acc-22', '对账测试号', 'node-1', 'L4-24GB', 0, -1.0, 0, 'live', '停机估算冲回：官方余额同步已实扣', ?)`,
					tc.timestamp, tc.timestamp, tc.timestamp); err != nil {
					t.Fatal(err)
				}
				sum, err := env.svc.GetSummary(ctx, "live", 7)
				if err != nil {
					t.Fatalf("GetSummary 失败：%v", err)
				}
				if sum.TodayConsumedCU != 1.2 || sum.TodayOfficialConsumedCU != 1.2 || sum.TodayEstimatedConsumedCU != 0 || sum.TodayIncludesEstimate {
					t.Fatalf("估算全额冲回后应全归官方已确认：total=%.4f official=%.4f est=%.4f includes=%v",
						sum.TodayConsumedCU, sum.TodayOfficialConsumedCU, sum.TodayEstimatedConsumedCU, sum.TodayIncludesEstimate)
				}

				// 追加一条部分未冲回的本地停机估算 +0.4 CU => total=1.6, official=1.2, est=0.4, includes=true。
				if _, err := env.store.SQL.ExecContext(ctx, `
					INSERT INTO ledger_records (id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at)
					VALUES ('led-est-2', 'acc-22', '对账测试号', 'node-2', 'T4-16GB', 15, 0.4, 0, 'live', '节点停机估算尾差补记（已扣除同步流水 0.1000 CU）：测试', ?)`,
					tc.timestamp); err != nil {
					t.Fatal(err)
				}
				sum2, err := env.svc.GetSummary(ctx, "live", 7)
				if err != nil {
					t.Fatalf("GetSummary(部分暂估) 失败：%v", err)
				}
				if sum2.TodayConsumedCU != 1.6 || sum2.TodayOfficialConsumedCU != 1.2 || sum2.TodayEstimatedConsumedCU != 0.4 || !sum2.TodayIncludesEstimate {
					t.Fatalf("混合官方与暂估拆分错误：total=%.4f official=%.4f est=%.4f includes=%v",
						sum2.TodayConsumedCU, sum2.TodayOfficialConsumedCU, sum2.TodayEstimatedConsumedCU, sum2.TodayIncludesEstimate)
				}

				// 验证 CSV 导出与流水列表明示统计口径分类。
				recs, _, err := env.svc.ListRecords(ctx, "live", "acc-22", "", 7, 20, 0)
				if err != nil || len(recs) != 4 {
					t.Fatalf("ListRecords 异常：count=%d err=%v", len(recs), err)
				}
				cats := map[string]bool{}
				for _, r := range recs {
					cats[r.AccountingCategory] = true
				}
				if !cats["official_confirmed"] || !cats["local_stop_estimate"] || !cats["estimate_offset"] {
					t.Fatalf("账单流水缺少完整统计口径分类标签：%v", cats)
				}

				MountCSVExport(env.router, env.svc, env.authSvc)
				csvResp := env.doJSON(t, http.MethodGet, "/api/ledger/export.csv?mode=live&days=7", nil, true)
				if csvResp.Code != http.StatusOK {
					t.Fatalf("导出 CSV 失败：HTTP %d %s", csvResp.Code, csvResp.Body.String())
				}
				if gotBasis := csvResp.Header().Get("X-Nexus-Accounting-Basis"); gotBasis != "live:official_vs_local_estimate" {
					t.Fatalf("CSV 响应头缺少口径标识，实际=%q", gotBasis)
				}
				rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(csvResp.Body.String(), "\uFEFF"))).ReadAll()
				if err != nil || len(rows) != 5 {
					t.Fatalf("解析 CSV 失败或行数不符：len=%d err=%v", len(rows), err)
				}
				csvJoined := csvResp.Body.String()
				if !strings.Contains(csvJoined, "统计口径分类") ||
					!strings.Contains(csvJoined, "谷歌官方已确认实扣") ||
					!strings.Contains(csvJoined, "本地停机估算（待官方对账）") ||
					!strings.Contains(csvJoined, "停机估算冲回") {
					t.Fatalf("CSV 未明示官方实扣与本地停机估算分类：\n%s", csvJoined)
				}
			})

			// 场景 D：仿真演练模式不标官方已确认，也不标含本地停机暂估。
			t.Run("仿真演练模式独立口径", func(t *testing.T) {
				env := newLedgerTestEnv(t)
				env.svc.SetNowFunc(func() time.Time { return now })
				seedAcc(t, env)
				if _, err := env.store.SQL.ExecContext(ctx, `
					INSERT INTO ledger_records (id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at)
					VALUES ('led-sim-1', 'acc-22', '对账测试号', 'node-sim', 'T4-16GB', 60, 1.5, 0, 'simulation', '节点停机估算补记：演练卡', ?)`,
					tc.timestamp); err != nil {
					t.Fatal(err)
				}
				sum, err := env.svc.GetSummary(ctx, "simulation", 7)
				if err != nil {
					t.Fatalf("GetSummary(simulation) 失败：%v", err)
				}
				if sum.TodayConsumedCU != 1.5 || sum.TodayOfficialConsumedCU != 0 || sum.TodayEstimatedConsumedCU != 0 || sum.TodayIncludesEstimate {
					t.Fatalf("仿真模式不应混淆为真实官方实扣或真实暂估：%+v", sum)
				}
				if !strings.Contains(sum.ConsumptionBasisNote, "仿真演练") {
					t.Fatalf("仿真模式口径说明异常：%q", sum.ConsumptionBasisNote)
				}
			})
		})
	}
}
