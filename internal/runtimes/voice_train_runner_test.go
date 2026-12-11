package runtimes

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestTrainingNodeCancellationReceipts(t *testing.T) {
	runTrainingNodeFixture(t, "voice_train_cancel.py")
}

func TestTrainingNodeExportReceipts(t *testing.T) {
	runTrainingNodeFixture(t, "voice_train_export.py")
}

func runTrainingNodeFixture(t *testing.T, fixture string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		python, err = exec.LookPath("python")
	}
	if err != nil {
		t.Skip("未找到 Python，跳过训练节点脚本测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t.Setenv("PYTHONIOENCODING", "utf-8")
	cmd := exec.CommandContext(ctx, python, "-B", filepath.Join("testdata", fixture), "-v")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s 未通过：%v\n%s", fixture, err, out)
	}
}

func TestTrainingRunnerPreservesStageExitStatus(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		python, err = exec.LookPath("python")
	}
	if err != nil {
		t.Skip("未找到 Python，跳过训练运行器实测")
	}
	var bash string
	for _, candidate := range []string{`C:\Program Files\Git\bin\bash.exe`, `C:\Program Files\Git\usr\bin\bash.exe`, "bash"} {
		if bash, err = exec.LookPath(candidate); err == nil {
			break
		}
	}
	if err != nil {
		t.Skip("未找到 Bash，跳过训练运行器实测")
	}
	t.Setenv("PATH", filepath.Dir(bash)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PYTHONUTF8", "1")
	const run = `
import subprocess, sys
from pathlib import Path
from types import SimpleNamespace
scope = {"__name__": "voice_train_fixture"}
exec(compile(sys.stdin.read(), "voice_train.py", "exec"), scope)
processes = []
def start(argv, **options):
    # Windows 的 CreateProcess 会在 PATH 之前找到系统 WSL 启动器；显式使用已选择的 Bash。
    child = subprocess.Popen(argv, executable=sys.argv[2], **options)
    processes.append(child)
    return child
scope["subprocess"] = SimpleNamespace(Popen=start, DEVNULL=subprocess.DEVNULL)
class NodePath(type(Path())):
    # 让 Windows Python 与实际 Linux 节点采用相同的 LF 文本写入语义。
    def write_text(self, data, encoding="utf-8"):
        return self.write_bytes(data.encode(encoding))
job = NodePath("job")
job.mkdir()
scope["write_runner"](job, [
    "echo prepare >> stages",
    "(exit " + sys.argv[1] + ")",
    "echo train >> stages",
])
processes[0].wait(timeout=10)
if not Path("stages").is_file():
    sys.exit("未执行任何测试阶段：" + (job / "train.log").read_text(errors="replace"))
print((job / "exit_code").read_text().strip(), *Path("stages").read_text().splitlines())
`
	for _, tc := range []struct {
		name string
		code int
		want string
	}{
		{"准备成功继续训练", 0, "0 prepare train"},
		{"准备失败保留退出码", 23, "23 prepare"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, python, "-c", run, strconv.Itoa(tc.code), bash)
			cmd.Dir = t.TempDir()
			cmd.Stdin = strings.NewReader(VoiceTrainScript())
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("本地训练运行器执行失败：%v\n%s", err, out)
			}
			if got := strings.TrimSpace(string(out)); got != tc.want {
				t.Fatalf("退出码和执行阶段不符：得到 %q，期望 %q", got, tc.want)
			}
		})
	}
}
