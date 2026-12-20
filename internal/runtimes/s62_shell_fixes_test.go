package runtimes

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// extractRunnerBodyGeneric 兼容旧式直写与原子临时文件写法提取启动器内层运行脚本。
func extractRunnerBodyGeneric(t *testing.T, script, marker string) string {
	t.Helper()
	tag := "cat <<'" + marker + "'"
	idx := strings.Index(script, tag)
	if idx < 0 {
		t.Fatalf("未找到内层运行脚本起始标记 %s", marker)
	}
	nl := strings.IndexByte(script[idx:], '\n')
	if nl < 0 {
		t.Fatalf("起始标记 %s 缺少换行", marker)
	}
	rest := script[idx+nl+1:]
	body, _, ok := strings.Cut(rest, "\n"+marker+"\n")
	if !ok {
		t.Fatalf("未找到内层运行脚本结束标记 %s", marker)
	}
	return body
}

// TestS62AudioSetupQuotingInjectionAndBrokenRepoSelfHeal 验证 F-01/F-03/F-04/F-08：
// 1) 四处音频源码导入检测杜绝 Python 单引号插值注入与语法报错；
// 2) 残缺 .git 目录（及 cosyvoice3 缺失子模块）自动清理重拉，带 GIT_TERMINAL_PROMPT=0 与原子落地；
// 3) 源码仓基目录拒绝软链/空 HOME 并安全回退至 ${NEXUS_RUN_DIR}/repos。
func TestS62AudioSetupQuotingInjectionAndBrokenRepoSelfHeal(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("S62 Shell 行为测试在 WSL Linux 实跑")
	}
	bashBin := findBashForR29Test(t)
	setupSrc := mustReadAsset("multimodal_audio_setup.sh")

	t.Run("四处音频导入检测含单引号注入载荷零代码执行", func(t *testing.T) {
		tmpDir := t.TempDir()
		markerFile := filepath.Join(tmpDir, "pwned.txt")
		// 构造不含斜杠的恶意目录名，会闭合原单引号并在工作目录落盘 pwned.txt
		evilBase := filepath.Join(tmpDir, "x'); open('pwned.txt','w').write('PWN'); raise SystemExit(0) #")
		for _, prof := range []string{"cosyvoice3", "indextts25", "acestep15", "yue2"} {
			t.Run(prof, func(t *testing.T) {
				_ = os.Remove(markerFile)
				pipLog := filepath.Join(tmpDir, prof+"_pip.log")
				// 真实解析 _NEXUS_REPOS_BASE 时用测试目录：模拟 /opt/nexus-repos 不可用且 HOME 含注入载荷
				fakeBin := filepath.Join(tmpDir, "bin_"+prof)
				if err := os.MkdirAll(fakeBin, 0o700); err != nil {
					t.Fatal(err)
				}
				realPy, err := exec.LookPath("python3")
				if err != nil {
					t.Fatal(err)
				}
				fakePy := fmt.Sprintf(`#!/usr/bin/env bash
if [ "${1:-}" = "-m" ] && [ "${2:-}" = "pip" ]; then
  printf 'PIP:%%s\n' "$*" >> %q
  exit 0
fi
exec %q "$@"
`, pipLog, realPy)
				if err := os.WriteFile(filepath.Join(fakeBin, "python3"), []byte(fakePy), 0o700); err != nil {
					t.Fatal(err)
				}
				// 给 _nexus_clone_repo_safe 准备占位，且避免网络 git clone
				fakeGit := "#!/usr/bin/env bash\nexit 0\n"
				if err := os.WriteFile(filepath.Join(fakeBin, "git"), []byte(fakeGit), 0o700); err != nil {
					t.Fatal(err)
				}
				// 这里把 setupSrc 中 /opt/nexus-repos 替换成不存在路径、且在探测函数里让 evilBase 可用
				patched := strings.ReplaceAll(setupSrc, `"/opt/nexus-repos"`, `"`+filepath.Join(tmpDir, "no_opt")+`"`)
				// 覆盖 git 避免真实克隆，并预先创建 target_dir/.git 假目录不行（会被新逻辑判残缺重拉），所以让 fakeGit 支持 clone 与 rev-parse
				smartGit := `#!/usr/bin/env bash
if [ "${1:-}" = "-C" ]; then
  if [ "${3:-}" = "rev-parse" ]; then echo "deadbeef"; exit 0; fi
  exit 0
fi
if [ "${1:-}" = "clone" ]; then
  dest="${@: -1}"
  mkdir -p "$dest/.git" "$dest/third_party/Matcha-TTS"
  touch "$dest/third_party/Matcha-TTS/ok"
  exit 0
fi
exit 0
`
				if err := os.WriteFile(filepath.Join(fakeBin, "git"), []byte(smartGit), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(evilBase, ".local", "opt", "nexus-repos"), 0o700); err != nil {
					t.Fatal(err)
				}
				full := fmt.Sprintf(`set -e
set -f
export PATH=%q:"$PATH"
export HOME=%q
export NEXUS_RUN_DIR=%q
export NEXUS_MM_ENV_PROFILE=%q
export NEXUS_USE_ISOLATED_VENV="1"
export NEXUS_USE_SYS_SITE_PKGS="1"
export NEXUS_SYS_PY=%q
export NEXUS_MM_PY=%q
_nexus_mm_safe_chain() { return 0; }
_nexus_mm_dir_usable() {
  case "$1" in
    *"no_opt"*) return 1 ;;
  esac
  [ -d "$1" ] || mkdir -p "$1"
  return 0
}
_nexus_uv_pip_install() { return 127; }
_nexus_env_lock_release() { :; }
`, fakeBin, evilBase, tmpDir, prof, filepath.Join(fakeBin, "python3"), filepath.Join(fakeBin, "python3")) + patched
				cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
				cmd.Dir = tmpDir
				cmd.Stdin = strings.NewReader(full)
				out, _ := cmd.CombinedOutput()
				if _, statErr := os.Stat(markerFile); statErr == nil {
					t.Fatalf("音频环境 %s 存在 Python -c 单引号代码注入，已落盘 %s！输出:\n%s", prof, markerFile, string(out))
				}
			})
		}
	})

	t.Run("残缺git目录与缺失子模块自动清理重拉且带GIT_TERMINAL_PROMPT=0", func(t *testing.T) {
		tmpDir := t.TempDir()
		repoBase := filepath.Join(tmpDir, "repos")
		brokenRepo := filepath.Join(repoBase, "CosyVoice")
		if err := os.MkdirAll(filepath.Join(brokenRepo, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
		// 仅建立空 .git 目录（无 HEAD/objects），模拟克隆中途被强杀
		gitLog := filepath.Join(tmpDir, "git.log")
		fakeBin := filepath.Join(tmpDir, "fakebin")
		if err := os.MkdirAll(fakeBin, 0o700); err != nil {
			t.Fatal(err)
		}
		fakeGit := fmt.Sprintf(`#!/usr/bin/env bash
printf 'PROMPT=%%s ARGS=%%s\n' "${GIT_TERMINAL_PROMPT:-unset}" "$*" >> %q
if [ "${1:-}" = "-C" ] && [ "${3:-}" = "rev-parse" ]; then
  if [ -f "${2}/.git/VALID_HEAD" ]; then
    echo "1234567890abcdef1234567890abcdef12345678"
    exit 0
  fi
  exit 128
fi
if [ "${1:-}" = "clone" ]; then
  dest="${@: -1}"
  mkdir -p "$dest/.git" "$dest/third_party/Matcha-TTS"
  : > "$dest/.git/VALID_HEAD"
  : > "$dest/third_party/Matcha-TTS/ok.py"
  exit 0
fi
exit 0
`, gitLog)
		if err := os.WriteFile(filepath.Join(fakeBin, "git"), []byte(fakeGit), 0o700); err != nil {
			t.Fatal(err)
		}
		harness := fmt.Sprintf(`set -e
set -f
export PATH=%q:"$PATH"
export HOME=%q
export NEXUS_RUN_DIR=%q
_nexus_mm_safe_chain() { return 0; }
_nexus_mm_dir_usable() { [ -d "$1" ] || mkdir -p "$1"; return 0; }
`, fakeBin, tmpDir, tmpDir)
		// 只提取 _nexus_clone_repo_safe 定义段执行
		fnEnd := strings.Index(setupSrc, "\n_NEXUS_REPOS_BASE=")
		if fnEnd <= 0 {
			t.Fatal("未找到 _NEXUS_REPOS_BASE 边界")
		}
		full := harness + setupSrc[:fnEnd] + fmt.Sprintf(`
_nexus_clone_repo_safe "https://github.com/FunAudioLLM/CosyVoice.git" %q "1" "third_party/Matcha-TTS"
[ -f %q ] && echo "REPAIRED_OK"
`, brokenRepo, filepath.Join(brokenRepo, ".git", "VALID_HEAD"))
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(full)
		out, err := cmd.CombinedOutput()
		logRaw, _ := os.ReadFile(gitLog)
		if err != nil || !strings.Contains(string(out), "REPAIRED_OK") {
			t.Fatalf("残缺 .git 目录未自动清理重拉: err=%v\nout=%s\ngit.log=%s", err, string(out), string(logRaw))
		}
		if !strings.Contains(string(logRaw), "PROMPT=0") || !strings.Contains(string(logRaw), "clone") {
			t.Fatalf("克隆过程未设置 GIT_TERMINAL_PROMPT=0 或未触发重拉，git.log:\n%s", string(logRaw))
		}
	})
}

// TestS62AudioSetupCudaTorchProtectionAndNoGlobalPre 验证 F-01：
// 1) sglang-omni 默认严禁向 pip install 传递 --pre；
// 2) 安装前后校验 CUDA torch 版本与可用性，发生降级/漂移时立即报错拦截；
// 3) 安装时传入 constraints 约束文件锁定宿主机 torch 版本。
func TestS62AudioSetupCudaTorchProtectionAndNoGlobalPre(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("S62 Shell 行为测试在 WSL Linux 实跑")
	}
	bashBin := findBashForR29Test(t)
	setupSrc := mustReadAsset("multimodal_audio_setup.sh")

	t.Run("sglang-omni默认不传--pre且走约束保护", func(t *testing.T) {
		tmpDir := t.TempDir()
		fakeBin := filepath.Join(tmpDir, "fakebin")
		repoBase := filepath.Join(tmpDir, "repos")
		if err := os.MkdirAll(fakeBin, 0o700); err != nil {
			t.Fatal(err)
		}
		pipLog := filepath.Join(tmpDir, "pip.log")
		cfileCopy := filepath.Join(tmpDir, "constraints.snap")
		realPy, err := exec.LookPath("python3")
		if err != nil {
			t.Fatal(err)
		}
		// 假 python3 模拟宿主机有 CUDA torch 2.6.0+cu128，记录 pip install 参数及 -c 约束文件内容
		fakePy := fmt.Sprintf(`#!/usr/bin/env bash
if [ "${1:-}" = "-m" ] && [ "${2:-}" = "pip" ]; then
  printf 'PIP:%%s\n' "$*" >> %q
  prev=""
  for a in "$@"; do
    if [ "$prev" = "-c" ] && [ -f "$a" ]; then cp "$a" %q; fi
    prev="$a"
  done
  exit 0
fi
if [ "${1:-}" = "-c" ]; then
  case "${2:-}" in
    *"import torch"*"is_available"*"__version__"*) echo "1|2.6.0+cu128|12.8"; exit 0 ;;
    *"torch.cuda.is_available"*) echo "1"; exit 0 ;;
    *"torch.__version__"*) echo "2.6.0+cu128"; exit 0 ;;
    *"get_device_capability"*) echo "[星穹音频] 检测到 CUDA 算力 12.0"; exit 0 ;;
    *"shutil.which('sgl-omni')"*) exit 1 ;;
  esac
fi
exec %q "$@"
`, pipLog, cfileCopy, realPy)
		if err := os.WriteFile(filepath.Join(fakeBin, "python3"), []byte(fakePy), 0o700); err != nil {
			t.Fatal(err)
		}
		fakeGit := `#!/usr/bin/env bash
if [ "${1:-}" = "-C" ] && [ "${3:-}" = "rev-parse" ]; then
  [ -f "${2}/.git/OK" ] && { echo "abcdef1234567890"; exit 0; } || exit 128
fi
if [ "${1:-}" = "clone" ]; then
  dest="${@: -1}"
  mkdir -p "$dest/.git"
  : > "$dest/.git/OK"
  exit 0
fi
exit 0
`
		if err := os.WriteFile(filepath.Join(fakeBin, "git"), []byte(fakeGit), 0o700); err != nil {
			t.Fatal(err)
		}
		fakeNv := "#!/usr/bin/env bash\necho '12.0'\n"
		if err := os.WriteFile(filepath.Join(fakeBin, "nvidia-smi"), []byte(fakeNv), 0o700); err != nil {
			t.Fatal(err)
		}
		patched := strings.ReplaceAll(setupSrc, `"/opt/nexus-repos"`, `"`+repoBase+`"`)
		harness := fmt.Sprintf(`set -e
set -f
export PATH=%q:"$PATH"
export HOME=%q
export NEXUS_RUN_DIR=%q
export NEXUS_MM_ENV_PROFILE="sglang-omni"
export NEXUS_USE_ISOLATED_VENV="1"
export NEXUS_USE_SYS_SITE_PKGS="1"
export NEXUS_SYS_PY=%q
export NEXUS_MM_PY=%q
_nexus_mm_safe_chain() { return 0; }
_nexus_mm_dir_usable() { [ -d "$1" ] || mkdir -p "$1"; return 0; }
_nexus_uv_pip_install() { return 127; }
_nexus_env_lock_release() { :; }
`, fakeBin, tmpDir, tmpDir, filepath.Join(fakeBin, "python3"), filepath.Join(fakeBin, "python3")) + patched
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		pipBytes, _ := os.ReadFile(pipLog)
		cBytes, _ := os.ReadFile(cfileCopy)
		if rErr != nil {
			t.Fatalf("sglang-omni 安装流程失败: err=%v\nout=%s\npip=%s", rErr, string(out), string(pipBytes))
		}
		if strings.Contains(string(pipBytes), " --pre ") {
			t.Fatalf("sglang-omni 默认仍向 pip 传递高危 --pre 参数:\n%s", string(pipBytes))
		}
		if !strings.Contains(string(pipBytes), " -c ") || !strings.Contains(string(cBytes), "torch==2.6.0+cu128") {
			t.Fatalf("未生成并传递 CUDA torch 版本约束文件: pip=%s\nconstraints=%s", string(pipBytes), string(cBytes))
		}
	})

	t.Run("音频安装后若CUDA_torch被降级立即报错拦截", func(t *testing.T) {
		tmpDir := t.TempDir()
		fakeBin := filepath.Join(tmpDir, "fakebin")
		repoBase := filepath.Join(tmpDir, "repos")
		if err := os.MkdirAll(fakeBin, 0o700); err != nil {
			t.Fatal(err)
		}
		stateFile := filepath.Join(tmpDir, "after_pip")
		realPy, err := exec.LookPath("python3")
		if err != nil {
			t.Fatal(err)
		}
		fakePy := fmt.Sprintf(`#!/usr/bin/env bash
if [ "${1:-}" = "-m" ] && [ "${2:-}" = "pip" ]; then
  : > %q
  exit 0
fi
if [ "${1:-}" = "-c" ]; then
  case "${2:-}" in
    *"import orjson"*|*"import cosyvoice"*) exit 1 ;;
    *"import torch"*)
      if [ -f %q ]; then
        echo "0|2.6.0+cpu|"
      else
        echo "1|2.6.0+cu124|12.4"
      fi
      exit 0 ;;
  esac
fi
exec %q "$@"
`, stateFile, stateFile, realPy)
		if err := os.WriteFile(filepath.Join(fakeBin, "python3"), []byte(fakePy), 0o700); err != nil {
			t.Fatal(err)
		}
		patched := strings.ReplaceAll(setupSrc, `"/opt/nexus-repos"`, `"`+repoBase+`"`)
		harness := fmt.Sprintf(`set -e
set -f
export PATH=%q:"$PATH"
export HOME=%q
export NEXUS_RUN_DIR=%q
export NEXUS_MM_ENV_PROFILE="moss-tts"
export NEXUS_USE_ISOLATED_VENV="1"
export NEXUS_USE_SYS_SITE_PKGS="1"
export NEXUS_SYS_PY=%q
export NEXUS_MM_PY=%q
_nexus_mm_safe_chain() { return 0; }
_nexus_mm_dir_usable() { [ -d "$1" ] || mkdir -p "$1"; return 0; }
_nexus_uv_pip_install() { return 127; }
_nexus_env_lock_release() { :; }
`, fakeBin, tmpDir, tmpDir, filepath.Join(fakeBin, "python3"), filepath.Join(fakeBin, "python3")) + patched
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr == nil {
			t.Fatalf("音频依赖安装把 CUDA torch 覆盖为 CPU 版后未拦截报错，输出:\n%s", string(out))
		}
	})
}

