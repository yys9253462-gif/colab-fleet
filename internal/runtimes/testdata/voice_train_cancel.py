"""用隔离目录与本机短进程核对显式停止及历史退出码。"""
import json
import errno
import os
import signal
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch


ASSETS = Path(__file__).resolve().parents[1] / "assets"
scope = {"__name__": "voice_train_fixture"}
for name in ("voice_train_core.py", "voice_train.py"):
    exec(compile((ASSETS / name).read_text(encoding="utf-8"), name, "exec"), scope)


class TrainingCancelReceipt(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.job = Path(work.name)
        (self.job / "train_meta.json").write_text(json.dumps({"model": "voxcpm2", "steps": 100}))
        self.receipts = []
        scope["emit"] = self.receipts.append

    def test_legacy_prep_observation(self):
        proc = self.job / "proc"
        entry = proc / "101"
        entry.mkdir(parents=True)
        cmd = entry / "cmdline"
        cmd.write_bytes(b"python\0voice_train.py\0prep\0"+os.fsencode(self.job)+b"\0")
        check = scope["legacy_prep_idle"]
        self.assertFalse(check(self.job, proc))
        cmd.write_bytes(b"unrelated\0")
        self.assertTrue(check(self.job, proc))
        marker = self.job / ".prep-legacy.json"
        marker.write_text("{}")
        with patch.dict(scope, {"stop_members": lambda ticket: {"102":1}}):
            self.assertFalse(check(self.job, proc))
        self.assertTrue(marker.exists())

    def status(self):
        scope["cmd_status"](self.job, {})
        return self.receipts[-1]["state"]

    @unittest.skipUnless(sys.platform.startswith("linux"), "训练节点使用 Linux 进程组")
    def test_explicit_stop_survives_lost_receipt(self):
        child = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(20)", str(self.job / "runner.sh"), "nexus_train_job"],
                                 start_new_session=True)
        self.addCleanup(child.wait, 3)
        self.addCleanup(child.kill)
        (self.job / "train.pid").write_text(str(child.pid))
        self.assertEqual(self.status(), "running")
        scope["cmd_cancel"](self.job, {})
        self.assertEqual(child.wait(timeout=3), -signal.SIGTERM)
        self.assertEqual(self.status(), "cancelled")
        scope["cmd_cancel"](self.job, {})
        self.assertEqual(self.status(), "cancelled")

    @unittest.skipUnless(sys.platform.startswith("linux"), "训练节点使用 Linux 进程组")
    def test_stop_waits_for_workers_after_runner_exits(self):
        worker = self.job / "worker.py"
        worker.write_text("import os, signal, time\nfrom pathlib import Path\n"
                          "signal.signal(signal.SIGTERM, signal.SIG_IGN)\n"
                          "Path(__file__).with_suffix('.pid').write_text(str(os.getpid()))\ntime.sleep(10)\n")
        def spawn(*args, **kwargs):
            runner = subprocess.Popen(*args, **kwargs)
            self.addCleanup(runner.wait, 3)
            self.addCleanup(runner.kill)
            return runner
        scope["subprocess"] = SimpleNamespace(Popen=spawn, DEVNULL=subprocess.DEVNULL)
        self.addCleanup(scope.update, {"subprocess": subprocess})
        scope["write_runner"](self.job, [f'"{sys.executable}" "{worker}"'])
        for _ in range(100):
            if worker.with_suffix(".pid").exists():
                break
            time.sleep(0.02)
        pid = int(worker.with_suffix(".pid").read_text())
        def alive():
            stat = Path(f"/proc/{pid}/stat")
            return stat.exists() and stat.read_text().rsplit(")", 1)[1].split()[0] != "Z"
        def cleanup():
            if alive():
                import os
                os.kill(pid, signal.SIGKILL)
        self.addCleanup(cleanup)
        # 使用相同的 TERM/KILL 和 /proc 验证，加快隔离用例中的等待间隔。
        scope["time"] = SimpleNamespace(sleep=lambda _: time.sleep(0.015), time=time.time)
        self.addCleanup(scope.update, {"time": time})
        scope["cmd_cancel"](self.job, {})
        self.assertFalse(alive(), "面板收到停止回执时训练子进程仍在运行")
        self.assertEqual(self.status(), "cancelled")

    @unittest.skipUnless(sys.platform.startswith("linux"), "训练节点使用 Linux 进程组")
    def test_reused_runner_pid_does_not_touch_another_job(self):
        other = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(10)",
                                  str(self.job / "other" / "runner.sh"), "nexus_train_job"],
                                 start_new_session=True)
        self.addCleanup(other.wait, 3)
        self.addCleanup(other.kill)
        (self.job / "train.pid").write_text(str(other.pid))
        self.assertEqual(self.status(), "failed")
        scope["cmd_cancel"](self.job, {})
        self.assertFalse(self.receipts[-1]["stopped"])
        self.assertIsNone(other.poll())

    @unittest.skipUnless(sys.platform.startswith("linux"), "训练节点使用 Linux 进程组")
    def test_legacy_kernel_can_stop_owned_process(self):
        with patch.object(os, "pidfd_open", side_effect=OSError(errno.ENOSYS, "无 pidfd 系统调用"), create=True):
            self.test_explicit_stop_survives_lost_receipt()

    def test_late_cancel_preserves_finished_weights(self):
        weights = self.job / "ckpt/latest/lora_weights.safetensors"
        weights.parent.mkdir(parents=True)
        weights.write_bytes(b"weight")
        (self.job / "exit_code").write_text("0")
        self.assertEqual(self.status(), "done")
        scope["cmd_cancel"](self.job, {})
        self.assertEqual(self.status(), "done")

    def test_unmarked_exit_143_remains_a_failure(self):
        (self.job / "exit_code").write_text("143")
        self.assertEqual(self.status(), "failed")
        scope["cmd_cancel"](self.job, {})
        self.assertEqual(self.status(), "failed")


if __name__ == "__main__":
    unittest.main()
