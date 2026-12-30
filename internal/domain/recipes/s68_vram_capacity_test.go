package recipes

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS68CanonicalGPUTiersFromColabTruthAndNoCliffDeadlock 验证：
// 1）六档显卡规格与费率唯一来源于 colab.AllCanonicalSpecs，消除重复硬编码；
// 2）按真机物理可用显存 UsableVRAMGB 计算 92% 通用红线，消除 5 款多模态撞真卡悬崖死锁。
func TestS68CanonicalGPUTiersFromColabTruthAndNoCliffDeadlock(t *testing.T) {
	tiers := DefaultGPUTiers()
	if len(tiers) != 6 {
		t.Fatalf("期望 6 档 GPU 规格，实际 %d", len(tiers))
	}
	wantByTier := map[string]colab.GPUSpec{}
	for _, sp := range colab.AllCanonicalSpecs() {
		if sp.AcceleratorKind == colab.AcceleratorKindGPU {
			wantByTier[sp.CanonicalTier] = sp
		}
	}
	for _, tier := range tiers {
		sp, ok := wantByTier[tier.GPUType]
		if !ok {
			t.Fatalf("DefaultGPUTiers 包含非 colab 规范档位名：%q（须与 colab.AllCanonicalSpecs 一致）", tier.GPUType)
		}
		if math.Abs(tier.CUPerHour-sp.CUPerHour) > 1e-6 {
			t.Errorf("档位 %s 费率 %.2f 与 colab 权威值 %.2f 不一致", tier.GPUType, tier.CUPerHour, sp.CUPerHour)
		}
		if math.Abs(tier.VRAMGB-sp.VRAMGB) > 1e-6 {
			t.Errorf("档位 %s 标称显存 %.2f 与 colab 权威值 %.2f 不一致", tier.GPUType, tier.VRAMGB, sp.VRAMGB)
		}
	}

	// 曾撞真机 92% 悬崖的模型：在真机 L4 (22.49×0.92=20.69) 与 T4 (15.00×0.92=13.80) 上必须被矩阵阻断，不再误推 L4/T4
	// 其中 model-qwen-image-21 默认档已升级为 L4 稳跑的 comfy_int8_w4a8（16.5 GiB），切回 bf16（23.5 GiB）时仍须在 L4 阻断。
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := context.Background()
	cliffCases := []struct {
		recipeID    string
		quant       string
		blockedTier string
	}{
		{"model-flux2-dev-4bit", "", "L4-24GB"},
		{"model-qwen-image-21", "bf16", "L4-24GB"},
		{"model-glm-image", "", "L4-24GB"},
		{"model-moss-tts-v1.5", "", "L4-24GB"},
		{"model-acestep-1.5", "", "T4-16GB"},
	}
	for _, tc := range cliffCases {
		mat, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
			RecipeID:        tc.recipeID,
			Quantization:    tc.quant,
			BatchSize:       1,
			ExtraOverheadGB: 2,
		})
		if err != nil {
			t.Fatalf("核算 %s 矩阵失败：%v", tc.recipeID, err)
		}
		if mat.RecommendedGPU != nil && *mat.RecommendedGPU == tc.blockedTier {
			t.Errorf("%s 不应再推荐撞真机 92%% 悬崖的 %s（当前推荐 %s）", tc.recipeID, tc.blockedTier, *mat.RecommendedGPU)
		}
		var found bool
		for _, tier := range mat.Tiers {
			if tier.GPUType == tc.blockedTier {
				found = true
				if tier.Status != "blocked" {
					t.Errorf("%s 在真机 %s 上应为 blocked，实际 %s（reason=%s）", tc.recipeID, tc.blockedTier, tier.Status, tier.Reason)
				}
			}
		}
		if !found {
			t.Errorf("矩阵缺少规范档位 %s", tc.blockedTier)
		}
	}
	// 显式悬崖区间验证（22.0 ∈ (20.69, 22.08] 与 14.0 ∈ (13.80, 14.72]）：合流前后均严守真机物理 92% 红线
	cliffL4 := evaluateMemoryMatrix(VRAMMatrixRequest{ExtraOverheadGB: 2}, &RecipeOut{
		ID: "cliff-22g", Category: "image", EstimatedVRAMGB: 22.0, EstimatedDiskGB: 35.0,
		WorkflowJSON: map[string]any{"engine": "diffusers-image", "model_id": "example/cliff-22g"},
	})
	if cliffL4.RecommendedGPU == nil || *cliffL4.RecommendedGPU != "A100-40GB" {
		t.Errorf("22.0 GiB 落入真 L4 悬崖区（>20.69），必须跳过 L4-24GB 推荐 A100-40GB，实际 %v", cliffL4.RecommendedGPU)
	}
	cliffT4 := evaluateMemoryMatrix(VRAMMatrixRequest{ExtraOverheadGB: 2}, &RecipeOut{
		ID: "cliff-14g", Category: "audio", EstimatedVRAMGB: 14.0, EstimatedDiskGB: 12.0,
		WorkflowJSON: map[string]any{"engine": "tts-server", "model_id": "example/cliff-14g"},
	})
	if cliffT4.RecommendedGPU == nil || *cliffT4.RecommendedGPU != "L4-24GB" {
		t.Errorf("14.0 GiB 落入真 T4 悬崖区（>13.80），必须跳过 T4-16GB 推荐 L4-24GB，实际 %v", cliffT4.RecommendedGPU)
	}
}

