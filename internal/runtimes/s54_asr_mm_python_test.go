package runtimes

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

// TestS54P258DecodeFileTimeoutNoCrossThreadFDReuseSteal 验证 P2-58（Linux 真实管道）：
// decode_file 超时看门狗在 POSIX 分支绝不得跨线程关闭 proc.stdout 释放 raw_fd，
// 且主线程在 os.read 前须复查 timed_out，彻底杜绝并发请求复用同一 fd 时被盗读他路载荷。
func TestS54P258DecodeFileTimeoutNoCrossThreadFDReuseSteal(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("P2-58 依赖 Linux 真实管道与 POSIX selector 行为，在 WSL Linux 强制验证")
	}
	py := requirePythonForTest(t)
	driver := `
import os, pathlib, selectors, subprocess, sys, tempfile, threading, types

src = sys.stdin.buffer.read().decode("utf-8")
scope = {"__name__": "s54_p2_58"}
exec(compile(src, "transcription_server.py", "exec"), scope)

class FakeHTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code
        self.detail = detail
        super().__init__(detail)

if "numpy" not in sys.modules:
    fake_np = types.ModuleType("numpy")
    fake_np.frombuffer = lambda b, dtype=None: b
    sys.modules["numpy"] = fake_np

r_fd, w_fd = os.pipe()
orig_fd = r_fd
kill_evt = threading.Event()
state = {"other_r": None, "other_w": None, "reused": False}
secret = b"OTHER_CONCURRENT_REQUEST_SECRET_PAYLOAD41"

class FakeProc:
    def __init__(self, cmd, stdout=None, stderr=None):
        self.stdout = os.fdopen(r_fd, "rb", buffering=0)
        self.killed = False
    def kill(self):
        self.killed = True
        kill_evt.set()
    def wait(self, timeout=None):
        return -9
    def poll(self):
        return -9 if self.killed else None

OrigSelector = selectors.DefaultSelector
class RacingSelector(OrigSelector):
    def select(self, timeout=None):
        # 确定性对齐竞态窗口：等待看门狗触发后立刻打开另一路并发管道
        kill_evt.wait(timeout=2.0)
        # 稍作让步让旧代码看门狗完成 proc.stdout.close()
        threading.Event().wait(0.03)
        or_fd, ow_fd = os.pipe()
        state["other_r"], state["other_w"] = or_fd, ow_fd
        state["reused"] = (or_fd == orig_fd)
        os.write(ow_fd, secret)
        os.close(ow_fd)
        state["other_w"] = None
        return [("ready", selectors.EVENT_READ)]

orig_popen = subprocess.Popen
orig_default_sel = selectors.DefaultSelector
subprocess.Popen = FakeProc
selectors.DefaultSelector = RacingSelector
try:
    with tempfile.TemporaryDirectory() as td:
        audio = pathlib.Path(td) / "stall.m4a"
        audio.write_bytes(b"corrupt")
        try:
            scope["decode_file"](str(audio), exc_cls=FakeHTTPException, timeout_s=0.05)
            raise AssertionError("超时解码未抛出 422 异常")
        except FakeHTTPException as exc:
            assert exc.status_code == 422 and "超时" in exc.detail, (exc.status_code, exc.detail)
finally:
    subprocess.Popen = orig_popen
    selectors.DefaultSelector = orig_default_sel
    try:
        os.close(w_fd)
    except OSError:
        pass

remaining = os.read(state["other_r"], 1024)
os.close(state["other_r"])
assert not state["reused"], f"看门狗跨线程关闭了主线程仍在持有的 raw_fd={orig_fd}，导致并发管道复用同一 fd={state['other_r']}"
assert remaining == secret, f"超时工作线程盗读了另一路并发请求载荷！orig_fd={orig_fd} other_r={state['other_r']} remaining={remaining!r}"
print("S54_P2_58_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver)
	cmd.Stdin = strings.NewReader(TranscriptionServer())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S54_P2_58_OK") {
		t.Fatalf("P2-58 解码超时看门狗防跨线程关 fd 盗读校验失败: err=%v\n%s", err, string(out))
	}
}

// TestS54S53P240TranscriptionVerboseJSON 验证 S53-P2-40（rt-python 配合）：
// 内置语音转写服务端完整支持 verbose_json（5 种格式与网关/演练统一）：
// 1) validate_response_format 放行并归一化 verbose_json；
// 2) transcribe_upload 在 verbose_json 下对 Whisper 开启 return_timestamps=True；
// 3) verbose_payload 对分段、无分段整句与静音空音频返回规范 OpenAI 兼容结构。
func TestS54S53P240TranscriptionVerboseJSON(t *testing.T) {
	py := requirePythonForTest(t)
	driver := `
