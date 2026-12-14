#!/usr/bin/env bash
# 星穹算力台二代：平台级 vLLM 高速下载、架构自检、上下文安全钳位、PTX 自愈与动态解析器探测启动脚本
set -e
set -f
umask 077
export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"
export HF_XET_HIGH_PERFORMANCE="1"
export HF_HUB_DOWNLOAD_TIMEOUT="60"
# 动态释放 FlashInfer/CUDA 核函数编译并发（>=32GiB 内存取 min(nproc,12)，低内存保守取 4）
if [ -z "${MAX_JOBS:-}" ]; then
  _nexus_mem_kb=$(awk '/^MemTotal:/ {print $2; exit}' /proc/meminfo 2>/dev/null || echo 0)
  _nexus_cpus=$(nproc 2>/dev/null || echo 4)
  if [ "${_nexus_mem_kb:-0}" -ge 33554432 ] 2>/dev/null; then [ "${_nexus_cpus:-4}" -gt 12 ] && MAX_JOBS=12 || MAX_JOBS="${_nexus_cpus:-4}"; else MAX_JOBS=4; fi
fi
export MAX_JOBS FLASHINFER_NVCC_THREADS="${FLASHINFER_NVCC_THREADS:-2}" VLLM_ENGINE_READY_TIMEOUT_S="${VLLM_ENGINE_READY_TIMEOUT_S:-1800}"

export NEXUS_CHECK_MODEL_ID="{{MODEL_ID}}"
export NEXUS_VLLM_PORT="{{PORT}}"
export NEXUS_VLLM_MAX_LEN="{{MAX_MODEL_LEN}}"
export NEXUS_VLLM_SELECTED_QUANT="{{SELECTED_QUANT}}"
export NEXUS_VLLM_QUANT_FLAGS="{{QUANT_FLAGS}}"
export NEXUS_REQUIRE_BNB="{{REQUIRE_BNB}}"
export NEXUS_TRUST_REMOTE_CODE="{{TRUST_REMOTE_CODE}}"
NEXUS_HF_ENDPOINT="{{HF_ENDPOINT}}"
NEXUS_HF_TOKEN="{{HF_TOKEN}}"
[ -n "${NEXUS_HF_ENDPOINT:-}" ] && export HF_ENDPOINT="$NEXUS_HF_ENDPOINT"
export NEXUS_HF_AUTH=0
if [ -n "${NEXUS_HF_TOKEN:-}" ]; then export HF_TOKEN="$NEXUS_HF_TOKEN" HUGGING_FACE_HUB_TOKEN="$NEXUS_HF_TOKEN" NEXUS_HF_AUTH=1; fi
# 将重型安装、预检与启动并入用户私有 0700 目录下的后台 runner（拆清有效 HOME 与 /tmp 回退分支，绝不对 /tmp 或 / 执行 chmod）
_nh="${HOME:-}"; while [ "$_nh" != "/" ] && [ "${_nh%/}" != "$_nh" ]; do _nh="${_nh%/}"; done
if [ -n "${NEXUS_RUN_DIR:-}" ]; then
  _nr="$NEXUS_RUN_DIR"; while [ "$_nr" != "/" ] && [ "${_nr%/}" != "$_nr" ]; do _nr="${_nr%/}"; done
  case "$_nr" in ""|/|/tmp) echo "[安全拦截] 私有运行目录路径非法" >&2; exit 1 ;; esac
  [ ! -L "$NEXUS_RUN_DIR" ] || { echo "[安全拦截] 私有运行目录存在符号链接" >&2; exit 1; }; mkdir -p "$NEXUS_RUN_DIR" && [ -d "$NEXUS_RUN_DIR" ] && [ ! -L "$NEXUS_RUN_DIR" ] && [ -O "$NEXUS_RUN_DIR" ] && chmod 700 "$NEXUS_RUN_DIR" || { echo "[安全拦截] 私有运行目录属主异常" >&2; exit 1; }
