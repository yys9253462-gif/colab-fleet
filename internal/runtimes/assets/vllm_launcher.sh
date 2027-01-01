#!/usr/bin/env bash
# 星穹算力台二代：平台级 vLLM 高速下载、架构自检、上下文安全钳位、PTX 自愈与动态解析器探测启动脚本
set -e
set -f
umask 077
export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"
export HF_HUB_DOWNLOAD_TIMEOUT="60" HF_HUB_ETAG_TIMEOUT="15"
# 动态释放 FlashInfer/CUDA 核函数编译并发（兼顾容器 cgroup 配额；>=32GiB 内存取 min(nproc,12)，低内存保守取 4）
if [ -z "${MAX_JOBS:-}" ]; then
  _nexus_mem_kb=$(awk '/^MemTotal:/ {print $2; exit}' /proc/meminfo 2>/dev/null || echo 0)
  if [ -r /sys/fs/cgroup/memory.max ]; then _cg_m=$(cat /sys/fs/cgroup/memory.max 2>/dev/null || true); case "$_cg_m" in ''|max|*[!0-9]*) ;; *) _cg_kb=$((_cg_m / 1024)); [ "$_cg_kb" -lt "${_nexus_mem_kb:-0}" ] && _nexus_mem_kb="$_cg_kb" ;; esac; fi
  _nexus_cpus=$(nproc 2>/dev/null || echo 4)
  if [ -r /sys/fs/cgroup/cpu.max ]; then read -r _cg_q _cg_p < /sys/fs/cgroup/cpu.max 2>/dev/null || true; case "$_cg_q:$_cg_p" in [0-9]*:[1-9]*) _cg_c=$(( (_cg_q + _cg_p - 1) / _cg_p )); [ "$_cg_c" -ge 1 ] && [ "$_cg_c" -lt "$_nexus_cpus" ] && _nexus_cpus="$_cg_c" ;; esac; fi
  if [ "${_nexus_mem_kb:-0}" -ge 33554432 ] 2>/dev/null; then [ "${_nexus_cpus:-4}" -gt 12 ] && MAX_JOBS=12 || MAX_JOBS="${_nexus_cpus:-4}"; else MAX_JOBS=4; fi
