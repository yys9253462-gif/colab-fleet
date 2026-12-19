"""在隔离数据目录中检查 Windows 发行版的首次启动。参数为已内嵌前端的 EXE 路径。"""
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import unittest
from urllib.request import ProxyHandler, build_opener

OPENER = build_opener(ProxyHandler({}))


BINARY = Path(sys.argv.pop(1)).resolve()
LAUNCHER = Path(__file__).with_name("start.cmd")


class WindowsFirstInstallTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix="星穹 首装 ")
        self.addCleanup(temp.cleanup)
        self.folder = Path(temp.name)
        self.data = self.folder / "用户数据"
        self.env = {k: v for k, v in os.environ.items() if not k.upper().startswith("COLAB_NEXUS_")}
        self.env["COLAB_NEXUS_DATA_DIR"] = str(self.data)

    def start(self):
        process = subprocess.Popen([str(BINARY), "desktop", "--no-browser"], cwd=self.folder,
                                   env=self.env, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                                   stderr=subprocess.PIPE)
        def stop():
            if process.poll() is None:
                process.terminate()
            process.wait(timeout=10)
            process.stderr.close()
        self.addCleanup(stop)
        return process

    def health(self, process):
        until = time.monotonic() + 15
        while time.monotonic() < until:
            if process.poll() is not None:
                self.fail(f"桌面服务提前退出（退出码 {process.returncode}）")
            try:
                port = int((self.data / "desktop.port").read_text("ascii"))
                with OPENER.open(f"http://127.0.0.1:{port}/api/health", timeout=1) as reply:
                    return json.load(reply), port
            except (OSError, ValueError):
                time.sleep(0.08)
        self.fail("等待桌面服务就绪超时")

    def test_fresh_desktop_is_live_and_recovers_from_occupied_port(self):
        with socket.socket() as occupied:
            occupied.bind(("127.0.0.1", 0))
            occupied.listen()
            preferred = occupied.getsockname()[1]
            self.env["COLAB_NEXUS_PORT"] = str(preferred)
            process = self.start()
            health, actual = self.health(process)
        self.assertEqual(health["mode"], "live")
        self.assertNotEqual(preferred, actual)

    def test_fresh_desktop_rejects_inherited_simulation(self):
        self.env["COLAB_NEXUS_MODE"] = "simulation"
        process = self.start()
        until = time.monotonic() + 8
        while process.poll() is None and time.monotonic() < until:
            self.assertFalse((self.data / "nexus_v2.db").exists(), "新装桌面用旧环境变量创建了演练库")
            time.sleep(0.06)
        self.assertIsNotNone(process.poll(), "桌面版没有提示如何纠正演练环境变量")
        self.assertNotEqual(process.returncode, 0)
        self.assertIn("COLAB_NEXUS_MODE", process.stderr.read().decode("utf-8"))
        self.assertFalse((self.data / "nexus_v2.db").exists())

    def test_existing_desktop_keeps_explicit_mode(self):
        process = self.start()
        self.assertEqual(self.health(process)[0]["mode"], "live")
        process.terminate()
        process.wait(timeout=10)
        self.env["COLAB_NEXUS_MODE"] = "simulation"
        self.assertEqual(self.health(self.start())[0]["mode"], "simulation")

    def test_incomplete_zip_explains_how_to_extract(self):
        launcher = self.folder / "start.cmd"
        shutil.copyfile(LAUNCHER, launcher)
        result = subprocess.run(["cmd.exe", "/d", "/c", "start.cmd"], cwd=self.folder, env=self.env,
                                stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                                timeout=8)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("全部解压", result.stdout.decode("utf-8", errors="replace"))


if __name__ == "__main__":
    unittest.main()