// TestS68VLLM90PoolCoexistReconfigureAndPhantomFlag 验证 VR-P0-01 全链路：
// 1）启动期（starting，vram_used_gb=0）vLLM / Drama-3 计入预留池，并发混部必拒；
// 2）已有占用的卡混部默认 90% vLLM 必拒，显式下调 gpu_memory_utilization 后可放行且脚本真实透传；
// 3）双 vLLM 原地重配消除幽灵占用；SSH 含 vLLM 替换保留外部残余（P2-1）；isPoolReservingEngine 识别 params（P2-2）；
// 4）VRAMNodeCapacity 返回 required_vram_gb / disk_limit_gb / hardware_block_reason / allow_force_override。
func TestS68VLLM90PoolCoexistReconfigureAndPhantomFlag(t *testing.T) {
	ctx := context.Background()

	t.Run("启动期vLLM与Drama3计入预留池阻断并发双OOM", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		g4 := "node-g4-starting"
		insertTestNode(t, store, g4, "G4 启动测试卡", "G4-Blackwell-96GB", 95.59, 236, "simulation", core.UTCNowISO())
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, status, mode, params_json, created_at)
			VALUES ('dep-starting-vllm', 'model-gemma4-e4b-it', 'Gemma4 E4B', ?, 'starting', 'simulation', '{"port":8000}', ?)`,
			g4, core.UTCNowISO()); err != nil {
			t.Fatal(err)
		}
		// 遥测此时仍为 0，但 starting 期 vLLM 必须按 90% 预留池计占，禁止再混部第二个模型
		occ, err := svc.NodeOccupiedVRAM(ctx, g4)
		if err != nil {
			t.Fatal(err)
		}
		if occ[g4] < 80.0 {
			t.Fatalf("starting 期 vLLM 必须按 90%% 预留池计入占用（>=80 GiB），实际 %.2f GiB", occ[g4])
		}
		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: "model-qwen4-35b-a3b-fp8",
			NodeID:   &g4,
			Params:   map[string]any{"port": 8005},
		}, "", "test"); !errors.Is(err, ErrVRAMBlocked) {
			t.Fatalf("starting 期已有 vLLM 时共存部署第二 vLLM 必须拦截 ErrVRAMBlocked，实际 %v", err)
		}

		// 切换为 starting 期 Drama-3（82% 预留池）同样阻断混部
		if _, err := store.SQL.ExecContext(ctx, `
			UPDATE recipe_deployments SET recipe_id='model-drama-3-int4', recipe_name='Drama 3', params_json='{"port":8090}' WHERE id='dep-starting-vllm'`); err != nil {
			t.Fatal(err)
		}
		occDrama, err := svc.NodeOccupiedVRAM(ctx, g4)
		if err != nil {
			t.Fatal(err)
		}
		if occDrama[g4] < 75.0 {
			t.Fatalf("starting 期 Drama-3 在 G4 上必须按 82%% 预留池计占（>=75 GiB），实际 %.2f GiB", occDrama[g4])
		}
	})

	t.Run("已有轻占卡混部默认vLLM必拒且显式调低gpu_memory_utilization透传到启动脚本", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		a100 := "node-a100-40-mix"
		insertTestNode(t, store, a100, "A100 混部卡", "A100-40GB", 39.59, 195, "simulation", core.UTCNowISO())
		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: "model-voxcpm2",
			NodeID:   &a100,
			Params:   map[string]any{"port": 8090},
		}, "", "test"); err != nil {
			t.Fatalf("先部署轻量音频失败：%v", err)
		}
		// 已占 7.5 GiB，剩余 32.09 GiB < 39.59×0.90(35.63 GiB)，默认 0.90 vLLM 必须被拦截
		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: "model-gemma4-e4b-it",
			NodeID:   &a100,
			Params:   map[string]any{"port": 8000},
		}, "", "test"); !errors.Is(err, ErrVRAMBlocked) {
			t.Fatalf("已有 7.5 GiB 占用时混部默认 90%% 池 vLLM 必须触发 ErrVRAMBlocked，实际 %v", err)
		}
		// 显式设置 gpu_memory_utilization=0.65（需池 25.73 GiB <= 剩余 32.09 GiB，且 18.46 <= 25.73）可安全放行
		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: "model-gemma4-e4b-it",
			NodeID:   &a100,
			Params:   map[string]any{"port": 8000, "gpu_memory_utilization": 0.65},
		}, "", "test"); err != nil {
			t.Fatalf("显式调低 gpu_memory_utilization=0.65 满足剩余空间时应放行，实际失败：%v", err)
		}
		rec, err := svc.GetRecipe(ctx, "model-gemma4-e4b-it")
		if err != nil {
			t.Fatal(err)
		}
		script, err := RenderDeployScriptWithEnv(rec, map[string]any{"gpu_memory_utilization": 0.65}, "", "")
		if err != nil {
			t.Fatalf("渲染带 gpu_memory_utilization 的 vLLM 脚本失败：%v", err)
		}
		if !strings.Contains(script, `NEXUS_VLLM_GPU_MEM_UTIL="0.65"`) || !strings.Contains(script, `--gpu-memory-utilization`) {
			t.Fatalf("vLLM 渲染脚本必须透传 NEXUS_VLLM_GPU_MEM_UTIL=\"0.65\" 与 --gpu-memory-utilization，脚本片段未命中")
		}
	})

	t.Run("双vLLM重配零幽灵占用与SSH外部残余保留及params识别Drama3", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		sshNode := "node-ssh-dual-vllm"
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES (?, '自有 96G', 'ssh', 'G4-Blackwell-96GB', 96, 92, 500, 100, 'running', 'simulation', ?, ?, ?)`,
			sshNode, core.UTCNowISO(), core.UTCNowISO(), core.UTCNowISO()); err != nil {
			t.Fatal(err)
		}
		// 两个各占 0.45 池（43.2 GiB）的 vLLM 共存，另加 5.6 GiB 非本站外部进程（实测 92 GiB）
		for _, item := range []struct {
			id   string
			port int
		}{{"dep-v1", 8000}, {"dep-v2", 8001}} {
			pJSON, _ := json.Marshal(map[string]any{"port": item.port, "gpu_memory_utilization": 0.45})
			if _, err := store.SQL.ExecContext(ctx, `
				INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, status, mode, params_json, created_at)
				VALUES (?, 'model-gemma4-e4b-it', 'Gemma4', ?, 'running', 'simulation', ?, ?)`,
				item.id, sshNode, string(pJSON), core.UTCNowISO()); err != nil {
				t.Fatal(err)
			}
		}
		// 重配 dep-v1：应释放 dep-v1 的 43.2 GiB 池，保留 dep-v2 的 43.2 GiB + 外部 5.6 GiB = 48.8 GiB（旧代码会留下 92-18.5=73.5 幽灵占用！）
		nReconf, err := svc.loadNodeForReconfigureGuard(ctx, sshNode, "simulation", "dep-v1")
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(nReconf.OccupiedVRAMGB-48.8) > 0.2 {
			t.Fatalf("双 vLLM 重配期望释放 43.2G 池并保留剩余 43.2G + 外部 5.6G = 48.8 GiB，实际 %.2f GiB", nReconf.OccupiedVRAMGB)
		}
		// 全量替换 SSH 含 vLLM 节点时，外部 5.6 GiB 不可归零（P2-1）
		if math.Abs(nReconf.ReplaceOccupiedVRAMGB-5.6) > 0.2 {
			t.Fatalf("自有 SSH 含 vLLM 节点全量替换必须保留非本站外部占用 5.6 GiB，实际 %.2f GiB", nReconf.ReplaceOccupiedVRAMGB)
		}

		// P2-2：isPoolReservingEngine 通过 params 识别自定义配方覆写的 Drama-3
		customRec := RecipeOut{ID: "custom-audio", Category: "audio", WorkflowJSON: map[string]any{"engine": "tts-server", "model_id": "example/tts"}}
		if !isPoolReservingEngine(customRec, map[string]any{"pipeline_kind": "drama3_sglang_omni"}) {
			t.Errorf("isPoolReservingEngine 未识别 params 覆写的 drama3_sglang_omni")
		}
	})

	t.Run("VRAMNodeCapacity增量输出四项权威裁决字段", func(t *testing.T) {
		_, store, _, token, _, router := setupTestEnv(t, core.ModeSimulation)
		now := core.UTCNowISO()
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES
				('n-v100-ssh', '自有 V100', 'ssh', 'V100-32GB', 32, 0, 200, 130, 'running', 'simulation', ?, ?, ?),
				('n-g4-colab', '云端 G4', 'colab', 'G4-Blackwell-96GB', 95.59, 0, 236, 10, 'running', 'simulation', ?, ?, ?)`,
			now, now, now, now, now, now); err != nil {
			t.Fatal(err)
		}
		body := `{"recipe_id":"model-drama-3-int4","include_node_capacity":true}`
		req := httptest.NewRequest(http.MethodPost, "/api/recipes/vram-matrix", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("HTTP %d: %s", w.Code, w.Body.String())
		}
		var raw struct {
			NodeCapacities []map[string]any `json:"node_capacities"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		byID := map[string]map[string]any{}
		for _, item := range raw.NodeCapacities {
			if id, ok := item["node_id"].(string); ok {
				byID[id] = item
			}
		}
		v100 := byID["n-v100-ssh"]
		if v100 == nil {
			t.Fatalf("缺少 V100 节点容量项：%v", raw.NodeCapacities)
		}
		for _, field := range []string{"required_vram_gb", "disk_limit_gb", "hardware_block_reason", "allow_force_override"} {
			if _, ok := v100[field]; !ok {
				t.Errorf("V100 节点缺少新增权威字段 %q：%v", field, v100)
			}
		}
		if reason, _ := v100["hardware_block_reason"].(string); reason == "" {
			t.Errorf("V100 跑 Drama-3 必须返回非空 hardware_block_reason，实际 %v", v100)
		}
		if allow, ok := v100["allow_force_override"].(bool); !ok || allow {
			t.Errorf("V100 硬件不兼容拦截必须设置 allow_force_override=false，实际 %v", v100["allow_force_override"])
		}
		// SSH 盘上限 = (200 - 130) - 10 = 60.0 GB
		if dl, ok := v100["disk_limit_gb"].(float64); !ok || math.Abs(dl-60.0) > 0.1 {
			t.Errorf("SSH 节点 disk_limit_gb 期望 60.0，实际 %v", v100["disk_limit_gb"])
		}
		g4 := byID["n-g4-colab"]
		if g4 == nil {
			t.Fatalf("缺少 G4 节点容量项")
		}
		// G4 上 Drama-3 82% 池：95.59 * 0.82 ≈ 78.38 GiB
		if reqV, ok := g4["required_vram_gb"].(float64); !ok || reqV < 75.0 {
			t.Errorf("G4 上 Drama-3 required_vram_gb 期望按 82%% 池约 78.38 GiB，实际 %v", g4["required_vram_gb"])
		}
		if allow, ok := g4["allow_force_override"].(bool); !ok || !allow {
			t.Errorf("G4 架构兼容时 allow_force_override 期望 true，实际 %v", g4["allow_force_override"])
		}
	})
}

