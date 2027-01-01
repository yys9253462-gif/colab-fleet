import contextlib, errno, glob, os, re, shutil, sys, tempfile, threading, time
from pathlib import Path

EXCLUDE_TOKEN_RE = re.compile(r"(?:^|[/_.-])(?:patch|draft|dflash|lora|adapter|mtp|dspark|eagle|mmproj|vocab|key)(?:$|[/_.-])", re.IGNORECASE)
DFLASH_TOKEN_RE = re.compile(r"(?:^|[/_.-])dflash(?:$|[/_.-])", re.IGNORECASE)
DFLASH_PREF_ORDER = ("Q4_0", "Q4_K_M", "Q4_K", "NVFP4", "Q8_0", "BF16")
SHARD_RE = re.compile(r"^(?P<base>.+)-(?P<idx>\d{5})-of-(?P<total>\d{5})\.gguf$", re.IGNORECASE)
MAIN_WEIGHT_MIN_BYTES, TINY_PATCH_MAX_BYTES = 2 * (1024 ** 3), 100 * 1024 * 1024
FALLBACK_ORDER = ("Q4_K_M", "Q4_K_S", "IQ4_XS", "Q5_K_M", "Q3_K_M", "IQ3_S", "Q2_K", "IQ2_XXS", "UD-IQ1_M", "UD-IQ1_S", "IQ1_S", "IQ1_M", "Q6_K", "Q8_0")
DL_LOCK_NAME, LEGACY_CACHE_ROOT, DEFAULT_UNKNOWN_MIN_FREE_BYTES = ".nexus_download.lock", "/tmp/nexus_gguf_models", 2 * (1024 ** 3)

def _safe_resolve(path):
    try: return Path(path).resolve()
    except (OSError, RuntimeError): return None
def _resolve_unknown_min_free_bytes():
    raw = (os.environ.get("NEXUS_MIN_UNKNOWN_FREE_BYTES") or "").strip()
    try: return v if raw and (v := int(raw)) > 0 else DEFAULT_UNKNOWN_MIN_FREE_BYTES
    except ValueError: return DEFAULT_UNKNOWN_MIN_FREE_BYTES
def _phys_size(st):
    blk = getattr(st, "st_blocks", None)
    return min(st.st_size, blk * 512) if blk is not None else st.st_size
def is_excluded(rel_path):
    low = rel_path.lower()
    return not low.endswith(".gguf") or low.endswith(".key.gguf") or any(t in low for t in ("mmproj", "imatrix", "projector", "-lora")) or bool(EXCLUDE_TOKEN_RE.search(low))
def match_quant(text, tag, strict=True):
    ct = (tag or "").strip().lower()
    if not ct: return False
    low = (text or "").lower()
    return bool(re.search(r"(?:^|[^a-z0-9])" + re.escape(ct) + r"(?:$|[^a-z0-9])", low)) if strict else (ct in low)

def select_gguf_files(repo_files, preferred_quant="", file_sizes=None):
    clean = [norm for raw in repo_files for norm in (str(raw or "").strip().replace("\\", "/"),) if norm and not norm.startswith("/") and ".." not in norm.split("/") and not is_excluded(norm)]
    if not clean: return "", [], ""
    buckets, groups = {}, []
    for p in sorted(set(clean)):
        if (m := SHARD_RE.fullmatch(p)):
            base, idx, total = m.group("base"), int(m.group("idx")), int(m.group("total"))
            b = buckets.setdefault(base.lower(), {"base": base, "totals": set(), "shards": {}, "dups": [], "bad": []})
            b["totals"].add(total)
            if total <= 0 or idx < 1 or idx > total: b["bad"].append(p)
            elif idx in b["shards"]: b["dups"].append(idx)
            else: b["shards"][idx] = p
        else:
            groups.append({"group_key": p[:-5], "entry_file": p, "files": [p], "is_complete": True, "is_sharded": False, "missing": [], "total": 1, "total_bytes": int((file_sizes or {}).get(p, 0) or 0)})
    for b in buckets.values():
        sm, tots = b["shards"], sorted(b["totals"])
        idxs, tot = sorted(sm.keys()), (tots[0] if len(tots) == 1 else (max(tots) if tots else 0))
        files = [sm[i] for i in idxs] + list(b["bad"])
        missing = [i for i in range(1, tot + 1) if i not in sm] if tot > 0 else []
        ok = len(tots) == 1 and tot > 0 and not b["dups"] and not b["bad"] and 1 in sm and len(sm) == tot and idxs == list(range(1, tot + 1))
        groups.append({"group_key": b["base"], "entry_file": sm.get(1, files[0]), "files": files, "is_complete": ok, "is_sharded": True, "missing": missing, "total": tot, "conflict": len(tots) > 1 or bool(b["dups"]) or bool(b["bad"]), "total_bytes": sum(int((file_sizes or {}).get(fp, 0) or 0) for fp in files)})
    if file_sizes and any(int(g["total_bytes"]) >= MAIN_WEIGHT_MIN_BYTES for g in groups):
        groups = [g for g in groups if g["is_sharded"] or int(g["total_bytes"]) == 0 or int(g["total_bytes"]) >= TINY_PATCH_MAX_BYTES] or groups
    complete = sorted([g for g in groups if g["is_complete"]], key=lambda g: (len(g["entry_file"]), g["entry_file"].lower()))
    if not complete:
        desc = "；".join(f"{g['group_key']}（声明共 {g['total']} 片，缺失第 {g['missing']} 片）" if g.get("missing") else f"{g['group_key']}（分片元信息冲突/不完整，已得 {len(g['files'])}/{g['total']} 片）" for g in groups[:4])
        raise ValueError(f"仓库 GGUF 主权重分片尚未同步完整，已拒绝下载缺片组：{desc}")
    pick = lambda tag: next((g for g in complete if match_quant(g["group_key"], tag, True)), None) or next((g for g in complete if match_quant(g["group_key"], tag, False)), None)
    pref = (preferred_quant or "").strip()
    if pref and (h := pick(pref)): return h["entry_file"], list(h["files"]), pref
    incomp_pref = pref and any(not g["is_complete"] and (match_quant(g["group_key"], pref, True) or match_quant(g["group_key"], pref, False)) for g in groups)
    fb_reason = f"仓库 {pref} 分片不完整，已自动回退" if incomp_pref else f"仓库无 {pref}，已自动回退"
    for fb in FALLBACK_ORDER:
        if (h := pick(fb)): return h["entry_file"], list(h["files"]), (f"{fb}（{fb_reason}）" if pref else fb)
    return complete[0]["entry_file"], list(complete[0]["files"]), (f"默认可用主权重（{fb_reason}）" if pref else "默认可用主权重")

