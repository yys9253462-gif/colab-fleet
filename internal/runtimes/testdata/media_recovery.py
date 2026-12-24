import ast
import asyncio
import contextlib
import importlib
import importlib.metadata
import io
import json
import os
from pathlib import Path
import re
import secrets
import shlex
import sys
import tempfile
import threading
import time
import types
from typing import Any, Dict, Optional, Tuple
import urllib.parse

# Read the production-assembled Python and installer gate, never import a model or provider.
payload = json.loads(sys.stdin.read())
tree = ast.parse(payload["source"])
wanted = {
    "_find_subdir_weight", "_clean_comfy_outputs", "_ComfyImageOutput", "_ComfyBridgePipe",
    "_comfy_pipe_alive", "_stop_comfy_proc", "_ImageRunControl", "_prune_image_jobs_locked",
    "_ComfyTerminationUnconfirmed", "_comfy_stop_unconfirmed", "_image_termination_unconfirmed_response", "gen_images",
    "_register_image_job", "cancel_image_job", "_run_registered_image", "health",
    "_load_pipeline_locked", "_omnivoice_adapter",
}
defs = [
    n for n in tree.body
    if isinstance(n, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef)) and n.name in wanted
]
assert {n.name for n in defs} == wanted
class HTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code
        self.detail = detail
        super().__init__(detail)
class App:
    def get(self, _): return lambda x: x
    def post(self, _): return lambda x: x
class FakeImage:
    width, height = 1024, 1024
    def load(self): pass
sys.modules["PIL"] = types.SimpleNamespace(Image=types.SimpleNamespace(open=lambda _: FakeImage()))
class FakeClock:
    def __init__(self): self.now = 1000.0
    def monotonic(self): return self.now
    def sleep(self, sec): self.now += sec
    def time(self): return self.now
class Proc:
    def __init__(self, fail=False):
        self.returncode = None
        self.fail = fail
    def poll(self): return self.returncode
    def terminate(self):
        if self.fail: raise RuntimeError("termination failed")
        self.returncode = -15
    def kill(self):
        if self.fail: raise RuntimeError("kill failed")
        self.returncode = -9
    def wait(self, timeout): return self.returncode
clock=FakeClock()
scope = dict(globals(), _ImgReq=Any, app=App(), time=clock, _cf_secrets=secrets, _cf_uparse=urllib.parse,
             _cf_rand=types.SimpleNamespace(randint=lambda a,b:3), _COMFY_PROC=None, DEFAULT_STEPS=8,
             _IMAGE_JOB_LOCK=threading.Lock(), _IMAGE_JOBS={}, _OMNI_PEFT=None, _OMNI_ADAPTERS=[],
             _PIPELINE=None, _PIPELINE_KIND="", _LOAD_ERROR=None, _FALLBACK_NOTE="", EAGER_LOAD=True,
             MODEL_ID="fixture", MODALITY="image", _COMFY_RECOVERY_NEEDED=False,
             JSONResponse=lambda status_code,content: dict(code=status_code, **content))
exec(compile(ast.Module(body=defs, type_ignores=[]), "runtime.py", "exec"),scope)

def expect_failure(fn, kind=Exception):
    try: fn()
    except kind as exc: return exc
    raise AssertionError("expected failure")

with tempfile.TemporaryDirectory() as tmp:
    root=Path(tmp)
    enc=root/"text_encoders"
    enc.mkdir()
    (enc/"qwen3vl_4b_int8_convrot.safetensors").write_bytes(b"x")
    find=scope["_find_subdir_weight"]
    assert find(str(root),"text_encoders",("upsampler",), required=False)==""
    expect_failure(lambda: find(str(root),"text_encoders",("upsampler",)), RuntimeError)
    (enc/"prompt_upsampler_w4a8.safetensors").write_bytes(b"x")
    assert find(str(root),"text_encoders",("upsampler",))=="prompt_upsampler_w4a8.safetensors"
    out=root/"out"
    out.mkdir()
    old=out/"nexus_ming_fixture_00001_.png"
    old.write_bytes(b"12345")
    os.utime(old,(0,0))
    recent=out/"nexus_flux3_fixture_00001_.png"
    recent.write_bytes(b"12345")
    os.utime(recent,(clock.now,clock.now))
    unrelated=out/"user.png"
    unrelated.write_bytes(b"stay")
    scope["_clean_comfy_outputs"](out,max_bytes=4,ttl=1800)
    assert not old.exists() and not recent.exists() and unrelated.exists()
    print("WEIGHT_AND_OUTPUT_BUDGET_OK")

