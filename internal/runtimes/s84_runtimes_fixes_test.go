package runtimes

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestS84OPT1_AllAssetsLineLimitPureLFNoBOM 守卫全部内嵌脚本资产均严格 <= 500 行、纯 LF 且无 UTF-8 BOM。
func TestS84OPT1_AllAssetsLineLimitPureLFNoBOM(t *testing.T) {
	assets, err := AllAssets()
	if err != nil {
		t.Fatalf("读取内嵌资产失败: %v", err)
	}
	if len(assets) < 35 {
		t.Fatalf("预期至少 35 份内嵌资产，实际 %d 份", len(assets))
	}
	for name, raw := range assets {
		if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
			t.Errorf("内嵌资产 %s 不得包含 UTF-8 BOM", name)
		}
		if bytes.Contains(raw, []byte("\r")) {
			t.Errorf("内嵌资产 %s 含非法 CR 回车字节，必须为纯 LF", name)
		}
		trimmed := bytes.TrimSuffix(raw, []byte("\n"))
		lines := 0
		if len(trimmed) > 0 {
			lines = bytes.Count(trimmed, []byte("\n")) + 1
		}
		if lines > 500 {
			t.Errorf("内嵌资产 %s 行数 %d 超出 500 行硬上限", name, lines)
		}
	}
}

