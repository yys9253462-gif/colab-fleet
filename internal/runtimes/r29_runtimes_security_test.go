package runtimes

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func findBashForR29Test(t *testing.T) string {
	t.Helper()
	for _, cand := range []string{`C:\Program Files\Git\bin\bash.exe`, `C:\Program Files\Git\usr\bin\bash.exe`, "bash"} {
		if p, err := exec.LookPath(cand); err == nil {
			return p
		}
	}
	t.Skip("本机未找到 bash 可执行文件，跳过脚本实跑测试")
	return ""
}

func toPOSIXPathForBash(p string) string {
	if runtime.GOOS != "windows" {
		return p
	}
	s := strings.ReplaceAll(p, `\`, `/`)
	if len(s) >= 2 && s[1] == ':' {
		return "/" + strings.ToLower(s[:1]) + s[2:]
	}
	return s
}

// TestR29HealthProbeAncestorsNoSelfMatchAndNoProxy 实跑验证 M-07 与 S-03：
// 即使 ps -ef 截断导致父壳层含 nexus_vllm_8000.log 且无 grep 字样，祖先白名单仍防止自匹配假存活；
// 所有 curl 本地探活均附带 --noproxy '*'，且拒绝连接输出单行 000。
func TestR29HealthProbeAncestorsNoSelfMatchAndNoProxy(t *testing.T) {
	bashBin := findBashForR29Test(t)
	probe, err := RenderHealthProbe(HealthProbeParams{
		Port:            8000,
		HealthPath:      "/v1/models",
		ExpectedLogFile: "nexus_vllm_8000.log",
	})
	if err != nil {
		t.Fatalf("渲染健康探针失败: %v", err)
	}
	// 1. 语法检查与关键安全特征核验
	syn := exec.Command(bashBin, "-n")
	syn.Stdin = strings.NewReader(probe)
	if out, sErr := syn.CombinedOutput(); sErr != nil {
		t.Fatalf("health_probe.sh 语法错误: %v\n%s", sErr, string(out))
	}
	if strings.Contains(probe, "/tmp/.nexus_probe_resp_") {
		t.Fatal("health_probe.sh 不应再使用可预测的 /tmp/.nexus_probe_resp_ 路径")
	}
	if strings.Count(probe, "curl --noproxy '*'") < 2 {
		t.Fatal("health_probe.sh 全部本地 curl 探活均必须携带 --noproxy '*'")
	}
	// 进程存活判定必须位于 7.5KB 测速脚本文本之前，彻底隔离长脚本截断风险。
	aliveIdx := strings.Index(probe, "PROC_ALIVE=0")
	speedIdx := strings.Index(probe, "__NEXUS_PARSE_MODELS__")
	if aliveIdx < 0 || speedIdx < 0 || aliveIdx >= speedIdx {
		t.Fatalf("进程存活判定应早于测速脚本块：aliveIdx=%d speedIdx=%d", aliveIdx, speedIdx)
	}

	tmpDir := t.TempDir()
	homePOSIX := toPOSIXPathForBash(tmpDir)
	runCase := func(name, psExtra string, curlExit int) string {
		curlLog := filepath.Join(tmpDir, name+"_curl.log")
		curlLogPOSIX := toPOSIXPathForBash(curlLog)
		harness := `set -e
export HOME="` + homePOSIX + `"
unset NEXUS_RUN_DIR
TEST_SELF_PID=$$
TEST_UID=$(id -u)
TEST_CURL_LOG="` + curlLogPOSIX + `"
: > "$TEST_CURL_LOG"
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ] && [ "$3" = "-p" ]; then
    case "$4" in
      "$TEST_SELF_PID") echo "88001" ;;
      88001) echo "88002" ;;
      *) echo "1" ;;
    esac
    return 0
  fi
  case "$*" in
    *"uid="*)
      # 模拟自身与父壳层命令行仅保留前段 EXPECTED_LOG='nexus_vllm_8000.log'
      echo "${TEST_UID} ${TEST_SELF_PID} 88001 S bash -c PORT=8000 EXPECTED_LOG='nexus_vllm_8000.log'"
      echo "${TEST_UID} 88001 88002 S sshd nexus_vllm_runner_8000.sh"
      echo "${TEST_UID} 99998 ${TEST_SELF_PID} S grep -E vllm.entrypoints --port 8000"
