"""星穹算力台：Strata 六大家族（q4_lite/nemochonk/qwen38/hy4/ling32/dsv41）原厂 profile.json 构造器。"""
import contextlib, hashlib, importlib, inspect, json, os, re, shutil, subprocess, sys, tempfile, traceback, types
from pathlib import Path

DRAFT_RE = re.compile(r"(?:^|[/_.-])(?:dmtp\d*|mtp|dflash\d*|dfly[\d.]*|dspark|draft|eagle)(?:$|[/_.-])", re.IGNORECASE)
VISION_RE = re.compile(r"(?:^|[/_.-])(?:mmproj|vision|projector)(?:$|[/_.-])", re.IGNORECASE)
EXCLUDE_MAIN_RE = re.compile(r"(?:^|[/_.-])(?:imatrix|lora|adapter|patch|vocab|key)(?:$|[/_.-])", re.IGNORECASE)


def _has_symlink_in_chain(path):
    for cur in (Path(path), *Path(path).parents):
        try:
            if cur.is_symlink(): return True
        except OSError: return True
    return False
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
def detect_available_ram_gb(proc_meminfo="/proc/meminfo", cgroup_v2_dir="/sys/fs/cgroup", cgroup_v1_dir="/sys/fs/cgroup/memory"):
    """读取宿主可用内存并按 cgroup v1/v2 上限钳位，防止容器虚报总内存。"""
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
def detect_gpu_vram_gb():
    """读取本机主 NVIDIA 显卡总显存（GiB），无卡或探测失败返回 0.0。"""
    with contextlib.suppress(Exception):
        res = subprocess.run(["nvidia-smi", "--query-gpu=memory.total", "--format=csv,noheader,nounits"], capture_output=True, text=True, timeout=8, check=False)
        for ln in (res.stdout or "").splitlines():
            tok = ln.strip().split(",")[0].strip()
            if tok.replace(".", "", 1).isdigit() and (mib := float(tok)) > 0: return round(mib / 1024.0, 2)
    return 0.0
def decide_low_ram(low_ram_mode, avail_ram_gb, min_ram_gb=0.0, low_ram_min_gb=0.0):
    """依据模式与真实可用系统内存裁决专家策略：True 使用低内存策略，False 使用常规常驻。"""
    mode = (low_ram_mode or "auto").strip().lower()
    return True if mode == "on" else (False if mode == "off" else bool(avail_ram_gb > 0 and min_ram_gb > 0 and avail_ram_gb < min_ram_gb))
def _call_with_accepted_kwargs(fn, candidate_kwargs):
    params = inspect.signature(fn).parameters
    accepts_var = any(p.kind == inspect.Parameter.VAR_KEYWORD for p in params.values())
    return fn(**{k: v for k, v in candidate_kwargs.items() if v is not None and (accepts_var or k in params)})

PACK_FP_NAME = ".strata_source_fp.json"

def _file_sig(p):
    fp = Path(p)
    sig = {"path": str(fp)}
    with contextlib.suppress(Exception):
        if fp.is_file() and not fp.is_symlink():
            st = fp.stat()
            sig["size"] = int(getattr(st, "st_size", 0) or 0)
            mt = getattr(st, "st_mtime_ns", None)
            if mt is not None: sig["mtime_ns"] = int(mt)
    return sig

def _tool_sig(p):
    sig = _file_sig(p)
    with contextlib.suppress(Exception):
        txt = Path(p).read_text(encoding="utf-8", errors="ignore")
        if txt: sig["sha"] = hashlib.sha256(txt.encode("utf-8")).hexdigest()[:16]
    return sig

def _build_derived_fp(kind, tool_path, main_file, variant, manifest=None, extra=None):
    man = manifest if isinstance(manifest, dict) else {}
    f_oids = man.get("file_oids") if isinstance(man.get("file_oids"), dict) else {}
    m_dir = str(man.get("model_dir") or "")
    rel_files = sorted(str(x) for x in (man.get("files") or ()))
    f_sigs = []
    for rf in rel_files:
        item = {"f": rf, "oid": str(f_oids.get(rf) or "")}
        if m_dir:
            with contextlib.suppress(Exception):
                st = (Path(m_dir) / rf).stat()
                item["sz"] = int(getattr(st, "st_size", 0) or 0)
                if (mt := getattr(st, "st_mtime_ns", None)) is not None: item["mt"] = int(mt)
        f_sigs.append(item)
    payload = {"ver": 1, "kind": kind, "variant": str(variant or ""), "revision": str(man.get("revision") or ""), "tokenizer": str(man.get("tokenizer") or ""), "main": _file_sig(main_file), "files": f_sigs, "tool": _tool_sig(tool_path), "extra": extra or {}}
    return hashlib.sha256(json.dumps(payload, sort_keys=True, ensure_ascii=False).encode("utf-8")).hexdigest()[:32]

def _read_fp_json(fp_path):
    with contextlib.suppress(Exception):
        p = Path(fp_path)
        if p.is_file() and not p.is_symlink():
            doc = json.loads(p.read_text(encoding="utf-8"))
            if isinstance(doc, dict): return str(doc.get("fp") or "")
    return ""