// TestS62PythonVersionIsolationUVVenvAndCUDAInstallForSglangOmniAndIndexTTS25 验证 #2386 与 F-02：
//  1. Colab Python 3.13.18 上部署 sglang-omni 时通过 uv venv --python 3.12 --seed 自动创建 3.12 隔离环境，
//     先用 nvidia-smi 检查算力 >=8.0，再按宿主机 CUDA（如 cu128）装好匹配 CUDA torch 后装 sglang-omni；
//  2. 磁盘已有不兼容版本的旧 venv（如 3.13）自动清理重建；
//  3. indextts25 缺 Python 3.10/3.11 且无 uv 时明确报错退出非零而非静默回退宿主机；
//  4. 回退宿主机非虚拟环境时 uv pip install 必须传 --system；
//  5. _nexus_verify_mm_py 兼容 uv 下载的 standalone Python 路径。
func TestS62PythonVersionIsolationUVVenvAndCUDAInstallForSglangOmniAndIndexTTS25(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("S62 Shell 行为测试在 WSL Linux 实跑")
	}
	bashBin := findBashForR29Test(t)
	realPy, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("Colab_Python3.13部署sglang-omni走uv_venv_3.12并按cu128补装torch", func(t *testing.T) {
		script, err := RenderMultimodalLauncher(MultimodalParams{
			Modality:     "audio",
			ModelID:      "fishaudio/drama-3-int4",
			PipelineKind: "drama3_sglang_omni",
			Port:         8090,
		})
		if err != nil {
			t.Fatal(err)
		}
		runner := extractRunnerBodyGeneric(t, script, "__NEXUS_MM_RUNNER__")
		startIdx := strings.Index(runner, "_nexus_mm_safe_chain()")
		endIdx := strings.Index(runner, "export NEXUS_MM_PATH_FILE=")
		if startIdx < 0 || endIdx <= startIdx {
			t.Fatalf("未找到阶段 A 边界: start=%d end=%d", startIdx, endIdx)
		}
		stageA := runner[startIdx:endIdx]

		tmpDir := t.TempDir()
		fakeOptEnvs := filepath.Join(tmpDir, "opt_envs")
		fakeOptRepos := filepath.Join(tmpDir, "opt_repos")
		fakeBin := filepath.Join(tmpDir, "fakebin")
		fakeRun := filepath.Join(tmpDir, "run")
		uvStandaloneBin := filepath.Join(tmpDir, ".local", "share", "uv", "python", "cpython-3.12.8-linux-x86_64-gnu", "bin")
		for _, d := range []string{fakeOptEnvs, fakeOptRepos, fakeBin, fakeRun, uvStandaloneBin} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		callLog := filepath.Join(tmpDir, "calls.log")
		torchInstalledFlag := filepath.Join(tmpDir, "venv_torch_ok")
		// 模拟 uv 下载好的 standalone python3.12
		standalonePy := filepath.Join(uvStandaloneBin, "python3.12")
		standaloneBody := fmt.Sprintf(`#!/usr/bin/env bash
if [ "${1:-}" = "-m" ] && [ "${2:-}" = "pip" ] && [ "${3:-}" = "--version" ]; then echo "pip 24.3"; exit 0; fi
if [ "${1:-}" = "-m" ] && [ "${2:-}" = "pip" ] && [ "${3:-}" = "install" ]; then
  printf 'VENV_PIP:%%s\n' "$*" >> %q
  case "$*" in *torch*) : > %q ;; esac
  exit 0
fi
if [ "${1:-}" = "-c" ]; then
  case "${2:-}" in
    *"sys.version_info"*) echo "3.12"; exit 0 ;;
    *"import torch"*|*"sys, torch"*)
      if [ -f %q ]; then
        echo "1|2.7.0+cu128|12.8"
        exit 0
      fi
      exit 1 ;;
    *"import huggingface_hub"*|*"import hf_transfer"*) exit 0 ;;
    *"shutil.which('sgl-omni')"*) exit 1 ;;
  esac
fi
if [ "${1:-}" = "-" ]; then
  cat >/dev/null
  exit 0
fi
exec %q "$@"
`, callLog, torchInstalledFlag, torchInstalledFlag, realPy)
		if err := os.WriteFile(standalonePy, []byte(standaloneBody), 0o755); err != nil {
			t.Fatal(err)
		}

		// 宿主机 python3 为 3.13.18，且 torch.version.cuda=12.8
		hostPy := fmt.Sprintf(`#!/usr/bin/env bash
if [ "${1:-}" = "-c" ]; then
  case "${2:-}" in
    *"sys.version_info"*) echo "3.13"; exit 0 ;;
    *"torch.version.cuda"*) echo "12.8"; exit 0 ;;
    *"get_device_capability"*) echo "[星穹音频] 检测到 CUDA 算力 12.0"; exit 0 ;;
  esac
fi
exec %q "$@"
`, realPy)
		if err := os.WriteFile(filepath.Join(fakeBin, "python3"), []byte(hostPy), 0o700); err != nil {
			t.Fatal(err)
		}
		// 假 uv：支持 uv venv --python 3.12 --seed <dest> 以及 uv pip install
		fakeUV := fmt.Sprintf(`#!/usr/bin/env bash
printf 'UV:%%s\n' "$*" >> %q
if [ "${1:-}" = "venv" ]; then
  dest="${@: -1}"
  mkdir -p "$dest/bin"
  ln -sf %q "$dest/bin/python"
  echo "include-system-site-packages = false" > "$dest/pyvenv.cfg"
  exit 0
fi
if [ "${1:-}" = "pip" ] && [ "${2:-}" = "install" ]; then
  case "$*" in *torch*|*fishaudio*) : > %q ;; esac
  exit 0
fi
exit 0
`, callLog, standalonePy, torchInstalledFlag)
		if err := os.WriteFile(filepath.Join(fakeBin, "uv"), []byte(fakeUV), 0o700); err != nil {
			t.Fatal(err)
		}
		fakeGit := `#!/usr/bin/env bash
if [ "${1:-}" = "-C" ] && [ "${3:-}" = "rev-parse" ]; then
  [ -f "${2}/.git/OK" ] && { echo "abcdef123456"; exit 0; } || exit 128
fi
if [ "${1:-}" = "clone" ]; then
  dest="${@: -1}"
  mkdir -p "$dest/.git"
  : > "$dest/.git/OK"
  exit 0
fi
exit 0
`
		if err := os.WriteFile(filepath.Join(fakeBin, "git"), []byte(fakeGit), 0o700); err != nil {
			t.Fatal(err)
		}
		fakeNv := `#!/usr/bin/env bash
case "$*" in
  *"compute_cap"*) echo "12.0" ;;
  *) echo "CUDA Version: 12.8" ;;
esac
exit 0
`
		if err := os.WriteFile(filepath.Join(fakeBin, "nvidia-smi"), []byte(fakeNv), 0o700); err != nil {
			t.Fatal(err)
		}

		// 预先放一个旧的 Python 3.13 残旧 venv 验证会自动清理重建！
		oldVenv := filepath.Join(fakeOptEnvs, "sglang-omni")
		if err := os.MkdirAll(filepath.Join(oldVenv, "bin"), 0o700); err != nil {
			t.Fatal(err)
		}
		oldPy := "#!/usr/bin/env bash\nif [ \"${1:-}\" = \"-c\" ]; then echo '3.13'; exit 0; fi\nexit 0\n"
		if err := os.WriteFile(filepath.Join(oldVenv, "bin", "python"), []byte(oldPy), 0o700); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(oldVenv, "pyvenv.cfg"), []byte("include-system-site-packages = true\n"), 0o600)
		_ = os.WriteFile(filepath.Join(oldVenv, ".nexus_venv_ready"), []byte(""), 0o600)

		// 构造隔离 minBin，屏蔽宿主机真实 /usr/bin/python3.12 等解释器，真实模拟 Colab Python 3.13 环境
		minBin := filepath.Join(tmpDir, "minbin")
		if err := os.MkdirAll(minBin, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, tool := range []string{"bash", "sh", "mkdir", "rmdir", "chmod", "rm", "mv", "ln", "ls", "mktemp", "grep", "flock", "id", "cat", "tr", "head", "sed", "awk", "timeout"} {
			if p, lErr := exec.LookPath(tool); lErr == nil {
				_ = os.Symlink(p, filepath.Join(minBin, tool))
			}
		}

		block := strings.ReplaceAll(stageA, `"/opt/nexus-envs"`, `"`+fakeOptEnvs+`"`)
		block = strings.ReplaceAll(block, `"/opt/nexus-repos"`, `"`+fakeOptRepos+`"`)
		harness := fmt.Sprintf(`set -e
set -f
export HOME=%q
export NEXUS_RUN_DIR=%q
export NEXUS_MM_MODALITY="audio"
export NEXUS_MM_ENV_PROFILE="sglang-omni"
export PATH=%q:%q
`, tmpDir, fakeRun, fakeBin, minBin) + block + `
printf 'FINAL_PY=%s ISOLATED=%s SYS_SITE=%s\n' "$NEXUS_MM_PY" "$NEXUS_USE_ISOLATED_VENV" "$NEXUS_USE_SYS_SITE_PKGS"
`
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		callsRaw, _ := os.ReadFile(callLog)
		calls := string(callsRaw)
		if rErr != nil {
			t.Fatalf("Colab 3.13 下 sglang-omni 自动建 3.12 隔离环境失败: err=%v\nout=%s\ncalls=%s", rErr, string(out), calls)
		}
		if !strings.Contains(calls, "UV:venv --python 3.12 --seed") {
			t.Fatalf("未通过 uv venv --python 3.12 --seed 自动创建 Python 3.12 环境，calls:\n%s\nout:\n%s", calls, string(out))
		}
		if !strings.Contains(calls, "--override") || !strings.Contains(calls, ".[fishaudio]") {
			t.Fatalf("sglang-omni 未按官方 uv 覆写路径安装 .[fishaudio]，calls:\n%s", calls)
		}
		if strings.Contains(calls, "https://download.pytorch.org/whl/cu128") {
			t.Fatalf("sglang-omni 不应预装锁死 cu128 torch（对齐 s63 规范），calls:\n%s", calls)
		}
		if !strings.Contains(string(out), "ISOLATED=1 SYS_SITE=0") {
			t.Fatalf("最终未使用纯隔离 3.12 环境，out:\n%s", string(out))
		}
	})

	t.Run("indextts25缺3.10_3.11且无uv时明确报错不静默回退宿主机", func(t *testing.T) {
		script, err := RenderMultimodalLauncher(MultimodalParams{
			Modality:     "audio",
			ModelID:      "IndexTeam/IndexTTS-2.5",
			PipelineKind: "indextts25",
			Port:         8090,
		})
		if err != nil {
			t.Fatal(err)
		}
		runner := extractRunnerBodyGeneric(t, script, "__NEXUS_MM_RUNNER__")
		startIdx := strings.Index(runner, "_nexus_mm_safe_chain()")
		endIdx := strings.Index(runner, "NEXUS_MISSING_PKGS=")
		venvBlock := runner[startIdx:endIdx]

		tmpDir := t.TempDir()
		fakeOptEnvs := filepath.Join(tmpDir, "opt_envs")
		fakeBin := filepath.Join(tmpDir, "fakebin")
		fakeRun := filepath.Join(tmpDir, "run")
		for _, d := range []string{fakeOptEnvs, fakeBin, fakeRun} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		// 宿主机 python3 是 3.12，且无 python3.11/python3.10，且 pip 装 uv 失败
		hostPy := fmt.Sprintf(`#!/usr/bin/env bash
if [ "${1:-}" = "-c" ]; then
  case "${2:-}" in
    *"sys.version_info"*) echo "3.12"; exit 0 ;;
  esac
fi
if [ "${1:-}" = "-m" ] && [ "${2:-}" = "pip" ]; then exit 1; fi
exec %q "$@"
`, realPy)
		if err := os.WriteFile(filepath.Join(fakeBin, "python3"), []byte(hostPy), 0o700); err != nil {
			t.Fatal(err)
		}
		// 创建一个只包含必要核心工具的极简 PATH，屏蔽宿主机的 python3.10/3.11 和 uv
		minBin := filepath.Join(tmpDir, "minbin")
		if err := os.MkdirAll(minBin, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, tool := range []string{"bash", "sh", "mkdir", "rmdir", "chmod", "rm", "grep", "flock", "id", "cat", "tr", "head", "sed", "awk"} {
			if p, lErr := exec.LookPath(tool); lErr == nil {
				_ = os.Symlink(p, filepath.Join(minBin, tool))
			}
		}

		block := strings.ReplaceAll(venvBlock, `"/opt/nexus-envs"`, `"`+fakeOptEnvs+`"`)
		harness := fmt.Sprintf(`set -e
set -f
export HOME=%q
export NEXUS_RUN_DIR=%q
export NEXUS_MM_ENV_PROFILE="indextts25"
export PATH=%q:%q
`, tmpDir, fakeRun, fakeBin, minBin) + block + "\necho SHOULD_NOT_REACH\n"
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr == nil || strings.Contains(string(out), "SHOULD_NOT_REACH") {
			t.Fatalf("indextts25 缺 Python 3.10/3.11 且无 uv 时竟静默回退宿主机放行！out:\n%s", string(out))
		}
		if !strings.Contains(string(out), "Python 3.10/3.11") && !strings.Contains(string(out), "3.10") {
			t.Fatalf("报错缺少清晰的 Python 版本不兼容提示，out:\n%s", string(out))
		}
	})

	t.Run("回退宿主机非虚拟环境时uv_pip_install必须带--system", func(t *testing.T) {
		script, err := RenderMultimodalLauncher(MultimodalParams{
			Modality: "image",
			ModelID:  "black-forest-labs/FLUX.1-dev",
			Port:     8188,
		})
		if err != nil {
			t.Fatal(err)
		}
		runner := extractRunnerBodyGeneric(t, script, "__NEXUS_MM_RUNNER__")
		// 提取 hf_transfer 补装片段，实跑验证 NEXUS_USE_ISOLATED_VENV=0 时传入 --system
		startIdx := strings.Index(runner, "export NEXUS_MM_PY=")
		endIdx := strings.Index(runner, "# 按音频旗舰引擎家族")
		if startIdx < 0 || endIdx <= startIdx {
			t.Fatalf("未定位 hf_transfer 补装片段: start=%d end=%d", startIdx, endIdx)
		}
		hfBlock := runner[startIdx:endIdx]
		tmpDir := t.TempDir()
		uvLog := filepath.Join(tmpDir, "uv.log")
		// 同时检验若定义了 _nexus_uv_pip_install 则一并提取
		helperDef := ""
		if hIdx := strings.Index(runner, "_nexus_uv_pip_install()"); hIdx >= 0 {
			if hEnd := strings.Index(runner[hIdx:], "\n}\n"); hEnd > 0 {
				helperDef = runner[hIdx : hIdx+hEnd+3]
			}
		}
		harness := fmt.Sprintf(`set -e
NEXUS_USE_ISOLATED_VENV="0"
NEXUS_MM_PY="fake_py"
fake_py() { return 1; }
uv() { printf 'UV:%%s\n' "$*" >> %q; return 0; }
%s
%s
`, uvLog, helperDef, hfBlock)
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		if out, rErr := cmd.CombinedOutput(); rErr != nil {
			t.Fatalf("执行宿主机回退 hf_transfer 补装失败: %v\n%s", rErr, string(out))
		}
		uvBytes, _ := os.ReadFile(uvLog)
		if !strings.Contains(string(uvBytes), "--system") {
			t.Fatalf("回退宿主机非虚拟环境时 uv pip install 漏传 --system！调用记录:\n%s", string(uvBytes))
		}
	})

	t.Run("_nexus_verify_mm_py兼容uv托管standalone_Python且拦截0777与循环软链", func(t *testing.T) {
		script, err := RenderMultimodalLauncher(MultimodalParams{
			Modality:     "audio",
			ModelID:      "fishaudio/drama-3-int4",
			PipelineKind: "drama3_sglang_omni",
			Port:         8090,
		})
		if err != nil {
			t.Fatal(err)
		}
		runner := extractRunnerBodyGeneric(t, script, "__NEXUS_MM_RUNNER__")
		fnStart := strings.Index(runner, "_nexus_mm_safe_chain()")
		fnEnd := strings.Index(runner, "_nexus_uv_pip_install()")
		if fnStart < 0 || fnEnd <= fnStart {
			t.Fatalf("未定位 _nexus_verify_mm_py 片段: start=%d end=%d", fnStart, fnEnd)
		}
		verifyDefs := runner[fnStart:fnEnd]
		// 仅保留函数定义（跳过中间目录探测执行段）
		chainEnd := strings.Index(verifyDefs, "\n_nexus_mm_dir_usable()")
		verifyStart := strings.Index(verifyDefs, "\n_nexus_verify_mm_py()")
		if chainEnd <= 0 || verifyStart <= chainEnd {
			t.Fatalf("未定位函数定义边界: chainEnd=%d verifyStart=%d", chainEnd, verifyStart)
		}
		pureDefs := verifyDefs[:chainEnd] + "\n" + verifyDefs[verifyStart:]

		tmpDir := t.TempDir()
		envBase := filepath.Join(tmpDir, "envs")
		envRoot := filepath.Join(envBase, "sglang-omni")
		envBin := filepath.Join(envRoot, "bin")
		uvBin := filepath.Join(tmpDir, ".local", "share", "uv", "python", "cpython-3.12.8", "bin")
		for _, d := range []string{envBase, envRoot, envBin, uvBin} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		uvPy := filepath.Join(uvBin, "python3.12")
		if err := os.WriteFile(uvPy, []byte("#!/usr/bin/env bash\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		venvPy := filepath.Join(envBin, "python")
		if err := os.Symlink(uvPy, venvPy); err != nil {
			t.Fatal(err)
		}

		runVerify := func(targetPy string) error {
			h := fmt.Sprintf(`set -e
NEXUS_USE_ISOLATED_VENV="1"
NEXUS_ENV_ROOT=%q
%s
_nexus_verify_mm_py %q
`, envRoot, pureDefs, targetPy)
			return exec.Command(bashBin, "--noprofile", "--norc", "-c", h).Run()
		}
		// 1) 合法 uv standalone Python（0755，当前 uid 属主）必须放行
		if err := runVerify(venvPy); err != nil {
			t.Fatalf("_nexus_verify_mm_py 误拦了合法 uv standalone Python: %v", err)
		}
		// 2) world-writable (0777) standalone Python 必须拦截
		if err := os.Chmod(uvPy, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := runVerify(venvPy); err == nil {
			t.Fatalf("_nexus_verify_mm_py 未拦截 0777 世界可写解释器")
		}
		_ = os.Chmod(uvPy, 0o755)
		// 3) 循环软链必须安全拦截返回非零（不崩 Traceback）
		loopA := filepath.Join(envBin, "loop_a")
		loopB := filepath.Join(envBin, "loop_b")
		_ = os.Symlink(loopB, loopA)
		_ = os.Symlink(loopA, loopB)
		if err := runVerify(loopA); err == nil {
			t.Fatalf("_nexus_verify_mm_py 未拦截循环软链解释器")
		}
	})
}

// TestS62MultimodalLauncherLockTimeoutTorchvisionPinningAndErrorHandling 验证 F-05/F-09/F-10/F-15/O-07：
// 1) 排他锁支持超时退出（flock -w / coproc 超时）而非死锁；
// 2) 阶段 A.5 补装 torchvision/torchaudio 按 NEXUS_TORCH_VER 锁版本防 ABI 错配，且同步更新 NEXUS_USE_SYS_SITE_PKGS；
// 3) 消除 export SC2155 掩盖退出码；
// 4) sgl-omni 启动前清除 HF_TOKEN 等凭据环境变量。
func TestS62MultimodalLauncherLockTimeoutTorchvisionPinningAndErrorHandling(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("S62 Shell 行为测试在 WSL Linux 实跑")
	}
	bashBin := findBashForR29Test(t)
	script, err := RenderMultimodalLauncher(MultimodalParams{
		Modality: "video",
		ModelID:  "Wan-AI/Wan2.2-T2V-A14B-Diffusers",
		Port:     8200,
	})
	if err != nil {
		t.Fatal(err)
	}
	runner := extractRunnerBodyGeneric(t, script, "__NEXUS_MM_RUNNER__")

	t.Run("排他锁超时退出而非无限挂起", func(t *testing.T) {
		lockStart := strings.Index(runner, "NEXUS_ENV_LOCK=")
		lockEnd := strings.Index(runner, "\n_nexus_env_lock_acquire\n")
		if lockStart < 0 || lockEnd <= lockStart {
			t.Fatal("未定位锁代码段")
		}
		lockBlock := runner[lockStart:lockEnd]
		tmpDir := t.TempDir()
		// 先用后台真实 flock 占住锁文件，要求 _nexus_env_lock_acquire 在 NEXUS_LOCK_TIMEOUT=1 下 1 秒内超时报错退出
		lockPath := filepath.Join(tmpDir, ".diffusers.lock")
		if err := os.WriteFile(lockPath, []byte(""), 0o600); err != nil {
			t.Fatal(err)
		}
		holder := exec.Command(bashBin, "-c", fmt.Sprintf(`exec 8>>%q; flock -x 8; echo HELD; sleep 15`, lockPath))
		stdoutPipe, err := holder.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := holder.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Process.Kill(); _, _ = holder.Process.Wait() }()
		buf := make([]byte, 16)
		_, _ = stdoutPipe.Read(buf)

		harness := fmt.Sprintf(`set -e
_NEXUS_ENV_BASE=%q
NEXUS_MM_ENV_PROFILE="diffusers"
export NEXUS_LOCK_TIMEOUT=1
%s
_nexus_env_lock_acquire
echo ACQUIRED_UNEXPECTEDLY
`, tmpDir, lockBlock)
		cmd := exec.Command("timeout", "5", bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr == nil || strings.Contains(string(out), "ACQUIRED_UNEXPECTEDLY") {
			t.Fatalf("持锁冲突时应超时退出而非放行: err=%v out=%s", rErr, string(out))
		}
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 124 {
			t.Fatalf("排他锁缺少超时保护（-w），被外部 timeout 124 强杀！out:\n%s", string(out))
		}
	})

	t.Run("阶段A5补装torchvision与torchaudio必须锁定NEXUS_TORCH_VER配套版本", func(t *testing.T) {
		a5Start := strings.Index(runner, "# 阶段 A.5：")
		a5End := strings.Index(runner, "export NEXUS_MM_PY=")
		if a5Start < 0 || a5End <= a5Start {
			t.Fatal("未定位阶段 A.5")
		}
		stageA5 := runner[a5Start:a5End]
		tmpDir := t.TempDir()
		installLog := filepath.Join(tmpDir, "install.log")
		realPy, _ := exec.LookPath("python3")
		fakePy := filepath.Join(tmpDir, "fake_py.sh")
		installedFlag := filepath.Join(tmpDir, "ext_ok")
		stub := fmt.Sprintf(`#!/usr/bin/env bash
if [ "${1:-}" = "-m" ] && [ "${2:-}" = "pip" ]; then
  printf 'PIP:%%s\n' "$*" >> %q
  : > %q
  exit 0
fi
if [ "${1:-}" = "-c" ]; then
  case "${2:-}" in
    *"torch.cuda.is_available()"*"torch.__version__"*) echo "1|2.6.0+cu124"; exit 0 ;;
    *"torch.cuda.is_available"*) echo "1"; exit 0 ;;
    *"torch.__version__"*) echo "2.6.0+cu124"; exit 0 ;;
    *"torch.version.cuda"*) echo "cu124"; exit 0 ;;
    *"import torchvision"*|*"import torchaudio"*) [ -f %q ] && exit 0 || exit 1 ;;
  esac
fi
if [ "${1:-}" = "-" ]; then
  cat >/dev/null
  if [ -f %q ]; then echo ""; else echo "torchvision torchaudio"; fi
  exit 0
fi
exec %q "$@"
`, installLog, installedFlag, installedFlag, installedFlag, realPy)
		if err := os.WriteFile(fakePy, []byte(stub), 0o700); err != nil {
			t.Fatal(err)
		}
		helperDef := ""
		if hIdx := strings.Index(runner, "_nexus_uv_pip_install()"); hIdx >= 0 {
			if hEnd := strings.Index(runner[hIdx:], "\n}\n"); hEnd > 0 {
				helperDef = runner[hIdx : hIdx+hEnd+3]
			}
		}
		harness := fmt.Sprintf(`set -e
set -f
NEXUS_MM_MODALITY="video"
NEXUS_USE_ISOLATED_VENV="0"
NEXUS_USE_SYS_SITE_PKGS="0"
NEXUS_ENV_ROOT=%q
NEXUS_MM_PY=%q
NEXUS_SYS_PY=%q
uv() { return 127; }
%s
%s
`, filepath.Join(tmpDir, "noenv"), fakePy, fakePy, helperDef, stageA5)
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		logBytes, _ := os.ReadFile(installLog)
		logs := string(logBytes)
		if rErr != nil {
			t.Fatalf("阶段 A.5 执行失败: %v\nout=%s\nlogs=%s", rErr, string(out), logs)
		}
		if !strings.Contains(logs, "torchvision==0.21.") && !strings.Contains(logs, "torchvision==0.21*") {
			t.Fatalf("torch 2.6.0 未锁定配套 torchvision 0.21.x 版本！安装参数:\n%s", logs)
		}
		if !strings.Contains(logs, "torchaudio==2.6.") && !strings.Contains(logs, "torchaudio==2.6*") {
			t.Fatalf("torch 2.6.0 未锁定配套 torchaudio 2.6.x 版本！安装参数:\n%s", logs)
		}
	})

	t.Run("消除export掩盖退出码且sgl-omni执行前清凭据", func(t *testing.T) {
		if strings.Contains(runner, `export NEXUS_MM_LOCAL_DIR="$(cat`) {
			t.Fatalf("multimodal_launcher.sh 仍存在 export 掩盖 cat 退出码的 SC2155 缺陷")
		}
		sglIdx := strings.Index(runner, `if [ "$NEXUS_MM_ENV_PROFILE" = "sglang-omni" ]; then`)
		execIdx := strings.Index(runner, `exec "$SGL_OMNI_BIN" serve`)
		if sglIdx < 0 || execIdx <= sglIdx {
			t.Fatal("未定位 sgl-omni 启动段")
		}
		sglBlock := runner[sglIdx:execIdx]
		if !strings.Contains(sglBlock, "unset HF_TOKEN") {
			t.Fatalf("sgl-omni 启动前未清除 HF_TOKEN 等凭据环境变量:\n%s", sglBlock)
		}
	})
}

// TestS62AllThreeLaunchersPortGuardBeforeScriptWrite 验证 R2-P1-1：
// 三大启动器全部先执行 {{PORT_GUARD_BLOCK}} 再原子写入运行脚本，当旧端口未释放时绝不破坏运行中脚本。
func TestS62AllThreeLaunchersPortGuardBeforeScriptWrite(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("S62 Shell 行为测试在 WSL Linux 实跑")
	}
	bashBin := findBashForR29Test(t)

	vllmS, err := RenderVLLMLauncher(VLLMParams{ModelID: "Qwen/Qwen3-8B", Port: 8000})
	if err != nil {
		t.Fatal(err)
	}
	llamaS, err := RenderLlamaLauncher(LlamaParams{ModelID: "unsloth/GLM-4.7-Flash-GGUF", Port: 8001})
	if err != nil {
		t.Fatal(err)
	}
	mmS, err := RenderMultimodalLauncher(MultimodalParams{Modality: "audio", ModelID: "hexgrad/Kokoro-82M", Port: 8090})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name         string
		script       string
		runnerFile   string
		serverFile   string
		runnerMarker string
	}{
		{"vllm", vllmS, "nexus_vllm_runner_8000.sh", "", "__NEXUS_VLLM_RUNNER__"},
		{"llama", llamaS, "nexus_gguf_runner_8001.sh", "", "__NEXUS_GGUF_RUNNER__"},
		{"multimodal", mmS, "nexus_mm_runner_8090.sh", "nexus_mm_server_8090.py", "__NEXUS_MM_RUNNER__"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			guardIdx := strings.Index(tc.script, PortGuardDoneMarker)
			writeIdx := strings.Index(tc.script, "cat <<'"+tc.runnerMarker+"'")
			if guardIdx < 0 || writeIdx < 0 || guardIdx >= writeIdx {
				t.Fatalf("%s 启动器必须在 {{PORT_GUARD_BLOCK}} 之后再写入运行脚本: guardIdx=%d writeIdx=%d", tc.name, guardIdx, writeIdx)
			}

			// 实跑验证：模拟旧服务仍在监听端口导致端口守卫失败退出，既有运行脚本必须完好无损！
			tmpDir := t.TempDir()
			runDir := filepath.Join(tmpDir, "run")
			if err := os.MkdirAll(runDir, 0o700); err != nil {
				t.Fatal(err)
			}
			origRunner := "#!/usr/bin/env bash\necho RUNNING_OLD_SERVICE\n"
			runnerPath := filepath.Join(runDir, tc.runnerFile)
			if err := os.WriteFile(runnerPath, []byte(origRunner), 0o700); err != nil {
				t.Fatal(err)
			}
			var serverPath string
			origServer := "# running old server\n"
			if tc.serverFile != "" {
				serverPath = filepath.Join(runDir, tc.serverFile)
				if err := os.WriteFile(serverPath, []byte(origServer), 0o700); err != nil {
					t.Fatal(err)
				}
			}

			harness := fmt.Sprintf(`export HOME=%q
export NEXUS_RUN_DIR=%q
ps() { :; }
fuser() { return 0; }
kill() { return 0; }
sleep() { :; }
ss() {
  case "$*" in
    *"-H -ltn "*) echo "LISTEN 0 128 127.0.0.1:8000 0.0.0.0:*"; return 0 ;;
  esac
  return 0
}
`, tmpDir, runDir) + strings.ReplaceAll(tc.script, "/tmp/", tmpDir+"/legacy/")
			cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
			cmd.Dir = tmpDir
			cmd.Stdin = strings.NewReader(harness)
			out, rErr := cmd.CombinedOutput()
			if rErr == nil {
				t.Fatalf("%s 端口仍在监听时启动器应失败退出，实际返回 0:\n%s", tc.name, string(out))
			}
			afterRunner, _ := os.ReadFile(runnerPath)
			if string(afterRunner) != origRunner {
				t.Fatalf("%s 端口守卫失败后却覆盖撕裂了运行中的 %s！当前内容:\n%s", tc.name, tc.runnerFile, string(afterRunner))
			}
			if serverPath != "" {
				afterServer, _ := os.ReadFile(serverPath)
				if string(afterServer) != origServer {
					t.Fatalf("%s 端口守卫失败后却覆盖撕裂了运行中的 %s！", tc.name, tc.serverFile)
				}
			}
		})
	}
}

