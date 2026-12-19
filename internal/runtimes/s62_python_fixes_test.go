package runtimes

import (
	"os/exec"
	"strings"
	"testing"
)

// TestS62Qwen3ASRInferenceModeOOMChunkingAndStreamLimit 验证 Qwen3-ASR 无梯度推理、OOM 显存清理、
// 长音频分片拼接与真实时间戳，以及转写服务流式请求体限流（防 chunked 绕过）与私有 0700 临时目录。
func TestS62Qwen3ASRInferenceModeOOMChunkingAndStreamLimit(t *testing.T) {
	py := requirePythonForTest(t)
	check := `
import asyncio, gc, io, json, os, sys, tempfile, types
from pathlib import Path

src = sys.stdin.read()
ns = {}
exec(compile(src, "transcription_server_bundle.py", "exec"), ns)

# 1. 动态验证 Qwen3-ASR 120 秒长音频分片推理、torch.inference_mode 包裹与普通 dict 张量迁设备
events = {"infer_enter": 0, "infer_exit": 0, "empty_cache": 0, "to_calls": [], "gen_calls": 0}

class FakeInferCtx:
    def __enter__(self):
        events["infer_enter"] += 1
        return self
    def __exit__(self, *a):
        events["infer_exit"] += 1
        return False

class FakeTensor:
    def __init__(self, shape=(1, 4)):
        self.shape = shape
    def to(self, *a, **kw):
        events["to_calls"].append((a, kw))
        return self

class FakeCuda:
    @staticmethod
    def is_available():
        return True
    @staticmethod
    def empty_cache():
        events["empty_cache"] += 1
    class OutOfMemoryError(RuntimeError):
        pass

fake_torch = types.ModuleType("torch")
fake_torch.cuda = FakeCuda
fake_torch.inference_mode = lambda: FakeInferCtx()
fake_torch.no_grad = lambda: FakeInferCtx()
sys.modules["torch"] = fake_torch

fake_sf = types.ModuleType("soundfile")
fake_sf.write = lambda p, d, sr, **kw: Path(p).write_bytes(b"RIFF\x24\x00\x00\x00WAVEfmt ")
sys.modules["soundfile"] = fake_sf

class FakeOutIds:
    def __getitem__(self, idx):
        return self

class FakeProc:
    def apply_transcription_request(self, audio, language=None):
        events["lang"] = language
        # 返回普通 dict 验证非 BatchFeature 场景也会把张量迁至模型设备
        return {"input_ids": FakeTensor((1, 4))}
    def decode(self, ids, return_format="transcription_only"):
        return [f"片段{events['gen_calls']}"]

class FakeModel:
    device = "cuda:0"
    dtype = None
    def generate(self, **kw):
        events["gen_calls"] += 1
        return FakeOutIds()

# 120 秒 16kHz 音频按默认 45 秒分片，应拆为 3 段
pcm_120s = [0.01] * (16000 * 120)
with tempfile.TemporaryDirectory() as td_run:
    if os.name == "posix":
        os.chmod(td_run, 0o700)
    os.environ["NEXUS_RUN_DIR"] = td_run
    engine = (FakeProc(), FakeModel())
    txt, chunks = ns["run_qwen3_asr_infer"](engine, pcm_120s, 16000, language="zh")
    assert events["gen_calls"] == 3, f"120 秒长音频应拆 3 段推理，实际 {events['gen_calls']}"
    assert events["infer_enter"] == 3 and events["infer_exit"] == 3, f"每段推理须包裹 inference_mode: {events}"
    assert len(events["to_calls"]) == 3 and events["to_calls"][0][0] == ("cuda:0",), f"普通 dict 张量须迁至 cuda:0: {events['to_calls']}"
    assert events["lang"] == "zh", f"language 未透传: {events}"
    assert txt == "片段1 片段2 片段3", f"拼接文本异常: {txt!r}"
    assert chunks and len(chunks) == 3, f"应返回 3 段时间戳: {chunks}"
    assert chunks[0]["timestamp"][0] == 0.0 and chunks[-1]["timestamp"][1] == 120.0, chunks
    assert chunks[0]["timestamp"][1] == chunks[1]["timestamp"][0] and chunks[1]["timestamp"][1] == chunks[2]["timestamp"][0], chunks
    assert 43.0 <= chunks[0]["timestamp"][1] <= 47.0, chunks

    # 2. 验证 OOM 触发 gc.collect() 与 torch.cuda.empty_cache()
    class OOMModel:
        device = "cuda:0"
        dtype = None
        def generate(self, **kw):
            raise FakeCuda.OutOfMemoryError("CUDA out of memory")

    oom_caught = False
    try:
        ns["run_qwen3_asr_infer"]((FakeProc(), OOMModel()), [0.01] * 16000, 16000)
    except FakeCuda.OutOfMemoryError:
        oom_caught = True
    assert oom_caught and events["empty_cache"] >= 1, f"OOM 未触发 empty_cache: {events}"

# 3. 异步实测 BodySizeLimitMiddleware：同时拦截 content-length 超限与 chunked 流式超限绕过
async def test_stream_middleware():
    app_called = {"n": 0}
    async def dummy_app(scope, receive, send):
        app_called["n"] += 1
        while True:
            msg = await receive()
            if not msg.get("more_body", False):
                break
        await send({"type": "http.response.start", "status": 200, "headers": []})
        await send({"type": "http.response.body", "body": b"ok", "more_body": False})

    mw = ns["BodySizeLimitMiddleware"](dummy_app, max_body_bytes=100)

    # 场景 A：超大 content-length 直接 413 且不进入下游
    sent_a = []
    async def recv_a():
        return {"type": "http.request", "body": b"", "more_body": False}
    async def send_a(m):
        sent_a.append(m)
    await mw({"type": "http", "headers": [(b"content-length", b"999")]}, recv_a, send_a)
    assert sent_a[0]["status"] == 413 and app_called["n"] == 0, (sent_a, app_called)

    # 场景 B：无 content-length（Transfer-Encoding: chunked）发送 3x40=120B 超出 100B，中途拦截返 413
    sent_b, chunks_b = [], [b"a" * 40, b"b" * 40, b"c" * 40]
    async def recv_b():
        if chunks_b:
            data = chunks_b.pop(0)
            return {"type": "http.request", "body": data, "more_body": bool(chunks_b)}
        return {"type": "http.request", "body": b"", "more_body": False}
    async def send_b(m):
        sent_b.append(m)
    await mw({"type": "http", "headers": [(b"transfer-encoding", b"chunked")]}, recv_b, send_b)
    assert sent_b and sent_b[0]["status"] == 413, f"chunked 超限未拦截: {sent_b}"

    # 场景 C：无 content-length 发送 60B（未超 100B），正常放行 200
    sent_c, chunks_c = [], [b"x" * 30, b"y" * 30]
    async def recv_c():
        if chunks_c:
            data = chunks_c.pop(0)
            return {"type": "http.request", "body": data, "more_body": bool(chunks_c)}
        return {"type": "http.request", "body": b"", "more_body": False}
    async def send_c(m):
        sent_c.append(m)
    await mw({"type": "http", "headers": [(b"transfer-encoding", b"chunked")]}, recv_c, send_c)
    assert sent_c and sent_c[0]["status"] == 200, f"正常 chunked 请求被误拦: {sent_c}"

asyncio.run(test_stream_middleware())

# 4. 验证 Whisper 返回异常结构报 502 及 language 透传
class HTTPExc(Exception):
    def __init__(self, status_code, detail):
        self.status_code, self.detail = status_code, detail

class DummyLock:
    def __enter__(self): return self
    def __exit__(self, *a): return False

bad_502 = False
try:
    ns["transcribe_upload"](
        io.BytesIO(b"1234"), "json", "openai/whisper-small", True,
        lambda payload, **kw: "not-a-dict", None, DummyLock(), 1024,
        decode_fn=lambda b: [0.0] * 1600, exc_cls=HTTPExc, language="zh",
    )
except HTTPExc as exc:
    bad_502 = exc.status_code == 502
assert bad_502, "Whisper 返回非 dict 结构应抛出 502"

assert 'os.environ["TMPDIR"]' in src and 'tempfile.tempdir =' in src, "serve() 必须将临时目录绑定至私有 0700 目录"
print("S62_ASR_OK")
`
	cmd := exec.Command(py, "-X", "utf8", "-c", check)
	cmd.Stdin = strings.NewReader(TranscriptionServer())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S62_ASR_OK") {
		t.Fatalf("S62 Qwen3-ASR 与流式限流核验失败: err=%v\n%s", err, string(out))
	}
}

