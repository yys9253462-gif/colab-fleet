package recipes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS85StrataRecipeMemoryPreventsL4FalseBlock 验证核心逻辑①：
// 95B~125B Strata 稀疏模型走独立 strataRecipeMemory，绝不跌入 unknownRecipeMemory 按 paramsB*factor 倒推 50~100GB 误杀 L4/A100-40G；
// 同时校验 T4-16GB 架构+内存拦截、三联矩阵输出与 RecipeOut 派生只读字段。
func TestS85StrataRecipeMemoryPreventsL4FalseBlock(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	nemo, err := svc.GetRecipe(ctx, "model-nemochonk-nano-95b-strata")
	if err != nil {
		t.Fatalf("获取 NemoChonk Strata 配方失败: %v", err)
	}
	// RecipeOut 派生字段校验
	if nemo.EstimatedRAMGB != 34.0 || nemo.MinRAMGB != 28.0 || !nemo.SupportsLowRAM || !nemo.ExclusiveGPU {
		t.Fatalf("NemoChonk RecipeOut 派生字段异常: estRAM=%.1f minRAM=%.1f low=%v excl=%v",
			nemo.EstimatedRAMGB, nemo.MinRAMGB, nemo.SupportsLowRAM, nemo.ExclusiveGPU)
	}
	if nemo.DefaultVRAMGB <= 0 || nemo.DefaultVRAMGB > 20.69 {
		t.Fatalf("NemoChonk 默认动态显存 %.2f GiB 必须严守 L4 92%% 红线 20.69 GiB", nemo.DefaultVRAMGB)
	}

	// 即使将上下文从 32K 调大至 64K，strataRecipeMemory 弹性收缩热专家池而不跌入 unknownRecipeMemory 误杀 L4
	matNemo64K, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID:        nemo.ID,
		ContextLength:   65536,
		BatchSize:       1,
		ExtraOverheadGB: 2,
	})
	if err != nil {
		t.Fatalf("核算 NemoChonk 64K 矩阵失败: %v", err)
	}
	if matNemo64K.RequiredVRAMGB > 22.0 {
		t.Fatalf("NemoChonk 95B 调至 64K 绝不可跌入通用倒推算出 50+ GiB，实际 %.2f GiB", matNemo64K.RequiredVRAMGB)
	}
	if matNemo64K.RecommendedGPU == nil || *matNemo64K.RecommendedGPU != "L4-24GB" {
		t.Fatalf("NemoChonk 64K 应稳推 L4-24GB，实际推荐=%v", matNemo64K.RecommendedGPU)
	}
	if matNemo64K.DiskBreakdown == nil || matNemo64K.DiskBreakdown.CompanionGB != 1.5 || matNemo64K.DiskBreakdown.TableGB != 0 || matNemo64K.DiskBreakdown.EngineGB <= 0 {
		t.Fatalf("NemoChonk 磁盘明细异常: %+v", matNemo64K.DiskBreakdown)
	}
	if matNemo64K.RequiredRAMGB != 34.0 || matNemo64K.LowRAMMinGB != 28.0 || matNemo64K.RAMModeUsed != "resident" {
		t.Fatalf("NemoChonk 内存三联顶层字段异常: req=%.1f low=%.1f mode=%q",
			matNemo64K.RequiredRAMGB, matNemo64K.LowRAMMinGB, matNemo64K.RAMModeUsed)
	}
	for _, tier := range matNemo64K.Tiers {
		switch tier.GPUType {
		case "T4-16GB":
			if tier.Status != "blocked" || !tier.RAMBlocked {
				t.Errorf("T4-16GB 运行 Strata 必须同时触发架构/内存拦截: status=%s ramBlocked=%v reason=%s", tier.Status, tier.RAMBlocked, tier.Reason)
			}
		case "L4-24GB":
			if tier.Status == "blocked" || tier.RAMBlocked || tier.TypicalRAMGB != 50.0 {
				t.Errorf("L4-24GB（50G 内存）运行 NemoChonk 64K 不应被误拦截: %+v", tier)
			}
		}
	}

	// Qwen3.8 Flash Next 125B：默认推荐 A100-40GB，在 L4（50G×90%=45G < 46G，但 >=28G）auto 模式下自动切低内存放行，off 模式下硬拦截
	qwen, err := svc.GetRecipe(ctx, "model-qwen38-flash-next-125b-strata")
	if err != nil {
		t.Fatalf("获取 Qwen3.8 Strata 配方失败: %v", err)
	}
	matQwenAuto, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID:   qwen.ID,
		LowRAMMode: "auto",
	})
	if err != nil {
		t.Fatalf("核算 Qwen3.8 auto 矩阵失败: %v", err)
	}
	if matQwenAuto.RecommendedGPU == nil || *matQwenAuto.RecommendedGPU != "A100-40GB" {
		t.Fatalf("Qwen3.8 auto 模式应优先推荐常规满血卡 A100-40GB，实际=%v", matQwenAuto.RecommendedGPU)
	}
	if matQwenAuto.DiskBreakdown == nil || matQwenAuto.DiskBreakdown.TableGB != 28.8 || matQwenAuto.DiskBreakdown.CompanionGB != 7.5 {
		t.Fatalf("Qwen3.8 磁盘查表/伴生明细异常: %+v", matQwenAuto.DiskBreakdown)
	}
	for _, tier := range matQwenAuto.Tiers {
		if tier.GPUType == "L4-24GB" {
			if tier.Status != "tight" || tier.RAMBlocked || !strings.Contains(tier.RAMReason, "low_ram_mode=on") {
				t.Errorf("Qwen3.8 auto 在 L4 应自动切入低内存模式并标 tight，实际: %+v", tier)
			}
		}
		if tier.GPUType == "A100-40GB" && tier.Status == "blocked" {
			t.Errorf("Qwen3.8 auto 在 A100-40GB 应绿灯放行，实际 blocked: %s", tier.Reason)
		}
	}

	matQwenOff, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID:   qwen.ID,
		LowRAMMode: "off",
	})
	if err != nil {
		t.Fatalf("核算 Qwen3.8 off 矩阵失败: %v", err)
	}
	for _, tier := range matQwenOff.Tiers {
		if tier.GPUType == "L4-24GB" && (!tier.RAMBlocked || tier.Status != "blocked") {
			t.Errorf("Qwen3.8 low_ram_mode=off 在 L4（45G < 46G）必须触发系统内存硬拦截，实际: %+v", tier)
		}
	}
}

