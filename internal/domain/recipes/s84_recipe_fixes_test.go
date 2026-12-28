package recipes

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS84P1_1_AutoTightVLLMMemUtilForceOverrideAndPersistence 覆盖 P1-1 并对齐 v2.2.84 动态可扩展缓存语义：
// 1）空卡 A100-40GB 强覆部署超 92% 的 Qwen4-FP8 视觉模型必须触发平台自动提池信号（不污染 gpu_memory_utilization），
//    渲染脚本导出 NEXUS_VLLM_AUTO_MEM_UTIL="0.95"（而不伪装成用户显式 NEXUS_VLLM_GPU_MEM_UTIL）；
// 2）初次部署与原地重配均保持 params_json 洁净（不写死 0.95），同时自有 SSH 主机单部署未显式限池的 vLLM 在实测 95% 乃至满额占用时，
//    容量核算外部残留仍为 0，不再白扣 5% 配额。
func TestS84P1_1_AutoTightVLLMMemUtilForceOverrideAndPersistence(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	rec, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-fp8")
	if err != nil {
		t.Fatalf("加载 Qwen4-35B-A3B-FP8 配方失败: %v", err)
	}

	// 1. 强覆场景：A100-40GB（可用 39.56 GiB，92% 上限 36.40 GiB）开启视觉看图预计约 37.64 GiB（>92%）
	visionParams := map[string]any{
		"quantization":  "fp8",
		"max_model_len": 16384,
		"vision_mode":   "on",
		"port":          8000,
	}
	needVision := EstimateDynamicVRAMGBForTarget(rec, visionParams, 39.56)
	if needVision <= 39.56*VRAMHardLimitRatio {
		t.Fatalf("测试前提应大于 92%% 红线（%.2f GiB），实际 %.2f GiB", 39.56*VRAMHardLimitRatio, needVision)
	}
	if _, boosted := withAutoTightVLLMMemUtil(39.56, 0, needVision, rec, visionParams, false); boosted {
		t.Fatal("未勾选 forceOverride 且超出 92% 红线时不应触发自动提池")
	}
	boostedParams, boosted := withAutoTightVLLMMemUtil(39.56, 0, needVision, rec, visionParams, true)
	if !boosted {
		t.Fatalf("强制覆盖空卡超 92%%（%.2f / 39.56 GiB）时必须触发空卡自动提池兜底", needVision)
	}
	if _, explicit := parseExplicitVLLMMemUtil(boostedParams, rec.WorkflowJSON); explicit {
		t.Fatalf("平台自动提池严禁写入 gpu_memory_utilization 冒充用户输入，实际 boostedParams=%#v", boostedParams)
	}
	if util, ok := parseAutoTightVLLMMemUtil(boostedParams); !ok || util != vllmTightAutoMemUtil {
		t.Fatalf("自动提池兜底比例应为 0.95，实际 ok=%v util=%.4f", ok, util)
	}
	script, err := RenderDeployScriptWithEnv(rec, boostedParams, "", "")
	if err != nil {
		t.Fatalf("渲染脚本失败: %v", err)
	}
	if !strings.Contains(script, `NEXUS_VLLM_AUTO_MEM_UTIL="0.95"`) {
		t.Fatal("强制覆盖空卡 vLLM 脚本必须导出 NEXUS_VLLM_AUTO_MEM_UTIL=\"0.95\"")
	}
	if strings.Contains(script, `export NEXUS_VLLM_GPU_MEM_UTIL=`) {
		t.Fatal("空卡自动提池不得导出用户显式环境变量 NEXUS_VLLM_GPU_MEM_UTIL")
	}

	// 2. 自有 SSH 主机部署 + 保持 params_json 洁净 + 容量核算零误扣验证
	sshNodeID := "node-ssh-a100-40-p11"
	now := core.UTCNowISO()
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
		id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
		status, mode, last_heartbeat_at, created_at, updated_at
	) VALUES (?, '自有A100-40', 'ssh', 'A100-40GB', 39.56, 0, 200, 20, 'running', 'simulation', ?, ?, ?)`,
		sshNodeID, now, now, now); err != nil {
		t.Fatalf("插入自有主机节点失败: %v", err)
	}

	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID:      rec.ID,
		NodeID:        &sshNodeID,
		Params:        visionParams,
		ForceOverride: true,
	}, "", "admin")
	if err != nil {
		t.Fatalf("强覆部署 Qwen4-FP8 视觉模式失败: %v", err)
	}
	var rawParams string
	if err := store.SQL.QueryRowContext(ctx, `SELECT params_json FROM recipe_deployments WHERE id = ?`, dep.ID).Scan(&rawParams); err != nil {
		t.Fatalf("读取落库 params_json 失败: %v", err)
	}
	var persisted map[string]any
	if err := json.Unmarshal([]byte(rawParams), &persisted); err != nil {
		t.Fatalf("解析落库 params_json 失败: %v", err)
	}
	if _, ok := persisted["gpu_memory_utilization"]; ok {
		t.Fatalf("平台自动提池严禁污染落库 params_json['gpu_memory_utilization']，实际 raw=%s", rawParams)
	}
	if _, ok := persisted[vllmAutoTightMemUtilRenderKey]; ok {
		t.Fatalf("内部渲染信号键不得泄露落库 params_json，实际 raw=%s", rawParams)
	}

	// 模拟显卡实测占用 0.95 * 39.56 = 37.58 GiB，自有主机替换与单卡重配核算的外部残留必须为 0
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_used_gb = ? WHERE id = ?`, 37.58, sshNodeID); err != nil {
		t.Fatalf("更新节点实测显存失败: %v", err)
	}
	cands, err := svc.capacityNodes(ctx, "simulation", "", "")
	if err != nil {
		t.Fatalf("加载候选节点容量失败: %v", err)
	}
	var found bool
	for _, c := range cands {
		if c.ID == sshNodeID {
			found = true
			if c.ReplaceOccupiedVRAMGB > 0.05 {
				t.Fatalf("自有主机空卡单部署 vLLM 实测 95%% 时替换模式不应误计外部占用，实际 ReplaceOccupiedVRAMGB=%.2f", c.ReplaceOccupiedVRAMGB)
			}
		}
	}
	if !found {
		t.Fatal("未找到待验证的自有主机节点")
	}

	// 3. 原地重配路径同样验证：先降回普通部署，再强覆重配为 vision_mode=on 且不传 gpu_memory_utilization，确认仍不污染 params_json
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET params_json = '{"quantization":"fp8","max_model_len":16384,"vision_mode":"off","port":8000}' WHERE id = ?`, dep.ID); err != nil {
		t.Fatalf("重置测试部署参数失败: %v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_used_gb = 35.0 WHERE id = ?`, sshNodeID); err != nil {
		t.Fatalf("更新节点显存失败: %v", err)
	}
	reconfResp, err := svc.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{
		Params: map[string]any{
			"vision_mode":   "on",
			"max_model_len": 16384,
		},
		ForceOverride: true,
	}, "", "admin")
	if err != nil {
		t.Fatalf("原地强覆重配失败: %v", err)
	}
	var reconfRaw string
	if err := store.SQL.QueryRowContext(ctx, `SELECT params_json FROM recipe_deployments WHERE id = ?`, reconfResp.Deployment.ID).Scan(&reconfRaw); err != nil {
		t.Fatalf("查询重配后 params_json 失败: %v", err)
	}
	var reconfPersisted map[string]any
	_ = json.Unmarshal([]byte(reconfRaw), &reconfPersisted)
	if _, ok := reconfPersisted["gpu_memory_utilization"]; ok {
		t.Fatalf("原地重配自动提池同样不得污染 params_json['gpu_memory_utilization']，实际 raw=%s", reconfRaw)
	}
	if _, ok := reconfPersisted[vllmAutoTightMemUtilRenderKey]; ok {
		t.Fatalf("原地重配内部渲染信号键不得泄露落库 params_json，实际 raw=%s", reconfRaw)
	}
}

