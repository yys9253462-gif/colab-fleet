package runtimes

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// TestS54P255Qwen4TokenizerIsolatesUnderlyingFD1 验证 P2-55：
// 在真实 bash + python3 子进程下，即使原生扩展在 prepare/preflight 阶段直接向底层 fd 1 写入噪声日志，
// 也不得污染 NEXUS_QWEN4_DIR 或触发缓存目录无效误杀。
func TestS54P255Qwen4TokenizerIsolatesUnderlyingFD1(t *testing.T) {
	bashBin := findBashForR29Test(t)
	if runtime.GOOS == "windows" {
		if lookupWorkingPython3() == "" {
			t.Skip("Windows 侧缺少可执行 python3，跳过 bash 实跑（已在 WSL Linux 强制实跑）")
		}
	}
	launcher, err := RenderVLLMLauncher(VLLMParams{
		ModelID:       Qwen4NativeKVModel,
		Port:          8000,
		MaxModelLen:   16384,
		SelectedQuant: "bf16",
	})
	if err != nil {
		t.Fatalf("渲染 Qwen4 vLLM 启动脚本失败: %v", err)
	}
	begin := strings.Index(launcher, "NEXUS_VLLM_TOKENIZER_ARGS=()")
	end := strings.Index(launcher, "# 阶段 C：")
	if begin < 0 || end <= begin {
		t.Fatalf("未能在 vllm_launcher.sh 定位 Qwen4 分词器预检段: begin=%d end=%d", begin, end)
	}
	block := launcher[begin:end]

	tmpDir := t.TempDir()
	runDir := filepath.Join(tmpDir, "run")
	fakeSite := filepath.Join(tmpDir, "site")
	fakeSnap := filepath.Join(tmpDir, "snap", "tokenizer-compat")
	for _, d := range []string{runDir, fakeSite, fakeSnap} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// 将测试副本中的 5 个静态 sha256 替换为本地合成文件哈希，其余逻辑 100% 保持原脚本不变。
	fileContents := map[string]string{
		"tokenizer.json":        "{}",
		"tokenizer_config.json": "{}",
		"chat_template.jinja":   "{{ messages[0]['content'] }}",
		"vocab.json":            "{}",
		"merges.txt":            "#version: 0.2\n",
	}
	for fname, content := range fileContents {
		if err := os.WriteFile(filepath.Join(fakeSnap, fname), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(content))
		hexSum := hex.EncodeToString(sum[:])
		re := regexp.MustCompile(`("tokenizer-compat/` + regexp.QuoteMeta(fname) + `":\s*")([0-9a-f]{64})(")`)
		replaced := re.ReplaceAllString(block, "${1}"+hexSum+"${3}")
		if replaced == block {
			t.Fatalf("未在脚本中匹配到文件 %s 的 sha256 常量", fname)
		}
		block = replaced
	}

	// 构造会在导入与调用期间直接向底层 fd 1 写日志的原生扩展替身（huggingface_hub + transformers）。
	hubPy := `import os
def snapshot_download(**kwargs):
    os.write(1, b"NATIVE_HUB_FD1_NOISE\n")
    if kwargs.get("local_files_only"):
        return "` + strings.ReplaceAll(filepath.Dir(fakeSnap), `\`, `/`) + `"
    return "` + strings.ReplaceAll(filepath.Dir(fakeSnap), `\`, `/`) + `"
`
	tfPy := `import os
os.write(1, b"NATIVE_TRANSFORMERS_IMPORT_FD1_NOISE\n")
class _Tok:
    is_fast = True
    chat_template = "ok"
    def encode(self, s, add_special_tokens=False):
        os.write(1, b"NATIVE_RUST_TOKENIZER_FD1_NOISE\n")
        return list(s.encode("utf-8"))
    def decode(self, ids):
        return bytes(ids).decode("utf-8")
    def apply_chat_template(self, msgs, add_generation_prompt=True, tokenize=False):
        return msgs[0]["content"]
class AutoTokenizer:
    @staticmethod
    def from_pretrained(*a, **kw):
        os.write(1, b"NATIVE_LOAD_FD1_NOISE\n")
        return _Tok()
`
	if err := os.WriteFile(filepath.Join(fakeSite, "huggingface_hub.py"), []byte(hubPy), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeSite, "transformers.py"), []byte(tfPy), 0o600); err != nil {
		t.Fatal(err)
	}

	harness := `set -e
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(runDir) + `"
export PYTHONPATH="` + toPOSIXPathForBash(fakeSite) + `"
` + block + `
printf 'FINAL_DIR=%s\n' "$NEXUS_QWEN4_DIR"
printf 'ARGS=%s\n' "${NEXUS_VLLM_TOKENIZER_ARGS[*]}"
`
	cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
	cmd.Dir = tmpDir
	cmd.Stdin = strings.NewReader(harness)
	out, rErr := cmd.CombinedOutput()
	if rErr != nil {
		t.Fatalf("原生扩展向 fd 1 写噪声后 Qwen4 分词器预检失败: err=%v\n输出:\n%s", rErr, string(out))
	}
	got := string(out)
	if !strings.Contains(got, "FINAL_DIR=") || !strings.Contains(got, "--tokenizer-mode hf") {
		t.Fatalf("未输出有效目录与分词器参数，输出:\n%s", got)
	}
	if strings.Contains(got, "FINAL_DIR=NATIVE_") {
		t.Fatalf("NEXUS_QWEN4_DIR 被底层 fd 1 噪声污染:\n%s", got)
	}
}
