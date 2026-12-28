"""星穹算力台：Strata 模型权重/伴生仓统一归拢下载器、分卷拼接器与大内存安全 /dev/shm 分载器。"""
import contextlib, fnmatch, glob, json, os, re, shutil, sys, tempfile, threading, time
from pathlib import Path

# __NEXUS_HF_RETRY__
if "hf_fetch" not in globals():
    def hf_fetch(operation):
        return operation(token=False)

DL_LOCK_NAME = ".nexus_download.lock"
SHM_ROOT_DEFAULT = Path("/dev/shm/colab-nexus-strata-shm")
SHARD_RE = re.compile(r"^(?P<base>.+)-(?P<idx>\d{5})-of-(?P<total>\d{5})\.(?P<ext>gguf|strata)$", re.IGNORECASE)
PART_RE = re.compile(r"^(?P<full>.+\.strata)\.part-(?P<suf>[a-z]{2})$", re.IGNORECASE)
DRAFT_RE = re.compile(r"(?:^|[/_.-])(?:dmtp\d*|mtp|dflash\d*|dfly[\d.]*|dspark|draft|eagle)(?:$|[/_.-])", re.IGNORECASE)
ENGRAM_RE = re.compile(r"(?:^|[/_.-])engram(?:$|[/_.-])", re.IGNORECASE)
VISION_RE = re.compile(r"(?:^|[/_.-])(?:mmproj|vision|projector)(?:$|[/_.-])", re.IGNORECASE)
EXCLUDE_MAIN_RE = re.compile(r"(?:^|[/_.-])(?:imatrix|lora|adapter|patch|vocab|key)(?:$|[/_.-])", re.IGNORECASE)
TOK_NAMES = {"tokenizer.json", "tokenizer_config.json", "tokenizer.model", "tekken.json", "special_tokens_map.json", "config.json", "generation_config.json", "params.json", "chat_template.jinja", "chat_template.json"}
FALLBACK_VARIANTS = ("IQ2_S", "IQ2_CH", "SQ-96", "IQ1_S", "CHiPS-Compact", "Compact", "IQ2_XS", "IQ3_XXS", "IQ3_S", "Q2_0", "Q4_K_M", "Ultra")


def _safe_resolve(path):
    try:
        return Path(path).resolve()
    except (OSError, RuntimeError):
        return None


def _has_symlink_in_chain(path):
    for cur in (Path(path), *Path(path).parents):
        try:
            if cur.is_symlink():
                return True
        except OSError:
            return True
    return False


def resolve_default_cache_dir(env=None, uid=None):
    """返回统一 Strata 模型缓存根：$HOME/.cache/colab-nexus/strata_models，非安全家目录回退 /tmp 私有目录。"""
    src = os.environ if env is None else env
    my_uid = uid if uid is not None else (os.getuid() if hasattr(os, "getuid") else None)
    h = (src.get("HOME") or "").strip()
    h_norm = h.rstrip("/\\") if len(h) > 1 else h
    if h_norm:
        hp = Path(h_norm)
        if hp.is_absolute() and ".." not in hp.parts and not h_norm.startswith("//") and hp not in (Path("/"), Path("/tmp")) and not _has_symlink_in_chain(hp) and hp.is_dir():
            if uid is not None or my_uid is None or hp.lstat().st_uid == my_uid:
                return hp / ".cache" / "colab-nexus" / "strata_models"
    u = my_uid if my_uid is not None else 0
    return Path(f"/tmp/colab-nexus-strata-models-{u}") if (uid is not None or os.name == "posix") else Path(tempfile.gettempdir()) / f"colab-nexus-strata-models-{u}"


