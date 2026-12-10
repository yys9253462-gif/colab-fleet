package runtimes

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

func TestAllEmbeddedAssetsPureLFAndUnder500Lines(t *testing.T) {
	assets, err := AllAssets()
	if err != nil {
		t.Fatalf("读取内嵌资产目录失败: %v", err)
	}
	if len(assets) < 11 {
		t.Fatalf("预期至少 11 份内嵌运行时脚本资产，实际 %d", len(assets))
	}
	for name, raw := range assets {
		if len(raw) == 0 {
			t.Errorf("内嵌脚本 %s 不能为空", name)
		}
		if bytes.Contains(raw, []byte("\r")) {
			t.Errorf("内嵌脚本 %s 含有非法 CR 回车字节（禁止 CRLF）", name)
		}
		lines := bytes.Count(raw, []byte("\n"))
		if lines > 500 {
			t.Errorf("内嵌脚本 %s 行数 %d 超出 500 行单文件红线", name, lines)
		}
	}
}

func TestVideoRuntimeRejectsOneStepH3BeforeGPU(t *testing.T) {
	py, err := exec.LookPath("python")
	if err != nil {
		t.Skip("Python unavailable")
	}
	// Execute the embedded endpoint with a recording GPU dispatcher, without importing CUDA or model weights.
	check := `
import ast, sys
from types import SimpleNamespace
class HTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code, self.detail = status_code, detail
dispatches = []
scope = dict(HTTPException=HTTPException, _VidReq=object, Any=object, MODALITY="video", PIPELINE_KIND_HINT="",
             _gen_videos_impl=object(), _run_on_gpu_thread=lambda fn, req: dispatches.append(req))
fn = next(n for n in ast.parse(sys.stdin.read()).body if isinstance(n, ast.FunctionDef) and n.name == "gen_videos")
fn.decorator_list = []
exec(compile(ast.Module(body=[fn], type_ignores=[]), "embedded_video.py", "exec"), scope)
for model, steps, alias, expected in [("MiniMaxAI/MiniMax-H3",1,None,422),("MiniMaxAI/MiniMax-H3",3,1,422),
                                       ("MiniMaxAI/MiniMax-H3",1,2,200),("other/video",1,None,200)]:
    scope["MODEL_ID"] = model
    before = len(dispatches)
    try:
        scope["gen_videos"](SimpleNamespace(steps=steps, num_inference_steps=alias))
        status = 200
    except HTTPException as e:
        status = e.status_code
        assert "2" in e.detail
    assert (status, len(dispatches)-before) == (expected, int(expected==200))
`
	cmd := exec.Command(py, "-X", "utf8", "-c", check)
	cmd.Stdin = strings.NewReader(MultimodalServerSource())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("video validation failed: %v\n%s", err, out)
	}
}

func TestMultimodalServerSourceIntegrityAndPythonAST(t *testing.T) {
	src := MultimodalServerSource()
	if strings.ContainsRune(src, '\r') {
		t.Fatal("拼装后的多模态服务端源码含有 CR 字符")
	}
	required := []string{
		"from typing import Any, Dict, List, Optional, Tuple",
		"_GPU_EXECUTOR = concurrent.futures.ThreadPoolExecutor(max_workers=1",
		"def _run_on_gpu_thread(",
		"def _assert_pipeline_components_ready(",
		"def _align_minimax_frames(",
		"max(124,",
		"def _normalize_video_audio_tensor(",
		"def _normalize_pcm_numpy(",
		`subtype="PCM_16"`,
		"def _start_eager_preload(",
	}
	for _, needle := range required {
		if !strings.Contains(src, needle) {
			t.Errorf("多模态服务端源码缺少关键防回归锚点: %s", needle)
		}
	}

	// 若本机存在 python，直接校验拼装后的完整多模态脚本抽象语法树合法性
	if py, err := exec.LookPath("python"); err == nil {
		cmd := exec.Command(py, "-X", "utf8", "-c", "import ast, sys; ast.parse(sys.stdin.read())")
		cmd.Stdin = strings.NewReader(src)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("Python AST 校验拼装后的多模态服务端失败: %v\n%s", err, string(out))
		}
	}
}

