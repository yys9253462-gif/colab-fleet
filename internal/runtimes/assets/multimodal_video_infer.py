# 星穹算力台二代：视频推理执行、步级取消协同、ComfyUI 视频直出与音画 MP4 导出模块
# 由 multimodal_video_image.py 迁出独立维护，保持生图模块简洁且低于 250 行。


def _normalize_video_audio_tensor(audio: Any) -> Any:
    # 音画合轨音频张量标准化（BUG-89）：将 MiniMax-H3/LTX-2 产出的 3D bfloat16 张量 [1, C, T] 或 1D/时间前置张量统一规整为 2D float32 CPU [C, T]
    import torch

    aud_tensor = audio if hasattr(audio, "detach") else torch.as_tensor(audio)
    for attr in ("detach", "float", "cpu"):
        fn = getattr(aud_tensor, attr, None)
        if callable(fn):
            aud_tensor = fn()
    while hasattr(aud_tensor, "ndim") and aud_tensor.ndim > 2:
        aud_tensor = aud_tensor[0]
    if hasattr(aud_tensor, "ndim") and aud_tensor.ndim == 1:
        aud_tensor = aud_tensor.unsqueeze(0)
    elif hasattr(aud_tensor, "ndim") and aud_tensor.ndim == 2 and hasattr(aud_tensor, "shape"):
        if int(aud_tensor.shape[1]) <= 8 and int(aud_tensor.shape[0]) > int(aud_tensor.shape[1]):
            aud_tensor = aud_tensor.T
    if hasattr(aud_tensor, "contiguous"):
        aud_tensor = aud_tensor.contiguous()
    return aud_tensor


def _export_video_bytes(frames: Any, fps: int, audio: Any = None, audio_sr: Optional[int] = None, drop_flag: Optional[List[bool]] = None) -> bytes:
    from diffusers import utils as dutils

    run_d = (os.environ.get("NEXUS_RUN_DIR") or "").strip()
    tmp_dir = run_d if (run_d and Path(run_d).is_dir() and not Path(run_d).is_symlink()) else None
    with tempfile.NamedTemporaryFile(dir=tmp_dir, prefix="vid_", suffix=".mp4", delete=False) as tf:
        tmp_mp4 = tf.name
    if os.name == "posix":
        try:
            os.chmod(tmp_mp4, 0o600)
        except OSError:
            pass
    try:
        encoded = False
        if audio is not None and hasattr(dutils, "encode_video"):
            try:
                aud_tensor = _normalize_video_audio_tensor(audio)
                dutils.encode_video(frames, fps=int(fps), output_path=tmp_mp4, audio=aud_tensor, audio_sample_rate=int(audio_sr or 24000))
                if Path(tmp_mp4).is_file() and Path(tmp_mp4).stat().st_size > 128:
                    encoded = True
            except Exception as enc_exc:
                print(f"[星穹多模态] 音画合并编码回退纯视频导出：{type(enc_exc).__name__}: {enc_exc}", flush=True)
                if drop_flag is not None:
                    drop_flag.append(True)
        if not encoded:
            if audio is not None and drop_flag is not None and not drop_flag:
                drop_flag.append(True)
            dutils.export_to_video(frames, tmp_mp4, fps=int(fps))
        return Path(tmp_mp4).read_bytes()
    finally:
        try:
            Path(tmp_mp4).unlink(missing_ok=True)
        except OSError:
            pass


def _parse_optional_wh(res_str: Optional[str]) -> Tuple[Optional[int], Optional[int]]:
    raw = (res_str or "").strip().lower().replace("×", "x")
    if "x" not in raw:
        return None, None
    try:
        w_s, h_s = raw.split("x", 1)
        w, h = int(w_s.strip()), int(h_s.strip())
        if 256 <= w <= 2048 and 256 <= h <= 2048:
            return w, h
    except Exception:
        pass
    return None, None


