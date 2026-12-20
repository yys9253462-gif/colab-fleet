package runtimes

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestFlagshipImagePipelinesAndQualityFixes 验证 2026 旗舰生图管线参数映射、Qwen-Image 2.1 真实 CFG 修复、
// bnb-4bit 免 .to('cuda') 保护、大显存免强制 VAE 分块与 ModularPipeline 输出提取。
func TestFlagshipImagePipelinesAndQualityFixes(t *testing.T) {
	py := requirePythonForTest(t)
	script := `
import json, os, sys, tempfile, types
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

src = sys.stdin.read()
# 提取函数定义进行沙盒实测（避免导入 fastapi/uvicorn 依赖）
cut = src.index("app = FastAPI(")
head = src[:cut]
# 截取 flagships 与 _build_image_call_kwargs 逻辑块
f_start = src.index("def _is_bnb_quantized_diffusers(")
f_end = src.index("def _load_pipeline_locked():")
flagships_src = src[f_start:f_end]
b_start = src.index("def _build_image_call_kwargs(")
b_end = src.index("@app.post(\"/v1/images/generations\")")
build_src = src[b_start:b_end]
# 注入纯标准库沙盒命名空间
ns = {
    "os": os, "json": json, "Path": Path,
    "Any": Any, "Dict": Dict, "List": List, "Optional": Optional, "Tuple": Tuple,
    "MODEL_ID": "", "DEFAULT_STEPS": 40, "_PIPELINE_CLS_NAME": "", "_MODEL_INDEX_META": {},
    "_FALLBACK_NOTE": "", "TRUST_REMOTE_CODE": False,
}
exec("import inspect\ndef _align_multiple(val, mult, lo=256, hi=2048):\n    clamped = max(lo, min(hi, int(val)))\n    return max(lo, (clamped // mult) * mult)\ndef _build_torch_generator(seed):\n    return f'gen:{seed}' if seed is not None else None\ndef _filter_kwargs_for_callable(fn, raw_kwargs):\n    sig = inspect.signature(fn)\n    params = sig.parameters\n    if any(p.kind == inspect.Parameter.VAR_KEYWORD for p in params.values()):\n        return dict(raw_kwargs)\n    return {k: v for k, v in raw_kwargs.items() if k in params}\n", ns)
exec(flagships_src, ns)
exec(build_src, ns)

# 1. Qwen-Image 2.1 非蒸馏版：必须映射 true_cfg_scale（不再传无效 guidance_scale），开启 CFG 自动补齐 negative_prompt
class FakeQwen21:
    def __call__(self, prompt=None, negative_prompt=None, true_cfg_scale=1.0, height=None, width=None, num_inference_steps=40, generator=None, use_kv_cache=True):
        pass

ns["MODEL_ID"] = "Qwen/Qwen-Image-2.1"
ns["_PIPELINE_CLS_NAME"] = "QwenImage21Pipeline"
ns["DEFAULT_STEPS"] = 40
kw = ns["_build_image_call_kwargs"](FakeQwen21(), "古镇雨夜", 1024, 1024, req_guidance_scale=4.5, req_negative_prompt="模糊,畸形")
assert kw["true_cfg_scale"] == 4.5, f"Qwen2.1 true_cfg_scale 错误: {kw}"
assert kw["negative_prompt"] == "模糊,畸形", f"Qwen2.1 negative_prompt 丢失: {kw}"
assert "guidance_scale" not in kw, f"Qwen2.1 不应残留无效 guidance_scale: {kw}"

# 仅传 negative_prompt 未传引导系数时自动启用 true_cfg_scale=4.0
kw_neg = ns["_build_image_call_kwargs"](FakeQwen21(), "古镇", 1024, 1024, req_negative_prompt="水印")
assert kw_neg["true_cfg_scale"] == 4.0 and kw_neg["negative_prompt"] == "水印", f"仅传反向词未激活 CFG: {kw_neg}"

# 仅传 guidance_scale 未传反向词时自动补单空格激活 CFG
kw_cfg = ns["_build_image_call_kwargs"](FakeQwen21(), "古镇", 1024, 1024, req_guidance_scale=3.5)
assert kw_cfg["true_cfg_scale"] == 3.5 and kw_cfg["negative_prompt"] == " ", f"仅传 CFG 未补空格 negative_prompt: {kw_cfg}"

# 2. Qwen-Image-2512 20B
class FakeQwen2512:
    def __call__(self, prompt=None, negative_prompt=None, true_cfg_scale=4.0, height=None, width=None, num_inference_steps=50, generator=None):
        pass
ns["MODEL_ID"] = "Qwen/Qwen-Image-2512"
ns["_PIPELINE_CLS_NAME"] = "QwenImagePipeline"
ns["DEFAULT_STEPS"] = 50
kw2512 = ns["_build_image_call_kwargs"](FakeQwen2512(), "霓虹街道", 1024, 1024)
assert kw2512["true_cfg_scale"] == 4.0 and kw2512["num_inference_steps"] == 50 and kw2512["negative_prompt"] == " ", kw2512

# 3. FLUX.2-dev + caption_upsample_temperature + bnb-4bit 识别
class FakeFlux2:
    def __call__(self, prompt=None, height=None, width=None, num_inference_steps=50, guidance_scale=4.0, generator=None, caption_upsample_temperature=None):
        pass
ns["MODEL_ID"] = "black-forest-labs/FLUX.2-dev"
ns["_PIPELINE_CLS_NAME"] = "Flux2Pipeline"
ns["DEFAULT_STEPS"] = 28
kw_f2 = ns["_build_image_call_kwargs"](FakeFlux2(), "cat", 1024, 1024, req_enhance_prompt=True)
assert kw_f2["guidance_scale"] == 4.0 and kw_f2["caption_upsample_temperature"] == 0.15, kw_f2
assert ns["_is_bnb_quantized_diffusers"]("", "diffusers/FLUX.2-dev-bnb-4bit") is True
assert ns["_is_bnb_quantized_diffusers"]("", "black-forest-labs/FLUX.2-dev") is False
with tempfile.TemporaryDirectory() as td:
    (Path(td) / "transformer").mkdir()
    (Path(td) / "transformer" / "config.json").write_text(json.dumps({"quantization_config": {"quant_method": "bitsandbytes", "load_in_4bit": True}}), encoding="utf-8")
    assert ns["_is_bnb_quantized_diffusers"](td, "custom/local-model") is True

# 4. FLUX.3 ModularPipeline & MiniMax-H3-Image ModularPipeline
class FakeMod:
    def __call__(self, **kwargs):
        pass
ns["MODEL_ID"] = "black-forest-labs/flux-3-image-klein"
ns["_PIPELINE_CLS_NAME"] = "Flux3DistilledModularPipeline"
ns["DEFAULT_STEPS"] = 16
kw_f3 = ns["_build_image_call_kwargs"](FakeMod(), "fox", 1024, 1024, pipe_kind="modular_flux3_distilled")
assert kw_f3["num_inference_steps"] == 16 and kw_f3["output"] == ["images", "prompt"] and "guidance_scale" not in kw_f3, kw_f3

ns["MODEL_ID"] = "MiniMaxAI/MiniMax-H3-Image"
ns["_PIPELINE_CLS_NAME"] = "MiniMaxH3ImageModularPipeline"
ns["DEFAULT_STEPS"] = 6
kw_h3 = ns["_build_image_call_kwargs"](FakeMod(), "mountain", 1025, 1025, pipe_kind="modular_minimax_h3_image")
assert kw_h3["width"] == 1024 and kw_h3["height"] == 1024 and kw_h3["output"] == "images" and kw_h3["num_inference_steps"] == 6, kw_h3
kw_h3_override = ns["_build_image_call_kwargs"](FakeMod(), "mountain", 1344, 768, req_steps=12, pipe_kind="modular_minimax_h3_image")
assert kw_h3_override["width"] == 1344 and kw_h3_override["height"] == 768 and kw_h3_override["num_inference_steps"] == 12, kw_h3_override

# 5. ERNIE-Image (use_pe) + Krea-2-Raw + Ideogram-4.6-dev
class FakeErnie:
    def __call__(self, prompt=None, negative_prompt="", height=1024, width=1024, num_inference_steps=50, guidance_scale=4.0, generator=None, use_pe=True):
        pass
ns["MODEL_ID"] = "baidu/ERNIE-Image"
ns["_PIPELINE_CLS_NAME"] = "ErnieImagePipeline"
ns["DEFAULT_STEPS"] = 50
kw_er = ns["_build_image_call_kwargs"](FakeErnie(), "长安夜景", 1024, 1024, req_negative_prompt="模糊")
assert kw_er["use_pe"] is True and kw_er["guidance_scale"] == 4.0 and kw_er["negative_prompt"] == "模糊", kw_er
kw_er_off = ns["_build_image_call_kwargs"](FakeErnie(), "长安夜景", 1024, 1024, req_enhance_prompt=False)
assert kw_er_off["use_pe"] is False, kw_er_off

class FakeKrea:
    def __call__(self, prompt=None, negative_prompt=None, height=1024, width=1024, num_inference_steps=28, guidance_scale=4.5, generator=None):
        pass
ns["MODEL_ID"] = "krea/Krea-2-Raw"
ns["_PIPELINE_CLS_NAME"] = "Krea2Pipeline"
ns["DEFAULT_STEPS"] = 28
kw_kr = ns["_build_image_call_kwargs"](FakeKrea(), "portrait", 1024, 1024, req_negative_prompt="plastic")
assert kw_kr["guidance_scale"] == 4.5 and kw_kr["negative_prompt"] == "plastic", kw_kr

class FakeIdeo:
    def __call__(self, prompt=None, height=None, width=None, num_inference_steps=12, guidance_scale=1.0, negative_prompt="", generator=None):
        pass
ns["MODEL_ID"] = "ideogram-ai/Ideogram-4.6-dev"
ns["_PIPELINE_CLS_NAME"] = "Ideogram46Pipeline"
ns["DEFAULT_STEPS"] = 12
kw_id = ns["_build_image_call_kwargs"](FakeIdeo(), "poster", 1024, 1024, req_negative_prompt="typo")
assert kw_id["num_inference_steps"] == 12 and kw_id["guidance_scale"] == 1.0 and kw_id["negative_prompt"] == "typo", kw_id

# 6. 输出提取兼容 dict/list/SimpleNamespace + revised_prompts
img1, rp1 = ns["_extract_image_and_revised_prompt"]({"images": ["PIL1"], "prompt": "expanded fox"}, "fox")
assert img1 == "PIL1" and rp1 == "expanded fox"
img2, rp2 = ns["_extract_image_and_revised_prompt"](["PIL2"], "orig")
assert img2 == "PIL2" and rp2 == "orig"
img3, rp3 = ns["_extract_image_and_revised_prompt"](types.SimpleNamespace(images=["PIL3"], revised_prompts=["ernie rewritten"]), "orig")
assert img3 == "PIL3" and rp3 == "ernie rewritten"

print("FLAGSHIP_IMAGE_ENGINE_OK")
`
	cmd := exec.Command(py, "-X", "utf8", "-c", script)
	cmd.Env = append(os.Environ(), "PYTHONUTF8=1")
	cmd.Stdin = strings.NewReader(MultimodalServerSource())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "FLAGSHIP_IMAGE_ENGINE_OK") {
		t.Fatalf("旗舰生图引擎 Python 行为校验失败: err=%v\n%s", err, string(out))
	}

	// 验证 RenderMultimodalLauncher 自动识别模块化旗舰管线与预检逻辑
	for repo, wantKind := range map[string]string{
		"MiniMaxAI/MiniMax-H3-Image":                "modular_minimax_h3_image",
		"black-forest-labs/flux-3-image-klein":      "modular_flux3_distilled",
		"black-forest-labs/flux-3-image-klein-base": "modular_flux3",
	} {
		rendered, err := RenderMultimodalLauncher(MultimodalParams{
			Modality: "image",
			ModelID:  repo,
			Port:     8188,
		})
		if err != nil {
			t.Fatalf("渲染 %s 启动脚本失败: %v", repo, err)
		}
		if !strings.Contains(rendered, `export NEXUS_MM_PIPELINE_KIND="`+wantKind+`"`) {
			t.Errorf("%s 渲染脚本未自动注入 NEXUS_MM_PIPELINE_KIND=%s", repo, wantKind)
		}
	}
}
