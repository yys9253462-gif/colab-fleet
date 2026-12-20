package runtimes

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// TestR45P1PortCleanupCollectsTreeBeforeKillAndReadsPIDFile 验证 P1-1 与 #1666：
// 1) 不再先执行 fuser -k 强杀父进程致显存子进程沦为孤儿；
// 2) 安全读取并核验 ${NEXUS_RUN_DIR}/nexus_port_${PORT}.pid，连同子孙进程树一并终止；
// 3) 进程扫描使用宽行参数并严格按当前用户与祖先白名单过滤；
// 4) 清理私有目录时一并删除 nexus_vllm_parser_${PORT}.args。
func TestR45P1PortCleanupCollectsTreeBeforeKillAndReadsPIDFile(t *testing.T) {
	bashBin := findBashForR29Test(t)
	script, err := RenderPortCleanup(8090)
	if err != nil {
		t.Fatalf("渲染端口清理脚本失败: %v", err)
	}
	if strings.Contains(script, "fuser -k") {
		t.Fatalf("port_cleanup.sh 仍包含 fuser -k 强杀命令，会先杀监听父进程致显存子进程沦为孤儿")
	}

	tmpDir := t.TempDir()
	runDir := filepath.Join(tmpDir, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// 写入自定义配方在未监听端口前登记的 PID 文件，以及解析器临时参数文件。
	customPID := "32001"
	if runtime.GOOS == "linux" {
		customPID = strconv.Itoa(startRealSleepProcess(t))
	}
	if err := os.WriteFile(filepath.Join(runDir, "nexus_port_8090.pid"), []byte(customPID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "nexus_vllm_parser_8090.args"), []byte("--tool-call-parser hermes\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	killLog := filepath.Join(tmpDir, "kill.log")
	fuserLog := filepath.Join(tmpDir, "fuser.log")
	psLog := filepath.Join(tmpDir, "ps.log")
	rmLog := filepath.Join(tmpDir, "rm.log")

	harness := `set -e
export HOME="` + toPOSIXPathForBash(tmpDir) + `"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(runDir) + `"
TEST_SELF_PID=$$
TEST_UID=$(id -u)
TEST_OTHER_UID=$((TEST_UID + 999))
TEST_KILL_LOG="` + toPOSIXPathForBash(killLog) + `"
TEST_FUSER_LOG="` + toPOSIXPathForBash(fuserLog) + `"
TEST_PS_LOG="` + toPOSIXPathForBash(psLog) + `"
TEST_RM_LOG="` + toPOSIXPathForBash(rmLog) + `"
: > "$TEST_KILL_LOG"
: > "$TEST_FUSER_LOG"
: > "$TEST_PS_LOG"
: > "$TEST_RM_LOG"
FUSER_KILLED_PARENT=0
fuser() {
  printf '%s\n' "$*" >> "$TEST_FUSER_LOG"
  case " $* " in
    *" -k "*)
      FUSER_KILLED_PARENT=1
      return 0
      ;;
  esac
  # 模拟 8090 端口由监听父进程 31001（当前用户）及异主进程 39001 持有。
  printf '8090/tcp: 31001 39001\n'
  return 0
}
ps() {
  printf '%s\n' "$*" >> "$TEST_PS_LOG"
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ] && [ "$3" = "-p" ]; then
    case "$4" in
      "$TEST_SELF_PID") echo "90001" ;;
      90001) echo "1" ;;
      *) echo "1" ;;
    esac
    return 0
  fi
  # 支持宽行与标准枚举：若之前 fuser -k 已杀 31001，则显存子进程 31002 被 1 号进程收养。
  _worker_ppid=31001
  [ "$FUSER_KILLED_PARENT" = "1" ] && _worker_ppid=1
  case "$*" in
    *"uid="*|*"-u "*)
      echo "${TEST_UID} ${TEST_SELF_PID} 90001 bash -c nexus_vllm_runner_8090.sh"
      echo "${TEST_UID} 90001 1 sshd vllm.entrypoints --port 8090"
      if [ "$FUSER_KILLED_PARENT" = "0" ]; then
        echo "${TEST_UID} 31001 1 python3 -m vllm.entrypoints.openai.api_server --port 8090"
      fi
      # 显存核心工作子进程命令行不含端口也不含引擎入口关键字。
      echo "${TEST_UID} 31002 ${_worker_ppid} VLLM::EngineCore_DP0 --gpu-worker"
      # 自定义 exec 配方进程（尚未监听端口且不含引擎白名单关键字，仅在 nexus_port_8090.pid 中登记）。
      echo "${TEST_UID} ` + customPID + ` 1 python3 custom_srv.py --download-weights"
      echo "${TEST_UID} 32002 ` + customPID + ` python3 custom_child_worker.py"
      # 其他用户的同端口进程（严禁误杀）。
      echo "${TEST_OTHER_UID} 39001 1 python3 -m vllm.entrypoints.openai.api_server --port 8090"
      echo "${TEST_OTHER_UID} 39002 39001 VLLM::EngineCore_OtherUser"
      return 0
      ;;
  esac
  if [ "$1" = "-ef" ]; then
    if [ "$FUSER_KILLED_PARENT" = "0" ]; then
      echo "u 31001 1 0 00:00 ? 00:00:00 python3 -m vllm.entrypoints.openai.api_server --port 8090"
    fi
    echo "u 31002 ${_worker_ppid} 0 00:00 ? 00:00:00 VLLM::EngineCore_DP0 --gpu-worker"
    echo "other 39001 1 0 00:00 ? 00:00:00 python3 -m vllm.entrypoints.openai.api_server --port 8090"
    return 0
  fi
  if [ "$1" = "-eo" ] && [ "$2" = "pid=,ppid=" ]; then
    echo "31002 ${_worker_ppid}"
    echo "32002 32001"
    echo "39002 39001"
    return 0
  fi
  return 0
}
kill() {
  printf '%s\n' "$*" >> "$TEST_KILL_LOG"
  return 0
}
ss() { return 0; }
sleep() { return 0; }
rm() {
  for target in "$@"; do
    case "$target" in -f|-rf|--) continue ;; esac
    printf '%s\n' "$target" >> "$TEST_RM_LOG"
  done
  return 0
}
` + strings.ReplaceAll(script, "/tmp/", toPOSIXPathForBash(tmpDir)+"/legacy/")

	cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
	cmd.Dir = tmpDir
	cmd.Env = []string{}
	cmd.Stdin = strings.NewReader(harness)
	out, rErr := cmd.CombinedOutput()
	if rErr != nil {
		t.Fatalf("执行 port_cleanup.sh 失败: %v\n%s", rErr, string(out))
	}
	if !strings.Contains(string(out), PortGuardDoneMarker) {
		t.Fatalf("缺少端口守卫完成标记:\n%s", string(out))
	}

	rawFuser, _ := os.ReadFile(fuserLog)
	if strings.Contains(string(rawFuser), "-k") {
		t.Fatalf("fuser 不应再携带 -k 参数，实际调用: %q", string(rawFuser))
	}
	rawPs, _ := os.ReadFile(psLog)
	if !strings.Contains(string(rawPs), "-ww") {
		t.Errorf("进程扫描缺少宽行参数 -ww，实际 ps 调用:\n%s", string(rawPs))
	}
	rawKill, _ := os.ReadFile(killLog)
	killText := " " + strings.ReplaceAll(string(rawKill), "\n", " ") + " "
	for _, want := range []string{"31001", "31002", customPID, "32002"} {
		if !strings.Contains(killText, " "+want+" ") {
			t.Errorf("漏杀目标进程或子孙进程 %s，实际 kill 记录:\n%s", want, string(rawKill))
		}
	}
	for _, forbid := range []string{"39001", "39002", "90001"} {
		if strings.Contains(killText, " "+forbid+" ") {
			t.Errorf("误杀他用户或祖先进程 %s，实际 kill 记录:\n%s", forbid, string(rawKill))
		}
	}
	rawRm, _ := os.ReadFile(rmLog)
	if !strings.Contains(string(rawRm), "nexus_vllm_parser_8090.args") {
		t.Errorf("端口清理遗漏删除 nexus_vllm_parser_8090.args，实际清理记录:\n%s", string(rawRm))
	}
}

// TestR45P1CacheIsolationAndActiveProtectedOwnerCheck 验证 P1-2：
// 1) mm_downloader.py 与 gguf_resolver.py 默认缓存迁入用户隔离目录，且对缓存根全链校验非软链、属主一致、无他写权限；
// 2) active_protected_dirs 忽略非当前用户属主的路径文件，防共享 /tmp 伪造冻结回收；
// 3) node_reset.sh 对历史 /tmp 旧文件与旧缓存目录均做非软链与属主校验。
func TestR45P1CacheIsolationAndActiveProtectedOwnerCheck(t *testing.T) {
	py := findPythonBinary()
	if py == "" {
		t.Skip("缺少 Python")
	}

	driver := `