fi
export MAX_JOBS FLASHINFER_NVCC_THREADS="${FLASHINFER_NVCC_THREADS:-2}" VLLM_ENGINE_READY_TIMEOUT_S="${VLLM_ENGINE_READY_TIMEOUT_S:-1800}"
export NEXUS_CHECK_MODEL_ID="{{MODEL_ID}}"
export NEXUS_VLLM_PORT="{{PORT}}"{{GPU_MEM_UTIL_ENV}}
export NEXUS_VLLM_MAX_LEN="{{MAX_MODEL_LEN}}"
export NEXUS_VLLM_SELECTED_QUANT="{{SELECTED_QUANT}}" NEXUS_VLLM_QUANT_FLAGS="{{QUANT_FLAGS}}" NEXUS_REQUIRE_BNB="{{REQUIRE_BNB}}"
export NEXUS_TRUST_REMOTE_CODE="{{TRUST_REMOTE_CODE}}"
export NEXUS_VLLM_TOOL_PARSER="{{TOOL_CALL_PARSER}}"
export NEXUS_VLLM_REASONING_PARSER="{{REASONING_PARSER}}"
export NEXUS_VLLM_KV_DTYPE="{{KV_CACHE_DTYPE}}" NEXUS_VLLM_SPEC_MODE="{{SPEC_MODE}}" NEXUS_VLLM_SPEC_N="{{SPEC_DRAFT_N_MAX}}" NEXUS_VLLM_SPEC_MODEL="{{SPEC_DRAFT_MODEL}}" NEXUS_VLLM_AUTOTUNE="{{FLASHINFER_AUTOTUNE}}" NEXUS_VLLM_MAX_NUM_SEQS="{{MAX_NUM_SEQS}}" NEXUS_VLLM_MOE_BACKEND="{{MOE_BACKEND}}" NEXUS_VLLM_VISION_MODE="{{VISION_MODE}}"
export NEXUS_REQUIRED_DISK_GB="{{REQUIRED_DISK_GB}}" NEXUS_CURRENT_REPO="{{MODEL_ID}}"
{{HF_ENV}}
if [ -n "${HF_TOKEN:-}${HUGGING_FACE_HUB_TOKEN:-}" ]; then export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-1}"; else export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-0}"; fi
{{RUN_DIR}}
{{PORT_GUARD_BLOCK}}
RUNNER_SCRIPT="${NEXUS_RUN_DIR}/nexus_vllm_runner_${NEXUS_VLLM_PORT}.sh"
LOG_FILE="${NEXUS_RUN_DIR}/nexus_vllm_${NEXUS_VLLM_PORT}.log"
export NEXUS_VLLM_LOG_FILE="$LOG_FILE"
RUNNER_TMP="$(mktemp "${NEXUS_RUN_DIR}/.vllm_run_${NEXUS_VLLM_PORT}.XXXXXX")"
trap 'rm -f -- "${RUNNER_TMP:-}" 2>/dev/null || true' EXIT
cat <<'__NEXUS_VLLM_RUNNER__' > "$RUNNER_TMP"
#!/usr/bin/env bash
set -e; set -f; umask 077
echo "$$" > "${NEXUS_RUN_DIR}/nexus_port_${NEXUS_VLLM_PORT}.pid" 2>/dev/null || true
export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"
{{DISK_RECLAIM_BLOCK}}
# vLLM 估算远端仓库体积时默认忽略 original/* 等引擎不拉取的冗余格式，避免双格式仓误触 exit 22。
NEXUS_MM_IGNORE_PATTERNS="${NEXUS_MM_IGNORE_PATTERNS:-original/*,*.gguf,*.onnx,*.msgpack,*.h5,flax_model*,tf_model*}" _nexus_disk_reclaim
NEXUS_T_ALL=$(date +%s 2>/dev/null || echo 0)
NEXUS_VLLM_EXTRA_ARGS="" NEXUS_VLLM_DTYPE="bfloat16" NEXUS_VLLM_MM_ATTN_ARGS="" NEXUS_VLLM_ATTN_ARGS="" NEXUS_VLLM_PARSER_ARGS=""
if [ "${NEXUS_VLLM_SELECTED_QUANT:-}" = "fp16" ]; then NEXUS_VLLM_DTYPE="float16"; fi
__nexus_print_vllm_versions() {
  python3 -c 'import importlib.metadata as m, sys
def _v(p):
    try: return m.version(p)
    except Exception: return "未安装"
print("[版本快照] %s：vllm=%s, transformers=%s" % (sys.argv[1], _v("vllm"), _v("transformers")))' "$1" 2>/dev/null || true
}
__nexus_run_uv_pip() {
  if command -v uv >/dev/null 2>&1; then uv pip install --system "$@"
  elif python3 -m uv --version >/dev/null 2>&1; then python3 -m uv pip install --system "$@"
  else return 127; fi
}
__nexus_is_frontier_model() { printf "%s" "${NEXUS_CHECK_MODEL_ID:-}" | grep -qiE '(qwen[-_]?4|qwen[-_]?3\.8|step[-_]?5|muse[-_]?glimmer)'; }
__nexus_install_nightly_vllm() {
  command -v uv >/dev/null 2>&1 || python3 -m pip install -q -U uv || true
  local NIGHTLY_URL="https://wheels.vllm.ai/nightly" NEXUS_WHL_LOCAL="" install_rc=0 had_vllm=0 uv_tb="" uv_h=""
  python3 -c "import vllm" >/dev/null 2>&1 && had_vllm=1 || true
  if command -v uv >/dev/null 2>&1; then uv_h=$(uv pip install --help 2>&1 || true)
  elif python3 -m uv --version >/dev/null 2>&1; then uv_h=$(python3 -m uv pip install --help 2>&1 || true); fi
  if [ -n "$uv_h" ] && ! printf "%s" "$uv_h" | grep -q -- "--torch-backend"; then
    python3 -m pip install -q -U uv >/dev/null 2>&1 || true
    if command -v uv >/dev/null 2>&1; then uv_h=$(uv pip install --help 2>&1 || true)
    elif python3 -m uv --version >/dev/null 2>&1; then uv_h=$(python3 -m uv pip install --help 2>&1 || true); fi
  fi
  if [ -z "$uv_h" ] || printf "%s" "$uv_h" | grep -q -- "--torch-backend"; then uv_tb="--torch-backend=auto"; fi
  NEXUS_NIGHTLY_WHL_URL=$(python3 - <<'__NEXUS_NIGHTLY_WHL_RESOLVE__'
from html.parser import HTMLParser
import platform, re, sys, urllib.parse, urllib.request

INDEX_URL = "https://wheels.vllm.ai/nightly/vllm/"
HASHES = {}  # 轮子直链 -> 索引页 href 片段给出的 sha256（PEP 503）
SAFE_WHL_RE = re.compile(r"^https://wheels\.vllm\.ai/[A-Za-z0-9._/%+@:~-]+\.whl$")

class _LinkParser(HTMLParser):
    def __init__(self):
        super().__init__()
        self.hrefs = []
    def handle_starttag(self, tag, attrs):
        if tag.lower() == "a":
            self.hrefs.extend(v.strip() for k, v in attrs if k.lower() == "href" and v)

def _norm_arch(m=None):
    m = (m or platform.machine() or "").lower()
    return "x86_64" if m in ("x86_64", "amd64") else ("aarch64" if m in ("aarch64", "arm64") else m)

def _detect_cuda_ver():
    try:
        import torch
        m = re.match(r"(\d+)\.(\d+)", (torch.version.cuda or "").strip())
        if m: return (int(m.group(1)), int(m.group(2)))
    except Exception: pass
    try:
        import subprocess
        out = subprocess.check_output(["nvidia-smi"], stderr=subprocess.DEVNULL, timeout=5, text=True)
        m = re.search(r"CUDA Version:\s*(\d+)\.(\d+)", out)
        if m: return (int(m.group(1)), int(m.group(2)))
    except Exception: pass
    return None

def resolve_nightly_wheel(html_text, index_url=INDEX_URL, arch=None, py_ver=None, cuda_ver=None):
    want_arch = _norm_arch(arch)
    major, minor = py_ver if py_ver else (sys.version_info.major, sys.version_info.minor)
    py_tag, p, best = f"cp{major}{minor}", _LinkParser(), None
    p.feed(html_text or "")
    for idx, href in enumerate(p.hrefs):
        sp = urllib.parse.urlsplit(urllib.parse.urljoin(index_url, href))
        if sp.scheme != "https" or sp.netloc.lower() != "wheels.vllm.ai" or sp.query or ".." in sp.path.split("/"): continue
        clean = urllib.parse.urlunsplit((sp.scheme, sp.netloc, sp.path, "", ""))
        if not SAFE_WHL_RE.fullmatch(clean): continue
        hm = re.fullmatch(r"sha256=([0-9a-fA-F]{64})", sp.fragment or "")
        HASHES[clean] = hm.group(1).lower() if hm else ""
        fname = urllib.parse.unquote(sp.path.rsplit("/", 1)[-1])
        if not re.fullmatch(r"vllm-[A-Za-z0-9._+-]+\.whl", fname): continue
        parts = fname[:-4].split("-") if fname.lower().startswith("vllm-") and fname.lower().endswith(".whl") else []
        if len(parts) < 5: continue
        ver_l, py_t, abi_t, plat_t = parts[1].lower(), parts[-3].lower(), parts[-2].lower(), parts[-1].lower()
        if want_arch and want_arch not in plat_t: continue
        abi_rank, py_tags = 0, py_t.split(".")
        if abi_t == "abi3":
            for pt in py_tags:
                mc = re.fullmatch(r"cp(\d)(\d+)", pt)
                if mc and int(mc.group(1)) == major and int(mc.group(2)) <= minor: abi_rank = 3 if pt == "cp38" else 2; break
        elif py_tag in py_tags and abi_t in (py_tag, "none"): abi_rank = 2
        elif abi_t == "none" and ("py3" in py_tags or py_tag in py_tags): abi_rank = 1
        if abi_rank == 0 or any(x in ver_l for x in ("+cpu", "+rocm", "+xpu")): continue
        vm = re.match(r"(\d+)\.(\d+)\.(\d+)", ver_l)
        ver_t = tuple(int(vm.group(i)) for i in (1, 2, 3)) if vm else (0, 0, 0)
        public_v = ver_l.split("+", 1)[0]
        rest = public_v[vm.end():] if vm else public_v
        pm, dm, postm = re.search(r"(a|b|rc)(\d+)", rest), re.search(r"\.dev(\d+)", rest), re.search(r"\.post(\d+)", rest)
        pre_rank = ({"a": 1, "b": 2, "rc": 3}[pm.group(1)], int(pm.group(2))) if pm else ((5, int(postm.group(1))) if postm else ((0, 0) if dm else (4, 0)))
        dev_rank, cu_rank = ((0, int(dm.group(1))) if dm else (1, 0)), (0, 0, 0)
        if cuda_ver is not None:
            cm = re.search(r"\+cu(\d{2})(\d+)", ver_l)
            if cm:
                c_maj, c_min = int(cm.group(1)), int(cm.group(2))
                if (c_maj, c_min) > cuda_ver: continue
                cu_rank = (2, c_maj, c_min)
            else:
                cu_rank = (1, 0, 0)
        score = (cu_rank, ver_t, pre_rank, dev_rank, abi_rank, idx)
        if best is None or score > best[0]: best = (score, clean)
    return best[1] if best else ""

if __name__ == "__main__":
    try:
        req = urllib.request.Request(INDEX_URL, headers={"User-Agent": "colab-nexus-v2/nightly-resolver"})
        with urllib.request.urlopen(req, timeout=15) as resp:
            url = resolve_nightly_wheel(resp.read(16 * 1024 * 1024).decode("utf-8", "ignore"), INDEX_URL, cuda_ver=_detect_cuda_ver())
        if url: print(url); print(HASHES.get(url, ""))
    except Exception: pass
__NEXUS_NIGHTLY_WHL_RESOLVE__
  ) || true
  NEXUS_NIGHTLY_WHL_SHA=$(printf "%s\n" "$NEXUS_NIGHTLY_WHL_URL" | sed -n 2p | tr -cd '0-9a-f')
  NEXUS_NIGHTLY_WHL_URL=$(printf "%s\n" "$NEXUS_NIGHTLY_WHL_URL" | sed -n 1p)
  case "${NEXUS_NIGHTLY_WHL_URL:-}" in
    https://wheels.vllm.ai/*.whl)
      case "$NEXUS_NIGHTLY_WHL_URL" in *[!A-Za-z0-9._/%+@:~-]*) NEXUS_NIGHTLY_WHL_URL="" ;; esac ;;
    *) NEXUS_NIGHTLY_WHL_URL="" ;;
  esac
  # 夜间版直链强制校验 64 位 sha256 摘要（先下载至私有临时目录并禁止重定向），缺失摘要拒绝直链并回退官方夜间索引。
  local wheel_dir="" wheel_name=""
  trap 'rm -rf -- "${wheel_dir:-}" 2>/dev/null || true' RETURN
  if [ -n "${NEXUS_NIGHTLY_WHL_URL:-}" ]; then
    if [ "${#NEXUS_NIGHTLY_WHL_SHA}" -ne 64 ]; then
      echo "[自动升级] 夜间版轮子缺少 64 位 sha256 校验摘要，拒绝无验签直链并回退官方夜间索引"
      NEXUS_NIGHTLY_WHL_URL=""
    else
      wheel_name=$(python3 -c 'import sys,urllib.parse as p;print(p.unquote(sys.argv[1].rsplit("/",1)[-1]))' "$NEXUS_NIGHTLY_WHL_URL") || return 1
      [[ "$wheel_name" =~ ^vllm-[A-Za-z0-9._+-]+\.whl$ ]] || return 1
      wheel_dir=$(mktemp -d "${NEXUS_RUN_DIR:-/tmp}/whl.XXXXXX") || return 1
      [ -n "$wheel_dir" ] || return 1
      NEXUS_WHL_LOCAL="$wheel_dir/$wheel_name"
      if python3 -c 'import hashlib,sys,time,urllib.parse as p,urllib.request as u
