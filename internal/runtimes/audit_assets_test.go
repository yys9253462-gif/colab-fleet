package runtimes

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

var (
	auditTrustCLIRe    = regexp.MustCompile(`--trust-remote-code\b`)
	auditTrustAssignRe = regexp.MustCompile(`(?i)\btrust_remote_code\s*=\s*(?:true|1)\b`)
	auditWildcardIPRe  = regexp.MustCompile(`\b0\.0\.0\.0\b`)
)

// checkAssetSecurityViolations 扫描单个脚本资产是否违反远端代码默认禁用与本地回环隔离基线。
// 全部内嵌脚本资产一律零豁免，严禁任何硬编码 --trust-remote-code 或环境变量回退覆写；
// 仅在控制面显式授权时由模板占位符 {{TRUST_REMOTE_CODE_FLAG}} 按需注入。
func checkAssetSecurityViolations(file, text string) []string {
	var hits []string
	for lineNo, line := range strings.Split(text, "\n") {
		if loc := auditTrustCLIRe.FindString(line); loc != "" {
			hits = append(hits, fmt.Sprintf("%s:%d 违反安全基线（禁用硬编码命令行参数 --trust-remote-code），命中片段: %q", file, lineNo+1, loc))
		}
		if loc := auditTrustAssignRe.FindString(line); loc != "" {
			hits = append(hits, fmt.Sprintf("%s:%d 违反安全基线（禁用硬编码 trust_remote_code=True/1），命中片段: %q", file, lineNo+1, loc))
		}
		if loc := auditWildcardIPRe.FindString(line); loc != "" {
			hits = append(hits, fmt.Sprintf("%s:%d 违反安全基线（禁用全网卡监听 0.0.0.0），命中片段: %q", file, lineNo+1, loc))
		}
	}
	if file == "vllm_launcher.sh" && strings.Contains(text, `export NEXUS_TRUST_REMOTE_CODE="${NEXUS_TRUST_REMOTE_CODE:-`) {
		hits = append(hits, fmt.Sprintf("%s 违反安全基线（禁止宿主机环境变量反向覆写 NEXUS_TRUST_REMOTE_CODE）", file))
	}
	return hits
}

func TestAuditRuntimeGuards(t *testing.T) {
	mm := mustReadAsset("multimodal_launcher.sh")
	vl := mustReadAsset("vllm_launcher.sh")
	hp := mustReadAsset("health_probe.sh")
	for name, ok := range map[string]bool{
		"宿主机探测":       !strings.Contains(mm, "NEXUS_SYS_TORCH_VER=$(python3"),
		"依赖通配符":       strings.Contains(mm, "set -f") && strings.Contains(vl, "set -f"),
		"远端代码策略严格锁定":  strings.Contains(vl, `export NEXUS_TRUST_REMOTE_CODE="{{TRUST_REMOTE_CODE}}"`) && !strings.Contains(vl, `${NEXUS_TRUST_REMOTE_CODE:-{{TRUST_REMOTE_CODE}}}`),
		"远端代码条件透传引擎":  strings.Contains(vl, `NEXUS_VLLM_TRUST_ARGS="{{TRUST_REMOTE_CODE_FLAG}}"`) && strings.Contains(vl, `${NEXUS_VLLM_TRUST_ARGS:-}`),
		"远端代码无硬编码赋值":  !auditTrustAssignRe.MatchString(vl),
		"夜间包无激进跨索引策略": !strings.Contains(vl, "unsafe-best-match"),
		"夜间包失败不标记":    !strings.Contains(vl, "\n    __nexus_install_nightly_vllm\n    NEXUS_NIGHTLY_DONE=1"),
		"下载前检查跳转":     !strings.Contains(vl, "r=u.urlopen(sys.argv[1]"),
		"视频参考图":       strings.Contains(mustReadAsset("multimodal_video_image.py"), "req.image_url"),
		"启动诊断":        strings.Contains(hp, "OOMKilled"),
		"探针祖先白名单与禁代理": strings.Contains(hp, "NEXUS_ANCESTORS") && strings.Contains(hp, "--noproxy '*'"),
		"启动路径":        strings.Contains(mustReadAsset("gguf_installer.py"), "shlex.quote"),
		"端口清理祖先白名单":   strings.Contains(mustReadAsset("port_cleanup.sh"), "NEXUS_ANCESTORS"),
	} {
		if !ok {
			t.Errorf("%s 约束未满足", name)
		}
	}
}

