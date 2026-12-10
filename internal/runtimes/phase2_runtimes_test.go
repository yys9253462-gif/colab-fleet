// 包 runtimes 阶段二修复正反向单元测试：视频默认步数/分辨率生效、torch.inference_mode()、
// 原生 -FP8 仓不强塞 --quantization fp8、HF_TOKEN 透传与防注入、全后台化 runner 与探针识别。
package runtimes

import (
	"os/exec"
	"strings"
	"testing"
)

func TestPhase2NativeFP8HFTokenAndBackgroundRunners(t *testing.T) {
	// 1. 原生 -FP8 模型仓不得强塞 --quantization fp8
	nativeFP8Script, err := RenderVLLMLauncher(VLLMParams{
		ModelID:       "Qwen/Qwen3.5-397B-A17B-FP8",
		Port:          8000,
		MaxModelLen:   32768,
		SelectedQuant: "fp8",
		HFToken:       "FAKE-HF-TOKEN-TEST-ONLY",
	})
	if err != nil {
		t.Fatalf("渲染原生 FP8 脚本失败: %v", err)
	}
	if strings.Contains(nativeFP8Script, `NEXUS_VLLM_QUANT_FLAGS="--quantization fp8"`) {
		t.Fatal("原生 -FP8 仓库绝不应强塞 --quantization fp8")
	}
	if !strings.Contains(nativeFP8Script, `NEXUS_VLLM_QUANT_FLAGS=""`) {
		t.Fatal("原生 -FP8 仓库的 QUANT_FLAGS 应为空")
	}
	if !strings.Contains(nativeFP8Script, `NEXUS_HF_TOKEN="FAKE-HF-TOKEN-TEST-ONLY"`) || !strings.Contains(nativeFP8Script, "HUGGING_FACE_HUB_TOKEN") {
		t.Fatal("vLLM 启动脚本未透传 HF_TOKEN / HUGGING_FACE_HUB_TOKEN")
	}
	if !strings.Contains(nativeFP8Script, `nohup bash "$RUNNER_SCRIPT"`) {
		t.Fatal("vLLM 启动脚本未将重型安装与启动并入后台 runner")
	}

	// 2. 非原生 FP8 模型仓传 fp8 时仍必须输出 --quantization fp8
	regularFP8Script, err := RenderVLLMLauncher(VLLMParams{
		ModelID:       "Qwen/Qwen3-32B",
		Port:          8000,
		SelectedQuant: "fp8",
	})
	if err != nil {
		t.Fatalf("渲染普通模型 FP8 脚本失败: %v", err)
	}
	if !strings.Contains(regularFP8Script, `NEXUS_VLLM_QUANT_FLAGS="--quantization fp8"`) {
		t.Fatal("非原生 FP8 模型仓显式选择 fp8 时应保留 --quantization fp8")
	}

	// 3. llama-server 与多模态启动脚本均透传 HF_TOKEN 且走后台 runner
	llamaS, err := RenderLlamaLauncher(LlamaParams{
		ModelID: "unsloth/GLM-4.7-Flash-GGUF",
		Port:    8001,
		HFToken: "FAKE-HF-LLAMA-TEST-ONLY",
	})
	if err != nil || !strings.Contains(llamaS, `NEXUS_HF_TOKEN="FAKE-HF-LLAMA-TEST-ONLY"`) || !strings.Contains(llamaS, `nohup bash "$RUNNER_SCRIPT"`) {
		t.Fatalf("llama-server 启动脚本未正确透传 HF_TOKEN 或未后台化: err=%v", err)
	}

	mmS, err := RenderMultimodalLauncher(MultimodalParams{
		Modality:   "video",
		ModelID:    "Wan-AI/Wan2.2-T2V-A14B-Diffusers",
		Port:       8200,
		Steps:      16,
		Resolution: "", // 视频不传分辨率时不得被强塞 1024x1024
		HFToken:    "FAKE-HF-MM-TEST-ONLY",
	})
	if err != nil {
		t.Fatalf("渲染多模态视频脚本失败: %v", err)
	}
	if !strings.Contains(mmS, `NEXUS_MM_RESOLUTION=""`) {
		t.Fatal("视频模态未传分辨率时不应强行覆盖为 1024x1024")
	}
	if !strings.Contains(mmS, `NEXUS_HF_TOKEN="FAKE-HF-MM-TEST-ONLY"`) || !strings.Contains(mmS, `nohup bash "$RUNNER_SCRIPT"`) {
		t.Fatal("多模态脚本未透传 HF_TOKEN 或未后台化")
	}

	// 4. 反向拦截：HF_TOKEN 注入元字符必须报错
	if _, err := RenderVLLMLauncher(VLLMParams{ModelID: "org/m", Port: 8000, HFToken: "FAKE;id"}); err == nil {
		t.Fatal("vLLM HFToken 含命令注入字符必须被拦截")
	}
	if _, err := RenderLlamaLauncher(LlamaParams{ModelID: "org/m", Port: 8000, HFToken: "FAKE$(id)"}); err == nil {
		t.Fatal("llama HFToken 含命令替换注入必须被拦截")
	}
	if _, err := RenderMultimodalLauncher(MultimodalParams{Modality: "image", ModelID: "org/m", HFToken: "FAKE|cat"}); err == nil {
		t.Fatal("多模态 HFToken 含管道注入必须被拦截")
	}

	// 5. health_probe.sh 必须识别 vllm 与 custom 后台 runner 进程防启动期误报退出
	probeS, err := RenderHealthProbe(HealthProbeParams{Port: 8000, HealthPath: "/v1/models", ExpectedLogFile: "/tmp/nexus_vllm_8000.log"})
	if err != nil {
		t.Fatalf("渲染健康探针失败: %v", err)
	}
	for _, needle := range []string{"PORT=8000", "nexus_vllm_runner_${PORT}", "nexus_custom_runner_${PORT}", "EXPECTED_LOG='/tmp/nexus_vllm_8000.log'"} {
		if !strings.Contains(probeS, needle) {
			t.Fatalf("探针脚本缺少关键识别项 %s", needle)
		}
	}
}

