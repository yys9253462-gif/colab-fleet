package runtimes

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func extractMultimodalRunnerBody(t *testing.T, script string) string {
	t.Helper()
	const tag = "cat <<'__NEXUS_MM_RUNNER__'"
	idx := strings.Index(script, tag)
	if idx < 0 {
		t.Fatal("未找到多模态内层运行脚本起始标记")
	}
	nl := strings.IndexByte(script[idx:], '\n')
	if nl < 0 {
		t.Fatal("多模态内层运行脚本起始行缺少换行")
	}
	rest := script[idx+nl+1:]
	body, _, ok := strings.Cut(rest, "\n__NEXUS_MM_RUNNER__\n")
	if !ok {
		t.Fatal("未找到多模态内层运行脚本结束标记")
	}
	return body
}

// TestS54S53P250MultimodalHalfCreatedVenvCleanedAndFallsBackToHost 验证 S53-P2-50：
// 1) python3 -m venv 半途失败（已建 bin/python 但 ensurepip 失败缺 pip）时，必须清理残缺目录并安全回退宿主机 python3；
// 2) 磁盘已有历史中断遗留的残缺 venv 目录时，必须识别未就绪并清理重建或回退；
// 3) 历史完整 venv（无就绪标记但 pip 正常）可直接复用不误删。
func TestS54S53P250MultimodalHalfCreatedVenvCleanedAndFallsBackToHost(t *testing.T) {
	bashBin := findBashForR29Test(t)
	if runtime.GOOS == "windows" {
		if lookupWorkingPython3() == "" {
			t.Skip("Windows 侧缺少可执行 python3，跳过 bash 实跑（已在 WSL Linux 强制实跑）")
		}
	}
	script, err := RenderMultimodalLauncher(MultimodalParams{
		Modality: "audio",
		ModelID:  "org/custom-audio",
		Port:     8090,
	})
	if err != nil {
		t.Fatalf("渲染多模态脚本失败: %v", err)
	}
	runner := extractMultimodalRunnerBody(t, script)
	startIdx := strings.Index(runner, "_nexus_mm_safe_chain()")
	endIdx := strings.Index(runner, "NEXUS_MISSING_PKGS=")
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatalf("未能定位多模态虚拟环境构建段: start=%d end=%d", startIdx, endIdx)
	}
	venvBlock := runner[startIdx:endIdx]

	t.Run("首次建venv半途ensurepip失败后清理残缺目录并回退宿主机", func(t *testing.T) {
		tmpDir := t.TempDir()
		fakeOpt := filepath.Join(tmpDir, "opt_envs")
		fakeBin := filepath.Join(tmpDir, "fakebin")
		fakeRun := filepath.Join(tmpDir, "run")
		for _, d := range []string{fakeOpt, fakeBin, fakeRun} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		realPy := lookupWorkingPython3()
		if realPy == "" {
			t.Skip("缺少可执行 python3")
		}
		winLockShim := ""
		if runtime.GOOS == "windows" {
			winLockShim = `if [ "${1:-}" = "-c" ] && [[ "${2:-}" == *"import fcntl"* ]]; then
  exec "` + toPOSIXPathForBash(realPy) + `" -c 'import msvcrt,os,sys,time
fd=os.open(sys.argv[1],os.O_CREAT|os.O_RDWR)
while True:
    try:
        os.lseek(fd,0,os.SEEK_SET); msvcrt.locking(fd,msvcrt.LK_NBLCK,1); break
    except OSError:
        time.sleep(0.03)
sys.stdout.buffer.write(b"OK\n"); sys.stdout.buffer.flush(); sys.stdin.read()
try:
    os.lseek(fd,0,os.SEEK_SET); msvcrt.locking(fd,msvcrt.LK_UNLCK,1)
except OSError:
    pass
os.close(fd)' "$3"
fi
`
		}
		// 构造假 python3：-m venv 时先建 bin/python 软链/可执行脚本（调用 -m pip 返回 1）然后以退出码 1 模拟 ensurepip 失败。
		fakePy := `#!/usr/bin/env bash
` + winLockShim + `if [ "${1:-}" = "-m" ] && [ "${2:-}" = "venv" ]; then
  dest="${@: -1}"
  mkdir -p "$dest/bin"
  cat > "$dest/bin/python" <<'EOF'
#!/usr/bin/env bash
if [ "${1:-}" = "-m" ] && [ "${2:-}" = "pip" ]; then
  echo "No module named pip" >&2
  exit 1
fi
exec "` + toPOSIXPathForBash(realPy) + `" "$@"
EOF
  chmod 700 "$dest/bin/python"
  echo "include-system-site-packages = true" > "$dest/pyvenv.cfg"
  exit 1
fi
exec "` + toPOSIXPathForBash(realPy) + `" "$@"
`
		if err := os.WriteFile(filepath.Join(fakeBin, "python3"), []byte(fakePy), 0o700); err != nil {
			t.Fatal(err)
		}
		block := strings.ReplaceAll(venvBlock, `"/opt/nexus-envs"`, `"`+toPOSIXPathForBash(fakeOpt)+`"`)
		harness := `set -e
set -f
export HOME="` + toPOSIXPathForBash(tmpDir) + `"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(fakeRun) + `"
export NEXUS_MM_ENV_PROFILE="audio"
export NEXUS_DISABLE_UV="1"
export PATH="` + toPOSIXPathForBash(fakeBin) + `:$PATH"
` + block + `
printf 'PY=%s ISOLATED=%s ENV_EXISTS=%d\n' "$NEXUS_MM_PY" "$NEXUS_USE_ISOLATED_VENV" "$([ -e "$NEXUS_ENV_ROOT" ] && echo 1 || echo 0)"
`
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil {
			t.Fatalf("执行半途失败 venv 场景报错: %v\n%s", rErr, string(out))
		}
		got := string(out)
		if !strings.Contains(got, "PY=python3 ISOLATED=0 ENV_EXISTS=0") {
			t.Fatalf("半途失败的虚拟环境未清理并回退宿主机 python3，实际输出:\n%s", got)
		}
	})

	t.Run("既有历史完整venv无就绪标记时验证pip可用直接复用不误删", func(t *testing.T) {
		tmpDir := t.TempDir()
		fakeOpt := filepath.Join(tmpDir, "opt_envs")
		envDir := filepath.Join(fakeOpt, "audio")
		fakeRun := filepath.Join(tmpDir, "run")
		for _, d := range []string{filepath.Join(envDir, "bin"), fakeRun} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		realPy := lookupWorkingPython3()
		if realPy == "" {
			t.Skip("缺少可执行 python3")
		}
		goodVenvPy := `#!/usr/bin/env bash
if [ "${1:-}" = "-m" ] && [ "${2:-}" = "pip" ] && [ "${3:-}" = "--version" ]; then
  echo "pip 24.0"
  exit 0
fi
exec "` + toPOSIXPathForBash(realPy) + `" "$@"
`
		if err := os.WriteFile(filepath.Join(envDir, "bin", "python"), []byte(goodVenvPy), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(envDir, "pyvenv.cfg"), []byte("include-system-site-packages = true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(envDir, "keep_marker"), []byte("ok"), 0o600); err != nil {
			t.Fatal(err)
		}
		winPyLockEnv := ""
		if runtime.GOOS == "windows" {
			winBin := filepath.Join(tmpDir, "winbin")
			if err := os.MkdirAll(winBin, 0o700); err != nil {
				t.Fatal(err)
			}
			winPy := `#!/usr/bin/env bash
if [ "${1:-}" = "-c" ] && [[ "${2:-}" == *"import fcntl"* ]]; then
  exec "` + toPOSIXPathForBash(realPy) + `" -c 'import msvcrt,os,sys,time
fd=os.open(sys.argv[1],os.O_CREAT|os.O_RDWR)
while True:
    try:
        os.lseek(fd,0,os.SEEK_SET); msvcrt.locking(fd,msvcrt.LK_NBLCK,1); break
    except OSError:
        time.sleep(0.03)
sys.stdout.buffer.write(b"OK\n"); sys.stdout.buffer.flush(); sys.stdin.read()
try:
    os.lseek(fd,0,os.SEEK_SET); msvcrt.locking(fd,msvcrt.LK_UNLCK,1)
except OSError:
    pass
os.close(fd)' "$3"
fi
exec "` + toPOSIXPathForBash(realPy) + `" "$@"
`
			if err := os.WriteFile(filepath.Join(winBin, "python3"), []byte(winPy), 0o700); err != nil {
				t.Fatal(err)
			}
			winPyLockEnv = `export PATH="` + toPOSIXPathForBash(winBin) + `:$PATH"` + "\n"
		}
		block := strings.ReplaceAll(venvBlock, `"/opt/nexus-envs"`, `"`+toPOSIXPathForBash(fakeOpt)+`"`)
		harness := `set -e
set -f
export HOME="` + toPOSIXPathForBash(tmpDir) + `"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(fakeRun) + `"
export NEXUS_MM_ENV_PROFILE="audio"
` + winPyLockEnv + block + `
printf 'PY=%s ISOLATED=%s KEEP=%d\n' "$NEXUS_MM_PY" "$NEXUS_USE_ISOLATED_VENV" "$([ -f "$NEXUS_ENV_ROOT/keep_marker" ] && echo 1 || echo 0)"
`
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil {
			t.Fatalf("执行历史完整 venv 复用场景报错: %v\n%s", rErr, string(out))
		}
		got := string(out)
		if !strings.Contains(got, "ISOLATED=1 KEEP=1") {
			t.Fatalf("历史完整 venv 被误删或未复用，输出:\n%s", got)
		}
	})
}