func TestRenderAllFourLaunchersAndHealthProbe(t *testing.T) {
	vllmScript, err := RenderVLLMLauncher(VLLMParams{
		ModelID:       "OpenUncensored/Qwen4-35B-A3B-Uncensored",
		Port:          8000,
		MaxModelLen:   131072,
		SelectedQuant: "bf16",
	})
	if err != nil {
		t.Fatalf("渲染 vLLM 脚本失败: %v", err)
	}
	for _, k := range []string{"MAX_JOBS", "FLASHINFER_NVCC_THREADS", "VLLM_ENGINE_READY_TIMEOUT_S", "1800", "--reasoning-parser", "--tool-call-parser", "TORCH_SDPA", "TRITON_ATTN"} {
		if !strings.Contains(vllmScript, k) {
			t.Errorf("vLLM 脚本缺少关键配置 %s", k)
		}
	}
	if strings.ContainsRune(vllmScript, '\r') {
		t.Error("vLLM 渲染结果含 CR 字符")
	}

	llamaScript, err := RenderLlamaLauncher(LlamaParams{
		ModelID:  "unsloth/GLM-4.7-Flash-GGUF",
		QuantTag: "Q4_K_M",
		CtxSize:  16384,
		NGL:      99,
		Port:     8000,
	})
	if err != nil {
		t.Fatalf("渲染 llama-server 脚本失败: %v", err)
	}
	for _, k := range []string{"--jinja", "--reasoning-format", "auto", "deepseek", "LD_LIBRARY_PATH", "unsloth/GLM-4.7-Flash-GGUF"} {
		if !strings.Contains(llamaScript, k) {
			t.Errorf("llama-server 脚本缺少关键片段 %s", k)
		}
	}
	if strings.ContainsRune(llamaScript, '\r') {
		t.Error("llama-server 渲染结果含 CR 字符")
	}

	videoScript, err := RenderMultimodalLauncher(MultimodalParams{
		Modality:       "video",
		ModelID:        "MiniMaxAI/MiniMax-H3",
		Port:           8200,
		Frames:         49, // 验证自动向上钳位至 124
		FPS:            24,
		Packages:       []string{"diffusers", "torchvision", "torchaudio"},
		IgnorePatterns: []string{"FL2VA/*", "Ref2VA/*"},
	})
	if err != nil {
		t.Fatalf("渲染视频多模态脚本失败: %v", err)
	}
	for _, k := range []string{`NEXUS_MM_FRAMES="124"`, "torchvision torchaudio", "_GPU_EXECUTOR", "modular_minimax_h3", "MiniMaxMusic3ConditionEncoder"} {
		if !strings.Contains(videoScript, k) {
			t.Errorf("MiniMax-H3 视频脚本缺少关键片段 %s", k)
		}
	}
	if strings.ContainsRune(videoScript, '\r') {
		t.Error("多模态渲染结果含 CR 字符")
	}

	audioScript, err := RenderMultimodalLauncher(MultimodalParams{
		Modality: "audio",
		ModelID:  "MiniMaxAI/MiniMax-Music3",
		Port:     8090,
	})
	if err != nil {
		t.Fatalf("渲染音乐多模态脚本失败: %v", err)
	}
	if !strings.Contains(audioScript, `NEXUS_MM_ENV_PROFILE="diffusers"`) || !strings.Contains(audioScript, `NEXUS_MM_PIPELINE_KIND="modular_minimax_music3"`) {
		t.Errorf("MiniMax-Music3 环境配置未正确归一化")
	}

	probeScript, err := RenderHealthProbe(HealthProbeParams{
		Port:            8200,
		HealthPath:      "/health",
		ExpectedLogFile: "/tmp/nexus_mm_8200.log",
	})
	if err != nil {
		t.Fatalf("渲染健康探针失败: %v", err)
	}
	for _, k := range []string{"nvidia-smi", "__NEXUS_GPU__", "__NEXUS_HTTP__", "__NEXUS_ALIVE__", "__NEXUS_SERVED_MODELS__"} {
		if !strings.Contains(probeScript, k) {
			t.Errorf("健康探针缺少关键遥测标识 %s", k)
		}
	}
	if strings.ContainsRune(probeScript, '\r') {
		t.Error("探针脚本含 CR 字符")
	}
}

func TestRenderNegativeInjectionRejections(t *testing.T) {
	if _, err := RenderVLLMLauncher(VLLMParams{ModelID: "org/model; rm -rf /", Port: 8000}); err == nil {
		t.Fatal("预期拦截 vLLM model_id 命令注入")
	}
	if _, err := RenderLlamaLauncher(LlamaParams{ModelID: "org/m$(id)", Port: 8000}); err == nil {
		t.Fatal("预期拦截 llama model_id 命令替换注入")
	}
	if _, err := RenderMultimodalLauncher(MultimodalParams{Modality: "video", ModelID: "MiniMaxAI/MiniMax-H3", HFEndpoint: "http://insecure.local"}); err == nil {
		t.Fatal("预期拦截非 https 镜像地址")
	}
	if _, err := RenderHealthProbe(HealthProbeParams{Port: 8000, HealthPath: "/health;id"}); err == nil {
		t.Fatal("预期拦截探针路径注入")
	}
	if _, err := RenderPortCleanup(99999); err == nil {
		t.Fatal("预期拦截越界端口")
	}
}

func TestRenderedShellScriptsPassRealBashSyntaxCheck(t *testing.T) {
	bashBin := ""
	for _, cand := range []string{`C:\Program Files\Git\bin\bash.exe`, `C:\Program Files\Git\usr\bin\bash.exe`, "bash"} {
		if p, err := exec.LookPath(cand); err == nil {
			bashBin = p
			break
		}
	}
	if bashBin == "" {
		t.Skip("本机未找到 bash 可执行文件，跳过 bash -n 校验")
	}

	vllmS, err := RenderVLLMLauncher(VLLMParams{ModelID: "OpenUncensored/Qwen4-35B-A3B-Uncensored", Port: 8000, MaxModelLen: 131072, SelectedQuant: "bf16"})
	if err != nil {
		t.Fatal(err)
	}
	llamaS, err := RenderLlamaLauncher(LlamaParams{ModelID: "unsloth/GLM-4.7-Flash-GGUF", QuantTag: "Q4_K_M", CtxSize: 16384, NGL: 99, Port: 8000})
	if err != nil {
		t.Fatal(err)
	}
	mmS, err := RenderMultimodalLauncher(MultimodalParams{Modality: "video", ModelID: "MiniMaxAI/MiniMax-H3", Port: 8200, Frames: 124, FPS: 24})
	if err != nil {
		t.Fatal(err)
	}
	probeS, err := RenderHealthProbe(HealthProbeParams{Port: 8200, HealthPath: "/health"})
	if err != nil {
		t.Fatal(err)
	}

	for name, script := range map[string]string{
		"vllm_launcher":       vllmS,
		"llama_launcher":      llamaS,
		"multimodal_launcher": mmS,
		"health_probe":        probeS,
	} {
		cmd := exec.Command(bashBin, "-n")
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("脚本 %s 未通过真实 bash -n 语法校验: %v\n%s", name, err, string(out))
		}
	}
}