def _verify_q4_lite_pack_bf16(pack_dir):
    """核验 q4_lite 索引包包含合法 index.txt、非空 dense.bin 与 hc_attn_up.weight 驻留 BF16 条目（index kind=4）。"""
    if pack_dir is None: return False
    pdir = Path(pack_dir)
    idx_f, dense_f = pdir / "index.txt", pdir / "dense.bin"
    if idx_f.is_symlink() or not idx_f.is_file() or dense_f.is_symlink() or not dense_f.is_file(): return False
    try:
        if int(dense_f.stat().st_size) <= 0: return False
        raw = idx_f.read_text(encoding="utf-8", errors="ignore")
    except Exception:
        return False
    seen_hc_up = False
    for ln in raw.splitlines():
        cols = ln.split()
        if len(cols) >= 3 and cols[0].endswith(".hc_attn_up.weight"):
            seen_hc_up = True
            if cols[2] != "4": return False
    return seen_hc_up

def _pack_files_ready(pack_dir, require_bf16=False, require_experts_bin=False):
    p = Path(pack_dir)
    if not (p / "native_experts.txt").is_file(): return False
    if not ((p / "tokenizer" / "vocab.json").is_file() or (p / "tokenizer" / "tokenizer.json").is_file()): return False
    if require_experts_bin and not (p / "experts.bin").is_file(): return False
    return (not require_bf16) or _verify_q4_lite_pack_bf16(p)

def _swap_dir_atomic(stage_dir, dst_dir):
    bak = dst_dir.with_name(dst_dir.name + ".prev_bak")
    if bak.exists(): shutil.rmtree(bak, ignore_errors=True)
    had_old = dst_dir.exists()
    if had_old: os.replace(str(dst_dir), str(bak))
    try:
        os.replace(str(stage_dir), str(dst_dir))
    except Exception:
        if had_old and bak.exists() and not dst_dir.exists():
            with contextlib.suppress(OSError): os.replace(str(bak), str(dst_dir))
        raise
    if bak.exists(): shutil.rmtree(bak, ignore_errors=True)

def _run_iq_pack(ctrl_dir, model_dir, main_file, variant, use_low_ram=False, extra_experts_bin=False, extra_flags=(), force_repack=False, manifest=None, family="", source_fp=""):
    iq_pack = ctrl_dir / "tools" / "iq_pack.py"
    if not iq_pack.is_file(): return None
    tag = re.sub(r"[^a-z0-9._-]+", "_", (variant or "default").lower()).strip("_") or "default"
    flags = [str(f) for f in (extra_flags or ()) if f]
    req_bf16 = "--compat-bf16" in flags
    req_exp = bool(extra_experts_bin and use_low_ram)
    eff_fp = source_fp or _build_derived_fp("iq_pack", iq_pack, main_file, variant, manifest=manifest, extra={"family": family, "flags": flags, "low_ram": bool(use_low_ram), "exp_bin": bool(extra_experts_bin)})
    pack_dir = Path(model_dir) / f".strata_pack_{tag}"
    if pack_dir.is_symlink(): raise ValueError(f"Strata 索引目录存在非法符号链接: {pack_dir}")
    if not force_repack and _read_fp_json(pack_dir / PACK_FP_NAME) == eff_fp and _pack_files_ready(pack_dir, require_bf16=req_bf16, require_experts_bin=req_exp):
        return pack_dir
    real_fs = hasattr(os, "replace") and hasattr(pack_dir, "exists")
    build_dir = (Path(model_dir) / f".strata_pack_{tag}.build_{eff_fp[:12]}") if real_fs else (Path(model_dir) / f".strata_pack_{tag}_{eff_fp[:12]}")
    if real_fs and build_dir.exists(): shutil.rmtree(build_dir, ignore_errors=True)
    build_dir.mkdir(mode=0o700, exist_ok=True)
    if os.name == "posix": os.chmod(build_dir, 0o700)
    try:
        subprocess.run([sys.executable, str(iq_pack), "--gguf", main_file, "--out", str(build_dir), *flags], check=True)
        if req_exp and not (build_dir / "experts.bin").is_file():
            subprocess.run([sys.executable, str(iq_pack), "--gguf", main_file, "--out", str(build_dir), "--experts-bin", *flags], check=True)
        if real_fs:
            if req_bf16 and not _verify_q4_lite_pack_bf16(build_dir):
                raise RuntimeError("重建的 q4_lite 索引包缺少合法 index.txt / dense.bin 或 BF16 hc_attn_up.weight")
            _write_file_atomic(build_dir / PACK_FP_NAME, json.dumps({"fp": eff_fp, "variant": variant, "flags": flags}, ensure_ascii=False) + "\n", my_uid=os.getuid() if hasattr(os, "getuid") else None)
            _swap_dir_atomic(build_dir, pack_dir)
            return pack_dir
        return build_dir
    except Exception:
        if real_fs and build_dir.exists(): shutil.rmtree(build_dir, ignore_errors=True)
        raise

