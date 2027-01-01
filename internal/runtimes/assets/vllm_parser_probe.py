import contextlib, json, os, re, stat, subprocess, sys
from pathlib import Path

# 保存原始标准输出流供单测捕获；探测阶段全部库导入日志强制导向标准错误，避免污染参数输出。
_OUT = sys.stdout
SAFE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_.-]*$")
DFLASH_MODEL_RE = re.compile(r"^meta-models/Muse-Glimmer-1\.5-30B(?:-NVFP4)?-assistant$")
DISABLE_VALS = {"none", "off", "false", "disabled", "0"}

def _norm_override(raw):
    val = (raw or "").strip()
    if not val: return "", False
    if val.lower() in DISABLE_VALS: return "", True
    return (val if SAFE.fullmatch(val) else ""), False

def _dedup(items):
    out, seen = [], set()
    for it in items:
        s = str(it or "").strip()
        if s and SAFE.fullmatch(s) and s.lower() not in seen: seen.add(s.lower()); out.append(s)
    return tuple(out)


def _check_local_mtp_weights(model_dir, model_id):
    """纯本地检查权重索引或单文件 safetensors 头部是否保留 mtp.* 张量；无本地权重元数据时返回 None。"""
    idx_cands, st_cands = [], []
    if model_dir is not None:
        p = model_dir / "model.safetensors.index.json"
        if p.is_file(): idx_cands.append(p)
        st_cands.extend(sorted(model_dir.glob("*.safetensors"))[:2])
    elif model_id:
        try:
            from huggingface_hub import try_to_load_from_cache
            for fn in ("model.safetensors.index.json", "model.safetensors"):
                hit = try_to_load_from_cache(repo_id=model_id, filename=fn)
                if isinstance(hit, str) and hit: (idx_cands if fn.endswith(".json") else st_cands).append(Path(hit))
        except Exception:
            pass
    for fp in idx_cands:
        try:
            if fp.is_file() and fp.stat().st_size <= 32 * 1024 * 1024:
                wm = json.loads(fp.read_text(encoding="utf-8", errors="ignore")).get("weight_map")
                if isinstance(wm, dict) and wm: return any("mtp" in k.lower() for k in wm)
        except Exception:
            continue
    for fp in st_cands:
        try:
            if fp.is_file() and fp.stat().st_size >= 16:
                with fp.open("rb") as fh:
                    hlen = int.from_bytes(fh.read(8), "little")
                    if 2 <= hlen <= 16 * 1024 * 1024:
                        hdr = json.loads(fh.read(hlen).decode("utf-8", errors="ignore"))
                        if isinstance(hdr, dict) and hdr: return any("mtp" in k.lower() for k in hdr if k != "__metadata__")
        except Exception:
            continue
    return None


def _detect_local_mtp_layers(model_id):
    """仅读取本地目录或 HF 本地缓存的 config.json 与权重元数据判断是否内置真实 MTP 预测层，绝不发起联网下载。"""
    candidates, model_dir = [], None
    if model_id:
        p = Path(model_id)
        if p.is_dir(): model_dir = p; candidates.append(p / "config.json")
        else:
            try:
                from huggingface_hub import try_to_load_from_cache
                hit = try_to_load_from_cache(repo_id=model_id, filename="config.json")
                if isinstance(hit, str) and hit: candidates.append(Path(hit))
            except Exception:
                pass
    for fp in candidates:
        try:
            if not fp.is_file() or fp.stat().st_size > 4 * 1024 * 1024: continue
            obj = json.loads(fp.read_text(encoding="utf-8", errors="ignore"))
            tc = obj.get("text_config") if isinstance(obj.get("text_config"), dict) else {}
            best = max([v for src in (tc, obj) for k in ("num_nextn_predict_layers", "mtp_num_hidden_layers") if isinstance((v := src.get(k)), int)] or [0])
            if best > 0 and _check_local_mtp_weights(model_dir, model_id) is False: return 0
            return best
        except Exception:
            continue
    return None