// TestS85StrataBidirectionalExclusiveGPUAndNodeCapacity 验证核心逻辑②：
// 1. 已有任意活跃部署的卡部署 Strata（非替换）→ 明确中文拦截 ErrConflict；
// 2. 已跑 Strata 的卡混部任意模型（如 Kokoro 轻量音频，非替换）→ 明确中文拦截 ErrConflict；
// 3. 勾选 replace_existing=true 替换旧部署 → 正常放行；
// 4. 单卡唯一 Strata 原地重配 → 排除自身不被独占误拦；
// 5. VRAMNodeCapacity 完整输出 RAM 与 CoexistBlockedReason / ExclusiveGPU。
func TestS85StrataBidirectionalExclusiveGPUAndNodeCapacity(t *testing.T) {
	ctx := context.Background()
	svc, store, _, token, _, router := setupTestEnv(t, core.ModeSimulation)
	now := core.UTCNowISO()

	// 插入一张高内存 A100-40GB 节点
	a100 := "node-a100-excl"
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, ram_total_gb, ram_avail_gb, ram_observed, disk_total_gb, disk_used_gb, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES (?, 'A100 独占校验卡', 'colab', 'A100-40GB', 39.59, 0, 83.5, 80.0, 1, 195, 25, 'running', 'simulation', ?, ?, ?)`,
		a100, now, now, now); err != nil {
		t.Fatal(err)
	}

	// 1. 先部署轻量 Kokoro 音频（仅 2.5 GiB 显存），再尝试不替换混部 Strata -> 必被双向独占拦截
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-kokoro-82m",
		NodeID:   &a100,
		Params:   map[string]any{"port": 8090},
	}, "", "test"); err != nil {
		t.Fatalf("先部署 Kokoro 失败: %v", err)
	}
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-nemochonk-nano-95b-strata",
		NodeID:   &a100,
		Params:   map[string]any{"port": 8000},
	}, "", "test"); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "替换已有部署") {
		t.Fatalf("向已有活跃部署的卡混部 Strata 必须触发 ErrConflict 并引导替换，实际 err=%v", err)
	}

	// 通过 HTTP 预检核验 VRAMNodeCapacity 增量字段
	body := `{"recipe_id":"model-nemochonk-nano-95b-strata","include_node_capacity":true}`
	req := httptest.NewRequest(http.MethodPost, "/api/recipes/vram-matrix", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("预检 HTTP %d: %s", w.Code, w.Body.String())
	}
	var capResp struct {
		NodeCapacities []VRAMNodeCapacity `json:"node_capacities"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &capResp); err != nil {
		t.Fatal(err)
	}
	if len(capResp.NodeCapacities) != 1 {
		t.Fatalf("预期 1 条节点容量，实际 %d", len(capResp.NodeCapacities))
	}
	nc := capResp.NodeCapacities[0]
	if !nc.RAMObserved || nc.RAMAvailGB != 80.0 || nc.RequiredRAMGB != 34.0 || !nc.ExclusiveGPU || nc.CoexistBlockedReason == "" {
		t.Fatalf("VRAMNodeCapacity 缺少预期 RAM/独占裁决字段: %+v", nc)
	}

	// 2. 勾选 replace_existing=true 替换掉旧 Kokoro -> 放行
	strataDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID:        "model-nemochonk-nano-95b-strata",
		NodeID:          &a100,
		Params:          map[string]any{"port": 8000},
		ReplaceExisting: true,
	}, "", "test")
	if err != nil {
		t.Fatalf("勾选替换已有部署后部署 Strata 应放行，实际 err=%v", err)
	}

	// 3. 反向独占校验：卡上正跑 Strata 时，尝试混部极轻的 Kokoro（2.5 GiB，不同端口 8090）-> 必须硬拦截！
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-kokoro-82m",
		NodeID:   &a100,
		Params:   map[string]any{"port": 8090},
	}, "", "test"); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "Strata") {
		t.Fatalf("向已跑 Strata 的卡混部其他模型必须触发双向独占 ErrConflict，实际 err=%v", err)
	}

	// 4. 原地重配单卡唯一 Strata 部署（调整 ctx_size）-> 排除自身不应被独占拦截
	reconf, err := svc.ReconfigureDeployment(ctx, strataDep.ID, DeploymentReconfigureRequest{
		Params: map[string]any{"ctx_size": 16384},
	}, "", "test")
	if err != nil {
		t.Fatalf("单卡唯一 Strata 原地重配不应被独占守卫误拦，实际 err=%v", err)
	}
	if !reconf.Restarted {
		t.Fatalf("调整 ctx_size 应触发原地重载")
	}
}