// TestS84P1_2_OPT6_SGLangOmniAllQuantBlockedOnT4 覆盖 P1-2 与 OPT-6 守门 4：
// 全部 SGLang Omni / vLLM Omni 配方（无论 fp8 还是 bf16）在 T4-16GB 上均被硬拦截且 force_override 不可绕过。
func TestS84P1_2_OPT6_SGLangOmniAllQuantBlockedOnT4(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	cat := catalog.MustLoad()
	checked := 0
	for _, m := range cat.All() {
		wfMap := m.Workflow.ToMap()
		if !isSGLangOmniPipelineOrModel(m.ModelRepo, nil, wfMap) {
			continue
		}
		checked++
		rec, err := svc.GetRecipe(ctx, m.ID)
		if err != nil {
			t.Fatalf("读取配方 %s 失败: %v", m.ID, err)
		}
		for _, quant := range []string{"fp8", "bf16", rec.DefaultQuant} {
			params := map[string]any{"quantization": quant}
			reason := checkGPUArchitectureBlock("T4-16GB", &rec, params, resolveModelName(rec, params), false, quant)
			if reason == "" {
				t.Errorf("SGLang Omni 配方 %s（quant=%s）在 T4-16GB 未触发硬件架构硬拦截", m.ID, quant)
			}
			if _, err := adaptGPUArchitecture("T4-16GB", rec, params, true); err == nil {
				t.Errorf("SGLang Omni 配方 %s（quant=%s）在 T4-16GB 允许被 force_override 绕过", m.ID, quant)
			}
			mat, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
				RecipeID:     m.ID,
				Quantization: quant,
			})
			if err != nil {
				t.Fatalf("核算配方 %s（quant=%s）显存矩阵失败: %v", m.ID, quant, err)
			}
			if mat.RecommendedGPU != nil && *mat.RecommendedGPU == "T4-16GB" {
				t.Errorf("SGLang Omni 配方 %s（quant=%s）矩阵竟推荐了 T4-16GB", m.ID, quant)
			}
			for _, tier := range mat.Tiers {
				if tier.GPUType == "T4-16GB" && tier.Status != "blocked" {
					t.Errorf("SGLang Omni 配方 %s（quant=%s）矩阵 T4-16GB 档位必须为 blocked，实际 %s（reason=%s）",
						m.ID, quant, tier.Status, tier.Reason)
				}
			}
		}
	}
	if checked < 7 {
		t.Fatalf("预期至少拦截校验 7 款内置 SGLang Omni 语音配方，实际仅命中 %d 款", checked)
	}
}

