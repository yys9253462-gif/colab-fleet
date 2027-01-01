# 「我的音色」：参考录音克隆与训练音色（VoxCPM2 LoRA、OmniVoice 适配器、Qwen3-TTS 训练模型）按请求切换。
# 本文件拼接在 multimodal_server.py 之前，共用其全局变量与导入。


def _reference_wav_path(req: _AudReq) -> Optional[str]:
    """把请求携带的参考录音写入私有缓存文件（按内容哈希真 LRU 复用），返回文件路径；无参考录音返回 None。"""
    raw_b64 = (req.reference_audio_b64 or "").strip()
    if not raw_b64:
        return None
    import hashlib

    try:
        raw = base64.b64decode(raw_b64, validate=True)
    except Exception:
        raise HTTPException(status_code=422, detail="参考录音不是有效的 base64")
    if len(raw) < 44 or raw[:4] != b"RIFF" or raw[8:12] != b"WAVE":
        raise HTTPException(status_code=422, detail="参考录音必须是 WAV")
    uid = os.getuid() if hasattr(os, "getuid") else None
    env_run = (os.environ.get("NEXUS_RUN_DIR") or "").strip()
    if env_run:
        root = Path(env_run)
    else:
        home = (os.environ.get("HOME") or "").strip().rstrip("/")
        hp = Path(home) if home else None
        if (hp is not None and hp.is_absolute() and ".." not in hp.parts and not home.startswith("//")
                and hp not in (Path("/"), Path("/tmp")) and not any(p.is_symlink() for p in (hp, *hp.parents))
                and hp.is_dir() and (uid is None or hp.lstat().st_uid == uid)):
            root = hp / ".cache" / "colab-nexus" / "run"
        else:
            root = Path(f"/tmp/colab-nexus-run-{uid}")
    cache_dir = root / "voice_refs"
    if (str(root).startswith("//") or not root.is_absolute() or root in (Path("/"), Path("/tmp")) or ".." in root.parts
            or any(p.is_symlink() for p in root.parents)):
        raise HTTPException(status_code=422, detail="参考音频缓存目录不可用")
    try:
        for folder in (root, cache_dir):
            if folder.is_symlink():
                raise HTTPException(status_code=422, detail="参考音频缓存目录不可用")
            folder.mkdir(mode=0o700, exist_ok=True)
            st = folder.lstat()
            if folder.is_symlink() or not folder.is_dir() or (uid is not None and (
                    st.st_uid != uid or st.st_mode & 0o777 != 0o700)):
                raise HTTPException(status_code=422, detail="参考音频缓存目录权限异常")
    except OSError:
        raise HTTPException(status_code=422, detail="参考音频缓存目录不可用")
    digest = hashlib.sha256(raw).hexdigest()
    path = cache_dir / (digest[:32] + ".wav")
    if path.is_symlink() or cache_dir.is_symlink():
        raise HTTPException(status_code=422, detail="参考音频缓存目录不可用")
    cache_valid = False
    if path.is_file():
        try:
            st_f = path.lstat()
            if not path.is_symlink() and int(st_f.st_size) == len(raw):
                h_cur = hashlib.sha256()
                with open(path, "rb") as rf:
                    while True:
                        blk = rf.read(65536)
                        if not blk:
                            break
                        h_cur.update(blk)
                cache_valid = (h_cur.hexdigest() == digest)
        except OSError:
            cache_valid = False
    if cache_valid:
        try:
            os.utime(path, None)
        except OSError:
            pass
    else:
        tmp_name = None
        try:
            with tempfile.NamedTemporaryFile(dir=cache_dir, prefix=".ref_", suffix=".tmp", delete=False) as tmp:
                tmp_name = tmp.name
                tmp.write(raw)
                tmp.flush()
                try:
                    os.fsync(tmp.fileno())
                except (OSError, AttributeError, ValueError):
                    pass
            if os.name == "posix":
                os.chmod(tmp_name, 0o600)
            os.replace(tmp_name, path)
            tmp_name = None
        except OSError:
            raise HTTPException(status_code=500, detail="参考录音缓存写入或损坏重建失败")
        finally:
            if tmp_name:
                try:
                    Path(tmp_name).unlink(missing_ok=True)
                except OSError:
                    pass
        # 只回收本服务命名的哈希缓存，不碰其他文件；按 mtime 倒序保留最近 31 个旧文件（真 LRU）。
        import re
        old_scored = []
        for p in cache_dir.iterdir():
            if p == path or not re.fullmatch(r"[0-9a-f]{32}\.wav", p.name):
                continue
            try:
                if not p.is_symlink() and p.is_file():
                    old_scored.append((p.stat().st_mtime, p))
            except OSError:
                continue
        for _mt, stale in sorted(old_scored, key=lambda x: x[0], reverse=True)[31:]:
            try:
                stale.unlink(missing_ok=True)
            except OSError:
                pass
    return str(path)