elif [ -n "$_nh" ] && [ "$_nh" != "/" ] && [ "$_nh" != "/tmp" ] && [ ! -L "$_nh" ] && [ -d "$_nh" ]; then
  NEXUS_RUN_DIR="$_nh/.cache/colab-nexus/run"; for _nd in "$_nh/.cache" "$_nh/.cache/colab-nexus" "$NEXUS_RUN_DIR"; do [ ! -L "$_nd" ] || { echo "[安全拦截] 私有运行目录存在符号链接" >&2; exit 1; }; [ -e "$_nd" ] || mkdir -m 700 "$_nd" 2>/dev/null || true; [ -d "$_nd" ] && [ ! -L "$_nd" ] && [ -O "$_nd" ] || { echo "[安全拦截] 私有运行目录属主异常" >&2; exit 1; }; done; chmod 700 "$_nh/.cache/colab-nexus" "$NEXUS_RUN_DIR"
else
  NEXUS_RUN_DIR="/tmp/colab-nexus-run-$(id -u)"; [ ! -L "$NEXUS_RUN_DIR" ] || { echo "[安全拦截] 私有运行目录存在符号链接" >&2; exit 1; }; [ -e "$NEXUS_RUN_DIR" ] || mkdir -m 700 "$NEXUS_RUN_DIR" 2>/dev/null || true; [ -d "$NEXUS_RUN_DIR" ] && [ ! -L "$NEXUS_RUN_DIR" ] && [ -O "$NEXUS_RUN_DIR" ] && chmod 700 "$NEXUS_RUN_DIR" || { echo "[安全拦截] 私有运行目录属主异常" >&2; exit 1; }
fi; export NEXUS_RUN_DIR
RUNNER_SCRIPT="${NEXUS_RUN_DIR}/nexus_vllm_runner_${NEXUS_VLLM_PORT}.sh"
LOG_FILE="${NEXUS_RUN_DIR}/nexus_vllm_${NEXUS_VLLM_PORT}.log"
export NEXUS_VLLM_LOG_FILE="$LOG_FILE"
rm -f "$RUNNER_SCRIPT"
cat <<'__NEXUS_VLLM_RUNNER__' > "$RUNNER_SCRIPT"
#!/usr/bin/env bash
set -e; set -f; umask 077
echo "$$" > "${NEXUS_RUN_DIR}/nexus_port_${NEXUS_VLLM_PORT}.pid" 2>/dev/null || true
export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"
NEXUS_T_ALL=$(date +%s 2>/dev/null || echo 0)
NEXUS_VLLM_EXTRA_ARGS="" NEXUS_VLLM_DTYPE="bfloat16" NEXUS_VLLM_MM_ATTN_ARGS="" NEXUS_VLLM_ATTN_ARGS="" NEXUS_VLLM_PARSER_ARGS=""