// TestS62MossTTSAndCosyVoice3Fixes 验证 MOSS-TTS v1.5 音色描述与 language 解耦、全张量与 attention_mask 透传，
// 以及 CosyVoice3 的 _concat_wav_chunks 形状归一化（单声道、混拼、立体声方阵尾块）与 instructions 路由。
func TestS62MossTTSAndCosyVoice3Fixes(t *testing.T) {
	py := requirePythonForTest(t)
	check := `
import ast, inspect, os, re, sys, tempfile, types
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple
from types import SimpleNamespace

src = sys.stdin.read()
tree = ast.parse(src)
wanted_fn = {
    "_filter_kwargs_for_callable", "_concat_wav_chunks", "_run_audio_flagship_inner",
    "_extract_music_prompt_and_lyrics", "_run_qwen_tts_base_clone", "_is_qwen_tts_base_repo",
}
selected = []
for node in tree.body:
    if isinstance(node, ast.FunctionDef) and node.name in wanted_fn:
        selected.append(node)
    elif isinstance(node, ast.Assign):
        for tgt in node.targets:
            if isinstance(tgt, ast.Name) and tgt.id in {"_MOSS_LANG_CODES", "_DEFAULT_VOICE_ALIASES", "_LYRICS_TAG_RE", "_CJK_RE"}:
                selected.append(node)
                break

class HTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code, self.detail = status_code, detail

scope = dict(
    Any=Any, Dict=Dict, List=List, Optional=Optional, Tuple=Tuple,
    Path=Path, os=os, re=re, sys=sys, inspect=inspect, tempfile=tempfile,
    HTTPException=HTTPException,
    _pcm_to_wav_bytes=lambda arr, sr: f"WAV:{getattr(arr, 'shape', None)}:{sr}".encode(),
    _require_clone_kwargs=lambda fn, kw, req, name: kw,
)
exec(compile(ast.Module(body=selected, type_ignores=[]), "audio_flagships.py", "exec"), scope)

# 1. MOSS-TTS v1.5：instructions 解耦、长 voice 向后兼容、ISO language 白名单、全张量+attention_mask 透传
class FakeNoGrad:
    def __enter__(self): return self
    def __exit__(self, *a): return False

class FakeT:
    def __init__(self, name):
        self.name = name
        self.moved_to = None
    def to(self, dev):
        self.moved_to = dev
        return self

fake_torch = types.ModuleType("torch")
fake_torch.no_grad = lambda: FakeNoGrad()
fake_torch.ones_like = lambda t: FakeT("auto_mask")
sys.modules["torch"] = fake_torch

records = []
class FakeMossProc:
    model_config = SimpleNamespace(sampling_rate=24000)
    def build_user_message(self, text, reference=None, language=None, instruction=None):
        records.append(("msg", {"text": text, "reference": reference, "language": language, "instruction": instruction}))
        return {"text": text}
    def __call__(self, conv, mode="generation"):
        # 故意省略 attention_mask 验证自动补齐，同时带附加张量 ref_audio_features 验证全量透传
        return {"input_ids": FakeT("ids"), "ref_audio_features": FakeT("ref_feat")}
    def decode(self, out):
        return [SimpleNamespace(audio_codes_list=[SimpleNamespace(shape=(2400,))])]

class FakeMossModel:
    def generate(self, **kw):
        records.append(("gen", sorted(kw.keys()), {k: getattr(v, "moved_to", v) for k, v in kw.items()}))
        return [1]

pipe_moss = {"model": FakeMossModel(), "processor": FakeMossProc(), "device": "cuda:0"}

# 场景 1A：通过 instructions 传长音色描述 + 合法 language="zh"
req_a = SimpleNamespace(input="你好世界", voice="default", instructions="温柔知性中文女声，适合有声书配音", language="zh", speed=1.0, seed=None)
res_a = scope["_run_audio_flagship_inner"](pipe_moss, "moss_tts", req_a, None, "/tmp/ref.wav", "")
assert res_a == b"WAV:(2400,):24000", res_a
assert records[0][1]["language"] == "zh" and records[0][1]["instruction"] == "温柔知性中文女声，适合有声书配音", records[0]
assert records[1][1] == ["attention_mask", "input_ids", "max_new_tokens", "ref_audio_features"], records[1]
assert records[1][2]["input_ids"] == "cuda:0" and records[1][2]["ref_audio_features"] == "cuda:0", records[1]

# 场景 1B：旧调用方将非 ISO 语言码的长描述塞进 voice（超过 32 字符）
records.clear()
long_desc = "清脆明亮的青年播音腔，语速平稳略带笑意，适合知识科普与长文有声书解说"
req_b = SimpleNamespace(input="测试兼容", voice=long_desc, instructions=None, language=None, speed=1.0, seed=None)
scope["_run_audio_flagship_inner"](pipe_moss, "moss_tts", req_b, None, None, "")
assert records[0][1]["language"] is None and records[0][1]["instruction"] == long_desc, records[0]

# 2. CosyVoice3 _concat_wav_chunks 形状与混拼矩阵验证（自带轻量纯 Python ndarray 替身不依赖宿主机 numpy）
class MiniArr:
    def __init__(self, shape):
        self.shape = tuple(shape)
        self.ndim = len(self.shape)
        sz = 1
        for d in self.shape:
            sz *= d
        self.size = sz
    @property
    def T(self):
        return MiniArr((self.shape[1], self.shape[0]))
    def __getitem__(self, idx):
        if isinstance(idx, int):
            return MiniArr(self.shape[1:])
        if isinstance(idx, tuple) and idx == (slice(None), 0):
            return MiniArr((self.shape[0],))
        raise IndexError(idx)
    def reshape(self, *s):
        if s == (-1,):
            return MiniArr((self.size,))
        if s == (-1, 1):
            return MiniArr((self.size, 1))
        return MiniArr(s)

class MiniNP:
    float32 = float
    @staticmethod
    def asarray(x, dtype=None):
        return x if isinstance(x, MiniArr) else MiniArr(getattr(x, "shape", (len(x),)))
    @staticmethod
    def stack(arrs, axis=1):
        assert axis == 1 and len({a.shape for a in arrs}) == 1
        return MiniArr((arrs[0].shape[0], len(arrs)))
    @staticmethod
    def concatenate(arrs, axis=0):
        ndims = {a.ndim for a in arrs}
        if len(ndims) > 1:
            raise ValueError(f"ndim mismatch: {ndims}")
        if arrs[0].ndim == 1:
            return MiniArr((sum(a.shape[0] for a in arrs),))
        cols = {a.shape[1] for a in arrs}
        if len(cols) > 1:
            raise ValueError(f"col mismatch: {cols}")
        return MiniArr((sum(a.shape[0] for a in arrs), arrs[0].shape[1]))

concat = scope["_concat_wav_chunks"]
assert concat([MiniArr((1, 16000))], MiniNP).shape == (16000,), "单块 (1,T) 须压平为 (T,)"
assert concat([MiniArr((16000, 1))], MiniNP).shape == (16000,), "单块 (T,1) 须压平为 (T,)"
assert concat([MiniArr((1, 16000)), MiniArr((1, 1))], MiniNP).shape == (16001,), "混拼 (1,T)+(1,1) 不得崩溃"
assert concat([MiniArr((2, 100)), MiniArr((2, 2))], MiniNP).shape == (102, 2), "立体声 (2,100)+(2,2) 方阵尾块须统一转置为 (T,C)"
assert concat([MiniArr((1, 10)), MiniArr((2, 10))], MiniNP).shape == (20, 2), "1D 与 2D 混拼须自动对齐声道不抛 ValueError"

# 3. CosyVoice3 instructions 路由与 <|endofprompt|> 剥离、非迭代器兼容
sys.modules["numpy"] = MiniNP
cosy_calls = []
class FakeCosy:
    sample_rate = 24000
    def inference_instruct2(self, txt, ins, ref, stream=False):
        cosy_calls.append(("ins2", txt, ins, ref))
        # 故意返回单个 dict 而非生成器验证非迭代器兼容
        return {"tts_speech": MiniArr((1, 8000))}
    def inference_zero_shot(self, txt, prm, ref, stream=False):
        cosy_calls.append(("zs", txt, prm, ref))
        yield {"tts_speech": MiniArr((1, 4000))}
    def inference_cross_lingual(self, txt, ref, stream=False):
        cosy_calls.append(("cl", txt, ref))
        yield {"tts_speech": MiniArr((1, 2000))}

req_c = SimpleNamespace(input="巴适得板", voice="default", instructions="用四川话开心地说<|endofprompt|>恶搞", speed=1.0, seed=None)
out_c = scope["_run_audio_flagship_inner"](FakeCosy(), "cosyvoice3", req_c, None, "/tmp/ref.wav", "参考文本")
assert out_c == b"WAV:(8000,):24000", out_c
assert cosy_calls[0][0] == "ins2" and cosy_calls[0][2] == "You are a helpful assistant. 用四川话开心地说恶搞<|endofprompt|>", cosy_calls

# 无 instructions 时仍按 ref_text 走 zero_shot
cosy_calls.clear()
req_zs = SimpleNamespace(input="你好", voice="default", instructions="", speed=1.0, seed=None)
out_zs = scope["_run_audio_flagship_inner"](FakeCosy(), "cosyvoice3", req_zs, None, "/tmp/ref.wav", "原声参考")
assert out_zs == b"WAV:(4000,):24000" and cosy_calls[0][0] == "zs", cosy_calls

# 验证 _is_qwen_tts_base_repo 词边界不误伤
assert scope["_is_qwen_tts_base_repo"]("Qwen/Qwen3-TTS-12Hz-1.7B-Base") is True
assert scope["_is_qwen_tts_base_repo"]("Qwen/Qwen3-TTS-Database-CustomVoice") is False

print("S62_MOSS_COSY_OK")
`
	cmd := exec.Command(py, "-X", "utf8", "-c", check)
	cmd.Stdin = strings.NewReader(MultimodalServerSource())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S62_MOSS_COSY_OK") {
		t.Fatalf("S62 MOSS-TTS 与 CosyVoice3 核验失败: err=%v\n%s", err, string(out))
	}
}

