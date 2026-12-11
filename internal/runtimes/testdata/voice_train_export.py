"""复验三类语音训练导出只交付本次生成的文件，不访问网络或真实云盘。"""
import hashlib
import io
import json
import os
import struct
import tempfile
import unittest
import wave
from pathlib import Path
from unittest.mock import patch


ASSETS = Path(__file__).resolve().parents[1] / "assets"
scope = {"__name__": "voice_train_fixture"}
for source in ("voice_train_core.py", "voice_train.py"):
    exec(compile((ASSETS / source).read_text(encoding="utf-8"), source, "exec"), scope)

CHECKPOINTS = {
    "voxcpm2": "ckpt/latest",
    "omnivoice": "omni_out/checkpoint-1",
    "qwen3tts": "qwen_out/checkpoint-epoch-1",
}


def wav_bytes(container="RIFF"):
    buf = io.BytesIO()
    with wave.open(buf, "wb") as wav:
        wav.setparams((1, 2, 8000, 0, "NONE", ""))
        wav.writeframes(b"\x00\x00" * 32)  # 有效的静音不应被当作空响应。
    raw = buf.getvalue()
    if container == "RIFF":
        return raw
    if container == "stream":
        return b"RIFF" + b"\xff" * 4 + raw[8:40] + b"\xff" * 4 + raw[44:]
    audio = raw[44:]
    if container == "RIFX":
        fmt = struct.pack(">HHIIHH", 1, 1, 8000, 16000, 2, 16)
        body = b"WAVEfmt " + struct.pack(">I", len(fmt)) + fmt + b"data" + struct.pack(">I", len(audio)) + audio
        return b"RIFX" + struct.pack(">I", len(body)) + body
    # RF64 和 BW64 以 ds64 记录真实尺寸，32 位尺寸字段使用占位值。
    ds64 = struct.pack("<QQQI", len(raw) + 36 - 8, len(audio), len(audio) // 2, 0)
    return container.encode() + b"\xff" * 4 + b"WAVEds64" + struct.pack("<I", 28) + ds64 + raw[12:40] + b"\xff" * 4 + audio


class Response(io.BytesIO):
    def __init__(self, data=b"", declared_size=None):
        super().__init__(data)
        self.headers = {} if declared_size is None else {"Content-Length": str(declared_size)}


class InterruptedResponse(Response):
    def read(self, size=-1):
        if size < 0 or self.tell():
            raise OSError("模拟传输中断")
        return super().read(12)


class ExportReceipts(unittest.TestCase):
    def verify_export(self, model, response, expected_sample=None, voice_id="voice-fixture", publish_error=None):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            job = root / "job"
            checkpoint = job / CHECKPOINTS[model]
            checkpoint.mkdir(parents=True)
            (job / "train_meta.json").write_text(json.dumps({"model": model}), encoding="utf-8")
            weights = {name: name.encode() for name in scope["RESULT_FILES"][model]}
            for name, data in weights.items():
                (checkpoint / name).write_bytes(data)
            out = job / "out"
            out.mkdir()
            (out / "sample.wav").write_bytes(b"previous sample")
            (out / "notes.txt").write_text("keep", encoding="utf-8")
            drive = root / "simulated-drive"
            drive.mkdir()
            result = {}
            def local_path(value):
                return drive if value == "/content/drive/MyDrive" else Path(value)
            with patch.dict(scope, Path=local_path, LORA_CACHE=root / "voices", emit=result.update), \
                 patch("urllib.request.urlopen", side_effect=[response]) as call, \
                 patch("os.replace", wraps=os.replace, side_effect=publish_error):
                scope["cmd_export"](job, {"voice_id": voice_id, "drive_dir": "new-export"})
                self.assertEqual(call.call_count, int(bool(voice_id)))

            expected = dict(weights)
            if expected_sample is not None:
                expected["sample.wav"] = expected_sample
            self.assertEqual(set(result["files"]), set(expected))
            self.assertEqual(bool(result.get("sample_error")), bool(voice_id) and expected_sample is None)
            self.assertNotIn("drive_error", result)
            exported = drive / "星穹训练" / "new-export"
            self.assertEqual({p.name for p in exported.iterdir()}, set(expected) | {"说明.txt"})
            for name, data in expected.items():
                self.assertEqual((exported / name).read_bytes(), data)
                self.assertEqual(result["files"][name], {"size": len(data), "sha256": hashlib.sha256(data).hexdigest()})
            self.assertEqual((out / "sample.wav").read_bytes(), expected_sample if expected_sample is not None else b"previous sample")
            self.assertEqual((out / "notes.txt").read_text(encoding="utf-8"), "keep")
            self.assertEqual({p.name for p in out.iterdir()}, set(weights) | {"notes.txt", "sample.wav"})
            for name, data in weights.items():
                self.assertEqual((checkpoint / name).read_bytes(), data)

    def test_only_current_complete_sample_is_published(self):
        for model in CHECKPOINTS:
            for container in ("RIFF", "stream", "RIFX", "RF64", "BW64"):
                with self.subTest(model=model, container=container):
                    sample = wav_bytes(container)
                    self.verify_export(model, Response(sample, len(sample)), sample)

    def test_failed_or_skipped_sample_is_excluded(self):
        for model in CHECKPOINTS:
            for case in ("请求失败", "传输中断", "音频截断", "响应短于声明", "空响应", "200返回JSON",
                         "其他RIFF格式", "RIFX截断", "无法替换", "未请求试听"):
                with self.subTest(model=model, case=case):
                    response = {"请求失败": OSError("模拟服务失败"), "传输中断": InterruptedResponse(wav_bytes()),
                                "音频截断": Response(wav_bytes()[:-3]), "空响应": Response(),
                                "响应短于声明": Response(wav_bytes(), len(wav_bytes()) + 8),
                                "200返回JSON": Response(b'{"error":"synthetic failure"}'),
                                "其他RIFF格式": Response(b"RIFF\x04\x00\x00\x00AVI "),
                                "RIFX截断": Response(wav_bytes("RIFX")[:-3]),
                                "无法替换": Response(wav_bytes()), "未请求试听": None}[case]
                    error = OSError("模拟提交失败") if case == "无法替换" else None
                    self.verify_export(model, response, None, "" if case == "未请求试听" else "voice-fixture", error)


if __name__ == "__main__":
    unittest.main()
