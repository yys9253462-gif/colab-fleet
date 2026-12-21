package runtimes

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func TestS68LlamaLauncherParallelFlashAttnAndReasoningFlags(t *testing.T) {
	bashBin := findBashForR29Test(t)

	runLauncherCase := func(t *testing.T, params LlamaParams, extraEnv map[string]string, helpText, gpuCSV string, ggufBytes int64) (string, string) {
		t.Helper()
		script, err := RenderLlamaLauncher(params)
		if err != nil {
			t.Fatalf("渲染 llama_launcher.sh 失败: %v", err)
		}
		runner := extractLlamaRunnerBody(t, script)
		runnerTest := strings.Replace(runner, "exec llama-server ", "capture_exec llama-server ", 1)
		runnerTest = strings.Replace(runnerTest, "exec python3 -m llama_cpp.server ", "capture_exec py-llama-server ", 1)

		tmpDir := t.TempDir()
		fakeBin := filepath.Join(tmpDir, "fakebin")
		runDir := filepath.Join(tmpDir, "run")
		for _, d := range []string{fakeBin, runDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		ggufFile := filepath.Join(tmpDir, "model.gguf")
		if err := os.WriteFile(ggufFile, []byte("GGUF"), 0o600); err != nil {
			t.Fatal(err)
		}
		// 构造模拟 llama-server：按测试用例返回指定 --help 能力描述。
		helpFile := filepath.Join(tmpDir, "llama_help.txt")
		if err := os.WriteFile(helpFile, []byte(helpText), 0o600); err != nil {
			t.Fatal(err)
		}
		fakeLlama := "#!/usr/bin/env bash\n" +
			"case \"${1:-}\" in\n" +
			"  --version) echo \"version: 13549 (3b72f5d93)\"; exit 0 ;;\n" +
			"  --help) cat \"" + toPOSIXPathForBash(helpFile) + "\"; exit 0 ;;\n" +
			"  --list-devices) echo \"CUDA0: Mock GPU\"; exit 0 ;;\n" +
			"esac\n" +
			"exit 0\n"
		if err := os.WriteFile(filepath.Join(fakeBin, "llama-server"), []byte(fakeLlama), 0o700); err != nil {
			t.Fatal(err)
		}

		// 从外层脚本提取控制面渲染出的环境变量导出行，验证外层渲染与内层执行完整一致。
		var outerExports []string
		for _, line := range strings.Split(script, "\n") {
			if strings.HasPrefix(line, "export NEXUS_GGUF_") ||
				strings.HasPrefix(line, "_NEXUS_CFG_") ||
				strings.HasPrefix(line, "if [ -n \"$_NEXUS_CFG_") ||
				strings.HasPrefix(line, "export NEXUS_LLAMA_") {
				outerExports = append(outerExports, line)
			}
		}

		var envSetup strings.Builder
		for k, v := range extraEnv {
			fmt.Fprintf(&envSetup, "export %s=%q\n", k, v)
		}
		callLog := filepath.Join(tmpDir, "calls.log")
		mappedRunner := strings.ReplaceAll(runnerTest, `export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"`, `export PATH="`+toPOSIXPathForBash(fakeBin)+`:$HOME/.local/bin:/usr/local/bin:$PATH"`)
		gpuStub := "nvidia-smi() { return 1; }\n"
		if gpuCSV != "" {
			gpuStub = fmt.Sprintf("nvidia-smi() { printf '%%s\\n' %q; return 0; }\n", gpuCSV)
		}
		sizeStub := ""
		if ggufBytes > 0 {
			sizeStub = fmt.Sprintf("export NEXUS_LLAMA_MOCK_WEIGHT_BYTES=%q\n", fmt.Sprintf("%d", ggufBytes))
		}
		harness := "set -e\n" +
			envSetup.String() +
			strings.Join(outerExports, "\n") + "\n" +
			sizeStub +
			"export NEXUS_RUN_DIR=\"" + toPOSIXPathForBash(runDir) + "\"\n" +
			"CALL_LOG=\"" + toPOSIXPathForBash(callLog) + "\"\n" +
			": > \"$CALL_LOG\"\n" +
			"python3() {\n" +
			"  case \"$1\" in\n" +
			"    -) cat >/dev/null; printf '%s\\n' \"" + toPOSIXPathForBash(ggufFile) + "\" > \"$NEXUS_GGUF_PATH_FILE\"; return 0 ;;\n" +
			"    -c) case \"$2\" in *\"fcntl.flock\"*) echo \"OK\"; cat >/dev/null; return 0 ;; esac; return 0 ;;\n" +
			"    -m) return 0 ;;\n" +
			"  esac\n" +
			"  return 0\n" +
			"}\n" +
			gpuStub +
			"capture_exec() { printf 'EXEC:%s\\n' \"$*\" >> \"$CALL_LOG\"; }\n" +
			mappedRunner

		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil {
			t.Fatalf("执行 llama_launcher.sh 失败: %v\n%s", rErr, string(out))
		}
		callsBytes, _ := os.ReadFile(callLog)
		return string(callsBytes), string(out)
	}

	const b13549Help = `usage: llama-server [options]
  -np, --parallel N            number of slots for process requests (default: -1)
  -fa, --flash-attn [on|off|auto]
                               set Flash Attention use ('on', 'off', or 'auto', default: 'auto')
  --metrics                    enable prometheus compatible metrics endpoint
  --slots                      enable slots monitoring endpoint
  --jinja                      use jinja template for chat
  --chat-template JINJA        set custom jinja chat template
  --reasoning-format FORMAT    controls whether thought tags are allowed ('none', 'deepseek', 'deepseek-legacy', 'auto')
  --reasoning-effort LEVEL     override reasoning effort level ('low', 'medium', 'high', 'xhigh')
  --reasoning-budget N         controls the amount of thinking allowed (-1 = unlimited, 0 = disabled)
`
	const legacyBoolFAHelp = `usage: llama-server [options]
  -np, --parallel N            number of slots
  -fa, --flash-attn            enable Flash Attention (default: disabled)
  --metrics                    enable metrics
  --jinja                      use jinja
  --reasoning-format FORMAT    controls reasoning ('none', 'deepseek')
`

	t.Run("显式ParallelSlots与环境变量解除单槽并按能力探测启用闪存注意力与思考控制", func(t *testing.T) {
		budget := 256
		calls, _ := runLauncherCase(t, LlamaParams{
			ModelID:         "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF",
			QuantTag:        "Q4_K_M",
			CtxSize:         32768,
			NGL:             99,
			Port:            8000,
			ParallelSlots:   3,
			ReasoningFormat: "none",
			ReasoningEffort: "low",
			ReasoningBudget: &budget,
		}, nil, b13549Help, "96000, 90000", 16<<30)

		for _, want := range []string{
			"-c 32768",
			"-np 3",
			"-fa on",
			"--reasoning-format none",
			"--reasoning-effort low",
			"--reasoning-budget 256",
			"--metrics",
			"--slots",
			"--jinja",
		} {
			if !strings.Contains(calls, want) {
				t.Errorf("启动命令缺少预期参数 %q，实际:\n%s", want, calls)
			}
		}
		if strings.Contains(calls, "-np 1 ") {
			t.Errorf("显式并行槽位 3 时不应回退为硬编码 -np 1，实际:\n%s", calls)
		}
	})

	t.Run("大显存卡未显式指定并行槽位时智能默认2槽且不切碎常规上下文", func(t *testing.T) {
		calls, _ := runLauncherCase(t, LlamaParams{
			ModelID:  "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF",
			QuantTag: "Q4_K_M",
			CtxSize:  16384,
			NGL:      99,
			Port:     8000,
		}, nil, b13549Help, "98304, 92160", 16<<30)

		if !strings.Contains(calls, "-np 2") {
			t.Errorf("96GB 显存充裕且常规上下文 16384 时应智能默认 -np 2，实际:\n%s", calls)
		}
		if !strings.Contains(calls, "-c 32768") {
			t.Errorf("自动双槽时总上下文应同步扩至 32768 以保障每槽不切碎，实际:\n%s", calls)
		}
		if !strings.Contains(calls, "-fa on") {
			t.Errorf("支持新版 --flash-attn [on|off|auto] 时默认应开启 -fa on，实际:\n%s", calls)
		}
		if strings.Contains(calls, "--reasoning-budget") {
			t.Errorf("未配置 NEXUS_LLAMA_REASONING_BUDGET 时不应追加 --reasoning-budget，实际:\n%s", calls)
		}
	})

	t.Run("24GB小显存卡或1M超高上下文保守回退单槽防爆显存且不切碎大上下文", func(t *testing.T) {
		// 1) L4 24GB 显存紧张：保守 -np 1
		callsL4, _ := runLauncherCase(t, LlamaParams{
			ModelID:  "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF",
			QuantTag: "Q4_K_M",
			CtxSize:  16384,
			NGL:      99,
			Port:     8000,
		}, nil, b13549Help, "23034, 22000", 16<<30)
		if !strings.Contains(callsL4, "-np 1") || !strings.Contains(callsL4, "-c 16384") {
			t.Errorf("24GB 显卡显存紧张时必须保守 -np 1 且保持 -c 16384，实际:\n%s", callsL4)
		}

		// 2) 96GB 大卡但 1M 超高上下文：保守 -np 1 且严禁乘 2 或切碎上下文
		calls1M, _ := runLauncherCase(t, LlamaParams{
			ModelID:  "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF",
			QuantTag: "Q8_0",
			CtxSize:  1048576,
			NGL:      99,
			Port:     8000,
		}, nil, b13549Help, "98304, 92160", 29<<30)
		if !strings.Contains(calls1M, "-np 1") || !strings.Contains(calls1M, "-c 1048576") {
			t.Errorf("1M 超高上下文必须保守 -np 1 且严格保持 -c 1048576，实际:\n%s", calls1M)
		}
	})

	t.Run("环境变量覆盖与FlashAttention关闭逃生口及旧版布尔探测兼容", func(t *testing.T) {
		// 1) 新版关闭逃生口 NEXUS_LLAMA_FLASH_ATTN=off 显式传 -fa off，且环境变量可覆写并行槽位与预算 0
		callsOff, _ := runLauncherCase(t, LlamaParams{
			ModelID:  "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF",
			QuantTag: "Q4_K_M",
			CtxSize:  16384,
			NGL:      99,
			Port:     8000,
		}, map[string]string{
			"NEXUS_LLAMA_PARALLEL":         "4",
			"NEXUS_LLAMA_FLASH_ATTN":       "off",
			"NEXUS_LLAMA_REASONING_FORMAT": "deepseek",
			"NEXUS_LLAMA_REASONING_BUDGET": "0",
		}, b13549Help, "98304, 92160", 16<<30)
		for _, want := range []string{"-np 4", "-fa off", "--reasoning-format deepseek", "--reasoning-budget 0"} {
			if !strings.Contains(callsOff, want) {
				t.Errorf("环境变量覆盖场景缺少 %q，实际:\n%s", want, callsOff)
			}
		}

		// 2) 旧版无参布尔 -fa：默认仅追加 -fa（不带位置参数 on），且不支持 --reasoning-budget 时安全跳过
		budget := 128
		callsLegacy, _ := runLauncherCase(t, LlamaParams{
			ModelID:         "org/model-gguf",
			QuantTag:        "Q4_K_M",
			CtxSize:         8192,
			NGL:             99,
			Port:            8000,
			ReasoningBudget: &budget,
			ReasoningEffort: "low",
		}, nil, legacyBoolFAHelp, "24000, 20000", 8<<30)
		if !strings.Contains(callsLegacy, " -fa ") && !strings.HasSuffix(strings.TrimSpace(callsLegacy), " -fa") {
			t.Errorf("旧版布尔 --flash-attn 应仅追加无参 -fa，实际:\n%s", callsLegacy)
		}
		if strings.Contains(callsLegacy, "-fa on") {
			t.Errorf("旧版无参布尔 --flash-attn 不得附加位置参数 on，实际:\n%s", callsLegacy)
		}
		if strings.Contains(callsLegacy, "--reasoning-budget") || strings.Contains(callsLegacy, "--reasoning-effort") || strings.Contains(callsLegacy, "--slots") {
			t.Errorf("旧版 --help 不支持思考预算、思考强度或 --slots 旗标时必须跳过，实际:\n%s", callsLegacy)
		}

		// 3) 旧版无参布尔 -fa 配合逃生口 off 时彻底省略 -fa
		callsLegacyOff, _ := runLauncherCase(t, LlamaParams{
			ModelID:   "org/model-gguf",
			QuantTag:  "Q4_K_M",
			CtxSize:   8192,
			NGL:       99,
			Port:      8000,
			FlashAttn: "off",
		}, nil, legacyBoolFAHelp, "24000, 20000", 8<<30)
		if strings.Contains(callsLegacyOff, " -fa") {
			t.Errorf("旧版无参布尔关闭逃生口 off 时不得传 -fa，实际:\n%s", callsLegacyOff)
		}
	})

	t.Run("非法新增参数与注入字符均被RenderLlamaLauncher严格拦截", func(t *testing.T) {
		badNegBudget := -2
		badHugeBudget := 999999
		badCases := []struct {
			name string
			p    LlamaParams
		}{
			{"并行槽位越上界", LlamaParams{ModelID: "org/m", Port: 8000, ParallelSlots: 32}},
			{"并行槽位负数", LlamaParams{ModelID: "org/m", Port: 8000, ParallelSlots: -1}},
			{"FlashAttn注入", LlamaParams{ModelID: "org/m", Port: 8000, FlashAttn: "on;id"}},
			{"ReasoningFormat非法值", LlamaParams{ModelID: "org/m", Port: 8000, ReasoningFormat: "auto$(id)"}},
			{"ReasoningEffort非法值", LlamaParams{ModelID: "org/m", Port: 8000, ReasoningEffort: "turbo"}},
			{"ReasoningBudget低于下界", LlamaParams{ModelID: "org/m", Port: 8000, ReasoningBudget: &badNegBudget}},
			{"ReasoningBudget超上界", LlamaParams{ModelID: "org/m", Port: 8000, ReasoningBudget: &badHugeBudget}},
		}
		for _, tc := range badCases {
			if _, err := RenderLlamaLauncher(tc.p); err == nil {
				t.Errorf("用例 %s 预期报错拦截，但渲染却放行", tc.name)
			}
		}
	})
}

func TestS68HealthProbeSemanticCheckDetectsZombieNodesAndDashCompat(t *testing.T) {
	py := requirePythonForTest(t)
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("缺少 curl")
	}

	const model = "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF"
	const modelsJSON = `{"data":[{"id":"AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF"}]}`

	type scenario struct {
		name           string
		engine         string
		enableSemantic bool
		slotsStatus    int
		slotsJSON      string
		metricsBody    string
		chatStatus     int
		chatBody       string
		wantPrefix     string
		wantChatCalls  int32
		wantMaxTokens  int
	}

	cases := []scenario{
		{
			name:           "健康llama节点语义探活通过",
			engine:         "llama-server",
			enableSemantic: true,
			slotsJSON:      `[{"id":0,"is_processing":false}]`,
			chatStatus:     200,
			chatBody:       `{"choices":[{"message":{"role":"assistant","content":"OK"},"logprobs":{"content":[{"token":"OK","logprob":-0.12}]}}]}`,
			wantPrefix:     "__NEXUS_SEMANTIC__:ok,200",
			wantChatCalls:  1,
			wantMaxTokens:  16,
		},
		{
			name:           "思考模型仅返回有效reasoning_content时认可通过不误判empty_output",
			engine:         "llama-server",
			enableSemantic: true,
			slotsJSON:      `[{"id":0,"is_processing":false}]`,
			chatStatus:     200,
			chatBody:       `{"choices":[{"message":{"role":"assistant","content":"\n","reasoning_content":"用户要求回复OK"},"logprobs":{"content":[{"token":"用","logprob":-0.25}]}}]}`,
			wantPrefix:     "__NEXUS_SEMANTIC__:ok,200",
			wantChatCalls:  1,
			wantMaxTokens:  16,
		},
		{
			name:           "peg-native_500僵尸节点被语义探活精准识破",
			engine:         "llama-server",
			enableSemantic: true,
			slotsJSON:      `[{"id":0,"is_processing":false}]`,
			chatStatus:     500,
			chatBody:       `{"error":{"code":500,"message":"The model produced output that does not match the expected peg-native format","type":"server_error"}}`,
			wantPrefix:     "__NEXUS_SEMANTIC__:fail,peg_native_500,",
			wantChatCalls:  1,
		},
		{
			name:           "HTTP500含NaN_logits清晰分类为nan_collapse与一般http_500区分",
			engine:         "llama-server",
			enableSemantic: true,
			slotsJSON:      `[{"id":0,"is_processing":false}]`,
			chatStatus:     500,
			chatBody:       `{"error":{"code":500,"message":"sampling failed: NaN logits detected"}}`,
			wantPrefix:     "__NEXUS_SEMANTIC__:fail,nan_collapse,",
			wantChatCalls:  1,
		},
		{
			name:           "一般瞬时HTTP500归类为http_500交由上层耐受机制处理",
			engine:         "llama-server",
			enableSemantic: true,
			slotsJSON:      `[{"id":0,"is_processing":false}]`,
			chatStatus:     500,
			chatBody:       `{"error":{"code":500,"message":"temporary internal queue glitch"}}`,
			wantPrefix:     "__NEXUS_SEMANTIC__:fail,http_500,",
			wantChatCalls:  1,
		},
		{
			name:           "全NaN对数概率崩塌僵尸节点被精准识破",
			engine:         "llama-server",
			enableSemantic: true,
			slotsJSON:      `[{"id":0,"is_processing":false}]`,
			chatStatus:     200,
			chatBody:       `{"choices":[{"message":{"role":"assistant","content":"RRRRRR"},"logprobs":{"content":[{"token":"R","logprob":null},{"token":"R","logprob":null}]}}]}`,
			wantPrefix:     "__NEXUS_SEMANTIC__:fail,nan_logits,",
			wantChatCalls:  1,
		},
		{
			name:           "空输出崩塌节点被精准识破",
			engine:         "llama-server",
			enableSemantic: true,
			slotsJSON:      `[{"id":0,"is_processing":false}]`,
			chatStatus:     200,
			chatBody:       `{"choices":[{"message":{"role":"assistant","content":"","reasoning_content":""}}]}`,
			wantPrefix:     "__NEXUS_SEMANTIC__:fail,empty_output,",
			wantChatCalls:  1,
		},
		{
			name:           "单标点垃圾重复崩塌被识破",
			engine:         "llama-server",
			enableSemantic: true,
			slotsJSON:      `[{"id":0,"is_processing":false}]`,
			chatStatus:     200,
			chatBody:       `{"choices":[{"message":{"role":"assistant","content":"::::::"}}]}`,
			wantPrefix:     "__NEXUS_SEMANTIC__:fail,degenerate_repeat,",
			wantChatCalls:  1,
		},
		{
			name:           "业务繁忙全部槽位占满时自动礼让跳过不干扰业务",
			engine:         "llama-server",
			enableSemantic: true,
			slotsJSON:      `[{"id":0,"is_processing":true},{"id":1,"is_processing":true}]`,
			chatStatus:     200,
			chatBody:       `{"choices":[{"message":{"content":"OK"}}]}`,
			wantPrefix:     "__NEXUS_SEMANTIC__:skip,busy",
			wantChatCalls:  0,
		},
		{
			name:           "slots返回501但metrics显示有在途请求时兜底判忙礼让跳过",
			engine:         "llama-server",
			enableSemantic: true,
			slotsStatus:    501,
			slotsJSON:      `{"error":{"message":"slots endpoint disabled"}}`,
			metricsBody:    "llamacpp:requests_processing 1\nllamacpp:tokens_predicted_total 10\nllamacpp:tokens_predicted_seconds_total 0.5\n",
			chatStatus:     200,
			chatBody:       `{"choices":[{"message":{"content":"OK"}}]}`,
			wantPrefix:     "__NEXUS_SEMANTIC__:skip,busy",
			wantChatCalls:  0,
		},
		{
			name:           "slots返回501且metrics缺失在途指标时保守礼让跳过绝不盲撞忙槽",
			engine:         "llama-server",
			enableSemantic: true,
			slotsStatus:    501,
			slotsJSON:      `{"error":{"message":"slots endpoint disabled"}}`,
			metricsBody:    "llamacpp:tokens_predicted_total 10\nllamacpp:tokens_predicted_seconds_total 0.5\n",
			chatStatus:     200,
			chatBody:       `{"choices":[{"message":{"content":"OK"}}]}`,
			wantPrefix:     "__NEXUS_SEMANTIC__:skip,busy",
			wantChatCalls:  0,
		},
		{
			name:           "slots返回501但metrics证实0在途空闲时放行语义探活",
			engine:         "llama-server",
			enableSemantic: true,
			slotsStatus:    501,
			slotsJSON:      `{"error":{"message":"slots endpoint disabled"}}`,
			metricsBody:    "llamacpp:requests_processing 0\nllamacpp:requests_deferred 0\nllamacpp:tokens_predicted_total 10\nllamacpp:tokens_predicted_seconds_total 0.5\n",
			chatStatus:     200,
			chatBody:       `{"choices":[{"message":{"role":"assistant","content":"OK"},"logprobs":{"content":[{"token":"OK","logprob":-0.1}]}}]}`,
			wantPrefix:     "__NEXUS_SEMANTIC__:ok,200",
			wantChatCalls:  1,
			wantMaxTokens:  16,
		},
		{
			name:           "非llama引擎与未开启语义探活时零副作用不发推理请求",
			engine:         "vllm",
			enableSemantic: true,
			slotsJSON:      `[]`,
			chatStatus:     500,
			chatBody:       `{"error":"should not be called"}`,
			wantPrefix:     "",
			wantChatCalls:  0,
		},
		{
			name:           "显式关闭SemanticProbe时不发推理请求",
			engine:         "llama-server",
			enableSemantic: false,
			slotsJSON:      `[{"id":0,"is_processing":false}]`,
			chatStatus:     500,
			chatBody:       `{"error":"should not be called"}`,
			wantPrefix:     "",
			wantChatCalls:  0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var chatCalls atomic.Int32
			var capturedBody string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/metrics":
					w.Header().Set("Content-Type", "text/plain; version=0.0.4")
					body := tc.metricsBody
					if body == "" {
						body = "llamacpp:tokens_predicted_total 10\nllamacpp:tokens_predicted_seconds_total 0.5\n"
					}
					_, _ = fmt.Fprint(w, body)
				case "/slots":
					w.Header().Set("Content-Type", "application/json")
					if tc.slotsStatus > 0 {
						w.WriteHeader(tc.slotsStatus)
					}
					_, _ = fmt.Fprint(w, tc.slotsJSON)
				case "/v1/chat/completions":
					chatCalls.Add(1)
					raw, _ := io.ReadAll(r.Body)
					capturedBody = string(raw)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.chatStatus)
					_, _ = fmt.Fprint(w, tc.chatBody)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			respFile := filepath.Join(t.TempDir(), "models.json")
			if err := os.WriteFile(respFile, []byte(modelsJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			semVal := "0"
			if tc.enableSemantic {
				semVal = "1"
			}
			cmd := exec.Command(py, "-X", "utf8", "-c", mustReadAsset("model_speed_probe.py"))
			cmd.Env = append(os.Environ(),
				"NEXUS_RESP_FILE="+respFile,
				"NEXUS_SPEED_MODEL="+base64.StdEncoding.EncodeToString([]byte(model)),
				"NEXUS_SPEED_ENGINE="+tc.engine,
				"NEXUS_SPEED_PORT="+strings.TrimPrefix(srv.URL, "http://127.0.0.1:"),
				"NEXUS_SEMANTIC_PROBE="+semVal,
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("执行 model_speed_probe.py 失败: %v\n%s", err, string(out))
			}
			got := string(out)
			if chatCalls.Load() != tc.wantChatCalls {
				t.Errorf("推理探活调用次数期望 %d，实际 %d；输出:\n%s", tc.wantChatCalls, chatCalls.Load(), got)
			}
			if tc.wantMaxTokens > 0 && !strings.Contains(capturedBody, fmt.Sprintf(`"max_tokens": %d`, tc.wantMaxTokens)) && !strings.Contains(capturedBody, fmt.Sprintf(`"max_tokens":%d`, tc.wantMaxTokens)) {
				t.Errorf("探活请求体 max_tokens 期望 %d，实际请求体：%s", tc.wantMaxTokens, capturedBody)
			}
			if tc.wantPrefix == "" {
				if strings.Contains(got, "__NEXUS_SEMANTIC__:") {
					t.Errorf("非目标场景不应输出 __NEXUS_SEMANTIC__ 标记，实际:\n%s", got)
				}
			} else if !strings.Contains(got, tc.wantPrefix) {
				t.Errorf("预期输出包含 %q，实际:\n%s", tc.wantPrefix, got)
			}
		})
	}

	// 验证 RenderHealthProbe 正确透传 SemanticProbe 并在 Linux 上完整通过 POSIX dash -n 与 dash -s 实跑。
	t.Run("RenderHealthProbe透传语义探活并通过POSIX_dash实跑", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v1/models":
				_, _ = fmt.Fprint(w, modelsJSON)
			case "/slots":
				_, _ = fmt.Fprint(w, `[{"id":0,"is_processing":false}]`)
			case "/v1/chat/completions":
				w.WriteHeader(500)
				_, _ = fmt.Fprint(w, `{"error":{"code":500,"message":"The model produced output that does not match the expected peg-native format"}}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		var port int
		_, _ = fmt.Sscanf(strings.TrimPrefix(srv.URL, "http://127.0.0.1:"), "%d", &port)
		probe, err := RenderHealthProbe(HealthProbeParams{
			Port:            port,
			HealthPath:      "/v1/models",
			ExpectedLogFile: fmt.Sprintf("nexus_gguf_%d.log", port),
			SpeedEngine:     "llama-server",
			SpeedModel:      model,
			SemanticProbe:   true,
		})
		if err != nil {
			t.Fatalf("渲染带语义探活的 health_probe.sh 失败: %v", err)
		}
		if !strings.Contains(probe, "NEXUS_SEMANTIC_PROBE='1'") {
			t.Fatalf("开启 SemanticProbe 时应渲染 NEXUS_SEMANTIC_PROBE='1'")
		}
		if runtime.GOOS != "linux" {
			return
		}
		dashBin, err := exec.LookPath("dash")
		if err != nil {
			t.Skip("Linux 环境缺少 dash")
		}
		chk := exec.Command(dashBin, "-n")
		chk.Stdin = strings.NewReader(probe)
		if out, cErr := chk.CombinedOutput(); cErr != nil {
			t.Fatalf("health_probe.sh 未通过 dash -n: %v\n%s", cErr, string(out))
		}
		tmpDir := t.TempDir()
		runDir := filepath.Join(tmpDir, "run")
		_ = os.MkdirAll(runDir, 0o700)
		harness := fmt.Sprintf("export HOME=%q\nexport NEXUS_RUN_DIR=%q\n", tmpDir, runDir) + probe
		runCmd := exec.Command(dashBin, "-s")
		runCmd.Dir = tmpDir
		runCmd.Stdin = strings.NewReader(harness)
		out, rErr := runCmd.CombinedOutput()
		got := string(out)
		if rErr != nil {
			t.Fatalf("真实 dash -s 运行 health_probe.sh 失败: %v\n%s", rErr, got)
		}
		if !strings.Contains(got, "__NEXUS_HTTP__:200") || !strings.Contains(got, "__NEXUS_SEMANTIC__:fail,peg_native_500,") {
			t.Fatalf("dash -s 下语义探活未正确检出 peg-native 500 僵尸节点，实际输出:\n%s", got)
		}
		// 确认语义标记严格出现在 __NEXUS_LOG_START__ 之前，防止日志段伪造。
		if strings.Index(got, "__NEXUS_SEMANTIC__:") > strings.Index(got, "__NEXUS_LOG_START__") {
			t.Fatalf("__NEXUS_SEMANTIC__ 必须位于 __NEXUS_LOG_START__ 之前:\n%s", got)
		}
	})
}

func TestS68AssetLineLimitsPureLFAndEmbeddedPythonAST(t *testing.T) {
	assets, err := AllAssets()
	if err != nil {
		t.Fatalf("读取内嵌资产失败: %v", err)
	}
	for _, name := range []string{"llama_launcher.sh", "health_probe.sh", "vllm_launcher.sh", "model_speed_probe.py"} {
		raw, ok := assets[name]
		if !ok {
			t.Fatalf("缺少资产 %s", name)
		}
		if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
			t.Errorf("资产 %s 含 UTF-8 BOM", name)
		}
		if bytes.Contains(raw, []byte("\r")) {
			t.Errorf("资产 %s 含非法 CR 字节", name)
		}
		if lines := bytes.Count(raw, []byte("\n")); lines > 500 {
			t.Errorf("资产 %s 行数 %d 超过 500 行红线", name, lines)
		}
	}

	py := requirePythonForTest(t)
	cmd := exec.Command(py, "-X", "utf8", "-c", "import ast, sys; ast.parse(sys.stdin.read())")
	cmd.Stdin = bytes.NewReader(assets["model_speed_probe.py"])
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("model_speed_probe.py AST 语法检查失败: %v\n%s", err, string(out))
	}
}
