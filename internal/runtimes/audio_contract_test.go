package runtimes

import (
	"os/exec"
	"strings"
	"testing"
)

func TestSpeechFormatAndPerModelControls(t *testing.T) {
	py := requirePythonForTest(t)
	// Run actual adapters on recording CPU fixtures without CUDA or network.
	check := `
import ast, re, sys
from pathlib import Path
from types import SimpleNamespace
class HTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code
        self.detail = detail
scope = dict(Path=__import__("pathlib").Path, HTTPException=HTTPException, _AudReq=object, Any=object, Optional=__import__('typing').Optional,
             Dict=__import__('typing').Dict, List=__import__('typing').List,
             MODALITY="audio", _gen_audio_impl=object(), _run_on_gpu_thread=lambda fn, req: "dispatched",
             _DEFAULT_VOICE_ALIASES={"", "alloy", "default"}, _VOXCPM_LORA_READY=False, _VOXCPM_LORA_CURRENT="", VOICE_LORA_DIR="/nonexistent", _OMNI_PEFT=None, _OMNI_ADAPTERS=[], _QWEN_TRAINED={}, MODEL_DIR="/nonexistent", _LYRICS_TAG_RE=re.compile(r"\[verse\]", re.I),
             _pcm_to_wav_bytes=lambda a, sr: b"wav", _build_torch_generator=lambda seed: None)
functions = [n for n in ast.parse(sys.stdin.read()).body if isinstance(n, ast.FunctionDef) and
             n.name in ("gen_audio", "_validate_audio_request", "_run_audio_forward_locked", "_resolve_qwen_tts_speaker", "_reference_wav_path", "_require_clone_kwargs", "_apply_voxcpm_lora", "_run_audio_forward_inner", "_trained_dir", "_omnivoice_adapter", "_qwen_trained_pipe")]
for fn in functions: fn.decorator_list = []
exec(compile(ast.Module(body=functions, type_ignores=[]), "embedded_audio.py", "exec"), scope)
def req(**changes):
    return SimpleNamespace(**({"response_format":"wav", "input":"hello", "voice":"alloy", "speed":1.0, "seed":None,
                               "reference_audio_b64":None, "reference_text":None} | changes))
def must_reject(fn, *args):
    try: fn(*args)
    except HTTPException as exc: assert exc.status_code == 422
    else: raise AssertionError("unsupported parameter reached the model")
endpoint = scope["gen_audio"]
forward = scope["_run_audio_forward_locked"]
assert endpoint(req()) == "dispatched"
must_reject(endpoint, req(response_format="mp3"))
for kind in ("voxcpm", "qwen_tts", "chatterbox", "modular_minimax_music3"):
    must_reject(forward, None, kind, req(speed=1.5), None)
for kind in ("voxcpm", "f5_tts", "chatterbox"):
    must_reject(forward, None, kind, req(voice="custom speaker"), None)
for kind in ("kokoro", "f5_tts", "omnivoice"):
    must_reject(forward, None, kind, req(seed=1), None)
    must_reject(forward, None, kind, req(), 2)
speakers = SimpleNamespace(get_supported_speakers=lambda:["Vivian", "Ryan"])
assert scope["_resolve_qwen_tts_speaker"](speakers, "Ryan") == "Ryan"
must_reject(scope["_resolve_qwen_tts_speaker"], speakers, "unknown")
calls = []
def song(**kw):
    calls.append(kw)
    return {"audios":[[0.0]]}
assert forward(song, "modular_minimax_music3", req(voice="indie folk", input="[verse]\nhello"), 3) == b"wav"
assert calls[0]["prompt"] == "indie folk" and calls[0]["lyrics"] == "[verse]\nhello"
assert calls[0]["num_inference_steps"] == 3 and "speed" not in calls[0]
# Exercise Kokoro's actual segment handling without installing its model or numpy in CI.
class Segment(list):
    def reshape(self, *_): return self
    @property
    def size(self): return len(self)
sys.modules["numpy"] = SimpleNamespace(asarray=lambda values, dtype: Segment(values), float32=float,
                                      concatenate=lambda chunks: sum((list(c) for c in chunks), []))
scope["_CJK_RE"] = re.compile(r"[\u4e00-\u9fff]")
scope["_pcm_to_wav_bytes"] = lambda samples, rate: (samples, rate)
for segments in ([], [None], [None, []]):
    try: forward(lambda *a, **kw: [("", "", v) for v in segments], "kokoro", req(), None)
    except HTTPException as exc: assert exc.status_code == 502 and "采样" in exc.detail
    else: raise AssertionError("empty Kokoro output was represented as audio")
assert forward(lambda *a, **kw: [("", "", None), ("", "", [0.0])], "kokoro", req(), None) == ([0.0], 24000)
`
	cmd := exec.Command(py, "-X", "utf8", "-c", check)
	cmd.Stdin = strings.NewReader(MultimodalServerSource())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("audio capability regression: %v\n%s", err, out)
	}
}