def ensure_safe_cache_root(raw_path, my_uid=None, create=True):
    raw = str(raw_path or "").strip()
    if not raw:
        raise ValueError("Strata 模型缓存根目录为空")
    norm = raw.rstrip("/\\") if len(raw) > 1 else raw
    root = Path(norm)
    if not root.is_absolute() or ".." in root.parts or norm.startswith("//") or root in (Path("/"), Path("/tmp")):
        raise ValueError("Strata 模型缓存根目录非法")
    uid = my_uid if my_uid is not None else (os.getuid() if hasattr(os, "getuid") else None)
    chain = list(reversed((root, *root.parents)))
    for anc in chain:
        if anc.is_symlink():
            raise ValueError(f"模型缓存路径存在非法符号链接: {anc}")
        if anc != root and anc.exists() and uid is not None and (anc.lstat().st_mode & 0o1000) == 0 and (anc.lstat().st_mode & 0o002) != 0:
            raise ValueError(f"模型缓存父目录允许他人写入: {anc}")
    if create:
        for d in (p for p in chain if not p.exists()):
            if d.is_symlink():
                raise ValueError(f"模型缓存目录存在符号链接: {d}")
            d.mkdir(mode=0o700, exist_ok=True)
            if os.name == "posix":
                os.chmod(d, 0o700)
    if root.is_symlink() or not root.is_dir():
        raise ValueError("模型缓存根目录不存在或非合法目录")
    if uid is not None:
        st = root.lstat()
        if st.st_uid != uid or (st.st_mode & 0o022) != 0:
            raise ValueError("模型缓存根目录属主或权限异常")
    return root


