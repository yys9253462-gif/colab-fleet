"""本地隔离发行回归，不下载源码或运行正式构建。"""
from pathlib import Path
import importlib.util
from io import BytesIO
import unittest


def source(name):
    return (Path(__file__).resolve().parent / name).read_text(encoding="utf-8-sig")


def script(name):
    spec = importlib.util.spec_from_file_location("fixture",Path(__file__).resolve().parent / name)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class PackagingGuards(unittest.TestCase):
    def test_upgrade_preflight_does_not_launch_target(self):
        self.assertNotIn('bash "$target_menu" --help', source("../install.sh"))

    def test_container_pins(self):
        docker = source("../deploy/Dockerfile")
        images = [line.split()[1] for line in docker.splitlines() if line.startswith("FROM ")]
        self.assertEqual(len(images), 3)
        for image in images:
            self.assertRegex(image, r"@sha256:[0-9a-f]{64}$")
        self.assertRegex(docker, r"keyrings[.]alt==[0-9.]+")

    def test_notice_files(self):
        m = script("package-third-party.py")
        selected = getattr(m, "is_legal_file", lambda p: m.LEGAL_FILE.match(p))
        for path in ["copyright_test.go","copyright.js","copyright.js.map","testdata/LICENSE","license.py"]:
            self.assertFalse(bool(selected(path)),path)

    def test_nested_notice(self):
        m = script("package-third-party.py")
        selected = getattr(m,"is_legal_file",lambda p:m.LEGAL_FILE.match(p))
        for path in ["sub/LICENSE","component/NOTICE.txt","copyright","COPYING.LGPL","pkg/LICENSE-APACHE"]:
            self.assertTrue(bool(selected(path)),path)

    def test_services(self):
        template = source("../deploy/colab-nexus-v2.service.template")
        for item in ["NoNewPrivileges=true","LimitNOFILE=65536","ProtectSystem=full","TimeoutStopSec=15"]:
            self.assertTrue(item in template and item in source("../install.sh"),item)
        for name in ["docker-compose.yml","docker-compose.scaled.yml"]:
            self.assertTrue("cap_drop:" in source("../deploy/"+name))

    def test_scaled_containers(self):
        text = source("../deploy/docker-compose.scaled.yml")
        self.assertTrue("NEXUS_PG_PASSWORD:?" in text)
        self.assertTrue("NEXUS_REDIS_PASSWORD:?" in text and "--maxmemory" in text)
        self.assertGreaterEqual(text.count("nexus_data:/app/data"),2)

    def test_start_scripts(self):
        for name in ["start.sh","start.ps1"]:
            self.assertTrue("pnpm install --frozen-lockfile --ignore-scripts" in source(name))

    def test_untracked_sources(self):
        self.assertTrue("--exclude-standard" in source("export-public-source.py"))
        self.assertTrue("--exclude-standard" in source("build-release.ps1"))

    def test_download_bound(self):
        m = script("export-public-source.py")
        m.MAX_SOURCE_BYTES = 8
        output = BytesIO()
        m.copy_source(BytesIO(b"source"),output)
        self.assertEqual(output.getvalue(),b"source")
        with self.assertRaises(ValueError):
            m.copy_source(BytesIO(b"too large"),BytesIO())
        with self.assertRaises(ValueError):
            m.SourceRedirect().redirect_request(None,None,302,"",{},"http://github.com/archive.zip")

    def test_short_menu(self):
        s = source("../i")
        for text in ["--max-time","--connect-timeout","bash -n","INT","TERM"]:
            self.assertTrue(text in s,text)

    def test_proxy_addresses(self):
        body=source("../install.sh")
        self.assertTrue("proxy_set_header X-Real-IP" in body and "header_up -X-Real-IP" in body)

    def test_container_readiness(self):
        body=source("../deploy/test-container-live.sh")
        self.assertTrue("OSError" in body and "HTTPException" in body)

if __name__=="__main__":
    unittest.main()