// TestAuditAllAssetsNoTrustRemoteCodeOrWildcardBind 全量扫描全部内嵌运行时脚本，杜绝远端代码硬编码开启与全网卡暴露。
func TestAuditAllAssetsNoTrustRemoteCodeOrWildcardBind(t *testing.T) {
	assets, err := AllAssets()
	if err != nil {
		t.Fatalf("读取内嵌运行时资产失败: %v", err)
	}
	if len(assets) == 0 {
		t.Fatal("内嵌运行时资产集合不能为空")
	}
	for file, raw := range assets {
		for _, msg := range checkAssetSecurityViolations(file, string(raw)) {
			t.Error(msg)
		}
	}

	// 反向自检：构造含违规片段的样本，确认审计扫描器能够真实报红而非伪绿。
	badSamples := map[string]string{
		"cli_flag.sh":    "python3 -m vllm.entrypoints.openai.api_server --trust-remote-code",
		"py_true.py":     "cfg = get_config(model_id, trust_remote_code=True)",
		"py_one.py":      "engine = AutoModel(model=mid, trust_remote_code = 1)",
		"bind_all.py":    `uvicorn.run(app, host="0.0.0.0", port=8090)`,
	}
	for name, sample := range badSamples {
		if got := checkAssetSecurityViolations(name, sample); len(got) == 0 {
			t.Errorf("反向自检失败：扫描器未检出违规样本 %s（%q）", name, sample)
		}
	}
}

