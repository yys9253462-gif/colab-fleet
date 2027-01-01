# 辅助权重选择器（MTP 草稿头、视觉投影 mmproj、白名单无审查 LoRA）— 供 gguf_resolver.py 拼装调用
import contextlib as _ext_cl, glob as _ext_glob, os as _ext_os, re as _ext_re
from pathlib import Path as _ExtPath

MTP_TOKEN_RE = _ext_re.compile(r"(?:^|[/_.-])mtp(?:$|[/_.-])", _ext_re.IGNORECASE)
MMPROJ_TOKEN_RE = _ext_re.compile(r"(?:^|[/_.-])mmproj(?:$|[/_.-])", _ext_re.IGNORECASE)
MTP_PREF_ORDER = ("Q4_0", "Q4_K_M", "Q4_K", "Q5_K", "Q6_K", "Q8_0", "F16", "BF16")
MMPROJ_PREF_ORDER = ("INT4", "4X", "Q8_0", "Q4_K_M", "Q4_K", "BF16", "F16", "F32")
ALLOWED_UNCENSORED_LORA = {
    ("AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", "Muse-Glimmer-1.5-30B-Uncensored-LoRA.gguf"),
    ("ZeroWw/Qwen4-35B-A3B-Uncensored-LoRA-GGUF", "Qwen4-35B-A3B-Uncensored-LoRA.gguf"),
    ("MurakumoKyo/Qwen3.8-27B-Uncensored-LoRA-GGUF", "PhalaCloud-Qwen3.8-27B-Uncensored-LoRA_BF16.gguf"),
    ("ZeroWw/gemma-4-26B-A4B-it-Uncensored-LoRA-GGUF", "gemma-4-26B-A4B-it-Uncensored-LoRA.gguf"),
}

def _ext_clean_candidates(repo_files, file_sizes):
    out = []
    for raw in repo_files or ():
        n = str(raw or "").strip().replace("\\", "/")
        if not n or n.startswith("/") or ".." in n.split("/") or not n.lower().endswith(".gguf") or n.lower().endswith(".key.gguf"):
            continue
        out.append((n, int((file_sizes or {}).get(n, 0) or 0)))
    return out

def _ext_match_tag(text, tag):
    ct = (tag or "").strip().lower()
    return bool(ct) and bool(_ext_re.search(r"(?:^|[^a-z0-9])" + _ext_re.escape(ct) + r"(?:$|[^a-z0-9])", (text or "").lower()))

def select_mtp_draft_file(repo_files, preferred_quant="", file_sizes=None):
    """匹配同仓库非分片、非 mmproj/lora 的 MTP 投机加速草稿权重，默认紧凑 4-bit 优先。"""
    cands = [(n, sz) for n, sz in _ext_clean_candidates(repo_files, file_sizes)
             if not any(t in n.lower() for t in ("mmproj", "imatrix", "projector", "-lora", "dflash"))
             and not _ext_re.search(r"-\d{5}-of-\d{5}\.gguf$", n, _ext_re.IGNORECASE)
             and MTP_TOKEN_RE.search(n.lower())]
    if not cands:
        return ""
    pref = (preferred_quant or "").strip().upper()
    order = (("Q8_0",) + MTP_PREF_ORDER) if pref in ("Q8_0", "BF16", "F16") else MTP_PREF_ORDER
    cands.sort(key=lambda it: (it[1] if it[1] > 0 else (1 << 60), len(it[0]), it[0].lower()))
    return next((p for tag in order for p, _ in cands if _ext_match_tag(p[:-5], tag)), cands[0][0])

def select_mmproj_file(repo_files, preferred_quant="", file_sizes=None):
    """匹配同仓库视觉多模态投影权重（mmproj），优先紧凑 INT4/4x/Q8_0/Q4_K_M，兜底 BF16/F16。"""
    cands = [(n, sz) for n, sz in _ext_clean_candidates(repo_files, file_sizes)
             if not any(t in n.lower() for t in ("imatrix", "-lora", "dflash", "mtp"))
             and not _ext_re.search(r"-\d{5}-of-\d{5}\.gguf$", n, _ext_re.IGNORECASE)
             and MMPROJ_TOKEN_RE.search(n.lower())]
    if not cands:
        return ""
    pref = (preferred_quant or "").strip().upper()
    order = (("BF16", "F16") + MMPROJ_PREF_ORDER) if pref in ("BF16", "F16") else MMPROJ_PREF_ORDER
    cands.sort(key=lambda it: (it[1] if it[1] > 0 else (1 << 60), len(it[0]), it[0].lower()))
    return next((p for tag in order for p, _ in cands if _ext_match_tag(p[:-5], tag)), cands[0][0])

