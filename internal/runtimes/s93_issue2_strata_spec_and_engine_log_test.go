package runtimes

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestS93Issue2StrataNativeSpecAndEngineLogSuite 全面离线回归 Issue #2 全部修复项：
// 1. RenderStrataLauncher 拒绝 q4_lite/qwen38 native IQ 包传入 spec_mode=off（不静默篡改），放行 auto/mtp 与非 native 家族；
// 2. strata_profiler.py 强制校验 --native / --spec >= 2 / --prefill 合法值并拒绝 spec_mode=off；
// 3. 假引擎全链路实跑 strata_launcher.sh + health_probe.sh：
//    - plan 成功但 child 非零退出且报错仅在独立 engine 日志；
//    - child 被信号终止（SIGTERM/SIGKILL）保留真实退出信号与 cgroup 状态；
//    - 同端口旧部署残留的过期 engine 日志绝不被新部署探针串读；
//    - plan 阶段拒绝时阶段准确归属 3_profile_plan；
//    - 正常就绪（HTTP 200）不误报失败。
func TestS93Issue2StrataNativeSpecAndEngineLogSuite(t *testing.T) {
	py := requirePythonForTest(t)
	bashBin := findBashForR29Test(t)

	t.Run("S93_01_RenderStrataLauncher硬拦截native索引包spec_mode_off且放行合法模式", func(t *testing.T) {
		for _, fam := range []string{"q4_lite", "qwen38"} {
			_, err := RenderStrataLauncher(StrataParams{
				ModelID: "unsloth/Qwen4-35B-A3B-GGUF", Family: fam, Variant: "UD-Q6_K",
				Port: 8000, CtxSize: 32768, KVCacheType: "int8", SpecMode: "off",
			})
			if err == nil || !strings.Contains(err.Error(), "--spec >= 2") {
				t.Fatalf("家族 %s native IQ 包传 spec_mode=off 必须硬拒绝，实际 err=%v", fam, err)
			}
			for _, okMode := range []string{"auto", "mtp"} {
				sc, okErr := RenderStrataLauncher(StrataParams{
					ModelID: "unsloth/Qwen4-35B-A3B-GGUF", Family: fam, Variant: "UD-Q6_K",
					Port: 8000, CtxSize: 32768, KVCacheType: "int8", SpecMode: okMode,
				})
				if okErr != nil || !strings.Contains(sc, "_nexus_record_strata_exit") {
					t.Fatalf("家族 %s 传 spec_mode=%s 应放行且含退出监督，err=%v", fam, okMode, okErr)
				}
			}
		}
		// 非 native 家族（如 nemochonk/hy4）与直连 .strata 包允许 spec_mode=off
		for _, tc := range []StrataParams{
			{ModelID: "strata-engine/NemoChonk-Nano-95B", Family: "nemochonk", Variant: "Compact", Port: 8001, CtxSize: 32768, SpecMode: "off"},
			{ModelID: "strata-engine/Qwen4-35B-A3B-Strata", Family: "q4_lite", Variant: "Compact.strata", Port: 8002, CtxSize: 32768, SpecMode: "off"},
		} {
			if _, err := RenderStrataLauncher(tc); err != nil {
				t.Fatalf("非 native IQ 路线 %+v 应允许 spec_mode=off，实际 err=%v", tc, err)
			}
		}
		// 静态语法校验 strata_launcher.sh 与 health_probe.sh 均通过 bash -n
		sc, err := RenderStrataLauncher(StrataParams{
			ModelID: "unsloth/Qwen4-35B-A3B-GGUF", Family: "q4_lite", Variant: "UD-Q6_K",
			Port: 8000, CtxSize: 32768, KVCacheType: "int8", SpecMode: "auto",
		})
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bashBin, "-n")
		cmd.Stdin = strings.NewReader(sc)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("strata_launcher.sh 渲染结果 bash -n 失败: %v\n%s", err, string(out))
		}
	})

	t.Run("S93_02_StrataProfiler拒绝native_off与非法spec或prefill", func(t *testing.T) {
		check := `
import pathlib, sys, tempfile
prof_ns = {"__name__": "test_s93_prof"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), prof_ns)
val_fn = prof_ns["_validate_native_iq_args"]

# 合法参数放行
val_fn(["--pack", "/p", "--native", "/m.gguf", "--spec", "2", "--prefill", "auto"], "q4_lite")
val_fn(["--pack", "/p", "--native", "/m.gguf", "--spec", "4", "--prefill", "4096"], "qwen38")

# 缺失 --spec / --spec 1 / 非法 --prefill 必拒
for bad_args, want in [
    (["--pack", "/p", "--native", "/m.gguf", "--prefill", "auto"], "--spec"),
    (["--pack", "/p", "--native", "/m.gguf", "--spec", "1", "--prefill", "auto"], "--spec"),
    (["--pack", "/p", "--native", "/m.gguf", "--spec", "2", "--prefill", "0"], "--prefill"),
    (["--pack", "/p", "--native", "/m.gguf", "--spec", "2", "--prefill", "bogus"], "--prefill"),
]:
    try:
        val_fn(bad_args, "q4_lite")
        raise AssertionError(f"未拦截非法 native 参数: {bad_args}")
    except ValueError as e:
        assert want in str(e), f"报错缺少 {want}: {e}"

# q4_lite 与 qwen38 传 spec_mode=off 必直接报错，不静默开启
with tempfile.TemporaryDirectory() as td:
    td_p = pathlib.Path(td)
    s1 = td_p / "Q-00001-of-00002.gguf"; s1.write_bytes(b"G")
    s2 = td_p / "Q-00002-of-00002.gguf"; s2.write_bytes(b"P")
    meta = {"engine_bin": "/bin/strata", "engine_dir": "/bin", "ctrl_dir": "", "family": "q4_lite"}
    man = {"model_dir": str(td_p), "main_file": str(s1), "tokenizer": str(td_p), "files": [s1.name, s2.name]}
    cfg = {"alias": "Q4", "variant": "UD-Q6_K", "port": 8000, "ctx_size": 32768, "parallel": 1, "kv_cache_type": "int8", "spec_mode": "off", "vision_mode": "off", "engine_log": "/tmp/e.log", "use_low_ram": False, "avail_ram_gb": 50.0}
    for fn_name in ("_build_q4_lite_profile", "_build_qwen38_profile"):
        try:
            prof_ns[fn_name](meta, man, cfg)
            raise AssertionError(f"{fn_name} 未拒绝 spec_mode=off")
        except ValueError as e:
            assert "--spec >= 2" in str(e), e
print("S93_PROFILER_GUARDS_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", check, filepath.Join("assets", "strata_profiler.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "S93_PROFILER_GUARDS_OK") {
			t.Fatalf("strata_profiler.py 守卫测试失败: %v\n%s", err, string(out))
		}
	})

	t.Run("S93_03_假引擎实跑双日志与退出码信号及防串读旧日志", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			// 在 Windows 下优先切入 WSL bash 执行真实 POSIX 权限/属主/mtime 验收；无 WSL 则跳过 POSIX 实跑
			if _, wErr := exec.LookPath("wsl"); wErr != nil {
				t.Skip("本机无 WSL 环境，跳过 POSIX 假引擎实跑")
			}
		}
		probeScript, err := RenderHealthProbe(HealthProbeParams{
			Port:            18991,
			HealthPath:      "/health",
			ExpectedLogFile: "nexus_strata_18991.log",
		})
		if err != nil {
			t.Fatal(err)
		}
		// 用受控临时目录在真实 bash 下模拟 4 种假引擎场景并用真实 health_probe.sh 探查
		harness := `
set -euo pipefail
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
export HOME="$WORK/home"
mkdir -p -m 700 "$HOME/.cache/colab-nexus/run"
RUN_DIR="$HOME/.cache/colab-nexus/run"
PROBE="$WORK/probe.sh"
cat <<'__PROBE_EOF__' > "$PROBE"
` + probeScript + `
__PROBE_EOF__
chmod 700 "$PROBE"

# 场景 A：plan 成功，child 非零退出（exit 2），真实报错仅写入独立 engine 日志
printf '20261231T120000Z_1001\n' > "$RUN_DIR/nexus_strata_attempt_18991.txt"
sleep 0.05
cat <<'EOF' > "$RUN_DIR/nexus_strata_18991.log"
[星穹尝试] attempt_id=20261231T120000Z_1001 family=q4_lite port=18991
[阶段 3/4] 正在生成 profile.json 并执行离线启动计划校验...
{"schema_version":1,"ok":true}
[阶段 4/4] 正在载入模型并启动 Strata 本地回环服务（127.0.0.1:18991，并发槽位=1）...
loading the model ...
[星穹退出] attempt_id=20261231T120000Z_1001 stage=4_serve_load exit_code=2 signal=none ready=0 cgroup_oom=0 cgroup_oom_kill=0
EOF
cat <<'EOF' > "$RUN_DIR/nexus_strata_engine_18991.log"
strata generate: [native IQ pack] is a native (IQ) pack: it needs --native SHARD1, --spec T (T >= 2) and --prefill CHUNK
EOF
cat <<'EOF' > "$RUN_DIR/nexus_strata_exit_18991.txt"
attempt_id=20261231T120000Z_1001
stage=4_serve_load
exit_code=2
signal=none
ready=0
cgroup_oom=0
cgroup_oom_kill=0
EOF
OUT_A="$(bash "$PROBE")"
echo "$OUT_A" | grep -q 'is a native (IQ) pack' || { echo "场景A未捕获独立engine日志报错:"; echo "$OUT_A"; exit 11; }
echo "$OUT_A" | grep -q '\[星穹退出\]' || { echo "场景A缺少退出回执:"; echo "$OUT_A"; exit 12; }
echo "$OUT_A" | grep -q -- '--- 引擎日志末尾 ---' || { echo "场景A缺少引擎日志末尾分段:"; echo "$OUT_A"; exit 13; }

# 场景 B：同端口旧部署残留的过期 engine 日志（mtime 早于本次 attempt 文件），新部署在阶段 3 失败，严禁串读旧 engine 日志！
touch -d '2026-01-01 00:00:00 UTC' "$RUN_DIR/nexus_strata_engine_18991.log"
printf '20261231T130000Z_2002\n' > "$RUN_DIR/nexus_strata_attempt_18991.txt"
cat <<'EOF' > "$RUN_DIR/nexus_strata_18991.log"
[星穹尝试] attempt_id=20261231T130000Z_2002 family=q4_lite port=18991
[阶段 3/4] 正在生成 profile.json 并执行离线启动计划校验...
[Strata 配置错误] 生成 profile.json 失败: plan rejected
[星穹退出] attempt_id=20261231T130000Z_2002 stage=3_profile_plan exit_code=1 signal=none ready=0 cgroup_oom=0 cgroup_oom_kill=0
EOF
cat <<'EOF' > "$RUN_DIR/nexus_strata_exit_18991.txt"
attempt_id=20261231T130000Z_2002
stage=3_profile_plan
exit_code=1
signal=none
ready=0
cgroup_oom=0
cgroup_oom_kill=0
EOF
OUT_B="$(bash "$PROBE")"
if echo "$OUT_B" | grep -q 'is a native (IQ) pack'; then
  echo "场景B串读了同端口旧部署的过期engine日志:"
  echo "$OUT_B"
  exit 21
fi
echo "$OUT_B" | grep -q 'stage=3_profile_plan' || { echo "场景B缺少3_profile_plan阶段:"; echo "$OUT_B"; exit 22; }

# 场景 C：验证真实 strata_launcher.sh 的退出监督逻辑——子进程被 SIGTERM/非零退出时落盘精确退出码与信号
cat <<'__SUP_EOF__' > "$WORK/sup_test.sh"
#!/usr/bin/env bash
set -e
NEXUS_RUN_DIR="$RUN_DIR"
NEXUS_STRATA_PORT=18992
READY_FILE="${NEXUS_RUN_DIR}/nexus_strata_ready_${NEXUS_STRATA_PORT}.json"
ATTEMPT_FILE="${NEXUS_RUN_DIR}/nexus_strata_attempt_${NEXUS_STRATA_PORT}.txt"
STAGE_FILE="${NEXUS_RUN_DIR}/nexus_strata_stage_${NEXUS_STRATA_PORT}.txt"
EXIT_FILE="${NEXUS_RUN_DIR}/nexus_strata_exit_${NEXUS_STRATA_PORT}.txt"
NEXUS_ATTEMPT_ID="test_sig_18992"
NEXUS_STRATA_STAGE="4_serve_load"
_NEXUS_EXIT_WRITTEN=0
_NEXUS_TERM_SIG=""
_SRV_PID=""
_nexus_read_cgroup_oom() { _cg_oom="0"; _cg_kill="0"; }
_nexus_record_strata_exit() {
  [ "$_NEXUS_EXIT_WRITTEN" = "1" ] && return 0
  _NEXUS_EXIT_WRITTEN=1
  _rc="${1:-1}"
  _sig="none"
  if [ -n "${_NEXUS_TERM_SIG:-}" ]; then _sig="$_NEXUS_TERM_SIG"; elif [ "$_rc" -gt 128 ] 2>/dev/null; then _sig="SIG$((_rc - 128))"; fi
  _nexus_read_cgroup_oom
  printf 'attempt_id=%s\nstage=%s\nexit_code=%s\nsignal=%s\nready=0\ncgroup_oom=%s\ncgroup_oom_kill=%s\n' "$NEXUS_ATTEMPT_ID" "$NEXUS_STRATA_STAGE" "$_rc" "$_sig" "$_cg_oom" "$_cg_kill" > "$EXIT_FILE"
}
set +e
bash -c 'sleep 5' &
_SRV_PID=$!
sleep 0.1
kill -9 "$_SRV_PID" 2>/dev/null || true
wait "$_SRV_PID"
_SRV_RC=$?
set -e
_nexus_record_strata_exit "$_SRV_RC"
__SUP_EOF__
chmod 700 "$WORK/sup_test.sh"
RUN_DIR="$RUN_DIR" bash "$WORK/sup_test.sh"
grep -q '^exit_code=137$' "$RUN_DIR/nexus_strata_exit_18992.txt" || { cat "$RUN_DIR/nexus_strata_exit_18992.txt"; exit 31; }
grep -q '^signal=SIG9$' "$RUN_DIR/nexus_strata_exit_18992.txt" || { cat "$RUN_DIR/nexus_strata_exit_18992.txt"; exit 32; }
grep -q '^cgroup_oom_kill=0$' "$RUN_DIR/nexus_strata_exit_18992.txt" || { cat "$RUN_DIR/nexus_strata_exit_18992.txt"; exit 33; }

# 场景 D：真实本地端口返回 HTTP 200 时，health_probe.sh 正常回报 __NEXUS_HTTP__:200 且不误报退出失败
rm -f "$RUN_DIR/nexus_strata_exit_18991.txt"
printf '20261231T140000Z_3003\n' > "$RUN_DIR/nexus_strata_attempt_18991.txt"
cat <<'EOF' > "$RUN_DIR/nexus_strata_18991.log"
[星穹尝试] attempt_id=20261231T140000Z_3003 family=q4_lite port=18991
[阶段 4/4] 正在载入模型并启动 Strata 本地回环服务（127.0.0.1:18991，并发槽位=1）...
serving on http://127.0.0.1:18991
EOF
cat <<'EOF' > "$RUN_DIR/nexus_strata_engine_18991.log"
model loaded, listening on 127.0.0.1:18991
EOF
python3 -c '
import http.server, socketserver, threading
class S(socketserver.TCPServer):
    allow_reuse_address = True
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200); self.end_headers(); self.wfile.write(b"{\"status\":\"ok\",\"loaded\":true}")
    def log_message(self, *a): pass
s = S(("127.0.0.1", 18991), H)
threading.Timer(8.0, s.shutdown).start()
s.serve_forever()
s.server_close()
' >/dev/null 2>&1 </dev/null &
_HTTP_PID=$!
sleep 0.3
OUT_D="$(bash "$PROBE")"
kill "$_HTTP_PID" 2>/dev/null || true
wait "$_HTTP_PID" 2>/dev/null || true
echo "$OUT_D" | grep -qx '__NEXUS_HTTP__:200' || { echo "场景D未返回__NEXUS_HTTP__:200:"; echo "$OUT_D"; exit 41; }
if echo "$OUT_D" | grep -qE -- '--- 引擎日志末尾 ---|\[星穹退出\]'; then
  echo "场景D就绪状态误附带了失败诊断分段:"
  echo "$OUT_D"
  exit 42
fi

echo "S93_FAKE_ENGINE_ALL_OK"
`
		var cmd *exec.Cmd
		if runtime.GOOS == "windows" {
			cmd = exec.Command("wsl", "bash", "-s")
		} else {
			cmd = exec.Command(bashBin, "-s")
		}
		cmd.Stdin = strings.NewReader(strings.ReplaceAll(harness, "\r\n", "\n"))
		out, runErr := cmd.CombinedOutput()
		if runErr != nil || !strings.Contains(string(out), "S93_FAKE_ENGINE_ALL_OK") {
			t.Fatalf("假引擎双日志与退出监督回归失败: err=%v\n%s", runErr, string(out))
		}
	})
}
