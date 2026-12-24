package runtimes

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestSwarm20261224ComfyUIPinnedPackagesCheckWithFakeInstaller 使用假安装器实跑 multimodal_ext_setup.sh 的 ComfyUI 依赖段，
// 覆盖 6 类场景：
// 1. frontend 存在但 templates 缺失 -> 必须触发补装并传入 Torch CUDA 约束文件；
// 2. frontend 存在但 docs 缺失 -> 必须触发补装并传入 Torch CUDA 约束文件；
// 3. 三包均存在但版本不符 -> 必须触发补装校准为固定版本并保留 Torch CUDA 约束；
// 4. 全新安装（三包全缺） -> 必须触发补装全部固定版本并保留 Torch CUDA 约束；
// 5. 三包与运行依赖版本完全匹配 -> 必须跳过 pip install（幂等零调用）；
// 6. 安装后 torch CUDA 遭破坏 -> 必须触发严重拦截非零退出。
func TestSwarm20261224ComfyUIPinnedPackagesCheckWithFakeInstaller(t *testing.T) {
	bashBin := findBashForR29Test(t)
	pyBin := requirePythonForTest(t)

	extRaw := mustReadAsset("multimodal_ext_setup.sh")
	startMarker := "# 阶段 A.6："
	startIdx := strings.Index(extRaw, startMarker)
	if startIdx < 0 {
		t.Fatalf("multimodal_ext_setup.sh 未找到 %q 段落", startMarker)
	}
	comfyBlock := strings.TrimSpace(extRaw[startIdx:])
	// 去掉最外层 image/video if 的收尾 fi，以便单独执行阶段 A.6。
	if strings.HasSuffix(comfyBlock, "\nfi") {
		comfyBlock = strings.TrimSuffix(comfyBlock, "\nfi")
	}

	const (
		wantFrontendVer  = "1.62.3"
		wantTemplatesVer = "0.11.144"
		wantDocsVer      = "0.5.21"
	)

	// 构造假 site-packages（真实可 import 的模块 + 标准 .dist-info/METADATA 供 importlib.metadata.version 读取）。
	writeFakePkg := func(t *testing.T, siteDir, distName, modName, version, body string) {
		t.Helper()
		if body == "" {
			body = fmt.Sprintf("__version__ = %q\n", version)
		}
		if err := os.WriteFile(filepath.Join(siteDir, modName+".py"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		distDir := filepath.Join(siteDir, strings.ReplaceAll(distName, "-", "_")+"-"+version+".dist-info")
		if err := os.MkdirAll(distDir, 0o700); err != nil {
			t.Fatal(err)
		}
		meta := fmt.Sprintf("Metadata-Version: 2.1\nName: %s\nVersion: %s\n", distName, version)
		if err := os.WriteFile(filepath.Join(distDir, "METADATA"), []byte(meta), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	type scenario struct {
		name             string
		frontendVer      string
		templatesVer     string
		docsVer          string
		corruptTorchCUDA bool
		wantPipCalled    bool
		wantFail         bool
	}

	scenarios := []scenario{
		{
			name:          "frontend存在但templates缺失必须补装",
			frontendVer:   wantFrontendVer,
			templatesVer:  "",
			docsVer:       wantDocsVer,
			wantPipCalled: true,
		},
		{
			name:          "frontend存在但docs缺失必须补装",
			frontendVer:   wantFrontendVer,
			templatesVer:  wantTemplatesVer,
			docsVer:       "",
			wantPipCalled: true,
		},
		{
			name:          "三包存在但frontend版本不符必须重装校准",
			frontendVer:   "1.60.0",
			templatesVer:  wantTemplatesVer,
			docsVer:       wantDocsVer,
			wantPipCalled: true,
		},
		{
			name:          "三包存在但templates版本不符必须重装校准",
			frontendVer:   wantFrontendVer,
			templatesVer:  "0.11.100",
			docsVer:       wantDocsVer,
			wantPipCalled: true,
		},
		{
			name:          "三包存在但docs版本不符必须重装校准",
			frontendVer:   wantFrontendVer,
			templatesVer:  wantTemplatesVer,
			docsVer:       "0.5.10",
			wantPipCalled: true,
		},
		{
			name:          "全新安装三包全缺必须补装",
			frontendVer:   "",
			templatesVer:  "",
			docsVer:       "",
			wantPipCalled: true,
		},
		{
			name:          "三包及运行依赖版本完全匹配时跳过补装",
			frontendVer:   wantFrontendVer,
			templatesVer:  wantTemplatesVer,
			docsVer:       wantDocsVer,
			wantPipCalled: false,
		},
		{
			name:             "假安装器破坏TorchCUDA约束后必须拦截报错",
			frontendVer:      wantFrontendVer,
			templatesVer:     "",
			docsVer:          wantDocsVer,
			corruptTorchCUDA: true,
			wantPipCalled:    true,
			wantFail:         true,
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			tmp := t.TempDir()
			runDir := filepath.Join(tmp, "run")
			siteDir := filepath.Join(tmp, "site")
			binDir := filepath.Join(tmp, "bin")
			comfyDir := filepath.Join(runDir, "repos", "ComfyUI-9e2af42e81a5e005aa369e19a37f42cc5cf0fe12")
			for _, d := range []string{runDir, siteDir, binDir, comfyDir} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(comfyDir, "main.py"), []byte("# stub\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			// 预置 CUDA torch / torchvision / torchaudio 及非静态包运行依赖。
			torchBody := "class _Cuda:\n    @staticmethod\n    def is_available(): return True\ncuda = _Cuda()\n__version__ = '2.6.0+cu124'\n"
			writeFakePkg(t, siteDir, "torch", "torch", "2.6.0+cu124", torchBody)
			writeFakePkg(t, siteDir, "torchvision", "torchvision", "0.21.0+cu124", "")
			writeFakePkg(t, siteDir, "torchaudio", "torchaudio", "2.6.0+cu124", "")
			baseDeps := [][3]string{
				{"comfy-kitchen", "comfy_kitchen", "0.2.45"},
				{"comfy-aimdo", "comfy_aimdo", "0.6.2"},
				{"torchsde", "torchsde", "0.2.6"},
				{"numpy", "numpy", "2.1.0"},
				{"einops", "einops", "0.8.0"},
				{"transformers", "transformers", "4.52.0"},
				{"tokenizers", "tokenizers", "0.22.2"},
				{"sentencepiece", "sentencepiece", "0.2.0"},
				{"safetensors", "safetensors", "0.5.0"},
				{"aiohttp", "aiohttp", "3.11.10"},
				{"yarl", "yarl", "1.18.3"},
				{"pyyaml", "yaml", "6.0.2"},
				{"Pillow", "PIL", "11.0.0"},
				{"scipy", "scipy", "1.15.0"},
				{"tqdm", "tqdm", "4.67.1"},
				{"psutil", "psutil", "6.1.0"},
				{"alembic", "alembic", "1.14.0"},
				{"SQLAlchemy", "sqlalchemy", "2.0.36"},
				{"filelock", "filelock", "3.16.1"},
				{"av", "av", "17.1.0"},
				{"requests", "requests", "2.32.3"},
				{"simpleeval", "simpleeval", "1.0.3"},
				{"blake3", "blake3", "1.0.1"},
				{"kornia", "kornia", "0.7.4"},
				{"spandrel", "spandrel", "0.4.1"},
				{"pydantic", "pydantic", "2.10.0"},
				{"pydantic-settings", "pydantic_settings", "2.7.0"},
			}
			for _, dep := range baseDeps {
				writeFakePkg(t, siteDir, dep[0], dep[1], dep[2], "")
			}
			if sc.frontendVer != "" {
				writeFakePkg(t, siteDir, "comfyui-frontend-package", "comfyui_frontend_package", sc.frontendVer, "")
			}
			if sc.templatesVer != "" {
				writeFakePkg(t, siteDir, "comfyui-workflow-templates", "comfyui_workflow_templates", sc.templatesVer, "")
			}
			if sc.docsVer != "" {
				writeFakePkg(t, siteDir, "comfyui-embedded-docs", "comfyui_embedded_docs", sc.docsVer, "")
			}

			pipLog := filepath.Join(tmp, "pip_args.txt")
			cfileDump := filepath.Join(tmp, "constraints_seen.txt")
			fakePipPy := filepath.Join(tmp, "fake_pip.py")
			corruptFlag := "0"
			if sc.corruptTorchCUDA {
				corruptFlag = "1"
			}
			fakePipSrc := `import os, shutil, sys
from pathlib import Path

args = sys.argv[1:]
Path(os.environ["FAKE_PIP_LOG"]).write_text("\n".join(args) + "\n", encoding="utf-8")
cfile = ""
for i, a in enumerate(args):
    if a == "-c" and i + 1 < len(args):
        cfile = args[i + 1]
        break
if cfile and Path(cfile).exists():
    Path(os.environ["FAKE_CFILE_DUMP"]).write_text(Path(cfile).read_text(encoding="utf-8"), encoding="utf-8")

site = Path(os.environ["FAKE_SITE_DIR"])
# 将形如 name==ver 的包写入假 site-packages（含 .dist-info/METADATA），验证安装后版本校验与导入均通过。
for a in args:
    if "==" in a and not a.startswith("-"):
        dist, ver = a.split("==", 1)
        mod = dist.replace("-", "_")
        for old in site.glob(f"{mod}-*.dist-info"):
            shutil.rmtree(old, ignore_errors=True)
        (site / f"{mod}.py").write_text(f"__version__ = {ver!r}\n", encoding="utf-8")
        dd = site / f"{mod}-{ver}.dist-info"
        dd.mkdir(parents=True, exist_ok=True)
        (dd / "METADATA").write_text(f"Metadata-Version: 2.1\nName: {dist}\nVersion: {ver}\n", encoding="utf-8")

if os.environ.get("FAKE_CORRUPT_TORCH") == "1":
    (site / "torch.py").write_text("class _Cuda:\n    @staticmethod\n    def is_available(): return False\ncuda = _Cuda()\n__version__ = '2.6.0+cpu'\n", encoding="utf-8")
    sys.exit(0)
`
			if err := os.WriteFile(fakePipPy, []byte(fakePipSrc), 0o600); err != nil {
				t.Fatal(err)
			}

			// 假 python 包装器：拦截 `-m pip install` 走 fake_pip.py，其余命令（检查脚本、生成约束、torch CUDA 核验）交真实 Python 执行。
			fakePyBin := filepath.Join(binDir, "fake_python.sh")
			fakePySh := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
export PYTHONPATH=%q
if [ "${1:-}" = "-m" ] && [ "${2:-}" = "pip" ] && [ "${3:-}" = "install" ]; then
  shift 3
  exec %q %q "$@"
fi
exec %q "$@"
`, siteDir, toPOSIXPathForBash(pyBin), fakePipPy, toPOSIXPathForBash(pyBin))
			if err := os.WriteFile(fakePyBin, []byte(fakePySh), 0o700); err != nil {
				t.Fatal(err)
			}

			// 假 git 包装器：直接返回固定修订版，避免任何真实网络访问。
			fakeGit := filepath.Join(binDir, "git")
			fakeGitSh := "#!/usr/bin/env bash\necho '9e2af42e81a5e005aa369e19a37f42cc5cf0fe12'\n"
			if err := os.WriteFile(fakeGit, []byte(fakeGitSh), 0o700); err != nil {
				t.Fatal(err)
			}

			harness := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
export PATH="%s:$PATH"
export NEXUS_RUN_DIR=%q
export NEXUS_MM_PIPELINE_KIND="comfy_ming_image"
export NEXUS_MM_REPO="Comfy-Org/Ming-Image"
export NEXUS_MM_PY=%q
export NEXUS_TORCH_CUDA_BEFORE="1"
export NEXUS_TORCH_VER="2.6.0+cu124"
export FAKE_PIP_LOG=%q
export FAKE_CFILE_DUMP=%q
export FAKE_SITE_DIR=%q
export FAKE_CORRUPT_TORCH=%q
_nexus_mm_dir_usable() { return 1; }
%s
`, toPOSIXPathForBash(binDir), toPOSIXPathForBash(runDir), toPOSIXPathForBash(fakePyBin),
				pipLog, cfileDump, siteDir, corruptFlag, comfyBlock)

			harnessPath := filepath.Join(tmp, "run_comfy_check.sh")
			if err := os.WriteFile(harnessPath, []byte(harness), 0o700); err != nil {
				t.Fatal(err)
			}

			cmd := exec.Command(bashBin, "--noprofile", "--norc", toPOSIXPathForBash(harnessPath))
			out, runErr := cmd.CombinedOutput()
			if sc.wantFail {
				if runErr == nil {
					t.Fatalf("预期破坏 Torch CUDA 后脚本报错退出，却成功返回 0：\n%s", string(out))
				}
				if !strings.Contains(string(out), "torch CUDA 异常") {
					t.Fatalf("预期包含 Torch CUDA 拦截提示，实际输出：\n%s", string(out))
				}
				return
			}
			if runErr != nil {
				t.Fatalf("脚本执行失败 err=%v：\n%s", runErr, string(out))
			}

			pipArgsBytes, statErr := os.ReadFile(pipLog)
			pipCalled := statErr == nil
			if pipCalled != sc.wantPipCalled {
				t.Fatalf("假 pip 调用状态不符：gotCalled=%v wantCalled=%v\nout=%s", pipCalled, sc.wantPipCalled, string(out))
			}
			if sc.wantPipCalled {
				pipArgs := string(pipArgsBytes)
				for _, wantPin := range []string{
					"comfyui-frontend-package==" + wantFrontendVer,
					"comfyui-workflow-templates==" + wantTemplatesVer,
					"comfyui-embedded-docs==" + wantDocsVer,
				} {
					if !strings.Contains(pipArgs, wantPin) {
						t.Fatalf("pip install 参数缺少固定版本包 %q：\n%s", wantPin, pipArgs)
					}
				}
				cfileBytes, cErr := os.ReadFile(cfileDump)
				if cErr != nil {
					t.Fatalf("未向 pip install 传入 Torch 约束文件 (-c)：%v", cErr)
				}
				cStr := string(cfileBytes)
				for _, wantConstraint := range []string{"torch==2.6.0+cu124", "torchvision==0.21.0+cu124", "torchaudio==2.6.0+cu124"} {
					if !strings.Contains(cStr, wantConstraint) {
						t.Fatalf("Torch CUDA 约束文件缺少 %q：\n%s", wantConstraint, cStr)
					}
				}
			}
		})
	}
}
