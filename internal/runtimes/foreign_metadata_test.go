package runtimes

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestForeignModelMetadataDoesNotBlockCleanup(t *testing.T) {
	bash := findBashForR29Test(t)
	guard, err := RenderPortCleanup(8200)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, script, marker string }{
		{"端口守卫", guard, PortGuardDoneMarker},
		{"节点重置", RenderNodeReset(false, false), NodeResetDoneMarker},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "legacy"), 0755); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(dir, "legacy", "nexus_model_8200.json")
			if err := os.WriteFile(file, []byte("previous"), 0600); err != nil {
				t.Fatal(err)
			}
			// Linux 隔离容器以真实不同 UID 运行检查。普通用户与 Windows 模拟文件归属及粘滞位拒删。
			const sandbox = `
export HOME="$PWD" NEXUS_RUN_DIR="$PWD/run"
ps(){ :; }
fuser(){ :; }
ss(){ :; }
nvidia-smi(){ :; }
sleep(){ :; }
kill(){ exit 94; }
rm(){
  for arg in "$@"; do
    if [[ "$arg" == ./legacy/nexus_model_8200.json ]]; then echo "拒绝删除其他用户的清单" >&2; exit 93; fi
  done
}
`
			prelude := sandbox
			if os.Geteuid() == 0 {
				if err := os.Chown(file, 65534, -1); err != nil {
					t.Fatal(err)
				}
			} else {
				prelude += `
function [ {
  if [[ "$1" == "-O" && "$2" == "./legacy/nexus_model_8200.json" ]]; then return 1; fi
  builtin [ "$@"
}
`
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bash, "--noprofile", "--norc", "-s")
			cmd.Dir, cmd.Env = dir, []string{}
			cmd.Stdin = strings.NewReader(prelude + strings.ReplaceAll(tc.script, "/tmp/", "./legacy/"))
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), tc.marker) || !strings.Contains(string(out), "跳过其他用户") {
				t.Fatalf("未跳过其他用户的清单或缺少完成标记 %s，%v %s", tc.marker, err, out)
			}
			if data, err := os.ReadFile(file); err != nil || string(data) != "previous" {
				t.Error("其他用户的文件被改动")
			}
		})
	}
}