// TestS85StrataRAMGuardAutoLowRAMConvergenceAndNodeSort 验证核心逻辑③：
// 1. 实测 RAMAvailGB 不足低内存门槛（留 10% 余量）→ 返回 ErrVRAMBlocked；
// 2. low_ram_mode=auto 落入低内存窗口（如 L4 50G×90%=45G 跑 Qwen3.8 46G/28G）→ 自动降级放行并将 low_ram_mode="on" 写入脚本与落库 params_json；
// 3. 原地重配同样自动收敛 low_ram_mode="on"；
// 4. 自动选卡在同显存下优先选 RAMAvailGB 更高的节点；
// 5. 云卡磁盘口径加固：扣 35G 系统占位或已用+10G 拦截超盘 Strata 部署。
func TestS85StrataRAMGuardAutoLowRAMConvergenceAndNodeSort(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	now := core.UTCNowISO()

	// 节点 1：实测内存仅 24 GiB 的 L4（安全可用 21.6 GiB < 28 GiB）→ 硬拦截
	l4Low := "node-l4-ram-low"
	// 节点 2：未观测 L4（回退 UsableRAMForGPU=50 GiB，安全可用 45 GiB，介于 28~46 GiB 之间）→ auto 自动收敛 low_ram_mode="on"
	l4Auto := "node-l4-ram-auto"
	// 节点 3：同显存 L4 但实测 64 GiB 内存 → 自动选卡应优先选它而非 50 GiB 的 l4Auto
	l4High := "node-l4-ram-high"
	// 节点 4：已用磁盘 125 GB 的 A100-40GB（195-125-10=60 GB < Qwen3.8 78 GB）→ 磁盘硬拦截
	a100TightDisk := "node-a100-disk-tight"

	for _, q := range []struct {
		id, name, gpu                  string
		vram, ramTot, ramAvail         float64
		ramObs                         int
		diskTot, diskUsed              float64
		createdAt                      string
	}{
		{l4Low, "低内存L4", "L4-24GB", 22.49, 32, 24, 1, 195, 20, "2026-12-28T01:00:00Z"},
		{l4Auto, "标准L4未观测", "L4-24GB", 22.49, 0, 0, 0, 195, 0, "2026-12-28T02:00:00Z"},
		{l4High, "高内存L4", "L4-24GB", 22.49, 64, 60, 1, 195, 20, "2026-12-28T01:30:00Z"},
		{a100TightDisk, "残盘A100", "A100-40GB", 39.59, 80, 76, 1, 195, 125, "2026-12-28T00:30:00Z"},
	} {
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, ram_total_gb, ram_avail_gb, ram_observed, disk_total_gb, disk_used_gb, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES (?, ?, 'colab', ?, ?, 0, ?, ?, ?, ?, ?, 'running', 'simulation', ?, ?, ?)`,
			q.id, q.name, q.gpu, q.vram, q.ramTot, q.ramAvail, q.ramObs, q.diskTot, q.diskUsed, now, q.createdAt, now); err != nil {
			t.Fatal(err)
		}
	}

	// 1. 实测内存不足硬拦截
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-qwen38-flash-next-125b-strata",
		NodeID:   &l4Low,
	}, "", "test"); !errors.Is(err, ErrVRAMBlocked) || !strings.Contains(err.Error(), "主机系统内存不足") {
		t.Fatalf("实测内存 24 GiB（安全 21.6 < 28）必须触发 ErrVRAMBlocked，实际 err=%v", err)
	}

	// 2. low_ram_mode=off 在标准 L4（安全 45 < 46）硬拦截
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-qwen38-flash-next-125b-strata",
		NodeID:   &l4Auto,
		Params:   map[string]any{"low_ram_mode": "off"},
	}, "", "test"); !errors.Is(err, ErrVRAMBlocked) {
		t.Fatalf("low_ram_mode=off 在标准 L4（45 < 46）必须拦截，实际 err=%v", err)
	}

	// 3. low_ram_mode=auto 在标准 L4（安全 45 介于 28~46）自动降级放行，并显式写入 low_ram_mode="on" 落库
	depAuto, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-qwen38-flash-next-125b-strata",
		NodeID:   &l4Auto,
		Params:   map[string]any{"low_ram_mode": "auto"},
	}, "", "test")
	if err != nil {
		t.Fatalf("low_ram_mode=auto 在标准 L4 应自动降级放行，实际 err=%v", err)
	}
	if gotMode := toString(depAuto.Params["low_ram_mode"]); gotMode != "on" {
		t.Fatalf("自动收敛低内存后落库 params_json['low_ram_mode'] 必须为 \"on\"，实际=%q", gotMode)
	}
	if !strings.Contains(strings.Join(depAuto.Logs, "\n"), "low_ram_mode 收敛为 on") {
		t.Errorf("部署日志应记录 low_ram_mode 自动收敛提示，实际=%v", depAuto.Logs)
	}
	// 验证原地重配改回 auto 也会重新收敛为 on
	reconfAuto, err := svc.ReconfigureDeployment(ctx, depAuto.ID, DeploymentReconfigureRequest{
		Params: map[string]any{"low_ram_mode": "auto", "ctx_size": 16384},
	}, "", "test")
	if err != nil {
		t.Fatalf("原地重配 auto 收敛失败: %v", err)
	}
	if gotMode := toString(reconfAuto.Deployment.Params["low_ram_mode"]); gotMode != "on" {
		t.Fatalf("原地重配落入低内存窗口时应同样将 low_ram_mode 收敛为 \"on\"，实际=%q", gotMode)
	}

	// 4. 残盘云卡磁盘口径加固：195 - 125 - 10 = 60 GB < 78 GB -> 必须拦截 ErrVRAMBlocked
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-qwen38-flash-next-125b-strata",
		NodeID:   &a100TightDisk,
	}, "", "test"); !errors.Is(err, ErrVRAMBlocked) || !strings.Contains(err.Error(), "可用磁盘安全上限") {
		t.Fatalf("云卡已用 125 GB 扣除 10 GB 缓冲仅剩 60 GB，部署 78 GB Qwen3.8 必须触发磁盘拦截，实际 err=%v", err)
	}

	// 5. 自动选卡同显存 L4 优先选高内存节点（先清掉 l4Auto 上部署，比较 l4Auto 50G vs l4High 60G）
	if _, err := svc.StopDeployment(ctx, reconfAuto.Deployment.ID, "test"); err != nil {
		t.Fatal(err)
	}
	autoPickDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-nemochonk-nano-95b-strata",
	}, "", "test")
	if err != nil {
		t.Fatalf("自动选卡部署 NemoChonk 失败: %v", err)
	}
	if autoPickDep.NodeID != l4High {
		t.Fatalf("同显存 L4 下 Strata 自动选卡应优先选更高内存节点 %s（60G > 50G），实际选了 %s", l4High, autoPickDep.NodeID)
	}
}

// TestS85StrataAdapterViewFailureDiagAndSpeedTelemetry 验证适配器渲染、视图元数据、
// 4 类 Strata 专属故障诊断规则、良性回显白名单及探活测速（strata_metrics / strata_response）。
func TestS85StrataAdapterViewFailureDiagAndSpeedTelemetry(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, executor, _ := setupTestEnv(t, core.ModeLive)
	now := core.UTCNowISO()

	// 1. 插入合规 L4 节点并部署 NemoChonk Strata（Live 模式由 stubExecutor 承接）
	l4 := "node-l4-strata-live"
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, ram_total_gb, ram_avail_gb, ram_observed, disk_total_gb, disk_used_gb, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES (?, 'L4 Live', 'colab', 'L4-24GB', 22.49, 0, 53.0, 50.0, 1, 195, 20, 'running', 'live', ?, ?, ?)`,
		l4, now, now, now); err != nil {
		t.Fatal(err)
	}
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-nemochonk-nano-95b-strata",
		NodeID:   &l4,
	}, "", "test")
	if err != nil {
		t.Fatalf("Live 部署 NemoChonk Strata 失败: %v", err)
	}
	if dep.EngineType != string(catalog.EngineStrata) {
		t.Fatalf("EngineType 应为 strata，实际=%q", dep.EngineType)
	}
	if dep.ContextParamKey == nil || *dep.ContextParamKey != "ctx_size" {
		t.Fatalf("Strata ContextParamKey 应为 ctx_size，实际=%v", dep.ContextParamKey)
	}
	if dep.QuantParamKey != nil || len(dep.AvailableQuantOptions) != 0 {
		t.Fatalf("未声明多档 strata_variant 时不应暴露无关量化下拉选项: key=%v opts=%v", dep.QuantParamKey, dep.AvailableQuantOptions)
	}
	if gotLog := expectedLogFileForDeployment(dep, 8000); gotLog != "nexus_strata_8000.log" {
		t.Fatalf("Strata 预期日志文件应为 nexus_strata_8000.log，实际=%q", gotLog)
	}

	// 验证 StrataAdapter 渲染脚本注入了家族、伴生仓、模型别名与低内存阈值
	rec, err := svc.GetRecipe(ctx, "model-nemochonk-nano-95b-strata")
	if err != nil {
		t.Fatal(err)
	}
	script, err := RenderDeployScript(rec, dep.Params, "")
	if err != nil {
		t.Fatalf("StrataAdapter 渲染脚本失败: %v", err)
	}
	for _, wantSub := range []string{
		`NEXUS_STRATA_FAMILY="nemochonk"`,
		`NEXUS_STRATA_VARIANT="GSQ-RCO-IQ2_S"`,
		`NEXUS_STRATA_COMPANION_REPO="strata-engine/NemoChonk-Nano-95B-A7B-Preview-Strata"`,
		`NEXUS_STRATA_ALIAS="ISTA-DASLab/NemoChonk-Nano-95B-A7B-Preview-GSQ-RCO-GGUF"`,
		`NEXUS_STRATA_PARALLEL="1"`,
		`--parallel "$NEXUS_STRATA_PARALLEL"`,
	} {
		if !strings.Contains(script, wantSub) {
			t.Errorf("Strata 渲染脚本缺少片段 %s", wantSub)
		}
	}

	// 2. 探活测速：支持 strata_metrics 与回退 gateway_requests 的 strata_response
	const ts = "2026-12-28T03:00:00.000000000Z"
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO gateway_requests(id,protocol,model,routing_strategy,created_at,
		timings_deployment_id,timings_prompt_tps,timings_generation_tps,timings_observed_at) VALUES (?,?,?,?,?,?,?,?,?)`,
		"req-strata-1", "openai-chat", dep.ModelName, "cache_aware", ts, dep.ID, 480.5, 62.8, ts); err != nil {
		t.Fatal(err)
	}
	executor.probeStdout = "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:" + dep.ModelName + "\n__NEXUS_LOG_START__\n__NEXUS_LOG_END__\n"
	liveResp, err := svc.GetDeploymentLiveStatus(ctx, dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if liveResp.InferenceSpeed == nil || liveResp.InferenceSpeed.Source != "strata_response" ||
		liveResp.InferenceSpeed.GenerationTokensPerSecond == nil || *liveResp.InferenceSpeed.GenerationTokensPerSecond != 62.8 {
		t.Fatalf("Strata 无实时指标时应回读 strata_response 测速，实际=%+v", liveResp.InferenceSpeed)
	}
	// 核实探针下发的健康路径为 /health 且速度引擎为 strata
	lastCall := executor.calls[len(executor.calls)-1]
	if !strings.Contains(lastCall, "HPATH='/health'") || !strings.Contains(lastCall, "NEXUS_SPEED_ENGINE='strata'") {
		t.Errorf("Strata 探针应使用 /health 与 speedEngine=strata，实际调用缺少关键参数")
	}

	executor.probeStdout = "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:" + dep.ModelName + "\n__NEXUS_SPEED__:strata_metrics,64.2,510.0\n__NEXUS_LOG_START__\n__NEXUS_LOG_END__\n"
	liveMetrics, err := svc.GetDeploymentLiveStatus(ctx, dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if liveMetrics.InferenceSpeed == nil || liveMetrics.InferenceSpeed.Source != "strata_metrics" || *liveMetrics.InferenceSpeed.GenerationTokensPerSecond != 64.2 {
		t.Fatalf("Strata 上报 strata_metrics 时应优先采纳，实际=%+v", liveMetrics.InferenceSpeed)
	}

	// 3. 四类 Strata 专属故障诊断规则 + 良性回显白名单
	diagCases := []struct {
		name    string
		logLine string
		wantSub string
	}{
		{"主机内存不足", "fatal: no host memory available for resident experts", "主机系统内存不足"},
		{"驱动或glibc过旧", "error while loading shared libraries: GLIBC_2.38 not found (too old for strata)", "驱动过旧或系统运行库"},
		{"查表或直读失败", "error: O_DIRECT pread failed on engram table", "固态硬盘查表"},
		{"校验和损坏", "RuntimeError: sha256 mismatch for strata engine binary", "校验失败"},
	}
	for _, tc := range diagCases {
		reason, matched := classifyDeploymentFailure(LiveProbeParsed{rawLogs: []string{tc.logLine}})
		if !matched || !strings.Contains(reason, tc.wantSub) {
			t.Errorf("[%s] 未命中预期诊断: matched=%v reason=%q wantSub=%q", tc.name, matched, reason, tc.wantSub)
		}
	}
	benign := "+ exec /opt/nexus-strata/strata serve --profile p.json --host 127.0.0.1 --port 8000"
	if reason, matched := classifyDeploymentFailure(LiveProbeParsed{rawLogs: []string{benign}}); matched {
		t.Errorf("Strata 良性命令行回显不得被误报为故障: matched=%v reason=%q", matched, reason)
	}
}
