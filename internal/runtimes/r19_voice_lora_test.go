package runtimes

import (
	"os/exec"
	"strings"
	"testing"
)

// 训练音色：缺权重返回 409 lora_missing；同一音色不重复加载；不带 lora_id 时关闭 LoRA；非 VoxCPM 拒绝。
func TestR19VoxCPMLoraHotSwap(t *testing.T) {
	py, err := exec.LookPath("python")
	if err != nil {
		t.Skip("Python unavailable")
	}
	check := `
import ast, re, sys, tempfile, os
from pathlib import Path
from types import SimpleNamespace
class HTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code; self.detail = detail
root = tempfile.mkdtemp()
os.makedirs(os.path.join(root, "voice-aaaaaaaaaaaa")); open(os.path.join(root, "voice-aaaaaaaaaaaa", "lora_weights.safetensors"), "wb").write(b"x")
os.makedirs(os.path.join(root, "voice-bbbbbbbbbbbb")); open(os.path.join(root, "voice-bbbbbbbbbbbb", "lora_weights.safetensors"), "wb").write(b"x")
scope = dict(HTTPException=HTTPException, Path=Path, Optional=__import__('typing').Optional, Any=object,
             _VOXCPM_LORA_READY=True, _VOXCPM_LORA_CURRENT="", VOICE_LORA_DIR=root)
fns = [n for n in ast.parse(sys.stdin.read()).body if isinstance(n, ast.FunctionDef) and n.name in ("_apply_voxcpm_lora", "_trained_dir")]
exec(compile(ast.Module(body=fns, type_ignores=[]), "x.py", "exec"), scope)
apply = scope["_apply_voxcpm_lora"]
calls = []
class Pipe:
    def load_lora(self, p): calls.append(("load", os.path.basename(p))); return (["k"], [])
    def unload_lora(self): calls.append(("unload",))
    def set_lora_enabled(self, v): calls.append(("enabled", v))
p = Pipe()
try: apply(p, "voice-cccccccccccc")
except HTTPException as e: assert e.status_code == 409 and e.detail == "lora_missing"
else: raise AssertionError("missing lora accepted")
apply(p, "voice-aaaaaaaaaaaa"); apply(p, "voice-aaaaaaaaaaaa")
assert calls.count(("load", "voice-aaaaaaaaaaaa")) == 1, calls
apply(p, None); assert calls[-1] == ("enabled", False)
apply(p, "voice-bbbbbbbbbbbb"); assert ("unload",) in calls and calls[-1] == ("enabled", True)
assert scope["_VOXCPM_LORA_CURRENT"] == "voice-bbbbbbbbbbbb"
scope["_VOXCPM_LORA_READY"] = False
try: apply(p, "voice-aaaaaaaaaaaa")
except HTTPException as e: assert e.status_code == 422
else: raise AssertionError("lora accepted without lora support")
print("LORA_OK")
`
	cmd := exec.Command(py, "-X", "utf8", "-I", "-c", check)
	cmd.Stdin = strings.NewReader(MultimodalServerSource())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "LORA_OK") {
		t.Fatalf("voxcpm lora regression: %v\n%s", err, out)
	}
}