def _resolve_video_wh(
    req_w: Optional[int],
    req_h: Optional[int],
    fallback_w: int,
    fallback_h: int,
    multiple: int,
    lo: int = 256,
    hi: int = 2048,
) -> Tuple[int, int]:
    # 优先级：请求显式宽高/resolution > 启动环境变量 DEFAULT_RESOLUTION（非空或显式非默认占位） > 模型默认最佳画幅
    env_res = _RAW_ENV_RESOLUTION or (DEFAULT_RESOLUTION if DEFAULT_RESOLUTION != "1024x1024" else "")
    env_w, env_h = _parse_optional_wh(env_res)
    raw_w = req_w if req_w is not None else (env_w if env_w is not None else fallback_w)
    raw_h = req_h if req_h is not None else (env_h if env_h is not None else fallback_h)
    return _align_multiple(raw_w, multiple, lo=lo, hi=hi), _align_multiple(raw_h, multiple, lo=lo, hi=hi)


def _norm_video_float01(arr: Any, np_mod: Any) -> Any:
    a = np_mod.asarray(arr)
    if a.dtype == np_mod.uint8 or (a.size > 0 and float(a.max()) > 1.5):
        return np_mod.clip(a.astype(np_mod.float32) / 255.0, 0.0, 1.0)
    f = a.astype(np_mod.float32)
    return np_mod.clip((f + 1.0) * 0.5 if (f.size > 0 and float(f.min()) < -0.05 and float(f.max()) <= 1.5) else f, 0.0, 1.0)


def _extract_video_frames(out: Any, vids: Any = None) -> Any:
    cand = vids if vids is not None else (getattr(out, "frames", None) if hasattr(out, "frames") else out)
    # 剥离最外层 batch 维（兼容 LTX [[PIL,...]] 与 WanPipeline 5D ndarray (B,F,H,W,C) 防 imageio 通道数异常）
    while isinstance(cand, (list, tuple)) and cand and (isinstance(cand[0], (list, tuple)) or getattr(cand[0], "ndim", 0) >= 4):
        cand = cand[0]
    if hasattr(cand, "detach") and callable(getattr(cand, "cpu", None)):
        cand = cand.detach().float().cpu().numpy()
    while getattr(cand, "ndim", 0) >= 5 and len(cand) > 0:
        cand = cand[0]
    if cand is None or (hasattr(cand, "__len__") and len(cand) == 0):
        raise HTTPException(status_code=502, detail="视频模型未返回有效帧序列")
    if getattr(cand, "ndim", 0) == 4:
        import numpy as np
        arr = np.asarray(cand)
        if arr.shape[-1] not in (1, 2, 3, 4):
            arr = arr.transpose(1, 2, 3, 0) if arr.shape[0] in (1, 3, 4) else (arr.transpose(0, 2, 3, 1) if arr.shape[1] in (1, 3, 4) else arr)
        return _norm_video_float01(arr, np)
    if isinstance(cand, (list, tuple)) and getattr(cand[0], "ndim", 0) == 3:
        import numpy as np
        return [_norm_video_float01(a.transpose(1, 2, 0) if (a.shape[-1] not in (1, 2, 3, 4) and a.shape[0] in (1, 3, 4)) else a, np) for a in (np.asarray(fr) for fr in cand)]
    return cand


def _parse_audio_sr(sr_raw: Any, default: int = 24000) -> int:
    if isinstance(sr_raw, (list, tuple)):
        sr_raw = sr_raw[0] if sr_raw else None
    if sr_raw is None or isinstance(sr_raw, bool):
        return default
    try:
        val = int(sr_raw)
        return val if 8000 <= val <= 192000 else default
    except (TypeError, ValueError):
        return default


def _norm_audio_track(aud_raw: Any) -> Any:
    if aud_raw is None:
        return None
    if isinstance(aud_raw, (list, tuple)):
        return aud_raw[0] if aud_raw else None
    return aud_raw


def _comfy_video_grid_defaults(kind: str) -> Tuple[int, int, int, int, int, int]:
    """返回各 ComfyUI 视频家族的 (默认宽, 默认高, 尺寸步进, 帧网格步进, 帧上限, 默认FPS)。"""
    if kind in {"comfy_ltx_video_2b", "comfy_ltx_video_13b"}:
        return 768, 512, 32, 8, 257, 24
    if kind == "comfy_wan22_5b":
        return 832, 480, 32, 4, 161, 24
    if kind == "comfy_hunyuan15_4step":
        return 848, 480, 16, 4, 161, 24
    if kind == "comfy_kandinsky5_lite":
        return 768, 512, 16, 4, 121, 24
    return 832, 480, 16, 4, 161, 16


