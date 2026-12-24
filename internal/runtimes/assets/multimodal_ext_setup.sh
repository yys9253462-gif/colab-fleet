# 阶段 A.4：为隔离虚拟环境植入 PyTorch 2.16+ torch.jit 兼容钩子（零宿主机污染、未导入 torch 零开销，覆盖校验与全部子进程）
if [ "${NEXUS_USE_ISOLATED_VENV:-0}" = "1" ] && [ -n "${NEXUS_ENV_ROOT:-}" ] && [ -x "${NEXUS_MM_PY:-}" ]; then
  "$NEXUS_MM_PY" - "$NEXUS_ENV_ROOT" <<'__NEXUS_TORCH_COMPAT_INSTALL__' || echo "[星穹多模态] 警告：安装 torch.jit 兼容钩子失败，将依赖服务端内联兜底" >&2
import base64, os, sys, sysconfig, tempfile
from pathlib import Path

env_root = Path(sys.argv[1]).resolve()
site_dir = Path(sysconfig.get_path("purelib")).resolve()
uid = os.getuid() if hasattr(os, "getuid") else None
if env_root not in site_dir.parents or site_dir.is_symlink() or not site_dir.is_dir():
    sys.exit(0)
if uid is not None:
    st = site_dir.lstat()
    if st.st_uid != uid or (st.st_mode & 0o022) != 0:
        sys.exit(0)

compat_src = base64.b64decode("{{TORCH_COMPAT_B64}}").decode("utf-8")
def _atomic_write(dest: Path, text: str) -> None:
    if dest.is_symlink():
        dest.unlink()
    fd, tmp = tempfile.mkstemp(dir=str(dest.parent), prefix="." + dest.name + ".")
    try:
        with os.fdopen(fd, "w", encoding="utf-8", newline="\n") as fh:
            fh.write(text)
        os.chmod(tmp, 0o600)
        os.replace(tmp, dest)
    finally:
        if os.path.exists(tmp):
            os.unlink(tmp)

_atomic_write(site_dir / "_nexus_torch_compat.py", compat_src)
_atomic_write(site_dir / "nexus_torch_compat.pth", "import _nexus_torch_compat\n")
__NEXUS_TORCH_COMPAT_INSTALL__
fi
# 阶段 A.5：防毒视觉/音频扩展安全补装（BUG-90，锁定 NEXUS_TORCH_VER 配套版本并严禁覆盖降级 CUDA torch）
if [ "$NEXUS_MM_MODALITY" = "image" ] || [ "$NEXUS_MM_MODALITY" = "video" ]; then
  NEXUS_EXT_NEEDED="torchvision"
  [ "$NEXUS_MM_MODALITY" = "video" ] && NEXUS_EXT_NEEDED="torchvision torchaudio"
  NEXUS_TORCH_CUDA_BEFORE=$("$NEXUS_MM_PY" -c "import torch; print(1 if torch.cuda.is_available() else 0)" 2>/dev/null || echo "0")
  NEXUS_TORCH_VER=$("$NEXUS_MM_PY" -c "import torch; print(torch.__version__)" 2>/dev/null || echo "")
  NEXUS_TORCH_CU_TAG=$("$NEXUS_MM_PY" -c "import torch; c=(torch.version.cuda or '').replace('.', ''); print('cu'+c if c else '')" 2>/dev/null || echo "")
  _nexus_chk_missing_ext() {
    "$NEXUS_MM_PY" - $NEXUS_EXT_NEEDED <<'__NEXUS_EXT_CHK__'
import importlib, sys
miss = []
for mod in sys.argv[1:]:
    try: importlib.import_module(mod)
    except Exception: miss.append(mod)
print(" ".join(miss))
__NEXUS_EXT_CHK__
  }
  NEXUS_MISSING_EXT="$(_nexus_chk_missing_ext)"
  if [ -n "${NEXUS_MISSING_EXT:-}" ] && [ "$NEXUS_USE_ISOLATED_VENV" = "1" ] && [ -f "$NEXUS_ENV_ROOT/pyvenv.cfg" ]; then
    NEXUS_VENV_PY_MM=$("$NEXUS_MM_PY" -c "import sys; print(f'{sys.version_info[0]}.{sys.version_info[1]}')" 2>/dev/null || echo "")
    NEXUS_SYS_PY_MM=$("$NEXUS_SYS_PY" -c "import sys; print(f'{sys.version_info[0]}.{sys.version_info[1]}')" 2>/dev/null || echo "")
    NEXUS_SYS_TORCH_VER=$("$NEXUS_SYS_PY" -c "import torch; print(torch.__version__)" 2>/dev/null || echo "")
    if [ -n "$NEXUS_VENV_PY_MM" ] && [ "$NEXUS_VENV_PY_MM" = "$NEXUS_SYS_PY_MM" ] && [ -n "$NEXUS_TORCH_VER" ] && [ "$NEXUS_TORCH_VER" = "$NEXUS_SYS_TORCH_VER" ]; then
      if "$NEXUS_SYS_PY" -c "import ${NEXUS_MISSING_EXT// /, }" >/dev/null 2>&1; then
        "$NEXUS_MM_PY" - "$NEXUS_ENV_ROOT/pyvenv.cfg" <<'__NEXUS_FLIP_CFG__'
