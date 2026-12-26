"""只用合成 ZIP 和临时 SQLite，禁止执行测试包中的任何程序。"""

from contextlib import closing, redirect_stderr, redirect_stdout
import importlib.util
import io
import json
from pathlib import Path
import shutil
import sqlite3
import stat
import tempfile
import unittest
from unittest.mock import patch
import zipfile


spec = importlib.util.spec_from_file_location("verify_release", Path(__file__).with_name("verify-release.py"))
vr = importlib.util.module_from_spec(spec)
spec.loader.exec_module(vr)


CLOUD = "colab-nexus-v2-windows-wsl2-amd64.exe"
BINARIES = {vr.WIN, vr.AMD64, vr.ARM64}
ASSETS = BINARIES | {vr.DESKTOP, vr.SOURCE, vr.THIRD, vr.NOTICES, "LICENSE", "install.sh"}
WINDOWS_MEMBERS = {vr.WIN: vr.WIN, "使用说明.txt": "deploy/windows/使用说明.txt",
                   "LICENSE": "LICENSE", vr.NOTICES: vr.NOTICES}


def write_manifest(folder, *, legacy=False):
    assets = ASSETS | {CLOUD} if legacy else ASSETS
    manifest_text = "".join(f"{vr.sha256(folder / name)}  {name}\n" for name in sorted(assets))
    (folder / vr.SUMS).write_bytes(manifest_text.encode("utf-8"))
    return vr.sha256(folder / vr.SUMS)


def release(folder, version, schema=1, *, legacy=False, subsystem=2):
    folder.mkdir()
    files = {"README.md": b"demo", "go.mod": b"module example", "go.sum": b"",
             "cmd/colab-nexus/main.go": b"package main",
             "web/package.json": json.dumps({"version": version}).encode("utf-8"),
             "deploy/windows/start.cmd": b"cmd", "deploy/windows/使用说明.txt": b"help",
             "LICENSE": b"license", "install.sh": b"script", vr.NOTICES: b"notices"}
    for i in range(1, schema + 1):
        files[f"internal/infra/db/migrations/{i:04d}_sample.sql"] = b"select 1;"
    binaries = BINARIES | {CLOUD} if legacy else BINARIES
    windows_members = dict(WINDOWS_MEMBERS)
    if legacy:
        windows_members.update({"安装或打开 Colab 云卡.exe": CLOUD, "启动星穹算力台.cmd": "deploy/windows/start.cmd"})
    for name in binaries:
        if name.endswith(".exe"):
            # PE32+ 可选头的 Subsystem 字段，2 为图形程序，3 为控制台程序。
            head = bytearray(64 + 24 + 240)
            head[:2] = b"MZ"
            head[60:64] = (64).to_bytes(4, "little")
            head[64:70] = b"PE\0\0\x64\x86"
            head[64 + 20:64 + 22] = (240).to_bytes(2, "little")
            head[64 + 24:64 + 26] = (0x20b).to_bytes(2, "little")
            kind = 3 if legacy and name == vr.WIN else subsystem
            head[64 + 24 + 68:64 + 24 + 70] = kind.to_bytes(2, "little")
            head = bytes(head)
        else:
            machine = 62 if name == vr.AMD64 else 183
            head = b"\x7fELF\x02\x01" + bytes(12) + machine.to_bytes(2, "little")
        files[name] = head + name.encode() + b"\0v" + version.encode() + b"\0"
    for name in (ASSETS | binaries).intersection(files):
        (folder / name).write_bytes(files[name])
    with zipfile.ZipFile(folder / vr.SOURCE, "w") as archive:
        archive.comment = b"1" * 40
        for name in files.keys() - binaries - {vr.NOTICES}:
            zi = zipfile.ZipInfo("colab-fleet-" + version + "/" + name)
            perm = 0o755 if name in vr.ENTRY_SHELL_SCRIPTS else 0o644
            zi.external_attr = (stat.S_IFREG | perm) << 16
            archive.writestr(zi, files[name])
    with zipfile.ZipFile(folder / vr.DESKTOP, "w") as archive:
        for name, source in windows_members.items():
            archive.writestr(name, files[source])
    with zipfile.ZipFile(folder / vr.THIRD, "w") as archive:
        archive.writestr(vr.NOTICES, files[vr.NOTICES])
        for name in ("go-modules/example.zip", "go-toolchain/LICENSE", "npm/example/package.json"):
            archive.writestr(name, b"demo")
    return write_manifest(folder, legacy=legacy)


