package recipes

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// TestS62HubImportAndCloneQwen3ASR 验证社区一键导入与配方克隆对 Qwen3-ASR、门禁标记、404 拦截与音频资源估算的修复。
func TestS62HubImportAndCloneQwen3ASR(t *testing.T) {
	ctx := t.Context()

	t.Run("社区导入Qwen3_ASR无论有无元数据均生成qwen3_asr托管转写工作流", func(t *testing.T) {
		svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/Qwen/Qwen3-ASR-1.7B-hf"):
				_, _ = w.Write([]byte(`{"id":"Qwen/Qwen3-ASR-1.7B-hf","pipeline_tag":"automatic-speech-recognition","tags":["automatic-speech-recognition","license:apache-2.0"]}`))
			case strings.HasSuffix(r.URL.Path, "/org/Qwen3-ASR-0.6B-custom"):
				// 模拟上游超时/500 兜底场景
				w.WriteHeader(http.StatusInternalServerError)
			case strings.HasSuffix(r.URL.Path, "/org/NotExist-404"):
				w.WriteHeader(http.StatusNotFound)
			case strings.HasSuffix(r.URL.Path, "/org/Gated-Model-8B"):
				_, _ = w.Write([]byte(`{"id":"org/Gated-Model-8B","pipeline_tag":"text-generation","gated":"manual","tags":["license:other"]}`))
			case strings.HasSuffix(r.URL.Path, "/fishaudio/drama-3-int4"):
				_, _ = w.Write([]byte(`{"id":"fishaudio/drama-3-int4","pipeline_tag":"text-to-speech","tags":["text-to-speech"]}`))
			default:
				_, _ = w.Write([]byte(`{"id":"org/demo","pipeline_tag":"text-generation"}`))
			}
		}))
		defer srv.Close()
		svc.SetHubEndpointsForTest(srv.URL, srv.URL, srv.Client())

		// 1. 带 pipeline_tag 导入 Qwen3-ASR 必须命中 qwen3_asr 与 transformers>=5.13.0
		rec1, err := svc.ImportHubModel(ctx, HubImportRequest{RepoID: "Qwen/Qwen3-ASR-1.7B-hf"}, "admin")
		if err != nil {
			t.Fatalf("导入 Qwen3-ASR 失败: %v", err)
		}
		if rec1.Category != "audio" || toString(rec1.WorkflowJSON["pipeline_kind"]) != "qwen3_asr" {
			t.Errorf("Qwen3-ASR 期望 category=audio, pipeline_kind=qwen3_asr，实际 category=%q pk=%q", rec1.Category, toString(rec1.WorkflowJSON["pipeline_kind"]))
		}
		script1, err := RenderDeployScript(rec1, mergeRecipeParams(rec1, nil), "https://huggingface.co")
		if err != nil || !strings.Contains(script1, "NEXUS_ASR=qwen3_asr") {
			t.Errorf("Qwen3-ASR 启动脚本应走 NEXUS_ASR=qwen3_asr，err=%v", err)
		}

		// 2. 元数据接口 500 兜底导入 Qwen3-ASR 仍需识别为 audio + qwen3_asr，绝不误归 llm/vllm
		rec2, err := svc.ImportHubModel(ctx, HubImportRequest{RepoID: "org/Qwen3-ASR-0.6B-custom"}, "admin")
		if err != nil {
			t.Fatalf("兜底导入 Qwen3-ASR 失败: %v", err)
		}
		if rec2.Category != "audio" || toString(rec2.WorkflowJSON["pipeline_kind"]) != "qwen3_asr" {
			t.Errorf("无元数据兜底导入 Qwen3-ASR 期望 audio/qwen3_asr，实际 %q/%q", rec2.Category, toString(rec2.WorkflowJSON["pipeline_kind"]))
		}

		// 3. 上游明确返回 404 时禁止盲目按默认引擎落库
		if _, err := svc.ImportHubModel(ctx, HubImportRequest{RepoID: "org/NotExist-404"}, "admin"); !errors.Is(err, ErrHubUpstream) {
			t.Errorf("上游 404 仓库应返回 ErrHubUpstream 拦截落库，实际 err=%v", err)
		}

		// 4. 上游 gated="manual" 应透传为 gated_access=true（RequiresHFToken=true）
		gatedRec, err := svc.ImportHubModel(ctx, HubImportRequest{RepoID: "org/Gated-Model-8B"}, "admin")
		if err != nil {
			t.Fatalf("导入门禁模型失败: %v", err)
		}
		if !gatedRec.RequiresHFToken {
			t.Error("上游标记 gated=manual 的仓库导入后应设置 RequiresHFToken=true")
		}

		// 5. 大型音频旗舰不再硬编码 8GB/14GB/T4
		dramaRec, err := svc.ImportHubModel(ctx, HubImportRequest{RepoID: "fishaudio/drama-3-int4"}, "admin")
		if err != nil {
			t.Fatalf("导入 Drama-3 失败: %v", err)
		}
		if dramaRec.EstimatedVRAMGB < 40 || dramaRec.DefaultGPU == "T4" {
			t.Errorf("大型音频旗舰 Drama-3 不应硬编码为 8GB/T4，实际 vram=%.1f gpu=%q", dramaRec.EstimatedVRAMGB, dramaRec.DefaultGPU)
		}
	})

	t.Run("克隆缺pipeline_kind的Qwen3_ASR自定义配方正确补写qwen3_asr", func(t *testing.T) {
		svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		src, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:      "自导入千问转写",
			Category:  "audio",
			ModelRepo: "Qwen/Qwen3-ASR-1.7B-hf",
			WorkflowJSON: map[string]any{
				"engine":           "transformers-audio",
				"gateway_protocol": "audio-transcriptions",
				"model_id":         "Qwen/Qwen3-ASR-1.7B-hf",
				"port":             8090,
			},
		}, "admin")
		if err != nil {
			t.Fatalf("导入源配方失败: %v", err)
		}
		cloned, err := svc.CloneRecipeWithName(ctx, src.ID, "千问转写副本", "admin")
		if err != nil {
			t.Fatalf("克隆失败: %v", err)
		}
		if pk := toString(cloned.Recipe.WorkflowJSON["pipeline_kind"]); pk != "qwen3_asr" {
			t.Errorf("克隆 Qwen3-ASR 配方应补写 pipeline_kind=qwen3_asr，实际 %q", pk)
		}
	})

	t.Run("信封拆包保留release_label且导入与更新校验分类白名单与NaN", func(t *testing.T) {
		svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		imported, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Recipe: map[string]any{
				"name":          "信封导入模型",
				"category":      "llm",
				"release_label": "2026-12 精选导出",
				"model_repo":    "org/envelope-model",
				"workflow_json": map[string]any{"engine": "vllm", "model_id": "org/envelope-model", "port": 8000},
			},
		}, "admin")
		if err != nil {
			t.Fatalf("信封导入失败: %v", err)
		}
		if imported.ReleaseLabel != "2026-12 精选导出" {
			t.Errorf("信封拆包漏转或未落盘 release_label，实际 %q", imported.ReleaseLabel)
		}
		if _, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:         "非法分类模型",
			Category:     "invalid-cat",
			WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "org/a", "port": 8000},
		}, "admin"); !errors.Is(err, ErrBadRequest) {
			t.Errorf("非法 category 应返回 ErrBadRequest，实际 %v", err)
		}
		if _, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "NaN显存模型",
			Category:        "llm",
			EstimatedVRAMGB: math.NaN(),
			WorkflowJSON:    map[string]any{"engine": "vllm", "model_id": "org/a", "port": 8000},
		}, "admin"); !errors.Is(err, ErrBadRequest) {
			t.Errorf("NaN 显存应返回 ErrBadRequest，实际 %v", err)
		}
		badCat := "bogus"
		if _, err := svc.UpdateCustomRecipe(ctx, imported.ID, RecipePatchRequest{Category: &badCat}, "admin"); !errors.Is(err, ErrBadRequest) {
			t.Errorf("UpdateCustomRecipe 非法 category 应返回 ErrBadRequest，实际 %v", err)
		}
	})
}

