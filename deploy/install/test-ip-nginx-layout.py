"""执行安装器中的布局判断，只提供模拟的 Nginx、监听与 /proc 数据。"""
import contextlib
import hashlib
import io
import pathlib
import subprocess
import sys
from unittest.mock import patch


layout = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8").split("\nnginx_layout() {\n", 1)[1]
command, body = layout.split("<<'PY'\n", 1)
script = compile(body.split("\nPY\n", 1)[0], "install.sh/nginx_layout", "exec")
folder = "/etc/nginx/sites-enabled"
site = folder + "/zzzz-colab-fleet.conf"
challenge = folder + "/zzzz-colab-fleet-ip-challenge.conf"
domain_check = folder + "/zzzz-colab-fleet-challenge.conf"
root = "/etc/nginx/nginx.conf"
published = b"server { listen 80; server_name panel.example.test; return 200; }\n"
files = {
    root: b"http { include /etc/nginx/sites-enabled/*; }\n",
    site: published,
    challenge: b"server { listen 80; server_name 192.0.2.1; }\n",
}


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

    def read_bytes(self):
        if str(self) == "/proc/123/cmdline":
            return b"nginx: master process /usr/sbin/nginx"
        if str(self) == "/proc/124/cmdline":
            return b"nginx: worker process"
        return files[str(self)]

    def read_text(self):
        return {"/proc/123/task/123/children": "124", "/proc/124/stat": "124 (nginx)" + " 1" * 20}[str(self)]


def inspect(action, saved=""):
    args = ["-", action, "192.0.2.1", "123", site, saved]
    if "$(saved nginx-sha)" in command:
        args.append(hashlib.sha256(published).hexdigest())
    output = b"".join(b"# configuration file " + k.encode() + b":\n" + v + b"\n" for k, v in files.items())
    listeners = 'LISTEN 0 128 0.0.0.0:80 0.0.0.0:* users:(("nginx",pid=123,fd=6))\n'
    buf = io.StringIO()
    with patch("sys.argv", args), patch("pathlib.Path", FixturePath), patch("glob.glob", return_value=list(files)[1:]), \
            patch("time.clock_gettime", return_value=1000, create=True), patch("time.CLOCK_BOOTTIME", 7, create=True), \
            patch("os.sysconf", return_value=100, create=True), patch("subprocess.check_output", return_value=listeners), \
            patch("subprocess.run", return_value=subprocess.CompletedProcess([], 0, output, b"")), contextlib.redirect_stdout(buf):
        try:
            exec(script, {})
        except SystemExit as e:
            if e.code:
                raise
    return buf.getvalue().splitlines()


def expect_refusal(action):
    try:
        inspect(action, digest)
    except SystemExit as e:
        if "托管" in str(e):
            return
        raise
    raise AssertionError(f"{action} 放行了未经验证的托管域名配置")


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
print("通过 IP 续签布局校验，拒绝随验证站点重载未经确认的主站或域名临时配置")
