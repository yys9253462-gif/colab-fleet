// 本文件验证 BUG-V2-03（保活无 Telemetry 仍强制落库新代理令牌）、OPS-P1-01（立即心跳接口与温度同步）、BUG-V2-06（六活跃态级联停服）与 BUG-V2-02（动态运行模式解析）。
package pool

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestKeepAlivePersistsProxyTokenWithoutTelemetry(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	startAt := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	seedAccountAndColabNode(t, env.store, "acc-tok", "node-tok", 100.0, 4.82, startAt.Format("2006-01-02T15:04:05Z"), "")
	env.svc.SetNowFunc(func() time.Time { return startAt.Add(5 * time.Minute) })

	// Telemetry 刻意为 nil，但谷歌刷新了新的代理地址、代理令牌和过期时间（BUG-V2-03 核心回归场景）
	env.op.keepAliveResult = KeepAliveResult{
		Alive:               true,
		Telemetry:           nil,
		ProxyURL:            "https://new-proxy-888.colab.example.test",
		ProxyToken:          "FAKE-REFRESHED-PROXY-TOKEN-TEST-ONLY",
		ProxyTokenExpiresAt: "2026-12-09T11:05:00Z",
	}

	cnt, err := env.svc.RunKeepAliveTick(ctx)
	if err != nil || cnt != 1 {
		t.Fatalf("应触发 1 次保活巡检，实际 cnt=%d err=%v", cnt, err)
	}

	var gotURL, gotTokEnc, gotExp string
	var gotCount int
	err = env.store.SQL.QueryRowContext(
		ctx,
		`SELECT COALESCE(proxy_url, ''), COALESCE(proxy_token_encrypted, ''), COALESCE(proxy_token_expires_at, ''), keep_alive_count
		 FROM pool_nodes WHERE id = 'node-tok'`,
	).Scan(&gotURL, &gotTokEnc, &gotExp, &gotCount)
	if err != nil {
		t.Fatalf("回查节点代理令牌字段失败: %v", err)
	}
	if gotURL != "https://new-proxy-888.colab.example.test" || gotExp != "2026-12-09T11:05:00Z" || gotCount != 1 {
		t.Fatalf("无 Telemetry 分支未落库新代理信息: url=%s exp=%s cnt=%d", gotURL, gotExp, gotCount)
	}
	decTok, decErr := env.vault.Decrypt(gotTokEnc)
	if decErr != nil || decTok != "FAKE-REFRESHED-PROXY-TOKEN-TEST-ONLY" {
		t.Fatalf("落库加密令牌解密不匹配: dec=%q err=%v", decTok, decErr)
	}
}

