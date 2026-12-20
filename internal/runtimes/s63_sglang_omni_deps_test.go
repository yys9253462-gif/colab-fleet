package runtimes

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func initOfflineFakeGitRepo(t *testing.T, repoDir, pyproject string) string {
	t.Helper()
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pyproject.toml"), []byte(pyproject), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "test@example.invalid"},
		{"config", "user.name", "Test"},
		{"add", "pyproject.toml"},
		{"commit", "-q", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v 失败: %v\n%s", args, err, string(out))
		}
	}
	revCmd := exec.Command("git", "rev-parse", "HEAD")
	revCmd.Dir = repoDir
	out, err := revCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git rev-parse HEAD 失败: %v\n%s", err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestS63SglangOmniUsesUvPrereleaseAndProtobufOverrideWithoutPreLockingCu128Torch(t *testing.T) {
	bashBin := findBashForR29Test(t)

	script, err := RenderMultimodalLauncher(MultimodalParams{
		Modality:     "audio",
		ModelID:      "fishaudio/drama-3-int4",
		PipelineKind: "drama3_sglang_omni",
		Port:         8090,
	})
	if err != nil {
		t.Fatalf("渲染 Drama 3 启动脚本失败: %v", err)
	}
	runner := extractRunnerBodyGeneric(t, script, "__NEXUS_MM_RUNNER__")
	setupStart := strings.Index(runner, "# 按音频旗舰引擎家族")
	if setupStart < 0 {
		t.Fatalf("未定位音频环境安装起点")
	}
	relEnd := strings.Index(runner[setupStart:], `if ! "$NEXUS_MM_PY" -c "import `)
	if relEnd <= 0 {
		t.Fatalf("未定位音频环境安装终点: start=%d relEnd=%d", setupStart, relEnd)
	}
	audioSetup := runner[setupStart : setupStart+relEnd]

	makeFakePy := func(t *testing.T, fakeBin, pipLog, stateFile string) string {
		t.Helper()
		pyPath := filepath.Join(fakeBin, "fake_mm_py")
		body := fmt.Sprintf(`#!/usr/bin/env bash
if [ "$1" = "-" ]; then
  exec python3 "$@"
fi
if [ "$1" = "-m" ] && [ "$2" = "pip" ]; then
  printf 'PIP:%%s\n' "$*" >> %q
  : > %q
  exit 0
fi
if [ "$1" = "-c" ]; then
  python3 -c 'import ast, sys; ast.parse(sys.argv[1])' "$2" || exit 2
  case "$2" in
    *"shutil.which('sgl-omni')"*|*"import sglang_omni"*|*"import indextts"*)
      [ -f %q ] && exit 0 || exit 1 ;;
    *"torch.cuda.is_available()"*)
      echo "1|2.14.1|13.0"
      exit 0 ;;
  esac
fi
exit 0
`, toPOSIXPathForBash(pipLog), toPOSIXPathForBash(stateFile), toPOSIXPathForBash(stateFile))
		if err := os.WriteFile(pyPath, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		return pyPath
	}

	t.Run("sglang-omni走uv_prerelease与pyproject覆写且不预装锁死cu128_torch", func(t *testing.T) {
		tmpDir := t.TempDir()
		runDir := filepath.Join(tmpDir, "run")
		repoDir := filepath.Join(runDir, "repos", "sglang-omni")
		envDir := filepath.Join(tmpDir, "env")
		fakeBin := filepath.Join(tmpDir, "fakebin")
		for _, d := range []string{runDir, filepath.Join(envDir, "bin"), fakeBin} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		pyproject := `[project]
name = "sglang-omni"
requires-python = ">=3.11,<3.13"

[tool.uv]
override-dependencies = [
    "protobuf>=6.33.5,<7.0.0; sys_platform != 'darwin' or platform_machine != 'arm64'",
]
`
		fakeHead := initOfflineFakeGitRepo(t, repoDir, pyproject)
		uvLog := filepath.Join(tmpDir, "uv.log")
		ovCopy := filepath.Join(tmpDir, "captured_override.txt")
		pipLog := filepath.Join(tmpDir, "pip.log")
		stateFile := filepath.Join(tmpDir, "installed.flag")
		pyPath := makeFakePy(t, fakeBin, pipLog, stateFile)

		harness := fmt.Sprintf(`set -e
export PATH=%q:"$PATH"
export NEXUS_AUDIO_REF_SGLANG_OMNI=%q
NEXUS_MM_ENV_PROFILE="sglang-omni"
NEXUS_USE_ISOLATED_VENV="1"
NEXUS_USE_SYS_SITE_PKGS="0"
NEXUS_ENV_ROOT=%q
NEXUS_RUN_DIR=%q
NEXUS_MM_PY=%q
NEXUS_SYS_PY=""
_nexus_mm_safe_chain() { return 0; }
_nexus_mm_dir_usable() { [ "$1" = %q ]; }
_nexus_uv_pip_install() {
  printf 'UV_PWD=%%s|ARGS=%%s\n' "$PWD" "$*" >> %q
  local prev=""
  for a in "$@"; do
    if [ "$prev" = "--override" ] && [ -f "$a" ]; then
      cp "$a" %q
    fi
    prev="$a"
  done
  : > %q
  return 0
}
nvidia-smi() {
  case "$*" in
    *compute_cap*) echo "12.0" ;;
  esac
  return 0
}
command() {
  if [ "$1" = "-v" ] && [ "$2" = "uv" ]; then echo "/usr/bin/uv"; return 0; fi
  builtin command "$@"
}
%s
`, toPOSIXPathForBash(fakeBin), fakeHead, toPOSIXPathForBash(envDir), toPOSIXPathForBash(runDir), toPOSIXPathForBash(pyPath),
			toPOSIXPathForBash(filepath.Join(runDir, "repos")), toPOSIXPathForBash(uvLog), toPOSIXPathForBash(ovCopy),
			toPOSIXPathForBash(stateFile), audioSetup)

		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil {
			t.Fatalf("执行 sglang-omni 音频安装段失败: %v\n%s", rErr, string(out))
		}
		uvBytes, _ := os.ReadFile(uvLog)
		uvText := string(uvBytes)
		if strings.Contains(uvText, "download.pytorch.org/whl/cu128") {
			t.Fatalf("sglang-omni 不应抢先从 cu128 源预装冲突版本 torch！uv 调用:\n%s", uvText)
		}
		if strings.Contains(uvText, " -c ") {
			t.Fatalf("sglang-omni 安装不应携带预装 torch 的 -c 约束文件卡死 torch==2.14.1！uv 调用:\n%s", uvText)
		}
		if !strings.Contains(uvText, "--prerelease=allow") {
			t.Fatalf("sglang-omni 安装缺少官方必需参数 --prerelease=allow！uv 调用:\n%s", uvText)
		}
		if !strings.Contains(uvText, "--override") {
			t.Fatalf("sglang-omni[fishaudio] 安装缺少 --override 覆写 protobuf<3.20 冲突！uv 调用:\n%s", uvText)
		}
		if !strings.Contains(uvText, ".[fishaudio]") {
			t.Fatalf("sglang-omni 安装未在仓库内指定 .[fishaudio]！uv 调用:\n%s", uvText)
		}
		ovBytes, err := os.ReadFile(ovCopy)
		if err != nil || !strings.Contains(string(ovBytes), "protobuf>=6.33.5,<7.0.0") {
			t.Fatalf("未从 pyproject.toml 正确提取 protobuf override 规则，实际=%q err=%v", string(ovBytes), err)
		}
	})

	t.Run("uv失败时回退两阶段pip安装并隔离descript-audiotools避免protobuf死锁", func(t *testing.T) {
		tmpDir := t.TempDir()
		runDir := filepath.Join(tmpDir, "run")
		repoDir := filepath.Join(runDir, "repos", "sglang-omni")
		envDir := filepath.Join(tmpDir, "env")
		fakeBin := filepath.Join(tmpDir, "fakebin")
		for _, d := range []string{runDir, filepath.Join(envDir, "bin"), fakeBin} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		fakeHead := initOfflineFakeGitRepo(t, repoDir, "[project]\nname='sglang-omni'\n")
		pipLog := filepath.Join(tmpDir, "pip_fb.log")
		stateFile := filepath.Join(tmpDir, "installed_fb.flag")
		pyPath := makeFakePy(t, fakeBin, pipLog, stateFile)

		harness := fmt.Sprintf(`set -e
export PATH=%q:"$PATH"
export NEXUS_AUDIO_REF_SGLANG_OMNI=%q
NEXUS_MM_ENV_PROFILE="sglang-omni"
NEXUS_USE_ISOLATED_VENV="1"
NEXUS_USE_SYS_SITE_PKGS="0"
NEXUS_ENV_ROOT=%q
NEXUS_RUN_DIR=%q
NEXUS_MM_PY=%q
NEXUS_SYS_PY=""
_nexus_mm_safe_chain() { return 0; }
_nexus_mm_dir_usable() { [ "$1" = %q ]; }
_nexus_uv_pip_install() { return 1; }
nvidia-smi() {
  case "$*" in
    *compute_cap*) echo "12.0" ;;
  esac
  return 0
}
%s
`, toPOSIXPathForBash(fakeBin), fakeHead, toPOSIXPathForBash(envDir), toPOSIXPathForBash(runDir), toPOSIXPathForBash(pyPath),
			toPOSIXPathForBash(filepath.Join(runDir, "repos")), audioSetup)

		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil {
			t.Fatalf("uv 失败回退 pip 路径异常: %v\n%s", rErr, string(out))
		}
		pipBytes, _ := os.ReadFile(pipLog)
		pipText := string(pipBytes)
		if strings.Contains(pipText, "[fishaudio]") {
			t.Fatalf("pip 回退路径不能直接装 [fishaudio]（会触发 descript-audiotools 的 protobuf<3.20 死锁）！pip 调用:\n%s", pipText)
		}
		if !strings.Contains(pipText, "--no-deps") || !strings.Contains(pipText, "descript-audiotools==0.7.2") || !strings.Contains(pipText, "descript-audio-codec==1.0.0") {
			t.Fatalf("pip 回退路径必须使用 --no-deps 独立安装 descript-audiotools 与 descript-audio-codec！pip 调用:\n%s", pipText)
		}
	})

	t.Run("indextts25同样隔离安装descript-audiotools防protobuf冲突", func(t *testing.T) {
		if !strings.Contains(audioSetup, "--no-deps descript-audiotools") {
			t.Fatal("indextts25 分支应隔离 --no-deps 安装 descript-audiotools 以避开 protobuf<3.20 冲突")
		}
	})
}