import os, pathlib, stat, sys, tempfile
from types import SimpleNamespace
from unittest.mock import patch

for asset_path, prefix, default_sub, glob_pat in [
    (sys.argv[1], "NEXUS_MM", "mm_models", "nexus_mm_path_*.txt"),
    (sys.argv[2], "NEXUS_GGUF", "gguf_models", "nexus_gguf_path_*.txt"),
]:
    src = pathlib.Path(asset_path).read_text(encoding="utf-8")
    ns = {"__name__": "test_cache_" + default_sub}
    exec(compile(src, asset_path, "exec"), ns)

    # 1. 默认缓存目录不再落在固定公用 /tmp/nexus_*_models
    assert "resolve_default_cache_dir" in ns, f"{asset_path} 缺少用户隔离默认缓存解析函数"
    with tempfile.TemporaryDirectory() as td:
        home = pathlib.Path(td) / "userhome"
        home.mkdir()
        got_home = str(ns["resolve_default_cache_dir"]({"HOME": str(home)}, uid=1007)).replace("\\", "/")
        assert got_home.endswith("/.cache/colab-nexus/" + default_sub), got_home
        assert "/tmp/nexus_" not in got_home, got_home
        got_fb = str(ns["resolve_default_cache_dir"]({"HOME": "/tmp"}, uid=1007)).replace("\\", "/")
        assert "1007" in got_fb and "/tmp/nexus_" not in got_fb, got_fb

        # 2. ensure_safe_cache_root 拦截：软链父目录、异主目录、他人可写目录
        assert "ensure_safe_cache_root" in ns, f"{asset_path} 缺少缓存根安全校验函数"
        cache_dir = pathlib.Path(td) / "cache_root"
        cache_dir.mkdir()
        orig_is_symlink = pathlib.Path.is_symlink
        with patch.object(pathlib.Path, "is_symlink", autospec=True, side_effect=lambda self: self == cache_dir or orig_is_symlink(self)):
            try:
                ns["ensure_safe_cache_root"](str(cache_dir), my_uid=1007)
                raise AssertionError(f"{asset_path} 未拦截符号链接缓存根目录")
            except (ValueError, RuntimeError):
                pass

        with patch.object(pathlib.Path, "lstat", autospec=True, side_effect=lambda self: SimpleNamespace(st_uid=9999, st_mode=stat.S_IFDIR | 0o700) if self == cache_dir else os.lstat(self)):
            try:
                ns["ensure_safe_cache_root"](str(cache_dir), my_uid=1007)
                raise AssertionError(f"{asset_path} 未拦截异主缓存根目录")
            except (ValueError, RuntimeError):
                pass

        with patch.object(pathlib.Path, "lstat", autospec=True, side_effect=lambda self: SimpleNamespace(st_uid=1007, st_mode=stat.S_IFDIR | 0o777) if self == cache_dir else os.lstat(self)):
            try:
                ns["ensure_safe_cache_root"](str(cache_dir), my_uid=1007)
                raise AssertionError(f"{asset_path} 未拦截他人可写缓存根目录")
            except (ValueError, RuntimeError):
                pass

        # 3. active_protected_dirs 忽略他用户伪造的路径文件
        run_dir = pathlib.Path(td) / "shared_dir"
        run_dir.mkdir()
        m_mine = cache_dir / "model_mine"
        m_spoof = cache_dir / "model_spoof"
        m_mine.mkdir()
        m_spoof.mkdir()
        pf_mine = run_dir / glob_pat.replace("*", "8090")
        pf_spoof = run_dir / glob_pat.replace("*", "8091")
        pf_mine.write_text(str(m_mine), encoding="utf-8")
        pf_spoof.write_text(str(m_spoof), encoding="utf-8")
        # 启动器总会先写同端口进程号文件；按 P1-32，只有端口在监听或该进程存活时路径文件才算在用。
        pid_mine = run_dir / "nexus_port_8090.pid"
        pid_mine.write_text(str(os.getpid()), encoding="ascii")
        proc_self = pathlib.Path("/proc", str(os.getpid()))

        def fake_lstat(self):
            if self == pf_spoof:
                return SimpleNamespace(st_uid=9999, st_mode=stat.S_IFREG | 0o644)
            if self == proc_self:
                return SimpleNamespace(st_uid=1007, st_mode=stat.S_IFDIR | 0o555)
            if self in (pf_mine, pid_mine, run_dir, cache_dir, m_mine, m_spoof):
                return SimpleNamespace(st_uid=1007, st_mode=(stat.S_IFDIR | 0o700) if self.is_dir() else (stat.S_IFREG | 0o600))
            return os.lstat(self)

        with patch.dict(os.environ, {"NEXUS_RUN_DIR": str(run_dir)}, clear=False), \
             patch.object(os, "getuid", return_value=1007, create=True), \
             patch.object(pathlib.Path, "lstat", autospec=True, side_effect=fake_lstat):
            prot = ns["active_protected_dirs"](str(cache_dir), glob_pat)
            assert m_mine.resolve() in prot, f"{asset_path} 未保护自有活跃模型: {prot}"
            assert m_spoof.resolve() not in prot, f"{asset_path} 误信任了他用户伪造的路径文件: {prot}"

