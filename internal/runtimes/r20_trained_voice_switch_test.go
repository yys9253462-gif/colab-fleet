package runtimes

import (
	"os/exec"
	"strings"
	"testing"
)

// OmniVoice：首个训练音色包裹 PeftModel，之后 load_adapter/set_adapter，最多缓存 3 个；不带 lora_id 时关闭适配器。
// Qwen3-TTS：训练模型按需加载、复用部署模型的分词器文件、最多缓存 2 个。
func TestR20TrainedVoiceSwitching(t *testing.T) {
	py, err := exec.LookPath("python")
	if err != nil {
		t.Skip("Python unavailable")
	}
	check := `
import ast, sys, os, tempfile, types, contextlib
from pathlib import Path
class HTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code; self.detail = detail
root = tempfile.mkdtemp(); base = tempfile.mkdtemp()
for n in ["vocab.json", "merges.txt", "tokenizer_config.json"]: open(os.path.join(base, n), "w").write("{}")
os.makedirs(os.path.join(base, "speech_tokenizer"))
for i in "abcde":
    d = os.path.join(root, "voice-" + i * 12); os.makedirs(d)
    open(os.path.join(d, "adapter_model.safetensors"), "wb").write(b"x")
    open(os.path.join(d, "model.safetensors"), "wb").write(b"x"); open(os.path.join(d, "config.json"), "w").write("{}")
calls = []
class FakePeft:
    def __init__(self): self.adapters = []
    @classmethod
    def from_pretrained(cls, model, path, adapter_name):
        p = cls(); p.adapters.append(adapter_name); calls.append(("wrap", adapter_name)); return p
    def load_adapter(self, path, adapter_name): self.adapters.append(adapter_name); calls.append(("load", adapter_name))
    def set_adapter(self, n): calls.append(("set", n))
    def delete_adapter(self, n): self.adapters.remove(n); calls.append(("del", n))
    @contextlib.contextmanager
    def disable_adapter(self):
        calls.append(("disable",)); yield
sys.modules["peft"] = types.SimpleNamespace(PeftModel=FakePeft)
loads = []
class FakeQwen:
    @classmethod
    def from_pretrained(cls, path, **kw): loads.append(path); return cls()
sys.modules["qwen_tts"] = types.SimpleNamespace(Qwen3TTSModel=FakeQwen)
sys.modules["torch"] = types.SimpleNamespace(cuda=types.SimpleNamespace(empty_cache=lambda: None))
scope = dict(HTTPException=HTTPException, Path=Path, Optional=__import__('typing').Optional, Any=object,
             VOICE_LORA_DIR=root, MODEL_DIR=base, _OMNI_PEFT=None, _OMNI_ADAPTERS=[], _QWEN_TRAINED={}, _pick_torch_dtype=lambda: None)
fns = [n for n in ast.parse(sys.stdin.read()).body if isinstance(n, ast.FunctionDef) and n.name in ("_trained_dir", "_omnivoice_adapter", "_qwen_trained_pipe")]
exec(compile(ast.Module(body=fns, type_ignores=[]), "x.py", "exec"), scope)
oa, qp = scope["_omnivoice_adapter"], scope["_qwen_trained_pipe"]
with oa(None, None): pass
assert calls == [], calls
for i in "abcd":
    with oa(None, "voice-" + i * 12): pass
assert calls[0] == ("wrap", "voice-aaaaaaaaaaaa") and ("del", "voice-aaaaaaaaaaaa") in calls, calls
assert scope["_OMNI_PEFT"].adapters == ["voice-bbbbbbbbbbbb", "voice-cccccccccccc", "voice-dddddddddddd"], scope["_OMNI_PEFT"].adapters
with oa(None, "voice-bbbbbbbbbbbb"): pass
assert calls[-1] == ("set", "voice-bbbbbbbbbbbb") and calls.count(("load", "voice-bbbbbbbbbbbb")) == 1
with oa(None, None): pass
assert calls[-1] == ("disable",)
try: oa(None, "voice-ffffffffffff")
except HTTPException as e: assert e.status_code == 409
else: raise AssertionError("missing adapter accepted")
qp("voice-aaaaaaaaaaaa"); qp("voice-aaaaaaaaaaaa")
assert len(loads) == 1, loads
assert os.path.isdir(os.path.join(root, "voice-aaaaaaaaaaaa", "speech_tokenizer")) and os.path.exists(os.path.join(root, "voice-aaaaaaaaaaaa", "vocab.json"))
qp("voice-bbbbbbbbbbbb"); qp("voice-cccccccccccc")
assert list(scope["_QWEN_TRAINED"].keys()) == ["voice-bbbbbbbbbbbb", "voice-cccccccccccc"], list(scope["_QWEN_TRAINED"])
print("SWITCH_OK")
`
	cmd := exec.Command(py, "-X", "utf8", "-I", "-c", check)
	cmd.Stdin = strings.NewReader(MultimodalServerSource())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "SWITCH_OK") {
		t.Fatalf("trained voice switching regression: %v\n%s", err, out)
	}
}