_EXT_QUANT_RE = _ext_re.compile(r"(?:^|[/_.-])((?:ud[-_])?(?:i?q\d+_[a-z0-9_]+|bf16|f16|fp16|q8_0|q4_0))(?:$|[/_.-])", _ext_re.IGNORECASE)

def extract_effective_quant(selected_files, entry_file="", fallback_quant=""):
    """从实际选中的主权重路径解析真实生效量化档位，避免自动回退后辅助选择仍沿用原请求档位。"""
    cands = [str(f or "").strip().replace("\\", "/") for f in ([entry_file] if entry_file else []) + list(selected_files or ()) if f]
    for f in cands:
        if (m := _EXT_QUANT_RE.search(f)):
            return m.group(1)
    return (fallback_quant or "").strip()

def has_builtin_qwen4_ud35_mtp(repo_id, preferred_quant="", repo_files=None, selected_files=None, entry_file=""):
    """基于实际选中的主权重（优先于请求档位）判断是否为已原生内置 blk.40 MTP 的 Qwen4-35B-A3B Dynamic v3.5（UD-*）。"""
    rid = (repo_id or "").strip().lower()
    sel = [str(f or "").strip().replace("\\", "/") for f in (selected_files or ()) if f]
    if entry_file:
        ef = str(entry_file).strip().replace("\\", "/")
        if ef and ef not in sel:
            sel.insert(0, ef)
    if sel:
        is_q4 = ("qwen4-35b-a3b" in rid) or any("qwen4-35b-a3b" in f.lower() for f in sel)
        if not is_q4:
            return False
        # 严格以实际选中的主权重路径为准，避免同仓其他未选中变体干扰判定
        return any(bool(_ext_re.search(r"(?:^|[/_.-])ud-", f.lower())) for f in sel)
    q = (preferred_quant or "").strip().lower()
    files = [str(f or "").strip().replace("\\", "/") for f in (repo_files or ())]
    is_q4 = ("qwen4-35b-a3b" in rid) or any("qwen4-35b-a3b" in f.lower() for f in files)
    if not is_q4:
        return False
    if q.startswith("ud-"):
        return True
    if not q:
        return False
    has_ud_match = any(f.lower().endswith(".gguf") and _ext_match_tag(f[:-5], f"ud-{q}") for f in files)
    has_plain_match = any(f.lower().endswith(".gguf") and _ext_match_tag(f[:-5], q) and not _ext_re.search(r"(?:^|[/_-])ud-", f.lower()) for f in files)
    return has_ud_match and not has_plain_match

