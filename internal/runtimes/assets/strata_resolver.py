"""星穹算力台：Strata 模型权重/伴生仓安全归拢下载器、分卷校验拼接器与 /dev/shm 分载器。"""
import contextlib, fnmatch, glob, inspect, json, os, re, shutil, sys, tempfile, threading, time
from pathlib import Path

# __NEXUS_HF_RETRY__
if "hf_fetch" not in globals():
    def hf_fetch(operation): return operation(token=False)

DL_LOCK_NAME, PACK_META_NAME, SHM_ROOT_DEFAULT = ".nexus_download.lock", ".nexus_pack_meta.json", Path("/dev/shm/colab-nexus-strata-shm")
SHARD_RE = re.compile(r"^(?P<base>.+)-(?P<idx>\d{5})-of-(?P<total>\d{5})\.(?P<ext>gguf|strata)$", re.IGNORECASE)
PART_RE = re.compile(r"^(?P<full>.+\.strata)\.part-(?P<suf>[a-z]{2})$", re.IGNORECASE)
DRAFT_RE = re.compile(r"(?:^|[/_.-])(?:dmtp\d*|mtp|dflash\d*|dfly[\d.]*|dspark|draft|eagle)(?:$|[/_.-])", re.IGNORECASE)
MTP_RT_RE, MTP_DIR_RE = re.compile(r"(?:^|/)strata/rt/.+", re.IGNORECASE), re.compile(r"(?:^|/)mtp/", re.IGNORECASE)
ENGRAM_RE, VISION_RE = re.compile(r"(?:^|[/_.-])engram(?:$|[/_.-])", re.IGNORECASE), re.compile(r"(?:^|[/_.-])(?:mmproj|vision|projector)(?:$|[/_.-])", re.IGNORECASE)
EXCLUDE_MAIN_RE = re.compile(r"(?:^|[/_.-])(?:imatrix|lora|adapter|patch|vocab|key)(?:$|[/_.-])", re.IGNORECASE)
QUANT_TAG_RE = re.compile(r"(?:^|[/_.-])(?:ud[-_]?i?q\d+[_a-z0-9]*|i?q\d+[_k0-9][a-z0-9_]*|sq[-_]\d+|chips[-_][a-z0-9]+|mxfp\d+|nvfp\d+|fp(?:16|8|4)|bf16|f16|compact|ultra)(?:$|[/_.-])", re.IGNORECASE)
SHARED_HINT_RE = re.compile(r"(?:^|[/_.-])(?:shared|ple|embed|common)(?:$|[/_.-])", re.IGNORECASE)
TOK_NAMES = {"tokenizer.json", "tokenizer_config.json", "tokenizer.model", "tekken.json", "special_tokens_map.json", "config.json", "generation_config.json", "params.json", "chat_template.jinja", "chat_template.json"}
FALLBACK_VARIANTS = ("IQ2_S", "IQ2_CH", "SQ-96", "IQ1_S", "CHiPS-Compact", "Compact", "IQ2_XS", "IQ3_XXS", "IQ3_S", "Q2_0", "Q4_K_M", "Ultra")

def _safe_resolve(path):
    with contextlib.suppress(OSError, RuntimeError): return Path(path).resolve()
    return None
def _has_symlink_in_chain(path):
    for cur in (Path(path), *Path(path).parents):
        try:
            if cur.is_symlink(): return True
        except OSError: return True
    return False
def resolve_default_cache_dir(env=None, uid=None):
    """返回统一 Strata 模型缓存根：$HOME/.cache/colab-nexus/strata_models，非安全家目录回退 /tmp 私有目录。"""
    src, my_uid = (os.environ if env is None else env), (uid if uid is not None else (os.getuid() if hasattr(os, "getuid") else None))
    h = (src.get("HOME") or "").strip(); h_norm = h.rstrip("/\\") if len(h) > 1 else h
    if h_norm:
        hp = Path(h_norm)
        if hp.is_absolute() and ".." not in hp.parts and not h_norm.startswith("//") and hp not in (Path("/"), Path("/tmp")) and not _has_symlink_in_chain(hp) and hp.is_dir() and (uid is not None or my_uid is None or hp.lstat().st_uid == my_uid):
            return hp / ".cache" / "colab-nexus" / "strata_models"
    u = my_uid if my_uid is not None else 0
    return Path(f"/tmp/colab-nexus-strata-models-{u}") if (uid is not None or os.name == "posix") else Path(tempfile.gettempdir()) / f"colab-nexus-strata-models-{u}"
def ensure_safe_cache_root(raw_path, my_uid=None, create=True):
    raw = str(raw_path or "").strip()
    if not raw: raise ValueError("Strata 模型缓存根目录为空")
    norm = raw.rstrip("/\\") if len(raw) > 1 else raw; root = Path(norm)
    if not root.is_absolute() or ".." in root.parts or norm.startswith("//") or root in (Path("/"), Path("/tmp")): raise ValueError("Strata 模型缓存根目录非法")
    uid = my_uid if my_uid is not None else (os.getuid() if hasattr(os, "getuid") else None)
    chain = list(reversed((root, *root.parents)))
    for anc in chain:
        if anc.is_symlink(): raise ValueError(f"模型缓存路径存在非法符号链接: {anc}")
        if anc != root and anc.exists() and uid is not None and (anc.lstat().st_mode & 0o1000) == 0 and (anc.lstat().st_mode & 0o002) != 0: raise ValueError(f"模型缓存父目录允许他人写入: {anc}")
    if create:
        for d in (p for p in chain if not p.exists()):
            if d.is_symlink(): raise ValueError(f"模型缓存目录存在符号链接: {d}")
            d.mkdir(mode=0o700, exist_ok=True)
            if os.name == "posix": os.chmod(d, 0o700)
    if root.is_symlink() or not root.is_dir(): raise ValueError("模型缓存根目录不存在或非合法目录")
    if uid is not None and (root.lstat().st_uid != uid or (root.lstat().st_mode & 0o022) != 0): raise ValueError("模型缓存根目录属主或权限异常")
    return root
