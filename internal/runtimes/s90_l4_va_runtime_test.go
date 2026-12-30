package runtimes

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// TestS90L4VideoAudioRuntimeFullChain 全链路实测 S90 视频与语音运行时引擎升级：
// 1）57 份内嵌资产行数/纯 LF/零 BOM/零硬编码安全基线与双拼装源码 Python AST；
// 2）全部 7 套 ComfyUI @ 9e2af42e 原生视频节点图、SaveVideo V3 展平键、.mp4 拾取与 checkpoints/ 映射；
// 3）Diffusers 视频量化生命周期 _finalize_video_pipeline、分组卸载、异步取消与步级回调；
// 4）内置音频真流式 WAV 0xFFFFFFFF 头、AceStepPipeline Diffusers 音乐推理、CosyVoice3 fp16 与 YuE2 本地 VAE；
// 5）transcription_opts.py（faster-whisper 批处理/onnx 降级、SenseVoice fsmn-vad、Fun-ASR-Nano 原生引擎、Qwen3 SDPA 无盘数组、/health）；
// 6）SGLang Omni 精确 stage_name 显存封顶/并发参数与 bash -n 校验。
func TestS90L4VideoAudioRuntimeFullChain(t *testing.T) {
	t.Run("S90_01_五十六份资产行数纯LF无BOM与AST校验", func(t *testing.T) {
		assets, err := AllAssets()
		if err != nil {
			t.Fatalf("读取内嵌资产失败: %v", err)
		}
		if len(assets) != 57 {
			t.Fatalf("预期内嵌资产精确 57 份，实际 %d 份", len(assets))
		}
		newLimits := map[string]int{
			"multimodal_video_i2v.py":    450,
			"multimodal_video_infer.py":  450,
			"multimodal_video_quant.py":  450,
			"multimodal_video_jobs.py":   450,
			"multimodal_comfy_video.py":  450,
			"multimodal_audio_stream.py": 450,
			"transcription_opts.py":      450,
			"multimodal_video_image.py":  250,
			"multimodal_comfyui.py":      350,
			"transcription_server.py":    498,
		}
		for name, raw := range assets {
			if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
				t.Errorf("资产 %s 含非法 UTF-8 BOM", name)
			}
			if bytes.Contains(raw, []byte("\r")) {
				t.Errorf("资产 %s 含非法 CR 回车符", name)
			}
			lines := bytes.Count(raw, []byte("\n"))
			lim := 500
			if custom, ok := newLimits[name]; ok {
				lim = custom
			}
			if lines > lim {
				t.Errorf("资产 %s 行数 %d 超出上限 %d", name, lines, lim)
			}
		}
		for mustName := range newLimits {
			if _, ok := assets[mustName]; !ok {
				t.Errorf("AllAssets 缺少必需资产 %s", mustName)
			}
		}
		py := requirePythonForTest(t)
		checkAST := `import ast, sys; parts = sys.stdin.read().split("\n===S90_SPLIT===\n"); ast.parse(parts[0], "mm.py"); ast.parse(parts[1], "asr.py"); print("S90_AST_OK")`
		cmd := exec.Command(py, "-X", "utf8", "-c", checkAST)
		cmd.Stdin = strings.NewReader(MultimodalServerSource() + "\n===S90_SPLIT===\n" + TranscriptionServer())
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "S90_AST_OK") {
			t.Fatalf("拼装源码 Python AST 校验失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("S90_02_七套ComfyUI视频图_SaveVideo展平键_MP4拾取与checkpoints映射", func(t *testing.T) {
		py := requirePythonForTest(t)
		pyScript := `
import ast, http.server, io, json, os, re, secrets, shutil, socketserver, sys, tempfile, threading, time, types
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

src = sys.stdin.read()
tree = ast.parse(src)
wanted_funcs = {
    "_align_multiple", "_align_mod_plus_one", "_parse_default_guidance_scale",
    "_classify_comfy_weight_category", "_prepare_comfy_model_links", "_comfy_format_manual_sigmas", "_comfy_apply_torch_compile",
    "_detect_comfy_video_kind", "_prepare_comfy_video_checkpoint_links", "_resolve_comfy_video_weights",
    "_comfy_add_video_decode_save", "_build_comfy_video_graph",
    "_comfy_http_json", "_comfy_http_bytes", "_clean_comfy_outputs", "_stop_comfy_proc", "_comfy_stop_unconfirmed",
}
wanted_classes = {"_ComfyImageOutput", "_ComfyVideoOutput", "_ComfyTerminationUnconfirmed", "_ComfyBridgePipe"}
keep = []
for node in tree.body:
    if isinstance(node, (ast.Import, ast.ImportFrom)):
        names = [a.name for a in node.names]
        if any(n.split(".")[0] in {"importlib", "shutil", "os", "json", "pathlib", "typing", "urllib", "secrets", "random", "time", "io"} for n in names):
            keep.append(node)
    elif isinstance(node, ast.Assign):
        targets = [t.id for t in node.targets if isinstance(t, ast.Name)]
        if any(t.startswith(("_COMFY_", "_LTXV_", "L4_")) for t in targets):
            keep.append(node)
    elif isinstance(node, ast.FunctionDef) and node.name in wanted_funcs:
        keep.append(node)
    elif isinstance(node, ast.ClassDef) and node.name in wanted_classes:
        keep.append(node)

ns = {
    "os": os, "json": json, "io": io, "Path": Path, "time": time, "Any": Any, "Dict": Dict, "List": List,
    "Optional": Optional, "Tuple": Tuple, "DEFAULT_STEPS": 4, "DEFAULT_FRAMES": 49, "DEFAULT_FPS": 24,
    "_COMFY_PROC": None, "_COMFY_PID_FILE": None, "_L4_RUNTIME_FLAGS": {},
    "_cg_shutil": shutil,
}
exec(compile(ast.Module(body=keep, type_ignores=[]), "comfy_video.py", "exec"), ns)

def by_type(graph, cls):
    return [(nid, n["inputs"]) for nid, n in graph.items() if n.get("class_type") == cls]

def assert_video_tail(g, want_fps, expect_vae_loader=True):
    dec = by_type(g, "VAEDecodeTiled")
    assert len(dec) == 1 and dec[0][1]["tile_size"] == 512 and dec[0][1]["overlap"] == 64 and dec[0][1]["temporal_size"] == 64 and dec[0][1]["temporal_overlap"] == 8, dec
    cv = by_type(g, "CreateVideo")
    assert len(cv) == 1 and cv[0][1]["images"] == [dec[0][0], 0] and float(cv[0][1]["fps"]) == float(want_fps), cv
    sv = by_type(g, "SaveVideo")
    assert len(sv) == 1, sv
    inp = sv[0][1]
    assert inp["video"] == [cv[0][0], 0]
    assert inp["format"] == "mp4" and inp["format.codec"] == "h264" and inp["format.codec.encoding"] == "auto" and inp["codec"] == "auto", inp
    if expect_vae_loader:
        assert len(by_type(g, "VAELoader")) == 1
    else:
        assert len(by_type(g, "VAELoader")) == 0

# 1. comfy_wan22_a14b_4step
g1 = ns["_build_comfy_video_graph"]("comfy_wan22_a14b_4step", 832, 480, 81, 16, 4, 42, "ocean wave", {
    "unet_high": "wan2.2_t2v_high_noise_14B_fp8_scaled.safetensors",
    "unet_low": "wan2.2_t2v_low_noise_14B_fp8_scaled.safetensors",
    "lora_high": "wan2.2_t2v_lightx2v_4steps_lora_v1.1_high_noise.safetensors",
    "lora_low": "wan2.2_t2v_lightx2v_4steps_lora_v1.1_low_noise.safetensors",
    "clip": "umt5_xxl_int8_convrot.safetensors", "vae": "wan_2.1_vae.safetensors",
})
assert len(by_type(g1, "UNETLoader")) == 2 and len(by_type(g1, "LoraLoaderModelOnly")) == 2
ksa = by_type(g1, "KSamplerAdvanced")
assert len(ksa) == 2 and ksa[0][1]["start_at_step"] == 0 and ksa[0][1]["end_at_step"] == 2 and ksa[1][1]["start_at_step"] == 2 and ksa[1][1]["end_at_step"] == 4
assert by_type(g1, "CLIPLoader")[0][1]["type"] == "wan" and len(by_type(g1, "EmptyHunyuanLatentVideo")) == 1
assert_video_tail(g1, 16)

# 2. comfy_wan22_5b：必须用 Wan22ImageToVideoLatent（严禁 EmptyWanLatentVideo）
g2 = ns["_build_comfy_video_graph"]("comfy_wan22_5b", 832, 480, 49, 24, 4, 7, "cat running", {
    "unet": "wan2.2_ti2v_5B_fp16.safetensors", "lora": "Wan2_2_5B_FastWanFullAttn_lora_rank_128_bf16.safetensors",
    "clip": "umt5_xxl_int8_convrot.safetensors", "vae": "wan2.2_vae.safetensors",
})
assert len(by_type(g2, "EmptyWanLatentVideo")) == 0
w5 = by_type(g2, "Wan22ImageToVideoLatent")
assert len(w5) == 1 and w5[0][1]["vae"] == ["30", 0] and w5[0][1]["width"] == 832 and w5[0][1]["height"] == 480 and w5[0][1]["length"] == 49
assert len(by_type(g2, "LoraLoaderModelOnly")) == 1 and by_type(g2, "KSampler")[0][1]["cfg"] == 1.0
assert_video_tail(g2, 24)

# 3. comfy_wan21_13b
g3 = ns["_build_comfy_video_graph"]("comfy_wan21_13b", 832, 480, 49, 16, 4, 9, "sunset", {
    "unet": "wan2.1_t2v_1.3B_bf16.safetensors", "lora": "Wan2_1_self_forcing_dmd_1_3B_lora_rank_32_fp16.safetensors",
    "clip": "umt5_xxl_int8_convrot.safetensors", "vae": "wan_2.1_vae.safetensors",
})
assert len(by_type(g3, "EmptyHunyuanLatentVideo")) == 1 and len(by_type(g3, "LoraLoaderModelOnly")) == 1
assert_video_tail(g3, 16)

# 4. comfy_hunyuan15_4step：DualCLIPLoader(hunyuan_video_15) + EmptyHunyuanVideo15Latent + 防双重蒸馏守卫
g4 = ns["_build_comfy_video_graph"]("comfy_hunyuan15_4step", 848, 480, 49, 24, 4, 11, "rainy street", {
    "unet": "hunyuanvideo1.5_480p_t2v_fp16.safetensors", "lora": "hunyuanvideo1.5_t2v_480p_lightx2v_4step_lora_rank_32_bf16.safetensors",
    "clip1": "qwen_2.5_vl_7b_fp8_scaled.safetensors", "clip2": "byt5_small_glyphxl_fp16.safetensors", "vae": "hunyuanvideo15_vae_fp16.safetensors",
})
assert by_type(g4, "DualCLIPLoader")[0][1]["type"] == "hunyuan_video_15"
assert len(by_type(g4, "EmptyHunyuanVideo15Latent")) == 1 and len(by_type(g4, "EmptyHunyuanLatentVideo")) == 0
assert len(by_type(g4, "LoraLoaderModelOnly")) == 1 and by_type(g4, "KSampler")[0][1]["scheduler"] == "beta"
assert_video_tail(g4, 24)
# cfg_distilled 权重严禁叠 lightx2v LoRA
g4_cfg = ns["_build_comfy_video_graph"]("comfy_hunyuan15_4step", 848, 480, 49, 24, 12, 11, "rainy street", {
    "unet": "hunyuanvideo1.5_480p_t2v_cfg_distilled_fp8_scaled.safetensors", "lora": "hunyuanvideo1.5_t2v_480p_lightx2v_4step_lora_rank_32_bf16.safetensors",
    "clip1": "qwen_2.5_vl_7b_fp8_scaled.safetensors", "clip2": "byt5_small_glyphxl_fp16.safetensors", "vae": "hunyuanvideo15_vae_fp16.safetensors",
})
assert len(by_type(g4_cfg, "LoraLoaderModelOnly")) == 0, "cfg_distilled 绝不可叠加 4 步 lightx2v LoRA"

# 5. comfy_kandinsky5_lite：DualCLIPLoader(kandinsky5) + Kandinsky5ImageToVideo 取 [2]
g5 = ns["_build_comfy_video_graph"]("comfy_kandinsky5_lite", 768, 512, 49, 24, 16, 13, "drone mountain", {
    "unet": "kandinsky5lite_t2v_distilled16steps_5s.safetensors",
    "clip1": "qwen_2.5_vl_7b_fp8_scaled.safetensors", "clip2": "clip_l.safetensors", "vae": "hunyuan_video_vae_bf16.safetensors",
})
assert by_type(g5, "DualCLIPLoader")[0][1]["type"] == "kandinsky5"
k5 = by_type(g5, "Kandinsky5ImageToVideo")
assert len(k5) == 1 and by_type(g5, "KSampler")[0][1]["latent_image"] == [k5[0][0], 2]
assert by_type(g5, "KSampler")[0][1]["positive"] == [k5[0][0], 0] and by_type(g5, "KSampler")[0][1]["negative"] == [k5[0][0], 1]
assert_video_tail(g5, 24)

# 6 & 7. comfy_ltx_video_2b & comfy_ltx_video_13b：CheckpointLoaderSimple [0]/[2] + ltxv + EmptyLTXVLatentVideo + LTXVConditioning + 8 步 ManualSigmas
for kind_name, ckpt_fn in (("comfy_ltx_video_2b", "ltxv-2b-0.9.8-distilled.safetensors"), ("comfy_ltx_video_13b", "ltxv-13b-0.9.8-distilled-fp8.safetensors")):
    gl = ns["_build_comfy_video_graph"](kind_name, 768, 512, 49, 24, 8, 21, "cyberpunk train", {"ckpt": ckpt_fn, "clip": "t5xxl_fp8_e4m3fn_scaled.safetensors"})
    ck = by_type(gl, "CheckpointLoaderSimple")
    assert len(ck) == 1 and ck[0][1]["ckpt_name"] == ckpt_fn
    assert by_type(gl, "CLIPLoader")[0][1]["type"] == "ltxv"
    assert len(by_type(gl, "EmptyLTXVLatentVideo")) == 1 and len(by_type(gl, "LTXVConditioning")) == 1
    ms = by_type(gl, "ManualSigmas")
    assert len(ms) == 1 and ms[0][1]["sigmas"] == "1.0, 0.9937, 0.9875, 0.9812, 0.975, 0.9094, 0.725, 0.4219, 0.0", ms
    assert by_type(gl, "VAEDecodeTiled")[0][1]["vae"] == [ck[0][0], 2]
    assert_video_tail(gl, 24, expect_vae_loader=False)
# 非 8 步自动回退 LTXVScheduler
gl_20 = ns["_build_comfy_video_graph"]("comfy_ltx_video_2b", 768, 512, 49, 24, 20, 21, "train", {"ckpt": "ltxv-2b-0.9.8-distilled.safetensors", "clip": "t5xxl_fp8_e4m3fn_scaled.safetensors"})
assert len(by_type(gl_20, "ManualSigmas")) == 0 and by_type(gl_20, "LTXVScheduler")[0][1]["steps"] == 20

# 8. checkpoints/ 目录软链映射与权重解析校验
with tempfile.TemporaryDirectory() as td:
    mdir, lroot = Path(td) / "model", Path(td) / "links"
    (mdir / "_aux_repos" / "comfyanonymous_flux_text_encoders").mkdir(parents=True)
    (mdir / "ltxv-13b-0.9.8-distilled-fp8.safetensors").write_bytes(b"ckpt")
    (mdir / "_aux_repos" / "comfyanonymous_flux_text_encoders" / "t5xxl_fp8_e4m3fn_scaled.safetensors").write_bytes(b"t5")
    ns["_prepare_comfy_model_links"](str(mdir), lroot)
    ns["_prepare_comfy_video_checkpoint_links"](str(mdir), lroot)
    assert (lroot / "checkpoints" / "ltxv-13b-0.9.8-distilled-fp8.safetensors").exists()
    assert not (lroot / "diffusion_models" / "ltxv-13b-0.9.8-distilled-fp8.safetensors").exists()
    w13 = ns["_resolve_comfy_video_weights"]("comfy_ltx_video_13b", str(lroot))
    assert w13["ckpt"] == "ltxv-13b-0.9.8-distilled-fp8.safetensors" and w13["clip"] == "t5xxl_fp8_e4m3fn_scaled.safetensors", w13

    # 8b. 混元 1.5 同缓存目录混放 fp16 + cfg_distilled + lightx2v LoRA：按 L4_QUANT_TAG 精确切档且 cfg_distilled 清空 LoRA
    hy_mdir, hy_lroot = Path(td) / "hy_model", Path(td) / "hy_links"
    (hy_mdir / "split_files" / "diffusion_models").mkdir(parents=True)
    (hy_mdir / "split_files" / "loras").mkdir(parents=True)
    (hy_mdir / "split_files" / "text_encoders").mkdir(parents=True)
    (hy_mdir / "split_files" / "vae").mkdir(parents=True)
    (hy_mdir / "split_files" / "diffusion_models" / "hunyuanvideo1.5_480p_t2v_fp16.safetensors").write_bytes(b"fp16")
    (hy_mdir / "split_files" / "diffusion_models" / "hunyuanvideo1.5_480p_t2v_cfg_distilled_fp8_scaled.safetensors").write_bytes(b"cfg")
    (hy_mdir / "split_files" / "loras" / "hunyuanvideo1.5_t2v_480p_lightx2v_4step_lora_rank_32_bf16.safetensors").write_bytes(b"lora")
    (hy_mdir / "split_files" / "text_encoders" / "qwen_2.5_vl_7b_fp8_scaled.safetensors").write_bytes(b"c1")
    (hy_mdir / "split_files" / "text_encoders" / "byt5_small_glyphxl_fp16.safetensors").write_bytes(b"c2")
    (hy_mdir / "split_files" / "vae" / "hunyuanvideo15_vae_fp16.safetensors").write_bytes(b"vae")
    ns["_prepare_comfy_model_links"](str(hy_mdir), hy_lroot)
    ns["_prepare_comfy_video_checkpoint_links"](str(hy_mdir), hy_lroot)
    old_qtag = ns.get("L4_QUANT_TAG", "")
    try:
        ns["L4_QUANT_TAG"] = "fp8_cfg_distilled"
        w_hy_cfg = ns["_resolve_comfy_video_weights"]("comfy_hunyuan15_4step", str(hy_lroot))
        assert w_hy_cfg["unet"] == "hunyuanvideo1.5_480p_t2v_cfg_distilled_fp8_scaled.safetensors", w_hy_cfg
        assert w_hy_cfg.get("lora", "") == "", f"fp8_cfg_distilled 必须清空 lightx2v LoRA: {w_hy_cfg}"
        ns["L4_QUANT_TAG"] = "fp16_4step"
        w_hy_fp16 = ns["_resolve_comfy_video_weights"]("comfy_hunyuan15_4step", str(hy_lroot))
        assert w_hy_fp16["unet"] == "hunyuanvideo1.5_480p_t2v_fp16.safetensors", w_hy_fp16
        assert "lightx2v" in w_hy_fp16.get("lora", "").lower(), f"fp16_4step 应命中 lightx2v LoRA: {w_hy_fp16}"
    finally:
        ns["L4_QUANT_TAG"] = old_qtag

    # 8c. Wan 2.2 TI2V 5B 同缓存目录混入 14B high_noise/low_noise LoRA 时绝不误抓，仅命中 5B LoRA
    w5_mdir, w5_lroot = Path(td) / "w5_model", Path(td) / "w5_links"
    (w5_mdir / "split_files" / "diffusion_models").mkdir(parents=True)
    (w5_mdir / "split_files" / "loras").mkdir(parents=True)
    (w5_mdir / "split_files" / "text_encoders").mkdir(parents=True)
    (w5_mdir / "split_files" / "vae").mkdir(parents=True)
    (w5_mdir / "split_files" / "diffusion_models" / "wan2.2_ti2v_5B_fp16.safetensors").write_bytes(b"5b")
    (w5_mdir / "split_files" / "loras" / "wan2.2_t2v_lightx2v_4steps_lora_v1.1_high_noise.safetensors").write_bytes(b"14bhi")
    (w5_mdir / "split_files" / "loras" / "wan2.2_t2v_14b_lightx2v_low_noise.safetensors").write_bytes(b"14blo")
    (w5_mdir / "split_files" / "text_encoders" / "umt5_xxl_fp8_e4m3fn_scaled.safetensors").write_bytes(b"t5")
    (w5_mdir / "split_files" / "vae" / "wan2.2_vae.safetensors").write_bytes(b"vae")
    ns["_prepare_comfy_model_links"](str(w5_mdir), w5_lroot)
    ns["_prepare_comfy_video_checkpoint_links"](str(w5_mdir), w5_lroot)
    w5_no_lora = ns["_resolve_comfy_video_weights"]("comfy_wan22_5b", str(w5_lroot))
    assert w5_no_lora.get("lora", "") == "", f"comfy_wan22_5b 不得误抓 14B high_noise/low_noise LoRA: {w5_no_lora}"
    (w5_mdir / "split_files" / "loras" / "FastWan2.2-TI2V-5B-lora.safetensors").write_bytes(b"5blora")
    ns["_prepare_comfy_model_links"](str(w5_mdir), w5_lroot)
    w5_with_lora = ns["_resolve_comfy_video_weights"]("comfy_wan22_5b", str(w5_lroot))
    assert w5_with_lora.get("lora") == "FastWan2.2-TI2V-5B-lora.safetensors", w5_with_lora

    # 9. 本地 HTTP 替身实跑 _ComfyBridgePipe._run_graph(expect_video=True) 拾取 history[pid]["outputs"][save_id]["images"][0] .mp4 并自动清理
    out_dir = Path(td) / "out"
    out_dir.mkdir()
    fake_mp4 = b"\x00\x00\x00\x18ftypmp42" + b"\x00" * 128
    state = {"prefix": "", "deleted": False}
    class Handler(http.server.BaseHTTPRequestHandler):
        def log_message(self, *a): pass
        def do_POST(self):
            body = json.loads(self.rfile.read(int(self.headers.get("Content-Length", "0"))).decode("utf-8"))
            if self.path == "/prompt":
                for n in body["prompt"].values():
                    if n.get("class_type") == "SaveVideo":
                        state["prefix"] = n["inputs"]["filename_prefix"]
                (out_dir / f"{state['prefix']}_00001_.mp4").write_bytes(fake_mp4)
                resp = json.dumps({"prompt_id": "pid-vid-1"}).encode("utf-8")
            else:
                state["deleted"] = True
                resp = b"{}"
            self.send_response(200); self.send_header("Content-Type", "application/json"); self.send_header("Content-Length", str(len(resp))); self.end_headers(); self.wfile.write(resp)
        def do_GET(self):
            if self.path.startswith("/history/"):
                resp = json.dumps({"pid-vid-1": {"status": {"status_str": "success"}, "outputs": {"33": {"images": [{"filename": f"{state['prefix']}_00001_.mp4", "subfolder": "", "type": "output"}], "animated": [True]}}}}).encode("utf-8")
                self.send_response(200); self.send_header("Content-Type", "application/json"); self.send_header("Content-Length", str(len(resp))); self.end_headers(); self.wfile.write(resp)
            elif self.path.startswith("/view?"):
                self.send_response(200); self.send_header("Content-Type", "video/mp4"); self.send_header("Content-Length", str(len(fake_mp4))); self.end_headers(); self.wfile.write(fake_mp4)
    httpd = socketserver.TCPServer(("127.0.0.1", 0), Handler)
    port = httpd.server_address[1]
    th = threading.Thread(target=httpd.serve_forever, daemon=True)
    th.start()
    try:
        fake_proc = types.SimpleNamespace(poll=lambda: None, returncode=None)
        bridge = ns["_ComfyBridgePipe"]("comfy_ltx_video_2b", f"http://127.0.0.1:{port}", fake_proc, {"ckpt": "ltxv-2b-0.9.8-distilled.safetensors", "clip": "t5xxl_fp8_e4m3fn_scaled.safetensors"}, Path(td) / "c.log", out_dir)
        out_vid = bridge(prompt="sunset", width=768, height=512, num_frames=49, fps=24, num_inference_steps=8, seed=1)
        assert out_vid.mp4_bytes == fake_mp4
        assert state["deleted"] is True and not list(out_dir.glob("*.mp4")), "临时 MP4 与历史未清理"
    finally:
        httpd.shutdown(); httpd.server_close()
print("S90_COMFY_VIDEO_7_OK")
`
		cmd := exec.Command(py, "-X", "utf8", "-c", pyScript)
		cmd.Stdin = strings.NewReader(MultimodalServerSource())
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "S90_COMFY_VIDEO_7_OK") {
			t.Fatalf("S90_02 ComfyUI 7 套视频图与 MP4 拾取单测失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("S90_03_视频量化生命周期_分组卸载_取消回调与MP4路径直出", func(t *testing.T) {
		py := requirePythonForTest(t)
		pyScript := `
import ast, asyncio, gc, inspect, json, os, re, sys, tempfile, threading, time, types, uuid
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

src = sys.stdin.read()
tree = ast.parse(src)
wanted_funcs = {
    "_detect_gpu_cc_and_free_gb", "_resolve_local_lora_source", "_assert_video_hardware_compat",
    "_apply_video_group_offload", "_place_video_pipeline", "_finalize_video_pipeline",
    "_prune_video_jobs_locked", "_register_video_job", "_build_video_step_callback",
    "_save_video_file_artifact", "cancel_video_job", "get_video_job_status",
}
keep = []
for node in tree.body:
    if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)) and node.name in wanted_funcs:
        node.decorator_list = []
        keep.append(node)
    elif isinstance(node, ast.ClassDef) and node.name == "_VideoRunControl":
        keep.append(node)

class FakeHTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code; self.detail = detail; super().__init__(detail)

ns = {
    "os": os, "gc": gc, "json": json, "re": re, "sys": sys, "tempfile": tempfile, "threading": threading,
    "time": time, "uuid": uuid, "Path": Path, "Any": Any, "Dict": Dict, "List": List, "Optional": Optional, "Tuple": Tuple,
    "HTTPException": FakeHTTPException, "SERVER_PORT": 8200, "DEFAULT_STEPS": 20, "MODEL_DIR": "",
    "L4_QUANT_TAG": "", "L4_LORA_REPO": "", "L4_LORA_WEIGHT": "", "L4_FAST_FP8_MATMUL": "on",
    "L4_SAGE_ATTENTION": "on", "L4_TEACACHE": "on", "L4_VAE_TILING": "off", "L4_ENCODER_OFFLOAD": "on",
    "L4_TORCH_COMPILE": "off", "_L4_RUNTIME_FLAGS": {}, "_VIDEO_JOB_LOCK": threading.Lock(), "_VIDEO_JOBS": {},
}
exec(compile(ast.Module(body=keep, type_ignores=[]), "video_quant_jobs.py", "exec"), ns)

# 1. 硬件架构拦截：NVFP4 < sm_100、FP8 < sm_80 必拦
for qtag, repo, cc in (("nvfp4", "org/vid", 8), ("bf16", "org/vid-nvfp4", 8), ("fp8", "org/vid", 7)):
    hit = False
    try:
        ns["_assert_video_hardware_compat"](qtag, repo, cc)
    except RuntimeError:
        hit = True
    assert hit, f"应拦截 {qtag}/{repo}/sm_{cc}"

# 2. _finalize_video_pipeline：_aux_lora 挂载融合 + sage_attention 双主干 + teacache 高步数放行/低步数拦截 + vae_tiling=off 严格尊重 + apply_group_offloading + _L4_RUNTIME_FLAGS 透出
events = {"sage": [], "go": [], "fbc": 0, "vae": [], "lora": [], "fused": 0}
sys.modules["sageattention"] = types.ModuleType("sageattention")
fake_df = types.ModuleType("diffusers")
class FakeFBC:
    def __init__(self, threshold=0.12): self.threshold = threshold
def fake_apply_cache(pipe, cfg): events["fbc"] += 1
def fake_apply_go(mod, **kw): events["go"].append((getattr(mod, "name", "?"), kw["offload_type"]))
fake_df.FirstBlockCacheConfig = FakeFBC
fake_df.apply_cache_on_pipe = fake_apply_cache
fake_df.apply_group_offloading = fake_apply_go
sys.modules["diffusers"] = fake_df

fake_torch = types.SimpleNamespace(
    cuda=types.SimpleNamespace(is_available=lambda: True, get_device_capability=lambda idx: (8, 9), mem_get_info=lambda idx: (int(22 * 1024**3), int(24 * 1024**3)), empty_cache=lambda: None),
    device=lambda s: s,
    backends=types.SimpleNamespace(cuda=types.SimpleNamespace(matmul=types.SimpleNamespace()), cudnn=types.SimpleNamespace()),
    set_float32_matmul_precision=lambda p: None,
)
class FakeComp:
    def __init__(self, name): self.name = name
    def set_attention_backend(self, b): events["sage"].append((self.name, b))
    def to(self, dev): return self
class FakeVAE:
    def to(self, dev): return self
    def enable_tiling(self): events["vae"].append("en_tile")
    def enable_slicing(self): events["vae"].append("en_slice")
    def disable_tiling(self): events["vae"].append("dis_tile")
    def disable_slicing(self): events["vae"].append("dis_slice")
class FakeVidPipe:
    def __init__(self):
        self.transformer = FakeComp("tf1")
        self.transformer_2 = FakeComp("tf2")
        self.text_encoder = FakeComp("te1")
        self.vae = FakeVAE()
    def load_lora_weights(self, src_p, **kw): events["lora"].append((src_p, kw))
    def fuse_lora(self): events["fused"] += 1
    def to(self, dev): return self
    def enable_model_cpu_offload(self): pass

with tempfile.TemporaryDirectory() as td:
    lora_d = Path(td) / "_aux_lora"
    lora_d.mkdir()
    (lora_d / "fast_4step.safetensors").write_bytes(b"lora")
    ns["L4_LORA_REPO"] = "Kijai/WanVideo_comfy"
    ns["L4_LORA_WEIGHT"] = "fast_4step.safetensors"
    ns["L4_VAE_TILING"] = "off"
    ns["L4_TEACACHE"] = "on"
    st_hi = ns["_finalize_video_pipeline"](FakeVidPipe(), "org/wan22", None, 22.0, 8, model_dir=td, default_steps=20, torch_mod=fake_torch)
    assert st_hi["lora_loaded"] == str(lora_d) and st_hi["lora_fused"] is True and events["fused"] == 1
    assert st_hi["sage_attention"] == "on" and events["sage"] == [("tf1", "sage"), ("tf2", "sage")]
    assert st_hi["teacache"] == "first_block_cache" and events["fbc"] == 1
    assert st_hi["vae_tiling"] == "off" and st_hi["vae_slicing"] == "off" and "en_tile" not in events["vae"] and "dis_tile" in events["vae"]
    assert st_hi["placement"] == "diffusers_group_offload" and st_hi["group_offload"] == "block_level"
    assert ("tf1", "block_level") in events["go"] and ("te1", "leaf_level") in events["go"]
    assert ns["_L4_RUNTIME_FLAGS"]["group_offload"] == "block_level"

    # 低步数 <=12 必须拦截 TeaCache，且 vae_tiling=on 开启 tiling/slicing
    events["vae"].clear()
    ns["L4_VAE_TILING"] = "on"
    st_lo = ns["_finalize_video_pipeline"](FakeVidPipe(), "org/wan22", None, 22.0, 8, model_dir=td, default_steps=4, torch_mod=fake_torch)
    assert st_lo["teacache"] == "blocked_distilled_low_steps"
    assert st_lo["vae_tiling"] == "on" and st_lo["vae_slicing"] == "on" and "en_tile" in events["vae"] and "en_slice" in events["vae"]

    # 3. 视频作业注册、步级回调、远端取消与 MP4 文件落盘
    jid = "a" * 24
    job = ns["_register_video_job"](types.SimpleNamespace(nexus_job_id=jid, nexus_timeout_seconds=600))
    cb = ns["_build_video_step_callback"](job, 4)
    cb(None, 0, None, {"latents": 1})
    assert job.step == 1 and job.progress == 0.25
    cancel_res = asyncio.run(ns["cancel_video_job"](jid))
    assert cancel_res["job_id"] == jid and job.cancel_event.is_set()
    caught_409 = False
    try:
        cb(None, 1, None, {"latents": 2})
    except FakeHTTPException as exc:
        caught_409 = (exc.status_code == 409)
    assert caught_409, "取消后下一去噪步必须立即抛 409 中断显卡推理"
    os.environ["NEXUS_RUN_DIR"] = td
    mp4_path = ns["_save_video_file_artifact"](b"\x00\x00\x00\x18ftypmp42test", jid)
    assert Path(mp4_path).is_file() and Path(mp4_path).read_bytes().startswith(b"\x00\x00\x00\x18ftypmp42")
print("S90_VIDEO_QUANT_JOBS_OK")
`
		cmd := exec.Command(py, "-X", "utf8", "-c", pyScript)
		cmd.Stdin = strings.NewReader(MultimodalServerSource())
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "S90_VIDEO_QUANT_JOBS_OK") {
			t.Fatalf("S90_03 视频量化与异步取消回调单测失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("S90_04_音频真流式WAV无限长头_AceStepPipeline与CosyVoice3_YuE2修复", func(t *testing.T) {
		py := requirePythonForTest(t)
		pyScript := `
import ast, inspect, io, json, os, queue, re, struct, sys, tempfile, threading, time, types, wave
from contextlib import nullcontext
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

src = sys.stdin.read()
tree = ast.parse(src)
wanted_funcs = {
    "_normalize_pcm_numpy", "_pcm_to_wav_bytes", "_build_streaming_wav_header", "_audio_array_to_pcm16_bytes",
    "_strip_wav_header_to_pcm", "_split_text_for_stream", "_detect_acestep_diffusers_kind",
    "_load_acestep_diffusers_locked", "_run_acestep_diffusers_infer", "_update_audio_l4_runtime_flags",
    "_iter_kokoro_stream_chunks", "_iter_sentence_stream_chunks", "_create_audio_streaming_response",
    "_load_audio_flagship_locked", "_extract_music_prompt_and_lyrics", "_resolve_repo_root", "_ensure_sys_path",
    "_load_l4_audio_flagship_locked",
}
keep = []
for node in tree.body:
    if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)) and node.name in wanted_funcs:
        keep.append(node)
    elif isinstance(node, ast.Assign):
        targets = [t.id for t in node.targets if isinstance(t, ast.Name)]
        if any(t.startswith(("_STREAM_", "_AUDIO_", "_CJK_RE", "_DEFAULT_VOICE_ALIASES", "_LYRICS_TAG_RE")) for t in targets):
            keep.append(node)

class FakeStreamingResponse:
    def __init__(self, iterator, media_type="", headers=None):
        self.chunks = list(iterator)
        self.media_type = media_type
        self.headers = headers or {}
class FakeHTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code; self.detail = detail; super().__init__(detail)

ns = {
    "os": os, "io": io, "json": json, "re": re, "sys": sys, "time": time, "wave": wave, "inspect": inspect,
    "threading": threading, "Path": Path, "Any": Any, "Dict": Dict, "List": List, "Optional": Optional, "Tuple": Tuple,
    "_as_queue": queue, "_as_struct": struct, "_FastAPIStreamingResponse": FakeStreamingResponse,
    "HTTPException": FakeHTTPException, "MODEL_ID": "hexgrad/Kokoro-82M", "MODEL_DIR": "",
    "TRUST_REMOTE_CODE": False, "_LOCK": threading.Lock(), "_KOKORO_ZH_PIPELINE": None, "_KOKORO_ZH_FAIL_AT": 0.0,
    "_PIPELINE": None, "_L4_RUNTIME_FLAGS": {}, "L4_AUDIO_BACKEND": "native", "L4_MAX_NUM_SEQS": 8, "L4_QUANT_TAG": "",
    "_torch_inference_ctx": lambda: nullcontext(), "_run_on_gpu_thread": lambda fn, *a, **kw: fn(*a, **kw),
    "_pick_torch_dtype": lambda: "bf16",
}
exec(compile(ast.Module(body=keep, type_ignores=[]), "audio_stream.py", "exec"), ns)

# 1. 44 字节 0xFFFFFFFF 流式 WAV 头精确校验
hdr = ns["_build_streaming_wav_header"](24000, 1, 16)
assert len(hdr) == 44 and hdr[:4] == b"RIFF" and hdr[8:12] == b"WAVE" and hdr[36:40] == b"data"
assert struct.unpack_from("<I", hdr, 4)[0] == 0xFFFFFFFF
assert struct.unpack_from("<I", hdr, 40)[0] == 0xFFFFFFFF

# 2. Kokoro 原生生成器真流式 StreamingResponse（WAV 与裸 PCM 双格式）
fake_kokoro = lambda text, voice="af_heart", speed=1.0: iter([("g1", "p1", [0.1, -0.1, 0.2, -0.2]), ("g2", "p2", [0.3, -0.3])])
ns["_load_pipeline_locked"] = lambda: (fake_kokoro, "kokoro")
req_k = types.SimpleNamespace(input="Hello world", voice="default", speed=1.0, steps=None, num_inference_steps=None)
resp_wav = ns["_create_audio_streaming_response"](req_k, "wav")
assert resp_wav.media_type == "audio/wav" and len(resp_wav.chunks) == 3 and resp_wav.chunks[0] == hdr
assert resp_wav.headers.get("X-Nexus-Audio-Stream") == "true"
resp_pcm = ns["_create_audio_streaming_response"](req_k, "pcm")
assert resp_pcm.media_type == "audio/pcm" and len(resp_pcm.chunks) == 2 and not resp_pcm.chunks[0].startswith(b"RIFF")

# 3. 非生成器引擎分句流式吐块
sents_seen = []
def fake_fwd(pipe, kind, r, steps):
    sents_seen.append(r.input)
    return ns["_pcm_to_wav_bytes"]([0.1, -0.1, 0.2, -0.2], 24000)
ns["_load_pipeline_locked"] = lambda: (object(), "voxcpm")
ns["_run_audio_forward_locked"] = fake_fwd
class SubReq:
    def __init__(self, **kw): self.__dict__.update(kw)
resp_sent = ns["_create_audio_streaming_response"](SubReq(input="第一句话测试流式。第二句话继续输出！", voice="default", speed=1.0, steps=None, num_inference_steps=None), "wav")
assert len(sents_seen) == 2 and resp_sent.chunks[0] == hdr and len(resp_sent.chunks) == 3

# 4. AceStepPipeline 原生 Diffusers 加载与中英文推理
ace_calls = []
class FakeAceVAE:
    def __init__(self): self.tiled = False
    def enable_tiling(self): self.tiled = True
class FakeAcePipe:
    sample_rate = 48000
    def __init__(self):
        self.vae = FakeAceVAE()
        self.dev = "cpu"
    @classmethod
    def from_pretrained(cls, mdir, torch_dtype=None):
        ace_calls.append(("load", mdir, torch_dtype))
        return cls()
    def to(self, dev):
        self.dev = dev
        return self
    def __call__(self, prompt, lyrics, audio_duration=60.0, vocal_language="en", num_inference_steps=8, shift=3.0, generator=None):
        ace_calls.append(("infer", vocal_language, num_inference_steps, shift, audio_duration))
        return types.SimpleNamespace(audios=[[[0.1, -0.1, 0.2], [0.1, -0.1, 0.2]]])
fake_df = types.ModuleType("diffusers")
fake_df.AceStepPipeline = FakeAcePipe
sys.modules["diffusers"] = fake_df
fake_torch = types.ModuleType("torch")
fake_torch.bfloat16 = "bf16"; fake_torch.float16 = "fp16"; fake_torch.float32 = "fp32"
fake_torch.cuda = types.SimpleNamespace(is_available=lambda: True, get_device_capability=lambda idx: (8, 9), mem_get_info=lambda idx: (int(22*1024**3), int(24*1024**3)))
sys.modules["torch"] = fake_torch

pipe_ace, kind_ace = ns["_load_acestep_diffusers_locked"]("/tmp/ace-diffusers")
assert kind_ace == "acestep15_xl_turbo_diffusers" and pipe_ace.dev == "cuda" and pipe_ace.vae.tiled is True
assert ace_calls[0] == ("load", "/tmp/ace-diffusers", "bf16")
assert ns["_L4_RUNTIME_FLAGS"]["engine"] == "acestep15_xl_turbo_diffusers" and ns["_L4_RUNTIME_FLAGS"]["vae_tiling"] == "on"
wav_zh = ns["_run_acestep_diffusers_infer"](pipe_ace, types.SimpleNamespace(input="月光洒在江面上", voice="pop", language=None, duration=30.0, seed=None), None)
assert wav_zh[:4] == b"RIFF" and ace_calls[-1] == ("infer", "zh", 8, 3.0, 30.0), ace_calls[-1]
wav_en = ns["_run_acestep_diffusers_infer"](pipe_ace, types.SimpleNamespace(input="Dancing under starlight", voice="pop", language=None, duration=30.0, seed=None), None)
assert wav_en[:4] == b"RIFF" and ace_calls[-1] == ("infer", "en", 8, 3.0, 30.0), ace_calls[-1]

# 5. CosyVoice3 CUDA fp16=True 与 YuE2 本地 _aux_repos YuE2-Vae 识别
cv_init = []
fake_cv_mod = types.ModuleType("cosyvoice"); fake_cv_cli = types.ModuleType("cosyvoice.cli"); fake_cv_cv = types.ModuleType("cosyvoice.cli.cosyvoice")
fake_cv_cv.AutoModel = lambda **kw: (cv_init.append(kw) or object())
sys.modules["cosyvoice"] = fake_cv_mod; sys.modules["cosyvoice.cli"] = fake_cv_cli; sys.modules["cosyvoice.cli.cosyvoice"] = fake_cv_cv
ns["MODEL_DIR"] = "/tmp/cv3"
ns["_load_audio_flagship_locked"]("cosyvoice3")
assert cv_init and cv_init[0].get("fp16") is True, cv_init

yue_init = []
fake_yue = types.ModuleType("yue2")
class FakeYuE2:
    @classmethod
    def from_pretrained(cls, mdir, device="cuda", vae_path=None):
        yue_init.append((mdir, device, vae_path))
        return cls()
fake_yue.YuE2Pipeline = FakeYuE2
sys.modules["yue2"] = fake_yue
with tempfile.TemporaryDirectory() as td:
    vae_dir = Path(td) / "_aux_repos" / "m-a-p_YuE2-Vae"
    vae_dir.mkdir(parents=True)
    ns["MODEL_DIR"] = td
    ns["_load_audio_flagship_locked"]("yue2")
    assert yue_init and yue_init[0][2] == str(vae_dir), yue_init

# 6. acestep15_xl_turbo 补齐 _resolve_repo_root / _ensure_sys_path 与 config_path 兜底
ace_l4_calls = []
fake_ace = types.ModuleType("acestep")
fake_ace_h = types.ModuleType("acestep.handler")
class FakeAceL4Handler:
    def initialize_service(self, **kw):
        ace_l4_calls.append(kw)
fake_ace_h.AceStepHandler = FakeAceL4Handler
sys.modules["acestep"] = fake_ace; sys.modules["acestep.handler"] = fake_ace_h
with tempfile.TemporaryDirectory() as td:
    repo_d = Path(td) / "ACE-Step-1.5"
    repo_d.mkdir()
    m_d = Path(td) / "ace_model"
    (m_d / "acestep-v15-turbo").mkdir(parents=True)
    os.environ["NEXUS_ACESTEP_DIR"] = str(repo_d)
    ns["MODEL_DIR"] = str(m_d)
    ns["_load_l4_audio_flagship_locked"]("acestep15_xl_turbo")
    assert str(repo_d) in sys.path and ace_l4_calls and ace_l4_calls[0]["config_path"] == "acestep-v15-turbo", ace_l4_calls
print("S90_AUDIO_STREAM_ACESTEP_OK")
`
		cmd := exec.Command(py, "-X", "utf8", "-c", pyScript)
		cmd.Stdin = strings.NewReader(MultimodalServerSource())
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "S90_AUDIO_STREAM_ACESTEP_OK") {
			t.Fatalf("S90_04 音频流式与 AceStepPipeline 单测失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("S90_05_转写增强_BatchedFW_SenseVoiceVAD_FunASRNano与Qwen3无盘SDPA", func(t *testing.T) {
		// Go 侧 TranscriptionParams 与 RenderTranscriptionEnvBlock 校验
		envBlock, err := RenderTranscriptionEnvBlock(TranscriptionParams{
			ComputeType:   "int8_float16",
			VADFilter:     "on",
			BeamSize:      2,
			BatchSize:     16,
			MaxConcurrent: 4,
		})
		if err != nil {
			t.Fatalf("RenderTranscriptionEnvBlock 失败: %v", err)
		}
		for _, want := range []string{
			`export NEXUS_FW_COMPUTE_TYPE="int8_float16"`,
			`export NEXUS_FW_VAD_FILTER="on"`,
			`export NEXUS_FW_BEAM_SIZE="2"`,
			`export NEXUS_FW_BATCH_SIZE="16"`,
			`export NEXUS_ASR_MAX_CONCURRENT="4"`,
		} {
			if !strings.Contains(envBlock, want) {
				t.Errorf("转写环境变量块缺少 %q:\n%s", want, envBlock)
			}
		}
		if _, badErr := RenderTranscriptionEnvBlock(TranscriptionParams{ComputeType: "float16;id"}); badErr == nil {
			t.Fatal("非法 compute_type 命令注入未被拦截")
		}
		if _, badErr := RenderTranscriptionEnvBlock(TranscriptionParams{BatchSize: 999}); badErr == nil {
			t.Fatal("越界 batch_size 未被拦截")
		}

		// Python 侧实跑拼装后的 TranscriptionServer()
		py := requirePythonForTest(t)
		pyScript := `
import importlib.util, os, sys, types

# 无全局 numpy 环境（如纯净 WSL Linux）自动注入轻量替身，保证单测不依赖宿主第三方科学计算包
try:
    import numpy  # noqa: F401
except ModuleNotFoundError:
    fake_np = types.ModuleType("numpy")
    fake_np.float32 = "float32"
    class ndarray:
        def __init__(self, vals):
            self._data = [float(x) for x in vals]
            self.size = len(self._data)
            self.shape = (self.size,)
            self.ndim = 1
            self.dtype = "float32"
        def reshape(self, *shape):
            return self
        def mean(self):
            return sum(self._data) / self.size if self.size else 0.0
        def __len__(self):
            return self.size
        def __iter__(self):
            return iter(self._data)
        def __getitem__(self, item):
            if isinstance(item, slice):
                return ndarray(self._data[item])
            return self._data[item]
    fake_np.ndarray = ndarray
    fake_np.asarray = lambda x, dtype=None: x if isinstance(x, ndarray) else ndarray(x)
    fake_np.abs = lambda x: ndarray(abs(v) for v in (x._data if isinstance(x, ndarray) else x))
    sys.modules["numpy"] = fake_np

src = sys.stdin.read()
ns = {}
exec(compile(src, "transcription_server_s90.py", "exec"), ns)

# 1. faster-whisper：num_workers=2 + BatchedInferencePipeline(batch_size=16) + onnxruntime 缺失降级 VAD
fw_rec = {"wm": [], "batched": [], "trans": []}
fake_fw = types.ModuleType("faster_whisper")
class FakeWM:
    def __init__(self, mid, device="cpu", compute_type="int8", num_workers=1):
        fw_rec["wm"].append((mid, device, compute_type, num_workers))
class BatchedInferencePipeline:
    def __init__(self, model, batch_size=16):
        fw_rec["batched"].append((model, batch_size))
    def transcribe(self, data, **kw):
        fw_rec["trans"].append(kw)
        return [types.SimpleNamespace(text="你好世界", start=0.0, end=1.2)], None
fake_fw.WhisperModel = FakeWM
fake_fw.BatchedInferencePipeline = BatchedInferencePipeline
sys.modules["faster_whisper"] = fake_fw

orig_find_spec = importlib.util.find_spec
importlib.util.find_spec = lambda name, *a, **kw: None if name == "onnxruntime" else orig_find_spec(name, *a, **kw)
try:
    env = {"NEXUS_FW_COMPUTE_TYPE": "int8_float16", "NEXUS_FW_VAD_FILTER": "on", "NEXUS_FW_BEAM_SIZE": "2", "NEXUS_FW_BATCH_SIZE": "16"}
    eng, _ = ns["load_faster_whisper_engine"]("org/fw-turbo", False, env)
    assert fw_rec["wm"][0] == ("org/fw-turbo", "cpu", "int8_float16", 2), fw_rec["wm"]
    assert len(fw_rec["batched"]) == 1 and fw_rec["batched"][0][1] == 16
    txt, chks = ns["run_faster_whisper_infer"](eng, [0.0]*1600, 16000, language="zh", env=env)
    assert txt == "你好世界" and fw_rec["trans"][0]["vad_filter"] is False and fw_rec["trans"][0]["beam_size"] == 2 and fw_rec["trans"][0]["batch_size"] == 16, fw_rec["trans"]
    hp = ns["build_asr_health_payload"]("org/fw-turbo", "faster_whisper", 4)
    assert hp["engine"] == "faster_whisper" and hp["compute_type"] == "int8_float16" and hp["vad_enabled"] is False and hp["max_concurrent"] == 4, hp
finally:
    importlib.util.find_spec = orig_find_spec

# 2. SenseVoice：挂载 fsmn-vad(30000) + batch_size_s=60, merge_vad=True
sv_rec = {"init": [], "gen": []}
fake_funasr = types.ModuleType("funasr")
fake_funasr_u = types.ModuleType("funasr.utils")
fake_funasr_pp = types.ModuleType("funasr.utils.postprocess_utils")
fake_funasr_pp.rich_transcription_postprocess = lambda s: s.strip()
class FakeSV:
    def __init__(self, **kw): sv_rec["init"].append(kw)
    def generate(self, **kw): sv_rec["gen"].append(kw); return [{"text": "长音频无截断"}]
fake_funasr.AutoModel = FakeSV
sys.modules["funasr"] = fake_funasr; sys.modules["funasr.utils"] = fake_funasr_u; sys.modules["funasr.utils.postprocess_utils"] = fake_funasr_pp
sv_eng, sv_pp = ns["load_asr_engine"]("FunAudioLLM/SenseVoiceSmall", "sensevoice", False, {})
assert sv_rec["init"][0]["vad_model"] == "fsmn-vad" and sv_rec["init"][0]["vad_kwargs"] == {"max_single_segment_time": 30000} and sv_rec["init"][0]["trust_remote_code"] is False
sv_out = ns["run_sensevoice_infer"](sv_eng, sv_pp, [0.0]*1600, "zh")
assert sv_rec["gen"][0]["batch_size_s"] == 60 and sv_rec["gen"][0]["merge_vad"] is True and sv_out[0]["text"] == "长音频无截断"

# 3. Fun-ASR-Nano-2512-hf：AutoProcessor + AutoModelForSpeechSeq2Seq + trust_remote_code=False + apply_transcription_request
assert ns["resolve_asr_mode"](None, {"NEXUS_ASR": "fun_asr_nano"}) == "fun_asr_nano"
nano_rec = {"proc": [], "model": [], "req": [], "gen": []}
fake_torch = types.ModuleType("torch")
fake_torch.bfloat16 = "bf16"; fake_torch.float16 = "fp16"; fake_torch.float32 = "fp32"
fake_torch.cuda = types.SimpleNamespace(is_available=lambda: True, get_device_capability=lambda idx: (8, 9), empty_cache=lambda: None)
sys.modules["torch"] = fake_torch

class FakeIDs:
    def __init__(self, cols): self.shape = (1, cols)
    def __getitem__(self, sl): return FakeIDs(4)
class FakeNanoProc:
    @classmethod
    def from_pretrained(cls, mid, trust_remote_code=True):
        nano_rec["proc"].append((mid, trust_remote_code))
        return cls()
    def apply_transcription_request(self, audio, language=None, processor_kwargs=None):
        nano_rec["req"].append((type(audio).__name__, language, processor_kwargs))
        return {"input_ids": FakeIDs(3)}
    def batch_decode(self, ids, skip_special_tokens=True):
        return ["星穹语音转写完成"]
class FakeNanoModel:
    device = "cuda:0"; dtype = "bf16"
    @classmethod
    def from_pretrained(cls, mid, **kw):
        nano_rec["model"].append((mid, kw))
        return cls()
    def eval(self): pass
    def generate(self, **kw):
        nano_rec["gen"].append(kw)
        return FakeIDs(7)

q3_rec = {"model": [], "disk_writes": 0, "audio_type": ""}
class FakeQ3Model:
    device = "cuda:0"; dtype = "bf16"
    @classmethod
    def from_pretrained(cls, mid, **kw):
        q3_rec["model"].append(kw)
        return cls()
    def eval(self): pass
    def generate(self, **kw): return FakeIDs(6)
class FakeQ3Proc:
    def apply_transcription_request(self, audio, language=None, sampling_rate=16000):
        q3_rec["audio_type"] = type(audio).__name__
        return {"input_ids": FakeIDs(2)}
    def decode(self, ids, return_format="transcription_only"):
        return ["内存零落盘成功"]

fake_tf = types.ModuleType("transformers")
fake_tf.AutoProcessor = FakeNanoProc
fake_tf.AutoModelForSpeechSeq2Seq = FakeNanoModel
fake_tf.AutoModelForMultimodalLM = FakeQ3Model
sys.modules["transformers"] = fake_tf
fake_sf = types.ModuleType("soundfile")
fake_sf.write = lambda *a, **kw: q3_rec.__setitem__("disk_writes", q3_rec["disk_writes"] + 1)
sys.modules["soundfile"] = fake_sf

nano_eng, nano_tag = ns["load_asr_engine"]("FunAudioLLM/Fun-ASR-Nano-2512-hf", "fun_asr_nano", True, {})
assert nano_tag == "fun_asr_nano" and nano_rec["proc"][0][1] is False and nano_rec["model"][0][1]["trust_remote_code"] is False
assert nano_rec["model"][0][1]["attn_implementation"] == "sdpa"
nano_txt, _ = ns["run_fun_asr_nano_infer"](nano_eng, [0.01]*1600, 16000, language="zh")
assert nano_txt == "星穹语音转写完成" and nano_rec["req"][0][1] == "zh" and nano_rec["gen"][0]["do_sample"] is False

# 4. Qwen3-ASR：CUDA 开启 attn_implementation="sdpa" 且优先内存 numpy 数组零磁盘中转
ns["load_qwen3_asr_engine"]("Qwen/Qwen3-ASR-1.7B-hf", True)
assert q3_rec["model"][0]["attn_implementation"] == "sdpa"
q3_txt, _ = ns["run_qwen3_asr_infer"]((FakeQ3Proc(), FakeQ3Model()), [0.01]*1600, 16000, language="zh")
assert q3_txt == "内存零落盘成功" and q3_rec["disk_writes"] == 0 and q3_rec["audio_type"] == "ndarray", q3_rec
print("S90_TRANSCRIPTION_ALL_OK")
`
		cmd := exec.Command(py, "-X", "utf8", "-c", pyScript)
		cmd.Stdin = strings.NewReader(TranscriptionServer())
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "S90_TRANSCRIPTION_ALL_OK") {
			t.Fatalf("S90_05 语音转写增强单测失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("S90_06_SGLangOmni精确阶段名与显存封顶实跑及bash语法校验", func(t *testing.T) {
		bashBin := findBashForR29Test(t)
		pyBin := requirePythonForTest(t)

		// 1. bash -n 语法检查：覆盖新音频/视频渲染脚本与安装/拉起片段
		for _, tc := range []struct {
			name string
			p    MultimodalParams
		}{
			{"acestep_diffusers", MultimodalParams{Modality: "audio", ModelID: "ACE-Music/acestep-v15-xl-turbo-diffusers", PipelineKind: "acestep15_xl_turbo_diffusers", Port: 8090, StreamChunked: "off"}},
			{"dots_tts", MultimodalParams{Modality: "audio", ModelID: "dots-studio/dots.tts-mf", PipelineKind: "dots_tts_sglang_omni", Port: 8090, MaxNumSeqs: 8, StreamChunked: "on"}},
			{"qwen3_06b", MultimodalParams{Modality: "audio", ModelID: "Qwen/Qwen3-TTS-12Hz-0.6B-Base", PipelineKind: "qwen3_tts_06b_sglang_omni", Port: 8090, MaxNumSeqs: 16, StreamChunked: "on"}},
			{"fun_asr_sgl", MultimodalParams{Modality: "audio", ModelID: "FunAudioLLM/Fun-ASR-Nano-2512-hf", PipelineKind: "fun_asr_nano_sglang_omni", Port: 8090, MaxNumSeqs: 16}},
			{"comfy_wan22_a14b", MultimodalParams{Modality: "video", ModelID: "Comfy-Org/Wan-2.2", PipelineKind: "comfy_wan22_a14b_4step", Port: 8200, Steps: 4, Frames: 49, FPS: 16, Resolution: "832x480", SageAttention: "on", VAETiling: "on"}},
			{"comfy_ltx_13b", MultimodalParams{Modality: "video", ModelID: "Lightricks/LTX-Video", PipelineKind: "comfy_ltx_video_13b", Port: 8200, Steps: 8, Frames: 49, FPS: 24, Resolution: "768x512", FixedSigmas: "1.0,0.9937,0.9875,0.9812,0.975,0.9094,0.725,0.4219,0.0"}},
		} {
			rendered, err := RenderMultimodalLauncher(tc.p)
			if err != nil {
				t.Fatalf("渲染 %s 失败: %v", tc.name, err)
			}
			c := exec.Command(bashBin, "-n")
			c.Stdin = strings.NewReader(rendered)
			if out, err := c.CombinedOutput(); err != nil {
				t.Fatalf("bash -n 校验 %s 失败: %v\n%s", tc.name, err, string(out))
			}
		}

		// 2. 验证 audio_setup.sh yue2 分支调用 _nexus_ensure_isolated_cuda_torch
		audioSetup := mustReadAsset("multimodal_audio_setup.sh")
		yueIdx := strings.Index(audioSetup, `"$NEXUS_MM_ENV_PROFILE" = "yue2"`)
		if yueIdx < 0 || !strings.Contains(audioSetup[yueIdx:yueIdx+180], "_nexus_ensure_isolated_cuda_torch") {
			t.Fatal("multimodal_audio_setup.sh 的 yue2 分支缺少 _nexus_ensure_isolated_cuda_torch 调用")
		}
		// 验证 ResolveMultimodalEnvProfile 路由准确性
		if prof, _ := ResolveMultimodalEnvProfile("audio", "ACE-Music/acestep-v15-xl-turbo-diffusers", nil, "acestep15_xl_turbo_diffusers"); prof != "diffusers" {
			t.Errorf("acestep15_xl_turbo_diffusers 应路由至 diffusers，实际 %q", prof)
		}
		for _, sglKind := range []string{"dots_tts_sglang_omni", "qwen3_tts_06b_sglang_omni", "fun_asr_nano_sglang_omni"} {
			if prof, _ := ResolveMultimodalEnvProfile("audio", "org/model", nil, sglKind); prof != "sglang-omni" {
				t.Errorf("%s 应路由至 sglang-omni，实际 %q", sglKind, prof)
			}
		}

		// 3. 在真实 bash 中模拟 L4 (23034 MiB) 与大卡 (40960/97887 MiB) 实跑 multimodal_sglang_launch.sh：
		//    强校验全系 SGLang Omni 模型精确 stage_name、显存封顶、cuda_graph_max_bs >= max_running_requests 不变量，
		//    以及 dots.tts-mf 独享 0.30 / 共卡 0.26 / 大卡 0.30（全部 >= 0.26 高于 L4 实测最低门槛 0.204）。
		sglRaw := mustReadAsset("multimodal_sglang_launch.sh")
		if strings.Contains(sglRaw, `_sgl_bs" -gt`) {
			t.Fatal("multimodal_sglang_launch.sh 仍残留 _sgl_bs 截断逻辑，可能触发 cuda_graph_max_bs < max_running_requests 崩溃")
		}
		tmpDir := t.TempDir()
		fakeBin := filepath.Join(tmpDir, "bin")
		fakeRepo := filepath.Join(tmpDir, "sglang-omni")
		cfgDir := filepath.Join(fakeRepo, "examples", "configs")
		if err := os.MkdirAll(fakeBin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cfgDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, yf := range []string{"qwen3_tts_1_7b_customvoice.yaml", "qwen3_tts_0_6b.yaml", "dots_tts.yaml", "s2pro_tts.yaml"} {
			if err := os.WriteFile(filepath.Join(cfgDir, yf), []byte("ok: true\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(fakeBin, "sgl-omni"), []byte("#!/usr/bin/env bash\nif [ \"$1\" = \"serve\" ] && [ \"$2\" = \"--help\" ]; then echo '--model-name'; exit 0; fi\nprintf 'ARGS:%s\\n' \"$*\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fakeBin, "nvidia-smi"), []byte("#!/usr/bin/env bash\necho \"${FAKE_GPU_MIB:-23034}\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		reMaxReq := regexp.MustCompile(`--[a-z_]+\.(?:engine|factory)\.max_running_requests\s+(\d+)`)
		reGraphBS := regexp.MustCompile(`--[a-z_]+\.engine\.cuda_graph_max_bs\s+(\d+)`)
		reDotsFrac := regexp.MustCompile(`--latent_engine\.engine\.mem_fraction_static\s+([0-9.]+)`)

		for _, tc := range []struct {
			name        string
			gpuMiB      string
			kind        string
			repo        string
			coRes       string
			maxSeqs     string
			wants       []string
			forbid      []string
			checkDotsGe float64
		}{
			{
				name: "voxcpm2_L4_0.45_8_8", gpuMiB: "23034",
				kind: "voxcpm2_sglang_omni", repo: "openbmb/VoxCPM2",
				wants: []string{"--tts_engine.engine.mem_fraction_static 0.45", "--tts_engine.engine.max_running_requests 8", "--tts_engine.engine.cuda_graph_max_bs 8"},
			},
			{
				name: "voxcpm2_L4_覆写12同步12", gpuMiB: "23034",
				kind: "voxcpm2_sglang_omni", repo: "openbmb/VoxCPM2", maxSeqs: "12",
				wants: []string{"--tts_engine.engine.max_running_requests 12", "--tts_engine.engine.cuda_graph_max_bs 12"},
			},
			{
				name: "qwen3_17b_L4_0.35_8_8", gpuMiB: "23034",
				kind: "qwen3_tts_sglang_omni", repo: "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice",
				wants: []string{"qwen3_tts_1_7b_customvoice.yaml", "--tts_engine.engine.mem_fraction_static 0.35", "--tts_engine.engine.max_running_requests 8", "--tts_engine.engine.cuda_graph_max_bs 8"},
			},
			{
				name: "qwen3_17b_L4_覆写12同步12", gpuMiB: "23034",
				kind: "qwen3_tts_sglang_omni", repo: "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice", maxSeqs: "12",
				wants: []string{"--tts_engine.engine.max_running_requests 12", "--tts_engine.engine.cuda_graph_max_bs 12"},
			},
			{
				name: "qwen3_17b_大卡默认16_16", gpuMiB: "40960",
				kind: "qwen3_tts_sglang_omni", repo: "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice",
				wants: []string{"--tts_engine.engine.max_running_requests 16", "--tts_engine.engine.cuda_graph_max_bs 16"},
			},
			{
				name: "qwen3_06b_L4_0.25_12_12", gpuMiB: "23034",
				kind: "qwen3_tts_06b_sglang_omni", repo: "Qwen/Qwen3-TTS-12Hz-0.6B-Base",
				wants: []string{"qwen3_tts_0_6b.yaml", "--tts_engine.engine.mem_fraction_static 0.25", "--tts_engine.engine.max_running_requests 12", "--tts_engine.engine.cuda_graph_max_bs 12"},
			},
			{
				name: "qwen3_06b_L4_覆写16同步16", gpuMiB: "23034",
				kind: "qwen3_tts_06b_sglang_omni", repo: "Qwen/Qwen3-TTS-12Hz-0.6B-Base", maxSeqs: "16",
				wants: []string{"--tts_engine.engine.max_running_requests 16", "--tts_engine.engine.cuda_graph_max_bs 16"},
			},
			{
				name: "qwen3_06b_大卡默认24_24", gpuMiB: "40960",
				kind: "qwen3_tts_06b_sglang_omni", repo: "Qwen/Qwen3-TTS-12Hz-0.6B-Base",
				wants: []string{"--tts_engine.engine.max_running_requests 24", "--tts_engine.engine.cuda_graph_max_bs 24"},
			},
			{
				name: "cosyvoice3_L4_0.35_8_8", gpuMiB: "23034",
				kind: "cosyvoice3_sglang_omni", repo: "FunAudioLLM/Fun-CosyVoice3-0.5B-2512",
				wants: []string{"--tts_engine.engine.mem_fraction_static 0.35", "--tts_engine.engine.max_running_requests 8", "--tts_engine.engine.cuda_graph_max_bs 8"},
			},
			{
				name: "cosyvoice3_L4_覆写12同步12", gpuMiB: "23034",
				kind: "cosyvoice3_sglang_omni", repo: "FunAudioLLM/Fun-CosyVoice3-0.5B-2512", maxSeqs: "12",
				wants: []string{"--tts_engine.engine.max_running_requests 12", "--tts_engine.engine.cuda_graph_max_bs 12"},
			},
			{
				name: "cosyvoice3_大卡默认16_16", gpuMiB: "40960",
				kind: "cosyvoice3_sglang_omni", repo: "FunAudioLLM/Fun-CosyVoice3-0.5B-2512",
				wants: []string{"--tts_engine.engine.max_running_requests 16", "--tts_engine.engine.cuda_graph_max_bs 16"},
			},
			{
				name: "dots_tts_L4独享_latent_engine_0.30_8_8", gpuMiB: "23034",
				kind: "dots_tts_sglang_omni", repo: "dots-studio/dots.tts-mf",
				wants:       []string{"dots_tts.yaml", "--latent_engine.engine.mem_fraction_static 0.30", "--latent_engine.engine.max_running_requests 8", "--latent_engine.engine.cuda_graph_max_bs 8"},
				forbid:      []string{"--tts_engine."},
				checkDotsGe: 0.26,
			},
			{
				name: "dots_tts_L4共驻_latent_engine_0.26_8_8", gpuMiB: "23034",
				kind: "dots_tts_sglang_omni", repo: "dots-studio/dots.tts-mf", coRes: "1",
				wants:       []string{"dots_tts.yaml", "--latent_engine.engine.mem_fraction_static 0.26", "--latent_engine.engine.max_running_requests 8", "--latent_engine.engine.cuda_graph_max_bs 8"},
				forbid:      []string{"--tts_engine."},
				checkDotsGe: 0.26,
			},
			{
				name: "dots_tts_大卡_latent_engine_0.30_8_8", gpuMiB: "40960",
				kind: "dots_tts_sglang_omni", repo: "dots-studio/dots.tts-mf",
				wants:       []string{"dots_tts.yaml", "--latent_engine.engine.mem_fraction_static 0.30", "--latent_engine.engine.max_running_requests 8", "--latent_engine.engine.cuda_graph_max_bs 8"},
				forbid:      []string{"--tts_engine."},
				checkDotsGe: 0.26,
			},
			{
				name: "dots_tts_L4覆写12同步12", gpuMiB: "23034",
				kind: "dots_tts_sglang_omni", repo: "dots-studio/dots.tts-mf", maxSeqs: "12",
				wants:       []string{"--latent_engine.engine.max_running_requests 12", "--latent_engine.engine.cuda_graph_max_bs 12"},
				forbid:      []string{"--tts_engine."},
				checkDotsGe: 0.26,
			},
			{
				name: "fun_asr_nano_L4_asr_0.30_16", gpuMiB: "23034",
				kind: "fun_asr_nano_sglang_omni", repo: "FunAudioLLM/Fun-ASR-Nano-2512-hf",
				wants:  []string{"--asr.engine.mem_fraction_static 0.30", "--asr.engine.max_running_requests 16"},
				forbid: []string{"--tts_engine.", "--latent_engine."},
			},
			{
				name: "zonos3_mini_L4共卡降池0.45_覆写12同步12", gpuMiB: "23034",
				kind: "zonos3_mini", repo: "Zyphra/ZONOS3-Mini", coRes: "1", maxSeqs: "12",
				wants: []string{"--tts_engine.gpu_memory_fraction 0.45", "--tts_engine.factory.max_running_requests 12", "--tts_engine.engine.cuda_graph_max_bs 12"},
			},
			{
				name: "ming3_tts_L4覆写12同步12", gpuMiB: "23034",
				kind: "ming3_tts", repo: "inclusionAI/Ming-3.0-tts-0.5B", maxSeqs: "12",
				wants: []string{"--tts_engine.engine.max_running_requests 12", "--tts_engine.engine.cuda_graph_max_bs 12"},
			},
			{
				name: "fish_s2_pro_L4覆写8同步8", gpuMiB: "23034",
				kind: "fish_s2_pro", repo: "fishaudio/s2-pro", maxSeqs: "8",
				wants: []string{"--tts_engine.engine.max_running_requests 8", "--tts_engine.engine.cuda_graph_max_bs 8"},
			},
			{
				name: "fish_s2_pro_大卡覆写24同步24", gpuMiB: "97887",
				kind: "fish_s2_pro", repo: "fishaudio/s2-pro", maxSeqs: "24",
				wants: []string{"--tts_engine.engine.max_running_requests 24", "--tts_engine.engine.cuda_graph_max_bs 24"},
			},
		} {
			runDir := filepath.Join(tmpDir, "run-"+tc.name)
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
				"NEXUS_SGLANG_OMNI_DIR="+fakeRepo,
				"NEXUS_MM_PY="+pyBin,
				"NEXUS_RUN_DIR="+runDir,
				"NEXUS_MM_LOCAL_DIR=/tmp/fake_model",
				"NEXUS_MM_PORT=8090",
				"NEXUS_MM_PIPELINE_KIND="+tc.kind,
				"NEXUS_MM_REPO="+tc.repo,
				"NEXUS_MM_CO_RESIDENT="+tc.coRes,
				"NEXUS_MM_MAX_NUM_SEQS="+tc.maxSeqs,
			)
			outSh, errSh := cmdSh.CombinedOutput()
			if errSh != nil {
				t.Fatalf("SGLang 启动脚本实跑失败 (%s): err=%v\n%s", tc.name, errSh, string(outSh))
			}
			got := string(outSh)
			for _, w := range tc.wants {
				if !strings.Contains(got, w) {
					t.Errorf("%s 缺少预期参数 %q，实际:\n%s", tc.name, w, got)
				}
			}
			for _, f := range tc.forbid {
				if strings.Contains(got, f) {
					t.Errorf("%s 包含非法阶段参数 %q，实际:\n%s", tc.name, f, got)
				}
			}
			// 强制不变量：只要声明了 cuda_graph_max_bs 与 max_running_requests，必须满足 cuda_graph_max_bs >= max_running_requests
			reqMatch := reMaxReq.FindStringSubmatch(got)
			bsMatch := reGraphBS.FindStringSubmatch(got)
			if len(bsMatch) == 2 {
				if len(reqMatch) != 2 {
					t.Errorf("%s 声明了 cuda_graph_max_bs 但缺少 max_running_requests:\n%s", tc.name, got)
				} else {
					reqN, _ := strconv.Atoi(reqMatch[1])
					bsN, _ := strconv.Atoi(bsMatch[1])
					if bsN < reqN {
						t.Errorf("%s 违反 SGLang Omni 强不变量 cuda_graph_max_bs(%d) < max_running_requests(%d):\n%s", tc.name, bsN, reqN, got)
					}
				}
			}
			if tc.checkDotsGe > 0 {
				fracMatch := reDotsFrac.FindStringSubmatch(got)
				if len(fracMatch) != 2 {
					t.Errorf("%s 缺少 --latent_engine.engine.mem_fraction_static:\n%s", tc.name, got)
				} else if fv, pErr := strconv.ParseFloat(fracMatch[1], 64); pErr != nil || fv < tc.checkDotsGe {
					t.Errorf("%s dots.tts-mf 静态显存比例 %.4f 低于安全下限 %.2f（L4 实测门槛 0.204）", tc.name, fv, tc.checkDotsGe)
				}
			}
		}

		// 4. 真实 bash 验证：NEXUS_MM_MODALITY=audio 加载 multimodal_ext_setup.sh 后 _nexus_mm_predownload_aux 在顶层可见
		extSetup := strings.ReplaceAll(mustReadAsset("multimodal_ext_setup.sh"), "{{TORCH_COMPAT_B64}}", "")
		cmdAudioAux := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmdAudioAux.Stdin = strings.NewReader("set -e\n" + extSetup + "\ndeclare -F _nexus_mm_predownload_aux >/dev/null && echo AUDIO_AUX_FN_OK\n")
		cmdAudioAux.Env = append(os.Environ(),
			"NEXUS_USE_ISOLATED_VENV=0",
			"NEXUS_MM_MODALITY=audio",
			"NEXUS_RUN_DIR="+tmpDir,
		)
		if outAux, errAux := cmdAudioAux.CombinedOutput(); errAux != nil || !strings.Contains(string(outAux), "AUDIO_AUX_FN_OK") {
			t.Fatalf("audio 模态加载 multimodal_ext_setup.sh 后缺少 _nexus_mm_predownload_aux 定义: err=%v\n%s", errAux, string(outAux))
		}

		// 5. 音乐时长透传与安全限幅 [5.0, 240.0]（缺省 30.0）：同步覆盖 acestep15 与 modular_minimax_music3
		musicDurPy := `
import ast, io, os, re, sys, tempfile, types, wave
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

src = sys.stdin.read()
tree = ast.parse(src)
wanted_funcs = {
    "_filter_kwargs_for_callable", "_extract_music_prompt_and_lyrics",
    "_run_audio_flagship_inner", "_run_audio_forward_inner",
}
keep = []
for node in tree.body:
    if isinstance(node, ast.FunctionDef) and node.name in wanted_funcs:
        node.decorator_list = []
        keep.append(node)

class FakeHTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code; self.detail = detail; super().__init__(detail)

ace_durs = []
mm_durs = []
fake_ace = types.ModuleType("acestep")
fake_ace_inf = types.ModuleType("acestep.inference")
class FakeGenParams:
    def __init__(self, caption="", lyrics="", duration=30.0, inference_steps=8, seed=-1):
        self.duration = duration
        ace_durs.append(duration)
class FakeGenCfg:
    def __init__(self, batch_size=1, audio_format="wav", use_random_seed=True, seeds=None):
        pass
def fake_gen_music(dit, llm, params, cfg, save_dir=""):
    p = Path(save_dir) / "out.wav"
    buf = io.BytesIO()
    with wave.open(buf, "wb") as wf:
        wf.setnchannels(1); wf.setsampwidth(2); wf.setframerate(24000); wf.writeframes(b"\x00\x00" * 64)
    p.write_bytes(buf.getvalue())
    return types.SimpleNamespace(success=True, audios=[{"path": str(p)}])
fake_ace_inf.GenerationParams = FakeGenParams
fake_ace_inf.GenerationConfig = FakeGenCfg
fake_ace_inf.generate_music = fake_gen_music
sys.modules["acestep"] = fake_ace
sys.modules["acestep.inference"] = fake_ace_inf

ns = {
    "os": os, "re": re, "sys": sys, "tempfile": tempfile, "Path": Path,
    "Any": Any, "Dict": Dict, "List": List, "Optional": Optional, "Tuple": Tuple, "_AudReq": Any,
    "inspect": __import__("inspect"),
    "HTTPException": FakeHTTPException,
    "_DEFAULT_VOICE_ALIASES": {"", "default", "alloy", "nova", "shimmer", "echo", "onyx", "fable"},
    "_LYRICS_TAG_RE": re.compile(r"\[(?:verse|chorus|bridge|intro|outro)\]", re.IGNORECASE),
    "_build_torch_generator": lambda seed: None,
    "_validate_audio_request": lambda *a, **kw: None,
    "_pcm_to_wav_bytes": lambda arr, sr: b"RIFF" + b"\x00" * 44,
}
exec(compile(ast.Module(body=keep, type_ignores=[]), "music_dur_s90.py", "exec"), ns)

for req_kw, want in (
    ({"audio_duration": 45.0}, 45.0),
    ({"duration": 999.0}, 240.0),
    ({"duration": 1.0}, 5.0),
    ({}, 30.0),
):
    req = types.SimpleNamespace(input="[verse]\n星河璀璨", voice="warm pop", seed=None, reference_text=None, instructions=None, **req_kw)
    wav_ace = ns["_run_audio_flagship_inner"]({"dit": object(), "llm": None}, "acestep15", req, 8, None, "")
    assert wav_ace[:4] == b"RIFF"
    assert ace_durs[-1] == want, f"acestep15 期望 duration={want}，实际 {ace_durs[-1]}"

    def fake_mm_pipe(**kw):
        mm_durs.append(kw["audio_duration"])
        return {"audios": [[0.0, 0.1, 0.0, -0.1]]}
    wav_mm = ns["_run_audio_forward_inner"](fake_mm_pipe, "modular_minimax_music3", req, 12, None)
    assert wav_mm[:4] == b"RIFF"
    assert mm_durs[-1] == want, f"modular_minimax_music3 期望 audio_duration={want}，实际 {mm_durs[-1]}"

print("S90_MUSIC_DURATION_OK")
`
		cmdDur := exec.Command(pyBin, "-X", "utf8", "-c", musicDurPy)
		cmdDur.Stdin = strings.NewReader(MultimodalServerSource())
		if outDur, errDur := cmdDur.CombinedOutput(); errDur != nil || !strings.Contains(string(outDur), "S90_MUSIC_DURATION_OK") {
			t.Fatalf("S90_06 音乐时长透传与限幅单测失败: err=%v\n%s", errDur, string(outDur))
		}
	})
}
