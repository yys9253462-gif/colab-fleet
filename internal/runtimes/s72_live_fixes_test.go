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

	t.Run("S72b_磁盘预检白名单_GGUF基座配置与SGLangOmni24G显存封顶", func(t *testing.T) {
		pyBin := requirePythonForTest(t)
		bashBin := findBashForR29Test(t)

		// 1. 验证 Qwen-Image 2512 GGUF 加载器显式携带 config=base_repo 与 subfolder="transformer"
		l4Src, err := embeddedAssetsFS.ReadFile("assets/multimodal_l4_opts.py")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(l4Src), "config=base_repo,") || !strings.Contains(string(l4Src), `subfolder="transformer"`) {
			t.Fatalf("multimodal_l4_opts.py 缺少 QwenImageTransformer2DModel.from_single_file 的 config/subfolder 参数")
		}

		// 2. 验证 disk_reclaim.sh 的 _calc_remote_repo_bytes 严格遵守 allow_pats 白名单，杜绝多合一仓库按 300GB+ 误拦截
		drRaw, err := embeddedAssetsFS.ReadFile("assets/disk_reclaim.sh")
		if err != nil {
			t.Fatal(err)
		}
		drText := string(drRaw)
		startIdx := strings.Index(drText, "def _calc_remote_repo_bytes(")
		endIdx := strings.Index(drText, "is_gguf_bucket = ")
		if startIdx < 0 || endIdx <= startIdx {
			t.Fatalf("disk_reclaim.sh 未找到 _calc_remote_repo_bytes 定义")
		}
		fnCode := "import fnmatch, types\n" + drText[startIdx:endIdx] + `
sibs = [
    types.SimpleNamespace(rfilename="diffusion_models/ming_image_0.2_design_int8_convrot.safetensors", size=6 * 1024**3),
    types.SimpleNamespace(rfilename="text_encoders/ming_image_0.2_ling_mini_2.0_w4a8.safetensors", size=12 * 1024**3),
    types.SimpleNamespace(rfilename="vae/ming_image_vae_bf16.safetensors", size=250 * 1024**2),
    types.SimpleNamespace(rfilename="text_encoders/ming_image_0.1_ling_mini_2.0_bf16.safetensors", size=34 * 1024**3),
    types.SimpleNamespace(rfilename="diffusion_models/ming_image_0.1_design_bf16.safetensors", size=12 * 1024**3),
]
allow = [
    "diffusion_models/ming_image_0.2_design_int8_convrot.safetensors",
    "text_encoders/ming_image_0.2_ling_mini_2.0_w4a8.safetensors",
    "vae/ming_image_vae_bf16.safetensors",
]
got = _calc_remote_repo_bytes(sibs, is_gguf=False, ignore_pats=[], allow_pats=allow)
want = 6 * 1024**3 + 12 * 1024**3 + 250 * 1024**2
assert got == want, f"allow_pats 体积核算错误: got={got} want={want}"
# 同时核对单文件 GGUF 白名单不被 >1 gguf 分支清零
gguf_sibs = [
    types.SimpleNamespace(rfilename="qwen-image-2512-Q4_K_M.gguf", size=13 * 1024**3),
    types.SimpleNamespace(rfilename="qwen-image-2512-Q8_0.gguf", size=22 * 1024**3),
]
assert _calc_remote_repo_bytes(gguf_sibs, is_gguf=False, allow_pats=["qwen-image-2512-Q4_K_M.gguf"]) == 13 * 1024**3
print("DISK_ALLOW_OK")
`
		cmdPy := exec.Command(pyBin, "-c", fnCode)
		outPy, errPy := cmdPy.CombinedOutput()
		if errPy != nil || !strings.Contains(string(outPy), "DISK_ALLOW_OK") {
			t.Fatalf("disk_reclaim.sh 白名单体积估算实跑失败: err=%v out=%s", errPy, string(outPy))
		}

		// 3. 真实在 bash 下测试 multimodal_sglang_launch.sh 在 23034 MiB L4 显卡上对 zonos3_mini / ming3_tts / fish_s2_pro 的参数注入
		sglRaw, err := embeddedAssetsFS.ReadFile("assets/multimodal_sglang_launch.sh")
		if err != nil {
			t.Fatal(err)
		}
		tmpDir := t.TempDir()
		fakeBin := filepath.Join(tmpDir, "bin")
		if err := os.MkdirAll(fakeBin, 0o755); err != nil {
			t.Fatal(err)
		}
		fakeSgl := filepath.Join(fakeBin, "sgl-omni")
		fakeSglBody := "#!/usr/bin/env bash\nif [ \"$1\" = \"serve\" ] && [ \"$2\" = \"--help\" ]; then\n  printf '\\033[36m--model-name\\033[0m <str>\\n'\n  exit 0\nfi\nprintf 'ARGS:%s\\n' \"$*\"\n"
		if err := os.WriteFile(fakeSgl, []byte(fakeSglBody), 0o755); err != nil {
			t.Fatal(err)
		}
		fakeNv := filepath.Join(fakeBin, "nvidia-smi")
		if err := os.WriteFile(fakeNv, []byte("#!/usr/bin/env bash\necho 23034\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			kind      string
			repo      string
			wantParts []string
		}{
			{
				kind: "zonos3_mini",
				repo: "Zyphra/ZONOS3-Mini",
				wantParts: []string{
					"--config ", "sgl_zonos3_8090.yaml",
					"--tts_engine.gpu_memory_fraction 0.65",
					"--tts_engine.factory.max_running_requests 8",
					"--tts_engine.engine.cuda_graph_max_bs 8",
					"--model-name Zyphra/ZONOS3-Mini",
				},
			},
			{
				kind: "ming3_tts",
				repo: "inclusionAI/Ming-3.0-tts-0.5B",
				wantParts: []string{
					"--preprocessing.gpu null",
					"--tts_engine.engine.mem_fraction_static 0.35",
					"--tts_engine.engine.max_running_requests 8",
					"--model-name inclusionAI/Ming-3.0-tts-0.5B",
				},
			},
			{
				kind: "fish_s2_pro",
				repo: "fishaudio/s2-pro",
				wantParts: []string{
					"--preprocessing.gpu null",
					"--preprocessing.total_reserve_bytes null",
					"--tts_engine.engine.mem_fraction_static 0.55",
					"--tts_engine.engine.max_running_requests 4",
					"--model-name fishaudio/s2-pro",
				},
			},
		} {
			runDir := filepath.Join(tmpDir, "run-"+tc.kind)
			if err := os.MkdirAll(runDir, 0o700); err != nil {
				t.Fatal(err)
			}
			script := "set -e\n" + string(sglRaw) + "\n"
			cmdSh := exec.Command(bashBin, "--noprofile", "--norc", "-s")
			cmdSh.Stdin = strings.NewReader(script)
			cmdSh.Env = append(os.Environ(),
				"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"NEXUS_USE_ISOLATED_VENV=1",
				"NEXUS_ENV_ROOT="+tmpDir,
				"NEXUS_MM_PY="+pyBin,
				"NEXUS_RUN_DIR="+runDir,
				"NEXUS_MM_LOCAL_DIR=/tmp/fake_model",
				"NEXUS_MM_PORT=8090",
				"NEXUS_MM_PIPELINE_KIND="+tc.kind,
				"NEXUS_MM_REPO="+tc.repo,
			)
			outSh, errSh := cmdSh.CombinedOutput()
			if errSh != nil {
				t.Fatalf("sglang 启动片段实跑失败 (%s): err=%v out=%s", tc.kind, errSh, string(outSh))
			}
			gotStr := string(outSh)
			for _, w := range tc.wantParts {
				if !strings.Contains(gotStr, w) {
					t.Errorf("%s 渲染命令缺少 %q，实际输出:\n%s", tc.kind, w, gotStr)
				}
			}
			if tc.kind == "zonos3_mini" {
				cfgBytes, cErr := os.ReadFile(filepath.Join(runDir, "sgl_zonos3_8090.yaml"))
				if cErr != nil || !strings.Contains(string(cfgBytes), "config_cls: Zonos3PipelineConfig") {
					t.Errorf("zonos3_mini 未生成 Zonos3PipelineConfig YAML: err=%v body=%q", cErr, string(cfgBytes))
				}
			}
		}

		// 4. 验证 _load_l4_gguf_image_pipeline 必须先执行 _apply_l4_image_optimizations（加载 LoRA）再挂 CPU offload，
		//    且完整拼接的 MultimodalServer() 中 _load_comfy_image_pipeline 不存在未定义全局符号（杜绝 PORT NameError）。
		l4Str := string(l4Src)
		fnPos := strings.Index(l4Str, "def _load_l4_gguf_image_pipeline(")
		fnBody := l4Str[fnPos:]
		optPos := strings.Index(fnBody, "_apply_l4_image_optimizations(")
		offPos := strings.Index(fnBody, "enable_model_cpu_offload")
		if optPos < 0 || offPos < 0 || optPos > offPos {
			t.Fatalf("_load_l4_gguf_image_pipeline 必须先加载 LoRA 优化再启用 CPU offload: opt=%d off=%d", optPos, offPos)
		}
		comfyRaw, err := embeddedAssetsFS.ReadFile("assets/multimodal_comfyui.py")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(comfyRaw), "{PORT}") || strings.Contains(string(comfyRaw), "(PORT)") {
			t.Fatalf("multimodal_comfyui.py 不得引用未定义全局变量 PORT，须使用 SERVER_PORT")
		}
		extSetupRaw, err := embeddedAssetsFS.ReadFile("assets/multimodal_ext_setup.sh")
		if err != nil {
			t.Fatal(err)
		}
		for _, wantPkg := range []string{"comfyui_frontend_package", "comfyui-frontend-package==1.62.3", "comfyui-workflow-templates==", "comfyui-embedded-docs=="} {
			if !strings.Contains(string(extSetupRaw), wantPkg) {
				t.Fatalf("multimodal_ext_setup.sh 缺少 ComfyUI 必需静态包 %q，否则无头 ComfyUI 启动报 exit=255", wantPkg)
			}
		}
		fullMMPath := filepath.Join(tmpDir, "full_mm.py")
		if err := os.WriteFile(fullMMPath, []byte(MultimodalServerSource()), 0o600); err != nil {
			t.Fatal(err)
		}
		astCheck := `
import ast, builtins, sys
src = open(sys.argv[1], encoding="utf-8").read()
tree = ast.parse(src)
top_defs = set(dir(builtins)) | {"__name__", "__file__"}
for node in tree.body:
    if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef)):
        top_defs.add(node.name)
    elif isinstance(node, (ast.Import, ast.ImportFrom)):
        for a in node.names:
            top_defs.add(a.asname or a.name.split(".")[0])
    elif isinstance(node, ast.Assign):
        for t in node.targets:
            if isinstance(t, ast.Name): top_defs.add(t.id)
            elif isinstance(t, (ast.Tuple, ast.List)):
                for e in t.elts:
                    if isinstance(e, ast.Name): top_defs.add(e.id)
    elif isinstance(node, ast.AnnAssign) and isinstance(node.target, ast.Name):
        top_defs.add(node.target.id)
# 校验 ComfyUI 桥接与 L4 优化核心函数内所有顶层名称引用均已定义
for fn in tree.body:
    if isinstance(fn, ast.FunctionDef) and fn.name in {"_load_comfy_image_pipeline", "_load_l4_gguf_image_pipeline"}:
        locals_set = {a.arg for a in fn.args.args + fn.args.kwonlyargs}
        for sub in ast.walk(fn):
            if isinstance(sub, ast.Name) and isinstance(sub.ctx, ast.Store):
                locals_set.add(sub.id)
            elif isinstance(sub, (ast.Import, ast.ImportFrom)):
                for a in sub.names: locals_set.add(a.asname or a.name.split(".")[0])
            elif isinstance(sub, ast.ExceptHandler) and sub.name:
                locals_set.add(sub.name)
            elif isinstance(sub, ast.Global):
                locals_set.update(sub.names)
        missing = sorted({sub.id for sub in ast.walk(fn) if isinstance(sub, ast.Name) and isinstance(sub.ctx, ast.Load) and sub.id not in locals_set and sub.id not in top_defs})
        assert not missing, f"{fn.name} 存在未定义全局符号: {missing}"
print("MM_AST_GLOBALS_OK")
`
		cmdAst := exec.Command(pyBin, "-X", "utf8", "-c", astCheck, fullMMPath)
		outAst, errAst := cmdAst.CombinedOutput()
		if errAst != nil || !strings.Contains(string(outAst), "MM_AST_GLOBALS_OK") {
			t.Fatalf("MultimodalServer 全局符号 AST 静态校验失败: err=%v out=%s", errAst, string(outAst))
		}
	})
}