def _run_qwen4_split_gguf(ctrl_dir, model_dir, main_file, variant, manifest=None, source_fp=""):
    split_tool = ctrl_dir / "tools" / "qwen4_split_gguf.py"
    if not split_tool.is_file(): return None
    tag = re.sub(r"[^a-z0-9._-]+", "_", (variant or "default").lower()).strip("_") or "default"
    eff_fp = source_fp or _build_derived_fp("qwen4_split", split_tool, main_file, variant, manifest=manifest)
    trunk_file, done_flag = Path(model_dir) / f".strata_trunk40_{tag}.gguf", Path(model_dir) / f".strata_trunk40_{tag}.done"
    if trunk_file.is_symlink(): raise ValueError(f"Strata Qwen4 主干视图存在非法符号链接: {trunk_file}")
    if done_flag.is_file() and trunk_file.is_file() and _read_fp_json(done_flag) == eff_fp: return str(trunk_file)
    real_fs = hasattr(os, "replace") and hasattr(trunk_file, "exists")
    out_file = (Path(model_dir) / f".strata_trunk40_{tag}.tmp_{eff_fp[:12]}.gguf") if real_fs else (Path(model_dir) / f".strata_trunk40_{tag}_{eff_fp[:12]}.gguf")
    print(f"[Strata 预处理] 分片需兼容拆分 -> {trunk_file.name}...", flush=True)
    try:
        subprocess.run([sys.executable, str(split_tool), "--gguf", main_file, "--out", str(out_file)], check=True)
        if real_fs:
            os.replace(str(out_file), str(trunk_file))
            _write_file_atomic(done_flag, json.dumps({"fp": eff_fp, "main": str(main_file)}, ensure_ascii=False) + "\n", my_uid=os.getuid() if hasattr(os, "getuid") else None)
            return str(trunk_file)
        return str(out_file)
    except Exception:
        if real_fs:
            with contextlib.suppress(OSError): out_file.unlink()
        raise

def _validate_native_iq_args(args, family):
    toks = [str(a) for a in (args or ())]
    if "--pack" not in toks or "--native" not in toks:
        return
    val = lambda f: toks[toks.index(f) + 1].strip() if f in toks and toks.index(f) + 1 < len(toks) else ""
    if not val("--native") or val("--native").startswith("--"):
        raise ValueError(f"Strata native IQ 索引包（{family}）缺少有效 --native 权重路径")
    raw_spec, raw_prefill = val("--spec"), val("--prefill").lower()
    if not raw_spec.isdigit() or int(raw_spec) < 2:
        raise ValueError(f"Strata native IQ 索引包（{family}）必须提供 --spec T（T >= 2），实际: {raw_spec!r}")
    if raw_prefill != "auto" and (not raw_prefill.isdigit() or int(raw_prefill) <= 0):
        raise ValueError(f"Strata native IQ 索引包（{family}）缺少合法 --prefill（auto 或正整数），实际: {raw_prefill!r}")