def select_dflash_draft_file(repo_files, preferred_quant="", file_sizes=None):
    """在同仓库中匹配非分片、非 mmproj/key 的 DFlash 加速草稿权重，默认 4-bit 紧凑优先，高配显式 Q8_0/BF16 时跟档。"""
    cands = [(n, int((file_sizes or {}).get(n, 0) or 0)) for raw in repo_files for n in (str(raw or "").strip().replace("\\", "/"),)
             if n and not n.startswith("/") and ".." not in n.split("/") and n.lower().endswith(".gguf") and not n.lower().endswith(".key.gguf")
             and not any(t in n.lower() for t in ("mmproj", "imatrix", "projector", "-lora")) and not SHARD_RE.fullmatch(n) and DFLASH_TOKEN_RE.search(n.lower())]
    if not cands: return ""
    pref = (preferred_quant or "").strip().upper()
    order = (("Q8_0",) + DFLASH_PREF_ORDER) if pref in ("Q8_0", "BF16", "F16") else DFLASH_PREF_ORDER
    cands.sort(key=lambda it: (it[1] if it[1] > 0 else (1 << 60), len(it[0]), it[0].lower()))
    return next((p for tag in order for p, _ in cands if match_quant(p[:-5], tag, True)), cands[0][0])

def dir_bytes(root_path):
    """统计目录真实磁盘占用字节（POSIX 按 min(st_size, st_blocks*512) 避免稀疏半截文件虚算，跳过软链与锁文件）。"""
    total = 0
    with contextlib.suppress(OSError):
        for dp, _dn, fns in os.walk(str(root_path)):
            for fn in fns:
                if fn != DL_LOCK_NAME:
                    with contextlib.suppress(OSError):
                        st = os.lstat(os.path.join(dp, fn))
                        if (st.st_mode & 0o170000) == 0o100000:
                            total += _phys_size(st)
    return total

def _safe_existing_bytes(target_dir, file_items):
    """按选定文件清单统计真实已落盘物理字节：拦截父目录软链逃逸，精确校对体积并按 st_blocks 防稀疏虚抵。"""
    target_res = _safe_resolve(target_dir)
    if target_res is None: return 0
    t_str, total = str(target_res), 0
    for rf, expected_sz in file_items:
        norm = str(rf or "").strip().replace("\\", "/")
        if not norm or norm.startswith("/") or ".." in norm.split("/"): continue
        cur, bad = target_dir, False
        for part in (s for s in norm.split("/") if s and s != "."):
            cur = cur / part
            try:
                if cur.is_symlink(): bad = True; break
            except OSError: bad = True; break
        if bad or (fp_res := _safe_resolve(cur)) is None: continue
        with contextlib.suppress(OSError, ValueError):
            if os.path.commonpath([t_str, str(fp_res)]) == t_str:
                st = cur.lstat()
                if (st.st_mode & 0o170000) == 0o100000 and (expected_sz <= 0 or st.st_size == expected_sz):
                    total += _phys_size(st)
    return total

