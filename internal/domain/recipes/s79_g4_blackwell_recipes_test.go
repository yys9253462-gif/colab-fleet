package recipes

import (
	"context"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS79G4BlackwellNVFP4CatalogAndVLLMTurbo 全面验证 G4 Blackwell 96GB 真机实测校准后的 10 款新配方与加速护栏：
// 1. 9 款原生 NVFP4 旗舰与无审查配方锁定 G4-Blackwell-96GB（非 Blackwell 硬件拦截）；Gemma 4 31B FP8 放行大卡并拦截 T4/L4；
// 2. 全系 10 款新配方均基于 A6 真机实测标注 measured，透传安全 max_num_seqs，并验证 Nemotron-3.5 b12x / Qwen3-Coder 禁思考解析 / Heretic 关 MTP；
// 3. 既有 Qwen4 无审查旗舰版透传 max_num_seqs=64 与原生 MTP，KV 缓存切换显存单调递减且跨架构拦截生效；
// 4. 面板失败诊断新增 Mamba 超块 / 缺失 mtp.* 权重 / ModelOpt 量化拒载 / PTX 工具链不兼容四条规则，并修复未命中时保留日志前缀根因行。
func TestS79G4BlackwellNVFP4CatalogAndVLLMTurbo(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	cat := catalog.MustLoad()
	if cat.Len() != 144 {
		t.Fatalf("内置配方总数应为 144，实际 %d", cat.Len())
	}

	type wantG4 struct {
		cat          string
		quant        string
		maxVRAM      float64
		blackwellOnly bool
		expectMTP    bool
		expectSeqs   string
		expectMoE    string
		expectReason string
	}
	wantG4Recipes := map[string]wantG4{
		"model-nemotron3-super-120b-nvfp4":      {"llm", "nvfp4", 80.5, true, true, "32", "", "deepseek_r1"},
		"model-qwen4-35b-a3b-nvfp4":             {"llm", "nvfp4", 31.0, true, true, "64", "", "qwen4"},
		"model-muse-glimmer-15-30b-nvfp4":       {"llm", "nvfp4", 23.5, true, false, "64", "", "muse_glimmer"},
		"model-qwen3-coder-next-nvfp4":          {"llm", "nvfp4", 50.8, true, false, "64", "", "off"},
		"model-qwen36-35b-a3b-nvfp4":            {"llm", "nvfp4", 28.0, true, true, "64", "", "qwen3"},
		"model-nemotron35-lightning-30b-nvfp4":  {"llm", "nvfp4", 25.0, true, false, "64", "b12x", "deepseek_r1"},
		"model-qwen4-35b-a3b-abliterated-nvfp4": {"uncensored", "nvfp4", 30.2, true, true, "64", "", "qwen4"},
		"model-qwen36-35b-a3b-heretic-nvfp4":    {"uncensored", "nvfp4", 27.6, true, false, "64", "", "qwen3"},
		"model-qwen38-27b-abliterated-nvfp4":    {"uncensored", "nvfp4", 28.5, true, true, "64", "", "qwen3"},
		"model-gemma4-31b-heretic-nvfp4":        {"uncensored", "fp8", 43.0, false, false, "64", "", "gemma4"},
	}

	for id, want := range wantG4Recipes {
		rec, err := svc.GetRecipe(ctx, id)
		if err != nil {
			t.Fatalf("读取 G4 配方 %s 失败: %v", id, err)
		}
		if rec.Category != want.cat || rec.DefaultGPU != "G4-Blackwell-96GB" || rec.DefaultQuant != want.quant {
			t.Errorf("%s 基础元数据异常: cat=%q gpu=%q quant=%q", id, rec.Category, rec.DefaultGPU, rec.DefaultQuant)
		}
		if rec.DefaultVRAMGB <= 22.08 || rec.DefaultVRAMGB > 86.03 || rec.DefaultVRAMGB > want.maxVRAM {
			t.Errorf("%s 默认动态显存 %.2f GiB 越界或落入悬崖区（预期 (22.08, %.2f]）", id, rec.DefaultVRAMGB, want.maxVRAM)
		}
		if src, _ := rec.WorkflowJSON["l4_speed_source"].(string); src != "measured" {
			t.Errorf("%s 已在 A6 实测通关，应标注 measured，实际 %q", id, src)
		}

		mat, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: id, BatchSize: 1, ExtraOverheadGB: 2})
		if err != nil {
			t.Fatalf("核算 %s 显存矩阵失败: %v", id, err)
		}
		if mat.EstimateBasis != "architecture" {
			t.Errorf("%s 应命中 architecture 精确架构核算，实际 %q", id, mat.EstimateBasis)
		}
		if want.blackwellOnly {
			if mat.RecommendedGPU == nil || *mat.RecommendedGPU != "G4-Blackwell-96GB" {
				t.Errorf("%s 推荐显卡必须为 G4-Blackwell-96GB，实际 %v", id, mat.RecommendedGPU)
			}
			for _, tier := range mat.Tiers {
				if tier.GPUType == "G4-Blackwell-96GB" {
					if tier.Status == "blocked" {
						t.Errorf("%s 在 G4-Blackwell-96GB 不应被拦截: %s", id, tier.Reason)
					}
				} else if tier.Status != "blocked" || !strings.Contains(tier.Reason, "Blackwell") {
					t.Errorf("%s 在非 Blackwell 卡 %s 上必须触发架构硬拦截，实际 status=%s reason=%s", id, tier.GPUType, tier.Status, tier.Reason)
				}
			}
		} else {
			for _, tier := range mat.Tiers {
				if tier.GPUType == "G4-Blackwell-96GB" && tier.Status == "blocked" {
					t.Errorf("%s 在 G4-Blackwell-96GB 不应被拦截: %s", id, tier.Reason)
				}
				if (tier.GPUType == "T4-16GB" || tier.GPUType == "L4-24GB") && tier.Status != "blocked" {
					t.Errorf("%s 在 %s 上必须拦截，实际 status=%s", id, tier.GPUType, tier.Status)
				}
			}
		}

		script, err := RenderDeployScript(rec, mergeRecipeParams(rec, nil), "")
		if err != nil {
			t.Fatalf("渲染 %s 部署脚本失败: %v", id, err)
		}
		if !strings.Contains(script, `NEXUS_VLLM_KV_DTYPE="fp8"`) {
			t.Errorf("%s 部署脚本应透传默认 fp8 键值缓存", id)
		}
		if !strings.Contains(script, `NEXUS_VLLM_MAX_NUM_SEQS="`+want.expectSeqs+`"`) {
			t.Errorf("%s 部署脚本应透传安全并发上限 max_num_seqs=%s", id, want.expectSeqs)
		}
		if want.expectMoE != "" && !strings.Contains(script, `NEXUS_VLLM_MOE_BACKEND="`+want.expectMoE+`"`) {
			t.Errorf("%s 部署脚本应透传 moe_backend=%s", id, want.expectMoE)
		}
		if want.expectReason != "" && !strings.Contains(script, `export NEXUS_VLLM_REASONING_PARSER="`+want.expectReason+`"`) {
			t.Errorf("%s 部署脚本思考解析器应为 %s", id, want.expectReason)
		}
		if want.expectMTP {
			if !strings.Contains(script, `NEXUS_VLLM_SPEC_MODE="mtp"`) {
				t.Errorf("%s 作为原生含权重 MTP 模型应默认启用 NEXUS_VLLM_SPEC_MODE=\"mtp\"", id)
			}
		} else if strings.Contains(script, `NEXUS_VLLM_SPEC_MODE="mtp"`) {
			t.Errorf("%s 不应默认开启 spec_mode=mtp", id)
		}
	}

	// 验证既有旗舰 Qwen4 无审查版（vLLM 原版）：透传 max_num_seqs=64 + 原生 MTP + 800K KV 缓存压缩与跨架构拦截
	qwen4Unc, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-uncensored")
	if err != nil {
		t.Fatal(err)
	}
	if sm, _ := qwen4Unc.WorkflowJSON["spec_mode"].(string); sm != "mtp" {
		t.Fatalf("Qwen4 无审查旗舰版应默认开启 spec_mode=mtp，实际 %q", sm)
	}
	qScript, err := RenderDeployScript(qwen4Unc, mergeRecipeParams(qwen4Unc, nil), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(qScript, `NEXUS_VLLM_SPEC_MODE="mtp"`) || !strings.Contains(qScript, `NEXUS_VLLM_MAX_NUM_SEQS="64"`) {
		t.Error("Qwen4 无审查旗舰版部署脚本未启用原生 MTP 或安全 max_num_seqs=64")
	}

	vAuto := EstimateDynamicVRAMGB(qwen4Unc, map[string]any{"max_model_len": 819200, "kv_cache_dtype": "auto"})
	vFP8 := EstimateDynamicVRAMGB(qwen4Unc, map[string]any{"max_model_len": 819200, "kv_cache_dtype": "fp8"})
	vNVFP4 := EstimateDynamicVRAMGB(qwen4Unc, map[string]any{"max_model_len": 819200, "kv_cache_dtype": "nvfp4"})
	if !(vAuto > vFP8+5.0 && vFP8 > vNVFP4+3.0) {
		t.Fatalf("800K 下 Qwen4 KV 缓存压缩显存应显著递减: auto=%.2f fp8=%.2f nvfp4=%.2f", vAuto, vFP8, vNVFP4)
	}

	matKV, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID:      "model-qwen4-35b-a3b-uncensored",
		Quantization:  "bf16",
		ContextLength: 204800,
		KVCacheDtype:  "nvfp4",
		BatchSize:     1,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tier := range matKV.Tiers {
		if tier.GPUType == "A100-80GB" && tier.Status != "blocked" {
			t.Errorf("A100-80GB 选择 kv_cache_dtype=nvfp4 必须被架构硬拦截，实际 status=%s", tier.Status)
		}
		if tier.GPUType == "G4-Blackwell-96GB" && tier.Status == "blocked" {
			t.Errorf("G4-Blackwell-96GB 选择 kv_cache_dtype=nvfp4 应绿灯放行，实际 blocked: %s", tier.Reason)
		}
	}
}

