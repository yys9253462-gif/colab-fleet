"""执行安装器中的布局判断，只提供模拟的 Nginx、监听与 /proc 数据。"""
import contextlib
import hashlib
import io
import os
import pathlib
import subprocess
import sys
from types import SimpleNamespace
from unittest.mock import patch


default_script = pathlib.Path(__file__).resolve().parents[2] / "install.sh"
script_path = pathlib.Path(sys.argv[1]) if len(sys.argv) > 1 else default_script
source_text = script_path.read_text(encoding="utf-8")
layout = source_text.split("\nnginx_layout() {\n", 1)[1]
command, body = layout.split("<<'PY'\n", 1)
script = compile(body.split("\nPY\n", 1)[0], "install.sh/nginx_layout", "exec")
settle_block = source_text.split("\nip_nginx_wait_reload_settled() {\n", 1)[1]
settle_body = settle_block.split("<<'PY'\n", 1)[1].split("\nPY\n", 1)[0]
settle_script = compile(settle_body, "install.sh/ip_nginx_wait_reload_settled", "exec")
folder = "/etc/nginx/sites-enabled"
site = folder + "/zzzz-colab-fleet.conf"
challenge = folder + "/zzzz-colab-fleet-ip-challenge.conf"
domain_check = folder + "/zzzz-colab-fleet-challenge.conf"
other_site = folder + "/existing.conf"
root = "/etc/nginx/nginx.conf"
published = b"server { listen 80; server_name panel.example.test; return 200; }\n"
files = {
    root: b"http { include /etc/nginx/sites-enabled/*; }\n",
    site: published,
    challenge: b"server { listen 80; server_name 192.0.2.1; }\n",
}
ctimes = {
    root: 100.0,
    folder: 100.0,
    site: 100.0,
    challenge: 100.0,
    other_site: 100.0,
}
worker_ticks = 20000  # boot=900 -> started=900 + 200 = 1100.0 > 100.0


class FixturePath(pathlib.PurePosixPath):
    def is_file(self):
        return str(self) in files or str(self) == "/usr/sbin/nginx"

    def exists(self):
        return self.is_file() or str(self) == "/proc/123"

    def is_dir(self):
        return str(self) == folder

    def is_symlink(self):
        return False

    def samefile(self, other):
        return str(self) == "/proc/123/exe" and str(other) == "/usr/sbin/nginx"

    def stat(self):
        return SimpleNamespace(st_ctime=ctimes.get(str(self), 100.0))

    def lstat(self):
        return self.stat()

    def read_bytes(self):
        if str(self) == "/proc/123/cmdline":
            return b"nginx: master process /usr/sbin/nginx"
        if str(self) == "/proc/124/cmdline":
            return b"nginx: worker process"
        return files[str(self)]

    def read_text(self):
        return {
            "/proc/123/task/123/children": "124",
            "/proc/124/stat": "124 (nginx)" + " 1" * 19 + f" {worker_ticks}",
        }[str(self)]


def inspect(action, saved="", recorded=site):
    args = ["-", action, "192.0.2.1", "123", recorded, saved]
    if "$(saved nginx-sha)" in command:
        args.append(hashlib.sha256(published).hexdigest() if recorded else "")
    output = b"".join(b"# configuration file " + k.encode() + b":\n" + v + b"\n" for k, v in files.items())
    listeners = 'LISTEN 0 128 0.0.0.0:80 0.0.0.0:* users:(("nginx",pid=123,fd=6))\n'
    buf = io.StringIO()
    with patch("sys.argv", args), patch("pathlib.Path", FixturePath), patch("glob.glob", return_value=list(files)[1:]), \
            patch("time.time", return_value=1000.0), \
            patch("time.clock_gettime", return_value=100.0, create=True), patch("time.CLOCK_BOOTTIME", 7, create=True), \
            patch("os.sysconf", return_value=100, create=True), patch("subprocess.check_output", return_value=listeners), \
            patch("subprocess.run", return_value=subprocess.CompletedProcess([], 0, output, b"")), contextlib.redirect_stdout(buf):
        try:
            exec(script, {})
        except SystemExit as e:
            if e.code:
                raise
    return buf.getvalue().splitlines()