def _require_clone_kwargs(fn: Any, kw: Dict[str, Any], required: List[str], model_label: str) -> Dict[str, Any]:
    """过滤掉函数不认识的参数；若克隆所需参数被过滤掉则明确报错，绝不悄悄退回默认音色。"""
    filtered = _filter_kwargs_for_callable(fn, kw)
    if not any(k in filtered for k in required):
        raise HTTPException(status_code=422, detail=f"当前安装的 {model_label} 版本不支持参考录音克隆，请重新部署以更新依赖")
    return filtered


def _apply_voxcpm_lora(pipe: Any, lora_id: Optional[str]) -> None:
    """按请求切换 VoxCPM2 训练音色；未指定时关闭 LoRA 回到原始模型。调用方已持有显卡锁。"""
    global _VOXCPM_LORA_CURRENT
    lid = (lora_id or "").strip()
    if not lid:
        if _VOXCPM_LORA_READY:
            pipe.set_lora_enabled(False)
        return
    if not _VOXCPM_LORA_READY:
        raise HTTPException(status_code=422, detail="当前 VoxCPM 版本不支持训练音色，请重新部署 VoxCPM2")
    lora_dir = _trained_dir(lid, "lora_weights.safetensors")
    if _VOXCPM_LORA_CURRENT != lid:
        if _VOXCPM_LORA_CURRENT:
            pipe.unload_lora()
        _VOXCPM_LORA_CURRENT = ""
        loaded = pipe.load_lora(str(lora_dir))
        if isinstance(loaded, tuple) and loaded and not loaded[0]:
            raise HTTPException(status_code=422, detail="训练音色文件与模型结构不匹配")
        _VOXCPM_LORA_CURRENT = lid
    pipe.set_lora_enabled(True)


def _trained_dir(lora_id: str, weight_file: str) -> Path:
    import os
    import re
    if not re.fullmatch(r"voice-[a-f0-9]{12}", lora_id):
        raise HTTPException(status_code=422, detail="训练音色标识无效")
    raw_base = globals().get("VOICE_LORA_DIR") or ""
    if not raw_base:
        resolver = globals().get("_default_voice_lora_dir")
        raw_base = resolver() if resolver else ""
    if not raw_base:
        raise HTTPException(status_code=422, detail="训练音色目录异常")
    base = Path(raw_base)
    my_uid = os.getuid() if hasattr(os, "getuid") else None
    checks = [(base, 0o022)]
    if base.name == "voice_loras" and base.parent.name == "colab-nexus" and base.parent.parent.name == ".cache":
        if base.parent.parent.parent.is_symlink():
            raise HTTPException(status_code=422, detail="训练音色目录异常")
        # $HOME/.cache 在标准非 root 默认 umask 002 下为 0775（组可写），仅禁全局可写（0o002）；专属子目录维持 0o022 严检（A25-03）。
        checks = [(base.parent.parent, 0o002), (base.parent, 0o022), (base, 0o022)]
    for p, bad_bits in checks:
        if p.is_symlink():
            raise HTTPException(status_code=422, detail="训练音色目录异常")
        if p.exists():
            st = p.lstat()
            if not p.is_dir() or (my_uid is not None and (st.st_uid != my_uid or (st.st_mode & bad_bits) != 0)):
                raise HTTPException(status_code=422, detail="训练音色目录异常")
    if not base.exists():
        raise HTTPException(status_code=409, detail="lora_missing")
    d = base / lora_id
    if d.is_symlink():
        raise HTTPException(status_code=422, detail="训练音色目录异常")
    if d.exists():
        st_d = d.lstat()
        if not d.is_dir() or (my_uid is not None and (st_d.st_uid != my_uid or (st_d.st_mode & 0o022) != 0)):
            raise HTTPException(status_code=422, detail="训练音色目录异常")
    w = d / weight_file
    if w.is_symlink() or d.resolve().parent != base.resolve():
        raise HTTPException(status_code=422, detail="训练音色目录异常")
    if w.exists() and my_uid is not None:
        st_w = w.lstat()
        if st_w.st_uid != my_uid or (st_w.st_mode & 0o022) != 0:
            raise HTTPException(status_code=422, detail="训练音色文件属主异常")
    if not w.is_file():
        raise HTTPException(status_code=409, detail="lora_missing")
    return d