op,req=u.build_opener(type("NoRedirect",(u.HTTPRedirectHandler,),{"redirect_request":lambda *a:None})()),u.Request(sys.argv[1],headers={"User-Agent":"colab-nexus-v2/nightly-dl"})
for t in range(2):
 try:
  h,tot=hashlib.sha256(),0
  with op.open(req,timeout=300) as r, open(sys.argv[2],"wb") as f:
   ok=p.urlsplit(r.geturl()).netloc.lower()=="wheels.vllm.ai"
   for c in iter(lambda:r.read(1<<20),b""):
    tot+=len(c); (sys.exit(1) if tot>(2<<30) else None); h.update(c); f.write(c)
  sys.exit(0 if ok and h.hexdigest()==sys.argv[3] else 1)
 except Exception:
  if t==1: sys.exit(1)
  time.sleep(2)' "$NEXUS_NIGHTLY_WHL_URL" "$NEXUS_WHL_LOCAL" "$NEXUS_NIGHTLY_WHL_SHA"; then
        echo "[自动升级] 夜间版轮子 sha256 校验通过"; NEXUS_NIGHTLY_WHL_URL="$NEXUS_WHL_LOCAL"
      else
        echo "[自动升级] 夜间版轮子下载或 sha256 校验失败，回退官方夜间索引"; rm -rf -- "$wheel_dir"; wheel_dir=""; NEXUS_NIGHTLY_WHL_URL=""
      fi
    fi
  fi
  if [ -n "${NEXUS_NIGHTLY_WHL_URL:-}" ]; then
    echo "[自动升级] 已解析夜间版精确轮子直链：${NEXUS_NIGHTLY_WHL_URL}"
    if ! __nexus_run_uv_pip --prerelease=allow --reinstall-package vllm "$NEXUS_NIGHTLY_WHL_URL" ${uv_tb:+"$uv_tb"} --extra-index-url "$NIGHTLY_URL"; then
      if [ "$had_vllm" -eq 1 ]; then
        echo "[自动升级] uv 直链安装异常，降级使用 pip 强制覆写夜间版轮子（不重装 torch）..."
        python3 -m pip install -q --force-reinstall --no-deps "$NEXUS_NIGHTLY_WHL_URL" || install_rc=$?
      else
        echo "[自动升级] 空白节点 uv 直链安装异常，改用常规 pip 完整安装夜间版轮子..."
        python3 -m pip install -q --pre --extra-index-url "$NIGHTLY_URL" "$NEXUS_NIGHTLY_WHL_URL" || install_rc=$?
      fi
    fi
    if [ -n "$wheel_dir" ]; then rm -rf -- "$wheel_dir"; wheel_dir=""; fi
  else
    echo "[自动升级] 未解析到已验签夜间版直链，回退通过官方夜间索引尝试升级..."
    __nexus_run_uv_pip --prerelease=allow -U vllm ${uv_tb:+"$uv_tb"} --extra-index-url "$NIGHTLY_URL" || install_rc=$?
    if [ "$install_rc" -eq 127 ]; then
      install_rc=0; python3 -m pip install -q --pre -U --extra-index-url "$NIGHTLY_URL" vllm || install_rc=$?
    fi
  fi
  if [ "$install_rc" -eq 0 ] && ! python3 -c "import vllm" >/dev/null 2>&1; then
    echo "[自动升级] 夜间版安装后无法导入 vllm，判定安装失败" >&2
    install_rc=1
  fi
  return "$install_rc"
}
# 阶段 A：[阶段 1/4 安装与加速] 空白新卡极速安装（前沿模型一步直装夜间版防双装）并激活 hf_transfer
NEXUS_T_S1=$(date +%s 2>/dev/null || echo 0)
echo "[阶段 1/4 安装与加速] 正在检测推理引擎与高速权重下载器..."
if ! python3 -c "import vllm" >/dev/null 2>&1; then
  command -v uv >/dev/null 2>&1 || python3 -m pip install -q -U uv || true
  if __nexus_is_frontier_model; then
    echo "[阶段 1/4 安装与加速] 识别到前沿架构模型，跳过正式版一步直装官方夜间版 vLLM + 加速组件..."
    if __nexus_install_nightly_vllm; then NEXUS_NIGHTLY_DONE=1; else NEXUS_NIGHTLY_TRIED=1; echo "[自动升级] 夜间版安装失败，尝试正式版"; __nexus_run_uv_pip -U vllm || python3 -m pip install -q -U vllm; fi
  else
    echo "[极速安装] 检测到全新云卡尚未安装 vLLM，正在通过 uv 多线程加速安装..."
    __nexus_run_uv_pip -U {{INSTALL_PKGS}} || python3 -m pip install -q -U {{INSTALL_PKGS}}
  fi
