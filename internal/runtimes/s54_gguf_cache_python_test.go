package runtimes

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestS54P141GGUFInstallerPrefersCompatibleCUDAAcrossReleases 验证 P1-41：
// 有 GPU 驱动时，select_assets 必须先扫描全部候选发行版择优返回首个兼容 CUDA 构建，
// 防止最新版暂缺 CUDA 包或升至更高 CUDA 版本时当场退回纯 CPU 引擎；仅全列表无兼容 CUDA 时才回退 CPU 并输出显式告警标记。
func TestS54P141GGUFInstallerPrefersCompatibleCUDAAcrossReleases(t *testing.T) {
	py := requirePythonForTest(t)
	driver := `
import pathlib, sys

src = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8")
ns = {"__name__": "s54_p1_41"}
exec(compile(src, sys.argv[1], "exec"), ns)
select_assets = ns["select_assets"]

def asset(tag, name):
    return {
        "name": name,
        "browser_download_url": f"https://github.com/ggml-org/llama.cpp/releases/download/{tag}/{name}",
    }

rel_old_cuda = {
    "tag_name": "b9001", "draft": False, "prerelease": False,
    "assets": [
        asset("b9001", "llama-b9001-bin-ubuntu-x64.tar.gz"),
        asset("b9001", "llama-b9001-bin-ubuntu-cuda-11.8-x64.tar.gz"),
        asset("b9001", "llama-b9001-bin-ubuntu-cuda-12.4-x64.tar.gz"),
        asset("b9001", "cudart-llama-b9001-bin-ubuntu-cuda-12.4-x64.tar.gz"),
    ],
}
rel_uploading_cpu_only = {
    "tag_name": "b9002", "draft": False, "prerelease": False,
    "assets": [asset("b9002", "llama-b9002-bin-ubuntu-x64.tar.gz")],
}
rel_higher_cuda = {
    "tag_name": "b9003", "draft": False, "prerelease": False,
    "assets": [
        asset("b9003", "llama-b9003-bin-ubuntu-x64.tar.gz"),
        asset("b9003", "llama-b9003-bin-ubuntu-cuda-13.1-x64.tar.gz"),
    ],
}

# 1. 最新版仅上传完 CPU 包时，有 CUDA 12.4 驱动的节点必须顺延命中次新版 b9001 的 cuda-12.4
res1 = select_assets([rel_uploading_cpu_only, rel_old_cuda], (12, 4))
assert res1[0] == "b9001" and res1[5] == "12.4" and res1[3] == "cudart-llama-b9001-bin-ubuntu-cuda-12.4-x64.tar.gz", f"上传中最新版误退纯 CPU: {res1}"

# 2. 最新版升至 cuda-13.1（高于宿主机 12.4）时，必须顺延命中次新版 b9001 的 cuda-12.4
res2 = select_assets([rel_higher_cuda, rel_old_cuda], (12, 4))
assert res2[0] == "b9001" and res2[5] == "12.4", f"新版更高 CUDA 误退纯 CPU: {res2}"

# 3. 无 GPU 节点直接选择最新版 CPU 包
res3 = select_assets([rel_uploading_cpu_only, rel_old_cuda], None)
assert res3[0] == "b9002" and res3[5] is None, f"纯 CPU 节点选择异常: {res3}"

# 4. 全部候选发行版均无兼容 CUDA 时才回退纯 CPU 包，且源码在有 GPU 回退 CPU 时必须打印显式性能告警标记
res4 = select_assets([rel_higher_cuda, rel_uploading_cpu_only], (12, 4))
assert res4[0] == "b9003" and res4[5] is None, f"全无兼容 CUDA 时未回退最新 CPU 包: {res4}"
assert "__NEXUS_CPU_FALLBACK__" in src, "有 GPU 回退纯 CPU 预编译包时缺少显式 __NEXUS_CPU_FALLBACK__ 告警标记"

print("S54_P1_41_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver, filepath.Join("assets", "gguf_installer.py"))
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S54_P1_41_OK") {
		t.Fatalf("P1-41 预编译包两轮 CUDA 优先选择校验失败: err=%v\n%s", err, string(out))
	}
}

// TestS54P213StalePathFileZombieReuseAndCorruptPID 验证 P2-13（Linux 真实 /proc）：
// 1) 真实僵尸进程（/proc/<pid>/stat 为 Z）必须判为停服残留（stale=True）；
// 2) PID 复用（存活进程启动时间晚于 .pid 修改时间）必须判为停服残留（stale=True）；
// 3) 非 ASCII、Unicode 数字、5000 位超长数字、越界 PID、符号链接 .pid 不得吞异常反判在用，均判为停服残留；
// 4) 正常同端口存活进程（启动早于 .pid 修改）仍受保护（stale=False）。
func TestS54P213StalePathFileZombieReuseAndCorruptPID(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("P2-13 依赖 Linux 真实 /proc 僵尸态与启动时间戳，在 WSL Linux 强制验证")
	}
	py := requirePythonForTest(t)
	driver := `
import os, pathlib, subprocess, sys, tempfile, time

def run_asset(asset, kind):
    src = pathlib.Path(asset).read_text(encoding="utf-8")
    ns = {"__name__": "s54_p2_13_" + kind}
    exec(compile(src, asset, "exec"), ns)
    stale_fn = ns["_stale_path_file"]
    uid = os.getuid()

    with tempfile.TemporaryDirectory() as td:
        td = pathlib.Path(td)
        pf = td / f"nexus_{kind}_path_18999.txt"
        pf.write_text("/tmp/fake-model")
        pidf = td / "nexus_port_18999.pid"

        # 1. 真实僵尸进程（子进程已退出但父进程尚未 wait）
        z = subprocess.Popen([sys.executable, "-c", "pass"])
        try:
            for _ in range(100):
                st_p = pathlib.Path(f"/proc/{z.pid}/stat")
                if st_p.exists() and st_p.read_bytes().rsplit(b")", 1)[1].split()[0] == b"Z":
                    break
                time.sleep(0.01)
            pidf.write_text(f"{z.pid}\n", encoding="ascii")
            assert stale_fn(pf, uid) is True, f"{kind}: 真实僵尸进程 pid={z.pid} 被误判在用"
        finally:
            z.wait(timeout=3)

        # 2. PID 复用：新启动存活进程的启动时间远晚于旧 .pid 修改时间
        pidf.write_text(f"{os.getpid()}\n", encoding="ascii")
        os.utime(pidf, (1000, 1000))
        assert stale_fn(pf, uid) is True, f"{kind}: PID 复用（进程晚于 .pid 启动）被误判在用"

        # 3. 正常在跑进程（先启动后写 .pid）必须受保护（stale=False）
        pidf.write_text(f"{os.getpid()}\n", encoding="ascii")
        assert stale_fn(pf, uid) is False, f"{kind}: 正常存活进程被误判为残留"

        # 4. 损坏 / 超长 / 非 ASCII / Unicode 数字 / 越界 PID 均不得吞异常反判在用
        bad_payloads = {
            "non_ascii": b"\xff\xfe\n",
            "unicode_digit": "２３４５\n".encode("utf-8"),
            "huge_5000": ("9" * 5000).encode("ascii"),
            "pid_1": b"1\n",
            "pid_overflow": b"99999999\n",
            "empty": b"",
            "alpha": b"notapid\n",
        }
        for label, raw in bad_payloads.items():
            pidf.write_bytes(raw)
            assert stale_fn(pf, uid) is True, f"{kind}: 损坏 PID({label}) 被误判在用"

        # 5. 符号链接 .pid 必须被 O_NOFOLLOW 拒绝按空处理（stale=True）
        real_pid = td / "real.pid"
        real_pid.write_text(f"{os.getpid()}\n", encoding="ascii")
        pidf.unlink()
        pidf.symlink_to(real_pid)
        assert stale_fn(pf, uid) is True, f"{kind}: 符号链接 .pid 被误判在用"

run_asset(sys.argv[1], "gguf")
run_asset(sys.argv[2], "mm")
print("S54_P2_13_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver,
		filepath.Join("assets", "gguf_resolver.py"),
		filepath.Join("assets", "mm_downloader.py"))
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S54_P2_13_OK") {
		t.Fatalf("P2-13 _stale_path_file 僵尸/复用/损坏 PID 校验失败: err=%v\n%s", err, string(out))
	}
}