func TestHeartbeatEndpointRefreshesTokenTelemetryAndGuards(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	startAt := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	seedAccountAndColabNode(t, env.store, "acc-hb", "node-hb", 100.0, 4.82, startAt.Format("2006-01-02T15:04:05Z"), "")
	env.svc.SetNowFunc(func() time.Time { return startAt.Add(30 * time.Second) })

	// 反向验证 1：未鉴权严返 401
	if rec := env.doJSON(t, http.MethodPost, "/api/pool/nodes/node-hb/heartbeat", nil, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("未鉴权立即心跳应返 401，实际 %d", rec.Code)
	}
	// 反向验证 2：不存在节点严返 404
	if rec := env.doJSON(t, http.MethodPost, "/api/pool/nodes/node-missing/heartbeat", nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("不存在节点心跳应返 404，实际 %d", rec.Code)
	}

	// 正向调用：刷新令牌、显存、温度与计数
	temp := 58.6
	env.op.keepAliveResult = KeepAliveResult{
		Alive:               true,
		ProxyURL:            "https://hb-proxy.colab.example.test",
		ProxyToken:          "FAKE-HB-TOKEN-TEST-ONLY",
		ProxyTokenExpiresAt: "2026-12-09T12:00:00Z",
		Telemetry: &TelemetrySnapshot{
			VRAMTotalGB:     96.0,
			VRAMUsedGB:      38.4,
			GPUUtilPercent:  74.5,
			GPUTemperatureC: &temp,
			DiskTotalGB:     236.0,
			DiskUsedGB:      48.0,
		},
	}
	rec := env.doJSON(t, http.MethodPost, "/api/pool/nodes/node-hb/heartbeat", nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("立即心跳接口失败: %d %s", rec.Code, rec.Body.String())
	}
	var hb HeartbeatResult
	if err := json.Unmarshal(rec.Body.Bytes(), &hb); err != nil {
		t.Fatalf("解析立即心跳响应失败: %v", err)
	}
	if !hb.OK || !hb.Alive || !hb.TokenRefreshed || hb.KeepAliveCount != 1 || hb.LastKeepAliveAt == nil {
		t.Fatalf("立即心跳返回字段不符预期: %+v", hb)
	}
	if hb.GPUTemperatureC == nil || *hb.GPUTemperatureC != 58.6 || hb.VRAMPercent != 40.0 || hb.DiskTotalGB != 236.0 {
		t.Fatalf("立即心跳遥测未刷新: %+v", hb)
	}

	// GET /api/pool/nodes 必须同步吐出刚刚写入的 gpu_temperature_c 与 keep_alive_count
	nodeOut, err := env.svc.GetNode(ctx, "node-hb")
	if err != nil {
		t.Fatalf("回查节点详情失败: %v", err)
	}
	if nodeOut.KeepAliveCount != 1 || nodeOut.GPUTemperatureC == nil || *nodeOut.GPUTemperatureC != 58.6 {
		t.Fatalf("算力池视图未同步心跳温度或计数: %+v", nodeOut)
	}

	// 反向验证 3：节点已停机时调用立即心跳严返 409
	_, _ = env.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status = 'stopped' WHERE id = 'node-hb'`)
	if recStop := env.doJSON(t, http.MethodPost, "/api/pool/nodes/node-hb/heartbeat", nil, true); recStop.Code != http.StatusConflict {
		t.Fatalf("已停机节点调用立即心跳应返 409，实际 %d %s", recStop.Code, recStop.Body.String())
	}
}

func TestCascadeStopCoversAllSixActiveDeploymentStatuses(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return baseTime.Add(10 * time.Minute) })
	seedAccountAndColabNode(t, env.store, "acc-cas6", "node-cas6", 100.0, 4.82, baseTime.Format("2006-01-02T15:04:05Z"), "")

	allSix := []string{"running", "deployed", "deploying", "starting", "loading", "downloading"}
	for idx, st := range allSix {
		_, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, node_name, status, logs_json, mode, created_at)
			VALUES (?, 'r-test', '模型', 'node-cas6', '云卡', ?, '[]', 'live', ?)`,
			"dep-"+st, st, baseTime.Add(time.Duration(idx)*time.Second).Format("2006-01-02T15:04:05Z"))
		if err != nil {
			t.Fatalf("写入测试部署 %s 失败: %v", st, err)
		}
	}
	// 额外种一条已处于 error 的历史记录，不应被计入级联停服数
	_, _ = env.store.SQL.ExecContext(ctx, `
		INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, node_name, status, logs_json, mode, created_at)
		VALUES ('dep-error-old', 'r-test', '旧失败', 'node-cas6', '云卡', 'error', '[]', 'live', ?)`,
		baseTime.Format("2006-01-02T15:04:05Z"))

	res, err := env.svc.StopNode(ctx, "node-cas6", StopNodeRequest{Reason: "六态级联回归"}, "admin")
	if err != nil {
		t.Fatalf("停机释放失败: %v", err)
	}
	if res.CascadedDeployments != 6 {
		t.Fatalf("期望级联下线全部 6 活跃态部署，实际 %d（BUG-V2-06）", res.CascadedDeployments)
	}
	for _, st := range allSix {
		var cur string
		_ = env.store.SQL.QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id = ?`, "dep-"+st).Scan(&cur)
		if cur != "stopped" {
			t.Fatalf("活跃态 %s 停机后应变为 stopped，实际 %s", st, cur)
		}
	}
	var oldErrStatus string
	_ = env.store.SQL.QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id = 'dep-error-old'`).Scan(&oldErrStatus)
	if oldErrStatus != "error" {
		t.Fatalf("既有 error 状态记录不应被误改，实际 %s", oldErrStatus)
	}
}