func TestPhase2MultimodalVideoEnvDefaultsAndInferenceMode(t *testing.T) {
	src := MultimodalServerSource()
	for _, needle := range []string{
		"_RAW_ENV_RESOLUTION",
		"def _torch_inference_ctx(",
		`getattr(_infer_torch, "inference_mode"`,
		"def _resolve_video_wh(",
		"with _torch_inference_ctx():",
		"def _run_audio_forward_locked(",
	} {
		if !strings.Contains(src, needle) {
			t.Fatalf("多模态服务端源码缺少 BUG-V2-07 修复锚点: %s", needle)
		}
	}

	// 使用本机 python 真实运行 AST 提取的 _align_multiple/_parse_optional_wh/_resolve_video_wh，验证 6 大视频分支默认画幅与显式环境变量对齐规则
	py, err := exec.LookPath("python")
	if err != nil {
		t.Skip("本机未找到 python，跳过运行时辅助函数校验")
	}
	pyCheck := `
import ast, sys
from typing import Optional, Tuple
src = sys.stdin.read()
tree = ast.parse(src)
wanted = {"_align_multiple", "_parse_optional_wh", "_resolve_video_wh"}
parts = [ast.get_source_segment(src, n) for n in tree.body if isinstance(n, ast.FunctionDef) and n.name in wanted]
assert len(parts) == 3, f"expected 3 helper functions, got {len(parts)}"
ns = {"Optional": Optional, "Tuple": Tuple, "_RAW_ENV_RESOLUTION": "", "DEFAULT_RESOLUTION": "1024x1024"}
exec("\n\n".join(parts), ns)
# 未设环境分辨率时保留各模型原生比例
assert ns["_resolve_video_wh"](None, None, 960, 544, 32) == (960, 544)
assert ns["_resolve_video_wh"](None, None, 832, 480, 16) == (832, 480)
# 设环境分辨率 768x432 时分别按 32 / 16 倍数对齐
ns["_RAW_ENV_RESOLUTION"] = "768x432"
ns["DEFAULT_RESOLUTION"] = "768x432"
assert ns["_resolve_video_wh"](None, None, 960, 544, 32) == (768, 416)
assert ns["_resolve_video_wh"](None, None, 832, 480, 16) == (768, 432)
# 请求显式宽高优先级高于环境变量
assert ns["_resolve_video_wh"](640, 384, 960, 544, 32) == (640, 384)
print("PY_VIDEO_RESOLVE_OK")
`
	cmd := exec.Command(py, "-X", "utf8", "-c", pyCheck)
	cmd.Stdin = strings.NewReader(src)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "PY_VIDEO_RESOLVE_OK") {
		t.Fatalf("Python 视频分辨率对齐校验失败: err=%v out=%s", err, string(out))
	}
}

