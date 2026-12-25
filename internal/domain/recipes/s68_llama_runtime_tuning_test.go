package recipes

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestS68GGUFAdapterPassesParallelSlotsAndReasoningParams(t *testing.T) {
	rec := RecipeOut{
		ID:           "model-muse-glimmer-15-30b-uncensored-gguf",
		Category:     "uncensored",
		ModelRepo:    "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF",
		WorkflowJSON: map[string]any{"engine": "llama-server", "model_id": "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", "port": 8000, "quant_tag": "Q4_K_M", "ctx_size": 16384},
	}

	t.Run("缺省旧部署参数零破坏向后兼容", func(t *testing.T) {
		script, err := RenderDeployScript(rec, map[string]any{"quant_tag": "Q4_K_M", "ctx_size": 16384, "port": 8000}, "")
		if err != nil {
			t.Fatalf("缺省参数渲染失败: %v", err)
		}
		if !strings.Contains(script, `_NEXUS_CFG_PARALLEL=""`) {
			t.Errorf("未指定 parallel_slots 时应留空走自动显存判定")
		}
		if !strings.Contains(script, `_NEXUS_CFG_REASONING_BUDGET=""`) {
			t.Errorf("未指定 reasoning_budget 时应留空不强制传参")
		}
	})

	t.Run("显式透传parallel_slots与reasoning_budget含0与负1及reasoning_effort与flash_attn", func(t *testing.T) {
		script, err := RenderDeployScript(rec, map[string]any{
			"quant_tag":        "Q4_K_M",
			"ctx_size":         32768,
			"port":             8000,
			"parallel_slots":   2,
			"flash_attn":       "off",
			"reasoning_format": "none",
			"reasoning_effort": "low",
			"reasoning_budget": 0,
		}, "")
		if err != nil {
			t.Fatalf("显式调优参数渲染失败: %v", err)
		}
		for _, want := range []string{
			`_NEXUS_CFG_PARALLEL="2"`,
			`_NEXUS_CFG_FLASH_ATTN="off"`,
			`_NEXUS_CFG_REASONING_FORMAT="none"`,
			`_NEXUS_CFG_REASONING_EFFORT="low"`,
			`_NEXUS_CFG_REASONING_BUDGET="0"`,
		} {
			if !strings.Contains(script, want) {
				t.Errorf("渲染脚本缺少预期配置 %q", want)
			}
		}

		// "auto" 表示按显卡显存余量自动默认，必须合法放行且渲染为空
		scriptAuto, err := RenderDeployScript(rec, map[string]any{
			"parallel_slots":   "auto",
			"reasoning_budget": -1,
		}, "")
		if err != nil {
			t.Fatalf("parallel_slots=auto 与 reasoning_budget=-1 应放行: %v", err)
		}
		if !strings.Contains(scriptAuto, `_NEXUS_CFG_PARALLEL=""`) || !strings.Contains(scriptAuto, `_NEXUS_CFG_REASONING_BUDGET="-1"`) {
			t.Errorf("auto 并行槽位或 -1 预算渲染异常")
		}
	})

	t.Run("非法参数被validateMediaNumericParams与GGUFAdapter拦截", func(t *testing.T) {
		badMaps := []map[string]any{
			{"parallel_slots": 99},
			{"parallel_slots": -1},
			{"parallel_slots": "bad"},
			{"reasoning_budget": -2},
			{"reasoning_budget": 999999},
			{"reasoning_effort": "ultra"},
			{"reasoning_format": "bad;id"},
			{"flash_attn": "maybe"},
		}
		for _, m := range badMaps {
			if err := validateMediaNumericParams(m); err == nil {
				t.Errorf("validateMediaNumericParams 应拦截非法参数 %+v", m)
			}
			if _, err := RenderDeployScript(rec, m, ""); err == nil {
				t.Errorf("GGUFAdapter 应拦截非法参数 %+v", m)
			}
		}
	})
}