print("R45_P1_CACHE_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver,
		filepath.Join("assets", "mm_downloader.py"),
		filepath.Join("assets", "gguf_resolver.py"),
	)
	out, rErr := cmd.CombinedOutput()
	if rErr != nil || !strings.Contains(string(out), "R45_P1_CACHE_OK") {
		t.Fatalf("P1-2 缓存隔离与活跃保护属主校验失败: %v\n%s", rErr, string(out))
	}

	// 验证 node_reset.sh 清理历史 /tmp 文件与缓存目录时校验非软链与属主
	bashBin := findBashForR29Test(t)
	resetScript := RenderNodeReset(false, true, false)
	tmpDir := t.TempDir()
	rmLog := filepath.Join(tmpDir, "rm.log")
	harness := `set -e
export HOME="` + toPOSIXPathForBash(tmpDir) + `"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(tmpDir) + `/run"
export HF_HUB_CACHE="` + toPOSIXPathForBash(tmpDir) + `/hub"
mkdir -p ./run ./hub ./legacy/nexus_mm_models ./legacy/nexus_gguf_models ./legacy/nexus-llama-dl-other ./legacy/nexus-llama-dl-mine
: > ./legacy/nexus_vllm_8000.log
: > ./legacy/nexus_vllm_8001.log
: > ./run/nexus_vllm_parser_8000.args
FOREIGN_FILE="./legacy/nexus_vllm_8001.log"
FOREIGN_DIR="./legacy/nexus_mm_models"
SYMLINK_DIR="./legacy/nexus-llama-dl-other"
TEST_RM_LOG="` + toPOSIXPathForBash(rmLog) + `"
: > "$TEST_RM_LOG"
[() {
  case "$*" in
    "-O $FOREIGN_FILE ]"|"-O $FOREIGN_DIR ]") return 1 ;;
    "! -L $SYMLINK_DIR ]") return 1 ;;
    "-L $SYMLINK_DIR ]") return 0 ;;
  esac
  builtin [ "$@"
}
ps() { :; }
kill() { return 1; }
sleep() { :; }
nvidia-smi() { return 1; }
rm() {
  for target in "$@"; do
    case "$target" in -f|-rf|--) continue ;; esac
    printf '%s\n' "$target" >> "$TEST_RM_LOG"
  done
  return 0
}
` + strings.ReplaceAll(resetScript, "/tmp/", "./legacy/")
	bCmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
	bCmd.Dir = tmpDir
	bCmd.Env = []string{}
	bCmd.Stdin = strings.NewReader(harness)
	bOut, bErr := bCmd.CombinedOutput()
	if bErr != nil {
		t.Fatalf("node_reset.sh 执行失败: %v\n%s", bErr, string(bOut))
	}
	rawRm, _ := os.ReadFile(rmLog)
	rmText := string(rawRm)
	for _, forbid := range []string{"./legacy/nexus_vllm_8001.log", "./legacy/nexus_mm_models", "./legacy/nexus-llama-dl-other"} {
		if strings.Contains(rmText, forbid) {
			t.Errorf("node_reset.sh 误删他用户文件或符号链接目录 %s，实际删除记录:\n%s", forbid, rmText)
		}
	}
	for _, want := range []string{"./legacy/nexus_vllm_8000.log", "./legacy/nexus_gguf_models", "./legacy/nexus-llama-dl-mine", "nexus_vllm_parser_"} {
		if !strings.Contains(rmText, want) {
			t.Errorf("node_reset.sh 遗漏清理自有资源 %s，实际删除记录:\n%s", want, rmText)
		}
	}
}

// TestR45P1ReadOnlyOptFallbackAndHijackGuard 验证 P1-3：
// 1) gguf_installer.py 在 /opt/nexus-llama 已存在但不可写/异主/他写/软链时可靠回退私有 0700 目录；
// 2) multimodal_launcher.sh 在 /opt/nexus-envs 已存在但只读/异主时可靠回退 $HOME/.local/opt/nexus-envs 并做执行前属主核验。
func TestR45P1ReadOnlyOptFallbackAndHijackGuard(t *testing.T) {
	py := findPythonBinary()
	if py == "" {
		t.Skip("缺少 Python")
	}

	// 1. 测试 gguf_installer.py 的 resolve_install_root
	driver := `
import os, pathlib, stat, sys, tempfile
from types import SimpleNamespace
from unittest.mock import patch

src = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8")
ns = {"__name__": "test_gguf_inst"}
exec(compile(src, sys.argv[1], "exec"), ns)

assert "resolve_install_root" in ns, "gguf_installer.py 缺少 resolve_install_root 函数"

with tempfile.TemporaryDirectory() as td:
    opt_dir = pathlib.Path(td) / "opt_nexus_llama"
    opt_dir.mkdir()
    home_dir = pathlib.Path(td) / "user_home"
    home_dir.mkdir()

    my_uid = os.getuid() if hasattr(os, "getuid") else 1001
    other_uid = 0 if my_uid != 0 else 65534

    # 场景 A：系统目录已存在但属主为他用户（非 root 场景模拟 root 建 0755），mkdir(exist_ok=True) 会成功但实际非属主
    def posix_stat(self, opt_uid, opt_mode):
        if self == opt_dir:
            return SimpleNamespace(st_uid=opt_uid, st_mode=stat.S_IFDIR | opt_mode)
        real_st = os.lstat(self)
        if os.name != "posix":
            # Windows NTFS 无 POSIX uid/mode 位，测试中模拟当前用户私有目录权限 0700
            return SimpleNamespace(st_uid=my_uid, st_mode=stat.S_IFDIR | 0o700)
        return real_st

    with patch.object(os, "getuid", return_value=my_uid, create=True), \
         patch.object(pathlib.Path, "home", return_value=home_dir), \
         patch.object(pathlib.Path, "lstat", autospec=True, side_effect=lambda self: posix_stat(self, other_uid, 0o755)):
        got = ns["resolve_install_root"](primary=opt_dir)
        expected = home_dir / ".local" / "opt" / "nexus-llama"
        assert got == expected, f"只读异主系统目录未回退用户私有目录: got={got} want={expected}"

    # 场景 B：系统目录为他人可写 0777，同样必须拒绝并回退
    with patch.object(os, "getuid", return_value=my_uid, create=True), \
         patch.object(pathlib.Path, "home", return_value=home_dir), \
         patch.object(pathlib.Path, "lstat", autospec=True, side_effect=lambda self: posix_stat(self, my_uid, 0o777)):
        got = ns["resolve_install_root"](primary=opt_dir)
        assert got == home_dir / ".local" / "opt" / "nexus-llama", f"他人可写目录未拒绝: {got}"

    # 场景 C：系统目录虽属主一致但真实建子目录探针报 PermissionError（模拟只读挂载）
    orig_mkdtemp = ns["tempfile"].mkdtemp
    def fail_opt_probe(*args, **kwargs):
        if str(kwargs.get("dir", "")) == str(opt_dir):
            raise PermissionError("read-only fs")
        return orig_mkdtemp(*args, **kwargs)

    with patch.object(os, "getuid", return_value=my_uid, create=True), \
         patch.object(pathlib.Path, "home", return_value=home_dir), \
         patch.object(pathlib.Path, "lstat", autospec=True, side_effect=lambda self: posix_stat(self, my_uid, 0o700)), \
         patch.object(ns["tempfile"], "mkdtemp", side_effect=fail_opt_probe):
        got = ns["resolve_install_root"](primary=opt_dir)
        assert got == home_dir / ".local" / "opt" / "nexus-llama", f"只读挂载未触发回退: {got}"