// TestS54P254MultimodalConcurrentSharedVenvSerializedByLock 验证 P2-54：
// 两路同档位多模态启动器并发进入共享虚拟环境初始化与依赖安装时，必须通过按档位排他文件锁严格串行化，
// 绝不允许次发进程在首发进程建 venv / ensurepip 半途闯入破坏目录，且阶段 B.5 固定版 diffusers 安装同样受锁保护。
func TestS54P254MultimodalConcurrentSharedVenvSerializedByLock(t *testing.T) {
	bashBin := findBashForR29Test(t)
	if runtime.GOOS == "windows" {
		if lookupWorkingPython3() == "" {
			t.Skip("Windows 侧缺少可执行 python3，跳过并发锁实跑（已在 WSL Linux 强制实跑）")
		}
	}
	script, err := RenderMultimodalLauncher(MultimodalParams{
		Modality: "image",
		ModelID:  "black-forest-labs/FLUX.1-dev",
		Port:     8188,
	})
	if err != nil {
		t.Fatalf("渲染多模态脚本失败: %v", err)
	}
	runner := extractMultimodalRunnerBody(t, script)
	startIdx := strings.Index(runner, "_nexus_mm_safe_chain()")
	endIdx := strings.Index(runner, "export NEXUS_MM_PATH_FILE=")
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatalf("未能定位多模态阶段 A 环境准备段: start=%d end=%d", startIdx, endIdx)
	}
	stageA := runner[startIdx:endIdx]
	// 同步检查阶段 B.5 固定版 diffusers 安装段也必须处于档位排他锁保护下。
	b5Idx := strings.Index(runner, "# 阶段 B.5：")
	if b5Idx < 0 {
		t.Fatal("未找到阶段 B.5")
	}
	stageB5 := runner[b5Idx:]

	tmpDir := t.TempDir()
	fakeOpt := filepath.Join(tmpDir, "opt_envs")
	fakeBin := filepath.Join(tmpDir, "fakebin")
	fakeRun := filepath.Join(tmpDir, "run")
	for _, d := range []string{fakeOpt, fakeBin, fakeRun} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	realPy := lookupWorkingPython3()
	if realPy == "" {
		t.Skip("缺少可执行 python3")
	}
	timeline := filepath.Join(tmpDir, "timeline.log")
	enteredFlag := filepath.Join(tmpDir, "p1_in_venv")

	// 构造假 python3：在 -m venv 阶段先建半成品 bin/python（缺 pip）并落标记文件，等待短暂窗口模拟 ensurepip 耗时，
	// 再补齐完整可用 bin/python；其他调用转发真实 python3（但跳过真实网络 pip 安装与核心 import 检查）。
	winLockShim := ""
	if runtime.GOOS == "windows" {
		// Windows Git Bash 缺少 flock 且原生 Python 无 POSIX fcntl，测试桩用 msvcrt 字节锁在 Windows 真实模拟阻塞排他锁。
		winLockShim = `if [ "${1:-}" = "-c" ] && [[ "${2:-}" == *"import fcntl"* ]]; then
  exec "` + toPOSIXPathForBash(realPy) + `" -c 'import msvcrt,os,sys,time
fd=os.open(sys.argv[1],os.O_CREAT|os.O_RDWR)
while True:
    try:
        os.lseek(fd,0,os.SEEK_SET); msvcrt.locking(fd,msvcrt.LK_NBLCK,1); break
    except OSError:
        time.sleep(0.03)
print("OK",flush=True); sys.stdin.read()
try:
    os.lseek(fd,0,os.SEEK_SET); msvcrt.locking(fd,msvcrt.LK_UNLCK,1)
except OSError:
    pass
os.close(fd)' "$3"
fi
`
	}
	fakePy := `#!/usr/bin/env bash
` + winLockShim + `if [ "${1:-}" = "-m" ] && [ "${2:-}" = "venv" ]; then
  dest="${@: -1}"
  printf 'VENV_START:%s\n' "${TEST_WORKER:-?}" >> "` + toPOSIXPathForBash(timeline) + `"
  mkdir -p "$dest/bin"
  cat > "$dest/bin/python" <<'EOF'
#!/usr/bin/env bash
if [ "${1:-}" = "-m" ] && [ "${2:-}" = "pip" ]; then exit 1; fi
exec "` + toPOSIXPathForBash(realPy) + `" "$@"
EOF
  chmod 700 "$dest/bin/python"
  echo "include-system-site-packages = true" > "$dest/pyvenv.cfg"
  : > "` + toPOSIXPathForBash(enteredFlag) + `"
  sleep 0.5
  # 若无互斥锁，并发进程 P2 此时已闯入并把正在建的半成品目录删除或破坏
  [ -d "$dest/bin" ] || { printf 'VENV_CORRUPTED:%s\n' "${TEST_WORKER:-?}" >> "` + toPOSIXPathForBash(timeline) + `"; exit 1; }
  cat > "$dest/bin/python" <<'EOF'
#!/usr/bin/env bash
if [ "${1:-}" = "-m" ] && [ "${2:-}" = "pip" ] && [ "${3:-}" = "--version" ]; then echo "pip 24.0"; exit 0; fi
if [ "${1:-}" = "-m" ] && [ "${2:-}" = "pip" ] && [ "${3:-}" = "install" ]; then
  printf 'PIP_INSTALL:%s\n' "${TEST_WORKER:-?}" >> "` + toPOSIXPathForBash(timeline) + `"
  exit 0
fi
if [ "${1:-}" = "-c" ]; then
  case "${2:-}" in
    *"import hf_transfer"*|*"import diffusers"*|*"import torch"*) exit 0 ;;
  esac
fi
if [ "${1:-}" = "-" ]; then
  cat >/dev/null
  # 模拟缺失依赖返回空串（避免真正装包）并把依赖检查阶段记录到时间线
  printf 'PKG_CHECK:%s\n' "${TEST_WORKER:-?}" >> "` + toPOSIXPathForBash(timeline) + `"
  exit 0
fi
exec "` + toPOSIXPathForBash(realPy) + `" "$@"
EOF
  chmod 700 "$dest/bin/python"
  printf 'VENV_END:%s\n' "${TEST_WORKER:-?}" >> "` + toPOSIXPathForBash(timeline) + `"
  exit 0
fi
if [ "${1:-}" = "-c" ]; then
  case "${2:-}" in
    *"import hf_transfer"*|*"import diffusers"*|*"import torch"*) exit 0 ;;
  esac
fi
if [ "${1:-}" = "-" ]; then
  case "${2:-}" in
    *"opt_envs"*) exec "` + toPOSIXPathForBash(realPy) + `" "$@" ;;
    *) cat >/dev/null; printf 'HOST_CHECK:%s\n' "${TEST_WORKER:-?}" >> "` + toPOSIXPathForBash(timeline) + `"; exit 0 ;;
  esac
fi
exec "` + toPOSIXPathForBash(realPy) + `" "$@"
`
	if err := os.WriteFile(filepath.Join(fakeBin, "python3"), []byte(fakePy), 0o700); err != nil {
		t.Fatal(err)
	}

	block := strings.ReplaceAll(stageA, `"/opt/nexus-envs"`, `"`+toPOSIXPathForBash(fakeOpt)+`"`)
	workerScript := `set -e
set -f
export HOME="` + toPOSIXPathForBash(tmpDir) + `"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(fakeRun) + `"
export NEXUS_MM_MODALITY="audio"
export NEXUS_MM_ENV_PROFILE="diffusers"
export NEXUS_DISABLE_UV="1"
export PATH="` + toPOSIXPathForBash(fakeBin) + `:$PATH"
` + block + `
printf 'DONE:%s:ISOLATED=%s\n' "$TEST_WORKER" "$NEXUS_USE_ISOLATED_VENV" >> "` + toPOSIXPathForBash(timeline) + `"
`
	workerFile := filepath.Join(tmpDir, "worker.sh")
	if err := os.WriteFile(workerFile, []byte(workerScript), 0o700); err != nil {
		t.Fatal(err)
	}

	driver := `set -e
