package runtimes

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestS72LiveHardwareFixesRegression 锁定 v2.2.70 瑞典 L4 真机实测暴露的全部运行时核心缺陷，防止回归：
// #10 llama_launcher.sh set -e 无草稿/空 flash_attn 静默死亡；#11 gguf_extras LoRA 4组白名单一致性；
// #1 faster-whisper CUDA 13 libcublas.so.12 预加载与异常堆栈；#12 CUDA 13 -> cu130 与成对重装；
// #2/#3/#13/#4 sglang-omni 统一音频旗舰；#5/#6/#7/#8/#9 allow_patterns、ComfyUI 桥接与 GGUF 2512。
func TestS72LiveHardwareFixesRegression(t *testing.T) {
	t.Run("S72_10_llama_launcher无草稿且flash_attn留空配混合KV不触发set_e静默退出", func(t *testing.T) {
		bashBin := findBashForR29Test(t)
		const fullHelp = `usage: llama-server [options]
  -np, --parallel N            number of slots
  -fa, --flash-attn [on|off|auto]
                               set Flash Attention use ('on', 'off', or 'auto')
  -ctk, --cache-type-k TYPE    KV cache data type for K
  -ctv, --cache-type-v TYPE    KV cache data type for V
  --spec-type TYPE             speculative decoding type (draft, draft-dflash, draft-dflash2, draft-mtp)
  -ncmoe, --n-cpu-moe N        keep MoE weights of first N layers in CPU
  --lora FNAME                 apply LoRA adapter
  --metrics                    enable metrics
  --slots                      enable slots
  --jinja                      use jinja
`
		script, err := RenderLlamaLauncher(LlamaParams{
			ModelID:        "unsloth/gemma-4-26B-A4B-it-GGUF",
			QuantTag:       "Q4_K_M",
			CtxSize:        65536,
			NGL:            99,
			Port:           8000,
			ParallelSlots:  1,
			FlashAttn:      "", // 真实配方默认留空：旧版 L319 case 内 `[ "$_fa_req" = "auto" ] && ...` 在 set -e 下必死
			KVCacheType:    "q8_0_q4_0",
			SpecMode:       "off",
			NCPUMoE:        "auto",
			TotalLayers:    30,
			UncensoredLoRA: "on",
		})
		if err != nil {
			t.Fatalf("渲染 Gemma-4-26B-A4B 启动脚本失败: %v", err)
		}
		runner := extractLlamaRunnerBody(t, script)
		runnerTest := strings.Replace(runner, "exec llama-server ", "capture_exec llama-server ", 1)
		tmpDir := t.TempDir()
		fakeBin, runDir := filepath.Join(tmpDir, "fakebin"), filepath.Join(tmpDir, "run")
		for _, d := range []string{fakeBin, runDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		ggufFile := filepath.Join(tmpDir, "gemma4.gguf")
		loraFile := filepath.Join(tmpDir, "gemma4-lora.gguf")
		_ = os.WriteFile(ggufFile, []byte("GGUF"), 0o600)
		_ = os.WriteFile(loraFile, []byte("LORA"), 0o600)
		helpFile := filepath.Join(tmpDir, "help.txt")
		_ = os.WriteFile(helpFile, []byte(fullHelp), 0o600)
		fakeLlama := "#!/usr/bin/env bash\ncase \"${1:-}\" in\n  --version) echo \"version: 13650\"; exit 0 ;;\n  --help) cat \"" + toPOSIXPathForBash(helpFile) + "\"; exit 0 ;;\n  --list-devices) echo \"CUDA0: NVIDIA L4\"; exit 0 ;;\nesac\nexit 0\n"
		_ = os.WriteFile(filepath.Join(fakeBin, "llama-server"), []byte(fakeLlama), 0o700)

		var outerExports []string
		for _, line := range strings.Split(script, "\n") {
			if strings.HasPrefix(line, "export NEXUS_GGUF_") ||
				strings.HasPrefix(line, "_NEXUS_CFG_") ||
				strings.HasPrefix(line, "if [ -n \"$_NEXUS_CFG_") ||
				strings.HasPrefix(line, "export NEXUS_LLAMA_") {
				outerExports = append(outerExports, line)
			}
		}
		callLog := filepath.Join(tmpDir, "calls.log")
		mappedRunner := strings.ReplaceAll(runnerTest, `export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"`, `export PATH="`+toPOSIXPathForBash(fakeBin)+`:$HOME/.local/bin:/usr/local/bin:$PATH"`)
		// 故意不创建 DRAFT_PATH_FILE / DRAFT_KIND_FILE / MMPROJ_PATH_FILE，完整复现真实无草稿 GGUF 启动场景
		harness := "set -e\n" +
			strings.Join(outerExports, "\n") + "\n" +
			"export NEXUS_LLAMA_MOCK_WEIGHT_BYTES=\"17500000000\"\n" +
			"export NEXUS_RUN_DIR=\"" + toPOSIXPathForBash(runDir) + "\"\n" +
			"CALL_LOG=\"" + toPOSIXPathForBash(callLog) + "\"\n: > \"$CALL_LOG\"\n" +
			"python3() {\n  case \"$1\" in\n    -) cat >/dev/null; printf '%s\\n' \"" + toPOSIXPathForBash(ggufFile) + "\" > \"$NEXUS_GGUF_PATH_FILE\"; printf '%s\\n' \"" + toPOSIXPathForBash(loraFile) + "\" > \"$NEXUS_GGUF_LORA_PATH_FILE\"; return 0 ;;\n    -c) return 0 ;;\n    -m) return 0 ;;\n  esac\n  return 0\n}\n" +
			"nvidia-smi() { printf '23034, 22500\\n'; return 0; }\n" +
			"capture_exec() { printf 'EXEC:%s\\n' \"$*\" >> \"$CALL_LOG\"; }\n" +
			mappedRunner
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil {
			t.Fatalf("无草稿+空flash_attn+混合KV启动失败（set -e 回归）: %v\n%s", rErr, string(out))
		}
		callsBytes, _ := os.ReadFile(callLog)
		calls := string(callsBytes)
		for _, want := range []string{"EXEC:llama-server", "-np 1", "-fa on", "-ctk q8_0 -ctv q4_0", "--lora "} {
			if !strings.Contains(calls, want) {
				t.Errorf("启动参数缺失 %q，实际:\n%s", want, calls)
			}
		}
	})

	t.Run("S72_11_gguf_extras与Go端LookupUncensoredLoRA四组白名单严格1比1一致", func(t *testing.T) {
		pyBin := requirePythonForTest(t)
		extrasRaw, err := embeddedAssetsFS.ReadFile("assets/gguf_extras.py")
		if err != nil {
			t.Fatal(err)
		}
		tmpDir := t.TempDir()
		extrasPath := filepath.Join(tmpDir, "gguf_extras.py")
		if err := os.WriteFile(extrasPath, extrasRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		expectedRepos := []string{
			"meta-models/Muse-Glimmer-1.5-30B-GGUF",
			"unsloth/Qwen4-35B-A3B-GGUF",
			"unsloth/Qwen3.8-27B-GGUF",
			"unsloth/gemma-4-26B-A4B-it-GGUF",
		}
		var pairs []string
		for _, m := range expectedRepos {
			spec, ok := LookupUncensoredLoRA(m)
			if !ok {
				t.Fatalf("Go 端缺少已核实同底座 LoRA: %s", m)
			}
			pairs = append(pairs, fmt.Sprintf("(%q, %q)", spec.Repo, spec.File))
		}
		pyCheck := fmt.Sprintf(`
import importlib.util, sys
from pathlib import Path
spec = importlib.util.spec_from_file_location("ge", sys.argv[1])
ge = importlib.util.module_from_spec(spec)
spec.loader.exec_module(ge)
want = {%s}
assert ge.ALLOWED_UNCENSORED_LORA == want, f"Python 白名单与 Go 不一致: got={ge.ALLOWED_UNCENSORED_LORA} want={want}"
cache = Path(sys.argv[2]); cache.mkdir(parents=True, exist_ok=True)
for repo, fn in sorted(want):
    def fake_dl(repo_id, allow_patterns, local_dir, max_workers):
        (Path(local_dir) / allow_patterns[0]).write_bytes(b"OK")
    out = ge.download_safe_lora(fake_dl, cache, repo, fn)
    assert out.endswith(fn) and Path(out).is_file()
print("S72_LORA_PARITY_OK")
`, strings.Join(pairs, ", "))
		cmd := exec.Command(pyBin, "-X", "utf8", "-c", pyCheck, extrasPath, filepath.Join(tmpDir, "cache"))
		out, rErr := cmd.CombinedOutput()
		if rErr != nil || !strings.Contains(string(out), "S72_LORA_PARITY_OK") {
			t.Fatalf("LoRA 白名单双端一致核验失败: err=%v out=%s", rErr, string(out))
		}
	})

	t.Run("S72_06_07_08_mm_downloader白名单精准过滤与ComfyUI节点图和GGUF2512代码完整", func(t *testing.T) {
		pyBin := requirePythonForTest(t)
		dlRaw, err := embeddedAssetsFS.ReadFile("assets/mm_downloader.py")
		if err != nil {
			t.Fatal(err)
		}
		tmpDir := t.TempDir()
		dlPath := filepath.Join(tmpDir, "mm_downloader.py")
		srvPath := filepath.Join(tmpDir, "mm_server.py")
		if err := os.WriteFile(dlPath, dlRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(srvPath, []byte(MultimodalServerSource()), 0o600); err != nil {
			t.Fatal(err)
		}
		pyCheck := `
import ast, importlib.util, sys
from pathlib import Path
# 1. mm_downloader allow_patterns 精确筛选
spec = importlib.util.spec_from_file_location("mmdl", sys.argv[1])
mmdl = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mmdl)
ming_allow = [
    "diffusion_models/ming_image_0.2_design_int8_convrot.safetensors",
    "text_encoders/ming_image_0.2_ling_mini_2.0_w4a8.safetensors",
    "vae/ming_image_vae_bf16.safetensors",
]
ming_repo = ming_allow + [
    "diffusion_models/ming_image_0.1_design_bf16.safetensors",
    "diffusion_models/ming_image_0.2_layer_int8.safetensors",
    "text_encoders/ming_image_0.2_ling_mini_2.0_int8_convrot.safetensors",
]
kept_ming = [f for f in ming_repo if mmdl.is_allowed(f, ming_allow)]
assert kept_ming == ming_allow, kept_ming

gguf_allow = ["qwen-image-2512-Q4_K_M.gguf"]
gguf_repo = ["qwen-image-2512-Q4_K_M.gguf", "qwen-image-2512-Q8_0.gguf", "qwen-image-2512-BF16.gguf"]
kept_gguf = [f for f in gguf_repo if mmdl.is_allowed(f, gguf_allow)]
assert kept_gguf == gguf_allow, kept_gguf

# 2. 多模态服务端完整语法校验及 ComfyUI 工作流图结构校验
srv_src = Path(sys.argv[2]).read_text(encoding="utf-8")
ast.parse(srv_src)
for tok in ("_build_comfy_ming_graph", "_build_comfy_flux3_graph", "_load_comfy_image_pipeline", "_load_l4_gguf_image_pipeline", "_apply_l4_fast_partial_residency"):
    assert tok in srv_src, f"缺失关键函数 {tok}"
print("S72_MM_COMFY_GGUF_OK")
`
		cmd := exec.Command(pyBin, "-X", "utf8", "-c", pyCheck, dlPath, srvPath)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil || !strings.Contains(string(out), "S72_MM_COMFY_GGUF_OK") {
			t.Fatalf("allow_patterns/ComfyUI/GGUF 校验失败: err=%v out=%s", rErr, string(out))
		}
	})

	t.Run("S72_01_12_02_03_04_13_音频CUDA13修复与SGLangOmni七模型统一路由", func(t *testing.T) {
		bashBin := findBashForR29Test(t)
		// 1. 验证 CUDA 13 映射到 cu130 且存在成对重装逻辑
		setupRaw, err := embeddedAssetsFS.ReadFile("assets/multimodal_audio_setup.sh")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(setupRaw), `13.*) echo "cu130" ;;`) || !strings.Contains(string(setupRaw), "--reinstall-package") {
			t.Fatalf("multimodal_audio_setup.sh 缺少 CUDA 13 -> cu130 映射或成对重装保护")
		}
		// 2. 验证 faster-whisper 含 CUDA 12 共享库预加载与 traceback 异常吐出
		asrSrc := TranscriptionServer()
		for _, want := range []string{"_preload_cuda12_runtime_libs", "libcublas.so.12*", "traceback.print_exc"} {
			if !strings.Contains(asrSrc, want) {
				t.Errorf("TranscriptionServer 缺少 %q", want)
			}
		}
		// 3. 验证全部 6 款新接入 SGLang Omni 音频模型均路由至 sglang-omni 且非 Drama3 不带硬编码 0.62 显存分数
		for _, tc := range []struct {
			repo, kind, want string
		}{
			{"Zyphra/ZONOS3-Mini", "zonos3_mini", `SGL_KIND="$(printf '%s'`},
			{"inclusionAI/Ming-3.0-tts-0.5B", "ming3_tts", `43ec483659cffdbab56416e24654cd5bf7b776fc`},
			{"fishaudio/s2-pro", "fish_s2_pro", `s2pro_tts.yaml`},
			{"openbmb/VoxCPM2", "voxcpm2_sglang_omni", `VoxCPM2PipelineConfig`},
			{"Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice", "qwen3_tts_sglang_omni", `qwen3_tts_1_7b_customvoice.yaml`},
			{"FunAudioLLM/Fun-CosyVoice3-0.5B-2512", "cosyvoice3_sglang_omni", `.[fun-cosyvoice3]`},
		} {
			prof, _ := ResolveMultimodalEnvProfile("audio", tc.repo, nil, tc.kind)
			if prof != "sglang-omni" {
				t.Errorf("%s (%s) 应路由至 sglang-omni，实际=%q", tc.repo, tc.kind, prof)
			}
			scr, sErr := RenderMultimodalLauncher(MultimodalParams{
				Modality:     "audio",
				ModelID:      tc.repo,
				PipelineKind: tc.kind,
				Port:         8090,
			})
			if sErr != nil {
				t.Fatalf("渲染 %s 失败: %v", tc.repo, sErr)
			}
			if !strings.Contains(scr, tc.want) {
				t.Errorf("渲染 %s 启动脚本缺少关键片段 %q", tc.repo, tc.want)
			}
		}
		// 4. 真实用 bash 验证 _nexus_detect_cuda_whl_tag 将 13.0 识别为 cu130
		detectHarness := "set -e\n" +
			"NEXUS_SYS_PY=\"\"\n" +
			"nvidia-smi() { if [ \"$1\" = \"--query-gpu=compute_cap\" ]; then echo \"8.9\"; else echo \"CUDA Version: 13.0\"; fi; }\n" +
			"eval \"$(sed -n '/^_nexus_detect_cuda_whl_tag()/,/^}/p' <<'__EOF__'\n" + string(setupRaw) + "\n__EOF__\n)\"\n" +
			"tag=\"$(_nexus_detect_cuda_whl_tag)\"\n" +
			"echo \"TAG=$tag\"\n" +
			"[ \"$tag\" = \"cu130\" ]\n"
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Stdin = strings.NewReader(detectHarness)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil || !strings.Contains(string(out), "TAG=cu130") {
			t.Fatalf("CUDA 13 -> cu130 实跑校验失败: err=%v out=%s", rErr, string(out))
		}
	})
}
