"""仅用临时目录与桩，既不加载模型也不触碰真实训练进程。"""
import json
import sys
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock

source = sys.stdin.read()


class NodeRunner(unittest.TestCase):
    def setUp(self):
        self.job = Path.cwd() / self._testMethodName
        self.job.mkdir()
        self.lines = []
        self.receipts = []
        self.scope = {"__name__": "test_isolated"}
        exec(compile(source, "voice_train.py", "exec"), self.scope)
        self.scope.update(signal=SimpleNamespace(SIGTERM=15, SIGKILL=9),
                          find_model_dir=lambda _: self.job,
                          ensure_repo=lambda _: self.job,
                          pip_ensure=lambda *args: None,
                          write_runner=lambda job, lines: self.lines.extend(lines),
                          proc_alive=lambda _: None, emit=self.receipts.append,
                          fail=lambda msg: (_ for _ in ()).throw(RuntimeError(msg)))
        self.rows = [{"audio": "clips/0000.wav", "text": "测试"}]

    def test_vox_paths(self):
        self.scope["train_voxcpm"](self.job, {}, self.rows, 16)
        record = json.loads((self.job / "train.jsonl").read_text(encoding="utf-8"))
        self.assertEqual(Path(record["audio"]), self.job / "clips/0000.wav")

    def test_omni_precision(self):
        cfg = self.job / "examples/config/train_config_finetune_lora.json"
        cfg.parent.mkdir(parents=True)
        cfg.write_text("{}")
        for major, precision in ((7, "fp16"), (8, "bf16")):
            sys.modules["torch"] = SimpleNamespace(cuda=SimpleNamespace(get_device_capability=lambda: (major, 5)))
            self.scope["train_omnivoice"](self.job, {}, self.rows, 16)
            self.assertIn("--mixed_precision " + precision, self.lines[-1])

    def test_epoch_order(self):
        base = self.job / "qwen_out"
        for suffix in ("10", "bad", "2"):
            (base / ("checkpoint-epoch-" + suffix)).mkdir(parents=True)
        self.assertEqual(self.scope["result_dir"](self.job, "qwen3tts", {}).name, "checkpoint-epoch-10")
        # 最新轮次尚未落盘完整权重时，prune_qwen_epochs 必须保护既有旧轮次目录不误删。
        self.scope["prune_qwen_epochs"](self.job)
        self.assertTrue((base / "checkpoint-epoch-2").is_dir())
        # 最新轮次具备完整主权重与配置后，再清理更早轮次并保留非数字目录。
        (base / "checkpoint-epoch-10" / "model.safetensors").write_bytes(b"weights")
        (base / "checkpoint-epoch-10" / "config.json").write_text("{}", encoding="utf-8")
        self.scope["prune_qwen_epochs"](self.job)
        self.assertTrue((base / "checkpoint-epoch-bad").is_dir())
        self.assertFalse((base / "checkpoint-epoch-2").exists())

    def test_stop_uncertain(self):
        (self.job / "stop_requested").write_text("{}")
        self.scope["stop_members"] = Mock(side_effect=RuntimeError("未核实"))
        self.scope["cmd_status"](self.job, {})
        self.assertEqual(self.receipts[-1]["ok"], False)
        self.assertIn("未核实", self.receipts[-1]["error"])

    def test_cleanup_uncertain(self):
        (self.job / "stop_requested").write_text('{"group":1}')
        self.scope["stop_members"] = Mock(side_effect=RuntimeError("未核实"))
        with self.assertRaises(RuntimeError):
            self.scope["cmd_cleanup"](self.job, {})
        self.assertTrue(self.job.exists())

    def test_drive_paths(self):
        for label in (".", "..", " . "):
            with self.assertRaises(ValueError):
                self.scope["drive_folder_name"](label)
        self.assertEqual(self.scope["drive_folder_name"]("合法录音"), "合法录音")


unittest.main()
