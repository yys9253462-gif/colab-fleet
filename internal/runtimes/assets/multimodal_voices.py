# 「我的音色」：参考录音克隆与训练音色（VoxCPM2 LoRA、OmniVoice 适配器、Qwen3-TTS 训练模型）按请求切换。
# 本文件拼接在 multimodal_server.py 之前，共用其全局变量与导入。


def _reference_wav_path(req: _AudReq) -> Optional[str]:
    """把请求携带的参考录音写入私有缓存文件（按内容哈希复用），返回文件路径；无参考录音返回 None。"""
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
    root = Path(os.environ.get("NEXUS_RUN_DIR") or f"/tmp/colab-nexus-run-{uid}")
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
    path = cache_dir / (hashlib.sha256(raw).hexdigest()[:32] + ".wav")
    if path.is_symlink() or cache_dir.is_symlink():
        raise HTTPException(status_code=422, detail="参考音频缓存目录不可用")
    if not path.is_file():
        with tempfile.NamedTemporaryFile(dir=cache_dir, delete=False) as tmp:
            tmp.write(raw)
        try:
            os.replace(tmp.name, path)
        finally:
            Path(tmp.name).unlink(missing_ok=True)
        # 只回收本服务命名的哈希缓存，不碰其他文件。
        import re
        old = [p for p in cache_dir.iterdir() if p != path and re.fullmatch(r"[0-9a-f]{32}\.wav", p.name) and not p.is_symlink() and p.is_file()]
        for stale in sorted(old, key=lambda p: p.stat().st_mtime, reverse=True)[31:]:
            stale.unlink(missing_ok=True)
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
    checks = [base]
    if base.name == "voice_loras" and base.parent.name == "colab-nexus" and base.parent.parent.name == ".cache":
        if base.parent.parent.parent.is_symlink():
            raise HTTPException(status_code=422, detail="训练音色目录异常")
        checks = [base.parent.parent, base.parent, base]
    for p in checks:
        if p.is_symlink():
            raise HTTPException(status_code=422, detail="训练音色目录异常")
        if p.exists() and (not p.is_dir() or (my_uid is not None and p.lstat().st_uid != my_uid)):
            raise HTTPException(status_code=422, detail="训练音色目录异常")
    if not base.exists():
        raise HTTPException(status_code=409, detail="lora_missing")
    d = base / lora_id
    if d.is_symlink():
        raise HTTPException(status_code=422, detail="训练音色目录异常")
    if d.exists() and (not d.is_dir() or (my_uid is not None and d.lstat().st_uid != my_uid)):
        raise HTTPException(status_code=422, detail="训练音色目录异常")
    w = d / weight_file
    if w.is_symlink() or d.resolve().parent != base.resolve():
        raise HTTPException(status_code=422, detail="训练音色目录异常")
    if w.exists() and my_uid is not None and w.lstat().st_uid != my_uid:
        raise HTTPException(status_code=422, detail="训练音色文件属主异常")
    if not w.is_file():
        raise HTTPException(status_code=409, detail="lora_missing")
    return d


def _omnivoice_adapter(pipe: Any, lora_id: Optional[str]) -> Any:
    """返回包裹本次合成的上下文：指定训练音色时启用对应适配器，否则临时关闭全部适配器。"""
    global _OMNI_PEFT
    import contextlib

    lid = (lora_id or "").strip()
    if not lid:
        return _OMNI_PEFT.disable_adapter() if _OMNI_PEFT is not None else contextlib.nullcontext()
    d = _trained_dir(lid, "adapter_model.safetensors")
    try:
        from peft import PeftModel
    except Exception:
        raise HTTPException(status_code=422, detail="这张卡的 OmniVoice 环境缺少 peft，请重新部署 OmniVoice 后再使用训练音色")
    if _OMNI_PEFT is None:
        _OMNI_PEFT = PeftModel.from_pretrained(pipe, str(d), adapter_name=lid)
        _OMNI_ADAPTERS.append(lid)
    elif lid not in _OMNI_ADAPTERS:
        _OMNI_PEFT.load_adapter(str(d), adapter_name=lid)
        _OMNI_ADAPTERS.append(lid)
    _OMNI_PEFT.set_adapter(lid)
    while len(_OMNI_ADAPTERS) > 3:
        old = _OMNI_ADAPTERS.pop(0)
        if old != lid:
            _OMNI_PEFT.delete_adapter(old)
    _OMNI_ADAPTERS.remove(lid)
    _OMNI_ADAPTERS.append(lid)
    return contextlib.nullcontext()


def _qwen_trained_pipe(lora_id: str) -> Any:
    """加载 Qwen3-TTS 训练出的完整模型（辅助文件复用当前部署的同系列模型）。"""
    if lora_id in _QWEN_TRAINED:
        pipe = _QWEN_TRAINED.pop(lora_id)
        _QWEN_TRAINED[lora_id] = pipe
        return pipe
    d = _trained_dir(lora_id, "model.safetensors")
    if not (d / "config.json").is_file():
        raise HTTPException(status_code=409, detail="lora_missing")
    base = Path(MODEL_DIR)
    for name in ("vocab.json", "merges.txt", "tokenizer_config.json", "preprocessor_config.json", "generation_config.json", "speech_tokenizer"):
        src, dst = base / name, d / name
        if not src.exists():
            continue
        if dst.is_symlink() and not dst.exists():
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
    if not cuda or (hasattr(torch.cuda, "get_device_properties") and torch.cuda.get_device_properties(0).total_memory < 20 * 1024**3):
        capacity = 1
    while len(_QWEN_TRAINED) >= capacity:
        _QWEN_TRAINED.pop(next(iter(_QWEN_TRAINED)))
        import gc

        gc.collect()
        try:
            import torch

            torch.cuda.empty_cache()
        except Exception:
            pass
    import torch
    from qwen_tts import Qwen3TTSModel

    try:
        pipe = Qwen3TTSModel.from_pretrained(str(d), device_map=device, dtype=_pick_torch_dtype() if cuda else torch.float32, attn_implementation="sdpa")
    except TypeError:
        pipe = Qwen3TTSModel.from_pretrained(str(d), device_map=device, dtype=_pick_torch_dtype() if cuda else torch.float32)
    _QWEN_TRAINED[lora_id] = pipe
    return pipe
