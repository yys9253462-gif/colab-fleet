// 本文件验证第 3 轮抢卡列表全量战绩统计不受 limit 分页截断，并覆盖 rankAllocation 与 sleepWithCancel。
package racer

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestR3ListTasksFullSummaryCountsNotTruncatedByLimitAndRankAllocation(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	ctx := context.Background()

	// 1. 灌入 20 条抢卡任务（11 条真实引擎落库态 succeeded + 1 条历史兼容 won 共 12 次胜出，1 条 running + 1 条 pending 共 2 条进行中，6 条 failed），
	// 请求 ?limit=5 验证全量统计绝不被截断且精准统计真实 succeeded 状态。
	activeMode := string(env.svc.effectiveMode(ctx))
	baseTime := time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC)
	for i := 0; i < 20; i++ {
		status := "failed"
		switch {
		case i < 11:
			status = "succeeded"
		case i == 11:
			status = "won"
		case i == 12:
			status = "running"
		case i == 13:
			status = "pending"
		}
		ts := baseTime.Add(time.Duration(i) * time.Minute).Format("2006-01-02T15:04:05Z")
		_, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO racer_tasks (
				id, name, status, account_ids_json, gpu_priority_json, min_vram_gb,
				max_attempts, interval_seconds, cli_backoff_mode, region_codes_json,
				region_probe_concurrency, include_direct_region, logs_json, mode, created_at
			) VALUES (?, ?, ?, '[]', '["G4-Blackwell-96GB"]', 0, 5, 1, 'auto', '[]', 2, 1, '[]', ?, ?)`,
			fmt.Sprintf("race-r3-%02d", i), fmt.Sprintf("压测抢卡-%02d", i), status, activeMode, ts)
		if err != nil {
			t.Fatalf("写入第 %d 条测试抢卡任务失败: %v", i, err)
		}
	}

	rec := env.doJSON(t, http.MethodGet, "/api/racer/tasks?limit=5", nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/racer/tasks?limit=5 失败: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Items        []RacerTaskOut `json:"items"`
		Total        int            `json:"total"`
		WonCount     int            `json:"won_count"`
		RunningCount int            `json:"running_count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析任务列表响应失败: %v", err)
	}
	if len(resp.Items) != 5 {
		t.Fatalf("limit=5 应返回 5 条明细，实际 %d", len(resp.Items))
	}
	if resp.Total != 20 {
		t.Fatalf("全库总数 total 不应受 limit=5 截断，预期 20 实际 %d", resp.Total)
	}
	if resp.WonCount != 12 {
		t.Fatalf("全库胜出数 won_count 不应受 limit=5 截断，预期 12 实际 %d", resp.WonCount)
	}
	if resp.RunningCount != 2 {
		t.Fatalf("进行中任务数 running_count 预期 2 实际 %d", resp.RunningCount)
	}

	// 2. 覆盖 rankAllocation 显卡优先级与大显存打分排序逻辑。
	prios := []string{"G4-Blackwell-96GB", "H100-80GB", "A100-80GB"}
	sG4 := rankAllocation(&AllocateResult{GPUType: "G4-Blackwell-96GB", VerifiedVRAMGB: 96}, prios)
	sH100 := rankAllocation(&AllocateResult{GPUType: "NVIDIA H100 80GB", VerifiedVRAMGB: 80}, prios)
	sA100Big := rankAllocation(&AllocateResult{GPUType: "A100-80GB", VerifiedVRAMGB: 80}, prios)
	sA100Small := rankAllocation(&AllocateResult{GPUType: "A100-40GB", VerifiedVRAMGB: 40}, prios)
	sUnknown := rankAllocation(&AllocateResult{GPUType: "T4-16GB", VerifiedVRAMGB: 16}, prios)
	if !(sG4 < sH100 && sH100 < sA100Big && sA100Big < sA100Small && sA100Small < sUnknown) {
		t.Fatalf("rankAllocation 评分排序异常: G4=%d H100=%d A100-80=%d A100-40=%d T4=%d", sG4, sH100, sA100Big, sA100Small, sUnknown)
	}

	// 3. 覆盖 sleepWithCancel 正常结束与主动取消两条分支。
	if !sleepWithCancel(context.Background(), 5*time.Millisecond) {
		t.Fatal("sleepWithCancel 正常到期应返回 true")
	}
	cCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if sleepWithCancel(cCtx, time.Second) {
		t.Fatal("sleepWithCancel 取消上下文应立即返回 false")
	}
}