def expect_refusal(action, *, keyword="托管", recorded=site):
    try:
        inspect(action, digest if recorded else "", recorded=recorded)
    except SystemExit as e:
        if keyword in str(e):
            return
        raise
    raise AssertionError(f"{action} 未按预期拒绝（关键字={keyword}）")


digest, = inspect("snapshot")
assert inspect("ip-add", digest) == [site, "no", "no", digest]
files[site] = published.replace(b"200", b"403")
expect_refusal("ip-add")
expect_refusal("ip-snapshot")
files[site] = published
assert inspect("ip-snapshot", digest) == [digest]
files[domain_check] = b"server { listen 80; server_name other.example.test; }\n"
expect_refusal("ip-add")
del files[domain_check], files[site]
expect_refusal("ip-add")

# 纯公网 IP 模式（未绑定托管域名，recorded_site 为空）：
# 1) 管理员未发布草稿配置（目录或其他站点 st_ctime 晚于 worker 启动时刻）必须拦截；
files[other_site] = b"server { listen 80; server_name draft.example.test; }\n"
ctimes[other_site] = 1100.005  # 略晚于 worker_ticks 对应的 1100.0
expect_refusal("ip-add", keyword="尚未确认加载", recorded="")
ctimes[other_site] = 100.0
ctimes[folder] = 1100.005  # 模拟同 10ms 滴答内清理残留导致目录 st_ctime > min(started)
expect_refusal("ip-add", keyword="尚未确认加载", recorded="")

# 2) 验证 ip_nginx_wait_reload_settled 轮询等待新工作进程越过目录 st_ctime 时钟滴答后解除门禁。
polls = {"count": 0}


class SettlingPath(FixturePath):
    def read_text(self):
        if str(self) == "/proc/124/stat":
            polls["count"] += 1
            # 前两次轮询仍是旧工作进程（1100.0 <= 1100.005），第三次新工作进程启动时刻越过滴答（1100.02 > 1100.005）。
            ticks = 20000 if polls["count"] < 3 else 20002
            return "124 (nginx)" + " 1" * 19 + f" {ticks}"
        return super().read_text()


with patch("sys.argv", ["-", "123", folder]), patch("pathlib.Path", SettlingPath), \
        patch("time.time", return_value=1000.0), patch("time.sleep", lambda *_: None), \
        patch("time.clock_gettime", return_value=100.0, create=True), patch("time.CLOCK_BOOTTIME", 7, create=True), \
        patch("os.sysconf", return_value=100, create=True):
    try:
        exec(settle_script, {})
    except SystemExit as e:
        assert not e.code, f"等待新工作进程接管失败：{e}"
assert polls["count"] == 3, f"期望轮询 3 次，实际 {polls['count']}"

# 3) 新工作进程越过时钟滴答后，纯公网 IP 模式再次执行 nginx_layout ip-add 必须放行。
worker_ticks = 20002
pure_out = inspect("ip-add", "", recorded="")
assert pure_out[:3] == [site, "no", "no"], f"纯 IP 布局放行输出异常：{pure_out}"

# 4) 若工作进程始终未更新至越过目录 st_ctime，ip_nginx_wait_reload_settled 必须超时报错。
clock = {"now": 0.0}
def fake_monotonic():
    clock["now"] += 2.0
    return clock["now"]

with patch("sys.argv", ["-", "123", folder]), patch("pathlib.Path", FixturePath), \
        patch("time.time", return_value=1000.0), patch("time.sleep", lambda *_: None), \
        patch("time.monotonic", fake_monotonic), \
        patch("time.clock_gettime", return_value=100.0, create=True), patch("time.CLOCK_BOOTTIME", 7, create=True), \
        patch("os.sysconf", return_value=100, create=True):
    ctimes[folder] = 1200.0
    try:
        exec(settle_script, {})
    except SystemExit as e:
        assert "超时" in str(e), f"未返回预期超时提示：{e}"
    else:
        raise AssertionError("工作进程未越过目录 st_ctime 时不应放行")

print("通过 IP 续签布局校验：拒绝草稿与未确认主站配置，并验证重载后轮询跨时钟滴答防自锁")