// TestS62UpdateCustomRecipeLockAndRowsAffected 验证自定义配方更新加锁、RowsAffected 校验、空工作流防崩溃与导出脱敏。
func TestS62UpdateCustomRecipeLockAndRowsAffected(t *testing.T) {
	ctx := t.Context()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	rec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name:         "待编辑配方",
		Category:     "llm",
		LicenseName:  "MIT token=hf_FAKE1234567890SECRET",
		ReleaseLabel: "内部版 bearer sk-FAKE-SECRET-9999",
		DefaultGPU:   "L4",
		WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "org/edit", "port": 8000},
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}

	// 1. 导出脱敏应覆盖 LicenseName 与 ReleaseLabel
	exp, err := svc.ExportRecipeTemplate(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(exp.LicenseName, "hf_FAKE") || strings.Contains(exp.ReleaseLabel, "sk-FAKE") {
		t.Errorf("ExportRecipeTemplate 漏脱敏元信息: license=%q label=%q", exp.LicenseName, exp.ReleaseLabel)
	}

	// 2. 持配方锁期间并发 UpdateCustomRecipe 应返回 ErrConflict（证明已接入 lockCustomRecipe）
	release, err := svc.lockCustomRecipe(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	newName := "并发改名"
	_, lockErr := svc.UpdateCustomRecipe(ctx, rec.ID, RecipePatchRequest{Name: &newName}, "admin")
	release()
	if !errors.Is(lockErr, ErrConflict) {
		t.Errorf("持有配方锁时 UpdateCustomRecipe 必须冲突返回 ErrConflict，实际 err=%v", lockErr)
	}

	// 3. 库内损坏 workflow_json="null" 时局部更新端口不得 panic
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipes SET workflow_json='null' WHERE id=?`, rec.ID); err != nil {
		t.Fatal(err)
	}
	port := 8009
	updated, err := svc.UpdateCustomRecipe(ctx, rec.ID, RecipePatchRequest{ServicePort: &port}, "admin")
	if err != nil {
		t.Fatalf("workflow_json=null 更新端口失败: %v", err)
	}
	if toInt(updated.WorkflowJSON["port"]) != 8009 {
		t.Errorf("更新后端口期望 8009，实际 %v", updated.WorkflowJSON["port"])
	}
}

// TestS62VRAMQuantGGUFDiskAndDrama3CapacityReset 验证量化标签、GGUF 动态磁盘门禁、Drama-3 容量与架构拦截、节点重置显存清理。
func TestS62VRAMQuantGGUFDiskAndDrama3CapacityReset(t *testing.T) {
	ctx := t.Context()

	t.Run("isRecognizedQuantValue识别bf16_nvfp4_kv与5个内置GGUF档位", func(t *testing.T) {
		for _, q := range []string{"bf16_nvfp4_kv", "iq3_s", "iq3_xxs", "q2_k_xl", "q5_k", "ud-q4_k_xl"} {
			if !isRecognizedQuantValue(q) {
				t.Errorf("isRecognizedQuantValue(%q) 期望 true，实际 false", q)
			}
		}
		mat := EvaluateVRAMMatrix(VRAMMatrixRequest{
			ModelParamsB:  35,
			Quantization:  runtimes.Qwen4NativeKVProfile,
			ContextLength: 16384,
		})
		if mat.Input.Quantization != runtimes.Qwen4NativeKVProfile {
			t.Errorf("非基线矩阵不应把 bf16_nvfp4_kv 改写为 %q", mat.Input.Quantization)
		}
	})

	t.Run("GGUF高档位Q8_0动态磁盘门禁同步重算并拦截小盘主机", func(t *testing.T) {
		svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		rec, err := svc.GetRecipe(ctx, "model-qwen3-coder-next-gguf")
		if err != nil {
			t.Fatal(err)
		}
		// 静态磁盘为 52 GB，Q8_0 实测权重 78.99 GiB，乘 1.05 约 82.9 GiB
		mat, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
			RecipeID:     rec.ID,
			Quantization: "Q8_0",
		})
		if err != nil {
			t.Fatal(err)
		}
		if mat.EstimatedDiskGB < 80.0 {
			t.Errorf("Qwen3-Coder-Next Q8_0 动态磁盘预估应 >= 80 GB，实际 %.1f GB", mat.EstimatedDiskGB)
		}
		smallDiskNode := candidateNode{
			ID: "ssh-60g", Name: "小盘主机", GPUType: "G4-Blackwell-96GB",
			VRAMTotalGB: 96, DiskTotalGB: 60,
		}
		params := map[string]any{"quant_tag": "Q8_0", "ctx_size": 16384}
		if err := checkNodeResourceGuard(smallDiskNode, rec, params, 80, false); !errors.Is(err, ErrVRAMBlocked) {
			t.Errorf("60 GB 磁盘节点部署 Q8_0（需 ~83 GB）必须触发 ErrVRAMBlocked，实际 %v", err)
		}
	})

	t.Run("Drama3识别为整卡预留池消除SSH假外部占用且T4硬拦截", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		dramaRec, err := svc.GetRecipe(ctx, "model-drama-3-int4")
		if err != nil {
			t.Fatal(err)
		}
		// 1. T4 架构硬拦截（即使 forceOverride=true 也不放行 GPTQ-Marlin）
		t4Node := candidateNode{ID: "n-t4", Name: "T4卡", GPUType: "T4", VRAMTotalGB: 16, DiskTotalGB: 195}
		if err := checkNodeResourceGuard(t4Node, dramaRec, nil, 60, true); !errors.Is(err, ErrBadRequest) {
			t.Errorf("Drama-3 INT4 在 T4 上即便 force_override=true 也必须硬件架构拦截，实际 err=%v", err)
		}
		mat, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: dramaRec.ID})
		if err != nil {
			t.Fatal(err)
		}
		for _, tier := range mat.Tiers {
			if tier.GPUType == "T4" && (!strings.Contains(tier.Reason, "架构") && !strings.Contains(tier.Reason, "GPTQ-Marlin")) {
				t.Errorf("Drama-3 显存矩阵 T4 拦截原因应明确指出算力架构限制，实际: %s", tier.Reason)
			}
		}

		// 2. 自有 SSH G4-96GB 上跑 Drama-3（空卡上线后运行期实测预留 82% = 78.72 GB），替换部署时外部占用应为 0 而非 18.72 GB
		nodeID := "ssh-g4-drama3"
		now := core.UTCNowISO()
		if _, err := store.SQL.ExecContext(ctx, `
INSERT INTO pool_nodes (id, name, gpu_type, source_type, vram_total_gb, vram_used_gb, disk_total_gb, status, mode, last_heartbeat_at, created_at, updated_at)
VALUES (?, '自有G4', 'G4-Blackwell-96GB', 'ssh', 96, 0, 236, 'running', 'simulation', ?, ?, ?)`,
			nodeID, now, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: dramaRec.ID, NodeID: &nodeID}, "", "admin"); err != nil {
			t.Fatalf("部署 Drama-3 失败: %v", err)
		}
		// 模拟运行期 Drama-3 启动完成后显存占满 78.72 GB
		if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_used_gb = 78.72, vram_used_observed = 1 WHERE id = ?`, nodeID); err != nil {
			t.Fatal(err)
		}
		nodes, err := svc.capacityNodes(ctx, "simulation", nodeID, "")
		if err != nil || len(nodes) != 1 {
			t.Fatalf("查询容量失败: len=%d err=%v", len(nodes), err)
		}
		if nodes[0].ReplaceOccupiedVRAMGB != 0 {
			t.Errorf("Drama-3 属整卡预留池引擎，SSH 替换保留外部占用应为 0 GB，实际 %.2f GB", nodes[0].ReplaceOccupiedVRAMGB)
		}
		// 替换部署 74 GB 的 MiniMax-H3 应放行而非被 18.72 GB 假外部占用拦死
		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: "model-minimax-h3", NodeID: &nodeID, ReplaceExisting: true,
		}, "", "admin"); err != nil {
			t.Errorf("SSH 主机替换 Drama-3 上线 MiniMax-H3 不应被假外部占用拦截: %v", err)
		}
	})

	t.Run("node_reset中途失败清旧显存遥测防空卡锁死", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
		nodeID := "node-reset-vram-clear"
		now := core.UTCNowISO()
		insertTestNode(t, store, nodeID, "重置卡", "G4-Blackwell-96GB", 96, 236, "live", now)
		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &nodeID}, "", "admin"); err != nil {
			t.Fatal(err)
		}
		// 模拟运行期显存占满 74 GB
		if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_used_gb=74, vram_used_observed=1, gpu_util_percent=95, gpu_util_observed=1, gpu_temperature_c=72 WHERE id=?`, nodeID); err != nil {
			t.Fatal(err)
		}
		// 重置杀完进程后于删缓存阶段超时
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			return "__NEXUS_RESET_KILLED__:2\n正在清理缓存...\n", "timeout", -1, context.DeadlineExceeded
		})
		if _, err := svc.ResetNode(ctx, nodeID, NodeResetRequest{ClearCache: true}, "admin"); err == nil {
			t.Fatal("超时时应返回错误")
		}
		var vramUsed float64
		var vramObserved bool
		if err := store.Reader().QueryRowContext(ctx, `SELECT vram_used_gb, vram_used_observed FROM pool_nodes WHERE id=?`, nodeID).Scan(&vramUsed, &vramObserved); err != nil {
			t.Fatal(err)
		}
		if vramUsed != 0 || vramObserved {
			t.Errorf("重置杀进程后超时应清除陈旧显存占用，实际 vram_used_gb=%.2f observed=%v", vramUsed, vramObserved)
		}
		// 恢复执行器，验证空卡可立即重新部署 74 GB 旗舰而不被 ErrVRAMBlocked 锁死
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) { return "ok", "", 0, nil })
		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &nodeID}, "", "admin"); err != nil {
			t.Errorf("重置中途超时清显存后空卡应可立即重新部署，实际失败: %v", err)
		}
		// 顺带验证 parseNodeResetOutput 使用 2 位小数与 killing 标记解析
		parsed := parseNodeResetOutput("__NEXUS_RESET_KILLING__\n__NEXUS_RESET_KILLED__:1\n__NEXUS_RESET_GPU__:1234,98304,12,55\n")
		if !parsed.KillingStarted || parsed.VRAMUsedGB == nil || *parsed.VRAMUsedGB != 1.21 || parsed.VRAMTotalGB == nil || *parsed.VRAMTotalGB != 96 {
			t.Errorf("重置输出解析精度不符预期: %+v", parsed)
		}
	})
}

// TestS62AdaptersASRLockRoutingAndExamples 验证托管 ASR 虚拟环境锁/只读回退、无协议 transformers-audio 路由与音频接入示例。
func TestS62AdaptersASRLockRoutingAndExamples(t *testing.T) {
	t.Run("托管ASR脚本具备排他锁、只读目录可写校验回退、软链属主检查与完整性标记", func(t *testing.T) {
		rec := RecipeOut{
			ID:        "model-qwen3-asr-1.7b",
			Builtin:   true,
			Category:  "audio",
			ModelRepo: "Qwen/Qwen3-ASR-1.7B-hf",
			WorkflowJSON: map[string]any{
				"engine":           "transformers-audio",
				"gateway_protocol": "audio-transcriptions",
				"pipeline_kind":    "qwen3_asr",
				"model_id":         "Qwen/Qwen3-ASR-1.7B-hf",
				"port":             8090,
			},
		}
		script, err := RenderDeployScript(rec, mergeRecipeParams(rec, nil), "https://huggingface.co")
		if err != nil {
			t.Fatalf("渲染 Qwen3-ASR 脚本失败: %v", err)
		}
		for _, want := range []string{"flock", "-w", "-L", "-O", ".nexus_venv_ready"} {
			if !strings.Contains(script, want) {
				t.Errorf("托管 ASR 脚本缺少关键安全/互斥片段 %q", want)
			}
		}
		if strings.Contains(script, `mkdir -p "/opt/nexus-envs" 2>/dev/null || NEXUS_ASR_ENV_ROOT=`) {
			t.Error("托管 ASR 脚本仍残留会跳过只读目录回退的 mkdir -p || 逻辑")
		}
	})

	t.Run("未声明协议的transformers-audio自定义命令不误路由至AudioAdapter", func(t *testing.T) {
		rec := RecipeOut{
			ID:        "custom-asr-no-proto",
			Builtin:   false,
			Category:  "audio",
			ModelRepo: "org/my-asr",
			WorkflowJSON: map[string]any{
				"engine":        "transformers-audio",
				"model_id":      "org/my-asr",
				"port":          8090,
				"start_command": "python3 my_asr.py --port {port}",
			},
		}
		adapter := ResolveAdapter(rec)
		if adapter.EngineKind() != "custom" {
			t.Errorf("省略协议但提供 start_command 的 transformers-audio 配方应路由至 CustomAdapter，实际 %q", adapter.EngineKind())
		}
		if isUndeclaredTTSServer(rec) {
			t.Error("该配方不应被误判为 isUndeclaredTTSServer")
		}
	})

	t.Run("3款音频克隆旗舰与2款新音乐旗舰示例与提示完整准确", func(t *testing.T) {
		for _, cloneModel := range []string{
			"Qwen/Qwen3-TTS-12Hz-1.7B-Base",
			"FunAudioLLM/Fun-CosyVoice3-0.5B-2512",
			"IndexTeam/IndexTTS-2.5",
		} {
			curlEx, pyEx, presets := buildGatewayExamples("https://gw.test/v1", "https://gw.test/v1/audio/speech", "audio-speech", cloneModel, "sk-test")
			if !strings.Contains(curlEx, `"voice"`) || !strings.Contains(pyEx, `"voice"`) {
				t.Errorf("克隆模型 %s 的接入示例缺少参考录音 voice 字段:\ncurl=%s\npy=%s", cloneModel, curlEx, pyEx)
			}
			if len(presets) == 0 || !strings.Contains(toString(presets[0]["tip"]), "我的音色") {
				t.Errorf("克隆模型 %s 的接入提示应说明先在「我的音色」上传参考录音，实际 %+v", cloneModel, presets)
			}
			if strings.Contains(strings.ToLower(cloneModel), "cosyvoice3") && !strings.Contains(curlEx, `"instructions"`) {
				t.Errorf("CosyVoice3 接入示例应演示 instructions 方言/风格指令，实际 %s", curlEx)
			}
		}
		for _, musicModel := range []string{"ACE-Step/Ace-Step1.5", "m-a-p/YuE2-3B"} {
			curlEx, _, presets := buildGatewayExamples("https://gw.test/v1", "https://gw.test/v1/audio/speech", "audio-speech", musicModel, "sk-test")
			if !strings.Contains(curlEx, "[Verse]") || !strings.Contains(curlEx, "music.wav") {
				t.Errorf("音乐模型 %s 的接入示例应包含歌词结构与 music.wav，实际 %s", musicModel, curlEx)
			}
			if len(presets) == 0 || !strings.Contains(toString(presets[0]["tip"]), "歌词") {
				t.Errorf("音乐模型 %s 提示应包含歌词说明，实际 %+v", musicModel, presets)
			}
		}
	})
}