TEST_WORKER=P1 bash "` + toPOSIXPathForBash(workerFile) + `" >"` + toPOSIXPathForBash(filepath.Join(tmpDir, "p1.out")) + `" 2>&1 &
PID1=$!
for _i in $(seq 1 50); do
  [ -f "` + toPOSIXPathForBash(enteredFlag) + `" ] && break
  sleep 0.05
done
TEST_WORKER=P2 bash "` + toPOSIXPathForBash(workerFile) + `" >"` + toPOSIXPathForBash(filepath.Join(tmpDir, "p2.out")) + `" 2>&1 &
PID2=$!
wait "$PID1"
wait "$PID2"
`
	cmd := exec.Command(bashBin, "--noprofile", "--norc", "-c", driver)
	cmd.Dir = tmpDir
	out, rErr := cmd.CombinedOutput()
	p1Out, _ := os.ReadFile(filepath.Join(tmpDir, "p1.out"))
	p2Out, _ := os.ReadFile(filepath.Join(tmpDir, "p2.out"))
	tlBytes, _ := os.ReadFile(timeline)
	tl := string(tlBytes)
	if rErr != nil {
		t.Fatalf("并发共享 venv 进程失败: %v\ndriver=%s\np1=%s\np2=%s\ntimeline:\n%s", rErr, string(out), string(p1Out), string(p2Out), tl)
	}
	if strings.Contains(tl, "VENV_CORRUPTED") {
		t.Fatalf("并发闯入破坏了正在创建的 venv，timeline:\n%s", tl)
	}
	if strings.Count(tl, "VENV_START:") != 1 {
		t.Fatalf("两路并发进程未互斥串行，重复进入 venv 创建（期望 1 次，实际 %d 次），timeline:\n%s\np1=%s\np2=%s", strings.Count(tl, "VENV_START:"), tl, string(p1Out), string(p2Out))
	}
	if !strings.Contains(tl, "DONE:P1:ISOLATED=1") || !strings.Contains(tl, "DONE:P2:ISOLATED=1") {
		t.Fatalf("两路并发进程都应安全使用隔离 venv，timeline:\n%s\np1=%s\np2=%s", tl, string(p1Out), string(p2Out))
	}
	if strings.Index(tl, "VENV_END:P1") > strings.Index(tl, "PKG_CHECK:P2") {
		t.Fatalf("次发进程 P2 在首发进程 P1 完成建 venv 前提前进入包检查，未受锁串行，timeline:\n%s", tl)
	}
	if !strings.Contains(stageB5, "_nexus_env_lock_acquire") || !strings.Contains(stageB5, "_nexus_env_lock_release") {
		t.Errorf("阶段 B.5 固定版 diffusers 安装未接入按档位排他锁")
	}
}

// TestS54P256ModularMiniMaxMusic3RenamedRepoUsesDiffusersAndStageB5 验证 P2-56：
// 克隆或改名不含 minimax-music 字样的音频配方，只要 pipeline_kind=modular_minimax_music3，
// 渲染层必须归入 diffusers 档位，且启动器阶段 B.5 必须同步识别 NEXUS_MM_PIPELINE_KIND 执行固定版 diffusers 自检补装。
func TestS54P256ModularMiniMaxMusic3RenamedRepoUsesDiffusersAndStageB5(t *testing.T) {
	bashBin := findBashForR29Test(t)
	script, err := RenderMultimodalLauncher(MultimodalParams{
		Modality:     "audio",
		ModelID:      "myorg/custom-song-v3",
		PipelineKind: "modular_minimax_music3",
		Port:         8090,
	})
	if err != nil {
		t.Fatalf("渲染改名 modular_minimax_music3 音频配方失败: %v", err)
	}
	if !strings.Contains(script, `export NEXUS_MM_ENV_PROFILE="diffusers"`) {
		t.Fatalf("改名 modular_minimax_music3 音频配方未归入 diffusers 档位")
	}
	if !strings.Contains(script, `import diffusers, transformers, accelerate, fastapi, uvicorn, soundfile, einops`) {
		t.Fatalf("改名 modular_minimax_music3 音频配方未配置 diffusers 核验导入列表")
	}

	if prof, imports := ResolveMultimodalEnvProfile("audio", "myorg/custom-song-v3", nil, "modular_minimax_music3"); prof != "diffusers" || !strings.Contains(imports, "diffusers") {
		t.Fatalf("ResolveMultimodalEnvProfile 未按 pipeline_kind=modular_minimax_music3 归入 diffusers：prof=%q imports=%q", prof, imports)
	}
	// 实跑阶段 B.5：即便仅设置 NEXUS_MM_PIPELINE_KIND="modular_minimax_music3"（故意令 ENV_PROFILE=audio），
	// 也必须进入阶段 B.5 检测到缺失 MiniMaxMusic3ConditionEncoder 并触发固定版 diffusers 安装。
	runner := extractMultimodalRunnerBody(t, script)
	b5Idx := strings.Index(runner, "# 阶段 B.5：")
	execIdx := strings.LastIndex(runner, "_nexus_verify_mm_py \"$NEXUS_MM_PY\"")
	if b5Idx < 0 || execIdx <= b5Idx {
		t.Fatalf("未能定位阶段 B.5 片段: b5=%d exec=%d", b5Idx, execIdx)
	}
	stageB5 := runner[b5Idx:execIdx]
	tmpDir := t.TempDir()
	fakeSite := filepath.Join(tmpDir, "site")
	modelDir := filepath.Join(tmpDir, "model")
	for _, d := range []string{fakeSite, modelDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// 构造旧版 diffusers（缺 MiniMaxMusic3ConditionEncoder）
	if err := os.WriteFile(filepath.Join(fakeSite, "diffusers.py"), []byte("class ModularPipeline: pass\nclass ComponentsManager: pass\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	realPy := requirePythonForTest(t)
	fakePy := filepath.Join(tmpDir, "fake_mm_py.sh")
	pipLog := filepath.Join(tmpDir, "pip.log")
	pyStub := `#!/usr/bin/env bash