def _omnivoice_adapter(pipe: Any, lora_id: Optional[str]) -> Any:
    """返回包裹本次合成的上下文：指定训练音色时启用对应适配器，否则临时关闭全部适配器；失败绝不污染缓存表。"""
    global _OMNI_PEFT
    import contextlib

    lid = (lora_id or "").strip()
    if globals().get("_OMNI_CACHE_POISONED", False):
        raise HTTPException(status_code=503, detail="OmniVoice 适配器状态无法确认，请重启该模型服务后重试")
    if not lid:
        return _OMNI_PEFT.disable_adapter() if _OMNI_PEFT is not None else contextlib.nullcontext()
    d = _trained_dir(lid, "adapter_model.safetensors")
    try:
        from peft import PeftModel
    except Exception:
        raise HTTPException(status_code=422, detail="这张卡的 OmniVoice 环境缺少 peft，请重新部署 OmniVoice 后再使用训练音色")
    rel_gpu = globals().get("_release_gpu_memory")
    newly_loaded = False
    if _OMNI_PEFT is None:
        try:
            peft_inst = PeftModel.from_pretrained(pipe, str(d), adapter_name=lid)
        except Exception:
            # PEFT 加载失败可能已原位修改基座；不继续叠加载荷。
            globals()["_OMNI_CACHE_POISONED"] = True
            raise
        try:
            peft_inst.set_adapter(lid)
        except Exception:
            globals()["_OMNI_CACHE_POISONED"] = True
            try:
                peft_inst.delete_adapter(lid)
            except Exception:
                pass
            raise
        _OMNI_PEFT = peft_inst
        _OMNI_ADAPTERS.append(lid)
        return contextlib.nullcontext()
    if lid not in _OMNI_ADAPTERS:
        while len(_OMNI_ADAPTERS) >= 3:
            old = _OMNI_ADAPTERS[0]
            try:
                _OMNI_PEFT.delete_adapter(old)
                remaining = getattr(_OMNI_PEFT, "peft_config", None)
                if isinstance(remaining, dict) and old in remaining:
                    raise RuntimeError("PEFT adapter still resident after delete")
            except Exception:
                # 未确认释放则禁止加载下一音色，否则真实显存驻留数失控。
                globals()["_OMNI_CACHE_POISONED"] = True
                raise HTTPException(status_code=503, detail="OmniVoice 适配器释放未确认，请重启模型服务")
            _OMNI_ADAPTERS.pop(0)
            if callable(rel_gpu):
                rel_gpu()
        try:
            _OMNI_PEFT.load_adapter(str(d), adapter_name=lid)
        except Exception:
            # load_adapter 可在抛错前部分加载；状态不明时禁止后续叠加。
            globals()["_OMNI_CACHE_POISONED"] = True
            raise
        newly_loaded = True
    try:
        _OMNI_PEFT.set_adapter(lid)
    except Exception:
        globals()["_OMNI_CACHE_POISONED"] = True
        if newly_loaded:
            try:
                _OMNI_PEFT.delete_adapter(lid)
            except Exception:
                pass
        raise
    if lid in _OMNI_ADAPTERS:
        _OMNI_ADAPTERS.remove(lid)
    _OMNI_ADAPTERS.append(lid)
    return contextlib.nullcontext()