__nexus_print_vllm_versions() {
  python3 -c 'import importlib.metadata as m, sys
def _v(p):
    try: return m.version(p)
    except Exception: return "未安装"
print("[版本快照] %s：vllm=%s, transformers=%s" % (sys.argv[1], _v("vllm"), _v("transformers")))' "$1" 2>/dev/null || true
}
__nexus_run_uv_pip() {
  if command -v uv >/dev/null 2>&1; then
    uv pip install --system "$@"
  elif python3 -m uv --version >/dev/null 2>&1; then
    python3 -m uv pip install --system "$@"
  else
    return 127
  fi
}
__nexus_is_frontier_model() {
  printf "%s" "${NEXUS_CHECK_MODEL_ID:-}" | grep -qiE '(qwen[-_]?4|qwen[-_]?3\.8|step[-_]?5)'
}
__nexus_install_nightly_vllm() {
  command -v uv >/dev/null 2>&1 || python3 -m pip install -q -U uv || true
  local NIGHTLY_URL="https://wheels.vllm.ai/nightly" NEXUS_WHL_LOCAL="" install_rc=0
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

def resolve_nightly_wheel(html_text, index_url=INDEX_URL, arch=None, py_ver=None):
    want_arch = _norm_arch(arch)
    major, minor = py_ver if py_ver else (sys.version_info.major, sys.version_info.minor)
    py_tag = f"cp{major}{minor}"
    p = _LinkParser()
    p.feed(html_text or "")
    best = None
    for idx, href in enumerate(p.hrefs):
        sp = urllib.parse.urlsplit(urllib.parse.urljoin(index_url, href))
        if sp.scheme != "https" or sp.netloc.lower() != "wheels.vllm.ai" or sp.query or ".." in sp.path.split("/"):
            continue
        clean = urllib.parse.urlunsplit((sp.scheme, sp.netloc, sp.path, "", ""))
        if not SAFE_WHL_RE.fullmatch(clean):
            continue
        hm = re.fullmatch(r"sha256=([0-9a-fA-F]{64})", sp.fragment or "")
        HASHES[clean] = hm.group(1).lower() if hm else ""
        fname = urllib.parse.unquote(sp.path.rsplit("/", 1)[-1])
        parts = fname[:-4].split("-") if fname.lower().startswith("vllm-") and fname.lower().endswith(".whl") else []
        if len(parts) < 5:
            continue
        ver_l, py_t, abi_t, plat_t = parts[1].lower(), parts[-3].lower(), parts[-2].lower(), parts[-1].lower()
        if want_arch and want_arch not in plat_t:
            continue
        abi_rank, py_tags = 0, py_t.split(".")
        if abi_t == "abi3":
            for pt in py_tags:
                mc = re.fullmatch(r"cp(\d)(\d+)", pt)
                if mc and int(mc.group(1)) == major and int(mc.group(2)) <= minor:
                    abi_rank = 3 if pt == "cp38" else 2
                    break
        elif py_tag in py_tags and abi_t in (py_tag, "none"):
            abi_rank = 2
        elif abi_t == "none" and ("py3" in py_tags or py_tag in py_tags):
            abi_rank = 1
        if abi_rank == 0:
            continue
        # CPU/ROCm/XPU 构建在 GPU 卡上不可用，直接排除而不仅是降权（索引里只剩这类包时宁可回退官方索引）。
        if any(x in ver_l for x in ("+cpu", "+rocm", "+xpu")):
            continue
        vm = re.match(r"(\d+)\.(\d+)\.(\d+)", ver_l)
        ver_t = tuple(int(vm.group(i)) for i in (1, 2, 3)) if vm else (0, 0, 0)
        dm = re.search(r"\.dev(\d+)", ver_l)
        # 同一 X.Y.Z 下正式版 > rc/dev 预发布版：正式版（无 rc/dev 标记）排序值取最大。
        public_v = ver_l.split("+", 1)[0]
        pre = bool(dm) or bool(re.search(r"(rc|a|b)\d+", public_v[len(vm.group(0)):] if vm else public_v))
        dev_rank = int(dm.group(1)) if dm else (-1 if pre else 10**9)
        score = (abi_rank, ver_t, dev_rank, idx)
        if best is None or score > best[0]:
            best = (score, clean)
    return best[1] if best else ""

if __name__ == "__main__":
    try:
        req = urllib.request.Request(INDEX_URL, headers={"User-Agent": "colab-nexus-v2/nightly-resolver"})
        with urllib.request.urlopen(req, timeout=15) as resp:
            url = resolve_nightly_wheel(resp.read(2 * 1024 * 1024).decode("utf-8", "ignore"), INDEX_URL)
        if url:
            print(url)
            print(HASHES.get(url, ""))
    except Exception:
        pass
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
  if [ -n "${NEXUS_NIGHTLY_WHL_URL:-}" ]; then
    if [ "${#NEXUS_NIGHTLY_WHL_SHA}" -ne 64 ]; then
      echo "[自动升级] 夜间版轮子缺少 64 位 sha256 校验摘要，拒绝无验签直链并回退官方夜间索引"
      NEXUS_NIGHTLY_WHL_URL=""
    else
      NEXUS_WHL_LOCAL="$(mktemp -d "${NEXUS_RUN_DIR:-/tmp}/whl.XXXXXX")/$(python3 -c 'import sys,urllib.parse as p;print(p.unquote(sys.argv[1].rsplit("/",1)[-1]))' "$NEXUS_NIGHTLY_WHL_URL")"
      if python3 -c 'import hashlib,sys,urllib.parse as p,urllib.request as u;h=hashlib.sha256();r=u.build_opener(type("NoRedirect",(u.HTTPRedirectHandler,),{"redirect_request":lambda *a:None})()).open(sys.argv[1],timeout=300);f=open(sys.argv[2],"wb");ok=p.urlsplit(r.geturl()).netloc.lower()=="wheels.vllm.ai";[(h.update(c),f.write(c)) for c in iter(lambda:r.read(1<<20),b"")];f.close();sys.exit(0 if ok and h.hexdigest()==sys.argv[3] else 1)' "$NEXUS_NIGHTLY_WHL_URL" "$NEXUS_WHL_LOCAL" "$NEXUS_NIGHTLY_WHL_SHA"; then
        echo "[自动升级] 夜间版轮子 sha256 校验通过"; NEXUS_NIGHTLY_WHL_URL="$NEXUS_WHL_LOCAL"
      else
        echo "[自动升级] 夜间版轮子下载或 sha256 校验失败，回退官方夜间索引"; rm -rf "${NEXUS_WHL_LOCAL%/*}"; NEXUS_NIGHTLY_WHL_URL=""
      fi
    fi
  fi
  if [ -n "${NEXUS_NIGHTLY_WHL_URL:-}" ]; then
    echo "[自动升级] 已解析夜间版精确轮子直链：${NEXUS_NIGHTLY_WHL_URL}"
    if ! __nexus_run_uv_pip --prerelease=allow --reinstall-package vllm "$NEXUS_NIGHTLY_WHL_URL" --torch-backend=auto --extra-index-url "$NIGHTLY_URL"; then
      echo "[自动升级] uv 直链安装异常，降级使用 pip 强制覆写夜间版轮子（不重装 torch）..."
      python3 -m pip install -q --force-reinstall --no-deps "$NEXUS_NIGHTLY_WHL_URL" || install_rc=$?
    fi
    if [ -n "$NEXUS_WHL_LOCAL" ]; then rm -rf "${NEXUS_WHL_LOCAL%/*}"; fi
    return "$install_rc"
  else
    echo "[自动升级] 未解析到已验签夜间版直链，回退通过官方夜间索引尝试升级..."
    __nexus_run_uv_pip --prerelease=allow -U vllm --torch-backend=auto --extra-index-url "$NIGHTLY_URL"
  fi
}
# 阶段 A：[阶段 1/4 安装与加速] 空白新卡极速安装（前沿模型一步直装夜间版防双装）并激活 hf_transfer
NEXUS_T_S1=$(date +%s 2>/dev/null || echo 0)
echo "[阶段 1/4 安装与加速] 正在检测推理引擎与高速权重下载器..."
if ! python3 -c "import vllm" >/dev/null 2>&1; then
  command -v uv >/dev/null 2>&1 || python3 -m pip install -q -U uv || true
  if __nexus_is_frontier_model; then
    echo "[阶段 1/4 安装与加速] 识别到前沿架构模型，跳过正式版一步直装官方夜间版 vLLM + 加速组件..."
    if __nexus_install_nightly_vllm; then NEXUS_NIGHTLY_DONE=1; else echo "[自动升级] 夜间版安装失败，尝试正式版"; __nexus_run_uv_pip -U vllm; fi
    # 自定义配方在 vllm 之外声明的依赖不能因走夜间版分支被跳过。
    NEXUS_EXTRA_PKGS=""; for __p in {{INSTALL_PKGS}}; do case "$__p" in vllm|vllm[=\<\>\!~\[]*) ;; *) NEXUS_EXTRA_PKGS="$NEXUS_EXTRA_PKGS $__p" ;; esac; done
    [ -z "$NEXUS_EXTRA_PKGS" ] || __nexus_run_uv_pip -U $NEXUS_EXTRA_PKGS || python3 -m pip install -q -U $NEXUS_EXTRA_PKGS || true
  else
    echo "[极速安装] 检测到全新云卡尚未安装 vLLM，正在通过 uv 多线程加速安装..."
    __nexus_run_uv_pip -U {{INSTALL_PKGS}} || python3 -m pip install -q -U {{INSTALL_PKGS}}
  fi