# Fake transport submits only private synthetic graphs and reports queue state.
def graph(*args, **kwargs):
    return {"13":{"class_type":"SaveImage","inputs":{"filename_prefix":"nexus_flux3"}}}
scope["_build_comfy_flux3_graph"]=graph
scope["_build_comfy_ming_graph"]=graph
calls = []
state = dict(running=True, cancel=False, fail_ack=False, stop_ack=True, output=False, prefix="")
def mock_json(base, path, payload=None, timeout=0):
    calls.append((path, payload))
    if path=="/prompt":
        state["prefix"]=payload["prompt"]["13"]["inputs"]["filename_prefix"]
        if state["fail_ack"]: raise TimeoutError("lost submission receipt")
        return {"prompt_id":"fixture-id"}
    if path.startswith("/history/"):
        if state["cancel"]:
            control.cancel_event.set()
        if state["output"]:
            return {"fixture-id":{"status":{"status_str":"success"},"outputs":{"13":{"images":[{"filename":state["prefix"]+"_00001_.png","type":"output"}]}}}}
        return {}
    if path=="/queue":
        if payload is not None:
            assert payload=={"delete":["fixture-id"]}
            return {}
        return {"queue_running":[[0,"fixture-id"]] if state["running"] else [],"queue_pending":[]}
    if path=="/interrupt":
        assert payload=={"prompt_id":"fixture-id"}
        if state["stop_ack"]: state["running"]=False
        return {}
    if path=="/history":
        assert payload=={"delete":["fixture-id"]}
        return {}
    raise AssertionError(path)
scope["_comfy_http_json"]=mock_json
scope["_comfy_http_bytes"]=lambda *a,**k:b"fixture"
def make_pipe(fail=False, out_dir=None):
    proc=Proc(fail)
    scope["_COMFY_PROC"]=proc
    return scope["_ComfyBridgePipe"]("comfy_flux3_klein","fake",proc,{"upsampler":"fixture"},Path("fake.log"),out_dir)
def reset(**kw):
    state.update(running=True,cancel=False,fail_ack=False,stop_ack=True,output=False,prefix="")
    state.update(kw)
    calls.clear()
    clock.now=1000.0

reset(cancel=True)
control=scope["_ImageRunControl"](100)
pipe=make_pipe()
expect_failure(lambda: pipe("fictional prompt", run_control=control),HTTPException)
assert len([c for c in calls if c[0]=="/prompt"])==1
assert ("/interrupt", {"prompt_id":"fixture-id"}) in calls and not state["running"] and not control.stop_unknown
print("CANCEL_CONFIRMED_NO_RETRY_OK")

reset()
pipe=make_pipe()
expect_failure(lambda: pipe._run_graph(graph(),timeout_s=0.5),RuntimeError)
assert len([c for c in calls if c[0]=="/prompt"])==1 and not state["running"]
print("TIMEOUT_CONFIRMED_NO_RETRY_OK")

reset(fail_ack=True)
pipe=make_pipe()
expect_failure(lambda:pipe("fixture"),TimeoutError)
assert pipe.proc.poll() is not None and len(calls)==1
print("LOST_SUBMIT_ACK_STOPS_CHILD_OK")

reset(cancel=True,stop_ack=False)
control=scope["_ImageRunControl"](100)
pipe=make_pipe(fail=True)
expect_failure(lambda:pipe("fixture",run_control=control), scope["_ComfyTerminationUnconfirmed"])
assert control.stop_unknown and pipe.stop_unknown and not scope["_comfy_pipe_alive"](pipe)
control.status="unknown"
scope["_IMAGE_JOBS"]["a"*24]=control
snap=asyncio.run(scope["cancel_image_job"]("a"*24))
assert snap["stopped"] is False, snap
pipe.proc.returncode=-9
snap=asyncio.run(scope["cancel_image_job"]("a"*24))
assert snap["stopped"] is True, snap
print("UNKNOWN_STOP_RECONCILIATION_OK")
reset(stop_ack=False)
pipe=make_pipe(fail=True)
expect_failure(lambda:pipe._run_graph(graph(),timeout_s=0.5),scope["_ComfyTerminationUnconfirmed"])
assert pipe.stop_unknown
print("SYNCHRONOUS_UNKNOWN_STOP_TYPED_OK")