def _handle_gen_videos(req: Any) -> Any:
    norm_fmt = (getattr(req, "response_format", None) or "b64_json").strip().lower()
    if norm_fmt not in {"b64_json", "file", "path", "url"}:
        raise HTTPException(status_code=422, detail="不支持的 response_format（仅支持 b64_json / file / path / url）")
    reg_fn = globals().get("_register_video_job")
    job = reg_fn(req) if callable(reg_fn) else None
    try:
        if job is None:
            return _run_on_gpu_thread(_gen_videos_impl, req)
        return _run_on_gpu_thread(_run_registered_video, req, job)
    except HTTPException:
        if job is not None and job.stop_unknown:
            return _video_termination_unconfirmed_response()
        raise
    except _ComfyTerminationUnconfirmed:
        return _video_termination_unconfirmed_response()
    except Exception as exc:
        if job is not None and job.stop_unknown:
            return _video_termination_unconfirmed_response()
        err_text = f"{type(exc).__name__}: {str(exc)[:400]}"
        print(f"[星穹多模态] 视频推理异常：{err_text}", flush=True)
        return JSONResponse(status_code=500, content={"error": {"message": err_text}})
    finally:
        if job is not None:
            with _VIDEO_JOB_LOCK:
                if job.status == "queued":
                    job.status = "stopped"
                    job.touched = time.monotonic()


