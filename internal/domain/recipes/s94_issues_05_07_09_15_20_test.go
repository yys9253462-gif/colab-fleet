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
)

// TestS94Issue05MatrixParamsAndReconfigureBaselineParity 回归 Issue #05（含全部 4 条评论的后端部分）：
// 1. Basalt 独立切换 kv_cache_type (int8->fp16)、parallel_slots (4->8)、vision_mode (off->dynamic) 与组合切换，
//    矩阵估算必须与实际部署 EstimateDynamicVRAMGB 完全一致；
// 2. Strata 切换 strata_variant (UD-Q6_K -> UD-Q8_K_XL) 与 kv_cache_type (int8 -> fp16) 必须改变磁盘/显存矩阵估算；
// 3. 当传入 reconfigure_deployment_id 时，无论 GGUF（如已有非默认 kv_cache_type=q8_0）、Strata 还是 Basalt，
//    用户仅修改上下文等单个字段时，未显式传入的既有生效参数必须从该部署 params_json 继承，与 lifecycle.go 原地重配 100% 同源，绝不回落配方默认值！
func TestS94Issue05MatrixParamsAndReconfigureBaselineParity(t *testing.T) {
	ctx := context.Background()
	svc, store, _, token, _, router := setupTestEnv(t, core.ModeSimulation)
	now := core.UTCNowISO()

	postMatrix := func(t *testing.T, body map[string]any) VRAMMatrixResponse {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/recipes/vram-matrix", strings.NewReader(string(b)))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("POST /api/recipes/vram-matrix HTTP %d: %s", w.Code, w.Body.String())
		}
		var out VRAMMatrixResponse
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	t.Run("Basalt矩阵支持kv_cache_type与parallel_slots与vision_mode_dynamic且与部署估算同源", func(t *testing.T) {
		rec, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-basalt")
		if err != nil {
			t.Fatal(err)
		}
		base := postMatrix(t, map[string]any{
			"recipe_id":      rec.ID,
			"basalt_variant": "NVFP4",
			"context_length": 131072,
			"kv_cache_type":  "int8",
			"parallel_slots": "4",
			"vision_mode":    "off",
		})
		fp16 := postMatrix(t, map[string]any{
			"recipe_id":      rec.ID,
			"basalt_variant": "NVFP4",
			"context_length": 131072,
			"kv_cache_type":  "fp16",
			"parallel_slots": "4",
			"vision_mode":    "off",
		})
		slots8 := postMatrix(t, map[string]any{
			"recipe_id":      rec.ID,
			"basalt_variant": "NVFP4",
			"context_length": 131072,
			"kv_cache_type":  "int8",
			"parallel_slots": "8",
			"vision_mode":    "off",
		})
		visDyn := postMatrix(t, map[string]any{
			"recipe_id":      rec.ID,
			"basalt_variant": "NVFP4",
			"context_length": 131072,
			"kv_cache_type":  "int8",
			"parallel_slots": "4",
			"vision_mode":    "dynamic",
		})
		combo := postMatrix(t, map[string]any{
			"recipe_id":      rec.ID,
			"basalt_variant": "MXFP8",
			"context_length": 131072,
			"kv_cache_type":  "fp16",
			"parallel_slots": "8",
			"vision_mode":    "dynamic",
		})
		if fp16.RequiredVRAMGB <= base.RequiredVRAMGB {
			t.Fatalf("Basalt kv_cache_type int8->fp16 显存应增加: base=%.2f fp16=%.2f", base.RequiredVRAMGB, fp16.RequiredVRAMGB)
		}
		if slots8.RequiredVRAMGB <= base.RequiredVRAMGB {
			t.Fatalf("Basalt parallel_slots 4->8 显存应增加: base=%.2f slots8=%.2f", base.RequiredVRAMGB, slots8.RequiredVRAMGB)
		}
		if math.Abs((visDyn.RequiredVRAMGB-base.RequiredVRAMGB)-1.1) > 0.05 {
			t.Fatalf("Basalt vision_mode off->dynamic 应精确增加 1.1 GiB 视觉占用: base=%.2f dyn=%.2f", base.RequiredVRAMGB, visDyn.RequiredVRAMGB)
		}
		deployEst := EstimateDynamicVRAMGB(rec, map[string]any{
			"basalt_variant": "MXFP8",
			"ctx_size":       131072,
			"kv_cache_type":  "fp16",
			"parallel_slots": "8",
			"vision_mode":    "dynamic",
		})
		if math.Abs(combo.RequiredVRAMGB-deployEst) > 0.01 {
			t.Fatalf("Basalt 组合切换矩阵估算 %.2f 必须与部署估算 %.2f 完全一致", combo.RequiredVRAMGB, deployEst)
		}
	})

	t.Run("Strata矩阵兼容strata_variant与kv_cache_type与low_ram_mode", func(t *testing.T) {
		q6 := postMatrix(t, map[string]any{
			"recipe_id":      "model-qwen4-35b-a3b-uncensored-strata",
			"strata_variant": "UD-Q6_K",
			"context_length": 32768,
			"kv_cache_type":  "int8",
			"low_ram_mode":   "off",
		})
		q8 := postMatrix(t, map[string]any{
			"recipe_id":      "model-qwen4-35b-a3b-uncensored-strata",
			"strata_variant": "UD-Q8_K_XL",
			"context_length": 32768,
			"kv_cache_type":  "fp16",
			"low_ram_mode":   "on",
		})
		if q8.EstimatedDiskGB <= q6.EstimatedDiskGB {
			t.Fatalf("Strata strata_variant UD-Q6_K->UD-Q8_K_XL 磁盘估算应上升: q6=%.1f q8=%.1f", q6.EstimatedDiskGB, q8.EstimatedDiskGB)
		}
		if q8.Breakdown.KVCacheGB <= q6.Breakdown.KVCacheGB {
			t.Fatalf("Strata kv_cache_type int8->fp16 的 KV 缓存应上升: q6=%.2f q8=%.2f", q6.Breakdown.KVCacheGB, q8.Breakdown.KVCacheGB)
		}
		if q8.RAMModeUsed != "low_ram" || q8.RequiredRAMGB <= q6.LowRAMMinGB {
			t.Fatalf("Strata Q8 low_ram_mode=on 应切到 Q8 低内存口径，实际 mode=%q ram=%.1f", q8.RAMModeUsed, q8.RequiredRAMGB)
		}
	})

	t.Run("重配矩阵传入reconfigure_deployment_id继承既有非默认参数不回落配方默认值", func(t *testing.T) {
		l4 := "node-s94-l4-reconf"
		g4 := "node-s94-g4-reconf"
		for _, nd := range []struct {
			id, name, gpu string
			vram, ram     float64
		}{
			{l4, "L4重配校验卡", "L4-24GB", 22.49, 50.0},
			{g4, "G4重配校验卡", "G4-Blackwell-96GB", 95.59, 170.0},
		} {
			if _, err := store.SQL.ExecContext(ctx, `
				INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, ram_total_gb, ram_avail_gb, ram_observed, disk_total_gb, disk_used_gb, status, mode, last_heartbeat_at, created_at, updated_at)
				VALUES (?, ?, 'colab', ?, ?, 0, ?, ?, 1, 195, 10, 'running', 'simulation', ?, ?, ?)`,
				nd.id, nd.name, nd.gpu, nd.vram, nd.ram+8, nd.ram, now, now, now); err != nil {
				t.Fatal(err)
			}
		}

		// 1) GGUF 既有实例显式运行非默认 kv_cache_type=q8_0（配方默认混合 q8_0_q4_0）
		ggufRec, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-uncensored-l4-ud35")
		if err != nil {
			t.Fatal(err)
		}
		ggufDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: ggufRec.ID,
			NodeID:   &l4,
			Params: map[string]any{
				"quant_tag":      "UD-Q3_K_XL",
				"ctx_size":       32768,
				"kv_cache_type":  "q8_0",
				"parallel_slots": "1",
			},
		}, "", "test")
		if err != nil {
			t.Fatalf("部署 GGUF Q3/q8_0 基线实例失败: %v", err)
		}
		// 重配矩阵仅改 context_length=131072，不传 kv_cache_type -> 必须继承部署已有 q8_0 而非回落默认 q8_0_q4_0
		reconfMat := postMatrix(t, map[string]any{
			"recipe_id":                 ggufRec.ID,
			"reconfigure_deployment_id": ggufDep.ID,
			"include_node_capacity":     true,
			"context_length":            131072,
		})
		explicitQ8Mat := postMatrix(t, map[string]any{
			"recipe_id":      ggufRec.ID,
			"quant_tag":      "UD-Q3_K_XL",
			"context_length": 131072,
			"kv_cache_type":  "q8_0",
			"parallel_slots": "1",
		})
		defaultMixMat := postMatrix(t, map[string]any{
			"recipe_id":      ggufRec.ID,
			"quant_tag":      "UD-Q3_K_XL",
			"context_length": 131072,
		})
		if reconfMat.Input.KVCacheType != "q8_0" {
			t.Fatalf("重配矩阵应继承既有部署的 kv_cache_type=q8_0，实际=%q", reconfMat.Input.KVCacheType)
		}
		if math.Abs(reconfMat.RequiredVRAMGB-explicitQ8Mat.RequiredVRAMGB) > 0.01 {
			t.Fatalf("重配矩阵显存 %.2f 必须与实际重配 q8_0 口径 %.2f 一致（默认混合为 %.2f）",
				reconfMat.RequiredVRAMGB, explicitQ8Mat.RequiredVRAMGB, defaultMixMat.RequiredVRAMGB)
		}
		if math.Abs(reconfMat.RequiredVRAMGB-defaultMixMat.RequiredVRAMGB) < 0.1 {
			t.Fatalf("验证前提失败：q8_0 (%.2f) 与默认混合 KV (%.2f) 应存在可观测差异", reconfMat.RequiredVRAMGB, defaultMixMat.RequiredVRAMGB)
		}

		// 2) Basalt 既有实例显式运行 MXFP8 / fp16 / parallel_slots=8 / vision_mode=dynamic，
		//    重配矩阵仅调整 context_length=65536 时必须完整继承上述全部非默认参数！
		basaltRec, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-basalt")
		if err != nil {
			t.Fatal(err)
		}
		basaltDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: basaltRec.ID,
			NodeID:   &g4,
			Params: map[string]any{
				"basalt_variant": "MXFP8",
				"ctx_size":       131072,
				"kv_cache_type":  "fp16",
				"parallel_slots": "8",
				"vision_mode":    "dynamic",
			},
		}, "", "test")
		if err != nil {
			t.Fatalf("部署 Basalt 非默认基线实例失败: %v", err)
		}
		bReconf := postMatrix(t, map[string]any{
			"reconfigure_deployment_id": basaltDep.ID,
			"include_node_capacity":     true,
			"context_length":            65536,
		})
		bWant := EstimateDynamicVRAMGB(basaltRec, map[string]any{
			"basalt_variant": "MXFP8",
			"ctx_size":       65536,
			"kv_cache_type":  "fp16",
			"parallel_slots": "8",
			"vision_mode":    "dynamic",
		})
		if bReconf.Input.BasaltVariant != "MXFP8" || bReconf.Input.KVCacheType != "fp16" || bReconf.Input.ParallelSlots != "8" || bReconf.Input.VisionMode != "dynamic" {
			t.Fatalf("Basalt 重配矩阵漏继承既有部署参数: %+v", bReconf.Input)
		}
		if math.Abs(bReconf.RequiredVRAMGB-bWant) > 0.01 {
			t.Fatalf("Basalt 重配矩阵显存 %.2f 与预期重配口径 %.2f 不一致", bReconf.RequiredVRAMGB, bWant)
		}
	})
}

