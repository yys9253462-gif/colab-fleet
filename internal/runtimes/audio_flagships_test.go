package runtimes

import (
	"os/exec"
	"strings"
	"testing"
)

func TestAudioFlagshipsEnvProfilesAndLauncher(t *testing.T) {
	cases := []struct {
		modelID     string
		pipeKind    string
		wantProfile string
		wantImport  string
	}{
		{"Qwen/Qwen3-TTS-12Hz-1.7B-Base", "", "qwen-tts", "qwen_tts"},
		{"FunAudioLLM/Fun-CosyVoice3-0.5B-2512", "cosyvoice3", "cosyvoice3", "cosyvoice.cli.cosyvoice"},
		{"IndexTeam/IndexTTS-2.5", "indextts25", "indextts25", "indextts.infer_v2_5"},
		{"OpenMOSS-Team/MOSS-TTS-v1.5", "moss_tts", "moss-tts", "transformers"},
		{"ACE-Step/Ace-Step1.5", "acestep15", "acestep15", "acestep.inference"},
		{"m-a-p/YuE2-3B", "yue2", "yue2", "yue2"},
		{"fishaudio/drama-3-int4", "drama3_sglang_omni", "sglang-omni", "huggingface_hub"},
	}
	for _, tc := range cases {
		profile, verify := ResolveMultimodalEnvProfile("audio", tc.modelID, nil, tc.pipeKind)
		if profile != tc.wantProfile || !strings.Contains(verify, tc.wantImport) {
			t.Errorf("模型 %s 环境解析不符: profile=%q(期望 %q) verify=%q(需含 %q)", tc.modelID, profile, tc.wantProfile, verify, tc.wantImport)
		}
		script, err := RenderMultimodalLauncher(MultimodalParams{
			Modality:     "audio",
			ModelID:      tc.modelID,
			PipelineKind: tc.pipeKind,
			Port:         8090,
		})
		if err != nil {
			t.Fatalf("渲染 %s 启动脚本失败: %v", tc.modelID, err)
		}
		if strings.Contains(script, "0.0.0.0") {
			t.Fatalf("%s 启动脚本禁止包含全网卡 0.0.0.0", tc.modelID)
		}
		if tc.wantProfile == "sglang-omni" {
			if !strings.Contains(script, `exec "$SGL_OMNI_BIN" serve`) || !strings.Contains(script, `--host 127.0.0.1`) {
				t.Fatalf("Drama 3 启动脚本必须以 127.0.0.1 拉起 sgl-omni serve")
			}
			if !strings.Contains(script, "Compute Capability >= 8.0") {
				t.Fatalf("Drama 3 启动脚本必须包含 sm80+ 显卡算力预检")
			}
		}
		if tc.wantProfile == "indextts25" && !strings.Contains(script, "python3.11 python3.10") {
			t.Fatalf("IndexTTS-2.5 启动脚本必须优先选取 Python 3.11/3.10 创建隔离环境")
		}
		if tc.wantProfile == "moss-tts" && strings.Contains(script, "trust_remote_code=True") {
			t.Fatalf("MOSS-TTS 启动脚本禁止硬编码 trust_remote_code=True")
		}
	}
}