import io, sys, threading

src = sys.stdin.buffer.read().decode("utf-8")
scope = {"__name__": "s54_s53_p2_40"}
exec(compile(src, "transcription_server.py", "exec"), scope)

class FakeHTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code
        self.detail = detail
        super().__init__(detail)

assert scope["validate_response_format"]("verbose_json", exc_cls=FakeHTTPException) == "verbose_json"
assert scope["validate_response_format"](" VERBOSE_JSON ", exc_cls=FakeHTTPException) == "verbose_json"
assert "verbose_json" in scope["ALLOWED_RESPONSE_FORMATS"]

seen = {}
def fake_whisper(payload, return_timestamps=False):
    seen["return_timestamps"] = return_timestamps
    return {"text": " 你好世界 ", "chunks": [{"timestamp": [0.25, None], "text": "你好世界"}]}

txt, dur, chunks = scope["transcribe_upload"](
    io.BytesIO(b"pcm"), "verbose_json", "openai/whisper-large-v3-turbo", True,
    fake_whisper, None, threading.Lock(), max_upload_bytes=1024,
    decode_fn=lambda _: [0.0] * 20000, exc_cls=FakeHTTPException,
)
assert seen.get("return_timestamps") is True, f"verbose_json 下未对 Whisper 开启 return_timestamps: {seen}"
assert txt == "你好世界" and dur == 1.25

vp = scope["verbose_payload"]
out1 = vp(txt, dur, chunks, "openai/whisper-large-v3-turbo")
assert out1 == {
    "task": "transcribe", "language": "", "duration": 1.25, "text": "你好世界",
    "segments": [{"id": 0, "start": 0.25, "end": 1.25, "text": "你好世界"}],
    "model": "openai/whisper-large-v3-turbo",
}, out1

out2 = vp("整段转写", 1.5, None, "FunAudioLLM/SenseVoiceSmall")
assert out2["segments"] == [{"id": 0, "start": 0.0, "end": 1.5, "text": "整段转写"}], out2

out3 = vp("", 0.0, [], "openai/whisper-large-v3-turbo")
assert out3["text"] == "" and out3["duration"] == 0.0 and out3["segments"] == [], out3

assert 'if fmt == "verbose_json":' in src and "verbose_payload(" in src
print("S54_S53_P2_40_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver)
	cmd.Stdin = strings.NewReader(TranscriptionServer())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S54_S53_P2_40_OK") {
		t.Fatalf("S53-P2-40 语音转写 verbose_json 校验失败: err=%v\n%s", err, string(out))
	}
}