// TestS94Issue07BasaltSM120OnlyArchitectureGate 回归 Issue #07 后端全链路：
// 数据中心 SM100/103（B100/B200/B300/GB200/GB300/B40）、空串、泛词 "Blackwell"、L4 均硬拒绝且不可强覆；
// 真实 SM120/SM121（G4-Blackwell-96GB / RTX PRO 6000 / RTX 5090 / 5080 / 5070 / SM120）全部放行；
// 通用 vLLM Blackwell NVFP4 仍兼容 B200/GB200（仅 Basalt 专属 SM120 门禁收紧）。
func TestS94Issue07BasaltSM120OnlyArchitectureGate(t *testing.T) {
	ctx := context.Background()
	svc, store, _, token, _, router := setupTestEnv(t, core.ModeSimulation)
	now := core.UTCNowISO()

	basaltRec, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-basalt")
	if err != nil {
		t.Fatal(err)
	}

	// 1. 直接函数断言：四个 SM100/103 反例 + B100 + B40 + 泛词 Blackwell + 空串 + L4 均硬拒
	for _, gpu := range []string{
		"B100", "NVIDIA B200", "B200-180GB", "GB200", "NVIDIA GB200 NVL72",
		"B300", "GB300", "B40", "Blackwell", "NVIDIA Blackwell", "", "L4-24GB",
	} {
		reason := checkGPUArchitectureBlock(gpu, &basaltRec, nil, basaltRec.ModelRepo, false, "NVFP4")
		if reason == "" || !strings.Contains(reason, "SM120") || !strings.Contains(reason, "不可强制覆盖") {
			t.Errorf("Basalt 必须硬拒绝非 SM120 显卡 %q，实际 reason=%q", gpu, reason)
		}
	}

	// 2. SM120/SM121 正例全部放行
	for _, gpu := range []string{
		"G4-Blackwell-96GB", "G4", "NVIDIA RTX PRO 6000 Blackwell",
		"NVIDIA GeForce RTX 5090", "RTX 5080", "RTX 5070 Ti", "SM120", "DGX Spark GB10",
	} {
		if reason := checkGPUArchitectureBlock(gpu, &basaltRec, nil, basaltRec.ModelRepo, false, "NVFP4"); reason != "" {
			t.Errorf("SM120/SM121 显卡 %q 应放行 Basalt，实际被拦截: %q", gpu, reason)
		}
	}

	// 3. 在线池含 B200/GB200/B300/GB300 与 G4 节点：矩阵节点容量与强制覆盖部署全部硬拦截 SM100/103
	for _, n := range []struct {
		id, gpu string
		vram    float64
	}{
		{"node-b200", "NVIDIA B200", 180},
		{"node-gb200", "NVIDIA GB200", 192},
		{"node-b300", "NVIDIA B300", 288},
		{"node-gb300", "NVIDIA GB300", 288},
		{"node-g4-ok", "G4-Blackwell-96GB", 95.59},
	} {
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, ram_total_gb, ram_avail_gb, ram_observed, disk_total_gb, disk_used_gb, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES (?, ?, 'ssh', ?, ?, 0, 256, 200, 1, 500, 10, 'running', 'simulation', ?, ?, ?)`,
			n.id, n.id, n.gpu, n.vram, now, now, now); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/api/recipes/vram-matrix",
		strings.NewReader(`{"recipe_id":"model-qwen4-35b-a3b-basalt","include_node_capacity":true}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("矩阵接口返回 %d: %s", w.Code, w.Body.String())
	}
	var mat VRAMMatrixResponse
	if err := json.Unmarshal(w.Body.Bytes(), &mat); err != nil {
		t.Fatal(err)
	}
	for _, nc := range mat.NodeCapacities {
		if nc.NodeID == "node-g4-ok" {
			if nc.HardwareBlockReason != "" || !nc.AllowForceOverride {
				t.Errorf("G4 节点应放行 Basalt: %+v", nc)
			}
		} else {
			if nc.HardwareBlockReason == "" || nc.AllowForceOverride {
				t.Errorf("SM100/103 节点 %s 必须返回 HardwareBlockReason 且禁止强制覆盖: %+v", nc.NodeID, nc)
			}
			nid := nc.NodeID
			if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
				RecipeID: basaltRec.ID, NodeID: &nid, ForceOverride: true,
			}, "", "test"); !errors.Is(err, ErrBadRequest) {
				t.Errorf("SM100/103 节点 %s 即使 ForceOverride=true 也必须被 DeployRecipe 拒绝，实际 err=%v", nc.NodeID, err)
			}
		}
	}
}

