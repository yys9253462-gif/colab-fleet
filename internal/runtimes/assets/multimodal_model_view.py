# 星穹算力台二代：多模态模型目录零拷贝安全视图（从 multimodal_image_flagships.py 拆出，保持全仓内嵌脚本远离 500 行上限）


class _SanitizedModelDirView:
    """零拷贝构造临时目录视图：以符号链接映射原目录其余条目，仅在新 model_index.json 中将空/缺失可选组件置为 [null, null]，绝不改写 HF 缓存原文件。"""

    def __init__(self, model_dir: str, skip_comps: List[str]):
        self._model_dir = model_dir
        self._skip_set = {str(c) for c in (skip_comps or ()) if isinstance(c, str) and c and not c.startswith("_")}
        self._tmp_dir = ""

    def __enter__(self) -> str:
        idx_path = Path(self._model_dir) / "model_index.json" if self._model_dir and os.path.isdir(self._model_dir) else None
        if not self._skip_set or idx_path is None or not idx_path.is_file():
            return self._model_dir
        try:
            doc = json.loads(idx_path.read_text(encoding="utf-8"))
        except Exception:
            return self._model_dir
        if not isinstance(doc, dict) or not any(c in doc for c in self._skip_set):
            return self._model_dir
        import shutil as _shutil
        tmp_dir = tempfile.mkdtemp(prefix="nexus_mm_view_")
        try:
            for entry in os.scandir(self._model_dir):
                if entry.name == "model_index.json":
                    continue
                dst = os.path.join(tmp_dir, entry.name)
                try:
                    os.symlink(entry.path, dst, target_is_directory=entry.is_dir())
                except OSError:
                    if entry.is_dir():
                        _shutil.copytree(entry.path, dst)
                    else:
                        _shutil.copy2(entry.path, dst)
            for comp in self._skip_set:
                if comp in doc:
                    doc[comp] = [None, None]
            (Path(tmp_dir) / "model_index.json").write_text(json.dumps(doc, ensure_ascii=False, indent=2), encoding="utf-8")
            self._tmp_dir = tmp_dir
            return tmp_dir
        except Exception:
            _shutil.rmtree(tmp_dir, ignore_errors=True)
            raise

    def __exit__(self, _exc_type, _exc, _tb) -> None:
        if self._tmp_dir:
            import shutil as _shutil
            _shutil.rmtree(self._tmp_dir, ignore_errors=True)
            self._tmp_dir = ""


def _sanitized_model_dir_for_null_components(model_dir: str, skip_comps: List[str]) -> _SanitizedModelDirView:
    return _SanitizedModelDirView(model_dir, skip_comps)