// TestS62ImageFlagshipsOOMBNBVaeAndFlux3PE 验证生图旗舰 OOM 回退先清显存再重试、
// bnb-4bit 分支为中小显存卡启用 VAE slicing/tiling，以及 FLUX.3 扩写状态显式对齐。
func TestS62ImageFlagshipsOOMBNBVaeAndFlux3PE(t *testing.T) {
	py := requirePythonForTest(t)
	check := `
import ast, gc, inspect, os, re, sys, time, types
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple
from types import SimpleNamespace

src = sys.stdin.read()
tree = ast.parse(src)
wanted_fn = {
    "_is_oom_error", "_release_gpu_memory", "_release_gpu_for_retry", "_repo_name_tokens",
    "_flux3_sub_blocks", "_pop_flux3_prompt_upsampler", "_has_flux3_prompt_upsampler",
    "_detect_modular_image_kind", "_is_bnb_quantized_diffusers",
    "_load_modular_image_pipeline", "_load_bnb_diffusers_pipeline",
    "_build_image_call_kwargs", "_extract_image_and_revised_prompt",
}
selected = [n for n in tree.body if isinstance(n, ast.FunctionDef) and n.name in wanted_fn]

events = {"empty_cache": 0, "load_comp": 0, "auto_offload": 0, "bnb_attempts": [], "bnb_cpu_offload": 0}
class FakeCuda:
    @staticmethod
    def is_available(): return True
    @staticmethod
    def empty_cache(): events["empty_cache"] += 1
    @staticmethod
    def mem_get_info(idx=0): return (48 * (1024 ** 3), 48 * (1024 ** 3))
    @staticmethod
    def get_device_properties(idx): return SimpleNamespace(total_memory=16 * (1024 ** 3))

fake_torch = types.ModuleType("torch")
fake_torch.cuda = FakeCuda
fake_torch.bfloat16 = "bf16"
fake_torch.float16 = "fp16"
sys.modules["torch"] = fake_torch

class FakeCompMgr:
    def enable_auto_cpu_offload(self, **kw):
        events["auto_offload"] += 1

class FakeModularPipe:
    def __init__(self):
        self.blocks = SimpleNamespace(sub_blocks={"prompt_upsampler": object()})
    def load_components(self, **kw):
        events["load_comp"] += 1
        if events["load_comp"] == 1:
            raise RuntimeError("CUDA out of memory")

class FakeModularPipeline:
    @classmethod
    def from_pretrained(cls, model_dir, **kw):
        return FakeModularPipe()

fake_diffusers = types.ModuleType("diffusers")
fake_diffusers.ModularPipeline = FakeModularPipeline
fake_diffusers.ComponentsManager = FakeCompMgr
sys.modules["diffusers"] = fake_diffusers

def fake_invoke_diffusers(diff_cls, model_dir, dtype, extra_kw):
    dm = extra_kw.get("device_map")
    events["bnb_attempts"].append(dm)
    if dm in ("cuda", "balanced"):
        raise RuntimeError(f"CUDA out of memory on {dm}")
    class _P:
        def enable_model_cpu_offload(self):
            events["bnb_cpu_offload"] += 1
    return _P()

scope = dict(
    Any=Any, Dict=Dict, List=List, Optional=Optional, Tuple=Tuple,
    Path=Path, os=os, re=re, sys=sys, gc=gc, inspect=inspect,
    MODEL_DIR="/tmp/fake_flux", MODEL_ID="black-forest-labs/FLUX-3-Image-Klein",
    TRUST_REMOTE_CODE=False, _FALLBACK_NOTE="", _BUILTIN_PE_ENABLED=False,
    _pick_torch_dtype=lambda: "bf16",
    _detect_gpu_vram_gb=lambda: 20.0,
    _localize_modular_model_index=lambda d: None,
    _assert_pipeline_components_ready=lambda p, k, d: None,
    _invoke_diffusers_from_pretrained=fake_invoke_diffusers,
)
exec(compile(ast.Module(body=selected, type_ignores=[]), "image_flagships.py", "exec"), scope)

# 1A. 验证 Modular 加载首轮 load_components 遇 OOM 时，摘除 FLUX.3 upsampler、释放显存调用 empty_cache() 后重试成功
pipe, kind = scope["_load_modular_image_pipeline"]("modular_flux3_distilled", "/tmp/fake_flux", "bf16", fake_torch)
assert kind == "modular_flux3_distilled" and events["load_comp"] == 2 and events["empty_cache"] >= 1 and events["auto_offload"] == 1, events
assert scope["_BUILTIN_PE_ENABLED"] is False, "摘除 upsampler 后 _BUILTIN_PE_ENABLED 应置为 False"

# 1B. 验证 _load_bnb_diffusers_pipeline 遇 cuda/balanced 连续 OOM 时每次回退前清显存，最终降级 CPU offload 成功
ec_before = events["empty_cache"]
scope["_load_bnb_diffusers_pipeline"](object, "/tmp/fake_bnb", "bf16", fake_torch)
assert events["bnb_attempts"] == ["cuda", "balanced", None], events
assert events["empty_cache"] >= ec_before + 2 and events["bnb_cpu_offload"] == 1, events

# 2. 验证 _detect_modular_image_kind 识别与蒸馏优先，以及 _repo_name_tokens 短仓名词边界
det = scope["_detect_modular_image_kind"]
assert det("modular_flux3_distilled", "", "org/custom-model") == "modular_flux3_distilled"
assert det("", "", "black-forest-labs/FLUX-3-Image-Klein") == "modular_flux3_distilled"
assert det("", "", "black-forest-labs/FLUX-3-Image-Klein-Base") == "modular_flux3"
assert det("", "", "someorg/flux3000-turbo") == "", "不应误伤无关仓名"
assert "flux" not in scope["_repo_name_tokens"]("someorg/flux3000-turbo"), "词边界不应误伤 flux3000"

# 3. 验证源码中 bnb-4bit 分支已为中小显存卡启用 VAE slicing/tiling，且 FLUX.3 扩写双向状态显式对齐
assert "enable_slicing" in src and "enable_tiling" in src, "bnb-4bit 须开启 VAE slicing/tiling"
assert "x_nexus_pe_skipped" in src and "builtin_pe_enabled" in src, "FLUX.3 须向网关与健康检查暴露内置扩写状态防双跳过"
assert "in_flight_seconds" in src, "health() 须暴露在途耗时 in_flight_seconds"
print("S62_IMAGE_FLAGSHIPS_OK")
`
	cmd := exec.Command(py, "-X", "utf8", "-c", check)
	cmd.Stdin = strings.NewReader(MultimodalServerSource())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S62_IMAGE_FLAGSHIPS_OK") {
		t.Fatalf("S62 生图旗舰修复核验失败: err=%v\n%s", err, string(out))
	}
}