// TestS80FailureDiagnosticsAndRootCausePreservation 验证真机捕获的 4 类 vLLM 故障精准归因，
// 并验证未命中规则时保留「--- 日志末尾 ---」之前的根因异常行，不再被尾部 20 行 APIServer 堆栈淹没。
func TestS80FailureDiagnosticsAndRootCausePreservation(t *testing.T) {
	cases := []struct {
		name    string
		logLine string
		wantSub string
	}{
		{
			name:    "Mamba缓存块不足",
			logLine: "ValueError: max_num_seqs (1024) exceeds available Mamba cache blocks (954). Each decode sequence requires one Mamba cache block.",
			wantSub: "max_num_seqs",
		},
		{
			name:    "量化缺失MTP权重",
			logLine: "ValueError: MTP speculative decoding needs the checkpoint's `mtp.*` weights, but it has none (quantization tools may drop them)",
			wantSub: "mtp.*",
		},
		{
			name:    "ModelOpt量化枚举拒载",
			logLine: "Value error, ModelOpt currently only supports: ['FP8', 'NVFP4'] quantizations in vLLM. Please check the `hf_quant_config.json`",
			wantSub: "量化封装格式",
		},
		{
			name:    "PTX工具链不兼容",
			logLine: "torch.AcceleratorError: CUDA error: the provided PTX was compiled with an unsupported toolchain. Search for cudaErrorUnsupportedPtxVersion",
			wantSub: "PTX 版本不兼容",
		},
	}
	for _, tc := range cases {
		reason, matched := classifyDeploymentFailure(LiveProbeParsed{
			rawLogs: []string{tc.logLine, "--- 日志末尾 ---", "RuntimeError: Engine core initialization failed. See root cause above."},
		})
		if !matched || !strings.Contains(reason, tc.wantSub) {
			t.Errorf("[%s] 故障归因未命中预期: matched=%v reason=%q wantSub=%q", tc.name, matched, reason, tc.wantSub)
		}
	}

	// 未命中预置规则时，必须保留放在「--- 日志末尾 ---」之前的核心根因异常行，不能被尾部 25 行堆栈截没。
	raw := []string{"CustomEngineFatalError: unique-inner-root-cause-42", "--- 日志末尾 ---"}
	for i := 0; i < 25; i++ {
		raw = append(raw, "File \"/usr/lib/python3.13/asyncio/runners.py\", line 119, in run")
	}
	_, evidence := deploymentFailureEvidenceLines(LiveProbeParsed{rawLogs: raw})
	joined := strings.Join(evidence, "\n")
	if !strings.Contains(joined, "unique-inner-root-cause-42") {
		t.Fatalf("未命中规则的兜底日志把分隔行之前的根因异常截丢了:\n%s", joined)
	}
}

