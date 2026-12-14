"""离线执行渲染后的分词器预检与权重清单查询，所有文件均在测试工作目录中。"""
import contextlib
import hashlib
import io
import json
import os
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

OFFICIAL = "https://huggingface.co"
REPO = "OpenUncensored/Qwen4-35B-A3B-Uncensored"
REVISION = "0b86787a3396095bc19ab2746ac58040ee53cc01"
FILES = {"tokenizer.json", "tokenizer_config.json", "chat_template.jinja", "vocab.json", "merges.txt"}
SOURCES = json.load(sys.stdin)
TOKEN = "test-only"


class Tokenizer:
    is_fast = True
    chat_template = "template"

    def encode(self, text, **kwargs):
        return text.encode()

    def decode(self, encoded):
        return encoded.decode()

    def apply_chat_template(self, messages, **kwargs):
        return messages[0]["content"]


def http_error(status, host=OFFICIAL):
    exc = OSError("private details")
    exc.response = SimpleNamespace(status_code=status, url=host + "/api/models/" + REPO)
    return exc


class Preflight(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(dir=Path.cwd())
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.private = self.root / "private run"
        self.private.mkdir(mode=0o700)
        self.shared = self.root / "shared" / "tokenizer-compat"
        self.shared.mkdir(parents=True)
        self.log = self.private / "nexus_vllm_8000.log"
        self.log.touch()
        self.calls = []
        self.failure = None
        self.env = {
            "NEXUS_RUN_DIR": str(self.private), "NEXUS_VLLM_PORT": "8000",
            "NEXUS_CHECK_MODEL_ID": REPO, "NEXUS_HF_AUTH": "1", "HF_TOKEN": TOKEN,
        }
        self.hub = SimpleNamespace(snapshot_download=self.download, HfApi=self.api,
                                   constants=SimpleNamespace(ENDPOINT=OFFICIAL))
        self.transformers = SimpleNamespace(AutoTokenizer=SimpleNamespace(from_pretrained=self.load))
        for mock in (patch.dict(os.environ, self.env, clear=True),
                     patch.dict(sys.modules, huggingface_hub=self.hub, transformers=self.transformers)):
            mock.start()
            self.addCleanup(mock.stop)
        self.tokenizer, self.weights = {}, {}
        for key, ns in [("tokenizer", self.tokenizer), ("weights", self.weights)]:
            ns["__name__"] = "test"
            exec(compile(SOURCES[key], key, "exec"), ns)
        self.names = {"tokenizer-compat/" + name for name in FILES}
        self.assertEqual(set(self.tokenizer["FILES"]), self.names)
        for name in self.names:
            self.tokenizer["FILES"][name] = hashlib.sha256(name.encode()).hexdigest()

    def fill(self, root):
        for name in self.names:
            (root / name).parent.mkdir(parents=True, exist_ok=True)
            (root / name).write_bytes(name.encode())

    def record(self, token, endpoint):
        self.calls.append((token, endpoint))
        if self.failure and (token is False or self.failure == "always"):
            if self.failure == "always":
                raise http_error(429)
            raise self.failure

    def download(self, **opts):
        self.assertEqual((opts["repo_id"], opts["revision"]), (REPO, REVISION))
        self.assertEqual(set(opts["allow_patterns"]), self.names)
        if opts.get("local_files_only"):
            self.assertIs(opts["token"], False)
            return str(self.shared.parent)
        self.record(opts["token"], opts.get("endpoint"))
        dest = Path(opts["cache_dir"])
        self.assertIn(self.private, dest.parents)
        self.fill(dest)
        return str(dest)

    def api(self, token, endpoint=None):
        def info(model, **opts):
            self.assertEqual(model, REPO)
            self.record(token, endpoint)
            return SimpleNamespace(sha=None)
        return SimpleNamespace(model_info=info)

    def observe(self):
        # 模拟启动器已打开私有日志，只运行至获取清单。Windows 无 SIGALRM 和 O_NOFOLLOW。
        with patch.object(sys, "argv", ["-", str(os.getppid())]), \
             patch("signal.alarm", create=True), patch.object(os, "O_NOFOLLOW", 0, create=True), \
             patch.object(os, "O_NONBLOCK", 0, create=True), patch.object(os, "fstat", return_value=self.log.stat()):
            self.weights["main"]()

    def load(self, path, **opts):
        self.assertTrue(opts["local_files_only"])
        self.assertIs(opts["trust_remote_code"], False)
        self.check_folder(Path(path))
        return Tokenizer()

    def check_folder(self, folder):
        self.assertIn(self.private, folder.parents)
        self.assertFalse(folder.is_symlink())
        self.assertEqual({p.name for p in folder.iterdir()}, FILES)
        for name in self.names:
            item = folder / Path(name).name
            self.assertFalse(item.is_symlink())
            self.assertEqual(item.read_bytes(), name.encode())

    def test_shared_offline(self):
        """共享快照多出目录和文件也可离线使用，之后可独立复用副本。"""
        self.fill(self.shared.parent)
        note = self.shared / "note.txt"
        extra = self.shared / "extra" / "user.txt"
        extra.parent.mkdir()
        for path in (note, extra):
            path.write_bytes(b"keep")
        self.failure = OSError("offline")
        try:
            folder = self.tokenizer["prepare"]()
        finally:
            self.assertTrue(all(p.exists() and p.read_bytes() == b"keep" for p in (note, extra)),
                            "共享快照额外文件或目录被删除")
        self.check_folder(folder)
        self.assertEqual(self.calls, [])
        (self.shared / "tokenizer.json").write_bytes(b"corrupt")
        self.hub.snapshot_download = lambda **_: self.fail("专用目录完整时不再依赖共享快照")
        self.assertEqual(self.tokenizer["prepare"](), folder)
        self.check_folder(folder)

    def test_cold_load_repair(self):
        """首次下载、模板检查、专用副本受损与共享快照离线修复。"""
        output = io.StringIO()
        with contextlib.redirect_stdout(output):
            self.tokenizer["main"]()
        folder = Path(output.getvalue().strip())
        self.check_folder(folder)
        self.assertEqual([t for t, _ in self.calls], [False])
        self.fill(self.shared.parent)
        (folder / "vocab.json").write_bytes(b"corrupt")
        (folder / "unexpected.py").touch()
        self.failure = OSError("offline")
        self.check_folder(self.tokenizer["prepare"]())
        self.assertEqual(len(self.calls), 1)
        self.transformers.AutoTokenizer.from_pretrained = lambda *_a, **_k: None
        with self.assertRaisesRegex(SystemExit, "加载失败"):
            self.tokenizer["main"]()

    def test_corrupt(self):
        """不将校验失败的文件交给分词器，不泄漏下载异常。"""
        self.fill(self.shared.parent)
        (self.shared / "merges.txt").write_bytes(b"bad")
        self.hub.snapshot_download = lambda **_: str(self.shared.parent)
        with self.assertRaisesRegex(SystemExit, "文件校验失败"):
            self.tokenizer["main"]()
        self.hub.snapshot_download = self.download
        self.failure = OSError("private details")
        with self.assertRaisesRegex(SystemExit, "无法下载") as err:
            self.tokenizer["main"]()
        self.assertNotIn("private details", str(err.exception))

    def test_no_credential_retry(self):
        """断网、磁盘错误、普通状态码、镜像、重定向与非启动器令牌均不带凭据。"""
        for failure, env in [
            (OSError("429 rate limited"), {}), (OSError(28, "磁盘已满"), {}),
            (http_error(404), {}), (http_error(503), {}),
            (http_error(403, "https://cdn.example"), {}),
            (http_error(401), {"HF_ENDPOINT": "https://huggingface.co.example"}),
            (http_error(429), {"HF_ENDPOINT": "http://huggingface.co"}),
            (http_error(401), {"HF_TOKEN": ""}), (http_error(403), {"NEXUS_HF_AUTH": "0"}),
        ]:
            for operation in (self.tokenizer["prepare"], self.observe):
                with self.subTest(error=str(failure), operation=operation.__name__, keys=list(env)), \
                     patch.dict(os.environ, env):
                    self.calls = []
                    self.failure = failure
                    with self.assertRaises(OSError):
                        operation()
                    self.assertEqual([t for t, _ in self.calls], [False])

    def test_retry(self):
        """官方端点遇鉴权、限流仅重试一次，包含 SDK 包装的 HTTP 异常。"""
        for code in (401, 403, 429):
            for operation in (self.tokenizer["prepare"], self.observe):
                with self.subTest(code=code, operation=operation.__name__):
                    self.calls = []
                    self.failure = http_error(code)
                    if code == 429:
                        self.failure = OSError("本地无副本")
                        self.failure.__cause__ = http_error(code)
                    run = self.private / str(code)
                    run.mkdir(exist_ok=True, mode=0o700)
                    if operation != self.observe:
                        os.environ["NEXUS_RUN_DIR"] = str(run)
                    try:
                        operation()
                    finally:
                        os.environ["NEXUS_RUN_DIR"] = str(self.private)
                    self.assertEqual([t for t, _ in self.calls], [False, TOKEN])
                    self.assertEqual(self.calls[1][1], OFFICIAL)
        self.failure = "always"
        self.calls = []
        with self.assertRaises(OSError):
            self.tokenizer["prepare"]()
        self.assertEqual([t for t, _ in self.calls], [False, TOKEN])


if __name__ == "__main__":
    unittest.main()
