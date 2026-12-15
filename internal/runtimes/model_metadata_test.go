package runtimes

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestModelMetadataBoundaries(t *testing.T) {
	for _, port := range []int{-1, 0, 65536} {
		if s, err := RenderLaunchPortGuard(port, "Example/Model", time.Time{}); err == nil || s != "" {
			t.Error("非法端口不应生成脚本", port)
		}
	}
	cleanup, err := RenderPortCleanup(8000)
	if err != nil || !strings.Contains(cleanup, `_nexus_meta="/tmp/nexus_model_${NEXUS_CLEAN_PORT}.json"`) || !strings.Contains(cleanup, `rm -f -- "$_nexus_meta"`) || strings.Contains(cleanup, "__NEXUS_MODEL_METADATA__") {
		t.Fatal("停服时未移除对应端口的模型清单", err)
	}
	if !strings.Contains(RenderNodeReset(true, false), "/tmp/nexus_model_[0-9]*.json") {
		t.Fatal("重置未清理模型清单")
	}
	for _, name := range []string{"", "name\nwrong", "../relative", "/private/model", "secret/val;cmd", "foo/../bar", "hf_fixture", "example/sk-fixture", "github_pat_fixture", strings.Repeat("z", 257)} {
		if s, err := RenderLaunchPortGuard(8000, name, time.Time{}); err != nil || s != cleanup {
			t.Fatal("非法或非标准名称泄露到模型清单", err)
		}
	}
	if s, err := RenderLaunchPortGuard(8000, "Example/Model", time.Now().Add(time.Hour)); err != nil || strings.Contains(s, "runtime_started_at") {
		t.Fatal("未来时间不应写入清单", err)
	}
}

func TestModelMetadataAtomicPublish(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		py, err = exec.LookPath("python")
	}
	if err != nil {
		t.Skip("未找到 Python")
	}
	script, err := RenderLaunchPortGuard(8200, "MiniMaxAI/MiniMax-H3", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	_, src, ok := strings.Cut(script, " >&2\nimport os\nimport tempfile\n")
	if !ok {
		t.Fatal("找不到只读清单脚本")
	}
	src, _, ok = strings.Cut(src, "\n__NEXUS_MODEL_METADATA__")
	if !ok {
		t.Fatal("未闭合清单脚本")
	}
	// 只在临时目录运行文件写入片段，不执行端口清理、启动或重置命令。
	const driver = `
import json, os, pathlib, sys, tempfile
from unittest.mock import patch
src = sys.stdin.read().replace('"/tmp/nexus_model_8200.json"', '"nexus_model_8200.json"').replace('dir="/tmp"', 'dir="."')
assert "/tmp" not in src
target = pathlib.Path("nexus_model_8200.json")
target.write_bytes(b"previous")
with patch("os.path.islink", return_value=True):
    try:
        exec(src, {})
        assert False
    except SystemExit:
        pass
assert target.read_bytes() == b"previous"
with patch("os.geteuid", create=True, return_value=target.stat().st_uid + 1):
    try:
        exec(src, {})
    except SystemExit:
        pass
assert target.read_bytes() == b"previous", "不应覆盖其他用户的模型清单"
with patch("os.replace", side_effect=OSError):
    try:
        exec(src, {})
        assert False
    except OSError:
        pass
assert target.read_bytes()==b"previous" and not list(pathlib.Path(".").glob(".nexus-model-*"))
exec(src,{})
assert json.loads(target.read_bytes())=={"model":"MiniMaxAI/MiniMax-H3"}
assert not list(pathlib.Path(".").glob(".nexus-model-*"))
if os.name == "posix":
    assert target.stat().st_mode & 0o777 == 0o600
`
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, py, "-I", "-B", "-X", "utf8", "-c", driver)
	cmd.Stdin = strings.NewReader("import os\nimport tempfile\n" + src)
	cmd.Dir = t.TempDir()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("模型清单原子写入测试失败 %v %s", err, out)
	}
}