// TestS81VLLMEmptyCardTight90To92GuardAlignment 验证前后端 92% 安全红线统一：
// 1. 空卡 G4（95.59 GB）部署 800K 无审查 Qwen4（87.01 GB，处于 90%=86.03 与 92%=87.94 之间）无需强制覆盖即可直接放行，
//    并自动在渲染脚本注入 NEXUS_VLLM_AUTO_MEM_UTIL="0.95"（新版动态可扩展缓存跳过封顶，旧版静态池兜底提池）；
// 2. 超过 92% 红线（如 1M 上下文）、显式压低 gpu_memory_utilization 或同卡已有占用时，仍严格触发 ErrVRAMBlocked 防爆。
func TestS81VLLMEmptyCardTight90To92GuardAlignment(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	rec, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-uncensored")
	if err != nil {
		t.Fatal(err)
	}

	g4ID := "node-g4-tight-800k"
	insertTestNode(t, store, g4ID, "竞速胜出 G4-Blackwell-96GB（A6）", "G4-Blackwell-96GB", 95.59, 236, "simulation", core.UTCNowISO())

	params800k := map[string]any{
		"quantization":   "bf16",
		"kv_cache_dtype": "auto",
		"max_model_len":  819200,
		"spec_mode":      "mtp",
		"max_num_seqs":   64,
		"port":           8000,
	}
	req800k := EstimateDynamicVRAMGBForTarget(rec, params800k, 95.59)
	if !(req800k > 95.59*VLLMDefaultMemUtil && req800k <= 95.59*VRAMHardLimitRatio) {
		t.Fatalf("测试前提应落于 90%%~92%% 紧凑区，实际 req=%.2f", req800k)
	}

	// 1. 空卡无需 force_override 直接放行并自动补全 0.95 显存池
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID:      rec.ID,
		NodeID:        &g4ID,
		Params:        params800k,
		ForceOverride: false,
	}, "", "admin")
	if err != nil {
		t.Fatalf("空卡 90%%~92%% 紧凑区间不应再被 90%% 拦回逼勾强制覆盖，实际报错: %v", err)
	}
	if dep.ID == "" {
		t.Fatal("预期返回有效部署记录")
	}
	renderParams, boosted := withAutoTightVLLMMemUtil(95.59, 0, req800k, rec, params800k)
	if !boosted {
		t.Fatal("空卡 90%%~92%% 紧凑区应自动提升 gpu_memory_utilization 至 0.95")
	}
	script, err := RenderDeployScriptWithEnv(rec, renderParams, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(script, `NEXUS_VLLM_AUTO_MEM_UTIL="0.95"`) {
		t.Fatal("空卡 90%%~92%% 紧凑部署脚本应透传 NEXUS_VLLM_AUTO_MEM_UTIL=\"0.95\"")
	}
	if strings.Contains(script, `export NEXUS_VLLM_GPU_MEM_UTIL=`) {
		t.Fatal("空卡自动提池不得冒充用户显式导出 NEXUS_VLLM_GPU_MEM_UTIL")
	}

	// 2. 超过 92% 红线（1M 上下文）必须依然硬拦
	emptyG4 := candidateNode{ID: g4ID, Name: "A6", GPUType: "G4-Blackwell-96GB", SourceType: "colab", VRAMTotalGB: 95.59, DiskTotalGB: 236}
	params1M := map[string]any{"quantization": "bf16", "kv_cache_dtype": "auto", "max_model_len": 1048576}
	if err := checkNodeResourceGuard(emptyG4, rec, params1M, 0, false); err == nil {
		t.Fatal("超过 92%% 安全红线的 1M BF16 仍必须拦截")
	}

	// 3. 显式压低 gpu_memory_utilization=0.80 必须严格按 0.80 拦截
	paramsLowUtil := map[string]any{"quantization": "bf16", "kv_cache_dtype": "auto", "max_model_len": 819200, "gpu_memory_utilization": 0.80}
	if err := checkNodeResourceGuard(emptyG4, rec, paramsLowUtil, req800k, false); err == nil {
		t.Fatal("显式指定 gpu_memory_utilization=0.80 时必须严格按 0.80 拦截")
	}

	// 4. 同卡已有占用时仍严格守住混部防爆拦截
	busyG4 := emptyG4
	busyG4.OccupiedVRAMGB = 12.0
	if err := checkNodeResourceGuard(busyG4, rec, params800k, req800k, false); err == nil {
		t.Fatal("同卡已有占用时混部 vLLM 仍必须触发防爆拦截")
	}
}