fi
# 无论节点是否已安装 vLLM，均按需核验并补装配方声明的额外依赖包（保留 vllm[audio] 等可选扩展，夜间版加约束防被 PyPI 稳定版降级）。
NEXUS_EXTRA_CANDS=""; for __p in {{INSTALL_PKGS}}; do case "$__p" in [Vv][Ll][Ll][Mm]|[Vv][Ll][Ll][Mm][=\<\>\!~]*) ;; *) NEXUS_EXTRA_CANDS="$NEXUS_EXTRA_CANDS $__p" ;; esac; done
if [ -n "${NEXUS_EXTRA_CANDS:-}" ]; then
  NEXUS_EXTRA_MISS=$(python3 - $NEXUS_EXTRA_CANDS <<'__NEXUS_VLLM_EXTRA_CHK__'
import importlib.metadata as md, re, sys
miss = []
for pkg in sys.argv[1:]:
    name = re.split(r"[\[<>=!~;\s]", pkg, maxsplit=1)[0]
    if not name or (name.lower() == "vllm" and "[" not in pkg): continue
    if "[" in pkg: miss.append(pkg); continue
    try: inst = md.version(name)
    except Exception: miss.append(pkg); continue
    try:
        from packaging.requirements import Requirement
        spec = Requirement(pkg).specifier
        if spec and not spec.contains(inst, prereleases=True): miss.append(pkg)
    except Exception:
        if "==" in pkg and inst != pkg.split("==", 1)[1]: miss.append(pkg)
print(" ".join(miss))
__NEXUS_VLLM_EXTRA_CHK__
  ) || true
  if [ -n "${NEXUS_EXTRA_MISS:-}" ]; then
    echo "[依赖补齐] 正在按需补装额外依赖：${NEXUS_EXTRA_MISS}"
    NEXUS_VLLM_VER=$(python3 -c 'import importlib.metadata as m; print(m.version("vllm"))' 2>/dev/null || true)
    NEXUS_EXTRA_PIN=""; case "${NEXUS_NIGHTLY_DONE:-0}:${NEXUS_VLLM_VER:-}" in 1:*|*:*dev*|*:*rc*|*:*a[0-9]*|*:*b[0-9]*) NEXUS_EXTRA_PIN="1" ;; esac
    if [ "$NEXUS_EXTRA_PIN" = "1" ] && printf '%s' "$NEXUS_EXTRA_MISS" | grep -qiE '(^|[[:space:]])vllm\['; then
      NEXUS_VC=""; [ -n "$NEXUS_VLLM_VER" ] && NEXUS_VC="$(mktemp "${NEXUS_RUN_DIR:-/tmp}/.vllm_c.XXXXXX")" && printf 'vllm==%s\n' "$NEXUS_VLLM_VER" > "$NEXUS_VC"
      __nexus_run_uv_pip --prerelease=allow --extra-index-url "https://wheels.vllm.ai/nightly" ${NEXUS_VC:+-c "$NEXUS_VC"} $NEXUS_EXTRA_MISS || python3 -m pip install -q --pre --extra-index-url "https://wheels.vllm.ai/nightly" --upgrade-strategy only-if-needed ${NEXUS_VC:+-c "$NEXUS_VC"} $NEXUS_EXTRA_MISS || true
      [ -n "$NEXUS_VC" ] && rm -f -- "$NEXUS_VC" 2>/dev/null || true
    else
      __nexus_run_uv_pip $NEXUS_EXTRA_MISS || python3 -m pip install -q --upgrade-strategy only-if-needed $NEXUS_EXTRA_MISS || true
    fi
  fi