if [ "${1:-}" = "-m" ] && [ "${2:-}" = "pip" ]; then
  printf 'PIP:%s\n' "$*" >> "` + toPOSIXPathForBash(pipLog) + `"
  printf 'class MiniMaxMusic3ConditionEncoder: pass\n' >> "` + toPOSIXPathForBash(filepath.Join(fakeSite, "diffusers.py")) + `"
  exit 0
fi
exec "` + toPOSIXPathForBash(realPy) + `" "$@"
`
	if err := os.WriteFile(fakePy, []byte(pyStub), 0o700); err != nil {
		t.Fatal(err)
	}
	harness := `set -e
export NEXUS_MM_MODALITY="audio"
export NEXUS_MM_ENV_PROFILE="audio"
export NEXUS_MM_REPO="myorg/custom-song-v3"
export NEXUS_MM_PIPELINE_KIND="modular_minimax_music3"
export NEXUS_MM_LOCAL_DIR="` + toPOSIXPathForBash(modelDir) + `"
export NEXUS_MM_PY="` + toPOSIXPathForBash(fakePy) + `"
export PYTHONPATH="` + toPOSIXPathForBash(fakeSite) + `"
_nexus_env_lock_acquire() { :; }
_nexus_env_lock_release() { :; }
_nexus_uv_pip_install() { uv pip install --python "$NEXUS_MM_PY" "$@"; }
uv() {
  printf 'UV:%s\n' "$*" >> "` + toPOSIXPathForBash(pipLog) + `"
  printf 'class MiniMaxMusic3ConditionEncoder: pass\n' >> "` + toPOSIXPathForBash(filepath.Join(fakeSite, "diffusers.py")) + `"
  return 0
}
` + stageB5 + "\n"
	cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
	cmd.Dir = tmpDir
	cmd.Stdin = strings.NewReader(harness)
	out, rErr := cmd.CombinedOutput()
	if rErr != nil {
		t.Fatalf("执行阶段 B.5 实测失败: %v\n%s", rErr, string(out))
	}
	logBytes, _ := os.ReadFile(pipLog)
	if !strings.Contains(string(logBytes), "diffusers.git@c09288269fc9aa6902686dc29c38ef6af77c8d65") {
		t.Fatalf("阶段 B.5 未识别 NEXUS_MM_PIPELINE_KIND=modular_minimax_music3 触发固定版 diffusers 安装，安装日志=%q\n输出:\n%s", string(logBytes), string(out))
	}
}

// TestS55M2202MultimodalEnvLockHandshakeFDCloseAndOwnerGuard 验证 S55-P2-55（M22-02 合并 X8-04）：
// 1) Python 协程回退锁分支未收到 OK 握手时必须失败拦截并退出非零，严禁无锁进入虚拟环境清理/重建临界区；
// 2) _nexus_env_lock_release 必须同步关闭协程读端与写端，连续两次加解锁零文件描述符泄漏；
// 3) flock 分支在打开锁文件前必须校验非软链、常规文件（-f）且属主为当前用户（-O）。
func TestS55M2202MultimodalEnvLockHandshakeFDCloseAndOwnerGuard(t *testing.T) {
	bashBin := findBashForR29Test(t)
	script, err := RenderMultimodalLauncher(MultimodalParams{
		Modality: "image",
		ModelID:  "black-forest-labs/FLUX.1-dev",
		Port:     8188,
	})
	if err != nil {
		t.Fatalf("渲染多模态脚本失败: %v", err)
	}
	runner := extractMultimodalRunnerBody(t, script)
	lockStart := strings.Index(runner, "NEXUS_ENV_LOCK=")
	lockEnd := strings.Index(runner, "\n_nexus_env_lock_acquire\n")
	if lockStart < 0 || lockEnd <= lockStart {
		t.Fatalf("未定位多模态环境锁定义段: start=%d end=%d", lockStart, lockEnd)
	}
	lockBlock := runner[lockStart:lockEnd]

	t.Run("Python协程锁未输出OK握手时拦截退出严禁无锁放行", func(t *testing.T) {
		tmpDir := t.TempDir()
		harness := `set -e
