package recipes

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS87VLLMExtensibleKVCacheSeparationAndReconfigure 全面验证 v2.2.84 vLLM 显存池根治方案：
// 1）用户显式指定 gpu_memory_utilization=0.85 必落库并导出 NEXUS_VLLM_GPU_MEM_UTIL="0.85"（绝不导出 AUTO）；
// 2）空卡自动提池（90%~92% 紧凑区，如 G4 Qwen4-35B BF16 819200 上下文）导出 NEXUS_VLLM_AUTO_MEM_UTIL="0.95"，
//    绝不污染 params_json["gpu_memory_utilization"] 与内部键，且部署日志准确说明双引擎行为；
// 3）二次原地重配不再被误锁 0.95：降回常规上下文后不导出任何 mem_util，重配仍处紧凑/强覆区继续走 AUTO，
//    重配显式指定 0.85 时正确切换为显式下发；
// 4）外部 API 严禁传入内部保留键 __nexus_auto_vllm_mem_util。
func TestS87VLLMExtensibleKVCacheSeparationAndReconfigure(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, execStub, _ := setupTestEnv(t, core.ModeLive)

	g4ID := "node-g4-s87-extkv"
	insertTestNode(t, store, g4ID, "瑞典G4-96GB", "G4-Blackwell-96GB", 95.59, 236, "live", core.UTCNowISO())

	rec, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-uncensored")
	if err != nil {
		t.Fatalf("加载 Qwen4-35B 无审查配方失败: %v", err)
	}

	// 1. 确认 G4 上 819200 BF16 落入 90%~92% 紧凑区，部署时自动导出 NEXUS_VLLM_AUTO_MEM_UTIL="0.95" 且不污染 params_json
	tightParams := map[string]any{
		"quantization":  "bf16",
		"max_model_len": 819200,
		"port":          8000,
	}
	depTight, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: rec.ID,
		NodeID:   &g4ID,
		Params:   tightParams,
	}, "", "admin")
	if err != nil {
		t.Fatalf("G4 空卡紧凑区部署 Qwen4-35B 819200 失败: %v", err)
	}
	if len(execStub.calls) == 0 {
		t.Fatal("实时模式部署应向远端执行器下发启动脚本")
	}
	firstScript := execStub.calls[len(execStub.calls)-1]
	if !strings.Contains(firstScript, `export NEXUS_VLLM_AUTO_MEM_UTIL="0.95"`) {
		t.Fatalf("空卡紧凑区脚本必须导出 NEXUS_VLLM_AUTO_MEM_UTIL=\"0.95\"")
	}
	if strings.Contains(firstScript, `export NEXUS_VLLM_GPU_MEM_UTIL=`) {
		t.Fatalf("空卡自动提池脚本绝不得伪装导出用户显式 NEXUS_VLLM_GPU_MEM_UTIL")
	}
	if !strings.Contains(strings.Join(depTight.Logs, "\n"), "动态可扩展缓存引擎将自动满额利用空闲显存") ||
		!strings.Contains(strings.Join(depTight.Logs, "\n"), "旧版静态池引擎将自动提池至 0.95") {
		t.Fatalf("部署日志必须准确说明动态可扩展缓存引擎与旧版静态池引擎双口径，实际 logs=%v", depTight.Logs)
	}

	var rawParams string
	if err := store.SQL.QueryRowContext(ctx, `SELECT params_json FROM recipe_deployments WHERE id = ?`, depTight.ID).Scan(&rawParams); err != nil {
		t.Fatalf("查询落库 params_json 失败: %v", err)
	}
	var persisted map[string]any
	if err := json.Unmarshal([]byte(rawParams), &persisted); err != nil {
		t.Fatalf("解析 params_json 失败: %v", err)
	}
	if _, hasUtil := persisted["gpu_memory_utilization"]; hasUtil {
		t.Fatalf("空卡自动提池绝不得把 0.95 写死到 params_json['gpu_memory_utilization']，实际 raw=%s", rawParams)
	}
	if _, hasInternal := persisted[vllmAutoTightMemUtilRenderKey]; hasInternal {
		t.Fatalf("内部渲染信号键不得落库，实际 raw=%s", rawParams)
	}

	// 2. 二次原地重配 A：将上下文降回 16384（远低于 90%），必须彻底解除自动提池，不再被旧部署误锁 0.95
	reconfNormal, err := svc.ReconfigureDeployment(ctx, depTight.ID, DeploymentReconfigureRequest{
		Params: map[string]any{
			"max_model_len": 16384,
		},
	}, "", "admin")
	if err != nil {
		t.Fatalf("二次原地重配降窗至 16384 失败: %v", err)
	}
	normalScript := execStub.calls[len(execStub.calls)-1]
	if strings.Contains(normalScript, `export NEXUS_VLLM_GPU_MEM_UTIL=`) || strings.Contains(normalScript, `export NEXUS_VLLM_AUTO_MEM_UTIL=`) {
		t.Fatalf("二次重配降回 16384 常规显存后不应残留任何 0.95 锁池导出")
	}

	// 3. 二次原地重配 B：再次升回 819200 并开启视觉看图（强覆），仍走 AUTO 而不污染 params_json
	reconfTight, err := svc.ReconfigureDeployment(ctx, reconfNormal.Deployment.ID, DeploymentReconfigureRequest{
		Params: map[string]any{
			"max_model_len": 819200,
			"vision_mode":   "on",
		},
		ForceOverride: true,
	}, "", "admin")
	if err != nil {
		t.Fatalf("二次原地重配 819200+视觉看图 失败: %v", err)
	}
	reconfTightScript := execStub.calls[len(execStub.calls)-1]
	if !strings.Contains(reconfTightScript, `export NEXUS_VLLM_AUTO_MEM_UTIL="0.95"`) {
		t.Fatalf("强覆重配 819200+视觉必须导出 NEXUS_VLLM_AUTO_MEM_UTIL=\"0.95\"")
	}
	if strings.Contains(reconfTightScript, `export NEXUS_VLLM_GPU_MEM_UTIL=`) {
		t.Fatalf("强覆重配未显式指定显存池时不得导出 NEXUS_VLLM_GPU_MEM_UTIL")
	}
	if !strings.Contains(strings.Join(reconfTight.Deployment.Logs, "\n"), "动态可扩展缓存引擎将自动满额利用空闲显存") {
		t.Fatalf("重配日志应准确说明动态可扩展缓存引擎与旧版静态池引擎行为，实际 logs=%v", reconfTight.Deployment.Logs)
	}
	if _, hasUtil := reconfTight.Deployment.Params["gpu_memory_utilization"]; hasUtil {
		t.Fatalf("重配后部署参数不得包含伪造的 gpu_memory_utilization，实际 %#v", reconfTight.Deployment.Params)
	}

	// 4. 用户显式指定 gpu_memory_utilization=0.85：严格落库并导出 NEXUS_VLLM_GPU_MEM_UTIL="0.85"，绝不导出 AUTO
	reconfExplicit, err := svc.ReconfigureDeployment(ctx, reconfTight.Deployment.ID, DeploymentReconfigureRequest{
		Params: map[string]any{
			"max_model_len":          16384,
			"vision_mode":            "off",
			"gpu_memory_utilization": 0.85,
		},
	}, "", "admin")
	if err != nil {
		t.Fatalf("显式指定 gpu_memory_utilization=0.85 重配失败: %v", err)
	}
	explicitScript := execStub.calls[len(execStub.calls)-1]
	if !strings.Contains(explicitScript, `export NEXUS_VLLM_GPU_MEM_UTIL="0.85"`) {
		t.Fatalf("用户显式指定 0.85 时脚本必须导出 NEXUS_VLLM_GPU_MEM_UTIL=\"0.85\"")
	}
	if strings.Contains(explicitScript, `export NEXUS_VLLM_AUTO_MEM_UTIL=`) {
		t.Fatalf("用户显式指定 0.85 时脚本不得同时导出 NEXUS_VLLM_AUTO_MEM_UTIL")
	}
	if gotUtil, ok := parseExplicitVLLMMemUtil(reconfExplicit.Deployment.Params, nil); !ok || math.Abs(gotUtil-0.85) > 1e-6 {
		t.Fatalf("用户显式指定的 0.85 必须完整落库，实际 ok=%v util=%.4f", ok, gotUtil)
	}

	// 5. 安全边界：外部请求试图注入内部保留键 __nexus_auto_vllm_mem_util 必须被立即拒绝
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: rec.ID,
		NodeID:   &g4ID,
		Params: map[string]any{
			"port":                       8005,
			vllmAutoTightMemUtilRenderKey: 0.99,
		},
	}, "", "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("外部请求传入内部保留键必须返回 ErrBadRequest，实际 %v", err)
	}
}