class Verification(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        self.folder = self.root / "发行 测试"
        self.version = "2.0.1"
        self.pin = release(self.folder, self.version, 2)
        self.args = [str(self.folder), "--version", "v" + self.version]
        self.enterContext(redirect_stdout(io.StringIO()))
        self.enterContext(redirect_stderr(io.StringIO()))
        self.enterContext(patch.object(vr.subprocess, "Popen", side_effect=AssertionError("禁止执行测试包")))

    def test_linker_version_after_binary_data(self):
        # 链接器写入的带 v 版本串紧接上一只读常量，不保证起始位置前有空字节。
        binary = self.folder / vr.AMD64
        marker = b"\0v" + self.version.encode() + b"\0"
        template = binary.read_bytes()
        for prefix in (b"\0\0\x60?", b"\0\0\xa0D", b"\xbb\0\0\xc0"):
            with self.subTest(prefix=prefix):
                binary.write_bytes(template.replace(marker, prefix + marker[1:]))
                write_manifest(self.folder)
                vr.main(self.args)
        for wrong in (b"v12.0.1\0", b"v2.0.10\0", b"v2.0.1-dev\0", b"2.0.1x\0"):
            with self.subTest(wrong=wrong):
                binary.write_bytes(template.replace(marker, wrong))
                write_manifest(self.folder)
                with self.assertRaisesRegex(ValueError, "内嵌版本"):
                    vr.main(self.args)

    def test_static_comparison_never_starts_program(self):
        second = self.root / "compare"
        shutil.copytree(self.folder, second)
        vr.main(self.args + ["--compare", str(second), "--sha256", self.pin])
        with self.assertRaisesRegex(ValueError, "相同"):
            vr.main(self.args + ["--compare", str(self.folder)])
        (second / vr.ARM64).write_bytes(b"changed")
        with self.assertRaisesRegex(ValueError, "SHA-256"):
            vr.main(self.args + ["--compare", str(second)])

    def test_smoke_requires_explicit_independent_trust(self):
        with self.assertRaises(SystemExit):
            vr.main(self.args + ["--smoke"])
        with self.assertRaises(SystemExit):
            vr.main(self.args + ["--smoke", "--sha256", self.pin, "--previous", str(self.folder)])
        with self.assertRaisesRegex(ValueError, "受信"):
            vr.main(self.args + ["--smoke", "--sha256", "0" * 64])

    def test_manifest_additions_and_duplicates(self):
        extra = self.folder / "unlisted"
        extra.write_text("demo")
        with self.assertRaisesRegex(ValueError, "10"):
            vr.main(self.args)
        extra.unlink()
        manifest = self.folder / vr.SUMS
        manifest.write_bytes(manifest.read_bytes() * 2)
        with self.assertRaisesRegex(ValueError, "重复"):
            vr.main(self.args)

    def test_single_gui_release(self):
        self.assertEqual(len(list(self.folder.iterdir())), 10)
        vr.main(self.args + ["--sha256", self.pin])

    def test_no_extra_windows_entry_points(self):
        for extra in ("安装或打开 Colab 云卡.exe", "启动星穹算力台.cmd"):
            with self.subTest(extra=extra), tempfile.TemporaryDirectory() as path:
                folder = Path(path) / "release"
                release(folder, "2.2.12")
                with zipfile.ZipFile(folder / vr.DESKTOP, "a") as archive:
                    archive.writestr(extra, b"unexpected")
                write_manifest(folder)
                with self.assertRaisesRegex(ValueError, "Windows ZIP"):
                    vr.verify(folder, "2.2.12")

    def test_reject_console_subsystem(self):
        folder = self.root / "console"
        release(folder, "2.2.12", subsystem=3)
        with self.assertRaisesRegex(ValueError, "图形"):
            vr.verify(folder, "2.2.12")

    def test_mismatched_desktop_executable_with_valid_new_manifest(self):
        with (self.folder / vr.WIN).open("ab") as file:
            file.write(b"changed")
        write_manifest(self.folder)
        with self.assertRaisesRegex(ValueError, "Windows ZIP"):
            vr.main(self.args)

    def test_only_previous_accepts_legacy_format(self):
        folder = self.root / "old"
        release(folder, "2.2.11", legacy=True)
        with self.assertRaisesRegex(ValueError, "10"):
            vr.verify(folder, "2.2.11")
        (folder / CLOUD).write_bytes((folder / vr.WIN).read_bytes())
        old_pin = write_manifest(folder, legacy=True)
        candidate = self.root / "candidate"
        pin = release(candidate, "2.2.12", 2)
        with self.assertRaisesRegex(ValueError, "Windows ZIP"):
            vr.main([str(candidate), "--version", "2.2.12", "--smoke",
                     "--sha256", pin, "--previous", str(folder),
                     "--previous-version", "2.2.11", "--previous-sha256", old_pin])

    def test_one_launcher_upgrade_and_format_boundary(self):
        candidate = self.root / "candidate"
        pin = release(candidate, "2.2.13", 2)
        for version, legacy, valid in (("2.2.11", True, True), ("2.2.12", False, True),
                                       ("2.2.12", True, False), ("2.2.11", False, False)):
            with self.subTest(version=version, legacy=legacy), patch.object(vr, "rehearse") as launch:
                old = self.root / (version + str(legacy))
                old_pin = release(old, version, legacy=legacy)
                args = [str(candidate), "--version", "2.2.13", "--smoke", "--sha256", pin,
                        "--previous", str(old), "--previous-version", version, "--previous-sha256", old_pin]
                if valid:
                    vr.main(args)
                    launch.assert_called_once()
                else:
                    with self.assertRaisesRegex(ValueError, "附件"):
                        vr.main(args)
                    launch.assert_not_called()

    def test_zip_rejects_unsafe_paths(self):
        with zipfile.ZipFile(self.folder / vr.SOURCE, "a") as archive:
            archive.writestr("../file", b"no")
        write_manifest(self.folder)
        with self.assertRaisesRegex(ValueError, "不安全"):
            vr.main(self.args)
        self.assertFalse((self.root / "file").exists())

    def test_source_scope_and_commit(self):
        with self.assertRaisesRegex(ValueError, "提交"):
            vr.main(self.args + ["--commit", "0" * 40])
        with zipfile.ZipFile(self.folder / vr.SOURCE, "a") as archive:
            archive.writestr("colab-fleet-2.0.1/docs/private.md", b"demo")
        write_manifest(self.folder)
        with self.assertRaisesRegex(ValueError, "公开范围"):
            vr.main(self.args)

    def test_source_and_binary_version(self):
        with self.assertRaisesRegex(ValueError, "目录与版本"):
            vr.verify(self.folder, "2.0.2")
        binary = self.folder / vr.AMD64
        binary.write_bytes(binary.read_bytes().replace(b"v2.0.1", b"v2.0.10"))
        write_manifest(self.folder)
        with self.assertRaisesRegex(ValueError, "版本标记"):
            vr.main(self.args)

    def test_architecture_swap(self):
        (self.folder / vr.ARM64).write_bytes((self.folder / vr.AMD64).read_bytes())
        write_manifest(self.folder)
        with self.assertRaisesRegex(ValueError, "架构"):
            vr.main(self.args)

    def test_staged_program_is_hashed_again(self):
        candidate = vr.verify(self.folder, self.version, trusted=self.pin)
        (self.folder / vr.WIN).write_bytes(b"changed")
        with patch.object(vr, "local_binary", return_value=vr.WIN), self.assertRaisesRegex(ValueError, "临时程序"):
            vr.rehearse(candidate, None)

    def test_child_does_not_inherit_configuration(self):
        with patch.dict(vr.os.environ, {"COLAB_NEXUS_DATABASE_URL": "invalid", "COLAB_NEXUS_MODE": "live",
                                        "COLAB_NEXUS_DB_PATH": "outside", "PYTHONPATH": "outside"}):
            env = vr.isolated_env(self.root, self.root / "data")
        self.assertEqual(env["COLAB_NEXUS_MODE"], "simulation")
        self.assertNotIn("COLAB_NEXUS_DATABASE_URL", env)
        self.assertNotIn("PYTHONPATH", env)
        self.assertEqual(Path(env["COLAB_NEXUS_DB_PATH"]), self.root / "data" / "nexus_v2.db")

    def test_upgrade_uses_original_and_always_restores_snapshot(self):
        old = self.root / "previous"
        old_pin = release(old, "2.0.0", legacy=True)
        args = self.args + ["--smoke", "--sha256", self.pin, "--previous", str(old),
                            "--previous-version", "2.0.0", "--previous-sha256", old_pin]
        with self.assertRaisesRegex(ValueError, "受信"):
            vr.main(args[:-1] + ["0" * 64])
        for fail in (False, True):
            stages = []
            roots = []

            def simulate(record, root, data, stage):
                stages.append(stage)
                roots.append(root)
                data.mkdir(exist_ok=True)
                path = data / "nexus_v2.db"
                with closing(sqlite3.connect(path)) as db:
                    if stage == "baseline":
                        db.execute("CREATE TABLE goose_db_version(version_id INTEGER, is_applied INTEGER)")
                        db.execute("INSERT INTO goose_db_version VALUES(1,1)")
                    elif stage == "candidate":
                        vr.verify_marker(path)
                        db.execute("INSERT INTO goose_db_version VALUES(2,1)")
                    db.commit()
                    vr.check_db(db, record.schema)
                    if stage == "candidate" and fail:
                        raise ValueError("模拟升级失败")
                return path

            with self.subTest(fail=fail), patch.object(vr, "start", side_effect=simulate):
                if fail:
                    with self.assertRaisesRegex(ValueError, "模拟升级失败"):
                        vr.main(args)
                else:
                    vr.main(args)
                self.assertEqual(stages, ["baseline", "candidate", "rollback"])
                self.assertTrue(all(not root.exists() for root in roots))

    def test_s62_manifest_rejects_bom_and_crlf(self):
        base = (self.folder / vr.SUMS).read_bytes()
        (self.folder / vr.SUMS).write_bytes(b"\xef\xbb\xbf" + base)
        with self.assertRaisesRegex(ValueError, "BOM"):
            vr.main(self.args)
        (self.folder / vr.SUMS).write_bytes(base.replace(b"\n", b"\r\n"))
        with self.assertRaisesRegex(ValueError, "CRLF|换行"):
            vr.main(self.args)

    def test_s62_zip_rejects_reserved_names_trailing_dot_dir_and_ctrl(self):
        cases = [
            ("reserved-con", "colab-fleet-2.0.1/scripts/CON.txt"),
            ("reserved-nul", "colab-fleet-2.0.1/scripts/nul.py"),
            ("trailing-dot-dir", "colab-fleet-2.0.1/scripts/dir./a.txt"),
            ("trailing-space-dir", "colab-fleet-2.0.1/scripts/dir /a.txt"),
            ("ctrl-char", "colab-fleet-2.0.1/scripts/bad\x01.txt"),
        ]
        for label, bad_entry in cases:
            with self.subTest(label=label):
                folder = self.root / label
                release(folder, self.version, 2)
                with zipfile.ZipFile(folder / vr.SOURCE, "a") as archive:
                    archive.writestr(bad_entry, b"demo\n")
                write_manifest(folder)
                with self.assertRaisesRegex(ValueError, "不安全|保留|控制字符|不合法"):
                    vr.verify(folder, self.version)

    def test_s62_all_ps1_require_bom_and_crlf(self):
        cases = [
            ("noncore-no-bom", b"# no bom\r\n", "UTF-8 BOM"),
            ("noncore-lf-only", b"\xef\xbb\xbf# lf only\n", "CRLF"),
        ]
        for label, payload, expected in cases:
            with self.subTest(label=label):
                folder = self.root / label
                release(folder, self.version, 2)
                with zipfile.ZipFile(folder / vr.SOURCE, "a") as archive:
                    archive.writestr(f"colab-fleet-{self.version}/deploy/windows/test-wsl2-window.ps1", payload)
                write_manifest(folder)
                with self.assertRaisesRegex(ValueError, expected):
                    vr.verify(folder, self.version)

    def test_cl64_unquote_build_value_and_previous_trimpath_compat(self):
        # B10-P2-8：准确还原 \t/\n/\xHH 转义，不对历史基线（previous=True）早期未开启 -trimpath 的产物误报。
        self.assertEqual(vr._unquote_build_value(r'"a\tb\nc\"d\\e"'), 'a\tb\nc"d\\e')
        self.assertEqual(vr._unquote_build_value(r'"\x41\t\u4e2d"'), "A\t中")

        def synth_buildinfo(lines):
            def encode_uvarint(val):
                out = bytearray()
                while val >= 0x80:
                    out.append((val & 0x7F) | 0x80)
                    val >>= 7
                out.append(val)
                return bytes(out)

            go_ver = b"go1.27.1"
            mod_text = ("\n".join(lines) + "\n").encode("utf-8")
            mod_blob = vr.MODINFO_START + mod_text + vr.MODINFO_END
            header = bytearray(32)
            header[:len(vr.BUILDINFO_MAGIC)] = vr.BUILDINFO_MAGIC
            header[14] = 8
            header[15] = 2
            return bytes(header) + encode_uvarint(len(go_ver)) + go_ver + encode_uvarint(len(mod_blob)) + mod_blob

        legacy_data = synth_buildinfo([
            f"path\t{vr.EXPECTED_MODULE}/cmd/colab-nexus",
            f"mod\t{vr.EXPECTED_MODULE}",
            "build\t-tags=with_quic,with_utls",
            "build\tCGO_ENABLED=0",
            "build\tGOOS=linux",
            "build\tGOARCH=amd64",
            f"build\t-ldflags=\"-s -w -X {vr.EXPECTED_VERSION_SYMBOL}=v2.1.0\"",
        ])
        # previous=True 兼容早期无 -trimpath 产物，而当前候选 previous=False 仍必须强制拦截。
        vr.check_go_buildinfo(vr.AMD64, legacy_data, "2.1.0", previous=True)
        with self.assertRaisesRegex(ValueError, "trimpath"):
            vr.check_go_buildinfo(vr.AMD64, legacy_data, "2.1.0", previous=False)

    def test_s84_bug03_verify_release_rescans_source_archive_for_secrets(self):
        secret_cases = (
            ("tail-bypass-sk-nexus", b"k = 'sk-nexus-" + b"AbCdEf1234567890GhIjKlMn_12'\n"),
            ("google-oauth-secret", b"s = 'GOCSPX-" + b"9kL2mN4pQ6rS8tU0vW2xY4zA6bC8'\n"),
            ("pg-dsn-with-pass", b"url = 'postgres://" + b"nexus:RealPass9876@db.prod:5432/app'\n"),
            (
                "encrypted-privkey",
                b"-----BEGIN " + b"ENCRYPTED PRIVATE KEY-----\n" + (b"M" * 68 + b"\n") * 2 + b"-----END " + b"ENCRYPTED PRIVATE KEY-----\n",
            ),
        )
        for label, payload in secret_cases:
            with self.subTest(label=label):
                folder = self.root / ("s84-secret-" + label)
                release(folder, self.version, 2)
                with zipfile.ZipFile(folder / vr.SOURCE, "a") as archive:
                    zi = zipfile.ZipInfo(f"colab-fleet-{self.version}/scripts/leaked.py")
                    zi.external_attr = (stat.S_IFREG | 0o644) << 16
                    archive.writestr(zi, payload)
                write_manifest(folder)
                with self.assertRaisesRegex(ValueError, "敏感|凭据|私钥"):
                    vr.verify(folder, self.version)


if __name__ == "__main__":
    unittest.main(verbosity=2)
