// 本文件为议题 #16 与 #18 的内嵌多模态 Python 运行时回归测试：
// 1）#16：验证 ComfyUI 任务在最后提交检查前已取消/超时时，0 次 HTTP 请求且严禁停止共享子进程，
//    同时验证已提交后丢响应仍保守停止、收到 prompt_id 后定向中断、正常执行与后续任务复用共享引擎；
// 2）#18：验证视频运行时在停止未确认或捕获 _ComfyTerminationUnconfirmed 时严格返回 HTTP 500 与结构化错误码
//    video_termination_unconfirmed，且校验全部改动 .py 资产严守 <= 500 行、纯 LF 与零 UTF-8 BOM。
package runtimes

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

func TestS94Issue16And18MultimodalPythonRuntime(t *testing.T) {
	// 1. 静态门禁：校验议题涉及的嵌入式多模态 Python 资产满足 <= 500 行、纯 LF、零 UTF-8 BOM。
	for _, asset := range []string{
		"assets/multimodal_comfyui.py",
		"assets/multimodal_video_infer.py",
		"assets/multimodal_video_jobs.py",
	} {
		raw, err := embeddedAssetsFS.ReadFile(asset)
		if err != nil {
			t.Fatalf("读取内嵌资产 %s 失败: %v", asset, err)
		}
		if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
			t.Fatalf("资产 %s 含 UTF-8 BOM，违反跨平台纯 UTF-8 规范", asset)
		}
		if bytes.ContainsRune(raw, '\r') {
			t.Fatalf("资产 %s 含 CR 换行符，违反纯 LF 规范", asset)
		}
		lines := strings.Count(string(raw), "\n")
		if len(raw) > 0 && raw[len(raw)-1] != '\n' {
			lines++
		}
		if lines > 500 {
			t.Fatalf("资产 %s 行数为 %d，超过 500 行硬上限", asset, lines)
		}
	}

	py := requirePythonForTest(t)
	input, err := json.Marshal(map[string]string{
		"source": MultimodalServerSource(),
	})
	if err != nil {
		t.Fatalf("序列化多模态源码输入失败: %v", err)
	}

	// 2. 通过 Python AST 提取真实 _ComfyBridgePipe._run_graph 与视频终止未确认响应路径进行离线回归验证。
	script := `
import ast, io, json, os, secrets, sys, threading, time, types, urllib.parse
from pathlib import Path
from typing import Any, Dict, Optional, Tuple

payload = json.loads(sys.stdin.read())
tree = ast.parse(payload["source"])
wanted = {
    "_clean_comfy_outputs",
    "_ComfyImageOutput",
    "_ComfyTerminationUnconfirmed",
    "_comfy_stop_unconfirmed",
    "_ComfyBridgePipe",
    "_comfy_pipe_alive",
    "_stop_comfy_proc",
    "_VideoRunControl",
    "_video_termination_unconfirmed_response",
    "_handle_gen_videos",
}
defs = [
    n for n in tree.body
    if isinstance(n, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef)) and n.name in wanted
]
assert {n.name for n in defs} == wanted, f"缺少目标定义: {wanted - {n.name for n in defs}}"

class HTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code
        self.detail = detail
        super().__init__(detail)

class FakeImage:
    width, height = 512, 512
    def load(self):
        pass

sys.modules["PIL"] = types.SimpleNamespace(Image=types.SimpleNamespace(open=lambda _: FakeImage()))

class FakeClock:
    def __init__(self):
        self.now = 2000.0
    def monotonic(self):
        return self.now
    def sleep(self, sec):
        self.now += sec
    def time(self):
        return self.now

class FakeProc:
    def __init__(self, fail_stop=False):
        self.returncode = None
        self.fail_stop = fail_stop
        self.stop_calls = 0
    def poll(self):
        return self.returncode
    def terminate(self):
        self.stop_calls += 1
        if self.fail_stop:
            raise RuntimeError("terminate failed")
        self.returncode = -15
    def kill(self):
        self.stop_calls += 1
        if self.fail_stop:
            raise RuntimeError("kill failed")
        self.returncode = -9
    def wait(self, timeout):
        return self.returncode

clock = FakeClock()
stop_calls = []

scope = dict(
    globals(),
    time=clock,
    _cf_secrets=secrets,
    _cf_uparse=urllib.parse,
    _cf_rand=types.SimpleNamespace(randint=lambda a, b: 7),
    _COMFY_PROC=None,
    _COMFY_PID_FILE=None,
    _VIDEO_JOB_LOCK=threading.Lock(),
    _VIDEO_JOBS={},
    DEFAULT_STEPS=4,
    HTTPException=HTTPException,
    JSONResponse=lambda status_code, content: {"status_code": status_code, "content": content},
)
exec(compile(ast.Module(body=defs, type_ignores=[]), "multimodal_s94.py", "exec"), scope)

orig_stop = scope["_stop_comfy_proc"]
def tracked_stop(expected=None):
    stop_calls.append("stop_process")
    return orig_stop(expected)
scope["_stop_comfy_proc"] = tracked_stop

http_calls = []
transport_mode = {"kind": "ok", "prefix": "", "running": True, "cancel_after_history": False}

def fake_http_json(base, path, payload_obj=None, timeout=0):
    http_calls.append((path, payload_obj, timeout))
    if path == "/prompt":
        transport_mode["prefix"] = payload_obj["prompt"]["1"]["inputs"]["filename_prefix"]
        if transport_mode["kind"] == "lost_ack":
            raise TimeoutError("submit ack lost")
        return {"prompt_id": "pid-s94-1"}
    if path.startswith("/history/"):
        if transport_mode["cancel_after_history"]:
            active_ctl["ctl"].cancel_event.set()
            return {}
        return {
            "pid-s94-1": {
                "status": {"status_str": "success"},
                "outputs": {"1": {"images": [{"filename": transport_mode["prefix"] + "_00001_.png", "type": "output"}]}},
            }
        }
    if path == "/queue":
        if payload_obj is not None:
            return {}
        return {"queue_running": [[0, "pid-s94-1"]] if transport_mode["running"] else [], "queue_pending": []}
    if path == "/interrupt":
        transport_mode["running"] = False
        return {}
    if path == "/history":
        return {}
    raise AssertionError(f"意外路径: {path}")

scope["_comfy_http_json"] = fake_http_json
scope["_comfy_http_bytes"] = lambda *a, **k: b"\x89PNG\r\n\x1a\nfake"

def make_graph():
    return {"1": {"class_type": "SaveImage", "inputs": {"filename_prefix": "init"}}}

active_ctl = {"ctl": None}

# 用例 A（议题 #16 核心）：提交前最后一次 check 抛出取消，必须 0 次 HTTP、0 次停止共享子进程，且共享引擎后续仍可复用。
proc_shared = FakeProc()
scope["_COMFY_PROC"] = proc_shared
pipe = scope["_ComfyBridgePipe"]("comfy_flux3_klein", "http://127.0.0.1:18188", proc_shared, {}, Path("fake.log"))

class CancelBeforeSubmitControl:
    def __init__(self):
        self.deadline = clock.monotonic() + 60.0
        self.stop_unknown = False
        self.unknown_proc = None
    def check(self):
        raise HTTPException(409, "synthetic cancellation just before submit")

try:
    pipe._run_graph(make_graph(), run_control=CancelBeforeSubmitControl())
    raise AssertionError("提交前取消必须抛出异常")
except HTTPException as exc:
    assert exc.status_code == 409, exc
assert len(http_calls) == 0, f"提交前取消不应发出 HTTP 请求: {http_calls}"
assert len(stop_calls) == 0, f"提交前取消严禁停止共享 ComfyUI 引擎: {stop_calls}"
assert proc_shared.poll() is None and scope["_comfy_pipe_alive"](pipe), "共享引擎子进程应保持存活"

# 用例 B（议题 #16 边界）：提交前已过期超时，同样 0 次 HTTP、0 次停止共享子进程。
class ExpiredBeforeSubmitControl:
    def __init__(self):
        self.deadline = clock.monotonic() - 1.0
        self.stop_unknown = False
        self.unknown_proc = None
    def check(self):
        raise HTTPException(408, "synthetic timeout just before submit")

try:
    pipe._run_graph(make_graph(), run_control=ExpiredBeforeSubmitControl())
    raise AssertionError("提交前超时必须抛出异常")
except HTTPException as exc:
    assert exc.status_code == 408, exc
assert len(http_calls) == 0 and len(stop_calls) == 0 and proc_shared.poll() is None
print("ISSUE16_PRE_SUBMIT_CANCEL_TIMEOUT_SAFE_OK")

# 用例 C（议题 #16 复用）：共享引擎在前述未提交取消后，下一个正常任务应直接成功完成。
img = pipe._run_graph(make_graph())
assert isinstance(img, FakeImage)
assert len([c for c in http_calls if c[0] == "/prompt"]) == 1
assert len(stop_calls) == 0 and proc_shared.poll() is None
print("ISSUE16_SHARED_ENGINE_REUSE_OK")

# 用例 D（议题 #16 已收到 prompt_id 后取消）：走定向 /queue delete + /interrupt 停止确认，不粗暴杀死共享子进程。
http_calls.clear()
stop_calls.clear()
transport_mode.update(kind="ok", running=True, cancel_after_history=True)
ctl_mid = scope["_VideoRunControl"](60)
active_ctl["ctl"] = ctl_mid
try:
    pipe._run_graph(make_graph(), run_control=ctl_mid)
    raise AssertionError("执行中取消必须抛出异常")
except HTTPException as exc:
    assert exc.status_code == 409
assert any(c[0] == "/interrupt" for c in http_calls), f"应发送定向中断: {http_calls}"
assert len(stop_calls) == 0 and proc_shared.poll() is None
print("ISSUE16_POST_PROMPT_ID_TARGETED_CANCEL_OK")

# 用例 E（议题 #16 已实际发起 /prompt 但响应丢失）：必须保留保守停止核实，停止子进程。
http_calls.clear()
stop_calls.clear()
transport_mode.update(kind="lost_ack", running=True, cancel_after_history=False)
proc_lost = FakeProc()
scope["_COMFY_PROC"] = proc_lost
pipe_lost = scope["_ComfyBridgePipe"]("comfy_flux3_klein", "http://127.0.0.1:18188", proc_lost, {}, Path("fake.log"))
try:
    pipe_lost._run_graph(make_graph())
    raise AssertionError("响应丢失应抛出超时异常")
except TimeoutError:
    pass
assert len([c for c in http_calls if c[0] == "/prompt"]) == 1
assert stop_calls == ["stop_process"] and proc_lost.poll() is not None
print("ISSUE16_LOST_SUBMIT_ACK_CONSERVATIVE_STOP_OK")

# 用例 F（议题 #18 运行时契约）：视频运行时在 _ComfyTerminationUnconfirmed 与 stop_unknown 场景均返回 HTTP 500 + exact code。
resp_direct = scope["_video_termination_unconfirmed_response"]()
assert resp_direct["status_code"] == 500
assert resp_direct["content"]["error"]["code"] == "video_termination_unconfirmed"

req_dummy = types.SimpleNamespace(response_format="b64_json", nexus_job_id="a" * 24, nexus_timeout_seconds=60)
job_ctrl = scope["_VideoRunControl"](60)
scope["_register_video_job"] = lambda r: job_ctrl

def raise_comfy_unconfirmed(fn, *args):
    raise scope["_ComfyTerminationUnconfirmed"]("unconfirmed")
scope["_run_on_gpu_thread"] = raise_comfy_unconfirmed
scope["_run_registered_video"] = lambda r, j: None
resp_from_exc = scope["_handle_gen_videos"](req_dummy)
assert resp_from_exc["status_code"] == 500
assert resp_from_exc["content"]["error"]["code"] == "video_termination_unconfirmed"

def raise_http_with_stop_unknown(fn, *args):
    job_ctrl.stop_unknown = True
    raise HTTPException(409, "cancelled but stop unconfirmed")
scope["_run_on_gpu_thread"] = raise_http_with_stop_unknown
resp_from_flag = scope["_handle_gen_videos"](req_dummy)
assert resp_from_flag["status_code"] == 500
assert resp_from_flag["content"]["error"]["code"] == "video_termination_unconfirmed"
print("ISSUE18_VIDEO_RUNTIME_UNCONFIRMED_CONTRACT_OK")
`

	cmd := exec.Command(py, "-X", "utf8", "-I", "-B", "-c", script)
	cmd.Stdin = strings.NewReader(string(input))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("执行 S94 多模态 Python 运行时回归失败: %v\n%s", err, out)
	}
	for _, marker := range []string{
		"ISSUE16_PRE_SUBMIT_CANCEL_TIMEOUT_SAFE_OK",
		"ISSUE16_SHARED_ENGINE_REUSE_OK",
		"ISSUE16_POST_PROMPT_ID_TARGETED_CANCEL_OK",
		"ISSUE16_LOST_SUBMIT_ACK_CONSERVATIVE_STOP_OK",
		"ISSUE18_VIDEO_RUNTIME_UNCONFIRMED_CONTRACT_OK",
	} {
		if !strings.Contains(string(out), marker) {
			t.Fatalf("缺少回归通过标记 %s\n实际输出:\n%s", marker, out)
		}
	}
}
