"""离线回归测试：覆盖 E-12（无 .git 源码树反向差集拦截）、15-F-12（Go buildinfo 标签、版本边界、LF/BOM）及 15-F-07（编排与 Caddy 示例）。"""

from contextlib import redirect_stderr, redirect_stdout
import importlib.util
import io
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import tempfile
import unittest
import zipfile


REPO_ROOT = Path(__file__).resolve().parents[2]


def load_module(name, rel_path):
    spec = importlib.util.spec_from_file_location(name, REPO_ROOT / rel_path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


eps = load_module("export_public_source", "scripts/export-public-source.py")
vr = load_module("verify_release", "scripts/verify-release.py")


def encode_uvarint(value):
    out = bytearray()
    while value >= 0x80:
        out.append((value & 0x7F) | 0x80)
        value >>= 7
    out.append(value)
    return bytes(out)


def make_go_buildinfo(*, go_version="go1.26.5", main_path=vr.EXPECTED_MODULE + "/cmd/colab-nexus",
                      mod_path=vr.EXPECTED_MODULE, tags="with_quic,with_utls", version="2.2.29",
                      cgo_enabled="0", trimpath="true", ldflags=None, goos="linux", goarch="amd64", extra_build=()):
    lines = [f"path\t{main_path}", f"mod\t{mod_path}\t(devel)\t", "build\t-buildmode=exe"]
    if cgo_enabled is not None:
        lines.append(f"build\tCGO_ENABLED={cgo_enabled}")
    if goos is not None:
        lines.append(f"build\tGOOS={goos}")
    if goarch is not None:
        lines.append(f"build\tGOARCH={goarch}")
    if trimpath is not None:
        lines.append(f"build\t-trimpath={trimpath}")
    if tags is not None:
        lines.append(f"build\t-tags={tags}")
    # 贴合真实 Go 编译器行为（SE-OPS-07）：启用 -trimpath=true 时默认不伪造反现实的 build -ldflags=... 行；
    # 仅在显式传入 ldflags 或未开启 -trimpath 时写入 -ldflags。
    if ldflags is None:
        if trimpath != "true":
            ldflags = f'"-s -w -X {vr.EXPECTED_VERSION_SYMBOL}=v{version} -X {vr.EXPECTED_MODULE}/internal/core.BuildTime=2026-12-15T00:00:00Z"'
        else:
            ldflags = ""
    if ldflags != "":
        lines.append(f"build\t-ldflags={ldflags}")
    for item in extra_build:
        lines.append(f"build\t{item}")
    mod_blob = vr.MODINFO_START + ("\n".join(lines) + "\n").encode("utf-8") + vr.MODINFO_END
    ver_blob = go_version.encode("ascii")
    header = vr.BUILDINFO_MAGIC + bytes([8, 2]) + bytes(16)
    return header + encode_uvarint(len(ver_blob)) + ver_blob + encode_uvarint(len(mod_blob)) + mod_blob


def make_binary(name, version, *, buildinfo=None, extra_body=None, real_sections=True):
    if name.endswith(".exe"):
        expected_goos, expected_goarch = "windows", "amd64"
        head = bytearray(64 + 24 + 240)
        head[:2] = b"MZ"
        head[60:64] = (64).to_bytes(4, "little")
        head[64:70] = b"PE\0\0\x64\x86"
        if real_sections:
            head[64 + 6:64 + 8] = (1).to_bytes(2, "little")
        head[64 + 20:64 + 22] = (240).to_bytes(2, "little")
        head[64 + 24:64 + 26] = (0x20B).to_bytes(2, "little")
        head[64 + 24 + 68:64 + 24 + 70] = (2).to_bytes(2, "little")
        head = bytes(head)
    else:
        expected_goos = "linux"
        expected_goarch = "amd64" if name == vr.AMD64 else "arm64"
        machine = 62 if name == vr.AMD64 else 183
        head = bytearray(64)
        head[:6] = b"\x7fELF\x02\x01"
        head[18:20] = machine.to_bytes(2, "little")
        if real_sections:
            head[56:58] = (1).to_bytes(2, "little")
        head = bytes(head)
    body = extra_body if extra_body is not None else (b"\0v" + version.encode("ascii") + b"\0")
    bi = buildinfo if buildinfo is not None else make_go_buildinfo(version=version, goos=expected_goos, goarch=expected_goarch)
    return head + name.encode("ascii") + body + bi


def build_synthetic_release(folder, version, *, binary_overrides=None, script_overrides=None, mode_overrides=None):
    folder.mkdir(parents=True, exist_ok=True)
    files = {
        "README.md": b"demo\n",
        "go.mod": b"module github.com/yys9253462-gif/colab-nexus-v2\n",
        "go.sum": b"",
        "cmd/colab-nexus/main.go": b"package main\n",
        "web/package.json": json.dumps({"name": "colab-nexus-v2-web", "version": version}).encode("utf-8") + b"\n",
        "deploy/windows/start.cmd": b"cmd\r\n",
        "deploy/windows/使用说明.txt": b"help\n",
        "deploy/windows/install-wsl2.ps1": b"\xef\xbb\xbf# ok\r\n",
        "deploy/windows/wsl2-window.ps1": b"\xef\xbb\xbf# ok\r\n",
        "deploy/windows/install-wsl2-guest.sh": b"#!/usr/bin/env bash\necho guest\n",
        "scripts/build-release.ps1": b"\xef\xbb\xbf# ok\r\n",
        "scripts/start.ps1": b"\xef\xbb\xbf# ok\r\n",
        "scripts/start.sh": b"#!/usr/bin/env bash\necho start\n",
        "LICENSE": b"license\n",
        "install.sh": b"#!/usr/bin/env bash\necho ok\n",
        "i": b"#!/usr/bin/env bash\necho short\n",
        "internal/infra/db/migrations/0001_init.sql": b"select 1;\n",
        vr.NOTICES: b"notices\n",
    }
    if script_overrides:
        files.update(script_overrides)
    overrides = binary_overrides or {}
    modes = mode_overrides or {}
    for name in vr.BINARIES:
        files[name] = overrides.get(name, make_binary(name, version))
    for name in (vr.ASSETS & files.keys()):
        (folder / name).write_bytes(files[name])
    with zipfile.ZipFile(folder / vr.SOURCE, "w") as archive:
        archive.comment = b"a" * 40
        for name, content in files.items():
            if name in vr.BINARIES or name == vr.NOTICES:
                continue
            zi = zipfile.ZipInfo(f"colab-fleet-{version}/{name}")
            default_mode = 0o755 if name in vr.ENTRY_SHELL_SCRIPTS else 0o644
            perm = modes.get(name, default_mode)
            zi.external_attr = (stat.S_IFREG | perm) << 16
            archive.writestr(zi, content)
    with zipfile.ZipFile(folder / vr.DESKTOP, "w") as archive:
        for arc_name, src_key in vr.WINDOWS_MEMBERS.items():
            archive.writestr(arc_name, files[src_key])
    with zipfile.ZipFile(folder / vr.THIRD, "w") as archive:
        archive.writestr(vr.NOTICES, files[vr.NOTICES])
        for item in ("go-modules/example.zip", "go-toolchain/LICENSE", "npm/example/package.json"):
            archive.writestr(item, b"demo")
    (folder / vr.SUMS).write_bytes(
        "".join(f"{vr.sha256(folder / name)}  {name}\n" for name in sorted(vr.ASSETS)).encode("utf-8")
    )


class ExportNoGitGuards(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        self.tree = self.tmp / "tree"
        self.tree.mkdir()
        self.version = "v2.2.29"
        self.prefix = "colab-fleet-2.2.29/"
        self.base_files = {
            "README.md": b"demo\n",
            "go.mod": b"module example\n",
            "cmd/colab-nexus/main.go": b"package main\n",
            "internal/app/server.go": b"package app\n",
            "web/dist/.keep": b"",
            "install.sh": b"#!/usr/bin/env bash\n",
        }
        for rel, data in self.base_files.items():
            p = self.tree / rel
            p.parent.mkdir(parents=True, exist_ok=True)
            p.write_bytes(data)
        self.archive_path = self.tmp / "tag.zip"
        with zipfile.ZipFile(self.archive_path, "w") as z:
            z.comment = b"b" * 40
            for rel, data in self.base_files.items():
                z.writestr(self.prefix + rel, data)

    def test_clean_tree_with_allowed_build_outputs_passes(self):
        (self.tree / "web/node_modules/pkg").mkdir(parents=True)
        (self.tree / "web/node_modules/pkg/index.js").write_bytes(b"mod")
        (self.tree / "web/dist/assets").mkdir(parents=True)
        (self.tree / "web/dist/assets/app.js").write_bytes(b"bundle")
        dist_dir = self.tree / "dist"
        dist_dir.mkdir()
        (dist_dir / "colab-nexus-v2-linux-amd64").write_bytes(b"bin")
        with zipfile.ZipFile(self.archive_path) as z:
            eps.verify_no_git_tree(self.tree, z, self.prefix, self.version, excluded_dirs=[dist_dir])

    def test_extra_untracked_go_file_is_blocked(self):
        extra = self.tree / "internal/app/injected_backdoor.go"
        extra.write_bytes(b"package app\n")
        with zipfile.ZipFile(self.archive_path) as z:
            with self.assertRaisesRegex(ValueError, "多余文件.*injected_backdoor"):
                eps.verify_no_git_tree(self.tree, z, self.prefix, self.version)

    def test_extra_root_file_is_blocked(self):
        (self.tree / ".env").write_bytes(b"SECRET=1\n")
        with zipfile.ZipFile(self.archive_path) as z:
            with self.assertRaisesRegex(ValueError, "多余文件.*\\.env"):
                eps.verify_no_git_tree(self.tree, z, self.prefix, self.version)

    def test_excluded_dir_inside_source_tree_cannot_bypass_audit(self):
        extra = self.tree / "internal/app/sneaky.go"
        extra.write_bytes(b"package app\n")
        with zipfile.ZipFile(self.archive_path) as z:
            with self.assertRaisesRegex(ValueError, "多余文件.*sneaky"):
                eps.verify_no_git_tree(self.tree, z, self.prefix, self.version,
                                       excluded_dirs=[self.tree / "internal/app"])


class VerifyReleaseHardening(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        self.enterContext(redirect_stdout(io.StringIO()))
        self.enterContext(redirect_stderr(io.StringIO()))

    def test_valid_release_with_go_buildinfo_and_clean_scripts_passes(self):
        folder = self.root / "ok"
        build_synthetic_release(folder, "2.2.29")
        vr.verify(folder, "v2.2.29")

    def test_missing_required_build_tags_rejected(self):
        for bad_tags in (None, "", "with_quic", "with_utls", "other_tag"):
            with self.subTest(bad_tags=bad_tags):
                folder = self.root / f"tags-{bad_tags}"
                bad_bin = make_binary(vr.AMD64, "2.2.29", buildinfo=make_go_buildinfo(tags=bad_tags))
                build_synthetic_release(folder, "2.2.29", binary_overrides={vr.AMD64: bad_bin})
                with self.assertRaisesRegex(ValueError, "构建标签"):
                    vr.verify(folder, "v2.2.29")

    def test_wrong_module_path_rejected(self):
        folder = self.root / "wrong-mod"
        bad_bin = make_binary(vr.AMD64, "2.2.29",
                              buildinfo=make_go_buildinfo(main_path="evil.invalid/cmd", mod_path="evil.invalid"))
        build_synthetic_release(folder, "2.2.29", binary_overrides={vr.AMD64: bad_bin})
        with self.assertRaisesRegex(ValueError, "主模块路径"):
            vr.verify(folder, "v2.2.29")

    def test_real_executable_missing_buildinfo_rejected(self):
        folder = self.root / "no-buildinfo"
        bad_bin = make_binary(vr.AMD64, "2.2.29", buildinfo=b"\0" * 4096)
        build_synthetic_release(folder, "2.2.29", binary_overrides={vr.AMD64: bad_bin})
        with self.assertRaisesRegex(ValueError, "构建信息段"):
            vr.verify(folder, "v2.2.29")

    def test_version_substring_false_positives_rejected(self):
        for fake in (b"xyzv2.2.29\0", b"XYZv2.2.29\0", b"pkg/v2.2.29\0", b"1v2.2.29\0",
                     b"foo?v2.2.29\0", b"app-v2.2.29\0", b"\02.2.29\0"):
            with self.subTest(fake=fake):
                folder = self.root / f"ver-{abs(hash(fake))}"
                bad_bin = make_binary(vr.AMD64, "2.2.29", extra_body=fake)
                build_synthetic_release(folder, "2.2.29", binary_overrides={vr.AMD64: bad_bin})
                with self.assertRaisesRegex(ValueError, "内嵌版本标记"):
                    vr.verify(folder, "v2.2.29")

    def test_install_sh_and_short_script_reject_crlf_and_bom(self):
        cases = [
            ("install-crlf", {"install.sh": b"#!/usr/bin/env bash\r\necho ok\r\n"}, "CR/CRLF"),
            ("install-bom", {"install.sh": b"\xef\xbb\xbf#!/usr/bin/env bash\necho ok\n"}, "BOM"),
            ("short-crlf", {"i": b"#!/usr/bin/env bash\r\necho short\r\n"}, "CR/CRLF"),
            ("short-bom", {"i": b"\xef\xbb\xbf#!/usr/bin/env bash\necho short\n"}, "BOM"),
            ("guest-crlf", {"deploy/windows/install-wsl2-guest.sh": b"#!/usr/bin/env bash\r\necho g\r\n"}, "CR/CRLF"),
            ("start-bom", {"scripts/start.sh": b"\xef\xbb\xbf#!/usr/bin/env bash\necho s\n"}, "BOM"),
        ]
        for label, overrides, expected in cases:
            with self.subTest(label=label):
                folder = self.root / label
                build_synthetic_release(folder, "2.2.29", script_overrides=overrides)
                with self.assertRaisesRegex(ValueError, expected):
                    vr.verify(folder, "v2.2.29")

    def test_ldflags_prefix_collision_missing_and_wrong_pkg_rejected(self):
        # 当 buildinfo 实际存在 -ldflags 时，仍必须严格拒绝前缀碰撞、缺版本标记、错包符号与无 v 前缀。
        cases = [
            ("prefix-collision", "2.2.4", f'"-s -w -X {vr.EXPECTED_VERSION_SYMBOL}=v2.2.45"'),
            ("missing-version-flag", "2.2.29", '"-s -w"'),
            ("wrong-pkg-symbol", "2.2.29", '"-s -w -X wrong/pkg.Version=v2.2.29"'),
            ("no-v-prefix-on-current", "2.2.29", f'"-s -w -X {vr.EXPECTED_VERSION_SYMBOL}=2.2.29"'),
        ]
        for label, ver, bad_ldflags in cases:
            with self.subTest(label=label):
                folder = self.root / f"ldflags-{label}"
                bad_bin = make_binary(vr.AMD64, ver, buildinfo=make_go_buildinfo(version=ver, ldflags=bad_ldflags))
                build_synthetic_release(folder, ver, binary_overrides={vr.AMD64: bad_bin})
                with self.assertRaisesRegex(ValueError, "内嵌版本符号"):
                    vr.verify(folder, "v" + ver)

    def test_cgo_and_trimpath_enforced(self):
        for label, kwargs, expected in [
            ("cgo-enabled-1", {"cgo_enabled": "1"}, "CGO_ENABLED=0"),
            ("cgo-missing", {"cgo_enabled": None}, "CGO_ENABLED=0"),
            ("trimpath-false", {"trimpath": "false"}, "-trimpath=true"),
            ("trimpath-missing", {"trimpath": None}, "-trimpath=true"),
        ]:
            with self.subTest(label=label):
                folder = self.root / f"flags-{label}"
                bad_bin = make_binary(vr.AMD64, "2.2.29", buildinfo=make_go_buildinfo(version="2.2.29", **kwargs))
                build_synthetic_release(folder, "2.2.29", binary_overrides={vr.AMD64: bad_bin})
                with self.assertRaisesRegex(ValueError, expected):
                    vr.verify(folder, "v2.2.29")

    def test_entry_script_exec_bits_ps1_bom_and_web_package_version_enforced(self):
        for script_name in vr.ENTRY_SHELL_SCRIPTS:
            with self.subTest(non_exec=script_name):
                folder = self.root / ("noexec-" + script_name.replace("/", "_"))
                build_synthetic_release(folder, "2.2.29", mode_overrides={script_name: 0o644})
                with self.assertRaisesRegex(ValueError, "可执行权限位"):
                    vr.verify(folder, "v2.2.29")
        for ps_name in vr.KEY_POWERSHELL_SCRIPTS:
            with self.subTest(no_bom=ps_name):
                folder = self.root / ("nobom-" + ps_name.replace("/", "_"))
                build_synthetic_release(folder, "2.2.29", script_overrides={ps_name: b"# missing bom\r\n"})
                with self.assertRaisesRegex(ValueError, "UTF-8 BOM"):
                    vr.verify(folder, "v2.2.29")
        folder = self.root / "web-version-drift"
        build_synthetic_release(folder, "2.2.29", script_overrides={"web/package.json": b'{"version":"2.2.28"}\n'})
        with self.assertRaisesRegex(ValueError, r"web/package\.json"):
            vr.verify(folder, "v2.2.29")

    def test_s62_duplicate_ldflags_version_and_goos_goarch_enforced(self):
        folder_dup = self.root / "dup-ldflags"
        dup_ldflags = f'"-s -w -X {vr.EXPECTED_VERSION_SYMBOL}=v2.2.29 -X {vr.EXPECTED_VERSION_SYMBOL}=v9.9.9"'
        bad_dup = make_binary(
            vr.AMD64, "2.2.29",
            buildinfo=make_go_buildinfo(version="2.2.29", ldflags=dup_ldflags, goos="linux", goarch="amd64"),
        )
        build_synthetic_release(folder_dup, "2.2.29", binary_overrides={vr.AMD64: bad_dup})
        with self.assertRaisesRegex(ValueError, "重复|唯一|内嵌版本符号"):
            vr.verify(folder_dup, "v2.2.29")

        for label, goos, goarch in [
            ("wrong-goos", "windows", "amd64"),
            ("wrong-goarch", "linux", "arm64"),
            ("missing-goos", None, "amd64"),
        ]:
            with self.subTest(label=label):
                folder_arch = self.root / label
                bad_arch = make_binary(
                    vr.AMD64, "2.2.29",
                    buildinfo=make_go_buildinfo(version="2.2.29", goos=goos, goarch=goarch),
                )
                build_synthetic_release(folder_arch, "2.2.29", binary_overrides={vr.AMD64: bad_arch})
                with self.assertRaisesRegex(ValueError, "GOOS|GOARCH|目标平台|架构"):
                    vr.verify(folder_arch, "v2.2.29")

    def test_s65_real_trimpath_build_omits_ldflags_and_passes(self):
        # SE-OPS-07：Go 官方编译器（cmd/go/internal/load/pkg.go）开启 -trimpath 时必然剥离 -ldflags，
        # verify-release.py 不得因缺少 -ldflags 而拒绝真实正式构建产物。
        folder = self.root / "s65-real-trimpath"
        real_like = make_binary(
            vr.AMD64, "2.2.65",
            buildinfo=make_go_buildinfo(version="2.2.65", trimpath="true", ldflags=""),
        )
        build_synthetic_release(folder, "2.2.65", binary_overrides={vr.AMD64: real_like})
        vr.verify(folder, "v2.2.65")

        # 若当前环境安装了 Go 工具链，使用 5 行最小程序真实执行 go build -trimpath -ldflags 验证零误报。
        go_bin = shutil.which("go") or ("/usr/local/go/bin/go" if Path("/usr/local/go/bin/go").is_file() else None)
        if go_bin:
            src_dir = self.root / "s65-real-go"
            (src_dir / "internal/core").mkdir(parents=True)
            (src_dir / "cmd/colab-nexus").mkdir(parents=True)
            (src_dir / "go.mod").write_text(f"module {vr.EXPECTED_MODULE}\n\ngo 1.24\n", encoding="utf-8")
            (src_dir / "internal/core/version.go").write_text('package core\nvar Version = "dev"\n', encoding="utf-8")
            (src_dir / "cmd/colab-nexus/main.go").write_text(
                f'package main\nimport ("fmt"; "{vr.EXPECTED_MODULE}/internal/core")\nfunc main() {{ fmt.Println(core.Version) }}\n',
                encoding="utf-8",
            )
            out_bin = src_dir / vr.AMD64
            env = dict(os.environ, CGO_ENABLED="0", GOOS="linux", GOARCH="amd64")
            subprocess.run(
                [
                    go_bin, "build", "-trimpath", "-tags", "with_quic,with_utls",
                    "-ldflags", f"-s -w -X {vr.EXPECTED_VERSION_SYMBOL}=v2.2.65",
                    "-o", str(out_bin), "./cmd/colab-nexus",
                ],
                cwd=src_dir, env=env, check=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            )
            raw_elf = out_bin.read_bytes()
            parsed = vr.parse_go_buildinfo(raw_elf)
            self.assertIsNotNone(parsed)
            self.assertEqual(parsed["build"].get("-trimpath"), "true")
            self.assertNotIn("-ldflags", parsed["build"])
            vr.check_go_buildinfo(vr.AMD64, raw_elf, "2.2.65")
            self.assertTrue(vr.has_embedded_version(raw_elf, "2.2.65"))


class ComposeAndCaddyGuards(unittest.TestCase):
    def test_scaled_compose_and_gateway_caddyfile_bridge_alignment(self):
        compose = (REPO_ROOT / "deploy/docker-compose.scaled.yml").read_text(encoding="utf-8")
        self.assertIn('NEXUS_FRONT_PROXY: "${NEXUS_FRONT_PROXY:-172.28.0.1/32}"', compose)
        self.assertIn('subnet: "${NEXUS_BRIDGE_SUBNET:-172.28.0.0/24}"', compose)
        self.assertIn('gateway: "${NEXUS_BRIDGE_GATEWAY:-172.28.0.1}"', compose)
        self.assertNotIn('NEXUS_FRONT_PROXY:-127.0.0.1/32', compose)
        self.assertNotIn('10.0.0.0/8', compose)
        self.assertNotIn('172.16.0.0/12', compose)
        self.assertNotIn('192.168.0.0/16', compose)
        control_block = compose.split("  control:", 1)[1].split("  gateway:", 1)[0]
        gateway_block = compose.split("  gateway:", 1)[1].split("  gateway-proxy:", 1)[0]
        proxy_block = compose.split("  gateway-proxy:", 1)[1].split("  worker:", 1)[0]
        self.assertIn('COLAB_NEXUS_TRUSTED_PROXIES: "${NEXUS_FRONT_PROXY:-172.28.0.1/32}"', control_block)
        self.assertIn('COLAB_NEXUS_TRUSTED_PROXIES: "${NEXUS_GATEWAY_PROXY_IP:-172.28.0.250}/32"', gateway_block)
        self.assertIn('ipv4_address: "${NEXUS_GATEWAY_PROXY_IP:-172.28.0.250}"', proxy_block)
        self.assertGreaterEqual(compose.count('COLAB_NEXUS_PUBLIC_BASE_URL:'), 2)
        self.assertIn("condition: service_healthy", proxy_block)

        gw_caddy = (REPO_ROOT / "deploy/gateway.Caddyfile").read_text(encoding="utf-8")
        self.assertIn("trusted_proxies static {$NEXUS_FRONT_PROXY:172.28.0.1/32}", gw_caddy)
        self.assertIn("header_up -X-Real-IP", gw_caddy)
        self.assertIn("health_uri /api/ready", gw_caddy)
        self.assertIn("$$(redis-cli -e ping)", compose)

        svc_tpl = (REPO_ROOT / "deploy/colab-nexus-v2.service.template").read_text(encoding="utf-8")
        self.assertIn("COLAB_NEXUS_TRUST_PROXY_HEADERS", svc_tpl)
        self.assertIn("COLAB_NEXUS_TRUSTED_PROXIES", svc_tpl)

    def test_s84_bug02_compose_forbids_unescaped_command_substitution(self):
        # Docker Compose v2 对未转义单 $( 执行环境变量插值并直接报语法错，内联命令替换必须写作 $$(。
        unescaped_cmd_sub = re.compile(r"(?<!\$)(?:\$\$)*\$\(")
        # 守卫正则自身阳性/阴性对照，确保不会写废。
        self.assertIsNotNone(unescaped_cmd_sub.search('test "$(redis-cli -e ping)" = PONG'))
        self.assertIsNotNone(unescaped_cmd_sub.search('echo "$$$(date)"'))
        self.assertIsNone(unescaped_cmd_sub.search('test "$$(redis-cli -e ping)" = PONG'))
        self.assertIsNone(unescaped_cmd_sub.search('escaped_pass=$$(printf "%s" "$$REDISCLI_AUTH")'))

        compose_files = sorted((REPO_ROOT / "deploy").glob("docker-compose*.yml"))
        self.assertGreaterEqual(len(compose_files), 2)
        for path in compose_files:
            content = path.read_text(encoding="utf-8")
            bad_lines = [
                f"{lineno}: {line.strip()}"
                for lineno, line in enumerate(content.splitlines(), start=1)
                if unescaped_cmd_sub.search(line)
            ]
            self.assertEqual(
                bad_lines,
                [],
                f"{path.relative_to(REPO_ROOT).as_posix()} 存在未转义的单 $( 命令替换（须写作 $$(）：{bad_lines}",
            )

    def test_dockerfile_version_arg_and_proxy_bypass_healthcheck(self):
        dockerfile = (REPO_ROOT / "deploy/Dockerfile").read_text(encoding="utf-8")
        self.assertIn("ARG VERSION=dev", dockerfile)
        self.assertIn("-X github.com/yys9253462-gif/colab-nexus-v2/internal/core.Version=${VERSION}", dockerfile)
        self.assertIn("python -I -c", dockerfile)
        self.assertIn("ProxyHandler({})", dockerfile)
        live_test = (REPO_ROOT / "deploy/test-container-live.sh").read_text(encoding="utf-8")
        self.assertIn("ProxyHandler({})", live_test)
        self.assertIn("python -I", live_test)

    def test_caddyfile_example_header_hygiene_and_streaming_isolation(self):
        example = (REPO_ROOT / "deploy/Caddyfile.example").read_text(encoding="utf-8")
        self.assertNotIn("header_up X-Real-IP", example)
        self.assertNotIn("header_up X-Forwarded-Proto", example)
        self.assertGreaterEqual(example.count("header_up -X-Real-IP"), 2)
        streaming_block = example.split("handle @streaming", 1)[1].split("handle {", 1)[0]
        self.assertNotIn("encode ", streaming_block)
        self.assertIn("flush_interval -1", streaming_block)
        self.assertIn("encode zstd gzip", example.split("handle {", 1)[1])


class TestS54P278VerifyProjectInstallerCoverage(unittest.TestCase):
    def test_s54_p2_78_verify_project_covers_all_deploy_installer_tests(self):
        vp = load_module("verify_project_s54", "scripts/verify-project.py")
        py_paths = [args[0] for _, args in vp.INSTALLER_PYTHON_CHECKS]
        sh_entries = {args[0]: forbid_root for _, args, forbid_root in vp.INSTALLER_SHELL_CHECKS}
        env_paths = [item.split("（", 1)[0].strip() for item in vp.INSTALLER_ENVIRONMENT_ONLY]

        # 1) 核心离线回滚回归必须纳入 INSTALLER_SHELL_CHECKS 且不限制 root 身份。
        self.assertIn("deploy/install/test-upgrade-rollback.sh", sh_entries)
        self.assertFalse(sh_entries["deploy/install/test-upgrade-rollback.sh"])

        # 2) 容器集成测试必须在受限清单中显式披露。
        for env_script in ("deploy/test-container-apt.py", "deploy/test-container-live.sh"):
            self.assertIn(env_script, env_paths)

        # 3) 反向全覆盖守卫：deploy/install/test-* 与 deploy/test-* 零遗漏、零重复、零幽灵条目。
        all_listed = py_paths + list(sh_entries.keys()) + env_paths
        self.assertEqual(len(all_listed), len(set(all_listed)), f"安装器验收清单存在重复条目：{all_listed}")
        for rel in all_listed:
            self.assertTrue((REPO_ROOT / rel).is_file(), f"验收清单引用了不存在的脚本：{rel}")

        disk_scripts = sorted(
            p.relative_to(REPO_ROOT).as_posix()
            for pattern in ("deploy/install/test-*.sh", "deploy/install/test-*.py", "deploy/test-*.sh", "deploy/test-*.py")
            for p in REPO_ROOT.glob(pattern)
        )
        missing = [rel for rel in disk_scripts if rel not in set(all_listed)]
        self.assertEqual(missing, [], f"verify-project.py 遗漏安装/容器测试脚本：{missing}")

        # 4) S62 扩展反向全覆盖：deploy/windows/test-* 全部脚本同样不得遗漏。
        win_ps = {f"deploy/windows/test-wsl2-{s}.ps1" for s in vp.WINDOWS_OFFLINE_SCRIPTS}
        win_env = {item.split("（", 1)[0].strip() for item in getattr(vp, "WINDOWS_ENVIRONMENT_ONLY", ())}
        win_listed = win_ps | set(sh_entries.keys()) | win_env
        disk_win = sorted(
            p.relative_to(REPO_ROOT).as_posix()
            for pattern in ("deploy/windows/test-*.ps1", "deploy/windows/test-*.sh", "deploy/windows/test-*.py")
            for p in REPO_ROOT.glob(pattern)
        )
        missing_win = [rel for rel in disk_win if rel not in win_listed]
        self.assertEqual(missing_win, [], f"verify-project.py 遗漏 Windows 测试脚本：{missing_win}")



class ManagedDatabaseGateTests(unittest.TestCase):
    def test_compose_resource_budgets_configurable(self):
        single = (REPO_ROOT / "deploy/docker-compose.yml").read_text(encoding="utf-8")
        scaled = (REPO_ROOT / "deploy/docker-compose.scaled.yml").read_text(encoding="utf-8")
        for source in (single, scaled):
            self.assertIn('mem_limit: "${NEXUS_PANEL_MEMORY_LIMIT:-2g}"', source)
            self.assertIn('cpus: "${NEXUS_PANEL_CPU_LIMIT:-2.0}"', source)
        for role in ("PG", "REDIS", "PROXY"):
            self.assertIn("NEXUS_" + role + "_MEMORY_LIMIT", scaled)
            self.assertIn("NEXUS_" + role + "_CPU_LIMIT", scaled)

    def test_real_gate_rejects_alternate_database_or_unverifiable_service(self):
        import shlex
        import subprocess
        from unittest import mock
        import sys
        text = (REPO_ROOT / "install.sh").read_text(encoding="utf-8")
        body = text.split("guard_managed_database() {", 1)[1].split("<<'PY'\n", 1)[1].split("\nPY\n", 1)[0]
        with tempfile.TemporaryDirectory() as directory:
            app = str(Path(directory) / "app")
            data = str(Path(directory) / "data")
            Path(app).mkdir()
            props = {
                "WorkingDirectory": app,
                "EnvironmentFiles": "",
                "PassEnvironment": "",
                "UnsetEnvironment": "",
                "ExecStart": "{ path=" + app + "/colab-nexus ; argv[]=" + app + "/colab-nexus serve ; }",
                "Environment": "COLAB_NEXUS_DATA_DIR=" + shlex.quote(data),
                "MainPID": "0",
            }
            def check():
                with mock.patch.object(subprocess, "check_output", side_effect=lambda args, **kw: props[args[3]]):
                    with mock.patch.object(sys, "argv", ["gate", app, data, "fixture.service"]):
                        exec(compile(body, "<managed_gate>", "exec"), {"__name__": "__main__"})
            check()
            dotenv = Path(app) / ".env"
            dotenv.write_text("COLAB_NEXUS_DATABASE_URL=postgres://PUBLIC_FIXTURE_ONLY.invalid/db\n", encoding="utf-8")
            with self.assertRaises(SystemExit) as error:
                check()
            self.assertNotIn("PUBLIC_FIXTURE_ONLY", str(error.exception))
            dotenv.write_text("COLAB_NEXUS_DB_PATH=other.db\n", encoding="utf-8")
            with self.assertRaises(SystemExit):
                check()
            dotenv.write_text("COLAB_NEXUS_DB_PATH=" + str(Path(data) / "nexus_v2.db") + "\n", encoding="utf-8")
            check()
            dotenv.unlink()
            props["Environment"] += " COLAB_NEXUS_DATABASE_URL=postgres://fixture.invalid/db"
            with self.assertRaises(SystemExit):
                check()
            props["Environment"] = "COLAB_NEXUS_DATA_DIR=" + shlex.quote(data)
            props["EnvironmentFiles"] = "/custom.env"
            with self.assertRaises(SystemExit):
                check()
            # 合法常规 EnvironmentFile（例如官方 drop-in 凭据与网页授权文件）未覆写数据库键时应放行，覆写外置库或通配符则严格拦截。
            safe_env = Path(directory) / "web-oauth.env"
            safe_env.write_text("COLAB_NEXUS_GOOGLE_CLIENT_ID=FAKE-CID-TEST-ONLY\n", encoding="utf-8")
            props["EnvironmentFiles"] = f"{safe_env} (ignore_errors=no)\n"
            check()
            bad_env = Path(directory) / "pg-override.env"
            bad_env.write_text("COLAB_NEXUS_DATABASE_URL=postgres://PUBLIC_ENVFILE_SECRET.invalid/db\n", encoding="utf-8")
            props["EnvironmentFiles"] = f"{safe_env} (ignore_errors=no)\n{bad_env} (ignore_errors=no)\n"
            with self.assertRaises(SystemExit) as ef_err:
                check()
            self.assertNotIn("PUBLIC_ENVFILE_SECRET", str(ef_err.exception))
            props["EnvironmentFiles"] = f"{directory}/*.env (ignore_errors=yes)\n"
            with self.assertRaises(SystemExit):
                check()
            props["EnvironmentFiles"] = ""
            props["ExecStart"] = "{ path=/custom/wrapper ; argv[]=/custom/wrapper ; }"
            with self.assertRaises(SystemExit):
                check()
        upgrade = text.split("\nupgrade() {\n", 1)[1].split("\nenable_panel_updates() {", 1)[0]
        self.assertLess(upgrade.index("guard_managed_database || exit 1"), upgrade.index("pause_races=request"))
        panel = text.split("\nprocess_panel_update() {\n", 1)[1].split("\n# 仅允许卸载", 1)[0]
        self.assertLess(panel.index("guard_managed_database || exit 1"), panel.index("pause_races=preflight check_database"))
        self.assertLess(upgrade.index("pause_races=stopped check_database"), upgrade.index('stat -c \'%d:%i\' "$app/colab-nexus.new"'))
        finalize = upgrade.split("upgrade_phase=post-health", 1)[1]
        self.assertLess(finalize.index("rollback_switched_upgrade explicit"), finalize.index('save tag "$tag"'))
        self.assertIn("安全升级菜单未落盘", finalize)


if __name__ == "__main__":
    unittest.main(verbosity=2)