// TestS84P1_3_VRAMMatrixEmptyVLLM92PercentAlignment 覆盖 P1-3：
// 空卡未显式指定 gpu_memory_utilization 的 vLLM 配方在 90%~92% 紧凑区标为 tight（与部署门禁一致），
// 显式指定 0.90 或超 92% 时标为 blocked。
func TestS84P1_3_VRAMMatrixEmptyVLLM92PercentAlignment(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	rec, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-uncensored")
	if err != nil {
		t.Fatal(err)
	}

	// 819200 上下文约 87.01 GiB，落在 G4-Blackwell-96GB（95.59 GiB）的 90%~92%（86.03~87.94 GiB）区间
	matDefault, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID:        rec.ID,
		Quantization:    "bf16",
		ContextLength:   819200,
		ExtraOverheadGB: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	var g4Status, g4Reason string
	for _, tier := range matDefault.Tiers {
		if tier.GPUType == "G4-Blackwell-96GB" {
			g4Status, g4Reason = tier.Status, tier.Reason
		}
	}
	if g4Status != "tight" || !strings.Contains(g4Reason, "0.95") {
		t.Fatalf("空卡 vLLM 90%%~92%% 紧凑区应标为 tight 并提示提池 0.95，实际 status=%s reason=%s", g4Status, g4Reason)
	}
	if matDefault.RecommendedGPU == nil || *matDefault.RecommendedGPU != "G4-Blackwell-96GB" {
		t.Fatalf("90%%~92%% 紧凑区应纳入推荐卡 G4-Blackwell-96GB，实际 %v", matDefault.RecommendedGPU)
	}

	// 显式指定 gpu_memory_utilization=0.90 时必须严格按 0.90 拦截
	matExplicit90, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID:             rec.ID,
		Quantization:         "bf16",
		ContextLength:        819200,
		ExtraOverheadGB:      2,
		GPUMemoryUtilization: 0.90,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tier := range matExplicit90.Tiers {
		if tier.GPUType == "G4-Blackwell-96GB" && tier.Status != "blocked" {
			t.Fatalf("显式指定 0.90 显存池时，超出 90%% 必须 blocked，实际 %s", tier.Status)
		}
	}
}