// TestS62VoiceTrainReadOnlyStatusDiskLockSignalAndReDoS 验证音色训练 cmd_status 纯只读不删检查点、
// train_qwen 缓存安全校验+磁盘体检+排他锁、signal_members 单 PID 容错与进程组信号，以及两处 O(N²) ReDoS 消除。
func TestS62VoiceTrainReadOnlyStatusDiskLockSignalAndReDoS(t *testing.T) {
	py := requirePythonForTest(t)
	check := `
import io, json, os, shutil, signal, sys, tempfile, time
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

vt_src = sys.stdin.read()
ns = {}
exec(compile(vt_src, "voice_train_bundle.py", "exec"), ns)

with tempfile.TemporaryDirectory() as td:
    root = Path(td)
    job = root / "train-job001"
    job.mkdir()
    (job / "train_meta.json").write_text(json.dumps({"model": "qwen3tts", "steps": 3, "steps_per_epoch": 10, "started": time.time()}))
    (job / "train.log").write_text("[nexus] stage: train\nEpoch 0 | Step 5 | Loss: 0.42\n", encoding="utf-8")
    ep0 = job / "qwen_out" / "checkpoint-epoch-0"
    ep1 = job / "qwen_out" / "checkpoint-epoch-1"
    ep0.mkdir(parents=True)
    ep1.mkdir(parents=True)
    (ep0 / "model.safetensors").write_bytes(b"real-weights-data")
    (ep0 / "config.json").write_text("{}", encoding="utf-8")
    # ep1 刚创建未落盘（空目录）

    # 1. cmd_status 必须纯只读：绝不删除唯一的完整检查点 ep0，也绝不碰 ep1
    emitted = []
    ns["emit"] = lambda obj: emitted.append(obj)
    ns["proc_alive"] = lambda j: 0
    ns["cmd_status"](job, {})
    assert ep0.exists() and (ep0 / "model.safetensors").is_file(), "cmd_status 不得删除唯一完整检查点 ep0"
    assert ep1.exists(), "cmd_status 不得修改磁盘目录"

    # 2. prune_qwen_epochs 仅在新轮次完整落盘后才清理旧轮次
    ns["prune_qwen_epochs"](job)
    assert ep0.exists(), "ep1 不完整时 prune_qwen_epochs 不得误删 ep0"
    (ep1 / "model.safetensors").write_bytes(b"new-weights")
    (ep1 / "config.json").write_text("{}", encoding="utf-8")
    ns["prune_qwen_epochs"](job)
    assert not ep0.exists() and ep1.exists(), "ep1 完整后应清理旧轮次 ep0 并保留 ep1"

    # 3. 0 字节权重文件即使 exit_code=0 也不得判 done
    (job / "exit_code").write_text("0")
    (ep1 / "model.safetensors").write_bytes(b"")
    emitted.clear()
    ns["cmd_status"](job, {})
    assert emitted and emitted[-1]["state"] == "failed", f"0 字节权重不得判 done: {emitted}"

    # 4. ensure_safe_mm_cache 拒绝相对路径、..、/tmp 及（POSIX）符号链接
    for bad in ("", "relative/path", "/tmp", "/a/../b"):
        try:
            ns["ensure_safe_mm_cache"](Path(bad), create=False)
            raise AssertionError(f"非法缓存路径未被拦截: {bad!r}")
        except ValueError:
            pass
    if os.name == "posix":
        real_d = root / "real_cache"
        real_d.mkdir(mode=0o700)
        sym_d = root / "sym_cache"
        os.symlink(real_d, sym_d)
        try:
            ns["ensure_safe_mm_cache"](sym_d, create=False)
            raise AssertionError("符号链接缓存目录未被拦截")
        except ValueError:
            pass

    # 5. train_qwen 磁盘体检 + 任务专属 sft_nexus.py + .nexus_download.lock 排他锁
    repo_dir = root / "qwen_repo"
    (repo_dir / "finetuning").mkdir(parents=True)
    (repo_dir / "finetuning" / "sft_12hz.py").write_text('attn_implementation="flash_attention_2", log_with="tensorboard"\n', encoding="utf-8")
    safe_cache = root / "safe_cache"
    safe_cache.mkdir(mode=0o700)
    if os.name == "posix":
        os.chmod(safe_cache, 0o700)
    clip = job / "c0.wav"
    clip.write_bytes(b"RIFF1234WAVE")
    rows = [{"audio": "c0.wav", "text": "你好", "dur": 6.0}]

    ns["CACHE"] = safe_cache
    ns["ensure_repo"] = lambda m: repo_dir
    failed_msgs = []
    class FakeFail(Exception): pass
    def fake_fail(msg):
        failed_msgs.append(msg)
        raise FakeFail(msg)
    ns["fail"] = fake_fail
    with patch.object(shutil, "disk_usage", return_value=SimpleNamespace(free=2 * (1024 ** 3))):
        try:
            ns["train_qwen"](job, {"steps": 2}, rows, 24.0)
            raise AssertionError("磁盘不足 2GB 应被拦截")
        except FakeFail:
            assert any("磁盘剩余空间不足" in m for m in failed_msgs), failed_msgs

    runner_lines = []
    ns["write_runner"] = lambda j, lines: runner_lines.extend(lines)
    with patch.object(shutil, "disk_usage", return_value=SimpleNamespace(free=50 * (1024 ** 3))):
        ns["train_qwen"](job, {"steps": 2}, rows, 24.0)
    assert (job / "sft_nexus.py").is_file() and not (repo_dir / "finetuning" / "sft_nexus.py").exists(), "sft_nexus.py 应写入任务目录而非共享仓库"
    joined_runner = "\n".join(runner_lines)
    assert ".nexus_download.lock" in joined_runner and "fcntl.flock" in joined_runner, "下载脚本须持 .nexus_download.lock 排他锁"

    # 6. signal_members 单 PID 异常不中断后续成员，并补发进程组 os.killpg
    killed, killpgs = [], []
    ns["group_member"] = lambda p, g: 100
    def fake_kill(pid, sig):
        if pid == 1001:
            raise PermissionError("EPERM")
        killed.append((pid, sig))
    def fake_killpg(pg, sig):
        killpgs.append((pg, sig))
    orig_pidfd = getattr(os, "pidfd_open", None)
    with patch.object(os, "kill", fake_kill):
        if hasattr(os, "killpg"):
            with patch.object(os, "killpg", fake_killpg):
                if orig_pidfd is not None:
                    with patch.object(os, "pidfd_open", side_effect=OSError(24, "EMFILE")):
                        ns["signal_members"](9999, {"1001": 100, "1002": 100, "1003": 100}, signal.SIGTERM)
                else:
                    ns["signal_members"](9999, {"1001": 100, "1002": 100, "1003": 100}, signal.SIGTERM)
            assert (9999, signal.SIGTERM) in killpgs, f"未补发进程组信号: {killpgs}"
        else:
            ns["signal_members"](9999, {"1001": 100, "1002": 100, "1003": 100}, signal.SIGTERM)
    assert [p for p, _ in killed] == [1002, 1003], f"单 PID 异常阻断了后续成员: {killed}"

    # 7. OmniVoice 进度解析：正常提取 + 30KB 恶意行毫秒级无 ReDoS
    assert ns["parse_omni_progress"]("Training: 50%|#####| 100/200 [00:10<00:10, loss=0.321]\n") == (100, 200, 0.321)
    evil = "Training: 10%| | 1/10 " * 1500
    t0 = time.perf_counter()
    assert ns["parse_omni_progress"](evil) is None
    dt_ms = (time.perf_counter() - t0) * 1000
    assert dt_ms < 100.0, f"parse_omni_progress 疑似回溯超时: {dt_ms:.1f} ms"

print("S62_VOICETRAIN_OK")
`
	cmd := exec.Command(py, "-X", "utf8", "-c", check)
	cmd.Stdin = strings.NewReader(VoiceTrainScript())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S62_VOICETRAIN_OK") {
		t.Fatalf("S62 音色训练核心修复核验失败: err=%v\n%s", err, string(out))
	}

	// 8. 同步校验 vllm_weight_progress.py 的 NATIVE/ADVANCED 线性解析无 ReDoS
	wpCheck := `
import sys, time
src = sys.stdin.read()
ns = {}
exec(compile(src, "vllm_weight_progress.py", "exec"), ns)
assert ns["match_native"](b"Downloading model.safetensors:  75%|#####|") is True
assert ns["match_advanced"](b"Loading safetensors checkpoint shards:  75% Completed | 3/4") is True
assert ns["match_advanced"](b"Compiling graphs 50%") is True
evil_native = b"download " * 1500 + b"X"
t0 = time.perf_counter()
assert ns["match_native"](evil_native) is False
dt_ms = (time.perf_counter() - t0) * 1000
assert dt_ms < 100.0, f"match_native 疑似回溯超时: {dt_ms:.1f} ms"
evil_adv = b"compiling " * 2000 + b"X"
t1 = time.perf_counter()
assert ns["match_advanced"](evil_adv) is False
dt_adv_ms = (time.perf_counter() - t1) * 1000
assert dt_adv_ms < 100.0, f"match_advanced 疑似回溯超时: {dt_adv_ms:.1f} ms"
print("S62_VLLM_WP_REDOS_OK")
`
	wpCmd := exec.Command(py, "-X", "utf8", "-c", wpCheck)
	wpCmd.Stdin = strings.NewReader(mustReadAsset("vllm_weight_progress.py"))
	wpOut, wpErr := wpCmd.CombinedOutput()
	if wpErr != nil || !strings.Contains(string(wpOut), "S62_VLLM_WP_REDOS_OK") {
		t.Fatalf("S62 vllm_weight_progress ReDoS 核验失败: err=%v\n%s", wpErr, string(wpOut))
	}
}