// TestVLLMPreflightTrustRemoteCodeBehavior 实跑提取自 vllm_launcher.sh 的架构预检与策略锁定逻辑，验证宿主机环境变量无法反向覆写且显式开启时附加 --trust-remote-code。
func TestVLLMPreflightTrustRemoteCodeBehavior(t *testing.T) {
	defaultScript, err := RenderVLLMLauncher(VLLMParams{
		ModelID: "org/test-vllm",
		Port:    8000,
	})
	if err != nil {
		t.Fatalf("渲染默认 vLLM 脚本失败: %v", err)
	}
	if !strings.Contains(defaultScript, `export NEXUS_TRUST_REMOTE_CODE="0"`) || strings.Contains(defaultScript, `export NEXUS_TRUST_REMOTE_CODE="${NEXUS_TRUST_REMOTE_CODE:-`) || strings.Contains(defaultScript, "--trust-remote-code") {
		t.Fatal("默认渲染的 vLLM 脚本必须将 NEXUS_TRUST_REMOTE_CODE 严格锁定为 0 且零残留 --trust-remote-code")
	}
	enabledScript, err := RenderVLLMLauncher(VLLMParams{
		ModelID:         "org/test-vllm",
		Port:            8000,
		TrustRemoteCode: true,
	})
	if err != nil {
		t.Fatalf("渲染显式信任远端代码 vLLM 脚本失败: %v", err)
	}
	if !strings.Contains(enabledScript, `export NEXUS_TRUST_REMOTE_CODE="1"`) || !strings.Contains(enabledScript, `NEXUS_VLLM_TRUST_ARGS="--trust-remote-code"`) {
		t.Fatal("显式开启 TrustRemoteCode 时必须将 NEXUS_TRUST_REMOTE_CODE 锁定为 1 并注入 --trust-remote-code")
	}
	// 用真实 bash 验证：宿主机残留 NEXUS_TRUST_REMOTE_CODE=1 时，默认脚本仍锁定为 0 且不传 --trust-remote-code；开启脚本实际附加 --trust-remote-code。
	var bashBin string
	for _, cand := range []string{`C:\Program Files\Git\bin\bash.exe`, `C:\Program Files\Git\usr\bin\bash.exe`, "bash"} {
		if p, lErr := exec.LookPath(cand); lErr == nil {
			bashBin = p
			break
		}
	}
	if bashBin != "" {
		runAssign := func(script string, preEnv string) string {
			var lines []string
			for _, l := range strings.Split(script, "\n") {
				if strings.HasPrefix(l, "export NEXUS_TRUST_REMOTE_CODE=") || strings.HasPrefix(l, "NEXUS_VLLM_TRUST_ARGS=") {
					lines = append(lines, l)
				}
			}
			probe := "export NEXUS_TRUST_REMOTE_CODE=" + preEnv + "\n" + strings.Join(lines, "\n") + "\nprintf 'VAL=%s|ARGS=%s\\n' \"$NEXUS_TRUST_REMOTE_CODE\" \"$NEXUS_VLLM_TRUST_ARGS\"\n"
			c := exec.Command(bashBin, "-c", probe)
			out, rErr := c.CombinedOutput()
			if rErr != nil {
				t.Fatalf("bash 验证 NEXUS_TRUST_REMOTE_CODE 失败: %v\n%s", rErr, string(out))
			}
			return strings.TrimSpace(string(out))
		}
		if got := runAssign(defaultScript, "1"); got != "VAL=0|ARGS=" {
			t.Fatalf("宿主机预设 1 时默认脚本仍必须锁定为 0 且不传 --trust-remote-code，实际 %q", got)
		}
		if got := runAssign(enabledScript, "0"); got != "VAL=1|ARGS=--trust-remote-code" {
			t.Fatalf("控制面显式开启时必须锁定为 1 并附加 --trust-remote-code，实际 %q", got)
		}
	}

	py, err := exec.LookPath("python")
	if err != nil {
		t.Skip("缺少 Python")
	}
	check := `
import io, os, sys, types

script = sys.stdin.read()
marker = "<<'__NEXUS_VLLM_PREFLIGHT__'"
start = script.index(marker)
body = script[script.index("\n", start) + 1:script.index("__NEXUS_VLLM_PREFLIGHT__", start + len(marker))]

calls = []
def run_case(env_val, raise_trust_err=False):
    calls.clear()
    vllm_mod = types.ModuleType("vllm")
    me_mod = types.ModuleType("vllm.model_executor")
    models_mod = types.ModuleType("vllm.model_executor.models")
    reg_mod = types.ModuleType("vllm.model_executor.models.registry")
    tu_mod = types.ModuleType("vllm.transformers_utils")
    cfg_mod = types.ModuleType("vllm.transformers_utils.config")

    class FakeRegistry:
        @staticmethod
        def get_supported_archs():
            return ["LlamaForCausalLM"]

    def fake_get_config(model_id, trust_remote_code=False):
        calls.append((model_id, trust_remote_code))
        if raise_trust_err and not trust_remote_code:
            raise ValueError("Loading this repo requires trust_remote_code")
        return types.SimpleNamespace(architectures=["LlamaForCausalLM"])

    reg_mod.ModelRegistry = FakeRegistry
    cfg_mod.get_config = fake_get_config
    sys.modules["vllm"] = vllm_mod
    sys.modules["vllm.model_executor"] = me_mod
    sys.modules["vllm.model_executor.models"] = models_mod
    sys.modules["vllm.model_executor.models.registry"] = reg_mod
    sys.modules["vllm.transformers_utils"] = tu_mod
    sys.modules["vllm.transformers_utils.config"] = cfg_mod

    os.environ["NEXUS_CHECK_MODEL_ID"] = "org/test-vllm"
    os.environ.pop("NEXUS_PREFLIGHT_STRICT", None)
    if env_val is None:
        os.environ.pop("NEXUS_TRUST_REMOTE_CODE", None)
    else:
        os.environ["NEXUS_TRUST_REMOTE_CODE"] = env_val

    buf = io.StringIO()
    old_stdout = sys.stdout
    sys.stdout = buf
    rc = 0
    try:
        exec(compile(body, "vllm_preflight.py", "exec"), {})
    except SystemExit as ex:
        rc = ex.code if isinstance(ex.code, int) else 0
    finally:
        sys.stdout = old_stdout
    return rc, list(calls), buf.getvalue()

# 1. 未设置环境变量时必须以 trust_remote_code=False 调用预检
rc, c, _ = run_case(None)
assert rc == 0 and c == [("org/test-vllm", False)], f"默认场景异常: rc={rc} calls={c}"

# 2. 显式设置为 0 / false 时保持 False
rc, c, _ = run_case("0")
assert rc == 0 and c == [("org/test-vllm", False)], f"显式 0 场景异常: rc={rc} calls={c}"
rc, c, _ = run_case("false")
assert rc == 0 and c == [("org/test-vllm", False)], f"显式 false 场景异常: rc={rc} calls={c}"

# 3. 显式设置为 1 / true 时按开关放行 True
rc, c, _ = run_case("1")
assert rc == 0 and c == [("org/test-vllm", True)], f"显式 1 场景异常: rc={rc} calls={c}"
rc, c, _ = run_case("true")
assert rc == 0 and c == [("org/test-vllm", True)], f"显式 true 场景异常: rc={rc} calls={c}"

# 4. 仓库要求远端代码但默认禁用时，安全输出中文提示并退出 0，绝不执行远端代码
rc, c, out = run_case(None, raise_trust_err=True)
assert rc == 0 and c == [("org/test-vllm", False)] and "默认禁用" in out, f"拦截提示异常: rc={rc} calls={c} out={out!r}"
print("VLLM_PREFLIGHT_TRUST_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", check)
	cmd.Stdin = strings.NewReader(defaultScript)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "VLLM_PREFLIGHT_TRUST_OK") {
		t.Fatalf("vLLM 预检远端代码开关实测失败: err=%v\n%s", err, string(out))
	}
}

// TestTranscriptionServerIsolationUploadLimitAndSenseVoiceHub 实跑验证语音转写服务端本机回环绑定、锁外分块限额（HTTP 413）与 SenseVoice 下载源/缺包诊断。
func TestTranscriptionServerIsolationUploadLimitAndSenseVoiceHub(t *testing.T) {
	py, err := exec.LookPath("python")
	if err != nil {
		t.Skip("缺少 Python")
	}
	check := `
import io, os, sys, threading, types

src = sys.stdin.buffer.read().decode("utf-8")
scope = {"__name__": "test_asr"}
exec(compile(src, "transcription_server.py", "exec"), scope)

class FakeHTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code
        self.detail = detail
        super().__init__(detail)

# 1. MAX_UPLOAD_MB 解析默认 32 MiB，支持自定义正整数，非法/非正数安全回退 32 MiB
resolve_max = scope["resolve_max_upload_bytes"]
assert resolve_max({}) == 32 * 1024 * 1024
assert resolve_max({"MAX_UPLOAD_MB": "64"}) == 64 * 1024 * 1024
assert resolve_max({"MAX_UPLOAD_MB": "0"}) == 32 * 1024 * 1024
assert resolve_max({"MAX_UPLOAD_MB": "-8"}) == 32 * 1024 * 1024
assert resolve_max({"MAX_UPLOAD_MB": "bad"}) == 32 * 1024 * 1024

# 2. 分块读取限额：恰好等于上限放行；超出 1 字节立即报 HTTP 413 中文提示；超大流提前终止不读爆内存
read_limited = scope["read_upload_limited"]
assert read_limited(io.BytesIO(b"a" * 1024), max_bytes=1024, chunk_size=256, exc_cls=FakeHTTPException) == b"a" * 1024

class CountingStream:
    def __init__(self, total):
        self.remaining = total
        self.read_bytes = 0
    def read(self, n=-1):
        if self.remaining <= 0:
            return b""
        take = self.remaining if (n is None or n < 0) else min(self.remaining, n)
        self.remaining -= take
        self.read_bytes += take
        return b"x" * take

big = CountingStream(50 * 1024 * 1024)
try:
    read_limited(big, max_bytes=4096, chunk_size=1024, exc_cls=FakeHTTPException)
    raise AssertionError("超限音频未被拦截")
except FakeHTTPException as exc:
    assert exc.status_code == 413 and "超过上限" in exc.detail, f"异常状态或文案不符: {exc.status_code} {exc.detail}"
assert big.read_bytes <= 4097, f"超限流未及时截断，实际读取 {big.read_bytes} 字节"

# 3. 上传读取位于全局推理锁 guard 之外：即使推理锁已被持有，超限请求立即 413 返回绝不阻塞
guard = threading.Lock()
guard.acquire()
try:
    over = CountingStream(8192)
    try:
        scope["transcribe_upload"](
            over, "json", "openai/whisper-large-v3-turbo", True,
            None, None, guard, max_upload_bytes=1024,
            decode_fn=lambda raw: raw, exc_cls=FakeHTTPException,
        )
        raise AssertionError("持锁期间超限请求未被拦截")
    except FakeHTTPException as exc:
        assert exc.status_code == 413
finally:
    guard.release()

# 4. 正常请求在锁外完成读取与解码，仅在模型推理期持有 guard
observed = {}
class TrackedStream:
    def __init__(self, data):
        self._bio = io.BytesIO(data)
    def read(self, n=-1):
        observed["read_locked"] = guard.locked()
        return self._bio.read(n)

def fake_decode(raw):
    observed["decode_locked"] = guard.locked()
    return [0.0] * 16000

def fake_whisper_engine(payload, return_timestamps=False):
    observed["engine_locked"] = guard.locked()
    return {"text": " 你好世界 ", "chunks": []}

txt, dur, chunks = scope["transcribe_upload"](
    TrackedStream(b"ok"), "json", "openai/whisper-large-v3-turbo", True,
    fake_whisper_engine, None, guard, max_upload_bytes=1024,
    decode_fn=fake_decode, exc_cls=FakeHTTPException,
)
assert txt == "你好世界" and dur == 1.0
assert observed == {"read_locked": False, "decode_locked": False, "engine_locked": True}, f"锁范围异常: {observed}"

# 5. SenseVoice 下载源默认 hf，可经 NEXUS_FUNASR_HUB 切 ms，且强制 trust_remote_code=False
assert scope["resolve_sensevoice_hub"]({}) == "hf"
assert scope["resolve_sensevoice_hub"]({"NEXUS_FUNASR_HUB": "ms"}) == "ms"
assert scope["resolve_sensevoice_hub"]({"NEXUS_FUNASR_HUB": "modelscope"}) == "ms"
assert scope["resolve_sensevoice_hub"]({"NEXUS_FUNASR_HUB": "huggingface"}) == "hf"

auto_calls = []
funasr_mod = types.ModuleType("funasr")
funasr_utils = types.ModuleType("funasr.utils")
funasr_pp = types.ModuleType("funasr.utils.postprocess_utils")
funasr_pp.rich_transcription_postprocess = lambda s: s.strip()

def fake_auto_model(**kw):
    auto_calls.append(kw)
    return object()

funasr_mod.AutoModel = fake_auto_model
sys.modules["funasr"] = funasr_mod
sys.modules["funasr.utils"] = funasr_utils
sys.modules["funasr.utils.postprocess_utils"] = funasr_pp

scope["load_asr_engine"]("FunAudioLLM/SenseVoiceSmall", False, False, env={})
scope["load_asr_engine"]("FunAudioLLM/SenseVoiceSmall", False, True, env={"NEXUS_FUNASR_HUB": "ms"})
assert auto_calls[0] == {"model": "FunAudioLLM/SenseVoiceSmall", "hub": "hf", "trust_remote_code": False, "device": "cpu"}, auto_calls[0]
assert auto_calls[1] == {"model": "FunAudioLLM/SenseVoiceSmall", "hub": "ms", "trust_remote_code": False, "device": "cuda:0"}, auto_calls[1]

# 6. SenseVoice 缺包时输出清晰中文启动诊断日志
def missing_modelscope(**kw):
    err = ModuleNotFoundError("No module named 'modelscope'")
    err.name = "modelscope"
    raise err

funasr_mod.AutoModel = missing_modelscope
err_buf = io.StringIO()
old_stderr = sys.stderr
sys.stderr = err_buf
try:
    scope["load_asr_engine"]("FunAudioLLM/SenseVoiceSmall", False, False, env={"NEXUS_FUNASR_HUB": "ms"})
    raise AssertionError("缺包场景未抛出异常")
except RuntimeError as exc:
    assert "modelscope" in str(exc) and "启动失败" in str(exc)
finally:
    sys.stderr = old_stderr
assert "modelscope" in err_buf.getvalue() and "pip install" in err_buf.getvalue(), err_buf.getvalue()

# 7. serve() 严格调用 uvicorn.run(..., host="127.0.0.1", port=...)
uv_calls = []
fake_torch = types.ModuleType("torch")
fake_torch.cuda = types.SimpleNamespace(is_available=lambda: False)
fake_torch.float16 = "fp16"
fake_torch.float32 = "fp32"
fake_uvicorn = types.ModuleType("uvicorn")
fake_uvicorn.run = lambda app, **kw: uv_calls.append(kw)
fake_fastapi = types.ModuleType("fastapi")
class FakeApp:
    def get(self, path): return lambda fn: fn
    def post(self, path): return lambda fn: fn
fake_fastapi.FastAPI = FakeApp
fake_fastapi.File = lambda *a, **kw: None
fake_fastapi.Form = lambda *a, **kw: None
fake_fastapi.UploadFile = object
fake_fastapi.HTTPException = FakeHTTPException
fake_responses = types.ModuleType("fastapi.responses")
fake_responses.PlainTextResponse = lambda text, **kw: text
fake_transformers = types.ModuleType("transformers")
fake_transformers.pipeline = lambda *a, **kw: (lambda payload, **pkw: {"text": "ok"})

sys.modules["torch"] = fake_torch
sys.modules["uvicorn"] = fake_uvicorn
sys.modules["fastapi"] = fake_fastapi
sys.modules["fastapi.responses"] = fake_responses
sys.modules["transformers"] = fake_transformers

os.environ["MODEL_ID"] = "openai/whisper-large-v3-turbo"
os.environ["NEXUS_ASR"] = "whisper"
os.environ["PORT"] = "8090"
scope["serve"]()
assert uv_calls == [{"host": "127.0.0.1", "port": 8090}], f"uvicorn 监听绑定不符合 127.0.0.1 基线: {uv_calls}"
print("TRANSCRIPTION_SERVER_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", check)
	cmd.Stdin = strings.NewReader(TranscriptionServer())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "TRANSCRIPTION_SERVER_OK") {
		t.Fatalf("语音转写服务安全隔离与限额实测失败: err=%v\n%s", err, string(out))
	}
}

