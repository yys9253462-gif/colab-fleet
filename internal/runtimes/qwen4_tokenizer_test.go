package runtimes

import (
	"os/exec"
	"strings"
	"testing"
)

func qwenLauncher(t *testing.T, repo, quant string) string {
	t.Helper()
	s, err := RenderVLLMLauncher(VLLMParams{ModelID: repo, Port: 8000, MaxModelLen: 819200, SelectedQuant: quant})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestQwen4CompatibleTokenizerLaunch(t *testing.T) {
	for _, q := range []string{"bf16", Qwen4NativeKVProfile, "fp8"} {
		s := qwenLauncher(t, Qwen4NativeKVModel, q)
		if !strings.Contains(s, "--tokenizer-mode hf") || !strings.Contains(s, "tokenizer-compat/tokenizer.json") {
			t.Errorf("%s 原生架构通过后仍会从缺少常规分词文件的根目录启动", q)
			continue
		}
		if strings.Contains(s, "--trust-remote-code") || !strings.Contains(s, `export NEXUS_VLLM_MAX_LEN="819200"`) {
			t.Fatal("不得开放远端代码或改变请求的上下文")
		}
		if q == Qwen4NativeKVProfile && !strings.Contains(s, "--kv-cache-dtype nvfp4") {
			t.Error("丢失缓存量化参数")
		}
	}
	for _, id := range []string{"other/Qwen4-35B-A3B-Uncensored", "Qwen/Qwen4-35B-A3B-FP8", "org/example"} {
		if s := qwenLauncher(t, id, "bf16"); strings.Contains(s, "--tokenizer-mode hf") || strings.Contains(s, "__NEXUS_QWEN4_COMPAT__") {
			t.Errorf("不应修改 %s 的分词器", id)
		}
	}
}

// 运行渲染后的 Bash，架构已经通过，使用带空格的临时路径，检查送往 vLLM 的实际参数。
func TestQwen4TokenizerRunnerArgs(t *testing.T) {
	var bash string
	for _, p := range []string{`C:\Program Files\Git\bin\bash.exe`, "bash"} {
		if b, e := exec.LookPath(p); e == nil {
			bash = b
			break
		}
	}
	if bash == "" {
		t.Skip("需要 Bash")
	}
	s := qwenLauncher(t, Qwen4NativeKVModel, "bf16")
	begin := strings.Index(s, "NEXUS_VLLM_TOKENIZER_ARGS=()")
	end := strings.Index(s, "# 阶段 C")
	run := strings.Index(s, "exec python3 -m vllm.entrypoints.openai.api_server")
	if begin < strings.Index(s, "__NEXUS_MAX_LEN_CLAMP__") || begin < 0 || end <= begin || run <= end {
		t.Fatal("不能把分词器校验放在架构异常升级分支内")
	}
	tail := strings.SplitN(s[run:], "\n__NEXUS_VLLM_RUNNER__", 2)[0]
	tail = strings.Replace(tail, "exec python3 -m vllm.entrypoints.openai.api_server", "capture", 1)
	body := `set -e
NEXUS_CHECK_MODEL_ID="OpenUncensored/Qwen4-35B-A3B-Uncensored"
NEXUS_VLLM_PORT=8000
NEXUS_VLLM_MAX_LEN=819200
NEXUS_VLLM_PARSER_ARGS="--enable-auto-tool-choice --tool-call-parser qwen4"
python3(){ cat >/dev/null; if [ "$result" != 0 ]; then return 1;fi;printf '%s\n' 'cache with spaces/tokenizer-compat'; }
capture(){ printf 'ARG:%s\n' "$@"; }
mkdir -p 'cache with spaces/tokenizer-compat'
result=$1
` + s[begin:end] + tail + "\n"
	for _, state := range []string{"0", "1"} {
		cmd := exec.Command(bash, "--noprofile", "--norc", "-s", "--", state)
		cmd.Dir = t.TempDir()
		cmd.Stdin = strings.NewReader(body)
		out, err := cmd.CombinedOutput()
		if state == "1" {
			if err == nil || strings.Contains(string(out), "ARG:") {
				t.Error("预检失败后不应继续启动引擎")
			}
			continue
		}
		if err != nil {
			t.Fatalf("启动参数执行失败 %v: %s", err, out)
		}
		for _, arg := range []string{"--model", Qwen4NativeKVModel, "819200", "--tokenizer", "cache with spaces/tokenizer-compat", "--tokenizer-mode", "hf", "--chat-template", "cache with spaces/tokenizer-compat/chat_template.jinja", "--enable-auto-tool-choice", "--tool-call-parser", "qwen4"} {
			if !strings.Contains(string(out), "ARG:"+arg+"\n") {
				t.Errorf("缺少独立参数 %s", arg)
			}
		}
	}
}

// 用本地替身跑启动器中的 Python，不需要联网、安装模型或依赖全局 Python 包。
func TestQwen4TokenizerPreflight(t *testing.T) {
	python, err := exec.LookPath("python")
	if err != nil {
		python, err = exec.LookPath("python3")
		if err != nil {
			t.Skip("需要 Python 3")
		}
	}
	s := qwenLauncher(t, Qwen4NativeKVModel, "bf16")
	_, rest, ok := strings.Cut(s, "<<'__NEXUS_QWEN4_COMPAT__'\n")
	code, _, closed := strings.Cut(rest, "\n__NEXUS_QWEN4_COMPAT__")
	if !ok || !closed {
		t.Fatal("缺少兼容分词器预检")
	}
	const check = `
import sys, types, io, contextlib, hashlib
from pathlib import Path

ns = {"__name__": "test"}
exec(sys.stdin.buffer.read().decode("utf-8"), ns)
root = Path.cwd()
folder = root / "tokenizer-compat"
folder.mkdir()
names = {"tokenizer-compat/" + n for n in ("tokenizer.json", "tokenizer_config.json", "chat_template.jinja", "merges.txt", "vocab.json")}
assert names == set(ns["FILES"])
for name in names:
    ns["FILES"][name] = hashlib.sha256(name.encode()).hexdigest()
def download(**opts):
    calls.append(opts)
    if opts.get("local_files_only"):
        if phase == "cold":
            raise FileNotFoundError
    else:
        if phase == "network":
            raise OSError("private details")
        if phase != "checksum":
            for name in names:
                (root / name).write_bytes(name.encode())
    return str(root)
class FakeTokenizer:
    is_fast = True
    chat_template = "template"
    @classmethod
    def from_pretrained(cls, path, **opts):
        assert Path(path) == folder and opts["local_files_only"] and opts["trust_remote_code"] is False
        return cls()
    def encode(self, text, **kwargs):
        return text.encode()
    def decode(self, encoded):
        return encoded.decode()
    def apply_chat_template(self, messages, **kwargs):
        if phase == "load":
            raise ValueError("private details")
        return messages[0]["content"]
sys.modules["transformers"] = types.SimpleNamespace(AutoTokenizer=FakeTokenizer)
sys.modules["huggingface_hub"] = types.SimpleNamespace(snapshot_download=download)
for phase, expected in [("cold", ""), ("cached", ""), ("load", "加载失败"),
                        ("network", "无法下载"), ("checksum", "文件校验失败"), ("repair", "")]:
    if phase == "network":
        (folder / "tokenizer.json").write_bytes(b"corrupt")
    calls = []
    output = io.StringIO()
    with contextlib.redirect_stdout(output):
        try:
            ns["main"]()
        except SystemExit as e:
            assert expected and expected in str(e) and "private details" not in str(e)
            assert not output.getvalue()
        else:
            assert not expected and output.getvalue().strip() == str(folder)
    assert calls[0]["local_files_only"] and len(calls) == (1 if phase in ("cached", "load") else 2)
    for call in calls:
        assert call["repo_id"] == "OpenUncensored/Qwen4-35B-A3B-Uncensored"
        assert call["revision"] == "0b86787a3396095bc19ab2746ac58040ee53cc01"
        assert call["token"] is False and set(call["allow_patterns"]) == names
    if len(calls) > 1:
        assert calls[1]["force_download"] == (phase != "cold")

# 融合回归 1（隐患 B）：tokenizer-compat 残留杂文件时，重拉自动清理杂文件并校验通过，不再永久死锁。
(folder / "stray_garbage.tmp").write_bytes(b"junk")
calls = []
phase = "repair"
out2 = io.StringIO()
with contextlib.redirect_stdout(out2):
    ns["main"]()
assert out2.getvalue().strip() == str(folder)
assert not (folder / "stray_garbage.tmp").exists()

# 融合回归 2（隐患 A）：匿名下载遇限流失败且配置了 HF_TOKEN 时自动带令牌重试成功，无配置不泄漏。
import os
(folder / "tokenizer.json").write_bytes(b"corrupt")
calls = []
def download_fallback(**opts):
    calls.append(opts)
    if opts.get("local_files_only"):
        return str(root)
    if opts.get("token") is False:
        raise OSError("429 rate limited")
    for name in names:
        (root / name).write_bytes(name.encode())
    return str(root)
sys.modules["huggingface_hub"] = types.SimpleNamespace(snapshot_download=download_fallback)
os.environ["HF_TOKEN"] = "hf_fake_retry_token_test_only"
try:
    out3 = io.StringIO()
    with contextlib.redirect_stdout(out3):
        ns["main"]()
    assert out3.getvalue().strip() == str(folder)
    assert len(calls) == 3 and calls[1]["token"] is False and calls[2]["token"] == "hf_fake_retry_token_test_only"
finally:
    os.environ.pop("HF_TOKEN", None)
`
	cmd := exec.Command(python, "-I", "-B", "-X", "utf8", "-c", check)
	cmd.Dir = t.TempDir()
	cmd.Stdin = strings.NewReader(code)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("分词器预检失败 %v: %s", err, out)
	}
}
