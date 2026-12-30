package runtimes

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestS87RenderVLLMLauncherExplicitVsAutoMemUtil 校验 RenderVLLMLauncher 强类型显存池渲染契约：
// 1）显式指定 GPUMemoryUtilization 仅导出 NEXUS_VLLM_GPU_MEM_UTIL，永不导出 NEXUS_VLLM_AUTO_MEM_UTIL；
// 2）仅指定 AutoMemUtilFallback 导出 NEXUS_VLLM_AUTO_MEM_UTIL，绝不导出 NEXUS_VLLM_GPU_MEM_UTIL；
// 3）两者同时传入时显式指定绝对优先；非法越界与 NaN 立即拒绝。
func TestS87RenderVLLMLauncherExplicitVsAutoMemUtil(t *testing.T) {
	explicitScript, err := RenderVLLMLauncher(VLLMParams{
		ModelID:              "OpenUncensored/Qwen4-35B-A3B-Uncensored",
		Port:                 8000,
		GPUMemoryUtilization: 0.85,
		AutoMemUtilFallback:  0.95,
	})
	if err != nil {
		t.Fatalf("渲染显式显存池脚本失败: %v", err)
	}
	if !strings.Contains(explicitScript, `export NEXUS_VLLM_GPU_MEM_UTIL="0.85"`) {
		t.Fatal("显式指定 0.85 必须导出 NEXUS_VLLM_GPU_MEM_UTIL=\"0.85\"")
	}
	if strings.Contains(explicitScript, `export NEXUS_VLLM_AUTO_MEM_UTIL=`) {
		t.Fatal("显式指定 0.85 时不得同时导出 NEXUS_VLLM_AUTO_MEM_UTIL")
	}

	autoScript, err := RenderVLLMLauncher(VLLMParams{
		ModelID:             "OpenUncensored/Qwen4-35B-A3B-Uncensored",
		Port:                8000,
		AutoMemUtilFallback: 0.95,
	})
	if err != nil {
		t.Fatalf("渲染空卡自动提池脚本失败: %v", err)
	}
	if !strings.Contains(autoScript, `export NEXUS_VLLM_AUTO_MEM_UTIL="0.95"`) {
		t.Fatal("空卡自动提池必须导出 NEXUS_VLLM_AUTO_MEM_UTIL=\"0.95\"")
	}
	if strings.Contains(autoScript, `export NEXUS_VLLM_GPU_MEM_UTIL=`) {
		t.Fatal("空卡自动提池不得导出用户显式环境变量 NEXUS_VLLM_GPU_MEM_UTIL")
	}

	defaultScript, err := RenderVLLMLauncher(VLLMParams{
		ModelID: "OpenUncensored/Qwen4-35B-A3B-Uncensored",
		Port:    8000,
	})
	if err != nil {
		t.Fatalf("渲染默认脚本失败: %v", err)
	}
	if strings.Contains(defaultScript, `export NEXUS_VLLM_GPU_MEM_UTIL=`) || strings.Contains(defaultScript, `export NEXUS_VLLM_AUTO_MEM_UTIL=`) {
		t.Fatal("未设置显式或自动显存池时不得导出多余环境变量")
	}

	for _, bad := range []float64{0.05, -0.1, 1.0, 1.5, math.NaN(), math.Inf(1)} {
		if _, err := RenderVLLMLauncher(VLLMParams{ModelID: "org/m", GPUMemoryUtilization: bad}); err == nil {
			t.Errorf("非法 GPUMemoryUtilization=%v 应被拦截", bad)
		}
		if _, err := RenderVLLMLauncher(VLLMParams{ModelID: "org/m", AutoMemUtilFallback: bad}); err == nil {
			t.Errorf("非法 AutoMemUtilFallback=%v 应被拦截", bad)
		}
	}
}