fi
if [ "$NEXUS_REQUIRE_BNB" = "1" ]; then
  python3 -c "import bitsandbytes" >/dev/null 2>&1 || __nexus_run_uv_pip -U bitsandbytes || python3 -m pip install -q -U bitsandbytes || true
fi
if ! python3 -c "import hf_transfer" >/dev/null 2>&1; then
  echo "[下载加速] 正在补装 hf_transfer 高并发权重下载器..."
  __nexus_run_uv_pip hf_transfer || python3 -m pip install -q hf_transfer || true
fi
export HF_XET_HIGH_PERFORMANCE="1"
if python3 -c "import hf_transfer" >/dev/null 2>&1; then
  export HF_HUB_ENABLE_HF_TRANSFER="1"
  echo "[下载加速] 已激活 hf_transfer + hf-xet 极速并发下载通道"
else
  export HF_HUB_ENABLE_HF_TRANSFER="0"
fi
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
        import vllm._C  # noqa: F401  校验 --no-deps 降级安装后 torch ABI 是否匹配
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
        sys.exit(0)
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
    if [ "${NEXUS_NIGHTLY_DONE:-0}" = "1" ]; then
      echo "[自动升级] 阶段 1 已直装夜间版 vLLM，跳过重复安装，直接进入协同复检..."
    else
      echo "[自动升级] 检测到前沿架构未收录，正在直连解析官方夜间版 vLLM 轮子并强制升级..."
      __nexus_print_vllm_versions "升级前"
      __nexus_install_nightly_vllm
      __nexus_print_vllm_versions "升级后"
    fi
    if ! python3 -c "import tiktoken" >/dev/null 2>&1; then
      echo "[依赖补齐] 检测到缺少 tiktoken（部分原生分词器需要），正在自动补装..."
      __nexus_run_uv_pip tiktoken || python3 -m pip install -q tiktoken || true
    fi
    NEXUS_RECHECK_RC=0
    __nexus_check_vllm_arch strict || NEXUS_RECHECK_RC=$?
    if [ "$NEXUS_RECHECK_RC" -eq 10 ]; then
      echo "[协同自愈] 夜间版 vLLM 已就绪但 transformers 暂不识新 model_type，正在安全升级 transformers..."
      __nexus_run_uv_pip --no-deps -U transformers || python3 -m pip install -q --no-deps -U transformers || true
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
    elif python3 -m vllm.entrypoints.openai.api_server --help 2>/dev/null | grep -q -- "--model-impl"; then
      NEXUS_VLLM_EXTRA_ARGS="--model-impl transformers"
      echo "[兼容回退] 最终架构复检仍未收录（退出码=${NEXUS_RECHECK_RC}），已启用 --model-impl transformers 兼容模式"
    fi
  fi

  # 上下文原生上限安全钳位
  if [ -n "${NEXUS_VLLM_MAX_LEN:-}" ]; then
    NEXUS_CLAMPED_LEN=$(NEXUS_CHECK_MODEL_ID="$NEXUS_CHECK_MODEL_ID" NEXUS_VLLM_MAX_LEN="$NEXUS_VLLM_MAX_LEN" python3 - <<'__NEXUS_MAX_LEN_CLAMP__'
import json, os, sys
model_id = (os.environ.get("NEXUS_CHECK_MODEL_ID") or "").strip()
req_raw = (os.environ.get("NEXUS_VLLM_MAX_LEN") or "").strip()
if not model_id or not req_raw.isdigit():
    sys.exit(0)
req_len = int(req_raw)
native_max = 0
try:
    from huggingface_hub import hf_hub_download
    cfg_path = hf_hub_download(repo_id=model_id, filename="config.json")
    raw = json.loads(open(cfg_path, "r", encoding="utf-8").read())
    tc = raw.get("text_config") if isinstance(raw.get("text_config"), dict) else {}
    for src in (raw, tc):
        for k in ("max_position_embeddings", "n_positions", "seq_length", "model_max_length"):
            v = src.get(k)
            if isinstance(v, int) and 256 <= v <= 16777216:
                native_max = max(native_max, v)
except Exception:
    native_max = 0
if native_max >= 256 and req_len > native_max:
    sys.stderr.write(f"[上下文自愈] 所选上下文 {req_len} 超过原生上限 {native_max}，自动收敛至 {native_max}\n")
    print(native_max)
__NEXUS_MAX_LEN_CLAMP__
    )
    case "${NEXUS_CLAMPED_LEN:-}" in
      ""|*[!0-9]*) ;;
      *) NEXUS_VLLM_MAX_LEN="$NEXUS_CLAMPED_LEN" ;;
    esac
  fi
