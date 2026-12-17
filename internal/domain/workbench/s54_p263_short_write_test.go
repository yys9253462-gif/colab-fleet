package workbench

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestS54P263SaveRemoteFileHandlesShortWrites 验证 P2-63：
// save_remote_file.py 的 copy_complete 对无缓冲文件句柄发生的合法部分写（short write）必须循环写尽，
// 同时在写入返回 None 或 <=0 时仍严格报错，且在硬链接原地覆写及失败回滚路径均不误报损坏原文件。
func TestS54P263SaveRemoteFileHandlesShortWrites(t *testing.T) {
	// 1. 静态检查 save_remote_file.py 纯 LF 换行且 <= 500 行。
	rawScript, err := os.ReadFile("save_remote_file.py")
	if err != nil {
		t.Fatalf("读取 save_remote_file.py 失败: %v", err)
	}
	if bytes.Contains(rawScript, []byte("\r")) {
		t.Fatal("save_remote_file.py 含非法 CR 回车符，必须保持纯 LF")
	}
	if lines := strings.Count(string(rawScript), "\n") + 1; lines > 500 {
		t.Fatalf("save_remote_file.py 超过 500 行上限，当前 %d 行", lines)
	}

	pyBin := findLocalPython(t)
	harness := `
import base64, hashlib, io, json, os, sys, tempfile

script_src = sys.stdin.read()
ns = {"__name__": "save_remote_file_test"}
exec(compile(script_src, "save_remote_file.py", "exec"), ns)

copy_complete = ns["copy_complete"]
_backup_replace = ns["_backup_replace"]
save_file = ns["save_file"]

class ShortWriteWrapper:
    """包装底层无缓冲文件对象，模拟用户态/网络文件系统合法短写（每次最多写 chunk_limit 字节）。"""
    def __init__(self, inner, chunk_limit=4096, fail_after_bytes=None):
        self._inner = inner
        self._limit = chunk_limit
        self._fail_after = fail_after_bytes
        self.written_total = 0
        self.write_calls = 0

    def seek(self, pos, whence=0):
        return self._inner.seek(pos, whence)

    def read(self, n=-1):
        return self._inner.read(n)

    def write(self, b):
        self.write_calls += 1
        mv = memoryview(b).cast("B")
        if len(mv) == 0:
            return 0
        if self._fail_after is not None and self.written_total >= self._fail_after:
            raise OSError("模拟磁盘写满")
        step = min(len(mv), self._limit)
        if self._fail_after is not None:
            step = min(step, self._fail_after - self.written_total)
            if step <= 0:
                raise OSError("模拟磁盘写满")
        n = self._inner.write(mv[:step])
        self.written_total += n
        return n

    def truncate(self, size=None):
        return self._inner.truncate(size)

    def flush(self):
        return self._inner.flush()

    def fileno(self):
        return self._inner.fileno()

    def close(self):
        return self._inner.close()

    def __enter__(self):
        return self

    def __exit__(self, *args):
        self.close()
        return False

with tempfile.TemporaryDirectory() as td:
    # 场景 A：600 KiB 数据通过每次仅写 4096 字节的无缓冲句柄完整拷贝，必须成功且字节零丢失。
    src_path = os.path.join(td, "src.bin")
    dst_path = os.path.join(td, "dst.bin")
    payload = (b"NEXUS-SHORT-WRITE-BLOCK-" * 26000)[:600 * 1024]
    with open(src_path, "wb") as f:
        f.write(payload)
    with open(dst_path, "wb") as f:
        f.write(b"old-tail" * 90000)

    with open(src_path, "rb") as sf, open(dst_path, "r+b", buffering=0) as raw_dst:
        sw = ShortWriteWrapper(raw_dst, chunk_limit=4096)
        copy_complete(sf, sw)
        assert sw.write_calls >= 150, f"短写次数异常: {sw.write_calls}"

    with open(dst_path, "rb") as f:
        got = f.read()
    assert got == payload, f"短写循环后目标内容长度={len(got)} 期望={len(payload)}"

    # 场景 B：_backup_replace 覆写中途报 OSError，触发回滚再向同一短写无缓冲句柄写回原内容，必须完整还原且不抛 _RestoreFailedError。
    orig_data = (b"ORIGINAL-CONTENT-" * 20000)[:320 * 1024]
    new_data = (b"REPLACEMENT-DATA-" * 20000)[:320 * 1024]
    cur_path = os.path.join(td, "cur.bin")
    staged_path = os.path.join(td, "staged.bin")
    bak_path = os.path.join(td, "bak.bin")
    with open(cur_path, "wb") as f:
        f.write(orig_data)
    with open(staged_path, "wb") as f:
        f.write(new_data)
    with open(staged_path, "rb") as sf, open(cur_path, "r+b", buffering=0) as raw_cur, open(bak_path, "w+b") as bf:
        class FailOnceShortWriter(ShortWriteWrapper):
            def __init__(self, inner):
                super().__init__(inner, chunk_limit=4096)
                self.failed_once = False
            def write(self, b):
                if not self.failed_once and self.written_total >= 16384:
                    self.failed_once = True
                    raise OSError("模拟覆盖阶段临时 I/O 失败")
                return super().write(b)
        sw_cur2 = FailOnceShortWriter(raw_cur)
        got_err = None
        try:
            _backup_replace(sf, sw_cur2, bf, "bak.bin")
        except ns["_RestoreFailedError"] as e:
            raise AssertionError(f"合法短写下回滚不应抛 _RestoreFailedError: {e}")
        except OSError as e:
            got_err = e
        assert got_err is not None, "覆盖失败应向上抛出原 OSError"
    with open(cur_path, "rb") as f:
        restored = f.read()
    assert restored == orig_data, f"回滚后原文件未完整还原 len={len(restored)} want={len(orig_data)}"

    # 场景 C：write 返回 0 或 None 时必须立即抛出 OSError，绝不死循环。
    for bad_ret in (0, None, -1):
        class ZeroWriter:
            def seek(self, *_): pass
            def write(self, _): return bad_ret
            def truncate(self, *_): pass
            def flush(self): pass
            def fileno(self): return 0
        with open(src_path, "rb") as sf:
            try:
                copy_complete(sf, ZeroWriter())
            except OSError as e:
                assert "文件未完整写入" in str(e), e
            else:
                raise AssertionError(f"write 返回 {bad_ret} 时必须抛 OSError")

    # 场景 D：真实硬链接原地覆写（通过拦截 buffering=0 注入短写，验证 inode 保持不变且双链接同步更新）。
    hl_a = os.path.join(td, "hardlink_a.txt")
    hl_b = os.path.join(td, "hardlink_b.txt")
    with open(hl_a, "wb") as f:
        f.write(b"initial-hardlink-body")
    os.link(hl_a, hl_b)
    ino_before = os.stat(hl_a).st_ino
    big_new = (b"HARDLINK-UPDATED-CONTENT\n" * 16000)[:400 * 1024]

    real_fdopen = os.fdopen
    real_open = open
    short_hits = [0]

    def wrapped_fdopen(fd, mode="r", buffering=-1, *args, **kwargs):
        f = real_fdopen(fd, mode, buffering, *args, **kwargs)
        if buffering == 0 and "r+b" in mode:
            short_hits[0] += 1
            return ShortWriteWrapper(f, chunk_limit=4096)
        return f

    def wrapped_open(file, mode="r", buffering=-1, *args, **kwargs):
        f = real_open(file, mode, buffering, *args, **kwargs)
        if buffering == 0 and "r+b" in mode:
            short_hits[0] += 1
            return ShortWriteWrapper(f, chunk_limit=4096)
        return f

    old_stdin = sys.stdin
    old_stdout = sys.stdout
    buf_out = io.StringIO()
    ns["os"].fdopen = wrapped_fdopen
    ns["open"] = wrapped_open
    sys.stdin = type("FakeStdin", (), {"buffer": io.BytesIO(big_new)})()
    sys.stdout = buf_out
    try:
        root_b64 = base64.b64encode(td.encode("utf-8")).decode("ascii")
        rel_b64 = base64.b64encode(b"hardlink_a.txt").decode("ascii")
        save_file(root_b64, rel_b64, len(big_new), "", "")
    finally:
        ns["os"].fdopen = real_fdopen
        ns.pop("open", None)
        sys.stdin = old_stdin
        sys.stdout = old_stdout

    assert short_hits[0] >= 1, f"未命中原地覆写无缓冲句柄路径: {short_hits}"
    assert os.stat(hl_a).st_ino == ino_before and os.stat(hl_b).st_ino == ino_before, "硬链接原地覆写破坏了 inode"
    with open(hl_b, "rb") as f:
        got_hl = f.read()
    assert got_hl == big_new, f"硬链接另一端内容不符 len={len(got_hl)}"
    receipt = json.loads(buf_out.getvalue().strip())
    assert receipt["size"] == len(big_new) and receipt["etag"] == hashlib.sha256(big_new).hexdigest()

print("SHORT_WRITE_ALL_OK")
`
	cmd := exec.CommandContext(t.Context(), pyBin, "-I", "-B", "-X", "utf8", "-c", harness)
	cmd.Stdin = bytes.NewReader(rawScript)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil || !strings.Contains(string(out), "SHORT_WRITE_ALL_OK") {
		t.Fatalf("save_remote_file.py 短写测试失败: err=%v\n输出:\n%s", runErr, string(out))
	}
}
