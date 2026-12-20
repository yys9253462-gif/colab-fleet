package runtimes

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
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
	// 已逐字节校验过 tokenizer-compat 五文件哈希的官方 Qwen4-35B-A3B-FP8（禁用远端代码时）也须启用兼容分词器，
	// 避免因根目录仅有 tiktoken.model 与 auto_map 触发慢分词器转换失败。
	fp8Script := qwenLauncher(t, Qwen4OfficialFP8Model, "fp8")
	if !strings.Contains(fp8Script, "--tokenizer-mode hf") || !strings.Contains(fp8Script, Qwen4OfficialFP8Revision) || !strings.Contains(fp8Script, "tokenizer-compat/tokenizer.json") {
		t.Error("Qwen/Qwen4-35B-A3B-FP8 禁用远端代码时必须启用已验签的兼容分词器")
	}
	if strings.Contains(fp8Script, "--trust-remote-code") {
		t.Fatal("Qwen/Qwen4-35B-A3B-FP8 不得默认开启 --trust-remote-code")
	}
	for _, id := range []string{"other/Qwen4-35B-A3B-Uncensored", "org/example"} {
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

func TestVLLMHFLaunchAuth(t *testing.T) {
	bash := findBashForR29Test(t)
	for _, tc := range []struct{ token, expected string }{{"", "0"}, {"configured", "1"}} {
		s, err := RenderVLLMLauncher(VLLMParams{ModelID: Qwen4NativeKVModel, HFToken: tc.token})
		if err != nil {
			t.Fatal(err)
		}
		start, end := strings.Index(s, "NEXUS_HF_ENDPOINT="), strings.Index(s, `_nh="${HOME:-}"`)
		if start < 0 || end <= start {
			t.Fatal("启动器缺少模型仓库初始化")
		}
		script := `export NEXUS_HF_AUTH=1 HF_TOKEN=ambient HUGGING_FACE_HUB_TOKEN=ambient
` + s[start:end] + `
bash --noprofile --norc -c 'printf "%s" "$NEXUS_HF_AUTH"; if [ "$NEXUS_HF_AUTH" = 1 ]; then [ "$HF_TOKEN" = configured ]; fi'
`
		cmd := exec.Command(bash, "--noprofile", "--norc", "-s")
		cmd.Env = []string{}
		cmd.Dir = t.TempDir()
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.CombinedOutput(); err != nil || string(out) != tc.expected {
			t.Fatalf("启动器授权标记应为 %s，实际 %q，执行结果 %v", tc.expected, out, err)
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
	_, weightBody, ok := strings.Cut(s, "<<'__NEXUS_WEIGHT_PROGRESS__' 2>/dev/null &\n")
	weights, _, closed := strings.Cut(weightBody, "\n__NEXUS_WEIGHT_PROGRESS__")
	if !ok || !closed {
		t.Fatal("缺少权重观察脚本")
	}
	fixture, err := filepath.Abs(filepath.Join("testdata", "vllm_hf.py"))
	if err != nil {
		t.Fatal(err)
	}
	input, err := json.Marshal(map[string]string{"tokenizer": code, "weights": weights})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(python, "-I", "-B", "-X", "utf8", fixture, "-v")
	cmd.Dir = t.TempDir()
	cmd.Env = []string{}
	cmd.Stdin = strings.NewReader(string(input))
	out, err := cmd.CombinedOutput()
	t.Logf("离线分词器与权重清单检查\n%s", out)
	if err != nil {
		t.Fatalf("分词器预检失败 %v", err)
	}
}