fi
if [ "$NEXUS_REQUIRE_BNB" = "1" ]; then python3 -c "import bitsandbytes" >/dev/null 2>&1 || __nexus_run_uv_pip -U bitsandbytes || python3 -m pip install -q -U bitsandbytes || true; fi
if ! python3 -c "import tiktoken" >/dev/null 2>&1; then echo "[依赖补齐] 检测到缺少 tiktoken，正在自动补装..."; __nexus_run_uv_pip tiktoken || python3 -m pip install -q tiktoken || true; fi
NEXUS_TOK_MISS=$(python3 -c 'import importlib.util as u
def ok(m):
 try: return u.find_spec(m) is not None
 except Exception: return False
print(" ".join(p for p,m in (("sentencepiece","sentencepiece"),("protobuf","google.protobuf"),("blobfile","blobfile")) if not ok(m)))' 2>/dev/null || true)
if [ -n "${NEXUS_TOK_MISS:-}" ]; then echo "[依赖补齐] 检测到缺少分词器基础依赖（${NEXUS_TOK_MISS}），正在自动补装..."; __nexus_run_uv_pip $NEXUS_TOK_MISS || python3 -m pip install -q --upgrade-strategy only-if-needed $NEXUS_TOK_MISS || true; fi
if ! python3 -c "import hf_transfer" >/dev/null 2>&1; then echo "[下载加速] 正在补装 hf_transfer 高并发权重下载器..."; __nexus_run_uv_pip hf_transfer || python3 -m pip install -q hf_transfer || true; fi
if [ -n "${HF_TOKEN:-}${HUGGING_FACE_HUB_TOKEN:-}" ]; then export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-1}"; else export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-0}"; fi
if python3 -c "import hf_transfer" >/dev/null 2>&1; then export HF_HUB_ENABLE_HF_TRANSFER="1"; echo "[下载加速] 已激活 hf_transfer + hf-xet 极速并发下载通道"; else export HF_HUB_ENABLE_HF_TRANSFER="0"; fi
echo "[阶段耗时] 阶段 1/4（安装与加速）完成，用时 $(( $(date +%s 2>/dev/null || echo 0) - NEXUS_T_S1 ))s"
# 阶段 B：[阶段 2/4 架构自检与核函数预热] 架构预检、按需官方夜间版自愈升级与上下文安全钳位
NEXUS_T_S2=$(date +%s 2>/dev/null || echo 0)
echo "[阶段 2/4 架构自检与核函数预热] 正在执行模型架构自检与预编译核函数预热..."
if [ -n "${NEXUS_CHECK_MODEL_ID:-}" ] && python3 -c "import vllm" >/dev/null 2>&1; then
  # 参数 1 传 strict 时（升级后复检），注册表或原生核函数导入失败视为 vLLM 已装坏，返回 12，而不是误判通过。
  __nexus_check_vllm_arch() {
    NEXUS_PREFLIGHT_STRICT="${1:-}" NEXUS_CHECK_MODEL_ID="$NEXUS_CHECK_MODEL_ID" NEXUS_TRUST_REMOTE_CODE="${NEXUS_TRUST_REMOTE_CODE:-0}" python3 - <<'__NEXUS_VLLM_PREFLIGHT__'
import os, sys
model_id = (os.environ.get("NEXUS_CHECK_MODEL_ID") or "").strip()
strict = os.environ.get("NEXUS_PREFLIGHT_STRICT") == "strict"
trust_remote = (os.environ.get("NEXUS_TRUST_REMOTE_CODE") or "0").strip().lower() in {"1", "true", "yes"}
if not model_id: sys.exit(0)
try:
    from vllm.model_executor.models.registry import ModelRegistry
    from vllm.transformers_utils.config import get_config
    if strict:
        import importlib as _il, importlib.util as _iu
        _il.import_module(next((m for m in ("vllm._C_stable_libtorch", "vllm._C") if _iu.find_spec(m) is not None), "vllm._C"))
except Exception as exc:
    if strict:
        print(f"[复检失败] 升级后的 vLLM 无法导入（{type(exc).__name__}: {str(exc)[:200]}），疑似与 torch 版本不匹配或依赖缺失")
        sys.exit(12)
    print(f"[自检提示] 暂未导入 vLLM 架构注册表，按默认启动：{type(exc).__name__}")
    sys.exit(0)
def _is_net_or_auth(e):
    s = (type(e).__name__ + " " + str(e)).lower()
    return any(k in s for k in ("timeout", "connection", "gatedrepo", "401", "403", "404", "429", "502", "503", "504", "ssl"))
def _is_arch_err(e):
    return isinstance(e, KeyError) or any(k in str(e).lower() for k in ("does not recognize this architecture", "not supported", "model_type", "unrecognized model", "unsupported model"))
try:
    cfg = get_config(model_id, trust_remote_code=trust_remote)
except Exception as exc:
    if _is_net_or_auth(exc):
        print(f"[自检警告] 拉取 config.json 遇网络或权限波动，不阻塞启动：{type(exc).__name__}")
        sys.exit(5)
    if "trust_remote_code" in str(exc).lower():
        print("[架构预检] 目标仓库需要执行远端代码，当前默认禁用（请在自定义配方显式开启远端代码信任开关）")
        sys.exit(0)
    if _is_arch_err(exc):
        print(f"[架构预检] 当前 vLLM 暂不识别目标架构：{str(exc)[:200]}")
        sys.exit(10)
    sys.exit(0)
archs = list(getattr(cfg, "architectures", None) or [])
missing = [a for a in archs if a not in set(ModelRegistry.get_supported_archs() or [])]
if not missing:
    print(f"[自检通过] 当前 vLLM 已原生支持架构：{', '.join(archs) or 'default'}")
    sys.exit(0)
print(f"[架构预检] 当前 vLLM 注册表尚未收录架构：{', '.join(missing)}")
sys.exit(11)
__NEXUS_VLLM_PREFLIGHT__
  }
  NEXUS_PREFLIGHT_RC=0
  __nexus_check_vllm_arch || NEXUS_PREFLIGHT_RC=$?
  if [ "$NEXUS_PREFLIGHT_RC" -eq 10 ] || [ "$NEXUS_PREFLIGHT_RC" -eq 11 ]; then
    if [ "${NEXUS_NIGHTLY_DONE:-0}" = "1" ] || [ "${NEXUS_NIGHTLY_TRIED:-0}" = "1" ]; then
      echo "[自动升级] 阶段 1 已尝试夜间版 vLLM，跳过重复安装，直接进入协同复检..."
    else
      echo "[自动升级] 检测到前沿架构未收录，正在直连解析官方夜间版 vLLM 轮子并强制升级..."
      __nexus_print_vllm_versions "升级前"
      NEXUS_NIGHTLY_RC=0
      __nexus_install_nightly_vllm || NEXUS_NIGHTLY_RC=$?
      [ "$NEXUS_NIGHTLY_RC" -eq 0 ] || echo "[自动升级] 夜间版升级失败（退出码=${NEXUS_NIGHTLY_RC}），保留当前引擎继续复检与兼容回退..." >&2
      __nexus_print_vllm_versions "升级后"
    fi
    NEXUS_RECHECK_RC=0
    __nexus_check_vllm_arch strict || NEXUS_RECHECK_RC=$?
    if [ "$NEXUS_RECHECK_RC" -eq 10 ]; then
      echo "[协同自愈] 夜间版 vLLM 已就绪但 transformers 暂不识新 model_type，按 vLLM 依赖约束安全升级 transformers..."
      NEXUS_TF_SPEC=$(python3 -c 'import importlib.metadata as m,re; rs=[r.split(";")[0].strip() for r in (m.requires("vllm") or []) if re.match(r"^transformers(?:[\s<>=!~]|$)",r.strip(),re.I)]; print(rs[0] if rs else "")' 2>/dev/null || true)
      if [ -n "${NEXUS_TF_SPEC:-}" ]; then
        __nexus_run_uv_pip --no-deps -U "$NEXUS_TF_SPEC" || python3 -m pip install -q --no-deps -U "$NEXUS_TF_SPEC" || true
      else
        __nexus_run_uv_pip --no-deps -U transformers || python3 -m pip install -q --no-deps -U transformers || true
      fi
      __nexus_print_vllm_versions "transformers协同升级后"
      NEXUS_RECHECK_RC=0
      __nexus_check_vllm_arch strict || NEXUS_RECHECK_RC=$?
    fi
    if [ "$NEXUS_RECHECK_RC" -eq 12 ]; then
      echo "[启动中止] 升级后的 vLLM 无法正常导入，已停止启动以免拉起必崩进程；请重建运行时或改用正式版配方后重试。"
      exit 1
    fi
    if [ "$NEXUS_RECHECK_RC" -eq 0 ]; then
      NEXUS_VLLM_EXTRA_ARGS=""
      echo "[原生启动] 架构复检已通过，保持 vLLM 原生满血引擎启动（不挂载 transformers 回退参数）"
    elif [ "$NEXUS_RECHECK_RC" -eq 5 ]; then
      NEXUS_VLLM_EXTRA_ARGS=""
      echo "[自检警告] 复检阶段拉取配置遇网络或权限波动，按原生模式继续启动"
    elif python3 -m vllm.entrypoints.openai.api_server --help 2>/dev/null | grep -q -- "--model-impl"; then
      NEXUS_VLLM_EXTRA_ARGS="--model-impl transformers"
      echo "[兼容回退] 最终架构复检仍未收录（退出码=${NEXUS_RECHECK_RC}），已启用 --model-impl transformers 兼容模式"
    fi
  fi
  # 上下文原生上限安全钳位（优先取 text_config 上限，缺失再回退根级，并复用匿名优先拉取策略）
  if [ -n "${NEXUS_VLLM_MAX_LEN:-}" ]; then
    NEXUS_CLAMPED_LEN=$(NEXUS_CHECK_MODEL_ID="$NEXUS_CHECK_MODEL_ID" NEXUS_VLLM_MAX_LEN="$NEXUS_VLLM_MAX_LEN" python3 - <<'__NEXUS_MAX_LEN_CLAMP__'
import json, os, sys
# __NEXUS_HF_RETRY__
model_id = (os.environ.get("NEXUS_CHECK_MODEL_ID") or "").strip()
req_raw = (os.environ.get("NEXUS_VLLM_MAX_LEN") or "").strip()
if not model_id or not req_raw.isdigit(): sys.exit(0)
req_len, native_max = int(req_raw), 0
try:
    from huggingface_hub import hf_hub_download
    cfg_path = hf_fetch(lambda **auth: hf_hub_download(repo_id=model_id, filename="config.json", **auth))
    with open(cfg_path, "r", encoding="utf-8") as f:
        raw = json.loads(f.read(2 * 1024 * 1024))
    tc = raw.get("text_config") if isinstance(raw.get("text_config"), dict) else {}
    for src in (tc, raw):
        for k in ("max_position_embeddings", "n_positions", "seq_length", "model_max_length"):
            v = src.get(k)
            if isinstance(v, int) and 256 <= v <= 16777216: native_max = max(native_max, v)
        if native_max >= 256: break
except Exception:
    native_max = 0
if native_max >= 256 and req_len > native_max:
    sys.stderr.write(f"[上下文自愈] 所选上下文 {req_len} 超过原生上限 {native_max}，自动收敛至 {native_max}\n")
    print(native_max)
__NEXUS_MAX_LEN_CLAMP__
    ) || true
    case "${NEXUS_CLAMPED_LEN:-}" in
      ""|*[!0-9]*) ;;
      *) NEXUS_VLLM_MAX_LEN="$NEXUS_CLAMPED_LEN" ;;
    esac
  fi
