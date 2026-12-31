// 本文件为议题 #17（逐卡在途计算单元估算窗口与续航计算）核心单元测试。
package cu

import (
	"math"
	"testing"
	"time"
)

func TestIssue17_EstimateNodesInflightCU_CoreAndBoundaries(t *testing.T) {
	now := time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC)
	obs4hAgo := now.Add(-4 * time.Hour).Format(time.RFC3339)

	t.Run("余额5CU观测4小时前刚开10分钟L4应估算0.455CU而非倒扣归零", func(t *testing.T) {
		nodes := []InflightNode{
			{
				ID:               "node-race-l4-1",
				CUPerHour:        2.73,
				RuntimeStartedAt: now.Add(-10 * time.Minute).Format(time.RFC3339),
				CreatedAt:        now.Add(-10 * time.Minute).Format(time.RFC3339),
			},
		}
		inflight, hasUnknown := EstimateNodesInflightCU(obs4hAgo, nodes, now)
		if hasUnknown {
			t.Fatalf("具备官方开卡时间的节点不应被标记为起点不明")
		}
		if math.Abs(inflight-0.455) > 1e-4 {
			t.Fatalf("刚开卡 10 分钟在途估算应为 0.455 CU，实际 %.4f", inflight)
		}
		runway, usable := ProjectRunwayWithBatches(nil, 5.0, 2.73, inflight, now)
		if math.Abs(usable-4.545) > 1e-4 {
			t.Fatalf("预计可用计算单元应为 4.545 CU，实际 %.4f", usable)
		}
		// 4.545 / 2.73 = 1.664835... 小时，一位小数展示为 1.7h（绝非旧实现的 0.0h）。
		if runway == nil || *runway != 1.7 {
			t.Fatalf("预计续航应为 1.7h（精确约 1.665h），实际 %+v", runway)
		}
	})

	t.Run("多卡错峰启动按各卡起算时刻与2小时上限分别累加", func(t *testing.T) {
		nodes := []InflightNode{
			{
				ID:               "node-race-old",
				CUPerHour:        2.0,
				RuntimeStartedAt: now.Add(-3 * time.Hour).Format(time.RFC3339),
				CreatedAt:        now.Add(-3 * time.Hour).Format(time.RFC3339),
			},
			{
				ID:               "node-adopt-new",
				CUPerHour:        2.73,
				RuntimeStartedAt: "",
				CreatedAt:        now.Add(-10 * time.Minute).Format(time.RFC3339),
			},
			{
				ID:               "node-free-t4",
				CUPerHour:        0,
				RuntimeStartedAt: now.Add(-5 * time.Hour).Format(time.RFC3339),
				CreatedAt:        now.Add(-5 * time.Hour).Format(time.RFC3339),
			},
		}
		inflight, hasUnknown := EstimateNodesInflightCU(obs4hAgo, nodes, now)
		if hasUnknown {
			t.Fatalf("全部计费卡起点均明确，不应标记起点不明")
		}
		// 老卡受 2h 封顶（2.0*2=4.0），新卡仅 10 分钟（2.73*10/60=0.455），零费率卡为 0。
		if math.Abs(inflight-4.455) > 1e-4 {
			t.Fatalf("多卡错峰在途估算应为 4.455 CU，实际 %.4f", inflight)
		}
	})

	t.Run("上次观测后才发现且缺少官方开卡时间的游离卡标记起点不明", func(t *testing.T) {
		nodes := []InflightNode{
			{
				ID:               "node-orphan-unknown-1",
				CUPerHour:        2.73,
				RuntimeStartedAt: "",
				CreatedAt:        now.Add(-10 * time.Minute).Format(time.RFC3339),
			},
		}
		inflight, hasUnknown := EstimateNodesInflightCU(obs4hAgo, nodes, now)
		if !hasUnknown {
			t.Fatalf("上次观测之后才发现且无官方开卡时间的游离卡必须标记起点不明")
		}
		// 保守上限按 2h 窗口封顶：2.73 * 2 = 5.46。
		if math.Abs(inflight-5.46) > 1e-4 {
			t.Fatalf("起点不明卡保守在途估算应封顶 2h 即 5.46 CU，实际 %.4f", inflight)
		}
	})

	t.Run("上次观测前已建档的外部卡起点无歧义并受2小时封顶", func(t *testing.T) {
		nodes := []InflightNode{
			{
				ID:               "node-colab-existing",
				CUPerHour:        1.5,
				RuntimeStartedAt: "",
				CreatedAt:        now.Add(-5 * time.Hour).Format(time.RFC3339),
			},
		}
		inflight, hasUnknown := EstimateNodesInflightCU(obs4hAgo, nodes, now)
		if hasUnknown {
			t.Fatalf("上次观测前即已建档的节点无起点歧义")
		}
		// 观测在 4h 前，受 2h 窗口上限封顶：1.5 * 2 = 3.0。
		if math.Abs(inflight-3.0) > 1e-4 {
			t.Fatalf("跨 2 小时上限应封顶为 3.0 CU，实际 %.4f", inflight)
		}
	})

	t.Run("已确认到期批次截断与在途扣除联动正确", func(t *testing.T) {
		bs := Batches{
			{
				ID:              "b-exp-1h",
				GrantedCU:       5.0,
				RemainingCU:     5.0,
				GrantedAt:       now.Add(-48 * time.Hour).Format(time.RFC3339),
				ExpiresAt:       now.Add(time.Hour).Format(time.RFC3339),
				ExpiryConfirmed: true,
			},
		}
		// 在途仅 0.455 CU，余 4.545 CU（约 1.665h），但批次 1h 后到期，应被硬截断为 1.0h。
		runway, usable := ProjectRunwayWithBatches(bs, 5.0, 2.73, 0.455, now)
		if runway == nil || *runway != 1.0 {
			t.Fatalf("已确认 1 小时后到期的批次必须将续航截断为 1.0h，实际 %+v", runway)
		}
		if math.Abs(usable-2.73) > 1e-4 {
			t.Fatalf("1 小时到期截断下可用计算单元应为 2.73，实际 %.4f", usable)
		}
	})
}