fi

NEXUS_VLLM_TOKENIZER_ARGS=()
{{TOKENIZER_SETUP}}
# 阶段 C：旧架构显卡（sm < 8.0，如 T4）自动切换 float16 并拦截不支持的 FP8
NEXUS_GPU_SM_RC=0
python3 - <<'__NEXUS_GPU_CAP_CHECK__' || NEXUS_GPU_SM_RC=$?
{{GPU_CAP_CHECK}}
__NEXUS_GPU_CAP_CHECK__
if [ "$NEXUS_GPU_SM_RC" -eq 21 ]; then exit 21; fi
if [ "$NEXUS_GPU_SM_RC" -eq 20 ]; then
  if [ "${NEXUS_VLLM_SELECTED_QUANT:-}" = "fp8" ]; then
    echo "[显卡不兼容] 当前旧架构显卡不支持 FP8 量化，请切换 bitsandbytes / GGUF 或换用 L4/A100/G4" >&2
    exit 21
  fi
  NEXUS_VLLM_DTYPE="float16"
fi

# 阶段 D：FlashAttention2 核函数真机 PTX 自检 + FlashInfer 官方预编译 CUBIN 核函数预拉取
if python3 -c "import vllm" >/dev/null 2>&1; then
  NEXUS_FA_PROBE_RC=0
  python3 - <<'__NEXUS_VLLM_FA_PROBE__' || NEXUS_FA_PROBE_RC=$?
