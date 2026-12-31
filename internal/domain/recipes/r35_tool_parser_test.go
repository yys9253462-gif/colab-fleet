package recipes

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// TestR35AllBuiltinLLMRecipesIncludeToolCallConfig 逐款核验全部内置大语言模型配方的工具调用配置与启动命令。
func TestR35AllBuiltinLLMRecipesIncludeToolCallConfig(t *testing.T) {
	cat := catalog.MustLoad()
	var llmCount, vllmCount, llamaCount, strataCount, basaltCount int
	for _, spec := range cat.All() {
		if spec.Category != catalog.CategoryLLM && spec.Category != catalog.CategoryUncensored {
			continue
		}
		llmCount++
		rec := RecipeOut{
			ID:           spec.ID,
			Name:         spec.Name,
			Category:     string(spec.Category),
			Builtin:      true,
			ModelRepo:    spec.ModelRepo,
			DefaultQuant: spec.DefaultQuant,
			WorkflowJSON: spec.Workflow.ToMap(),
		}
		switch spec.Workflow.Engine {
		case string(catalog.EngineVLLM):
			vllmCount++
			if strings.TrimSpace(spec.Workflow.ToolCallParser) == "" {
				t.Errorf("内置 vLLM 配方 %s 缺少 workflow.tool_call_parser", spec.ID)
			}
			if !strings.Contains(spec.Workflow.StartCommand, "--enable-auto-tool-choice") || !strings.Contains(spec.Workflow.StartCommand, "--tool-call-parser ") {
				t.Errorf("内置 vLLM 配方 %s 的 start_command 缺少工具调用参数: %s", spec.ID, spec.Workflow.StartCommand)
			}
			script, err := RenderDeployScript(rec, nil, "")
			if err != nil {
				t.Fatalf("渲染内置 vLLM 配方 %s 启动脚本失败: %v", spec.ID, err)
			}
			wantEnv := `export NEXUS_VLLM_TOOL_PARSER="` + spec.Workflow.ToolCallParser + `"`
			if !strings.Contains(script, wantEnv) {
				t.Errorf("内置 vLLM 配方 %s 渲染脚本未注入 %s", spec.ID, wantEnv)
			}
		case string(catalog.EngineLlamaServer):
			llamaCount++
			if !strings.Contains(spec.Workflow.StartCommand, "--jinja") {
				t.Errorf("内置 GGUF 配方 %s 的 start_command 缺少 --jinja: %s", spec.ID, spec.Workflow.StartCommand)
			}
			script, err := RenderDeployScript(rec, nil, "")
			if err != nil {
				t.Fatalf("渲染内置 GGUF 配方 %s 启动脚本失败: %v", spec.ID, err)
			}
			if !strings.Contains(script, `export NEXUS_GGUF_DISABLE_JINJA="0"`) || !strings.Contains(script, `"--jinja"`) {
				t.Errorf("内置 GGUF 配方 %s 渲染脚本未默认开启 --jinja", spec.ID)
			}
		case string(catalog.EngineStrata):
			strataCount++
			script, err := RenderDeployScript(rec, nil, "")
			if err != nil {
				t.Fatalf("渲染内置 Strata 配方 %s 启动脚本失败: %v", spec.ID, err)
			}
			if !strings.Contains(script, `STRATA_BIND="127.0.0.1"`) || !strings.Contains(script, `export NEXUS_STRATA_PARALLEL="1"`) || !strings.Contains(script, `--parallel "$NEXUS_STRATA_PARALLEL"`) {
				t.Errorf("内置 Strata 配方 %s 渲染脚本未固化 127.0.0.1 回环绑定与默认单槽并发透传", spec.ID)
			}
		case string(catalog.EngineBasalt):
			basaltCount++
			script, err := RenderDeployScript(rec, nil, "")
			if err != nil {
				t.Fatalf("渲染内置 Basalt 配方 %s 启动脚本失败: %v", spec.ID, err)
			}
			if !strings.Contains(script, `"host": "127.0.0.1"`) || !strings.Contains(script, `export NEXUS_BASALT_VARIANT="NVFP4"`) || !strings.Contains(script, `"health-loading": 503`) {
				t.Errorf("内置 Basalt 配方 %s 渲染脚本未固化 127.0.0.1 回环、NVFP4 默认精度与 503 加载中探活契约", spec.ID)
			}
		default:
			t.Errorf("大语言模型配方 %s 使用了非预期引擎 %q", spec.ID, spec.Workflow.Engine)
		}
	}
	if llmCount != 75 || vllmCount != 20 || llamaCount != 42 || strataCount != 11 || basaltCount != 2 {
		t.Fatalf("内置大语言模型计数异常: total=%d vllm=%d llama=%d strata=%d basalt=%d（预期 75 / 20 / 42 / 11 / 2）", llmCount, vllmCount, llamaCount, strataCount, basaltCount)
	}
}

