"""仅执行初始化和纯函数片段。无外部网络、设备、安装和清理操作。"""
from __future__ import annotations
import ast, base64, io, os, re, runpy, subprocess, sys, tempfile, textwrap, unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

def read(name):
    data = (Path("assets")/name).read_text()
    for helper in ("run_path","run_dir","hf_env"):
        marker = "{{"+helper.upper()+"}}"
        if marker in data:
            data = data.replace(marker,read(helper+".sh"))
    if "{{PARSER_PROBE}}" in data:
        data = data.replace("{{PARSER_PROBE}}",read("vllm_parser_probe.py").rstrip("\n"))
    return data

def function(name, fn):
    node=next(n for n in ast.parse(read(name)).body if getattr(n,"name",None)==fn)
    scope=dict(Path=Path,os=os,base64=base64,tempfile=tempfile,HTTPException=lambda **kw:ValueError(kw["status_code"]))
    exec(compile(ast.Module(body=[node],type_ignores=[]),name,"exec"),scope)
    return scope[fn]

class Checks(unittest.TestCase):
    def setUp(self):
        tmp=tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root=Path(tmp.name)
        self.home=self.root/"home"
        self.home.mkdir(mode=0o700)
        self.link=self.root/"link"
        self.link.symlink_to(self.home)
        self.env={"HOME":str(self.home),"PATH":"/bin:/usr/bin","TMPDIR":str(self.root)}
    def shell(self,script,shell="bash",**env):
        return subprocess.run([shell,"-s"],input=script,cwd=self.root,text=True,
            env={**self.env,**env},capture_output=True,timeout=4)
    def probe(self,pre=""):
        return self.shell(pre+read("health_probe.sh").split("NEXUS_SELF=")[0]+'\nprintf "%s" "$RESP_FILE"\n')
    def test_probe(self):
        dest=self.root/"cache"
        (dest/"colab-nexus/run").mkdir(parents=True)
        (self.home/".cache").symlink_to(dest)
        self.assertNotIn("/.cache/",self.probe().stdout)
        self.assertIn("_nexus_run_ok",read("health_probe.sh").split('LOG_FILE=""')[1])
    def test_no_temp(self):
        run=self.home/"run"
        run.mkdir(mode=0o700)
        (run/"nexus_vllm_9011.log").write_text("No space left on device\n")
        gpu=self.root/"nvidia-smi"
        gpu.write_text("#!/bin/sh\necho '40960,1024,40,55'\n")
        gpu.chmod(0o700)
        probe=read("health_probe.sh").replace("{{PORT}}","9011").replace("{{EXPECTED_LOG}}","nexus_vllm_9011.log")
        result=self.shell("""
mktemp(){ return 1; }
rm(){ echo unexpected-cleanup; }
ps(){ :; }
ss(){ :; }
# S53-P2-54 改为零落盘纯内存捕获响应体，满盘下 curl 不再使用 -o /dev/null 丢弃响应体。
curl(){ case "$*" in *' -o '*) exit 1 ;; *'--noproxy *'*) printf '\n503\n' ;; *) exit 1 ;; esac; }
"""+probe,NEXUS_RUN_DIR=str(run),PATH=str(self.root)+":/usr/bin:/bin")
        self.assertEqual(result.returncode,0,result.stderr)
        for evidence in ("__NEXUS_HTTP__:503","__NEXUS_ALIVE__:0","No space left","__NEXUS_GPU__:40960"):
            self.assertIn(evidence,result.stdout)
        self.assertNotIn("unexpected-cleanup",result.stdout)
    def test_paths(self):
        for name in ("vllm_launcher","llama_launcher","multimodal_launcher"):
            with self.subTest(name=name):
                code=read(name+".sh")
                code=code[code.index('_nh="'):].split("export NEXUS_RUN_DIR")[0]
                p=self.shell("set -e\n"+code+"\n",NEXUS_RUN_DIR=str(self.link)+"/")
                self.assertNotEqual(p.returncode,0)
        for name,fn in [("multimodal_core","_default_voice_lora_dir"),("voice_train_core","_default_lora_cache")]:
            for home in (str(self.link)+"/","/tmp/./","//tmp","/./","//tmp/."):
                with self.subTest(name=name,home=home):
                    self.assertEqual(str(function(name+".py",fn)({"HOME":home},uid=22)),"/tmp/colab-nexus-voice-loras-22")
        resolve=function("transcription_server.py","resolve_private_temp_dir")
        for bad in (str(self.link)+"/","/tmp/./","//tmp","/./","//tmp/."):
            with self.subTest(run_dir=bad),patch.object(os,"getuid",return_value=0),patch.object(Path,"mkdir",side_effect=AssertionError("不应创建目录")),patch.object(os,"chmod",side_effect=AssertionError("不应修改权限")):
                with self.assertRaises(RuntimeError):
                    resolve({"NEXUS_RUN_DIR":bad})
        for bad in ("/tmp/./","//tmp","/./"):
            # 使用虚拟的文件系统观测核对 HOME 回退，不触碰系统目录。
            with self.subTest(home=bad),patch.object(os,"getuid",return_value=22), \
                patch.object(Path,"exists",return_value=True),patch.object(Path,"is_dir",return_value=True), \
                patch.object(Path,"is_symlink",return_value=False),patch.object(Path,"lstat",return_value=SimpleNamespace(st_uid=22)), \
                patch.object(os,"chmod") as mode:
                self.assertEqual(resolve({"HOME":bad}),Path("/tmp/colab-nexus-run-22/asr_tmp"))
                mode.assert_called_once_with(Path("/tmp/colab-nexus-run-22/asr_tmp"),0o700)
        with self.subTest(run_dir="正常"):
            self.assertEqual(resolve({"NEXUS_RUN_DIR":str(self.home)}),self.home/"asr_tmp")
    def test_stop_unsafe_paths(self):
        dest=self.root/"data"
        (dest/"colab-nexus/run").mkdir(parents=True)
        (self.home/".cache").symlink_to(dest)
        (dest/"huggingface/hub").mkdir(parents=True)
        gpu=self.root/"nvidia-smi"
        gpu.write_text("#!/bin/sh\nexit 1\n")
        gpu.chmod(0o700)
        mock="""
ps(){ :; }
kill(){ echo UNEXPECTED-KILL; exit 9; }
ss(){ :; }
fuser(){ echo stub >> "$TMPDIR/fuser-called"; }
rm(){ printf '%s\\n' "$@" >> "$TMPDIR/plans"; }
sleep(){ :; }
python3(){ exit 8; }
"""
        (self.root/"legacy").mkdir(exist_ok=True)
        (self.root/"legacy"/"nexus_model_9011.json").write_text("{}")
        (self.root/"legacy"/"nexus_vllm_9011.log").write_text("")
        for shell in ("bash","dash"):
            for name,done in [("node_reset","__NEXUS_RESET_DONE__"),("port_cleanup","__NEXUS_PORT_GUARD_DONE__")]:
                with self.subTest(shell=shell,name=name):
                    plan=self.root/"plans"
                    plan.write_text("")
                    src=read(name+".sh").replace("{{PORT}}","9011").replace("{{CLEAR_CACHE}}","1")
                    src=src.replace("/tmp/nexus_","./legacy/nexus_").replace("/tmp/nexus-","./legacy/nexus-")
                    result=self.shell(mock+src,shell=shell,PATH=str(self.root)+":/usr/bin:/bin")
                    self.assertEqual(result.returncode,0,result.stderr)
                    self.assertIn(done,result.stdout)
                    self.assertNotIn("UNEXPECTED-KILL",result.stdout)
                    self.assertNotIn(".cache",plan.read_text())
                    self.assertIn("./legacy/",plan.read_text())
                    if name=="port_cleanup":
                        self.assertTrue((self.root/"fuser-called").exists())
    def test_endpoints(self):
        for shell in ("bash","dash"):
            for endpoint in ("https://HuggingFace.co","https://huggingface.co///","https://mirror.example.test"):
                with self.subTest(shell=shell,endpoint=endpoint):
                    env=read("hf_env.sh").replace("{{HF_ENDPOINT}}",endpoint).replace("{{HF_TOKEN}}","dummy")
                    result=self.shell(env+'\nprintf "%s %s %s" "$HF_ENDPOINT" "$NEXUS_HF_AUTH" "$HF_TOKEN"',shell=shell)
                    expected="https://huggingface.co 1 dummy" if "mirror" not in endpoint else endpoint+" 0 "
                    self.assertEqual(result.stdout,expected)
    def test_download_path(self):
        for name,key in (("gguf_resolver","GGUF"),("mm_downloader","MM")):
            run=runpy.run_path("assets/"+name+".py")["main"]
            def unexpected(*args,**kw):raise AssertionError("无效模型路径仍访问元数据")
            fake=SimpleNamespace(HfApi=unexpected,snapshot_download=unexpected)
            for repo in (".","..","___..___","testlinked","org/demo"):
                with self.subTest(name=name,repo=repo):
                    target=self.root/"testlinked"
                    if not target.exists(): target.symlink_to(self.home)
                    prefix="NEXUS_"+key
                    env={prefix+"_REPO":repo,prefix+"_PATH_FILE":str(self.root/"output"),prefix+"_CACHE_DIR":str(self.root)}
                    with patch.dict(sys.modules,{"huggingface_hub":fake}),patch.dict(os.environ,env,clear=True):
                        with self.assertRaises(AssertionError if repo=="org/demo" else ValueError):run()
    def test_voice_dangling(self):
        fn=function("multimodal_voices.py","_reference_wav_path")
        req=SimpleNamespace(reference_audio_b64=base64.b64encode(b"RIFF0000WAVE"+b"x"*40))
        for target in (self.home/"voice_refs",self.root/"run"):
            target.symlink_to(self.root/"missing")
            root=target if target.name=="run" else self.home
            with self.subTest(root=root),patch.dict(os.environ,{"NEXUS_RUN_DIR":str(root)}):
                with self.assertRaisesRegex(ValueError,"422"):fn(req)
            self.assertFalse((self.root/"missing").exists())
    def test_voice(self):
        fn=function("multimodal_voices.py","_reference_wav_path")
        req=SimpleNamespace(reference_audio_b64=base64.b64encode(b"RIFF0000WAVE"+b"x"*40))
        with patch.dict(os.environ,{"NEXUS_RUN_DIR":str(self.home)}), patch.object(tempfile,"tempdir",str(self.root)):
            d=self.home/"voice_refs"
            self.assertEqual(Path(fn(req)).parent,d)
            d.chmod(0o777)
            with self.assertRaisesRegex(ValueError,"422"):fn(req)
    def test_hf_retry(self):
        op=runpy.run_path("assets/vllm_hf_retry.py")["hf_fetch"]
        def fake(**kwargs):
            if kwargs["token"] is False:
                err=ValueError()
                err.response=SimpleNamespace(status_code=401)
                raise err
            return "ok"
        hub=SimpleNamespace(constants=SimpleNamespace(ENDPOINT="https://huggingface.co"))
        with patch.dict(sys.modules,{"huggingface_hub":hub}),patch.dict(os.environ,{"NEXUS_HF_AUTH":"1","HF_ENDPOINT":"","HF_TOKEN":"dummy"},clear=True):
            self.assertEqual(op(fake),"ok")
    def test_tokenizer(self):
        code=read("qwen4_tokenizer.sh").split("__NEXUS_QWEN4_COMPAT__")[1].split("\n",1)[1]
        ns={"__name__":"offline"}
        exec(code,ns)
        ns.update(prepare=lambda:self.root,preflight=lambda _:print("sdk"))
        with patch.object(sys,"stdout",io.StringIO()) as output:
            ns["main"]()
            self.assertEqual(output.getvalue().strip(),str(self.root))
        self.assertIn("qwen4-tokenizer-",read("node_reset.sh"))
    def test_wheel(self):
        resolver=read("vllm_launcher.sh").split("__NEXUS_NIGHTLY_WHL_RESOLVE__")[1].split("\n",1)[1]
        ns={"__name__":"offline"}
        exec(resolver,ns)
        page='<a href="vllm-1.0%2Fbad-cp38-abi3-manylinux_x86_64.whl">wheel</a>'
        self.assertEqual(ns["resolve_nightly_wheel"](page,arch="x86_64",py_ver=(3,11)),"")
    def test_pip(self):
        line = next(line for line in read("vllm_launcher.sh").splitlines() if "尝试正式版" in line)
        result = self.shell("""
__nexus_install_nightly_vllm() { return 1; }
__nexus_run_uv_pip() { return 1; }
python3() { printf '%s' "$*"; }
""" + line)
        self.assertIn("-m pip install -q -U vllm", result.stdout)
    def test_log(self):
        fn=runpy.run_path("assets/vllm_weight_progress.py")["resolve_log_path"]
        name="nexus_vllm_9000.log"
        old=self.home/name
        new=self.root/name
        old.touch()
        new.touch()
        with patch.dict(os.environ,{"NEXUS_VLLM_LOG_FILE":str(old),"NEXUS_RUN_DIR":str(self.root)}):
            self.assertEqual(fn(9000,new.stat()),new)
    def test_tag(self):
        src=read("gguf_installer.py")
        code="        safe_tag = re.sub" + src.split("safe_tag = re.sub",1)[1].split("install_root = base_root / safe_tag",1)[0]
        for tag in (".",".."):
            with self.assertRaises(ValueError):
                exec(textwrap.dedent(code),dict(re=re,tag=tag))
    def test_media(self):
        probe=read("vllm_launcher.sh").split("__NEXUS_VLLM_PARSER_PROBE__")[1].split("\n",1)[1]
        for supported in (True,False):
            args="--allowed-media-domains" if supported else ""
            reply=SimpleNamespace(stdout=args,stderr="")
            with patch.object(subprocess,"run",return_value=reply),patch.dict(os.environ,{},clear=True),patch.object(sys,"stdout",io.StringIO()) as out,patch.object(sys,"stderr",io.StringIO()):
                exec(probe,{})
                self.assertEqual(out.getvalue().strip(),"--allowed-media-domains inline-only.invalid" if supported else "")
        out_file=self.root/"parser.args"
        reply=SimpleNamespace(stdout="--allowed-media-domains",stderr="")
        with patch.object(subprocess,"run",return_value=reply),patch.dict(os.environ,{"NEXUS_VLLM_PARSER_OUT":str(out_file)},clear=True),patch.object(sys,"stdout",io.StringIO()) as out,patch.object(sys,"stderr",io.StringIO()):
            exec(probe,{})
            self.assertEqual(out.getvalue(),"")
            self.assertEqual(out_file.read_bytes(),b"--allowed-media-domains inline-only.invalid\n")
        sym_target=self.root/"victim.args"
        sym_target.write_bytes(b"untouched")
        sym_out=self.root/"parser_link.args"
        sym_out.symlink_to(sym_target)
        with patch.object(subprocess,"run",return_value=reply),patch.dict(os.environ,{"NEXUS_VLLM_PARSER_OUT":str(sym_out)},clear=True),patch.object(sys,"stdout",io.StringIO()),patch.object(sys,"stderr",io.StringIO()):
            exec(probe,{})
            self.assertEqual(sym_target.read_bytes(),b"untouched")
    def test_mirror(self):
        s=read("vllm_launcher.sh")
        s=s[s.index("NEXUS_HF_ENDPOINT="):s.index('_nh="')]
        p=self.shell(s.replace("{{HF_ENDPOINT}}","https://mirror.example.test").replace("{{HF_TOKEN}}","dummy")+'\ntest -z "$HF_TOKEN"\n')
        self.assertEqual(p.returncode,0)

if __name__=="__main__":
    unittest.main()