def _read_template_file_text(fp):
    try:
        if not fp.is_file() or fp.stat().st_size > 2 * 1024 * 1024: return ""
        text = fp.read_text(encoding="utf-8", errors="ignore")
        if fp.name.endswith(".json"):
            tpl = json.loads(text).get("chat_template")
            if isinstance(tpl, str) and tpl.strip(): return tpl
            if isinstance(tpl, list):
                joined = "\n".join(str(x.get("template") or "") for x in tpl if isinstance(x, dict))
                if joined.strip(): return joined
            return ""
        return text if text.strip() else ""
    except Exception:
        return ""

def _collect_additional_templates(base_dir):
    out = []
    add_dir = base_dir / "additional_chat_templates"
    try:
        if not add_dir.is_dir(): return out
        cands = sorted(p for p in add_dir.glob("*.jinja") if p.is_file())
        cands.sort(key=lambda p: (0 if p.name.lower() == "tool_use.jinja" else (1 if "tool" in p.name.lower() else 2), p.name.lower()))
        out.extend(cands[:8])
    except Exception:
        pass
    return out

def _read_local_chat_template(model_id, explicit_tpl):
    """仅读取本地已存在的模板或 HF 本地缓存（含 Transformers 现代 additional_chat_templates/tool_use.jinja），绝不联网下载。"""
    candidates, seen = [], set()
    def _add(fp):
        key = str(fp)
        if key not in seen:
            seen.add(key); candidates.append(fp)
    if explicit_tpl:
        ep = Path(explicit_tpl)
        if ep.is_dir():
            for p in _collect_additional_templates(ep): _add(p)
            _add(ep / "chat_template.jinja"); _add(ep / "tokenizer_config.json")
        else:
            _add(ep)
    if model_id:
        p = Path(model_id)
        if p.is_dir():
            for ap in _collect_additional_templates(p): _add(ap)
            _add(p / "chat_template.jinja"); _add(p / "tokenizer_config.json")
        else:
            try:
                from huggingface_hub import try_to_load_from_cache
                snap_dirs = []
                for fname in ("additional_chat_templates/tool_use.jinja", "chat_template.jinja", "tokenizer_config.json"):
                    hit = try_to_load_from_cache(repo_id=model_id, filename=fname)
                    if isinstance(hit, str) and hit:
                        hp = Path(hit); _add(hp)
                        if fname in ("chat_template.jinja", "tokenizer_config.json") and hp.parent not in snap_dirs: snap_dirs.append(hp.parent)
                for sd in snap_dirs:
                    for ap in _collect_additional_templates(sd): _add(ap)
            except Exception:
                pass
    parts = [txt for fp in candidates if (txt := _read_template_file_text(fp))]
    return "\n".join(parts)


def _infer_tool_from_template(tpl):
    if not tpl: return ()
    if "tool\u2581calls\u2581begin" in tpl or "<\uff5ctool" in tpl: return ("deepseek_v31", "deepseek_v3")
    if "[TOOL_CALLS]" in tpl: return ("mistral",)
    if "<|python_tag|>" in tpl: return ("llama3_json",)
    if "<|tool_call>" in tpl and "call:" in tpl: return ("gemma4",)
    if "<tool_call>" in tpl and ("<function=" in tpl or "<parameter=" in tpl): return ("qwen3_coder", "qwen3_xml")
    if "<tool_call>" in tpl: return ("hermes",)
    return ()