// TestPortCleanupExcludesSelfAndAncestorsBehavior 用真实 bash + 桩命令实跑 port_cleanup.sh，验证绝不误杀自身、祖先及无关进程。
func TestPortCleanupExcludesSelfAndAncestorsBehavior(t *testing.T) {
	bashBin := ""
	for _, cand := range []string{`C:\Program Files\Git\bin\bash.exe`, `C:\Program Files\Git\usr\bin\bash.exe`, "bash"} {
		if p, err := exec.LookPath(cand); err == nil {
			bashBin = p
			break
		}
	}
	if bashBin == "" {
		t.Skip("本机未找到 bash 可执行文件，跳过端口清理脚本实跑测试")
	}

	script, err := RenderPortCleanup(8090)
	if err != nil {
		t.Fatalf("渲染端口清理脚本失败: %v", err)
	}
	// 先做语法校验
	synCmd := exec.Command(bashBin, "-n")
	synCmd.Stdin = strings.NewReader(script)
	if out, sErr := synCmd.CombinedOutput(); sErr != nil {
		t.Fatalf("port_cleanup.sh 未通过 bash -n 语法校验: %v\n%s", sErr, string(out))
	}

	tmpDir := t.TempDir()
	// 子用例 1：自身、父进程、祖父进程命令行全部命中目标端口 8090，同时存在陈旧目标 55555 及其子进程 55556、父进程兄弟 90099 与其他端口 77777。
	// 使用 bash 函数覆盖 kill（bash 内建命令）与 ps/ss/fuser/sleep，确保真实执行 port_cleanup.sh 全部分支。
	runScenario := func(name, psEfExtra string) (string, string) {
		killLog := filepath.Join(tmpDir, name+"_kill.log")
		selfPidLog := filepath.Join(tmpDir, name+"_self.pid")
		killLogPOSIX := killLog
		selfPidPOSIX := selfPidLog
		if runtime.GOOS == "windows" {
			toPOSIX := func(p string) string {
				s := strings.ReplaceAll(p, `\`, `/`)
				if len(s) >= 2 && s[1] == ':' {
					return "/" + strings.ToLower(s[:1]) + s[2:]
				}
				return s
			}
			killLogPOSIX = toPOSIX(killLog)
			selfPidPOSIX = toPOSIX(selfPidLog)
		}
		harness := `set -e
set -f
TEST_SELF_PID=$$
printf '%s' "$TEST_SELF_PID" > "` + selfPidPOSIX + `"
TEST_KILL_LOG="` + killLogPOSIX + `"
: > "$TEST_KILL_LOG"
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ] && [ "$3" = "-p" ]; then
    case "$4" in
      "$TEST_SELF_PID") echo "90001" ;;
      90001) echo "90002" ;;
      90002) echo "1" ;;
      *) echo "1" ;;
    esac
    return 0
  fi
  if [ "$1" = "-ef" ]; then
    echo "root ${TEST_SELF_PID} 90001 0 00:00 ? 00:00:00 bash -c nexus_vllm_runner_8090.sh"
    echo "root 90001 90002 0 00:00 ? 00:00:00 sshd uvicorn --port 8090"
    echo "root 90002 1 0 00:00 ? 00:00:00 bash vllm.entrypoints --port 8090"
    echo "root 77777 1 0 00:00 ? 00:00:00 python3 -m uvicorn app:app --port 8091"