// TestS68VLLMWeightsQwen4KVGGUFOverheadAndNGL 验证 VR-P0-05 & VR-P1-01：
// 1）全部 10 款内置 vLLM 具备实测权重表且消除反推倒挂与切量化 23~46G 偏差；
// 2）Qwen4 KV 校准后 128K 阻断 A100-80G、900K 拦截 G4、1M NVFP4 放行 G4；
// 3）GGUF 分档固定开销解锁 5 处误拦截；
// 4）llama-server 接入 gpu_layers (-ngl) 卸载折算。
func TestS68VLLMWeightsQwen4KVGGUFOverheadAndNGL(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	// 1. Qwen4 官方 FP8 下放 A100-40GB（90% 池 35.63 GiB），且与无审查版切 FP8 保持量级一致
	q4FP8, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-fp8")
	if err != nil {
		t.Fatal(err)
	}
	matQ4FP8, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: q4FP8.ID, ExtraOverheadGB: 2})
	if err != nil {
		t.Fatal(err)
	}
	if matQ4FP8.RequiredVRAMGB > 35.63 || matQ4FP8.RecommendedGPU == nil || *matQ4FP8.RecommendedGPU != "A100-40GB" {
		t.Errorf("Qwen4-35B-FP8 卸载词表后 16K 应 <= 35.63 GiB 并推荐 A100-40GB，实际 %.2f GiB 推荐 %v", matQ4FP8.RequiredVRAMGB, matQ4FP8.RecommendedGPU)
	}
	q4Unc, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-uncensored")
	if err != nil {
		t.Fatal(err)
	}
	q4UncAsFP8 := EstimateDynamicVRAMGB(q4Unc, map[string]any{"quantization": "fp8", "max_model_len": 16384})
	if math.Abs(q4UncAsFP8-matQ4FP8.RequiredVRAMGB) > 4.0 {
		t.Errorf("同构 Qwen4 官仓 FP8 (%.2f) 与无审查切 FP8 (%.2f) 差距应 <= 4 GiB", matQ4FP8.RequiredVRAMGB, q4UncAsFP8)
	}

	// 2. Qwen4 无审查版 KV 校准：128K BF16（71.26 GiB = A100-80GB 90.03%）在空卡 92% 新口径下为 tight 紧凑可用（部署自动提池 0.95）；
	// 显式传 0.90 池上限或 262K BF16 超 92% 时必须硬阻断 A100-80GB 并推荐 G4-Blackwell-96GB；900K BF16 拦截 G4
	matQ4128, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: q4Unc.ID, ContextLength: 131072, Quantization: "bf16", ExtraOverheadGB: 2})
	if err != nil {
		t.Fatal(err)
	}
	var a100TightFound bool
	for _, tier := range matQ4128.Tiers {
		if tier.GPUType == "A100-80GB" {
			a100TightFound = true
			if tier.Status != "tight" {
				t.Errorf("Qwen4 无审查 128K BF16（%.2f GiB）在空卡 A100-80GB 90%%~92%% 紧凑区应为 tight，实际 %s", matQ4128.RequiredVRAMGB, tier.Status)
			}
		}
	}
	if !a100TightFound {
		t.Fatal("矩阵缺少 A100-80GB 档位")
	}
	matQ4128Explicit90, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: q4Unc.ID, ContextLength: 131072, Quantization: "bf16", ExtraOverheadGB: 2, GPUMemoryUtilization: 0.90})
	if err != nil {
		t.Fatal(err)
	}
	if matQ4128Explicit90.RecommendedGPU == nil || *matQ4128Explicit90.RecommendedGPU != "G4-Blackwell-96GB" {
		t.Errorf("显式 90%% 显存池下 Qwen4 无审查 128K BF16 必须阻断 A100-80GB 并推荐 G4-Blackwell-96GB，实际 %.2f GiB 推荐 %v", matQ4128Explicit90.RequiredVRAMGB, matQ4128Explicit90.RecommendedGPU)
	}
	matQ4256, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: q4Unc.ID, ContextLength: 262144, Quantization: "bf16", ExtraOverheadGB: 2})
	if err != nil {
		t.Fatal(err)
	}
	if matQ4256.RecommendedGPU == nil || *matQ4256.RecommendedGPU != "G4-Blackwell-96GB" {
		t.Errorf("Qwen4 无审查 256K BF16 超 92%% 红线必须阻断 A100-80GB 并推荐 G4-Blackwell-96GB，实际 %.2f GiB 推荐 %v", matQ4256.RequiredVRAMGB, matQ4256.RecommendedGPU)
	}
	matQ4900, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: q4Unc.ID, ContextLength: 900000, Quantization: "bf16", ExtraOverheadGB: 2})
	if err != nil {
		t.Fatal(err)
	}
	if matQ4900.RecommendedGPU != nil {
		t.Errorf("Qwen4 无审查 900K BF16 按瑞典实测必爆 G4，矩阵必须全档拦截，实际 %.2f GiB 推荐 %v", matQ4900.RequiredVRAMGB, *matQ4900.RecommendedGPU)
	}

	// 3. DeepSeek-R1-Qwen3-8B & Gemma4-E4B-IT：真实权重无倒挂，拦死 L4 必爆死区
	ds8b, err := svc.GetRecipe(ctx, "model-deepseek-r1-qwen3-8b")
	if err != nil {
		t.Fatal(err)
	}
	matDS16K, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: ds8b.ID, ContextLength: 16384, Quantization: "bf16", ExtraOverheadGB: 2})
	if err != nil {
		t.Fatal(err)
	}
	if matDS16K.Breakdown.WeightsGB < 15.0 || matDS16K.RequiredVRAMGB <= 20.24 {
		t.Errorf("DeepSeek-R1-8B 16K BF16 实重应 >=15 GiB 且总量 > 真 L4 90%% 池 20.24 GiB，实际 %+v total=%.2f", matDS16K.Breakdown, matDS16K.RequiredVRAMGB)
	}
	matDS8K, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: ds8b.ID, ContextLength: 8192, Quantization: "bf16", ExtraOverheadGB: 2})
	if err != nil {
		t.Fatal(err)
	}
	if matDS8K.RecommendedGPU == nil || *matDS8K.RecommendedGPU != "L4-24GB" {
		t.Errorf("DeepSeek-R1-8B 8K BF16 应稳守 L4-24GB，实际 %.2f GiB 推荐 %v", matDS8K.RequiredVRAMGB, matDS8K.RecommendedGPU)
	}
	gemmaE4B, err := svc.GetRecipe(ctx, "model-gemma4-e4b-it")
	if err != nil {
		t.Fatal(err)
	}
	matE4B, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: gemmaE4B.ID, ContextLength: 8192, Quantization: "bf16", ExtraOverheadGB: 2})
	if err != nil {
		t.Fatal(err)
	}
	if matE4B.Breakdown.WeightsGB < 14.5 {
		t.Errorf("Gemma4-E4B-IT 全模态实重应 >=14.5 GiB，不再被反推吞噬，实际 %.2f GiB", matE4B.Breakdown.WeightsGB)
	}

	// 4. Muse-Glimmer-1.5-30B 实重 51.68 GiB，切 FP8 不缩放视觉编码器
	museVLLM, err := svc.GetRecipe(ctx, "model-muse-glimmer-15-30b")
	if err != nil {
		t.Fatal(err)
	}
	matMuse, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: museVLLM.ID, ContextLength: 32768, Quantization: "bf16", ExtraOverheadGB: 2})
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(matMuse.Breakdown.WeightsGB-51.68) > 0.2 {
		t.Errorf("Muse-Glimmer-1.5-30B vLLM 实重应约 51.68 GiB，实际 %.2f GiB", matMuse.Breakdown.WeightsGB)
	}

	// 5. GGUF 解除 4~6 GiB 虚胖开销：解锁 5 处误拦截
	museGGUF, err := svc.GetRecipe(ctx, "model-muse-glimmer-15-30b-uncensored-gguf")
	if err != nil {
		t.Fatal(err)
	}
	matMuseQ5, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: museGGUF.ID, Quantization: "Q5_K_M", ContextLength: 16384, ExtraOverheadGB: 2})
	if err != nil {
		t.Fatal(err)
	}
	if matMuseQ5.RecommendedGPU == nil || *matMuseQ5.RecommendedGPU != "L4-24GB" {
		t.Errorf("解除虚胖开销后 Muse-Glimmer-30B-GGUF Q5_K_M 应可在 L4-24GB 放行，实际 %.2f GiB 推荐 %v", matMuseQ5.RequiredVRAMGB, matMuseQ5.RecommendedGPU)
	}
	coderUnc, err := svc.GetRecipe(ctx, "model-qwen3-coder-next-uncensored-gguf")
	if err != nil {
		t.Fatal(err)
	}
	matCoderQ8, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: coderUnc.ID, Quantization: "Q8_0", ContextLength: 131072, ExtraOverheadGB: 2})
	if err != nil {
		t.Fatal(err)
	}
	if matCoderQ8.RecommendedGPU == nil || *matCoderQ8.RecommendedGPU != "G4-Blackwell-96GB" {
		t.Errorf("解除 6.20G 虚胖开销后 Qwen3-Coder-Next-Uncensored Q8_0@128K 应可在 G4-Blackwell-96GB 放行，实际 %.2f GiB 推荐 %v", matCoderQ8.RequiredVRAMGB, matCoderQ8.RecommendedGPU)
	}

	// 6. llama-server 接入 gpu_layers (-ngl) 卸载折算
	ds70b, err := svc.GetRecipe(ctx, "model-deepseek-v41-flash-abliterated-gguf")
	if err != nil {
		t.Fatal(err)
	}
	fullVRAM := EstimateDynamicVRAMGB(ds70b, map[string]any{"gpu_layers": 99})
	halfVRAM := EstimateDynamicVRAMGB(ds70b, map[string]any{"gpu_layers": 40})
	if halfVRAM >= fullVRAM-12.0 || halfVRAM > 36.42 {
		t.Errorf("70B GGUF gpu_layers=40 卸载一半层后显存应显著低于全层（%.2f）并可在 A100-40GB 放行（<=36.42），实际 %.2f", fullVRAM, halfVRAM)
	}
}