// TestS62DownloadersEloopSparseMetaAndGGUFInstallerLockRollback 验证双下载器循环软链 ELOOP 隔离、
// 稀疏文件物理块统计、元数据失败保守体检回收，以及 gguf_installer 排他锁与先验后换+自动回滚。
func TestS62DownloadersEloopSparseMetaAndGGUFInstallerLockRollback(t *testing.T) {
	py := requirePythonForTest(t)
	dlCheck := `
import json, os, shutil, sys, tempfile, types
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

mm_src, gguf_src = sys.stdin.read().split("\n===SPLIT_ASSET===\n", 1)

for label, src, glob_pat, repo_env, path_env, cache_env in (
    ("mm_downloader", mm_src, "nexus_mm_path_*.txt", "NEXUS_MM_REPO", "NEXUS_MM_PATH_FILE", "NEXUS_MM_CACHE_DIR"),
    ("gguf_resolver", gguf_src, "nexus_gguf_path_*.txt", "NEXUS_GGUF_REPO", "NEXUS_GGUF_PATH_FILE", "NEXUS_GGUF_CACHE_DIR"),
):
    ns = {}
    exec(compile(src, f"{label}.py", "exec"), ns)
    with tempfile.TemporaryDirectory() as td:
        root = Path(td)
        cache = root / "cache"
        run_d = root / "run"
        cache.mkdir(mode=0o700)
        run_d.mkdir(mode=0o700)
        if os.name == "posix":
            os.chmod(cache, 0o700)
            os.chmod(run_d, 0o700)
        m2 = cache / "m2"
        m2.mkdir(mode=0o700)
        (m2 / "w.bin").write_bytes(b"12345678")

        # 1. 循环软链 ELOOP + 单文件异常隔离（POSIX 下真建环状软链，8002 绑定当前活 PID 验证活跃目录被保留保护）
        if os.name == "posix":
            la, lb = root / "loop_a", root / "loop_b"
            os.symlink(lb, la)
            os.symlink(la, lb)
            (run_d / glob_pat.replace("*", "8001")).write_text(str(la), encoding="utf-8")
            (run_d / glob_pat.replace("*", "8002")).write_text(str(m2 / "w.bin"), encoding="utf-8")
            (run_d / "nexus_port_8002.pid").write_text(str(os.getpid()), encoding="utf-8")
            with patch.dict(os.environ, {"NEXUS_RUN_DIR": str(run_d)}):
                prot = ns["active_protected_dirs"](str(cache), glob_pat)
            assert m2.resolve() in prot, f"{label}: ELOOP 路径文件不得中止全目录保护扫描: {prot}"

            # 2. 稀疏文件物理块统计：100 MiB 空洞文件物理占用必须为 0；父目录软链逃逸必须返回 0
            sp = m2 / "sparse.bin"
            with open(sp, "wb") as fh:
                fh.truncate(100 * 1024 * 1024)
            assert ns["_safe_existing_bytes"](m2, [("sparse.bin", 100 * 1024 * 1024)]) == 0, f"{label}: 稀疏空洞文件不应虚算已有体积"
            ext_dir = root / "external"
            ext_dir.mkdir()
            (ext_dir / "leak.bin").write_bytes(b"A" * 8192)
            os.symlink(ext_dir, m2 / "sub")
            assert ns["_safe_existing_bytes"](m2, [("sub/leak.bin", 8192)]) == 0, f"{label}: 父目录软链逃逸必须返回 0"

        # 3. 元数据查询失败不得跳过防爆盘体检：当剩盘低于最低安全阈值时必须抛磁盘空间不足拦截
        fake_hub = types.ModuleType("huggingface_hub")
        class FailingApi:
            def repo_info(self, **kw):
                raise ConnectionError("network glitch")
            def list_repo_files(self, **kw):
                return ["demo-Q4_K_M.gguf"]
        fake_hub.HfApi = FailingApi
        fake_hub.snapshot_download = lambda **kw: (_ for _ in ()).throw(AssertionError("磁盘不足拦截前不应触发 snapshot_download"))
        sys.modules["huggingface_hub"] = fake_hub
        env_patch = {
            repo_env: "org/demo",
            path_env: str(run_d / "out_path.txt"),
            cache_env: str(cache),
            "NEXUS_MIN_UNKNOWN_FREE_BYTES": str(1024 * 1024 * 1024),
        }
        blocked = False
        with patch.dict(os.environ, env_patch), patch.object(shutil, "disk_usage", return_value=SimpleNamespace(free=100 * 1024 * 1024)):
            try:
                ns["main"]()
            except RuntimeError as exc:
                blocked = "磁盘空间不足拦截" in str(exc)
        assert blocked, f"{label}: 元数据查询失败且剩盘不足时必须触发防爆盘拦截"

    if label == "gguf_resolver":
        assert ns["is_excluded"]("vocab.gguf") is True
        assert ns["is_excluded"]("demo.key.gguf") is True
        assert ns["is_excluded"]("Qwen3-Q4_K_M.gguf") is False

print("S62_DOWNLOADERS_OK")
`
	dlCmd := exec.Command(py, "-X", "utf8", "-c", dlCheck)
	dlCmd.Stdin = strings.NewReader(mustReadAsset("mm_downloader.py") + "\n===SPLIT_ASSET===\n" + mustReadAsset("gguf_resolver.py"))
	dlOut, dlErr := dlCmd.CombinedOutput()
	if dlErr != nil || !strings.Contains(string(dlOut), "S62_DOWNLOADERS_OK") {
		t.Fatalf("S62 双下载器核验失败: err=%v\n%s", dlErr, string(dlOut))
	}

	// 验证 gguf_installer.py 安装锁、先预校验后写包装、包装复核失败自动回滚及 URL 严格白名单
	instCheck := `
import os, subprocess, sys, tempfile
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

src = sys.stdin.read()
ns = {}
exec(compile(src, "gguf_installer.py", "exec"), ns)

# 1. URL 严格白名单：拒绝非 443 端口、带凭据、非白名单域
assert ns["is_safe_url"]("https://github.com/ggml-org/llama.cpp/releases") is True
assert ns["is_safe_url"]("https://github.com:8443/ggml-org/llama.cpp/releases") is False
assert ns["is_safe_url"]("https://user:pass@github.com/ggml-org/llama.cpp/releases") is False
assert ns["is_safe_url"]("https://evil.example/llama.tar.gz") is False

# 2. 包装脚本生成无尾冒号
wc = ns["build_wrapper_content"](["/opt/a", "/opt/b"], "/opt/a/llama-server")
assert '${LD_LIBRARY_PATH:+:"$LD_LIBRARY_PATH"}' in wc and ':"$LD_LIBRARY_PATH"' in wc, wc

with tempfile.TemporaryDirectory() as td:
    root = Path(td)
    if os.name == "posix":
        os.chmod(root, 0o700)
        # 3. 排他安装锁真实互斥验证
        import fcntl
        fd = ns["open_install_lock"](root)
        assert fd is not None
        fd2 = os.open(str(root / ns["INSTALL_LOCK_NAME"]), os.O_RDWR)
        try:
            try:
                fcntl.flock(fd2, fcntl.LOCK_EX | fcntl.LOCK_NB)
                raise AssertionError("排他安装锁未生效，第二次非阻塞加锁竟然成功")
            except BlockingIOError:
                pass
        finally:
            os.close(fd2)
            os.close(fd)

    wrapper = root / "bin" / "llama-server"
    wrapper.parent.mkdir(parents=True)
    old_script = "#!/usr/bin/env bash\necho old-llama-b1000\n"
    wrapper.write_text(old_script, encoding="utf-8")
    fake_bin = root / "new" / "llama-server"
    fake_bin.parent.mkdir(parents=True)
    fake_bin.write_text("#!/usr/bin/env bash\necho new\n", encoding="utf-8")

    # 4A. 预校验 --version 失败时：绝不覆盖旧包装脚本
    with patch.object(subprocess, "run", return_value=SimpleNamespace(returncode=1, stdout="", stderr="broken")):
        ok, wp, detail = ns["verify_and_install_wrapper"](fake_bin, [str(fake_bin.parent)], "b9999", candidates=[wrapper])
    assert not ok and wrapper.read_text(encoding="utf-8") == old_script, "预校验失败时旧包装脚本被误覆写"

    # 4B. 预校验通过但包装复核失败时：必须自动原子回滚恢复旧包装脚本
    seq = [
        SimpleNamespace(returncode=0, stdout="version: b9999", stderr=""),
        SimpleNamespace(returncode=127, stdout="", stderr="wrapper broken"),
    ]
    with patch.object(subprocess, "run", side_effect=seq):
        ok, wp, detail = ns["verify_and_install_wrapper"](fake_bin, [str(fake_bin.parent)], "b9999", candidates=[wrapper])
    assert not ok and wrapper.read_text(encoding="utf-8") == old_script, "包装复核失败未自动回滚旧包装脚本"

    # 4C. 预校验与包装复核均通过：成功切换新包装脚本
    seq_ok = [
        SimpleNamespace(returncode=0, stdout="version: b9999", stderr=""),
        SimpleNamespace(returncode=0, stdout="version: b9999", stderr=""),
    ]
    with patch.object(subprocess, "run", side_effect=seq_ok):
        ok, wp, detail = ns["verify_and_install_wrapper"](fake_bin, [str(fake_bin.parent)], "b9999", candidates=[wrapper])
    assert ok and wp == wrapper and "b9999" in detail and str(fake_bin) in wrapper.read_text(encoding="utf-8")

print("S62_INSTALLER_OK")
`
	instCmd := exec.Command(py, "-X", "utf8", "-c", instCheck)
	instCmd.Stdin = strings.NewReader(mustReadAsset("gguf_installer.py"))
	instOut, instErr := instCmd.CombinedOutput()
	if instErr != nil || !strings.Contains(string(instOut), "S62_INSTALLER_OK") {
		t.Fatalf("S62 gguf_installer 核验失败: err=%v\n%s", instErr, string(instOut))
	}
}