` + psExtra + `
      return 0
      ;;
  esac
  return 0
}
ss() { return 1; }
nvidia-smi() { return 1; }
curl() {
  printf '%s\n' "$*" >> "$TEST_CURL_LOG"
  return ` + string(rune('0'+curlExit)) + `
}
` + strings.ReplaceAll(probe, "/tmp/", "./legacy/")
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Env = []string{}
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil {
			t.Fatalf("子用例 %s 执行 health_probe.sh 失败: %v\n%s", name, rErr, string(out))
		}
		rawCurl, _ := os.ReadFile(curlLog)
		if !strings.Contains(string(rawCurl), "--noproxy *") {
			t.Errorf("子用例 %s 的 curl 未携带 --noproxy '*'，记录: %q", name, string(rawCurl))
		}
		return string(out)
	}

	// 场景 A：无真实推理进程（仅有截断后的自身/祖先与管道子进程）-> 必须报告 ALIVE=0 与单行 HTTP=000
	outDead := runCase("dead_truncated", "", 7)
	if !strings.Contains(outDead, "__NEXUS_ALIVE__:0") {
		t.Fatalf("截断父壳层不应触发假存活，实际输出:\n%s", outDead)
	}
	if !strings.Contains(outDead, "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:0") {
		t.Fatalf("curl 连接拒绝应仅输出单行 __NEXUS_HTTP__:000，实际输出:\n%s", outDead)
	}

	// 场景 B：存在真实托管语音转写服务端进程 nexus_asr_server_8000.py -> 必须报告 ALIVE=1
	outASR := runCase("alive_asr", `      echo "${TEST_UID} 44444 1 S /opt/nexus-envs/asr-whisper/bin/python /home/u/.cache/colab-nexus/run/nexus_asr_server_8000.py"`, 7)
	if !strings.Contains(outASR, "__NEXUS_ALIVE__:1") {
		t.Fatalf("存在具名托管转写服务端时必须识别存活，实际输出:\n%s", outASR)
	}
}

// 端口清理与节点重置只记录计划删除的目标，不执行 rm。所有路径都指向临时工作目录，
// 不继承宿主机的 HF_HUB_CACHE、NEXUS_RUN_DIR 或启动脚本。
func runIsolatedCleanup(t *testing.T, bash, harness, script string) string {
	t.Helper()
	const sandbox = `
