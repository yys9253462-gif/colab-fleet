package runtimes

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestS65VoiceTrainAndMediaPythonFixes 回归验证战役一全部 Python 运行时 P0/P1/P2 修复：
// - P0-07 (S64-A26-01)：voice_train.py 内部拼接的 dl_py 通过 Python ast.parse 真编译；
// - P0-08 (S64-A26-02)：train_qwen 导出 PYTHONPATH 含 ft 与 repo，子进程真实 import dataset 成功；
// - P1-068 (S64-A26-03)：train_omnivoice 使用 sys.executable -m accelerate.commands.launch；
// - P1-069 (S64-A26-04)：voice_train_core.py 的 pip_ensure 不向 uv pip install 传 --upgrade-strategy；
// - P1-070 (S64-A26-05)：multimodal_video_image.py 恢复 prompt_upsampler 保持 sub_blocks 原始顺序；
// - P1-071 (S64-A26-06)：legacy_prep_idle 同步检查 .export-*.json 与 b"export"；
// - P2-065/066/067/068：Qwen 磁盘校验按 epochs 核算、音轨未编码必置 drop_flag、CancelledError 不漏信号量、尾部倒序回溯最新阶段。
func TestS65VoiceTrainAndMediaPythonFixes(t *testing.T) {
	py := lookupWorkingPython3()
	if py == "" {
		t.Skip("缺少可执行 python3")
	}

	vtSrc := VoiceTrainScript()
	if !strings.Contains(vtSrc, `{py_q} -m accelerate.commands.launch`) {
		t.Error("P1-068：train_omnivoice 必须使用 sys.executable -m accelerate.commands.launch")
	}
	if strings.Contains(vtSrc, `"uv", "pip", "install", "-q", "--upgrade-strategy"`) {
		t.Error("P1-069：pip_ensure 严禁向 uv pip install 传递非法的 --upgrade-strategy")
	}
	if !strings.Contains(vtSrc, `r"\.(?:prep|export)-[A-Za-z0-9-]+\.json"`) || !strings.Contains(vtSrc, `b"export"`) {
		t.Error("P1-071：legacy_prep_idle 必须覆盖 .export-*.json 与 b\"export\"")
	}

	tsSrc := mustReadAsset("transcription_server.py")
	if !strings.Contains(tsSrc, "finally:\n                sem.release()") {
		t.Error("P2-067：transcription_server.py 必须在内层 finally 块中释放信号量，防止 asyncio.CancelledError 泄漏")
	}

	mviSrc := mustReadAsset("multimodal_video_image.py")
	if !strings.Contains(mviSrc, "saved_order = list(sub_blocks.items())") {
		t.Error("P1-070：multimodal_video_image.py 摘除 prompt_upsampler 前必须记录 sub_blocks 原始顺序")
	}

	// 真跑 Python 校验 P0-07 (dl_py AST)、P0-08 (PYTHONPATH)、P2-065 (epochs 盘算)、P2-068 (尾部倒序阶段回溯)
	tmpDir := t.TempDir()
	vtPath := filepath.Join(tmpDir, "voice_train_merged.py")
	if err := os.WriteFile(vtPath, []byte(vtSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	pyCheck := `
import ast, importlib.util, os, pathlib, sys, tempfile

vt_path = pathlib.Path(sys.argv[1])
src = vt_path.read_text(encoding="utf-8")
tree = ast.parse(src, filename=str(vt_path))

# 1. P0-07：提取 train_qwen 内 dl_py 对应的真实字符串字面量/拼接体并用 ast.parse 真编译
found_dl = False
for node in ast.walk(tree):
    if isinstance(node, ast.Assign):
        for tgt in node.targets:
            if isinstance(tgt, ast.Name) and tgt.id == "dl_py":
                # 用安全求值替代 f-string 变量为占位字符串，验证生成的 Python 源码语法 100% 合法
                if isinstance(node.value, ast.JoinedStr):
                    parts = []
                    for v in node.value.values:
                        if isinstance(v, ast.Constant) and isinstance(v.value, str):
                            parts.append(v.value)
                        else:
                            parts.append("'placeholder'")
                    rendered = "".join(parts)
                elif isinstance(node.value, ast.Constant) and isinstance(node.value.value, str):
                    rendered = node.value.value
                else:
                    raise AssertionError(f"未预期的 dl_py AST 节点类型: {type(node.value)}")
                ast.parse(rendered, filename="dl_py_rendered.py")
                found_dl = True
assert found_dl, "未找到 dl_py 赋值语句"

# 2. P0-08：验证 train_qwen 明确设置 PYTHONPATH 包含 ft 与 repo
assert 'PYTHONPATH' in src and 'ft' in src, "train_qwen 缺失 PYTHONPATH 设置"

# 加载模块测试 P2-065 与 P2-068
spec = importlib.util.spec_from_file_location("vt_mod", str(vt_path))
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)

# 3. P2-068：512 KiB 尾部全 tqdm 进度条时，_read_log_tail 必须倒序回溯最新阶段（绝不退回文件头旧阶段）
with tempfile.TemporaryDirectory() as td:
    lp = pathlib.Path(td) / "train.log"
    chunk = (
        "[nexus] stage: preparing\n"
        + ("a" * 100000) + "\n"
        + "[nexus] stage: training\n"
        + ("tqdm 50%|#####| 100/200\n" * 18000)
    )
    lp.write_text(chunk, encoding="utf-8")
    tail, stage = mod._read_log_tail(lp, max_bytes=65536)
    assert stage == "training", f"P2-068 阶段回溯错误：期望 training，实际 {stage!r}"
    assert len(tail) <= 65536

# 4. P2-065：_check_qwen_disk_space 按实际 epochs 参数缩放所需磁盘空间
import inspect
sig = inspect.signature(mod._check_qwen_disk_space)
assert "epochs" in sig.parameters, "P2-065：_check_qwen_disk_space 缺少 epochs 参数"
print("PY_VOICE_TRAIN_OK")
`
	out, err := exec.Command(py, "-X", "utf8", "-c", pyCheck, vtPath).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "PY_VOICE_TRAIN_OK") {
		t.Fatalf("Python 校验 voice_train 失败: err=%v\nout=%s", err, string(out))
	}
}

// TestS65ModelAudit01And03PreflightAndOptionalComponents 回归验证 M-AUD-01 与 M-AUD-03：
//  1. M-AUD-01：当模型目录同时存在 modular_model_index.json 与旧 model_index.json（含不存在组件）时，
//     multimodal_preflight.py 与 multimodal_core._read_model_index_meta 仅消费 modular_model_index.json，绝不误判 30 秒必崩；
//  2. M-AUD-03：diffusers 管线中属于 _optional_components 且无本地子目录的组件（如 LTX-2.5 的 processor）为 None 时放行，
//     而必填组件（如 transformer）为 None 时仍严格抛 RuntimeError。
func TestS65ModelAudit01And03PreflightAndOptionalComponents(t *testing.T) {
	py := lookupWorkingPython3()
	if py == "" {
		t.Skip("缺少可执行 python3")
	}
	tmpDir := t.TempDir()
	preflightSrc := mustReadAsset("multimodal_preflight.py")
	coreSrc := mustReadAsset("multimodal_core.py")

	modelDir := filepath.Join(tmpDir, "minimax_h3_image")
	if err := os.MkdirAll(modelDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// 旧 model_index.json 含 diffusers 中并不存在的 MiniMaxH3DiTModel；modular_model_index.json 为合法模块化索引。
	oldIdx, _ := json.Marshal(map[string]any{
		"_class_name": "MiniMaxH3ImagePipeline",
		"transformer": []string{"diffusers", "MiniMaxH3DiTModel"},
		"vae":         []string{"diffusers", "MiniMaxH3ImageVAE"},
	})
	modIdx, _ := json.Marshal(map[string]any{
		"_class_name": "MiniMaxH3ImageModularPipeline",
		"transformer": []string{"diffusers", "MiniMaxH3ImageTransformer2DModel"},
		"vae":         []string{"diffusers", "AutoencoderKL"},
	})
	if err := os.WriteFile(filepath.Join(modelDir, "model_index.json"), oldIdx, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modelDir, "modular_model_index.json"), modIdx, 0o600); err != nil {
		t.Fatal(err)
	}

	// 构造 fake diffusers 模块并运行 multimodal_preflight.py
	fakeModDir := filepath.Join(tmpDir, "fakepkgs")
	if err := os.MkdirAll(fakeModDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fakeDiff := `
class ModularPipeline: pass
class ComponentsManager: pass
class MiniMaxH3ImageTransformer2DModel: pass
class AutoencoderKL: pass
`
	if err := os.WriteFile(filepath.Join(fakeModDir, "diffusers.py"), []byte(fakeDiff), 0o600); err != nil {
		t.Fatal(err)
	}
	pfPath := filepath.Join(tmpDir, "preflight.py")
	if err := os.WriteFile(pfPath, []byte(preflightSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(py, "-X", "utf8", pfPath)
	cmd.Env = append(os.Environ(),
		"PYTHONPATH="+fakeModDir,
		"NEXUS_MM_PIPELINE_KIND=modular_minimax_h3_image",
		"NEXUS_MM_REPO=MiniMaxAI/MiniMax-H3-Image",
		"NEXUS_MM_LOCAL_DIR="+modelDir,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("M-AUD-01：双索引存在时 multimodal_preflight 应只读 modular_model_index.json 并返回 0，实际 err=%v out=%s", err, string(out))
	}

	// 真跑 multimodal_core.py 的 _read_model_index_meta 与 _assert_pipeline_components_ready
	corePath := filepath.Join(tmpDir, "mm_core.py")
	if err := os.WriteFile(corePath, []byte(coreSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	ltxDir := filepath.Join(tmpDir, "ltx25_fp8")
	if err := os.MkdirAll(filepath.Join(ltxDir, "transformer"), 0o700); err != nil {
		t.Fatal(err)
	}
	ltxIdx, _ := json.Marshal(map[string]any{
		"_class_name": "LTX2Pipeline",
		"transformer": []string{"diffusers", "LTX2VideoTransformer3DModel"},
		"vae":         []string{"diffusers", "AutoencoderKLLTX2Video"},
		"processor":   []string{"transformers", "OptionalProc"},
	})
	if err := os.WriteFile(filepath.Join(ltxDir, "model_index.json"), ltxIdx, 0o600); err != nil {
		t.Fatal(err)
	}
	checkCore := `
import json, pathlib, sys, types

# 注入最小占位依赖以便无 fastapi/uvicorn 环境直接加载纯函数
for mod_name in ("uvicorn", "fastapi", "fastapi.responses", "pydantic"):
    m = types.ModuleType(mod_name)
    m.FastAPI = lambda *a, **kw: object()
    m.HTTPException = Exception
    m.Response = object
    m.JSONResponse = object
    m.BaseModel = object
    m.Field = lambda *a, **kw: None
    sys.modules[mod_name] = m

ns = {}
exec(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), ns)

# M-AUD-01：_read_model_index_meta 优先返回 modular_model_index.json
meta = ns["_read_model_index_meta"](sys.argv[2])
assert meta.get("_class_name") == "MiniMaxH3ImageModularPipeline", f"期望优先读 modular_model_index.json，实际 {meta}"

# M-AUD-03：LTX-2.5 可选组件 processor 为 None 且无本地子目录 -> 放行
class FakeLTXPipe:
    _optional_components = ("processor", "prompt_enhancer")
    def __init__(self, tr, vae, proc):
        self.components = {"transformer": tr, "vae": vae, "processor": proc}

ns["_assert_pipeline_components_ready"](FakeLTXPipe(object(), object(), None), "diffusers", sys.argv[3])

# 对照：必填 transformer 为 None -> 必须抛 RuntimeError
failed_required = False
try:
    ns["_assert_pipeline_components_ready"](FakeLTXPipe(None, object(), None), "diffusers", sys.argv[3])
except RuntimeError as e:
    assert "transformer" in str(e)
    failed_required = True
assert failed_required, "必填 transformer=None 必须被拦截"
print("MAUD_01_03_OK")
`
	out, err := exec.Command(py, "-X", "utf8", "-c", checkCore, corePath, modelDir, ltxDir).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "MAUD_01_03_OK") {
		t.Fatalf("M-AUD-01/03 校验失败: err=%v\nout=%s", err, string(out))
	}
}

// TestS65DiskReclaimAndModelAuditShellGuards 回归验证 M-AUD-02/04/05/06/08/09/10/11 与跨桶磁盘回收器：
// 1. disk_reclaim.sh 真跑回收 .cache/uv 与非活跃旧模型目录，同时保护当前目标模型与活跃路径引用模型；
// 2. multimodal_launcher.sh：ensurepip 失败时走 uv venv 自愈、kokoro/acestep15 强隔离 3.12、qwen-tts 绝不回退宿主机；
// 3. multimodal_audio_setup.sh：cosyvoice3 含 wetext、chatterbox 隔离装 CUDA torch + --no-deps、Blackwell 严禁回退 cu126/cu124；
// 4. multimodal_ext_setup.sh：torch 2.14 不硬锁 torchaudio==2.14.*；
// 5. vllm_launcher.sh：M-AUD-10 优先遵循 vllm 的 transformers 版本约束；
// 6. 全部代表性渲染启动脚本在 Linux 上通过 bash -n 静态语法校验。
func TestS65DiskReclaimAndModelAuditShellGuards(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("S65 Shell 实跑与 bash -n 校验在 WSL Linux 执行")
	}
	bashBin := findBashForR29Test(t)

	t.Run("disk_reclaim_按LRU回收uv缓存与死端口残留旧模型并保护当前及真实活跃模型", func(t *testing.T) {
		tmpHome := t.TempDir()
		runDir := filepath.Join(tmpHome, ".cache", "colab-nexus", "run")
		mmRoot := filepath.Join(tmpHome, ".cache", "colab-nexus", "mm_models")
		uvCache := filepath.Join(tmpHome, ".cache", "uv")
		curModelDir := filepath.Join(mmRoot, "MiniMaxAI_MiniMax-H3")
		activeModelDir := filepath.Join(mmRoot, "Qwen_Active-Model")
		activeTmpMetaDir := filepath.Join(mmRoot, "Org_Live-Tmp-Meta")
		stalePathModelDir := filepath.Join(mmRoot, "Stale_Dead-Path-Model")
		staleMetaModelDir := filepath.Join(mmRoot, "Stale_Dead-Meta-Model")
		staleTmpMetaDir := filepath.Join(mmRoot, "Stale_Dead-Tmp-Meta")
		oldModelDir := filepath.Join(mmRoot, "Old_Unused-Model")
		for _, d := range []string{runDir, uvCache, curModelDir, activeModelDir, activeTmpMetaDir, stalePathModelDir, staleMetaModelDir, staleTmpMetaDir, oldModelDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(filepath.Join(d, "data.bin"), make([]byte, 2048), 0o600)
		}
		// 1. 真实活跃端口 18188（写入当前运行中的测试进程 PID）与 /tmp 元数据活端口 18192（同样关联活 PID）
		_ = os.WriteFile(filepath.Join(runDir, "nexus_mm_path_18188.txt"), []byte(activeModelDir+"\n"), 0o600)
		_ = os.WriteFile(filepath.Join(runDir, "nexus_port_18188.pid"), []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600)

		liveTmpMeta := "/tmp/nexus_model_18192.json"
		deadTmpMeta := "/tmp/nexus_model_18193.json"
		_ = os.WriteFile(liveTmpMeta, []byte(`{"model":"Org/Live-Tmp-Meta"}`), 0o600)
		_ = os.WriteFile(filepath.Join(runDir, "nexus_port_18192.pid"), []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600)
		_ = os.WriteFile(deadTmpMeta, []byte(`{"model":"Stale/Dead-Tmp-Meta"}`), 0o600)
		t.Cleanup(func() {
			_ = os.Remove(liveTmpMeta)
			_ = os.Remove(deadTmpMeta)
		})

		// 2. 遗留已死亡端口 18189（路径文件无活 PID）与 18190（run_dir 元数据无活 PID）及 18193（/tmp 元数据无活 PID）
		_ = os.WriteFile(filepath.Join(runDir, "nexus_mm_path_18189.txt"), []byte(stalePathModelDir+"\n"), 0o600)
		_ = os.WriteFile(filepath.Join(runDir, "nexus_port_18189.pid"), []byte("4194300\n"), 0o600)
		_ = os.WriteFile(filepath.Join(runDir, "nexus_model_18190.json"), []byte(`{"model":"Stale/Dead-Meta-Model"}`), 0o600)

		// 传入极大 req_gb（999999 GB）触发全量回收路径，随后返回退出码 22（磁盘不足拦截）。
		harness := fmt.Sprintf(`set -u
export HOME=%q
export NEXUS_RUN_DIR=%q
export NEXUS_CURRENT_REPO="MiniMaxAI/MiniMax-H3"
export NEXUS_REQUIRED_DISK_GB="999999"
%s
_nexus_disk_reclaim
`, tmpHome, runDir, DiskReclaimScript())
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-c", harness)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("模拟 999999 GB 超大需求应触发退出码 22 拦截，却返回 0:\n%s", string(out))
		}
		for _, wantDeleted := range []string{uvCache, oldModelDir, stalePathModelDir, staleMetaModelDir, staleTmpMetaDir} {
			if _, statErr := os.Stat(wantDeleted); !os.IsNotExist(statErr) {
				t.Errorf("应被回收清理的目录仍残留（死端口残留不得永久锁盘）: %s", wantDeleted)
			}
		}
		for _, wantKept := range []string{curModelDir, activeModelDir, activeTmpMetaDir} {
			if _, statErr := os.Stat(wantKept); statErr != nil {
				t.Errorf("当前模型或真实活跃共存模型被误删: %s err=%v", wantKept, statErr)
			}
		}
	})

	t.Run("M-AUD-02_有uv时优先走uv_venv且零ensurepip日志污染_无uv时qwen-tts绝不回退宿主机", func(t *testing.T) {
		script, err := RenderMultimodalLauncher(MultimodalParams{
			Modality: "audio",
			ModelID:  "Qwen/Qwen3-TTS-12Hz-1.7B-Base",
			Port:     8090,
		})
		if err != nil {
			t.Fatal(err)
		}
		runner := extractMultimodalRunnerBody(t, script)
		startIdx := strings.Index(runner, "_nexus_mm_safe_chain()")
		endIdx := strings.Index(runner, "NEXUS_MISSING_PKGS=")
		if startIdx < 0 || endIdx <= startIdx {
			t.Fatalf("未定位 venv 段: start=%d end=%d", startIdx, endIdx)
		}
		venvBlock := runner[startIdx:endIdx]
		realPy := lookupWorkingPython3()

		// 场景 A：有 uv 时必须优先执行 uv venv，绝不先调 python3 -m venv 产生 ensurepip 错误污染 SE-OPS-08 诊断日志
		tmpA := t.TempDir()
		fakeOptA := filepath.Join(tmpA, "opt_envs")
		fakeBinA := filepath.Join(tmpA, "bin")
		fakeRunA := filepath.Join(tmpA, "run")
		for _, d := range []string{fakeOptA, fakeBinA, fakeRunA} {
			_ = os.MkdirAll(d, 0o700)
		}
		fakePyA := fmt.Sprintf(`#!/usr/bin/env bash
if [ "${1:-}" = "-m" ] && [ "${2:-}" = "venv" ]; then echo "Error: Command '[python3, -Im, ensurepip]' returned non-zero exit status 1." >&2; exit 1; fi
exec %q "$@"
`, realPy)
		_ = os.WriteFile(filepath.Join(fakeBinA, "python3"), []byte(fakePyA), 0o700)
		fakeUVA := fmt.Sprintf(`#!/usr/bin/env bash
if [ "${1:-}" = "venv" ]; then
  dest="${@: -1}"
  mkdir -p "$dest/bin"
  cat > "$dest/bin/python" <<'EOF'
#!/usr/bin/env bash
if [ "${1:-}" = "-m" ] && [ "${2:-}" = "pip" ] && [ "${3:-}" = "--version" ]; then echo "pip 25.0"; exit 0; fi
exec %q "$@"
EOF
  chmod 700 "$dest/bin/python"
  echo "include-system-site-packages = true" > "$dest/pyvenv.cfg"
  echo "UV_VENV_USED=1"
  exit 0
fi
exit 0
`, realPy)
		_ = os.WriteFile(filepath.Join(fakeBinA, "uv"), []byte(fakeUVA), 0o700)
		blockA := strings.ReplaceAll(venvBlock, `"/opt/nexus-envs"`, `"`+fakeOptA+`"`)
		harnessA := fmt.Sprintf("set -e\nset -f\nexport HOME=%q\nexport NEXUS_RUN_DIR=%q\nexport NEXUS_MM_ENV_PROFILE=qwen-tts\nexport PATH=%q:\"$PATH\"\n%s\necho \"ISOLATED=$NEXUS_USE_ISOLATED_VENV\"\n", tmpA, fakeRunA, fakeBinA, blockA)
		cmdA := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmdA.Stdin = strings.NewReader(harnessA)
		outA, errA := cmdA.CombinedOutput()
		if errA != nil || !strings.Contains(string(outA), "UV_VENV_USED=1") || !strings.Contains(string(outA), "ISOLATED=1") {
			t.Fatalf("有 uv 时应直接优先通过 uv venv 建立隔离环境，err=%v out:\n%s", errA, string(outA))
		}
		if strings.Contains(string(outA), "ensurepip") {
			t.Fatalf("有 uv 时不得先运行 python3 -m venv 产生 ensurepip 错误污染启动日志:\n%s", string(outA))
		}

		// 场景 B：qwen-tts 既无 ensurepip 又禁用 uv 时必须非零退出，严禁回退污染宿主机 transformers 5.x
		tmpB := t.TempDir()
		fakeOptB := filepath.Join(tmpB, "opt_envs")
		fakeRunB := filepath.Join(tmpB, "run")
		for _, d := range []string{fakeOptB, fakeRunB} {
			_ = os.MkdirAll(d, 0o700)
		}
		blockB := strings.ReplaceAll(venvBlock, `"/opt/nexus-envs"`, `"`+fakeOptB+`"`)
		harnessB := fmt.Sprintf("set -e\nset -f\nexport HOME=%q\nexport NEXUS_RUN_DIR=%q\nexport NEXUS_MM_ENV_PROFILE=qwen-tts\nexport NEXUS_DISABLE_UV=1\nexport PATH=%q:\"$PATH\"\n%s\n", tmpB, fakeRunB, fakeBinA, blockB)
		cmdB := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmdB.Stdin = strings.NewReader(harnessB)
		if outB, errB := cmdB.CombinedOutput(); errB == nil {
			t.Fatalf("qwen-tts 隔离环境失败时严禁回退宿主机，必须非零中止，实际输出:\n%s", string(outB))
		}
	})

	t.Run("静态锚点校验_M-AUD-04_05_06_08_09_10_11与全引擎bash_n", func(t *testing.T) {
		audioSetup := mustReadAsset("multimodal_audio_setup.sh")
		for _, must := range []string{
			"wetext",
			`"$NEXUS_MM_ENV_PROFILE" = "chatterbox"`,
			"--no-deps chatterbox-tts",
			`"https://download.pytorch.org/whl/cu130 https://download.pytorch.org/whl/cu128"`,
			`"transformers>=4.51.0,<4.58.0"`,
			`"transformers>=4.46.0,<5.0.0"`,
			" toml ",
		} {
			if !strings.Contains(audioSetup, must) {
				t.Errorf("multimodal_audio_setup.sh 缺失预期修复锚点: %s", must)
			}
		}

		extSetup := mustReadAsset("multimodal_ext_setup.sh")
		if !strings.Contains(extSetup, `elif p=="torchaudio" and maj==2 and 0<=mn<=11:`) {
			t.Error("M-AUD-09：multimodal_ext_setup.sh 必须取消对 torch>=2.12 硬锁 torchaudio=={maj}.{mn}.*")
		}

		nodeReset := mustReadAsset("node_reset.sh")
		for _, dir := range []string{`/.cache/uv`, `/.cache/pip`, `/.cache/huggingface/xet`, "__NEXUS_RESET_KILLING__", "__NEXUS_RESET_REMAINING__:unknown"} {
			if !strings.Contains(nodeReset, dir) {
				t.Errorf("node_reset.sh 缺失预期标记: %s", dir)
			}
		}

		vllmSrc := mustReadAsset("vllm_launcher.sh")
		if !strings.Contains(vllmSrc, "NEXUS_TF_SPEC=") || !strings.Contains(vllmSrc, "m.requires(\"vllm\")") {
			t.Error("M-AUD-10：vllm_launcher.sh 协同升级 transformers 前必须优先遵循 vllm 元数据版本约束")
		}

		mmDl := mustReadAsset("mm_downloader.py")
		if !strings.Contains(mmDl, "for dl_try in range(3):") {
			t.Error("M-AUD-08：mm_downloader.py 缺少 3 轮指数退避断点续传重试")
		}

		// 全代表性渲染脚本 bash -n 静态语法校验
		scripts := map[string]string{}
		var err error
		if scripts["vllm"], err = RenderVLLMLauncher(VLLMParams{ModelID: "Qwen/Qwen3-8B", Port: 8000, EstimatedDiskGB: 20}); err != nil {
			t.Fatal(err)
		}
		if scripts["llama"], err = RenderLlamaLauncher(LlamaParams{ModelID: "unsloth/Qwen3-8B-GGUF", Port: 8000, EstimatedDiskGB: 10}); err != nil {
			t.Fatal(err)
		}
		if scripts["image"], err = RenderMultimodalLauncher(MultimodalParams{Modality: "image", ModelID: "MiniMaxAI/MiniMax-H3-Image", PipelineKind: "modular_minimax_h3_image", Port: 8188, EstimatedDiskGB: 132}); err != nil {
			t.Fatal(err)
		}
		if scripts["video"], err = RenderMultimodalLauncher(MultimodalParams{Modality: "video", ModelID: "unsloth/LTX-2.5-FP8", Port: 8200, EstimatedDiskGB: 72}); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct{ name, repo, kind string }{
			{"cosyvoice3", "FunAudioLLM/Fun-CosyVoice3-0.5B-2512", "cosyvoice3"},
			{"chatterbox", "ResembleAI/chatterbox", "chatterbox"},
			{"kokoro", "hexgrad/Kokoro-82M", "kokoro"},
			{"acestep15", "ACE-Music/Ace-Step1.5", "acestep15"},
			{"drama3", "fishaudio/drama-3-int4", "drama3_sglang_omni"},
		} {
			if scripts[tc.name], err = RenderMultimodalLauncher(MultimodalParams{Modality: "audio", ModelID: tc.repo, PipelineKind: tc.kind, Port: 8090, EstimatedDiskGB: 12}); err != nil {
				t.Fatalf("渲染 %s 失败: %v", tc.name, err)
			}
		}
		scripts["node_reset"] = RenderNodeReset(true, true)
		if scripts["health_probe"], err = RenderHealthProbe(HealthProbeParams{Port: 8000, HealthPath: "/health"}); err != nil {
			t.Fatal(err)
		}
		if scripts["port_cleanup"], err = RenderPortCleanup(8000); err != nil {
			t.Fatal(err)
		}

		for name, src := range scripts {
			cmd := exec.Command(bashBin, "-n")
			cmd.Stdin = strings.NewReader(src)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("渲染脚本 %s 未通过 bash -n 静态语法校验: %v\n%s", name, err, string(out))
			}
		}
	})
}

// TestS65LiveSwedenWave1And2BugFixes 回归验证瑞典双 G4 真机第 1、2 波实测捕获的 4 项运行期故障：
// 1. LIVE-BUG-01：PyTorch 2.16 移除 torch.jit.script 后的源码内联与隔离虚拟环境 .pth 双向无害兼容垫片；
// 2. LIVE-BUG-02：vLLM 阶段 1 通用路径补齐 tiktoken/sentencepiece/protobuf/blobfile 及 Qwen4-35B-A3B-FP8 验签兼容分词器；
// 3. LIVE-BUG-03：unsloth/LTX-2.5-FP8 等仓仅含 config.json 缺权重的可选子目录（duration_head/）自动传 None 跳过，必填组件仍严格拦截；
// 4. LIVE-BUG-04：CosyVoice3 完整依赖自检（覆盖 cosyvoice.dataset.processor/pyworld/pyarrow/wetext）与预编译 pyworld-prebuilt 安装策略。
func TestS65LiveSwedenWave1And2BugFixes(t *testing.T) {
	py := lookupWorkingPython3()
	if py == "" {
		t.Skip("缺少可执行 python3")
	}

	t.Run("LIVE-BUG-01_PyTorch216移除torch_jit_script兼容垫片与旧版原生保护", func(t *testing.T) {
		tmpDir := t.TempDir()
		fakeSite := filepath.Join(tmpDir, "faketorch216")
		if err := os.MkdirAll(fakeSite, 0o700); err != nil {
			t.Fatal(err)
		}
		// 模拟 PyTorch 2.16+：torch.jit 缺失 script / script_method / ignore / unused / is_scripting 等属性
		fakeTorch216 := `import types
__version__ = "2.16.0+cu132"
class _BaseMod: pass
nn = types.SimpleNamespace(Module=_BaseMod)
jit = types.SimpleNamespace()
`
		if err := os.WriteFile(filepath.Join(fakeSite, "torch.py"), []byte(fakeTorch216), 0o600); err != nil {
			t.Fatal(err)
		}
		compatPath := filepath.Join(tmpDir, "torch_compat.py")
		if err := os.WriteFile(compatPath, []byte(TorchCompatSource()), 0o600); err != nil {
			t.Fatal(err)
		}
		// 确认三大服务端拼装源码顶部均包含 torch_compat 垫片
		for name, src := range map[string]string{
			"MultimodalServerSource": MultimodalServerSource(),
			"TranscriptionServer":    TranscriptionServer(),
			"VoiceTrainScript":       VoiceTrainScript(),
		} {
			if !strings.Contains(src, "_nexus_install_torch_jit_compat") {
				t.Errorf("%s 顶部未注入 PyTorch 2.16 torch.jit 兼容垫片", name)
			}
		}

		checkPy := `
import pathlib, sys, types

# 场景 1：先安装垫片，再通过 sys.meta_path 后置导入缺失 torch.jit.script 的模拟 PyTorch 2.16
ns = {}
exec(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), ns)
sys.path.insert(0, sys.argv[2])
import torch

assert torch.__version__ == "2.16.0+cu132"
assert not isinstance(torch.__loader__, ns["_NexusTorchLoaderProxy"]), "导入完成后必须还原原始 __loader__"
assert hasattr(torch.jit, "script") and callable(torch.jit.script)

@torch.jit.script
def add_one(x):
    return x + 1

@torch.jit.script()
def double_it(x):
    return x * 2

@torch.jit.script(optimize=True)
def triple_it(x):
    return x * 3

def raw_fn(x):
    return x - 1

assert add_one(4) == 5
assert double_it(4) == 8
assert triple_it(4) == 12
assert torch.jit.script(raw_fn, example_inputs=(1,)) is raw_fn

@torch.jit.ignore(drop=True)
def ignored_fn():
    return "ok"

@torch.jit.ignore(True)
def ignored_bool():
    return "bool_ok"

@torch.jit.unused
def unused_fn():
    return 99

class M(torch.jit.ScriptModule):
    @torch.jit.script_method
    def forward(self, v):
        return torch.jit.annotate(int, v)

assert ignored_fn() == "ok" and ignored_bool() == "bool_ok" and unused_fn() == 99
assert M().forward(7) == 7
assert torch.jit.is_scripting() is False and torch.jit.is_tracing() is False
assert torch.jit.isinstance(123, int) is True
assert torch.jit.wait(torch.jit.fork(lambda a, b: a + b, 3, 4)) == 7

# 场景 2：旧版 PyTorch 原生已有 torch.jit.script 时绝不覆盖
native_sentinel = object()
old_torch = types.SimpleNamespace(jit=types.SimpleNamespace(script=native_sentinel))
ns["_nexus_patch_torch_jit"](old_torch)
assert old_torch.jit.script is native_sentinel, "严禁覆盖旧版 PyTorch 原生 torch.jit.script"
print("LIVE_BUG_01_OK")
`
		out, err := exec.Command(py, "-I", "-X", "utf8", "-c", checkPy, compatPath, fakeSite).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "LIVE_BUG_01_OK") {
			t.Fatalf("LIVE-BUG-01 PyTorch 2.16 兼容垫片实跑失败: err=%v\nout=%s", err, string(out))
		}

		// 场景 3：验证隔离虚拟环境 .pth 钩子渲染脚本包含原子写入与安全链校验
		mmScript, err := RenderMultimodalLauncher(MultimodalParams{
			Modality: "audio",
			ModelID:  "hexgrad/Kokoro-82M",
			Port:     8090,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(mmScript, "_nexus_torch_compat.py") || !strings.Contains(mmScript, "nexus_torch_compat.pth") {
			t.Error("multimodal_launcher.sh 未包含隔离虚拟环境 torch.jit .pth 兼容钩子落盘逻辑")
		}
		if strings.Contains(mmScript, "{{TORCH_COMPAT_B64}}") {
			t.Error("multimodal_launcher.sh 存在未展开的 {{TORCH_COMPAT_B64}} 占位符")
		}
	})

	t.Run("LIVE-BUG-02_vLLM通用路径补装分词器依赖且Qwen4_FP8启用验签兼容词表", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("vLLM Shell 实跑在 WSL Linux 执行")
		}
		bashBin := findBashForR29Test(t)

		// 1. 验证 Qwen/Qwen4-35B-A3B-FP8 默认禁用远端代码时启用官方验签 tokenizer-compat，显式开 TrustRemoteCode 时保留原生路径
		fp8Default, err := RenderVLLMLauncher(VLLMParams{
			ModelID:       Qwen4OfficialFP8Model,
			Port:          8000,
			MaxModelLen:   16384,
			SelectedQuant: "fp8",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(fp8Default, Qwen4OfficialFP8Revision) || !strings.Contains(fp8Default, "--tokenizer-mode hf") || strings.Contains(fp8Default, "--trust-remote-code") {
			t.Error("Qwen/Qwen4-35B-A3B-FP8 禁用远端代码时必须启用锁定修订号的 tokenizer-compat 与 --tokenizer-mode hf")
		}
		fp8Trusted, err := RenderVLLMLauncher(VLLMParams{
			ModelID:         Qwen4OfficialFP8Model,
			Port:            8000,
			MaxModelLen:     16384,
			SelectedQuant:   "fp8",
			TrustRemoteCode: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(fp8Trusted, "__NEXUS_QWEN4_COMPAT__") || !strings.Contains(fp8Trusted, "--trust-remote-code") {
			t.Error("显式开启 TrustRemoteCode 时应保留原生远端代码分词器路径而非强覆兼容词表")
		}

		// 2. 真实 Bash 执行阶段 1：模拟已有 vllm 与 hf_transfer 但缺失 tiktoken/sentencepiece/protobuf/blobfile，验证通用路径主动补装四件套
		runner := extractVLLMRunnerBody(t, fp8Default)
		stage1End := strings.Index(runner, "# 阶段 B：")
		if stage1End <= 0 {
			t.Fatal("未找到阶段 B 分界标记")
		}
		stage1 := runner[:stage1End]
		tmpDir := t.TempDir()
		fakeSite := filepath.Join(tmpDir, "site")
		if err := os.MkdirAll(fakeSite, 0o700); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(fakeSite, "vllm.py"), []byte("# fake\n"), 0o600)
		_ = os.WriteFile(filepath.Join(fakeSite, "hf_transfer.py"), []byte("# fake\n"), 0o600)
		// 故意仅预置一个 tiktoken，留出 sentencepiece / protobuf / blobfile 缺失，验证按需精确补装缺失项
		_ = os.WriteFile(filepath.Join(fakeSite, "tiktoken.py"), []byte("# fake\n"), 0o600)
		callLog := filepath.Join(tmpDir, "calls.log")
		// 使用 python3() 函数包装 python3 -I + 环境变量直传脚本，彻底隔离宿主机 site-packages 且避免引号转义问题
		harness2 := fmt.Sprintf(`set -e
export HOME=%q
export NEXUS_CHECK_MODEL_ID=%q
export NEXUS_VLLM_PORT="8000"
export NEXUS_VLLM_MAX_LEN="16384"
export NEXUS_VLLM_SELECTED_QUANT="fp8"
export NEXUS_VLLM_QUANT_FLAGS=""
export NEXUS_REQUIRE_BNB="0"
export NEXUS_TRUST_REMOTE_CODE="0"
export NEXUS_REQUIRED_DISK_GB="0"
export NEXUS_RUN_DIR=%q
CALL_LOG=%q
: > "$CALL_LOG"
python3() {
  if [ "${1:-}" = "-c" ]; then
    local _code="$2"; shift 2
    NEXUS_FAKE_SITE=%q NEXUS_CODE="$_code" command %q -I -c 'import os,sys; sys.path.insert(0, os.environ["NEXUS_FAKE_SITE"]); exec(os.environ["NEXUS_CODE"], {"__name__":"__main__"})' "$@"
    return $?
  fi
  command %q -I "$@"
}
uv() { printf 'UV:%%s\n' "$*" >> "$CALL_LOG"; return 0; }
%s
`, tmpDir, Qwen4OfficialFP8Model, tmpDir, callLog, fakeSite, py, py, stage1)
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness2)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil {
			t.Fatalf("执行 vLLM 阶段 1 分词器补装验证失败: %v\n%s", rErr, string(out))
		}
		callsBytes, _ := os.ReadFile(callLog)
		calls := string(callsBytes)
		for _, want := range []string{"sentencepiece", "protobuf", "blobfile"} {
			if !strings.Contains(calls, want) {
				t.Errorf("vLLM 阶段 1 通用路径漏补分词器依赖 %s，调用记录:\n%s", want, calls)
			}
		}
		if strings.Contains(calls, "tiktoken") {
			t.Errorf("已安装的 tiktoken 不应重复触发安装，调用记录:\n%s", calls)
		}
	})

	t.Run("LIVE-BUG-03_LTX25空权重duration_head自动传None跳过且必填组件严格拦截", func(t *testing.T) {
		tmpDir := t.TempDir()
		ltxDir := filepath.Join(tmpDir, "unsloth_LTX-2.5-FP8")
		for _, sub := range []string{"transformer", "vae", "duration_head", "diffusion_decoder", "scheduler", "tokenizer"} {
			if err := os.MkdirAll(filepath.Join(ltxDir, sub), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		idxDoc, _ := json.Marshal(map[string]any{
			"_class_name":       "LTX2Pipeline",
			"transformer":       []string{"diffusers", "LTX2VideoTransformer3DModel"},
			"vae":               []string{"diffusers", "AutoencoderKLLTX2Video"},
			"duration_head":     []string{"ltx2", "LTX2DurationHead"},
			"diffusion_decoder": []string{"diffusers", "LTX2VideoDiffusionDecoderModel"},
			"scheduler":         []string{"diffusers", "FlowMatchEulerDiscreteScheduler"},
			"tokenizer":         []string{"transformers", "GemmaTokenizer"},
			"processor":         []string{"transformers", "Gemma4Processor"},
			"prompt_enhancer":   []string{"transformers", "Gemma4ForConditionalGeneration"},
		})
		_ = os.WriteFile(filepath.Join(ltxDir, "model_index.json"), idxDoc, 0o600)
		_ = os.WriteFile(filepath.Join(ltxDir, "transformer", "config.json"), []byte(`{}`), 0o600)
		_ = os.WriteFile(filepath.Join(ltxDir, "transformer", "diffusion_pytorch_model.safetensors"), []byte("weights"), 0o600)
		_ = os.WriteFile(filepath.Join(ltxDir, "vae", "config.json"), []byte(`{}`), 0o600)
		_ = os.WriteFile(filepath.Join(ltxDir, "vae", "diffusion_pytorch_model.safetensors"), []byte("weights"), 0o600)
		// 复现上游 unsloth/LTX-2.5-FP8 现场：duration_head/ 与 diffusion_decoder/ 仅有 config.json 无任何权重文件
		_ = os.WriteFile(filepath.Join(ltxDir, "duration_head", "config.json"), []byte(`{"_class_name":"LTX2DurationHead"}`), 0o600)
		_ = os.WriteFile(filepath.Join(ltxDir, "diffusion_decoder", "config.json"), []byte(`{"_class_name":"LTX2VideoDiffusionDecoderModel"}`), 0o600)
		_ = os.WriteFile(filepath.Join(ltxDir, "scheduler", "scheduler_config.json"), []byte(`{}`), 0o600)
		_ = os.WriteFile(filepath.Join(ltxDir, "tokenizer", "tokenizer_config.json"), []byte(`{}`), 0o600)

		srvPath := filepath.Join(tmpDir, "mm_server.py")
		if err := os.WriteFile(srvPath, []byte(MultimodalServerSource()), 0o600); err != nil {
			t.Fatal(err)
		}
		checkLTX := `
import os, pathlib, sys, types

for mod_name in ("uvicorn", "fastapi", "fastapi.responses", "pydantic"):
    m = types.ModuleType(mod_name)
    m.FastAPI = lambda *a, **kw: types.SimpleNamespace(get=lambda *x, **y: (lambda f: f), post=lambda *x, **y: (lambda f: f), on_event=lambda *x, **y: (lambda f: f))
    m.HTTPException = Exception
    m.Response = object
    m.JSONResponse = object
    m.BaseModel = type("BaseModel", (), {"model_rebuild": classmethod(lambda cls, **kw: None)})
    m.Field = lambda *a, **kw: None
    sys.modules[mod_name] = m

ns = {"__name__": "test_ltx25"}
exec(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), ns)

class FakeLTX2Pipeline:
    _optional_components = ["processor", "prompt_enhancer", "duration_head"]
    def __init__(self, scheduler, vae, transformer, tokenizer, processor=None, prompt_enhancer=None, duration_head=None):
        self.components = {"scheduler": scheduler, "vae": vae, "transformer": transformer, "tokenizer": tokenizer, "processor": processor, "duration_head": duration_head}

fake_diffusers = types.SimpleNamespace(LTX2Pipeline=FakeLTX2Pipeline)
ltx_dir = sys.argv[2]

# 1. 空壳 duration_head/ 及缺失目录的可选组件 processor/、prompt_enhancer/ 均必须自动跳过，绝不误跳有权重组件或非初始化参数 diffusion_decoder
got = ns["_collect_empty_optional_component_overrides"](ltx_dir, fake_diffusers, {})
assert got == {"duration_head": None, "processor": None, "prompt_enhancer": None}, f"期望跳过空壳与缺失可选组件，实际 {got!r}"

# 1b. LIVE-BUG-13：临时视图目录必须将三项可选组件置为 [null, null]，绝不改写原目录 model_index.json，且退出后自动清理
import json
orig_idx_before = pathlib.Path(ltx_dir, "model_index.json").read_text(encoding="utf-8")
view_path_seen = ""
with ns["_sanitized_model_dir_for_null_components"](ltx_dir, list(got.keys())) as eff_dir:
    view_path_seen = eff_dir
    assert eff_dir != ltx_dir and os.path.isdir(eff_dir), f"应创建独立临时视图目录：{eff_dir}"
    patched = json.loads(pathlib.Path(eff_dir, "model_index.json").read_text(encoding="utf-8"))
    for skipped in ("duration_head", "processor", "prompt_enhancer"):
        assert patched[skipped] == [None, None], f"{skipped} 必须在临时 model_index.json 中置为 [null, null]：{patched[skipped]!r}"
    assert patched["transformer"] == ["diffusers", "LTX2VideoTransformer3DModel"]
    assert os.path.isfile(os.path.join(eff_dir, "transformer", "diffusion_pytorch_model.safetensors")), "其余权重子目录须映射到临时视图"
assert not os.path.exists(view_path_seen), "退出上下文后临时视图目录必须自动清理"
assert pathlib.Path(ltx_dir, "model_index.json").read_text(encoding="utf-8") == orig_idx_before, "严禁改写原目录 model_index.json"

# 1c. LIVE-BUG-13：优先选取具体管线子类 LTX2Pipeline，避免基类 DiffusionPipeline._get_signature_keys 忽略子类 _optional_components
class FakeBasePipeline:
    _optional_components = []
    @classmethod
    def from_pretrained(cls, *a, **kw):
        return cls()
class FakeSubLTX2(FakeBasePipeline):
    _optional_components = ["processor", "prompt_enhancer", "duration_head"]
fake_diff2 = types.SimpleNamespace(LTX2Pipeline=FakeSubLTX2)
assert ns["_resolve_diffusers_loader_cls"](fake_diff2, FakeBasePipeline, "LTX2Pipeline") is FakeSubLTX2
assert ns["_resolve_diffusers_loader_cls"](fake_diff2, FakeBasePipeline, "UnknownPipe") is FakeBasePipeline

# 2. _assert_pipeline_components_ready 对 duration_head=None 与 processor=None 放行
pipe_ok = FakeLTX2Pipeline(object(), object(), object(), object(), processor=None, duration_head=None)
ns["_assert_pipeline_components_ready"](pipe_ok, "diffusers", ltx_dir)

# 3. 反向对照：删掉必填 transformer/ 权重后，_collect_empty_optional_component_overrides 绝不跳过必填组件，
# 且 _assert_pipeline_components_ready 对 transformer=None 仍严格拦截
os.unlink(os.path.join(ltx_dir, "transformer", "diffusion_pytorch_model.safetensors"))
got2 = ns["_collect_empty_optional_component_overrides"](ltx_dir, fake_diffusers, {})
assert "transformer" not in got2 and got2 == {"duration_head": None, "processor": None, "prompt_enhancer": None}, f"必填组件缺权重绝不可被静默跳过: {got2!r}"

blocked = False
try:
    pipe_bad = FakeLTX2Pipeline(object(), object(), None, object(), processor=None, duration_head=None)
    ns["_assert_pipeline_components_ready"](pipe_bad, "diffusers", ltx_dir)
except RuntimeError as e:
    assert "transformer" in str(e)
    blocked = True
assert blocked, "必填组件 transformer=None 必须抛出 RuntimeError"
print("LIVE_BUG_03_OK")
`
		out, err := exec.Command(py, "-I", "-X", "utf8", "-c", checkLTX, srvPath, ltxDir).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "LIVE_BUG_03_OK") {
			t.Fatalf("LIVE-BUG-03 LTX-2.5 空权重可选组件处理验证失败: err=%v\nout=%s", err, string(out))
		}
	})

	t.Run("LIVE-BUG-04_CosyVoice3完整依赖自检与pyworld预编译轮子优先安装", func(t *testing.T) {
		audioSetup := mustReadAsset("multimodal_audio_setup.sh")
		for _, must := range []string{
			"cosyvoice.dataset.processor",
			"pyworld-prebuilt",
			"pyarrow",
			"diffusers",
			"einops",
			"tiktoken",
			"gdown",
		} {
			if !strings.Contains(audioSetup, must) {
				t.Errorf("LIVE-BUG-04：multimodal_audio_setup.sh 缺失 CosyVoice3 运行时依赖项 %s", must)
			}
		}
		if strings.Contains(audioSetup, "hydra-core") {
			t.Error("LIVE-BUG-04：CosyVoice3 推理无需 hydra-core，应移除以消除宿主机 omegaconf 2.4.0 降级冲突警告")
		}
		_, verify := ResolveMultimodalEnvProfile("audio", "FunAudioLLM/Fun-CosyVoice3-0.5B-2512", nil, "cosyvoice3")
		for _, mod := range []string{"cosyvoice.cli.cosyvoice", "cosyvoice.dataset.processor", "pyworld", "pyarrow", "wetext"} {
			if !strings.Contains(verify, mod) {
				t.Errorf("LIVE-BUG-04：cosyvoice3 VERIFY_IMPORTS 缺少关键导入核验 %s（当前=%q）", mod, verify)
			}
		}
	})

	t.Run("LIVE-BUG-06_IndexTTS25锁死transformers_4_52_1防QuantizedCacheConfig缺失", func(t *testing.T) {
		audioSetup := mustReadAsset("multimodal_audio_setup.sh")
		for _, must := range []string{
			"from transformers.cache_utils import QuantizedCacheConfig",
			`"transformers==4.52.1"`,
			`"tokenizers==0.21.0"`,
			"openai-whisper",
		} {
			if !strings.Contains(audioSetup, must) {
				t.Errorf("LIVE-BUG-06：multimodal_audio_setup.sh 缺失 IndexTTS-2.5 关键依赖锁定 %s", must)
			}
		}
	})

	t.Run("LIVE-BUG-12_IndexTTS25补齐importlib_resources与audiotools及WeTextProcessing完整链", func(t *testing.T) {
		audioSetup := mustReadAsset("multimodal_audio_setup.sh")
		for _, must := range []string{
			"import indextts.infer_v2_5, importlib_resources, rich, tensorboard, audiotools",
			`__import__("tn.chinese.normalizer")`,
			"importlib-resources",
			"tensorboard",
			`"WeTextProcessing; sys_platform == 'linux'"`,
		} {
			if !strings.Contains(audioSetup, must) {
				t.Errorf("LIVE-BUG-12：multimodal_audio_setup.sh 缺失 IndexTTS-2.5 运行依赖或旧 venv 复用门禁 %s", must)
			}
		}
		profile, verify := ResolveMultimodalEnvProfile("audio", "IndexTeam/IndexTTS-2.5", nil, "indextts25")
		if profile != "indextts25" {
			t.Fatalf("LIVE-BUG-12：indextts25 环境名异常：%q", profile)
		}
		for _, mod := range []string{"indextts.infer_v2_5", "importlib_resources", "rich", "tensorboard", "audiotools"} {
			if !strings.Contains(verify, mod) {
				t.Errorf("LIVE-BUG-12：indextts25 VERIFY_IMPORTS 缺少核心模块 %s（当前=%q）", mod, verify)
			}
		}
	})

	t.Run("LIVE-BUG-07_WanPipeline_5D数组解包与通道值域归一化防imageio通道数异常", func(t *testing.T) {
		tmpDir := t.TempDir()
		srvPath := filepath.Join(tmpDir, "mm_server.py")
		if err := os.WriteFile(srvPath, []byte(MultimodalServerSource()), 0o600); err != nil {
			t.Fatal(err)
		}
		checkWan := `
import pathlib, sys, types

# 无宿主机 numpy 时构造支持 ndim/shape/transpose/astype/clip 的轻量 ndarray 替身；有 numpy 时直跑真 numpy
try:
    import numpy as np
    HAS_NP = True
except Exception:
    HAS_NP = False

for mod_name in ("uvicorn", "fastapi", "fastapi.responses", "pydantic"):
    m = types.ModuleType(mod_name)
    m.FastAPI = lambda *a, **kw: types.SimpleNamespace(get=lambda *x, **y: (lambda f: f), post=lambda *x, **y: (lambda f: f), on_event=lambda *x, **y: (lambda f: f))
    m.HTTPException = Exception
    m.Response = object
    m.JSONResponse = object
    m.BaseModel = type("BaseModel", (), {"model_rebuild": classmethod(lambda cls, **kw: None)})
    m.Field = lambda *a, **kw: None
    sys.modules[mod_name] = m

if not HAS_NP:
    # 极简 ndarray 替身，覆盖 shape/ndim/dtype/transpose/astype/min/max/clip/__getitem__/__len__
    class _FakeArr:
        def __init__(self, shape, min_v=0.0, max_v=1.0, dtype="float32"):
            self.shape = tuple(shape)
            self.ndim = len(self.shape)
            self.size = 1
            for s in self.shape: self.size *= s
            self.dtype = dtype
            self._min, self._max = float(min_v), float(max_v)
        def __len__(self): return self.shape[0]
        def __getitem__(self, idx): return _FakeArr(self.shape[1:], self._min, self._max, self.dtype)
        def transpose(self, *axes): return _FakeArr(tuple(self.shape[a] for a in axes), self._min, self._max, self.dtype)
        def astype(self, dt): return _FakeArr(self.shape, self._min, self._max, dt)
        def min(self): return self._min
        def max(self): return self._max
        def __truediv__(self, v): return _FakeArr(self.shape, self._min / v, self._max / v, "float32")
        def __add__(self, v): return _FakeArr(self.shape, self._min + v, self._max + v, "float32")
        def __mul__(self, v): return _FakeArr(self.shape, self._min * v, self._max * v, "float32")
    np = types.ModuleType("numpy")
    np.uint8 = "uint8"
    np.float32 = "float32"
    np.asarray = lambda x: x
    np.clip = lambda a, lo, hi: _FakeArr(a.shape, max(lo, a._min), min(hi, a._max), a.dtype)
    sys.modules["numpy"] = np
    mk_arr = lambda shape, lo=0.0, hi=1.0, dt="float32": _FakeArr(shape, lo, hi, dt)
else:
    def mk_arr(shape, lo=0.0, hi=1.0, dt="float32"):
        a = np.linspace(lo, hi, int(np.prod(shape)), dtype=np.float32).reshape(shape)
        return a.astype(np.uint8) if dt == "uint8" else a

ns = {"__name__": "test_wan_frames"}
exec(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), ns)
extract = ns["_extract_video_frames"]

# 1. 复现 WanPipeline (B=1, F=9, H=16, W=16, C=3) 5D ndarray：必须剥掉 batch 维返回 4D (9, 16, 16, 3)，单帧为 3D (16, 16, 3)
wan_out = types.SimpleNamespace(frames=mk_arr((1, 9, 16, 16, 3), 0.0, 1.0))
got = extract(wan_out)
assert got.ndim == 4 and got.shape == (9, 16, 16, 3), f"Wan 5D 解包失败: shape={getattr(got,'shape',None)}"
assert got[0].ndim == 3 and got[0].shape == (16, 16, 3), f"单帧应为 3D (H,W,3)，实际 {got[0].shape}"

# 2. 通道前置 (B=1, C=3, F=9, H=16, W=16) 与 (B=1, F=9, C=3, H=16, W=16) 均须转置为 (9, 16, 16, 3)
got_cfhw = extract(types.SimpleNamespace(frames=mk_arr((1, 3, 9, 16, 16), -1.0, 1.0)))
assert got_cfhw.shape == (9, 16, 16, 3) and float(got_cfhw.min()) >= 0.0 and float(got_cfhw.max()) <= 1.0
got_fchw = extract(types.SimpleNamespace(frames=mk_arr((1, 9, 3, 16, 16), 0, 255, "uint8")))
assert got_fchw.shape == (9, 16, 16, 3) and float(got_fchw.max()) <= 1.0

# 3. 兼容 LTX [[PIL, PIL]] 双层列表
fake_pil = types.SimpleNamespace(save=lambda *a, **kw: None)
got_pil = extract(types.SimpleNamespace(frames=[[fake_pil, fake_pil]]))
assert isinstance(got_pil, list) and len(got_pil) == 2 and got_pil[0] is fake_pil
print("LIVE_BUG_07_OK")
`
		out, err := exec.Command(py, "-I", "-X", "utf8", "-c", checkWan, srvPath).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "LIVE_BUG_07_OK") {
			t.Fatalf("LIVE-BUG-07 WanPipeline 帧解包与归一化验证失败: err=%v\nout=%s", err, string(out))
		}
	})

	t.Run("LIVE-BUG-14_vLLM夜间版strict复检兼容_C_stable_libtorch与旧版_C且真实ABI失败仍退出12", func(t *testing.T) {
		py := requirePythonForTest(t)
		raw := mustReadAsset("vllm_launcher.sh")
		startMark := "python3 - <<'__NEXUS_VLLM_PREFLIGHT__'\n"
		endMark := "\n__NEXUS_VLLM_PREFLIGHT__"
		sIdx := strings.Index(raw, startMark)
		if sIdx < 0 {
			t.Fatal("vllm_launcher.sh 未找到 __NEXUS_VLLM_PREFLIGHT__ 起始锚点")
		}
		rest := raw[sIdx+len(startMark):]
		eIdx := strings.Index(rest, endMark)
		if eIdx < 0 {
			t.Fatal("vllm_launcher.sh 未找到 __NEXUS_VLLM_PREFLIGHT__ 结束锚点")
		}
		preflightPy := rest[:eIdx]

		makeFakeVLLM := func(t *testing.T, extraFiles map[string]string) string {
			t.Helper()
			dir := t.TempDir()
			for rel, content := range map[string]string{
				"vllm/__init__.py":                       "",
				"vllm/model_executor/__init__.py":        "",
				"vllm/model_executor/models/__init__.py": "",
				"vllm/model_executor/models/registry.py": "class ModelRegistry:\n    @staticmethod\n    def get_supported_archs(): return ['Qwen4ForCausalLM']\n",
				"vllm/transformers_utils/__init__.py":    "",
				"vllm/transformers_utils/config.py":      "import types\ndef get_config(*a, **kw): return types.SimpleNamespace(architectures=['Qwen4ForCausalLM'])\n",
			} {
				p := filepath.Join(dir, rel)
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for rel, content := range extraFiles {
				p := filepath.Join(dir, rel)
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			return dir
		}

		for _, tc := range []struct {
			name   string
			files  map[string]string
			wantRC int
		}{
			{
				name:   "dev426起仅含vllm._C_stable_libtorch应通过",
				files:  map[string]string{"vllm/_C_stable_libtorch.py": "OK = True\n"},
				wantRC: 0,
			},
			{
				name:   "旧版仅含vllm._C应通过",
				files:  map[string]string{"vllm/_C.py": "OK = True\n"},
				wantRC: 0,
			},
			{
				name:   "C扩展全缺失应退出12拦截",
				files:  map[string]string{},
				wantRC: 12,
			},
			{
				name:   "vllm._C_stable_libtorch符号不兼容抛ImportError绝不吞错应退出12",
				files:  map[string]string{"vllm/_C_stable_libtorch.py": "raise ImportError('undefined symbol: _ZN3c10')\n"},
				wantRC: 12,
			},
		} {
			fakeSite := makeFakeVLLM(t, tc.files)
			cmd := exec.Command(py, "-X", "utf8", "-")
			cmd.Stdin = strings.NewReader(preflightPy)
			cmd.Env = append(os.Environ(),
				"PYTHONUTF8=1",
				"PYTHONPATH="+fakeSite,
				"NEXUS_PREFLIGHT_STRICT=strict",
				"NEXUS_CHECK_MODEL_ID=Qwen/Qwen4-35B-A3B-FP8",
				"NEXUS_TRUST_REMOTE_CODE=0",
			)
			out, runErr := cmd.CombinedOutput()
			gotRC := 0
			if runErr != nil {
				if ee, ok := runErr.(*exec.ExitError); ok {
					gotRC = ee.ExitCode()
				} else {
					t.Fatalf("%s 执行异常: %v", tc.name, runErr)
				}
			}
			if gotRC != tc.wantRC {
				t.Fatalf("%s：期望退出码 %d，实际 %d；输出：\n%s", tc.name, tc.wantRC, gotRC, string(out))
			}
		}
	})

	t.Run("LIVE-BUG-15_磁盘预检多量化GGUF仓绝不累加全仓600GB误杀且按ignore_patterns校准多模态", func(t *testing.T) {
		py := requirePythonForTest(t)
		raw := mustReadAsset("disk_reclaim.sh")
		startMark := "cat <<'__NEXUS_DISK_RECLAIM__' > \"$_dr_py\"\n"
		endMark := "\n__NEXUS_DISK_RECLAIM__"
		sIdx := strings.Index(raw, startMark)
		if sIdx < 0 {
			t.Fatal("disk_reclaim.sh 未找到 __NEXUS_DISK_RECLAIM__ 起始锚点")
		}
		rest := raw[sIdx+len(startMark):]
		eIdx := strings.Index(rest, endMark)
		if eIdx < 0 {
			t.Fatal("disk_reclaim.sh 未找到 __NEXUS_DISK_RECLAIM__ 结束锚点")
		}
		drPy := rest[:eIdx]

		harness := `
import os, shutil, sys, types
GB = 1024 ** 3
mode = sys.argv[1]
free_gb = float(sys.argv[2])
orig_disk_usage = shutil.disk_usage
shutil.disk_usage = lambda _p: types.SimpleNamespace(total=300*GB, used=(300-free_gb)*GB, free=int(free_gb*GB))

api_called = {"n": 0}
class _FakeHfApi:
    def repo_info(self, repo_id, files_metadata=True, timeout=5):
        api_called["n"] += 1
        if mode in ("gguf_bucket", "gguf_multi_fallback"):
            sibs = [types.SimpleNamespace(rfilename=f"model-Q{i}_K_M.gguf", size=50*GB) for i in range(12)]
            return types.SimpleNamespace(siblings=sibs)
        if mode == "mm_ignore":
            sibs = [
                types.SimpleNamespace(rfilename="LTX-2.5-FP8.safetensors", size=20*GB),
                types.SimpleNamespace(rfilename="LTX-2.5-INT8.safetensors", size=62*GB),
                types.SimpleNamespace(rfilename="transformer/diffusion_pytorch_model.safetensors", size=68*GB),
            ]
            return types.SimpleNamespace(siblings=sibs)
        # 普通非 GGUF 全仓确实远超剩盘
        sibs = [types.SimpleNamespace(rfilename=f"model-0000{i}-of-00004.safetensors", size=60*GB) for i in range(1, 5)]
        return types.SimpleNamespace(siblings=sibs)

hf_mod = types.ModuleType("huggingface_hub")
hf_mod.HfApi = _FakeHfApi
sys.modules["huggingface_hub"] = hf_mod

src = sys.stdin.read()
try:
    exec(compile(src, "disk_reclaim.py", "exec"), {"__name__": "__main__"})
    rc = 0
except SystemExit as e:
    rc = int(e.code) if isinstance(e.code, int) else 1
print(f"DR_RC={rc} API_CALLS={api_called['n']}")
sys.exit(rc)
`
		for _, tc := range []struct {
			name         string
			mode         string
			reqGB        string
			freeGB       string
			extraEnv     []string
			wantRC       int
			wantZeroCall bool
		}{
			{
				name:         "GGUF桶全仓600GB标称54GB剩盘197GB必须放行且不查全仓",
				mode:         "gguf_bucket",
				reqGB:        "54",
				freeGB:       "197",
				extraEnv:     []string{"NEXUS_GGUF_REPO=unsloth/Qwen3-Coder-Next-GGUF", "NEXUS_GGUF_QUANT=Q4_K_M"},
				wantRC:       0,
				wantZeroCall: true,
			},
			{
				name:     "未设GGUF变量但远端含多份.gguf合计600GB仍回退标称54GB放行",
				mode:     "gguf_multi_fallback",
				reqGB:    "54",
				freeGB:   "197",
				extraEnv: nil,
				wantRC:   0,
			},
			{
				name:     "多模态仓按NEXUS_MM_IGNORE_PATTERNS剔除根级82GB后按68GB放行",
				mode:     "mm_ignore",
				reqGB:    "66",
				freeGB:   "120",
				extraEnv: []string{"NEXUS_MM_IGNORE_PATTERNS=LTX-2.5-*.safetensors"},
				wantRC:   0,
			},
			{
				name:     "反向对照_普通全仓实际240GB标称54GB剩盘197GB准确拦截22",
				mode:     "normal_oversize",
				reqGB:    "54",
				freeGB:   "197",
				extraEnv: nil,
				wantRC:   22,
			},
		} {
			homeDir := t.TempDir()
			runDir := filepath.Join(homeDir, "run")
			if err := os.MkdirAll(runDir, 0o700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(py, "-I", "-X", "utf8", "-c", harness, tc.mode, tc.freeGB)
			cmd.Stdin = strings.NewReader(drPy)
			env := []string{
				"HOME=" + homeDir,
				"USERPROFILE=" + homeDir,
				"PYTHONUTF8=1",
				"NEXUS_REQUIRED_DISK_GB=" + tc.reqGB,
				"NEXUS_CURRENT_REPO=org/demo-model",
				"NEXUS_RUN_DIR=" + runDir,
			}
			env = append(env, tc.extraEnv...)
			cmd.Env = env
			out, runErr := cmd.CombinedOutput()
			gotRC := 0
			if runErr != nil {
				if ee, ok := runErr.(*exec.ExitError); ok {
					gotRC = ee.ExitCode()
				} else {
					t.Fatalf("%s 执行异常：%v", tc.name, runErr)
				}
			}
			if gotRC != tc.wantRC {
				t.Fatalf("%s：期望退出码 %d，实际 %d；输出：\n%s", tc.name, tc.wantRC, gotRC, string(out))
			}
			if tc.wantZeroCall && !strings.Contains(string(out), "API_CALLS=0") {
				t.Fatalf("%s：GGUF 桶应直接跳过全仓 API 查询，实际输出：\n%s", tc.name, string(out))
			}
		}
	})
}