reset(output=True)
pipe=make_pipe()
assert pipe("fixture").images
assert len([c for c in calls if c[0]=="/prompt"])==1 and calls[-1][0]=="/history"
print("SUCCESS_SINGLE_GRAPH_OK")

# Actual registry endpoint with queued and running tasks, no GPU.
req=types.SimpleNamespace(nexus_job_id="b"*24,nexus_timeout_seconds=20)
job=scope["_register_image_job"](req)
assert asyncio.run(scope["cancel_image_job"](req.nexus_job_id))["stopped"]
expect_failure(lambda:scope["_run_registered_image"](req,job),HTTPException)
req2=types.SimpleNamespace(nexus_job_id="c"*24,nexus_timeout_seconds=20)
job2=scope["_register_image_job"](req2)
entered, release = threading.Event(), threading.Event()
def fake_gen(req, control):
    entered.set()
    assert release.wait(3)
    return {}
scope["_gen_images_impl"]=fake_gen
errors=[]
def execute():
    try: scope["_run_registered_image"](req2,job2)
    except HTTPException as e: errors.append(e.status_code)
thread=threading.Thread(target=execute)
thread.start()
assert entered.wait(2)
assert asyncio.run(scope["cancel_image_job"](req2.nexus_job_id))["stopped"] is False
release.set()
thread.join(3)
assert not thread.is_alive() and errors==[409]
assert asyncio.run(scope["cancel_image_job"](req2.nexus_job_id))["stopped"] is True
late=types.SimpleNamespace(nexus_job_id="d"*24,nexus_timeout_seconds=20)
assert not asyncio.run(scope["cancel_image_job"](late.nexus_job_id))["stopped"]
expect_failure(lambda:scope["_register_image_job"](late),HTTPException)
print("QUEUED_RUNNING_LATE_CANCEL_OK")

# Return a structured termination marker through the actual production endpoint.
# HTTPException, generic exceptions and synchronous unregistered work all use
# the same contract when remote termination cannot be verified.
scope["_run_on_gpu_thread"]=lambda fn,*args:fn(*args)
def unconfirmed_response(exc, job_id):
    def fake_gen(req, job):
        job.stop_unknown=True
        job.unknown_proc=Proc(fail=True)
        raise exc
    scope["_gen_images_impl"]=fake_gen
    req=types.SimpleNamespace(nexus_job_id=job_id,nexus_timeout_seconds=20,response_format="b64_json")
    reply=scope["gen_images"](req)
    assert reply["code"]==500 and reply["error"]["code"]=="image_termination_unconfirmed", reply
    assert not asyncio.run(scope["cancel_image_job"](job_id))["stopped"]
unconfirmed_response(HTTPException(status_code=408,detail="synthetic timeout"),"e"*24)
unconfirmed_response(RuntimeError("synthetic engine error"),"f"*24)

def fake_sync(req):
    raise scope["_ComfyTerminationUnconfirmed"]("synthetic stop unconfirmed")
scope["_gen_images_impl"]=fake_sync
sync_req=types.SimpleNamespace(nexus_job_id=None,response_format="b64_json")
reply=scope["gen_images"](sync_req)
assert reply["code"]==500 and reply["error"]["code"]=="image_termination_unconfirmed"
def ordinary_sync(req):
    raise RuntimeError("ordinary failure")
scope["_gen_images_impl"]=ordinary_sync
reply=scope["gen_images"](sync_req)
assert reply["code"]==500 and "code" not in reply["error"]
def ordinary_http(req):
    raise HTTPException(status_code=408,detail="ordinary timeout")
scope["_gen_images_impl"]=ordinary_http
assert expect_failure(lambda:scope["gen_images"](sync_req),HTTPException).status_code==408
print("TERMINATION_UNCONFIRMED_ENDPOINT_MARKER_OK")


# Unconfirmed cached process must not be replaced or falsely marked stopped.
pipe=make_pipe(fail=True)
pipe.stop_unknown=True
scope.update(_PIPELINE=pipe,_PIPELINE_KIND="comfy_flux3_klein")
control=scope["_ImageRunControl"](100)
expect_failure(lambda:scope["_load_pipeline_locked"](control),scope["_ComfyTerminationUnconfirmed"])
assert control.stop_unknown and control.unknown_proc is pipe.proc
print("UNCLEAN_CACHED_PIPE_MARKER_OK")

