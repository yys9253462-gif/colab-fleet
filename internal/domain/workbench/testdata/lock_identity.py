"""在 flock 等待点替换目录项，确保保存者不会覆盖新版本。"""
import fcntl
import hashlib
import io
import runpy
import sys
import tempfile
from pathlib import Path

save = runpy.run_path("save_remote_file.py")["_save_with_dir_fd"]
with tempfile.TemporaryDirectory() as root:
    file = Path(root) / "test"
    file.write_bytes(b"old")
    def contested_lock(fd, op):
        incoming = Path(root) / "other"
        incoming.write_bytes(b"first")
        incoming.replace(file)
        original(fd, op)
    original = fcntl.flock
    fcntl.flock = contested_lock
    sys.stdin = io.TextIOWrapper(io.BytesIO(b"second"))
    try:
        save(root, "test", 6, hashlib.sha256(b"old").hexdigest(), "")
    except SystemExit as e:
        assert str(e) == "VERSION_CONFLICT"
    else:
        raise AssertionError("旧版本请求未返回 VERSION_CONFLICT")
    assert file.read_bytes() == b"first"
    print("flock 已识别被替换的目录项")
