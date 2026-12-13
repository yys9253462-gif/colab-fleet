package runtimes

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

func TestAuditRuntimeGuards(t *testing.T) {
	mm := mustReadAsset("multimodal_launcher.sh")
	vl := mustReadAsset("vllm_launcher.sh")
	for name, ok := range map[string]bool{
		"宿主机探测":    !strings.Contains(mm, "NEXUS_SYS_TORCH_VER=$(python3"),
		"依赖通配符":    strings.Contains(mm, "set -f") && strings.Contains(vl, "set -f"),
		"远端代码默认禁用": !strings.Contains(vl, "\n  --trust-remote-code "),
		"夜间包失败不标记": !strings.Contains(vl, "\n    __nexus_install_nightly_vllm\n    NEXUS_NIGHTLY_DONE=1"),
		"下载前检查跳转":  !strings.Contains(vl, "r=u.urlopen(sys.argv[1]"),
		"视频参考图":    strings.Contains(mustReadAsset("multimodal_video_image.py"), "req.image_url"),
		"启动诊断":     strings.Contains(mustReadAsset("health_probe.sh"), "OOMKilled"),
		"启动路径":     strings.Contains(mustReadAsset("gguf_installer.py"), "shlex.quote"),
	} {
		if !ok {
			t.Errorf("%s 约束未满足", name)
		}
	}
}
func TestAuditVoicePathAndCache(t *testing.T) {
	py, err := exec.LookPath("python")
	if err != nil {
		t.Skip("缺少 Python")
	}
	cmd := exec.Command(py, "-I", "-c", `
import sys,ast,tempfile,os,base64
from pathlib import Path
from types import SimpleNamespace
from typing import Optional
_AudReq=object
class HTTPException(Exception):
 def __init__(self,status_code,detail): self.status_code=status_code
fns=[n for n in ast.parse(sys.stdin.buffer.read().decode('utf-8')).body if getattr(n,"name",None) in ("_trained_dir","_reference_wav_path")]
exec(compile(ast.Module(body=fns,type_ignores=[]),"audio","exec"))
with tempfile.TemporaryDirectory() as td:
 tempfile.tempdir=td
 VOICE_LORA_DIR=td
 try:_trained_dir("invalid","model.safetensors")
 except HTTPException as ex:assert ex.status_code==422
 else:raise AssertionError
 for n in range(40):
  raw=b"RIFF"+b"0000WAVE"+bytes([n])*36
  _reference_wav_path(SimpleNamespace(reference_audio_b64=base64.b64encode(raw)))
 assert len(list(Path(td,"nexus_voice_refs").glob("*.wav")))<=32
`)
	cmd.Env = append(os.Environ(), "PYTHONUTF8=1")
	cmd.Stdin = strings.NewReader(mustReadAsset("multimodal_voices.py"))
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("语音边界未通过 %s", b)
	}
}

func TestAuditSubtitleTimecodes(t *testing.T) {
	py, e := exec.LookPath("python")
	if e != nil {
		t.Skip("缺少 Python")
	}
	cmd := exec.Command(py, "-I", "-c", `import sys
scope={"__name__":"test"}
exec(sys.stdin.buffer.read().decode('utf-8'),scope)
f=scope["subtitle"]
assert f("你好", 1.25, [],False)=="1\n00:00:00,000 --> 00:00:01,250\n你好\n\n"
assert f("你好", 1.25,[{"timestamp":[0.25,None],"text":"你好"}],True)=="WEBVTT\n\n00:00:00.250 --> 00:00:01.250\n你好\n\n"
`)
	cmd.Stdin = strings.NewReader(TranscriptionServer())
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("字幕校验失败 %s", b)
	}
}

func TestAuditPinnedDiffusers(t *testing.T) {
	s := mustReadAsset("multimodal_launcher.sh")
	pin := regexp.MustCompile(`diffusers\.git@[0-9a-f]{40}`)
	if !pin.MatchString(s) || strings.Contains(s, "diffusers.git\"") {
		t.Error("按需升级依赖没有固定来源版本")
	}
}