def fmt_progress(dl, tot, spd):
    spd_mb = max(0.0, float(spd or 0.0)) / (1024 * 1024)
    if tot > 0:
        shown, pct = min(dl, tot), min(100.0, (min(dl, tot) / tot) * 100.0)
        if spd > 1024 and shown < tot:
            eta = int((tot - shown) / spd)
            eta_s = f"{eta // 60} 分 {eta % 60} 秒" if eta >= 60 else f"{eta} 秒"
        else:
            eta_s = "即将完成" if shown >= tot else "计算中"
        return f"[下载进度] 已下载 {shown / (1024 ** 3):.2f} / {tot / (1024 ** 3):.2f} GB ({pct:.1f}%) ｜ 实时速率 {spd_mb:.1f} MB/s ｜ 预计剩余 {eta_s} (downloading)"
    return f"[下载进度] 已下载 {dl / (1024 ** 3):.2f} GB ｜ 实时速率 {spd_mb:.1f} MB/s (downloading)"

def _has_symlink_in_chain(path):
    for cur in (Path(path), *Path(path).parents):
        try:
            if cur.is_symlink(): return True
        except OSError: return True
    return False

def resolve_default_cache_dir(env=None, uid=None):
    """返回当前用户私有隔离的 0700 GGUF 模型缓存目录，避免共享 /tmp 固定目录遭跨用户劫持或误删。"""
    src = os.environ if env is None else env
    my_uid = uid if uid is not None else (os.getuid() if hasattr(os, "getuid") else None)
    h = (src.get("HOME") or "").strip()
    h_norm = h.rstrip("/\\") if len(h) > 1 else h
    if h_norm:
        hp = Path(h_norm)
        if hp.is_absolute() and ".." not in hp.parts and not h_norm.startswith("//") and hp not in (Path("/"), Path("/tmp")) and not _has_symlink_in_chain(hp) and hp.is_dir():
            if uid is not None or my_uid is None or hp.lstat().st_uid == my_uid:
                return hp / ".cache" / "colab-nexus" / "gguf_models"
    u = my_uid if my_uid is not None else 0
    return Path(f"/tmp/colab-nexus-gguf-models-{u}") if (uid is not None or os.name == "posix") else Path(tempfile.gettempdir()) / f"colab-nexus-gguf-models-{u}"

def ensure_safe_cache_root(raw_path, my_uid=None, create=True):
    """全链校验缓存根目录非符号链接、属主一致且无组/他人写权限，按需以 0700 安全创建。"""
    raw = str(raw_path or "").strip()
    if not raw: raise ValueError("模型缓存根目录为空")
    norm = raw.rstrip("/\\") if len(raw) > 1 else raw
    root = Path(norm)
    if not root.is_absolute() or ".." in root.parts or norm.startswith("//") or root in (Path("/"), Path("/tmp")):
        raise ValueError("模型缓存根目录路径非法")
    uid = my_uid if my_uid is not None else (os.getuid() if hasattr(os, "getuid") else None)
    chain = list(reversed((root, *root.parents)))
    for anc in chain:
        if anc.is_symlink(): raise ValueError(f"模型缓存目录链路存在非法符号链接: {anc}")
        if anc != root and anc.exists() and uid is not None and (anc.lstat().st_mode & 0o1000) == 0 and (anc.lstat().st_mode & 0o002) != 0:
            raise ValueError(f"模型缓存父目录允许他人写入: {anc}")
    if create:
        for d in (p for p in chain if not p.exists()):
            if d.is_symlink(): raise ValueError(f"模型缓存目录存在非法符号链接: {d}")
            d.mkdir(mode=0o700, exist_ok=True)
            if os.name == "posix": os.chmod(d, 0o700)
    if root.is_symlink() or not root.is_dir(): raise ValueError("模型缓存根目录不存在或非合法目录")
    if uid is not None:
        st = root.lstat()
        if st.st_uid != uid: raise ValueError("模型缓存根目录属主与当前用户不一致")
        if (st.st_mode & 0o022) != 0: raise ValueError("模型缓存根目录存在组或他人写权限，已安全拦截")
    return root

