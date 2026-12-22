import json, os, sys
from pathlib import Path

hint = (os.environ.get("NEXUS_MM_PIPELINE_KIND") or "").strip().lower()
repo_low = (os.environ.get("NEXUS_MM_REPO") or "").strip().lower()
if hint in {"comfy_ming_image", "comfy_flux3_klein", "qwen_image_2512_gguf"} or "comfy-org/ming-image" in repo_low or "flux-3-image-klein-comfy" in repo_low or repo_low == "unsloth/qwen-image-2512-gguf":
    sys.exit(0)
model_dir = (os.environ.get("NEXUS_MM_LOCAL_DIR") or "").strip()
cls_name, docs = "", []
for fn in ("modular_model_index.json", "model_index.json"):
    p = Path(model_dir) / fn
    if p.is_file():
        try:
            d = json.loads(p.read_text(encoding="utf-8"))
            if isinstance(d, dict):
                docs.append(d)
                cls_name = cls_name or str(d.get("_class_name") or "").strip()
                if fn == "modular_model_index.json":
                    break
        except Exception:
            pass
try:
    import diffusers
except Exception:
    sys.exit(15)
is_mod = hint in {"modular_minimax_h3", "modular_minimax_h3_image", "modular_flux3_distilled", "modular_flux3", "modular_minimax_music3"} or cls_name in {"MiniMaxH3ModularPipeline", "MiniMaxH3ImageModularPipeline", "Flux3DistilledModularPipeline", "Flux3ModularPipeline", "MiniMaxMusic3ModularPipeline"}
if is_mod:
    if not (hasattr(diffusers, "ModularPipeline") and hasattr(diffusers, "ComponentsManager")):
        sys.exit(15)
    for d in docs:
        for spec in d.values():
            if isinstance(spec, list) and len(spec) >= 2 and str(spec[0] or "").strip() == "diffusers":
                cc = str(spec[1] or "").strip()
                if cc and not hasattr(diffusers, cc):
                    sys.exit(15)
    if ("minimax-music" in repo_low or hint == "modular_minimax_music3") and not hasattr(diffusers, "MiniMaxMusic3ConditionEncoder"):
        sys.exit(15)
    if ("minimax-h3-image" in repo_low or hint == "modular_minimax_h3_image") and not hasattr(diffusers, "MiniMaxH3ImageTransformer2DModel"):
        sys.exit(15)
    if ("flux-3-image" in repo_low or hint in {"modular_flux3_distilled", "modular_flux3"}) and not hasattr(diffusers, "Flux3Transformer2DModel"):
        sys.exit(15)
elif cls_name and not hasattr(diffusers, cls_name):
    sys.exit(15)
sys.exit(0)
