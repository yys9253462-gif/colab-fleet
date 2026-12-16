"""用临时容器复测 Debian 源故障。需 Docker 或 Podman 及网络，不启动面板或访问任何账号。"""
from pathlib import Path
import os
import shutil
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[1]
ENGINE = os.environ.get("CONTAINER_ENGINE") or shutil.which("docker") or "podman"


class ContainerApt(unittest.TestCase):
    def build(self, block):
        # 取项目真实运行层，注入仅对 APT 生效的拒绝规则。正常用例必须实际装好 OpenSSH。
        source = (ROOT / "deploy/Dockerfile").read_text(encoding="utf-8")
        base, steps = source[source.rindex("FROM "):].split("\n", 1)
        steps = steps.split("\nRUN pip ", 1)[0].split("\nWORKDIR ", 1)[0]
        http_proxy = "DIRECT" if block == "https" else "http://127.0.0.1:1"
        rules = [f'Acquire::http::Proxy "{http_proxy}";']
        if block in ("all", "https"):
            rules.append('Acquire::https::Proxy "http://127.0.0.1:1";')
        else:
            rules.append('Acquire::https::Proxy "DIRECT";')
            if block == "primary":
                rules.append('Acquire::https::Proxy::deb.debian.org "http://127.0.0.1:1";')
        with tempfile.TemporaryDirectory(prefix="compose-apt-") as folder:
            dst = Path(folder)
            (dst / "probe.conf").write_text("\n".join(rules) + "\n", encoding="ascii")
            if (ROOT / "deploy/container-apt.sh").exists():
                (dst / "deploy").mkdir()
                shutil.copyfile(ROOT / "deploy/container-apt.sh", dst / "deploy/container-apt.sh")
            # 成功后两个源都要回到 HTTPS 主源，套件、组件和 Signed-By 也须与原文件一致。
            sources = "/etc/apt/sources.list.d/debian.sources"
            (dst / "Dockerfile").write_text(
                f"{base}\nCOPY probe.conf /etc/apt/apt.conf.d/99probe\n"
                f"RUN sed 's|^URIs: http:|URIs: https:|' {sources} > /tmp/expected.sources\n{steps}\n"
                'RUN ssh -V && test -s /etc/ssl/certs/ca-certificates.crt && test -s /usr/share/zoneinfo/UTC\n'
                f'RUN cmp /tmp/expected.sources {sources} && test -z "$(ls -A /var/lib/apt/lists)"\n',
                encoding="utf-8", newline="\n")
            # 不修改宿主网络。只给本次测试创建的临时标签命名。
            tag = "localhost/" + dst.name.lower()
            result = subprocess.run([ENGINE, "build", "--no-cache", "-t", tag, "."], cwd=dst,
                                    env={**os.environ, "BUILDKIT_PROGRESS": "plain"},
                                    stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=420)
            if result.returncode == 0:
                subprocess.run([ENGINE, "image", "rm", tag], check=True, stdout=subprocess.DEVNULL)
            return result.returncode, result.stdout.decode(errors="replace")

    def test_https_when_http_blocked(self):
        code, output = self.build("http")
        self.assertEqual(code, 0, output[-2400:])
        self.assertIn("https://deb.debian.org/", output)

    def test_backup_when_primary_blocked(self):
        code, output = self.build("primary")
        self.assertEqual(code, 0, output[-2400:])
        self.assertIn("https://ftp.debian.org/", output)
        self.assertIn("https://security.debian.org/", output)

    def test_http_when_https_blocked(self):
        code, output = self.build("https")
        self.assertEqual(code, 0, output[-2400:])
        self.assertIn("http://deb.debian.org/debian-security", output)
        self.assertLess(output.index("https://deb.debian.org/"), output.index("https://ftp.debian.org/"))
        self.assertLess(output.index("https://ftp.debian.org/"), output.index("http://deb.debian.org/"))

    def test_all_blocked_fails_at_index(self):
        code, output = self.build("all")
        self.assertNotEqual(code, 0)
        self.assertIn("无法更新 Debian 软件包索引", output)
        self.assertIn("http://deb.debian.org/", output)
        self.assertIn("HTTPS 出站和代理", output)
        self.assertNotIn("Unable to locate package", output)
        self.assertNotIn("has no installation candidate", output)


if __name__ == "__main__":
    unittest.main()