import os, sys, tempfile
from pathlib import Path
cfg = Path(sys.argv[1])
lines = [("include-system-site-packages = true" if l.strip().startswith("include-system-site-packages") else l) for l in cfg.read_text(encoding="utf-8").splitlines()]
if not any(l.strip().startswith("include-system-site-packages") for l in lines):
    lines.append("include-system-site-packages = true")
fd, tmp = tempfile.mkstemp(dir=str(cfg.parent), prefix=".pyvenv.")
try:
    with os.fdopen(fd, "w", encoding="utf-8") as f: f.write("\n".join(lines) + "\n")
    os.replace(tmp, cfg)
finally:
    if os.path.exists(tmp): os.unlink(tmp)
__NEXUS_FLIP_CFG__
        NEXUS_USE_SYS_SITE_PKGS="1"
        NEXUS_MISSING_EXT="$(_nexus_chk_missing_ext)"
      fi
    fi
  fi
  if [ -n "${NEXUS_MISSING_EXT:-}" ]; then
    NEXUS_EXT_SPECS=$("$NEXUS_MM_PY" -c 'import re,sys; tv=sys.argv[1]; m=re.match(r"^(\d+)\.(\d+)",tv); maj,mn=(int(m.group(1)),int(m.group(2))) if m else (0,0); out=[]
for p in sys.argv[2:]:
 if p=="torchvision" and maj==2 and 0<=mn<=11: out.append(f"torchvision==0.{mn+15}.*")
 elif p=="torchaudio" and maj==2 and 0<=mn<=11: out.append(f"torchaudio=={maj}.{mn}.*")
 else: out.append(p)
print(" ".join(out))' "${NEXUS_TORCH_VER:-}" $NEXUS_MISSING_EXT 2>/dev/null || echo "$NEXUS_MISSING_EXT")
    if [ -n "${NEXUS_TORCH_CU_TAG:-}" ]; then
      NEXUS_PT_IDX="https://download.pytorch.org/whl/${NEXUS_TORCH_CU_TAG}"
      if command -v uv >/dev/null 2>&1; then
        _nexus_uv_pip_install --no-deps --index-url "$NEXUS_PT_IDX" $NEXUS_EXT_SPECS \
          || "$NEXUS_MM_PY" -m pip install -q --no-deps --index-url "$NEXUS_PT_IDX" $NEXUS_EXT_SPECS \
          || _nexus_uv_pip_install --no-deps $NEXUS_MISSING_EXT \
          || "$NEXUS_MM_PY" -m pip install -q --no-deps $NEXUS_MISSING_EXT || true
      else
        "$NEXUS_MM_PY" -m pip install -q --no-deps --index-url "$NEXUS_PT_IDX" $NEXUS_EXT_SPECS \
          || "$NEXUS_MM_PY" -m pip install -q --no-deps $NEXUS_MISSING_EXT || true
      fi
    else
      "$NEXUS_MM_PY" -m pip install -q --no-deps $NEXUS_EXT_SPECS || "$NEXUS_MM_PY" -m pip install -q --no-deps $NEXUS_MISSING_EXT || true
    fi
    "$NEXUS_MM_PY" -c 'import importlib,sys
for m in sys.argv[1:]: importlib.import_module(m)' $NEXUS_EXT_NEEDED >/dev/null 2>&1 || echo "[星穹多模态] 警告：补装视觉/音频扩展后 ABI 导入校验未通过（torch=${NEXUS_TORCH_VER:-unknown}）" >&2
  fi
  if [ "$NEXUS_TORCH_CUDA_BEFORE" = "1" ]; then
    "$NEXUS_MM_PY" -c 'import sys,torch; assert torch.cuda.is_available() and (not sys.argv[1] or torch.__version__==sys.argv[1]), "torch CUDA 被覆盖降级"' "${NEXUS_TORCH_VER:-}" || { echo "[星穹多模态] 严重拦截：补装扩展后 torch CUDA 异常！" >&2; exit 1; }
  fi
  # LIVE-BUG-09：在视觉/音频扩展就绪后确保 sentencepiece 与 google.protobuf 可导入，杜绝 T5Tokenizer 滑落 tiktoken 误解析 spiece.model。
  NEXUS_MM_TOK_MISS=$("$NEXUS_MM_PY" -c 'import importlib.util as u
def ok(m):
 try: return u.find_spec(m) is not None
 except Exception: return False
print(" ".join(p for p,m in (("sentencepiece","sentencepiece"),("protobuf","google.protobuf")) if not ok(m)))' 2>/dev/null || true)
  if [ -n "${NEXUS_MM_TOK_MISS:-}" ]; then
    echo "[星穹多模态] 补齐分词器基础依赖（${NEXUS_MM_TOK_MISS}）..."
    if [ "$NEXUS_USE_ISOLATED_VENV" = "1" ] && [ "$NEXUS_USE_SYS_SITE_PKGS" = "0" ] && command -v uv >/dev/null 2>&1; then
      _nexus_uv_pip_install $NEXUS_MM_TOK_MISS || "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input -q --upgrade-strategy only-if-needed $NEXUS_MM_TOK_MISS || true
    else
      "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input -q --upgrade-strategy only-if-needed $NEXUS_MM_TOK_MISS || _nexus_uv_pip_install $NEXUS_MM_TOK_MISS || true
    fi
  fi
  # 阶段 A.6：Comfy-Org 单文件 INT8-ConvRot / W4A8 生图模型按需准备无头 ComfyUI 与 comfy-kitchen 内核（严禁触碰 CUDA torch）
  # 与 Python _detect_comfy_image_kind 保持一致，未填写 pipeline hint 的模型仓库也必须安装本引擎。
  _cf_repo_low="${NEXUS_MM_REPO,,}"
  if [ "$NEXUS_MM_PIPELINE_KIND" = "comfy_ming_image" ] || [ "$NEXUS_MM_PIPELINE_KIND" = "comfy_flux3_klein" ] || [ "$NEXUS_MM_PIPELINE_KIND" = "ming_image" ] || [[ "$_cf_repo_low" == *comfy-org/ming-image* || "$_cf_repo_low" == *flux-3-image-klein-comfy* ]]; then
    _cf_base="/opt/nexus-repos"
    if ! _nexus_mm_dir_usable "$_cf_base" 2>/dev/null; then
      _cf_base="${NEXUS_RUN_DIR}/repos"
      mkdir -m 700 -p "$_cf_base" 2>/dev/null || true
    fi
    _cf_ref="${NEXUS_IMAGE_REF_COMFYUI:-9e2af42e81a5e005aa369e19a37f42cc5cf0fe12}"
    if [[ ! "$_cf_ref" =~ ^[a-f0-9]{40}$ ]]; then
      echo "[星穹多模态] 错误：ComfyUI 修订号无效" >&2; exit 1
    fi
    # 修订版本独立目录，失败/并发安装不得删除已可运行的旧引擎。
    export NEXUS_COMFYUI_DIR="${_cf_base}/ComfyUI-${_cf_ref}"
    if [ ! -f "$NEXUS_COMFYUI_DIR/main.py" ] || [ -L "$NEXUS_COMFYUI_DIR" ] || [ "$(git -C "$NEXUS_COMFYUI_DIR" rev-parse HEAD 2>/dev/null || true)" != "$_cf_ref" ]; then
      if [ -e "$NEXUS_COMFYUI_DIR" ] || [ -L "$NEXUS_COMFYUI_DIR" ]; then
        echo "[星穹多模态] 错误：固定 ComfyUI 引擎目录异常，拒绝覆盖；请检查隔离目录" >&2; exit 1
      fi
      echo "[星穹多模态] 正在拉取固定修订版 ComfyUI 无头渲染引擎（${_cf_ref:0:12}）..."
      _cf_tmp="$(mktemp -d "${_cf_base}/.comfy.XXXXXX")"
      if GIT_TERMINAL_PROMPT=0 timeout 300 git clone --depth 1 https://github.com/Comfy-Org/ComfyUI.git "$_cf_tmp"         && GIT_TERMINAL_PROMPT=0 timeout 180 git -C "$_cf_tmp" fetch --depth 1 origin "$_cf_ref"         && git -C "$_cf_tmp" checkout --detach FETCH_HEAD         && [ "$(git -C "$_cf_tmp" rev-parse HEAD)" = "$_cf_ref" ]         && [ -f "$_cf_tmp/main.py" ]; then
        if ! mv -T "$_cf_tmp" "$NEXUS_COMFYUI_DIR" 2>/dev/null; then
          rm -rf -- "$_cf_tmp" 2>/dev/null || true
          # 另一个启动者可能先发布了相同的完整版本。
          [ ! -L "$NEXUS_COMFYUI_DIR" ] && [ -f "$NEXUS_COMFYUI_DIR/main.py" ]             && [ "$(git -C "$NEXUS_COMFYUI_DIR" rev-parse HEAD)" = "$_cf_ref" ] || { echo "[星穹多模态] 错误：发布 ComfyUI 引擎失败" >&2; exit 1; }
        fi
      else
        rm -rf -- "$_cf_tmp" 2>/dev/null || true
        echo "[星穹多模态] 错误：拉取 ComfyUI 无头引擎失败" >&2
        exit 1
      fi
    fi
    # 与固定修订版 requirements.txt 对齐；无头模式无需非核心 OpenGL 组件。
    _cf_specs=("comfyui-frontend-package==1.62.3" "comfyui-workflow-templates==0.11.144" "comfyui-embedded-docs==0.5.21"
      "comfy-kitchen==0.2.45" "comfy-aimdo==0.6.2" torch torchvision torchsde "numpy>=1.25.0" einops
      "transformers>=4.50.3" "tokenizers>=0.22.2" sentencepiece "safetensors>=0.4.2"
      "aiohttp>=3.11.8" "yarl>=1.18.0" pyyaml "Pillow>=10.1.0" scipy tqdm psutil alembic "SQLAlchemy>=2.0.0"
      filelock "av>=17.1.0" requests "simpleeval>=1.0.0" blake3 "kornia>=0.7.1" spandrel "pydantic~=2.0" "pydantic-settings~=2.0")
    _nexus_cf_deps_ok() {
      "$NEXUS_MM_PY" - "${_cf_specs[@]}" <<'__NEXUS_CF_VERIFY__'
import importlib, importlib.metadata as md, sys
from packaging.requirements import Requirement
imports = {"comfyui-frontend-package": "comfyui_frontend_package", "comfyui-workflow-templates": "comfyui_workflow_templates",
           "comfyui-embedded-docs": "comfyui_embedded_docs", "comfy-kitchen": "comfy_kitchen", "comfy-aimdo": "comfy_aimdo",
           "pyyaml": "yaml", "pillow": "PIL", "sqlalchemy": "sqlalchemy", "pydantic-settings": "pydantic_settings"}
failed = []
for raw in sys.argv[1:]:
    req = Requirement(raw)
    try:
        ver = md.version(req.name)
        if not req.specifier.contains(ver, prereleases=True):
            raise ValueError(f"version={ver}")
        importlib.import_module(imports.get(req.name.lower(), req.name.lower().replace("-", "_")))
    except Exception as exc:
        failed.append(f"{raw}: {type(exc).__name__}")
if failed:
    print("[星穹多模态] ComfyUI 依赖待修复：" + ", ".join(failed), file=sys.stderr)
    sys.exit(1)
__NEXUS_CF_VERIFY__
    }
    if ! _nexus_cf_deps_ok; then
      echo "[星穹多模态] 正在补装 ComfyUI 无头运行依赖与 comfy-kitchen INT8/W4A8 内核（保护宿主 CUDA torch）..."
      _cf_cfile="$(mktemp "${NEXUS_RUN_DIR}/.cf_c.XXXXXX")"
      if ! "$NEXUS_MM_PY" - "$_cf_cfile" <<'__NEXUS_CF_C__'
import importlib.metadata as md, sys
lines = []
# Torch 及 torchvision 必须已通过阶段 A.5 装配，不允许 pip 借机下载/更换 CUDA wheel。
for n in ("torch", "torchvision", "torchaudio"):
    try:
        v = md.version(n)
        if v: lines.append(f"{n}=={v}")
    except md.PackageNotFoundError:
        if n != "torchaudio": raise
if not all(any(line.startswith(n + "==") for line in lines) for n in ("torch", "torchvision")):
    raise RuntimeError("torch/torchvision 版本约束缺失")
with open(sys.argv[1], "w", encoding="utf-8") as f:
    f.write("\n".join(lines) + "\n")
__NEXUS_CF_C__
      then
        rm -f -- "$_cf_cfile"; echo "[星穹多模态] 错误：无法锁定 CUDA torch 依赖" >&2; exit 1
      fi
      if ! "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input --prefer-binary --timeout 120 --retries 2 -q --upgrade-strategy only-if-needed -c "$_cf_cfile" "${_cf_specs[@]}"; then
        rm -f -- "$_cf_cfile"; echo "[星穹多模态] 错误：ComfyUI 依赖安装失败" >&2; exit 1
      fi
      rm -f -- "$_cf_cfile"
    fi
    _nexus_cf_deps_ok || { echo "[星穹多模态] 错误：ComfyUI 依赖版本/导入复检失败，拒绝启动" >&2; exit 1; }
    if [ "$NEXUS_TORCH_CUDA_BEFORE" = "1" ]; then
      "$NEXUS_MM_PY" -c 'import sys,torch; assert torch.cuda.is_available() and (not sys.argv[1] or torch.__version__==sys.argv[1])' "${NEXUS_TORCH_VER:-}" || { echo "[星穹多模态] 严重拦截：安装 ComfyUI 依赖后 torch CUDA 异常！" >&2; exit 1; }
    fi
  fi
fi