export HOME="$PWD" NEXUS_RUN_DIR="$PWD/run" HF_HUB_CACHE="$PWD/hub"
mkdir ./run ./legacy ./hub
: > ./run/nexus_model_8090.json
: > ./legacy/nexus_model_8090.json
: > ./hub/keep
rm() {
  for target in "$@"; do
    case "$target" in -f|-rf|--) continue ;; esac
    case "$target" in "$PWD"/*) target=".${target#"$PWD"}" ;; esac
    printf '%s\n' "$target" >> ./planned-removals
  done
}
`
	dir := t.TempDir()
	cmd := exec.Command(bash, "--noprofile", "--norc", "-s")
	cmd.Dir = dir
	cmd.Env = []string{}
	cmd.Stdin = strings.NewReader(harness + sandbox + strings.ReplaceAll(script, "/tmp/", "./legacy/"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("清理脚本模拟失败 %v\n%s", err, out)
	}
	data, err := os.ReadFile(filepath.Join(dir, "planned-removals"))
	if err != nil {
		t.Fatalf("清理替身没有收到任何目标 %v", err)
	}
	for _, target := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if !filepath.IsLocal(target) || (target != "./hub" && !strings.HasPrefix(target, "./run/") && !strings.HasPrefix(target, "./legacy/")) {
			t.Fatalf("清理目标越出测试目录 %q", target)
		}
	}
	for _, target := range []string{"./run/nexus_model_8090.json", "./legacy/nexus_model_8090.json", "./hub/keep"} {
		if _, err := os.Stat(filepath.Join(dir, target)); err != nil {
			t.Fatalf("模拟清理不应删除样本 %s", target)
		}
	}
	if strings.Contains(script, `NEXUS_CLEAR_CACHE="1"`) && !strings.Contains(string(data), "./hub\n") {
		t.Fatal("清缓存分支未命中模拟缓存目录")
	}
	return string(out)
}

// TestR29NodeResetAncestorsEarlyKilledAndForceTraining 实跑验证 P2-02 与 P2-07：
// 不沿祖先误杀旁系子进程、清杀完毕即刻打印 __NEXUS_RESET_KILLED__、自有主机强制重置同步杀训练与 ASR 进程。
func TestR29NodeResetAncestorsEarlyKilledAndForceTraining(t *testing.T) {
	bashBin := findBashForR29Test(t)
	normalScript := RenderNodeReset(false, true, false)
	forceScript := RenderNodeReset(false, true, true)

	for name, s := range map[string]string{"normal": normalScript, "force": forceScript} {
		syn := exec.Command(bashBin, "-n")
		syn.Stdin = strings.NewReader(s)
		if out, err := syn.CombinedOutput(); err != nil {
			t.Fatalf("node_reset.sh(%s) 未通过 bash -n: %v\n%s", name, err, string(out))
		}
		killedIdx := strings.Index(s, `echo "__NEXUS_RESET_KILLED__:${NEXUS_KILLED}"`)
		cacheIdx := strings.Index(s, `if [ "$NEXUS_CLEAR_CACHE" = "1" ]; then`)
		if killedIdx < 0 || cacheIdx < 0 || killedIdx >= cacheIdx {
			t.Fatalf("node_reset.sh(%s) 必须在清缓存前打印 __NEXUS_RESET_KILLED__：killed=%d cache=%d", name, killedIdx, cacheIdx)
		}
	}

	tmpDir := t.TempDir()
	runReset := func(name, script string) (string, string) {
		killLog := filepath.Join(tmpDir, name+"_kill.log")
		killLogPOSIX := toPOSIXPathForBash(killLog)
		harness := `set -e
TEST_SELF_PID=$$
TEST_UID=$(id -u)
TEST_KILL_LOG="` + killLogPOSIX + `"
: > "$TEST_KILL_LOG"
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ] && [ "$3" = "-p" ]; then
    case "$4" in
      "$TEST_SELF_PID") echo "77001" ;;
      77001) echo "1" ;;
      *) echo "1" ;;
    esac
    return 0
  fi
  case "$*" in
    *"uid="*)
      # 77001 是祖先且命令行含匹配词，77099 是 77001 的旁系子进程（绝不可被误杀）
      echo "${TEST_UID} 77001 1 bash -c vllm.entrypoints wrapper"
      echo "${TEST_UID} 77099 77001 sleep 999"
      echo "${TEST_UID} 66001 1 python3 /root/.cache/colab-nexus/run/nexus_asr_server_8090.py"
      echo "${TEST_UID} 66011 66001 python3 asr-child"
      echo "${TEST_UID} 66002 1 python3 /content/nexus_train/job/voice_train.py --nexus_train_job"
      echo "${TEST_UID} 66012 66002 python3 train-child"
      return 0
      ;;
  esac
  return 0
}
kill() {
  if [ "$1" = "-0" ]; then return 1; fi
  printf '%s\n' "$*" >> "$TEST_KILL_LOG"
  return 0
}
sleep() { return 0; }
nvidia-smi() { return 1; }
`
		out := runIsolatedCleanup(t, bashBin, harness, script)
		raw, _ := os.ReadFile(killLog)
		return out, string(raw)
	}

	// 普通自有主机重置：杀 ASR 66001/66011，不杀训练 66002/66012，更绝不误杀祖先 77001 或旁系 77099
	outNorm, killNorm := runReset("normal", normalScript)
	if !strings.Contains(outNorm, "__NEXUS_RESET_KILLED__:2") {
		t.Fatalf("普通重置应报告结束 2 个进程，实际输出:\n%s", outNorm)
	}
	if !strings.Contains(killNorm, "66001") || !strings.Contains(killNorm, "66011") {
		t.Fatalf("普通重置漏杀 ASR 进程，kill 记录:\n%s", killNorm)
	}
	for _, protected := range []string{"77001", "77099", "66002", "66012"} {
		if strings.Contains(killNorm, protected) {
			t.Errorf("普通重置误杀受保护进程 %s，kill 记录:\n%s", protected, killNorm)
		}
	}

	// 强制自有主机重置（killTraining=true）：同步终止残留训练进程 66002/66012，但仍保护祖先与旁系 77001/77099
	outForce, killForce := runReset("force", forceScript)
	if !strings.Contains(outForce, "__NEXUS_RESET_KILLED__:4") {
		t.Fatalf("强制重置应报告结束 4 个进程，实际输出:\n%s", outForce)
	}
	for _, want := range []string{"66001", "66011", "66002", "66012"} {
		if !strings.Contains(killForce, want) {
			t.Errorf("强制重置应终止进程 %s，实际 kill 记录:\n%s", want, killForce)
		}
	}
	for _, protected := range []string{"77001", "77099"} {
		if strings.Contains(killForce, protected) {
			t.Errorf("强制重置误杀祖先或旁系子进程 %s，kill 记录:\n%s", protected, killForce)
		}
	}
}

// TestR29TranscriptionServerConcurrencyGateSpoolAndZeroCopy 实跑验证 M-10：
// 有界并发闸门超限返 429、流式落盘至受限私有临时文件超限返 413 且无残留、
// ffmpeg 走本地文件协议支持尾置 moov 且单缓冲零拷贝返回可写数组、校验 response_format。
func TestR29TranscriptionServerConcurrencyGateSpoolAndZeroCopy(t *testing.T) {
	py, err := exec.LookPath("python")
	if err != nil {
		py, err = exec.LookPath("python3")
	}
	if err != nil {
		t.Skip("缺少 Python")
	}
	driver := `
import io, os, pathlib, struct, subprocess, sys, tempfile, threading, types

src = sys.stdin.buffer.read().decode("utf-8")
scope = {"__name__": "test_r29_asr"}
exec(compile(src, "transcription_server.py", "exec"), scope)

class FakeHTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code
        self.detail = detail
        super().__init__(detail)

# 1. 并发上限解析（默认 2，非法回退 2，过大钳位 8）
assert scope["resolve_max_concurrent"]({}) == 2
assert scope["resolve_max_concurrent"]({"NEXUS_ASR_MAX_CONCURRENT": "4"}) == 4
assert scope["resolve_max_concurrent"]({"NEXUS_ASR_MAX_CONCURRENT": "0"}) == 2
assert scope["resolve_max_concurrent"]({"NEXUS_ASR_MAX_CONCURRENT": "99"}) == 8

# 2. response_format 校验仅放行 json/text/srt/vtt
for ok_fmt in ("", "json", "TEXT", "srt", "vtt"):
    assert scope["validate_response_format"](ok_fmt, exc_cls=FakeHTTPException) in ("json", "text", "srt", "vtt")
try:
    scope["validate_response_format"]("xml", exc_cls=FakeHTTPException)
    raise AssertionError("非法 response_format 未被拦截")
except FakeHTTPException as exc:
    assert exc.status_code == 422

# 3. 流式落盘至私有临时目录：超限立刻报 413 且临时文件完全清理无残留
with tempfile.TemporaryDirectory() as td:
    p = scope["spool_upload_limited"](io.BytesIO(b"hello-m4a"), max_bytes=16, chunk_size=4, exc_cls=FakeHTTPException, temp_dir=td)
    assert pathlib.Path(p).read_bytes() == b"hello-m4a"
    os.unlink(p)
    try:
        scope["spool_upload_limited"](io.BytesIO(b"x" * 100), max_bytes=16, chunk_size=8, exc_cls=FakeHTTPException, temp_dir=td)
        raise AssertionError("超限流式落盘未被拦截")
    except FakeHTTPException as exc:
        assert exc.status_code == 413
    assert list(pathlib.Path(td).iterdir()) == [], "超限后残留临时文件未清理"

    # 4. 并发闸门：满 2 路后第 3 路立即返 HTTP 429
    gate = threading.BoundedSemaphore(2)
    assert gate.acquire(blocking=False) and gate.acquire(blocking=False)
    try:
        scope["transcribe_upload"](
            io.BytesIO(b"abc"), "json", "openai/whisper-large-v3-turbo", True,
            None, None, threading.Lock(), max_upload_bytes=1024,
            decode_fn=lambda x: [0.0], exc_cls=FakeHTTPException, concurrency_gate=gate,
        )
        raise AssertionError("并发超限未被拦截 429")
    except FakeHTTPException as exc:
        assert exc.status_code == 429
    finally:
        gate.release()
        gate.release()

    # 5. decode_file 走 -protocol_whitelist file -i <本地临时文件>，并单缓冲返回可写零拷贝数组（无 arr.copy）
    try:
        import numpy as np
        has_np = True
    except ImportError:
        has_np = False
        fake_np = types.ModuleType("numpy")
        class FakeArr:
            def __init__(self, buf):
                self.buf = buf
                self.size = len(buf) // 4
                self.flags = types.SimpleNamespace(writeable=isinstance(buf, bytearray))
            def __len__(self): return self.size
        fake_np.frombuffer = lambda b, dtype=None: FakeArr(b)
        sys.modules["numpy"] = fake_np

    seen_cmds = []
    pcm_samples = struct.pack("<4f", 0.1, -0.2, 0.3, -0.4)
    class FakeProc:
        def __init__(self, cmd, stdout=None, stderr=None):
            seen_cmds.append(cmd)
            self.stdout = io.BytesIO(pcm_samples)
            self.killed = False
        def wait(self, timeout=None): return 0
        def kill(self): self.killed = True

    orig_popen = subprocess.Popen
    subprocess.Popen = FakeProc
    try:
        audio_tmp = pathlib.Path(td) / "mobile.m4a"
        audio_tmp.write_bytes(b"fake-m4a-tail-moov")
        arr = scope["decode_file"](str(audio_tmp), exc_cls=FakeHTTPException)
        assert len(arr) == 4 and arr.flags.writeable, "解码结果必须为可写零拷贝缓冲"
        assert "-protocol_whitelist" in seen_cmds[0] and "file" in seen_cmds[0] and str(audio_tmp) in seen_cmds[0]
        assert "pipe:0" not in seen_cmds[0], "不应再走不可寻址 pipe:0"
    finally:
        subprocess.Popen = orig_popen

    # 超长 PCM 流提前 kill 截断报 422
    class HugeProc:
        def __init__(self, cmd, stdout=None, stderr=None):
            self.stdout = io.BytesIO(b"\x00" * 1024)
            self.killed = False
        def wait(self, timeout=None): return 0
        def kill(self): self.killed = True

    huge_instances = []
    def make_huge(*a, **kw):
        p = HugeProc(*a, **kw)
        huge_instances.append(p)
        return p
    subprocess.Popen = make_huge
    try:
        try:
            scope["decode_file"](str(audio_tmp), exc_cls=FakeHTTPException, max_pcm_bytes=64)
            raise AssertionError("超长 PCM 未被拦截")
        except FakeHTTPException as exc:
            assert exc.status_code == 422
        assert huge_instances and huge_instances[0].killed, "超长 PCM 必须立即 kill ffmpeg 防 OOM"
    finally:
        subprocess.Popen = orig_popen

assert "asyncio.Semaphore(max_concurrent)" in src
print("R29_ASR_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver)
	cmd.Stdin = strings.NewReader(TranscriptionServer())
	out, runErr := cmd.CombinedOutput()
	if runErr != nil || !strings.Contains(string(out), "R29_ASR_OK") {
		t.Fatalf("M-10 语音转写并发与零拷贝流式解码测试失败: %v\n%s", runErr, string(out))
	}
}

// TestR29DownloadersProtectActiveCoexistingDirs 实跑验证 P2-05：LRU 清理绝不误删共存运行中模型的缓存目录。
func TestR29DownloadersProtectActiveCoexistingDirs(t *testing.T) {
	py, err := exec.LookPath("python")
	if err != nil {
		py, err = exec.LookPath("python3")
	}
	if err != nil {
		t.Skip("缺少 Python")
	}
	for _, tc := range []struct {
		asset, glob, samplePath string
	}{
		{"mm_downloader.py", "nexus_mm_path_*.txt", "model_active"},
		{"gguf_resolver.py", "nexus_gguf_path_*.txt", "model_active/weights-Q4_K_M.gguf"},
	} {
		t.Run(tc.asset, func(t *testing.T) {
			driver := `
import os, pathlib, sys, tempfile
src = sys.stdin.buffer.read().decode("utf-8")
ns = {"__name__": "test_dl"}
exec(compile(src, "dl.py", "exec"), ns)
with tempfile.TemporaryDirectory() as td:
    root = pathlib.Path(td) / "cache"
    run_dir = pathlib.Path(td) / "run"
    (root / "model_active").mkdir(parents=True)
    (root / "model_idle").mkdir(parents=True)
    run_dir.mkdir(parents=True)
    target_path = root / sys.argv[2]
    if "." in target_path.name:
        target_path.write_bytes(b"gguf")
    (run_dir / sys.argv[1].replace("*", "8090")).write_text(str(target_path), encoding="utf-8")
    # 启动器总会先写同端口进程号文件；按 P1-32，只有端口在监听或该进程存活时路径文件才算在用。
    (run_dir / "nexus_port_8090.pid").write_text(str(os.getpid()), encoding="ascii")
    os.environ["NEXUS_RUN_DIR"] = str(run_dir)
    protected = ns["active_protected_dirs"](str(root), sys.argv[1])
    assert (root / "model_active").resolve() in protected, f"在跑目录未受保护: {protected}"
    assert (root / "model_idle").resolve() not in protected, f"闲置目录被误保护: {protected}"
print("R29_DL_PROTECT_OK")
`
			cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver, tc.glob, tc.samplePath)
			cmd.Stdin = strings.NewReader(mustReadAsset(tc.asset))
			out, rErr := cmd.CombinedOutput()
			if rErr != nil || !strings.Contains(string(out), "R29_DL_PROTECT_OK") {
				t.Fatalf("%s 活跃模型保护测试失败: %v\n%s", tc.asset, rErr, string(out))
			}
		})
	}
}

// TestR29LaunchersPrivateRunDirAndPortGuardOrder 验证 S-03：三大启动脚本全部使用拆分后的私有 0700 目录初始化，严禁对 /tmp 执行 chmod，且先清理端口再删日志软链。
func TestR29LaunchersPrivateRunDirAndPortGuardOrder(t *testing.T) {
	vllmS, err := RenderVLLMLauncher(VLLMParams{ModelID: "Qwen/Qwen3-8B", Port: 8000})
	if err != nil {
		t.Fatal(err)
	}
	llamaS, err := RenderLlamaLauncher(LlamaParams{ModelID: "unsloth/GLM-4.7-Flash-GGUF", Port: 8001})
	if err != nil {
		t.Fatal(err)
	}
	mmS, err := RenderMultimodalLauncher(MultimodalParams{Modality: "audio", ModelID: "hexgrad/Kokoro-82M", Port: 8090})
	if err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{"vllm": vllmS, "llama": llamaS, "multimodal": mmS} {
		for _, want := range []string{"umask 077", `NEXUS_RUN_DIR="$_nh/.cache/colab-nexus/run"`, `NEXUS_RUN_DIR="/tmp/colab-nexus-run-$(id -u)"`, `chmod 700 "$_nh/.cache/colab-nexus" "$NEXUS_RUN_DIR"`, `[ -O "$NEXUS_RUN_DIR" ]`, "nexus_port_"} {
			if !strings.Contains(script, want) {
				t.Errorf("%s 启动脚本缺少 S-03 私有运行目录防线 %q", name, want)
			}
		}
		for _, bad := range []string{`RUNNER_SCRIPT="/tmp/`, `LOG_FILE="/tmp/`, `SERVER_SCRIPT="/tmp/`, `NEXUS_GGUF_PATH_FILE="/tmp/`, `NEXUS_MM_PATH_FILE="/tmp/`, `chmod 700 "$_nexus_pdir"`, `dirname "$NEXUS_RUN_DIR"`} {
			if strings.Contains(script, bad) {
				t.Errorf("%s 启动脚本仍残留不安全目录逻辑 %q", name, bad)
			}
		}
		guardIdx := strings.Index(script, PortGuardDoneMarker)
		logCheckIdx := strings.Index(script, `[ -L "$LOG_FILE" ] && rm -f "$LOG_FILE"`)
		if guardIdx < 0 || logCheckIdx <= guardIdx {
			t.Errorf("%s 启动脚本必须在端口守卫完成后再校验日志文件防清理窗竞态：guard=%d logCheck=%d", name, guardIdx, logCheckIdx)
		}
	}
}

// TestR29LaunchersPrivateRunDirFallbackNeverChmodsTmp 实跑验证 S-03 BLOCKER-2：
// vllm / llama / multimodal 三类启动脚本在 HOME=""、HOME="/tmp"、HOME="/tmp/"、HOME="/"、有效 HOME、
// 外部非法 NEXUS_RUN_DIR、以及 $HOME/.cache 与 $HOME 为符号链接等场景下，均绝不对 /tmp 或 / 执行 chmod，且符号链接立即拦截。
func TestR29LaunchersPrivateRunDirFallbackNeverChmodsTmp(t *testing.T) {
	bashBin := findBashForR29Test(t)
	vllmS, err := RenderVLLMLauncher(VLLMParams{ModelID: "Qwen/Qwen3-8B", Port: 8000})
	if err != nil {
		t.Fatal(err)
	}
	llamaS, err := RenderLlamaLauncher(LlamaParams{ModelID: "unsloth/GLM-4.7-Flash-GGUF", Port: 8001})
	if err != nil {
		t.Fatal(err)
	}
	mmS, err := RenderMultimodalLauncher(MultimodalParams{Modality: "audio", ModelID: "hexgrad/Kokoro-82M", Port: 8090})
	if err != nil {
		t.Fatal(err)
	}

	extractPrelude := func(t *testing.T, name, script string) string {
		t.Helper()
		idx := strings.Index(script, "export NEXUS_RUN_DIR")
		if idx < 0 {
			t.Fatalf("%s 缺少 export NEXUS_RUN_DIR", name)
		}
		start := strings.Index(script, `_nh="${HOME:-}"`)
		if start < 0 || start >= idx {
			t.Fatalf("%s 缺少 _nh 私有运行目录初始化块", name)
		}
		return "set -e\n" + script[start:idx+len("export NEXUS_RUN_DIR")] + "\nprintf 'RESOLVED=%s\\n' \"$NEXUS_RUN_DIR\"\n"
	}

	scripts := map[string]string{
		"vllm":       extractPrelude(t, "vllm", vllmS),
		"llama":      extractPrelude(t, "llama", llamaS),
		"multimodal": extractPrelude(t, "multimodal", mmS),
	}

	runCase := func(t *testing.T, prelude, homeVal, presetRunDir, fakeSymlinkPath string) (string, string, error) {
		t.Helper()
		td := t.TempDir()
		chmodLog := filepath.Join(td, "chmod.log")
		chmodLogPOSIX := toPOSIXPathForBash(chmodLog)
		harness := `
TEST_CHMOD_LOG="` + chmodLogPOSIX + `"
: > "$TEST_CHMOD_LOG"
FAKE_SYMLINK="` + fakeSymlinkPath + `"
chmod() {
  printf '%s\n' "$*" >> "$TEST_CHMOD_LOG"
  for _arg in "$@"; do
    case "$_arg" in
      /|/tmp|/tmp/)
        echo "MOCK_CHMOD_FORBIDDEN:$_arg" >&2
        return 1
        ;;
    esac
  done
  command chmod "$@"
}
[() {
  if builtin [ -n "$FAKE_SYMLINK" ]; then
    if builtin [ "$#" -eq 4 ] && builtin [ "$1" = "!" ] && builtin [ "$2" = "-L" ] && builtin [ "$3" = "$FAKE_SYMLINK" ] && builtin [ "$4" = "]" ]; then
      return 1
    fi
    if builtin [ "$#" -eq 3 ] && builtin [ "$1" = "-L" ] && builtin [ "$2" = "$FAKE_SYMLINK" ] && builtin [ "$3" = "]" ]; then
      return 0
    fi
  fi
  builtin [ "$@"
}
export HOME="` + homeVal + `"
`
		if presetRunDir != "" {
			harness += `export NEXUS_RUN_DIR="` + presetRunDir + `"` + "\n"
		} else {
			harness += "unset NEXUS_RUN_DIR\n"
		}
		// 验证 HOME 回退路径，但不在真实 /tmp 下创建目录或修改权限。
		harness += strings.ReplaceAll(prelude, "/tmp/colab-nexus-run-", "./colab-nexus-run-")
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = td
		cmd.Env = []string{}
		cmd.Stdin = strings.NewReader(harness)
		out, runErr := cmd.CombinedOutput()
		rawLog, _ := os.ReadFile(chmodLog)
		return string(out), string(rawLog), runErr
	}

	for name, prelude := range scripts {
		t.Run(name, func(t *testing.T) {
			validHome := toPOSIXPathForBash(t.TempDir())
			// 1. 有效 HOME：落到 $HOME/.cache/colab-nexus/run，仅 chmod colab-nexus 与 run
			out, clogs, rErr := runCase(t, prelude, validHome, "", "")
			if rErr != nil {
				t.Fatalf("有效 HOME 初始化失败: %v\n%s", rErr, out)
			}
			wantDir := validHome + "/.cache/colab-nexus/run"
			if !strings.Contains(out, "RESOLVED="+wantDir) {
				t.Fatalf("有效 HOME 未解析到私有目录 %s，实际输出:\n%s", wantDir, out)
			}
			if strings.TrimSpace(clogs) != "700 "+validHome+"/.cache/colab-nexus "+wantDir {
				t.Fatalf("有效 HOME 不应 chmod /tmp、/ 或 $HOME/.cache，实际 chmod 记录:\n%s", clogs)
			}

			// 2. HOME="" / HOME="/tmp" / HOME="/tmp/" / HOME="/"：全部安全回退 /tmp/colab-nexus-run-<uid>，绝不对 /tmp 执行 chmod
			for _, badHome := range []string{"", "/tmp", "/tmp/", "/"} {
				outF, clogsF, errF := runCase(t, prelude, badHome, "", "")
				if errF != nil {
					t.Fatalf("HOME=%q 回退分支执行失败（可能误对 /tmp 执行了 chmod）: %v\n输出:\n%s\nchmod 记录:\n%s", badHome, errF, outF, clogsF)
				}
				if !strings.Contains(outF, "RESOLVED=./colab-nexus-run-") {
					t.Fatalf("HOME=%q 未回退到 /tmp/colab-nexus-run-<uid>，实际输出:\n%s", badHome, outF)
				}
				for _, line := range strings.Split(strings.TrimSpace(clogsF), "\n") {
					if strings.TrimSpace(line) == "" {
						continue
					}
					for _, tok := range strings.Fields(line) {
						if tok == "/tmp" || tok == "/tmp/" || tok == "/" {
							t.Fatalf("HOME=%q 严禁对 %q 执行 chmod，记录: %s", badHome, tok, clogsF)
						}
					}
				}
			}

			// 3. 外部传入非法 NEXUS_RUN_DIR="/tmp" 或 "/"：立即拦截且零次 chmod
			for _, badPreset := range []string{"/tmp", "/tmp/", "/"} {
				outP, clogsP, errP := runCase(t, prelude, validHome, badPreset, "")
				if errP == nil {
					t.Fatalf("NEXUS_RUN_DIR=%q 必须被安全拦截，实际却放行:\n%s", badPreset, outP)
				}
				if strings.TrimSpace(clogsP) != "" {
					t.Fatalf("拦截非法 NEXUS_RUN_DIR=%q 前不应执行任何 chmod，记录:\n%s", badPreset, clogsP)
				}
			}

			// 4. 有效 HOME 下 $HOME/.cache 为符号链接：立即安全拦截且零次 chmod
			symHome := toPOSIXPathForBash(t.TempDir())
			outS, clogsS, errS := runCase(t, prelude, symHome, "", symHome+"/.cache")
			if errS == nil || !strings.Contains(outS, "符号链接") {
				t.Fatalf("$HOME/.cache 为符号链接必须被安全拦截，err=%v 输出:\n%s", errS, outS)
			}
			if strings.TrimSpace(clogsS) != "" {
				t.Fatalf("$HOME/.cache 符号链接拦截前不应调用 chmod，记录:\n%s", clogsS)
			}

			// 5. $HOME 本身为符号链接：回退至 /tmp/colab-nexus-run-<uid> 且绝不对 /tmp 执行 chmod
			symHomeSelf := toPOSIXPathForBash(t.TempDir())
			outSH, clogsSH, errSH := runCase(t, prelude, symHomeSelf, "", symHomeSelf)
			if errSH != nil || !strings.Contains(outSH, "RESOLVED=./colab-nexus-run-") {
				t.Fatalf("$HOME 本身为符号链接时应安全回退至 /tmp/colab-nexus-run-<uid>，err=%v 输出:\n%s\nchmod:\n%s", errSH, outSH, clogsSH)
			}
		})
	}
}

// TestR29VoiceLoraDirContractMatchesNodeAccess 实跑验证 S-03 BLOCKER-1：
// 1) 全部内嵌资产清零 /tmp/nexus_voice_loras 硬编码；
// 2) multimodal_core.py、multimodal_voices.py、voice_train_core.py、voice_train.py 与控制面 node_access.go 路径契约 100% 一致；
// 3) 正常 HOME、空/无效/软链 HOME 与各级符号链接拦截均符合预期。
func TestR29VoiceLoraDirContractMatchesNodeAccess(t *testing.T) {
	// 1. 静态基线：全部内嵌资产严禁残留 /tmp/nexus_voice_loras
	entries, err := embeddedAssetsFS.ReadDir("assets")
	if err != nil {
		t.Fatalf("读取内嵌资产目录失败: %v", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		raw, rErr := embeddedAssetsFS.ReadFile("assets/" + entry.Name())
		if rErr != nil {
			t.Fatalf("读取资产 %s 失败: %v", entry.Name(), rErr)
		}
		if strings.Contains(string(raw), "/tmp/nexus_voice_loras") {
			t.Errorf("资产 %s 仍残留公用固定目录 /tmp/nexus_voice_loras", entry.Name())
		}
	}

	// 2. 跨模块契约核验：与 internal/app/node_access.go 保持同一私有目录前缀与回退目录前缀
	nodeAccessPath := filepath.Join("..", "app", "node_access.go")
	nodeAccessBytes, err := os.ReadFile(nodeAccessPath)
	if err != nil {
		t.Fatalf("读取控制面契约文件 %s 失败: %v", nodeAccessPath, err)
	}
	nodeAccessSrc := string(nodeAccessBytes)
	if !strings.Contains(nodeAccessSrc, `remoteVoiceLoraDirPrefix = "$HOME/.cache/colab-nexus/voice_loras"`) ||
		!strings.Contains(nodeAccessSrc, `BASE="/tmp/colab-nexus-voice-loras-$(id -u)"`) {
		t.Fatalf("控制面 node_access.go 远端音色目录契约发生变化，请同步核对 runtimes 资产")
	}

	py, err := exec.LookPath("python")
	if err != nil {
		py, err = exec.LookPath("python3")
	}
	if err != nil {
		t.Skip("缺少 Python")
	}

	driver := `
import ast, os, sys, tempfile
from pathlib import Path
from typing import Dict, Optional
from unittest.mock import patch

mm_src = Path(sys.argv[1]).read_text(encoding="utf-8")
mv_src = Path(sys.argv[2]).read_text(encoding="utf-8")
vtc_src = Path(sys.argv[3]).read_text(encoding="utf-8")
vt_src = Path(sys.argv[4]).read_text(encoding="utf-8")

class HTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code
        self.detail = detail
        super().__init__(detail)

# 提取 multimodal_core._default_voice_lora_dir 与 multimodal_voices._trained_dir
mm_scope = dict(os=os, Path=Path, Dict=Dict, Optional=Optional, HTTPException=HTTPException)
mm_fns = [n for n in ast.parse(mm_src).body if isinstance(n, ast.FunctionDef) and n.name == "_default_voice_lora_dir"]
mv_fns = [n for n in ast.parse(mv_src).body if isinstance(n, ast.FunctionDef) and n.name == "_trained_dir"]
exec(compile(ast.Module(body=mm_fns + mv_fns, type_ignores=[]), "mm_voice_contract.py", "exec"), mm_scope)

# 加载完整 voice_train_core.py + voice_train.py
vt_scope = {"__name__": "voice_train_contract"}
exec(compile(vtc_src, "voice_train_core.py", "exec"), vt_scope)
exec(compile(vt_src, "voice_train.py", "exec"), vt_scope)

mm_default = mm_scope["_default_voice_lora_dir"]
mm_trained = mm_scope["_trained_dir"]
vt_default = vt_scope["_default_lora_cache"]
vt_resolve = vt_scope["resolve_lora_cache"]
vt_place = vt_scope["place"]

with tempfile.TemporaryDirectory() as td:
    valid_home = Path(td) / "home_ok"
    valid_home.mkdir()
    missing_home = Path(td) / "home_missing"

    # A. 有效 HOME：推理侧与训练侧均解析为 $HOME/.cache/colab-nexus/voice_loras（与 node_access.go 一致）
    expected_home_dir = valid_home / ".cache" / "colab-nexus" / "voice_loras"
    assert Path(mm_default({"HOME": str(valid_home)}, uid=1001)) == expected_home_dir
    assert vt_default({"HOME": str(valid_home)}, uid=1001) == expected_home_dir
    created = vt_resolve({"HOME": str(valid_home)}, create=True, uid=None)
    assert created == expected_home_dir and created.is_dir()

    # 端到端闭环：训练侧写入权重后，推理侧 _trained_dir 使用解析目录可直接加载
    vid = "voice-0123456789ab"
    vdir = created / vid
    vdir.mkdir()
    src_w = Path(td) / "src.safetensors"
    src_w.write_bytes(b"weights")
    vt_place(src_w, vdir / "lora_weights.safetensors")
    mm_scope["VOICE_LORA_DIR"] = mm_default({"HOME": str(valid_home)})
    assert mm_trained(vid, "lora_weights.safetensors") == vdir

    # B. 无效 HOME（空、/、/tmp、/tmp/、不存在目录、软链 HOME）：统一回退 /tmp/colab-nexus-voice-loras-<uid>
    for bad_home in ("", "/", "/tmp", "/tmp/", str(missing_home)):
        assert mm_default({"HOME": bad_home}, uid=1001) == "/tmp/colab-nexus-voice-loras-1001", bad_home
        assert str(vt_default({"HOME": bad_home}, uid=1001)).replace("\\", "/") == "/tmp/colab-nexus-voice-loras-1001", bad_home

    sym_home = Path(td) / "home_sym"
    sym_home.mkdir()
    orig_islink = os.path.islink
    with patch("os.path.islink", side_effect=lambda p: str(p) == str(sym_home) or orig_islink(p)):
        assert mm_default({"HOME": str(sym_home)}, uid=1002) == "/tmp/colab-nexus-voice-loras-1002"
        assert str(vt_default({"HOME": str(sym_home)}, uid=1002)).replace("\\", "/") == "/tmp/colab-nexus-voice-loras-1002"

    # C. 符号链接攻击拦截：.cache、colab-nexus、voice_loras、子目录或权重文件任一级为软链均必拦
    orig_path_is_symlink = Path.is_symlink
    for bad_target in (
        valid_home / ".cache",
        valid_home / ".cache" / "colab-nexus",
        expected_home_dir,
        vdir,
        vdir / "lora_weights.safetensors",
    ):
        with patch.object(Path, "is_symlink", autospec=True, side_effect=lambda self, bt=bad_target: self == bt or orig_path_is_symlink(self)):
            try:
                mm_trained(vid, "lora_weights.safetensors")
                raise AssertionError(f"推理侧未拦截符号链接: {bad_target}")
            except HTTPException as exc:
                assert exc.status_code == 422, f"期望 422，实际 {exc.status_code}"

    for bad_parent in (valid_home / ".cache", valid_home / ".cache" / "colab-nexus", expected_home_dir):
        with patch.object(Path, "is_symlink", autospec=True, side_effect=lambda self, bp=bad_parent: self == bp or orig_path_is_symlink(self)):
            try:
                vt_resolve({"HOME": str(valid_home)}, create=True, uid=None)
                raise AssertionError(f"训练侧未拦截符号链接父目录: {bad_parent}")
            except RuntimeError:
                pass

    target_file = vdir / "lora_weights.safetensors"
    with patch.object(Path, "is_symlink", autospec=True, side_effect=lambda self: self == target_file or orig_path_is_symlink(self)):
        try:
            vt_place(src_w, target_file)
            raise AssertionError("训练导出 place 未拦截符号链接目标文件")
        except RuntimeError:
            pass

print("R29_VOICE_CONTRACT_OK")
`
	cmd := exec.Command(
		py, "-I", "-X", "utf8", "-c", driver,
		filepath.Join("assets", "multimodal_core.py"),
		filepath.Join("assets", "multimodal_voices.py"),
		filepath.Join("assets", "voice_train_core.py"),
		filepath.Join("assets", "voice_train.py"),
	)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil || !strings.Contains(string(out), "R29_VOICE_CONTRACT_OK") {
		t.Fatalf("S-03 远端音色目录跨模块契约回归失败: %v\n%s", runErr, string(out))
	}
}
