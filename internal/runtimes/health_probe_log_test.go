package runtimes

import (
	"os/exec"
	"strings"
	"testing"
)

// 只执行渲染后的日志片段，旧版 /tmp 全部映射到一次性目录，禁止探测实际端口或设备。
func TestHealthProbeExactLegacyLog(t *testing.T) {
	bash := findBashForR29Test(t)
	for _, test := range []struct{ name, expected, setup, want string }{
		{"旧版裸文件名", "nexus_vllm_8000.log", "", "旧日志"},
		{"旧版绝对路径", "/tmp/nexus_gguf_8000.log", "", "旧日志"},
		{"优先私有目录", "nexus_mm_8000.log", `echo 私有日志 > "$NEXUS_RUN_DIR/$base"`, "私有日志"},
		{"忽略工作目录", "nexus_custom_8000.log", `echo 无关日志 > "$base"`, "旧日志"},
		{"没有同名文件", "nexus_vllm_8000.log", `mv "$legacy" legacy/nexus_vllm_8001.log; echo 其他引擎 > legacy/nexus_mm_8000.log`, ""},
		{"排除目录", "nexus_vllm_8000.log", `mv "$legacy" legacy/other; mkdir "$legacy"`, ""},
		{"排除旧软链", "nexus_vllm_8000.log", `link="$legacy"`, ""},
		{"排除旧异主", "nexus_vllm_8000.log", `foreign="$legacy"`, ""},
		{"私有软链回退", "nexus_vllm_8000.log", `link="$NEXUS_RUN_DIR/$base"; echo 无关日志 > "$link"`, "旧日志"},
		{"私有异主回退", "nexus_vllm_8000.log", `foreign="$NEXUS_RUN_DIR/$base"; echo 无关日志 > "$foreign"`, "旧日志"},
	} {
		t.Run(test.name, func(t *testing.T) {
			probe, err := RenderHealthProbe(HealthProbeParams{Port: 8000, ExpectedLogFile: test.expected})
			if err != nil {
				t.Fatal(err)
			}
			_, selection, ok := strings.Cut(probe, `LOG_FILE=""`)
			selection, _, end := strings.Cut(selection, `echo "__NEXUS_LOG_END__"`)
			if !ok || !end {
				t.Fatal("探针日志边界丢失")
			}
			script := `set -e
PORT=8000
PROC_ALIVE=1
HTTP_CODE=200
EXPECTED_LOG="$1"
NEXUS_RUN_DIR="private run"
_nexus_run_ok=1
mkdir "$NEXUS_RUN_DIR" legacy
base="${EXPECTED_LOG##*/}"
legacy="legacy/$base"
echo 旧日志 > "$legacy"
link= foreign= LOG_FILE=""
# 不需要管理员权限，模拟 Windows 无法建立的异主文件与符号链接。
[() {
  case "$*" in
    "! -L $link ]") return 1 ;;
    "-L $link ]") return 0 ;;
    "-O $foreign ]") return 1 ;;
  esac
  builtin [ "$@"
}
` + test.setup + "\n" + strings.ReplaceAll(selection, "/tmp/", "legacy/") + `
if [ -n "$LOG_FILE" ]; then [ -f "$LOG_FILE" ]; fi
`
			cmd := exec.Command(bash, "--noprofile", "--norc", "-s", "--", strings.ReplaceAll(test.expected, "/tmp/", "legacy/"))
			cmd.Dir = t.TempDir()
			cmd.Env = []string{}
			cmd.Stdin = strings.NewReader(script)
			output, err := cmd.CombinedOutput()
			_, log, ok := strings.Cut(string(output), "__NEXUS_LOG_START__")
			if err != nil || !ok || strings.TrimSpace(log) != test.want {
				t.Fatalf("应选 %q，实际 %q，执行结果 %v", test.want, output, err)
			}
		})
	}
}

func TestHealthProbeRejectsMismatchedLog(t *testing.T) {
	for _, log := range []string{"nexus_vllm_8001.log", "nexus_misc_8000.log", "../nexus_gguf_8000.log"} {
		if _, err := RenderHealthProbe(HealthProbeParams{Port: 8000, ExpectedLogFile: log}); err == nil {
			t.Errorf("探针接受了不匹配的日志 %q", log)
		}
	}
}