// TestS84P1_4_MultiShardGGUFTotalBytesGuard 验证多分片 GGUF 总字节累计（Shell 侧 + Python 侧），
// 确保四道显存防爆守卫不再因仅取首分片字节而被击穿。
func TestS84P1_4_MultiShardGGUFTotalBytesGuard(t *testing.T) {
	py := requirePythonForTest(t)
	tmp := t.TempDir()

	// 构造 3 片 1 MiB 模拟分片（总计 3 MiB），校验 gguf_extras.calc_main_weight_bytes 累加全分片而非首分片
	shardNames := []string{
		"Flagship-Q4_K_M-00001-of-00003.gguf",
		"Flagship-Q4_K_M-00002-of-00003.gguf",
		"Flagship-Q4_K_M-00003-of-00003.gguf",
	}
	oneMiB := bytes.Repeat([]byte("A"), 1024*1024)
	for _, fn := range shardNames {
		if err := os.WriteFile(filepath.Join(tmp, fn), oneMiB, 0o600); err != nil {
			t.Fatalf("写入分片夹具失败: %v", err)
		}
	}

	pyCode := `
import json, sys
src = sys.stdin.read()
scope = {}
exec(compile(src, "gguf_extras.py", "exec"), scope)
tot = scope["calc_main_weight_bytes"](sys.argv[1], json.loads(sys.argv[2]))
assert tot == 3 * 1024 * 1024, f"expected 3 MiB, got {tot}"
print("PY_SHARD_OK", tot)
`
	cmd := exec.Command(py, "-c", pyCode, tmp, `["Flagship-Q4_K_M-00001-of-00003.gguf","Flagship-Q4_K_M-00002-of-00003.gguf","Flagship-Q4_K_M-00003-of-00003.gguf"]`)
	cmd.Stdin = strings.NewReader(mustReadAsset("gguf_extras.py"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("calc_main_weight_bytes 验证失败: %v\n%s", err, string(out))
	}

	// 若本机有 bash，真跑 gguf_vram_guard.sh 中的 _nexus_gguf_total_weight_bytes 验证全分片累计与大卡双槽防爆拦截
	bashBin := findBashForR29Test(t)
	guardSrc := mustReadAsset("gguf_vram_guard.sh")
	entryPath := filepath.ToSlash(filepath.Join(tmp, shardNames[0]))
	shProbe := `set -e
` + extractBashFn(t, guardSrc, "_nexus_gguf_total_weight_bytes") + `
got="$(_nexus_gguf_total_weight_bytes "$1")"
if [ "$got" != "$2" ]; then
  echo "MISMATCH got=$got want=$2" >&2
  exit 1
fi
echo "SH_SHARD_OK=$got"
`
	shCmd := exec.Command(bashBin, "-c", shProbe, "probe", entryPath, "3145728")
	if out, err := shCmd.CombinedOutput(); err != nil {
		t.Fatalf("bash 实跑 _nexus_gguf_total_weight_bytes 失败: %v\n%s", err, string(out))
	}

	// 验证 RenderLlamaLauncher 渲染的完整脚本内含多分片累计函数、权重字节文件与兼容 q8_0/q4_0
	rendered, err := RenderLlamaLauncher(LlamaParams{
		ModelID:     "unsloth/gpt-oss-120b-GGUF",
		QuantTag:    "Q4_K_M",
		KVCacheType: "q8_0/q4_0",
		Port:        8000,
	})
	if err != nil {
		t.Fatalf("渲染多分片 llama 启动器失败: %v", err)
	}
	for _, needle := range []string{"_nexus_gguf_total_weight_bytes", "NEXUS_GGUF_WEIGHT_BYTES_FILE", "calc_main_weight_bytes"} {
		if !strings.Contains(rendered, needle) {
			t.Errorf("渲染后的 llama 启动脚本缺少 %q", needle)
		}
	}
}

func extractBashFn(t *testing.T, src, fnName string) string {
	t.Helper()
	idx := strings.Index(src, fnName+"()")
	if idx < 0 {
		t.Fatalf("未找到 Shell 函数 %s", fnName)
	}
	end := strings.Index(src[idx:], "\n  }\n")
	if end < 0 {
		t.Fatalf("未找到 Shell 函数 %s 结束符", fnName)
	}
	return src[idx : idx+end+4]
}

// TestS84P1_5_MultimodalPackagesACEStepXLTurboAndKokoro 覆盖 P1-5：
// 1）acestep15_xl_turbo 不回落默认分支，不抢装 transformers/accelerate；
// 2）kokoro 移出首轮 INSTALL_PKGS 并在 __NEXUS_MM_PKG_CHK__ 跳过，改由 AUDIO_ENV_SETUP 先装 CUDA torch 再装 kokoro 与 en_core_web_sm。
func TestS84P1_5_MultimodalPackagesACEStepXLTurboAndKokoro(t *testing.T) {
	acePkgs := defaultMultimodalPackages("audio", "acestep15_xl_turbo", "ACE-Music/acestep-v15-xl-turbo")
	for _, bad := range []string{"transformers", "accelerate"} {
		for _, p := range acePkgs {
			if p == bad {
				t.Fatalf("acestep15_xl_turbo 首轮默认依赖不得包含 %q，实际 %v", bad, acePkgs)
			}
		}
	}
	kokoroPkgs := defaultMultimodalPackages("audio", "kokoro", "hexgrad/Kokoro-82M")
	for _, p := range kokoroPkgs {
		if p == "kokoro" {
			t.Fatalf("kokoro 首轮默认依赖不得提前拉入 kokoro（防先于 CUDA torch 抢装），实际 %v", kokoroPkgs)
		}
	}
	script, err := RenderMultimodalLauncher(MultimodalParams{
		Modality: "audio",
		ModelID:  "hexgrad/Kokoro-82M",
		Packages: []string{"kokoro", "soundfile"},
		Port:     8090,
	})
	if err != nil {
		t.Fatalf("渲染 Kokoro 启动脚本失败: %v", err)
	}
	idxTorch := strings.Index(script, `_nexus_ensure_isolated_cuda_torch "torch"`)
	idxEnCore := strings.Index(script, `import en_core_web_sm`)
	if idxTorch < 0 || idxEnCore < 0 || idxEnCore < idxTorch {
		t.Fatalf("Kokoro 必须在安装 CUDA torch 之后再预装 en_core_web_sm（idxTorch=%d idxEnCore=%d）", idxTorch, idxEnCore)
	}
	if !strings.Contains(script, `os.environ.get("NEXUS_MM_ENV_PROFILE") == "kokoro" and pkg_name == "kokoro"`) {
		t.Fatal("首轮依赖检查必须跳过严隔离 kokoro，防止自定义传包抢装默认 PyTorch")
	}
}

// TestS84P1_6_L4PartialResidencyMinAndTextEncoderAccounting 覆盖 P1-6：
// 实跑 multimodal_l4_opts.py 验证阈值使用 min 而非 max，且计入最大文本编码器体积。
func TestS84P1_6_L4PartialResidencyMinAndTextEncoderAccounting(t *testing.T) {
	py := requirePythonForTest(t)
	testPy := `
import sys, types, typing
src = sys.stdin.read()

class FakeParam:
    def __init__(self, nbytes):
        self._n = nbytes
    def numel(self): return self._n
    def element_size(self): return 1

class FakeMod:
    def __init__(self, gb):
        self._bytes = int(gb * (1024 ** 3))
        self.dev = "cpu"
    def parameters(self):
        return [FakeParam(self._bytes)]
    def to(self, dev):
        self.dev = dev
        return self

class FakePipe:
    def __init__(self, dit_gb, vae_gb, te_gb):
        self.transformer = FakeMod(dit_gb)
        self.vae = FakeMod(vae_gb)
        self.text_encoder = FakeMod(te_gb)

fake_acc = types.ModuleType("accelerate")
fake_acc.cpu_offload = lambda mod, execution_device=None: setattr(mod, "offloaded", True)
sys.modules["accelerate"] = fake_acc

fake_torch = types.SimpleNamespace(
    cuda=types.SimpleNamespace(is_available=lambda: True),
    device=lambda s: s,
)

scope = {
    "os": __import__("os"),
    "re": __import__("re"),
    "json": __import__("json"),
    "Path": __import__("pathlib").Path,
    "Any": typing.Any, "Dict": typing.Dict, "List": typing.List, "Optional": typing.Optional, "Tuple": typing.Tuple,
    "MODEL_ID": "test/img", "PIPELINE_KIND_HINT": "",
    "L4_ENCODER_OFFLOAD": "on",
    "L4_SAGE_ATTENTION": "off", "L4_FAST_FP8_MATMUL": "off", "L4_TORCH_COMPILE": "off",
    "L4_TEACACHE": "off", "L4_VAE_TILING": "off", "L4_PROMPT_UPSAMPLER": "off",
    "L4_QUANT_TAG": "", "L4_FIXED_SIGMAS_RAW": "", "L4_LORA_REPO": "", "L4_LORA_WEIGHT_NAME": "",
    "_release_gpu_memory": lambda: None,
}
exec(compile(src, "multimodal_l4_opts.py", "exec"), scope)
fn = scope["_apply_l4_fast_partial_residency"]

# 1. 原先 max(14.5, 18.0-6.0)=14.5 会误放行 dit=14.0（仅剩 4 GiB 必爆），现 min 拦截返回 False
assert fn(FakePipe(13.7, 0.3, 4.0), 18.0, fake_torch) is False, "free=18, dit=14 必须拒绝常驻"
# 2. 文本编码器 9 GiB + 2.5 = 11.5 GiB，22 - 11.5 = 10.5 < dit=12.0，必须拒绝常驻
assert fn(FakePipe(11.7, 0.3, 9.0), 22.0, fake_torch) is False, "未留足文本编码器显存必须拒绝常驻"
# 3. 显存充裕（free=22, dit=10, te=6 -> safe_cap=min(14.5, 22-8.5)=13.5 >= 10）应放行常驻
p_ok = FakePipe(9.7, 0.3, 6.0)
assert fn(p_ok, 22.0, fake_torch) is True and p_ok.transformer.dev == "cuda", "显存充裕场景应启用部分常驻"
print("L4_PARTIAL_OK")
`
	cmd := exec.Command(py, "-c", testPy)
	cmd.Stdin = strings.NewReader(mustReadAsset("multimodal_l4_opts.py"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("L4 部分常驻显存阈值验证失败: %v\n%s", err, string(out))
	}
}

// TestS84P1_7_P1_8_P2_4_P2_5_CleanupReclaimAndLoRARetry 覆盖 P1-7、P1-8、P2-4、P2-5：
// 1）ComfyUI PID 文件与 PR_SET_PDEATHSIG、port_cleanup.sh/node_reset.sh 白名单与辅助登记清理；
// 2）disk_reclaim.sh 忽略 original/* 冗余文件并保护活跃 nexus_gguf_lora_*.txt；
// 3）gguf_extras.download_safe_lora 复用重试包装器抵抗 429/Xet。
func TestS84P1_7_P1_8_P2_4_P2_5_CleanupReclaimAndLoRARetry(t *testing.T) {
	py := requirePythonForTest(t)

	// 1. P1-7 & P1-8 静态与脚本契约核验
	comfySrc := mustReadAsset("multimodal_comfyui.py")
	for _, needle := range []string{"_comfy_pdeathsig_preexec", "prctl", "nexus_comfy_{SERVER_PORT}.pid"} {
		if !strings.Contains(comfySrc, needle) {
			t.Errorf("multimodal_comfyui.py 缺少 %q", needle)
		}
	}
	portClean, err := RenderPortCleanup(8188)
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"NEXUS_CLEAN_PORT=8188",
		"nexus_comfy_${NEXUS_CLEAN_PORT}.pid",
		"comfy_paths_",
		"nexus_gguf_lora_${NEXUS_CLEAN_PORT}.txt",
		"nexus_gguf_draft_${NEXUS_CLEAN_PORT}.txt",
		"nexus_gguf_mmproj_${NEXUS_CLEAN_PORT}.txt",
		"nexus_vllm_spec_${NEXUS_CLEAN_PORT}.json",
		"comfy_out_${NEXUS_CLEAN_PORT}",
		"comfy_tmp_${NEXUS_CLEAN_PORT}",
	} {
		if !strings.Contains(portClean, needle) {
			t.Errorf("port_cleanup.sh 缺少清理锚点 %q", needle)
		}
	}
	resetScript := RenderNodeReset(false, false)
	for _, needle := range []string{"nexus_comfy_*.pid", "comfy_paths_[0-9]+[.]yaml", "nexus_gguf_lora_*.txt", "nexus_vllm_spec_*.json", "comfy_out_*", "comfy_tmp_*"} {
		if !strings.Contains(resetScript, needle) {
			t.Errorf("node_reset.sh 缺少清理锚点 %q", needle)
		}
	}

	// 2. P1-8 + P2-4：真跑 disk_reclaim.sh 的 Python 逻辑验证 original/* 过滤与活跃 LoRA 保护
	reclaimSrc := mustReadAsset("disk_reclaim.sh")
	for _, needle := range []string{"nexus_gguf_lora_*.txt", "nexus_gguf_draft_*.txt", "nexus_gguf_mmproj_*.txt"} {
		if !strings.Contains(reclaimSrc, needle) {
			t.Errorf("disk_reclaim.sh 缺少活跃辅助路径保护 %q", needle)
		}
	}
	vllmScript, err := RenderVLLMLauncher(VLLMParams{ModelID: "meta-llama/Llama-3.3-70B-Instruct", Port: 8000})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(vllmScript, "original/*") {
		t.Fatal("vllm_launcher.sh 调用清盘前未导出忽略 original/* 冗余模式")
	}

	pyReclaimTest := `
import ast, fnmatch, sys, types
src = sys.stdin.read()
start = src.index("def _calc_remote_repo_bytes(")
end = src.index("\nis_gguf_bucket =", start)
mod = {"fnmatch": fnmatch}
exec(compile(src[start:end], "disk_reclaim_calc", "exec"), mod)
calc = mod["_calc_remote_repo_bytes"]
sibs = [
    types.SimpleNamespace(rfilename="model-00001-of-00002.safetensors", size=20 * 1024**3),
    types.SimpleNamespace(rfilename="model-00002-of-00002.safetensors", size=20 * 1024**3),
    types.SimpleNamespace(rfilename="original/consolidated.00.pth", size=40 * 1024**3),
    types.SimpleNamespace(rfilename="pytorch_model.bin", size=40 * 1024**3),
    types.SimpleNamespace(rfilename="config.json", size=4096),
]
got = calc(sibs, is_gguf=False, ignore_pats=(), allow_pats=())
want = 40 * 1024**3 + 4096
assert got == want, f"含 safetensors 仓应自动忽略 original/*.pth 与 *.bin，got={got} want={want}"
print("RECLAIM_CALC_OK")
`
	cmdCalc := exec.Command(py, "-c", pyReclaimTest)
	cmdCalc.Stdin = strings.NewReader(reclaimSrc)
	if out, err := cmdCalc.CombinedOutput(); err != nil {
		t.Fatalf("disk_reclaim _calc_remote_repo_bytes 过滤测试失败: %v\n%s", err, string(out))
	}

	// 3. P2-5 + P1-8：真跑 gguf_extras + gguf_resolver 验证 LoRA 429/Xet 自动退避降级重试与 active_protected_dirs 保护 LoRA 目录
	tmp := t.TempDir()
	pyLoRATest := `
import os, sys
from pathlib import Path
src = sys.stdin.read()
scope = {"__name__": "test_gguf_combined"}
exec(compile(src, "gguf_combined.py", "exec"), scope)

root = Path(sys.argv[1])
cache_root = root / "cache"
cache_root.mkdir(mode=0o700, exist_ok=True)
run_dir = root / "run"
run_dir.mkdir(mode=0o700, exist_ok=True)
os.environ["NEXUS_RUN_DIR"] = str(run_dir)
# 覆盖 _stale_path_file 模拟活跃端口
scope["_stale_path_file"] = lambda pf, uid, proc_root="/proc": False

calls = {"n": 0}
def fake_dl(**kw):
    calls["n"] += 1
    if calls["n"] == 1:
        raise RuntimeError("429 Too Many Requests: CAS Client Error xet")
    p = Path(kw["local_dir"]) / "Qwen4-35B-A3B-Uncensored-LoRA.gguf"
    p.write_bytes(b"LORA")

# 用不休眠的包装器加速单测
orig_retry = scope["_download_gguf_with_retry"]
fast_retry = lambda dl, r, fs, td: orig_retry(dl, r, fs, td, sleep_fn=lambda _s: None)
local_lora = scope["download_safe_lora"](
    fake_dl, cache_root,
    "ZeroWw/Qwen4-35B-A3B-Uncensored-LoRA-GGUF",
    "Qwen4-35B-A3B-Uncensored-LoRA.gguf",
    retry_dl_fn=fast_retry,
)
assert calls["n"] == 2, f"应触发 429/Xet 重试，实际 calls={calls['n']}"
assert os.environ.get("HF_HUB_DISABLE_XET") == "1", "429 后应禁用 Xet 回退标准 HTTP"
(run_dir / "nexus_gguf_lora_8000.txt").write_text(local_lora, encoding="utf-8")
protected = scope["active_protected_dirs"](str(cache_root), ("nexus_gguf_path_*.txt", "nexus_gguf_lora_*.txt"))
assert Path(local_lora).parent.resolve() in protected, f"活跃 LoRA 目录未被保护: {protected}"
print("LORA_RETRY_AND_PROTECT_OK")
`
	cmdLoRA := exec.Command(py, "-c", pyLoRATest, tmp)
	cmdLoRA.Stdin = strings.NewReader(mustReadAsset("gguf_extras.py") + "\n" + mustReadAsset("gguf_resolver.py"))
	if out, err := cmdLoRA.CombinedOutput(); err != nil {
		t.Fatalf("LoRA 429 重试与缓存保护验证失败: %v\n%s", err, string(out))
	}
}

// TestS84OPT3_VoiceTrainDynamicRootAndNoFollowLock 覆盖 OPT-3：
// 验证 voice_train_core.py / voice_train.py 解耦硬编码 /content/nexus_train 并对全部锁文件使用 O_NOFOLLOW。
func TestS84OPT3_VoiceTrainDynamicRootAndNoFollowLock(t *testing.T) {
	py := requirePythonForTest(t)
	tmp := t.TempDir()
	pyTest := `
import os, sys
from pathlib import Path
src = sys.stdin.read()
scope = {"__name__": "test_voice_train"}
exec(compile(src, "voice_train_combined.py", "exec"), scope)

base = Path(sys.argv[1])
custom_root = base / "my_train_root"
custom_root.mkdir(mode=0o700, exist_ok=True)
got = scope["_resolve_train_root"]({"NEXUS_TRAIN_ROOT": str(custom_root), "HOME": str(base)}, uid=None)
assert got == custom_root, f"应优先采纳安全 NEXUS_TRAIN_ROOT，实际 {got}"

# 测试锁文件 O_NOFOLLOW 拦截符号链接（Windows 若无软链权限则至少验证普通文件成功打开）
normal_lock = custom_root / ".normal.lock"
with scope["_open_lock_nofollow"](normal_lock) as fh:
    fh.write("ok")
assert normal_lock.is_file()
target_secret = custom_root / "secret.txt"
target_secret.write_text("KEEP", encoding="utf-8")
sym_lock = custom_root / ".sym.lock"
try:
    os.symlink(str(target_secret), str(sym_lock))
except OSError:
    pass
else:
    blocked = False
    try:
        with scope["_open_lock_nofollow"](sym_lock):
            pass
    except Exception:
        blocked = True
    assert blocked and target_secret.read_text(encoding="utf-8") == "KEEP", "软链锁文件未被 O_NOFOLLOW 拦截或破坏了目标文件"
print("VOICE_TRAIN_OPT3_OK")
`
	cmd := exec.Command(py, "-c", pyTest, tmp)
	cmd.Stdin = strings.NewReader(mustReadAsset("voice_train_core.py") + "\n" + mustReadAsset("voice_train.py"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("voice_train 动态根目录与 O_NOFOLLOW 锁验证失败: %v\n%s", err, string(out))
	}
}
