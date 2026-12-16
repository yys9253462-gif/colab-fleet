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
        export_src = source("export-public-source.py")
        build_src = source("build-release.ps1")
        self.assertIn("--porcelain", export_src)
        self.assertIn("--untracked-files=normal", export_src)
        self.assertIn("--porcelain", build_src)
        self.assertIn("--untracked-files=normal", build_src)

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

    def test_installer_includes_cli_and_guest(self):
        verify = source("verify-project.py")
        checks = verify.split("INSTALLER_SHELL_CHECKS = (", 1)[1].split("\n)", 1)[0]
        for name in ("deploy/install/test-cli-recovery.sh", "deploy/windows/test-wsl2-guest.sh"):
            self.assertIn(name, checks)
            self.assertEqual(verify.count(name), 1)
        race_block = verify.split("if race:\n", 1)[1].split("cmd.extend(packages)", 1)[0]
        self.assertIn('"-race"', race_block)
        self.assertIn('"-timeout"', race_block)
        self.assertIn('"25m"', race_block)

    def test_public_source_precedes_custom_output(self):
        plan = source("build-release.ps1")
        export = plan.index('"scripts/export-public-source.py"')
        self.assertLess(plan.index("Assert-CleanGitWorkTree"), export)
        self.assertLess(export, plan.index("foreach ($t in $targets)"))
        self.assertEqual(plan.count("$builtFiles.Add($projectSource)"), 1)
        self.assertIn('"-B", "-X", "utf8", "scripts/export-public-source.py"', plan)
        self.assertIn('"-B", "-X", "utf8", "scripts/package-third-party.py"', plan)
        self.assertIn("Read-SourceArchiveEntryBytes", plan)
        self.assertIn("Assert-PureLfNoBom", plan)
        self.assertIn("GetFullPath", plan)
        self.assertIn(".TrimEnd('\\', '/')", plan)
        self.assertIn('"status", "--porcelain", "--untracked-files=normal"', source("export-public-source.py"))

    def test_manual_unit_defaults(self):
        unit = source("../deploy/colab-nexus-v2.service.template")
        for field in ("HOME=/var/lib/colab-nexus-v2", "COLAB_NEXUS_HOST=127.0.0.1",
                      "COLAB_NEXUS_DATA_DIR=/var/lib/colab-nexus-v2",
                      "COLAB_NEXUS_CLI_BIN=/opt/colab-nexus-v2/cli/bin/colab"):
            self.assertIn("Environment=" + field, unit)
            self.assertLess(unit.index("Environment=" + field), unit.index("EnvironmentFile=-"))
        self.assertIn("StateDirectory=colab-nexus-v2", unit)

    def test_cli_versions_and_isolation(self):
        cli = source("../install.sh").split("\ninstall_cli() {")[1].split("\nhealth() {")[0]
        self.assertEqual(cli.count("keyrings.alt==5.0.2"), 2)
        self.assertIn("uv==0.12.3", cli)
        for name in ("PIP_USER", "PIP_TARGET", "PYTHONUSERBASE"):
            self.assertIn(name, cli)

    def test_streaming_site(self):
        site = next(line for line in source("../install.sh").splitlines() if "header_up -X-Real-IP" in line)
        self.assertIn("flush_interval -1", site)

    def test_deployment_instructions(self):
        guide = source("../deploy/README.md")
        for text in ("172.28.0.1/32", "172.28.0.0/24", "**7 ", "--browser-all", "--race", "--installer", "--full"):
            self.assertIn(text, guide)
        migration = source("../docs/MIGRATION_FROM_V1.md")
        self.assertIn("--v1-master-key-stdin", migration)
        self.assertNotIn("--v1-master-key ", migration)

    def test_container_readiness(self):
        body=source("../deploy/test-container-live.sh")
        self.assertTrue("OSError" in body and "HTTPException" in body)

if __name__=="__main__":
    unittest.main()