set -f
_NEXUS_ENV_BASE="` + toPOSIXPathForBash(tmpDir) + `"
NEXUS_MM_ENV_PROFILE="diffusers"
command() {
  if [ "$1" = "-v" ] && [ "$2" = "flock" ]; then return 1; fi
  if [ "$1" = "-v" ] && [ "$2" = "python3" ]; then return 0; fi
  builtin command "$@"
}
python3() {
  echo "OSError: [Errno 40] Too many levels of symbolic links" >&2
  return 1
}
` + lockBlock + `
_nexus_env_lock_acquire
echo "CRITICAL_SECTION_ENTERED"
`
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		got := string(out)
		if rErr == nil || strings.Contains(got, "CRITICAL_SECTION_ENTERED") {
			t.Fatalf("Python 协程锁打开失败未输出 OK 时竟无锁放行进入临界区: err=%v\n输出:\n%s", rErr, got)
		}
	})

	t.Run("Python协程锁连续两次加解锁必须同步关闭读端防止fd泄漏", func(t *testing.T) {
		if !strings.Contains(lockBlock, `${_NEXUS_LOCK_CO[0]}<&-`) {
			t.Fatalf("_nexus_env_lock_release 遗漏显式关闭协程读端 ${_NEXUS_LOCK_CO[0]}<&-，存在描述符泄漏隐患")
		}
		tmpDir := t.TempDir()
		harness := `set -e