// TestS62ProbesEdgeCases 验证 model_speed_probe 与 vllm_parser_probe 的边界健壮性修复。
func TestS62ProbesEdgeCases(t *testing.T) {
	py := requirePythonForTest(t)
	check := `
import sys
sp_src, pp_src = sys.stdin.read().split("\n===SPLIT_PROBE===\n", 1)

# 1. model_speed_probe: 坏 JSON 转义优雅返回 None 不抛 JSONDecodeError + 损坏的 at_most_0=None 不伪造 0.0
ns_sp = {}
exec(compile(sp_src, "model_speed_probe.py", "exec"), ns_sp)
assert ns_sp["parse_labels"]('model_name="bad\\q"') is None
assert ns_sp["parse_labels"]('model_name="ok"') == {"model_name": "ok"}
bad_vals = {
    "request_generation_tokens_count": 2.0,
    "request_generation_tokens_sum": 100.0,
    "request_decode_time_seconds_count": 2.0,
    "request_decode_time_seconds_sum": 1.0,
    "finished_stop": 2.0,
    "at_most_0": None,
}
assert ns_sp["vllm_totals"](bad_vals, "decode") is None, "损坏的 at_most_0=None 不应回退伪造 0.0"
good_vals = dict(bad_vals)
good_vals.pop("at_most_0")
assert ns_sp["vllm_totals"](good_vals, "decode") == (98.0, 1.0)

# 2. vllm_parser_probe: SAFE 拒绝前导连字符 + _family_candidates 仅基于短仓名词边界匹配
import ast, re as _re
pp_tree = ast.parse(pp_src)
pp_nodes = [n for n in pp_tree.body if (isinstance(n, ast.FunctionDef) and n.name == "_family_candidates") or (isinstance(n, ast.Assign) and any(isinstance(t, ast.Name) and t.id == "SAFE" for t in n.targets))]
ns_pp = {"re": _re}
exec(compile(ast.Module(body=pp_nodes, type_ignores=[]), "vllm_parser_probe.py", "exec"), ns_pp)
assert ns_pp["SAFE"].fullmatch("-evil") is None
assert ns_pp["SAFE"].fullmatch("deepseek_r1") is not None
assert ns_pp["_family_candidates"]("user-r1/plain-model") == ((), (), False), "组织名中的 r1 不应误命中 deepseek_r1 家族"
rp, tp, wp = ns_pp["_family_candidates"]("deepseek-ai/deepseek-r1-distill-qwen-32b")
assert "deepseek_r1" in rp, (rp, tp, wp)

print("S62_PROBES_OK")
`
	cmd := exec.Command(py, "-X", "utf8", "-c", check)
	cmd.Stdin = strings.NewReader(mustReadAsset("model_speed_probe.py") + "\n===SPLIT_PROBE===\n" + mustReadAsset("vllm_parser_probe.py"))
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S62_PROBES_OK") {
		t.Fatalf("S62 探针边界修复核验失败: err=%v\n%s", err, string(out))
	}
}