def open_dir_lock(d):
    try: import fcntl
    except ImportError: return None
    fd = os.open(str(Path(d) / DL_LOCK_NAME), os.O_RDWR | os.O_CREAT | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_BINARY", 0), 0o600)
    try: fcntl.flock(fd, fcntl.LOCK_EX)
    except OSError: os.close(fd); raise
    return fd
def _write_file_atomic(dest_path, text, my_uid=None):
    pf = Path(dest_path)
    if _has_symlink_in_chain(pf.parent) or pf.is_symlink(): raise ValueError(f"输出文件存在符号链接: {pf}")
    if my_uid is not None and pf.parent.exists() and (pf.parent.lstat().st_uid not in (0, my_uid) or (pf.parent.lstat().st_mode & 0o002) != 0): raise ValueError("输出文件父目录属主或权限异常")
    tmp_path = None
    try:
        with tempfile.NamedTemporaryFile(dir=str(pf.parent), prefix=f".{pf.name}.", suffix=".tmp", delete=False) as tf:
            tmp_path = tf.name
            if os.name == "posix": os.chmod(tmp_path, 0o600)
            tf.write(text.encode("utf-8"))
        os.replace(tmp_path, pf); tmp_path = None
    finally:
        if tmp_path:
            with contextlib.suppress(OSError): os.unlink(tmp_path)
def _norm_repo_files(repo_files): return sorted({p for raw in (repo_files or []) if (p := str(raw or "").strip().replace("\\", "/")) and not p.startswith("/") and ".." not in p.split("/")})
def _match_variant(text, variant, strict=True):
    vl, low = (variant or "").strip().lower(), (text or "").lower()
    if not vl: return False
    if any(c in vl for c in "*?["): return fnmatch.fnmatch(low, vl) or fnmatch.fnmatch(low.rsplit("/", 1)[-1], vl)
    return bool(re.search((r"(?:^|[^a-z0-9_])" if strict else r"(?:^|[^a-z0-9])") + re.escape(vl) + r"(?:$|[^a-z0-9_])", low))
def _is_tok_or_cfg(rel_path): low = rel_path.lower(); return low.rsplit("/", 1)[-1] in TOK_NAMES or low.startswith("tokenizer/")
def _is_valid_shared_shard(b_base, cand_base, cand_ext, buckets_with_s1):
    """仅当候选非其他量化组、不含任何量化标签且与当前组同目录同源共享前缀或显式共享标记时，才允许作为共享分片补位。"""
    if (cand_base.lower(), cand_ext) in buckets_with_s1 or QUANT_TAG_RE.search(cand_base): return False
    b_dir, b_name = (b_base.rsplit("/", 1)[0].lower(), b_base.rsplit("/", 1)[1].lower()) if "/" in b_base else ("", b_base.lower())
    c_dir, c_name = (cand_base.rsplit("/", 1)[0].lower(), cand_base.rsplit("/", 1)[1].lower()) if "/" in cand_base else ("", cand_base.lower())
    if c_dir != b_dir: return False
    if b_name.startswith(c_name + "-") or b_name.startswith(c_name + "_"): return True
    if SHARED_HINT_RE.search(c_name):
        prefix = re.split(r"(?:^|[_.-])(?:shared|ple|embed|common)(?:$|[_.-])", c_name, maxsplit=1)[0].rstrip("-_.")
        return (not prefix) or b_name.startswith(prefix + "-") or b_name.startswith(prefix + "_") or b_name == prefix
    return False

def select_strata_files(repo_files, variant="", spec_mode="auto", vision_mode="off", file_sizes=None, family=""):
    """按变体严格筛选完整主权重（显式档位缺失/缺片/声明冲突硬报错不降档、严禁跨量化或跨总数混拼，仅允许同目录可验证共享 PLE 补位）。"""
    clean = _norm_repo_files(repo_files)
    tok_files = [p for p in clean if _is_tok_or_cfg(p)]
    rt_files = [p for p in clean if MTP_RT_RE.fullmatch(p)]
    has_rt_dir = any(p.lower().endswith("/dense.bin") for p in rt_files)
    raw_drafts = [p for p in clean if p.lower().endswith((".gguf", ".strata")) and DRAFT_RE.search(p) and not MTP_DIR_RE.search(p)]
    draft_files = [] if (family or "").strip().lower() == "q4_lite" else (rt_files if has_rt_dir else raw_drafts)
    vision_files = [p for p in clean if p.lower().endswith((".gguf", ".strata")) and VISION_RE.search(p)]
    engram_files = [p for p in clean if p.lower().endswith((".gguf", ".strata")) and ENGRAM_RE.search(p) and not SHARD_RE.fullmatch(p)]
    part_groups = {}
    for p in clean:
        if (pm := PART_RE.fullmatch(p)): part_groups.setdefault(pm.group("full"), []).append(p)
    mains = [p for p in clean if p.lower().endswith((".gguf", ".strata")) and not p.lower().endswith(".key.gguf") and not DRAFT_RE.search(p) and not VISION_RE.search(p) and not EXCLUDE_MAIN_RE.search(p) and not (ENGRAM_RE.search(p) and not SHARD_RE.fullmatch(p))]
    if not mains and not part_groups: return "", [], [], [], tok_files
    buckets, singles, all_shards = {}, [], []
    for full_name, parts in sorted(part_groups.items()):
        ordered_p = sorted(parts)
        singles.append({"key": full_name, "entry": full_name, "files": ordered_p, "total": len(ordered_p), "ext": "strata", "parts": ordered_p, "complete": True, "missing": [], "conflict": ""})
    for p in mains:
        if (m := SHARD_RE.fullmatch(p)):
            idx, tot, ext, base = int(m.group("idx")), int(m.group("total")), m.group("ext").lower(), m.group("base")
            all_shards.append((p, base, idx, tot, ext))
            b = buckets.setdefault((base.lower(), ext), {"base": base, "ext": ext, "totals": set(), "shards": {}, "dups": [], "bad": []})
            b["totals"].add(tot)
            if tot <= 0 or idx < 1 or idx > tot: b["bad"].append(p)
            elif idx in b["shards"]: b["dups"].append(idx)
            else: b["shards"][idx] = p
        else:
            singles.append({"key": p, "entry": p, "files": [p], "total": 1, "ext": p.rsplit(".", 1)[-1].lower(), "complete": True, "missing": [], "conflict": ""})
    groups = list(singles)
    clean_bkeys = {k for k, b in buckets.items() if len(b["totals"]) == 1 and not b["dups"] and not b["bad"]}
    buckets_with_s1 = {k for k in clean_bkeys if 1 in buckets[k]["shards"]}
    for bk, b in buckets.items():
        tots = sorted(b["totals"])
        conflict = f"分片总数声明冲突({tots})" if len(tots) > 1 else (f"存在重复分片编号({sorted(set(b['dups']))})" if b["dups"] else (f"存在非法分片编号({b['bad'][0]})" if b["bad"] else ""))
        if conflict:
            ordered = [b["shards"][i] for i in sorted(b["shards"])] + list(b["bad"])
            groups.append({"key": b["base"], "entry": b["shards"].get(1, ordered[0]), "files": ordered, "total": max(tots) if tots else 0, "ext": b["ext"], "complete": False, "missing": [], "conflict": conflict})
            continue
        if buckets_with_s1 and 1 not in b["shards"]: continue
        sm, tot, ext = dict(b["shards"]), int(tots[0]), b["ext"]
        if len(sm) < tot:
            for miss_idx in range(2, tot + 1):
                if miss_idx in sm: continue
                vs = [sp for sp, sb, si, st, se in all_shards if (sb.lower(), se) in clean_bkeys and si == miss_idx and st == tot and se == ext and sp not in sm.values() and _is_valid_shared_shard(b["base"], sb, se, buckets_with_s1)]
                if len(vs) == 1: sm[miss_idx] = vs[0]
        missing = [i for i in range(1, tot + 1) if i not in sm]
        ordered = [sm[i] for i in sorted(sm.keys())]
        groups.append({"key": b["base"], "entry": sm.get(1, ordered[0]), "files": ordered, "total": tot, "ext": ext, "complete": len(missing) == 0 and len(sm) == tot, "missing": missing, "conflict": ""})
    groups.sort(key=lambda g: (len(g["entry"]), g["entry"].lower()))
    valid_groups = [g for g in groups if not re.search(r"engram[-_]?q[23]_k", g["key"], re.IGNORECASE)] or groups
    complete_groups = [g for g in valid_groups if g["complete"]]
    avail_desc = ", ".join(g["key"] for g in complete_groups) or "无完整可用档位"
    explicit = (variant or "").strip()
    if explicit.lower() not in ("", "auto", "default"):
        hits = [g for g in valid_groups if _match_variant(g["key"], explicit, True)] or [g for g in valid_groups if _match_variant(g["key"], explicit, False)]
        if not hits: raise ValueError(f"请求的量化档位 {explicit!r} 在仓库中不存在（严禁静默降档）；可用完整档位: {avail_desc}")
        if len(hits) > 1:
            exact = [g for g in hits if g["key"].lower() == explicit.lower() or g["key"].rsplit("/", 1)[-1].lower() == explicit.lower()]
            comp = exact or [g for g in hits if g["complete"]] or hits
            if len(comp) > 1: raise ValueError(f"请求的量化档位 {explicit!r} 匹配到多个候选（{', '.join(g['key'] for g in comp)}），请指定精确档位")
            hits = comp
        chosen = hits[0]
        if not chosen["complete"]:
            if chosen.get("conflict"):
                raise ValueError(f"请求的量化档位 {explicit!r} 分片元信息冲突（{chosen['key']}：{chosen['conflict']}，严禁混拼或静默降档）；可用完整档位: {avail_desc}")
            raise ValueError(f"请求的量化档位 {explicit!r} 分片不完整（{chosen['key']} 缺失第 {chosen['missing']} 片，共 {chosen['total']} 片，严禁跨量化混拼或静默降档）；可用完整档位: {avail_desc}")
    else:
        if not complete_groups: raise ValueError("仓库中未找到分片完整的 Strata 主权重组")
        pick = lambda tag: next((g for g in complete_groups if _match_variant(g["key"], tag, True)), None) or next((g for g in complete_groups if _match_variant(g["key"], tag, False)), None)
        chosen = next((g for fb in FALLBACK_VARIANTS if (g := pick(fb)) is not None), None) or complete_groups[0]
    sel_engrams = ([e for e in engram_files if "iq4_nl" in e.lower()] or [e for e in engram_files if "q8_0" in e.lower()] or engram_files)[:1] if (engram_files and not any(ENGRAM_RE.search(f) for f in chosen["files"])) else []
    sel_drafts = draft_files if (spec_mode or "auto").strip().lower() != "off" else []
    sel_vision = vision_files if (vision_mode or "off").strip().lower() == "on" else []
    return chosen["entry"], list(dict.fromkeys(chosen["files"] + sel_engrams + tok_files + sel_drafts + sel_vision)), sel_drafts, sel_vision, tok_files

def select_companion_files(comp_files, spec_mode="auto", vision_mode="off"):
    clean = _norm_repo_files(comp_files)
    picked = [p for p in clean if _is_tok_or_cfg(p)]
    if (spec_mode or "auto").strip().lower() != "off": picked += [p for p in clean if p.lower().endswith((".strata", ".gguf")) and DRAFT_RE.search(p)]
    if (vision_mode or "off").strip().lower() == "on": picked += [p for p in clean if p.lower().endswith((".strata", ".gguf")) and VISION_RE.search(p)]
    return list(dict.fromkeys(picked))

def plan_shm_offload(files, size_map, disk_free_bytes, shm_free_bytes, avail_ram_bytes, min_disk_headroom_gb=30.0, min_ram_headroom_gb=65.0, existing_files=None):
    """按净新增磁盘需求规划 /dev/shm 分载：已落盘文件绝不重复计容或搬移；含超大 Engram 时优先全落盘保护页缓存。"""
    gib, exist_set = 1024 ** 3, set(existing_files or ())
    net_new_b = sum(int(size_map.get(f, 0)) for f in files if f not in exist_set)
    engram_b = sum(sz for f in files if (sz := int(size_map.get(f, 0))) and ((ENGRAM_RE.search(f) and sz >= int(50.0 * gib)) or sz >= int(80.0 * gib)))
    has_huge_engram = engram_b >= int(50.0 * gib)
    eff_disk_gb = min(float(min_disk_headroom_gb), 12.0) if has_huge_engram else float(min_disk_headroom_gb)
    eff_ram_gb = max(float(min_ram_headroom_gb), (engram_b / gib) + 35.0) if has_huge_engram else float(min_ram_headroom_gb)
    if net_new_b <= 0 or (disk_free_bytes - net_new_b) >= int(eff_disk_gb * gib): return [], list(files)
    max_off = min(int(shm_free_bytes * 0.85), max(0, avail_ram_bytes - int(eff_ram_gb * gib)))
    if shm_free_bytes < int(15.0 * gib) or max_off < int(15.0 * gib): return [], list(files)
    cands = [(int(m.group("idx")), sz, f) for f in files if f not in exist_set and (m := SHARD_RE.fullmatch(f)) and int(m.group("idx")) >= 2 and not ENGRAM_RE.search(f) and int(15.0 * gib) <= (sz := int(size_map.get(f, 0))) <= int(50.0 * gib)]
    deficit = int(eff_disk_gb * gib) - (disk_free_bytes - net_new_b)
    if has_huge_engram and (single_fit := [c for c in cands if deficit <= c[1] <= max_off]):
        single_fit.sort(key=lambda x: (x[1], x[0]))
        picked = single_fit[0][2]
        return [picked], [f for f in files if f != picked]
    cands.sort(key=lambda x: (-x[1], -x[0]))
    offload, off_bytes = [], 0
    for _idx, sz, f in cands:
        if len(offload) >= 2: break
        if off_bytes + sz <= max_off:
            offload.append(f); off_bytes += sz
            if (disk_free_bytes - (net_new_b - off_bytes)) >= int(eff_disk_gb * gib): break
    off_set = set(offload)
    return offload, [f for f in files if f not in off_set]

def check_disk_headroom(disk_files, size_map, disk_free_bytes, existing_files=None, comp_need_bytes=0, min_buffer_gb=10.0, shm_free_bytes=0, extra_join_bytes=0):
    """下载前硬磁盘预检：核算待新增落盘、分卷原子拼接所需整份临时成品及安全余量，装不下立即拦截。"""
    gib, exist_set = 1024 ** 3, set(existing_files or ())
    net_new_b = sum(int(size_map.get(f, 0)) for f in disk_files if f not in exist_set) + max(0, int(comp_need_bytes or 0))
    join_need_b = max(max(0, int(extra_join_bytes or 0)), sum(int(size_map.get(f, 0)) for f in disk_files if PART_RE.fullmatch(f)))
    if (net_new_b + join_need_b) <= 0 or disk_free_bytes < 0: return
    need_b = net_new_b + join_need_b + int(float(min_buffer_gb) * gib)
    if disk_free_bytes < need_b:
        j_note = f" + 分卷原子拼接临时成品 {join_need_b / gib:.1f} GiB" if join_need_b > 0 else ""
        raise RuntimeError(f"磁盘空间不足（下载前硬预检拦截）：仍需新增落盘 {net_new_b / gib:.1f} GiB{j_note} + 安全缓冲 {float(min_buffer_gb):.1f} GiB（共需 {need_b / gib:.1f} GiB），当前根盘可用仅 {disk_free_bytes / gib:.1f} GiB（/dev/shm 可用 {max(0, shm_free_bytes) / gib:.1f} GiB）。请清理旧缓存或更换更大磁盘节点后重试。")

def _shm_available(): return os.name == "posix" and Path("/dev/shm").is_dir() and os.access("/dev/shm", os.W_OK)
def join_strata_parts(target_dir, full_rel, part_rels, expected_bytes=0, part_sizes=None, force_rebuild=False):
    """原子校验拼接 .strata.part-* 为完整 .strata 文件；成品精确长度与修订确认完好前绝不删除可恢复分卷。"""
    base, dst, pmap = Path(target_dir), Path(target_dir) / full_rel, (part_sizes or {})
    part_paths = [base / pr for pr in part_rels]
    parts_present = all(pp.is_file() and not pp.is_symlink() for pp in part_paths)
    want_total = int(expected_bytes or 0)
    if want_total <= 0 and part_rels and all(int(pmap.get(pr, 0) or 0) > 0 for pr in part_rels): want_total = sum(int(pmap[pr]) for pr in part_rels)
    if want_total <= 0 and parts_present: want_total = sum(int(pp.stat().st_size) for pp in part_paths)
    if not force_rebuild and dst.is_file() and not dst.is_symlink():
        dst_sz = int(dst.stat().st_size)
        if want_total > 0 and dst_sz == want_total:
            for pp in part_paths:
                with contextlib.suppress(OSError): pp.unlink()
            return dst
        if want_total <= 0 and dst_sz > 0 and not parts_present: return dst
        if not parts_present: raise RuntimeError(f"拼接成品 {full_rel} 字节数不符（预期 {want_total}，实际 {dst_sz}）且分卷不齐，无法恢复")
    if not parts_present: raise RuntimeError(f"分卷拼接中止：缺少分卷文件 {', '.join(pr for pr, pp in zip(part_rels, part_paths) if not (pp.is_file() and not pp.is_symlink()))}")
    for pr, pp in zip(part_rels, part_paths):
        exp_p, act_p = int(pmap.get(pr, 0) or 0), int(pp.stat().st_size)
        if act_p <= 0 or (exp_p > 0 and act_p != exp_p): raise RuntimeError(f"分卷 {pr} 完整性校验失败（预期 {exp_p} 字节，实际 {act_p} 字节），已中止拼接并保留原分卷")
    cur_free = -1
    with contextlib.suppress(OSError, AttributeError): cur_free = int(shutil.disk_usage(str(base)).free)
    if want_total > 0 and 0 <= cur_free < want_total: raise RuntimeError(f"磁盘空间不足（分卷拼接前拦截）：拼接 {full_rel} 需 {want_total / (1024 ** 3):.1f} GiB 临时成品空间，当前仅余 {cur_free / (1024 ** 3):.1f} GiB，已中止并保留原分卷")
    tmp, written = dst.with_name(dst.name + ".joining"), 0
    try:
        with open(tmp, "wb") as out:
            for pp in part_paths:
                with open(pp, "rb") as src:
                    while (buf := src.read(16 << 20)): out.write(buf); written += len(buf)
            out.flush(); os.fsync(out.fileno())
        if written <= 0 or (want_total > 0 and written != want_total): raise RuntimeError(f"拼接成品 {full_rel} 字节数校验失败（预期 {want_total} 字节，实际写入 {written} 字节），已保留原分卷")
        os.replace(tmp, dst); tmp = None
    finally:
        if tmp is not None:
            with contextlib.suppress(OSError): tmp.unlink()
    for pp in part_paths:
        with contextlib.suppress(OSError): pp.unlink()
    return dst
def _repo_metadata_ext(api_cls, repo_id):
    size_map, oid_map, files, revision = {}, {}, [], ""
    try:
        info = hf_fetch(lambda **auth: api_cls(**auth).repo_info(repo_id=repo_id, files_metadata=True))
        revision = str(getattr(info, "sha", "") or "").strip()
        for sib in (getattr(info, "siblings", None) or []):
            if not (rf := getattr(sib, "rfilename", None)): continue
            rfs = str(rf); files.append(rfs); lfs = getattr(sib, "lfs", None)
            sz = getattr(sib, "size", None)
            if sz is None and lfs: sz = lfs.get("size") if isinstance(lfs, dict) else getattr(lfs, "size", 0)
            size_map[rfs] = int(sz or 0)
            oid = (lfs.get("sha256") or lfs.get("oid")) if isinstance(lfs, dict) else (getattr(lfs, "sha256", None) or getattr(lfs, "oid", None))
            oid_map[rfs] = str(oid or getattr(sib, "blob_id", "") or "").strip()
    except Exception:
        files = list(hf_fetch(lambda **auth: api_cls(**auth).list_repo_files(repo_id=repo_id)))
    return files, size_map, oid_map, revision
def _repo_metadata(api_cls, repo_id): files, size_map, _, _ = _repo_metadata_ext(api_cls, repo_id); return files, size_map
def _safe_unlink_in_dir(path, root_real):
    with contextlib.suppress(OSError, RuntimeError, ValueError):
        if root_real is None or path.is_symlink() or not path.is_file(): return
        if (resolved := _safe_resolve(path)) is not None and os.path.commonpath([str(root_real), str(resolved)]) == str(root_real): path.unlink()
def _read_pack_meta(target_dir):
    with contextlib.suppress(Exception):
        mp = target_dir / PACK_META_NAME
        if mp.is_file() and not mp.is_symlink() and isinstance(doc := json.loads(mp.read_text(encoding="utf-8")), dict): return doc
    return {}
def _snapshot_with_retry(snapshot_fn, repo_id, files, local_dir, revision="", sleep_fn=time.sleep):
    if not files: return
    pats = [glob.escape(f) if any(c in f for c in "*?[") else f for f in files]
    workers = 8 if (os.environ.get("HF_TOKEN") or os.environ.get("HUGGING_FACE_HUB_TOKEN") or "").strip() else 4
    extra = {}
    if revision:
        with contextlib.suppress(TypeError, ValueError):
            ps = inspect.signature(snapshot_fn).parameters
            if "revision" in ps or any(p.kind == inspect.Parameter.VAR_KEYWORD for p in ps.values()): extra["revision"] = revision
    for attempt in range(3):
        try:
            hf_fetch(lambda **auth: snapshot_fn(repo_id=repo_id, allow_patterns=pats, local_dir=str(local_dir), max_workers=workers, **extra, **auth))
            return
        except Exception as exc:
            err_s = f"{type(exc).__name__} {exc}".lower()
            if any(k in err_s for k in ("gatedrepo", "gated repo", "401", "403", "access to model")): raise RuntimeError(f"门控模型拦截：目标仓库 {repo_id} 需要访问授权，请配置有效 HF_TOKEN 后重试。") from exc
            if any(k in err_s for k in ("404", "repositorynotfound", "repository not found")) or attempt >= 2: raise
            if any(k in err_s for k in ("429", "too many requests", "cas client error", "xet")): os.environ["HF_HUB_DISABLE_XET"], os.environ["HF_HUB_ENABLE_HF_TRANSFER"], workers = "1", "0", 2
            wait_s = 3 if attempt == 0 else 8
            print(f"[Strata 下载][警告] 第 {attempt + 1} 轮异常（{type(exc).__name__}），{wait_s}s 后降级重试...", flush=True)
            sleep_fn(wait_s)
def format_byte_progress(cur_b, tot_b, spd_bps):
    spd_mb = max(0.0, float(spd_bps or 0.0)) / (1024 * 1024)
    if tot_b > 0:
        shown = min(cur_b, tot_b)
        return f"[权重下载进度] bytes {shown / (1024 ** 3):.2f}/{tot_b / (1024 ** 3):.2f} GB ({min(100.0, (shown / tot_b) * 100.0):.1f}%) ｜ 实时速率 {spd_mb:.1f} MB/s"
    return f"[权重下载进度] bytes {cur_b / (1024 ** 3):.2f} GB ｜ 实时速率 {spd_mb:.1f} MB/s"
def detect_available_ram_gb(proc_meminfo="/proc/meminfo", cgroup_v2_dir="/sys/fs/cgroup", cgroup_v1_dir="/sys/fs/cgroup/memory"):
    """读取宿主可用内存并按 cgroup v1/v2 上限钳位（兼容导出）。"""
    avail_b = total_b = 0
    with contextlib.suppress(OSError):
        for ln in Path(proc_meminfo).read_text(encoding="ascii", errors="ignore").splitlines():
            if ln.startswith("MemAvailable:"): avail_b = int(ln.split()[1]) * 1024
            elif ln.startswith("MemTotal:"): total_b = int(ln.split()[1]) * 1024
    if avail_b <= 0: avail_b = total_b
    for max_p, cur_p in ((Path(cgroup_v2_dir) / "memory.max", Path(cgroup_v2_dir) / "memory.current"), (Path(cgroup_v1_dir) / "memory.limit_in_bytes", Path(cgroup_v1_dir) / "memory.usage_in_bytes")):
        with contextlib.suppress(OSError, ValueError):
            if max_p.is_file() and cur_p.is_file() and (raw_max := max_p.read_text(encoding="ascii", errors="ignore").strip()).isdigit():
                lim, cur = int(raw_max), int(cur_p.read_text(encoding="ascii", errors="ignore").strip())
                if 0 < lim < (total_b or (1 << 50)): avail_b = min(avail_b, max(0, lim - cur)) if avail_b > 0 else max(0, lim - cur); break
    return round(avail_b / (1024 ** 3), 2) if avail_b > 0 else 0.0
def decide_low_ram(low_ram_mode, avail_ram_gb, min_ram_gb=0.0, low_ram_min_gb=0.0):
    mode = (low_ram_mode or "auto").strip().lower()
    return True if mode == "on" else (False if mode == "off" else bool(avail_ram_gb > 0 and min_ram_gb > 0 and avail_ram_gb < min_ram_gb))
def _find_tokenizer_path(model_dir):
    base = Path(model_dir)
    return str((base / "tokenizer").resolve()) if (base / "tokenizer").is_dir() else str(base.resolve())
def _verify_files_exact(target_dir, t_real, shm_sub, shm_set, expected_sizes):
    """下载或拼接完成后逐文件校验存在性、目录边界及精确字节数，任何缺失/截断/超大立即抛错。"""
    shm_real, all_sized, bad = (_safe_resolve(shm_sub) if shm_sub is not None else None), True, []
    for rf, exp_sz in expected_sizes.items():
        fp = target_dir / rf
        if not fp.exists(): bad.append(f"{rf}（缺失，预期 {exp_sz} 字节）"); continue
        real_p = _safe_resolve(fp)
        in_t = real_p is not None and os.path.commonpath([str(t_real), str(real_p)]) == str(t_real)
        in_shm = shm_real is not None and rf in shm_set and real_p is not None and os.path.commonpath([str(shm_real), str(real_p)]) == str(shm_real)
        if not (in_t or in_shm) or not real_p.is_file(): bad.append(f"{rf}（非法路径或非常规文件）"); continue
        act_sz = int(real_p.lstat().st_size)
        if exp_sz > 0:
            if act_sz != exp_sz: _safe_unlink_in_dir(fp, t_real); bad.append(f"{rf}（预期 {exp_sz} 字节，实际 {act_sz} 字节）")
        else:
            all_sized = False
            if act_sz <= 0: _safe_unlink_in_dir(fp, t_real); bad.append(f"{rf}（空文件 0 字节）")
    if bad: raise RuntimeError("Strata 权重完整性校验失败，已拒绝发布清单：" + "；".join(bad[:6]))
    return all_sized

def _can_reuse_joined(prev_meta, entry_file, ordered_parts, revision, oid_map, expected_joined):
    """校验已拼接 .strata 成品是否绑定当前不可变修订与全部分卷 OID，严禁仅凭字节等长跨修订复用。"""
    jmap = prev_meta.get("joined") if isinstance(prev_meta.get("joined"), dict) else {}
    jm = jmap.get(entry_file)
    if not isinstance(jm, dict) or expected_joined <= 0 or jm.get("parts") != ordered_parts or int(jm.get("total_bytes") or 0) != expected_joined: return False
    j_rev, j_oids = str(jm.get("revision") or "").strip(), (jm.get("part_oids") if isinstance(jm.get("part_oids"), dict) else {})
    has_oids = any(str(oid_map.get(p) or "").strip() for p in ordered_parts)
    if revision and j_rev != revision: return False
    if not revision and not has_oids: return False
    if has_oids and any((ro := str(oid_map.get(p) or "").strip()) and str(j_oids.get(p) or "").strip() != ro for p in ordered_parts): return False
    return bool(j_rev or has_oids)

def cmd_resolve():
    repo_id, variant = (os.environ.get("NEXUS_STRATA_REPO") or "").strip(), (os.environ.get("NEXUS_STRATA_VARIANT") or "").strip()
    companion_repo = (os.environ.get("NEXUS_STRATA_COMPANION_REPO") or "").strip()
    spec_mode, vision_mode = (os.environ.get("NEXUS_STRATA_SPEC_MODE") or "auto").strip().lower(), (os.environ.get("NEXUS_STRATA_VISION_MODE") or "off").strip().lower()
    path_file, manifest_file, raw_cache = (os.environ.get("NEXUS_STRATA_PATH_FILE") or "").strip(), (os.environ.get("NEXUS_STRATA_MANIFEST_FILE") or "").strip(), (os.environ.get("NEXUS_STRATA_CACHE_DIR") or "").strip()
    if not repo_id or not path_file: raise ValueError("缺少必要的 NEXUS_STRATA_REPO 或 NEXUS_STRATA_PATH_FILE 环境变量")
    my_uid = os.getuid() if hasattr(os, "getuid") else None
    cache_root = ensure_safe_cache_root(raw_cache if raw_cache else resolve_default_cache_dir(uid=my_uid), my_uid=my_uid, create=True)
    safe_slug = re.sub(r"[^A-Za-z0-9._-]+", "_", repo_id).strip("_")[:100] or "strata_model"
    target_dir = cache_root / safe_slug
    c_res, t_res = _safe_resolve(cache_root), _safe_resolve(target_dir)
    if safe_slug in (".", "..") or target_dir.is_symlink() or c_res is None or t_res is None or t_res.parent != c_res: raise ValueError("Strata 模型缓存子目录非法")
    target_dir.mkdir(mode=0o700, exist_ok=True)
    if os.name == "posix": os.chmod(target_dir, 0o700)
    lock_fd = open_dir_lock(target_dir)
    try:
        from huggingface_hub import HfApi, snapshot_download
        print(f"[Strata 下载] 正在检索主仓库 {repo_id} 文件树（目标档位={variant or '默认'}）...", flush=True)
        repo_files, size_map, oid_map, revision = _repo_metadata_ext(HfApi, repo_id)
        family = (os.environ.get("NEXUS_STRATA_FAMILY") or "").strip().lower()
        entry_file, main_selected, _drafts, vision_files, _toks = select_strata_files(repo_files, variant=variant, spec_mode=spec_mode, vision_mode=vision_mode, file_sizes=size_map, family=family)
        if not entry_file or not main_selected: raise ValueError(f"仓库 {repo_id} 未匹配到可用的 Strata 主权重文件（档位={variant or '默认'}）")
        comp_selected, comp_sizes, comp_oids, comp_rev = [], {}, {}, ""
        if companion_repo:
            print(f"[Strata 下载] 正在检索伴生仓库 {companion_repo}（分词器/草稿件）...", flush=True)
            comp_files, comp_sizes, comp_oids, comp_rev = _repo_metadata_ext(HfApi, companion_repo)
            main_set = set(main_selected)
            comp_selected = [f for f in select_companion_files(comp_files, spec_mode=spec_mode, vision_mode=vision_mode) if f not in main_set]
        prev_meta = _read_pack_meta(target_dir)
        prev_rev = str(prev_meta.get("revision") or "").strip()
        prev_files = prev_meta.get("files") if isinstance(prev_meta.get("files"), dict) else {}
        prev_joined = prev_meta.get("joined") if isinstance(prev_meta.get("joined"), dict) else {}
        part_rels_all = sorted(f for f in main_selected if (pm := PART_RE.fullmatch(f)) and pm.group("full") == entry_file)
        expected_joined = sum(int(size_map.get(f, 0)) for f in part_rels_all) if (part_rels_all and all(int(size_map.get(f, 0)) > 0 for f in part_rels_all)) else 0
        need_join = bool(part_rels_all)
        if part_rels_all:
            joined_path = target_dir / entry_file
            if joined_path.is_file() and not joined_path.is_symlink() and expected_joined > 0 and int(joined_path.stat().st_size) == expected_joined and _can_reuse_joined(prev_meta, entry_file, part_rels_all, revision, oid_map, expected_joined):
                main_selected, need_join = [f for f in main_selected if f not in part_rels_all], False
        prev_part_oids = (prev_joined.get(entry_file) or {}).get("part_oids") if isinstance(prev_joined.get(entry_file), dict) else {}
        existing_on_disk = set()
        for rf in main_selected:
            fp = target_dir / rf
            if fp.is_symlink() and not fp.exists():
                with contextlib.suppress(OSError): fp.unlink()
            elif not rf.endswith(".incomplete") and fp.is_file() and not fp.is_symlink():
                exp_sz, old_oid = int(size_map.get(rf, 0)), (prev_files.get(rf) or (prev_part_oids.get(rf) if isinstance(prev_part_oids, dict) else ""))
                is_part_f = rf in part_rels_all
                rev_chg = bool((revision and ((prev_rev != revision) if is_part_f else (prev_rev and prev_rev != revision))) or (oid_map.get(rf) and ((old_oid != oid_map.get(rf)) if is_part_f else (old_oid and old_oid != oid_map.get(rf)))))
                with contextlib.suppress(OSError):
                    st_sz = int(fp.lstat().st_size)
                    if not rev_chg and ((exp_sz > 0 and st_sz == exp_sz) or (exp_sz <= 0 and st_sz > 0)): existing_on_disk.add(rf)
                    elif rev_chg or (exp_sz > 0 and st_sz != exp_sz):
                        print(f"[Strata 下载][告警] 本地文件 {rf} 与预期不符（预期 {exp_sz} 字节，实际 {st_sz} 字节），清理重下", flush=True)
                        _safe_unlink_in_dir(fp, t_res)
        comp_need_b = sum(int(comp_sizes.get(rf, 0)) for rf in comp_selected if not ((target_dir / rf).is_file() and not (target_dir / rf).is_symlink() and (int(comp_sizes.get(rf, 0)) <= 0 or int((target_dir / rf).lstat().st_size) == int(comp_sizes.get(rf, 0)))))
        shm_files, disk_main_files, shm_dir_used, raw_disk_free, shm_free = [], list(main_selected), "", -1, 0
        with contextlib.suppress(OSError): raw_disk_free = shutil.disk_usage(str(target_dir)).free
        if raw_disk_free >= 0 and _shm_available():
            with contextlib.suppress(OSError):
                shm_free = shutil.disk_usage("/dev/shm").free
                shm_files, disk_main_files = plan_shm_offload(main_selected, size_map, max(0, raw_disk_free - comp_need_b), shm_free, int(detect_available_ram_gb() * (1024 ** 3)), existing_files=existing_on_disk)
        check_disk_headroom(disk_main_files, size_map, raw_disk_free, existing_files=existing_on_disk, comp_need_bytes=comp_need_b, min_buffer_gb=10.0, shm_free_bytes=shm_free, extra_join_bytes=(expected_joined if need_join else 0))
        total_bytes = sum(int(size_map.get(f, 0)) for f in main_selected) + sum(int(comp_sizes.get(f, 0)) for f in comp_selected)
        tracked_files, stop_evt, shm_sub = list(dict.fromkeys(main_selected + comp_selected)), threading.Event(), None
        if shm_files:
            shm_root = ensure_safe_cache_root(os.environ.get("NEXUS_STRATA_SHM_DIR") or str(SHM_ROOT_DEFAULT), my_uid=my_uid, create=True)
            shm_sub = shm_root / safe_slug; shm_sub.mkdir(mode=0o700, exist_ok=True)
            if os.name == "posix": os.chmod(shm_sub, 0o700)
            shm_dir_used = str(shm_sub)
            print(f"[Strata 分载] 自动分载 {len(shm_files)} 个主分片至 /dev/shm：{', '.join(shm_files)}", flush=True)
        def _cur_bytes():
            tot = sum(int(fp.lstat().st_size) for rf in tracked_files if (fp := ((shm_sub / rf) if (shm_sub is not None and rf in shm_files) else (target_dir / rf))).is_file() and not fp.is_symlink())
            for base_d in filter(None, (target_dir, shm_sub)):
                dl_dir = base_d / ".cache" / "huggingface" / "download"
                if dl_dir.is_dir() and not dl_dir.is_symlink():
                    for p in dl_dir.rglob("*.incomplete"):
                        with contextlib.suppress(OSError):
                            if p.is_file() and not p.is_symlink(): tot += int(p.lstat().st_size)
            return min(tot, total_bytes) if total_bytes > 0 else tot
        def _monitor():
            last_b, last_t = _cur_bytes(), time.monotonic()
            while not stop_evt.wait(3.0):
                cur_b, cur_t = _cur_bytes(), time.monotonic()
                print(format_byte_progress(cur_b, total_bytes, max(0.0, (cur_b - last_b) / max(0.1, cur_t - last_t))), flush=True)
                last_b, last_t = cur_b, cur_t
        mon = threading.Thread(target=_monitor, daemon=True); mon.start()
        try:
            if shm_files and shm_sub is not None:
                _snapshot_with_retry(snapshot_download, repo_id, shm_files, shm_sub, revision=revision)
                for rf in shm_files:
                    link = target_dir / rf; link.parent.mkdir(parents=True, exist_ok=True)
                    if link.is_symlink() or link.exists(): link.unlink()
                    os.symlink(str((shm_sub / rf).resolve()), str(link))
            need_disk_dl = [f for f in disk_main_files if f not in existing_on_disk]
            if need_disk_dl: _snapshot_with_retry(snapshot_download, repo_id, need_disk_dl, target_dir, revision=revision)
            if companion_repo and comp_selected: _snapshot_with_retry(snapshot_download, companion_repo, comp_selected, target_dir, revision=comp_rev)
        finally:
            stop_evt.set(); mon.join(timeout=1.0)
        if need_join and part_rels_all:
            print(f"[Strata 拼接] 正在校验并顺序拼接 {len(part_rels_all)} 个分卷为 {entry_file}...", flush=True)
            join_strata_parts(target_dir, entry_file, part_rels_all, expected_bytes=expected_joined, part_sizes=size_map, force_rebuild=True)
        t_real = _safe_resolve(target_dir)
        if t_real is None: raise RuntimeError(f"主权重目标目录解析失败: {target_dir}")
        verify_map = {rf: int(size_map.get(rf, 0)) for rf in main_selected if not (need_join and rf in part_rels_all)}
        if part_rels_all: verify_map[entry_file] = expected_joined
        for rf in comp_selected: verify_map[rf] = int(comp_sizes.get(rf, 0))
        size_verified = _verify_files_exact(target_dir, t_real, shm_sub, set(shm_files), verify_map)
        local_entry = _safe_resolve(target_dir / entry_file)
        if local_entry is None or not local_entry.is_file() or os.path.commonpath([str(t_real), str(local_entry)]) != str(t_real):
            raise RuntimeError(f"主权重下载完成后校验失败: {entry_file}")
        all_drafts = [p for p in tracked_files if DRAFT_RE.search(p) and (target_dir / p).is_file()]
        dmtp5 = next((str((target_dir / p).resolve()) for p in all_drafts if "dmtp5" in p.lower()), "")
        rt_dense = next((p for p in tracked_files if MTP_RT_RE.fullmatch(p) and p.lower().endswith("/dense.bin") and (target_dir / p).is_file()), "")
        mtp_dir = str((target_dir / rt_dense).parent.resolve()) if rt_dense else ""
        engram_f = next((str((target_dir / p).resolve()) for p in tracked_files if ENGRAM_RE.search(p) and (target_dir / p).is_file()), "")
        final_files = list(dict.fromkeys(([entry_file] if part_rels_all else []) + [f for f in tracked_files if not (part_rels_all and f in part_rels_all)]))
        joined_sig = ("joined:" + ",".join(str(oid_map.get(p) or "") for p in part_rels_all)) if part_rels_all else ""
        file_oids = {k: (oid_map.get(k) or comp_oids.get(k) or (joined_sig if k == entry_file else "")) for k in verify_map}
        new_joined = dict(prev_joined)
        if part_rels_all:
            new_joined[entry_file] = {"revision": revision, "parts": part_rels_all, "part_oids": {p: str(oid_map.get(p) or "") for p in part_rels_all}, "total_bytes": expected_joined}
            for p in part_rels_all: file_oids[p] = str(oid_map.get(p) or "")
        manifest = {"model_dir": str(t_real), "main_file": str(local_entry), "tokenizer": _find_tokenizer_path(t_real), "engram_file": engram_f, "dmtp5_file": dmtp5, "mtp_dir": mtp_dir, "draft_file": dmtp5 or (str((target_dir / all_drafts[0]).resolve()) if all_drafts else ""), "mmproj_file": next((str((target_dir / p).resolve()) for p in vision_files if (target_dir / p).is_file()), ""), "shm_dir": shm_dir_used, "files": final_files, "file_oids": file_oids, "requested_variant": variant, "resolved_variant": Path(entry_file).stem, "size_verified": size_verified, "revision": revision}
        with contextlib.suppress(Exception):
            _write_file_atomic(target_dir / PACK_META_NAME, json.dumps({"revision": revision, "files": file_oids, "joined": new_joined}, ensure_ascii=False) + "\n", my_uid=my_uid)
        _write_file_atomic(path_file, str(t_real) + "\n", my_uid=my_uid)
        if manifest_file: _write_file_atomic(manifest_file, json.dumps(manifest, ensure_ascii=False, indent=2) + "\n", my_uid=my_uid)
        v_note = "全量精确字节校验通过" if size_verified else "部分文件缺少元数据长度，仅校验非空"
        print(f"[Strata 下载] 权重下载就绪（共 {len(final_files)} 个文件，{v_note}）：{local_entry}", flush=True)
    finally:
        if lock_fd is not None:
            with contextlib.suppress(OSError): os.close(lock_fd)

if __name__ == "__main__":
    cmd_resolve()