def _build_q4_lite_profile(install_meta, manifest, cfg):
    """按 Strata v0.2.47 原厂 qwen4_family 契约生成 Qwen4-35B-A3B q4_lite profile.json（CUDA 优先直连原生零复制，兼容拆分兜底与 .strata 包）。"""
    main_file, model_dir = manifest["main_file"], manifest["model_dir"]
    ctrl_raw = (install_meta.get("ctrl_dir") or "").strip()
    ctrl_dir = Path(ctrl_raw) if ctrl_raw else None
    is_strata_pkg = main_file.lower().endswith(".strata")
    raw_kv = (cfg["kv_cache_type"] or "").strip().lower()
    kv = raw_kv if raw_kv in ("int8", "fp16") else ("fp16" if raw_kv == "bf16" else "int8")
    spec_mode = (cfg.get("spec_mode") or "auto").strip().lower()
    spec_enabled = spec_mode != "off"
    if not is_strata_pkg and not spec_enabled:
        raise ValueError("Strata native IQ 索引包（q4_lite）受引擎契约限制必须提供 --spec >= 2，不支持 spec_mode=off（不会静默开启）")
    vram_gb, avail_ram = detect_gpu_vram_gb(), float(cfg.get("avail_ram_gb") or 0.0)
    shards = [str((Path(model_dir) / rf).resolve()) for rf in (manifest.get("files") or []) if (Path(model_dir) / rf).is_file() and rf.lower().endswith(".gguf") and not DRAFT_RE.search(rf) and not VISION_RE.search(rf) and not EXCLUDE_MAIN_RE.search(rf)]
    ple_file = next((s for s in reversed(shards) if s != main_file), "") if (not is_strata_pkg and len(shards) >= 2) else ""
    trunk_file, pack_dir, q4f, direct_native = main_file, None, None, False
    with contextlib.suppress(Exception):
        q4f = importlib.import_module("strata_control.qwen4_family")
    if not is_strata_pkg and ctrl_dir is not None:
        sup_fn = getattr(q4f, "supports_direct_native", None) if q4f else None
        chk_fn = getattr(q4f, "split_shards_complete", None) if q4f else None
        direct_native = bool(callable(sup_fn) and sup_fn("cuda") and (not callable(chk_fn) or chk_fn(main_file)))
        if not direct_native:
            trunk_file = _run_qwen4_split_gguf(ctrl_dir, model_dir, main_file, cfg["variant"], manifest=manifest) or main_file
        pack_flags = ("--compat-bf16", "--direct-native") if direct_native else ("--compat-bf16",)
        print(f"[Strata 预处理] Qwen4 q4_lite 索引（direct_native={direct_native}）...", flush=True)
        pack_dir = _run_iq_pack(ctrl_dir, model_dir, trunk_file, cfg["variant"], False, extra_experts_bin=False, extra_flags=pack_flags, manifest=manifest, family="q4_lite")
        if pack_dir is None:
            raise RuntimeError("Strata q4_lite 缺少 iq_pack.py 工具，无法生成驻留 BF16 索引包，已阻断启动")
        if not _verify_q4_lite_pack_bf16(pack_dir):
            print("[Strata 预处理] 检测到旧索引缺少驻留 BF16 hc_attn_up.weight 或 index/dense 异常，自动重建索引...", flush=True)
            pack_dir = _run_iq_pack(ctrl_dir, model_dir, trunk_file, cfg["variant"], False, extra_experts_bin=False, extra_flags=pack_flags, force_repack=True, manifest=manifest, family="q4_lite")
            if not _verify_q4_lite_pack_bf16(pack_dir):
                raise RuntimeError("Strata q4_lite 索引包缺少驻留 BF16 hc_attn_up.weight（index kind=4）或 index.txt/dense.bin 异常，已阻断启动避免推理 prefill 400 崩溃")
    exp_prof_file = ""
    if not is_strata_pkg:
        prof_path = Path(model_dir) / getattr(q4f, "GGUF_PROFILE_FILE", "expert-profile-40x256.bin")
        if q4f and callable(getattr(q4f, "ensure_gguf_profile", None)):
            q4f.ensure_gguf_profile(prof_path, backend="cuda")
        exp_prof_file = str(prof_path) if prof_path.is_file() else ""
    args = None
    if q4f is not None:
        if is_strata_pkg and callable(getattr(q4f, "engine_args", None)):
            args = [str(x) for x in _call_with_accepted_kwargs(q4f.engine_args, {
                "model": main_file, "ple": ple_file or None, "ctx": cfg["ctx_size"], "kv": kv,
                "vram_gb": vram_gb or 22.5, "ram_gb": avail_ram or 48.0, "backend": "cuda", "parallel": cfg.get("parallel", 1),
            })]
        elif not is_strata_pkg and callable(getattr(q4f, "gguf_engine_args", None)):
            fn = q4f.gguf_engine_args
            kw = {k: v for k, v in {
                "pack": str(pack_dir) if pack_dir else None, "profile": exp_prof_file or None, "ctx": cfg["ctx_size"], "kv": kv,
                "vram_gb": vram_gb or 22.5, "ram_gb": avail_ram or 48.0, "backend": "cuda",
                "parallel": cfg.get("parallel", 1), "direct_native": direct_native,
            }.items() if k in inspect.signature(fn).parameters}
            args = [str(x) for x in fn(trunk_file, ple_file, **kw)]
    if not args:
        if is_strata_pkg: args = ["--model", main_file, "--expert-cache", "auto", "--prefill", "4096", "--vram-reserve-mib", "512", "--kv", kv, "--max-context", str(cfg["ctx_size"])]
        else:
            args = (["--pack", str(pack_dir)] if pack_dir else []) + ["--native", trunk_file]
            if not direct_native: args.extend(["--native-dense-gguf", trunk_file])
            if ple_file: args.extend(["--ple-gguf", ple_file])
            if exp_prof_file: args.extend(["--expert-profile", exp_prof_file])
            args.extend(["--expert-cache", "auto", "--prefill", "4096", "--vram-reserve-mib", "512", "--kv", kv, "--max-context", str(cfg["ctx_size"])])
        if spec_enabled: args.extend(["--spec", "2"])
    if cfg["use_low_ram"] and "--mmap-experts" not in args: args.append("--mmap-experts")
    _validate_native_iq_args(args, "q4_lite")
    tok_dir = str(pack_dir / "tokenizer") if (pack_dir is not None and ((pack_dir / "tokenizer" / "vocab.json").is_file() or (pack_dir / "tokenizer" / "tokenizer.json").is_file())) else manifest["tokenizer"]
    profile = {"exe": install_meta["engine_bin"], "args": args, "cwd": model_dir, "tokenizer": tok_dir, "model_name": cfg["alias"], "arch": getattr(q4f, "ARCH", "qwen4exp_q4_lite") if q4f else "qwen4exp_q4_lite", "log": cfg["engine_log"], "lib_dirs": [install_meta["engine_dir"]], "port": int(cfg["port"]), "drafting": "off", "family": getattr(q4f, "FAMILY", "qwen4-35b-a3b") if q4f else "qwen4-35b-a3b", "backend": "cuda"}
    # 上游 Strata@v0.2.47 须显式设 STRATA_HC_Q8=0 保留驻留 BF16，避免批量 prefill 400 崩溃。
    if not is_strata_pkg: profile["env"] = {"STRATA_HC_Q8": "0"}
    return profile