import sys
try:
    import torch
    if not torch.cuda.is_available(): sys.exit(0)
    major, _ = torch.cuda.get_device_capability(0)
    dt = torch.bfloat16 if major >= 8 else torch.float16
    from vllm.vllm_flash_attn import flash_attn_varlen_func
    q, k, v = [torch.randn(16, 4, 64, device="cuda", dtype=dt) for _ in range(3)]
    cu = torch.tensor([0, 16], device="cuda", dtype=torch.int32)
    flash_attn_varlen_func(q, k, v, max_seqlen_q=16, cu_seqlens_q=cu, max_seqlen_k=16, cu_seqlens_k=cu, fa_version=2)
    torch.cuda.synchronize()
except Exception as exc:
    if any(k in str(exc).lower() for k in ("unsupported toolchain", "unsupportedptxversion", "no kernel image", "ptx")):
        sys.exit(30)
sys.exit(0)
__NEXUS_VLLM_FA_PROBE__
  if [ "$NEXUS_FA_PROBE_RC" -eq 30 ]; then
    NEXUS_VLLM_HELP=$(python3 -m vllm.entrypoints.openai.api_server --help 2>/dev/null || true)
    printf "%s" "$NEXUS_VLLM_HELP" | grep -q -- "--mm-encoder-attn-backend" && NEXUS_VLLM_MM_ATTN_ARGS="--mm-encoder-attn-backend TORCH_SDPA" || true
    printf "%s" "$NEXUS_VLLM_HELP" | grep -q -- "--attention-backend" && NEXUS_VLLM_ATTN_ARGS="--attention-backend TRITON_ATTN" || true
    echo "[CUDA核自愈] 已自动切换兼容注意力后端：${NEXUS_VLLM_MM_ATTN_ARGS} ${NEXUS_VLLM_ATTN_ARGS}"
  fi
  if command -v flashinfer >/dev/null 2>&1; then
    echo "[核函数预热] 检测到 flashinfer，正在预拉取官方预编译 CUBIN 核函数（跳过漫长现场编译）..."
    if command -v timeout >/dev/null 2>&1; then timeout 120 flashinfer download-kernels || true; else flashinfer download-kernels || true; fi
  fi
fi
echo "[阶段耗时] 阶段 2/4（架构自检与核函数预热）完成，用时 $(( $(date +%s 2>/dev/null || echo 0) - NEXUS_T_S2 ))s"