def _qwen_trained_pipe(lora_id: str) -> Any:
    """加载 Qwen3-TTS 训练出的完整模型（辅助文件复用当前部署的同系列模型，换基座时自动更新失效软链）。"""
    # 缓存命中也复核权重仍在，避免远端清理后继续使用已删除的音色。
    try:
        d = _trained_dir(lora_id, "model.safetensors")
        if not (d / "config.json").is_file():
            raise HTTPException(status_code=409, detail="lora_missing")
    except Exception:
        _QWEN_TRAINED.pop(lora_id, None)
        raise
    if lora_id in _QWEN_TRAINED:
        pipe = _QWEN_TRAINED.pop(lora_id)
        _QWEN_TRAINED[lora_id] = pipe
        return pipe
    base = Path(MODEL_DIR)
    for name in ("vocab.json", "merges.txt", "tokenizer_config.json", "preprocessor_config.json", "generation_config.json", "speech_tokenizer"):
        src, dst = base / name, d / name
        if not src.exists():
            continue
        if dst.is_symlink():
            try:
                if dst.resolve() != src.resolve():
                    dst.unlink(missing_ok=True)
            except (OSError, RuntimeError):
                dst.unlink(missing_ok=True)
        if not dst.exists():
            try:
                dst.symlink_to(src)
            except OSError:
                import shutil
                shutil.copytree(src, dst) if src.is_dir() else shutil.copy2(src, dst)
    import torch
    cuda = getattr(torch.cuda, "is_available", lambda: True)()
    device = "cuda:0" if cuda else "cpu"
    capacity = 2
    if not cuda:
        capacity = 1
    else:
        try:
            tot_mem = torch.cuda.get_device_properties(0).total_memory if hasattr(torch.cuda, "get_device_properties") else 0
            free_mem = torch.cuda.mem_get_info(0)[0] if hasattr(torch.cuda, "mem_get_info") else tot_mem
            if (tot_mem and tot_mem < 20 * 1024**3) or (free_mem < 10 * 1024**3 and (tot_mem or hasattr(torch.cuda, "mem_get_info"))):
                capacity = 1
        except Exception:
            capacity = 1
    while len(_QWEN_TRAINED) >= capacity:
        _QWEN_TRAINED.pop(next(iter(_QWEN_TRAINED)))
        rel_gpu = globals().get("_release_gpu_memory")
        if callable(rel_gpu):
            rel_gpu()
        else:
            import gc
            gc.collect()
            try:
                torch.cuda.empty_cache()
            except Exception:
                pass
    from qwen_tts import Qwen3TTSModel

    q_dtype = _pick_torch_dtype() if cuda else torch.float32
    try:
        pipe = Qwen3TTSModel.from_pretrained(str(d), device_map=device, dtype=q_dtype, attn_implementation="sdpa")
    except TypeError as exc:
        err_l = str(exc).lower()
        if any(k in err_l for k in ("attn_implementation", "dtype", "unexpected keyword")):
            try:
                if "dtype" in err_l:
                    pipe = Qwen3TTSModel.from_pretrained(str(d), device_map=device, torch_dtype=q_dtype)
                else:
                    pipe = Qwen3TTSModel.from_pretrained(str(d), device_map=device, dtype=q_dtype)
            except TypeError as exc2:
                if any(k in str(exc2).lower() for k in ("dtype", "torch_dtype", "device_map", "unexpected keyword")):
                    pipe = Qwen3TTSModel.from_pretrained(str(d), device_map=device, torch_dtype=q_dtype) if "torch_dtype" not in str(exc2).lower() else Qwen3TTSModel.from_pretrained(str(d))
                else:
                    raise
        else:
            raise
    _QWEN_TRAINED[lora_id] = pipe
    return pipe