// TestS94Issue09StrataSemanticProbeAndReloadIsolation 回归 Issue #09 后端遥测与状态机：
// 1. Strata / strata-q4-lite 启用语义探活且遵守 120 秒在线低频节流；
// 2. /health 200 但首条短推理报 resident_bf16_error（hc_attn_up.weight）-> 立即拦截标 failed 且绝不判 ready，诊断明确指向 STRATA_HC_Q8=0；
// 3. 在线 Strata 引擎崩溃自动 reload（HTTP 503 或 __NEXUS_SEMANTIC__:skip,reloading）-> 立即隔离旧就绪态降级为 starting/loading 且 Ready=false；
// 4. 恢复后正常语义探活通过 __NEXUS_SEMANTIC__:ok,200 -> 正常恢复 ready/running。
func TestS94Issue09StrataSemanticProbeAndReloadIsolation(t *testing.T) {
	t.Setenv("HF_TOKEN", "")
	t.Setenv("HUGGING_FACE_HUB_TOKEN", "")
	ctx := context.Background()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
	now := core.UTCNowISO()

	node1 := "node-s94-strata-sem"
	node2 := "node-s94-strata-reload"
	for _, nid := range []string{node1, node2} {
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, ram_total_gb, ram_avail_gb, ram_observed, disk_total_gb, disk_used_gb, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES (?, ?, 'colab', 'L4-24GB', 22.49, 0, 56, 50, 1, 195, 10, 'running', 'live', ?, ?, ?)`,
			nid, nid, now, now, now); err != nil {
			t.Fatal(err)
		}
	}

	dep1, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-qwen4-35b-a3b-uncensored-strata",
		NodeID:   &node1,
	}, "", "test")
	if err != nil {
		t.Fatalf("部署 SC117 Qwen4 Strata 失败: %v", err)
	}

	// 场景 1：启动门禁期 HTTP 200 + 正确模型名，但语义探活报告 hc_attn_up 非驻留 BF16 -> 必判 failed 且 Ready=false
	var gotCmd string
	svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
		gotCmd = cmd
		return "__NEXUS_HTTP__:200\n__NEXUS_SERVED_MODELS__:" + dep1.ModelName +
			"\n__NEXUS_SEMANTIC__:fail,resident_bf16_error,prefill: hc_attn_up.weight is not a resident BF16 tensor\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\n__NEXUS_LOG_END__\n", "", 0, nil
	})
	liveFail, err := svc.GetDeploymentLiveStatus(ctx, dep1.ID)
	if err != nil {
		t.Fatalf("GetDeploymentLiveStatus 异常: %v", err)
	}
	if !strings.Contains(gotCmd, "NEXUS_SEMANTIC_PROBE='1'") || !strings.Contains(gotCmd, "NEXUS_SPEED_ENGINE='strata-q4-lite'") {
		t.Fatalf("Strata q4_lite 启动探活必须下发 NEXUS_SEMANTIC_PROBE='1' 与 strata-q4-lite")
	}
	if liveFail.Ready || liveFail.Stage != "failed" || !strings.Contains(liveFail.Hint, "STRATA_HC_Q8=0") {
		t.Fatalf("首推理报 resident_bf16_error 必须阻断就绪并提示 STRATA_HC_Q8=0，实际 stage=%q ready=%v hint=%q", liveFail.Stage, liveFail.Ready, liveFail.Hint)
	}

	// 场景 2：正常部署通过语义探活进入 running -> 冷却期内第二次探活节流不重复发短推理 -> 遇 engine-death 自动 reload（reloading/503）立即降级隔离 -> 恢复后重回 ready
	dep2, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-qwen4-35b-a3b-strata",
		NodeID:   &node2,
	}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	var cmds []string
	probeMode := "ok"
	svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
		cmds = append(cmds, cmd)
		switch probeMode {
		case "ok":
			return "__NEXUS_HTTP__:200\n__NEXUS_SERVED_MODELS__:" + dep2.ModelName + "\n__NEXUS_SEMANTIC__:ok,200\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\n__NEXUS_LOG_END__\n", "", 0, nil
		case "reloading":
			return "__NEXUS_HTTP__:200\n__NEXUS_SERVED_MODELS__:" + dep2.ModelName + "\n__NEXUS_SEMANTIC__:skip,reloading,engine stopped unexpectedly\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\n__NEXUS_LOG_END__\n", "", 0, nil
		case "http503":
			return "__NEXUS_HTTP__:503\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\nreloading model\n__NEXUS_LOG_END__\n", "", 0, nil
		default:
			return "", "", 1, nil
		}
	})
	stReady, err := svc.GetDeploymentLiveStatus(ctx, dep2.ID)
	if err != nil || !stReady.Ready || stReady.Stage != "ready" {
		t.Fatalf("正常首推理通过应进入 ready，实际=%+v err=%v", stReady, err)
	}
	// 冷却期内二次探活应置 NEXUS_SEMANTIC_PROBE='0'
	stCool, err := svc.GetDeploymentLiveStatus(ctx, dep2.ID)
	if err != nil || !stCool.Ready {
		t.Fatalf("冷却期内二次探活应保持 ready，实际=%+v err=%v", stCool, err)
	}
	if len(cmds) != 2 || !strings.Contains(cmds[0], "NEXUS_SEMANTIC_PROBE='1'") || !strings.Contains(cmds[1], "NEXUS_SEMANTIC_PROBE='0'") {
		t.Fatalf("Strata 在线语义探活未遵守低频冷却，cmds=%d", len(cmds))
	}

	// 触发自动 reload（/health loaded:false 转 HTTP 503）-> 绝不能继续按旧 ready 当作可用，须立刻退回 starting/loading
	probeMode = "http503"
	stReload, err := svc.GetDeploymentLiveStatus(ctx, dep2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stReload.Ready || stReload.Stage != "loading" {
		t.Fatalf("引擎重载期间（HTTP 503）必须立即降级为 loading 且 Ready=false，实际 stage=%q ready=%v", stReload.Stage, stReload.Ready)
	}
	var dbStatus string
	if err := store.Reader().QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id = ?`, dep2.ID).Scan(&dbStatus); err != nil {
		t.Fatal(err)
	}
	if dbStatus != "starting" {
		t.Fatalf("引擎重载期间数据库状态必须从 running 降级为 starting 隔离路由，实际=%q", dbStatus)
	}

	// 恢复后再次触发语义探活（starting 态必实时发语义探活）并重新就绪
	probeMode = "ok"
	stRecovered, err := svc.GetDeploymentLiveStatus(ctx, dep2.ID)
	if err != nil || !stRecovered.Ready || stRecovered.Stage != "ready" {
		t.Fatalf("重载恢复后应重新通过语义探活回到 ready，实际=%+v err=%v", stRecovered, err)
	}
	if !strings.Contains(cmds[len(cmds)-1], "NEXUS_SEMANTIC_PROBE='1'") {
		t.Fatal("重载恢复回 starting 后必须实时重新执行语义探活验收")
	}

	// 语义重载标记（HTTP 200 但 chat 返回 503 restarting -> skip,reloading）同样立即降级隔离
	svc.clearSemanticProbeCooldown(dep2.ID)
	probeMode = "reloading"
	stSemReload, err := svc.GetDeploymentLiveStatus(ctx, dep2.ID)
	if err != nil || stSemReload.Ready || stSemReload.Stage != "loading" {
		t.Fatalf("语义探活报 reloading 时必须立即取消就绪态，实际 stage=%q ready=%v err=%v", stSemReload.Stage, stSemReload.Ready, err)
	}
}