# 阶段 E：思考/工具解析器、前缀缓存与 --disable-flashinfer-autotune 动态探测
if [ -n "${NEXUS_CHECK_MODEL_ID:-}" ] && python3 -c "import vllm" >/dev/null 2>&1; then
  NEXUS_VLLM_PARSER_ARGS=$(NEXUS_CHECK_MODEL_ID="$NEXUS_CHECK_MODEL_ID" NEXUS_VLLM_EXTRA_ARGS="${NEXUS_VLLM_EXTRA_ARGS:-}" python3 - <<'__NEXUS_VLLM_PARSER_PROBE__'
import os, re, subprocess, sys
model_id = (os.environ.get("NEXUS_CHECK_MODEL_ID") or "").strip()
extra_args = (os.environ.get("NEXUS_VLLM_EXTRA_ARGS") or "").strip()
low = model_id.lower()
r_cands, t_cands, want_prefix = (), (), False
if "deepseek" in low:
    r_cands = ("deepseek_r1", "deepseek_v41", "deepseek_v4") if "r1" in low else ("deepseek_v41", "deepseek_v4", "deepseek_r1")
    t_cands, want_prefix = ("deepseek_v41", "deepseek_v4", "deepseek_v3"), True
elif re.search(r"qwen[-_]?4(?:\.[0-9]+)?(?:\b|[^0-9])", low):
    r_cands, t_cands, want_prefix = ("qwen4", "qwen3"), ("qwen4", "qwen3_coder", "hermes"), True
elif re.search(r"qwen[-_]?3(?:\.[0-9]+)?(?:\b|[^0-9])", low) or "qwq" in low:
    r_cands, t_cands, want_prefix = ("qwen3", "deepseek_r1"), ("qwen3_coder", "hermes"), True
elif re.search(r"gemma[-_]?4(?:\b|[^0-9])", low):
    r_cands, t_cands, want_prefix = ("gemma4",), ("gemma4", "hermes"), True
elif re.search(r"glm[-_]?4(?:\.[0-9]+)?(?:\b|[^0-9])", low):
    r_cands, t_cands, want_prefix = ("glm45", "glm4", "deepseek_r1"), ("glm45", "glm47", "glm4", "hermes"), True
elif "minimax" in low:
    r_cands, t_cands, want_prefix = ("minimax_m3", "minimax_m2", "deepseek_r1"), ("minimax_m3", "minimax_m2", "hermes"), True
elif "kimi" in low:
    r_cands, t_cands, want_prefix = ("kimi_k3", "kimi_k2", "deepseek_r1"), ("kimi_k3", "kimi_k2", "hermes"), True
skip_reasoning = "--reasoning-parser" in extra_args
skip_tool = ("--tool-call-parser" in extra_args) or ("--enable-auto-tool-choice" in extra_args)
skip_prefix = ("--enable-prefix-caching" in extra_args) or ("--no-enable-prefix-caching" in extra_args)
SAFE = re.compile(r"^[A-Za-z0-9_.-]+$")
try:
    proc = subprocess.run([sys.executable, "-m", "vllm.entrypoints.openai.api_server", "--help"], capture_output=True, text=True, timeout=25)
    help_txt = (proc.stdout or "") + "\n" + (proc.stderr or "")
except Exception:
    help_txt = ""
def choices(flag):
    m = re.search(re.escape(flag) + r"\s+\{([^}]+)\}", help_txt, re.S)
    return [re.sub(r"\s+", "", x) for x in m.group(1).split(",") if SAFE.fullmatch(re.sub(r"\s+", "", x))] if m else []
def collect_registered(mod_paths, attr_name, dict_attr, flag_name):
    names = []
    for mp in mod_paths:
        try:
            mgr = getattr(__import__(mp, fromlist=[attr_name]), attr_name, None)
            if mgr is None: continue
            batches = [mgr.list_registered()] if callable(getattr(mgr, "list_registered", None)) else []
            for da in (dict_attr, "lazy_" + dict_attr):
                raw = getattr(mgr, da, None)
                if isinstance(raw, dict): batches.append(list(raw.keys()))
                elif raw: batches.append(raw)
            for batch in batches:
                for item in (batch or []):
                    s = str(item or "").strip()
                    if s and SAFE.fullmatch(s) and s not in names: names.append(s)
        except Exception: continue
    for item in choices(flag_name):
        if item not in names: names.append(item)
    return names
def pick(cands, reg):
    if not cands or not reg: return ""
    low_map = {r.lower(): r for r in reg}
    for c in cands:
        if c.lower() in low_map: return low_map[c.lower()]
    for c in cands:
        cl = c.lower()
        for r in reg:
            rl = r.lower()
            if rl.startswith(cl + "_") or rl.startswith(cl + "-"): return r
    return ""
flags = []
if not skip_reasoning and "--reasoning-parser" in help_txt and r_cands:
    pr = pick(r_cands, collect_registered(("vllm.reasoning", "vllm.reasoning.abs_reasoning_parsers", "vllm.entrypoints.openai.reasoning_parsers"), "ReasoningParserManager", "reasoning_parsers", "--reasoning-parser"))
    if pr: flags.extend(["--reasoning-parser", pr])
if not skip_tool and "--enable-auto-tool-choice" in help_txt and "--tool-call-parser" in help_txt and t_cands:
    pt = pick(t_cands, collect_registered(("vllm.tool_parsers", "vllm.tool_parsers.abstract_tool_parser", "vllm.entrypoints.openai.tool_parsers"), "ToolParserManager", "tool_parsers", "--tool-call-parser"))
    if pt: flags.extend(["--enable-auto-tool-choice", "--tool-call-parser", pt])
if not skip_prefix and want_prefix and "--enable-prefix-caching" in help_txt:
    flags.append("--enable-prefix-caching")
if "--disable-flashinfer-autotune" in help_txt and "--disable-flashinfer-autotune" not in extra_args:
    flags.append("--disable-flashinfer-autotune")
if flags:
    print(" ".join(flags))
__NEXUS_VLLM_PARSER_PROBE__
  )