print("R45_P1_GGUF_FALLBACK_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver, filepath.Join("assets", "gguf_installer.py"))
	out, rErr := cmd.CombinedOutput()
	if rErr != nil || !strings.Contains(string(out), "R45_P1_GGUF_FALLBACK_OK") {
		t.Fatalf("P1-3 gguf_installer.py 回退校验失败: %v\n%s", rErr, string(out))
	}

	// 2. 测试 multimodal_launcher.sh 在 /opt/nexus-envs 已存在但只读/异主时回退用户私有目录
	bashBin := findBashForR29Test(t)
	mmSrc, err := RenderMultimodalLauncher(MultimodalParams{Modality: "audio", ModelID: "hexgrad/Kokoro-82M", Port: 8090})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(mmSrc, `mkdir -p "/opt/nexus-envs" 2>/dev/null || NEXUS_ENV_ROOT=`) {
		t.Fatal("multimodal_launcher.sh 仍依赖 mkdir -p 失败才回退，已存在只读 /opt/nexus-envs 时会误判成功")
	}
	startIdx := strings.Index(mmSrc, `NEXUS_ENV_ROOT=`)
	endIdx := strings.Index(mmSrc, `NEXUS_SYS_PY=`)
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatalf("未能在 multimodal_launcher.sh 定位虚拟环境目录选择段: start=%d end=%d", startIdx, endIdx)
	}
	// 向前扩展以包含可能位于 NEXUS_ENV_ROOT 之前的目录检测辅助函数定义
	blockStart := strings.Index(mmSrc, "# 按引擎家族准备独立隔离虚拟环境")
	if blockStart < 0 || blockStart > startIdx {
		blockStart = startIdx
	}
	// 截取虚拟环境基目录选型逻辑并在隔离临时目录中模拟已存在异主/只读 /opt/nexus-envs
	selectBlock := mmSrc[blockStart:endIdx]
	tmpDir := t.TempDir()
	fakeOpt := filepath.Join(tmpDir, "fake_opt_envs")
	fakeHome := filepath.Join(tmpDir, "fake_home")
	fakeRun := filepath.Join(tmpDir, "fake_run")
	for _, d := range []string{fakeOpt, fakeHome, fakeRun} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	optPOSIX := toPOSIXPathForBash(fakeOpt)
	homePOSIX := toPOSIXPathForBash(fakeHome)
	runPOSIX := toPOSIXPathForBash(fakeRun)
	harness := `set -e
export HOME="` + homePOSIX + `"
export NEXUS_RUN_DIR="` + runPOSIX + `"
export NEXUS_MM_ENV_PROFILE="kokoro"
[() {
  case "$*" in
    "-O ` + optPOSIX + ` ]"|"-w ` + optPOSIX + ` ]") return 1 ;;
  esac
  builtin [ "$@"
}
` + strings.ReplaceAll(selectBlock, `"/opt/nexus-envs"`, `"`+optPOSIX+`"`) + `
printf 'CHOSEN=%s\n' "$NEXUS_ENV_ROOT"
`
	bCmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
	bCmd.Dir = tmpDir
	bCmd.Env = []string{}
	bCmd.Stdin = strings.NewReader(harness)
	bOut, bErr := bCmd.CombinedOutput()
	if bErr != nil {
		t.Fatalf("multimodal_launcher.sh 虚拟环境目录选型执行失败: %v\n%s", bErr, string(bOut))
	}
	wantChosen := "CHOSEN=" + homePOSIX + "/.local/opt/nexus-envs/kokoro"
	if !strings.Contains(string(bOut), wantChosen) {
		t.Fatalf("已存在异主/只读 /opt/nexus-envs 未可靠回退私有目录，期望 %q，实际输出:\n%s", wantChosen, string(bOut))
	}
}

// TestR45P1NodeResetIsolatesByUIDAndCountsRealKills 验证 P1-4：
// 1) node_reset.sh 严格按当前用户 UID 过滤进程与子孙，绝不触碰或统计他用户进程；
// 2) 仅在发信号成功且进程实际退出后才计入 __NEXUS_RESET_KILLED__，不虚报清杀数。
func TestR45P1NodeResetIsolatesByUIDAndCountsRealKills(t *testing.T) {
	bashBin := findBashForR29Test(t)
	script := RenderNodeReset(false, false, false)
	tmpDir := t.TempDir()
	killLog := filepath.Join(tmpDir, "kill.log")
	harness := `set -e
TEST_SELF_PID=$$
TEST_UID=$(id -u)
TEST_OTHER_UID=$((TEST_UID + 500))
TEST_KILL_LOG="` + toPOSIXPathForBash(killLog) + `"
: > "$TEST_KILL_LOG"
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ] && [ "$3" = "-p" ]; then
    case "$4" in
      "$TEST_SELF_PID") echo "77001" ;;
      *) echo "1" ;;
    esac
    return 0
  fi
  case "$*" in
    *"uid="*|*"-u "*)
      # 自有正常退出的推理进程 61001 及其子进程 61002
      echo "${TEST_UID} 61001 1 python3 -m vllm.entrypoints.openai.api_server --port 8000"
      echo "${TEST_UID} 61002 61001 VLLM::EngineCore"
      # 自有顽固进程 61003（模拟 kill 后仍存活，绝不能计入已清杀数）
      echo "${TEST_UID} 61003 1 llama-server --port 8001"
      # 他用户推理进程 62001 及其子进程 62002（绝不能发信号也不能计数）
      echo "${TEST_OTHER_UID} 62001 1 python3 -m vllm.entrypoints.openai.api_server --port 8002"
      echo "${TEST_OTHER_UID} 62002 62001 VLLM::EngineCore_Other"
      return 0
      ;;
  esac
  if [ "$1" = "-eo" ] && [ "$2" = "pid=,args=" ]; then
    echo "61001 python3 -m vllm.entrypoints.openai.api_server --port 8000"
    echo "61003 llama-server --port 8001"
    echo "62001 python3 -m vllm.entrypoints.openai.api_server --port 8002"
    return 0
  fi
  if [ "$1" = "-eo" ] && [ "$2" = "pid=,ppid=" ]; then
    echo "61002 61001"
    echo "62002 62001"
    return 0
  fi
  return 0
}
kill() {
  if [ "$1" = "-0" ]; then
    # 61003 模拟顽固不死，62001/62002 模拟他用户无权或存活，61001/61002 模拟已退出
    case "$2" in
      61003) return 0 ;;
      *) return 1 ;;
    esac
  fi
  printf '%s\n' "$*" >> "$TEST_KILL_LOG"
  return 0
}
sleep() { :; }
nvidia-smi() { return 1; }
`
	out := runIsolatedCleanup(t, bashBin, harness, script)
	rawKill, _ := os.ReadFile(killLog)
	killText := " " + strings.ReplaceAll(string(rawKill), "\n", " ") + " "
	for _, forbid := range []string{"62001", "62002"} {
		if strings.Contains(killText, " "+forbid+" ") {
			t.Errorf("node_reset.sh 越权向他用户进程 %s 发送了终止信号，记录:\n%s", forbid, string(rawKill))
		}
	}
	if !strings.Contains(out, "__NEXUS_RESET_KILLED__:2") {
		t.Fatalf("node_reset.sh 应仅将实际退出的 2 个自有进程（61001/61002）计入清杀数（排除顽固 61003 与他用户 62001/62002），实际输出:\n%s", out)
	}
}