// TestS94Issue15CoexistBlockedReasonNoRawNodeName 回归 Issue #15 后端部分：
// coexist_blocked_reason 绝不嵌入原始节点名（含账号别名），同时完整保留整卡独占/混部禁止语义。
func TestS94Issue15CoexistBlockedReasonNoRawNodeName(t *testing.T) {
	ctx := context.Background()
	svc, store, _, token, _, router := setupTestEnv(t, core.ModeSimulation)
	now := core.UTCNowISO()

	secretAlias := "SYNTHETIC-PRIVATE-ACCOUNT-ALIAS-9981"
	nodeID := "node-s94-privacy-l4"
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, ram_total_gb, ram_avail_gb, ram_observed, disk_total_gb, disk_used_gb, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES (?, ?, 'colab', 'L4-24GB', 22.49, 0, 56, 50, 1, 195, 10, 'running', 'simulation', ?, ?, ?)`,
		nodeID, secretAlias, now, now, now); err != nil {
		t.Fatal(err)
	}

	// 1. 部署独占 Strata 模型，再对普通 GGUF 与 Basalt 查节点容量 -> coexist_blocked_reason 不含原始节点名
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-qwen4-35b-a3b-strata",
		NodeID:   &nodeID,
	}, "", "test"); err != nil {
		t.Fatalf("部署独占 Strata 失败: %v", err)
	}
	for _, rid := range []string{"model-qwen4-35b-a3b-uncensored-l4-ud35", "model-qwen4-35b-a3b-basalt", "model-qwen4-35b-a3b-strata"} {
		body, _ := json.Marshal(map[string]any{"recipe_id": rid, "include_node_capacity": true})
		req := httptest.NewRequest(http.MethodPost, "/api/recipes/vram-matrix", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("矩阵接口 %s HTTP %d: %s", rid, w.Code, w.Body.String())
		}
		var mat VRAMMatrixResponse
		if err := json.Unmarshal(w.Body.Bytes(), &mat); err != nil {
			t.Fatal(err)
		}
		if len(mat.NodeCapacities) != 1 {
			t.Fatalf("预期 1 条节点容量，实际 %d", len(mat.NodeCapacities))
		}
		nc := mat.NodeCapacities[0]
		if nc.CoexistBlockedReason == "" || !strings.Contains(nc.CoexistBlockedReason, "禁止") {
			t.Fatalf("配方 %s 必须保留混部拦截语义，实际=%q", rid, nc.CoexistBlockedReason)
		}
		if strings.Contains(nc.CoexistBlockedReason, secretAlias) {
			t.Fatalf("配方 %s 的 coexist_blocked_reason 泄露了原始未掩码节点名 %q: %q", rid, secretAlias, nc.CoexistBlockedReason)
		}
	}
}

// TestS94Issue20EffectiveVRAMParityAcrossNominalAndMeasured 回归 Issue #20 后端 recipes 侧：
// 同一合成 L4 节点在名义 24.00 GB（未实测）-> 实测 22.49 GB -> 被常规同步回写 24.00 GB 往返期间，
// node_capacities 返回的 total_vram_gb / effective_vram_gb 与提交门禁 checkNodeResourceGuard 始终同源锁定在 22.49 GiB
// （安全线 20.69 GiB），20.78 GiB 需求始终超限，绝不发生绿灯翻红灯！同时保留 nominal_vram_gb 与 vram_measured 只读字段。
func TestS94Issue20EffectiveVRAMParityAcrossNominalAndMeasured(t *testing.T) {
	ctx := context.Background()
	svc, store, _, token, _, router := setupTestEnv(t, core.ModeSimulation)
	now := core.UTCNowISO()

	nodeID := "node-s94-l4-vram-parity"
	insertTestNode(t, store, nodeID, "L4口径对齐卡", "L4-24GB", 24.0, 195, "simulation", now)

	queryL4 := func(t *testing.T) VRAMNodeCapacity {
		t.Helper()
		body := `{"recipe_id":"model-qwen4-35b-a3b-uncensored-l4-ud35","quant_tag":"UD-Q3_K_XL","context_length":204800,"include_node_capacity":true}`
		req := httptest.NewRequest(http.MethodPost, "/api/recipes/vram-matrix", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("矩阵接口 HTTP %d: %s", w.Code, w.Body.String())
		}
		var mat VRAMMatrixResponse
		if err := json.Unmarshal(w.Body.Bytes(), &mat); err != nil {
			t.Fatal(err)
		}
		for _, nc := range mat.NodeCapacities {
			if nc.NodeID == nodeID {
				return nc
			}
		}
		t.Fatalf("未找到测试 L4 节点 %s", nodeID)
		return VRAMNodeCapacity{}
	}

	// 1. 阶段 A：刚开卡未实测，库内 vram_total_gb=24.0, vram_used_observed=0
	capA := queryL4(t)
	if capA.TotalVRAMGB != 22.49 || capA.EffectiveVRAMGB != 22.49 || capA.NominalVRAMGB != 24.0 || capA.VRAMMeasured {
		t.Fatalf("阶段A(名义24未实测)应以有效容量22.49为权威口径，实际=%+v", capA)
	}
	if capA.RequiredVRAMGB <= capA.EffectiveVRAMGB*VRAMHardLimitRatio {
		t.Fatalf("验证前提：200K Q3 需求 %.2f 应高于 L4 有效安全线 %.2f", capA.RequiredVRAMGB, capA.EffectiveVRAMGB*VRAMHardLimitRatio)
	}
	// 提交门禁在名义 24 下也必须同步按 22.49*0.92=20.69 拦截
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-qwen4-35b-a3b-uncensored-l4-ud35",
		NodeID:   &nodeID,
		Params:   map[string]any{"quant_tag": "UD-Q3_K_XL", "ctx_size": 204800},
	}, "", "test"); !errors.Is(err, ErrVRAMBlocked) {
		t.Fatalf("阶段A提交门禁必须按 22.49*92%% 拦截 200K Q3，实际 err=%v", err)
	}

	// 2. 阶段 B：遥测探针写回实测 22.49 & vram_used_observed=1
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_total_gb = 22.49, vram_used_observed = 1 WHERE id = ?`, nodeID); err != nil {
		t.Fatal(err)
	}
	capB := queryL4(t)
	if capB.TotalVRAMGB != 22.49 || capB.EffectiveVRAMGB != 22.49 || !capB.VRAMMeasured {
		t.Fatalf("阶段B(实测22.49)应保持有效容量22.49且 vram_measured=true，实际=%+v", capB)
	}

	// 3. 阶段 C：模拟常规同步把 vram_total_gb 覆写回 24.0 -> 有效口径依然严格锁定 22.49，绝不跳绿！
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_total_gb = 24.0 WHERE id = ?`, nodeID); err != nil {
		t.Fatal(err)
	}
	capC := queryL4(t)
	if capC.TotalVRAMGB != 22.49 || capC.EffectiveVRAMGB != 22.49 || capC.RequiredVRAMGB != capA.RequiredVRAMGB {
		t.Fatalf("阶段C(同步回写24)口径不得漂移，期望 total=22.49 req=%.2f，实际=%+v", capA.RequiredVRAMGB, capC)
	}

	// 4. 阶段 D：若实测卡容量低于规格（例如 21.50 < 22.49），按更保守实测值 21.50 收敛
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_total_gb = 21.50 WHERE id = ?`, nodeID); err != nil {
		t.Fatal(err)
	}
	capD := queryL4(t)
	if capD.TotalVRAMGB != 21.50 || capD.EffectiveVRAMGB != 21.50 {
		t.Fatalf("实测容量低于标准规格时应取更保守值 21.50，实际=%+v", capD)
	}
}
