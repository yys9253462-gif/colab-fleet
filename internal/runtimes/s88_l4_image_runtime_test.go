package runtimes

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestS88L4ImageRuntimeGraphsQuantAndLauncher 全量实测 S88 生图运行时引擎改造：
// 1）56 份内嵌资产行数/LF/BOM 红线与拼装源码 Python AST；
// 2）全部 13 套无头 ComfyUI 9e2af42e 原生节点图生成器、通用文件映射器与安全启动参数；
// 3）Diffusers 统一生命周期 _finalize_image_pipeline 全部护栏、/health 透出 l4_runtime_flags 与 ComfyUI 参数转发；
// 4）embed.go 导出 NEXUS_MM_BASE_REPO / NEXUS_MM_AUX_REPOS / NEXUS_MM_DEFAULT_GUIDANCE_SCALE 与 bash -n 校验。
func TestS88L4ImageRuntimeGraphsQuantAndLauncher(t *testing.T) {
	t.Run("S88_01_五十份资产行数红线纯LF无BOM及移除失效API", func(t *testing.T) {
		assets, err := AllAssets()
		if err != nil {
			t.Fatalf("读取内嵌资产失败: %v", err)
		}
		if len(assets) != 56 {
			t.Fatalf("预期内嵌资产精确 56 份，实际 %d 份", len(assets))
		}
		limits := map[string]int{
			"multimodal_image_quant.py":  450,
			"multimodal_comfy_graphs.py": 450,
			"multimodal_comfyui.py":      350,
		}
		for name, raw := range assets {
			if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
				t.Errorf("资产 %s 含非法 UTF-8 BOM", name)
			}
			if bytes.Contains(raw, []byte("\r")) {
				t.Errorf("资产 %s 含非法 CR 回车符", name)
			}
			lines := bytes.Count(raw, []byte("\n"))
			maxLines := 500
			if lim, ok := limits[name]; ok {
				maxLines = lim
			}
			if lines > maxLines {
				t.Errorf("资产 %s 行数 %d 超出上限 %d", name, lines, maxLines)
			}
		}
		for mustName := range limits {
			if _, ok := assets[mustName]; !ok {
				t.Errorf("AllAssets 缺少必需生图运行时脚本 %s", mustName)
			}
		}
		src := MultimodalServerSource()
		for _, forbidden := range []string{"pipe.enable_teacache(", `mode="reduce-overhead"`} {
			if strings.Contains(src, forbidden) {
				t.Errorf("拼装后的服务端源码仍残留已废弃接口 %q", forbidden)
			}
		}
	})

	t.Run("S88_02_十三套ComfyUI节点图与文件映射器和启动参数真实Python实跑", func(t *testing.T) {
		py := requirePythonForTest(t)
		pyScript := `
import ast, json, os, sys, tempfile, types
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

src = sys.stdin.read()
tree = ast.parse(src)
wanted_funcs = {
    "_parse_fixed_sigmas", "_is_qwen_image_family", "_assert_non_blackwell_nvfp4_blocked",
    "_parse_default_guidance_scale", "_detect_comfy_image_kind", "_classify_comfy_weight_category",
    "_prepare_comfy_model_links", "_resolve_comfy_weights", "_comfy_format_manual_sigmas",
    "_comfy_should_use_upsampler", "_comfy_apply_torch_compile", "_comfy_add_decode_save",
    "_build_comfy_ming_graph", "_build_comfy_flux3_graph", "_build_comfy_graph", "_build_comfy_launch_args",
}
keep = []
for node in tree.body:
    if isinstance(node, (ast.Import, ast.ImportFrom)):
        names = [a.name for a in node.names]
        if any(n.split(".")[0] in {"importlib", "shutil", "os", "json", "pathlib", "typing"} for n in names):
            keep.append(node)
    elif isinstance(node, ast.Assign):
        targets = [t.id for t in node.targets if isinstance(t, ast.Name)]
        if any(t.startswith(("_COMFY_", "_QWEN21_", "_P_IMAGE_", "L4_")) for t in targets):
            keep.append(node)
    elif isinstance(node, ast.FunctionDef) and node.name in wanted_funcs:
        keep.append(node)

ns = {
    "os": os, "json": json, "Path": Path, "Any": Any, "Dict": Dict, "List": List,
    "Optional": Optional, "Tuple": Tuple, "DEFAULT_STEPS": 8, "_L4_RUNTIME_FLAGS": {},
}
exec(compile(ast.Module(body=keep, type_ignores=[]), "comfy_graphs.py", "exec"), ns)

def by_type(graph, cls):
    return [(nid, n["inputs"]) for nid, n in graph.items() if n.get("class_type") == cls]

w_base = {"unet": "dit.safetensors", "clip": "te.safetensors", "vae": "vae.safetensors", "upsampler": "pup.safetensors", "lora": "magic_prompt_lora.safetensors"}

# 1. comfy_flux3_klein：官方模板校验 + L4_PROMPT_UPSAMPLER off / w4a8_required 切换
ns["L4_VAE_TILING"] = "on"
ns["L4_TORCH_COMPILE"] = "off"
ns["L4_PROMPT_UPSAMPLER"] = "w4a8_required"
g_f3 = ns["_build_comfy_graph"]("comfy_flux3_klein", 1024, 1024, 16, 42, "neon cat", w_base)
clips = by_type(g_f3, "CLIPLoader")
assert len(clips) == 2 and all(inp["type"] == "flux3" for _, inp in clips), clips
tg = by_type(g_f3, "TextGenerateV2")
assert len(tg) == 1 and tg[0][1]["max_length"] == 3584 and tg[0][1]["temperature"] == 1.0 and tg[0][1]["top_k"] == 1 and tg[0][1]["presence_penalty"] == 1.5 and tg[0][1]["mtp"] == "off", tg
ks = by_type(g_f3, "KSampler")
assert len(ks) == 1 and ks[0][1]["steps"] == 16 and ks[0][1]["cfg"] == 1.0 and ks[0][1]["sampler_name"] == "euler" and ks[0][1]["scheduler"] == "simple", ks
assert len(by_type(g_f3, "EmptyFlux2LatentImage")) == 1 and len(by_type(g_f3, "VAEDecodeTiled")) == 1
ns["L4_PROMPT_UPSAMPLER"] = "off"
g_f3_off = ns["_build_comfy_graph"]("comfy_flux3_klein", 1024, 1024, 16, 42, "neon cat", w_base)
assert len(by_type(g_f3_off, "TextGenerateV2")) == 0 and g_f3_off["4"]["inputs"]["text"] == "neon cat"
ns["L4_PROMPT_UPSAMPLER"] = "auto"

# 2. comfy_ming_image
g_ming = ns["_build_comfy_graph"]("comfy_ming_image", 1024, 1024, 12, 7, "poster", w_base)
msf = by_type(g_ming, "ModelSamplingFlux")
assert len(msf) == 1 and msf[0][1]["max_shift"] == 1.15 and msf[0][1]["base_shift"] == 0.5
assert len(by_type(g_ming, "VAEDecodeTiled")) == 1 and by_type(g_ming, "BasicScheduler")[0][1]["steps"] == 12

# 3. comfy_qwen_image_21_turbo：8 点 ManualSigmas 自动补末尾 0 + TextEncodeQwenImage21 + QwenImage21Cache
ns["L4_FIXED_SIGMAS_RAW"] = "1.0,0.978453,0.95418,0.926626,0.89508,0.845148,0.704534,0.414568"
g_q21t = ns["_build_comfy_graph"]("comfy_qwen_image_21_turbo", 1024, 1024, 8, 9, "茶馆", w_base)
assert by_type(g_q21t, "QwenImage21Cache")[0][1]["device"] == "auto"
assert by_type(g_q21t, "CLIPLoader")[0][1]["type"] == "qwen_image"
assert len(by_type(g_q21t, "TextEncodeQwenImage21")) == 1 and len(by_type(g_q21t, "CLIPTextEncode")) == 0
sig_str = by_type(g_q21t, "ManualSigmas")[0][1]["sigmas"]
assert sig_str.endswith(", 0") and len(sig_str.split(",")) == 9, sig_str
assert by_type(g_q21t, "CFGGuider")[0][1]["cfg"] == 1.0 and len(by_type(g_q21t, "SamplerCustomAdvanced")) == 1
ns["L4_FIXED_SIGMAS_RAW"] = ""

# 4. comfy_qwen_image_21
g_q21 = ns["_build_comfy_graph"]("comfy_qwen_image_21", 1024, 1024, 25, 9, "山水", w_base)
assert len(by_type(g_q21, "TextEncodeQwenImage21")) == 1 and by_type(g_q21, "KSampler")[0][1]["steps"] == 25

# 5 & 6. comfy_z_image_turbo & comfy_z_image
g_zt = ns["_build_comfy_graph"]("comfy_z_image_turbo", 1024, 1024, 8, 1, "lake", w_base)
assert by_type(g_zt, "ModelSamplingAuraFlow")[0][1]["shift"] == 3.0
assert by_type(g_zt, "CLIPLoader")[0][1]["type"] == "lumina2"
assert len(by_type(g_zt, "ConditioningZeroOut")) == 1 and len(by_type(g_zt, "EmptySD3LatentImage")) == 1
assert by_type(g_zt, "KSampler")[0][1]["sampler_name"] == "res_multistep" and by_type(g_zt, "KSampler")[0][1]["cfg"] == 1.0
g_z = ns["_build_comfy_graph"]("comfy_z_image", 1024, 1024, 25, 1, "lake", w_base, neg_prompt="blur")
assert len(by_type(g_z, "ConditioningZeroOut")) == 0 and len(by_type(g_z, "CLIPTextEncode")) == 2
assert by_type(g_z, "KSampler")[0][1]["cfg"] == 4.0 and by_type(g_z, "KSampler")[0][1]["steps"] == 25

# 7 & 8. comfy_krea2_turbo & comfy_krea2_raw
g_kt = ns["_build_comfy_graph"]("comfy_krea2_turbo", 1024, 1024, 8, 1, "studio", w_base)
assert by_type(g_kt, "CLIPLoader")[0][1]["type"] == "krea2" and len(by_type(g_kt, "ConditioningZeroOut")) == 1
assert by_type(g_kt, "KSampler")[0][1]["sampler_name"] == "euler" and by_type(g_kt, "KSampler")[0][1]["steps"] == 8
g_kr = ns["_build_comfy_graph"]("comfy_krea2_raw", 1024, 1024, 28, 1, "studio", w_base, neg_prompt="noise")
assert len(by_type(g_kr, "CLIPTextEncode")) == 2 and by_type(g_kr, "KSampler")[0][1]["cfg"] == 4.0 and by_type(g_kr, "KSampler")[0][1]["steps"] == 28

# 9. comfy_ideogram_46：MagicPrompt 隔离接法（CLIPTextEncode 必须接原始无 LoRA 的 ["2", 0]！）
g_id = ns["_build_comfy_graph"]("comfy_ideogram_46", 1024, 1024, 12, 5, "HELLO", w_base)
assert by_type(g_id, "CLIPLoader")[0][1]["type"] == "ideogram4"
ll = by_type(g_id, "LoraLoader")
assert len(ll) == 1 and ll[0][1]["strength_model"] == 0.0 and ll[0][1]["strength_clip"] == 1.0
mp = by_type(g_id, "Ideogram46MagicPrompt")
assert len(mp) == 1 and mp[0][1]["clip"] == ["20", 1]
cte = by_type(g_id, "CLIPTextEncode")
assert len(cte) == 1 and cte[0][1]["clip"] == ["2", 0] and cte[0][1]["text"] == ["21", 0], cte
assert by_type(g_id, "Ideogram4Scheduler")[0][1]["mu"] == 1.25 and len(by_type(g_id, "EmptyFlux2LatentImage")) == 1

# 10. comfy_flux2_klein_9b
g_f2 = ns["_build_comfy_graph"]("comfy_flux2_klein_9b", 1024, 1024, 4, 2, "car", w_base)
assert by_type(g_f2, "CLIPLoader")[0][1]["type"] == "flux2"
assert by_type(g_f2, "Flux2Scheduler")[0][1]["steps"] == 4 and len(by_type(g_f2, "EmptyFlux2LatentImage")) == 1

# 11. comfy_p_image_oss：32 倍数对齐 + PH3ImageConditioning 端口 0/1 + 禁止 EmptyLatentImage
g_p = ns["_build_comfy_graph"]("comfy_p_image_oss", 1000, 1000, 8, 3, "forest", w_base)
assert by_type(g_p, "MiniMaxH3SigmaShift")[0][1]["shift_video"] == 1.0
assert by_type(g_p, "CLIPLoader")[0][1]["type"] == "minimax"
ph3 = by_type(g_p, "PH3ImageConditioning")
assert len(ph3) == 1 and ph3[0][1]["width"] == 992 and ph3[0][1]["height"] == 992
assert len(by_type(g_p, "EmptyLatentImage")) == 0 and len(by_type(g_p, "EmptyFlux2LatentImage")) == 0
assert by_type(g_p, "BasicGuider")[0][1]["conditioning"] == ["4", 0]
assert by_type(g_p, "SamplerCustomAdvanced")[0][1]["latent_image"] == ["4", 1]
assert by_type(g_p, "ManualSigmas")[0][1]["sigmas"].endswith("0.0")

# 12. comfy_moss_image：8 步自动挂 LoraLoaderModelOnly + euler/cfg=1.0；25 步 SFT 不挂 LoRA + er_sde/cfg=2.5
w_moss = dict(w_base, lora="lora.safetensors")
g_m8 = ns["_build_comfy_graph"]("comfy_moss_image", 1024, 1024, 8, 4, "moss", w_moss)
assert len(by_type(g_m8, "LoraLoaderModelOnly")) == 1 and by_type(g_m8, "KSampler")[0][1]["sampler_name"] == "euler" and by_type(g_m8, "KSampler")[0][1]["cfg"] == 1.0
assert by_type(g_m8, "CLIPLoader")[0][1]["type"] == "moss_image" and len(by_type(g_m8, "EmptyFlux2LatentImage")) == 1
g_m25 = ns["_build_comfy_graph"]("comfy_moss_image", 1024, 1024, 25, 4, "moss", w_moss)
assert len(by_type(g_m25, "LoraLoaderModelOnly")) == 0 and by_type(g_m25, "KSampler")[0][1]["sampler_name"] == "er_sde" and by_type(g_m25, "KSampler")[0][1]["cfg"] == 2.5

# 13. comfy_chroma1_hd + VAEDecode 切换 + TorchCompileModel 注入
ns["L4_VAE_TILING"] = "off"
ns["L4_TORCH_COMPILE"] = "on"
g_c = ns["_build_comfy_graph"]("comfy_chroma1_hd", 1024, 1024, 26, 6, "chroma", w_base)
assert by_type(g_c, "ModelSamplingAuraFlow")[0][1]["shift"] == 1.0
assert by_type(g_c, "CLIPLoader")[0][1]["type"] == "chroma"
assert by_type(g_c, "T5TokenizerOptions")[0][1]["min_padding"] == 0
assert by_type(g_c, "BasicScheduler")[0][1]["scheduler"] == "beta" and by_type(g_c, "CFGGuider")[0][1]["cfg"] == 3.5
assert len(by_type(g_c, "EmptySD3LatentImage")) == 1
assert len(by_type(g_c, "VAEDecode")) == 1 and len(by_type(g_c, "VAEDecodeTiled")) == 0
tc = by_type(g_c, "TorchCompileModel")
assert len(tc) == 1 and tc[0][1]["backend"] == "inductor" and tc[0][1]["mode"] == "default"

# 14. 通用文件映射器测试：split_files 剥离 + 多仓 _aux_repos 单根文件智能归类
with tempfile.TemporaryDirectory() as td:
    root = Path(td) / "model"
    link_root = Path(td) / "links"
    for rel in (
        "split_files/diffusion_models/Chroma1-HD-fp8mixed.safetensors",
        "flux-2-klein-9b-kv-fp8.safetensors",
        "_aux_repos/comfyanonymous_flux_text_encoders/t5xxl_fp8_e4m3fn_scaled.safetensors",
        "_aux_repos/Comfy-Org_Z-Image-Turbo/split_files/vae/ae.safetensors",
        "_aux_repos/lodestones_MOSS-Image-SFT-8-steps-dmd/lora.safetensors",
        "_aux_lora/extra_style.safetensors",
    ):
        p = root / rel
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_bytes(b"stub")
    mapped = ns["_prepare_comfy_model_links"](str(root), link_root)
    assert (mapped / "diffusion_models/Chroma1-HD-fp8mixed.safetensors").exists()
    assert (mapped / "diffusion_models/flux-2-klein-9b-kv-fp8.safetensors").exists()
    assert (mapped / "text_encoders/t5xxl_fp8_e4m3fn_scaled.safetensors").exists()
    assert (mapped / "vae/ae.safetensors").exists()
    assert (mapped / "loras/lora.safetensors").exists()
    assert (mapped / "loras/extra_style.safetensors").exists()
    resolved = ns["_resolve_comfy_weights"]("comfy_chroma1_hd", str(mapped))
    assert resolved == {"unet": "Chroma1-HD-fp8mixed.safetensors", "clip": "t5xxl_fp8_e4m3fn_scaled.safetensors", "vae": "ae.safetensors"}, resolved

# 15. ComfyUI 启动参数：Qwen 阻断黑图参数；普通模型放行且绝不出现 fp16_accumulation
ns["L4_SAGE_ATTENTION"] = "on"
ns["L4_FAST_FP8_MATMUL"] = "on"
cmd_q, flags_q = ns["_build_comfy_launch_args"]("comfy_qwen_image_21_turbo", "Comfy-Org/Qwen-Image-2.1", Path("/c"), 8288, Path("/p.yaml"), Path("/o"), Path("/t"), py_exe="py", cc_major=8, has_sage=True)
assert "--use-sage-attention" not in cmd_q and "--fast" not in cmd_q, cmd_q
assert flags_q["sage_attention"] == "blocked_qwen_black_image_guard" and flags_q["fast_fp8_matmul"] == "blocked_qwen_guard", flags_q

cmd_ok, flags_ok = ns["_build_comfy_launch_args"]("comfy_flux2_klein_9b", "black-forest-labs/FLUX.2-klein-9b-kv-fp8", Path("/c"), 8288, Path("/p.yaml"), Path("/o"), Path("/t"), py_exe="py", cc_major=8, has_sage=True)
assert "--use-sage-attention" in cmd_ok and "--fast" in cmd_ok and "fp8_matrix_mult" in cmd_ok, cmd_ok
assert "fp16_accumulation" not in " ".join(cmd_ok)
assert flags_ok["sage_attention"] == "on" and flags_ok["fast_fp8_matmul"] == "on"

# 15b. Z-Image 原版阻断 --use-sage-attention 防 NaN 黑图（保留 --fast fp8_matrix_mult），但绝不拦截 Z-Image-Turbo！
cmd_zb, flags_zb = ns["_build_comfy_launch_args"]("comfy_z_image", "Comfy-Org/Z-Image", Path("/c"), 8288, Path("/p.yaml"), Path("/o"), Path("/t"), py_exe="py", cc_major=8, has_sage=True)
assert "--use-sage-attention" not in cmd_zb and flags_zb["sage_attention"] == "blocked_z_image_base_black_image", (cmd_zb, flags_zb)
assert "--fast" in cmd_zb and "fp8_matrix_mult" in cmd_zb and flags_zb["fast_fp8_matmul"] == "on", (cmd_zb, flags_zb)

cmd_zt, flags_zt = ns["_build_comfy_launch_args"]("comfy_z_image_turbo", "Comfy-Org/Z-Image-Turbo", Path("/c"), 8288, Path("/p.yaml"), Path("/o"), Path("/t"), py_exe="py", cc_major=8, has_sage=True)
assert "--use-sage-attention" in cmd_zt and flags_zt["sage_attention"] == "on" and flags_zt["fast_fp8_matmul"] == "on", (cmd_zt, flags_zt)

ns["L4_SAGE_ATTENTION"] = "force"
cmd_zbf, flags_zbf = ns["_build_comfy_launch_args"]("comfy_z_image", "Comfy-Org/Z-Image", Path("/c"), 8288, Path("/p.yaml"), Path("/o"), Path("/t"), py_exe="py", cc_major=8, has_sage=True)
assert "--use-sage-attention" in cmd_zbf and flags_zbf["sage_attention"] == "on_forced", (cmd_zbf, flags_zbf)

ns["L4_SAGE_ATTENTION"] = "auto"
cmd_t4, flags_t4 = ns["_build_comfy_launch_args"]("comfy_flux2_klein_9b", "black-forest-labs/FLUX.2-klein-9b-kv-fp8", Path("/c"), 8288, Path("/p.yaml"), Path("/o"), Path("/t"), py_exe="py", cc_major=7, has_sage=True)
assert "--use-sage-attention" not in cmd_t4 and flags_t4["sage_attention"] == "skipped_sm_below_80"
print("S88_COMFY_13_OK")
`
		cmd := exec.Command(py, "-X", "utf8", "-c", pyScript)
		cmd.Stdin = strings.NewReader(MultimodalServerSource())
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "S88_COMFY_13_OK") {
			t.Fatalf("13 套 ComfyUI 节点图/映射器/启动参数实跑失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("S88_03_FinalizeImagePipeline护栏与Health透出及Comfy参数转发", func(t *testing.T) {
		py := requirePythonForTest(t)
		pyScript := `
import ast, asyncio, json, os, sys, tempfile, types
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

src = sys.stdin.read()
tree = ast.parse(src)
wanted = {
    "_is_qwen_image_family", "_assert_non_blackwell_nvfp4_blocked", "_module_param_bytes",
    "_can_torchao_fp8_stay_gpu_resident", "_apply_l4_fast_partial_residency",
    "_parse_default_guidance_scale", "_detect_gpu_cc_and_free_gb", "_assert_image_hardware_compat",
    "_resolve_local_lora_source", "_resolve_local_base_source", "_warmup_compiled_image_pipe",
    "_apply_diffusers_placement", "_finalize_image_pipeline", "health",
    "_ernie_prompt_upsampler_policy", "_build_flagship_image_kwargs", "_repo_name_tokens", "_build_image_call_kwargs",
}
class App:
    def get(self, _): return lambda x: x
    def post(self, _): return lambda x: x

defs = [n for n in tree.body if isinstance(n, (ast.FunctionDef, ast.AsyncFunctionDef)) and n.name in wanted]
ns = {
    "os": os, "json": json, "Path": Path, "Any": Any, "Dict": Dict, "List": List,
    "Optional": Optional, "Tuple": Tuple, "app": App(), "time": __import__("time"),
    "MODEL_ID": "test/model", "MODEL_DIR": "", "MODALITY": "image", "DEFAULT_STEPS": 8,
    "EAGER_LOAD": True, "_PIPELINE": object(), "_PIPELINE_KIND": "diffusers",
    "_PIPELINE_CLS_NAME": "", "_MODEL_INDEX_META": {}, "_LOAD_ERROR": None, "_FALLBACK_NOTE": "",
    "_BUILTIN_PE_ENABLED": False, "_COMFY_RECOVERY_NEEDED": False,
    "L4_QUANT_TAG": "", "L4_SAGE_ATTENTION": "off", "L4_FAST_FP8_MATMUL": "off",
    "L4_TORCH_COMPILE": "off", "L4_TEACACHE": "off", "L4_VAE_TILING": "on",
    "L4_ENCODER_OFFLOAD": "on", "L4_PROMPT_UPSAMPLER": "auto", "L4_LORA_REPO": "", "L4_LORA_WEIGHT": "",
    "L4_DEFAULT_GUIDANCE_SCALE": "", "L4_BASE_REPO": "", "_L4_RUNTIME_FLAGS": {},
    "JSONResponse": lambda status_code, content: dict(code=status_code, **content),
    "_align_multiple": lambda v, m, lo=256, hi=2048: max(lo, (max(lo, min(hi, int(v))) // m) * m),
    "_build_torch_generator": lambda s: None,
    "_filter_kwargs_for_callable": lambda fn, kw: dict(kw),
    "_release_gpu_memory": lambda: None,
}
exec(compile(ast.Module(body=defs, type_ignores=[]), "finalize_test.py", "exec"), ns)

class FakeMod:
    def __init__(self, gb=4.0):
        self._b = int(gb * (1024 ** 3))
        self.attn = None
    def parameters(self):
        return [types.SimpleNamespace(numel=lambda: self._b, element_size=lambda: 1)]
    def set_attention_backend(self, b): self.attn = b

class FakeVAE:
    def __init__(self): self.tiled = None
    def enable_tiling(self): self.tiled = True
    def disable_tiling(self): self.tiled = False
    def enable_slicing(self): pass

class FakePipe:
    def __init__(self, dit_gb=4.0):
        self.events = []
        self.transformer = FakeMod(dit_gb)
        self.vae = FakeVAE()
        self.text_encoder = FakeMod(2.0)
    def load_lora_weights(self, src, **kw): self.events.append(("lora", src, kw))
    def fuse_lora(self): self.events.append(("fuse",))
    def to(self, dev): self.events.append(("to", dev)); return self
    def enable_model_cpu_offload(self): self.events.append(("offload",))
    def __call__(self, **kw): self.events.append(("warmup", kw.get("width"), kw.get("height"), kw.get("num_inference_steps")))

compiled_modes = []
fake_torch = types.SimpleNamespace(
    cuda=types.SimpleNamespace(is_available=lambda: True),
    backends=types.SimpleNamespace(cuda=types.SimpleNamespace(matmul=types.SimpleNamespace()), cudnn=types.SimpleNamespace()),
    set_float32_matmul_precision=lambda p: None,
    compile=lambda m, mode="", fullgraph=False: (compiled_modes.append(mode) or m),
)

# 1. L4 SM89 拦截 NVFP4
ns["L4_QUANT_TAG"] = "nvfp4"
try:
    ns["_finalize_image_pipeline"](FakePipe(), "org/model-nvfp4", None, 22.0, 8, torch_mod=fake_torch)
    raise AssertionError("L4 必须拦截 NVFP4")
except RuntimeError as e:
    assert "Blackwell" in str(e)

# 2. T4 SM75 拦截 FP8
ns["L4_QUANT_TAG"] = "fp8"
try:
    ns["_finalize_image_pipeline"](FakePipe(), "org/model", None, 15.0, 7, torch_mod=fake_torch)
    raise AssertionError("T4 SM75 必须拦截 FP8")
except RuntimeError as e:
    assert "sm_80" in str(e)

# 3. 低步数 <=12 拦截 TeaCache + 缺 torchao 诚实记录 + LoRA 先于上卡 + 尊重显式 vae_tiling=off + torch.compile mode=default+256 预热
with tempfile.TemporaryDirectory() as td:
    lora_d = Path(td) / "_aux_lora"
    lora_d.mkdir()
    (lora_d / "fast.safetensors").write_bytes(b"ok")
    ns["L4_QUANT_TAG"] = "fp8"
    ns["L4_TEACACHE"] = "on"
    ns["L4_VAE_TILING"] = "off"
    ns["L4_ENCODER_OFFLOAD"] = "off"
    ns["L4_TORCH_COMPILE"] = "on"
    ns["L4_LORA_REPO"] = "org/fake-lora"
    ns["L4_LORA_WEIGHT"] = "fast.safetensors"
    ns["DEFAULT_STEPS"] = 8
    sys.modules["torchao"] = None
    p = FakePipe(dit_gb=4.0)
    st = ns["_finalize_image_pipeline"](p, "org/ernie-turbo", None, 22.0, 8, model_dir=td, torch_mod=fake_torch)
    assert st["teacache"] == "blocked_distilled_low_steps", st
    assert st["fp8_quant"] == "missing_torchao_fallback_bf16", st
    assert st["vae_tiling"] == "off" and p.vae.tiled is False, st
    assert st["torch_compile"] == "on" and compiled_modes == ["default"], (st, compiled_modes)
    assert st["torch_compile_warmup"] == "ok" and ("warmup", 256, 256, 1) in p.events, p.events
    ev_kinds = [e[0] for e in p.events]
    assert ev_kinds.index("lora") < ev_kinds.index("to"), p.events
    assert str(lora_d) == p.events[0][1], p.events[0]

# 4. 非蒸馏 28 步缺缓存 API 诚实记 unsupported_diffusers_cache + /health 透出 l4_runtime_flags
ns["L4_QUANT_TAG"] = ""
ns["L4_LORA_REPO"] = ""
ns["L4_TORCH_COMPILE"] = "off"
ns["DEFAULT_STEPS"] = 28
sys.modules["diffusers"] = types.ModuleType("diffusers")
st2 = ns["_finalize_image_pipeline"](FakePipe(), "org/base-28", None, 22.0, 8, default_steps=28, torch_mod=fake_torch)
assert st2["teacache"] == "unsupported_diffusers_cache", st2
h = asyncio.run(ns["health"]())
assert h["l4_runtime_flags"]["teacache"] == "unsupported_diffusers_cache", h

# 5. ComfyUI 参数转发（含 NEXUS_MM_DEFAULT_GUIDANCE_SCALE 默认回退与显式 negative_prompt）
ns["L4_DEFAULT_GUIDANCE_SCALE"] = "3.5"
kw_def = ns["_build_image_call_kwargs"](object(), "forest", 1024, 1024, req_negative_prompt="bad", pipe_kind="comfy_chroma1_hd")
assert kw_def["guidance_scale"] == 3.5 and kw_def["negative_prompt"] == "bad", kw_def
kw_ovr = ns["_build_image_call_kwargs"](object(), "forest", 1024, 1024, req_guidance_scale=1.0, pipe_kind="comfy_flux2_klein_9b")
assert kw_ovr["guidance_scale"] == 1.0, kw_ovr
print("S88_FINALIZE_HEALTH_FWD_OK")
`
		cmd := exec.Command(py, "-X", "utf8", "-c", pyScript)
		cmd.Stdin = strings.NewReader(MultimodalServerSource())
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "S88_FINALIZE_HEALTH_FWD_OK") {
			t.Fatalf("_finalize_image_pipeline / health / 参数转发校验失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("S88_04_渲染启动脚本导出新环境变量并过bash语法与注入拦截", func(t *testing.T) {
		bashBin := findBashForR29Test(t)
		rendered, err := RenderMultimodalLauncher(MultimodalParams{
			Modality:             "image",
			ModelID:              "black-forest-labs/FLUX.2-klein-9b-kv-fp8",
			PipelineKind:         "comfy_flux2_klein_9b",
			Port:                 8188,
			Steps:                4,
			QuantTag:             "fp8",
			SageAttention:        "on",
			FastFP8Matmul:        "on",
			BaseRepo:             "Qwen/Qwen-Image-2512",
			AuxRepos:             []string{"Comfy-Org/Flux-2-Klein-9B::split_files/text_encoders/qwen_3_8b_fp8mixed.safetensors", "Comfy-Org/Flux-2-Klein-9B::split_files/vae/flux2-vae.safetensors"},
			DefaultGuidanceScale: "1.0",
		})
		if err != nil {
			t.Fatalf("渲染 Comfy 多仓启动脚本失败: %v", err)
		}
		for _, want := range []string{
			`export NEXUS_MM_BASE_REPO="Qwen/Qwen-Image-2512"`,
			`export NEXUS_MM_AUX_REPOS="Comfy-Org/Flux-2-Klein-9B::split_files/text_encoders/qwen_3_8b_fp8mixed.safetensors||Comfy-Org/Flux-2-Klein-9B::split_files/vae/flux2-vae.safetensors"`,
			`export NEXUS_MM_DEFAULT_GUIDANCE_SCALE="1.0"`,
			`_nexus_mm_predownload_aux`,
			`[[ "${NEXUS_MM_PIPELINE_KIND:-}" == comfy_* ]]`,
		} {
			if !strings.Contains(rendered, want) {
				t.Errorf("渲染脚本缺少关键片段: %s", want)
			}
		}
		runner := extractMultimodalRunnerBody(t, rendered)
		idxAux := strings.Index(runner, "_nexus_mm_predownload_aux\nfi")
		idxUnset := strings.Index(runner, "unset HF_TOKEN HUGGING_FACE_HUB_TOKEN")
		if idxAux < 0 || idxUnset < 0 || idxAux > idxUnset {
			t.Fatalf("辅助仓预下载必须在 runner 清除 HF_TOKEN 之前执行（idxAux=%d idxUnset=%d）", idxAux, idxUnset)
		}
		cmd := exec.Command(bashBin, "-n")
		cmd.Stdin = strings.NewReader(rendered)
		if out, bErr := cmd.CombinedOutput(); bErr != nil {
			t.Fatalf("渲染后的 multimodal_launcher.sh 未通过 bash -n: %v\n%s", bErr, string(out))
		}

		// 验证 "0" 原样透传
		rZero, err := RenderMultimodalLauncher(MultimodalParams{
			Modality: "image", ModelID: "stabilityai/sdxl-turbo", DefaultGuidanceScale: "0",
		})
		if err != nil || !strings.Contains(rZero, `export NEXUS_MM_DEFAULT_GUIDANCE_SCALE="0"`) {
			t.Fatalf("DefaultGuidanceScale=\"0\" 应原样导出，实际 err=%v", err)
		}

		// 注入与越界负向用例
		for _, bad := range []MultimodalParams{
			{Modality: "image", ModelID: "org/m", AuxRepos: []string{"badformat"}},
			{Modality: "image", ModelID: "org/m", AuxRepos: []string{"org/r::../etc/passwd"}},
			{Modality: "image", ModelID: "org/m", AuxRepos: []string{"org/r::a.safetensors;id"}},
			{Modality: "image", ModelID: "org/m", BaseRepo: "not-a-repo"},
			{Modality: "image", ModelID: "org/m", DefaultGuidanceScale: "99.9"},
			{Modality: "image", ModelID: "org/m", DefaultGuidanceScale: "1.0;id"},
		} {
			if _, bErr := RenderMultimodalLauncher(bad); bErr == nil {
				t.Errorf("预期拦截非法参数 %+v，却意外放行", bad)
			}
		}
		_ = os.DevNull
	})

	t.Run("S88_05_ModularFlux3低显存自动跳扩写与BNB小卡直走CPU卸载", func(t *testing.T) {
		py := requirePythonForTest(t)
		pyScript := `
import ast, os, sys, types
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

src = sys.stdin.read()
tree = ast.parse(src)
wanted = {
    "_flux3_sub_blocks", "_has_flux3_prompt_upsampler", "_pop_flux3_prompt_upsampler",
    "_release_gpu_for_retry", "_load_modular_image_pipeline", "_load_bnb_diffusers_pipeline",
}
defs = [n for n in tree.body if isinstance(n, ast.FunctionDef) and n.name in wanted]

# 1. 测试 _load_modular_image_pipeline：L4 (free_gb=22) 且 L4_PROMPT_UPSAMPLER=auto 时自动摘除 9B 扩写器并调 _finalize_image_pipeline
finalized_calls = []
class FakeManager:
    def enable_auto_cpu_offload(self, **kw): pass

class FakeModPipe:
    def __init__(self):
        self.blocks = types.SimpleNamespace(sub_blocks={"prompt_upsampler": object(), "denoise": object()})
    @classmethod
    def from_pretrained(cls, model_dir, components_manager=None, trust_remote_code=False):
        return cls()
    def load_components(self, workflow="", dtype=None): pass

fake_diff = types.ModuleType("diffusers")
fake_diff.ComponentsManager = FakeManager
fake_diff.ModularPipeline = FakeModPipe
sys.modules["diffusers"] = fake_diff

fake_torch = types.SimpleNamespace(
    cuda=types.SimpleNamespace(
        is_available=lambda: True,
        mem_get_info=lambda idx: (int(22.0 * (1024 ** 3)), int(24.0 * (1024 ** 3))),
        get_device_capability=lambda idx: (8, 9),
        empty_cache=lambda: None,
    )
)
ns = {
    "os": os, "Path": Path, "Any": Any, "Dict": Dict, "List": List, "Optional": Optional, "Tuple": Tuple,
    "MODEL_ID": "black-forest-labs/flux-3-image-klein", "TRUST_REMOTE_CODE": False,
    "_FALLBACK_NOTE": "", "_BUILTIN_PE_ENABLED": None, "L4_PROMPT_UPSAMPLER": "auto",
    "_localize_modular_model_index": lambda d: None,
    "_assert_pipeline_components_ready": lambda p, k, d: None,
    "_finalize_image_pipeline": lambda *a, **kw: finalized_calls.append((a, kw)),
    "_release_gpu_memory": lambda: None,
}
exec(compile(ast.Module(body=defs, type_ignores=[]), "mod_bnb.py", "exec"), ns)
pipe, mk = ns["_load_modular_image_pipeline"]("modular_flux3_distilled", "/tmp/m", None, fake_torch)
assert "prompt_upsampler" not in pipe.blocks.sub_blocks and ns["_BUILTIN_PE_ENABLED"] is False
assert len(finalized_calls) == 1 and finalized_calls[0][1]["is_modular"] is True

# 2. 测试 _load_bnb_diffusers_pipeline：<42GB 不应传 device_map="balanced"，而是直接 enable_model_cpu_offload
bnb_calls = []
class FakeBNBPipe:
    def __init__(self): self.offloaded = False
    def enable_model_cpu_offload(self): self.offloaded = True
ns["_invoke_diffusers_from_pretrained"] = lambda cls, d, dt, kw: (bnb_calls.append(dict(kw)) or FakeBNBPipe())
bp = ns["_load_bnb_diffusers_pipeline"](object, "/tmp/bnb", None, fake_torch)
assert bp.offloaded is True and len(bnb_calls) == 1 and "device_map" not in bnb_calls[0], bnb_calls
print("S88_MODULAR_BNB_OK")
`
		cmd := exec.Command(py, "-X", "utf8", "-c", pyScript)
		cmd.Stdin = strings.NewReader(MultimodalServerSource())
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "S88_MODULAR_BNB_OK") {
			t.Fatalf("modular/bnb 行为校验失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("S88_06_GGUF底座配置保留_引导系数回退与Comfy软链重建清理", func(t *testing.T) {
		py := requirePythonForTest(t)

		// 1. 静态资产文本核验：底座忽略规则保留 transformer/config.json、端口与节点重置清理 comfy_models_*、仓名兜底补齐
		extSh := mustReadAsset("multimodal_ext_setup.sh")
		for _, want := range []string{
			`(base_dir / "transformer" / "config.json").is_file()`,
			`"transformer/*.safetensors"`,
			`"transformer/*.index.json"`,
			`*flux.2-klein-9b-kv-fp8*`,
			`*flux.2-klein-9b-fp8*`,
			`*lodestones/kromoss*`,
		} {
			if !strings.Contains(extSh, want) {
				t.Errorf("multimodal_ext_setup.sh 缺少必需修复片段: %s", want)
			}
		}
		if strings.Contains(extSh, `ignore_patterns=["transformer/*",`) {
			t.Errorf("multimodal_ext_setup.sh 不得再使用会误杀 transformer/config.json 的 transformer/* 宽泛忽略规则")
		}
		if !strings.Contains(mustReadAsset("port_cleanup.sh"), `comfy_models_${NEXUS_CLEAN_PORT}`) {
			t.Errorf("port_cleanup.sh 必须清理 comfy_models_${NEXUS_CLEAN_PORT}")
		}
		if !strings.Contains(mustReadAsset("node_reset.sh"), `comfy_models_*`) {
			t.Errorf("node_reset.sh 必须清理 comfy_models_*")
		}

		// 2. Python 运行时实测：底座探测护栏、全分支引导系数回退（含 0 不被吞）、Flux3 Comfy cfg/neg 透传与软链跨模型重建
		pyScript := `
import ast, fnmatch, inspect, os, sys, tempfile, types
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

src = sys.stdin.read()
tree = ast.parse(src)
wanted_fn = {
    "_parse_default_guidance_scale", "_resolve_local_base_source", "_repo_name_tokens",
    "_align_multiple", "_build_flagship_image_kwargs", "_build_image_call_kwargs",
    "_filter_kwargs_for_callable", "_build_torch_generator",
    "_classify_comfy_weight_category", "_prepare_comfy_model_links",
    "_comfy_should_use_upsampler", "_comfy_apply_torch_compile", "_comfy_add_decode_save",
    "_build_comfy_flux3_graph",
}
defs = [n for n in tree.body if isinstance(n, ast.FunctionDef) and n.name in wanted_fn]
cls_defs = [n for n in tree.body if isinstance(n, ast.ClassDef) and n.name in {"_ComfyImageOutput", "_ComfyBridgePipe"}]

import random as _cf_rand, shutil as _cg_shutil
ns = {
    "os": os, "inspect": inspect, "Path": Path, "Any": Any, "Dict": Dict, "List": List, "Optional": Optional, "Tuple": Tuple,
    "_cg_shutil": _cg_shutil, "_cf_rand": _cf_rand,
    "_COMFY_FLUX3_PUP_SYS": "sys",
    "_COMFY_DEFAULT_STEPS": {"comfy_flux3_klein": 16},
    "L4_DEFAULT_GUIDANCE_SCALE": "", "L4_TORCH_COMPILE": "off", "L4_VAE_TILING": "on",
    "L4_PROMPT_UPSAMPLER": "off", "DEFAULT_STEPS": 8, "MODEL_ID": "", "_PIPELINE_CLS_NAME": "",
    "_MODEL_INDEX_META": {},
}
exec(compile(ast.Module(body=defs + cls_defs, type_ignores=[]), "s88_06.py", "exec"), ns)

# (a) 验证 fnmatch 忽略规则精确保留 transformer/config.json 同时忽略分片权重
pats = ["transformer/*.safetensors", "transformer/*.bin", "transformer/*.pt", "transformer/*.pth", "transformer/*.index.json", "*.gguf", "*.ckpt"]
assert not any(fnmatch.fnmatch("transformer/config.json", p) for p in pats), "transformer/config.json 不得被忽略"
assert any(fnmatch.fnmatch("transformer/diffusion_pytorch_model-00001-of-00009.safetensors", p) for p in pats)
assert any(fnmatch.fnmatch("transformer/diffusion_pytorch_model.safetensors.index.json", p) for p in pats)

# (b) _resolve_local_base_source 必须同时校验 model_index.json 与 transformer/config.json
with tempfile.TemporaryDirectory() as td:
    base_d = Path(td) / "_aux_base"
    base_d.mkdir()
    (base_d / "model_index.json").write_text("{}", encoding="utf-8")
    assert ns["_resolve_local_base_source"](td, "Qwen/Qwen-Image-2512") == "Qwen/Qwen-Image-2512", "缺 transformer/config.json 必须回退远端"
    (base_d / "transformer").mkdir()
    (base_d / "transformer" / "config.json").write_text("{}", encoding="utf-8")
    assert ns["_resolve_local_base_source"](td, "Qwen/Qwen-Image-2512") == str(base_d), "齐备时应命中本地 _aux_base"

# (c) 引导系数默认回退：ERNIE-Image-Turbo(1.0)、Krea-2 Raw bf16(4.0)、Chroma1-HD bf16(3.5) 及 "0" 零值保真
ns["L4_DEFAULT_GUIDANCE_SCALE"] = ""
kw_et_fb = ns["_build_flagship_image_kwargs"]("ErnieImagePipeline", "baidu/ernie-image-turbo", 1024, 1024, None, None, None, None, None, "")
assert kw_et_fb["guidance_scale"] == 1.0, f"ERNIE-Image-Turbo 兜底应为 1.0，实际 {kw_et_fb}"

ns["L4_DEFAULT_GUIDANCE_SCALE"] = "1.0"
kw_et_env = ns["_build_flagship_image_kwargs"]("ErnieImagePipeline", "baidu/ernie-image-turbo", 1024, 1024, None, None, None, None, None, "")
assert kw_et_env["guidance_scale"] == 1.0, kw_et_env

ns["L4_DEFAULT_GUIDANCE_SCALE"] = "4.0"
kw_krea = ns["_build_flagship_image_kwargs"]("Krea2Pipeline", "krea/krea-2-raw", 1024, 1024, None, None, None, None, None, "")
assert kw_krea["guidance_scale"] == 4.0, f"Krea-2 Raw bf16 应读默认 4.0，实际 {kw_krea}"

class FakeCallablePipe:
    def __call__(self, prompt="", width=1024, height=1024, num_inference_steps=28, guidance_scale=3.0, negative_prompt="", generator=None, cfg_normalization=False, enable_cfg_renorm=False):
        pass

ns["MODEL_ID"] = "lodestones/Chroma1-HD"
ns["_PIPELINE_CLS_NAME"] = "ChromaPipeline"
ns["L4_DEFAULT_GUIDANCE_SCALE"] = "3.5"
kw_chroma = ns["_build_image_call_kwargs"](FakeCallablePipe(), "art", 1024, 1024)
assert kw_chroma["guidance_scale"] == 3.5, f"Chroma1-HD bf16 应读默认 3.5，实际 {kw_chroma}"

# guidance_scale="0" 绝不得被吞掉
ns["MODEL_ID"] = "Tongyi-MAI/Z-Image-Turbo"
ns["_PIPELINE_CLS_NAME"] = "ZImagePipeline"
ns["L4_DEFAULT_GUIDANCE_SCALE"] = "0"
kw_zero = ns["_build_image_call_kwargs"](FakeCallablePipe(), "cat", 1024, 1024)
assert kw_zero["guidance_scale"] == 0.0, f"guidance_scale='0' 不得被吞，实际 {kw_zero}"

ns["MODEL_ID"] = "lodestones/Chroma1-HD"
ns["_PIPELINE_CLS_NAME"] = "ChromaPipeline"
ns["L4_DEFAULT_GUIDANCE_SCALE"] = "0"
kw_chroma_zero = ns["_build_image_call_kwargs"](FakeCallablePipe(), "art", 1024, 1024)
assert kw_chroma_zero["guidance_scale"] == 0.0, f"Chroma 传 '0' 不得被吞回 3.0，实际 {kw_chroma_zero}"

# (d) comfy_flux3_klein __call__ 透传 cfg 与 neg_prompt
captured = {}
pipe_obj = object.__new__(ns["_ComfyBridgePipe"])
pipe_obj.kind = "comfy_flux3_klein"
pipe_obj.weights = {"unet": "u.safetensors", "clip": "c.safetensors", "vae": "v.safetensors"}
pipe_obj._run_graph = lambda g, run_control=None: (captured.update(g) or "ok_img")
ns["L4_DEFAULT_GUIDANCE_SCALE"] = "2.5"
pipe_obj("sky", 1024, 1024, num_inference_steps=16, seed=42, negative_prompt="blurry")
assert captured["10"]["inputs"]["cfg"] == 2.5, captured["10"]
assert captured["5"]["inputs"]["text"] == "blurry", captured["5"]

# (e) _prepare_comfy_model_links 跨模型复用同一 link_root：必须清除旧 LoRA 残留与悬空软链
with tempfile.TemporaryDirectory() as td:
    root_a = Path(td) / "model_moss"
    (root_a / "diffusion_models").mkdir(parents=True)
    (root_a / "vae").mkdir(parents=True)
    (root_a / "_aux_repos" / "dmd").mkdir(parents=True)
    (root_a / "diffusion_models" / "moss.safetensors").write_bytes(b"m")
    (root_a / "vae" / "ae.safetensors").write_bytes(b"v_old")
    (root_a / "_aux_repos" / "dmd" / "lora.safetensors").write_bytes(b"l_old")
    link_root = Path(td) / "comfy_models_8188"
    ns["_prepare_comfy_model_links"](str(root_a), link_root)
    assert (link_root / "loras" / "lora.safetensors").is_symlink() or (link_root / "loras" / "lora.safetensors").is_file()

    # 模拟磁盘回收删掉旧仓导致 ae.safetensors 悬空软链，且切到无 LoRA 的新模型仓
    _cg_shutil.rmtree(root_a)
    root_b = Path(td) / "model_chroma"
    (root_b / "split_files" / "diffusion_models").mkdir(parents=True)
    (root_b / "_aux_repos" / "z" / "split_files" / "vae").mkdir(parents=True)
    (root_b / "split_files" / "diffusion_models" / "chroma.safetensors").write_bytes(b"c_new")
    (root_b / "_aux_repos" / "z" / "split_files" / "vae" / "ae.safetensors").write_bytes(b"v_new")
    ns["_prepare_comfy_model_links"](str(root_b), link_root)
    assert not list((link_root / "loras").iterdir()), "切换无 LoRA 模型后旧 lora.safetensors 残留必须清零"
    assert not (link_root / "diffusion_models" / "moss.safetensors").exists() and not (link_root / "diffusion_models" / "moss.safetensors").is_symlink()
    assert (link_root / "vae" / "ae.safetensors").read_bytes() == b"v_new", "同名 VAE 悬空软链必须重建指向新模型"

print("S88_06_REGRESSION_OK")
`
		cmd := exec.Command(py, "-X", "utf8", "-c", pyScript)
		cmd.Stdin = strings.NewReader(MultimodalServerSource())
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "S88_06_REGRESSION_OK") {
			t.Fatalf("S88_06 验收拦截专项回归失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("S88_07_TorchAO量化体积测算_防CPU卸载崩溃与ERNIE扩写开关", func(t *testing.T) {
		py := requirePythonForTest(t)
		pyScript := `
import ast, json, os, sys, tempfile, types
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

src = sys.stdin.read()
tree = ast.parse(src)
wanted_fn = {
    "_is_qwen_image_family", "_assert_non_blackwell_nvfp4_blocked", "_module_param_bytes",
    "_can_torchao_fp8_stay_gpu_resident", "_apply_l4_fast_partial_residency",
    "_parse_default_guidance_scale", "_detect_gpu_cc_and_free_gb", "_assert_image_hardware_compat",
    "_resolve_local_lora_source", "_resolve_local_base_source", "_warmup_compiled_image_pipe",
    "_apply_diffusers_placement", "_finalize_image_pipeline",
    "_repo_name_tokens", "_ernie_prompt_upsampler_policy", "_build_flagship_image_kwargs",
    "_load_pipeline_locked",
}
defs = [n for n in tree.body if isinstance(n, ast.FunctionDef) and n.name in wanted_fn]
ns = {
    "os": os, "json": json, "Path": Path, "Any": Any, "Dict": Dict, "List": List,
    "Optional": Optional, "Tuple": Tuple,
    "MODEL_ID": "baidu/ERNIE-Image-Turbo", "MODEL_DIR": "", "MODALITY": "image", "DEFAULT_STEPS": 8,
    "_PIPELINE_CLS_NAME": "ErnieImagePipeline", "_MODEL_INDEX_META": {}, "_BUILTIN_PE_ENABLED": None,
    "L4_QUANT_TAG": "", "L4_SAGE_ATTENTION": "off", "L4_FAST_FP8_MATMUL": "off",
    "L4_TORCH_COMPILE": "off", "L4_TEACACHE": "off", "L4_VAE_TILING": "on",
    "L4_ENCODER_OFFLOAD": "on", "L4_PROMPT_UPSAMPLER": "auto", "L4_LORA_REPO": "", "L4_LORA_WEIGHT": "",
    "L4_DEFAULT_GUIDANCE_SCALE": "", "L4_BASE_REPO": "", "_L4_RUNTIME_FLAGS": {},
    "_L4_DETECTED_FREE_GB": 0.0,
    "_L4_OFFLOAD_ENC_ATTRS": ("pe", "prompt_enhancer", "text_encoder", "text_encoder_2", "text_encoder_3"),
    "_align_multiple": lambda v, m, lo=256, hi=2048: max(lo, (max(lo, min(hi, int(v))) // m) * m),
    "_filter_kwargs_for_callable": lambda fn, kw: dict(kw),
    "_release_gpu_memory": lambda: None,
}
exec(compile(ast.Module(body=defs, type_ignores=[]), "s88_07_torchao.py", "exec"), ns)

GIB = 1024 ** 3

# --- (a) 模拟 AffineQuantizedTensor（逻辑 element_size=2，底层 tensor_impl.data 为 uint8 1 字节）---
class RawUInt8Tensor:
    def __init__(self, n_elems, elem_bytes=1):
        self._n = int(n_elems)
        self._e = int(elem_bytes)
    def numel(self): return self._n
    def element_size(self): return self._e

class FakeAQTImpl:
    def __init__(self, n_elems):
        self.data = RawUInt8Tensor(n_elems, 1)
        self.scale = RawUInt8Tensor(4096, 4)

class FakeAffineQuantizedTensor:
    """复刻 torchao AffineQuantizedTensor：逻辑呈 BF16(element_size=2)，物理仅占底层 1 字节。"""
    def __init__(self, logical_bf16_gb):
        self._n_elems = int((logical_bf16_gb * GIB) // 2)
        self.tensor_impl = FakeAQTImpl(self._n_elems)
    def numel(self): return self._n_elems
    def element_size(self): return 2

class FakeFlattenAQT:
    """复刻 torchao __tensor_flatten__ 协议，且访问 .data 模拟触发浅拷贝异常以验证绝不碰 .data。"""
    def __init__(self, logical_bf16_gb):
        n = int((logical_bf16_gb * GIB) // 2)
        class _Impl:
            def __init__(self):
                self.float8_data = RawUInt8Tensor(n, 1)
                self.scale = RawUInt8Tensor(4096, 4)
            def __tensor_flatten__(self):
                return (["float8_data", "scale"], {})
        self.tensor_impl = _Impl()
        self._n = n
    def __tensor_flatten__(self):
        return (["tensor_impl"], {})
    @property
    def data(self):
        raise NotImplementedError("aten._has_compatible_shallow_copy_type")
    def numel(self): return self._n
    def element_size(self): return 2

class FakeMod:
    def __init__(self, gb, elem_size=2, has_generate=False):
        self._params = [RawUInt8Tensor(int((gb * GIB) // elem_size), elem_size)]
        self.dev = "cpu"
        self.offloaded = False
        self.hook_offloaded = 0
        if has_generate:
            def _gen(**kw):
                return "expanded_tokens"
            self.generate = _gen
    def parameters(self):
        return self._params
    def to(self, dev):
        self.dev = dev
        return self

mod_aqt = FakeMod(0.1)
mod_aqt._params = [FakeAffineQuantizedTensor(14.96)]
gb_aqt = ns["_module_param_bytes"](mod_aqt) / GIB
assert 7.40 <= gb_aqt <= 7.60, f"AffineQuantizedTensor(tensor_impl.data) 应测得半体积 ~7.48 GiB，实际 {gb_aqt:.2f} GiB"

mod_flat = FakeMod(0.1)
mod_flat._params = [FakeFlattenAQT(14.96)]
gb_flat = ns["_module_param_bytes"](mod_flat) / GIB
assert 7.40 <= gb_flat <= 7.60, f"AffineQuantizedTensor(__tensor_flatten__) 应测得半体积 ~7.48 GiB，实际 {gb_flat:.2f} GiB"

# --- (b) torchao FP8：能常驻时走 l4_partial_residency 绝不挂 model_cpu_offload；不可常驻时前置跳过防 500 崩溃 ---
quant_calls = []
fake_torchao = types.ModuleType("torchao")
fake_torchao_q = types.ModuleType("torchao.quantization")
class _FP8Cfg: pass
def _fake_quantize(mod, cfg):
    quant_calls.append(mod)
    orig_gb = ns["_module_param_bytes"](mod) / GIB
    mod._params = [FakeAffineQuantizedTensor(orig_gb)]
fake_torchao_q.Float8WeightOnlyConfig = _FP8Cfg
fake_torchao_q.quantize_ = _fake_quantize
sys.modules["torchao"] = fake_torchao
sys.modules["torchao.quantization"] = fake_torchao_q

acc_offloads = []
acc_hook_offloads = []
fake_acc = types.ModuleType("accelerate")
def _fake_cpu_offload(mod, execution_device=None):
    mod.offloaded = True
    acc_offloads.append(mod)
def _fake_cpu_offload_with_hook(mod, execution_device=None):
    mod.offloaded = True
    class _Hook:
        def offload(self):
            mod.hook_offloaded += 1
            acc_hook_offloads.append(mod)
    return mod, _Hook()
fake_acc.cpu_offload = _fake_cpu_offload
fake_acc.cpu_offload_with_hook = _fake_cpu_offload_with_hook
sys.modules["accelerate"] = fake_acc

fake_torch = types.SimpleNamespace(
    cuda=types.SimpleNamespace(is_available=lambda: True, empty_cache=lambda: None),
    device=lambda s: s,
    backends=types.SimpleNamespace(cuda=types.SimpleNamespace(matmul=types.SimpleNamespace()), cudnn=types.SimpleNamespace()),
    set_float32_matmul_precision=lambda p: None,
)

class FakeErniePipe:
    def __init__(self, dit_gb=14.96, te_gb=7.17, pe_gb=7.14, vae_gb=0.16):
        self.transformer = FakeMod(dit_gb, elem_size=2)
        self.text_encoder = FakeMod(te_gb, elem_size=2)
        self.pe = FakeMod(pe_gb, elem_size=2, has_generate=True) if pe_gb > 0 else None
        self.vae = FakeMod(vae_gb, elem_size=2)
        self.model_offload_called = False
    def to(self, dev):
        self.transformer.to(dev)
        self.vae.to(dev)
        return self
    def enable_model_cpu_offload(self):
        # 复现真机 P0 崩溃：若 transformer 已含 AffineQuantizedTensor，挂 model_cpu_offload 必崩！
        if any(isinstance(p, FakeAffineQuantizedTensor) for p in self.transformer.parameters()):
            raise NotImplementedError("AffineQuantizedTensor dispatch: aten._has_compatible_shallow_copy_type")
        self.model_offload_called = True

# b1. L4 (22 GiB) 上 ERNIE-Image-Turbo fp8（含 pe + text_encoder）：精确测得 FP8 ~7.64 GiB -> 走 l4_partial_residency，绝不挂 model_cpu_offload
ns["L4_QUANT_TAG"] = "fp8"
ns["L4_ENCODER_OFFLOAD"] = "on"
p_ok = FakeErniePipe(14.96, 7.17, 7.14, 0.16)
st_ok = ns["_finalize_image_pipeline"](p_ok, "baidu/ERNIE-Image-Turbo", None, 22.0, 8, torch_mod=fake_torch)
assert st_ok["fp8_quant"] == "torchao_fp8_weight_only", st_ok
assert st_ok["placement"] == "l4_partial_residency", st_ok
assert p_ok.transformer.dev == "cuda" and p_ok.vae.dev == "cuda"
assert p_ok.model_offload_called is False and p_ok.transformer.offloaded is False
assert p_ok.text_encoder.offloaded is True and p_ok.pe.offloaded is True
assert p_ok.pe.generate(max_new_tokens=16) == "expanded_tokens" and p_ok.pe.hook_offloaded == 1, "pe.generate 后必须立刻卸载回 CPU 防与 text_encoder 撞显存"

# b2. 超大模型（DiT 28 GiB BF16 -> FP8 估算 15.4 GiB > safe_dit_cap）无法常驻：必须前置跳过 torchao 量化并安全走 BF16 + model_cpu_offload
quant_calls.clear()
p_big = FakeErniePipe(28.0, 7.17, 0.0, 0.16)
st_big = ns["_finalize_image_pipeline"](p_big, "org/giant-dit", None, 22.0, 8, torch_mod=fake_torch)
assert st_big["fp8_quant"] == "skipped_requires_gpu_residency", st_big
assert len(quant_calls) == 0, "不可常驻时绝不能执行 torchao quantize_"
assert st_big["placement"] == "model_cpu_offload" and p_big.model_offload_called is True

# b3. 低显存（free=15.0 GiB < 17.5 GiB）下 ERNIE fp8 同样前置跳过不崩
p_low = FakeErniePipe(14.96, 7.17, 0.0, 0.16)
st_low = ns["_finalize_image_pipeline"](p_low, "baidu/ERNIE-Image-Turbo", None, 15.0, 8, torch_mod=fake_torch)
assert st_low["fp8_quant"] == "skipped_requires_gpu_residency" and len(quant_calls) == 0 and p_low.model_offload_called is True

# --- (c) ERNIE prompt_upsampler 开关控制（off / auto+L4 / on / 显式 enhance_prompt=True）---
# c1. L4_PROMPT_UPSAMPLER=off -> 不加载 pe 且默认 use_pe=False
ns["L4_PROMPT_UPSAMPLER"] = "off"
ns["_L4_DETECTED_FREE_GB"] = 22.0
ns["_BUILTIN_PE_ENABLED"] = False
assert ns["_ernie_prompt_upsampler_policy"]("baidu/ernie-image-turbo", 22.0) == (False, False, "off")
kw_off = ns["_build_flagship_image_kwargs"]("ErnieImagePipeline", "baidu/ernie-image-turbo", 1024, 1024, None, None, None, None, None, "")
assert kw_off["use_pe"] is False, kw_off
kw_off_req_true = ns["_build_flagship_image_kwargs"]("ErnieImagePipeline", "baidu/ernie-image-turbo", 1024, 1024, None, None, None, None, True, "")
assert kw_off_req_true["use_pe"] is False, "off 模式下 pe 未加载，不可传 use_pe=True 触发空指针"

# c2. L4_PROMPT_UPSAMPLER=auto + L4 (free=22 < 28) + ERNIE-Image-Turbo -> 默认关闭扩写，显式 enhance_prompt=True 时开启
ns["L4_PROMPT_UPSAMPLER"] = "auto"
ns["_L4_DETECTED_FREE_GB"] = 22.0
ns["_BUILTIN_PE_ENABLED"] = False
assert ns["_ernie_prompt_upsampler_policy"]("baidu/ernie-image-turbo", 22.0) == (True, False, "auto_off_on_l4_turbo")
kw_auto_def = ns["_build_flagship_image_kwargs"]("ErnieImagePipeline", "baidu/ernie-image-turbo", 1024, 1024, None, None, None, None, None, "")
assert kw_auto_def["use_pe"] is False, kw_auto_def
kw_auto_req_true = ns["_build_flagship_image_kwargs"]("ErnieImagePipeline", "baidu/ernie-image-turbo", 1024, 1024, None, None, None, None, True, "")
assert kw_auto_req_true["use_pe"] is True, "auto+L4 下显式请求 enhance_prompt=True 必须开启 use_pe"

# c3. L4_PROMPT_UPSAMPLER=auto + 大卡 (40 GiB >= 28) 或非 Turbo ERNIE-Image -> 默认保持开启
ns["_L4_DETECTED_FREE_GB"] = 40.0
ns["_BUILTIN_PE_ENABLED"] = True
assert ns["_ernie_prompt_upsampler_policy"]("baidu/ernie-image-turbo", 40.0) == (True, True, "auto")
kw_big_gpu = ns["_build_flagship_image_kwargs"]("ErnieImagePipeline", "baidu/ernie-image-turbo", 1024, 1024, None, None, None, None, None, "")
assert kw_big_gpu["use_pe"] is True, kw_big_gpu

# c4. L4_PROMPT_UPSAMPLER=on（即便在 L4 + ERNIE-Image-Turbo）-> 开启扩写；显式 enhance_prompt=False 可单次关闭
ns["L4_PROMPT_UPSAMPLER"] = "on"
ns["_L4_DETECTED_FREE_GB"] = 22.0
ns["_BUILTIN_PE_ENABLED"] = True
assert ns["_ernie_prompt_upsampler_policy"]("baidu/ernie-image-turbo", 22.0) == (True, True, "on")
kw_on = ns["_build_flagship_image_kwargs"]("ErnieImagePipeline", "baidu/ernie-image-turbo", 1024, 1024, None, None, None, None, None, "")
assert kw_on["use_pe"] is True, kw_on
kw_on_false = ns["_build_flagship_image_kwargs"]("ErnieImagePipeline", "baidu/ernie-image-turbo", 1024, 1024, None, None, None, None, False, "")
assert kw_on_false["use_pe"] is False, kw_on_false

# c5. 真实执行 _load_pipeline_locked 验证 ERNIE-Image-Turbo 加载期对 pe/pe_tokenizer 的跳过与 _BUILTIN_PE_ENABLED 同步
import contextlib, gc, traceback
load_records = []
fake_diff_mod = types.ModuleType("diffusers")
class _FakeDiffPipe: pass
fake_diff_mod.DiffusionPipeline = _FakeDiffPipe
sys.modules["diffusers"] = fake_diff_mod
fake_torch_load = types.ModuleType("torch")
fake_torch_load.cuda = types.SimpleNamespace(
    is_available=lambda: True,
    get_device_capability=lambda idx: (8, 9),
    mem_get_info=lambda idx: (int(22.0 * GIB), int(24.0 * GIB)),
    empty_cache=lambda: None,
)
fake_torch_load.device = lambda s: s
fake_torch_load.bfloat16 = "bf16"
fake_torch_load.backends = types.SimpleNamespace(cuda=types.SimpleNamespace(matmul=types.SimpleNamespace()), cudnn=types.SimpleNamespace())
fake_torch_load.set_float32_matmul_precision = lambda p: None
sys.modules["torch"] = fake_torch_load

@contextlib.contextmanager
def _rec_sanitized_view(mdir, null_keys):
    load_records.append(("null_keys", sorted(null_keys)))
    yield mdir

def _rec_load_diff(cls, mdir, opts, extra_kw):
    load_records.append(("extra_kw", dict(extra_kw)))
    has_pe = extra_kw.get("pe", "PRESENT") is not None
    return FakeErniePipe(14.96, 7.17, 7.14 if has_pe else 0.0, 0.16)

ns.update({
    "gc": gc, "traceback": traceback, "PIPELINE_KIND_HINT": "", "TRUST_REMOTE_CODE": False,
    "_PIPELINE": None, "_PIPELINE_KIND": "", "_LOAD_ERROR": None, "_FALLBACK_NOTE": "", "_VOXCPM_LORA_READY": False,
    "_pick_torch_dtype": lambda: "bf16",
    "_read_model_index_meta": lambda d: {"_class_name": "ErnieImagePipeline", "pe": ["transformers", "Ministral3ForCausalLM"], "pe_tokenizer": ["transformers", "AutoTokenizer"]},
    "_is_bnb_quantized_diffusers": lambda d, m: False,
    "_detect_modular_image_kind": lambda h, c, m: "",
    "_collect_empty_optional_component_overrides": lambda d, dm, kw: {},
    "_resolve_diffusers_load_options": lambda m, c, dt, tm, d: {"prefer_fp16_variant": False, "is_sdxl": False, "sys_ram_gb": 50.0},
    "_resolve_diffusers_loader_cls": lambda dm, base, c: base,
    "_sanitized_model_dir_for_null_components": _rec_sanitized_view,
    "_load_diffusers_with_spiece_recovery": _rec_load_diff,
    "_assert_pipeline_components_ready": lambda p, k, d: None,
})

# off 模式：跳过加载 pe / pe_tokenizer，_BUILTIN_PE_ENABLED=False，placement=l4_partial_residency（FP8）
load_records.clear()
ns["_PIPELINE"] = None
ns["L4_QUANT_TAG"] = "fp8"
ns["L4_PROMPT_UPSAMPLER"] = "off"
p_loaded_off, _ = ns["_load_pipeline_locked"]()
assert p_loaded_off.pe is None and ns["_BUILTIN_PE_ENABLED"] is False
assert ("null_keys", ["pe", "pe_tokenizer"]) in load_records, load_records
assert any(k == "extra_kw" and v.get("pe") is None and "pe" in v and v.get("pe_tokenizer") is None for k, v in load_records), load_records
assert ns["_L4_RUNTIME_FLAGS"]["prompt_upsampler"] == "off" and ns["_L4_RUNTIME_FLAGS"]["placement"] == "l4_partial_residency", ns["_L4_RUNTIME_FLAGS"]

# auto + L4 (22 GiB) + ERNIE-Image-Turbo：保留 pe 待命供显式请求使用，但默认 _BUILTIN_PE_ENABLED=False
load_records.clear()
ns["_PIPELINE"] = None
ns["L4_PROMPT_UPSAMPLER"] = "auto"
p_loaded_auto, _ = ns["_load_pipeline_locked"]()
assert p_loaded_auto.pe is not None and ns["_BUILTIN_PE_ENABLED"] is False
assert ns["_L4_RUNTIME_FLAGS"]["prompt_upsampler"] == "auto_off_on_l4_turbo", ns["_L4_RUNTIME_FLAGS"]

# on 模式：加载 pe 且默认 _BUILTIN_PE_ENABLED=True
load_records.clear()
ns["_PIPELINE"] = None
ns["L4_PROMPT_UPSAMPLER"] = "on"
p_loaded_on, _ = ns["_load_pipeline_locked"]()
assert p_loaded_on.pe is not None and ns["_BUILTIN_PE_ENABLED"] is True
assert ns["_L4_RUNTIME_FLAGS"]["prompt_upsampler"] == "on", ns["_L4_RUNTIME_FLAGS"]

print("S88_07_TORCHAO_ERNIE_OK")
`
		cmd := exec.Command(py, "-X", "utf8", "-c", pyScript)
		cmd.Stdin = strings.NewReader(MultimodalServerSource())
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "S88_07_TORCHAO_ERNIE_OK") {
			t.Fatalf("S88_07 torchao FP8 体积/防崩溃与 ERNIE 扩写开关单测失败: err=%v\n%s", err, string(out))
		}
	})
}