def _build_nemochonk_profile(install_meta, manifest, cfg):
    nf, nfit = importlib.import_module("strata_control.nemochonk_family"), importlib.import_module("strata_control.nemochonk_fit")
    main_file, model_dir = manifest["main_file"], manifest["model_dir"]
    dmtp5_file, mmproj_file = manifest.get("dmtp5_file") or "", manifest.get("mmproj_file") or ""
    use_dmtp5 = bool(dmtp5_file and Path(dmtp5_file).is_file() and cfg["spec_mode"] != "off")
    use_vision = bool(mmproj_file and Path(mmproj_file).is_file())
    build_of, resolve_b = getattr(nf, "build_of_file", None), getattr(nf, "resolve_build", None)
    build = (build_of(main_file) if callable(build_of) else None) or (resolve_b(cfg["variant"]) if callable(resolve_b) and cfg["variant"] else None) or getattr(nf, "DEFAULT_BUILD", "Compact")
    kv_formats = getattr(nf, "KV_FORMATS", ("bf16", "q8_0", "q4_0"))
    raw_kv = (cfg["kv_cache_type"] or "").strip().lower()
    mapped_kv = {"int8": "q8_0", "auto": "q8_0", "fp16": "bf16"}.get(raw_kv, raw_kv)
    kv_val = mapped_kv if mapped_kv in kv_formats else getattr(nf, "DEFAULT_KV", "bf16")
    vram_gb, avail_ram = detect_gpu_vram_gb(), float(cfg.get("avail_ram_gb") or 0.0)
    gpus = [{"index": 0, "vram_gb": vram_gb}] if vram_gb > 0 else []
    pl = _call_with_accepted_kwargs(nfit.launch_plan, {"build": build, "gpus": gpus, "ram_gib": avail_ram if avail_ram > 0 else 64.0, "backend": "cuda", "ctx": cfg["ctx_size"], "kv": kv_val, "vision": use_vision, "vision_path": mmproj_file if use_vision else None, "dmtp5": "on" if use_dmtp5 else "off", "dmtp5_path": dmtp5_file if use_dmtp5 else None, "profile": "work" if cfg["use_low_ram"] else "performance", "ram_available_gib": avail_ram if avail_ram > 0 else None})
    pl_args = list(pl.get("args") or []) if isinstance(pl, dict) else []
    full_args = pl_args if "--model" in pl_args else ["--model", main_file, *pl_args]
    tok_path = Path(manifest["tokenizer"])
    serve_tok_fn, is_ncx_fn, tok_dir_name = getattr(nf, "serve_tokenizer_dir", None), getattr(nf, "is_ncx_model_path", None), getattr(nf, "TOKENIZER_DIR", "tokenizer")
    serve_tok = str(serve_tok_fn(tok_path, data_dir=os.environ.get("STRATA_DATA_DIR") or model_dir)) if (callable(serve_tok_fn) and tok_path.name == tok_dir_name and (not callable(is_ncx_fn) or is_ncx_fn(main_file))) else str(tok_path)
    profile = {"exe": install_meta["engine_bin"], "args": full_args, "cwd": model_dir, "tokenizer": serve_tok, "model_name": cfg["alias"], "arch": getattr(nf, "ARCH", "nemochonk"), "log": cfg["engine_log"], "lib_dirs": [install_meta["engine_dir"]], "port": int(cfg["port"]), "drafting": "off", "family": getattr(nf, "FAMILY", "nemochonk"), "backend": "cuda"}
    if use_dmtp5 and (not isinstance(pl, dict) or pl.get("dmtp5", True)): profile[getattr(nf, "DMTP5_CONFIG_KEY", "nemochonk_dmtp5")] = dmtp5_file
    if use_vision:
        profile[getattr(nf, "VISION_CONFIG_KEY", "nemochonk_vision")] = mmproj_file
        profile[getattr(nf, "VISION_DEVICE_KEY", "nemochonk_vision_device")] = (pl.get("vision_device") if isinstance(pl, dict) else None) or ("gpu" if vram_gb >= 24.0 else "cpu")
    return profile

def _build_qwen38_profile(install_meta, manifest, cfg):
    main_file, model_dir, ctrl_dir = manifest["main_file"], manifest["model_dir"], Path(install_meta.get("ctrl_dir") or "")
    cand_mtp = (manifest.get("mtp_dir") or "").strip() or str(Path(model_dir) / "strata" / "rt")
    has_mtp_dir = bool(cand_mtp and (Path(cand_mtp) / "dense.bin").is_file())
    spec_mode = (cfg.get("spec_mode") or "auto").strip().lower()
    if spec_mode == "off": raise ValueError("Strata native IQ 索引包（qwen38）受引擎契约限制必须提供 --spec >= 2，不支持 spec_mode=off（不会静默开启）")
    use_mtp = bool(has_mtp_dir and spec_mode != "dflash2")
    pack_dir = _run_iq_pack(ctrl_dir, model_dir, main_file, cfg["variant"], cfg["use_low_ram"], extra_experts_bin=True, manifest=manifest, family="qwen38") if str(ctrl_dir) else None
    shards = [str((Path(model_dir) / rf).resolve()) for rf in (manifest.get("files") or []) if (Path(model_dir) / rf).is_file() and rf.lower().endswith(".gguf") and not DRAFT_RE.search(rf) and not VISION_RE.search(rf) and not EXCLUDE_MAIN_RE.search(rf)]
    ple_file = next((s for s in reversed(shards) if s != main_file), "") if len(shards) == 2 else ""
    args = (["--pack", str(pack_dir), "--native", main_file] if (pack_dir is not None and ((pack_dir / "native_experts.txt").is_file() or (pack_dir / "experts.bin").is_file())) else ["--native", main_file])
    if ple_file: args.extend(["--ple-gguf", ple_file])
    exp_prof = ctrl_dir / "data" / "expert-profile.bin"
    if str(ctrl_dir) and exp_prof.is_file(): args.extend(["--expert-profile", str(exp_prof)])
    args.extend(["--expert-cache", "auto", "--prefill", "auto"])
    args.extend((["--mtp", str(Path(cand_mtp).resolve())] if use_mtp else []) + ["--spec", "4", "--spec-min-p", "0.5"])
    if cfg["ctx_size"] > 0: args.extend(["--max-context", str(cfg["ctx_size"])])
    _validate_native_iq_args(args, "qwen38")
    raw_kv = (cfg["kv_cache_type"] or "").strip().lower()
    kv = raw_kv if raw_kv in ("int8", "fp16") else ("int8" if raw_kv in ("q8_0", "q4_0", "fp8", "k8v4") else ("fp16" if raw_kv == "bf16" else ("int8" if cfg["ctx_size"] > 8192 else "fp16")))
    args.extend(["--kv", kv, "--mmap-experts" if cfg["use_low_ram"] else "--resident-experts"])
    tok_dir = str(pack_dir / "tokenizer") if (pack_dir is not None and (pack_dir / "tokenizer" / "vocab.json").is_file()) else manifest["tokenizer"]
    return {"exe": install_meta["engine_bin"], "args": args, "cwd": model_dir, "tokenizer": tok_dir, "model_name": cfg["alias"], "arch": "qwen4exp", "log": cfg["engine_log"], "lib_dirs": [install_meta["engine_dir"]], "port": int(cfg["port"]), "drafting": "mtp" if use_mtp else "off", "family": "qwen38", "backend": "cuda"}