` + psEfExtra + `
    return 0
  fi
  if [ "$1" = "-eo" ] && [ "$2" = "pid=,ppid=" ]; then
    echo "55556 55555"
    echo "90099 90001"
    echo "${TEST_SELF_PID} 90001"
    return 0
  fi
  return 0
}
kill() {
  printf '%s\n' "$*" >> "$TEST_KILL_LOG"
  return 0
}
fuser() { return 0; }
ss() { return 0; }
sleep() { return 0; }
` + script
		runCmd := exec.Command(bashBin, "-c", harness)
		out, rErr := runCmd.CombinedOutput()
		if rErr != nil {
			t.Fatalf("子用例 %s 执行 port_cleanup.sh 失败: %v\n%s", name, rErr, string(out))
		}
		if !strings.Contains(string(out), PortGuardDoneMarker) {
			t.Fatalf("子用例 %s 未输出端口守卫完成标记，实际输出: %s", name, string(out))
		}
		rawKill, lErr := os.ReadFile(killLog)
		if lErr != nil {
			t.Fatalf("子用例 %s 读取 kill 记录失败: %v", name, lErr)
		}
		rawSelf, sErr := os.ReadFile(selfPidLog)
		if sErr != nil {
			t.Fatalf("子用例 %s 读取自身 PID 失败: %v", name, sErr)
		}
		return string(rawKill), strings.TrimSpace(string(rawSelf))
	}

	// 场景 A：混合命中自身/祖先与真实旧进程 55555，必须精准杀 55555 与其子进程 55556，绝不误杀自身/祖先/兄弟/他口。
	killLogA, selfPIDA := runScenario("mixed", `    echo "root 55555 1 0 00:00 ? 00:00:00 python3 -m uvicorn app:app --port 8090"`)
	if !strings.Contains(killLogA, "-TERM") || !strings.Contains(killLogA, "-KILL") || !strings.Contains(killLogA, "55555") || !strings.Contains(killLogA, "55556") {
		t.Fatalf("预期终止目标端口旧进程 55555 及其子进程 55556，实际 kill 记录:\n%s", killLogA)
	}
	for _, forbidden := range []string{selfPIDA, "90001", "90002", "90099", "77777"} {
		if forbidden != "" && strings.Contains(" "+strings.ReplaceAll(killLogA, "\n", " ")+" ", " "+forbidden+" ") {
			t.Errorf("端口清理误杀受保护进程 %s，实际 kill 记录:\n%s", forbidden, killLogA)
		}
	}

	// 场景 B：仅自身与祖先命中目标端口关键字时，绝不触发任何 kill 调用。
	killLogB, _ := runScenario("ancestors_only", "")
	if strings.TrimSpace(killLogB) != "" {
		t.Errorf("仅自身及祖先进程命中时不应执行任何 kill，实际 kill 记录:\n%s", killLogB)
	}
}

func TestAuditVoicePathAndCache(t *testing.T) {
	py, err := exec.LookPath("python")
	if err != nil {
		t.Skip("缺少 Python")
	}
	cmd := exec.Command(py, "-I", "-c", `