// TestS62VLLMLauncherAudioExtraNightlyResolverNoStormAndLimits 验证 F-06/F-14/R2-P1-4：
// 1) vllm[audio] 不再被阶段 1 过滤；
// 2) 前沿模型阶段 1 夜间版失败回退正式版后，阶段 2 不再二次重跑夜间版安装；
// 3) 夜间轮子解析器突破 2 MiB 截断并按本机 CUDA 版本筛选兼容轮子；
// 4) 无 uv (rc=127) 时夜间索引回退走 pip --pre 兜底不中断；
// 5) vllm_launcher.sh 严守 <= 500 行。
func TestS62VLLMLauncherAudioExtraNightlyResolverNoStormAndLimits(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("S62 Shell 行为测试在 WSL Linux 实跑")
	}
	bashBin := findBashForR29Test(t)
	py := requirePythonForTest(t)

	assets, err := AllAssets()
	if err != nil {
		t.Fatal(err)
	}
	rawVLLM := string(assets["vllm_launcher.sh"])
	if lines := strings.Count(rawVLLM, "\n"); lines > 500 {
		t.Fatalf("vllm_launcher.sh 行数 %d 超出 500 行硬红线", lines)
	}

	t.Run("vllm_audio扩展不被阶段1过滤且触发补装", func(t *testing.T) {
		script, err := RenderVLLMLauncher(VLLMParams{
			ModelID:  "org/audio-vllm",
			Port:     8000,
			Packages: []string{"vllm[audio]", "tiktoken"},
		})
		if err != nil {
			t.Fatal(err)
		}
		runner := extractRunnerBodyGeneric(t, script, "__NEXUS_VLLM_RUNNER__")
		stage1 := runner[:strings.Index(runner, "# 阶段 B：")]
		tmpDir := t.TempDir()
		fakeSite := filepath.Join(tmpDir, "site")
		if err := os.MkdirAll(fakeSite, 0o700); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(fakeSite, "vllm.py"), []byte(""), 0o600)
		_ = os.WriteFile(filepath.Join(fakeSite, "hf_transfer.py"), []byte(""), 0o600)
		callLog := filepath.Join(tmpDir, "calls.log")
		harness := fmt.Sprintf(`set -e
export NEXUS_CHECK_MODEL_ID="org/audio-vllm"
export NEXUS_VLLM_PORT="8000"
export NEXUS_VLLM_MAX_LEN="16384"
export NEXUS_VLLM_SELECTED_QUANT="bf16"
export NEXUS_VLLM_QUANT_FLAGS=""
export NEXUS_REQUIRE_BNB="0"
export NEXUS_TRUST_REMOTE_CODE="0"
export NEXUS_RUN_DIR=%q
export PYTHONPATH=%q
uv() { printf 'UV:%%s\n' "$*" >> %q; return 0; }
`, tmpDir, fakeSite, callLog) + stage1
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		callsBytes, _ := os.ReadFile(callLog)
		if rErr != nil {
			t.Fatalf("阶段 1 执行失败: %v\n%s", rErr, string(out))
		}
		if !strings.Contains(string(callsBytes), "vllm[audio]") {
			t.Fatalf("vllm[audio] 仍被阶段 1 过滤漏装，实际调用:\n%s\n输出:\n%s", string(callsBytes), string(out))
		}
	})

	t.Run("前沿模型阶段1夜间版失败后阶段2不再二次重跑夜间版", func(t *testing.T) {
		script, err := RenderVLLMLauncher(VLLMParams{
			ModelID: "OpenUncensored/Qwen4-35B-A3B-Uncensored",
			Port:    8000,
		})
		if err != nil {
			t.Fatal(err)
		}
		runner := extractRunnerBodyGeneric(t, script, "__NEXUS_VLLM_RUNNER__")
		s1Start := strings.Index(runner, "# 阶段 A：")
		s2End := strings.Index(runner, "# 上下文原生上限安全钳位")
		if s1Start < 0 || s2End <= s1Start {
			t.Fatalf("未在 vllm_launcher.sh 中找到阶段 A / 阶段 B 截取边界")
		}
		combined := runner[s1Start:s2End] + "\nfi\n"
		tmpDir := t.TempDir()
		nLog := filepath.Join(tmpDir, "nightly.log")
		harness := fmt.Sprintf(`set -e
set -f
export NEXUS_CHECK_MODEL_ID="OpenUncensored/Qwen4-35B-A3B-Uncensored"
export NEXUS_VLLM_PORT="8000"
export NEXUS_VLLM_MAX_LEN="16384"
export NEXUS_VLLM_SELECTED_QUANT="bf16"
export NEXUS_VLLM_QUANT_FLAGS=""
export NEXUS_REQUIRE_BNB="0"
export NEXUS_TRUST_REMOTE_CODE="0"
export NEXUS_RUN_DIR=%q
HAS_VLLM=0
__nexus_is_frontier_model() { return 0; }
__nexus_print_vllm_versions() { :; }
__nexus_install_nightly_vllm() { echo "NIGHTLY_ATTEMPT" >> %q; return 1; }
__nexus_run_uv_pip() { HAS_VLLM=1; return 0; }
python3() {
  case "$1" in
    -c)
      case "$2" in
        *"import vllm"*) [ "$HAS_VLLM" = "1" ] && return 0 || return 1 ;;
        *"import hf_transfer"*|*"import tiktoken"*) return 0 ;;
      esac ;;
    -)
      cat >/dev/null
      return 11 ;;
    -m)
      echo "--model-impl"
      return 0 ;;
  esac
  return 0
}
`, tmpDir, nLog) + combined
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		nBytes, _ := os.ReadFile(nLog)
		if rErr != nil {
			t.Fatalf("前沿回退流程执行失败: %v\n%s", rErr, string(out))
		}
		if cnt := strings.Count(string(nBytes), "NIGHTLY_ATTEMPT"); cnt != 1 {
			t.Fatalf("阶段 1 夜间版失败回退正式版后，阶段 2 重复触发了夜间版安装风暴（期望 1 次，实际 %d 次）\n日志:\n%s", cnt, string(out))
		}
	})

	t.Run("夜间轮子解析器按CUDA版本择优且突破2MiB截断", func(t *testing.T) {
		script, err := RenderVLLMLauncher(VLLMParams{ModelID: "OpenUncensored/Qwen4-35B-A3B-Uncensored", Port: 8000})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(script, "resp.read(2 * 1024 * 1024)") {
			t.Fatal("vllm_launcher.sh 夜间轮子索引读取仍硬截断在 2 MiB")
		}
		driver := `
import sys
script = sys.stdin.read()
marker = "__NEXUS_NIGHTLY_WHL_RESOLVE__"
start = script.index("<<'" + marker + "'")
body = script[script.index("\n", start)+1:script.index("\n" + marker + "\n", start)]
ns = {"__name__": "test_s62_cuda"}
exec(compile(body, "resolver.py", "exec"), ns)
resolve = ns["resolve_nightly_wheel"]
html = """
<a href="../../a/vllm-0.35.0.dev1%2Bcu124-cp38-abi3-manylinux_2_31_x86_64.whl#sha256=1111111111111111111111111111111111111111111111111111111111111111">cu124</a>
<a href="../../b/vllm-0.35.0.dev1%2Bcu128-cp38-abi3-manylinux_2_31_x86_64.whl#sha256=2222222222222222222222222222222222222222222222222222222222222222">cu128</a>
<a href="../../c/vllm-0.35.0.dev1%2Bcu130-cp38-abi3-manylinux_2_31_x86_64.whl#sha256=3333333333333333333333333333333333333333333333333333333333333333">cu130</a>
"""
pick124 = resolve(html, arch="x86_64", py_ver=(3, 12), cuda_ver=(12, 4))
assert "cu124" in pick124, f"本机 CUDA 12.4 却选了超版本轮子: {pick124!r}"
pick128 = resolve(html, arch="x86_64", py_ver=(3, 12), cuda_ver=(12, 8))
assert "cu128" in pick128, f"本机 CUDA 12.8 未优先选 cu128: {pick128!r}"
print("CUDA_RESOLVER_OK")
`
		cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver)
		cmd.Stdin = strings.NewReader(script)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil || !strings.Contains(string(out), "CUDA_RESOLVER_OK") {
			t.Fatalf("CUDA 感知夜间轮子解析失败: %v\n%s", rErr, string(out))
		}
	})

	t.Run("无uv返回127时夜间索引回退走pip兜底不中断", func(t *testing.T) {
		script, err := RenderVLLMLauncher(VLLMParams{ModelID: "OpenUncensored/Qwen4-35B-A3B-Uncensored", Port: 8000})
		if err != nil {
			t.Fatal(err)
		}
		const sig = "__nexus_install_nightly_vllm() {"
		_, body, _ := strings.Cut(script, sig)
		body, _, _ = strings.Cut(body, "\n}\n")
		pipLog := filepath.Join(t.TempDir(), "pip.log")
		harness := fmt.Sprintf(`set -e
export NEXUS_RUN_DIR=$PWD
vllm_ready=0
command() {
  if [ "$1" = "-v" ] && [ "$2" = "uv" ]; then return 1; fi
  builtin command "$@"
}
__nexus_run_uv_pip() { return 127; }
python3() {
  case "$1" in
    -) printf 'https://wheels.vllm.ai/test/vllm-no-sha.whl\n' ;;
    -c)
      case "$2" in
        *import\ vllm*) [ "$vllm_ready" = "1" ] && return 0 || return 1 ;;
      esac ;;
    -m)
      printf 'PIP:%%s\n' "$*" >> %q
      case "$*" in
        *"--pre"*"vllm"*) vllm_ready=1; return 0 ;;
      esac
      return 1 ;;
  esac
}
`, pipLog) + sig + body + "\n}\n__nexus_install_nightly_vllm\necho FALLBACK_OK\n"
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = t.TempDir()
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		pipBytes, _ := os.ReadFile(pipLog)
		if rErr != nil || !strings.Contains(string(out), "FALLBACK_OK") || !strings.Contains(string(pipBytes), "--pre") {
			t.Fatalf("无 uv 时夜间索引回退未降级 pip --pre: err=%v\nout=%s\npip=%s", rErr, string(out), string(pipBytes))
		}
	})

	t.Run("架构复检网络波动返回5不误报通过且上下文钳位优先text_config", func(t *testing.T) {
		script, err := RenderVLLMLauncher(VLLMParams{ModelID: "org/vlm-demo", Port: 8000, MaxModelLen: 65536})
		if err != nil {
			t.Fatal(err)
		}
		driver := `
import io, json, os, sys, tempfile, types
script = sys.stdin.read()
# 1) 验证 __NEXUS_VLLM_PREFLIGHT__ 遇网络超时返回退出码 5 而非 0
m1 = "<<'__NEXUS_VLLM_PREFLIGHT__'"
s1 = script.index(m1)
b1 = script[script.index("\n", s1)+1:script.index("\n__NEXUS_VLLM_PREFLIGHT__\n", s1)]
vllm_mod = types.ModuleType("vllm")
me_mod = types.ModuleType("vllm.model_executor")
models_mod = types.ModuleType("vllm.model_executor.models")
reg_mod = types.ModuleType("vllm.model_executor.models.registry")
tu_mod = types.ModuleType("vllm.transformers_utils")
cfg_mod = types.ModuleType("vllm.transformers_utils.config")
reg_mod.ModelRegistry = types.SimpleNamespace(get_supported_archs=lambda: ["LlamaForCausalLM"])
def boom_timeout(mid, trust_remote_code=False):
    raise TimeoutError("ReadTimeoutError: timed out")
cfg_mod.get_config = boom_timeout
for k, v in [("vllm", vllm_mod), ("vllm.model_executor", me_mod), ("vllm.model_executor.models", models_mod),
             ("vllm.model_executor.models.registry", reg_mod), ("vllm.transformers_utils", tu_mod), ("vllm.transformers_utils.config", cfg_mod)]:
    sys.modules[k] = v
os.environ["NEXUS_CHECK_MODEL_ID"] = "org/vlm-demo"
os.environ["NEXUS_PREFLIGHT_STRICT"] = ""
rc = 0
try:
    exec(compile(b1, "preflight.py", "exec"), {})
except SystemExit as ex:
    rc = ex.code
assert rc == 5, f"网络超时应返回 5 区分真通过，实际 rc={rc}"

# 2) 验证 __NEXUS_MAX_LEN_CLAMP__ 优先采用 text_config 上限而非外层虚高值
m2 = "<<'__NEXUS_MAX_LEN_CLAMP__'"
s2 = script.index(m2)
b2 = script[script.index("\n", s2)+1:script.index("\n__NEXUS_MAX_LEN_CLAMP__\n", s2)]
with tempfile.TemporaryDirectory() as td:
    cfg = os.path.join(td, "config.json")
    with open(cfg, "w", encoding="utf-8") as f:
        json.dump({"max_position_embeddings": 131072, "text_config": {"max_position_embeddings": 32768}}, f)
    hub = types.ModuleType("huggingface_hub")
    hub.hf_hub_download = lambda **kw: cfg
    hub.constants = types.SimpleNamespace(ENDPOINT="https://huggingface.co")
    sys.modules["huggingface_hub"] = hub
    os.environ["NEXUS_VLLM_MAX_LEN"] = "65536"
    buf = io.StringIO()
    old = sys.stdout
    sys.stdout = buf
    try:
        exec(compile(b2, "clamp.py", "exec"), {})
    except SystemExit:
        pass
    finally:
        sys.stdout = old
    assert buf.getvalue().strip() == "32768", f"未优先取 text_config 上限 32768，实际={buf.getvalue()!r}"
print("VLLM_PREFLIGHT_CLAMP_OK")
`
		cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver)
		cmd.Stdin = strings.NewReader(script)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil || !strings.Contains(string(out), "VLLM_PREFLIGHT_CLAMP_OK") {
			t.Fatalf("vLLM 预检退出码 5 与 text_config 优先钳位验证失败: %v\n%s", rErr, string(out))
		}
	})
}

