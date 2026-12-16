package runtimes

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestP1D05LowDiskReclaimSkipsLockedDownloadsAndChecksBeforeDelete 用 Python 子进程在临时目录里实跑两个下载脚本的 main：
// 桩掉 huggingface_hub 与 fcntl（Windows 无 fcntl，桩按 inode 模拟 flock 独占语义），并按缓存根实际字节数模拟低磁盘。
// 断言：1) 下载全程持有目标目录锁；2) 另一进程持锁下载中的目录不被删；3) 可回收量不够时一个都不删并直接报错。
func TestP1D05LowDiskReclaimSkipsLockedDownloadsAndChecksBeforeDelete(t *testing.T) {
	py := findPythonBinary()
	if py == "" {
		t.Skip("缺少 Python")
	}
	driver := `
import os, sys, types, shutil, pathlib, tempfile
from collections import namedtuple
from unittest.mock import patch

LOCK = ".nexus_download.lock"
held = {}
def _key(fd):
    st = os.fstat(fd)
    return (st.st_dev, st.st_ino)
def flock(fd, op):
    k = _key(fd)
    if op & 8:
        if held.get(k) == fd:
            del held[k]
        return
    owner = held.get(k)
    if owner is not None and owner != fd:
        # 真实 flock 在 fd 关闭后自动释放；桩通过复查持有 fd 是否仍指向同一文件来模拟。
        try:
            alive = _key(owner) == k
        except OSError:
            alive = False
        if not alive:
            owner = None
    if owner is not None and owner != fd:
        if op & 4:
            raise BlockingIOError(11, "locked")
        raise AssertionError("测试桩：阻塞加锁会死锁")
    held[k] = fd
fake_fcntl = types.SimpleNamespace(LOCK_SH=1, LOCK_EX=2, LOCK_NB=4, LOCK_UN=8, flock=flock)
sys.modules["fcntl"] = fake_fcntl

def lock_held(path):
    try:
        st = os.stat(path)
    except OSError:
        return False
    return (st.st_dev, st.st_ino) in held

Usage = namedtuple("Usage", "total used free")
def tree_bytes(root):
    n = 0
    for dp, _d, fns in os.walk(root):
        for fn in fns:
            n += os.path.getsize(os.path.join(dp, fn))
    return n

def fill(d, name, size, mtime):
    d.mkdir()
    (d / name).write_bytes(b"x" * size)
    os.utime(d, (mtime, mtime))

def run(asset, kind, scenario):
    src = pathlib.Path(asset).read_text(encoding="utf-8")
    ns = {"__name__": "p1d05_" + kind}
    exec(compile(src, asset, "exec"), ns)
    with tempfile.TemporaryDirectory() as td:
        root = pathlib.Path(td) / "cache"
        root.mkdir()
        run_dir = pathlib.Path(td) / "run"
        run_dir.mkdir()
        busy = root / "aaa-other-downloading"
        idle = root / "bbb-idle-cache"
        fill(busy, "part.bin", 4000, 1000)
        fill(idle, "old.bin", 6000 if scenario == "enough" else 2000, 2000)
        # 模拟同节点另一下载进程：持有其目录锁，尚未写路径记录。
        bfd = os.open(str(busy / LOCK), os.O_RDWR | os.O_CREAT | getattr(os, "O_BINARY", 0), 0o600)
        flock(bfd, fake_fcntl.LOCK_EX)
        os.utime(busy, (1000, 1000))
        cap = tree_bytes(root) + 1000
        model_size = 5000
        repo = "org/demo-model"
        target = root / "org_demo-model"
        fname = "demo-Q4_K_M.gguf" if kind == "gguf" else "model_index.json"
        seen = {}

        class HfApi:
            def repo_info(self, repo_id, files_metadata=True):
                return types.SimpleNamespace(siblings=[types.SimpleNamespace(rfilename=fname, size=model_size, lfs=None)])
            def list_repo_files(self, repo_id):
                return [fname]
        def snapshot_download(repo_id, local_dir, **kw):
            seen["target_locked"] = lock_held(os.path.join(local_dir, LOCK))
            pathlib.Path(local_dir, fname).write_bytes(b"m" * model_size)
        hub = types.SimpleNamespace(HfApi=HfApi, snapshot_download=snapshot_download)
        prefix = "NEXUS_GGUF" if kind == "gguf" else "NEXUS_MM"
        env = {prefix + "_REPO": repo, prefix + "_PATH_FILE": str(run_dir / "path.txt"),
               prefix + "_CACHE_DIR": str(root), "NEXUS_RUN_DIR": str(run_dir), "HF_HUB_ENABLE_HF_TRANSFER": "0"}
        err = None
        with patch.dict(sys.modules, {"huggingface_hub": hub}), patch.dict(os.environ, env), \
             patch.object(shutil, "disk_usage", lambda p: Usage(cap, tree_bytes(root), cap - tree_bytes(root))):
            try:
                ns["main"]()
            except RuntimeError as exc:
                err = exc
        busy_kept = (busy / "part.bin").exists()
        idle_kept = (idle / "old.bin").exists()
        # 脚本的目标目录锁按设计随进程退出释放；这里手动关闭，便于 Windows 清理临时目录。
        for fd in list(held.values()):
            if fd != bfd:
                try:
                    os.close(fd)
                except OSError:
                    pass
        held.clear()
        os.close(bfd)
        res = f"{kind}/{scenario}: busy_kept={busy_kept} idle_kept={idle_kept} err={err is not None} target_locked={seen.get('target_locked')}"
        print(res)
        problems = []
        if not busy_kept:
            problems.append("并发下载中的目录被删")
        if scenario == "enough":
            if err is not None:
                problems.append("可回收量足够却中止: " + str(err))
            if idle_kept:
                problems.append("空闲缓存未回收")
            if not seen.get("target_locked"):
                problems.append("下载期间未持有目标目录锁")
        else:
            if err is None:
                problems.append("可回收量不足却未报错")
            if not idle_kept:
                problems.append("可回收量不足仍先删了空闲缓存")
        return [res + " -> " + p for p in problems]

fails = []
for asset, kind in ((sys.argv[1], "gguf"), (sys.argv[2], "mm")):
    for sc in ("enough", "short"):
        fails += run(asset, kind, sc)
if fails:
    print("FAIL:\n" + "\n".join(fails))
    sys.exit(1)
print("P1_D05_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver,
		filepath.Join("assets", "gguf_resolver.py"),
		filepath.Join("assets", "mm_downloader.py"),
	)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "P1_D05_OK") {
		t.Fatalf("低磁盘缓存回收不安全: %v\n%s", err, string(out))
	}
}