// TestS68MultimodalDualModeSmallWeightsTuningGuardAndFallback 验证 VR-P0-03 & VR-P1-05：
// 1）小模型 weights_gb > 0；
// 2）16+ 款多模态大卡直驻切换、flux3 9B 扩写、Drama-3 82% 池、非文本换仓不谎报 generic；
// 3）热调 2048² / 长帧在 lifecycle.go 触发显存拦截；
// 4）unknownRecipeMemory 缩窗不倒扣权重、兜底 KV 收敛不再虚高 73 倍、近似参数量容差。
func TestS68MultimodalDualModeSmallWeightsTuningGuardAndFallback(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	// 1. 小模型权重分项绝不为 0.00 GB
	for _, rid := range []string{"model-kokoro-82m", "model-funasr-sensevoice-small", "model-qwen3-asr-0.6b"} {
		mat, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: rid, ExtraOverheadGB: 2})
		if err != nil {
			t.Fatal(err)
		}
		if mat.Breakdown.WeightsGB <= 0.8 {
			t.Errorf("%s 小模型权重分项被误扣为 %.2f GiB（应 > 0.8 GiB）", rid, mat.Breakdown.WeightsGB)
		}
	}

	// 2. 多模态大卡直驻双态建模：同一模型在 80G 卸载 vs G4 直驻或 L4 卸载 vs 80G 直驻有明显双态差异
	qwenImg, err := svc.GetRecipe(ctx, "model-qwen-image-2512")
	if err != nil {
		t.Fatal(err)
	}
	v80 := EstimateDynamicVRAMGBForTarget(qwenImg, nil, 79.15)
	v96 := EstimateDynamicVRAMGBForTarget(qwenImg, nil, 95.59)
	if v96 < 58.0 || v96-v80 < 15.0 {
		t.Errorf("model-qwen-image-2512 在 A100-80G 卸载（%.2f）与 G4-96G 直驻（%.2f）应体现 >=15 GiB 双态切换", v80, v96)
	}
	flux3, err := svc.GetRecipe(ctx, "model-flux3-image-klein")
	if err != nil {
		t.Fatal(err)
	}
	// 默认 FLUX3 Klein 已切换为官方 int8-convrot 三件套 + 必填 W4A8 9B 扩写：L4 分时卸载 ~15 GiB，>=34G 卡常驻 ~19.5 GiB
	if vL4, vA100 := EstimateDynamicVRAMGBForTarget(flux3, nil, 22.49), EstimateDynamicVRAMGBForTarget(flux3, nil, 39.59); vA100 < 19.0 || vA100 <= vL4 {
		t.Errorf("model-flux3-image-klein（int8-convrot+W4A8）在 >=34G 卡应体现常驻阶跃（>=19 GiB），实际 L4=%.2f A100=%.2f", vL4, vA100)
	}
	flux3BF16, err := svc.GetRecipe(ctx, "model-flux3-image-klein-bf16")
	if err != nil {
		t.Fatal(err)
	}
	if vL4, vA100 := EstimateDynamicVRAMGBForTarget(flux3BF16, nil, 22.49), EstimateDynamicVRAMGBForTarget(flux3BF16, nil, 39.59); vA100 < 23.0 || vA100 <= vL4 {
		t.Errorf("model-flux3-image-klein-bf16 在 >=34G 卡应计入 BF16 9B 扩写（>=23 GiB），实际 L4=%.2f A100=%.2f", vL4, vA100)
	}
	// 非文本换仓不再谎报 generic
	matChangedMM, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID:        qwenImg.ID,
		ModelID:         "example/custom-image-fork",
		ExtraOverheadGB: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if matChangedMM.EstimateBasis == "generic" {
		t.Errorf("非文本换仓不应谎报 estimate_basis=\"generic\"，实际 %q", matChangedMM.EstimateBasis)
	}

	// 3. 视频/生图热调分辨率与长帧在 lifecycle.go 触发显存拦截
	t4 := "node-t4-tune"
	g4 := "node-g4-tune"
	insertTestNode(t, store, t4, "T4 图像热调卡", "T4-16GB", 15.00, 195, "simulation", core.UTCNowISO())
	insertTestNode(t, store, g4, "G4 视频热调卡", "G4-Blackwell-96GB", 95.59, 236, "simulation", core.UTCNowISO())
	imgDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-sdxl-turbo", NodeID: &t4}, "", "test")
	if err != nil {
		t.Fatalf("T4 部署 SDXL-Turbo 失败：%v", err)
	}
	bigRes := "2048x2048"
	bigN := 4
	if _, err := svc.UpdateDeploymentTuning(ctx, imgDep.ID, RuntimeTuningConfig{Resolution: &bigRes, N: &bigN}, "", "test"); !errors.Is(err, ErrVRAMBlocked) {
		t.Fatalf("T4 上 SDXL-Turbo 热调 2048x2048 且 n=4 必须触发显存拦截 ErrVRAMBlocked，实际 %v", err)
	}
	vidDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &g4}, "", "test")
	if err != nil {
		t.Fatalf("G4 部署 MiniMax-H3 失败：%v", err)
	}
	longFrames := 362
	if _, err := svc.UpdateDeploymentTuning(ctx, vidDep.ID, RuntimeTuningConfig{Frames: &longFrames}, "", "test"); !errors.Is(err, ErrVRAMBlocked) {
		t.Fatalf("G4 上 MiniMax-H3 热调 362 帧必须触发显存拦截 ErrVRAMBlocked，实际 %v", err)
	}

	// 4. unknownRecipeMemory 缩窗绝不倒扣权重，且兜底 KV 系数收敛不再虚高 73 倍
	baseFactor, _ := resolveQuantBytesFactor("Q4_K_M")
	shrunk := unknownRecipeMemory(70, 44.0, 16384, 8192, 1, baseFactor, baseFactor, 0)
	if shrunk.totalGB() <= 36.8 {
		t.Errorf("未知 70B Q4 缩窗至 8K 绝不得倒扣权重骗过 A100-40GB（<=36.8 GiB），实际 %.2f GiB（%+v）", shrunk.totalGB(), shrunk)
	}
	gen30B := genericMemory(31.6, quantBytesPerParam["bf16"], 131072, 1, 2.0)
	if gen30B.KVCacheGB > 35.0 {
		t.Errorf("兜底 31.6B 128K KV 应收敛至合理区间（<=35 GiB），不再按旧公式虚高至 58.78 GiB，实际 %.2f GiB", gen30B.KVCacheGB)
	}

	// 5. P2-3：近似参数量容差（27.8 传 28.0 仍命中配方基线）
	qwen27, err := svc.GetRecipe(ctx, "model-qwen38-27b-fp8")
	if err != nil {
		t.Fatal(err)
	}
	matApprox, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID:        qwen27.ID,
		ModelParamsB:    28.0,
		ExtraOverheadGB: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if matApprox.EstimateBasis != "architecture" {
		t.Errorf("27.8B 配方传入四舍五入值 28.0 仍应命中配方架构基线，实际 basis=%q", matApprox.EstimateBasis)
	}
}