// TestS87SSHUnboundedSingleVLLMNoFalseExternalReserve 验证自有 SSH 主机容量核算：
// 1）自有主机空卡单部署未显式指定 gpu_memory_utilization 的 vLLM，实测占用 95%（旧版提池）或 99%（新版动态可扩展缓存吃满）时，
//    替换与原地重配均不把 90%~100% 差值误报为非本站外部程序占用；
// 2）一旦显式指定了 gpu_memory_utilization（如 0.50）且实测超出 50%，超出部分仍严格记为非本站外部占用绝不归零。
func TestS87SSHUnboundedSingleVLLMNoFalseExternalReserve(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	now := core.UTCNowISO()

	sshAutoID := "node-ssh-g4-auto-s87"
	sshExplicitID := "node-ssh-g4-explicit-s87"
	for _, n := range []struct {
		id   string
		name string
	}{
		{sshAutoID, "自有G4动态池"},
		{sshExplicitID, "自有G4显式池"},
	} {
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
			id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
			status, mode, last_heartbeat_at, created_at, updated_at
		) VALUES (?, ?, 'ssh', 'G4-Blackwell-96GB', 95.59, 0, 500, 50, 'running', 'simulation', ?, ?, ?)`,
			n.id, n.name, now, now, now); err != nil {
			t.Fatalf("插入自有主机节点失败: %v", err)
		}
	}

	// 节点 1：空卡单部署未指定 gpu_memory_utilization 的 Qwen4-35B 819200
	depAuto, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-qwen4-35b-a3b-uncensored",
		NodeID:   &sshAutoID,
		Params:   map[string]any{"quantization": "bf16", "max_model_len": 819200, "port": 8000},
	}, "", "admin")
	if err != nil {
		t.Fatalf("部署自有主机 G4 动态池 vLLM 失败: %v", err)
	}
	// 模拟新版 vLLM 0.36 extensible_kv_cache 吃满热后空闲显存至 94.80 / 95.59 GiB（99.2%）
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_used_gb = 94.80 WHERE id = ?`, sshAutoID); err != nil {
		t.Fatal(err)
	}
	autoCands, err := svc.capacityNodes(ctx, "simulation", sshAutoID, "")
	if err != nil || len(autoCands) != 1 {
		t.Fatalf("查询动态池自有主机容量失败: len=%d err=%v", len(autoCands), err)
	}
	if autoCands[0].ReplaceOccupiedVRAMGB != 0 {
		t.Fatalf("自有主机空卡单部署未限池 vLLM 吃满 94.80 GiB 时，替换模式不应误报外部占用，实际 %.2f GiB", autoCands[0].ReplaceOccupiedVRAMGB)
	}
	autoReconfNode, err := svc.loadNodeForReconfigureGuard(ctx, sshAutoID, "simulation", depAuto.ID)
	if err != nil {
		t.Fatal(err)
	}
	if autoReconfNode.OccupiedVRAMGB != 0 {
		t.Fatalf("自有主机空卡单部署未限池 vLLM 原地重配不应误报外部占用，实际 %.2f GiB", autoReconfNode.OccupiedVRAMGB)
	}

	// 节点 2：显式指定 gpu_memory_utilization=0.50（47.80 GiB），实测 67.80 GiB => 外部程序占用 20.00 GiB 必须严格保留
	depExp, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-gemma4-e4b-it",
		NodeID:   &sshExplicitID,
		Params:   map[string]any{"gpu_memory_utilization": 0.50, "port": 8000},
	}, "", "admin")
	if err != nil {
		t.Fatalf("部署自有主机显式 0.50 池 vLLM 失败: %v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_used_gb = 67.80 WHERE id = ?`, sshExplicitID); err != nil {
		t.Fatal(err)
	}
	expReconfNode, err := svc.loadNodeForReconfigureGuard(ctx, sshExplicitID, "simulation", depExp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(expReconfNode.ReplaceOccupiedVRAMGB-20.0) > 0.1 || math.Abs(expReconfNode.OccupiedVRAMGB-20.0) > 0.1 {
		t.Fatalf("显式 0.50 池 vLLM 超出预留上限的 20.0 GiB 必须保留为外部占用，实际 replace=%.2f occupied=%.2f",
			expReconfNode.ReplaceOccupiedVRAMGB, expReconfNode.OccupiedVRAMGB)
	}
}

// TestS87GGUFHostOffloadMiBPassthroughAndAudioLargeGPUVRAM 验证审计追加三项修复的控制面契约：
// 1）Unsloth Qwen4-35B GGUF（含 UD-IQ4_XS / UD-Q5_K_M 等 UD 前缀）准确透传 NEXUS_LLAMA_HOST_OFFLOAD_MIB；
// 2）非 Unsloth 仓库（如无 PLE 词表独立分片的模型）绝不误扣；
// 3）Qwen4 vLLM 开启 vision_mode=on 导出 NEXUS_VLLM_VISION_MODE="on"；
// 4）ZONOS3-Mini / Ming-3.0-tts 在 L4 保持原显存账不变，在大卡（>=36G）按封顶口径登记 18.0 / 17.5 GiB。
func TestS87GGUFHostOffloadMiBPassthroughAndAudioLargeGPUVRAM(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	qwen4GGUF, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-l4-gguf")
	if err != nil {
		t.Fatalf("加载 Qwen4-35B GGUF 配方失败: %v", err)
	}
	for _, tc := range []struct {
		quant   string
		wantMiB string
	}{
		{"IQ4_XS", "10986"},
		{"UD-IQ4_XS", "10986"},
		{"UD-Q4_K_M", "10986"},
		{"Q5_K_M", "14648"},
		{"UD-Q5_K_M", "14648"},
	} {
		script, err := RenderDeployScriptWithEnv(qwen4GGUF, map[string]any{"quant_tag": tc.quant}, "", "")
		if err != nil {
			t.Fatalf("渲染 Qwen4 GGUF (%s) 脚本失败: %v", tc.quant, err)
		}
		want := `NEXUS_LLAMA_HOST_OFFLOAD_MIB="` + tc.wantMiB + `"`
		if !strings.Contains(script, want) {
			t.Errorf("Qwen4 GGUF (%s) 必须透传 %s", tc.quant, want)
		}
	}

	// 非 Unsloth Qwen4 仓库不得误扣词表分片
	otherGGUF, err := svc.GetRecipe(ctx, "model-glm47-flash-gguf")
	if err != nil {
		t.Fatalf("加载对照组 GGUF 配方失败: %v", err)
	}
	otherScript, err := RenderDeployScriptWithEnv(otherGGUF, map[string]any{"quant_tag": "Q4_K_M"}, "", "")
	if err != nil {
		t.Fatalf("渲染对照组 GGUF 脚本失败: %v", err)
	}
	if !strings.Contains(otherScript, `NEXUS_LLAMA_HOST_OFFLOAD_MIB=""`) {
		t.Fatal("普通 GGUF 仓库无常驻内存 PLE 词表分片，NEXUS_LLAMA_HOST_OFFLOAD_MIB 必须为空")
	}

	// Qwen4 vLLM vision_mode=on 导出 NEXUS_VLLM_VISION_MODE="on"
	qwen4VLLM, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-uncensored")
	if err != nil {
		t.Fatalf("加载 Qwen4 vLLM 配方失败: %v", err)
	}
	visScript, err := RenderDeployScriptWithEnv(qwen4VLLM, map[string]any{"vision_mode": "on"}, "", "")
	if err != nil {
		t.Fatalf("渲染 Qwen4 视觉开启脚本失败: %v", err)
	}
	if !strings.Contains(visScript, `NEXUS_VLLM_VISION_MODE="on"`) {
		t.Fatal("开启 vision_mode=on 时必须导出 NEXUS_VLLM_VISION_MODE=\"on\"")
	}
	txtScript, err := RenderDeployScriptWithEnv(qwen4VLLM, map[string]any{"vision_mode": "off"}, "", "")
	if err != nil {
		t.Fatalf("渲染 Qwen4 纯文本脚本失败: %v", err)
	}
	if strings.Contains(txtScript, `NEXUS_VLLM_VISION_MODE="on"`) {
		t.Fatal("纯文本模式不得导出 NEXUS_VLLM_VISION_MODE=\"on\"")
	}

	// ZONOS3-Mini 与 Ming-3.0-tts 双态显存账：L4 保持实测基线，大卡对齐封顶口径
	zonos, err := svc.GetRecipe(ctx, "model-zonos3-mini")
	if err != nil {
		t.Fatalf("加载 ZONOS3-Mini 配方失败: %v", err)
	}
	ming, err := svc.GetRecipe(ctx, "model-ming-30-tts")
	if err != nil {
		t.Fatalf("加载 Ming-3.0-tts 配方失败: %v", err)
	}
	if got := EstimateDynamicVRAMGBForTarget(zonos, nil, 22.5); math.Abs(got-12.5) > 0.05 {
		t.Errorf("ZONOS3-Mini 在 L4(22.5G) 应保持 12.5 GiB，实际 %.2f", got)
	}
	if got := EstimateDynamicVRAMGBForTarget(zonos, nil, 95.59); math.Abs(got-18.0) > 0.05 {
		t.Errorf("ZONOS3-Mini 在 G4(95.59G) 应登记大卡封顶口径 18.0 GiB，实际 %.2f", got)
	}
	if got := EstimateDynamicVRAMGBForTarget(ming, nil, 22.5); math.Abs(got-15.0) > 0.05 {
		t.Errorf("Ming-3.0-tts 在 L4(22.5G) 应保持 15.0 GiB，实际 %.2f", got)
	}
	if got := EstimateDynamicVRAMGBForTarget(ming, nil, 95.59); math.Abs(got-19.5) > 0.05 {
		t.Errorf("Ming-3.0-tts 在 G4(95.59G) 应登记大卡实测封顶口径 19.5 GiB，实际 %.2f", got)
	}
}