# Process death must be unhealthy and cached pipe must not be reused.
pipe=make_pipe()
pipe.proc.returncode=255
scope.update(_PIPELINE=pipe,_PIPELINE_KIND="comfy_flux3_klein",_schedule_comfy_recovery=lambda: None)
h=asyncio.run(scope["health"]())
assert h["code"]==503 and not h["loaded"]
replacement=make_pipe()
scope.update(PIPELINE_KIND_HINT="comfy_flux3_klein",MODEL_DIR="fixture",_pick_torch_dtype=lambda:None,
             _read_model_index_meta=lambda p:{},_detect_comfy_image_kind=lambda a,b:"comfy_flux3_klein",
             _load_comfy_image_pipeline=lambda kind,path:(replacement,kind))
sys.modules["torch"]=types.SimpleNamespace()
assert scope["_load_pipeline_locked"]()[0] is replacement
print("DEAD_CHILD_HEALTH_AND_RELOAD_OK")

# Fake PEFT reports unsuccessful eviction; state and resident adapters must remain bounded.
class FakePeft:
    def __init__(self): self.adapters=[]
    @classmethod
    def from_pretrained(cls,pipe,path,adapter_name):
        x=cls(); x.adapters.append(adapter_name); return x
    def set_adapter(self,lid): assert lid in self.adapters
    def delete_adapter(self,lid): raise RuntimeError("fixture delete failed")
    def load_adapter(self,path,adapter_name): self.adapters.append(adapter_name)
    @contextlib.contextmanager
    def disable_adapter(self): yield
sys.modules["peft"]=types.SimpleNamespace(PeftModel=FakePeft)
scope["_trained_dir"]=lambda lid,w:Path("fixture")
for i in range(3): scope["_omnivoice_adapter"](object(),"voice-"+str(i))
for i in range(3,8):
    exc=expect_failure(lambda:scope["_omnivoice_adapter"](object(),"voice-"+str(i)),HTTPException)
    assert exc.status_code==503
assert len(scope["_OMNI_ADAPTERS"])==len(scope["_OMNI_PEFT"].adapters)==3
print("PEFT_FAILED_EVICTION_FAILS_CLOSED_OK")

# Actual installer verifier: no package import/download; fake importlib metadata/provider.
setup=payload["setup"]
specs=shlex.split(re.search(r'_cf_specs=\((.*?)\)',setup,re.S).group(1))
gate=setup.split("<<'__NEXUS_CF_VERIFY__'\n",1)[1].split("\n__NEXUS_CF_VERIFY__",1)[0]
# packaging is a runtime dependency. A tiny fake parser models exact pinned comparisons for offline environments.
try:
    from packaging.requirements import Requirement
except ImportError:
    class Requirement:
        def __init__(self, spec):
            self.name=re.split("[<>=~!]",spec,1)[0]
            pinned=spec.split("==",1)[1] if "==" in spec else None
            self.specifier=types.SimpleNamespace(contains=lambda v,**kw:pinned is None or v==pinned)
    sys.modules["packaging"]=types.ModuleType("packaging")
    sys.modules["packaging.requirements"]=types.SimpleNamespace(Requirement=Requirement)
versions={}
for spec in specs:
    req=Requirement(spec)
    ver=("9" if not str(req.specifier) else str(req.specifier).lstrip("<>=~!"))
    if ver.startswith("2.") and "~=" in spec: ver="2.1.0"
    if "==" in spec: ver=spec.split("==",1)[1]
    elif ">=" in spec: ver=spec.split(">=",1)[1]
    versions[req.name]=ver
# Explicit fixture values only.
versions["comfy-kitchen"]="0.2.1"
versions.pop("comfyui-workflow-templates")
orig_version, orig_import=importlib.metadata.version,importlib.import_module
def fake_version(n):
    if n not in versions: raise importlib.metadata.PackageNotFoundError(n)
    return versions[n]
importlib.metadata.version=fake_version
importlib.import_module=lambda n:types.SimpleNamespace()
argv=sys.argv
sys.argv=["verify"]+specs
try:
    try: exec(gate,{})
    except SystemExit as e: assert e.code==1
    else: raise AssertionError("wrong/missing static wheel accepted")
    versions["comfy-kitchen"]="0.2.45"
    versions["comfyui-workflow-templates"]="0.11.144"
    exec(gate,{})
finally:
    sys.argv=argv
    importlib.metadata.version=orig_version
    importlib.import_module=orig_import
print("COMFY_PIN_AND_MISSING_WHEEL_GATE_OK")

