"""本地隔离发行回归，不下载源码或运行正式构建。"""
from contextlib import redirect_stdout, redirect_stderr
from io import BytesIO, StringIO
import importlib.util
import json
import os
from pathlib import Path
import stat
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import patch
import zipfile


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

    def test_s62_package_third_party_blocks_junction_and_skips_dir_entries(self):
        m = script("package-third-party.py")
        with tempfile.TemporaryDirectory() as td:
            root = Path(td).resolve()
            outside = root / "outside_secret"
            outside.mkdir()
            (outside / "leak.txt").write_text("secret-data", encoding="utf-8")
            web_dir = root / "web"
            pkg_dir = web_dir / "node_modules" / "fake-pkg"
            pkg_dir.mkdir(parents=True)
            (web_dir / "package.json").write_text(
                json.dumps({"name": "demo", "dependencies": {"fake-pkg": "1.0.0"}}),
                encoding="utf-8",
            )
            (web_dir / "pnpm-lock.yaml").write_text(
                "lockfileVersion: '9.0'\npackages:\n  fake-pkg@1.0.0:\n    resolution: {}\n",
                encoding="utf-8",
            )
            (pkg_dir / "package.json").write_text(
                json.dumps({"name": "fake-pkg", "version": "1.0.0", "license": "MIT"}),
                encoding="utf-8",
            )
            (pkg_dir / "LICENSE").write_text("MIT\n", encoding="utf-8")
            sublink = pkg_dir / "sublink"
            if os.name == "nt":
                res = subprocess.run(
                    ["cmd", "/c", "mklink", "/J", str(sublink), str(outside)],
                    capture_output=True,
                    text=True,
                )
                self.assertEqual(res.returncode, 0, res.stderr or res.stdout)
            else:
                os.symlink(outside, sublink)
            out_zip = root / "third.zip"
            with patch.object(m, "WEB", web_dir), \
                 patch.object(m, "production_packages", return_value={("fake-pkg", "1.0.0"): (pkg_dir, {"license": "MIT"})}), \
                 zipfile.ZipFile(out_zip, "w") as archive:
                with self.assertRaisesRegex(RuntimeError, "联接点|符号链接|越界"):
                    m.collect_web(archive, [])

        # Go 模块 ZIP 含目录条目时，h1 目录哈希必须跳过 '/' 结尾的目录条目。
        with tempfile.TemporaryDirectory() as td:
            mod_zip = Path(td) / "mod.zip"
            with zipfile.ZipFile(mod_zip, "w") as z:
                z.writestr("example.com/demo@v1.0.0/", b"")
                z.writestr("example.com/demo@v1.0.0/main.go", b"package demo\n")
            mod_zip_nodir = Path(td) / "mod_nodir.zip"
            with zipfile.ZipFile(mod_zip_nodir, "w") as z:
                z.writestr("example.com/demo@v1.0.0/main.go", b"package demo\n")
            self.assertTrue(hasattr(m, "compute_go_zip_dirhash"), "缺少可单测的 Go 模块目录哈希函数")
            self.assertEqual(m.compute_go_zip_dirhash(mod_zip), m.compute_go_zip_dirhash(mod_zip_nodir))

    def test_s62_export_public_source_sensitive_filters_and_no_git_checks(self):
        m = script("export-public-source.py")
        for bad_path in (
            "scripts/local.env.txt",
            "deploy/service-account.json",
            "internal/ops-secret-notes.md",
            "web/backup.bak.yaml",
            "deploy/prod.key",
        ):
            with self.subTest(bad_path=bad_path):
                with self.assertRaisesRegex(ValueError, "敏感|黑名单|禁止"):
                    m.is_public(bad_path)
        self.assertTrue(hasattr(m, "scan_sensitive_content"), "缺少敏感内容扫描函数")
        priv_header = "-----BEGIN " + "OPENSSH PRIVATE KEY-----\n" + ("A" * 70 + "\n") * 2 + "-----END " + "OPENSSH PRIVATE KEY-----\n"
        with self.assertRaisesRegex(ValueError, "敏感|凭据|私钥"):
            m.scan_sensitive_content("deploy/example.txt", priv_header.encode("utf-8"))
        with self.assertRaisesRegex(ValueError, "敏感|凭据"):
            m.scan_sensitive_content("scripts/demo.py", ("token = '" + "ghp_" + "9x8y7z6w5v4u3t2s1r0q9p8o7n6m" + "'\n").encode("utf-8"))
        # 明确假值占位符必须放行。
        m.scan_sensitive_content("internal/core/redact_test.go", ("k = '" + "ghp_" + "FAKEGITHUBTOKEN77776666" + "'\n").encode("utf-8"))
        # 确认当前仓库全部已跟踪公开文件零误杀（涵盖 s55_m2601_backup_env_pwd_empty_test.go 等合法命名）。
        self.assertTrue(m.is_public("docs/screenshots/recipes-plaza.png"))
        self.assertFalse(m.is_public("docs/DEVELOPER_HANDOFF.md"))
        self.assertFalse(m.is_public("docs/CODEX_PROGRESS.md"))
        for bad_shot in (
            "docs/screenshots/.hidden.png",
            "docs/screenshots/prod.env.png",
            "docs/screenshots/notes.md",
            "docs/screenshots/sub/a.png",
        ):
            with self.subTest(bad_shot=bad_shot):
                if bad_shot == "docs/screenshots/sub/a.png":
                    self.assertFalse(m.is_public(bad_shot))
                else:
                    with self.assertRaisesRegex(ValueError, "隐藏|敏感|黑名单|文件类型"):
                        m.is_public(bad_shot)
        if (m.ROOT / ".git").exists():
            entries = m.public_entries("HEAD")
            self.assertGreater(len(entries), 1500)
            for rel, _, _ in entries:
                p = m.ROOT / rel
                if p.is_file():
                    m.scan_sensitive_content(rel, p.read_bytes())

        # verify_no_git_tree 必须拦截 ZIP 符号链接、加密位、重复条目与大小写碰撞。
        with tempfile.TemporaryDirectory() as td:
            root = Path(td).resolve()
            tree = root / "tree"
            tree.mkdir()
            (tree / "README.md").write_bytes(b"ok\n")
            (tree / "scripts").mkdir()
            (tree / "scripts/foo.py").write_bytes(b"x = 1\n")

            def make_zip(path, entries):
                with zipfile.ZipFile(path, "w") as z:
                    for zi, data in entries:
                        z.writestr(zi, data)

            prefix = "colab-fleet-2.2.61/"
            # 1) 符号链接条目
            zi_lnk = zipfile.ZipInfo(prefix + "scripts/foo.py")
            zi_lnk.external_attr = (stat.S_IFLNK | 0o777) << 16
            make_zip(root / "lnk.zip", [(zipfile.ZipInfo(prefix + "README.md"), b"ok\n"), (zi_lnk, b"x = 1\n")])
            with zipfile.ZipFile(root / "lnk.zip") as z:
                with self.assertRaisesRegex(ValueError, "链接|类型|不安全"):
                    m.verify_no_git_tree(tree, z, prefix, "v2.2.61")
            # 2) 加密标志位（zipfile.writestr 会重算 flag_bits，直接改写本地头与中央目录的通用位标志第 0 位）
            make_zip(root / "enc.zip", [
                (zipfile.ZipInfo(prefix + "README.md"), b"ok\n"),
                (zipfile.ZipInfo(prefix + "scripts/foo.py"), b"x = 1\n"),
            ])
            raw_enc = bytearray((root / "enc.zip").read_bytes())
            # 修改第二个条目本地头(PK\x03\x04 +6)与中央目录(PK\x01\x02 +8)的 flag_bits 置位加密位 0x0001
            loc2 = raw_enc.find(b"PK\x03\x04", 4)
            raw_enc[loc2 + 6] |= 1
            cd1 = raw_enc.find(b"PK\x01\x02")
            cd2 = raw_enc.find(b"PK\x01\x02", cd1 + 4)
            raw_enc[cd2 + 8] |= 1
            (root / "enc.zip").write_bytes(raw_enc)
            with zipfile.ZipFile(root / "enc.zip") as z:
                with self.assertRaisesRegex(ValueError, "加密|不安全"):
                    m.verify_no_git_tree(tree, z, prefix, "v2.2.61")
            # 3) 重复与大小写碰撞
            make_zip(root / "dup.zip", [
                (zipfile.ZipInfo(prefix + "README.md"), b"ok\n"),
                (zipfile.ZipInfo(prefix + "scripts/foo.py"), b"x = 1\n"),
                (zipfile.ZipInfo(prefix + "scripts/Foo.py"), b"x = 1\n"),
            ])
            with zipfile.ZipFile(root / "dup.zip") as z:
                with self.assertRaisesRegex(ValueError, "重复|碰撞|不安全"):
                    m.verify_no_git_tree(tree, z, prefix, "v2.2.61")

    def test_s62_build_release_ps1_blocks_skip_openapi_and_in_tree_output(self):
        if os.name != "nt":
            self.skipTest("仅在 Windows 验证 PowerShell 发布脚本参数守卫")
        ps_script = Path(__file__).resolve().parent / "build-release.ps1"
        r1 = subprocess.run(
            ["powershell.exe", "-NoProfile", "-NonInteractive", "-File", str(ps_script), "-PublicRelease", "-SkipOpenAPI", "-DryRun"],
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="replace",
        )
        self.assertNotEqual(r1.returncode, 0, "公开发行叠加 -SkipOpenAPI 未被阻止")
        self.assertIn("SkipOpenAPI", r1.stdout + r1.stderr)
        for bad_out in ("internal/tmp-out", "web/out", "scripts/out", "."):
            with self.subTest(bad_out=bad_out):
                r2 = subprocess.run(
                    ["powershell.exe", "-NoProfile", "-NonInteractive", "-File", str(ps_script), "-OutputDir", bad_out, "-DryRun"],
                    capture_output=True,
                    text=True,
                    encoding="utf-8",
                    errors="replace",
                )
                self.assertNotEqual(r2.returncode, 0, f"-OutputDir {bad_out} 落入源码树未被阻止")

    def test_s62_verify_project_surfaces_go_build_fail_and_spaced_compiler(self):
        vp = script("verify-project.py")
        # 模拟 Go 1.26.5 编译失败的 go test -json 事件流（non_json_lines 为空，仅有 build-output / build-fail）
        fake_lines = [
            json.dumps({"Action": "build-output", "ImportPath": "example.com/bg", "Output": "# example.com/bg\n"}).encode("utf-8") + b"\n",
            json.dumps({"Action": "build-output", "ImportPath": "example.com/bg", "Output": "./bad_test.go:3:28: undefined: undefinedSym\n"}).encode("utf-8") + b"\n",
            json.dumps({"Action": "build-fail", "ImportPath": "example.com/bg"}).encode("utf-8") + b"\n",
            json.dumps({"Action": "fail", "Package": "example.com/bg", "FailedBuild": "example.com/bg"}).encode("utf-8") + b"\n",
        ]

        class FakeProc:
            def __init__(self):
                self.stdout = fake_lines
            def wait(self):
                return 1

        buf = StringIO()
        with patch.object(vp.subprocess, "Popen", return_value=FakeProc()), redirect_stdout(buf):
            with self.assertRaises(SystemExit) as ctx:
                vp.run_go_test_with_summary("模拟编译失败", ("./...",))
        out = buf.getvalue()
        self.assertIn("undefined: undefinedSym", out, "Go 1.26.5 build-output 编译错误详情被吞没")
        self.assertIn("编译失败", str(ctx.exception))

        # 含空格路径的 CC 编译器应被 detect_c_compiler 正确识别（无论是否带双引号）。
        with tempfile.TemporaryDirectory() as td:
            spaced = Path(td) / "Space Dir"
            spaced.mkdir()
            fake_cc = spaced / ("gcc.exe" if os.name == "nt" else "gcc")
            fake_cc.write_bytes(b"stub")
            for cc_val in (str(fake_cc), f'"{fake_cc}"'):
                with self.subTest(cc_val=cc_val), \
                     patch.dict(vp.os.environ, {"CC": cc_val}, clear=False), \
                     patch.object(vp.subprocess, "run", return_value=subprocess.CompletedProcess([], 0, stdout="", stderr="")):
                    found = vp.detect_c_compiler()
                    self.assertEqual(found, str(fake_cc))

    def test_s62_soak_panel_early_exit_and_response_cap(self):
        sp = script("soak-panel.py")
        self.assertTrue(hasattr(sp, "MAX_RESPONSE_BYTES"), "soak-panel.py 缺少响应体大小上限常量")

        class DeadProc:
            pid = os.getpid()
            def poll(self):
                return 1

        opts = type("Opts", (), {"accounts": 1, "paths": ("/api/health",), "workers": 2, "seconds": 8, "interval_ms": 200})()
        started = time.monotonic()
        with patch.object(sp, "initialize", return_value="tok"), \
             patch.object(sp, "request", return_value={"status": "ok"}), \
             patch.object(sp, "sample", return_value=None), \
             redirect_stdout(StringIO()):
            with self.assertRaisesRegex(RuntimeError, "异常退出"):
                sp.benchmark(DeadProc(), 18765, opts)
        elapsed = time.monotonic() - started
        self.assertLess(elapsed, 2.5, f"子进程早退后 benchmark 挂死 {elapsed:.2f}s，未立即终止工作线程")

    def test_s62_start_ps1_strict_port_mode_host_and_dir_guards(self):
        if os.name != "nt":
            self.skipTest("仅在 Windows 验证 start.ps1")
        ps_script = Path(__file__).resolve().parent / "start.ps1"
        base_env = {k: v for k, v in os.environ.items() if not k.upper().startswith("COLAB_NEXUS_")}
        for bad_port in ("8765.6", "1e3", " 8765 ", "abc", "08765", "70000"):
            with self.subTest(bad_port=bad_port):
                env = dict(base_env, COLAB_NEXUS_PORT=bad_port)
                res = subprocess.run(
                    ["powershell.exe", "-NoProfile", "-NonInteractive", "-File", str(ps_script), "-DryRun"],
                    env=env, capture_output=True, text=True, encoding="utf-8", errors="replace",
                )
                self.assertNotEqual(res.returncode, 0, f"非法端口 {bad_port!r} 未被 start.ps1 拒绝")
        env_bad_mode = dict(base_env, COLAB_NEXUS_MODE="bogus_mode")
        res_mode = subprocess.run(
            ["powershell.exe", "-NoProfile", "-NonInteractive", "-File", str(ps_script), "-DryRun"],
            env=env_bad_mode, capture_output=True, text=True, encoding="utf-8", errors="replace",
        )
        self.assertNotEqual(res_mode.returncode, 0, "非法 COLAB_NEXUS_MODE 未被 start.ps1 拒绝")
        res_host = subprocess.run(
            ["powershell.exe", "-NoProfile", "-NonInteractive", "-File", str(ps_script), "-BindHost", "127.0.0.1/evil", "-DryRun"],
            env=base_env, capture_output=True, text=True, encoding="utf-8", errors="replace",
        )
        self.assertNotEqual(res_host.returncode, 0, "非法主机名 127.0.0.1/evil 未被 start.ps1 拒绝")
        res_v6 = subprocess.run(
            ["powershell.exe", "-NoProfile", "-NonInteractive", "-File", str(ps_script), "-BindHost", "[::1]", "-DryRun"],
            env=base_env, capture_output=True, text=True, encoding="utf-8", errors="replace",
        )
        self.assertEqual(res_v6.returncode, 0, res_v6.stderr)
        self.assertIn("http://[::1]:8765", res_v6.stdout)
        self.assertNotIn("[[::1]]", res_v6.stdout)

    def test_s84_bug03_secret_scanner_blocks_tail_bypass_and_new_credentials(self):
        m = script("export-public-source.py")
        # 1) 4 组原 tail 切片绕过对抗样本必须全部拦截（包括含 _ / - 尾部的真实格式密钥）。
        tail_bypass_samples = (
            ("sk-nexus-tail-underscore", "key = '" + "sk-nexus-" + "AbCdEf1234567890GhIjKlMn_12" + "'\n"),
            ("aiza-tail-hyphen", "key = '" + "AIza" + "SyD4x9K2mPqR7vW8nL3cF5hJ6tB1zX-a1" + "'\n"),
            ("aiza-tail-underscore", "key = '" + "AIza" + "SyD4x9K2mPqR7vW8nL3cF5hJ6tB1zX_1a" + "'\n"),
            ("aiza-39char-tail-hyphen", "key = '" + "AIza" + "SyD4x9K2mPqR7vW8nL3cF5hJ6tB1zX99-a1" + "'\n"),
            ("sk-proj-tail-underscore", "key = '" + "sk-proj-" + "AbCdEf1234567890GhIjKlMnOpQr_xy" + "'\n"),
        )
        for label, sample in tail_bypass_samples:
            with self.subTest(bypass=label):
                with self.assertRaisesRegex(ValueError, "敏感|凭据"):
                    m.scan_sensitive_content("scripts/demo.py", sample.encode("utf-8"))

        # 2) 新增高频凭据类型与加密私钥块必须全部拦截。
        new_credential_samples = (
            ("google-oauth-secret", "sec = '" + "GOCSPX-" + "9kL2mN4pQ6rS8tU0vW2xY4zA6bC8" + "'\n"),
            ("google-access-token", "tok = '" + "ya29." + "a0AfH6SMBx9K2mPqR7vW8nL3cF5hJ6tB1zX" + "'\n"),
            ("google-refresh-token", "ref = '" + "1//" + "0e9K2mPqR7vW8nL3cF5hJ6tB1zX4yA8bC2dE" + "'\n"),
            ("nexus-session-token", "s = '" + "nxs_" + "9kL2mN4pQ6rS8tU0vW2xY4zA6bC8dE0fG" + "'\n"),
            ("nexus-stream-ticket", "t = '" + "nxt_" + "9kL2mN4pQ6rS8tU0vW2xY4zA6bC8dE0fG" + "'\n"),
            ("aws-sts-asia", "k = '" + "ASIA" + "9K2MPQR7VW8NL3CF" + "'\n"),
            ("postgres-dsn-pass", "url = '" + "postgres://" + "nexus:RealPass9876@db.prod.internal:5432/colab'\n"),
            ("postgresql-dsn-pass", "url = '" + "postgresql://" + "nexus:RealPass9876@db.prod.internal:5432/colab'\n"),
            ("redis-dsn-pass", "url = '" + "redis://" + ":RealRedisPass98@10.0.0.5:6379/0'\n"),
            ("rediss-dsn-pass", "url = '" + "rediss://" + "admin:RealRedisPass98@10.0.0.5:6379/0'\n"),
            (
                "encrypted-privkey",
                "-----BEGIN " + "ENCRYPTED PRIVATE KEY-----\n" + ("M" * 68 + "\n") * 2 + "-----END " + "ENCRYPTED PRIVATE KEY-----\n",
            ),
        )
        for label, sample in new_credential_samples:
            with self.subTest(cred=label):
                with self.assertRaisesRegex(ValueError, "敏感|凭据|私钥"):
                    m.scan_sensitive_content("deploy/config.txt", sample.encode("utf-8"))

        # 3) 合法占位符与环境变量插值连接串必须放行，防止假阳性。
        allowed_samples = (
            "k = '" + "sk-nexus-" + "x" * 24 + "'\n",
            "url = 'redis://:${NEXUS_REDIS_PASSWORD:?请设置独立缓存口令}@redis:6379/0'\n",
            "url = 'postgres://nexus@postgres:5432/colab_nexus?sslmode=disable'\n",
            "url = 'postgres://nexus:FAKE-PASS-TEST-ONLY@127.0.0.1:5432/db'\n",
        )
        for sample in allowed_samples:
            m.scan_sensitive_content("deploy/example.txt", sample.encode("utf-8"))

    def test_s84_opt04_script_dedup_race_pid_and_single_pass_zip(self):
        # 1) build-release.ps1 去掉冗余的 pnpm run typecheck（build 已内含 vue-tsc）。
        build_ps = source("build-release.ps1")
        self.assertNotIn('"run", "typecheck"', build_ps)
        self.assertIn('"run", "build"', build_ps)

        # 2) verify-project.py 并发竞态检测覆盖全仓 ./...(含 ./deploy/windows)。
        verify_py = source("verify-project.py")
        self.assertNotIn('("./internal/...", "./cmd/...")', verify_py)
        self.assertIn('("./...",)', verify_py)

        # 3) start.ps1 临时编译产物文件名附带进程号 $PID 防止并发踩踏。
        start_ps = source("start.ps1")
        self.assertIn('$tmpBin = "$BinPath.tmp.$PID"', start_ps)
        self.assertNotIn('$tmpBin = "$BinPath.tmp"\n', start_ps)

        # 4) package-third-party.py 单趟打开模块 ZIP 同时计算 h1 哈希并提取法律声明。
        m = script("package-third-party.py")
        with tempfile.TemporaryDirectory() as td:
            mod_zip = Path(td) / "demo.zip"
            with zipfile.ZipFile(mod_zip, "w") as z:
                z.writestr("example.com/demo@v1.0.0/", b"")
                z.writestr("example.com/demo@v1.0.0/LICENSE", b"MIT License\n")
                z.writestr("example.com/demo@v1.0.0/main.go", b"package demo\n")
            with patch.object(m.zipfile, "ZipFile", wraps=m.zipfile.ZipFile) as spy_zip:
                got_hash, legal = m.inspect_go_module_zip(mod_zip, "v1.0.0")
                self.assertEqual(spy_zip.call_count, 1, "inspect_go_module_zip 应仅打开一次模块 ZIP")
            self.assertEqual(got_hash, m.compute_go_zip_dirhash(mod_zip))
            self.assertEqual(legal, [("LICENSE", b"MIT License\n")])

if __name__=="__main__":
    unittest.main()