// TestR45P1HealthProbeConcurrentNoSelfMatchAndPIDFile 验证 P1-5：
// 1) 两路并发探针重叠执行或存在 tail -f 查看日志时，绝不互相匹配误报 PROC_ALIVE=1；
// 2) 优先结合 ${NEXUS_RUN_DIR}/nexus_port_${PORT}.pid 校验存活（即使命令行无关键字也能识别存活）；
// 3) 进程扫描使用宽行参数并按当前用户过滤。
func TestR45P1HealthProbeConcurrentNoSelfMatchAndPIDFile(t *testing.T) {
	bashBin := findBashForR29Test(t)
	probe, err := RenderHealthProbe(HealthProbeParams{
		Port:            8000,
		HealthPath:      "/v1/models",
		ExpectedLogFile: "nexus_vllm_8000.log",
	})
	if err != nil {
		t.Fatal(err)
	}

	runProbeCase := func(name, pidFileContent, psRows string) (string, string) {
		tmpDir := t.TempDir()
		runDir := filepath.Join(tmpDir, "run")
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if pidFileContent != "" {
			if err := os.WriteFile(filepath.Join(runDir, "nexus_port_8000.pid"), []byte(pidFileContent), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		psLog := filepath.Join(tmpDir, "ps.log")
		harness := `set -e
export HOME="` + toPOSIXPathForBash(tmpDir) + `"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(runDir) + `"
TEST_SELF_PID=$$
TEST_UID=$(id -u)
TEST_OTHER_UID=$((TEST_UID + 777))
TEST_PS_LOG="` + toPOSIXPathForBash(psLog) + `"
: > "$TEST_PS_LOG"
ps() {
  printf '%s\n' "$*" >> "$TEST_PS_LOG"
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ] && [ "$3" = "-p" ]; then
    case "$4" in
      "$TEST_SELF_PID") echo "88001" ;;
      *) echo "1" ;;
    esac
    return 0
  fi
  case "$*" in
    *"uid="*|*"-u "*)
` + psRows + `
      return 0
      ;;
  esac
  if [ "$1" = "-ef" ]; then
    echo "root 55501 1 0 00:00 ? 00:00:00 bash -c PORT=8000 HPATH='/v1/models' EXPECTED_LOG='nexus_vllm_8000.log'"
    echo "root 55502 1 0 00:00 ? 00:00:00 tail -f /tmp/nexus_vllm_8000.log"
    return 0
  fi
  return 0
}
ss() { return 1; }
nvidia-smi() { return 1; }
curl() { return 7; }
` + strings.ReplaceAll(probe, "/tmp/", "./legacy/")
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Env = []string{}
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil {
			t.Fatalf("子用例 %s 执行探针失败: %v\n%s", name, rErr, string(out))
		}
		rawPs, _ := os.ReadFile(psLog)
		return string(out), string(rawPs)
	}

	// 场景 A：无真实推理进程，仅有并发同行探针 55501、只读 tail 55502 及他用户同名服务 55503 -> 必须为 ALIVE=0
	outDead, psLogDead := runProbeCase("concurrent_probes_dead", "", `
      echo "${TEST_UID} 55501 1 S bash -c NEXUS_PROBE_TAG=__NEXUS_HEALTH_PROBE__ PORT=8000 EXPECTED_LOG='nexus_vllm_8000.log'"
      echo "${TEST_UID} 55504 1 S bash -c PORT=8000 HPATH='/v1/models' EXPECTED_LOG='nexus_vllm_8000.log'"
      echo "${TEST_UID} 55502 1 S tail -f /home/u/.cache/colab-nexus/run/nexus_vllm_8000.log"
      echo "${TEST_OTHER_UID} 55503 1 S python3 -m vllm.entrypoints.openai.api_server --port 8000"
`)
	if !strings.Contains(outDead, "__NEXUS_ALIVE__:0") {
		t.Fatalf("并发探针或只读日志查看不应引发假存活，实际输出:\n%s", outDead)
	}
	if !strings.Contains(psLogDead, "-ww") {
		t.Errorf("健康探针缺少宽行参数 -ww，实际 ps 调用:\n%s", psLogDead)
	}

	// 场景 B：已落盘 PID 文件指向自定义 exec 进程（命令行不含任何端口或引擎关键字） -> 必须为 ALIVE=1
	alivePID := "64200"
	if runtime.GOOS == "linux" {
		alivePID = strconv.Itoa(startRealSleepProcess(t))
	}
	outPID, _ := runProbeCase("pid_file_alive", alivePID+"\n", `
      echo "${TEST_UID} `+alivePID+` 1 S python3 /opt/custom/my_engine.py"
`)
	if !strings.Contains(outPID, "__NEXUS_ALIVE__:1") {
		t.Fatalf("有效 PID 文件指向的存活自有进程应识别为 ALIVE=1，实际输出:\n%s", outPID)
	}
}

// TestR45P1TranscriptionDecodeTimeoutOnStalledPipe 验证 P1-6：
// 即使转码子进程先输出少量字节（远不足 1MB）后永久挂起，decode_file 也必须在超时到达时立即强杀子进程并报 422。
func TestR45P1TranscriptionDecodeTimeoutOnStalledPipe(t *testing.T) {
	py := findPythonBinary()
	if py == "" {
		t.Skip("缺少 Python")
	}
	driver := `
import os, pathlib, subprocess, sys, tempfile, time, types

src = sys.stdin.buffer.read().decode("utf-8")
scope = {"__name__": "test_r45_asr_timeout"}
exec(compile(src, "transcription_server.py", "exec"), scope)

class FakeHTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code
        self.detail = detail
        super().__init__(detail)

# 注入最小伪 numpy，避免环境差异
if "numpy" not in sys.modules:
    fake_np = types.ModuleType("numpy")
    fake_np.frombuffer = lambda b, dtype=None: b
    sys.modules["numpy"] = fake_np

spawned = []
orig_popen = subprocess.Popen
def fake_ffmpeg_popen(cmd, stdout=None, stderr=None):
    # 真实子进程：写 64 字节（远不足 1MB）并刷新后睡眠 30 秒模拟畸形音频卡死
    p = orig_popen(
        [sys.executable, "-c", "import sys, time; sys.stdout.buffer.write(b'\\x00'*64); sys.stdout.buffer.flush(); time.sleep(30)"],
        stdout=stdout,
        stderr=stderr,
    )
    spawned.append(p)
    return p

subprocess.Popen = fake_ffmpeg_popen
t0 = time.monotonic()
try:
    with tempfile.TemporaryDirectory() as td:
        f = pathlib.Path(td) / "bad.m4a"
        f.write_bytes(b"corrupt")
        try:
            scope["decode_file"](str(f), exc_cls=FakeHTTPException, timeout_s=0.4)
            raise AssertionError("卡死的解码子进程未触发超时")
        except FakeHTTPException as exc:
            elapsed = time.monotonic() - t0
            assert exc.status_code == 422 and "超时" in exc.detail, f"异常不符合预期: {exc.status_code} {exc.detail}"
            assert elapsed < 3.0, f"超时触发过慢（{elapsed:.2f}s），疑似仍在阻塞等满 1MB"
finally:
    subprocess.Popen = orig_popen
    for p in spawned:
        if p.poll() is None:
            p.kill()
            p.wait(timeout=3)