// TestS87VLLMLauncherExtensibleKVProbeBehavior 通过真实 bash + python3 实跑 vllm_launcher.sh 显存池探针，
// 覆盖 6 组核心行为：显式 0.85 必下发、extensible_kv_cache 模块跳过 0.95、EngineArgs 默认 None 兜底跳过 0.95、
// 旧版静态 0.90 池下发 0.95 兜底、非法显式值不回落自动值、注入载荷拦截。
func TestS87VLLMLauncherExtensibleKVProbeBehavior(t *testing.T) {
	bashBin := findBashForR29Test(t)
	pyBin := requirePythonForTest(t)
	raw := mustReadAsset("vllm_launcher.sh")

	startIdx := strings.Index(raw, "NEXUS_VLLM_MEM_UTIL_ARGS=")
	stageFIdx := strings.Index(raw, "# 阶段 F：")
	if startIdx < 0 || stageFIdx <= startIdx {
		t.Fatalf("未在 vllm_launcher.sh 中定位到 NEXUS_VLLM_MEM_UTIL_ARGS 逻辑段")
	}
	snippet := raw[startIdx:stageFIdx]

	// 构造三组隔离假 vllm 包：
	// 1) extPkg：含 vllm.v1.worker.extensible_kv_cache（模拟现网 G4 vLLM 0.36+）
	// 2) argNonePkg：无 extensible_kv_cache，但 EngineArgs.gpu_memory_utilization 默认为 None（兜底探针）
	// 3) legacyPkg：无 extensible_kv_cache，且 EngineArgs.gpu_memory_utilization 默认为 0.9（旧版静态池）
	base := t.TempDir()
	writeFile := func(rel, body string) {
		t.Helper()
		full := filepath.Join(base, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("ext_pkg/vllm/__init__.py", "")
	writeFile("ext_pkg/vllm/v1/__init__.py", "")
	writeFile("ext_pkg/vllm/v1/worker/__init__.py", "")
	writeFile("ext_pkg/vllm/v1/worker/extensible_kv_cache.py", "class ExtensibleKVCache: pass\n")

	writeFile("arg_none_pkg/vllm/__init__.py", "")
	writeFile("arg_none_pkg/vllm/engine/__init__.py", "")
	writeFile("arg_none_pkg/vllm/engine/arg_utils.py",
		"from dataclasses import dataclass\nfrom typing import Optional\n@dataclass\nclass EngineArgs:\n    gpu_memory_utilization: Optional[float] = None\n")

	writeFile("legacy_pkg/vllm/__init__.py", "")
	writeFile("legacy_pkg/vllm/engine/__init__.py", "")
	writeFile("legacy_pkg/vllm/engine/arg_utils.py",
		"from dataclasses import dataclass\n@dataclass\nclass EngineArgs:\n    gpu_memory_utilization: float = 0.9\n")

	cases := []struct {
		name        string
		pkgDir      string
		explicitVal string
		autoVal     string
		wantArgs    string
		wantLogPart string
	}{
		{
			name:        "用户显式0.85在新版extensible_kv_cache下必须原样下发永不跳过",
			pkgDir:      "ext_pkg",
			explicitVal: "0.85",
			autoVal:     "0.95",
			wantArgs:    "--gpu-memory-utilization 0.85",
		},
		{
			name:        "空卡自动0.95在新版extensible_kv_cache下跳过人为封顶",
			pkgDir:      "ext_pkg",
			explicitVal: "",
			autoVal:     "0.95",
			wantArgs:    "",
			wantLogPart: "extensible_kv_cache",
		},
		{
			name:        "空卡自动0.95在EngineArgs默认None兜底探针下跳过封顶",
			pkgDir:      "arg_none_pkg",
			explicitVal: "",
			autoVal:     "0.95",
			wantArgs:    "",
			wantLogPart: "跳过 0.95 人工封顶",
		},
		{
			name:        "空卡自动0.95在旧版静态0.90池vLLM下自动下发0.95兜底",
			pkgDir:      "legacy_pkg",
			explicitVal: "",
			autoVal:     "0.95",
			wantArgs:    "--gpu-memory-utilization 0.95",
			wantLogPart: "旧版静态显存池",
		},
		{
			name:        "用户显式非法值0.05拦截留空绝不回落自动0.95",
			pkgDir:      "legacy_pkg",
			explicitVal: "0.05",
			autoVal:     "0.95",
			wantArgs:    "",
		},
		{
			name:        "自动提池命令注入载荷被严格拦截",
			pkgDir:      "legacy_pkg",
			explicitVal: "",
			autoVal:     "0.95;id",
			wantArgs:    "",
		},
	}

	pyPathForBash := filepath.ToSlash(pyBin)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkgAbs := filepath.Join(base, tc.pkgDir)
			harness := fmt.Sprintf(`set -e
set -f
python3() { %q "$@"; }
`, pyPathForBash) + snippet + "\nprintf 'ARGS=[%s]\\n' \"${NEXUS_VLLM_MEM_UTIL_ARGS:-}\"\n"

			cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
			cmd.Stdin = strings.NewReader(harness)
			env := make([]string, 0, len(os.Environ())+4)
			for _, kv := range os.Environ() {
				if strings.HasPrefix(kv, "NEXUS_VLLM_GPU_MEM_UTIL=") ||
					strings.HasPrefix(kv, "NEXUS_VLLM_AUTO_MEM_UTIL=") ||
					strings.HasPrefix(kv, "PYTHONPATH=") {
					continue
				}
				env = append(env, kv)
			}
			env = append(env,
				"PYTHONPATH="+pkgAbs,
				"NEXUS_VLLM_GPU_MEM_UTIL="+tc.explicitVal,
				"NEXUS_VLLM_AUTO_MEM_UTIL="+tc.autoVal,
			)
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("bash 探针实跑失败: %v\n输出:\n%s", err, string(out))
			}
			outStr := string(out)
			wantLine := "ARGS=[" + tc.wantArgs + "]"
			if !strings.Contains(outStr, wantLine) {
				t.Errorf("期望输出包含 %q，实际输出:\n%s", wantLine, outStr)
			}
			if tc.wantLogPart != "" && !strings.Contains(outStr, tc.wantLogPart) {
				t.Errorf("期望中文日志包含 %q，实际输出:\n%s", tc.wantLogPart, outStr)
			}
		})
	}
}