fi

NEXUS_VLLM_TOKENIZER_ARGS=() NEXUS_VLLM_TEXT_ONLY="0"
{{TOKENIZER_SETUP}}
# 开启视觉看图且非纯文本兼容模式时，按能力探测禁用无用视频分支（统一标准 JSON，兼容 vLLM 0.7~0.36+），防止显存探测构造假视频帧诱发爆显存
if [ "${NEXUS_VLLM_VISION_MODE:-}" = "on" ] && [ "${NEXUS_VLLM_TEXT_ONLY:-0}" != "1" ]; then
  if python3 -c 'from vllm.engine.arg_utils import EngineArgs as A; import sys; sys.exit(0 if "limit_mm_per_prompt" in getattr(A, "__dataclass_fields__", {}) else 1)' >/dev/null 2>&1 || python3 -m vllm.entrypoints.openai.api_server --help 2>/dev/null | grep -q -- "--limit-mm-per-prompt"; then
    NEXUS_VLLM_TOKENIZER_ARGS+=(--limit-mm-per-prompt '{"video":0}')
    echo "[多模态视觉] 已禁用无用视频输入分支（--limit-mm-per-prompt '{\"video\":0}'），防止启动显存探测构造高分辨率假视频帧诱发爆显存"
  fi
fi
# 阶段 C：旧架构显卡（sm < 8.0，如 T4）自动切换 float16 并拦截不支持的 FP8
NEXUS_GPU_SM_RC=0
python3 - <<'__NEXUS_GPU_CAP_CHECK__' || NEXUS_GPU_SM_RC=$?
{{GPU_CAP_CHECK}}
__NEXUS_GPU_CAP_CHECK__
if [ "$NEXUS_GPU_SM_RC" -eq 21 ]; then exit 21; fi
if [ "$NEXUS_GPU_SM_RC" -eq 20 ]; then
  if [ "${NEXUS_VLLM_SELECTED_QUANT:-}" = "fp8" ]; then echo "[显卡不兼容] 当前旧架构显卡不支持 FP8 量化，请切换 GGUF/AWQ 或换用 L4/A100/G4" >&2; exit 21; fi
  NEXUS_VLLM_DTYPE="float16"
