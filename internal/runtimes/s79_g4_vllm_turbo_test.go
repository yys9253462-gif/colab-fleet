package runtimes

import (
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestS79G4BlackwellVLLMTurboArgsAndCapabilityGuards 实证验证 vLLM G4 Blackwell 加速底座与 S80 真机排雷修复：
// 1. 参数白名单校验（kv_cache_dtype / spec_mode / spec_draft_n_max / flashinfer_autotune / max_num_seqs / moe_backend）；
// 2. 两款 Qwen4 NVFP4 仓自动启用真机实测一致的 acfb8b5f 验签兼容分词器（无需 --trust-remote-code）；
// 3. 真实 Bash + Python 阶段 E 执行：验证 --max-num-seqs 安全默认 64 与显式覆写、vLLM 0.36 --attention-config 下仍注 indexer_kv_dtype=fp8、
//    权重缺失 mtp.* 时自动跳过 MTP、--moe-backend b12x 透传并避开未量化 MTP、Qwen3-Coder 默认不挂 qwen3 思考解析器；
// 4. 真实 Python 执行 vllm_gpu_capability.py 验证 NVFP4/FP8 KV 缓存跨架构硬件守卫。
func TestS79G4BlackwellVLLMTurboArgsAndCapabilityGuards(t *testing.T) {
	// 1. 参数校验：合法参数渲染通过，非法参数硬拦截
	if _, err := RenderVLLMLauncher(VLLMParams{ModelID: "org/m", KVCacheDtype: "int2"}); err == nil {
		t.Fatal("非法 kv_cache_dtype 应被拒绝")
	}
	if _, err := RenderVLLMLauncher(VLLMParams{ModelID: "org/m", SpecMode: "eagle99"}); err == nil {
		t.Fatal("非法 spec_mode 应被拒绝")
	}
	if _, err := RenderVLLMLauncher(VLLMParams{ModelID: "org/m", SpecMode: "mtp", SpecDraftNMax: 9}); err == nil {
		t.Fatal("越界 spec_draft_n_max 应被拒绝")
	}
	if _, err := RenderVLLMLauncher(VLLMParams{ModelID: "org/m", FlashInferAutotune: "turbo"}); err == nil {
		t.Fatal("非法 flashinfer_autotune 应被拒绝")
	}
	if _, err := RenderVLLMLauncher(VLLMParams{ModelID: "org/m", MaxNumSeqs: 2048}); err == nil {
		t.Fatal("越界 max_num_seqs 应被拒绝")
	}
	if _, err := RenderVLLMLauncher(VLLMParams{ModelID: "org/m", MoEBackend: "bad;rm"}); err == nil {
		t.Fatal("非法 moe_backend 应被拒绝")
	}

	// 2. Qwen4 NVFP4 两仓必须自动接入实测一致的 acfb8b5f 验签 tokenizer-compat 且不注入 --trust-remote-code
	for _, tc := range []struct {
		repo string
		rev  string
	}{
		{Qwen4NVFP4Model, Qwen4NVFP4Revision},
		{Qwen4AbliteratedNVFP4Model, Qwen4AbliteratedNVFP4Revision},
	} {
		s, err := RenderVLLMLauncher(VLLMParams{
			ModelID:            tc.repo,
			Port:               8000,
			MaxModelLen:        204800,
			SelectedQuant:      "nvfp4",
			KVCacheDtype:       "fp8",
			SpecMode:           "mtp",
			SpecDraftNMax:      2,
			FlashInferAutotune: "max_throughput",
			MaxNumSeqs:         64,
		})
		if err != nil {
			t.Fatalf("渲染 %s 启动脚本失败: %v", tc.repo, err)
		}
		if !strings.Contains(s, tc.rev) || !strings.Contains(s, qwen4TokJSONSHAv1) || !strings.Contains(s, "--tokenizer-mode hf") {
			t.Errorf("%s 未启用已验签的兼容分词器（预期摘要 %s）", tc.repo, qwen4TokJSONSHAv1)
		}
		if strings.Contains(s, "--trust-remote-code") {
			t.Errorf("%s 不应默认开启 --trust-remote-code", tc.repo)
		}
		if strings.Contains(s, "--quantization nvfp4") {
			t.Errorf("原生 -NVFP4 仓库 %s 不应强塞 --quantization 参数", tc.repo)
		}
	}

	bashBin := findBashBinary()
	pyBin := findPythonBinary()
	if bashBin == "" || pyBin == "" {
		t.Skip("本机缺少 Bash 或 Python 解释器，跳过真实脚本实跑子项")
	}

	// 3. 构造伪 vllm 0.36（help 仅打印 --attention-config 而不展平 indexer_kv_dtype，支持 --max-num-seqs 与 --moe-backend）
	tmpDir := t.TempDir()
	fakeSite := filepath.Join(tmpDir, "site")
	for _, d := range []string{
		filepath.Join(fakeSite, "vllm", "reasoning"),
		filepath.Join(fakeSite, "vllm", "tool_parsers"),
		filepath.Join(fakeSite, "vllm", "entrypoints", "openai"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile := func(path, content string) {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(filepath.Join(fakeSite, "vllm", "__init__.py"), "\n")
	writeFile(filepath.Join(fakeSite, "vllm", "reasoning", "__init__.py"), "class ReasoningParserManager:\n    @staticmethod\n    def list_registered(): return ['qwen4', 'qwen3', 'deepseek_r1']\n    @staticmethod\n    def get_reasoning_parser(n): return object\n")
	writeFile(filepath.Join(fakeSite, "vllm", "tool_parsers", "__init__.py"), "class ToolParserManager:\n    @staticmethod\n    def list_registered(): return ['qwen4', 'qwen3_coder', 'hermes']\n    @staticmethod\n    def get_tool_parser(n): return object\n")
	writeFile(filepath.Join(fakeSite, "vllm", "entrypoints", "__init__.py"), "\n")
	writeFile(filepath.Join(fakeSite, "vllm", "entrypoints", "openai", "__init__.py"), "\n")
	writeFile(filepath.Join(fakeSite, "vllm", "entrypoints", "openai", "api_server.py"),
		"import sys\nif '--help' in sys.argv:\n    print('--allowed-media-domains --reasoning-parser --enable-auto-tool-choice --tool-call-parser --enable-prefix-caching --disable-flashinfer-autotune --kv-cache-dtype --attention-config --max-num-seqs --moe-backend --speculative-config')\n")

	mtpModelDir := filepath.Join(tmpDir, "qwen4-mtp-model")
	droppedMtpDir := filepath.Join(tmpDir, "qwen36-dropped-mtp")
	noMtpModelDir := filepath.Join(tmpDir, "gemma4-no-mtp")
	coderDir := filepath.Join(tmpDir, "qwen3-coder-next-nvfp4")
	for _, d := range []string{mtpModelDir, droppedMtpDir, noMtpModelDir, coderDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(filepath.Join(mtpModelDir, "config.json"), `{"text_config":{"mtp_num_hidden_layers":1}}`)
	writeFile(filepath.Join(mtpModelDir, "model.safetensors.index.json"), `{"weight_map":{"model.embed.weight":"01","mtp.layers.0.weight":"01"}}`)
	// 模拟量化工具丢弃 mtp.* 权重但 config.json 仍留着 1（如 AEON-7 Qwen3.6 Heretic）
	writeFile(filepath.Join(droppedMtpDir, "config.json"), `{"text_config":{"num_nextn_predict_layers":1}}`)
	stHdr := []byte(`{"model.layers.0.weight":{"dtype":"BF16","shape":[1],"data_offsets":[0,2]}}`)
	stBuf := make([]byte, 8+len(stHdr)+2)
	binary.LittleEndian.PutUint64(stBuf[:8], uint64(len(stHdr)))
	copy(stBuf[8:], stHdr)
	if err := os.WriteFile(filepath.Join(droppedMtpDir, "model.safetensors"), stBuf, 0o644); err != nil {
		t.Fatal(err)
	}
	writeFile(filepath.Join(noMtpModelDir, "config.json"), `{"text_config":{"num_hidden_layers":60}}`)
	writeFile(filepath.Join(coderDir, "config.json"), `{"model_type":"qwen3_next"}`)

	script, err := RenderVLLMLauncher(VLLMParams{
		ModelID:            "RadixArk/Qwen4-35B-A3B-NVFP4",
		Port:               8000,
		MaxModelLen:        131072,
		KVCacheDtype:       "nvfp4",
		SpecMode:           "mtp",
		SpecDraftNMax:      3,
		FlashInferAutotune: "max_throughput",
		MaxNumSeqs:         32,
		MoEBackend:         "b12x",
	})
	if err != nil {
		t.Fatal(err)
	}
	sIdx := strings.Index(script, "# 阶段 E：")
	eIdx := strings.Index(script, `NEXUS_VLLM_TRUST_ARGS=`)
	if sIdx < 0 || eIdx <= sIdx {
		t.Fatal("未定位到阶段 E")
	}
	stageE := script[sIdx:eIdx]

	runStageE := func(modelDir, kvDtype, specMode, specN, autotune, quantFlags, maxSeqs, moeBackend string) string {
		runDir := t.TempDir()
		body := strings.Join([]string{
			"set -e",
			`python3() { "` + filepath.ToSlash(pyBin) + `" "$@"; }`,
			`export PYTHONPATH="` + filepath.ToSlash(fakeSite) + `"`,
			`export NEXUS_RUN_DIR="` + filepath.ToSlash(runDir) + `"`,
			`export NEXUS_CHECK_MODEL_ID="` + filepath.ToSlash(modelDir) + `"`,
			`export NEXUS_VLLM_PORT="8000"`,
			`export NEXUS_VLLM_QUANT_FLAGS="` + quantFlags + `"`,
			`export NEXUS_VLLM_KV_DTYPE="` + kvDtype + `"`,
			`export NEXUS_VLLM_SPEC_MODE="` + specMode + `"`,
			`export NEXUS_VLLM_SPEC_N="` + specN + `"`,
			`export NEXUS_VLLM_AUTOTUNE="` + autotune + `"`,
			`export NEXUS_VLLM_MAX_NUM_SEQS="` + maxSeqs + `"`,
			`export NEXUS_VLLM_MOE_BACKEND="` + moeBackend + `"`,
			`NEXUS_VLLM_PARSER_ARGS=""`,
			stageE,
			`printf 'PARSER=<%s>\n' "$NEXUS_VLLM_PARSER_ARGS"`,
			`printf 'SPEC=<%s>\n' "${NEXUS_VLLM_SPEC_ARGS[*]}"`,
		}, "\n") + "\n"
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Stdin = strings.NewReader(body)
		out, runErr := cmd.CombinedOutput()
		if runErr != nil {
			t.Fatalf("执行阶段 E 失败: %v\n%s", runErr, string(out))
		}
		return string(out)
	}

	// 3a. 含真 MTP 权重的 Qwen4：即便 help 仅列出 --attention-config 也必须注入 indexer_kv_dtype=fp8，并默认 --max-num-seqs 64
	out1 := runStageE(mtpModelDir, "nvfp4", "mtp", "3", "max_throughput", "", "", "")
	if !strings.Contains(out1, "--kv-cache-dtype nvfp4") || !strings.Contains(out1, "--attention-config.indexer_kv_dtype fp8") {
		t.Errorf("Qwen4 nvfp4 KV 缺失 indexer_kv_dtype=fp8:\n%s", out1)
	}
	if !strings.Contains(out1, "--max-num-seqs 64") {
		t.Errorf("未指定 max_num_seqs 时必须默认注入安全值 64 防 Mamba 超块:\n%s", out1)
	}
	if strings.Contains(out1, "--disable-flashinfer-autotune") {
		t.Errorf("max_throughput 模式不应注入 --disable-flashinfer-autotune:\n%s", out1)
	}
	if !strings.Contains(out1, `SPEC=<--speculative-config {"method":"mtp","num_speculative_tokens":3}>`) {
		t.Errorf("含真实 MTP 权重的模型应正确输出投机配置:\n%s", out1)
	}

	// 3b. config 声明 MTP 但 safetensors 实际不含 mtp.* 权重时，必须自动跳过 MTP 防崩溃
	outDropped := runStageE(droppedMtpDir, "fp8", "mtp", "2", "fast_start", "", "32", "")
	if !strings.Contains(outDropped, "--max-num-seqs 32") || !strings.Contains(outDropped, "SPEC=<>") {
		t.Errorf("权重缺失 mtp.* 时必须跳过投机且尊重显式 max_num_seqs=32:\n%s", outDropped)
	}

	// 3c. 启用 Blackwell b12x 后端时必须透传 --moe-backend b12x 并自动跳过 MTP 防未量化层冲突
	outB12x := runStageE(mtpModelDir, "fp8", "mtp", "2", "fast_start", "", "64", "b12x")
	if !strings.Contains(outB12x, "--moe-backend b12x") || !strings.Contains(outB12x, "SPEC=<>") {
		t.Errorf("b12x 后端透传或自动避开 MTP 异常:\n%s", outB12x)
	}

	// 3d. Qwen3-Coder 非思考模型不得自动挂 --reasoning-parser qwen3，防止正文被误分流
	outCoder := runStageE(coderDir, "fp8", "off", "", "fast_start", "", "64", "")
	if strings.Contains(outCoder, "--reasoning-parser") || !strings.Contains(outCoder, "--tool-call-parser qwen3_coder") {
		t.Errorf("Qwen3-Coder 不应自动挂载思考解析器且应保留 qwen3_coder 工具解析:\n%s", outCoder)
	}

	// 3e. 不含 MTP 层的模型与已有 --kv-cache-dtype 防重
	out2 := runStageE(noMtpModelDir, "fp8", "mtp", "2", "fast_start", "", "", "")
	if !strings.Contains(out2, "--kv-cache-dtype fp8") || !strings.Contains(out2, "--disable-flashinfer-autotune") || !strings.Contains(out2, "SPEC=<>") {
		t.Errorf("fp8 + fast_start + no-mtp 参数异常:\n%s", out2)
	}
	out3 := runStageE(mtpModelDir, "fp8", "off", "", "fast_start", "--kv-cache-dtype nvfp4", "", "")
	if strings.Contains(out3, "--kv-cache-dtype fp8") || !strings.Contains(out3, "SPEC=<>") {
		t.Errorf("已有 --kv-cache-dtype 或 spec=off 时不得重复注入:\n%s", out3)
	}

	// 4. 真实 Python 验证 vllm_gpu_capability.py 硬件架构守卫
	capPy := mustReadAsset("vllm_gpu_capability.py")
	runCap := func(major, minor int, kv string) int {
		mockSite := t.TempDir()
		writeFile(filepath.Join(mockSite, "torch.py"),
			fmt.Sprintf("class cuda:\n    @staticmethod\n    def is_available(): return True\n    @staticmethod\n    def get_device_capability(i): return (%d, %d)\n", major, minor))
		cmd := exec.Command(pyBin, "-B", "-c", capPy)
		cmd.Env = append(os.Environ(), "PYTHONPATH="+mockSite, "NEXUS_VLLM_KV_DTYPE="+kv, "NEXUS_VLLM_SELECTED_QUANT=bf16")
		if err := cmd.Run(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return ee.ExitCode()
			}
			t.Fatalf("执行能力检查异常: %v", err)
		}
		return 0
	}
	if rc := runCap(12, 0, "nvfp4"); rc != 0 {
		t.Errorf("SM120 G4 应放行 nvfp4 KV，实际 rc=%d", rc)
	}
	if rc := runCap(8, 9, "nvfp4"); rc != 21 {
		t.Errorf("SM89 L4 必须以退出码 21 拦截 nvfp4 KV，实际 rc=%d", rc)
	}
	if rc := runCap(7, 5, "fp8"); rc != 21 {
		t.Errorf("SM75 T4 必须以退出码 21 拦截 fp8 KV，实际 rc=%d", rc)
	}
	if rc := runCap(8, 9, "fp8"); rc != 0 {
		t.Errorf("SM89 L4 应放行 fp8 KV，实际 rc=%d", rc)
	}
}