def _family_candidates(low):
    repo = (low or "").rsplit("/", 1)[-1]
    has_r1 = bool(re.search(r"(?:^|[^a-z0-9])r1(?:$|[^a-z0-9])", repo))
    r_cands, t_cands, want_prefix = (), (), False
    if "deepseek" in repo:
        is_distill = has_r1 and any(k in repo for k in ("qwen", "llama", "distill"))
        if is_distill:
            r_cands = ("deepseek_r1", "qwen3", "deepseek_v41", "deepseek_v4")
            t_cands = ("hermes", "deepseek_v3", "deepseek_v31")
        else:
            r_cands = ("deepseek_r1", "deepseek_v41", "deepseek_v4") if has_r1 else ("deepseek_v41", "deepseek_v4", "deepseek_r1")
            t_cands = ("deepseek_v41", "deepseek_v4", "deepseek_v31", "deepseek_v3", "hermes")
        want_prefix = True
    elif re.search(r"qwen[-_]?4(?:\.[0-9]+)?(?:\b|[^0-9])", repo):
        r_cands = ("qwen4", "qwen3")
        t_cands = ("qwen4", "qwen3_coder", "hermes") if "coder" in repo else ("qwen4", "hermes", "qwen3_xml", "qwen3_coder")
        want_prefix = True
    elif re.search(r"qwen[-_]?3(?:\.[0-9]+)?(?:\b|[^0-9])", repo) or "qwq" in repo:
        # Qwen3-Coder 非思考模型不输出 <think>，默认不挂载思考解析器以免正文被误分流为空。
        r_cands = () if ("coder" in repo and "think" not in repo and "reason" not in repo) else ("qwen3", "deepseek_r1")
        t_cands = ("qwen3_coder", "hermes") if "coder" in repo else ("hermes", "qwen3_xml", "qwen3_coder")
        want_prefix = True
    elif re.search(r"qwen[-_]?2(?:\.[0-9]+)?(?:\b|[^0-9])", repo):
        t_cands, want_prefix = ("hermes",), True
    elif re.search(r"gemma[-_]?4(?:\b|[^0-9])", repo):
        r_cands, t_cands, want_prefix = ("gemma4",), ("gemma4", "hermes"), True
    elif re.search(r"glm[-_]?4(?:\.[0-9]+|7)?(?:\b|[^0-9])", repo):
        r_cands = ("glm45", "glm4", "deepseek_r1")
        if re.search(r"glm[-_]?4(?:\.7|7)(?:\b|[^0-9])", repo):
            t_cands = ("glm47", "glm45", "glm4", "hermes")
        else:
            t_cands = ("glm45", "glm47", "glm4", "hermes")
        want_prefix = True
    elif "muse" in repo and "glimmer" in repo:
        r_cands, t_cands, want_prefix = ("muse_glimmer", "muse"), ("muse_glimmer", "muse", "hermes"), True
    elif "minimax" in repo:
        r_cands, t_cands, want_prefix = ("minimax_m3", "minimax_m2", "deepseek_r1"), ("minimax_m3", "minimax_m2", "hermes"), True
    elif "kimi" in repo:
        r_cands, t_cands, want_prefix = ("kimi_k3", "kimi_k2", "deepseek_r1"), ("kimi_k3", "kimi_k2", "hermes"), True
    elif "nemotron" in repo:
        r_cands, t_cands, want_prefix = ("deepseek_r1", "qwen3"), ("qwen3_coder", "nemotron_json", "hermes"), True
    elif "dolphin" in repo:
        t_cands, want_prefix = ("hermes", "mistral"), True
    elif any(k in repo for k in ("mistral", "mixtral", "ministral", "devstral", "pixtral", "magistral")):
        r_cands = ("mistral",) if ("reasoning" in repo or "magistral" in repo) else ()
        t_cands, want_prefix = ("mistral", "hermes"), True
    elif re.search(r"llama[-_]?4(?:\.[0-9]+)?(?:\b|[^0-9])", repo):
        t_cands, want_prefix = ("llama4_pythonic", "llama3_json", "hermes"), True
    elif re.search(r"llama[-_]?3(?:\.[0-9]+)?(?:\b|[^0-9])", repo):
        t_cands, want_prefix = ("llama3_json", "hermes"), True
    elif "gpt-oss" in repo or "gpt_oss" in repo or "gptoss" in repo:
        r_cands, t_cands, want_prefix = ("openai_gptoss", "gptoss", "deepseek_r1"), ("openai", "hermes"), True
    elif "hermes" in repo:
        t_cands, want_prefix = ("hermes",), True
    elif "internlm" in repo:
        t_cands, want_prefix = ("internlm", "hermes"), True
    elif "granite" in repo:
        t_cands, want_prefix = ("granite", "granite-20b-fc", "hermes"), True
    return r_cands, t_cands, want_prefix


