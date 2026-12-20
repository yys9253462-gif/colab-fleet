package runtimes

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// 克隆音色：参考录音必须真正传进 VoxCPM / OmniVoice / Chatterbox；版本不支持时明确报错而不是悄悄用默认音色。
func TestR18VoiceCloneArgumentsReachModels(t *testing.T) {
	py := requirePythonForTest(t)
	check := `
import ast, base64, inspect, os, re, sys, tempfile
from pathlib import Path
from types import SimpleNamespace
class HTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code; self.detail = detail
def _filter_kwargs_for_callable(fn, raw):
    params = inspect.signature(fn).parameters
    if any(p.kind == inspect.Parameter.VAR_KEYWORD for p in params.values()): return dict(raw)
    return {k: v for k, v in raw.items() if k in params}
scope = dict(HTTPException=HTTPException, _AudReq=object, Any=object, Optional=__import__('typing').Optional,
             Dict=dict, List=list, base64=base64, os=os, tempfile=tempfile, Path=Path,
             _DEFAULT_VOICE_ALIASES={"", "alloy", "default"}, _VOXCPM_LORA_READY=False, _VOXCPM_LORA_CURRENT="", VOICE_LORA_DIR="/nonexistent", _OMNI_PEFT=None, _OMNI_ADAPTERS=[], _QWEN_TRAINED={}, MODEL_DIR="/nonexistent", _LYRICS_TAG_RE=re.compile(r"\[verse\]", re.I),
             _CJK_RE=re.compile(r"[一-鿿]"), _filter_kwargs_for_callable=_filter_kwargs_for_callable,
             _pcm_to_wav_bytes=lambda a, sr: ("wav", a, sr), _build_torch_generator=lambda seed: None)
functions = [n for n in ast.parse(sys.stdin.read()).body if isinstance(n, ast.FunctionDef) and
             n.name in ("_validate_audio_request", "_run_audio_forward_locked", "_reference_wav_path", "_require_clone_kwargs", "_apply_voxcpm_lora", "_run_audio_forward_inner", "_trained_dir", "_omnivoice_adapter", "_qwen_trained_pipe")]
exec(compile(ast.Module(body=functions, type_ignores=[]), "x.py", "exec"), scope)
forward = scope["_run_audio_forward_locked"]
wav = b"RIFF" + b"\x00"*4 + b"WAVE" + b"\x00"*40
def req(**c):
    return SimpleNamespace(**({"input":"你好", "voice":"default", "speed":1.0, "seed":None,
        "reference_audio_b64": base64.b64encode(wav).decode(), "reference_text":"参考文字"} | c))
seen = {}
class Vox:
    tts_model = SimpleNamespace(sample_rate=48000)
    def generate(self, text, reference_wav_path=None, prompt_wav_path=None, prompt_text=None, cfg_value=2.0, inference_timesteps=10):
        seen["vox"] = (reference_wav_path, prompt_wav_path, prompt_text); return [0.0]
forward(Vox(), "voxcpm", req(), None)
assert seen["vox"][0] and seen["vox"][0] == seen["vox"][1] and seen["vox"][2] == "参考文字", seen
assert Path(seen["vox"][0]).read_bytes() == wav
class OldVox:
    tts_model = SimpleNamespace(sample_rate=48000)
    def generate(self, text, cfg_value=2.0, inference_timesteps=10): return [0.0]
try: forward(OldVox(), "voxcpm", req(), None)
except HTTPException as e: assert e.status_code == 422 and "不支持参考录音克隆" in e.detail
else: raise AssertionError("old VoxCPM silently ignored the reference")
class Omni:
    def generate(self, text, speed=1.0, instruct=None, ref_audio=None, ref_text=None):
        seen["omni"] = (ref_audio, ref_text); return [[0.0]]
forward(Omni(), "omnivoice", req(reference_text=None), None)
assert seen["omni"][0] and seen["omni"][1] is None
class Chat:
    sr = 24000
    def generate(self, text, language_id=None, audio_prompt_path=None):
        seen["chat"] = (language_id, audio_prompt_path); return [0.0]
forward(Chat(), "chatterbox", req(), None)
assert seen["chat"][0] == "zh" and seen["chat"][1]
try: forward(object(), "kokoro", req(), None)
except HTTPException as e: assert e.status_code == 422 and "不支持克隆" in e.detail
else: raise AssertionError("kokoro accepted a reference")
try: forward(Vox(), "voxcpm", req(reference_audio_b64="bm90LXdhdg=="), None)
except HTTPException as e: assert e.status_code == 422
else: raise AssertionError("non-WAV reference accepted")
if hasattr(os, "getuid") and os.environ.get("NEXUS_BAD_RUN_DIR"):
    os.environ["NEXUS_RUN_DIR"] = os.environ["NEXUS_BAD_RUN_DIR"]
    try: forward(Vox(), "voxcpm", req(), None)
    except HTTPException as e: assert e.status_code == 422 and "权限" in e.detail
    else: raise AssertionError("0755 NEXUS_RUN_DIR must be rejected")
print("CLONE_OK")
`
	runDir := t.TempDir()
	if err := os.Chmod(runDir, 0o700); err != nil {
		t.Fatalf("收紧测试运行目录权限失败: %v", err)
	}
	badRunDir := t.TempDir()
	if err := os.Chmod(badRunDir, 0o755); err != nil {
		t.Fatalf("设置反例运行目录权限失败: %v", err)
	}
	cmd := exec.Command(py, "-X", "utf8", "-I", "-c", check)
	cmd.Env = []string{"NEXUS_RUN_DIR=" + runDir, "NEXUS_BAD_RUN_DIR=" + badRunDir}
	cmd.Stdin = strings.NewReader(MultimodalServerSource())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "CLONE_OK") {
		t.Fatalf("voice clone path regression: %v\n%s", err, out)
	}
}