// TestS54P259MultimodalOptionalNullComponentAllowed 验证 P2-59：
// model_index.json 显式声明可选组件为 [null, null] 或 null 时，_assert_pipeline_components_ready 必须豁免该槽位，
// 防止禁用可选编码器的社区扩散模型启动自杀；同时非空声明或未豁免的关键组件为 None 仍必须严格报错。
func TestS54P259MultimodalOptionalNullComponentAllowed(t *testing.T) {
	py := requirePythonForTest(t)
	driver := `
import ast, json, os, sys, tempfile
from pathlib import Path
from types import SimpleNamespace
from typing import Any, Dict, List, Optional, Tuple

src = sys.stdin.buffer.read().decode("utf-8")
tree = ast.parse(src)
want = {"_CRITICAL_PIPELINE_COMPONENTS", "_assert_pipeline_components_ready"}
nodes = []
for n in tree.body:
    if isinstance(n, ast.FunctionDef) and n.name in want:
        nodes.append(n)
    elif isinstance(n, ast.Assign):
        if any(isinstance(t, ast.Name) and t.id in want for t in n.targets):
            nodes.append(n)
scope = dict(Any=Any, Dict=Dict, List=List, Optional=Optional, Tuple=Tuple, json=json, os=os, Path=Path)
exec(compile(ast.Module(body=nodes, type_ignores=[]), "multimodal_core.py", "exec"), scope)
check_ready = scope["_assert_pipeline_components_ready"]

with tempfile.TemporaryDirectory() as td:
    # 1. model_index.json 显式声明 text_encoder_3=[null, null] 与 text_encoder_2=null 时应放行
    m1 = Path(td) / "community_no_t5"
    m1.mkdir()
    (m1 / "model_index.json").write_text(json.dumps({
        "_class_name": "StableDiffusion3Pipeline",
        "tokenizer": ["transformers", "CLIPTokenizer"],
        "text_encoder": ["transformers", "CLIPTextModel"],
        "text_encoder_2": None,
        "text_encoder_3": [None, None],
        "transformer": ["diffusers", "SD3Transformer2DModel"],
        "vae": ["diffusers", "AutoencoderKL"],
    }), encoding="utf-8")
    pipe_ok = SimpleNamespace(components={
        "tokenizer": object(),
        "text_encoder": object(),
        "text_encoder_2": None,
        "text_encoder_3": None,
        "transformer": object(),
        "vae": object(),
    })
    check_ready(pipe_ok, "diffusers", str(m1))

    # 2. 索引声明非空但实际为 None 的关键组件（vae）必须继续拦截报错
    pipe_missing_vae = SimpleNamespace(components={
        "tokenizer": object(),
        "text_encoder": object(),
        "text_encoder_2": None,
        "text_encoder_3": None,
        "transformer": object(),
        "vae": None,
    })
    try:
        check_ready(pipe_missing_vae, "diffusers", str(m1))
        raise AssertionError("缺失非空声明组件 vae 未被拦截")
    except RuntimeError as exc:
        assert "vae" in str(exc) and "text_encoder_3" not in str(exc), str(exc)

    # 3. 索引未声明为 null 的组件在 pipe.components 中为 None 时仍必须拦截
    m2 = Path(td) / "no_index"
    m2.mkdir()
    pipe_undeclared = SimpleNamespace(components={"text_encoder": None, "vae": object()})
    try:
        check_ready(pipe_undeclared, "diffusers", str(m2))
        raise AssertionError("未在索引豁免的 None 组件未被拦截")
    except RuntimeError as exc:
        assert "text_encoder" in str(exc), str(exc)

print("S54_P2_59_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver)
	cmd.Stdin = strings.NewReader(MultimodalServerSource())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S54_P2_59_OK") {
		t.Fatalf("P2-59 多模态可选 null 组件就绪校验失败: err=%v\n%s", err, string(out))
	}
}

// TestS54S53P239MultimodalSpeechEmptyResponseFormatFallbackWav 验证 S53-P2-39（rt-python 配合）：
// 语音合成接口显式传入空串 ""（或 None）作为 response_format 时按 wav 兜底放行，
// 非空纯空白（如 "   "）与不支持格式（如 "mp3"）仍保持 HTTP 422 拒绝，与网关侧口径双向一致。
func TestS54S53P239MultimodalSpeechEmptyResponseFormatFallbackWav(t *testing.T) {
	py := requirePythonForTest(t)
	driver := `
import ast, sys
from types import SimpleNamespace
from typing import Any, Optional

class HTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code, self.detail = status_code, detail

src = sys.stdin.buffer.read().decode("utf-8")
tree = ast.parse(src)
fn = next(n for n in tree.body if isinstance(n, ast.FunctionDef) and n.name == "gen_audio")
fn.decorator_list = []
scope = dict(
    HTTPException=HTTPException, _AudReq=object, Any=Any, Optional=Optional,
    MODALITY="audio", _gen_audio_impl=object(), _run_on_gpu_thread=lambda f, r: "dispatched",
)
exec(compile(ast.Module(body=[fn], type_ignores=[]), "multimodal_server.py", "exec"), scope)
gen_audio = scope["gen_audio"]

for ok_fmt in ("wav", " WAV ", "", None):
    got = gen_audio(SimpleNamespace(response_format=ok_fmt))
    assert got == "dispatched", f"合法或空串兜底格式 {ok_fmt!r} 被错误拒绝: {got!r}"

for bad_fmt in ("   ", "\t\n", "mp3", "ogg"):
    try:
        gen_audio(SimpleNamespace(response_format=bad_fmt))
        raise AssertionError(f"非法或纯空白格式 {bad_fmt!r} 未被 422 拒绝")
    except HTTPException as exc:
        assert exc.status_code == 422, (bad_fmt, exc.status_code, exc.detail)

assert 'response_format: Optional[str] = "wav"' in src, "_AudReq.response_format 应允许 Optional[str] 兼容显式 null"
print("S54_S53_P2_39_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver)
	cmd.Stdin = strings.NewReader(MultimodalServerSource())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S54_S53_P2_39_OK") {
		t.Fatalf("S53-P2-39 语音合成空串 response_format 兜底校验失败: err=%v\n%s", err, string(out))
	}
}