fi
if [ "${NEXUS_VLLM_SELECTED_QUANT:-}" = "bitsandbytes" ] || printf '%s' "${NEXUS_VLLM_QUANT_FLAGS:-}" | grep -qi "bitsandbytes"; then
  if ! python3 -c 'from vllm.model_executor.layers.quantization import QUANTIZATION_METHODS as M; import sys; sys.exit(0 if "bitsandbytes" in M else 1)' 2>/dev/null; then
    if [ "$NEXUS_GPU_SM_RC" -eq 20 ]; then echo "[显卡不兼容] 当前 vLLM 已移除 bitsandbytes 量化且旧架构显卡不支持 FP8，请改选 GGUF/AWQ 或换用 L4/A100/G4" >&2; exit 21; fi
    echo "[量化自愈] 当前 vLLM 版本已移除 bitsandbytes 量化枚举，已自动切换为原生在线 FP8 量化"
    NEXUS_VLLM_QUANT_FLAGS="--quantization"; NEXUS_VLLM_QUANT_FLAGS="$NEXUS_VLLM_QUANT_FLAGS fp8"; NEXUS_VLLM_SELECTED_QUANT="fp8"; NEXUS_REQUIRE_BNB="0"
  fi
fi

{{VLLM_FA_PROBE}}
echo "[阶段耗时] 阶段 2/4（架构自检与核函数预热）完成，用时 $(( $(date +%s 2>/dev/null || echo 0) - NEXUS_T_S2 ))s"
# 阶段 E：思考/工具解析器、前缀缓存、键值缓存与 MTP 投机解码动态探测（隔离标准输出防导入日志污染）
NEXUS_VLLM_SPEC_ARGS=()
if [ -n "${NEXUS_CHECK_MODEL_ID:-}" ] && python3 -c "import vllm" >/dev/null 2>&1; then
  NEXUS_PARSER_OUT="${NEXUS_RUN_DIR}/nexus_vllm_parser_${NEXUS_VLLM_PORT}.args"
  NEXUS_SPEC_OUT="${NEXUS_RUN_DIR}/nexus_vllm_spec_${NEXUS_VLLM_PORT}.json"
  rm -f "$NEXUS_PARSER_OUT" "$NEXUS_SPEC_OUT"
  NEXUS_CHECK_MODEL_ID="$NEXUS_CHECK_MODEL_ID" NEXUS_VLLM_EXTRA_ARGS="${NEXUS_VLLM_EXTRA_ARGS:-}" NEXUS_VLLM_TOOL_PARSER="${NEXUS_VLLM_TOOL_PARSER:-}" NEXUS_VLLM_REASONING_PARSER="${NEXUS_VLLM_REASONING_PARSER:-}" NEXUS_VLLM_CHAT_TEMPLATE="${NEXUS_QWEN4_DIR:+${NEXUS_QWEN4_DIR}/chat_template.jinja}" NEXUS_VLLM_PARSER_OUT="$NEXUS_PARSER_OUT" NEXUS_VLLM_SPEC_OUT="$NEXUS_SPEC_OUT" python3 - <<'__NEXUS_VLLM_PARSER_PROBE__' || true
{{PARSER_PROBE}}
__NEXUS_VLLM_PARSER_PROBE__
  if [ -f "$NEXUS_PARSER_OUT" ] && [ ! -L "$NEXUS_PARSER_OUT" ]; then
    IFS= read -r NEXUS_VLLM_PARSER_ARGS < "$NEXUS_PARSER_OUT" || true; rm -f "$NEXUS_PARSER_OUT"
  fi
  if [ -f "$NEXUS_SPEC_OUT" ] && [ ! -L "$NEXUS_SPEC_OUT" ]; then
    IFS= read -r NEXUS_VLLM_SPEC_JSON < "$NEXUS_SPEC_OUT" || true; rm -f "$NEXUS_SPEC_OUT"
    _nexus_spec_re='^\{"method":"mtp","num_speculative_tokens":[1-8]\}$|^\{"method":"dflash","model":"meta-models/Muse-Glimmer-1\.5-30B(-NVFP4)?-assistant","num_speculative_tokens":([1-9]|1[0-6])\}$'
    if [[ "${NEXUS_VLLM_SPEC_JSON:-}" =~ $_nexus_spec_re ]]; then NEXUS_VLLM_SPEC_ARGS=(--speculative-config "$NEXUS_VLLM_SPEC_JSON"); fi
  fi