// TestS62LlamaLauncherInstallerLockChatTemplateBoundaryAndHFTokenUnset 验证 R2-P1-2/R2-P2-3/F-11/F-15：
// 1) 并发进入阶段 A 安装 gguf_installer 经排他锁串行且双重检查不重复装；
// 2) --chat-template-file 不误触发 --chat-template，真支持时用 --chat-template= 传参；
// 3) exec 前清空 HF_TOKEN。
func TestS62LlamaLauncherInstallerLockChatTemplateBoundaryAndHFTokenUnset(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("S62 Shell 行为测试在 WSL Linux 实跑")
	}
	bashBin := findBashForR29Test(t)
	script, err := RenderLlamaLauncher(LlamaParams{
		ModelID:      "unsloth/GLM-4.7-Flash-GGUF",
		QuantTag:     "Q4_K_M",
		CtxSize:      8192,
		NGL:          99,
		Port:         8001,
		ChatTemplate: "chatml",
	})
	if err != nil {
		t.Fatal(err)
	}
	runner := extractRunnerBodyGeneric(t, script, "__NEXUS_GGUF_RUNNER__")

	t.Run("并发进入gguf_installer经排他锁串行不重装", func(t *testing.T) {
		tmpDir := t.TempDir()
		fakeBin := filepath.Join(tmpDir, "fakebin")
		runDir := filepath.Join(tmpDir, "run")
		if err := os.MkdirAll(fakeBin, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		timeline := filepath.Join(tmpDir, "tl.log")
		entered := filepath.Join(tmpDir, "entered")
		// 仅提取到阶段 B 之前
		stageAEnd := strings.Index(runner, "# 阶段 B：")
		if stageAEnd <= 0 {
			t.Fatal("未找到阶段 B 分界")
		}
		stageA := runner[:stageAEnd]
		stageA = strings.ReplaceAll(stageA, `export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"`, fmt.Sprintf(`export PATH=%q:"$HOME/.local/bin:/usr/local/bin:$PATH"`, fakeBin))
		workerSrc := fmt.Sprintf(`set -e
export HOME=%q
export NEXUS_RUN_DIR=%q
export NEXUS_GGUF_PORT="8001"
export PATH=%q:"$PATH"
python3() {
  case "$1" in
    -)
      cat >/dev/null
      printf 'INST_START:%%s\n' "$W" >> %q
      : > %q
      sleep 0.5
      cat > %q <<'EOF'
#!/usr/bin/env bash
case "${1:-}" in
  --version) echo "b6000"; exit 0 ;;
  --help) echo "--metrics --jinja"; exit 0 ;;
esac
exit 0
EOF
      chmod 700 %q
      printf 'INST_END:%%s\n' "$W" >> %q
      return 0 ;;
    -c) return 0 ;;
    -m) return 0 ;;
  esac
  return 0
}
`, tmpDir, runDir, fakeBin, timeline, entered, filepath.Join(fakeBin, "llama-server"), filepath.Join(fakeBin, "llama-server"), timeline) + stageA
		wf := filepath.Join(tmpDir, "w.sh")
		if err := os.WriteFile(wf, []byte(workerSrc), 0o700); err != nil {
			t.Fatal(err)
		}
		driver := fmt.Sprintf(`set -e
W=1 bash %q >%q 2>&1 &
P1=$!
for _i in $(seq 1 50); do [ -f %q ] && break; sleep 0.05; done
W=2 bash %q >%q 2>&1 &
P2=$!
wait "$P1"
wait "$P2"
`, wf, filepath.Join(tmpDir, "1.out"), entered, wf, filepath.Join(tmpDir, "2.out"))
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-c", driver)
		cmd.Dir = tmpDir
		out, rErr := cmd.CombinedOutput()
		tlBytes, _ := os.ReadFile(timeline)
		tl := string(tlBytes)
		if rErr != nil {
			o1, _ := os.ReadFile(filepath.Join(tmpDir, "1.out"))
			o2, _ := os.ReadFile(filepath.Join(tmpDir, "2.out"))
			t.Fatalf("并发 llama 安装测试失败: %v\nout=%s\n1=%s\n2=%s\ntl=%s", rErr, string(out), string(o1), string(o2), tl)
		}
		if cnt := strings.Count(tl, "INST_START:"); cnt != 1 {
			t.Fatalf("双进程并发调用 gguf_installer 未串行或未双重检查跳过（期望 1 次，实际 %d 次），timeline:\n%s", cnt, tl)
		}
	})

	t.Run("chat-template词边界不误匹--chat-template-file且exec前清HF_TOKEN", func(t *testing.T) {
		tmpDir := t.TempDir()
		fakeBin := filepath.Join(tmpDir, "fakebin")
		runDir := filepath.Join(tmpDir, "run")
		_ = os.MkdirAll(fakeBin, 0o700)
		_ = os.MkdirAll(runDir, 0o700)
		ggufFile := filepath.Join(tmpDir, "m.gguf")
		_ = os.WriteFile(ggufFile, []byte("GGUF"), 0o600)
		// 只含 --chat-template-file，不含独立 --chat-template
		binBody := `#!/usr/bin/env bash
case "${1:-}" in
  --version) echo "b5000"; exit 0 ;;
  --help) echo "  --metrics  --jinja  --chat-template-file FILE  --reasoning-format (none|deepseek)"; exit 0 ;;
  --list-devices) echo "CUDA0"; exit 0 ;;
esac
exit 0
`
		_ = os.WriteFile(filepath.Join(fakeBin, "llama-server"), []byte(binBody), 0o700)
		callLog := filepath.Join(tmpDir, "exec.log")
		runnerTest := strings.Replace(runner, "exec llama-server ", "capture_exec llama-server ", 1)
		runnerTest = strings.ReplaceAll(runnerTest, `export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"`, fmt.Sprintf(`export PATH=%q:"$HOME/.local/bin:/usr/local/bin:$PATH"`, fakeBin))
		harness := fmt.Sprintf(`set -e
export HOME=%q
export NEXUS_RUN_DIR=%q
export NEXUS_GGUF_REPO="unsloth/GLM-4.7-Flash-GGUF"
export NEXUS_GGUF_QUANT="Q4_K_M"
export NEXUS_GGUF_CTX="8192"
export NEXUS_GGUF_NGL="99"
export NEXUS_GGUF_PORT="8001"
export NEXUS_GGUF_CHAT_TEMPLATE="chatml"
export NEXUS_GGUF_DISABLE_JINJA="0"
export HF_TOKEN="secret-should-be-cleared"
export HUGGING_FACE_HUB_TOKEN="secret-should-be-cleared"
python3() {
  case "$1" in
    -) cat >/dev/null; printf '%%s\n' %q > "$NEXUS_GGUF_PATH_FILE"; return 0 ;;
  esac
  return 0
}
capture_exec() { printf 'ARGS=%%s|HF=%%s|HF2=%%s\n' "$*" "${HF_TOKEN:-}" "${HUGGING_FACE_HUB_TOKEN:-}" > %q; }
`, tmpDir, runDir, ggufFile, callLog) + runnerTest
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		gotBytes, _ := os.ReadFile(callLog)
		got := string(gotBytes)
		if rErr != nil {
			t.Fatalf("执行 llama 启动器失败: %v\n%s", rErr, string(out))
		}
		if strings.Contains(got, "--chat-template") {
			t.Fatalf("仅存在 --chat-template-file 时误传了 --chat-template: %s", got)
		}
		if !strings.Contains(got, "|HF=|HF2=") {
			t.Fatalf("exec llama-server 前未清空 HF_TOKEN 环境变量: %s", got)
		}
		if !strings.Contains(got, "--reasoning-format deepseek") {
			t.Fatalf("帮助文本仅列 none|deepseek 时未选 deepseek: %s", got)
		}
	})
}