fi

case "${NEXUS_VLLM_PARSER_ARGS:-}" in *[!A-Za-z0-9_.[:blank:]-]*) NEXUS_VLLM_PARSER_ARGS="" ;; esac
NEXUS_VLLM_TRUST_ARGS="{{TRUST_REMOTE_CODE_FLAG}}"
# 阶段 F：[阶段 3/4 启动引擎拉取权重与加载显存] 在后台 runner 中直接 exec 启动 vLLM OpenAI 兼容服务端
echo "[阶段 3/4 启动引擎拉取权重与加载显存] 引擎准备完成，用时 $(( $(date +%s 2>/dev/null || echo 0) - NEXUS_T_ALL ))s，正在启动 vLLM 服务..."
python3 -u - "$$" <<'__NEXUS_WEIGHT_PROGRESS__' 2>/dev/null &
{{WEIGHT_PROGRESS}}
__NEXUS_WEIGHT_PROGRESS__
exec python3 -m vllm.entrypoints.openai.api_server \
  --model "$NEXUS_CHECK_MODEL_ID" "${NEXUS_VLLM_TOKENIZER_ARGS[@]}" --host 127.0.0.1 --port "$NEXUS_VLLM_PORT" \
  --max-model-len "${NEXUS_VLLM_MAX_LEN:-16384}" --dtype "${NEXUS_VLLM_DTYPE:-bfloat16}" \
  ${NEXUS_VLLM_TRUST_ARGS:-} ${NEXUS_VLLM_QUANT_FLAGS:-} ${NEXUS_VLLM_EXTRA_ARGS:-} \
  ${NEXUS_VLLM_MM_ATTN_ARGS:-} ${NEXUS_VLLM_ATTN_ARGS:-} ${NEXUS_VLLM_PARSER_ARGS:-}
__NEXUS_VLLM_RUNNER__
chmod 700 "$RUNNER_SCRIPT"
{{PORT_GUARD_BLOCK}}
[ -L "$LOG_FILE" ] && rm -f "$LOG_FILE"
nohup bash "$RUNNER_SCRIPT" > "$LOG_FILE" 2>&1 &
sleep 2
tail -n 25 "$LOG_FILE" 2>/dev/null || true