// TestS68DiskDynamicTransferSSHDiskLimitAndGPUArchGuard 验证磁盘统一与硬件架构门禁升级：
// 1）GGUFAdapter 向远端传递动态 estimateRequiredDiskGB；
// 2）自有 SSH 主机按 max(0, (disk_total_gb - disk_used_gb) - 10.0) 校验磁盘；
// 3）adaptGPUArchitecture 拦截 V100/P100/T4 的 FP8 与 Drama-3、拦截非 Blackwell 的原生 NVFP4，删废弃 bnb 降级且不可强覆。
func TestS68DiskDynamicTransferSSHDiskLimitAndGPUArchGuard(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	// 1. GGUFAdapter 透传动态磁盘需求（不再传静态 52.0）
	coderRec, err := svc.GetRecipe(ctx, "model-qwen3-coder-next-gguf")
	if err != nil {
		t.Fatal(err)
	}
	script, err := RenderDeployScriptWithEnv(coderRec, map[string]any{"quant_tag": "Q8_0"}, "", "")
	if err != nil {
		t.Fatalf("渲染 Qwen3-Coder-Next Q8_0 脚本失败：%v", err)
	}
	if strings.Contains(script, `NEXUS_REQUIRED_DISK_GB="52.0"`) || !strings.Contains(script, `NEXUS_REQUIRED_DISK_GB="82.9"`) {
		t.Fatalf("GGUFAdapter 选 Q8_0 必须向远端透传动态 NEXUS_REQUIRED_DISK_GB=\"82.9\"，而非静态 52.0")
	}

	// 2. 自有 SSH 主机磁盘上限 = max(0, (disk_total_gb - disk_used_gb) - 10.0)
	sshDiskNode := "node-ssh-tight-disk"
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES (?, '自有残盘机', 'ssh', 'G4-Blackwell-96GB', 96, 0, 200, 145, 'running', 'simulation', ?, ?, ?)`,
		sshDiskNode, core.UTCNowISO(), core.UTCNowISO(), core.UTCNowISO()); err != nil {
		t.Fatal(err)
	}
	// 可用上限 = (200 - 145) - 10 = 45.0 GB；coderRec 默认 Q4 需 52 GB -> 必须拦截 ErrVRAMBlocked
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: coderRec.ID,
		NodeID:   &sshDiskNode,
	}, "", "test"); !errors.Is(err, ErrVRAMBlocked) {
		t.Fatalf("自有 SSH 主机扣除已用与 10G 缓冲仅剩 45G，部署 52G 模型必须拦截 ErrVRAMBlocked，实际 %v", err)
	}

	// 3. 硬件架构门禁覆盖全部 <sm_80 显卡的原生/动态 FP8（删废弃 bitsandbytes 降级）及非 Blackwell 原生 NVFP4，且不可强覆
	vllmFP8Rec, err := svc.GetRecipe(ctx, "model-qwen38-27b-fp8")
	if err != nil {
		t.Fatal(err)
	}
	vllmDynFP8Rec, err := svc.GetRecipe(ctx, "model-dolphin-mistral-24b-venice")
	if err != nil {
		t.Fatal(err)
	}
	for _, gpu := range []string{"T4-16GB", "V100-32GB", "P100-16GB", "RTX 2080 Ti"} {
		for _, force := range []bool{false, true} {
			if _, err := adaptGPUArchitecture(gpu, vllmFP8Rec, map[string]any{}, force); !errors.Is(err, ErrBadRequest) {
				t.Errorf("原生 FP8 在 %s (force=%v) 必须硬拦截 ErrBadRequest，实际 %v", gpu, force, err)
			}
			p := map[string]any{"quantization": "fp8"}
			if _, err := adaptGPUArchitecture(gpu, vllmDynFP8Rec, p, force); !errors.Is(err, ErrBadRequest) {
				t.Errorf("动态 FP8 在 %s (force=%v) 必须硬拦截（废弃 bitsandbytes 降级），实际 err=%v params=%v", gpu, force, err, p)
			}
		}
	}
	nvfp4Rec := RecipeOut{
		ID: "custom-nvfp4", Name: "NVFP4 测试模型", Category: "llm",
		ModelRepo: "nvidia/Llama-3.3-70B-NVFP4", DefaultQuant: "nvfp4",
		WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "nvidia/Llama-3.3-70B-NVFP4"},
	}
	for _, gpu := range []string{"T4-16GB", "L4-24GB", "A100-80GB", "H100-80GB"} {
		if _, err := adaptGPUArchitecture(gpu, nvfp4Rec, map[string]any{}, true); !errors.Is(err, ErrBadRequest) {
			t.Errorf("原生 NVFP4 vLLM 在非 Blackwell 显卡 %s 上即便 force=true 也必须硬拦截，实际 %v", gpu, err)
		}
	}
	if _, err := adaptGPUArchitecture("G4-Blackwell-96GB", nvfp4Rec, map[string]any{}, false); err != nil {
		t.Errorf("原生 NVFP4 vLLM 在 G4-Blackwell-96GB 上应放行，实际 %v", err)
	}
}
