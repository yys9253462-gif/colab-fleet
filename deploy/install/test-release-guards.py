"""离线回归测试：覆盖 E-12（无 .git 源码树反向差集拦截）、15-F-12（Go buildinfo 标签、版本边界、LF/BOM）及 15-F-07（编排与 Caddy 示例）。"""

from contextlib import redirect_stderr, redirect_stdout
import importlib.util
import io
from pathlib import Path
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
                      mod_path=vr.EXPECTED_MODULE, tags="with_quic,with_utls", extra_build=()):
    lines = [f"path\t{main_path}", f"mod\t{mod_path}\t(devel)\t", "build\t-buildmode=exe"]
    if tags is not None:
        lines.append(f"build\t-tags={tags}")
    for item in extra_build:
        lines.append(f"build\t{item}")
    mod_blob = vr.MODINFO_START + ("\n".join(lines) + "\n").encode("utf-8") + vr.MODINFO_END
    ver_blob = go_version.encode("ascii")
    header = vr.BUILDINFO_MAGIC + bytes([8, 2]) + bytes(16)
    return header + encode_uvarint(len(ver_blob)) + ver_blob + encode_uvarint(len(mod_blob)) + mod_blob


def make_binary(name, version, *, buildinfo=None, extra_body=None, real_sections=True):
    if name.endswith(".exe"):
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
        machine = 62 if name == vr.AMD64 else 183
        head = bytearray(64)
        head[:6] = b"\x7fELF\x02\x01"
        head[18:20] = machine.to_bytes(2, "little")
        if real_sections:
            head[56:58] = (1).to_bytes(2, "little")
        head = bytes(head)
    body = extra_body if extra_body is not None else (b"\0v" + version.encode("ascii") + b"\0")
    bi = buildinfo if buildinfo is not None else make_go_buildinfo()
    return head + name.encode("ascii") + body + bi


def build_synthetic_release(folder, version, *, binary_overrides=None, script_overrides=None):
    folder.mkdir(parents=True, exist_ok=True)
    files = {
        "README.md": b"demo\n",
        "go.mod": b"module github.com/yys9253462-gif/colab-nexus-v2\n",
        "go.sum": b"",
        "cmd/colab-nexus/main.go": b"package main\n",
        "web/package.json": b"{}\n",
        "deploy/windows/start.cmd": b"cmd\r\n",
        "deploy/windows/使用说明.txt": b"help\n",
        "LICENSE": b"license\n",
        "install.sh": b"#!/usr/bin/env bash\necho ok\n",
        "i": b"#!/usr/bin/env bash\necho short\n",
        "internal/infra/db/migrations/0001_init.sql": b"select 1;\n",
        vr.NOTICES: b"notices\n",
    }
    if script_overrides:
        files.update(script_overrides)
    overrides = binary_overrides or {}
    for name in vr.BINARIES:
        files[name] = overrides.get(name, make_binary(name, version))
    for name in (vr.ASSETS & files.keys()):
        (folder / name).write_bytes(files[name])
    with zipfile.ZipFile(folder / vr.SOURCE, "w") as archive:
        archive.comment = b"a" * 40
        for name, content in files.items():
            if name in vr.BINARIES or name == vr.NOTICES:
                continue
            archive.writestr(f"colab-fleet-{version}/{name}", content)
    with zipfile.ZipFile(folder / vr.DESKTOP, "w") as archive:
        for arc_name, src_key in vr.WINDOWS_MEMBERS.items():
            archive.writestr(arc_name, files[src_key])
    with zipfile.ZipFile(folder / vr.THIRD, "w") as archive:
        archive.writestr(vr.NOTICES, files[vr.NOTICES])
        for item in ("go-modules/example.zip", "go-toolchain/LICENSE", "npm/example/package.json"):
            archive.writestr(item, b"demo")
    (folder / vr.SUMS).write_text(
        "".join(f"{vr.sha256(folder / name)}  {name}\n" for name in sorted(vr.ASSETS)),
        encoding="utf-8",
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
            ("short-crlf", {"i": b"#!/usr/bin/env bash\r\necho ok\r\n"}, "CR/CRLF"),
            ("short-bom", {"i": b"\xef\xbb\xbf#!/usr/bin/env bash\necho ok\n"}, "BOM"),
        ]
        for label, overrides, expected in cases:
            with self.subTest(label=label):
                folder = self.root / label
                build_synthetic_release(folder, "2.2.29", script_overrides=overrides)
                with self.assertRaisesRegex(ValueError, expected):
                    vr.verify(folder, "v2.2.29")


class ComposeAndCaddyGuards(unittest.TestCase):
    def test_scaled_compose_and_gateway_caddyfile_bridge_alignment(self):
        compose = (REPO_ROOT / "deploy/docker-compose.scaled.yml").read_text(encoding="utf-8")
        self.assertIn('NEXUS_FRONT_PROXY: "${NEXUS_FRONT_PROXY:-172.28.0.1/32}"', compose)
        self.assertIn('subnet: "${NEXUS_BRIDGE_SUBNET:-172.28.0.0/24}"', compose)
        self.assertIn('gateway: "${NEXUS_BRIDGE_GATEWAY:-172.28.0.1}"', compose)
        self.assertNotIn('NEXUS_FRONT_PROXY:-127.0.0.1/32', compose)
        self.assertGreaterEqual(compose.count('COLAB_NEXUS_PUBLIC_BASE_URL:'), 2)
        self.assertIn("condition: service_healthy", compose.split("gateway-proxy:", 1)[1])

        gw_caddy = (REPO_ROOT / "deploy/gateway.Caddyfile").read_text(encoding="utf-8")
        self.assertIn("trusted_proxies static {$NEXUS_FRONT_PROXY:172.28.0.1/32}", gw_caddy)
        self.assertIn("header_up -X-Real-IP", gw_caddy)

    def test_caddyfile_example_header_hygiene_and_streaming_isolation(self):
        example = (REPO_ROOT / "deploy/Caddyfile.example").read_text(encoding="utf-8")
        self.assertNotIn("header_up X-Real-IP", example)
        self.assertNotIn("header_up X-Forwarded-Proto", example)
        self.assertGreaterEqual(example.count("header_up -X-Real-IP"), 2)
        streaming_block = example.split("handle @streaming", 1)[1].split("handle {", 1)[0]
        self.assertNotIn("encode ", streaming_block)
        self.assertIn("flush_interval -1", streaming_block)
        self.assertIn("encode zstd gzip", example.split("handle {", 1)[1])


if __name__ == "__main__":
    unittest.main(verbosity=2)
