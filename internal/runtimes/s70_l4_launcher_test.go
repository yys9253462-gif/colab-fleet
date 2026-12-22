package runtimes

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestS70L4HybridKVSpecModesNCPUMoEMMProjAndLoRA(t *testing.T) {
	t.Run("gguf_extras_py准确选片MTP与mmproj并强制白名单拦截非法LoRA", func(t *testing.T) {
		extrasRaw, err := embeddedAssetsFS.ReadFile("assets/gguf_extras.py")
		if err != nil {
			t.Fatalf("读取 gguf_extras.py 失败: %v", err)
		}
		resolverRaw, err := embeddedAssetsFS.ReadFile("assets/gguf_resolver.py")
		if err != nil {
			t.Fatalf("读取 gguf_resolver.py 失败: %v", err)
		}
		for name, raw := range map[string][]byte{"gguf_extras.py": extrasRaw, "gguf_resolver.py": resolverRaw} {
			if strings.Contains(string(raw), "\r") {
				t.Fatalf("%s 含非法 CR 回车符", name)
			}
			lines := strings.Count(string(raw), "\n")
			if len(raw) > 0 && raw[len(raw)-1] != '\n' {
				lines++
			}
			if lines > 500 {
				t.Fatalf("%s 行数 %d 超过 500 行上限", name, lines)
			}
		}

		pyBin := requirePythonForTest(t)
		tmpDir := t.TempDir()
		combinedPath := filepath.Join(tmpDir, "combined_resolver.py")
		if err := os.WriteFile(combinedPath, append(append([]byte{}, extrasRaw...), append([]byte("\n"), resolverRaw...)...), 0o600); err != nil {
			t.Fatal(err)
		}
		verifyPy := `
import importlib.util, sys
from pathlib import Path

spec = importlib.util.spec_from_file_location("gr", sys.argv[1])
gr = importlib.util.module_from_spec(spec)
spec.loader.exec_module(gr)

# 1. Qwen3.8-27B MTP 草稿与视觉投影选片
q38_files = [
    "Qwen3.8-27B-UD-Q4_K_M.gguf",
    "MTP/mtp-Qwen3.8-27B-Q4_0.gguf",
    "mmproj-BF16.gguf",
]
df, dk, mm = gr.resolve_aux_files(q38_files, "Q4_K_M", {}, {
    "NEXUS_GGUF_DRAFT_PATH_FILE": "/tmp/d",
    "NEXUS_GGUF_MMPROJ_PATH_FILE": "/tmp/m",
    "NEXUS_LLAMA_SPEC_MODE": "mtp",
    "NEXUS_LLAMA_MMPROJ": "off",
}, gr.select_dflash_draft_file)
assert (df, dk, mm) == ("MTP/mtp-Qwen3.8-27B-Q4_0.gguf", "mtp", ""), (df, dk, mm)

# 2. Meta 官方 Glimmer 三件套选片：INT4 mmproj + INT4 DFlash
meta_files = [
    "Muse-Glimmer-1.5-30B-INT4-Q4_K.gguf",
    "mmproj-Muse-Glimmer-1.5-30B-INT4.gguf",
    "dflash-Muse-Glimmer-1.5-30B-INT4-Q4_K.gguf",
]
df, dk, mm = gr.resolve_aux_files(meta_files, "INT4-Q4_K", {}, {
    "NEXUS_GGUF_DRAFT_PATH_FILE": "/tmp/d",
    "NEXUS_GGUF_MMPROJ_PATH_FILE": "/tmp/m",
    "NEXUS_LLAMA_SPEC_MODE": "dflash",
    "NEXUS_LLAMA_MMPROJ": "on",
}, gr.select_dflash_draft_file)
assert (df, dk, mm) == ("dflash-Muse-Glimmer-1.5-30B-INT4-Q4_K.gguf", "dflash", "mmproj-Muse-Glimmer-1.5-30B-INT4.gguf"), (df, dk, mm)

# 3. MiniCPM-V 4.7 优先选 4x 压缩视觉投影；spec_mode=off 不拉草稿
cpm_files = [
    "MiniCPM-V-4_7-35B-A3B-IQ4_XS.gguf",
    "mmproj-model-f16-4x.gguf",
    "mmproj-model-f16.gguf",
    "dspark-MiniCPM-V-4_7-35B-A3B-F16.gguf",
]
df, dk, mm = gr.resolve_aux_files(cpm_files, "IQ4_XS", {}, {
    "NEXUS_GGUF_DRAFT_PATH_FILE": "/tmp/d",
    "NEXUS_GGUF_MMPROJ_PATH_FILE": "/tmp/m",
    "NEXUS_LLAMA_SPEC_MODE": "off",
    "NEXUS_LLAMA_MMPROJ": "on",
}, gr.select_dflash_draft_file)
assert (df, dk, mm) == ("", "", "mmproj-model-f16-4x.gguf"), (df, dk, mm)

# 4. 非白名单 LoRA 必须抛 ValueError 拦截；白名单 LoRA 落盘安全通过
cache_root = Path(sys.argv[2])
cache_root.mkdir(parents=True, exist_ok=True)
blocked = False
try:
    gr.download_safe_lora(lambda **kw: None, cache_root, "evil/repo", "evil.gguf")
except ValueError:
    blocked = True
assert blocked, "非白名单 LoRA 未被拦截"

def fake_dl(repo_id, allow_patterns, local_dir, max_workers):
    (Path(local_dir) / allow_patterns[0]).write_bytes(b"LORA")

out_lora = gr.download_safe_lora(fake_dl, cache_root, "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", "Muse-Glimmer-1.5-30B-Uncensored-LoRA.gguf")
assert out_lora.endswith("Muse-Glimmer-1.5-30B-Uncensored-LoRA.gguf") and Path(out_lora).is_file()
print("S70_EXTRAS_OK")
`
		cmd := exec.Command(pyBin, "-X", "utf8", "-c", verifyPy, combinedPath, filepath.Join(tmpDir, "cache"))
		out, rErr := cmd.CombinedOutput()
		if rErr != nil || !strings.Contains(string(out), "S70_EXTRAS_OK") {
			t.Fatalf("Python 辅助权重选片测试失败: err=%v out=%s", rErr, string(out))
		}
	})

	t.Run("llama_launcher_sh混合KV强制fa_on、128K切q4、MTP单步、n_cpu_moe最小N扫描及三件套挂载", func(t *testing.T) {
		bashBin := findBashForR29Test(t)
		const fullHelp = `usage: llama-server [options]
  -np, --parallel N            number of slots
  -fa, --flash-attn [on|off|auto]
                               set Flash Attention use ('on', 'off', or 'auto')
  -ctk, --cache-type-k TYPE    KV cache data type for K
  -ctv, --cache-type-v TYPE    KV cache data type for V
  -md, --spec-draft-model FNAME
                               draft model for speculative decoding
  -ngld, --spec-draft-ngl N    layers for draft model
  --spec-type TYPE             speculative decoding type (draft, draft-dflash, draft-dflash2, draft-mtp)
  --spec-draft-n-max N         max tokens to draft
  -ncmoe, --n-cpu-moe N        keep MoE weights of first N layers in CPU
  -mm, --mmproj FILE           multimodal projector file
  --lora FNAME                 apply LoRA adapter
  --metrics                    enable metrics
  --slots                      enable slots
  --jinja                      use jinja
  --reasoning-format FORMAT    controls reasoning ('none', 'deepseek', 'auto')
  --reasoning-effort LEVEL     override reasoning effort
`
		type runOpt struct {
			params      LlamaParams
			gpuCSV      string
			mainBytes   int64
			draftBytes  int64
			mmprojBytes int64
			draftKind   string
			withDraft   bool
			withMMProj  bool
			withLoRA    bool
		}
		runCase := func(t *testing.T, opt runOpt) (string, string) {
			t.Helper()
			script, err := RenderLlamaLauncher(opt.params)
			if err != nil {
				t.Fatalf("渲染 llama_launcher.sh 失败: %v", err)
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
			ggufFile := filepath.Join(tmpDir, "model.gguf")
			draftFile := filepath.Join(tmpDir, "draft.gguf")
			mmFile := filepath.Join(tmpDir, "mmproj.gguf")
			loraFile := filepath.Join(tmpDir, "lora.gguf")
			_ = os.WriteFile(ggufFile, []byte("GGUF"), 0o600)
			if opt.withDraft {
				_ = os.WriteFile(draftFile, []byte("DRAFT"), 0o600)
			}
			if opt.withMMProj {
				_ = os.WriteFile(mmFile, []byte("MMPROJ"), 0o600)
			}
			if opt.withLoRA {
				_ = os.WriteFile(loraFile, []byte("LORA"), 0o600)
			}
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
			var extraWrites strings.Builder
			if opt.withDraft {
				fmt.Fprintf(&extraWrites, `printf '%%s\n' %q > "$NEXUS_GGUF_DRAFT_PATH_FILE"; `, toPOSIXPathForBash(draftFile))
				if opt.draftKind != "" {
					fmt.Fprintf(&extraWrites, `printf '%%s' %q > "$NEXUS_GGUF_DRAFT_KIND_FILE"; `, opt.draftKind)
				}
			}
			if opt.withMMProj {
				fmt.Fprintf(&extraWrites, `printf '%%s\n' %q > "$NEXUS_GGUF_MMPROJ_PATH_FILE"; `, toPOSIXPathForBash(mmFile))
			}
			if opt.withLoRA {
				fmt.Fprintf(&extraWrites, `printf '%%s\n' %q > "$NEXUS_GGUF_LORA_PATH_FILE"; `, toPOSIXPathForBash(loraFile))
			}
			harness := "set -e\n" +
				strings.Join(outerExports, "\n") + "\n" +
				fmt.Sprintf("export NEXUS_LLAMA_MOCK_WEIGHT_BYTES=%q\n", fmt.Sprintf("%d", opt.mainBytes)) +
				fmt.Sprintf("export NEXUS_LLAMA_MOCK_DRAFT_BYTES=%q\n", fmt.Sprintf("%d", opt.draftBytes)) +
				fmt.Sprintf("export NEXUS_LLAMA_MOCK_MMPROJ_BYTES=%q\n", fmt.Sprintf("%d", opt.mmprojBytes)) +
				"export NEXUS_RUN_DIR=\"" + toPOSIXPathForBash(runDir) + "\"\n" +
				"CALL_LOG=\"" + toPOSIXPathForBash(callLog) + "\"\n: > \"$CALL_LOG\"\n" +
				"python3() {\n  case \"$1\" in\n    -) cat >/dev/null; printf '%s\\n' \"" + toPOSIXPathForBash(ggufFile) + "\" > \"$NEXUS_GGUF_PATH_FILE\"; " + extraWrites.String() + "return 0 ;;\n    -c) case \"$2\" in *\"fcntl.flock\"*) echo \"OK\"; cat >/dev/null; return 0 ;; esac; return 0 ;;\n    -m) return 0 ;;\n  esac\n  return 0\n}\n" +
				fmt.Sprintf("nvidia-smi() { printf '%%s\\n' %q; return 0; }\n", opt.gpuCSV) +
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

		// 1. Glimmer 官方 INT4 三件套 + 可选无审查 LoRA + 混合 KV（auto FlashAttn 强制升格 -fa on）
		callsGlimmer, _ := runCase(t, runOpt{
			params: LlamaParams{
				ModelID: "meta-models/Muse-Glimmer-1.5-30B-GGUF", QuantTag: "INT4-Q4_K", CtxSize: 131072, NGL: 99, Port: 8000,
				ParallelSlots: 1, FlashAttn: "auto", KVCacheType: "q8_0_q4_0", SpecMode: "dflash", SpecDraftNMax: 15,
				MMProj: "on", UncensoredLoRA: "on",
			},
			gpuCSV: "23034, 22500", mainBytes: 14960 << 20, draftBytes: 1796 << 20, mmprojBytes: 1587 << 20,
			draftKind: "dflash", withDraft: true, withMMProj: true, withLoRA: true,
		})
		for _, want := range []string{"-np 1", "-fa on", "-ctk q8_0 -ctv q4_0", "--spec-type draft-dflash2", "--spec-draft-n-max 15", "--mmproj ", "--lora "} {
			if !strings.Contains(callsGlimmer, want) {
				t.Errorf("Glimmer 三件套+LoRA 缺少 %q，实际:\n%s", want, callsGlimmer)
			}
		}

		// 2. 量化 V 缓存遇 flash_attn=off 必须拒绝注入 -ctk/-ctv 防崩溃
		callsNoFA, outNoFA := runCase(t, runOpt{
			params: LlamaParams{
				ModelID: "unsloth/gemma-4-26B-A4B-it-GGUF", QuantTag: "Q4_K_M", CtxSize: 65536, NGL: 99, Port: 8000,
				FlashAttn: "off", KVCacheType: "q8_0_q4_0",
			},
			gpuCSV: "23034, 22500", mainBytes: 16160 << 20,
		})
		if strings.Contains(callsNoFA, "-ctk") || strings.Contains(callsNoFA, "-ctv") {
			t.Errorf("flash_attn=off 时绝不得注入量化 V 缓存参数，实际:\n%s", callsNoFA)
		}
		if !strings.Contains(outNoFA, "量化 V 缓存需开启 -fa on") {
			t.Errorf("缺少量化 V 依赖 -fa on 的提示日志，实际:\n%s", outNoFA)
		}

		// 3. Qwen3.8-27B auto_128k_q4 + MTP：64K 走 q8_0/q4_0，128K 自动切双 q4_0，均配 --spec-type draft-mtp --spec-draft-n-max 1
		calls64, _ := runCase(t, runOpt{
			params: LlamaParams{
				ModelID: "unsloth/Qwen3.8-27B-GGUF", QuantTag: "Q4_K_M", CtxSize: 65536, NGL: 99, Port: 8000,
				ParallelSlots: 1, KVCacheType: "auto_128k_q4", SpecMode: "mtp", SpecDraftNMax: 1,
			},
			gpuCSV: "23034, 22500", mainBytes: 15797 << 20, draftBytes: 1306 << 20, draftKind: "mtp", withDraft: true,
		})
		for _, want := range []string{"-fa on", "-ctk q8_0 -ctv q4_0", "--spec-type draft-mtp", "--spec-draft-n-max 1"} {
			if !strings.Contains(calls64, want) {
				t.Errorf("Qwen3.8-27B 64K+MTP 缺少 %q，实际:\n%s", want, calls64)
			}
		}
		calls128, _ := runCase(t, runOpt{
			params: LlamaParams{
				ModelID: "unsloth/Qwen3.8-27B-GGUF", QuantTag: "Q4_K_M", CtxSize: 131072, NGL: 99, Port: 8000,
				ParallelSlots: 1, KVCacheType: "auto_128k_q4", SpecMode: "mtp", SpecDraftNMax: 1,
			},
			gpuCSV: "23034, 22500", mainBytes: 15797 << 20, draftBytes: 1306 << 20, draftKind: "mtp", withDraft: true,
		})
		if !strings.Contains(calls128, "-ctk q4_0 -ctv q4_0") {
			t.Errorf("Qwen3.8-27B 128K 必须自动切换双 q4_0 KV，实际:\n%s", calls128)
		}

		// 4. --n-cpu-moe auto 最小可行 N 扫描：Qwen4 L4 16K 全装进显存（N=0 不传参数）；128K 贴边自动扫出最小 N>0
		callsMoEFit, outMoEFit := runCase(t, runOpt{
			params: LlamaParams{
				ModelID: "unsloth/Qwen4-35B-A3B-GGUF", QuantTag: "IQ4_XS", CtxSize: 16384, NGL: 99, Port: 8000,
				ParallelSlots: 1, KVCacheType: "q8_0_q4_0", NCPUMoE: "auto", TotalLayers: 40,
			},
			gpuCSV: "23034, 22500", mainBytes: 19565 << 20,
		})
		if strings.Contains(callsMoEFit, "--n-cpu-moe") {
			t.Errorf("Qwen4 L4 16K 可全 GPU 装下时不应传 --n-cpu-moe，实际:\n%s", callsMoEFit)
		}
		if !strings.Contains(outMoEFit, "N=0") {
			t.Errorf("缺少全 GPU N=0 日志，实际:\n%s", outMoEFit)
		}
		callsMoEEdge, _ := runCase(t, runOpt{
			params: LlamaParams{
				ModelID: "unsloth/Qwen4-35B-A3B-GGUF", QuantTag: "IQ4_XS", CtxSize: 131072, NGL: 99, Port: 8000,
				ParallelSlots: 1, KVCacheType: "q8_0_q4_0", NCPUMoE: "auto", TotalLayers: 40,
			},
			gpuCSV: "23034, 22500", mainBytes: 19565 << 20,
		})
		if !strings.Contains(callsMoEEdge, "--n-cpu-moe ") {
			t.Errorf("Qwen4 L4 128K 超出 22500 MiB 时必须自动扫描最小可行 --n-cpu-moe N，实际:\n%s", callsMoEEdge)
		}
	})

	t.Run("RenderLlamaLauncher严格拦截非白名单LoRA与非法新增参数", func(t *testing.T) {
		badCases := []LlamaParams{
			// Nemotron-3-Nano 暂无实测验证的同底座无审查 GGUF LoRA，开启必须被严格拦截
			{ModelID: "unsloth/Nemotron-3-Nano-30B-A3B-GGUF", Port: 8000, UncensoredLoRA: "on"},
			{ModelID: "meta-models/Muse-Glimmer-1.5-30B-GGUF", Port: 8000, UncensoredLoRA: "force"},
			{ModelID: "unsloth/Qwen4-35B-A3B-GGUF", Port: 8000, NCPUMoE: "200"},
			{ModelID: "unsloth/Qwen4-35B-A3B-GGUF", Port: 8000, NCPUMoE: "auto;id"},
			{ModelID: "unsloth/Qwen3.8-27B-GGUF", Port: 8000, SpecMode: "eagle99"},
			{ModelID: "unsloth/Qwen3.8-27B-GGUF", Port: 8000, SpecDraftNMax: 99},
			{ModelID: "openbmb/MiniCPM-V-4.7-35B-A3B-gguf", Port: 8000, MMProj: "always"},
		}
		for _, p := range badCases {
			if _, err := RenderLlamaLauncher(p); err == nil {
				t.Errorf("非法参数 %+v 预期拦截却被放行", p)
			}
		}
	})
}