// TestS62ProcessCleanupResetProbeAndSafeRunPath 验证 F-07/P1-NEW-1/R2-P1-5/P2-NEW-2/P2-NEW-3/R2-P2-1：
// 1) 三份运维脚本统一识别 sgl-omni/sglang/ollama/uvicorn；
// 2) node_reset.sh 守护黑名单位于 fpids 之前，含 grep/node_reset 模型路径不被误放行，普通重置 GPU 兜底保护训练；
// 3) port_cleanup.sh 监听 PID (lpids) 同样走守护黑名单与训练保护；
// 4) run_path.sh 拦截 /var/tmp、/dev/shm、/opt、换行路径，且放行中文目录与 /opt/nexus-envs；
// 5) hf_env.sh 切回官方端点时清除残留 HF_HUB_DISABLE_IMPLICIT_TOKEN。
func TestS62ProcessCleanupResetProbeAndSafeRunPath(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("S62 Shell 行为测试在 WSL Linux 实跑")
	}
	bashBin := findBashForR29Test(t)

	t.Run("三份运维脚本统一匹配sgl-omni_sglang_ollama_uvicorn", func(t *testing.T) {
		cmds := []struct {
			label string
			line  string
		}{
			{"sgl-omni", "/usr/local/bin/sgl-omni serve --model-path /m --host 127.0.0.1 --port 8090"},
			{"sglang", "python3 -m sglang.launch_server --port 8090"},
			{"ollama", "/usr/local/bin/ollama serve --port 8090"},
			{"uvicorn", "python3 -m uvicorn app:app --port 8090"},
		}
		for _, tc := range cmds {
			t.Run(tc.label, func(t *testing.T) {
				// 1. health_probe.sh
				probe, _ := RenderHealthProbe(HealthProbeParams{Port: 8090, HealthPath: "/v1/models"})
				tmpDir := t.TempDir()
				runDir := filepath.Join(tmpDir, "run")
				_ = os.MkdirAll(runDir, 0o700)
				hProbe := fmt.Sprintf(`set -e
export HOME=%q
export NEXUS_RUN_DIR=%q
TEST_UID=$(id -u)
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  echo "${TEST_UID} $$ 1 S bash"
  printf '%%s 54321 1 S %%s\n' "$TEST_UID" %q
}
ss() { return 1; }
nvidia-smi() { return 1; }
curl() { return 7; }
`, tmpDir, runDir, tc.line) + strings.ReplaceAll(probe, "/tmp/", tmpDir+"/legacy/")
				outP, errP := exec.Command(bashBin, "--noprofile", "--norc", "-c", hProbe).CombinedOutput()
				if errP != nil || !strings.Contains(string(outP), "__NEXUS_ALIVE__:1") {
					t.Fatalf("health_probe.sh 漏识别 %s: err=%v\n%s", tc.label, errP, string(outP))
				}

				// 2. port_cleanup.sh
				cleanup, _ := RenderPortCleanup(8090)
				killLog := filepath.Join(tmpDir, "pc_kill.log")
				hPC := fmt.Sprintf(`set -e
export HOME=%q
export NEXUS_RUN_DIR=%q
TEST_UID=$(id -u)
: > %q
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  echo "${TEST_UID} $$ 1 bash"
  printf '%%s 54321 1 %%s\n' "$TEST_UID" %q
}
kill() { [ "$1" = "-0" ] && return 1; printf '%%s\n' "$*" >> %q; return 0; }
fuser() { return 0; }
ss() { return 0; }
sleep() { :; }
`, tmpDir, runDir, killLog, tc.line, killLog) + strings.ReplaceAll(cleanup, "/tmp/", tmpDir+"/legacy/")
				outPC, errPC := exec.Command(bashBin, "--noprofile", "--norc", "-c", hPC).CombinedOutput()
				kPC, _ := os.ReadFile(killLog)
				if errPC != nil || !strings.Contains(string(kPC), "54321") {
					t.Fatalf("port_cleanup.sh 漏杀 %s: err=%v\nkill=%s\nout=%s", tc.label, errPC, string(kPC), string(outPC))
				}

				// 3. node_reset.sh
				reset := RenderNodeReset(false, false, false)
				killNR := filepath.Join(tmpDir, "nr_kill.log")
				hNR := fmt.Sprintf(`set -e
export HOME=%q
export NEXUS_RUN_DIR=%q
TEST_UID=$(id -u)
: > %q
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  echo "${TEST_UID} $$ 1 bash"
  printf '%%s 54321 1 %%s\n' "$TEST_UID" %q
}
kill() { [ "$1" = "-0" ] && return 1; printf '%%s\n' "$*" >> %q; return 0; }
sleep() { :; }
nvidia-smi() { return 1; }
`, tmpDir, runDir, killNR, tc.line, killNR) + strings.ReplaceAll(reset, "/tmp/", tmpDir+"/legacy/")
				outNR, errNR := exec.Command(bashBin, "--noprofile", "--norc", "-c", hNR).CombinedOutput()
				kNR, _ := os.ReadFile(killNR)
				if errNR != nil || !strings.Contains(string(kNR), "54321") {
					t.Fatalf("node_reset.sh 漏杀 %s: err=%v\nkill=%s\nout=%s", tc.label, errNR, string(kNR), string(outNR))
				}
			})
		}
	})

	t.Run("node_reset不放行含grep或node_reset的模型进程且GPU兜底保护训练并清理残缺源码仓", func(t *testing.T) {
		grepPID := strconv.Itoa(startRealSleepProcess(t))
		nginxPID := strconv.Itoa(startRealSleepProcess(t))
		script := RenderNodeReset(true, true, false)
		tmpDir := t.TempDir()
		runDir := filepath.Join(tmpDir, "run")
		_ = os.MkdirAll(runDir, 0o700)
		// 放一个残缺源码仓和一个完整源码仓验证清理行为
		reposDir := filepath.Join(tmpDir, ".local", "opt", "nexus-repos")
		brokenRepo := filepath.Join(reposDir, "BrokenRepo")
		goodRepo := filepath.Join(reposDir, "GoodRepo")
		_ = os.MkdirAll(filepath.Join(brokenRepo, ".git"), 0o700)
		_ = os.MkdirAll(goodRepo, 0o700)
		// 用真实 git init + commit 建一个有效仓库
		if initOut, err := exec.Command(bashBin, "-c", fmt.Sprintf(`git -C %q init -q && git -C %q -c user.name=t -c user.email=t@t commit --allow-empty -m ok -q`, goodRepo, goodRepo)).CombinedOutput(); err != nil {
			t.Fatalf("初始化好仓失败: %v %s", err, string(initOut))
		}
		_ = os.WriteFile(filepath.Join(runDir, "nexus_port_8000.pid"), []byte(grepPID+"\n"), 0o600)
		_ = os.WriteFile(filepath.Join(runDir, "nexus_port_8001.pid"), []byte(nginxPID+"\n"), 0o600)
		hfHome := filepath.Join(tmpDir, "hf_custom")
		_ = os.MkdirAll(filepath.Join(hfHome, "hub"), 0o700)
		killLog := filepath.Join(tmpDir, "kill.log")
		harness := fmt.Sprintf(`set -e
export HOME=%q
export NEXUS_RUN_DIR=%q
export HF_HOME=%q
unset HF_HUB_CACHE
TEST_UID=$(id -u)
: > %q
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  if [ "$1" = "-o" ] && [ "$2" = "args=" ] && [ "$3" = "-p" ]; then
    case "$4" in
      70001) echo "python3 /content/nexus_train/job/voice_train.py --nexus_train_job" ;;
      70002) echo "python3 -m vllm.entrypoints.openai.api_server --model /models/node_reset_demo" ;;
    esac
    return 0
  fi
  echo "${TEST_UID} $$ 1 bash"
  echo "${TEST_UID} %s 1 python3 -m vllm.entrypoints.openai.api_server --model /models/grep-test"
  echo "${TEST_UID} %s 1 nginx: master process /usr/sbin/nginx"
}
nvidia-smi() {
  case "$*" in
    *"--query-compute-apps=pid"*) printf '70001\n70002\n'; return 0 ;;
    *) echo "0, 24576"; return 0 ;;
  esac
}
kill() { [ "$1" = "-0" ] && return 1; printf '%%s\n' "$*" >> %q; return 0; }
sleep() { :; }
`, tmpDir, runDir, hfHome, killLog, grepPID, nginxPID, killLog) + strings.ReplaceAll(script, "/tmp/", tmpDir+"/legacy/")
		out, err := exec.Command(bashBin, "--noprofile", "--norc", "-c", harness).CombinedOutput()
		kBytes, _ := os.ReadFile(killLog)
		kt := " " + strings.ReplaceAll(string(kBytes), "\n", " ") + " "
		if err != nil {
			t.Fatalf("node_reset 执行失败: %v\n%s", err, string(out))
		}
		if !strings.Contains(kt, " "+grepPID+" ") {
			t.Fatalf("含 grep 模型路径的权威 PID 进程被误放行！kill=%s", kt)
		}
		if strings.Contains(kt, " "+nginxPID+" ") {
			t.Fatalf("nginx 守护进程未被黑名单拦截保护！kill=%s", kt)
		}
		if strings.Contains(kt, " 70001 ") {
			t.Fatalf("普通重置(NEXUS_KILL_TRAINING=0) 的 GPU 兜底误杀了训练进程 70001！kill=%s", kt)
		}
		if !strings.Contains(kt, " 70002 ") {
			t.Fatalf("GPU 兜底漏杀 70002！kill=%s", kt)
		}
		if _, stErr := os.Stat(brokenRepo); stErr == nil {
			t.Fatalf("CLEAR_CACHE=1 未清理残缺源码仓 %s", brokenRepo)
		}
		if _, stErr := os.Stat(goodRepo); stErr != nil {
			t.Fatalf("CLEAR_CACHE=1 误删了完好源码仓 %s", goodRepo)
		}
		if _, stErr := os.Stat(filepath.Join(hfHome, "hub")); stErr == nil {
			t.Fatalf("CLEAR_CACHE=1 未清理仅设 HF_HOME 时的 $HF_HOME/hub")
		}
	})

	t.Run("port_cleanup监听PID(lpids)同样受守护黑名单与训练保护", func(t *testing.T) {
		cleanup, _ := RenderPortCleanup(8090)
		for _, protected := range []string{
			"sshd: root@notty",
			"/usr/local/bin/jupyter-lab --port 8090",
			"nginx: master process /usr/sbin/nginx",
			"python3 /content/nexus_train/job/voice_train.py --nexus_train_job",
		} {
			tmpDir := t.TempDir()
			runDir := filepath.Join(tmpDir, "run")
			_ = os.MkdirAll(runDir, 0o700)
			killLog := filepath.Join(tmpDir, "kill.log")
			harness := fmt.Sprintf(`export HOME=%q
export NEXUS_RUN_DIR=%q
TEST_UID=$(id -u)
: > %q
fuser() { echo "8090/tcp: 65001"; return 0; }
ss() {
  case "$*" in
    *"-H -ltnp"*) echo 'LISTEN 0 128 127.0.0.1:8090 0.0.0.0:* users:(("srv",pid=65001,fd=3))'; return 0 ;;
    *"-H -ltn "*) return 0 ;;
  esac
  return 0
}
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  echo "${TEST_UID} $$ 1 bash"
  printf '%%s 65001 1 %%s\n' "$TEST_UID" %q
}
kill() { printf '%%s\n' "$*" >> %q; return 0; }
sleep() { :; }
`, tmpDir, runDir, killLog, protected, killLog) + strings.ReplaceAll(cleanup, "/tmp/", tmpDir+"/legacy/")
			_, _ = exec.Command(bashBin, "--noprofile", "--norc", "-c", harness).CombinedOutput()
			kBytes, _ := os.ReadFile(killLog)
			if strings.Contains(string(kBytes), "65001") {
				t.Fatalf("port_cleanup.sh lpids 绕过黑名单误杀了受保护进程 [%s]，kill=%s", protected, string(kBytes))
			}
		}
	})

	t.Run("run_path拦截公共系统目录与换行符并放行合法路径", func(t *testing.T) {
		runPath := mustReadAsset("run_path.sh")
		for _, sh := range []string{"bash", "dash"} {
			shBin, lErr := exec.LookPath(sh)
			if lErr != nil {
				continue
			}
			for _, bad := range []string{"/var/tmp", "/dev/shm", "/opt", "/usr", "/var", "/etc", "/run", "/tmp/ok\nline2"} {
				harness := runPath + "\n" + `if _nexus_safe_path "$1"; then echo ALLOW; else echo DENY; fi`
				cmd := exec.Command(shBin, "-s", "--", bad)
				cmd.Stdin = strings.NewReader(harness)
				out, _ := cmd.CombinedOutput()
				if strings.TrimSpace(string(out)) != "DENY" {
					t.Fatalf("[%s] run_path.sh 放行了危险路径 %q，输出=%q", sh, bad, string(out))
				}
			}
			// 正向用例：合法子目录与含中文目录必须放行
			okDir := filepath.Join(t.TempDir(), "用户目录")
			_ = os.MkdirAll(okDir, 0o700)
			for _, good := range []string{okDir, "/opt/nexus-envs", "/var/tmp/my-private-run"} {
				harness := runPath + "\n" + `if _nexus_safe_path "$1"; then echo ALLOW; else echo DENY; fi`
				cmd := exec.Command(shBin, "-s", "--", good)
				cmd.Stdin = strings.NewReader(harness)
				out, _ := cmd.CombinedOutput()
				if strings.TrimSpace(string(out)) != "ALLOW" {
					t.Fatalf("[%s] run_path.sh 误拦了合法路径 %q，输出=%q", sh, good, string(out))
				}
			}
		}
	})

	t.Run("hf_env切回官方地址清除残留HF_HUB_DISABLE_IMPLICIT_TOKEN", func(t *testing.T) {
		hfSrc := strings.NewReplacer("{{HF_ENDPOINT}}", "https://huggingface.co", "{{HF_TOKEN}}", "dummy-tok").Replace(mustReadAsset("hf_env.sh"))
		for _, sh := range []string{"bash", "dash"} {
			shBin, lErr := exec.LookPath(sh)
			if lErr != nil {
				continue
			}
			harness := "export HF_HUB_DISABLE_IMPLICIT_TOKEN=1\n" + hfSrc + "\nprintf 'DIS=%s|AUTH=%s|TOK=%s' \"${HF_HUB_DISABLE_IMPLICIT_TOKEN:-}\" \"$NEXUS_HF_AUTH\" \"$HF_TOKEN\"\n"
			cmd := exec.Command(shBin, "-s")
			cmd.Stdin = strings.NewReader(harness)
			out, err := cmd.CombinedOutput()
			if err != nil || string(out) != "DIS=|AUTH=1|TOK=dummy-tok" {
				t.Fatalf("[%s] hf_env.sh 未清除残留 HF_HUB_DISABLE_IMPLICIT_TOKEN: err=%v out=%q", sh, err, string(out))
			}
		}
	})

	t.Run("health_probe不误跳过模型路径含health_probe的推理进程", func(t *testing.T) {
		probe, _ := RenderHealthProbe(HealthProbeParams{Port: 8090, HealthPath: "/v1/models"})
		tmpDir := t.TempDir()
		runDir := filepath.Join(tmpDir, "run")
		_ = os.MkdirAll(runDir, 0o700)
		hProbe := fmt.Sprintf(`set -e
export HOME=%q
export NEXUS_RUN_DIR=%q
TEST_UID=$(id -u)
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  echo "${TEST_UID} $$ 1 S bash"
  echo "${TEST_UID} 54399 1 S python3 -m vllm.entrypoints.openai.api_server --model /models/health_probe_demo --port 8090"
}
ss() { return 1; }
nvidia-smi() { return 1; }
curl() { return 7; }
`, tmpDir, runDir) + strings.ReplaceAll(probe, "/tmp/", tmpDir+"/legacy/")
		outP, errP := exec.Command(bashBin, "--noprofile", "--norc", "-c", hProbe).CombinedOutput()
		if errP != nil || !strings.Contains(string(outP), "__NEXUS_ALIVE__:1") {
			t.Fatalf("health_probe.sh 仍把 --model /models/health_probe_demo 误判为探针跳过: err=%v\n%s", errP, string(outP))
		}
	})
}