func TestPoolDynamicRuntimeModeFollowsSystemSettings(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	now := "2026-12-09T10:00:00Z"

	// 在 system_settings 动态写入 runtime_mode="simulation"，尽管 Service 启动默认是 live
	_, err := env.store.SQL.ExecContext(ctx, `
		INSERT OR REPLACE INTO system_settings (key, value_json, updated_at)
		VALUES ('runtime_mode', '"simulation"', ?)`, now)
	if err != nil {
		t.Fatalf("写入 runtime_mode 失败: %v", err)
	}

	created, err := env.svc.CreateSSHNode(ctx, CreateSSHNodeRequest{
		Name:          "演练模式自有节点",
		GPUType:       "RTX-4090",
		VRAMTotalGB:   24,
		SSHHost:       "203.0.113.88",
		SSHPort:       22,
		SSHUser:       "root",
		SSHAuthType:   "password",
		SSHCredential: "FAKE-MODE-SSH-PASS-TEST-ONLY",
	}, "admin")
	if err != nil {
		t.Fatalf("创建节点失败: %v", err)
	}
	if created.Mode != "simulation" {
		t.Fatalf("动态切模式后新建节点应为 simulation，实际 %s（BUG-V2-02）", created.Mode)
	}

	items, stats, err := env.svc.ListNodes(ctx, "", "")
	if err != nil {
		t.Fatalf("查询列表失败: %v", err)
	}
	if stats.Mode != "simulation" || len(items) != 1 || items[0].ID != created.ID {
		t.Fatalf("ListNodes 未跟随动态 runtime_mode: mode=%s len=%d", stats.Mode, len(items))
	}
}

func TestSimulationHeartbeatPreserves96GBVRAMTotalAndClampsUsage(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	startAt := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	// 种入一张 96GB G4-Blackwell-96GB 演练节点（既有已用显存 18.4GB）
	seedAccountAndColabNode(t, env.store, "acc-sim96", "node-sim96", 500.0, 12.35, startAt.Format("2006-01-02T15:04:05Z"), "")
	_, err := env.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET mode = 'simulation', vram_total_gb = 96.0, vram_used_gb = 18.4 WHERE id = 'node-sim96'`)
	if err != nil {
		t.Fatalf("更新 96GB 测试节点失败: %v", err)
	}

	// 1. 使用内置 defaultLocalOperator（VRAMTotalGB=0）心跳：96.0GB 总量绝不可缩水成 24.0GB（BUG-V2-P3-03）
	localSvc := NewService(env.store, env.vault, env.memBus, env.memBus, "simulation", nil)
	hb1, err := localSvc.HeartbeatNode(ctx, "node-sim96", "admin")
	if err != nil {
		t.Fatalf("96GB 演练节点心跳失败: %v", err)
	}
	if hb1.VRAMTotalGB != 96.0 {
		t.Fatalf("96GB 演练节点心跳后响应显存总量必须保持 96.0，实际 %.2f（BUG-V2-P3-03）", hb1.VRAMTotalGB)
	}
	node1, err := localSvc.GetNode(ctx, "node-sim96")
	if err != nil || node1.VRAMTotalGB != 96.0 || node1.VRAMUsedGB > 96.0 {
		t.Fatalf("96GB 演练节点落库显存异常: total=%.2f used=%.2f err=%v", node1.VRAMTotalGB, node1.VRAMUsedGB, err)
	}

	// 2. 反向边界：当心跳上报 VRAMTotalGB=0 且 VRAMUsedGB=150.0（故意超限）时，仍保持 96.0 总量并夹紧已用显存 <= 96.0
	temp := 45.0
	env.op.keepAliveResult = KeepAliveResult{
		Alive: true,
		Telemetry: &TelemetrySnapshot{
			VRAMTotalGB:     0,
			VRAMUsedGB:      150.0,
			GPUUtilPercent:  50.0,
			GPUTemperatureC: &temp,
			DiskTotalGB:     0,
			DiskUsedGB:      999.0,
		},
	}
	hb2, err := env.svc.HeartbeatNode(ctx, "node-sim96", "admin")
	if err != nil {
		t.Fatalf("超限夹紧测试心跳失败: %v", err)
	}
	if hb2.VRAMTotalGB != 96.0 || hb2.VRAMUsedGB != 96.0 || hb2.DiskTotalGB != 200.0 || hb2.DiskUsedGB != 200.0 {
		t.Fatalf("心跳未保留原总量或未夹紧超限占用: %+v", hb2)
	}
}