// TestS54S53P255ReclaimSparseEmptyAndMultiRound 验证 S53-P2-55（Linux 真实稀疏文件与 fcntl.flock）：
// 1) 稀疏半截下载目录（逻辑长度 10MiB、物理块 0）不得虚算可回收空间，必须继续回收后面真实空闲缓存；
// 2) 仅剩 .nexus_download.lock 的空壳目录必须跳过，绝不反复输出假清理日志；
// 3) 首轮清理因硬链接共享未释放足够真实磁盘空间时，通过 free_fn 复核自动进入下一轮清理剩余空闲缓存。
func TestS54S53P255ReclaimSparseEmptyAndMultiRound(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("S53-P2-55 依赖 Linux 真实稀疏文件 st_blocks 与 fcntl.flock，在 WSL Linux 强制验证")
	}
	py := requirePythonForTest(t)
	driver := `
import contextlib, io, os, pathlib, sys, tempfile

def run_asset(asset, kind):
    src = pathlib.Path(asset).read_text(encoding="utf-8")
    ns = {"__name__": "s54_s53_p2_55_" + kind}
    exec(compile(src, asset, "exec"), ns)
    dir_bytes = ns["dir_bytes"]
    reclaim = ns["reclaim_cache_dirs"]
    LOCK = ns["DL_LOCK_NAME"]

    with tempfile.TemporaryDirectory() as td:
        root = pathlib.Path(td)
        # 1. 空壳目录（仅含保留锁文件，最旧）
        empty_shell = root / "01_empty_shell"
        empty_shell.mkdir()
        (empty_shell / LOCK).write_bytes(b"")
        os.utime(empty_shell, (1000, 1000))

        # 2. 稀疏半截下载目录（逻辑 10 MiB，物理块 0，次旧）
        sparse_dir = root / "02_sparse_half"
        sparse_dir.mkdir()
        sp = sparse_dir / "partial.bin"
        with open(sp, "wb") as fh:
            fh.truncate(10 * 1024 * 1024)
        os.utime(sparse_dir, (2000, 2000))
        assert dir_bytes(sparse_dir) == 0, f"{kind}: 稀疏文件逻辑长度被虚算为 {dir_bytes(sparse_dir)}"

        # 3. 真实空闲缓存目录（物理写入 64 KiB）
        real_dir = root / "03_real_idle"
        real_dir.mkdir()
        (real_dir / "weights.bin").write_bytes(b"w" * 65536)
        os.utime(real_dir, (3000, 3000))
        assert dir_bytes(real_dir) == 65536, f"{kind}: 真实文件物理占用计算异常 {dir_bytes(real_dir)}"

        buf = io.StringIO()
        cands = [(1000, empty_shell), (2000, sparse_dir), (3000, real_dir)]
        with contextlib.redirect_stdout(buf):
            ok = reclaim(cands, need_free=50000, free_bytes=1000, log_prefix="[测试]")
        out = buf.getvalue()
        assert ok is True, f"{kind}: 存在真实空闲缓存却回收失败"
        assert not (real_dir / "weights.bin").exists(), f"{kind}: 稀疏目录虚算收益导致漏删真实空闲缓存 03_real_idle"
        assert "01_empty_shell" not in out, f"{kind}: 空壳目录反复输出假清理日志: {out!r}"
        assert "02_sparse_half" not in out, f"{kind}: 0 物理块稀疏目录输出假清理日志: {out!r}"

        # 4. 多轮实测回收：目录 A 与外部硬链接共享未实际释放盘空间，必须自动进入第 2 轮清理目录 B
        ext_anchor = root / "external_anchor.bin"
        ext_anchor.write_bytes(b"h" * 65536)
        dir_a = root / "10_hardlinked"
        dir_a.mkdir()
        os.link(ext_anchor, dir_a / "shared.bin")
        dir_b = root / "20_real_second"
        dir_b.mkdir()
        (dir_b / "real2.bin").write_bytes(b"r" * 65536)

        def sim_free():
            # 只有真正删除 dir_b/real2.bin 后实际可用空间才涨（dir_a 因外部硬链接仍占盘）
            return 70000 if not (dir_b / "real2.bin").exists() else 1000

        buf2 = io.StringIO()
        with contextlib.redirect_stdout(buf2):
            ok2 = reclaim([(4000, dir_a), (5000, dir_b)], need_free=50000, free_bytes=1000, log_prefix="[多轮]", free_fn=sim_free)
        assert ok2 is True and not (dir_b / "real2.bin").exists(), f"{kind}: 首轮未释足真实空间时未进入下一轮清理 dir_b"

run_asset(sys.argv[1], "gguf")
run_asset(sys.argv[2], "mm")
print("S54_S53_P2_55_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver,
		filepath.Join("assets", "gguf_resolver.py"),
		filepath.Join("assets", "mm_downloader.py"))
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S54_S53_P2_55_OK") {
		t.Fatalf("S53-P2-55 稀疏文件/空壳跳过/多轮回收校验失败: err=%v\n%s", err, string(out))
	}
}
