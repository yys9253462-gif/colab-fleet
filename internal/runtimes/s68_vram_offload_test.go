package runtimes

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestS68AssetsLineLimitAndLF 守卫包 C 改动的三份运行时脚本资产严格满足 <= 500 行、0 CR、纯 LF 红线。
func TestS68AssetsLineLimitAndLF(t *testing.T) {
	for _, name := range []string{
		"vllm_launcher.sh",
		"multimodal_pipelines.py",
		"multimodal_audio_flagships.py",
	} {
		data, err := os.ReadFile(filepath.Join("assets", name))
		if err != nil {
			t.Fatalf("读取资产 %s 失败：%v", name, err)
		}
		if bytes.Contains(data, []byte{'\r'}) {
			t.Errorf("资产 %s 存在 CR（\\r）字节，必须为纯 LF", name)
		}
		lines := bytes.Count(data, []byte{'\n'})
		if len(data) > 0 && data[len(data)-1] != '\n' {
			lines++
		}
		if lines > 500 {
			t.Errorf("资产 %s 行数为 %d，超出单文件 <= 500 行红线", name, lines)
		}
	}
}

// TestS68VLLMLauncherGPUMemUtilPassthrough 通过真实 bash 执行校验 vllm_launcher.sh 对 NEXUS_VLLM_GPU_MEM_UTIL 的透传与安全过滤。
func TestS68VLLMLauncherGPUMemUtilPassthrough(t *testing.T) {
	bashBin := findBashForR29Test(t)
	raw := mustReadAsset("vllm_launcher.sh")
	if !strings.Contains(raw, "NEXUS_VLLM_GPU_MEM_UTIL") || !strings.Contains(raw, "--gpu-memory-utilization") {
		t.Fatalf("vllm_launcher.sh 尚未实现 NEXUS_VLLM_GPU_MEM_UTIL 与 --gpu-memory-utilization 透传逻辑")
	}

	// 截取启动命令前的 NEXUS_VLLM_MEM_UTIL_ARGS 校验逻辑在真实 bash 中逐例验证
	startIdx := strings.Index(raw, "NEXUS_VLLM_MEM_UTIL_ARGS=")
	stageFIdx := strings.Index(raw, "# 阶段 F：")
	execIdx := strings.Index(raw, "exec python3 -m vllm.entrypoints.openai.api_server")
	if startIdx < 0 || stageFIdx <= startIdx || execIdx <= stageFIdx {
		t.Fatalf("未在 vllm_launcher.sh 中定位到 NEXUS_VLLM_MEM_UTIL_ARGS 与 exec 启动行")
	}
	snippet := raw[startIdx:stageFIdx]
	if !strings.Contains(raw[execIdx:], "NEXUS_VLLM_MEM_UTIL_ARGS") {
		t.Fatalf("exec 启动行未追加 ${NEXUS_VLLM_MEM_UTIL_ARGS:-}")
	}

	cases := []struct {
		name string
		val  string
		want string
	}{
		{"合法值0.85透传", "0.85", "--gpu-memory-utilization 0.85"},
		{"合法边界值0.99透传", "0.99", "--gpu-memory-utilization 0.99"},
		{"缺省留空不传", "", ""},
		{"低于下界0.05拦截", "0.05", ""},
		{"高于上界1.20拦截", "1.20", ""},
		{"命令注入载荷拦截", "0.8;id", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness := "set -e\nset -f\n" + snippet + "\nprintf '%s' \"${NEXUS_VLLM_MEM_UTIL_ARGS:-}\"\n"
			cmd := exec.Command(bashBin, "-c", harness)
			cmd.Env = append(os.Environ(), "NEXUS_VLLM_GPU_MEM_UTIL="+tc.val)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("bash 执行失败：%v\n输出：%s", err, string(out))
			}
			got := strings.TrimSpace(string(out))
			if got != tc.want {
				t.Errorf("NEXUS_VLLM_GPU_MEM_UTIL=%q 期望 %q，实际 %q", tc.val, tc.want, got)
			}
		})
	}
}

