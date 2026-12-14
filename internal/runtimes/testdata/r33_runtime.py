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
    return data

def function(name, fn):
    node=next(n for n in ast.parse(read(name)).body if getattr(n,"name",None)==fn)
    scope=dict(Path=Path,os=os,base64=base64,tempfile=tempfile,HTTPException=lambda **kw:ValueError())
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
    def shell(self,script,**env):
        return subprocess.run(["bash","--noprofile","--norc","-s"],input=script,cwd=self.root,text=True,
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
        self.assertNotEqual(self.probe("mktemp(){ return 1; }\n").returncode,0)
    def test_paths(self):
        for name in ("vllm_launcher","llama_launcher","multimodal_launcher","node_reset","port_cleanup"):
            with self.subTest(name=name):
                code=read(name+".sh")
                code=code[code.index('_nh="'):].split("export NEXUS_RUN_DIR")[0].split("NEXUS_SELF=")[0]
                p=self.shell("set -e\n"+code+"\n",NEXUS_RUN_DIR=str(self.link)+"/")
                self.assertNotEqual(p.returncode,0)
        for name,fn in [("multimodal_core","_default_voice_lora_dir"),("voice_train_core","_default_lora_cache")]:
            with self.subTest(name=name):
                self.assertNotIn(str(self.link),str(function(name+".py",fn)({"HOME":str(self.link)+"/"},uid=22)))
        self.assertNotIn("islink(home)",read("transcription_server.py"))
    def test_voice(self):
        fn=function("multimodal_voices.py","_reference_wav_path")
        req=SimpleNamespace(reference_audio_b64=base64.b64encode(b"RIFF0000WAVE"+b"x"*40))
        with patch.dict(os.environ,{"NEXUS_RUN_DIR":str(self.home)}), patch.object(tempfile,"tempdir",str(self.root)):
            d=self.home/"voice_refs"
            self.assertEqual(Path(fn(req)).parent,d)
            d.chmod(0o777)
            with self.assertRaises(ValueError):fn(req)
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
        code=read("gguf_installer.py").split("base_root = install_root")[1].split("install_root = base_root")[0]
        for tag in (".",".."):
            with self.assertRaises(ValueError):
                exec(textwrap.dedent(code),dict(re=re,tag=tag))
    def test_media(self):
        self.assertIn("--allowed-media-domains",read("vllm_launcher.sh"))
    def test_mirror(self):
        s=read("vllm_launcher.sh")
        s=s[s.index("NEXUS_HF_ENDPOINT="):s.index('_nh="')]
        p=self.shell(s.replace("{{HF_ENDPOINT}}","https://mirror.example.test").replace("{{HF_TOKEN}}","dummy")+'\ntest -z "$HF_TOKEN"\n')
        self.assertEqual(p.returncode,0)

if __name__=="__main__":
    unittest.main()