// TestS84P2_3_AndOPT6_AllCatalogParamsRegisteredAndValidated 覆盖 P2-3 与 OPT-6 守门 2：
// 全部 116 款内置配方的 extracted_params 键均已在 helpers.go paramLabelMap 登记中文标签，
// 默认值与全部枚举选项均通过 validateMediaNumericParams，且兼容 q8_0/q4_0 与 moe_backend 校验。
func TestS84P2_3_AndOPT6_AllCatalogParamsRegisteredAndValidated(t *testing.T) {
	cat := catalog.MustLoad()
	for _, m := range cat.All() {
		for _, p := range m.ExtractedParams {
			if _, ok := paramLabelMap[p.Key]; !ok {
				t.Errorf("内置配方 %s 的 extracted_params 键 %q 未在 recipes/helpers.go paramLabelMap 中登记中文标签", m.ID, p.Key)
			}
			if err := validateMediaNumericParams(map[string]any{p.Key: p.Default}); err != nil {
				t.Errorf("内置配方 %s 参数 %s 默认值 %#v 未通过入口校验: %v", m.ID, p.Key, p.Default, err)
			}
			for _, opt := range p.Options {
				if err := validateMediaNumericParams(map[string]any{p.Key: opt}); err != nil {
					t.Errorf("内置配方 %s 参数 %s 枚举选项 %q 未通过入口校验: %v", m.ID, p.Key, opt, err)
				}
			}
		}
	}
	if err := validateMediaNumericParams(map[string]any{"kv_cache_type": "q8_0/q4_0", "moe_backend": "b12x"}); err != nil {
		t.Fatalf("合法 kv_cache_type=q8_0/q4_0 与 moe_backend=b12x 应放行，实际报错: %v", err)
	}
	if err := validateMediaNumericParams(map[string]any{"moe_backend": "invalid_backend"}); err == nil {
		t.Fatal("非法 moe_backend 值必须被入口校验拦截")
	}
}

// TestS84P2_6_AndOPT5_MusicExampleAndFailureRules 覆盖 P2-6 与 OPT-5：
// 1）ACE-Music/acestep-v15-xl-turbo 匹配音乐分段歌词与曲风示例路由；
// 2）新增 ComfyUI、ACE-Step 与 SGLang Omni 显存配额冲突中文故障归因规则。
func TestS84P2_6_AndOPT5_MusicExampleAndFailureRules(t *testing.T) {
	curlEx, pyEx, presets := buildGatewayExamples(
		"https://gw.example.com/v1",
		"https://gw.example.com/v1/audio/speech",
		string(catalog.ProtocolAudioSpeech),
		"ACE-Music/acestep-v15-xl-turbo",
		"sk-test-placeholder",
	)
	if !strings.Contains(curlEx, "music.wav") || !strings.Contains(curlEx, "[Verse]") || !strings.Contains(pyEx, "music.wav") {
		t.Fatalf("acestep-v15-xl-turbo 应命中音乐示例模板，实际 curl=%s", curlEx)
	}
	if len(presets) == 0 || !strings.Contains(fmt.Sprint(presets[0]["tip"]), "曲风") {
		t.Fatalf("acestep-v15-xl-turbo 预设提示应引导填写曲风与分段歌词，实际 %#v", presets)
	}

	cases := []struct {
		name     string
		logLine  string
		wantPart string
	}{
		{"无头ComfyUI超时", "RuntimeError: 等待无头 ComfyUI 引擎就绪超时", "ComfyUI"},
		{"ACEStep权重失败", "RuntimeError: acestep planner checkpoint weight not found", "ACE-Step"},
		{"SGLangOmni配额冲突", "ValueError: sglang-omni mem_fraction_static exceeds available memory", "SGLang Omni"},
	}
	for _, tc := range cases {
		reason, matched := classifyDeploymentFailure(LiveProbeParsed{rawLogs: []string{tc.logLine}})
		if !matched || !strings.Contains(reason, tc.wantPart) {
			t.Errorf("场景 %s 期望命中含 %q 的规则，实际 matched=%v reason=%q", tc.name, tc.wantPart, matched, reason)
		}
	}
}