// TestS68MultimodalSequentialCPUOffloadOnLowRAM 真实运行 Python 验证低主机内存（<=20GB，如免费 T4 12.7GB）
// 运行大模型卸载时自动开启 low_cpu_mem_usage=True 并切换 enable_sequential_cpu_offload()，大内存保持 enable_model_cpu_offload()。
func TestS68MultimodalSequentialCPUOffloadOnLowRAM(t *testing.T) {
	py := requirePythonForTest(t)
	coreSrc := mustReadAsset("multimodal_core.py")
	pipeSrc := mustReadAsset("multimodal_pipelines.py")
	if !strings.Contains(pipeSrc, "enable_sequential_cpu_offload") {
		t.Fatalf("multimodal_pipelines.py 尚未实现低内存自动切换 enable_sequential_cpu_offload() 保护")
	}

	tmpDir := t.TempDir()
	// 抽取两份资产的纯语法验证并构造最小运行沙箱测试 _load_pipeline_locked 的卸载分支
	script := `
import ast, gc, inspect, json, os, sys, tempfile, types
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

pipe_src = Path(sys.argv[1]).read_text(encoding="utf-8")
ast.parse(pipe_src)

# 在隔离命名空间中执行 multimodal_pipelines.py，注入轻量假依赖测试低内存与大内存分支
calls = []
loaded_opts = []

class FakePipe:
    def to(self, dev):
        calls.append(("to", dev))
        return self
    def enable_model_cpu_offload(self):
        calls.append(("model_cpu_offload",))
    def enable_sequential_cpu_offload(self):
        calls.append(("sequential_cpu_offload",))
    def enable_attention_slicing(self):
        calls.append(("attention_slicing",))
    vae = None

class FakeCuda:
    @staticmethod
    def is_available():
        return True
    @staticmethod
    def mem_get_info(idx=0):
        # 模拟 15 GiB 免费 T4 空闲显存（不足以直驻 26.95 GiB 视频模型）
        return (int(14.5 * (1024 ** 3)), int(15.0 * (1024 ** 3)))
    @staticmethod
    def empty_cache():
        pass

fake_torch = types.ModuleType("torch")
fake_torch.cuda = FakeCuda()
fake_torch.float16 = "fp16"
fake_torch.bfloat16 = "bf16"
fake_torch.float32 = "fp32"
sys.modules["torch"] = fake_torch

fake_diffusers = types.ModuleType("diffusers")
class FakeDiffusionPipeline:
    pass
fake_diffusers.DiffusionPipeline = FakeDiffusionPipeline
sys.modules["diffusers"] = fake_diffusers

fake_pydantic = types.ModuleType("pydantic")
class BaseModel:
    @classmethod
    def model_rebuild(cls, **kw): pass
def Field(default=None, **kw): return default
fake_pydantic.BaseModel = BaseModel
fake_pydantic.Field = Field
sys.modules["pydantic"] = fake_pydantic

from contextlib import contextmanager
@contextmanager
def fake_sanitized(d, comps):
    yield d

def run_case(sys_ram_gb):
    calls.clear()
    loaded_opts.clear()
    ns = {
        "os": os, "gc": gc, "inspect": inspect, "json": json, "Path": Path, "traceback": __import__("traceback"),
        "Any": Any, "Dict": Dict, "List": List, "Optional": Optional, "Tuple": Tuple,
        "BaseModel": BaseModel, "Field": Field,
        "MODEL_ID": "Wan-AI/Wan2.1-T2V-1.3B-Diffusers",
        "MODALITY": "video",
        "MODEL_DIR": sys.argv[2],
        "PIPELINE_KIND_HINT": "",
        "TRUST_REMOTE_CODE": False,
        "DEFAULT_RESOLUTION": "832x480",
        "DEFAULT_FRAMES": 49,
        "DEFAULT_FPS": 16,
        "_PIPELINE": None, "_PIPELINE_KIND": "", "_PIPELINE_CLS_NAME": "",
        "_MODEL_INDEX_META": {}, "_LOAD_ERROR": None, "_FALLBACK_NOTE": "",
        "_VOXCPM_LORA_READY": False, "_BUILTIN_PE_ENABLED": False,
        "_pick_torch_dtype": lambda: fake_torch.float16,
        "_read_model_index_meta": lambda d: {"_class_name": "WanPipeline"},
        "_detect_modular_image_kind": lambda *a: "",
        "_is_bnb_quantized_diffusers": lambda *a: False,
        "_resolve_diffusers_load_options": lambda mid, cls, dt, tm, md: {
            "is_sdxl": False, "dtype": dt, "prefer_fp16_variant": False,
            "use_safetensors": False, "low_cpu_mem_usage": False,
            "sys_ram_gb": sys_ram_gb, "has_local_fp16": False,
        },
        "_resolve_diffusers_loader_cls": lambda dm, dp, cls: dp,
        "_sanitized_model_dir_for_null_components": fake_sanitized,
        "_load_diffusers_with_spiece_recovery": lambda cls, md, opts, kw: (loaded_opts.append(dict(opts)), FakePipe())[1],
        "_effective_weight_size_gb": lambda md, prefer_fp16=False: 26.95,
        "_assert_pipeline_components_ready": lambda *a: None,
        "_release_gpu_memory": lambda: None,
    }
    exec(compile(pipe_src, "multimodal_pipelines.py", "exec"), ns)
    ns["_load_pipeline_locked"]()
    return list(calls), dict(loaded_opts[0])

low_calls, low_opts = run_case(12.7)
high_calls, high_opts = run_case(51.0)
assert low_opts.get("low_cpu_mem_usage") is True, f"低内存应启用 low_cpu_mem_usage=True，实际 {low_opts}"
assert ("sequential_cpu_offload",) in low_calls, f"12.7GB 内存应切逐层顺序卸载，实际 {low_calls}"
assert ("model_cpu_offload",) not in low_calls, f"12.7GB 内存不应走组件级全量卸载，实际 {low_calls}"
assert ("model_cpu_offload",) in high_calls, f"51GB 大内存应保持组件级卸载，实际 {high_calls}"
assert ("sequential_cpu_offload",) not in high_calls, f"51GB 大内存不应降级逐层卸载，实际 {high_calls}"
print("SEQ_OFFLOAD_OK")
`
	_ = coreSrc
	pipePath := filepath.Join("assets", "multimodal_pipelines.py")
	cmd := exec.Command(py, "-c", script, pipePath, tmpDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("低内存逐层卸载实测失败：%v\n输出：%s", err, string(out))
	}
	if !strings.Contains(string(out), "SEQ_OFFLOAD_OK") {
		t.Fatalf("未得到预期标记，输出：%s", string(out))
	}
}

