// 本文件验证第 1 轮抢卡性能优化与偏好继承：ListTasks 历史任务日志尾部瘦身与 RetryTask 保留并发数和直连偏好。
package racer

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
)

func TestR1ListTasksLogSlimmingAndRetryPreservesPreferences(t *testing.T) {
	ctx := context.Background()
	env := newRacerTestEnv(t, nil, twoNodeUSProvider{})

	// 1. 验证 RetryTask 严格继承原任务的 RegionProbeConcurrency=5 与 IncludeDirectRegion=false。
	noDirect := false
	orig, err := env.svc.StartTask(ctx, StartRacerRequest{
		Name:                   "偏好继承测试任务",
		GPUPriority:            []string{"L4-24GB"},
		MaxAttempts:            1,
		IntervalSeconds:        0.05,
		MultiRegionEnabled:     true,
		RegionCodes:            []string{"US"},
		RegionProbeConcurrency: 5,
		IncludeDirectRegion:    &noDirect,
		ExecuteSync:            true,
	}, "admin")
	if err != nil {
		t.Fatalf("发起原始抢卡任务失败: %v", err)
	}
	if orig.RegionProbeConcurrency != 5 || orig.IncludeDirectRegion == nil || *orig.IncludeDirectRegion != false {
		t.Fatalf("原始任务偏好未持久化: concurrency=%d include_direct=%v", orig.RegionProbeConcurrency, orig.IncludeDirectRegion)
	}

	confirmFixtureWinnerStopped(t, env, orig)
	retried, err := env.svc.RetryTask(ctx, orig.ID, "admin")
	if err != nil {
		t.Fatalf("任务重试失败: %v", err)
	}
	if retried.RegionProbeConcurrency != 5 || retried.IncludeDirectRegion == nil || *retried.IncludeDirectRegion != false {
		t.Fatalf("RetryTask 丢失了原任务并发/直连偏好: concurrency=%d include_direct=%v", retried.RegionProbeConcurrency, retried.IncludeDirectRegion)
	}

	// 2. 验证 ListTasks 对历史旧任务的巨型日志数组执行尾部瘦身（≤12 条），而单条 GetTask 保留全量 80 条日志。
	bigLogs := make([]RacerLogEntry, 80)
	for i := range bigLogs {
		bigLogs[i] = RacerLogEntry{
			Seq:       int64(i + 1),
			Type:      "probe",
			TaskID:    "race-big-hist",
			Attempt:   i + 1,
			Message:   fmt.Sprintf("第 %d 轮探测记录", i+1),
			Timestamp: "2026-01-01T00:00:00Z",
		}
	}
	rawBig, _ := json.Marshal(bigLogs)
	mode := string(env.svc.effectiveMode(ctx))
	// 插入两条记录：一条较新的普通任务（占位索引 0），一条较旧的 80 条大日志任务（索引 >=1）。
	_, err = env.store.SQL.ExecContext(ctx, `
		INSERT INTO racer_tasks (id, name, status, logs_json, mode, created_at) VALUES
		('race-newest-head', '最新任务', 'succeeded', '[]', ?, '2099-01-01T00:00:00Z'),
		('race-big-hist', '历史大日志任务', 'failed', ?, ?, '2020-01-01T00:00:00Z')`,
		mode, string(rawBig), mode,
	)
	if err != nil {
		t.Fatalf("造历史大日志任务失败: %v", err)
	}

	list, err := env.svc.ListTasks(ctx, 50)
	if err != nil {
		t.Fatalf("ListTasks 失败: %v", err)
	}
	var listedHist *RacerTaskOut
	for i := range list {
		if list[i].ID == "race-big-hist" {
			listedHist = &list[i]
			break
		}
	}
	if listedHist == nil {
		t.Fatal("ListTasks 未返回历史大日志任务")
	}
	if len(listedHist.Logs) > 12 {
		t.Fatalf("ListTasks 未对历史旧任务日志瘦身，预期 <=12 条实际 %d 条", len(listedHist.Logs))
	}
	if len(listedHist.Logs) == 0 || listedHist.Logs[len(listedHist.Logs)-1].Attempt != 80 {
		t.Fatalf("瘦身应保留尾部最新轮次日志（attempt=80），实际 %+v", listedHist.Logs)
	}

	fullHist, err := env.svc.GetTask(ctx, "race-big-hist")
	if err != nil || len(fullHist.Logs) != 80 {
		t.Fatalf("GetTask 详情应保留全量 80 条日志，实际 len=%d err=%v", len(fullHist.Logs), err)
	}
}