def _gen_videos_impl(req: Any, run_control: Any = None) -> Dict[str, Any]:
    fields_set = getattr(req, "model_fields_set", None)
    if fields_set is None:
        fields_set = getattr(req, "__fields_set__", set()) or set()
    req_frames = int(req.num_frames) if (req.num_frames is not None and "frames" not in fields_set) else int(req.frames)
    req_steps = req.num_inference_steps if req.num_inference_steps is not None else req.steps
    eff_steps = max(1, int(req_steps)) if req_steps is not None else max(1, int(DEFAULT_STEPS))
    eff_req_w, eff_req_h = req.width, req.height
    raw_res_str = req.resolution or getattr(req, "size", None)
    if (eff_req_w is None or eff_req_h is None) and raw_res_str:
        res_w, res_h = _parse_optional_wh(raw_res_str)
        if eff_req_w is None and res_w is not None:
            eff_req_w = res_w
        if eff_req_h is None and res_h is not None:
            eff_req_h = res_h
    has_explicit_wh = (eff_req_w is not None) or (eff_req_h is not None)
    dec_img_fn = globals().get("_decode_video_request_images")
    first_img, last_img = dec_img_fn(req) if callable(dec_img_fn) else (None, None)
    has_any_ref = (first_img is not None) or (last_img is not None)
    orig_prompt = req.prompt
    eff_prompt = orig_prompt
    req_enhance = getattr(req, "enhance_prompt", None)
    rewrite_mode = ""
    neg = (req.negative_prompt or "").strip() if getattr(req, "negative_prompt", None) else ""
    def_cfg_fn = globals().get("_parse_default_guidance_scale")
    deploy_guidance = def_cfg_fn() if callable(def_cfg_fn) else None
    eff_guidance = float(req.guidance_scale) if req.guidance_scale is not None else deploy_guidance
    vid_gen = _build_torch_generator(req.seed)
    actual_frames = req_frames
    w, h = 768, 512
    eff_fps = int(req.fps)
    audio_track, audio_sr = None, 24000
    raw_mp4: Optional[bytes] = None
    frames = None
    step_cb_fn = globals().get("_build_video_step_callback")
    step_cb = step_cb_fn(run_control, eff_steps) if (run_control is not None and callable(step_cb_fn)) else None

    with _LOCK:
        if run_control is not None:
            run_control.check()
        pipe, kind = _load_pipeline_locked() if run_control is None else _load_pipeline_locked(run_control)
        cls_name = _PIPELINE_CLS_NAME or type(pipe).__name__
        low_id = MODEL_ID.lower()
        if kind.startswith("comfy_"):
            fw, fh, w_mult, f_step, f_hi, def_fps = _comfy_video_grid_defaults(kind)
            actual_frames = _align_mod_plus_one(req_frames, f_step, 9, f_hi)
            w, h = _resolve_video_wh(eff_req_w, eff_req_h, fw, fh, w_mult, lo=256, hi=1920)
            # 优先级：逐请求显式 FPS > 显式部署/配方 FPS > 未配置时的模型族原生默认 FPS
            has_deploy_fps = globals().get("HAS_EXPLICIT_DEPLOY_FPS")
            if has_deploy_fps is None:
                raw_env_fps = (os.environ.get("NEXUS_MM_FPS") or "").strip()
                has_deploy_fps = bool(raw_env_fps.isdigit() and 4 <= int(raw_env_fps) <= 60) and ((os.environ.get("NEXUS_MM_FPS_EXPLICIT") or "").strip().lower() != "0")
            if "fps" in fields_set or int(req.fps) != int(DEFAULT_FPS):
                eff_fps = int(req.fps)
            elif has_deploy_fps:
                eff_fps = int(DEFAULT_FPS)
            else:
                eff_fps = int(def_fps)
            comfy_out = pipe(
                prompt=eff_prompt, width=w, height=h, num_frames=actual_frames, fps=eff_fps,
                num_inference_steps=eff_steps, seed=req.seed, guidance_scale=eff_guidance,
                negative_prompt=neg, run_control=run_control, first_image=first_img, last_image=last_img,
            )
            raw_mp4 = getattr(comfy_out, "mp4_bytes", None)
            if not isinstance(raw_mp4, (bytes, bytearray)) or len(raw_mp4) < 64:
                raise HTTPException(status_code=502, detail="ComfyUI 视频引擎未返回有效 MP4 字节流")
            raw_mp4 = bytes(raw_mp4)
        else:
            with _torch_inference_ctx():
                if kind == "modular_minimax_h3":
                    if req_steps is not None and req_steps < 2:
                        raise HTTPException(status_code=422, detail="MiniMax-H3 视频生成至少需要 2 个推理步数")
                    eff_steps = max(2, eff_steps)
                    actual_frames = _align_minimax_frames(min(req_frames, 345))
                    rw_fn = globals().get("maybe_rewrite_minimax_h3_prompt")
                    if callable(rw_fn):
                        eff_prompt, rewrite_mode = rw_fn(
                            pipe, orig_prompt, enhance_prompt=req_enhance,
                            first_image=first_img, last_image=last_img, aligned_frames=actual_frames,
                        )
                    else:
                        rewrite_mode = "off" if req_enhance is False else "skipped"
                    h3_kw: Dict[str, Any] = {
                        "prompt": eff_prompt, "num_frames": actual_frames,
                        "num_inference_steps": eff_steps, "output": ["videos", "audio", "sampling_rate"],
                    }
                    if first_img is not None:
                        h3_kw["image"] = first_img
                    if last_img is not None:
                        h3_kw["last_image"] = last_img
                    # 带首/尾帧且用户未显式指定宽高时省略 width/height，避免 960x544 强行拉伸竖图
                    if (not has_any_ref) or has_explicit_wh:
                        w, h = _resolve_video_wh(eff_req_w, eff_req_h, 960, 544, 32, lo=256, hi=1920)
                        h3_kw["width"] = w
                        h3_kw["height"] = h
                    else:
                        ref_im = first_img or last_img
                        w, h = int(getattr(ref_im, "width", 960)), int(getattr(ref_im, "height", 544))
                    if eff_guidance is not None:
                        h3_kw["guidance_scale"] = float(eff_guidance)
                    if neg:
                        h3_kw["negative_prompt"] = neg
                    if vid_gen is not None:
                        h3_kw["generator"] = vid_gen
                    out = pipe(**h3_kw)
                    vids = out["videos"] if isinstance(out, dict) else getattr(out, "videos", None)
                    frames = _extract_video_frames(out, vids)
                    if has_any_ref and not has_explicit_wh and callable(globals().get("_infer_video_frame_wh")):
                        w, h = _infer_video_frame_wh(frames, w, h)
                    audio_track = _norm_audio_track(out.get("audio") if isinstance(out, dict) else getattr(out, "audio", None))
                    audio_sr = _parse_audio_sr(out.get("sampling_rate") if isinstance(out, dict) else getattr(out, "sampling_rate", None), 24000)
                else:
                    prep_fn = globals().get("_prepare_diffusers_video_pipe")
                    active_pipe = prep_fn(pipe, cls_name, low_id, first_img, last_img) if callable(prep_fn) else pipe
                    raw_kw: Dict[str, Any] = {"prompt": eff_prompt}
                    if cls_name == "LTX2Pipeline" or "ltx-2" in low_id:
                        actual_frames = _align_mod_plus_one(req_frames, 8, 9, 257)
                        w, h = _resolve_video_wh(eff_req_w, eff_req_h, 768, 512, 32, lo=256, hi=1920)
                        raw_kw.update({"num_frames": actual_frames, "width": w, "height": h, "frame_rate": float(eff_fps)})
                        if any(tok in low_id for tok in ("ltx-2.5", "distilled")):
                            g_val = float(eff_guidance) if eff_guidance is not None else 1.0
                            raw_kw.update({"guidance_scale": g_val, "audio_guidance_scale": g_val, "stg_scale": 0.0, "audio_stg_scale": 0.0, "modality_scale": 1.0, "audio_modality_scale": 1.0})
                            if eff_steps == 8:
                                try:
                                    from diffusers.pipelines.ltx2.utils import DISTILLED_SIGMA_VALUES
                                    if "sigmas" in _filter_kwargs_for_callable(active_pipe.__call__, {"sigmas": []}):
                                        raw_kw["sigmas"] = list(DISTILLED_SIGMA_VALUES)
                                    else:
                                        raw_kw["num_inference_steps"] = eff_steps
                                except Exception:
                                    raw_kw["num_inference_steps"] = eff_steps
                            else:
                                raw_kw["num_inference_steps"] = eff_steps
                        else:
                            raw_kw["num_inference_steps"] = eff_steps
                            if eff_guidance is not None:
                                raw_kw["guidance_scale"] = float(eff_guidance)
                            if neg:
                                raw_kw["negative_prompt"] = neg
                    elif cls_name == "LTXPipeline" or ("ltx-video" in low_id and "ltx-2" not in low_id):
                        actual_frames = _align_mod_plus_one(req_frames, 8, 9, 257)
                        w, h = _resolve_video_wh(eff_req_w, eff_req_h, 768, 512, 32, lo=256, hi=1920)
                        raw_kw.update({"num_frames": actual_frames, "width": w, "height": h, "num_inference_steps": eff_steps})
                        if eff_guidance is not None:
                            raw_kw["guidance_scale"] = float(eff_guidance)
                        if neg:
                            raw_kw["negative_prompt"] = neg
                    elif cls_name == "Kandinsky5T2VPipeline" or "kandinsky-5" in low_id:
                        actual_frames = _align_mod_plus_one(req_frames, 4, 9, 121)
                        w, h = _resolve_video_wh(eff_req_w, eff_req_h, 768, 512, 32, lo=256, hi=1920)
                        raw_kw.update({"num_frames": actual_frames, "width": w, "height": h, "num_inference_steps": eff_steps,
                                       "guidance_scale": float(eff_guidance) if eff_guidance is not None else 5.0})
                        if neg:
                            raw_kw["negative_prompt"] = neg
                    elif cls_name == "HeliosPyramidPipeline" or "helios" in low_id:
                        actual_frames = _align_mod_plus_one(req_frames, 4, 9, 241)
                        w, h = _resolve_video_wh(eff_req_w, eff_req_h, 640, 384, 16, lo=256, hi=1280)
                        raw_kw.update({"num_frames": actual_frames, "width": w, "height": h, "num_inference_steps": eff_steps})
                        if eff_guidance is not None:
                            raw_kw["guidance_scale"] = float(eff_guidance)
                    elif cls_name == "WanPipeline" or "wan2." in low_id:
                        actual_frames = _align_mod_plus_one(req_frames, 4, 9, 161)
                        w, h = _resolve_video_wh(eff_req_w, eff_req_h, 832, 480, 16, lo=256, hi=1280)
                        raw_kw.update({"num_frames": actual_frames, "width": w, "height": h, "num_inference_steps": eff_steps})
                        if eff_guidance is not None:
                            raw_kw["guidance_scale"] = float(eff_guidance)
                        if neg:
                            raw_kw["negative_prompt"] = neg
                    else:
                        actual_frames = req_frames
                        w, h = _resolve_video_wh(eff_req_w, eff_req_h, 768, 512, 16, lo=256, hi=2048)
                        raw_kw.update({"num_frames": actual_frames, "width": w, "height": h, "num_inference_steps": eff_steps})
                        if eff_guidance is not None:
                            raw_kw["guidance_scale"] = float(eff_guidance)
                        if neg:
                            raw_kw["negative_prompt"] = neg
                    if first_img is not None:
                        raw_kw["image"] = first_img
                    if last_img is not None:
                        raw_kw["last_image"] = last_img
                    if vid_gen is not None:
                        raw_kw["generator"] = vid_gen
                    if step_cb is not None:
                        raw_kw["callback_on_step_end"] = step_cb
                    out = active_pipe(**_filter_kwargs_for_callable(active_pipe.__call__, raw_kw))
                    frames = _extract_video_frames(out)
                    if cls_name == "LTX2Pipeline" or "ltx-2" in low_id:
                        audio_track = _norm_audio_track(getattr(out, "audio", None))
                        voc_cfg = getattr(getattr(active_pipe, "vocoder", None), "config", None)
                        audio_sr = _parse_audio_sr(getattr(voc_cfg, "output_sampling_rate", None), 24000)
        if run_control is not None:
            run_control.check()

    drop_flag: List[bool] = []
    if raw_mp4 is None:
        raw_mp4 = _export_video_bytes(frames, eff_fps, audio=audio_track, audio_sr=audio_sr, drop_flag=drop_flag)
    norm_fmt = (getattr(req, "response_format", None) or "b64_json").strip().lower()
    want_file = norm_fmt in {"file", "path"} or bool(getattr(req, "save_file", False))
    saved_path = ""
    if want_file and callable(globals().get("_save_video_file_artifact")):
        saved_path = _save_video_file_artifact(raw_mp4, getattr(req, "nexus_job_id", None))
    entry: Dict[str, Any] = {
        "frames": actual_frames, "fps": eff_fps, "width": w, "height": h,
        "mime_type": "video/mp4", "bytes_size": len(raw_mp4),
    }
    if norm_fmt not in {"file", "path"}:
        entry["b64_json"] = base64.b64encode(raw_mp4).decode("ascii")
    if saved_path:
        entry["video_path"] = saved_path
    if drop_flag:
        entry["audio_dropped"] = True
    enhanced_out = eff_prompt if (eff_prompt and eff_prompt != orig_prompt) else ""
    if not rewrite_mode and req_enhance is not None:
        rewrite_mode = "off" if req_enhance is False else "skipped"
    emit_rewrite_meta = bool(rewrite_mode) or bool(enhanced_out)
    if run_control is not None and emit_rewrite_meta:
        run_control.original_prompt = orig_prompt
        run_control.enhanced_prompt = enhanced_out
        run_control.prompt_rewrite_mode = rewrite_mode
    resp: Dict[str, Any] = {
        "id": f"vid-{uuid.uuid4().hex[:12]}",
        "object": "video.generation",
        "created": int(time.time()),
        "model": req.model or MODEL_ID,
        "status": "completed",
        "data": [entry],
    }
    if emit_rewrite_meta:
        resp["original_prompt"] = orig_prompt
        resp["prompt_rewrite_mode"] = rewrite_mode
        if enhanced_out:
            resp["enhanced_prompt"] = enhanced_out
    return resp