func TestS68RuntimeTuningReasoningFieldsValidation(t *testing.T) {
	effort := "LOW"
	budget := 256
	cfg := RuntimeTuningConfig{
		ThinkingMode:    "on",
		ReasoningEffort: &effort,
		ReasoningBudget: &budget,
	}
	if err := validateRuntimeTuning(&cfg, string(catalog.ProtocolChat)); err != nil {
		t.Fatalf("合法思考强度与预算校验失败: %v", err)
	}
	if cfg.ReasoningEffort == nil || *cfg.ReasoningEffort != "low" {
		t.Fatalf("reasoning_effort 应归一化为小写 low，实际 %v", cfg.ReasoningEffort)
	}

	// 零值 omitempty 保持向后兼容
	emptyRaw, err := json.Marshal(RuntimeTuningConfig{ThinkingMode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(emptyRaw), "reasoning_effort") || strings.Contains(string(emptyRaw), "reasoning_budget") {
		t.Errorf("缺省热调 JSON 不应平白暴露新字段: %s", string(emptyRaw))
	}

	// 非法值拦截
	badEffort := "extreme"
	if err := validateRuntimeTuning(&RuntimeTuningConfig{ReasoningEffort: &badEffort}, string(catalog.ProtocolChat)); err == nil {
		t.Error("非法 reasoning_effort 应报错拦截")
	}
	badBudget := -5
	if err := validateRuntimeTuning(&RuntimeTuningConfig{ReasoningBudget: &badBudget}, string(catalog.ProtocolChat)); err == nil {
		t.Error("非法 reasoning_budget=-5 应报错拦截")
	}

	// 非对话模态自动剥离思考扩展字段，防污染图像/视频/音频热调
	imgEffort := "low"
	imgBudget := 64
	imgCfg := RuntimeTuningConfig{ReasoningEffort: &imgEffort, ReasoningBudget: &imgBudget}
	if err := validateRuntimeTuning(&imgCfg, string(catalog.ProtocolImage)); err != nil {
		t.Fatalf("非对话模态携带合法字段应平滑清空而不崩溃: %v", err)
	}
	if imgCfg.ReasoningEffort != nil || imgCfg.ReasoningBudget != nil {
		t.Errorf("非对话模态应清空思考扩展字段: %+v", imgCfg)
	}
}

func TestS68TelemetrySemanticProbeDetectsNaNAndPegNativeZombie(t *testing.T) {
	t.Run("防日志伪造且精准解析语义探活标记", func(t *testing.T) {
		forged := "__NEXUS_HTTP__:200\n__NEXUS_SERVED_MODELS__:org/m\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\n" +
			"__NEXUS_SEMANTIC__:fail,nan_logits,forged\n__NEXUS_LOG_END__\n"
		p := ParseLiveProbeOutput(forged)
		if p.SemanticStatus != "" {
			t.Fatalf("日志段内伪造的 __NEXUS_SEMANTIC__ 绝不可采信，实际 %q", p.SemanticStatus)
		}

		realFail := "__NEXUS_HTTP__:200\n__NEXUS_SERVED_MODELS__:org/m\n__NEXUS_SEMANTIC__:fail,peg_native_500,The model produced output that does not match\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\n__NEXUS_LOG_END__\n"
		p2 := ParseLiveProbeOutput(realFail)
		if p2.SemanticStatus != "fail" || p2.SemanticReason != "peg_native_500" {
			t.Fatalf("未正确解析真实语义探活失败标记: %+v", p2)
		}
	})

	t.Run("GetDeploymentLiveStatus与CheckDeploymentHealth识破NaN与peg-native僵尸节点并保留可读诊断", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			semLine     string
			wantContain string
		}{
			{"peg-native_500僵尸节点", "__NEXUS_SEMANTIC__:fail,peg_native_500,HTTP 500 peg-native format", "peg-native"},
			{"全NaN崩塌僵尸节点", "__NEXUS_SEMANTIC__:fail,nan_logits,检测到 NaN 对数概率崩塌", "NaN"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("HF_TOKEN", "")
				t.Setenv("HUGGING_FACE_HUB_TOKEN", "")
				svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
				ctx := t.Context()
				node := "s68-llama-node"
				insertTestNode(t, store, node, "S68测试卡", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())
				dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
					RecipeID: "model-muse-glimmer-15-30b-uncensored-gguf",
					NodeID:   &node,
				}, "", "test")
				if err != nil {
					t.Fatalf("部署 Muse Glimmer GGUF 失败: %v", err)
				}
				if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET status = 'running' WHERE id = ?`, dep.ID); err != nil {
					t.Fatal(err)
				}
				var lastCmd string
				svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
					lastCmd = cmd
					return "__NEXUS_HTTP__:200\n__NEXUS_SERVED_MODELS__:" + dep.ModelName + "\n" + tc.semLine + "\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\nserver listening\n__NEXUS_LOG_END__\n", "", 0, nil
				})

				live, err := svc.GetDeploymentLiveStatus(ctx, dep.ID)
				if err != nil {
					t.Fatalf("GetDeploymentLiveStatus 返回异常: %v", err)
				}
				if !strings.Contains(lastCmd, "NEXUS_SEMANTIC_PROBE='1'") {
					t.Errorf("llama-server 首次语义自检应下发 NEXUS_SEMANTIC_PROBE='1'")
				}
				if live.Ready || live.Stage != "failed" {
					t.Fatalf("僵尸节点必须被判 failed 且 Ready=false，实际 stage=%q ready=%v hint=%q", live.Stage, live.Ready, live.Hint)
				}
				if !strings.Contains(live.Hint, tc.wantContain) || strings.Contains(live.Hint, "模型不匹配") {
					t.Fatalf("诊断信息必须明确反映语义探活根因(%s)且不可被误覆写为模型不匹配，实际 hint=%q", tc.wantContain, live.Hint)
				}

				health, err := svc.CheckDeploymentHealth(ctx, dep.ID)
				if err != nil {
					t.Fatalf("CheckDeploymentHealth 失败: %v", err)
				}
				if health.Healthy || health.Status != "failed" || !strings.Contains(health.Diagnostic, tc.wantContain) {
					t.Fatalf("健康检查应报告 failed 并带根因诊断，实际 %+v", health)
				}
			})
		}
	})

	t.Run("繁忙跳过不误杀且在线llama低频节流、非llama与多模态引擎零开启", func(t *testing.T) {
		t.Setenv("HF_TOKEN", "")
		t.Setenv("HUGGING_FACE_HUB_TOKEN", "")
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
		ctx := t.Context()
		node1 := "s68-llama-busy"
		node2 := "s68-vllm-node"
		node3 := "s68-mm-node"
		insertTestNode(t, store, node1, "GGUF卡", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())
		insertTestNode(t, store, node2, "vLLM卡", "A100-80GB", 80, 236, "live", core.UTCNowISO())
		insertTestNode(t, store, node3, "多模态卡", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())

		llamaDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-muse-glimmer-15-30b-uncensored-gguf", NodeID: &node1}, "", "test")
		if err != nil {
			t.Fatal(err)
		}
		vllmDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-qwen4-35b-a3b-fp8", NodeID: &node2}, "", "test")
		if err != nil {
			t.Fatal(err)
		}
		mmDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &node3}, "", "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET status = 'running' WHERE id = ?`, llamaDep.ID); err != nil {
			t.Fatal(err)
		}
		var cmds []string
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			cmds = append(cmds, cmd)
			return "__NEXUS_HTTP__:200\n__NEXUS_SERVED_MODELS__:" + llamaDep.ModelName + "\n__NEXUS_SEMANTIC__:skip,busy\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\n__NEXUS_LOG_END__\n", "", 0, nil
		})
		live1, err := svc.GetDeploymentLiveStatus(ctx, llamaDep.ID)
		if err != nil || !live1.Ready {
			t.Fatalf("繁忙跳过场景不应误杀节点: live=%+v err=%v", live1, err)
		}
		live2, err := svc.GetDeploymentLiveStatus(ctx, llamaDep.ID)
		if err != nil || !live2.Ready {
			t.Fatalf("冷却期内二次探活应保持就绪: live=%+v err=%v", live2, err)
		}
		if len(cmds) != 2 || !strings.Contains(cmds[0], "NEXUS_SEMANTIC_PROBE='1'") || !strings.Contains(cmds[1], "NEXUS_SEMANTIC_PROBE='0'") {
			t.Fatalf("running 态 llama-server 应按低频节流：首次开启语义探活、冷却期内关闭，实际 cmds=%d", len(cmds))
		}

		// vLLM 与多模态引擎均严格关闭语义探活（零副作用）
		for _, other := range []RecipeDeploymentOut{vllmDep, mmDep} {
			cmds = nil
			svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
				cmds = append(cmds, cmd)
				return "__NEXUS_HTTP__:200\n__NEXUS_SERVED_MODELS__:" + other.ModelName + "\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\n__NEXUS_LOG_END__\n", "", 0, nil
			})
			if _, err := svc.GetDeploymentLiveStatus(ctx, other.ID); err != nil {
				t.Fatal(err)
			}
			if len(cmds) != 1 || !strings.Contains(cmds[0], "NEXUS_SEMANTIC_PROBE='0'") {
				t.Fatalf("非 llama-server 引擎（%s）必须关闭语义探活（NEXUS_SEMANTIC_PROBE='0'）", other.EngineType)
			}
		}
	})

	t.Run("在线态一般瞬时语义失败单次不误杀且复检成功恢复冷却、连续2次才标failed停用密钥", func(t *testing.T) {
		t.Setenv("HF_TOKEN", "")
		t.Setenv("HUGGING_FACE_HUB_TOKEN", "")
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
		ctx := t.Context()

		nodeRecover := "s68-sem-recover"
		nodeFail := "s68-sem-fail2"
		nodeGate := "s68-sem-gate"
		insertTestNode(t, store, nodeRecover, "瞬时恢复卡", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())
		insertTestNode(t, store, nodeFail, "连续失败卡", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())
		insertTestNode(t, store, nodeGate, "门禁拦截卡", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())

		depRecover, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-muse-glimmer-15-30b-uncensored-gguf", NodeID: &nodeRecover}, "", "test")
		if err != nil {
			t.Fatal(err)
		}
		depFail, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-muse-glimmer-15-30b-uncensored-gguf", NodeID: &nodeFail}, "", "test")
		if err != nil {
			t.Fatal(err)
		}
		depGate, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-muse-glimmer-15-30b-uncensored-gguf", NodeID: &nodeGate}, "", "test")
		if err != nil {
			t.Fatal(err)
		}

		// 将在线态两个部署置为 running，并各自绑定一个单模型专属密钥以验证停用行为。
		for _, dep := range []RecipeDeploymentOut{depRecover, depFail} {
			keyID := "key-" + dep.ID
			allowedJSON, _ := json.Marshal([]string{dep.ModelName})
			if _, err := store.SQL.ExecContext(ctx, `INSERT INTO gateway_keys (id, name, key_hash, key_prefix, scopes_json, allowed_models_json, enabled, created_at) VALUES (?, ?, ?, ?, '["chat"]', ?, 1, ?)`,
				keyID, "专属密钥-"+dep.ID, "hash-"+dep.ID, "nx-test", string(allowedJSON), core.UTCNowISO()); err != nil {
				t.Fatal(err)
			}
			if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET status = 'running', api_key_id = ? WHERE id = ?`, keyID, dep.ID); err != nil {
				t.Fatal(err)
			}
		}

		readDepAndKey := func(depID string) (status string, keyEnabled int) {
			t.Helper()
			if err := store.Reader().QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id = ?`, depID).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if err := store.Reader().QueryRowContext(ctx, `SELECT enabled FROM gateway_keys WHERE id = ?`, "key-"+depID).Scan(&keyEnabled); err != nil {
				t.Fatal(err)
			}
			return status, keyEnabled
		}

		// 场景 A：在线态第 1 次 http_500 -> 保持在线不停用密钥，并解除冷却允许立即复检；复检返回 ok -> 清零计数并恢复冷却。
		var seqA int
		var cmdsA []string
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			seqA++
			cmdsA = append(cmdsA, cmd)
			semLine := "__NEXUS_SEMANTIC__:ok,200"
			if seqA == 1 {
				semLine = "__NEXUS_SEMANTIC__:fail,http_500,temporary glitch"
			}
			return "__NEXUS_HTTP__:200\n__NEXUS_SERVED_MODELS__:" + depRecover.ModelName + "\n" + semLine + "\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\n__NEXUS_LOG_END__\n", "", 0, nil
		})
		r1, err := svc.GetDeploymentLiveStatus(ctx, depRecover.ID)
		if err != nil || !r1.Ready || r1.Stage != "ready" {
			t.Fatalf("在线态单次瞬时 http_500 不应误杀，实际 live=%+v err=%v", r1, err)
		}
		if st, ke := readDepAndKey(depRecover.ID); st != "running" || ke != 1 {
			t.Fatalf("单次瞬时失败不应写 failed 或停用密钥：status=%q keyEnabled=%d", st, ke)
		}
		r2, err := svc.GetDeploymentLiveStatus(ctx, depRecover.ID)
		if err != nil || !r2.Ready || r2.Stage != "ready" {
			t.Fatalf("复检恢复 ok 应保持在线：live=%+v err=%v", r2, err)
		}
		r3, err := svc.GetDeploymentLiveStatus(ctx, depRecover.ID)
		if err != nil || !r3.Ready {
			t.Fatalf("恢复后冷却期探活应保持就绪：live=%+v err=%v", r3, err)
		}
		if len(cmdsA) != 3 || !strings.Contains(cmdsA[1], "NEXUS_SEMANTIC_PROBE='1'") || !strings.Contains(cmdsA[2], "NEXUS_SEMANTIC_PROBE='0'") {
			t.Fatalf("首次瞬时失败后应立即放行复检，复检通过后恢复 120s 冷却，实际 cmds=%d", len(cmdsA))
		}

		// 场景 B：在线态连续 2 次 empty_output -> 第 1 次保活，第 2 次确认标 failed 并停用密钥。
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			return "__NEXUS_HTTP__:200\n__NEXUS_SERVED_MODELS__:" + depFail.ModelName + "\n__NEXUS_SEMANTIC__:fail,empty_output,推理返回空输出\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\n__NEXUS_LOG_END__\n", "", 0, nil
		})
		f1, err := svc.GetDeploymentLiveStatus(ctx, depFail.ID)
		if err != nil || !f1.Ready {
			t.Fatalf("在线态第 1 次 empty_output 应容忍一次不误杀：live=%+v err=%v", f1, err)
		}
		if st, ke := readDepAndKey(depFail.ID); st != "running" || ke != 1 {
			t.Fatalf("第 1 次 empty_output 不得停用密钥：status=%q keyEnabled=%d", st, ke)
		}
		f2, err := svc.GetDeploymentLiveStatus(ctx, depFail.ID)
		if err != nil || f2.Ready || f2.Stage != "failed" {
			t.Fatalf("连续第 2 次 empty_output 必须触发 failed 拦截：live=%+v err=%v", f2, err)
		}
		if st, ke := readDepAndKey(depFail.ID); st != "failed" || ke != 0 {
			t.Fatalf("连续第 2 次失败必须落库 failed 并停用专属密钥：status=%q keyEnabled=%d", st, ke)
		}

		// 场景 C：启动就绪门禁阶段（starting）即使一般 empty_output 也立即拦截，绝不放行僵尸模型上线。
		if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET status = 'starting' WHERE id = ?`, depGate.ID); err != nil {
			t.Fatal(err)
		}
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			return "__NEXUS_HTTP__:200\n__NEXUS_SERVED_MODELS__:" + depGate.ModelName + "\n__NEXUS_SEMANTIC__:fail,empty_output,推理返回空输出\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\n__NEXUS_LOG_END__\n", "", 0, nil
		})
		g1, err := svc.GetDeploymentLiveStatus(ctx, depGate.ID)
		if err != nil || g1.Ready || g1.Stage != "failed" {
			t.Fatalf("启动门禁阶段遇语义失败应立即拦截，实际 live=%+v err=%v", g1, err)
		}
	})
}

func TestS68MuseGlimmer15CatalogRecipesAndLineLimits(t *testing.T) {
	cat := catalog.MustLoad()
	files, err := catalog.EmbeddedFiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"models/llm.yaml", "models/llm_l4.yaml", "models/uncensored.yaml", "models/uncensored_l4.yaml"} {
		raw := files[name]
		if bytes.Contains(raw, []byte("\r")) {
			t.Errorf("%s 含非法 CR 字符", name)
		}
		if lines := bytes.Count(raw, []byte("\n")); lines > 500 {
			t.Errorf("%s 行数 %d 超过 500 行红线", name, lines)
		}
	}

	for _, id := range []string{"model-muse-glimmer-15-30b-gguf", "model-muse-glimmer-15-30b-uncensored-gguf"} {
		spec, ok := cat.Get(id)
		if !ok {
			t.Fatalf("内置目录缺少 %s", id)
		}
		keys := map[string]catalog.ParamSpec{}
		for _, p := range spec.ExtractedParams {
			keys[p.Key] = p
		}
		for _, reqKey := range []string{"parallel_slots", "reasoning_effort", "reasoning_format", "reasoning_budget"} {
			if _, exists := keys[reqKey]; !exists {
				t.Errorf("配方 %s 缺少调优参数声明 %q", id, reqKey)
			}
		}
		if got := toString(keys["parallel_slots"].Default); got != "auto" {
			t.Errorf("配方 %s parallel_slots 默认值应为 auto，实际 %q", id, got)
		}
		if got := toString(keys["reasoning_effort"].Default); got != "medium" {
			t.Errorf("配方 %s reasoning_effort 默认值应为 medium（替代过度思考 xhigh），实际 %q", id, got)
		}

		// 验证经配方合并后渲染出的启动脚本合法无误
		ep := make([]map[string]any, 0, len(spec.ExtractedParams))
		for _, p := range spec.ExtractedParams {
			ep = append(ep, map[string]any{"key": p.Key, "label": p.Label, "type": p.Type, "default": p.Default, "options": p.Options})
		}
		rec := RecipeOut{
			ID:              spec.ID,
			Category:        string(spec.Category),
			ModelRepo:       spec.ModelRepo,
			WorkflowJSON:    spec.Workflow.ToMap(),
			ExtractedParams: ep,
			Builtin:         true,
		}
		merged := mergeRecipeParams(rec, nil)
		script, err := RenderDeployScript(rec, merged, "")
		if err != nil {
			t.Fatalf("渲染 %s 启动脚本失败: %v", id, err)
		}
		if !strings.Contains(script, `_NEXUS_CFG_REASONING_EFFORT="medium"`) {
			t.Errorf("配方 %s 渲染脚本应带默认思考强度 medium", id)
		}
	}
}