func TestAudioFlagshipsPythonAdaptersAndQwen3ASR(t *testing.T) {
	py := requirePythonForTest(t)
	check := `
import ast, io, os, re, sys, tempfile, types
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

src_mm = sys.stdin.read()
sep = "\n===ASR_SPLIT===\n"
mm_code, asr_code = src_mm.split(sep, 1)

# 1. 验证多模态服务端源码可完整编译，并执行真实前沿音频适配分支
ast.parse(mm_code)
ast.parse(asr_code)

class HTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code
        self.detail = detail

# 加载真实常量与函数
mm_ns = {
    "Any": Any, "Dict": Dict, "List": List, "Optional": Optional, "Tuple": Tuple,
    "Path": Path, "os": os, "sys": sys, "re": re, "tempfile": tempfile, "inspect": __import__("inspect"),
    "HTTPException": HTTPException, "_AudReq": object,
    "_DEFAULT_VOICE_ALIASES": {"", "default", "alloy"},
    "_LYRICS_TAG_RE": re.compile(r"\[(?:verse|chorus|bridge|intro|outro)\b", re.I),
    "_CJK_RE": re.compile(r"[\u4e00-\u9fff]"),
    "_pcm_to_wav_bytes": lambda a, sr: f"WAV:{sr}".encode("ascii"),
    "_filter_kwargs_for_callable": lambda fn, kw: dict(kw),
    "_require_clone_kwargs": lambda fn, kw, req, lbl: dict(kw),
}
mm_tree = ast.parse(mm_code)
want_mm = {
    "_AUDIO_CLONE_KINDS", "_AUDIO_SPEED_KINDS", "_AUDIO_DEFAULT_VOICE_KINDS",
    "_AUDIO_STEPS_KINDS", "_AUDIO_SEED_KINDS", "_AUDIO_MUSIC_KINDS",
    "_AUDIO_REQUIRED_REF_KINDS", "_is_qwen_tts_base_repo", "_detect_audio_flagship_kind",
    "_extract_music_prompt_and_lyrics", "_concat_wav_chunks", "_run_qwen_tts_base_clone",
    "_run_audio_flagship_inner",
}
selected = []
for node in mm_tree.body:
    if isinstance(node, ast.FunctionDef) and node.name in want_mm:
        selected.append(node)
    elif isinstance(node, ast.Assign) and any(isinstance(t, ast.Name) and t.id in want_mm for t in node.targets):
        selected.append(node)
exec(compile(ast.Module(body=selected, type_ignores=[]), "mm_flagships.py", "exec"), mm_ns)

assert mm_ns["_is_qwen_tts_base_repo"]("Qwen/Qwen3-TTS-12Hz-1.7B-Base") is True
assert mm_ns["_is_qwen_tts_base_repo"]("Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice") is False
assert mm_ns["_detect_audio_flagship_kind"]("", "FunAudioLLM/Fun-CosyVoice3-0.5B-2512") == "cosyvoice3"
assert mm_ns["_detect_audio_flagship_kind"]("", "IndexTeam/IndexTTS-2.5") == "indextts25"
assert mm_ns["_detect_audio_flagship_kind"]("", "OpenMOSS-Team/MOSS-TTS-v1.5") == "moss_tts"
assert mm_ns["_detect_audio_flagship_kind"]("", "ACE-Step/Ace-Step1.5") == "acestep15"
assert mm_ns["_detect_audio_flagship_kind"]("", "m-a-p/YuE2-3B") == "yue2"
assert mm_ns["_detect_audio_flagship_kind"]("", "fishaudio/drama-3-int4") == "drama3_sglang_omni"

def make_req(**kw):
    base = {"input": "你好世界", "voice": "default", "speed": 1.0, "seed": None}
    base.update(kw)
    return types.SimpleNamespace(**base)

# 2. Qwen3-TTS Base：无参考录音报 422；有录音无文本启用 x_vector_only_mode=True；有文本传 ref_text
calls = []
qbase_pipe = types.SimpleNamespace(
    generate_voice_clone=lambda **kw: (calls.append(kw) or [[0.1, 0.2]], 24000)
)
try:
    mm_ns["_run_audio_flagship_inner"](qbase_pipe, "qwen_tts_base", make_req(), None, None, "")
    raise AssertionError("Qwen3-TTS Base 缺少参考录音未报 422")
except HTTPException as exc:
    assert exc.status_code == 422
assert mm_ns["_run_audio_flagship_inner"](qbase_pipe, "qwen_tts_base", make_req(), None, "/tmp/ref.wav", "") == b"WAV:24000"
assert calls[-1]["x_vector_only_mode"] is True and calls[-1]["ref_audio"] == "/tmp/ref.wav"
assert mm_ns["_run_audio_flagship_inner"](qbase_pipe, "qwen_tts_base", make_req(), None, "/tmp/ref.wav", "参考台词") == b"WAV:24000"
assert calls[-1]["ref_text"] == "参考台词" and "x_vector_only_mode" not in calls[-1]

# 3. CosyVoice3 三路路由（zero_shot / cross_lingual / instruct2）
class FakeNP:
    float32 = float
    @staticmethod
    def asarray(x, dtype=None):
        arr = list(x)
        return types.SimpleNamespace(ndim=1, size=len(arr), data=arr)
    @staticmethod
    def concatenate(xs, axis=0):
        out = []
        for x in xs: out.extend(x.data)
        return out
sys.modules["numpy"] = FakeNP
cv_calls = []
cv_pipe = types.SimpleNamespace(
    sample_rate=24000,
    inference_zero_shot=lambda t, p, r, stream=False: (cv_calls.append(("zero", p)) or [{"tts_speech": [0.1]}]),
    inference_cross_lingual=lambda t, r, stream=False: (cv_calls.append(("cross", t)) or [{"tts_speech": [0.2]}]),
    inference_instruct2=lambda t, p, r, stream=False: (cv_calls.append(("ins", p)) or [{"tts_speech": [0.3]}]),
)
assert mm_ns["_run_audio_flagship_inner"](cv_pipe, "cosyvoice3", make_req(), None, "/tmp/ref.wav", "原文") == b"WAV:24000"
assert mm_ns["_run_audio_flagship_inner"](cv_pipe, "cosyvoice3", make_req(), None, "/tmp/ref.wav", "") == b"WAV:24000"
assert mm_ns["_run_audio_flagship_inner"](cv_pipe, "cosyvoice3", make_req(voice="请用广东话表达"), None, "/tmp/ref.wav", "") == b"WAV:24000"
assert [c[0] for c in cv_calls] == ["zero", "cross", "ins"]
assert "<|endofprompt|>" in cv_calls[0][1] and "广东话" in cv_calls[2][1]

# 4. IndexTTS-2.5 语速映射 duration_factor & 自动中英文 lang
idx_calls = []
def fake_idx_infer(**kw):
    idx_calls.append(kw)
    Path(kw["output_path"]).write_bytes(b"RIFF" + b"\x00" * 60)
idx_pipe = types.SimpleNamespace(infer=fake_idx_infer)
wav_idx = mm_ns["_run_audio_flagship_inner"](idx_pipe, "indextts25", make_req(speed=2.0, input="你好"), None, "/tmp/ref.wav", "")
assert wav_idx.startswith(b"RIFF") and idx_calls[0]["lang"] == "ZH" and idx_calls[0]["duration_factor"] == 0.5
wav_idx_en = mm_ns["_run_audio_flagship_inner"](idx_pipe, "indextts25", make_req(speed=1.0, input="hello"), None, "/tmp/ref.wav", "")
assert idx_calls[1]["lang"] == "EN" and "duration_factor" not in idx_calls[1]

# 5. ACE-Step 1.5 生成参数映射 & YuE2 48kHz 立体声
ace_mod = types.ModuleType("acestep")
ace_inf = types.ModuleType("acestep.inference")
class FakeParams:
    def __init__(self, **kw): self.kw = kw
class FakeConfig:
    def __init__(self, **kw): self.kw = kw
ace_calls = []
def fake_gen_music(dit_h, llm_h, params, cfg, save_dir=None):
    ace_calls.append((params.kw, cfg.kw))
    out = Path(save_dir) / "song.wav"
    out.write_bytes(b"RIFF" + b"\x00" * 50)
    return types.SimpleNamespace(success=True, audios=[{"path": str(out)}], error=None)
ace_inf.GenerationParams = FakeParams
ace_inf.GenerationConfig = FakeConfig
ace_inf.generate_music = fake_gen_music
sys.modules["acestep"] = ace_mod
sys.modules["acestep.inference"] = ace_inf
wav_ace = mm_ns["_run_audio_flagship_inner"]({"dit": object(), "llm": None}, "acestep15", make_req(voice="synthwave 120 BPM", input="夜色降临", seed=42), 12, None, "")
assert wav_ace.startswith(b"RIFF") and ace_calls[0][0]["inference_steps"] == 12 and ace_calls[0][0]["seed"] == 42 and ace_calls[0][1]["audio_format"] == "wav"

yue_calls = []
yue_pipe = lambda **kw: (yue_calls.append(kw) or types.SimpleNamespace(audio=[0.1, -0.1], sample_rate=48000))
assert mm_ns["_run_audio_flagship_inner"](yue_pipe, "yue2", make_req(voice="folk acoustic", input="[chorus]\n飞向明天", seed=7), None, None, "") == b"WAV:48000"
assert yue_calls[0]["cot"] == "full" and yue_calls[0]["seed"] == 7 and yue_calls[0]["style"] == "folk acoustic"

# 6. Qwen3-ASR 三路模式解析与原生推理
asr_ns = {"os": os, "sys": sys}
asr_tree = ast.parse(asr_code)
want_asr = {"resolve_asr_mode", "load_qwen3_asr_engine", "run_qwen3_asr_infer"}
asr_nodes = [n for n in asr_tree.body if isinstance(n, ast.FunctionDef) and n.name in want_asr]
exec(compile(ast.Module(body=asr_nodes, type_ignores=[]), "transcription_qwen3.py", "exec"), asr_ns)
assert asr_ns["resolve_asr_mode"](True) == "whisper"
assert asr_ns["resolve_asr_mode"](False) == "sensevoice"
assert asr_ns["resolve_asr_mode"]("qwen3_asr") == "qwen3_asr"
assert asr_ns["resolve_asr_mode"](None, {"NEXUS_ASR": "qwen3_asr"}) == "qwen3_asr"

sf_mod = types.ModuleType("soundfile")
sf_mod.write = lambda p, d, sr, format="WAV", subtype="PCM_16": Path(p).write_bytes(b"WAVDATA")
sys.modules["soundfile"] = sf_mod
asr_ns["resolve_private_temp_dir"] = lambda: Path(tempfile.gettempdir())
class FakeInputs(dict):
    def to(self, dev, dt): return self
class FakeIDs:
    def __init__(self, cols): self.shape = (1, cols)
    def __getitem__(self, sl): return FakeIDs(3)
class FakeProc:
    def apply_transcription_request(self, audio):
        assert Path(audio).is_file()
        return FakeInputs(input_ids=FakeIDs(2))
    def decode(self, ids, return_format="raw"):
        assert return_format == "transcription_only"
        return ["测试中文转写成功"]
class FakeModel:
    device = "cpu"
    dtype = "fp32"
    def generate(self, **kw): return FakeIDs(5)
txt, chunks = asr_ns["run_qwen3_asr_infer"]((FakeProc(), FakeModel()), [0.0, 0.0], 16000)
assert txt == "测试中文转写成功" and chunks is None
print("ALL_AUDIO_FLAGSHIPS_OK")
`
	cmd := exec.Command(py, "-X", "utf8", "-c", check)
	cmd.Stdin = strings.NewReader(MultimodalServerSource() + "\n===ASR_SPLIT===\n" + TranscriptionServer())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("前沿音频旗舰与 Qwen3-ASR Python 沙盒单测失败: %v\n%s", err, out)
	}
}