set -f
_NEXUS_ENV_BASE="` + toPOSIXPathForBash(tmpDir) + `"
NEXUS_MM_ENV_PROFILE="diffusers"
command() {
  if [ "$1" = "-v" ] && [ "$2" = "flock" ]; then return 1; fi
  if [ "$1" = "-v" ] && [ "$2" = "python3" ]; then return 0; fi
  builtin command "$@"
}
python3() {
  printf 'OK\n'
  cat >/dev/null
}
` + lockBlock + `
_nexus_env_lock_acquire
RD1="${_NEXUS_LOCK_CO[0]:-}"
WR1="${_NEXUS_LOCK_CO[1]:-}"
_nexus_env_lock_release
if [ -n "$RD1" ] && { : <&"$RD1"; } 2>/dev/null; then
  echo "LEAKED_RD1:$RD1"
  exit 1
fi
if [ -n "$WR1" ] && { : >&"$WR1"; } 2>/dev/null; then
  echo "LEAKED_WR1:$WR1"
  exit 1
fi
_nexus_env_lock_acquire
RD2="${_NEXUS_LOCK_CO[0]:-}"
WR2="${_NEXUS_LOCK_CO[1]:-}"
_nexus_env_lock_release
if [ -n "$RD2" ] && { : <&"$RD2"; } 2>/dev/null; then
  echo "LEAKED_RD2:$RD2"
  exit 1