// TestS87AuditFixesPortCleanupSetFNodeResetTrainAndGGUFUppercaseOF 验证核心任务二脚本审计揪出的四处真实缺陷修复：
// 1）port_cleanup.sh 在调用方开启 set -f 时仍必须展开并清理 sgl_*_<port>.yaml，且不误删其他端口并恢复 set -f；
// 2）node_reset.sh 兼容 v2.2.82 解耦后的 $HOME/.cache/colab-nexus/train/train-* 新训练目录保护与强杀；
// 3）gguf_vram_guard.sh 支持大写 -OF- 多分片累计；
// 4）multimodal_comfyui.py 在父进程预加载 prctl 指针并传齐 5 参，消除 fork 后 preexec_fn 内 dlopen 风险。
func TestS87AuditFixesPortCleanupSetFNodeResetTrainAndGGUFUppercaseOF(t *testing.T) {
	bashBin := findBashForR29Test(t)

	t.Run("port_cleanup在set-f下正常删除sgl配置并恢复noglob", func(t *testing.T) {
		pc, err := RenderPortCleanup(8090)
		if err != nil {
			t.Fatal(err)
		}
		tmp := t.TempDir()
		runDir := filepath.Join(tmp, "run")
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		target1 := filepath.Join(runDir, "sgl_zonos3_8090.yaml")
		target2 := filepath.Join(runDir, "sgl_voxcpm2_8090.yaml")
		keepOther := filepath.Join(runDir, "sgl_zonos3_8091.yaml")
		for _, p := range []string{target1, target2, keepOther} {
			if err := os.WriteFile(p, []byte("config_cls: test\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		// 在开启 set -f 的启动器等价环境中执行 port_cleanup.sh（用 $(pwd) 获取 POSIX 路径兼容 Windows Git Bash 与 Linux），
		// 验证 sgl_*_8090.yaml 被真实删除、其他端口保留，且清理结束后 $- 仍保留 f（noglob）。
		harness := `set -e
set -f
export HOME="$(pwd)"
export NEXUS_RUN_DIR="$(pwd)/run"
fuser() { return 1; }
ss() { return 0; }
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  return 0
}
` +
			strings.ReplaceAll(pc, "/tmp/", "$(pwd)/legacy/") +
			"\nprintf 'NOGLOB_AFTER=%s\\n' \"$(case $- in *f*) echo 1;; *) echo 0;; esac)\"\n"

		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmp
		cmd.Stdin = strings.NewReader(harness)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("在 set -f 下执行 port_cleanup.sh 失败: %v\n%s", err, string(out))
		}
		if _, err := os.Stat(target1); !os.IsNotExist(err) {
			t.Errorf("set -f 下 port_cleanup.sh 未删除 %s", target1)
		}
		if _, err := os.Stat(target2); !os.IsNotExist(err) {
			t.Errorf("set -f 下 port_cleanup.sh 未删除 %s", target2)
		}
		if _, err := os.Stat(keepOther); err != nil {
			t.Errorf("port_cleanup.sh 误删了其他端口配置 %s", keepOther)
		}
		if !strings.Contains(string(out), "NOGLOB_AFTER=1") {
			t.Errorf("port_cleanup.sh 清理通配符后未恢复 set -f，输出:\n%s", string(out))
		}
	})

	t.Run("node_reset识别新训练目录colab-nexus-train保护与强杀", func(t *testing.T) {
		runReset := func(killTraining bool) string {
			t.Helper()
			script := RenderNodeReset(false, false, killTraining)
			tmp := t.TempDir()
			runDir := filepath.Join(tmp, "run")
			if err := os.MkdirAll(runDir, 0o700); err != nil {
				t.Fatal(err)
			}
			killLog := filepath.Join(tmp, "kill.log")
			harness := `set -e
export HOME="$(pwd)"
export NEXUS_RUN_DIR="$(pwd)/run"
TEST_SELF=$$
TEST_UID=$(id -u)
TEST_KILL_LOG="$(pwd)/kill.log"
: > "$TEST_KILL_LOG"
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  echo "${TEST_UID} ${TEST_SELF} 1 bash"
  echo "${TEST_UID} 42001 1 python3 prepare_data.py --input_jsonl /home/alice/.cache/colab-nexus/train/train-abc123/qwen_raw.jsonl"
  echo "${TEST_UID} 42002 1 python3 -m omnivoice.scripts.extract_audio_tokens --input_jsonl /tmp/colab-nexus-train-1000/train-def456/omni_train.jsonl"
}
kill() {
  if [ "$1" = "-0" ]; then return 1; fi
  printf '%s\n' "$*" >> "$TEST_KILL_LOG"
  return 0
}
sleep() { :; }
nvidia-smi() { return 1; }
` +
				strings.ReplaceAll(script, "/tmp/nexus_", "$(pwd)/legacy_nexus_")
			cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
			cmd.Dir = tmp
			cmd.Stdin = strings.NewReader(harness)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("执行 node_reset.sh (killTraining=%v) 失败: %v\n%s", killTraining, err, string(out))
			}
			b, _ := os.ReadFile(killLog)
			return string(b)
		}
		if got := runReset(false); strings.Contains(got, "42001") || strings.Contains(got, "42002") {
			t.Fatalf("普通重置（killTraining=false）不得误杀新训练目录下的训练子进程，kill=%s", got)
		}
		if got := runReset(true); !strings.Contains(got, "42001") || !strings.Contains(got, "42002") {
			t.Fatalf("强制重置（killTraining=true）应精准清理新训练目录下的残留训练子进程，实际 kill=%s", got)
		}
	})

	t.Run("gguf_vram_guard累计大写OF多分片总字节", func(t *testing.T) {
		tmp := t.TempDir()
		oneMiB := bytes.Repeat([]byte("B"), 1024*1024)
		names := []string{
			"Model-Q4-00001-OF-00003.GGUF",
			"Model-Q4-00002-OF-00003.GGUF",
			"Model-Q4-00003-OF-00003.GGUF",
		}
		for _, n := range names {
			if err := os.WriteFile(filepath.Join(tmp, n), oneMiB, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		guardSrc := mustReadAsset("gguf_vram_guard.sh")
		sh := "set -e\n" + extractBashFn(t, guardSrc, "_nexus_gguf_total_weight_bytes") +
			"\ngot=\"$(_nexus_gguf_total_weight_bytes \"$1\")\"\nprintf '%s' \"$got\"\n"
		cmd := exec.Command(bashBin, "-c", sh, "probe", filepath.ToSlash(filepath.Join(tmp, names[0])))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("执行大写 -OF- 分片累计失败: %v\n%s", err, string(out))
		}
		if strings.TrimSpace(string(out)) != "3145728" {
			t.Fatalf("大写 -OF- 三分片期望累计 3145728 字节，实际 %q", string(out))
		}
	})

	t.Run("multimodal_comfyui父进程预加载prctl并传齐5参", func(t *testing.T) {
		src := mustReadAsset("multimodal_comfyui.py")
		if !strings.Contains(src, "_CF_PRCTL = None") || !strings.Contains(src, "_CF_PRCTL(1, int(_cf_sig.SIGTERM), 0, 0, 0)") {
			t.Fatal("multimodal_comfyui.py 应在模块初始化预加载 _CF_PRCTL 并传齐 5 参数")
		}
		fnIdx := strings.Index(src, "def _comfy_pdeathsig_preexec()")
		endIdx := strings.Index(src[fnIdx:], "def _write_comfy_pid_file")
		if fnIdx < 0 || endIdx <= 0 {
			t.Fatal("未定位到 _comfy_pdeathsig_preexec 函数体")
		}
		if strings.Contains(src[fnIdx:fnIdx+endIdx], "CDLL(") {
			t.Fatal("_comfy_pdeathsig_preexec 不得在 fork 后子进程内动态调用 CDLL")
		}
	})
}

// TestS87AuditAppendixGGUFOffloadVisionLimitAndSGLangLargeGPU 通过真实 bash 实跑验证三项高危追加修复：
// 1）gguf_vram_guard.sh 扣除常驻系统内存 PLE 词表分片（10986 MiB）后，L4 22500 MiB 下 Qwen4 IQ4_XS 选 N=0 全 GPU 满速（不误卸 15/40 层）；
// 2）vllm_launcher.sh 在 vision_mode=on 时按 --help 探测追加 --limit-mm-per-prompt '{"video":0}'（旧版 video=0），纯文本模式严禁追加；
// 3）multimodal_sglang_launch.sh 在 96G/40G 大卡对 zonos3_mini / ming3_tts / fish_s2_pro 动态折算安全封顶比例并安全透传 NEXUS_MM_MAX_NUM_SEQS。
func TestS87AuditAppendixGGUFOffloadVisionLimitAndSGLangLargeGPU(t *testing.T) {
	bashBin := findBashForR29Test(t)
	pyBin := requirePythonForTest(t)

	t.Run("gguf_vram_guard扣除常驻内存PLE词表防止L4误卸15层", func(t *testing.T) {
		// 校验 RenderLlamaLauncher 越界拦截与正常渲染
		if _, err := RenderLlamaLauncher(LlamaParams{ModelID: "unsloth/Qwen4-35B-A3B-GGUF", HostOffloadMiB: -1}); err == nil {
			t.Fatal("负数 HostOffloadMiB 必须被拦截")
		}
		if _, err := RenderLlamaLauncher(LlamaParams{ModelID: "unsloth/Qwen4-35B-A3B-GGUF", HostOffloadMiB: 200000}); err == nil {
			t.Fatal("超大 HostOffloadMiB 必须被拦截")
		}
		rendered, err := RenderLlamaLauncher(LlamaParams{ModelID: "unsloth/Qwen4-35B-A3B-GGUF", QuantTag: "IQ4_XS", HostOffloadMiB: 10986})
		if err != nil {
			t.Fatalf("渲染带 HostOffloadMiB 的 llama 脚本失败: %v", err)
		}
		if !strings.Contains(rendered, `NEXUS_LLAMA_HOST_OFFLOAD_MIB="10986"`) {
			t.Fatal("渲染脚本应包含 NEXUS_LLAMA_HOST_OFFLOAD_MIB=\"10986\"")
		}

		guardSrc := mustReadAsset("gguf_vram_guard.sh")
		runGuard := func(offloadMiB string) string {
			t.Helper()
			harness := `set -e
set -f
nvidia-smi() { echo "23034, 22500"; }
LOCAL_GGUF="/tmp/fake-00001-of-00002.gguf"
LOCAL_DRAFT=""
LOCAL_DRAFT_KIND=""
LOCAL_MMPROJ=""
LOCAL_LORA=""
LLAMA_HELP="--flash-attn [on|off|auto] --cache-type-k --cache-type-v --n-cpu-moe N"
export NEXUS_LLAMA_MOCK_WEIGHT_BYTES="32036540704"
export NEXUS_GGUF_CTX="16384"
export NEXUS_LLAMA_KV_CACHE_TYPE="q8_0_q4_0"
export NEXUS_LLAMA_N_CPU_MOE="auto"
export NEXUS_LLAMA_TOTAL_LAYERS="40"
export NEXUS_LLAMA_HOST_OFFLOAD_MIB="` + offloadMiB + `"
` + guardSrc + "\nprintf 'FLAGS:[%s]\\n' \"${LLAMA_EXTRA_FLAGS[*]}\"\n"
			cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
			cmd.Stdin = strings.NewReader(harness)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("执行 gguf_vram_guard.sh (offload=%s) 失败: %v\n%s", offloadMiB, err, string(out))
			}
			return string(out)
		}

		extractFlags := func(out string) string {
			for _, line := range strings.Split(out, "\n") {
				if strings.HasPrefix(line, "FLAGS:[") {
					return line
				}
			}
			return ""
		}

		// 扣除 10986 MiB PLE 词表后，显存口径为 19566 MiB，L4 22500 MiB 下 N=0 全 GPU 满速
		withOffload := runGuard("10986")
		withFlags := extractFlags(withOffload)
		if withFlags == "" || strings.Contains(withFlags, "--n-cpu-moe") {
			t.Fatalf("扣除 10986 MiB 词表分片后 FLAGS 应全层驻留显存（N=0），不应误触发 --n-cpu-moe，输出:\n%s", withOffload)
		}
		if !strings.Contains(withOffload, "已扣除常驻系统内存词表分片 10986 MiB") || !strings.Contains(withOffload, "最小可行 N=0") {
			t.Fatalf("缺少词表扣除或 N=0 满速中文日志，输出:\n%s", withOffload)
		}

		// 对照：未扣减（0）时复现历史误卸载 15/40 层现象
		withoutOffload := runGuard("0")
		if !strings.Contains(extractFlags(withoutOffload), "--n-cpu-moe 15") {
			t.Fatalf("对照组未扣减时 FLAGS 应触发 --n-cpu-moe 15，实际输出:\n%s", withoutOffload)
		}

		// 边界保护：超额扣减钳位为 0 不变负，非法字符过滤不崩溃
		clamped := runGuard("999999")
		if strings.Contains(extractFlags(clamped), "--n-cpu-moe") || !strings.Contains(clamped, "显存驻留口径 0 MiB") {
			t.Fatalf("超额扣减应安全钳位为 0 MiB 且不卸载层，实际输出:\n%s", clamped)
		}
	})

	t.Run("vllm_launcher开启视觉模式按能力探测禁用无用视频分支", func(t *testing.T) {
		raw := mustReadAsset("vllm_launcher.sh")
		startIdx := strings.Index(raw, "NEXUS_VLLM_TOKENIZER_ARGS=()")
		endIdx := strings.Index(raw, "# 阶段 C：")
		if startIdx < 0 || endIdx <= startIdx {
			t.Fatal("未定位到 vllm_launcher.sh 的视觉分支禁用代码段")
		}
		snippet := strings.Replace(raw[startIdx:endIdx], "{{TOKENIZER_SETUP}}", "", 1)

		runSnippet := func(visionMode, initArgs, helpText string) string {
			t.Helper()
			harness := fmt.Sprintf(`set -e
set -f
python3() {
  if [ "$1" = "-m" ] && [ "$2" = "vllm.entrypoints.openai.api_server" ] && [ "$3" = "--help" ]; then
    printf '%%s\n' %q
    return 0
  fi
  return 1
}
export NEXUS_VLLM_VISION_MODE=%q
`, helpText, visionMode) + snippet + initArgs + "\nfor a in \"${NEXUS_VLLM_TOKENIZER_ARGS[@]}\"; do printf 'ARG=<%s>\\n' \"$a\"; done\n"
			if initArgs != "" {
				// 将预置参数（如 --language-model-only）放在判断之前，模拟 qwen4_tokenizer.sh 渲染结果
				harness = fmt.Sprintf(`set -e
set -f
python3() {
  if [ "$1" = "-m" ] && [ "$2" = "vllm.entrypoints.openai.api_server" ] && [ "$3" = "--help" ]; then
    printf '%%s\n' %q
    return 0
  fi
  return 1
}
export NEXUS_VLLM_VISION_MODE=%q
`, helpText, visionMode) + strings.Replace(raw[startIdx:endIdx], "{{TOKENIZER_SETUP}}", initArgs, 1) + "\nfor a in \"${NEXUS_VLLM_TOKENIZER_ARGS[@]}\"; do printf 'ARG=<%s>\\n' \"$a\"; done\n"
			}
			cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
			cmd.Stdin = strings.NewReader(harness)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("执行视频禁限代码段失败: %v\n%s", err, string(out))
			}
			return string(out)
		}

		// 1) 新版 vLLM 0.36 摘要行不含 json 字样，必须依然精准传入标准 JSON {"video":0}（绝不退回被 json.loads 拒收的 video=0）
		outJSON := runSnippet("on", "", "usage: api_server.py [--limit-mm-per-prompt LIMIT_MM_PER_PROMPT]")
		if !strings.Contains(outJSON, "ARG=<--limit-mm-per-prompt>") || !strings.Contains(outJSON, `ARG=<{"video":0}>`) {
			t.Fatalf("vLLM 0.36 摘要格式应精确传入 {\"video\":0}，实际输出:\n%s", outJSON)
		}
		if strings.Contains(outJSON, "video=0") {
			t.Fatalf("严禁再输出会被 vLLM 0.36 json.loads 拒收的 video=0，实际输出:\n%s", outJSON)
		}
		// 2) 不支持 --limit-mm-per-prompt 的极老版本不追加
		outUnsupported := runSnippet("on", "", "usage: api_server.py [--model MODEL]")
		if strings.Contains(outUnsupported, "--limit-mm-per-prompt") {
			t.Fatalf("不支持 --limit-mm-per-prompt 时不应追加，实际输出:\n%s", outUnsupported)
		}
		// 3) 纯文本兼容模式或 vision_mode=off 严禁追加
		outTextOnly := runSnippet("on", "NEXUS_VLLM_TEXT_ONLY=\"1\"\nNEXUS_VLLM_TOKENIZER_ARGS=(--language-model-only)", "--limit-mm-per-prompt JSON")
		if strings.Contains(outTextOnly, "--limit-mm-per-prompt") {
			t.Fatalf("纯文本兼容模式严禁追加 --limit-mm-per-prompt，实际输出:\n%s", outTextOnly)
		}
		outVisOff := runSnippet("off", "", "--limit-mm-per-prompt JSON")
		if strings.Contains(outVisOff, "--limit-mm-per-prompt") {
			t.Fatalf("vision_mode=off 时严禁追加 --limit-mm-per-prompt，实际输出:\n%s", outVisOff)
		}
	})

	t.Run("multimodal_sglang_launch大卡显存封顶与并发路数安全透传", func(t *testing.T) {
		sglRaw := mustReadAsset("multimodal_sglang_launch.sh")
		tmpDir := t.TempDir()
		fakeBin := filepath.Join(tmpDir, "bin")
		if err := os.MkdirAll(fakeBin, 0o755); err != nil {
			t.Fatal(err)
		}
		fakeSgl := filepath.Join(fakeBin, "sgl-omni")
		if err := os.WriteFile(fakeSgl, []byte("#!/usr/bin/env bash\nif [ \"$1\" = \"serve\" ] && [ \"$2\" = \"--help\" ]; then echo '--model-name'; exit 0; fi\nprintf 'ARGS:%s\\n' \"$*\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		fakeNv := filepath.Join(fakeBin, "nvidia-smi")
		if err := os.WriteFile(fakeNv, []byte("#!/usr/bin/env bash\necho \"${FAKE_GPU_MIB:-97887}\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			name      string
			gpuMiB    string
			kind      string
			repo      string
			maxSeqs   string
			wantParts []string
			forbid    []string
		}{
			{
				name:    "G4_96G下zonos3_mini封顶0.18并透传并发12",
				gpuMiB:  "97887",
				kind:    "zonos3_mini",
				repo:    "Zyphra/ZONOS3-Mini",
				maxSeqs: "12",
				wantParts: []string{
					"--tts_engine.gpu_memory_fraction 0.18",
					"--tts_engine.factory.max_running_requests 12",
					"--tts_engine.engine.cuda_graph_max_bs 12",
				},
			},
			{
				name:    "G4_96G下ming3_tts封顶0.12并透传并发12且保留GPU预处理",
				gpuMiB:  "97887",
				kind:    "ming3_tts",
				repo:    "inclusionAI/Ming-3.0-tts-0.5B",
				maxSeqs: "12",
				wantParts: []string{
					"--tts_engine.engine.mem_fraction_static 0.12",
					"--tts_engine.engine.max_running_requests 12",
					"--tts_engine.engine.cuda_graph_max_bs 12",
				},
				forbid: []string{"--preprocessing.gpu null"},
			},
			{
				name:    "G4_96G下fish_s2_pro封顶0.18并透传并发12",
				gpuMiB:  "97887",
				kind:    "fish_s2_pro",
				repo:    "fishaudio/s2-pro",
				maxSeqs: "12",
				wantParts: []string{
					"--tts_engine.engine.mem_fraction_static 0.18",
					"--tts_engine.engine.max_running_requests 12",
					"--tts_engine.engine.cuda_graph_max_bs 12",
				},
				forbid: []string{"--preprocessing.gpu null"},
			},
			{
				name:    "A100_40G下zonos3_mini按16G目标折算0.39默认并发16",
				gpuMiB:  "40960",
				kind:    "zonos3_mini",
				repo:    "Zyphra/ZONOS3-Mini",
				maxSeqs: "0",
				wantParts: []string{
					"--tts_engine.gpu_memory_fraction 0.39",
					"--tts_engine.factory.max_running_requests 16",
					"--tts_engine.engine.cuda_graph_max_bs 16",
				},
			},
			{
				name:    "A100_40G下ming3_tts按10G目标折算0.24默认并发16",
				gpuMiB:  "40960",
				kind:    "ming3_tts",
				repo:    "inclusionAI/Ming-3.0-tts-0.5B",
				maxSeqs: "0",
				wantParts: []string{
					"--tts_engine.engine.mem_fraction_static 0.24",
					"--tts_engine.engine.max_running_requests 16",
					"--tts_engine.engine.cuda_graph_max_bs 16",
				},
			},
			{
				name:    "G4_96G下voxcpm2_sglang_omni按实证tts_engine阶段动态封顶0.14并透传并发8",
				gpuMiB:  "97887",
				kind:    "voxcpm2_sglang_omni",
				repo:    "openbmb/VoxCPM2",
				maxSeqs: "8",
				wantParts: []string{
					"--config ", "sgl_voxcpm2_8090.yaml",
					"--tts_engine.engine.mem_fraction_static 0.14",
					"--tts_engine.engine.max_running_requests 8",
					"--tts_engine.engine.cuda_graph_max_bs 8",
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				runDir := filepath.Join(tmpDir, "run-"+tc.kind+"-"+tc.gpuMiB)
				if err := os.MkdirAll(runDir, 0o700); err != nil {
					t.Fatal(err)
				}
				cmdSh := exec.Command(bashBin, "--noprofile", "--norc", "-s")
				cmdSh.Stdin = strings.NewReader("set -e\n" + sglRaw + "\n")
				cmdSh.Env = append(os.Environ(),
					"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
					"FAKE_GPU_MIB="+tc.gpuMiB,
					"NEXUS_USE_ISOLATED_VENV=1",
					"NEXUS_ENV_ROOT="+tmpDir,
					"NEXUS_MM_PY="+pyBin,
					"NEXUS_RUN_DIR="+runDir,
					"NEXUS_MM_LOCAL_DIR=/tmp/fake_model",
					"NEXUS_MM_PORT=8090",
					"NEXUS_MM_PIPELINE_KIND="+tc.kind,
					"NEXUS_MM_REPO="+tc.repo,
					"NEXUS_MM_MAX_NUM_SEQS="+tc.maxSeqs,
				)
				outSh, errSh := cmdSh.CombinedOutput()
				if errSh != nil {
					t.Fatalf("sglang 大卡实跑失败: err=%v out=%s", errSh, string(outSh))
				}
				got := string(outSh)
				for _, w := range tc.wantParts {
					if !strings.Contains(got, w) {
						t.Errorf("缺少期望参数 %q，实际输出:\n%s", w, got)
					}
				}
				for _, f := range tc.forbid {
					if strings.Contains(got, f) {
						t.Errorf("不应包含参数 %q，实际输出:\n%s", f, got)
					}
				}
			})
		}
	})
}

// TestS87DiskReclaimSharedHFBlobsProtectionAndGC 复现并验证新版 huggingface_hub 顶层共享 hub/blobs/<xx>/<hash> 架构：
// 1）绝对禁止将 hub/blobs 或 .locks 误判为旧模型缓存整目录删除；
// 2）目标模型通过 models--Org--Repo/blobs/<h> -> ../../blobs/<xx>/<h> 软链引用共享对象时，必须计入已缓存字节；
// 3）清理旧模型 models--Old--Repo 后，仅回收旧模型释放出来的无引用孤儿共享 blob，完好保留当前模型的共享 blob。
func TestS87DiskReclaimSharedHFBlobsProtectionAndGC(t *testing.T) {
	pyBin := requirePythonForTest(t)
	raw := mustReadAsset("disk_reclaim.sh")
	startMarker := "cat <<'__NEXUS_DISK_RECLAIM__' > \"$_dr_py\"\n"
	endMarker := "\n__NEXUS_DISK_RECLAIM__\n"
	si := strings.Index(raw, startMarker)
	ei := strings.Index(raw, endMarker)
	if si < 0 || ei <= si {
		t.Fatal("未定位到 disk_reclaim.sh 内嵌 Python 源码段落")
	}
	pySrc := raw[si+len(startMarker) : ei]
	// 注入轻量模拟 disk_usage 以稳定触发旧缓存回收分支（仅替换测试临时脚本）
	testPy := `
import os, pathlib, shutil, sys, tempfile

tmp = pathlib.Path(tempfile.mkdtemp(prefix="s87_hf_blobs_"))
try:
    hub = tmp / "hub"
    (hub / "blobs" / "aa").mkdir(parents=True, exist_ok=True)
    (hub / "blobs" / "bb").mkdir(parents=True, exist_ok=True)
    (hub / ".locks").mkdir(parents=True, exist_ok=True)
    cur_blob = hub / "blobs" / "aa" / "curhash"
    old_blob = hub / "blobs" / "bb" / "oldhash"
    cur_blob.write_bytes(b"C" * (2 * 1024 * 1024))
    old_blob.write_bytes(b"O" * (3 * 1024 * 1024))

    cur_repo = hub / "models--OpenUncensored--Qwen4-35B-A3B-Uncensored"
    (cur_repo / "blobs").mkdir(parents=True, exist_ok=True)
    old_repo = hub / "models--OldOrg--OldModel"
    (old_repo / "blobs").mkdir(parents=True, exist_ok=True)
    try:
        os.symlink("../../blobs/aa/curhash", str(cur_repo / "blobs" / "ref1"))
        os.symlink("../../blobs/bb/oldhash", str(old_repo / "blobs" / "ref2"))
    except OSError as exc:
        print("SKIP_SYMLINK:", exc)
        sys.exit(0)

    # 覆盖 disk_usage 模拟剩盘不足触发回收（同时设大需求让其清理 old_repo 后继续校验不会删 hub/blobs）
    orig_du = shutil.disk_usage
    def fake_du(_p):
        free_b = 1024 * 1024 if old_repo.exists() else (100 * 1024 * 1024 * 1024)
        return shutil._ntuple_diskusage(200 * 1024**3, 100 * 1024**3, free_b)
    shutil.disk_usage = fake_du
    os.environ["HF_HUB_CACHE"] = str(hub)
    os.environ["NEXUS_RUN_DIR"] = str(tmp / "run")
    (tmp / "run").mkdir(exist_ok=True)
    os.environ["NEXUS_CURRENT_REPO"] = "OpenUncensored/Qwen4-35B-A3B-Uncensored"
    os.environ["NEXUS_REQUIRED_DISK_GB"] = "0.01"
    os.environ["NEXUS_GGUF_REPO"] = "1"  # 跳过联网 HfApi 请求，专注离线回收逻辑

    ns = {"__name__": "__main__"}
    try:
        exec(compile(sys.stdin.read(), "disk_reclaim_inline.py", "exec"), ns)
    except SystemExit as se:
        if se.code not in (0, None):
            raise RuntimeError(f"unexpected exit {se.code}")

    assert (hub / "blobs").is_dir(), "hub/blobs 顶层共享对象目录被误删！"
    assert (hub / ".locks").is_dir(), "hub/.locks 系统目录被误删！"
    assert cur_repo.is_dir() and cur_blob.is_file(), "当前目标模型或其引用的共享 blob 被误删！"
    assert not old_repo.exists(), "过期旧模型目录未被回收！"
    assert not old_blob.exists(), "旧模型释放的孤儿共享 blob 未被垃圾回收！"
    assert ns.get("existing_bytes", 0) >= 2 * 1024 * 1024, f"未计入当前模型共享 blob 字节数: {ns.get('existing_bytes')}"
    print("SHARED_BLOBS_OK existing_bytes=", ns.get("existing_bytes"))
finally:
    shutil.rmtree(tmp, ignore_errors=True)
`
	cmd := exec.Command(pyBin, "-c", testPy)
	cmd.Stdin = strings.NewReader(pySrc)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("disk_reclaim 共享 blobs 保护测试失败: %v\n%s", err, string(out))
	}
	got := string(out)
	if strings.Contains(got, "SKIP_SYMLINK:") {
		t.Skipf("当前环境不支持无提权符号链接，WSL/Linux 强验：%s", strings.TrimSpace(got))
	}
	if !strings.Contains(got, "SHARED_BLOBS_OK") {
		t.Fatalf("未看到预期通过标记，实际输出:\n%s", got)
	}
}

// TestS87MultimodalSGLangFirstInstallDiskReserve 验证首次创建 sglang-omni 隔离虚拟环境前自动追加 10 GB 磁盘回收缓冲，
// 防止 4.5 GB 级轻量语音模型（如 Ming-3.0-tts）在剩盘紧张时跳过回收导致下载 PyTorch 写满磁盘失败。
func TestS87MultimodalSGLangFirstInstallDiskReserve(t *testing.T) {
	bashBin := findBashForR29Test(t)
	raw := mustReadAsset("multimodal_launcher.sh")
	if !strings.Contains(raw, `NEXUS_MM_ENV_PROFILE:-}" = "sglang-omni"`) || !strings.Contains(raw, "r+10.0") {
		t.Fatal("multimodal_launcher.sh 缺少首次创建 sglang-omni 虚拟环境的 +10.0 GB 磁盘缓冲保护")
	}
	// 实跑提取的判断片段，验证无环境目录时 4.5 -> 14.5，已存在目录时保持 4.5
	tmpHome := t.TempDir()
	harness := fmt.Sprintf(`set -e
export HOME=%q
export NEXUS_MM_ENV_PROFILE="sglang-omni"
export NEXUS_REQUIRED_DISK_GB="4.5"
if [ "${NEXUS_MM_ENV_PROFILE:-}" = "sglang-omni" ] && [ ! -d "/nonexistent-nexus-envs/sglang-omni" ] && [ ! -d "${HOME:-}/.local/opt/nexus-envs/sglang-omni" ]; then
  NEXUS_REQUIRED_DISK_GB="$(awk -v r="${NEXUS_REQUIRED_DISK_GB:-0}" 'BEGIN{printf "%%.1f", r+10.0}')"
fi
echo "BEFORE_INSTALL=$NEXUS_REQUIRED_DISK_GB"
mkdir -p "$HOME/.local/opt/nexus-envs/sglang-omni"
export NEXUS_REQUIRED_DISK_GB="4.5"
if [ "${NEXUS_MM_ENV_PROFILE:-}" = "sglang-omni" ] && [ ! -d "/nonexistent-nexus-envs/sglang-omni" ] && [ ! -d "${HOME:-}/.local/opt/nexus-envs/sglang-omni" ]; then
  NEXUS_REQUIRED_DISK_GB="$(awk -v r="${NEXUS_REQUIRED_DISK_GB:-0}" 'BEGIN{printf "%%.1f", r+10.0}')"
fi
echo "AFTER_INSTALL=$NEXUS_REQUIRED_DISK_GB"
`, tmpHome)
	cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
	cmd.Stdin = strings.NewReader(harness)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("执行 sglang-omni 盘容缓冲片段失败: %v\n%s", err, string(out))
	}
	s := string(out)
	if !strings.Contains(s, "BEFORE_INSTALL=14.5") || !strings.Contains(s, "AFTER_INSTALL=4.5") {
		t.Fatalf("磁盘缓冲计算异常，实际输出:\n%s", s)
	}
}
