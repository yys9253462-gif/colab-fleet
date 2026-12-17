package runtimes

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

// TestS54P114VoiceTrainIdleCancelAndBarrier 验证 P1-14（rt-python 配合）：
// 1) 远端处于 idle 空闲态收到 cancel 时返回幂等 stopped:true + already_idle:true + idle:true 并落盘取消屏障；
// 2) 取消屏障落盘后，滞后的 write_runner / cmd_train 在文件锁内被拒绝，不再无条件删除 stop_requested；
// 3) 已正常完成（done）与已失败（failed）的任务不被误写取消标记，仍返回 stopped:false。
func TestS54P114VoiceTrainIdleCancelAndBarrier(t *testing.T) {
	py := requirePythonForTest(t)
	check := `
import json, sys, tempfile
from pathlib import Path

scope = {"__name__": "s54_p1_14"}
exec(compile(sys.stdin.read(), "voice_train.py", "exec"), scope)

receipts = []
scope["emit"] = receipts.append

with tempfile.TemporaryDirectory() as td:
    # 场景 1：全新空闲目录（模拟 StartTraining 回执丢失且远端未起训练）
    idle_job = Path(td) / "train-idle01"
    idle_job.mkdir()
    scope["cmd_status"](idle_job, {})
    assert receipts[-1]["state"] == "idle", receipts[-1]

    scope["cmd_cancel"](idle_job, {})
    r1 = receipts[-1]
    assert r1.get("ok") is True, r1
    assert r1.get("stopped") is True, f"空闲态取消未返回 stopped=True: {r1}"
    assert r1.get("already_idle") is True and r1.get("idle") is True, f"空闲态取消缺少幂等空闲标记: {r1}"
    assert (idle_job / "stop_requested").is_file(), "空闲态取消未写入持久化取消标记"

    # 幂等二次取消同样返回 stopped=True + already_idle=True
    scope["cmd_cancel"](idle_job, {})
    r2 = receipts[-1]
    assert r2.get("ok") is True and r2.get("stopped") is True and r2.get("already_idle") is True, r2

    # 取消后 status 变为 cancelled
    scope["cmd_status"](idle_job, {})
    assert receipts[-1]["state"] == "cancelled", receipts[-1]

    # 场景 2：取消屏障拦截滞后的 write_runner，且不得删除 stop_requested
    blocked = False
    try:
        scope["write_runner"](idle_job, ["echo should_not_run"])
    except SystemExit:
        blocked = True
    assert blocked, "滞后的 write_runner 穿透了取消屏障"
    assert receipts[-1].get("ok") is False and "取消" in receipts[-1].get("error", ""), receipts[-1]
    assert (idle_job / "stop_requested").is_file(), "write_runner 误删了 stop_requested 取消屏障"
    assert not (idle_job / "train.pid").exists(), "被取消屏障拦截的 write_runner 不得写入 train.pid"

    # 滞后的 cmd_train 同样被取消屏障在导入 torch 之前拦截
    blocked_train = False
    try:
        scope["cmd_train"](idle_job, {"model": "voxcpm2"})
    except SystemExit:
        blocked_train = True
    assert blocked_train and receipts[-1].get("ok") is False and "取消" in receipts[-1].get("error", ""), receipts[-1]

    # 场景 3：已完成任务（done）调用 cancel 必须保持 stopped=False 且保留 done 状态
    done_job = Path(td) / "train-done01"
    done_job.mkdir()
    (done_job / "train_meta.json").write_text(json.dumps({"model": "voxcpm2", "steps": 100}))
    w = done_job / "ckpt" / "latest" / "lora_weights.safetensors"
    w.parent.mkdir(parents=True)
    w.write_bytes(b"ok")
    (done_job / "exit_code").write_text("0")
    scope["cmd_cancel"](done_job, {})
    assert receipts[-1].get("stopped") is False, f"已完成任务不应返回 stopped=True: {receipts[-1]}"
    scope["cmd_status"](done_job, {})
    assert receipts[-1]["state"] == "done", receipts[-1]

    # 场景 4：已失败任务（failed）调用 cancel 必须保持 stopped=False 且保留 failed 状态
    fail_job = Path(td) / "train-fail01"
    fail_job.mkdir()
    (fail_job / "train_meta.json").write_text(json.dumps({"model": "voxcpm2", "steps": 100}))
    (fail_job / "exit_code").write_text("143")
    scope["cmd_cancel"](fail_job, {})
    assert receipts[-1].get("stopped") is False, f"已失败任务不应返回 stopped=True: {receipts[-1]}"
    scope["cmd_status"](fail_job, {})
    assert receipts[-1]["state"] == "failed", receipts[-1]

print("S54_P1_14_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", check)
	cmd.Stdin = strings.NewReader(VoiceTrainScript())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S54_P1_14_OK") {
		t.Fatalf("P1-14 语音训练空闲取消与屏障校验失败: err=%v\n%s", err, string(out))
	}
}

// TestS54P142VoiceTrainStopRelayChildNoDeadlock 验证 P1-42（须在真实 Linux /proc 下实跑）：
//  1. stop_stage 与 stop_training 在收到 SIGTERM 后原父进程经 trap 派生同会话接力子进程并退出时，
//     不抛「无法核实当前进程组是否仍属于原训练任务」，能够跟踪更新成员并补发 SIGKILL 彻底回收；
//  2. 后续 cmd_status 返回 cancelled 而非永久卡死「停止状态未核实」；
//  3. 独立调用 stop_members 校验完全无关进程组时仍保持拒绝防误杀。
func TestS54P142VoiceTrainStopRelayChildNoDeadlock(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("P1-42 依赖 Linux /proc 真实进程组语义，在 WSL Linux 强制验证")
	}
	py := requirePythonForTest(t)
	check := `
import json, os, signal, subprocess, sys, tempfile, threading, time
from pathlib import Path

scope = {"__name__": "s54_p1_42"}
exec(compile(sys.stdin.read(), "voice_train.py", "exec"), scope)

receipts = []
scope["emit"] = receipts.append

def proc_alive_pid(pid):
    st = Path(f"/proc/{pid}/stat")
    if not st.exists():
        return False
    try:
        return st.read_text().rsplit(")", 1)[1].split()[0] != "Z"
    except OSError:
        return False

def kill_if_alive(pid):
    try:
        os.kill(pid, signal.SIGKILL)
    except OSError:
        pass

with tempfile.TemporaryDirectory() as td:
    # 场景 A：stop_stage 中 SIGTERM trap 派生同会话接力子进程后原父立刻退出
    job_a = Path(td) / "train-stage01"
    job_a.mkdir()
    relay_a_file = job_a / "relay_a.pid"
    ready_a_file = job_a / "ready_a"
    stage_script = (
        f"trap '{sys.executable} -c \"import os, signal, time; signal.signal(signal.SIGTERM, signal.SIG_IGN); "
        f"open({str(relay_a_file)!r}, \\\"w\\\").write(str(os.getpid())); time.sleep(30)\" </dev/null >/dev/null 2>&1 & "
        f"sleep 0.05; exit 143' TERM\n"
        f"touch {str(ready_a_file)!r}\n"
        f"while true; do sleep 0.05; done\n"
    )
    runner_a = subprocess.Popen(
        [sys.executable, "-c",
         "import sys; from pathlib import Path; sc={'__name__':'st'}; "
         "exec(compile(sys.stdin.read(),'vt.py','exec'),sc); "
         "sc['run_stage'](Path(sys.argv[1]), 'export', 'tokrelay1', sys.argv[2])",
         str(job_a), stage_script],
        stdin=subprocess.PIPE,
    )
    runner_a.stdin.write(scope["_TEST_SRC"].encode("utf-8"))
    runner_a.stdin.close()
    try:
        for _ in range(100):
            if ready_a_file.is_file() and (job_a / ".export-tokrelay1.json").is_file():
                break
            time.sleep(0.03)
        assert ready_a_file.is_file(), "stage 进程未就绪"
        scope["stop_stage"](job_a, "export", "tokrelay1")
        runner_a.wait(timeout=5)
        assert not (job_a / ".export-tokrelay1.json").exists(), "stop_stage 完成后仍残留阶段标记文件"
        if relay_a_file.is_file():
            rpid = int(relay_a_file.read_text().strip())
            assert not proc_alive_pid(rpid), f"stop_stage 漏杀接力子进程 pid={rpid}"
    finally:
        if relay_a_file.is_file():
            try:
                kill_if_alive(int(relay_a_file.read_text().strip()))
            except Exception:
                pass
        if runner_a.poll() is None:
            runner_a.kill()
            runner_a.wait(timeout=3)

    # 场景 B：stop_training 中 SIGTERM trap 派生同会话接力子进程后原 runner 立即退出
    job_b = Path(td) / "train-run01"
    job_b.mkdir()
    (job_b / "train_meta.json").write_text(json.dumps({"model": "voxcpm2", "steps": 100}))
    relay_b_file = job_b / "relay_b.pid"
    ready_b_file = job_b / "ready_b"
    scope["write_runner"](job_b, [
        f"trap '{sys.executable} -c \"import os, signal, time; signal.signal(signal.SIGTERM, signal.SIG_IGN); "
        f"open({str(relay_b_file)!r}, \\\"w\\\").write(str(os.getpid())); time.sleep(30)\" </dev/null >/dev/null 2>&1 & "
        f"sleep 0.05; exit 143' TERM",
        f"touch {str(ready_b_file)!r}",
        "while true; do sleep 0.05; done",
    ])
    try:
        for _ in range(100):
            if ready_b_file.is_file():
                break
            time.sleep(0.03)
        assert ready_b_file.is_file(), "train runner 未就绪"
        # 缩短测试中 sleep 步长加速收敛（仍走真实 SIGTERM->SIGKILL 与真实 /proc 校验）
        orig_sleep = scope["time"].sleep
        scope["time"] = type(scope["time"])("t")
        scope["time"].sleep = lambda _: orig_sleep(0.02)
        scope["time"].time = time.time
        scope["cmd_cancel"](job_b, {})
        assert receipts[-1].get("ok") is True and receipts[-1].get("stopped") is True, receipts[-1]
        if relay_b_file.is_file():
            rpid = int(relay_b_file.read_text().strip())
            assert not proc_alive_pid(rpid), f"stop_training 漏杀接力子进程 pid={rpid}"
        scope["cmd_status"](job_b, {})
        assert receipts[-1].get("ok") is True and receipts[-1].get("state") == "cancelled", receipts[-1]
    finally:
        if relay_b_file.is_file():
            try:
                kill_if_alive(int(relay_b_file.read_text().strip()))
            except Exception:
                pass
        if (job_b / "train.pid").is_file():
            try:
                kill_if_alive(int((job_b / "train.pid").read_text().strip()))
            except Exception:
                pass

    # 场景 C：无交集的无关进程组调用 stop_members 仍必须抛 RuntimeError 拒绝
    other = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(10)"], start_new_session=True)
    try:
        fake_ticket = {
            "group": other.pid,
            "members": {str(other.pid): 1},
            "boot": Path("/proc/sys/kernel/random/boot_id").read_text(),
        }
        try:
            scope["stop_members"](fake_ticket)
            raise AssertionError("无关进程组未被 stop_members 拦截")
        except RuntimeError as exc:
            assert "无法核实" in str(exc), str(exc)
    finally:
        other.kill()
        other.wait(timeout=3)

print("S54_P1_42_OK")
`
	src := VoiceTrainScript()
	wrapper := "import sys\n_SRC = sys.stdin.read()\n" + strings.Replace(check, "sys.stdin.read()", "_SRC", 1)
	wrapper = strings.Replace(wrapper, `scope = {"__name__": "s54_p1_42"}`, `scope = {"__name__": "s54_p1_42", "_TEST_SRC": _SRC}`, 1)
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", wrapper)
	cmd.Stdin = strings.NewReader(src)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S54_P1_42_OK") {
		t.Fatalf("P1-42 音色训练接力子进程停止回收校验失败: err=%v\n%s", err, string(out))
	}
}
