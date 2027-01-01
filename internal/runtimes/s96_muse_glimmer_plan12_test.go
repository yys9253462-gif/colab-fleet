package runtimes

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestS96MuseGlimmerBasaltAndVLLMDFlash 验证方案 1（Muse Glimmer 1.5 Basalt 单包）与方案 2（vLLM 官方 DFlash-2）运行时渲染、
// 白名单防注入、Basalt 配置 JSON 去 ple-io/改 spec=16、STQ 选包逻辑及 vLLM 探针能力降级。
func TestS96MuseGlimmerBasaltAndVLLMDFlash(t *testing.T) {
	// 1. Basalt Muse Glimmer 1.5：允许 NVFP4 / STQ-*BPW，强制剥离 ple-io，仅允许 dflash2/off
	glimmerScript, err := RenderBasaltLauncher(BasaltParams{
		ModelID:         "nokeepai/Muse-Glimmer-1.5-30B-Unbound-Basalt",
		Variant:         "STQ-3.50BPW",
		Port:            8000,
		CtxSize:         131072,
		KVCacheType:     "int8",
		PLEIO:           "ram", // 传入旧值时应被 Muse Glimmer 家族安全清空
		Drafter:         "dflash2",
		VisionMode:      "dynamic",
		MaxRunning:      4,
		EstimatedDiskGB: 17,
	})
	if err != nil {
		t.Fatalf("渲染 Muse Glimmer Basalt 启动脚本失败: %v", err)
	}
	if !strings.Contains(glimmerScript, `export NEXUS_BASALT_VARIANT="STQ-3.50BPW"`) {
		t.Fatalf("脚本未正确导出 STQ-3.50BPW 档位")
	}
	if !strings.Contains(glimmerScript, `export NEXUS_BASALT_PLE_IO=""`) {
		t.Fatalf("Muse Glimmer 稠密模型必须将 NEXUS_BASALT_PLE_IO 置空，防写入不被接受的 ple-io")
	}
	if !strings.Contains(glimmerScript, `export NEXUS_BASALT_VISION="dynamic"`) {
		t.Fatalf("脚本应正确导出 dynamic 视觉模式")
	}

	// 反向拦截：Muse Glimmer 不允许 dmtp/mtp
	if _, err := RenderBasaltLauncher(BasaltParams{
		ModelID: "jesdga/Muse-Glimmer-1.5-Basalt",
		Variant: "NVFP4",
		Drafter: "dmtp",
	}); err == nil {
		t.Fatalf("Muse Glimmer Basalt 传入 dmtp 必须被白名单拦截")
	}

	// 2. vLLM 官方 DFlash-2：自动匹配 NVFP4 与 BF16 双助手仓库 + 安全白名单拦截
	nvfp4Script, err := RenderVLLMLauncher(VLLMParams{
		ModelID:       "meta-models/Muse-Glimmer-1.5-30B-NVFP4",
		SelectedQuant: "nvfp4",
		SpecMode:      "dflash",
		SpecDraftNMax: 15,
	})
	if err != nil {
		t.Fatalf("渲染 NVFP4 + DFlash-2 启动脚本失败: %v", err)
	}
	if !strings.Contains(nvfp4Script, `NEXUS_VLLM_SPEC_MODE="dflash"`) ||
		!strings.Contains(nvfp4Script, `NEXUS_VLLM_SPEC_N="15"`) ||
		!strings.Contains(nvfp4Script, `NEXUS_VLLM_SPEC_MODEL="meta-models/Muse-Glimmer-1.5-30B-NVFP4-assistant"`) {
		t.Fatalf("NVFP4 + DFlash-2 环境变量导出不完整")
	}

	bf16Script, err := RenderVLLMLauncher(VLLMParams{
		ModelID:       "OpenUncensored/Muse-Glimmer-1.5-30B-Uncensored",
		SelectedQuant: "bf16",
		SpecMode:      "dflash",
		SpecDraftNMax: 15,
	})
	if err != nil {
		t.Fatalf("渲染无审查 BF16 + DFlash-2 启动脚本失败: %v", err)
	}
	if !strings.Contains(bf16Script, `NEXUS_VLLM_SPEC_MODEL="meta-models/Muse-Glimmer-1.5-30B-assistant"`) {
		t.Fatalf("BF16 + DFlash-2 应自动绑定 BF16 官方助手仓库")
	}

	// 反向安全拦截：未受审模型、伪造草稿仓、越界草稿词元数必须硬拒绝
	if _, err := RenderVLLMLauncher(VLLMParams{
		ModelID:  "evil-org/random-model",
		SpecMode: "dflash",
	}); err == nil {
		t.Fatalf("未受审模型开启 vLLM dflash 必须报错拦截")
	}
	if _, err := RenderVLLMLauncher(VLLMParams{
		ModelID:        "meta-models/Muse-Glimmer-1.5-30B",
		SpecMode:       "dflash",
		SpecDraftModel: "evil-org/injected-assistant",
	}); err == nil {
		t.Fatalf("伪造 SpecDraftModel 必须报错拦截")
	}
	if _, err := RenderVLLMLauncher(VLLMParams{
		ModelID:       "meta-models/Muse-Glimmer-1.5-30B",
		SpecMode:      "dflash",
		SpecDraftNMax: 17,
	}); err == nil {
		t.Fatalf("dflash spec_draft_n_max=17 超出 16 上限必须拦截")
	}
	// 默认 spec_mode=off 同时预设 spec_draft_n_max=15 时必须正常渲染，且不导出有效草稿数
	offWithDefaultN, err := RenderVLLMLauncher(VLLMParams{
		ModelID:       "meta-models/Muse-Glimmer-1.5-30B-NVFP4",
		SelectedQuant: "nvfp4",
		SpecMode:      "off",
		SpecDraftNMax: 15,
	})
	if err != nil {
		t.Fatalf("spec_mode=off 携带预设 spec_draft_n_max=15 不得误拦截: %v", err)
	}
	if !strings.Contains(offWithDefaultN, `NEXUS_VLLM_SPEC_N=""`) {
		t.Fatalf("spec_mode=off 时 NEXUS_VLLM_SPEC_N 应置空")
	}

	// 3. 真 Python 执行检验：basalt_resolver.py STQ 精确选包 + basalt_config.json 生成分支（Muse Glimmer vs Qwen4）
	pyBin := findTestPython(t)
	if pyBin == "" {
		t.Skip("本机未检测到 python3/python，跳过 Python 子进程验证")
	}
	tmpDir := t.TempDir()
	resPy := filepath.Join(tmpDir, "basalt_resolver.py")
	if err := os.WriteFile(resPy, []byte(mustReadAsset("basalt_resolver.py")), 0o600); err != nil {
		t.Fatal(err)
	}
	checkSelect := `
import importlib.util, json, sys
spec = importlib.util.spec_from_file_location("br", sys.argv[1])
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)
files = [
    "Muse-Glimmer-1.5-30B-Unbound-NVFP4.basalt",
    "Muse-Glimmer-1.5-30B-Unbound-STQ-3.50bpw-Attn4.00.basalt",
    "Muse-Glimmer-1.5-30B-Unbound-STQ-3.00bpw-Attn3.50.basalt",
    "Muse-Glimmer-1.5-30B-Unbound-STQ-2.50bpw-Attn3.00.basalt",
    "Muse-Glimmer-1.5-30B-Unbound-STQ-2.00bpw-Attn2.50.basalt",
]
sizes = {f: i * 1000 for i, f in enumerate(files, 1)}
out = {v: mod.select_basalt_pack(files, variant=v, file_sizes=sizes)[0] for v in ("NVFP4", "STQ-3.50BPW", "STQ-3.00BPW", "STQ-2.50BPW", "STQ-2.00BPW")}
print(json.dumps(out))
`
	cmd := exec.Command(pyBin, "-c", checkSelect, resPy)
	rawOut, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("执行 basalt_resolver.py STQ 选包测试失败: %v\n%s", err, rawOut)
	}
	var picked map[string]string
	if err := json.Unmarshal(rawOut, &picked); err != nil {
		t.Fatalf("解析选包结果失败: %v raw=%s", err, rawOut)
	}
	if picked["NVFP4"] != "Muse-Glimmer-1.5-30B-Unbound-NVFP4.basalt" ||
		picked["STQ-3.50BPW"] != "Muse-Glimmer-1.5-30B-Unbound-STQ-3.50bpw-Attn4.00.basalt" ||
		picked["STQ-3.00BPW"] != "Muse-Glimmer-1.5-30B-Unbound-STQ-3.00bpw-Attn3.50.basalt" {
		t.Fatalf("Basalt STQ/NVFP4 精确选包结果异常: %+v", picked)
	}

	// 验证内嵌 basalt_launcher.sh 的配置生成块：Muse Glimmer 不得写 ple-io 与 drafter，必须写 spec=16；Qwen4 仍保留 ple-io 与 drafter
	launcherRaw := mustReadAsset("basalt_launcher.sh")
	startMarker := "<<'__NEXUS_BASALT_CFG__'\n"
	endMarker := "\n__NEXUS_BASALT_CFG__"
	sIdx := strings.Index(launcherRaw, startMarker)
	eIdx := strings.Index(launcherRaw, endMarker)
	if sIdx < 0 || eIdx <= sIdx {
		t.Fatalf("未能从 basalt_launcher.sh 提取配置生成 Python 块")
	}
	cfgScript := launcherRaw[sIdx+len(startMarker) : eIdx]
	cfgPy := filepath.Join(tmpDir, "gen_cfg.py")
	if err := os.WriteFile(cfgPy, []byte(cfgScript), 0o600); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(tmpDir, "manifest.json")
	if err := os.WriteFile(manifestPath, []byte(`{"model_path":"/tmp/test.basalt"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3A. Muse Glimmer 配置生成检验
	glimmerCfgPath := filepath.Join(tmpDir, "glimmer_cfg.json")
	cmdG := exec.Command(pyBin, cfgPy, manifestPath, glimmerCfgPath)
	cmdG.Env = append(os.Environ(),
		"NEXUS_BASALT_REPO=nokeepai/Muse-Glimmer-1.5-30B-Unbound-Basalt",
		"NEXUS_BASALT_ALIAS=nokeepai/Muse-Glimmer-1.5-30B-Unbound-Basalt",
		"NEXUS_BASALT_DRAFTER=dflash2",
		"NEXUS_BASALT_VISION=dynamic",
		"NEXUS_BASALT_PLE_IO=",
		"NEXUS_BASALT_KV=int8",
		"NEXUS_BASALT_CTX=131072",
		"NEXUS_BASALT_MAX_RUNNING=4",
		"NEXUS_BASALT_PORT=8000",
	)
	if out, err := cmdG.CombinedOutput(); err != nil {
		t.Fatalf("执行 Muse Glimmer 配置生成块失败: %v\n%s", err, out)
	}
	glimmerJSON, err := os.ReadFile(glimmerCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var gDoc struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(glimmerJSON, &gDoc); err != nil || len(gDoc.Models) != 1 {
		t.Fatalf("解析 Muse Glimmer basalt_config.json 失败: %v raw=%s", err, glimmerJSON)
	}
	entryG := gDoc.Models[0]
	if _, hasPLE := entryG["ple-io"]; hasPLE {
		t.Fatalf("Muse Glimmer 配置严禁包含 ple-io 键: %+v", entryG)
	}
	if _, hasDrafter := entryG["drafter"]; hasDrafter {
		t.Fatalf("Muse Glimmer 单草稿头模型严禁包含 drafter 键: %+v", entryG)
	}
	if specVal, ok := entryG["spec"].(float64); !ok || int(specVal) != 16 {
		t.Fatalf("Muse Glimmer 开启 dflash2 时必须输出 spec=16，实际: %+v", entryG)
	}
	if entryG["vision"] != "dynamic" {
		t.Fatalf("Muse Glimmer 视觉应为 dynamic，实际: %+v", entryG["vision"])
	}

	// 3B. Qwen4-35B-A3B 回归不破坏：必须仍保留 ple-io 与 drafter
	qwenCfgPath := filepath.Join(tmpDir, "qwen_cfg.json")
	cmdQ := exec.Command(pyBin, cfgPy, manifestPath, qwenCfgPath)
	cmdQ.Env = append(os.Environ(),
		"NEXUS_BASALT_REPO=jesdga/Qwen4-35B-A3B-Basalt",
		"NEXUS_BASALT_ALIAS=jesdga/Qwen4-35B-A3B-Basalt",
		"NEXUS_BASALT_DRAFTER=dflash2",
		"NEXUS_BASALT_VISION=off",
		"NEXUS_BASALT_PLE_IO=ram",
		"NEXUS_BASALT_KV=int8",
		"NEXUS_BASALT_CTX=131072",
		"NEXUS_BASALT_MAX_RUNNING=4",
		"NEXUS_BASALT_PORT=8000",
	)
	if out, err := cmdQ.CombinedOutput(); err != nil {
		t.Fatalf("执行 Qwen4 配置生成块失败: %v\n%s", err, out)
	}
	qwenJSON, err := os.ReadFile(qwenCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var qDoc struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(qwenJSON, &qDoc); err != nil || len(qDoc.Models) != 1 {
		t.Fatalf("解析 Qwen4 basalt_config.json 失败: %v", err)
	}
	if qDoc.Models[0]["ple-io"] != "ram" || qDoc.Models[0]["drafter"] != "dflash2" {
		t.Fatalf("Qwen4-35B-A3B 既有配置契约被意外破坏: %+v", qDoc.Models[0])
	}

	// 4. 真 Python 模拟执行 vllm_parser_probe.py 验证 DFlash-2 支持时输出 JSON，不支持时优雅回退
	probePy := filepath.Join(tmpDir, "vllm_parser_probe.py")
	if err := os.WriteFile(probePy, []byte(mustReadAsset("vllm_parser_probe.py")), 0o600); err != nil {
		t.Fatal(err)
	}
	mockPkg := filepath.Join(tmpDir, "mock_vllm")
	if err := os.MkdirAll(filepath.Join(mockPkg, "vllm", "entrypoints", "openai"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, initPath := range []string{
		filepath.Join(mockPkg, "vllm", "__init__.py"),
		filepath.Join(mockPkg, "vllm", "entrypoints", "__init__.py"),
		filepath.Join(mockPkg, "vllm", "entrypoints", "openai", "__init__.py"),
	} {
		if err := os.WriteFile(initPath, []byte(""), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	apiSrv := `import os, sys
if "--help" in sys.argv:
    dflash_hint = " dflash" if os.environ.get("MOCK_HAS_DFLASH") == "1" else ""
    print("--reasoning-parser {muse_glimmer} --tool-call-parser {muse_glimmer} --enable-auto-tool-choice --enable-prefix-caching --generation-config --speculative-config" + dflash_hint)
`
	if err := os.WriteFile(filepath.Join(mockPkg, "vllm", "entrypoints", "openai", "api_server.py"), []byte(apiSrv), 0o600); err != nil {
		t.Fatal(err)
	}
	// 4A. 支持 dflash 时输出完整受审 JSON 并附 --generation-config auto
	parserOut := filepath.Join(tmpDir, "parser.args")
	specOut := filepath.Join(tmpDir, "spec.json")
	cmdP1 := exec.Command(pyBin, probePy)
	cmdP1.Env = append(os.Environ(),
		"PYTHONPATH="+mockPkg,
		"MOCK_HAS_DFLASH=1",
		"NEXUS_CHECK_MODEL_ID=meta-models/Muse-Glimmer-1.5-30B-NVFP4",
		"NEXUS_VLLM_TOOL_PARSER=muse_glimmer",
		"NEXUS_VLLM_REASONING_PARSER=muse_glimmer",
		"NEXUS_VLLM_SPEC_MODE=dflash",
		"NEXUS_VLLM_SPEC_N=15",
		"NEXUS_VLLM_SPEC_MODEL=meta-models/Muse-Glimmer-1.5-30B-NVFP4-assistant",
		"NEXUS_VLLM_PARSER_OUT="+parserOut,
		"NEXUS_VLLM_SPEC_OUT="+specOut,
	)
	if out, err := cmdP1.CombinedOutput(); err != nil {
		t.Fatalf("执行支持 dflash 的 vllm_parser_probe 失败: %v\n%s", err, out)
	}
	gotSpec, _ := os.ReadFile(specOut)
	wantSpec := `{"method":"dflash","model":"meta-models/Muse-Glimmer-1.5-30B-NVFP4-assistant","num_speculative_tokens":15}`
	if strings.TrimSpace(string(gotSpec)) != wantSpec {
		t.Fatalf("DFlash-2 探针输出异常: got=%q want=%q", strings.TrimSpace(string(gotSpec)), wantSpec)
	}
	gotArgs, _ := os.ReadFile(parserOut)
	if !strings.Contains(string(gotArgs), "--generation-config auto") {
		t.Fatalf("Muse Glimmer 探针应自动追加 --generation-config auto，实际: %q", string(gotArgs))
	}

	// 4B. 旧版 vLLM 不支持 dflash 时必须自动跳过不生成 specOut
	_ = os.Remove(specOut)
	cmdP2 := exec.Command(pyBin, probePy)
	cmdP2.Env = append(os.Environ(),
		"PYTHONPATH="+mockPkg,
		"MOCK_HAS_DFLASH=0",
		"NEXUS_CHECK_MODEL_ID=meta-models/Muse-Glimmer-1.5-30B-NVFP4",
		"NEXUS_VLLM_SPEC_MODE=dflash",
		"NEXUS_VLLM_SPEC_N=15",
		"NEXUS_VLLM_SPEC_MODEL=meta-models/Muse-Glimmer-1.5-30B-NVFP4-assistant",
		"NEXUS_VLLM_PARSER_OUT="+parserOut,
		"NEXUS_VLLM_SPEC_OUT="+specOut,
	)
	out2, err := cmdP2.CombinedOutput()
	if err != nil {
		t.Fatalf("执行不支持 dflash 的降级探针失败: %v\n%s", err, out2)
	}
	if _, statErr := os.Stat(specOut); statErr == nil {
		t.Fatalf("旧版 vLLM 不支持 dflash 时不应生成 spec.json")
	}
	if !strings.Contains(string(out2), "暂不支持 dflash") {
		t.Fatalf("旧版 vLLM 降级应输出中文提示，实际: %s", out2)
	}
}

func findTestPython(t *testing.T) string {
	t.Helper()
	for _, cand := range []string{"python3", "python"} {
		if p, err := exec.LookPath(cand); err == nil {
			return p
		}
	}
	return ""
}