def open_dir_lock(d):
    try:
        import fcntl
    except ImportError:
        return None
    fd = os.open(str(Path(d) / DL_LOCK_NAME), os.O_RDWR | os.O_CREAT | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_BINARY", 0), 0o600)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX)
    except OSError:
        os.close(fd)
        raise
    return fd


def _write_file_atomic(dest_path, text, my_uid=None):
    pf = Path(dest_path)
    if _has_symlink_in_chain(pf.parent) or pf.is_symlink():
        raise ValueError(f"输出文件存在符号链接: {pf}")
    if my_uid is not None and pf.parent.exists():
        st_p = pf.parent.lstat()
        if st_p.st_uid not in (0, my_uid) or (st_p.st_mode & 0o002) != 0:
            raise ValueError("输出文件父目录属主或权限异常")
    tmp_path = None
    try:
        with tempfile.NamedTemporaryFile(dir=str(pf.parent), prefix=f".{pf.name}.", suffix=".tmp", delete=False) as tf:
            tmp_path = tf.name
            if os.name == "posix":
                os.chmod(tmp_path, 0o600)
            tf.write(text.encode("utf-8"))
        os.replace(tmp_path, pf)
        tmp_path = None
    finally:
        if tmp_path:
            with contextlib.suppress(OSError):
                os.unlink(tmp_path)


def _norm_repo_files(repo_files):
    return sorted({p for raw in (repo_files or []) if (p := str(raw or "").strip().replace("\\", "/")) and not p.startswith("/") and ".." not in p.split("/")})


def _match_variant(text, variant, strict=True):
    vl, low = (variant or "").strip().lower(), (text or "").lower()
    if not vl:
        return False
    if any(c in vl for c in "*?["):
        return fnmatch.fnmatch(low, vl) or fnmatch.fnmatch(low.rsplit("/", 1)[-1], vl)
    return bool(re.search(r"(?:^|[^a-z0-9])" + re.escape(vl) + r"(?:$|[^a-z0-9])", low)) if strict else (vl in low)


def _is_tok_or_cfg(rel_path):
    low = rel_path.lower()
    return low.rsplit("/", 1)[-1] in TOK_NAMES or low.startswith("tokenizer/")


def select_strata_files(repo_files, variant="", spec_mode="auto", vision_mode="off", file_sizes=None):
    """按变体筛选主权重（支持多片 GGUF 共享分片拉齐、Ling32 .strata.part-aa/ab 分卷及同仓 Engram-IQ4_NL/草稿/视觉）。"""
    clean = _norm_repo_files(repo_files)
    tok_files = [p for p in clean if _is_tok_or_cfg(p)]
    draft_files = [p for p in clean if p.lower().endswith((".gguf", ".strata")) and DRAFT_RE.search(p)]
    vision_files = [p for p in clean if p.lower().endswith((".gguf", ".strata")) and VISION_RE.search(p)]
    engram_files = [p for p in clean if p.lower().endswith((".gguf", ".strata")) and ENGRAM_RE.search(p) and not SHARD_RE.fullmatch(p)]
    part_groups = {}
    for p in clean:
        if (pm := PART_RE.fullmatch(p)):
            part_groups.setdefault(pm.group("full"), []).append(p)
    mains = [p for p in clean if p.lower().endswith((".gguf", ".strata")) and not p.lower().endswith(".key.gguf") and not DRAFT_RE.search(p) and not VISION_RE.search(p) and not EXCLUDE_MAIN_RE.search(p) and not (ENGRAM_RE.search(p) and not SHARD_RE.fullmatch(p))]
    if not mains and not part_groups:
        return "", [], [], [], tok_files
    buckets, singles, all_shards = {}, [], []
    for full_name, parts in sorted(part_groups.items()):
        ordered_p = sorted(parts)
        singles.append({"key": full_name, "entry": full_name, "files": ordered_p, "total": len(ordered_p), "ext": "strata", "parts": ordered_p})
    for p in mains:
        if (m := SHARD_RE.fullmatch(p)):
            idx, tot, ext, base = int(m.group("idx")), int(m.group("total")), m.group("ext").lower(), m.group("base")
            all_shards.append((p, base, idx, tot, ext))
            b = buckets.setdefault((base.lower(), ext), {"base": base, "ext": ext, "total": tot, "shards": {}})
            b["shards"][idx], b["total"] = p, max(b["total"], tot)
        else:
            singles.append({"key": p, "entry": p, "files": [p], "total": 1, "ext": p.rsplit(".", 1)[-1].lower()})
    groups = list(singles)
    has_shard1 = any(1 in b["shards"] for b in buckets.values())
    for b in buckets.values():
        if has_shard1 and 1 not in b["shards"]:
            continue
        sm, tot, ext = dict(b["shards"]), int(b["total"]), b["ext"]
        if len(sm) < tot:
            for miss_idx in range(1, tot + 1):
                if miss_idx in sm:
                    continue
                cands = [sp for sp, _sb, si, st, se in all_shards if si == miss_idx and st == tot and se == ext and sp not in sm.values()]
                if len(cands) == 1:
                    sm[miss_idx] = cands[0]
                elif len(cands) > 1:
                    shared = [c for c in cands if any(k in c.lower() for k in ("shared", "ple", "embed", "common"))]
                    sm[miss_idx] = sorted(shared or cands, key=lambda x: (len(x), x.lower()))[0]
        ordered = [sm[i] for i in sorted(sm.keys())]
        groups.append({"key": b["base"], "entry": sm.get(1, ordered[0]), "files": ordered, "total": tot, "ext": ext})
    groups.sort(key=lambda g: (len(g["entry"]), g["entry"].lower()))
    # 过滤掉 strata-dsv41 不支持的 Engram-Q2_K/Q3_K 7 分片组，优先匹配带 IQ4_NL 标准分片组
    valid_groups = [g for g in groups if not re.search(r"engram[-_]?q[23]_k", g["key"], re.IGNORECASE)] or groups
    pick = lambda tag: next((g for g in valid_groups if _match_variant(g["key"], tag, True)), None) or next((g for g in valid_groups if _match_variant(g["key"], tag, False)), None)
    chosen = (pick(variant) if variant else None) or next((g for fb in FALLBACK_VARIANTS if (g := pick(fb)) is not None), None) or valid_groups[0]
    sel_engrams = []
    if engram_files and not any(ENGRAM_RE.search(f) for f in chosen["files"]):
        iq4 = [e for e in engram_files if "iq4_nl" in e.lower()]
        q8 = [e for e in engram_files if "q8_0" in e.lower()]
        sel_engrams = (iq4 or q8 or engram_files)[:1]
    sel_drafts = draft_files if (spec_mode or "auto").strip().lower() != "off" else []
    sel_vision = vision_files if (vision_mode or "off").strip().lower() == "on" else []
    return chosen["entry"], list(dict.fromkeys(chosen["files"] + sel_engrams + tok_files + sel_drafts + sel_vision)), sel_drafts, sel_vision, tok_files


def select_companion_files(comp_files, spec_mode="auto", vision_mode="off"):
    clean = _norm_repo_files(comp_files)
    picked = [p for p in clean if _is_tok_or_cfg(p)]
    if (spec_mode or "auto").strip().lower() != "off":
        picked += [p for p in clean if p.lower().endswith((".strata", ".gguf")) and DRAFT_RE.search(p)]
    if (vision_mode or "off").strip().lower() == "on":
        picked += [p for p in clean if p.lower().endswith((".strata", ".gguf")) and VISION_RE.search(p)]
    return list(dict.fromkeys(picked))


def plan_shm_offload(files, size_map, disk_free_bytes, shm_free_bytes, avail_ram_bytes, min_disk_headroom_gb=30.0, min_ram_headroom_gb=65.0):
    """当超大模型（如 763B）总字节逼近根盘可用空间，且 /dev/shm 与宿主机内存充裕时，规划最多 2 个非首片大主干分片分载至 /dev/shm。"""
    gib = 1024 ** 3
    total_b = sum(int(size_map.get(f, 0)) for f in files)
    if total_b <= 0 or (disk_free_bytes - total_b) >= int(min_disk_headroom_gb * gib):
        return [], list(files)
    if shm_free_bytes < int(30.0 * gib) or avail_ram_bytes < int((min_ram_headroom_gb + 30.0) * gib):
        return [], list(files)
    # 仅挑选可软链的非首片（idx >= 2）GGUF 路由专家分片（不搬分片 1、不搬 103G Engram、不搬元数据）
    cands = []
    for f in files:
        if (m := SHARD_RE.fullmatch(f)) and int(m.group("idx")) >= 2 and not ENGRAM_RE.search(f):
            sz = int(size_map.get(f, 0))
            if int(15.0 * gib) <= sz <= int(50.0 * gib):
                cands.append((int(m.group("idx")), sz, f))
    cands.sort(key=lambda x: (-x[1], -x[0]))
    offload, off_bytes = [], 0
    max_off = min(int(shm_free_bytes * 0.85), max(0, avail_ram_bytes - int(min_ram_headroom_gb * gib)))
    for _idx, sz, f in cands:
        if len(offload) >= 2:
            break
        if off_bytes + sz <= max_off:
            offload.append(f)
            off_bytes += sz
            if (disk_free_bytes - (total_b - off_bytes)) >= int(min_disk_headroom_gb * gib):
                break
    off_set = set(offload)
    return offload, [f for f in files if f not in off_set]


def join_strata_parts(target_dir, full_rel, part_rels):
    """按 ling32_family.join_parts 契约顺序拼接 .strata.part-aa/ab 为完整 .strata 文件，每片拼完立即删除释放峰值磁盘。"""
    dst = Path(target_dir) / full_rel
    if dst.is_file() and not dst.is_symlink() and dst.stat().st_size > 0:
        for pr in part_rels:
            with contextlib.suppress(OSError):
                (Path(target_dir) / pr).unlink()
        return dst
    tmp = dst.with_name(dst.name + ".joining")
    with open(tmp, "wb") as out:
        for pr in part_rels:
            pp = Path(target_dir) / pr
            with open(pp, "rb") as src:
                while (buf := src.read(16 << 20)):
                    out.write(buf)
            out.flush()
            with contextlib.suppress(OSError):
                pp.unlink()
        out.flush()
        os.fsync(out.fileno())
    os.replace(tmp, dst)
    return dst


def _repo_metadata(api_cls, repo_id):
    size_map, files = {}, []
    try:
        info = hf_fetch(lambda **auth: api_cls(**auth).repo_info(repo_id=repo_id, files_metadata=True))
        for sib in (getattr(info, "siblings", None) or []):
            if not (rf := getattr(sib, "rfilename", None)):
                continue
            files.append(str(rf))
            sz = getattr(sib, "size", None)
            if sz is None and (lfs := getattr(sib, "lfs", None)):
                sz = lfs.get("size") if isinstance(lfs, dict) else getattr(lfs, "size", 0)
            size_map[str(rf)] = int(sz or 0)
    except Exception:
        files = list(hf_fetch(lambda **auth: api_cls(**auth).list_repo_files(repo_id=repo_id)))
    return files, size_map


def _snapshot_with_retry(snapshot_fn, repo_id, files, local_dir, sleep_fn=time.sleep):
    if not files:
        return
    pats = [glob.escape(f) if any(c in f for c in "*?[") else f for f in files]
    workers = 8 if (os.environ.get("HF_TOKEN") or os.environ.get("HUGGING_FACE_HUB_TOKEN") or "").strip() else 4
    for attempt in range(3):
        try:
            hf_fetch(lambda **auth: snapshot_fn(repo_id=repo_id, allow_patterns=pats, local_dir=str(local_dir), max_workers=workers, **auth))
            return
        except Exception as exc:
            err_s = f"{type(exc).__name__} {exc}".lower()
            if any(k in err_s for k in ("gatedrepo", "gated repo", "401", "403", "access to model")):
                raise RuntimeError(f"门控模型拦截：目标仓库 {repo_id} 需要访问授权，请配置有效 HF_TOKEN 后重试。") from exc
            if any(k in err_s for k in ("404", "repositorynotfound", "repository not found")) or attempt >= 2:
                raise
            if any(k in err_s for k in ("429", "too many requests", "cas client error", "xet")):
                os.environ["HF_HUB_DISABLE_XET"], os.environ["HF_HUB_ENABLE_HF_TRANSFER"], workers = "1", "0", 2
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
            if ln.startswith("MemAvailable:"):
                avail_b = int(ln.split()[1]) * 1024
            elif ln.startswith("MemTotal:"):
                total_b = int(ln.split()[1]) * 1024
    if avail_b <= 0:
        avail_b = total_b
    for max_p, cur_p in ((Path(cgroup_v2_dir) / "memory.max", Path(cgroup_v2_dir) / "memory.current"), (Path(cgroup_v1_dir) / "memory.limit_in_bytes", Path(cgroup_v1_dir) / "memory.usage_in_bytes")):
        with contextlib.suppress(OSError, ValueError):
            if max_p.is_file() and cur_p.is_file() and (raw_max := max_p.read_text(encoding="ascii", errors="ignore").strip()).isdigit():
                lim, cur = int(raw_max), int(cur_p.read_text(encoding="ascii", errors="ignore").strip())
                if 0 < lim < (total_b or (1 << 50)):
                    avail_b = min(avail_b, max(0, lim - cur)) if avail_b > 0 else max(0, lim - cur)
                    break
    return round(avail_b / (1024 ** 3), 2) if avail_b > 0 else 0.0


def decide_low_ram(low_ram_mode, avail_ram_gb, min_ram_gb=0.0, low_ram_min_gb=0.0):
    mode = (low_ram_mode or "auto").strip().lower()
    if mode == "on":
        return True
    if mode == "off":
        return False
    return bool(avail_ram_gb > 0 and min_ram_gb > 0 and avail_ram_gb < min_ram_gb)


def _find_tokenizer_path(model_dir):
    base = Path(model_dir)
    if (base / "tokenizer").is_dir():
        return str((base / "tokenizer").resolve())
    return str(base.resolve())


def cmd_resolve():
    repo_id, variant = (os.environ.get("NEXUS_STRATA_REPO") or "").strip(), (os.environ.get("NEXUS_STRATA_VARIANT") or "").strip()
    companion_repo = (os.environ.get("NEXUS_STRATA_COMPANION_REPO") or "").strip()
    spec_mode, vision_mode = (os.environ.get("NEXUS_STRATA_SPEC_MODE") or "auto").strip().lower(), (os.environ.get("NEXUS_STRATA_VISION_MODE") or "off").strip().lower()
    path_file, manifest_file, raw_cache = (os.environ.get("NEXUS_STRATA_PATH_FILE") or "").strip(), (os.environ.get("NEXUS_STRATA_MANIFEST_FILE") or "").strip(), (os.environ.get("NEXUS_STRATA_CACHE_DIR") or "").strip()
    if not repo_id or not path_file:
        raise ValueError("缺少必要的 NEXUS_STRATA_REPO 或 NEXUS_STRATA_PATH_FILE 环境变量")
    my_uid = os.getuid() if hasattr(os, "getuid") else None
    cache_root = ensure_safe_cache_root(raw_cache if raw_cache else resolve_default_cache_dir(uid=my_uid), my_uid=my_uid, create=True)
    safe_slug = re.sub(r"[^A-Za-z0-9._-]+", "_", repo_id).strip("_")[:100] or "strata_model"
    target_dir = cache_root / safe_slug
    c_res, t_res = _safe_resolve(cache_root), _safe_resolve(target_dir)
    if safe_slug in (".", "..") or target_dir.is_symlink() or c_res is None or t_res is None or t_res.parent != c_res:
        raise ValueError("Strata 模型缓存子目录非法")
    target_dir.mkdir(mode=0o700, exist_ok=True)
    if os.name == "posix":
        os.chmod(target_dir, 0o700)
    lock_fd = open_dir_lock(target_dir)
    try:
        from huggingface_hub import HfApi, snapshot_download
        print(f"[Strata 下载] 正在检索主仓库 {repo_id} 文件树（目标档位={variant or '默认'}）...", flush=True)
        repo_files, size_map = _repo_metadata(HfApi, repo_id)
        entry_file, main_selected, _drafts, vision_files, _toks = select_strata_files(repo_files, variant=variant, spec_mode=spec_mode, vision_mode=vision_mode, file_sizes=size_map)
        if not entry_file or not main_selected:
            raise ValueError(f"仓库 {repo_id} 未匹配到可用的 Strata 主权重文件（档位={variant or '默认'}）")
        comp_selected, comp_sizes = [], {}
        if companion_repo:
            print(f"[Strata 下载] 正在检索伴生仓库 {companion_repo}（分词器/草稿件）...", flush=True)
            comp_files, comp_sizes = _repo_metadata(HfApi, companion_repo)
            comp_selected = select_companion_files(comp_files, spec_mode=spec_mode, vision_mode=vision_mode)
        # 若分卷已在上次部署拼接为完整成品文件，剔除原始 .part-* 避免二次重载重复拉取数十 GB
        part_rels_all = [f for f in main_selected if (pm := PART_RE.fullmatch(f)) and pm.group("full") == entry_file]
        need_join = bool(part_rels_all)
        if part_rels_all:
            expected_joined = sum(int(size_map.get(f, 0)) for f in part_rels_all)
            joined_path = target_dir / entry_file
            if joined_path.is_file() and not joined_path.is_symlink() and joined_path.stat().st_size > 0 and (expected_joined <= 0 or joined_path.stat().st_size >= expected_joined):
                main_selected = [f for f in main_selected if f not in part_rels_all]
                need_join = False
        # 检查是否需要大内存 /dev/shm 分载（仅在根盘余量吃紧且 /dev/shm 与宿主机内存宽裕时自动触发）
        shm_files, disk_main_files, shm_dir_used = [], list(main_selected), ""
        if os.name == "posix" and Path("/dev/shm").is_dir() and os.access("/dev/shm", os.W_OK):
            with contextlib.suppress(OSError):
                disk_free = shutil.disk_usage(str(target_dir)).free
                shm_free = shutil.disk_usage("/dev/shm").free
                avail_ram_b = int(detect_available_ram_gb() * (1024 ** 3))
                shm_files, disk_main_files = plan_shm_offload(main_selected, size_map, disk_free, shm_free, avail_ram_b)
        total_bytes = sum(int(size_map.get(f, 0)) for f in main_selected) + sum(int(comp_sizes.get(f, 0)) for f in comp_selected)
        tracked_files, stop_evt = list(dict.fromkeys(main_selected + comp_selected)), threading.Event()
        shm_sub = None
        if shm_files:
            shm_root = ensure_safe_cache_root(os.environ.get("NEXUS_STRATA_SHM_DIR") or str(SHM_ROOT_DEFAULT), my_uid=my_uid, create=True)
            shm_sub = shm_root / safe_slug
            shm_sub.mkdir(mode=0o700, exist_ok=True)
            if os.name == "posix":
                os.chmod(shm_sub, 0o700)
            shm_dir_used = str(shm_sub)
            print(f"[Strata 分载] 检测到超大权重且 /dev/shm 内存盘宽裕，自动分载 {len(shm_files)} 个主分片至内存盘：{', '.join(shm_files)}", flush=True)
        def _cur_bytes():
            tot = 0
            for rf in tracked_files:
                fp = (shm_sub / rf) if (shm_sub is not None and rf in shm_files) else (target_dir / rf)
                if fp.is_file() and not fp.is_symlink():
                    tot += int(fp.lstat().st_size)
            for base_d in filter(None, (target_dir, shm_sub)):
                dl_dir = base_d / ".cache" / "huggingface" / "download"
                if dl_dir.is_dir() and not dl_dir.is_symlink():
                    for p in dl_dir.rglob("*.incomplete"):
                        with contextlib.suppress(OSError):
                            if p.is_file() and not p.is_symlink():
                                tot += int(p.lstat().st_size)
            return min(tot, total_bytes) if total_bytes > 0 else tot
        def _monitor():
            last_b, last_t = _cur_bytes(), time.monotonic()
            while not stop_evt.wait(3.0):
                cur_b, cur_t = _cur_bytes(), time.monotonic()
                print(format_byte_progress(cur_b, total_bytes, max(0.0, (cur_b - last_b) / max(0.1, cur_t - last_t))), flush=True)
                last_b, last_t = cur_b, cur_t
        mon = threading.Thread(target=_monitor, daemon=True)
        mon.start()
        try:
            if shm_files and shm_sub is not None:
                _snapshot_with_retry(snapshot_download, repo_id, shm_files, shm_sub)
                for rf in shm_files:
                    link = target_dir / rf
                    link.parent.mkdir(parents=True, exist_ok=True)
                    if link.is_symlink() or link.exists():
                        link.unlink()
                    os.symlink(str((shm_sub / rf).resolve()), str(link))
            _snapshot_with_retry(snapshot_download, repo_id, disk_main_files, target_dir)
            if companion_repo and comp_selected:
                _snapshot_with_retry(snapshot_download, companion_repo, comp_selected, target_dir)
        finally:
            stop_evt.set()
            mon.join(timeout=1.0)
        if need_join and part_rels_all:
            print(f"[Strata 拼接] 正在顺序拼接 {len(part_rels_all)} 个分卷为 {entry_file}（边拼边删释放峰值磁盘）...", flush=True)
            join_strata_parts(target_dir, entry_file, sorted(part_rels_all))
        local_entry, t_real = _safe_resolve(target_dir / entry_file), _safe_resolve(target_dir)
        if t_real is None or local_entry is None or not local_entry.is_file() or os.path.commonpath([str(t_real), str(local_entry)]) != str(t_real):
            raise RuntimeError(f"主权重下载完成后校验失败: {entry_file}")
        all_drafts = [p for p in tracked_files if DRAFT_RE.search(p) and (target_dir / p).is_file()]
        dmtp5 = next((str((target_dir / p).resolve()) for p in all_drafts if "dmtp5" in p.lower()), "")
        engram_f = next((str((target_dir / p).resolve()) for p in tracked_files if ENGRAM_RE.search(p) and (target_dir / p).is_file()), "")
        manifest = {
            "model_dir": str(t_real), "main_file": str(local_entry), "tokenizer": _find_tokenizer_path(t_real),
            "engram_file": engram_f, "dmtp5_file": dmtp5,
            "draft_file": dmtp5 or (str((target_dir / all_drafts[0]).resolve()) if all_drafts else ""),
            "mmproj_file": next((str((target_dir / p).resolve()) for p in vision_files if (target_dir / p).is_file()), ""),
            "shm_dir": shm_dir_used, "files": tracked_files,
        }
        _write_file_atomic(path_file, str(t_real) + "\n", my_uid=my_uid)
        if manifest_file:
            _write_file_atomic(manifest_file, json.dumps(manifest, ensure_ascii=False, indent=2) + "\n", my_uid=my_uid)
        print(f"[Strata 下载] 权重下载就绪（共 {len(tracked_files)} 个文件）：{local_entry}", flush=True)
    finally:
        if lock_fd is not None:
            with contextlib.suppress(OSError):
                os.close(lock_fd)


if __name__ == "__main__":
    cmd_resolve()