fi
echo "FD_CLEAN_OK"
`
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		got := string(out)
		if rErr != nil || !strings.Contains(got, "FD_CLEAN_OK") {
			t.Fatalf("Python 协程锁释放后存在读端或写端描述符泄漏: err=%v\n输出:\n%s", rErr, got)
		}
	})

	t.Run("flock分支拒绝既有异主或非常规锁文件", func(t *testing.T) {
		tmpDir := t.TempDir()
		lockPath := filepath.Join(tmpDir, ".diffusers.lock")
		if err := os.WriteFile(lockPath, []byte(""), 0o600); err != nil {
			t.Fatal(err)
		}
		harness := `set -e
set -f
_NEXUS_ENV_BASE="` + toPOSIXPathForBash(tmpDir) + `"
NEXUS_MM_ENV_PROFILE="diffusers"
command() {
  if [ "$1" = "-v" ] && [ "$2" = "flock" ]; then return 0; fi
  builtin command "$@"
}
flock() { return 0; }
[() {
  case "$*" in
    "! -O "*) return 0 ;;
    "-O "*) return 1 ;;
  esac
  builtin [ "$@"
}
` + lockBlock + `
_nexus_env_lock_acquire
echo "CRITICAL_SECTION_ENTERED"
`
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		got := string(out)
		if rErr == nil || strings.Contains(got, "CRITICAL_SECTION_ENTERED") {
			t.Fatalf("flock 分支未拦截属主异常的既有锁文件: err=%v\n输出:\n%s", rErr, got)
		}

		// 非常规文件（例如同名目录）也必须在 flock 打开前拦截。
		dirTmp := t.TempDir()
		if err := os.Mkdir(filepath.Join(dirTmp, ".diffusers.lock"), 0o700); err != nil {
			t.Fatal(err)
		}
		dirHarness := `set -e
set -f
_NEXUS_ENV_BASE="` + toPOSIXPathForBash(dirTmp) + `"
NEXUS_MM_ENV_PROFILE="diffusers"
command() {
  if [ "$1" = "-v" ] && [ "$2" = "flock" ]; then return 0; fi
  builtin command "$@"
}
flock() { return 0; }
` + lockBlock + `
_nexus_env_lock_acquire
echo "CRITICAL_SECTION_ENTERED"
`
		cmd2 := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd2.Dir = dirTmp
		cmd2.Stdin = strings.NewReader(dirHarness)
		out2, rErr2 := cmd2.CombinedOutput()
		got2 := string(out2)
		if rErr2 == nil || strings.Contains(got2, "CRITICAL_SECTION_ENTERED") || !strings.Contains(got2, "安全拦截") {
			t.Fatalf("flock 分支未提前以中文安全拦截非常规目录锁文件: err=%v\n输出:\n%s", rErr2, got2)
		}
	})
}
