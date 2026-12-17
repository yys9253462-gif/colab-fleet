package runtimes

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// S53 P1-32（读取端）：active_protected_dirs 只保护端口仍在监听或启动器进程仍存活的路径文件，已停端口的残留不再锁住缓存。
func TestS53ActiveProtectedDirsIgnoresStoppedPortPathFiles(t *testing.T) {
	py := findPythonBinary()
	if py == "" {
		t.Skip("缺少 Python")
	}
	driver := `
import os, sys, pathlib, tempfile
def run(asset, kind):
    src = pathlib.Path(asset).read_text(encoding="utf-8")
    ns = {"__name__": "s53_" + kind}
    exec(compile(src, asset, "exec"), ns)
    with tempfile.TemporaryDirectory() as td:
        td = pathlib.Path(td)
        root, run_dir, proc = td / "cache", td / "run", td / "proc"
        for d in (root, run_dir, proc / "net", proc / "4242"):
            d.mkdir(parents=True)
        (proc / "net" / "tcp").write_text("  sl  local_address rem_address   st\n   0: 00000000:2008 00000000:0000 0A 0\n   1: 00000000:1F90 0100007F:9C40 01 0\n")
        dirs = {}
        for name, port in (("stale", 8188), ("listen", 8200), ("pid", 8090), ("established", 8080)):
            dirs[name] = root / name
            dirs[name].mkdir()
            (run_dir / ("nexus_%s_path_%d.txt" % (kind, port))).write_text(str(dirs[name]))
        (run_dir / "nexus_port_8090.pid").write_text("4242\n")
        os.environ["NEXUS_RUN_DIR"] = str(run_dir)
        os.environ["HOME"] = str(td / "nohome")
        if "_stale_path_file" in ns:
            ns["_stale_path_file"].__defaults__ = (str(proc),)
        got = {p.resolve() for p in ns["active_protected_dirs"](str(root), "nexus_%s_path_*.txt" % kind)}
        for name, want in (("stale", False), ("listen", True), ("pid", True), ("established", False)):
            has = dirs[name].resolve() in got
            if has != want:
                print("FAIL %s %s 受保护=%s 预期=%s" % (kind, name, has, want))
        # 无法读取监听表时保守保护全部路径文件。
        if "_stale_path_file" in ns:
            ns["_stale_path_file"].__defaults__ = (str(td / "missing"),)
        got = {p.resolve() for p in ns["active_protected_dirs"](str(root), "nexus_%s_path_*.txt" % kind)}
        if dirs["stale"].resolve() not in got:
            print("FAIL %s 无法判断端口状态时应保守保护" % kind)
run(sys.argv[1], "gguf")
run(sys.argv[2], "mm")
print("DONE")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver,
		filepath.Join("assets", "gguf_resolver.py"),
		filepath.Join("assets", "mm_downloader.py"))
	cmd.Env = append(os.Environ(), "PYTHONIOENCODING=utf-8")
	out, err := cmd.CombinedOutput()
	text := string(out)
	if err != nil || !strings.Contains(text, "DONE") || strings.Contains(text, "FAIL") {
		t.Fatalf("active_protected_dirs 校验失败：%v\n%s", err, text)
	}
}

// S53 P1-32（清理端）：port_cleanup.sh 停止端口时同时删除该端口的模型路径登记文件，保留其他端口的登记。
func TestS53PortCleanupRemovesPathFilesOfStoppedPort(t *testing.T) {
	bashBin := findBashForR29Test(t)
	script, err := RenderPortCleanup(8188)
	if err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(t.TempDir(), "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]bool{
		"nexus_mm_path_8188.txt": false, "nexus_gguf_path_8188.txt": false, "nexus_port_8188.pid": false,
		"nexus_mm_path_8200.txt": true, "nexus_gguf_path_81880.txt": true,
	}
	for name := range files {
		if err := os.WriteFile(filepath.Join(runDir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	harness := `ps() { return 0; }
ss() { return 0; }
fuser() { return 0; }
sleep() { return 0; }
kill() { return 0; }
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(runDir) + `"
`
	cmd := exec.Command(bashBin, "-s")
	cmd.Stdin = strings.NewReader(harness + script)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), PortGuardDoneMarker) {
		t.Fatalf("端口清理脚本执行失败：%v\n%s", err, out)
	}
	for name, keep := range files {
		_, statErr := os.Stat(filepath.Join(runDir, name))
		if exists := statErr == nil; exists != keep {
			t.Errorf("%s 存在=%v，预期 %v", name, exists, keep)
		}
	}
}