// TestR35AdapterParserPassthroughAndModelOverrideSafety 验证自定义解析器透传、覆盖不同 model_id 不误套旧解析器以及原地重配保留配置。
func TestR35AdapterParserPassthroughAndModelOverrideSafety(t *testing.T) {
	cat := catalog.MustLoad()
	qwen4Spec, ok := cat.Get("model-qwen4-35b-a3b-fp8")
	if !ok {
		t.Fatal("缺少内置配方 model-qwen4-35b-a3b-fp8")
	}
	qwen4Rec := RecipeOut{
		ID:           qwen4Spec.ID,
		Name:         qwen4Spec.Name,
		Category:     string(qwen4Spec.Category),
		Builtin:      true,
		ModelRepo:    qwen4Spec.ModelRepo,
		DefaultQuant: qwen4Spec.DefaultQuant,
		WorkflowJSON: qwen4Spec.Workflow.ToMap(),
	}

	// 1. 内置 Qwen4 配方若被用户覆盖为另一家族模型且未显式指定解析器，绝不能把 qwen4 解析器套到 Llama-3.1 上。
	overrideScript, err := RenderDeployScript(qwen4Rec, map[string]any{
		"model_id": "meta-llama/Llama-3.1-8B-Instruct",
	}, "")
	if err != nil {
		t.Fatalf("覆盖 model_id 渲染失败: %v", err)
	}
	if !strings.Contains(overrideScript, `export NEXUS_VLLM_TOOL_PARSER=""`) || !strings.Contains(overrideScript, `export NEXUS_VLLM_REASONING_PARSER=""`) {
		t.Errorf("覆盖为不同模型时应置空旧模型预设解析器交由探针自动推断")
	}

	// 2. 若用户在 Params 中同时显式指定了 tool_call_parser，应精准透传。
	explicitScript, err := RenderDeployScript(qwen4Rec, map[string]any{
		"model_id":         "meta-llama/Llama-3.1-8B-Instruct",
		"tool_call_parser": "llama3_json",
	}, "")
	if err != nil {
		t.Fatalf("显式指定 tool_call_parser 渲染失败: %v", err)
	}
	if !strings.Contains(explicitScript, `export NEXUS_VLLM_TOOL_PARSER="llama3_json"`) {
		t.Errorf("未透传用户显式指定的 tool_call_parser=llama3_json")
	}

	// 3. 原地重配修改上下文/精度时完整保留原自定义工具解析器不丢失。
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := t.Context()
	insertTestNode(t, store, "r35-node", "重配验证卡", "A100-80GB", 80, 200, string(core.ModeSimulation), core.UTCNowISO())
	customRec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name:            "自定义工具调用验证模型",
		Category:        "llm",
		DefaultGPU:      "A100-80GB",
		EstimatedVRAMGB: 24,
		EstimatedDiskGB: 40,
		ModelRepo:       "meta-llama/Llama-3.1-8B-Instruct",
		ParamsB:         8,
		DefaultQuant:    "bf16",
		WorkflowJSON: map[string]any{
			"engine":           "vllm",
			"model_id":         "meta-llama/Llama-3.1-8B-Instruct",
			"port":             8000,
			"max_model_len":    8192,
			"tool_call_parser": "llama3_json",
		},
	}, "test")
	if err != nil {
		t.Fatalf("导入自定义配方失败: %v", err)
	}
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: customRec.ID}, "", "test")
	if err != nil {
		t.Fatalf("部署自定义配方失败: %v", err)
	}
	reconf, err := svc.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{
		Params: map[string]any{"max_model_len": 16384},
	}, "", "test")
	if err != nil {
		t.Fatalf("原地重配失败: %v", err)
	}
	if got := toString(reconf.Deployment.Params["tool_call_parser"]); got != "llama3_json" {
		t.Fatalf("原地重配改上下文后丢失了 tool_call_parser: got=%q", got)
	}
	rebuiltScript, err := RenderDeployScript(customRec, reconf.Deployment.Params, "")
	if err != nil {
		t.Fatalf("重配后渲染脚本失败: %v", err)
	}
	if !strings.Contains(rebuiltScript, `export NEXUS_VLLM_TOOL_PARSER="llama3_json"`) {
		t.Errorf("重配后渲染脚本未保留 NEXUS_VLLM_TOOL_PARSER=llama3_json")
	}
}