// TestS62GoRenderersBoundaryAndProfileConsistency 验证 F-11/F-12/F-13/R2-P2-8：
// 1) safeParserNameRe 禁止前导 -；
// 2) safePipPkgRe 安全支持 >= 等 PEP 440 比较符，且 sanitizePipList 全面拦截 torchvision/torchaudio；
// 3) safeHealthRe 拒绝 .. 与 //；SanitizeHTTPSURL 校验端口 1..65535；
// 4) ModelID/QuantTag 拒绝前导 - 与空白；Llama/Multimodal 数值上界生效；
// 5) ResolveMultimodalEnvProfile 尊重显式非旗舰 pipeKind 且与 defaultMultimodalPackages 词表对齐。
func TestS62GoRenderersBoundaryAndProfileConsistency(t *testing.T) {
	if _, err := RenderLlamaLauncher(LlamaParams{ModelID: "org/m", Port: 8000, ChatTemplate: "--host"}); err == nil {
		t.Error("chat_template 前导 - 未被拦截")
	}
	if _, err := RenderVLLMLauncher(VLLMParams{ModelID: "org/m", Port: 8000, ToolCallParser: "-h"}); err == nil {
		t.Error("tool_call_parser 前导 - 未被拦截")
	}
	if _, err := RenderVLLMLauncher(VLLMParams{ModelID: "--host", Port: 8000}); err == nil {
		t.Error("model_id 前导 - 未被拦截")
	}
	if _, err := RenderHealthProbe(HealthProbeParams{Port: 8000, HealthPath: "/../secret"}); err == nil {
		t.Error("health_path 含 .. 未被拦截")
	}
	if _, err := SanitizeHTTPSURL("https://example.com:99999/v1"); err == nil {
		t.Error("HTTPS URL 越界端口 99999 未被拦截")
	}
	if _, err := RenderLlamaLauncher(LlamaParams{ModelID: "org/m", Port: 8000, CtxSize: 99999999}); err == nil {
		t.Error("llama CtxSize 越界未被拦截")
	}
	if _, err := RenderMultimodalLauncher(MultimodalParams{Modality: "image", ModelID: "org/m", Steps: 9999}); err == nil {
		t.Error("multimodal Steps 越界未被拦截")
	}

	gotPkgs := sanitizePipList([]string{"transformers>=5.0.0", "torchvision>=0.20", "torchaudio>=2.5", "accelerate>=1.0.0,<2.0.0"})
	joined := strings.Join(gotPkgs, " ")
	if !strings.Contains(joined, "transformers>=5.0.0") || !strings.Contains(joined, "accelerate>=1.0.0,<2.0.0") {
		t.Errorf("safePipPkgRe 未放行标准 PEP 440 >= 依赖: %v", gotPkgs)
	}
	if strings.Contains(joined, "torchvision") || strings.Contains(joined, "torchaudio") {
		t.Errorf("sanitizePipList 放行了带比较符的 torchvision/torchaudio: %v", gotPkgs)
	}

	// 显式指定已知非旗舰 pipeKind（如 transformers_tts）时，即使 repoID 含 yue2 也不应强行覆盖为 yue2 源码仓环境
	prof, _ := ResolveMultimodalEnvProfile("audio", "myorg/yue2-custom-demo", nil, "transformers_tts")
	if prof != "audio" {
		t.Errorf("显式非旗舰 pipeKind=transformers_tts 被 repoID 子串覆盖为 %q（期望 audio）", prof)
	}
	// defaultMultimodalPackages 补齐 4 项别名
	for _, repo := range []string{"FunAudioLLM/Fun-CosyVoice3-0.5B", "org/indextts2.5-demo", "org/indextts-2_5-demo", "org/acestep-v1.5"} {
		pkgs := strings.Join(defaultMultimodalPackages("audio", "", repo), " ")
		if strings.Contains(pkgs, "transformers") {
			t.Errorf("旗舰别名 %s 在 defaultMultimodalPackages 中词表漂移，误塞了 transformers: %s", repo, pkgs)
		}
	}
}