def _probe_main():
    model_id = (os.environ.get("NEXUS_CHECK_MODEL_ID") or "").strip()
    extra_args = (os.environ.get("NEXUS_VLLM_EXTRA_ARGS") or "").strip()
    explicit_tool, disable_tool = _norm_override(os.environ.get("NEXUS_VLLM_TOOL_PARSER"))
    explicit_reason, disable_reason = _norm_override(os.environ.get("NEXUS_VLLM_REASONING_PARSER"))
    explicit_tpl = (os.environ.get("NEXUS_VLLM_CHAT_TEMPLATE") or "").strip()
    low = model_id.lower()

    r_cands, t_cands, want_prefix = _family_candidates(low)
    tpl_cands = _infer_tool_from_template(_read_local_chat_template(model_id, explicit_tpl))
    if tpl_cands:
        t_cands = _dedup(list(tpl_cands) + list(t_cands))
    if explicit_tool:
        t_cands = _dedup([explicit_tool] + list(t_cands))
    if explicit_reason:
        r_cands = _dedup([explicit_reason] + list(r_cands))

    skip_reasoning = disable_reason or ("--reasoning-parser" in extra_args)
    skip_tool = disable_tool or ("--tool-call-parser" in extra_args) or ("--enable-auto-tool-choice" in extra_args)
    skip_prefix = ("--enable-prefix-caching" in extra_args) or ("--no-enable-prefix-caching" in extra_args)
    quant_flags = (os.environ.get("NEXUS_VLLM_QUANT_FLAGS") or "").strip()
    kv_dtype = (os.environ.get("NEXUS_VLLM_KV_DTYPE") or "").strip().lower()
    spec_mode = (os.environ.get("NEXUS_VLLM_SPEC_MODE") or "").strip().lower()
    spec_n_raw = (os.environ.get("NEXUS_VLLM_SPEC_N") or "").strip()
    spec_model = (os.environ.get("NEXUS_VLLM_SPEC_MODEL") or "").strip()
    autotune_mode = (os.environ.get("NEXUS_VLLM_AUTOTUNE") or "").strip().lower()
    max_seqs_raw = (os.environ.get("NEXUS_VLLM_MAX_NUM_SEQS") or "").strip()
    moe_backend = (os.environ.get("NEXUS_VLLM_MOE_BACKEND") or "").strip().lower()

    help_err = ""
    try:
        proc = subprocess.run([sys.executable, "-m", "vllm.entrypoints.openai.api_server", "--help"], capture_output=True, text=True, timeout=60)
        help_txt = (proc.stdout or "") + "\n" + (proc.stderr or "")
    except Exception as exc:
        help_txt, help_err = "", f"{type(exc).__name__}: {str(exc)[:120]}"

    def choices(flag):
        m = re.search(re.escape(flag) + r"\s+\{([^}]+)\}", help_txt, re.S)
        return [re.sub(r"\s+", "", x) for x in m.group(1).split(",") if SAFE.fullmatch(re.sub(r"\s+", "", x))] if m else []

    def collect_registered(mod_paths, attr_name, dict_attr, flag_name):
        names, mgrs = [], []
        for mp in mod_paths:
            try:
                mgr = getattr(__import__(mp, fromlist=[attr_name]), attr_name, None)
                if mgr is None: continue
                mgrs.append(mgr)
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
        return names, mgrs

    def verify_loadable(name, mgrs, getter_name):
        checked, last_exc = False, None
        for mgr in mgrs:
            getter = getattr(mgr, getter_name, None)
            if not callable(getter): continue
            checked = True
            try:
                if getter(name) is not None: return True
            except Exception as exc:
                last_exc = exc
        if not checked: return True
        if last_exc is not None:
            print(f"[解析器探测] 跳过不可用解析器 {name}（{type(last_exc).__name__}: {str(last_exc)[:100]}）", file=sys.stderr)
        return False

    def pick_ordered(cands, reg):
        if not cands or not reg: return []
        low_map, ordered, seen = {r.lower(): r for r in reg}, [], set()
        for c in cands:
            hit = low_map.get(c.lower())
            if hit and hit.lower() not in seen: seen.add(hit.lower()); ordered.append(hit)
        for c in cands:
            cl = c.lower()
            for r in reg:
                rl = r.lower()
                if (rl.startswith(cl + "_") or rl.startswith(cl + "-")) and rl not in seen: seen.add(rl); ordered.append(r)
        return ordered

    def pick_verified(cands, reg, mgrs, getter_name):
        return next((c for c in pick_ordered(cands, reg) if verify_loadable(c, mgrs, getter_name)), "")

    flags = ["--allowed-media-domains", "inline-only.invalid"] if "--allowed-media-domains" in help_txt else []
    if "muse" in low and "glimmer" in low and "--generation-config" in help_txt and "--generation-config" not in extra_args:
        flags.extend(["--generation-config", "auto"])

    pr, pt = "", ""
    if not skip_reasoning and "--reasoning-parser" in help_txt and r_cands:
        r_reg, r_mgrs = collect_registered(
            ("vllm.reasoning", "vllm.reasoning.abs_reasoning_parsers", "vllm.entrypoints.openai.reasoning_parsers", "vllm.entrypoints.openai.reasoning_parsers.abs_reasoning_parsers"),
            "ReasoningParserManager", "reasoning_parsers", "--reasoning-parser",
        )
        pr = pick_verified(r_cands, r_reg, r_mgrs, "get_reasoning_parser")
        if explicit_reason and pr.lower() != explicit_reason.lower():
            print(f"[解析器探测] 显式指定的思考解析器 {explicit_reason} 不可用，已回退至 {pr or '无'}", file=sys.stderr)
        if pr: flags.extend(["--reasoning-parser", pr])

    if not skip_tool and "--enable-auto-tool-choice" in help_txt and "--tool-call-parser" in help_txt and t_cands:
        t_reg, t_mgrs = collect_registered(
            (
                "vllm.tool_parsers",
                "vllm.tool_parsers.abstract_tool_parser",
                "vllm.entrypoints.openai.tool_parsers",
                "vllm.entrypoints.openai.tool_parsers.abstract_tool_parser",
            ),
            "ToolParserManager",
            "tool_parsers",
            "--tool-call-parser",
        )
        pt = pick_verified(t_cands, t_reg, t_mgrs, "get_tool_parser")
        if explicit_tool and pt.lower() != explicit_tool.lower():
            print(f"[解析器探测] 显式指定的工具解析器 {explicit_tool} 不可用，已回退至 {pt or '无'}", file=sys.stderr)
        if pt:
            flags.extend(["--enable-auto-tool-choice", "--tool-call-parser", pt])

    if not skip_prefix and want_prefix and "--enable-prefix-caching" in help_txt:
        flags.append("--enable-prefix-caching")
    if autotune_mode == "max_throughput":
        print("[核函数调优] 已开启极限吞吐模式（保留 FlashInfer 核函数自调优）", file=sys.stderr)
    elif "--disable-flashinfer-autotune" in help_txt and "--disable-flashinfer-autotune" not in extra_args:
        flags.append("--disable-flashinfer-autotune")

    if kv_dtype in ("fp8", "nvfp4") and "--kv-cache-dtype" in help_txt:
        if "--kv-cache-dtype" not in quant_flags and "--kv-cache-dtype" not in extra_args:
            flags.extend(["--kv-cache-dtype", kv_dtype])
            if kv_dtype == "nvfp4" and re.search(r"qwen[-_]?4(?:\.[0-9]+)?(?:\b|[^0-9])", low):
                has_idx = "--attention-config.indexer_kv_dtype" in help_txt or "--attention-config" in help_txt
                if has_idx and "--attention-config.indexer_kv_dtype" not in quant_flags and "indexer_kv_dtype" not in extra_args:
                    flags.extend(["--attention-config.indexer_kv_dtype", "fp8"])
            print(f"[缓存加速] 已启用 vLLM 键值缓存量化：--kv-cache-dtype {kv_dtype}", file=sys.stderr)

    # 显式下发安全 --max-num-seqs（默认 64），杜绝 vLLM 在 96GB 大卡上默认 1024 撞爆混合 Mamba/GDN 缓存块上限。
    if "--max-num-seqs" in help_txt and "--max-num-seqs" not in quant_flags and "--max-num-seqs" not in extra_args:
        eff_seqs = int(max_seqs_raw) if (max_seqs_raw.isdigit() and 1 <= int(max_seqs_raw) <= 1024) else 64
        flags.extend(["--max-num-seqs", str(eff_seqs)])

    allowed_moe = {"b12x", "flashinfer_trtllm", "flashinfer_cutlass", "flashinfer_cutedsl", "triton", "batched_triton", "marlin"}
    if moe_backend in allowed_moe and "--moe-backend" in help_txt and "--moe-backend" not in extra_args:
        flags.extend(["--moe-backend", moe_backend])
        print(f"[核函数后端] 已指定 vLLM MoE 计算后端：--moe-backend {moe_backend}", file=sys.stderr)

    spec_json = ""
    if spec_mode == "dflash" and "--speculative-config" in help_txt and "--speculative-config" not in extra_args:
        if not DFLASH_MODEL_RE.fullmatch(spec_model):
            print(f"[投机解码] 拒绝未受审 DFlash 草稿仓库 {spec_model or '空'}，已跳过投机解码", file=sys.stderr)
        else:
            dflash_ok = "dflash" in help_txt.lower()
            if not dflash_ok:
                try:
                    import importlib.util as _iu
                    dflash_ok = any(_iu.find_spec(m) is not None for m in ("vllm.v1.spec_decode.dflash", "vllm.spec_decode.dflash"))
                except Exception:
                    dflash_ok = False
            if not dflash_ok:
                try:
                    from vllm.config.speculative import SpeculativeConfig as _SC
                    dflash_ok = "dflash" in str(getattr(_SC, "__annotations__", "")).lower()
                except Exception:
                    dflash_ok = False
            if dflash_ok:
                spec_n = int(spec_n_raw) if spec_n_raw.isdigit() and 1 <= int(spec_n_raw) <= 16 else 15
                spec_json = f'{{"method":"dflash","model":"{spec_model}","num_speculative_tokens":{spec_n}}}'
                print(f"[投机解码] 已启用官方 DFlash-2 投机解码（model={spec_model}，num_speculative_tokens={spec_n}）", file=sys.stderr)
            else:
                print("[投机解码] 当前 vLLM 暂不支持 dflash 投机解码，已自动回退常规解码以保底启动", file=sys.stderr)
    elif moe_backend == "b12x" and spec_mode in ("mtp", "auto"):
        print("[投机解码] 当前已启用 Blackwell b12x 专家后端，为兼容未量化 MTP 层已自动跳过投机解码", file=sys.stderr)
    elif spec_mode in ("mtp", "auto") and "--speculative-config" in help_txt and "--speculative-config" not in extra_args:
        spec_n = int(spec_n_raw) if spec_n_raw.isdigit() and 1 <= int(spec_n_raw) <= 8 else 2
        mtp_layers = _detect_local_mtp_layers(model_id)
        if spec_mode == "mtp":
            if mtp_layers == 0:
                print("[投机解码] 检测到当前模型配置或权重不含原生 MTP 预测层，已自动跳过以防启动失败", file=sys.stderr)
            else:
                spec_json = f'{{"method":"mtp","num_speculative_tokens":{spec_n}}}'
                print(f"[投机解码] 已启用原生 MTP 投机解码（num_speculative_tokens={spec_n}）", file=sys.stderr)
        elif mtp_layers is not None and mtp_layers >= 1:
            spec_json = f'{{"method":"mtp","num_speculative_tokens":{spec_n}}}'
            print(f"[投机解码] 自动识别到模型内置 {mtp_layers} 层 MTP 预测头，已开启原生投机加速（num_speculative_tokens={spec_n}）", file=sys.stderr)

    note = f"（help 探测异常：{help_err}）" if help_err else ("（配方显式关闭工具解析）" if disable_tool else ("（未匹配到当前引擎已注册的工具解析器）" if not pt and not skip_tool else ""))
    print(f"[解析器探测] 模型={model_id or 'unknown'} 思考解析器={pr or '无'} 工具解析器={pt or '无'}{note}", file=sys.stderr)
    return " ".join(flags), spec_json