def _read_pid_file(pidf, my_uid):
    try:
        lst = pidf.lstat()
        if (lst.st_mode & 0o170000) != 0o100000 or (my_uid is not None and lst.st_uid != my_uid): return "", 0.0
        fd = os.open(str(pidf), os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_BINARY", 0))
    except OSError: return "", 0.0
    try:
        st, real = os.fstat(fd), isinstance(lst, os.stat_result)
        if (st.st_mode & 0o170000) != 0o100000 or st.st_size > 64 or (real and ((my_uid is not None and st.st_uid != my_uid) or (st.st_dev, st.st_ino) != (lst.st_dev, lst.st_ino))):
            return "", 0.0
        raw = os.read(fd, 32)
    except OSError: return "", 0.0
    finally: os.close(fd)
    try: pid = raw.decode("ascii").strip()
    except UnicodeDecodeError: return "", 0.0
    if not (pid.isascii() and pid.isdigit()) or len(pid) > 7: return "", 0.0
    val = int(pid)
    return (str(val), st.st_mtime) if 1 < val <= 4194304 else ("", 0.0)

def _stale_path_file(pf, my_uid, proc_root="/proc"):
    """端口未监听且同端口进程已退出/僵尸/PID复用或 PID 文件无效时为停服残留；读不到监听表时保守视为在用。"""
    try:
        m, tables = re.match(r"nexus_(?:mm_path|gguf_(?:path|lora|draft|mmproj))_(\d+)\.txt$", pf.name), [Path(proc_root, "net", n) for n in ("tcp", "tcp6")]
        rows = [r.split() for t in tables if t.is_file() for r in t.read_text(encoding="ascii", errors="ignore").splitlines()[1:]]
        if not m or not any(t.is_file() for t in tables) or any(len(r) > 3 and r[3] == "0A" and r[1].upper().endswith(":%04X" % int(m.group(1))) for r in rows): return False
        pid, pid_mtime = _read_pid_file(pf.parent / f"nexus_port_{m.group(1)}.pid", my_uid)
        if not pid: return True
        pdir = Path(proc_root, pid)
        if not pdir.is_dir() or (my_uid is not None and pdir.lstat().st_uid != my_uid): return True
        pstat, sys_stat = pdir / "stat", Path(proc_root, "stat")
        if pstat.is_file():
            try: fields = pstat.read_bytes().rsplit(b")", 1)[1].split()
            except (FileNotFoundError, ProcessLookupError): return True
            if not fields or fields[0] in (b"Z", b"X", b"x"): return True
            if sys_stat.is_file() and len(fields) > 19:
                btime = next((int(ln.split()[1]) for ln in sys_stat.read_text(encoding="ascii", errors="ignore").splitlines() if ln.startswith("btime ")), 0)
                if btime > 0 and btime + int(fields[19]) / max(1, os.sysconf("SC_CLK_TCK") if hasattr(os, "sysconf") else 100) > pid_mtime + 2.0: return True
        elif sys_stat.is_file(): return True
        return False
    except (OSError, ValueError): return False
def active_protected_dirs(cache_root, path_glob):
    """扫描当前用户私有运行目录与历史 /tmp 中归属当前用户的活跃模型路径文件；单文件异常与 ELOOP 均隔离不中止全目录。"""
    protected, root_path = set(), Path(cache_root)
    if _has_symlink_in_chain(root_path) or (root_resolved := _safe_resolve(root_path)) is None: return protected
    my_uid = os.getuid() if hasattr(os, "getuid") else None
    run_dir, home = (os.environ.get("NEXUS_RUN_DIR") or "").strip(), (os.environ.get("HOME") or "").strip().rstrip("/")
    search_dirs = ([Path(run_dir)] if run_dir else []) + ([Path(home) / ".cache" / "colab-nexus" / "run"] if (home and home != "/tmp" and not _has_symlink_in_chain(home) and os.path.isdir(home)) else []) + ([Path(f"/tmp/colab-nexus-run-{my_uid}")] if my_uid is not None else []) + [Path("/tmp")]
    globs = (path_glob,) if isinstance(path_glob, str) else tuple(path_glob)
    for sdir in search_dirs:
        try:
            if _has_symlink_in_chain(sdir) or not sdir.is_dir() or (sdir != Path("/tmp") and my_uid is not None and sdir.lstat().st_uid != my_uid): continue
            entries = [pf for g in globs for pf in sdir.glob(g)]
        except (OSError, RuntimeError): continue
        for pf in entries:
            with contextlib.suppress(OSError, RuntimeError):
                if pf.is_symlink() or not pf.is_file() or (my_uid is not None and pf.lstat().st_uid != my_uid) or _stale_path_file(pf, my_uid): continue
                raw = pf.read_text(encoding="utf-8", errors="ignore").strip()[:4096]
                cand = _safe_resolve(raw) if raw else None
                if cand is None or cand == root_resolved: continue
                for cur in (cand, *cand.parents):
                    if cur.parent == root_resolved:
                        if not cur.is_symlink() and (my_uid is None or not cur.exists() or cur.lstat().st_uid == my_uid): protected.add(cur)
                        break
    return protected

def legacy_cache_root(my_uid):
    p = Path(LEGACY_CACHE_ROOT)
    try:
        if p.is_symlink() or not p.is_dir(): return None
        st = p.lstat()
        return None if (my_uid is not None and (st.st_uid != my_uid or (st.st_mode & 0o022) != 0)) else p
    except OSError: return None

def adopt_legacy_dir(legacy_root, target_dir, my_uid):
    if legacy_root is None or target_dir.exists(): return
    old = legacy_root / target_dir.name
    try:
        if old.is_symlink() or not old.is_dir() or (my_uid is not None and old.lstat().st_uid != my_uid): return
        old_res = _safe_resolve(old)
        if old_res is None or old_res in active_protected_dirs(str(legacy_root), "nexus_gguf_path_*.txt"): return
        os.rename(old, target_dir)
        print(f"[GGUF 下载] 复用升级前的模型缓存：{old.name}", flush=True)
    except OSError as exc:
        if exc.errno == errno.EXDEV: print(f"[GGUF 下载] 提示：旧缓存 {old} 与新缓存跨文件系统，无法原地迁移，将按需重新拉取", flush=True)
    except RuntimeError: pass

def open_dir_lock(d, blocking):
    import fcntl
    fd = os.open(str(Path(d) / DL_LOCK_NAME), os.O_RDWR | os.O_CREAT | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_BINARY", 0), 0o600)
    try: fcntl.flock(fd, fcntl.LOCK_EX if blocking else (fcntl.LOCK_EX | fcntl.LOCK_NB))
    except OSError:
        os.close(fd)
        if blocking: raise
        return None
    return fd

def reclaim_cache_dirs(candidates, need_free, free_bytes, log_prefix, free_fn=None):
    remaining, any_reclaimed = sorted(candidates), False
    while free_bytes < need_free and remaining:
        picked, gain, next_rem = [], 0, []
        try:
            for idx, (_mt, d) in enumerate(remaining):
                if free_bytes + gain >= need_free: next_rem.extend(remaining[idx:]); break
                try:
                    if d.is_symlink() or not d.is_dir(): continue
                    fd = open_dir_lock(d, blocking=False)
                except (OSError, ImportError): continue
                if fd is None: continue
                if (sz := dir_bytes(d)) <= 0: os.close(fd); continue
                picked.append((d, fd)); gain += sz
            if not picked or free_bytes + gain < need_free: return any_reclaimed
            for d, _fd in picked:
                print(f"{log_prefix} 磁盘不足，清理最久未用的模型缓存：{d.name}", flush=True)
                for child in d.iterdir():
                    if child.name != DL_LOCK_NAME:
                        if child.is_dir() and not child.is_symlink(): shutil.rmtree(child, ignore_errors=True)
                        else:
                            with contextlib.suppress(OSError): child.unlink()
            any_reclaimed = True
        finally:
            for _d, fd in picked: os.close(fd)
        if free_fn is None: return True
        free_bytes, remaining = free_fn(), next_rem
    return any_reclaimed or free_bytes >= need_free

def _write_path_file_atomic(path_file, payload_text, my_uid=None):
    pf = Path(path_file)
    if _has_symlink_in_chain(pf.parent) or pf.is_symlink(): raise ValueError("模型输出路径文件存在非法符号链接")
    if my_uid is not None and pf.parent.exists():
        st_p = pf.parent.lstat()
        if st_p.st_uid not in (0, my_uid) or (st_p.st_mode & 0o002) != 0: raise ValueError("模型输出路径父目录属主或权限异常")
    tmp_path = None
    try:
        with tempfile.NamedTemporaryFile(dir=str(pf.parent), prefix=f".{pf.name}.", suffix=".tmp", delete=False) as tf:
            tmp_path = tf.name
            if os.name == "posix": os.chmod(tmp_path, 0o600)
            tf.write(payload_text.encode("utf-8"))
        os.replace(tmp_path, pf); tmp_path = None
    finally:
        if tmp_path:
            with contextlib.suppress(OSError): os.unlink(tmp_path)

def _download_gguf_with_retry(dl_fn, repo_id, selected_files, target_dir, sleep_fn=time.sleep):
    """带 3 轮指数退避与 429/Xet 自动降级标准 HTTP 通道的 GGUF 下载器。"""
    has_tok = bool((os.environ.get("HF_TOKEN") or os.environ.get("HUGGING_FACE_HUB_TOKEN") or "").strip())
    workers = 8 if has_tok else 4
    pats = [glob.escape(f) if any(c in f for c in "*?[") else f for f in selected_files]
    kw = {"repo_id": repo_id, "allow_patterns": pats, "local_dir": str(target_dir), "max_workers": workers}
    for dl_try in range(3):
        try:
            dl_fn(**kw); return
        except Exception as exc:
            err_s = f"{type(exc).__name__} {exc}".lower()
            if any(k in err_s for k in ("gatedrepo", "gated repo", "401", "403", "access to model")):
                raise RuntimeError(f"门控模型拦截：目标仓库 {repo_id} 需要访问授权，请配置有效 HF_TOKEN 后重试。") from exc
            if any(k in err_s for k in ("404", "repositorynotfound", "repository not found")) or dl_try >= 2:
                raise
            is_xet_429 = any(k in err_s for k in ("429", "too many requests", "cas client error", "xet", "xorbs"))
            wait_s = 3 if dl_try == 0 else 8
            print(f"[星穹GGUF][警告] 第 {dl_try + 1} 轮下载异常（{type(exc).__name__}: {str(exc)[:180]}），{wait_s}s 后{'禁用 Xet 回退标准 HTTP 通道并' if is_xet_429 else ''}降级并发重试...", flush=True)
            os.environ["HF_XET_HIGH_PERFORMANCE"] = "0"; _mods = __import__("sys").modules
            if is_xet_429 or dl_try == 1:
                os.environ["HF_HUB_DISABLE_XET"] = "1"; os.environ["HF_HUB_ENABLE_HF_TRANSFER"] = "0"
            for _m in (_mods.get("huggingface_hub.constants"), getattr(_mods.get("huggingface_hub"), "constants", None), _mods.get("huggingface_hub.file_download"), _mods.get("huggingface_hub.utils._runtime")):
                if _m is None: continue
                if hasattr(_m, "HF_XET_HIGH_PERFORMANCE"): setattr(_m, "HF_XET_HIGH_PERFORMANCE", False)
                if (is_xet_429 or dl_try == 1) and hasattr(_m, "HF_HUB_DISABLE_XET"): setattr(_m, "HF_HUB_DISABLE_XET", True)
                if (is_xet_429 or dl_try == 1) and hasattr(_m, "HF_HUB_ENABLE_HF_TRANSFER"): setattr(_m, "HF_HUB_ENABLE_HF_TRANSFER", False)
                if (is_xet_429 or dl_try == 1) and hasattr(getattr(_m, "is_xet_available", None), "cache_clear"): _m.is_xet_available.cache_clear()
            kw["max_workers"] = min(2 if is_xet_429 else (4 if dl_try == 0 else 2), workers)
            sleep_fn(wait_s)

def main():
    repo_id, quant_tag = (os.environ.get("NEXUS_GGUF_REPO") or "").strip(), (os.environ.get("NEXUS_GGUF_QUANT") or "").strip()
    path_file, raw_cache = (os.environ.get("NEXUS_GGUF_PATH_FILE") or "").strip(), (os.environ.get("NEXUS_GGUF_CACHE_DIR") or "").strip()
    if not repo_id or not path_file:
        raise ValueError("缺少必要的 GGUF 仓库或输出路径环境变量")
    safe_slug = re.sub(r"[^A-Za-z0-9._-]+", "_", repo_id).strip("_")[:100] or "gguf_model"
    cache_root_path = ensure_safe_cache_root(raw_cache if raw_cache else resolve_default_cache_dir(), create=True)
    cache_root, target_dir = str(cache_root_path), cache_root_path / safe_slug
    cache_res, target_res = _safe_resolve(cache_root_path), _safe_resolve(target_dir)
    if safe_slug in (".", "..") or target_dir.is_symlink() or cache_res is None or target_res is None or target_res.parent != cache_res:
        raise ValueError("模型缓存目录不合法")
    my_uid = os.getuid() if hasattr(os, "getuid") else None
    if target_dir.exists() and (not target_dir.is_dir() or (my_uid is not None and (target_dir.lstat().st_uid != my_uid or (target_dir.lstat().st_mode & 0o022) != 0))):
        raise ValueError("模型缓存子目录属主或权限异常")
    legacy_root = None if raw_cache else legacy_cache_root(my_uid)
    adopt_legacy_dir(legacy_root, target_dir, my_uid)
    try: import hf_transfer  # noqa: F401
    except Exception: os.environ["HF_HUB_ENABLE_HF_TRANSFER"] = "0"
    from huggingface_hub import HfApi, snapshot_download

    print(f"[星穹GGUF] 正在检索仓库 {repo_id} 的完整文件树与精确大小...", flush=True)
    api, size_map, repo_files = HfApi(), {}, []
    for attempt in range(2):
        try:
            for sib in (getattr(api.repo_info(repo_id=repo_id, files_metadata=True), "siblings", None) or []):
                if (rf := getattr(sib, "rfilename", None)):
                    repo_files.append(str(rf))
                    sz = getattr(sib, "size", None)
                    if sz is None and (lfs_obj := getattr(sib, "lfs", None)):
                        sz = lfs_obj.get("size") if isinstance(lfs_obj, dict) else getattr(lfs_obj, "size", 0)
                    size_map[str(rf)] = int(sz or 0)
            break
        except Exception as exc:
            repo_files, size_map = [], {}
            if attempt == 0: time.sleep(0.5)
            else: print(f"[星穹GGUF][警告] 仓库元数据查询失败（{type(exc).__name__}: {str(exc)[:120]}），将回退列表查询并启用保守防爆盘体检", flush=True)
    if not repo_files: repo_files = list(api.list_repo_files(repo_id=repo_id))
    entry_file, selected_files, label = select_gguf_files(repo_files, quant_tag, file_sizes=size_map or None)
    main_files = list(selected_files)
    if not entry_file or not selected_files:
        raise ValueError(f"仓库 {repo_id} 未找到任何可用的主模型 .gguf 权重文件（已自动过滤 mmproj/patch/draft/lora/.key）")
    draft_pf, draft_kf, mmproj_pf = (os.environ.get("NEXUS_GGUF_DRAFT_PATH_FILE") or "").strip(), (os.environ.get("NEXUS_GGUF_DRAFT_KIND_FILE") or "").strip(), (os.environ.get("NEXUS_GGUF_MMPROJ_PATH_FILE") or "").strip()
    draft_file, draft_kind, mmproj_file = "", "", ""
    if (aux_fn := globals().get("resolve_aux_files")): draft_file, draft_kind, mmproj_file = aux_fn(repo_files, quant_tag, size_map, os.environ, select_dflash_draft_file, selected_files=main_files, entry_file=entry_file)
    elif draft_pf and (os.environ.get("NEXUS_LLAMA_SPEC_DFLASH") or "auto").strip().lower() not in ("off", "0", "false", "none"):
        eff_q = globals()["extract_effective_quant"](main_files, entry_file, quant_tag) if "extract_effective_quant" in globals() else quant_tag
        if (df := select_dflash_draft_file(repo_files, eff_q, file_sizes=size_map or None)): draft_file, draft_kind = df, "dflash"
    for af, tag_msg in ((draft_file, f"{draft_kind.upper()} 投机加速草稿权重"), (mmproj_file, "视觉投影权重")):
        if af and af not in selected_files:
            selected_files = list(selected_files) + [af]; print(f"[星穹GGUF] 检测到配套{tag_msg}：{af}（将同步拉取）", flush=True)
    target_dir.mkdir(mode=0o700, exist_ok=True)
    if target_dir.is_symlink() or not target_dir.is_dir() or (my_uid is not None and target_dir.lstat().st_uid != my_uid):
        raise ValueError("模型缓存子目录安全校验失败")
    if os.name == "posix": os.chmod(target_dir, 0o700)
    try: _dl_lock_fd = open_dir_lock(target_dir, blocking=True)
    except ImportError: _dl_lock_fd = None

    def _calc_need(files_list):
        tb = sum(int(size_map.get(f, 0) or 0) for f in files_list)
        mok = tb > 0
        ex = _safe_existing_bytes(target_dir, [(f, int(size_map.get(f, 0) or 0)) for f in files_list])
        rem = max(0, tb - ex) if mok else 0
        return tb, mok, rem, (int(rem * 1.05) if mok else _resolve_unknown_min_free_bytes())
    total_bytes, meta_ok, remain_needed, need_threshold = _calc_need(selected_files)
    if not meta_ok:
        print(f"[星穹GGUF][警告] 未能获取仓库精确体积元数据，按最低安全余量 {need_threshold / (1024 ** 3):.2f} GB 执行防爆盘体检与旧缓存回收", flush=True)
    free_bytes = shutil.disk_usage(str(target_dir)).free
    if need_threshold > 0 and free_bytes < need_threshold:
        ensure_safe_cache_root(cache_root_path, my_uid=my_uid, create=False)
        gguf_globs = ("nexus_gguf_path_*.txt", "nexus_gguf_lora_*.txt", "nexus_gguf_draft_*.txt", "nexus_gguf_mmproj_*.txt")
        protected = active_protected_dirs(cache_root, gguf_globs)
        if (t_res := _safe_resolve(target_dir)) is not None: protected.add(t_res)
        same_dev_legacy = legacy_root is not None and legacy_root.stat().st_dev == target_dir.stat().st_dev
        others, roots = [], [(cache_root_path, protected)] + ([(legacy_root, active_protected_dirs(str(legacy_root), gguf_globs))] if same_dev_legacy else [])
        for root_dir, root_protected in roots:
            if (root_resolved := _safe_resolve(root_dir)) is None: continue
            try: sub_entries = list(root_dir.iterdir())
            except (OSError, RuntimeError): continue
            for d in sub_entries:
                with contextlib.suppress(OSError, RuntimeError):
                    if not d.is_symlink() and d.is_dir():
                        st_d = d.lstat()
                        if (my_uid is None or (st_d.st_uid == my_uid and (st_d.st_mode & 0o002) == 0)) and (d_res := _safe_resolve(d)) is not None and d_res.parent == root_resolved and d_res not in root_protected:
                            others.append((st_d.st_mtime, d))
        if reclaim_cache_dirs(others, need_threshold, free_bytes, "[GGUF 下载]", free_fn=lambda: shutil.disk_usage(str(target_dir)).free):
            free_bytes = shutil.disk_usage(str(target_dir)).free
    if need_threshold > 0 and free_bytes < need_threshold and draft_file and draft_file in selected_files:
        # 磁盘紧张时优雅放弃 DFlash 草稿头，优先保障主权重正常落地。
        selected_files = [f for f in selected_files if f != draft_file]; draft_file = ""
        total_bytes, meta_ok, remain_needed, need_threshold = _calc_need(selected_files)
        print("[星穹GGUF] 提示：云卡剩余磁盘紧凑，已自动跳过 DFlash 加速草稿头以优先保障主模型下载", flush=True)
    if need_threshold > 0 and free_bytes < need_threshold:
        free_gb = free_bytes / (1024 ** 3)
        if meta_ok:
            raise RuntimeError(f"磁盘空间不足拦截：目标权重需约 {remain_needed / (1024 ** 3):.2f} GB（含 5% 冗余需 {need_threshold / (1024 ** 3):.2f} GB），但当前云卡仅剩 {free_gb:.2f} GB，已提前中止避免白等爆盘；请改选体积更小的量化档位或清理旧缓存后重试。")
        raise RuntimeError(f"磁盘空间不足拦截：未能获取仓库体积元数据且当前云卡剩余空间仅 {free_gb:.2f} GB（低于最低安全阈值 {need_threshold / (1024 ** 3):.2f} GB），已提前中止避免爆盘。")

    tot_gb_note = f"，总大小 {total_bytes / (1024 ** 3):.2f} GB，云卡剩盘 {free_bytes / (1024 ** 3):.2f} GB" if total_bytes > 0 else f"，云卡剩盘 {free_bytes / (1024 ** 3):.2f} GB"
    print(f"[星穹GGUF] 已选定档位 {label}（共 {len(selected_files)} 个文件，入口 {entry_file}{tot_gb_note}），正在下载模型权重 (downloading .gguf)...", flush=True)
    stop_evt = threading.Event()
    def _selected_bytes():
        tot = sum(int((target_dir / f).lstat().st_size) for f in selected_files if (target_dir / f).is_file() and not (target_dir / f).is_symlink())
        dl_dir = target_dir / ".cache" / "huggingface" / "download"
        if dl_dir.is_dir() and not dl_dir.is_symlink():
            for p in dl_dir.rglob("*.incomplete"):
                with contextlib.suppress(OSError):
                    if p.is_file() and not p.is_symlink(): tot += int(p.lstat().st_size)
        return min(tot, total_bytes) if total_bytes > 0 else tot
    def _monitor():
        last_b, last_t = _selected_bytes(), time.monotonic()
        while not stop_evt.wait(3.0):
            cur_b, cur_t = _selected_bytes(), time.monotonic()
            print(fmt_progress(cur_b, total_bytes, max(0.0, (cur_b - last_b) / max(0.1, cur_t - last_t))), flush=True)
            last_b, last_t = cur_b, cur_t
    mon_thread = threading.Thread(target=_monitor, daemon=True); mon_thread.start()
    try: _download_gguf_with_retry(snapshot_download, repo_id, selected_files, target_dir)
    finally: stop_evt.set(); mon_thread.join(timeout=1.0)
    t_res, entry_raw = _safe_resolve(target_dir), target_dir / entry_file
    local_entry = _safe_resolve(entry_raw)
    if t_res is None or local_entry is None or entry_raw.is_symlink() or not local_entry.is_file() or os.path.commonpath([str(t_res), str(local_entry)]) != str(t_res):
        raise RuntimeError(f"模型权重下载完成后校验失败: {entry_raw}")
    bad_shards = []
    for rf in main_files:
        rp, res_p = target_dir / rf, _safe_resolve(target_dir / rf)
        if rp.is_symlink() or res_p is None or not res_p.is_file() or os.path.commonpath([str(t_res), str(res_p)]) != str(t_res): bad_shards.append(f"{rf}(缺失)"); continue
        exp_sz, act_sz = int(size_map.get(rf, 0) or 0), int(res_p.lstat().st_size)
        if (exp_sz > 0 and act_sz != exp_sz) or act_sz <= 0: bad_shards.append(f"{rf}(预期{exp_sz}/实际{act_sz})")
    if bad_shards: raise RuntimeError("GGUF 主权重分片下载完整性校验失败，已拒绝标记就绪：" + "，".join(bad_shards[:6]))
    _write_path_file_atomic(path_file, str(local_entry), my_uid=my_uid)
    if (wbytes_pf := (os.environ.get("NEXUS_GGUF_WEIGHT_BYTES_FILE") or "").strip()) and (calc_fn := globals().get("calc_main_weight_bytes")):
        _write_path_file_atomic(wbytes_pf, str(calc_fn(target_dir, main_files)), my_uid=my_uid)
    def _emit_aux(pf, rel, msg):
        raw_p, res_p = target_dir / rel, _safe_resolve(target_dir / rel)
        if pf and rel and res_p is not None and not raw_p.is_symlink() and res_p.is_file() and os.path.commonpath([str(t_res), str(res_p)]) == str(t_res):
            _write_path_file_atomic(pf, str(res_p), my_uid=my_uid); print(f"[星穹GGUF] {msg}：{res_p}", flush=True); return True
        return False
    if _emit_aux(draft_pf, draft_file, f"{draft_kind.upper()} 加速草稿权重就绪") and draft_kf and draft_kind: _write_path_file_atomic(draft_kf, draft_kind, my_uid=my_uid)
    _emit_aux(mmproj_pf, mmproj_file, "视觉投影权重就绪")
    lora_pf, lora_repo, lora_file = (os.environ.get("NEXUS_GGUF_LORA_PATH_FILE") or "").strip(), (os.environ.get("NEXUS_GGUF_LORA_REPO") or "").strip(), (os.environ.get("NEXUS_GGUF_LORA_FILE") or "").strip()
    if lora_pf and lora_repo and lora_file and (lora_fn := globals().get("download_safe_lora")):
        if (local_lora := lora_fn(snapshot_download, cache_root_path, lora_repo, lora_file, my_uid=my_uid, retry_dl_fn=_download_gguf_with_retry)):
            _write_path_file_atomic(lora_pf, local_lora, my_uid=my_uid); print(f"[星穹GGUF] 可选无审查 LoRA 适配器就绪：{local_lora}", flush=True)
    print(f"[星穹GGUF] 权重下载就绪（{dir_bytes(target_dir) / (1024 ** 3):.2f} GB）：{local_entry}", flush=True)
if __name__ == "__main__": main()