fi
case "${NEXUS_VLLM_PARSER_ARGS:-}" in *[!A-Za-z0-9_.[:blank:]-]*) NEXUS_VLLM_PARSER_ARGS="" ;; esac
[ -n "${NEXUS_VLLM_PARSER_ARGS:-}" ] && echo "[解析器探测] 最终生效附加参数：${NEXUS_VLLM_PARSER_ARGS}" || true
[ "${#NEXUS_VLLM_SPEC_ARGS[@]}" -gt 0 ] && echo "[投机解码] 最终生效参数：${NEXUS_VLLM_SPEC_ARGS[*]}" || true
NEXUS_VLLM_TRUST_ARGS="{{TRUST_REMOTE_CODE_FLAG}}"
NEXUS_VLLM_MEM_UTIL_ARGS=""
if [ -n "${NEXUS_VLLM_GPU_MEM_UTIL:-}" ]; then
  if [[ "$NEXUS_VLLM_GPU_MEM_UTIL" =~ ^0\.[0-9]{1,4}$ ]] && awk -v v="$NEXUS_VLLM_GPU_MEM_UTIL" 'BEGIN{exit !(v+0>0.05 && v+0<=0.99)}'; then
    NEXUS_VLLM_MEM_UTIL_ARGS="--gpu-memory-utilization $NEXUS_VLLM_GPU_MEM_UTIL"
  fi
elif [[ "${NEXUS_VLLM_AUTO_MEM_UTIL:-}" =~ ^0\.[0-9]{1,4}$ ]] && awk -v v="$NEXUS_VLLM_AUTO_MEM_UTIL" 'BEGIN{exit !(v+0>0.05 && v+0<=0.99)}'; then
  if python3 - <<'__NEXUS_VLLM_EXT_KV_PROBE__' >/dev/null 2>&1
import importlib.util as iu, sys
try:
    if iu.find_spec("vllm.v1.worker.extensible_kv_cache") is not None: sys.exit(0)
except Exception: pass
try:
    from vllm.engine.arg_utils import EngineArgs
    f = getattr(EngineArgs, "__dataclass_fields__", {}).get("gpu_memory_utilization")
    if f is not None and f.default is None: sys.exit(0)
except Exception: pass
sys.exit(1)
__NEXUS_VLLM_EXT_KV_PROBE__
  then
    echo "[显存调优] 检测到当前 vLLM 支持动态可扩展键值缓存（extensible_kv_cache），跳过 ${NEXUS_VLLM_AUTO_MEM_UTIL} 人工封顶以满额保留额外 2~3 GiB 空闲显存"
  else
    NEXUS_VLLM_MEM_UTIL_ARGS="--gpu-memory-utilization $NEXUS_VLLM_AUTO_MEM_UTIL"
    echo "[显存调优] 当前为旧版静态显存池 vLLM，已自动下发 --gpu-memory-utilization ${NEXUS_VLLM_AUTO_MEM_UTIL} 兜底防爆池"
  fi
fi
# 阶段 F：[阶段 3/4 启动引擎拉取权重与加载显存] 在后台 runner 中直接 exec 启动 vLLM OpenAI 兼容服务端
echo "[阶段 3/4 启动引擎拉取权重与加载显存] 引擎准备完成，用时 $(( $(date +%s 2>/dev/null || echo 0) - NEXUS_T_ALL ))s，正在启动 vLLM 服务..."
python3 -u - "$$" <<'__NEXUS_WEIGHT_PROGRESS__' 2>/dev/null &
{{WEIGHT_PROGRESS}}
__NEXUS_WEIGHT_PROGRESS__
exec python3 -m vllm.entrypoints.openai.api_server --model "$NEXUS_CHECK_MODEL_ID" "${NEXUS_VLLM_TOKENIZER_ARGS[@]}" --host 127.0.0.1 --port "$NEXUS_VLLM_PORT" --max-model-len "${NEXUS_VLLM_MAX_LEN:-16384}" --dtype "${NEXUS_VLLM_DTYPE:-bfloat16}" ${NEXUS_VLLM_TRUST_ARGS:-} ${NEXUS_VLLM_QUANT_FLAGS:-} ${NEXUS_VLLM_MEM_UTIL_ARGS:-} ${NEXUS_VLLM_EXTRA_ARGS:-} ${NEXUS_VLLM_MM_ATTN_ARGS:-} ${NEXUS_VLLM_ATTN_ARGS:-} ${NEXUS_VLLM_PARSER_ARGS:-} "${NEXUS_VLLM_SPEC_ARGS[@]}"
__NEXUS_VLLM_RUNNER__
chmod 700 "$RUNNER_TMP" && mv -f "$RUNNER_TMP" "$RUNNER_SCRIPT" && RUNNER_TMP=""
trap - EXIT
[ -L "$LOG_FILE" ] && rm -f "$LOG_FILE"
nohup bash "$RUNNER_SCRIPT" > "$LOG_FILE" 2>&1 &
sleep 2
tail -n 25 "$LOG_FILE" 2>/dev/null || true