_saved_fd1 = None
try:
    _out_fd = _OUT.fileno()
    _err_fd = sys.stderr.fileno()
    if _out_fd == 1 and _err_fd >= 0:
        _OUT.flush()
        sys.stderr.flush()
        _saved_fd1 = os.dup(1)
        os.dup2(_err_fd, 1)
except Exception:
    _saved_fd1 = None

_RESULT, _SPEC_JSON = "", ""
try:
    with contextlib.redirect_stdout(sys.stderr):
        _RESULT, _SPEC_JSON = _probe_main()
finally:
    if _saved_fd1 is not None:
        try:
            sys.stdout.flush()
            sys.stderr.flush()
        except Exception:
            pass
        try:
            os.dup2(_saved_fd1, 1)
        finally:
            os.close(_saved_fd1)


def _write_secure_out(path_str, content):
    _p = Path(path_str)
    _uid = os.getuid() if hasattr(os, "getuid") else None
    _parent_ok = _p.is_absolute() and not _p.is_symlink() and not any(par.is_symlink() for par in _p.parents)
    if _parent_ok and _uid is not None and _p.parent.exists():
        _pst = _p.parent.lstat()
        if _pst.st_uid != _uid or (_pst.st_mode & 0o022) != 0:
            _parent_ok = False
    if _parent_ok:
        _flags = os.O_WRONLY | os.O_CREAT | os.O_TRUNC | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_BINARY", 0)
        _fd = os.open(str(_p), _flags, 0o600)
        with os.fdopen(_fd, "wb") as _fh:
            _st = os.fstat(_fh.fileno())
            if not stat.S_ISREG(_st.st_mode) or (_uid is not None and _st.st_uid != _uid):
                raise OSError("结果文件非当前用户普通文件")
            _fh.write(((content + "\n") if content else "").encode("utf-8"))


_OUT_FILE = (os.environ.get("NEXUS_VLLM_PARSER_OUT") or "").strip()
if _OUT_FILE:
    try:
        _write_secure_out(_OUT_FILE, _RESULT)
    except Exception as _exc:
        print(f"[解析器探测] 写入结果文件失败（{type(_exc).__name__}）", file=sys.stderr)
elif _RESULT:
    print(_RESULT, file=_OUT)

_SPEC_FILE = (os.environ.get("NEXUS_VLLM_SPEC_OUT") or "").strip()
if _SPEC_FILE and _SPEC_JSON:
    try:
        _write_secure_out(_SPEC_FILE, _SPEC_JSON)
    except Exception as _exc:
        print(f"[投机解码] 写入参数文件失败（{type(_exc).__name__}）", file=sys.stderr)