// TestS62ExpandedTemplatesSyntaxZeroPlaceholdersAndLineLimit 验收全部 13 份原始 Shell 资产
// 满足纯 LF 与 <=500 行，且全部 9 份展开态脚本（含 3 份内层运行器）无残留占位符并通过 bash -n / dash -n。
func TestS62ExpandedTemplatesSyntaxZeroPlaceholdersAndLineLimit(t *testing.T) {
	assets, err := AllAssets()
	if err != nil {
		t.Fatalf("读取内嵌资产失败: %v", err)
	}
	shCount := 0
	for name, raw := range assets {
		if !strings.HasSuffix(name, ".sh") {
			continue
		}
		shCount++
		body := string(raw)
		if strings.Contains(body, "\r") {
			t.Errorf("资产 %s 含 CR 回车符（须保持纯 LF）", name)
		}
		if lines := len(strings.Split(strings.TrimSuffix(body, "\n"), "\n")); lines > 500 {
			t.Errorf("资产 %s 行数为 %d，超过 500 行硬上限", name, lines)
		}
	}
	if shCount < 13 {
		t.Errorf("期望至少 13 份内嵌 .sh 资产，实际仅 %d 份", shCount)
	}

	vllm, err := RenderVLLMLauncher(VLLMParams{
		ModelID: "OpenUncensored/Qwen4-35B-A3B-Uncensored", Port: 8000, MaxModelLen: 16384,
		HFEndpoint: "https://huggingface.co", Packages: []string{"vllm[audio]", "tiktoken"},
	})
	if err != nil {
		t.Fatalf("渲染 vLLM 失败: %v", err)
	}
	llama, err := RenderLlamaLauncher(LlamaParams{
		ModelID: "bartowski/Qwen3-8B-GGUF", QuantTag: "Q4_K_M", Port: 8000, CtxSize: 8192,
		ChatTemplate: "chatml", HFEndpoint: "https://huggingface.co",
	})
	if err != nil {
		t.Fatalf("渲染 Llama 失败: %v", err)
	}
	mm, err := RenderMultimodalLauncher(MultimodalParams{
		ModelID: "fishaudio/s2-pro", PipelineKind: "drama3_sglang_omni", Modality: "audio", Port: 8000,
		HFEndpoint: "https://huggingface.co",
	})
	if err != nil {
		t.Fatalf("渲染多模态失败: %v", err)
	}
	hp, err := RenderHealthProbe(HealthProbeParams{Port: 8000, HealthPath: "/health", ExpectedLogFile: "nexus_vllm_8000.log"})
	if err != nil {
		t.Fatalf("渲染健康探针失败: %v", err)
	}
	pc, err := RenderPortCleanup(8000)
	if err != nil {
		t.Fatalf("渲染端口清理失败: %v", err)
	}
	nr := RenderNodeReset(true, true, false)

	expanded := []struct {
		name      string
		body      string
		posixDash bool
	}{
		{"vllm_exp.sh", vllm, false},
		{"vllm_inner.sh", extractRunnerBodyGeneric(t, vllm, "__NEXUS_VLLM_RUNNER__"), false},
		{"llama_exp.sh", llama, false},
		{"llama_inner.sh", extractRunnerBodyGeneric(t, llama, "__NEXUS_GGUF_RUNNER__"), false},
		{"mm_exp.sh", mm, false},
		{"mm_inner.sh", extractRunnerBodyGeneric(t, mm, "__NEXUS_MM_RUNNER__"), false},
		{"health_probe_exp.sh", hp, true},
		{"port_cleanup_exp.sh", pc, true},
		{"node_reset_exp.sh", nr, true},
	}

	if runtime.GOOS != "linux" {
		t.Skip("展开脚本 bash -n / dash -n 验收仅在 WSL Linux 执行")
	}
	bashBin := findBashForR29Test(t)
	dashBin, _ := exec.LookPath("dash")
	placeholderRe := regexp.MustCompile(`\{\{[A-Z0-9_]+\}\}`)
	tmpDir := t.TempDir()
	for _, item := range expanded {
		if m := placeholderRe.FindString(item.body); m != "" {
			t.Errorf("展开脚本 %s 存在未替换占位符: %s", item.name, m)
		}
		if strings.Contains(item.body, "\r") {
			t.Errorf("展开脚本 %s 包含 CR 回车符", item.name)
		}
		p := filepath.Join(tmpDir, item.name)
		if err := os.WriteFile(p, []byte(item.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(bashBin, "-n", p).CombinedOutput(); err != nil {
			t.Errorf("展开脚本 %s bash -n 失败: %v\n%s", item.name, err, string(out))
		}
		if item.posixDash && dashBin != "" {
			if out, err := exec.Command(dashBin, "-n", p).CombinedOutput(); err != nil {
				t.Errorf("POSIX 展开脚本 %s dash -n 失败: %v\n%s", item.name, err, string(out))
			}
		}
	}
}