func TestPhase3KokoroVenvExportNoUvTorchReinstallAndSystemExitCapture(t *testing.T) {
	// 1. 验证 Kokoro 渲染脚本：导出 VIRTUAL_ENV + PATH、预检安装 en_core_web_sm、--system-site-packages 走原生 pip 严防 uv 重下 2GB torch
	kokoroScript, err := RenderMultimodalLauncher(MultimodalParams{
		Modality: "audio",
		ModelID:  "hexgrad/Kokoro-82M",
		Port:     8090,
		Packages: []string{"kokoro", "soundfile"},
	})
	if err != nil {
		t.Fatalf("渲染 Kokoro 启动脚本失败: %v", err)
	}
	for _, needle := range []string{
		`NEXUS_MM_ENV_PROFILE="kokoro"`,
		`export VIRTUAL_ENV="$NEXUS_ENV_ROOT"`,
		`export PATH="$NEXUS_ENV_ROOT/bin:$PATH"`,
		`NEXUS_USE_SYS_SITE_PKGS="1"`,
		`[ "$NEXUS_USE_SYS_SITE_PKGS" = "0" ]`,
		`-m pip install --disable-pip-version-check --no-input`,
		`import en_core_web_sm`,
		`spacy download en_core_web_sm`,
	} {
		if !strings.Contains(kokoroScript, needle) {
			t.Fatalf("Kokoro 启动脚本缺少 BUG-V2-P3-04/05 关键修复片段: %s", needle)
		}
	}
	if strings.ContainsRune(kokoroScript, '\r') {
		t.Fatal("Kokoro 渲染脚本含非法 CR 字符")
	}

	// 真实 bash -n 语法校验
	for _, cand := range []string{`C:\Program Files\Git\bin\bash.exe`, `C:\Program Files\Git\usr\bin\bash.exe`, "bash"} {
		if bashBin, lookErr := exec.LookPath(cand); lookErr == nil {
			cmd := exec.Command(bashBin, "-n")
			cmd.Stdin = strings.NewReader(kokoroScript)
			if out, bErr := cmd.CombinedOutput(); bErr != nil {
				t.Fatalf("Kokoro 启动脚本未通过 bash -n 语法校验: %v\n%s", bErr, string(out))
			}
			break
		}
	}

	// 2. 验证 multimodal_pipelines.py 与 multimodal_server.py 捕获 SystemExit(2) 写入 _LOAD_ERROR 并触发非零退出（同时不拦截 KeyboardInterrupt）
	src := MultimodalServerSource()
	py, err := exec.LookPath("python")
	if err != nil {
		t.Skip("本机未找到 python，跳过 SystemExit 捕获真实运行校验")
	}
	pyCompileCmd := exec.Command(py, "-X", "utf8", "-c", "import ast, sys; compile(ast.parse(sys.stdin.read()), 'multimodal_server.py', 'exec'); print('PY_COMPILE_OK')")
	pyCompileCmd.Stdin = strings.NewReader(src)
	if out, cErr := pyCompileCmd.CombinedOutput(); cErr != nil || !strings.Contains(string(out), "PY_COMPILE_OK") {
		t.Fatalf("多模态服务端源码 Python 编译校验失败: %v\n%s", cErr, string(out))
	}

	pySysExitTest := `
import ast, sys, threading, traceback
src = sys.stdin.read()
tree = ast.parse(src)
fn_map = {n.name: ast.get_source_segment(src, n) for n in tree.body if isinstance(n, ast.FunctionDef)}
assert "_load_pipeline_locked" in fn_map and "_eager_preload_worker" in fn_map

# 正向场景 A：模拟底层库（如 spacy 调 uv）抛出 SystemExit(2)，验证 _load_pipeline_locked 与 _eager_preload_worker 双层均捕获并写入 _LOAD_ERROR 且调用 os._exit(1)
exit_codes = []
class FakeOS:
    @staticmethod
    def _exit(code):
        exit_codes.append(code)
class FakeTime:
    @staticmethod
    def sleep(_sec):
        pass

def boom_sys_exit():
    raise SystemExit(2)

ns = {
    "_LOCK": threading.Lock(),
    "_GPU_THREAD_ID": None,
    "_LOAD_ERROR": None,
    "_load_pipeline_locked": boom_sys_exit,
    "threading": threading,
    "traceback": traceback,
    "sys": sys,
    "time": FakeTime,
    "os": FakeOS,
}
exec(fn_map["_eager_preload_worker"], ns)
ns["_eager_preload_worker"]()
assert ns["_LOAD_ERROR"] is not None and "SystemExit: 2" in ns["_LOAD_ERROR"], f"_LOAD_ERROR 未记录 SystemExit(2): {ns['_LOAD_ERROR']}"
assert exit_codes == [1], f"预期触发 os._exit(1) 避免 503 僵死，实际 {exit_codes}"

# 正向场景 B：验证 _load_pipeline_locked 自身抛出 SystemExit(2) 时也把 _LOAD_ERROR 写入并继续向上抛出给 worker 退出
class BoomKPipeline:
    def __init__(self, *a, **kw):
        raise SystemExit(2)
import types
fake_kokoro = types.ModuleType("kokoro")
fake_kokoro.KPipeline = BoomKPipeline
sys.modules["kokoro"] = fake_kokoro
ns2 = {
    "_PIPELINE": None,
    "_PIPELINE_KIND": "",
    "_PIPELINE_CLS_NAME": "",
    "_MODEL_INDEX_META": {},
    "_LOAD_ERROR": None,
    "MODEL_ID": "hexgrad/Kokoro-82M",
    "MODEL_DIR": "/tmp/fake-kokoro",
    "MODALITY": "audio",
    "PIPELINE_KIND_HINT": "",
    "_read_model_index_meta": lambda _d: {},
    "traceback": traceback,
}
exec(fn_map["_load_pipeline_locked"], ns2)
caught_se = False
try:
    ns2["_load_pipeline_locked"]()
except SystemExit as e:
    caught_se = (e.code == 2)
assert caught_se, "预期 _load_pipeline_locked 记录错误后继续抛出 SystemExit(2)"
assert ns2["_LOAD_ERROR"] is not None and "SystemExit: 2" in ns2["_LOAD_ERROR"], f"_load_pipeline_locked 未写入 _LOAD_ERROR: {ns2['_LOAD_ERROR']}"

# 反向场景：KeyboardInterrupt 必须正常向上放行，不被吞掉
def boom_kb():
    raise KeyboardInterrupt()
ns["os"] = FakeOS
exit_codes.clear()
ns["_LOAD_ERROR"] = None
ns["_load_pipeline_locked"] = boom_kb
kb_raised = False
try:
    ns["_eager_preload_worker"]()
except KeyboardInterrupt:
    kb_raised = True
assert kb_raised and exit_codes == [], "KeyboardInterrupt 应被放行而非 os._exit(1)"
print("PY_SYSEXIT_CAPTURE_OK")
`
	cmdSE := exec.Command(py, "-X", "utf8", "-c", pySysExitTest)
	cmdSE.Stdin = strings.NewReader(src)
	outSE, errSE := cmdSE.CombinedOutput()
	if errSE != nil || !strings.Contains(string(outSE), "PY_SYSEXIT_CAPTURE_OK") {
		t.Fatalf("SystemExit 捕获与非零退出真运行测试失败: err=%v out=%s", errSE, string(outSE))
	}
}
