package runtimes

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestS69DFlashDraftSelectorAndLauncherFlags(t *testing.T) {
	t.Run("gguf_resolver_py选择三类仓库DFlash草稿权重且守住500行纯LF红线", func(t *testing.T) {
		raw, err := embeddedAssetsFS.ReadFile("assets/gguf_resolver.py")
		if err != nil {
			t.Fatalf("读取 gguf_resolver.py 失败: %v", err)
		}
		if strings.Contains(string(raw), "\r") {
			t.Fatalf("gguf_resolver.py 不得包含 CR 回车符")
		}
		lines := strings.Count(string(raw), "\n")
		if len(raw) > 0 && raw[len(raw)-1] != '\n' {
			lines++
		}
		if lines > 500 {
			t.Fatalf("gguf_resolver.py 行数=%d 超过 500 行红线", lines)
		}

		pyBin := "python3"
		if _, err := exec.LookPath(pyBin); err != nil {
			pyBin = "python"
		}
		if _, err := exec.LookPath(pyBin); err != nil {
			t.Skip("本机未找到 python3/python，跳过 Python 选片逻辑实跑")
		}

		tmpDir := t.TempDir()
		modPath := filepath.Join(tmpDir, "gguf_resolver.py")
		if err := os.WriteFile(modPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		verifyPy := `
import importlib.util, sys
spec = importlib.util.spec_from_file_location("gr", sys.argv[1])
gr = importlib.util.module_from_spec(spec)
spec.loader.exec_module(gr)

# 1. AtomicChat 无审查仓：默认 4-bit 选 Q4_0（1.47GB），高配 Q8_0 跟档选 Q8_0
atomic_files = [
    "Muse-Glimmer-1.5-30B-Uncensored-Q4_K_M.gguf",
    "Muse-Glimmer-1.5-30B-Uncensored-Q8_0.gguf",
    "dflash-Muse-Glimmer-1.5-30B-Q4_0.gguf",
    "dflash-Muse-Glimmer-1.5-30B-Q8_0.gguf",
]
atomic_sizes = {
    "dflash-Muse-Glimmer-1.5-30B-Q4_0.gguf": 1470 * 1024 * 1024,
    "dflash-Muse-Glimmer-1.5-30B-Q8_0.gguf": 2760 * 1024 * 1024,
}
assert gr.select_dflash_draft_file(atomic_files, "Q4_K_M", atomic_sizes) == "dflash-Muse-Glimmer-1.5-30B-Q4_0.gguf"
assert gr.select_dflash_draft_file(atomic_files, "Q8_0", atomic_sizes) == "dflash-Muse-Glimmer-1.5-30B-Q8_0.gguf"
# 主权重选择必须仍排除 dflash
entry, sel, _ = gr.select_gguf_files(atomic_files, "Q4_K_M")
assert entry == "Muse-Glimmer-1.5-30B-Uncensored-Q4_K_M.gguf" and all("dflash" not in f for f in sel)

# 2. Unsloth 官方仓：选紧凑 Q4_K_M
unsloth_files = [
    "Muse-Glimmer-1.5-30B-UD-Q4_K_XL.gguf",
    "dflash-Muse-Glimmer-1.5-30B-Q4_K_M.gguf",
    "dflash/dflash-Muse-Glimmer-1.5-30B-NVFP4.gguf",
    "dflash/dflash-Muse-Glimmer-1.5-30B-BF16.gguf",
]
assert gr.select_dflash_draft_file(unsloth_files, "UD-Q4_K_XL") == "dflash-Muse-Glimmer-1.5-30B-Q4_K_M.gguf"

# 3. Meta 官方仓：选 INT4-Q4_K
meta_files = [
    "Muse-Glimmer-1.5-30B-Q4_K_M.gguf",
    "dflash-Muse-Glimmer-1.5-30B-INT4-Q4_K.gguf",
]
assert gr.select_dflash_draft_file(meta_files, "Q4_K_M") == "dflash-Muse-Glimmer-1.5-30B-INT4-Q4_K.gguf"

# 4. 非法路径、分片、mmproj 与无草稿仓库均返回空串
bad_files = [
    "../dflash-evil-Q4_0.gguf",
    "/abs/dflash-Q4_0.gguf",
    "dflash-mmproj-Q4_0.gguf",
    "dflash-split-00001-of-00002.gguf",
    "normal-model-Q4_K_M.gguf",
]
assert gr.select_dflash_draft_file(bad_files, "Q4_K_M") == ""
print("PY_DFLASH_OK")
`
		cmd := exec.Command(pyBin, "-X", "utf8", "-c", verifyPy, modPath)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil || !strings.Contains(string(out), "PY_DFLASH_OK") {
			t.Fatalf("Python DFlash 选片验证失败: err=%v out=%s", rErr, string(out))
		}
	})

	t.Run("llama_launcher_sh自动挂载DFlash2与q8_0缓存量化并遵守显存与逃生口门禁", func(t *testing.T) {
		bashBin := findBashForR29Test(t)

		const b13603Help = `usage: llama-server [options]
  -np, --parallel N            number of slots for process requests (default: -1)
  -fa, --flash-attn [on|off|auto]
                               set Flash Attention use ('on', 'off', or 'auto', default: 'auto')
  -ctk, --cache-type-k TYPE    KV cache data type for K (default: f16)
  -ctv, --cache-type-v TYPE    KV cache data type for V (default: f16)
  -md, --spec-draft-model FNAME
                               draft model for speculative decoding
  -ngld, --spec-draft-ngl N    number of layers to store in VRAM for the draft model
  --spec-type TYPE             speculative decoding type (draft, draft-dflash, draft-dflash2)
  --spec-draft-n-max N         number of tokens to draft during speculative decoding
  --metrics                    enable prometheus compatible metrics endpoint
  --slots                      enable slots monitoring endpoint
  --jinja                      use jinja template for chat
  --reasoning-format FORMAT    controls thought tags ('none', 'deepseek', 'auto')
  --reasoning-effort LEVEL     override reasoning effort ('low', 'medium', 'high', 'xhigh')
  --reasoning-budget N         controls thinking budget (-1 = unlimited, 0 = disabled)
`
		const dflashV1OnlyHelp = `usage: llama-server [options]
  -np, --parallel N            number of slots
  -fa, --flash-attn [on|off|auto]
  -ctk, --cache-type-k TYPE    KV cache data type for K
  -ctv, --cache-type-v TYPE    KV cache data type for V
  -md, --model-draft FNAME     draft model
  -ngld, --n-gpu-layers-draft N
  --spec-type TYPE             speculative decoding type (draft, draft-dflash)
  --jinja                      use jinja
`

		runCase := func(t *testing.T, params LlamaParams, extraEnv map[string]string, helpText, gpuCSV string, mainBytes, draftBytes int64, withDraft bool) (string, string) {
			t.Helper()
			script, err := RenderLlamaLauncher(params)
			if err != nil {
				t.Fatalf("渲染 llama_launcher.sh 失败: %v", err)
			}
			runner := extractLlamaRunnerBody(t, script)
			runnerTest := strings.Replace(runner, "exec llama-server ", "capture_exec llama-server ", 1)
			tmpDir := t.TempDir()
			fakeBin := filepath.Join(tmpDir, "fakebin")
			runDir := filepath.Join(tmpDir, "run")
			for _, d := range []string{fakeBin, runDir} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			ggufFile := filepath.Join(tmpDir, "model.gguf")
			draftFile := filepath.Join(tmpDir, "dflash-Muse-Glimmer-1.5-30B-Q4_0.gguf")
			if err := os.WriteFile(ggufFile, []byte("GGUF"), 0o600); err != nil {
				t.Fatal(err)
			}
			if withDraft {
				if err := os.WriteFile(draftFile, []byte("DFLASH"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			helpFile := filepath.Join(tmpDir, "help.txt")
			if err := os.WriteFile(helpFile, []byte(helpText), 0o600); err != nil {
				t.Fatal(err)
			}
			fakeLlama := "#!/usr/bin/env bash\n" +
				"case \"${1:-}\" in\n" +
				"  --version) echo \"version: 13603 (a46f1ce76)\"; exit 0 ;;\n" +
				"  --help) cat \"" + toPOSIXPathForBash(helpFile) + "\"; exit 0 ;;\n" +
				"  --list-devices) echo \"CUDA0: NVIDIA L4\"; exit 0 ;;\n" +
				"esac\nexit 0\n"
			if err := os.WriteFile(filepath.Join(fakeBin, "llama-server"), []byte(fakeLlama), 0o700); err != nil {
				t.Fatal(err)
			}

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
			draftWrite := ""
			if withDraft {
				draftWrite = `printf '%s\n' "` + toPOSIXPathForBash(draftFile) + `" > "$NEXUS_GGUF_DRAFT_PATH_FILE"; `
			}
			harness := "set -e\n" +
				envSetup.String() +
				strings.Join(outerExports, "\n") + "\n" +
				fmt.Sprintf("export NEXUS_LLAMA_MOCK_WEIGHT_BYTES=%q\n", fmt.Sprintf("%d", mainBytes)) +
				fmt.Sprintf("export NEXUS_LLAMA_MOCK_DRAFT_BYTES=%q\n", fmt.Sprintf("%d", draftBytes)) +
				"export NEXUS_RUN_DIR=\"" + toPOSIXPathForBash(runDir) + "\"\n" +
				"CALL_LOG=\"" + toPOSIXPathForBash(callLog) + "\"\n" +
				": > \"$CALL_LOG\"\n" +
				"python3() {\n" +
				"  case \"$1\" in\n" +
				"    -) cat >/dev/null; printf '%s\\n' \"" + toPOSIXPathForBash(ggufFile) + "\" > \"$NEXUS_GGUF_PATH_FILE\"; " + draftWrite + "return 0 ;;\n" +
				"    -c) case \"$2\" in *\"fcntl.flock\"*) echo \"OK\"; cat >/dev/null; return 0 ;; esac; return 0 ;;\n" +
				"    -m) return 0 ;;\n" +
				"  esac\n  return 0\n}\n" +
				fmt.Sprintf("nvidia-smi() { printf '%%s\\n' %q; return 0; }\n", gpuCSV) +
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

		// 1. L4 24GB 搭载 Muse-Glimmer 15.4GB + DFlash 1.47GB：自动挂载 draft-dflash2 + q8_0 KV + -ngld 99 + n-max 15
		callsL4, outL4 := runCase(t, LlamaParams{
			ModelID: "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", QuantTag: "Q4_K_M", CtxSize: 131072, NGL: 99, Port: 8000,
		}, nil, b13603Help, "23034, 22500", 15400<<20, 1403<<20, true)
		for _, want := range []string{
			"-np 1", "-fa on", "-ctk q8_0 -ctv q8_0",
			"-md ", "--spec-type draft-dflash2", "-ngld 99", "--spec-draft-n-max 15",
		} {
			if !strings.Contains(callsL4, want) {
				t.Errorf("L4 自动 DFlash2 场景缺少 %q，实际:\n%s", want, callsL4)
			}
		}
		if !strings.Contains(outL4, "已自动启用无损投机加速：draft-dflash2") {
			t.Errorf("缺少 DFlash2 中文启用日志，实际:\n%s", outL4)
		}

		// 2. 96GB 大卡自动启用 DFlash2 时保持单槽 -np 1 最大化单路提速；显式 ParallelSlots=2 时严格尊重
		callsG4Auto, _ := runCase(t, LlamaParams{
			ModelID: "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", QuantTag: "Q4_K_M", CtxSize: 16384, NGL: 99, Port: 8000,
		}, nil, b13603Help, "98304, 92160", 15400<<20, 1403<<20, true)
		if !strings.Contains(callsG4Auto, "-np 1") || !strings.Contains(callsG4Auto, "--spec-type draft-dflash2") {
			t.Errorf("大卡自动挂载 DFlash2 时应优先 -np 1 以发挥最高单路速度，实际:\n%s", callsG4Auto)
		}
		callsG4Exp, _ := runCase(t, LlamaParams{
			ModelID: "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", QuantTag: "Q4_K_M", CtxSize: 16384, NGL: 99, Port: 8000, ParallelSlots: 2,
		}, nil, b13603Help, "98304, 92160", 15400<<20, 1403<<20, true)
		if !strings.Contains(callsG4Exp, "-np 2") || !strings.Contains(callsG4Exp, "--spec-type draft-dflash2") {
			t.Errorf("显式 parallel_slots=2 时应尊重 -np 2 并挂载 DFlash2，实际:\n%s", callsG4Exp)
		}

		// 3. 显存紧张时（22500 - 20800 - 1403 = 297 MiB < 1536 MiB）自动跳过 DFlash2 防止 OOM
		callsTight, outTight := runCase(t, LlamaParams{
			ModelID: "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", QuantTag: "Q6_K", CtxSize: 16384, NGL: 99, Port: 8000,
		}, nil, b13603Help, "23034, 22500", 20800<<20, 1403<<20, true)
		if strings.Contains(callsTight, "--spec-type") || strings.Contains(callsTight, "-md ") {
			t.Errorf("显存余量不足时不得强挂 DFlash 导致 OOM，实际:\n%s", callsTight)
		}
		if !strings.Contains(callsTight, "-ctk q8_0 -ctv q8_0") {
			t.Errorf("显存紧凑跳过 DFlash 后仍应开启 q8_0 KV 量化节流显存，实际:\n%s", callsTight)
		}
		if !strings.Contains(outTight, "已自动跳过 DFlash 投机加速") {
			t.Errorf("显存不足跳过 DFlash 应有清晰日志，实际:\n%s", outTight)
		}

		// 4. 仅支持 draft-dflash 的较旧版本自动降级为 draft-dflash
		callsV1, _ := runCase(t, LlamaParams{
			ModelID: "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", QuantTag: "Q4_K_M", CtxSize: 16384, NGL: 99, Port: 8000,
		}, nil, dflashV1OnlyHelp, "23034, 22500", 15400<<20, 1403<<20, true)
		if !strings.Contains(callsV1, "--spec-type draft-dflash") || strings.Contains(callsV1, "draft-dflash2") {
			t.Errorf("仅支持 draft-dflash 时应回退 draft-dflash，实际:\n%s", callsV1)
		}

		// 5. SpecDFlash=off / FlashAttn=off / KVCacheType=off / KVCacheType=q4_0 逃生口校验
		callsOff, _ := runCase(t, LlamaParams{
			ModelID: "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", QuantTag: "Q4_K_M", CtxSize: 16384, NGL: 99, Port: 8000,
			SpecDFlash: "off", FlashAttn: "off",
		}, nil, b13603Help, "23034, 22500", 15400<<20, 1403<<20, true)
		if strings.Contains(callsOff, "--spec-type") || strings.Contains(callsOff, "-ctk") || strings.Contains(callsOff, "-ctv") {
			t.Errorf("SpecDFlash=off 且 FlashAttn=off 时不得追加 DFlash 或 KV 量化参数，实际:\n%s", callsOff)
		}

		callsKVOff, _ := runCase(t, LlamaParams{
			ModelID: "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", QuantTag: "Q4_K_M", CtxSize: 16384, NGL: 99, Port: 8000,
			KVCacheType: "off",
		}, nil, b13603Help, "23034, 22500", 15400<<20, 1403<<20, false)
		if strings.Contains(callsKVOff, "-ctk") || strings.Contains(callsKVOff, "-ctv") {
			t.Errorf("KVCacheType=off 时不得追加 -ctk/-ctv，实际:\n%s", callsKVOff)
		}

		callsKVQ4, _ := runCase(t, LlamaParams{
			ModelID: "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", QuantTag: "Q4_K_M", CtxSize: 8192, NGL: 99, Port: 8000,
			KVCacheType: "q4_0",
		}, nil, b13603Help, "23034, 22500", 15400<<20, 1403<<20, false)
		if !strings.Contains(callsKVQ4, "-ctk q4_0 -ctv q4_0") {
			t.Errorf("显式 KVCacheType=q4_0 应透传 -ctk q4_0 -ctv q4_0，实际:\n%s", callsKVQ4)
		}
	})

	t.Run("非法kv_cache_type与spec_dflash注入值被RenderLlamaLauncher严格拦截", func(t *testing.T) {
		for _, bad := range []LlamaParams{
			{ModelID: "org/m", Port: 8000, KVCacheType: "q8_0;id"},
			{ModelID: "org/m", Port: 8000, KVCacheType: "int2"},
			{ModelID: "org/m", Port: 8000, SpecDFlash: "on$(whoami)"},
			{ModelID: "org/m", Port: 8000, SpecDFlash: "force"},
		} {
			if _, err := RenderLlamaLauncher(bad); err == nil {
				t.Errorf("预期拦截非法参数 %+v，实际放行", bad)
			}
		}
	})
}