def resolve_aux_files(repo_files, preferred_quant, size_map, env, dflash_selector, selected_files=None, entry_file=""):
    """根据实际选中的主权重（支持回退后真实档位）与环境变量开关统一决定配套草稿权重与视觉投影权重。"""
    eff_selected, eff_entry = list(selected_files or ()), str(entry_file or "").strip()
    if not eff_selected and not eff_entry and callable(sel_fn := globals().get("select_gguf_files")):
        with _ext_cl.suppress(Exception):
            e_auto, s_auto, _ = sel_fn(repo_files, preferred_quant, file_sizes=size_map or None)
            if e_auto and s_auto:
                eff_entry, eff_selected = e_auto, list(s_auto)
    eff_quant = extract_effective_quant(eff_selected, eff_entry, preferred_quant)
    spec_mode = (env.get("NEXUS_LLAMA_SPEC_MODE") or "").strip().lower()
    if not spec_mode:
        legacy = (env.get("NEXUS_LLAMA_SPEC_DFLASH") or "auto").strip().lower()
        spec_mode = "off" if legacy in ("off", "0", "false", "none") else ("dflash" if legacy in ("on", "1", "true") else "auto")
    draft_file, draft_kind = "", ""
    if (env.get("NEXUS_GGUF_DRAFT_PATH_FILE") or "").strip() and spec_mode not in ("off", "0", "false", "none"):
        if spec_mode in ("dflash", "auto"):
            if (df := dflash_selector(repo_files, eff_quant, file_sizes=size_map or None)):
                draft_file, draft_kind = df, "dflash"
        if not draft_file and spec_mode == "mtp":
            if has_builtin_qwen4_ud35_mtp(env.get("NEXUS_GGUF_REPO") or "", eff_quant, repo_files, selected_files=eff_selected, entry_file=eff_entry):
                print("[星穹GGUF] 检测到 Qwen4-35B-A3B Dynamic v3.5（UD-*）已原生内置 blk.40 MTP，自动跳过冗余下载外部 MTP/mtp-*.gguf，将直接使用原生内置 MTP 投机解码", flush=True)
            elif (mf := select_mtp_draft_file(repo_files, eff_quant, file_sizes=size_map or None)):
                draft_file, draft_kind = mf, "mtp"
    mmproj_req = (env.get("NEXUS_LLAMA_MMPROJ") or "off").strip().lower()
    mmproj_file = ""
    if (env.get("NEXUS_GGUF_MMPROJ_PATH_FILE") or "").strip() and mmproj_req in ("on", "1", "true", "auto"):
        mmproj_file = select_mmproj_file(repo_files, eff_quant, file_sizes=size_map or None)
    return draft_file, draft_kind, mmproj_file

def download_safe_lora(dl_fn, cache_root_path, lora_repo, lora_file, my_uid=None, retry_dl_fn=None):
    """按严格白名单拉取可选无审查 LoRA 适配器（带 429/Xet 自动退避与回退 HTTP 重试）并校验无符号链接与路径越界。"""
    repo, fname = (lora_repo or "").strip(), (lora_file or "").strip()
    if not repo or not fname:
        return ""
    if (repo, fname) not in ALLOWED_UNCENSORED_LORA:
        raise ValueError(f"未在安全白名单内的 LoRA 适配器被拦截: {repo}/{fname}")
    if fname.startswith("/") or ".." in fname.split("/") or "\\" in fname:
        raise ValueError("LoRA 文件路径非法")
    slug = _ext_re.sub(r"[^A-Za-z0-9._-]+", "_", repo).strip("_")[:100] + "__lora"
    lora_dir = _ExtPath(cache_root_path) / slug
    root_res = _ExtPath(cache_root_path).resolve()
    lora_dir.mkdir(mode=0o700, exist_ok=True)
    if _ext_os.name == "posix":
        _ext_os.chmod(lora_dir, 0o700)
    if lora_dir.is_symlink() or lora_dir.resolve().parent != root_res:
        raise ValueError("LoRA 缓存目录安全校验失败")
    if my_uid is not None and lora_dir.lstat().st_uid != my_uid:
        raise ValueError("LoRA 缓存目录属主异常")
    retry_fn = retry_dl_fn or globals().get("_download_gguf_with_retry")
    if callable(retry_fn):
        retry_fn(dl_fn, repo, [fname], lora_dir)
    else:
        pat = _ext_glob.escape(fname) if any(c in fname for c in "*?[") else fname
        dl_fn(repo_id=repo, allow_patterns=[pat], local_dir=str(lora_dir), max_workers=2)
    raw_f = lora_dir / fname
    res_f = raw_f.resolve()
    if raw_f.is_symlink() or not res_f.is_file() or _ext_os.path.commonpath([str(lora_dir.resolve()), str(res_f)]) != str(lora_dir.resolve()):
        raise RuntimeError(f"LoRA 权重安全落盘校验失败: {fname}")
    return str(res_f)


def calc_main_weight_bytes(target_dir, main_files):
    """累计主模型全部分片在本地磁盘的真实字节总数（跳过软链与越界文件），保护四道显存防爆守卫。"""
    t_res = _ExtPath(target_dir).resolve()
    total = 0
    for rel in main_files or ():
        raw_p = _ExtPath(target_dir) / rel
        with _ext_cl.suppress(OSError, ValueError):
            if raw_p.is_symlink():
                continue
            res_p = raw_p.resolve()
            if res_p.is_file() and _ext_os.path.commonpath([str(t_res), str(res_p)]) == str(t_res):
                total += int(res_p.lstat().st_size)
    return total