assert spawned and spawned[0].poll() is not None, "超时退出后转码子进程未被彻底回收"
print("R45_P1_ASR_TIMEOUT_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver)
	cmd.Stdin = strings.NewReader(TranscriptionServer())
	out, rErr := cmd.CombinedOutput()
	if rErr != nil || !strings.Contains(string(out), "R45_P1_ASR_TIMEOUT_OK") {
		t.Fatalf("P1-6 语音转写阻塞超时保护测试失败: %v\n%s", rErr, string(out))
	}
}

// TestR45P2AllSevenFixes 全面验证 7 项 P2 修复。
func TestR45P2AllSevenFixes(t *testing.T) {
	// P2-1：CustomLauncherPrelude 内置消毒，绝不拼入含注入元字符或非 https 的参数
	t.Run("P2-1_CustomLauncherPreludeSanitization", func(t *testing.T) {
		badEndpointOut := CustomLauncherPrelude(`https://evil.test"; id #`, "hf_secret_should_not_leak")
		if strings.Contains(badEndpointOut, "evil.test") || strings.Contains(badEndpointOut, "; id") || strings.Contains(badEndpointOut, "hf_secret_should_not_leak") {
			t.Fatalf("CustomLauncherPrelude 未拦截恶意 endpoint 并清空令牌:\n%s", badEndpointOut)
		}
		badTokenOut := CustomLauncherPrelude("https://huggingface.co", `hf_bad$(whoami)"`)
		if strings.Contains(badTokenOut, "$(whoami)") || strings.Contains(badTokenOut, "hf_bad") {
			t.Fatalf("CustomLauncherPrelude 未拦截恶意 token:\n%s", badTokenOut)
		}
		httpOut := CustomLauncherPrelude("http://insecure.example.com", "hf_secret_http")
		if strings.Contains(httpOut, "insecure.example.com") || strings.Contains(httpOut, "hf_secret_http") {
			t.Fatalf("CustomLauncherPrelude 未拦截非 https 链接:\n%s", httpOut)
		}
		if _, err := RenderCustomLauncherPrelude(`https://evil.test"; id #`, "tok"); err == nil {
			t.Fatal("RenderCustomLauncherPrelude 应拒绝非法 endpoint")
		}
		if _, err := RenderCustomLauncherPrelude("https://huggingface.co", "hf_bad$(id)"); err == nil {
			t.Fatal("RenderCustomLauncherPrelude 应拒绝含 Shell 元字符的 token")
		}
		if okOut, err := RenderCustomLauncherPrelude("https://HuggingFace.co///", "dummy-ok-token"); err != nil || !strings.Contains(okOut, `NEXUS_HF_TOKEN="dummy-ok-token"`) {
			t.Fatalf("RenderCustomLauncherPrelude 合法官方地址渲染异常: err=%v out=%s", err, okOut)
		}
	})

	py := findPythonBinary()
	if py == "" {
		t.Skip("缺少 Python")
	}

	// P2-2 / P2-3 / P2-4：voice_train.py & voice_train_core.py
	t.Run("P2-2_3_4_VoiceTrainSecurityAndRobustness", func(t *testing.T) {
		driver := `
import json, os, pathlib, sys, tempfile, threading
from unittest.mock import patch

vtc = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8")
vt = pathlib.Path(sys.argv[2]).read_text(encoding="utf-8")
scope = {"__name__": "test_r45_vt"}
exec(compile(vtc, "voice_train_core.py", "exec"), scope)
exec(compile(vt, "voice_train.py", "exec"), scope)

# 1. 路径穿越校验（绝对路径、.. 段）
with tempfile.TemporaryDirectory() as td:
    job = pathlib.Path(td) / "job"
    (job / "clips").mkdir(parents=True)
    ok_wav = job / "clips" / "0001.wav"
    ok_wav.write_bytes(b"RIFF")
    assert "resolve_job_audio" in scope, "缺少 resolve_job_audio 路径校验函数"
    assert scope["resolve_job_audio"](job, "clips/0001.wav") == ok_wav.resolve()
    for bad_rel in ("/etc/passwd", "../outside.wav", "clips/../../outside.wav", ""):
        try:
            scope["resolve_job_audio"](job, bad_rel)
            raise AssertionError(f"未拦截越界音频路径: {bad_rel!r}")
        except SystemExit:
            pass

    # 2. 学习率非有限值与非法值拦截
    assert "parse_learning_rate" in scope, "缺少 parse_learning_rate 学习率校验函数"
    assert scope["parse_learning_rate"]({}, 1e-4) == 1e-4
    assert scope["parse_learning_rate"]({"learning_rate": "5e-5"}, 1e-4) == 5e-5
    for bad_lr in ("nan", "inf", "-inf", float("nan"), float("inf"), 0, -0.001, 5.0, "abc", True):
        try:
            scope["parse_learning_rate"]({"learning_rate": bad_lr}, 1e-4)
            raise AssertionError(f"未拦截非法学习率: {bad_lr!r}")
        except SystemExit:
            pass

    # 3. train_qwen 对含特殊字符的 CACHE 目录经环境变量与 shlex.quote 安全转义
    repo = pathlib.Path(td) / "qwen_repo"
    (repo / "finetuning").mkdir(parents=True)
    (repo / "finetuning" / "sft_12hz.py").write_text('attn_implementation="flash_attention_2", log_with="tensorboard"', encoding="utf-8")
    tricky_cache = pathlib.PurePosixPath("/tmp/cache'$(id)\"x")
    captured = {}
    def fake_write_runner(j, lines):
        captured["lines"] = list(lines)
    with patch.dict(scope, CACHE=tricky_cache, ensure_repo=lambda m: repo, write_runner=fake_write_runner):
        rows = [{"audio": "clips/0001.wav", "text": "你好", "dur": 6.0}]
        scope["train_qwen"](job, {"steps": 1, "learning_rate": 2e-5}, rows, 30.0)
    joined = "\n".join(captured["lines"])
    # 绝对不能直接把未转义缓存路径插进 python -c 的引号字面量里
    assert "local_dir='" not in joined, f"train_qwen 仍直接将路径内插到单引号 Python 字符串:\n{joined}"
    assert "NEXUS_QWEN_BASE_DIR=" in joined, f"train_qwen 应经环境变量传递缓存路径:\n{joined}"

    # 4. P2-3: legacy_prep_idle 遇到 PermissionError 不抛异常
    proc = pathlib.Path(td) / "proc"
    (proc / "201").mkdir(parents=True)
    (proc / "201" / "cmdline").write_bytes(b"unrelated\0")
    orig_read_bytes = pathlib.Path.read_bytes
    def deny_201(self):
        if self == proc / "201" / "cmdline":
            raise PermissionError("access denied")
        return orig_read_bytes(self)
    with patch.object(pathlib.Path, "read_bytes", autospec=True, side_effect=deny_201):
        assert scope["legacy_prep_idle"](job, proc) is True

    # 5. P2-3: main() 在 verify_idle 与 stage 分支异常时均经顶层兜底输出 __NEXUS_TRAIN__ 失败回执
    receipts = []
    with patch.dict(scope, Path=pathlib.PurePosixPath, emit=receipts.append, legacy_prep_idle=lambda j: (_ for _ in ()).throw(RuntimeError("boom-verify"))), \
         patch.object(sys, "argv", ["voice_train.py", "cancel", "/content/nexus_train/train-abcdef12", '{"verify_idle": true}']):
        try:
            scope["main"]()
        except SystemExit:
            pass
    assert receipts and receipts[-1].get("ok") is False and "boom-verify" in receipts[-1].get("error", ""), f"verify_idle 异常未走顶层兜底回执: {receipts}"
    receipts.clear()
    class FakePosixJob(pathlib.PurePosixPath):
        def mkdir(self, parents=False, exist_ok=False): pass
    with patch.dict(scope, Path=FakePosixJob, emit=receipts.append, run_stage=lambda *a: (_ for _ in ()).throw(RuntimeError("boom-stage"))), \
         patch.object(sys, "argv", ["voice_train.py", "stage", "/content/nexus_train/train-abcdef12", '{"stage":"prep","token":"tok1"}', "echo hi"]):
        try:
            scope["main"]()
        except SystemExit:
            pass
    assert receipts and receipts[-1].get("ok") is False and "boom-stage" in receipts[-1].get("error", ""), f"stage 异常未走顶层兜底回执: {receipts}"

    # 6. P2-4: resolve_lora_cache 并发创建不报 FileExistsError
    conc_home = pathlib.Path(td) / "conc_home"
    conc_home.mkdir()
    errs = []
    barrier = threading.Barrier(6)
    def worker():
        try:
            barrier.wait()
            scope["resolve_lora_cache"]({"HOME": str(conc_home)}, create=True)
        except Exception as exc:
            errs.append(exc)
    ts = [threading.Thread(target=worker) for _ in range(6)]
    for t_ in ts: t_.start()
    for t_ in ts: t_.join()
    assert not errs, f"并发创建音色目录异常: {errs}"

print("R45_P2_VOICETRAIN_OK")
`
		cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver,
			filepath.Join("assets", "voice_train_core.py"),
			filepath.Join("assets", "voice_train.py"),
		)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil || !strings.Contains(string(out), "R45_P2_VOICETRAIN_OK") {
			t.Fatalf("P2-2/3/4 音色训练脚本校验失败: %v\n%s", rErr, string(out))
		}
		// 确认 transcription_server.py 与 voice_train*.py 均使用 exist_ok=True
		if !strings.Contains(TranscriptionServer(), "d.mkdir(mode=0o700, exist_ok=True)") {
			t.Errorf("transcription_server.py 建私有目录仍未使用 exist_ok=True")
		}
		if !strings.Contains(mustReadAsset("voice_train_core.py"), "d.mkdir(mode=0o700, exist_ok=True)") {
			t.Errorf("voice_train_core.py 建私有目录仍未使用 exist_ok=True")
		}
		if !strings.Contains(mustReadAsset("voice_train.py"), "dst.mkdir(mode=0o700, exist_ok=True)") {
			t.Errorf("voice_train.py 导出音色目录仍未使用 exist_ok=True")
		}
	})

	// P2-5：multimodal_voices.py 清理悬空软链自愈
	t.Run("P2-5_QwenTrainedDanglingSymlinkHeal", func(t *testing.T) {
		driver := `
import ast, os, sys, tempfile, types
from pathlib import Path
from unittest.mock import patch

class HTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code; self.detail = detail

with tempfile.TemporaryDirectory() as td:
    root = Path(td) / "loras"
    base = Path(td) / "base_model"
    vdir = root / "voice-112233445566"
    base.mkdir(); vdir.mkdir(parents=True)
    (base / "vocab.json").write_text("{}", encoding="utf-8")
    (vdir / "model.safetensors").write_bytes(b"w")
    (vdir / "config.json").write_text("{}", encoding="utf-8")
    dangling = vdir / "vocab.json"

    # 模拟悬空符号链接：is_symlink()=True 且 exists()=False，且在未先 unlink 时 symlink_to 抛 FileExistsError
    unlinked = []
    linked = []
    orig_is_symlink = Path.is_symlink
    orig_exists = Path.exists
    orig_unlink = Path.unlink
    orig_symlink_to = Path.symlink_to

    def fake_is_symlink(self):
        if self == dangling:
            return len(unlinked) == 0 or len(linked) > 0
        return orig_is_symlink(self)
    def fake_exists(self):
        if self == dangling:
            return len(linked) > 0
        return orig_exists(self)
    def fake_unlink(self, missing_ok=False):
        if self == dangling:
            unlinked.append(True)
            return
        return orig_unlink(self, missing_ok=missing_ok)
    def fake_symlink_to(self, target, target_is_directory=False):
        if self == dangling:
            if not unlinked:
                raise FileExistsError("dangling symlink exists")
            linked.append(target)
            return
        return orig_symlink_to(self, target, target_is_directory=target_is_directory)

    class FakeQwen:
        @classmethod
        def from_pretrained(cls, path, **kw): return cls()
    sys.modules["qwen_tts"] = types.SimpleNamespace(Qwen3TTSModel=FakeQwen)
    sys.modules["torch"] = types.SimpleNamespace(cuda=types.SimpleNamespace(is_available=lambda: False, empty_cache=lambda: None), float32="fp32")

    scope = dict(HTTPException=HTTPException, Path=Path, Optional=__import__("typing").Optional, Any=object,
                 VOICE_LORA_DIR=str(root), MODEL_DIR=str(base), _QWEN_TRAINED={}, _pick_torch_dtype=lambda: None)
    fns = [n for n in ast.parse(sys.stdin.read()).body if isinstance(n, ast.FunctionDef) and n.name in ("_trained_dir", "_qwen_trained_pipe")]
    exec(compile(ast.Module(body=fns, type_ignores=[]), "mv.py", "exec"), scope)

    with patch.object(Path, "is_symlink", autospec=True, side_effect=fake_is_symlink), \
         patch.object(Path, "exists", autospec=True, side_effect=fake_exists), \
         patch.object(Path, "unlink", autospec=True, side_effect=fake_unlink), \
         patch.object(Path, "symlink_to", autospec=True, side_effect=fake_symlink_to):
        scope["_qwen_trained_pipe"]("voice-112233445566")
    assert unlinked and linked == [base / "vocab.json"], f"未清理并重建悬空软链: unlinked={unlinked} linked={linked}"
print("R45_P2_DANGLING_OK")
`
		cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver)
		cmd.Stdin = strings.NewReader(MultimodalServerSource())
		out, rErr := cmd.CombinedOutput()
		if rErr != nil || !strings.Contains(string(out), "R45_P2_DANGLING_OK") {
			t.Fatalf("P2-5 悬空符号链接自愈测试失败: %v\n%s", rErr, string(out))
		}
	})

	// P2-6：multimodal_server.py 参数校验前置 + 千问训练分支拒绝参考录音与非默认音色
	t.Run("P2-6_MultimodalPreValidationBeforeLoad", func(t *testing.T) {
		driver := `
import ast, base64, os, re, sys, tempfile
from pathlib import Path
from types import SimpleNamespace

class HTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code; self.detail = detail

loads = []
scope = dict(
    Path=Path, os=os, base64=base64, tempfile=tempfile, re=re,
    HTTPException=HTTPException, _AudReq=object, Any=object, Optional=__import__("typing").Optional,
    _DEFAULT_VOICE_ALIASES={"", "alloy", "default"},
    _apply_voxcpm_lora=lambda pipe, lid: loads.append(("voxcpm", lid)),
    _omnivoice_adapter=lambda pipe, lid: loads.append(("omni", lid)),
    _qwen_trained_pipe=lambda lid: loads.append(("qwen", lid)),
    _reference_wav_path=lambda req: "/tmp/ref.wav" if (req.reference_audio_b64 or "").strip() else None,
    _pcm_to_wav_bytes=lambda a, sr: b"wav",
    _build_torch_generator=lambda s: None,
)
fns = [n for n in ast.parse(sys.stdin.read()).body if isinstance(n, ast.FunctionDef) and n.name in ("_validate_audio_request", "_run_audio_forward_locked", "_run_audio_forward_inner")]
exec(compile(ast.Module(body=fns, type_ignores=[]), "ms.py", "exec"), scope)
fwd = scope["_run_audio_forward_locked"]

def req(**kw):
    return SimpleNamespace(**({"input": "你好", "voice": "default", "speed": 1.0, "seed": None,
                               "reference_audio_b64": None, "reference_text": None, "lora_id": "voice-aaaaaaaaaaaa"} | kw))

def expect_422_without_load(kind, r, steps=None):
    loads.clear()
    try:
        fwd(None, kind, r, steps)
        raise AssertionError(f"非法请求未被拦截: kind={kind} req={r} steps={steps}")
    except HTTPException as exc:
        assert exc.status_code == 422, exc.status_code
    assert loads == [], f"参数校验未前置，已触发昂贵加载/切换: {loads}"

# 1. Qwen 训练音色：拒绝 speed/steps/seed、拒绝参考录音、拒绝非默认音色，且绝不触发 _qwen_trained_pipe
expect_422_without_load("qwen_tts", req(speed=1.5))
expect_422_without_load("qwen_tts", req(), steps=8)
expect_422_without_load("qwen_tts", req(seed=42))
expect_422_without_load("qwen_tts", req(reference_audio_b64=base64.b64encode(b"RIFF0000WAVE" + b"x"*40).decode()))
expect_422_without_load("qwen_tts", req(voice="Vivian"))

# 2. VoxCPM / OmniVoice：非法参数同样在热切换 LoRA/适配器前被拦截
expect_422_without_load("voxcpm", req(speed=1.5))
expect_422_without_load("voxcpm", req(voice="custom_speaker"))
expect_422_without_load("omnivoice", req(seed=7))
expect_422_without_load("omnivoice", req(), steps=5)

print("R45_P2_PREVAL_OK")
`
		cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver)
		cmd.Stdin = strings.NewReader(MultimodalServerSource())
		out, rErr := cmd.CombinedOutput()
		if rErr != nil || !strings.Contains(string(out), "R45_P2_PREVAL_OK") {
			t.Fatalf("P2-6 参数校验前置与千问训练约束测试失败: %v\n%s", rErr, string(out))
		}
	})

	// P2-7：vllm_parser_probe.py 多管理器验证不短路 + 直出模式隔离原生 FD1 + O_NOFOLLOW 安全写入
	t.Run("P2-7_ParserProbeMultiMgrAndFD1Isolation", func(t *testing.T) {
		tmpDir := t.TempDir()
		fakeSite := filepath.Join(tmpDir, "site")
		for _, sub := range []string{
			"vllm",
			"vllm/tool_parsers",
			"vllm/entrypoints",
			"vllm/entrypoints/openai",
			"vllm/entrypoints/openai/tool_parsers",
		} {
			if err := os.MkdirAll(filepath.Join(fakeSite, sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		writeF := func(rel, content string) {
			if err := os.WriteFile(filepath.Join(fakeSite, rel), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		writeF("vllm/__init__.py", "import os\nos.write(1, b'NATIVE_FD1_NOISE_LINE\\n')\n")
		// 第一个管理器不含 qwen4 且抛 KeyError；第二个管理器实际可加载 qwen4！
		writeF("vllm/tool_parsers/__init__.py", strings.Join([]string{
			"class ToolParserManager:",
			"    @staticmethod",
			"    def list_registered(): return ['hermes']",
			"    @staticmethod",
			"    def get_tool_parser(name):",
			"        if name == 'hermes': return object",
			"        raise KeyError(name)",
		}, "\n")+"\n")
		writeF("vllm/entrypoints/__init__.py", "\n")
		writeF("vllm/entrypoints/openai/__init__.py", "\n")
		writeF("vllm/entrypoints/openai/api_server.py", "import sys\nif '--help' in sys.argv: print('--allowed-media-domains --enable-auto-tool-choice --tool-call-parser')\n")
		writeF("vllm/entrypoints/openai/tool_parsers/__init__.py", strings.Join([]string{
			"class ToolParserManager:",
			"    @staticmethod",
			"    def list_registered(): return ['qwen4']",
			"    @staticmethod",
			"    def get_tool_parser(name):",
			"        if name == 'qwen4': return object",
			"        raise KeyError(name)",
		}, "\n")+"\n")

		// 在真实子进程中运行 vllm_parser_probe.py（无 NEXUS_VLLM_PARSER_OUT，测试直出模式 FD1 隔离 + 多管理器不短路）
		probePath := filepath.Join("assets", "vllm_parser_probe.py")
		c := exec.Command(py, "-X", "utf8", probePath)
		c.Env = append(os.Environ(),
			"PYTHONPATH="+fakeSite,
			"NEXUS_CHECK_MODEL_ID=OpenUncensored/Qwen4-35B-A3B-Uncensored",
			"NEXUS_VLLM_TOOL_PARSER=qwen4",
			"NEXUS_VLLM_REASONING_PARSER=none",
			"NEXUS_VLLM_EXTRA_ARGS=",
		)
		// 显式清空 NEXUS_VLLM_PARSER_OUT 确保走直出模式
		c.Env = append(c.Env, "NEXUS_VLLM_PARSER_OUT=")
		var stdoutBuf, stderrBuf strings.Builder
		c.Stdout = &stdoutBuf
		c.Stderr = &stderrBuf
		if rErr := c.Run(); rErr != nil {
			t.Fatalf("直出运行 vllm_parser_probe.py 失败: %v\nstdout=%s\nstderr=%s", rErr, stdoutBuf.String(), stderrBuf.String())
		}
		gotOut := strings.TrimSpace(stdoutBuf.String())
		if strings.Contains(gotOut, "NATIVE_FD1_NOISE_LINE") {
			t.Fatalf("直出模式未隔离底层 FD1 噪声日志，stdout 已被污染:\n%s", gotOut)
		}
		if !strings.Contains(gotOut, "--tool-call-parser qwen4") {
			t.Fatalf("多管理器验证在首个管理器 KeyError 时提前短路，未命中次管理器中的 qwen4，stdout=%q stderr=%q", gotOut, stderrBuf.String())
		}
		if !strings.Contains(mustReadAsset("vllm_parser_probe.py"), "O_NOFOLLOW") {
			t.Errorf("vllm_parser_probe.py 写入参数文件缺少 O_NOFOLLOW 防软链竞态")
		}
		if runtime.GOOS == "linux" && !strings.Contains(stderrBuf.String(), "NATIVE_FD1_NOISE_LINE") {
			t.Errorf("预期被隔离的原生 FD1 噪声应导向 stderr，实际 stderr=%q", stderrBuf.String())
		}
	})
}