def _build_hy4_profile(install_meta, manifest, cfg):
    """按 setup.py + strata_control.hy4_flash 原厂契约生成 Hy4.1-Flash GGUF 的 profile.json。"""
    main_file, model_dir, ctrl_dir = manifest["main_file"], manifest["model_dir"], Path(install_meta.get("ctrl_dir") or "")
    pack_dir = _run_iq_pack(ctrl_dir, model_dir, main_file, cfg["variant"], manifest=manifest, family="hy4") if str(ctrl_dir) else None
    draft_file, mmproj_file = manifest.get("draft_file") or "", manifest.get("mmproj_file") or ""
    use_dfly = bool(draft_file and Path(draft_file).is_file() and cfg["spec_mode"] not in ("off", "mtp"))
    use_vision = bool(mmproj_file and Path(mmproj_file).is_file() and cfg["vision_mode"] == "on")
    vram_gb, kv_val = detect_gpu_vram_gb() or 39.59, (cfg["kv_cache_type"] if cfg["kv_cache_type"] in ("int8", "fp16") else "int8")
    try:
        hy4_flash, ls_mod = importlib.import_module("strata_control.hy4_flash"), importlib.import_module("strata_cli.launch.settings")
        s = ls_mod.LaunchSettings(family="hy4-flash", model=cfg["variant"] or "IQ2_CH", model_path=main_file, pack_path=str(pack_dir) if pack_dir else model_dir, data_dir=os.environ.get("STRATA_DATA_DIR") or model_dir, context=cfg["ctx_size"], vision=("gpu" if vram_gb >= 24.0 else "cpu") if use_vision else "off", kv=kv_val, dfly_model=draft_file if use_dfly else None, gpus=[0], engine_path=install_meta["engine_bin"])
        if cfg["spec_mode"] == "off": s.mtp, s.drafting, s.dfly_model = "off", "off", None
        elif cfg["spec_mode"] == "mtp": s.mtp, s.drafting, s.dfly_model = "on", "mtp", None
        if cfg["use_low_ram"]: s.resident_experts = True
        card = {"vendor": "nvidia", "index": 0, "name": "NVIDIA GPU", "vram_gb": vram_gb, "driver": True, "uma": False}
        hy4_flash.defaults(s, types.SimpleNamespace(usable_gpus=[card], engine_vendor="nvidia"), ctrl_dir)
        profile = hy4_flash.config(s, ctrl_dir)
        env_map = dict(profile.get("env") or {})
        raw_w = str(env_map.get("STRATA_HY4_FLASH_CPU_WORKERS") or "0").strip()
        if not raw_w.isdigit() or int(raw_w) <= 0 or int(raw_w) > 16: env_map["STRATA_HY4_FLASH_CPU_WORKERS"] = str(min(16, max(4, (os.cpu_count() or 8) // 2)))
        profile["env"] = env_map
        norm_args = list(profile.get("args") or [])
        for i in range(len(norm_args) - 1):
            if norm_args[i] == "--draft" and str(norm_args[i + 1]).lower() == "dfly2.1": norm_args[i + 1] = "dfly"
        profile["args"] = norm_args
        if str(profile.get("drafting") or "").lower() == "dfly2.1": profile["drafting"] = "dfly"
        profile.update({"exe": install_meta["engine_bin"], "model_name": cfg["alias"], "port": int(cfg["port"]), "log": cfg["engine_log"], "lib_dirs": [install_meta["engine_dir"]], "family": "hy4-flash"})
        return profile
    except Exception:
        evram = max(6.0, round(vram_gb - 4.0, 1))
        args = ["--native", main_file, "--pack", str(pack_dir or model_dir), "--context", str(cfg["ctx_size"]), "--expert-vram", f"{evram:g}"]
        if cfg["use_low_ram"]: args.append("--resident-experts")
        if use_dfly: args.extend(["--draft", "dfly", "--draft-model", draft_file, "--draft-max", "4", "--draft-window", "confidence"])
        tok_dir = str(pack_dir / "tokenizer") if (pack_dir and (pack_dir / "tokenizer" / "vocab.json").is_file()) else manifest["tokenizer"]
        return {"exe": install_meta["engine_bin"], "args": args, "cwd": str(ctrl_dir or model_dir), "tokenizer": tok_dir, "model_name": cfg["alias"], "arch": "hy4-flash", "log": cfg["engine_log"], "lib_dirs": [install_meta["engine_dir"]], "port": int(cfg["port"]), "drafting": "dfly" if use_dfly else "off", "family": "hy4-flash", "backend": "cuda", "kv": kv_val, "env": {"HY4_FLASH_DIRECT_CONTEXT": str(cfg["ctx_size"]), "STRATA_HY4_FLASH_KV": "q8_0" if kv_val == "int8" else "fp16", "STRATA_HY4_FLASH_CPU_WORKERS": str(min(16, max(4, (os.cpu_count() or 8) // 2)))}}

def _build_ling32_profile(install_meta, manifest, cfg):
    """按 setup.py + ling32_family/ling32_fit 原厂契约导出分词器并生成 Ling-3.2-Air profile.json。"""
    main_file, model_dir, ctrl_dir = manifest["main_file"], manifest["model_dir"], Path(install_meta.get("ctrl_dir") or "")
    tok_dir = Path(model_dir) / ".strata_tokenizer"; tok_dir.mkdir(mode=0o700, exist_ok=True)
    if not (tok_dir / "tokenizer.hf.json").is_file() and not (tok_dir / "tokenizer.json").is_file():
        env, eng_dir = dict(os.environ), install_meta["engine_dir"]
        env["LD_LIBRARY_PATH"] = eng_dir + (":" + env["LD_LIBRARY_PATH"] if env.get("LD_LIBRARY_PATH") else "")
        subprocess.run([install_meta["engine_bin"], "--export-tokenizer", main_file, str(tok_dir)], env=env, check=True)
    vram_gb, avail_ram = detect_gpu_vram_gb() or 39.59, float(cfg.get("avail_ram_gb") or 80.0)
    draft_file, mmproj_file = manifest.get("draft_file") or "", manifest.get("mmproj_file") or ""
    use_mtp, use_vision = bool(draft_file and Path(draft_file).is_file() and cfg["spec_mode"] != "off"), bool(mmproj_file and Path(mmproj_file).is_file() and cfg["vision_mode"] == "on")
    args, plan_tier = ["--model", main_file, "--ctx", str(cfg["ctx_size"])], None
    with contextlib.suppress(Exception):
        lf, lfit = importlib.import_module("strata_control.ling32_family"), importlib.import_module("strata_control.ling32_fit")
        adv = lfit.advise(vram_gb, avail_ram, ctx=cfg["ctx_size"], vision=use_vision, backend="cuda", mtp=use_mtp)
        plan_tier, plan_chunk = adv.get("tier"), (adv.get("plan") or {}).get("chunk")
        args = ["--model", main_file, *list(getattr(lf, "ENGINE_FLAGS", {}).get("cuda", ())), *list(adv.get("args") or []), "--ctx", str(cfg["ctx_size"])]
        if plan_chunk: args.extend(["--chunk", str(int(plan_chunk))])
    if use_vision: args.extend(["--vision", mmproj_file])
    profile = {"exe": install_meta["engine_bin"], "args": args, "cwd": str(ctrl_dir or model_dir), "tokenizer": str(tok_dir), "model_name": cfg["alias"], "arch": "ling32", "log": cfg["engine_log"], "lib_dirs": [install_meta["engine_dir"]], "port": int(cfg["port"]), "drafting": "off", "family": "ling-3.2-air", "backend": "cuda", "thinking": "off"}
    if use_mtp: profile["ling32_mtp"], profile["ling32_mtp_mode"] = draft_file, ("on" if cfg["spec_mode"] in ("on", "mtp") else "auto")
    if plan_tier: profile["ling32_plan_tier"] = plan_tier
    return profile

def _build_dsv41_profile(install_meta, manifest, cfg):
    """按 setup.py + dsv41_family/dsv41_fit 原厂契约提取分词器并生成 763B DeepSeek-V4.1-Flash profile.json。"""
    main_file, model_dir, ctrl_dir = manifest["main_file"], manifest["model_dir"], Path(install_meta.get("ctrl_dir") or "")
    tok_dir = Path(model_dir) / ".strata_tokenizer"; tok_dir.mkdir(mode=0o700, exist_ok=True)
    if not (tok_dir / "vocab.json").is_file():
        with contextlib.suppress(Exception):
            tools_dir = str(ctrl_dir / "tools")
            if tools_dir not in sys.path: sys.path.insert(0, tools_dir)
            importlib.import_module("strata_tokenizer").extract_dir(Path(main_file), tok_dir)
    fix_tpl = ctrl_dir / "serve" / "fixtures" / "deepseek41" / "chat_template.jinja"
    if fix_tpl.is_file() and not (tok_dir / "chat_template.jinja").is_file(): shutil.copy2(fix_tpl, tok_dir / "chat_template.jinja")
    engram_file, dspark_file, mmproj_file = manifest.get("engram_file") or "", manifest.get("draft_file") or "", manifest.get("mmproj_file") or ""
    use_dspark, use_vision = bool(dspark_file and Path(dspark_file).is_file() and cfg["spec_mode"] != "off"), bool(mmproj_file and Path(mmproj_file).is_file() and cfg["vision_mode"] == "on")
    vram_gb, avail_ram = detect_gpu_vram_gb() or 95.59, float(cfg.get("avail_ram_gb") or 120.0)
    fam, fit = importlib.import_module("strata_control.dsv41_family"), importlib.import_module("strata_control.dsv41_fit")
    build = fam.build_of_file(main_file) or fam.resolve_build(cfg["variant"]) or fam.DEFAULT_BUILD
    args = fit.launch_plan(Path(main_file), vram_gb, avail_ram, build=build, context=cfg["ctx_size"], parallel=cfg.get("parallel", 1), engram_path=Path(engram_file) if engram_file else None, dspark_path=Path(dspark_file) if use_dspark else None, mmproj_path=Path(mmproj_file) if use_vision else None, dspark=use_dspark, vision=use_vision, data_dir=Path(model_dir))
    profile = {"exe": install_meta["engine_bin"], "args": args, "cwd": str(ctrl_dir or model_dir), "tokenizer": str(tok_dir), "model_name": cfg["alias"], "arch": fam.ARCH, "log": cfg["engine_log"], "lib_dirs": [install_meta["engine_dir"]], "port": int(cfg["port"]), "drafting": "auto" if use_dspark else "off", "family": fam.FAMILY, "backend": "cuda", "sampling": dict(getattr(fam, "SAMPLING_DEFAULTS", {"temperature": 1.0, "top_p": 1.0}))}
    if engram_file: profile[getattr(fam, "ENGRAM_CONFIG_KEY", "dsv41_engram")] = engram_file
    if use_dspark: profile[getattr(fam, "DSPARK_CONFIG_KEY", "dsv41_dspark")] = dspark_file
    if use_vision: profile[getattr(fam, "VISION_CONFIG_KEY", "dsv41_mmproj")], profile[getattr(fam, "VISION_DEVICE_KEY", "dsv41_vision_device")] = mmproj_file, ("gpu" if vram_gb >= 23.5 else "cpu")
    return profile

def cmd_build_profile():
    install_meta = json.loads(Path(os.environ["NEXUS_STRATA_INSTALL_META"]).read_text(encoding="utf-8"))
    manifest = json.loads(Path(os.environ["NEXUS_STRATA_MANIFEST_FILE"]).read_text(encoding="utf-8"))
    family = (os.environ.get("NEXUS_STRATA_FAMILY") or install_meta.get("family") or "").strip().lower()
    avail_ram, min_ram, low_ram_min = detect_available_ram_gb(), float((os.environ.get("NEXUS_STRATA_MIN_RAM_GB") or "0").strip() or "0"), float((os.environ.get("NEXUS_STRATA_LOW_RAM_MIN_GB") or "0").strip() or "0")
    use_low_ram = decide_low_ram(os.environ.get("NEXUS_STRATA_LOW_RAM") or "auto", avail_ram, min_ram, low_ram_min)
    if avail_ram > 0 and low_ram_min > 0 and avail_ram < low_ram_min: print(f"[Strata 内存告警] 当前可用系统内存 {avail_ram:.1f} GiB 低于低内存下限 {low_ram_min:.1f} GiB，可能触发 no host memory 失败", flush=True)
    raw_parallel = (os.environ.get("NEXUS_STRATA_PARALLEL") or "1").strip()
    parallel_slots = int(raw_parallel) if raw_parallel in ("1", "2", "3", "4") else 1
    cfg = {"alias": (os.environ.get("NEXUS_STRATA_ALIAS") or os.environ.get("NEXUS_STRATA_REPO") or "strata-model").strip(), "variant": (os.environ.get("NEXUS_STRATA_VARIANT") or "").strip(), "port": int((os.environ.get("NEXUS_STRATA_PORT") or "8000").strip()), "ctx_size": int((os.environ.get("NEXUS_STRATA_CTX") or "32768").strip() or "32768"), "parallel": parallel_slots, "kv_cache_type": (os.environ.get("NEXUS_STRATA_KV") or "").strip().lower(), "spec_mode": (os.environ.get("NEXUS_STRATA_SPEC_MODE") or "auto").strip().lower(), "vision_mode": (os.environ.get("NEXUS_STRATA_VISION_MODE") or "off").strip().lower(), "engine_log": (os.environ.get("NEXUS_STRATA_ENGINE_LOG") or "").strip(), "use_low_ram": use_low_ram, "avail_ram_gb": avail_ram}
    builders = {"q4_lite": _build_q4_lite_profile, "nemochonk": _build_nemochonk_profile, "qwen38": _build_qwen38_profile, "hy4": _build_hy4_profile, "ling32": _build_ling32_profile, "dsv41": _build_dsv41_profile}
    if family not in builders: raise ValueError(f"不支持生成 profile 的 Strata 家族: {family!r}")
    profile = builders[family](install_meta, manifest, cfg)
    _write_file_atomic(os.environ["NEXUS_STRATA_PROFILE_FILE"], json.dumps(profile, ensure_ascii=False, indent=2) + "\n", my_uid=os.getuid() if hasattr(os, "getuid") else None)
    print(f"[Strata 配置] profile.json 已生成（家族={family}，并发={parallel_slots}，可用内存={avail_ram:.1f} GiB，低内存={use_low_ram}，草稿={profile.get('drafting')}）", flush=True)

if __name__ == "__main__":
    try: cmd_build_profile()
    except Exception as exc:
        print(f"[Strata 配置错误] 生成 profile.json 失败: {exc}", flush=True)
        traceback.print_exc(file=sys.stdout); sys.stdout.flush(); sys.exit(1)