import sys,ast,tempfile,os,base64
from pathlib import Path
from types import SimpleNamespace
from typing import Optional
_AudReq=object
class HTTPException(Exception):
 def __init__(self,status_code,detail): self.status_code=status_code
fns=[n for n in ast.parse(sys.stdin.buffer.read().decode('utf-8')).body if getattr(n,"name",None) in ("_trained_dir","_reference_wav_path")]
exec(compile(ast.Module(body=fns,type_ignores=[]),"audio","exec"))
with tempfile.TemporaryDirectory() as td:
 tempfile.tempdir=td
 VOICE_LORA_DIR=td
 try:_trained_dir("invalid","model.safetensors")
 except HTTPException as ex:assert ex.status_code==422
 else:raise AssertionError
 for n in range(40):
  raw=b"RIFF"+b"0000WAVE"+bytes([n])*36
  _reference_wav_path(SimpleNamespace(reference_audio_b64=base64.b64encode(raw)))
 assert len(list(Path(td,"nexus_voice_refs").glob("*.wav")))<=32
`)
	cmd.Env = append(os.Environ(), "PYTHONUTF8=1")
	cmd.Stdin = strings.NewReader(mustReadAsset("multimodal_voices.py"))
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("语音边界未通过 %s", b)
	}
}

func TestAuditSubtitleTimecodes(t *testing.T) {
	py, e := exec.LookPath("python")
	if e != nil {
		t.Skip("缺少 Python")
	}
	cmd := exec.Command(py, "-I", "-c", `import sys
scope={"__name__":"test"}
exec(sys.stdin.buffer.read().decode('utf-8'),scope)
f=scope["subtitle"]
assert f("你好", 1.25, [],False)=="1\n00:00:00,000 --> 00:00:01,250\n你好\n\n"
assert f("你好", 1.25,[{"timestamp":[0.25,None],"text":"你好"}],True)=="WEBVTT\n\n00:00:00.250 --> 00:00:01.250\n你好\n\n"
`)
	cmd.Stdin = strings.NewReader(TranscriptionServer())
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("字幕校验失败 %s", b)
	}
}

func TestAuditPinnedDiffusers(t *testing.T) {
	s := mustReadAsset("multimodal_launcher.sh")
	pin := regexp.MustCompile(`diffusers\.git@[0-9a-f]{40}`)
	if !pin.MatchString(s) || strings.Contains(s, "diffusers.git\"") {
		t.Error("按需升级依赖没有固定来源版本")
	}
}
