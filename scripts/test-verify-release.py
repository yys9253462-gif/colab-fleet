"""只用合成 ZIP 和临时 SQLite，禁止执行测试包中的任何程序。"""

from contextlib import closing, redirect_stderr, redirect_stdout
import importlib.util
import io
from pathlib import Path
import shutil
import sqlite3
import tempfile
import unittest
from unittest.mock import patch
import zipfile


spec = importlib.util.spec_from_file_location("verify_release", Path(__file__).with_name("verify-release.py"))
vr = importlib.util.module_from_spec(spec)
spec.loader.exec_module(vr)


def write_manifest(folder):
    (folder / vr.SUMS).write_text("".join(f"{vr.sha256(folder / name)}  {name}\n"
                                         for name in sorted(vr.ASSETS)), encoding="utf-8")
    return vr.sha256(folder / vr.SUMS)


def release(folder, version, schema=1):
    folder.mkdir()
    files = {"README.md": b"demo", "go.mod": b"module example", "go.sum": b"",
             "cmd/colab-nexus/main.go": b"package main", "web/package.json": b"{}",
             "deploy/windows/start.cmd": b"cmd", "deploy/windows/使用说明.txt": b"help",
             "LICENSE": b"license", "install.sh": b"script", vr.NOTICES: b"notices"}
    for i in range(1, schema + 1):
        files[f"internal/infra/db/migrations/{i:04d}_sample.sql"] = b"select 1;"
    for name in vr.BINARIES:
        if name.endswith(".exe"):
            head = b"MZ" + bytes(58) + (64).to_bytes(4, "little") + b"PE\0\0\x64\x86"
        else:
            machine = 62 if name == vr.AMD64 else 183
            head = b"\x7fELF\x02\x01" + bytes(12) + machine.to_bytes(2, "little")
        files[name] = head + name.encode() + b"\0v" + version.encode() + b"\0"
    for name in vr.ASSETS.intersection(files):
        (folder / name).write_bytes(files[name])
    with zipfile.ZipFile(folder / vr.SOURCE, "w") as archive:
        archive.comment = b"1" * 40
        for name in files.keys() - vr.BINARIES - {vr.NOTICES}:
            archive.writestr("colab-fleet-" + version + "/" + name, files[name])
    with zipfile.ZipFile(folder / vr.DESKTOP, "w") as archive:
        for name, source in vr.WINDOWS_MEMBERS.items():
            archive.writestr(name, files[source])
    with zipfile.ZipFile(folder / vr.THIRD, "w") as archive:
        archive.writestr(vr.NOTICES, files[vr.NOTICES])
        for name in ("go-modules/example.zip", "go-toolchain/LICENSE", "npm/example/package.json"):
            archive.writestr(name, b"demo")
    return write_manifest(folder)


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
        with self.assertRaisesRegex(ValueError, "11"):
            vr.main(self.args)
        extra.unlink()
        manifest = self.folder / vr.SUMS
        manifest.write_bytes(manifest.read_bytes() * 2)
        with self.assertRaisesRegex(ValueError, "重复"):
            vr.main(self.args)

    def test_mismatched_cloud_executable_with_valid_new_manifest(self):
        (self.folder / vr.CLOUD).write_bytes((self.folder / vr.WIN).read_bytes())
        write_manifest(self.folder)
        with self.assertRaisesRegex(ValueError, "Windows ZIP"):
            vr.main(self.args)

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
        old_pin = release(old, "2.0.0")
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


if __name__ == "__main__":
    unittest.main(verbosity=2)