// TestS68IndexTTS25T4FP16Fallback 验证 T4（无 BF16，dtype==float16）上 indextts-2.5 安全启用 use_fp16=True 并在老版本不支持时优雅回退。
func TestS68IndexTTS25T4FP16Fallback(t *testing.T) {
	py := requirePythonForTest(t)
	audioSrc := mustReadAsset("multimodal_audio_flagships.py")
	if !strings.Contains(audioSrc, "use_fp16") {
		t.Fatalf("multimodal_audio_flagships.py 尚未为 T4 上的 indextts-2.5 添加 use_fp16=True 保护")
	}

	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "config.yaml"), []byte("version: 2.5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `
import ast, inspect, json, os, re, sys, tempfile, types
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

src = Path(sys.argv[1]).read_text(encoding="utf-8")
ast.parse(src)
model_dir = sys.argv[2]

class FakeCuda:
    @staticmethod
    def is_available():
        return True

fake_torch = types.ModuleType("torch")
fake_torch.cuda = FakeCuda()
fake_torch.float16 = "fp16"
fake_torch.bfloat16 = "bf16"
fake_torch.float32 = "fp32"
sys.modules["torch"] = fake_torch

def test_variant(dtype_val, support_fp16):
    seen = []
    pkg = types.ModuleType("indextts")
    sub = types.ModuleType("indextts.infer_v2_5")
    class FakeIndexTTS2:
        def __init__(self, cfg_path, model_dir, **kw):
            seen.append(dict(kw))
            if not support_fp16 and "use_fp16" in kw:
                raise TypeError("IndexTTS2.__init__() got an unexpected keyword argument 'use_fp16'")
    sub.IndexTTS2 = FakeIndexTTS2
    sys.modules["indextts"] = pkg
    sys.modules["indextts.infer_v2_5"] = sub
    ns = {
        "os": os, "re": re, "sys": sys, "json": json, "inspect": inspect, "tempfile": tempfile,
        "Path": Path, "Any": Any, "Dict": Dict, "List": List, "Optional": Optional, "Tuple": Tuple,
        "MODEL_DIR": model_dir, "TRUST_REMOTE_CODE": False,
        "_pick_torch_dtype": lambda: dtype_val,
    }
    exec(compile(src, "multimodal_audio_flagships.py", "exec"), ns)
    pipe, kind = ns["_load_audio_flagship_locked"]("indextts25")
    assert kind == "indextts25" and pipe is not None
    return seen

# 1. T4 (float16) 且上游支持 use_fp16 -> 直接传入 use_fp16=True
s1 = test_variant(fake_torch.float16, True)
assert s1 == [{"use_fp16": True}], f"T4 支持 use_fp16 时应传 use_fp16=True，实际 {s1}"
# 2. T4 (float16) 但老上游不支持 use_fp16 -> 优雅回退不崩
s2 = test_variant(fake_torch.float16, False)
assert len(s2) >= 2 and s2[0] == {"use_fp16": True}, f"T4 老上游不支持 use_fp16 时应先试后回退，实际 {s2}"
# 3. Ampere+ (bfloat16) -> 保持 use_bf16=True
s3 = test_variant(fake_torch.bfloat16, True)
assert s3 == [{"use_bf16": True}], f"Ampere+ 应保持 use_bf16=True，实际 {s3}"
print("INDEXTTS_FP16_OK")
`
	audioPath := filepath.Join("assets", "multimodal_audio_flagships.py")
	cmd := exec.Command(py, "-c", script, audioPath, tmpDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("IndexTTS-2.5 T4 FP16 测试失败：%v\n输出：%s", err, string(out))
	}
	if !strings.Contains(string(out), "INDEXTTS_FP16_OK") {
		t.Fatalf("未得到预期标记，输出：%s", string(out))
	}
}