// TestR35ToolParserAndChatTemplateFailureDiagnostics 实测探针日志保留与失败诊断归档对解析器/模板报错的识别。
func TestR35ToolParserAndChatTemplateFailureDiagnostics(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"api_server.py: error: argument --tool-call-parser: invalid choice: 'bad_parser' (choose from 'hermes')", "工具或思考解析器参数"},
		{"api_server.py: error: unrecognized arguments: --enable-auto-tool-choice --tool-call-parser hermes", "工具或思考解析器参数"},
		{"ValueError: Tool call parser 'foo' is not registered", "工具或思考解析器参数"},
		{"server: tools param requires --jinja flag", "聊天模板或 Jinja"},
		{"Failed to parse chat template: unexpected token", "聊天模板或 Jinja"},
	}
	for _, tc := range cases {
		got := deploymentFailureReason(ParseLiveProbeOutput(exitedProbe(tc.raw + " secret_cmd_arg")))
		if !strings.Contains(got, tc.want) || strings.Contains(got, "secret_cmd_arg") {
			t.Errorf("输入 %q 预期归档包含 %q 且脱敏，实际 %q", tc.raw, tc.want, got)
		}
	}

	bash := "bash"
	if runtime.GOOS == "windows" {
		bash = filepath.Join(os.Getenv("ProgramFiles"), "Git", "bin", "bash.exe")
	}
	if _, err := exec.LookPath(bash); err != nil {
		return
	}
	probe, err := runtimes.RenderHealthProbe(runtimes.HealthProbeParams{Port: 8000, HealthPath: "/v1/models"})
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(probe, "echo \"__NEXUS_LOG_START__\"")
	section, _, end := strings.Cut(section, "echo \"__NEXUS_LOG_END__\"")
	if !ok || !end {
		t.Fatal("缺少探针日志边界")
	}
	dir := t.TempDir()
	causeLine := "api_server.py: error: argument --tool-call-parser: invalid choice: 'bad_parser'"
	rawLog := causeLine + "\n" + strings.Repeat("cleanup line\n", 50)
	if err := os.WriteFile(filepath.Join(dir, "probe.log"), []byte(rawLog), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bash, "--noprofile", "--norc", "-s")
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader("LOG_FILE=probe.log\nPROC_ALIVE=0\nHTTP_CODE=000\n" + section)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("执行探针日志窗口提取失败: %v", err)
	}
	parsed := ParseLiveProbeOutput(exitedProbe(string(out)))
	if !strings.Contains(strings.Join(parsed.Logs, "\n"), "invalid choice") {
		t.Fatalf("探针日志窗口未保留 invalid choice 报错行: %v", parsed.Logs)
	}
	if reason := deploymentFailureReason(parsed); !strings.Contains(reason, "工具或思考解析器参数") {
		t.Fatalf("探针解析结果未命中解析器失败诊断: %q", reason)
	}

	// 回归防护：vLLM 正常启动 INFO 的 non-default args 参数字典（即使后续其他字段包含 invalid/unsupported）
	// 与平台脚本参数回显，既不得被后端归档误判为解析器不兼容，也不得被远端探针 ERR_HITS 当成关键报错挤占窗口。
	benignLines := []string{
		"(APIServer pid=1599) INFO 12-18 05:10:15 [startup.py:96] non-default args: {'chat_template': '/root/.cache/colab-nexus/run/qwen4/chat_template.jinja', 'reasoning_parser': 'qwen3', 'tool_call_parser': 'qwen3_coder', 'other': 'invalid', 'extra': 'unsupported'}",
		"{'tool_call_parser': 'qwen3_coder', 'other_option': 'invalid'}",
		"[解析器探测] 最终生效附加参数：--enable-auto-tool-choice --tool-call-parser qwen3_coder --reasoning-parser qwen3",
	}
	for _, benign := range benignLines {
		got := deploymentFailureReason(ParseLiveProbeOutput(exitedProbe(benign)))
		if strings.Contains(got, "工具或思考解析器") || strings.Contains(got, "聊天模板") {
			t.Fatalf("正常启动参数回显被误判为解析器/模板故障：line=%q got=%q", benign, got)
		}
	}
	rawMixed := benignLines[0] + "\nCUDA out of memory\n" + strings.Repeat("cleanup line\n", 50)
	if err := os.WriteFile(filepath.Join(dir, "probe_benign.log"), []byte(rawMixed), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd2 := exec.Command(bash, "--noprofile", "--norc", "-s")
	cmd2.Dir = dir
	cmd2.Stdin = strings.NewReader("LOG_FILE=probe_benign.log\nPROC_ALIVE=0\nHTTP_CODE=000\n" + section)
	out2, err := cmd2.Output()
	if err != nil {
		t.Fatalf("执行探针混合日志提取失败: %v", err)
	}
	if strings.Contains(string(out2), "non-default args") {
		t.Fatalf("探针 ERR_HITS 不应抓取 INFO non-default args 行: %s", string(out2))
	}
	if !strings.Contains(string(out2), "CUDA out of memory") {
		t.Fatalf("探针 ERR_HITS 应保留真实 CUDA out of memory 报错: %s", string(out2))
	}
}
