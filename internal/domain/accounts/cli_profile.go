package accounts

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// CLIProfileStatus 仅返回管理员指定的官方 CLI 环境的验证状态。
type CLIProfileStatus struct {
	Status  string `json:"status" enum:"authorized,missing_scope,login_required,not_configured,unavailable,busy,simulation"`
	Message string `json:"message"`
}

var cliEmail = regexp.MustCompile(`(?im)^\s*email\s*:\s*[^\s@]+@[^\s@]+\s*$`)

func (s *Service) VerifyCLIProfile(ctx context.Context) CLIProfileStatus {
	if s.ResolveRuntimeMode(ctx) != core.ModeLive {
		return CLIProfileStatus{"simulation", "请在真实云端模式验证官方 CLI 授权。"}
	}
	bin := strings.TrimSpace(os.Getenv("COLAB_NEXUS_CLI_BIN"))
	profile := strings.TrimSpace(os.Getenv("COLAB_NEXUS_CLI_PROFILE_DIR"))
	if bin == "" || profile == "" {
		return CLIProfileStatus{"not_configured", "管理员尚未指定用于验证的官方 CLI 和已授权环境。"}
	}
	info, err := os.Stat(profile)
	if !filepath.IsAbs(bin) || !filepath.IsAbs(profile) || err != nil || !info.IsDir() {
		return CLIProfileStatus{"unavailable", "请检查官方 CLI 和已授权环境的绝对路径、目录及访问权限。"}
	}
	if !s.cliVerification.TryLock() {
		return CLIProfileStatus{"busy", "已有验证正在运行，请稍后重试。"}
	}
	defer s.cliVerification.Unlock()

	checkCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(checkCtx, bin, "--config", filepath.Join(profile, "sessions.json"), "whoami")
	cmd.Dir = profile
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + profile,
		"XDG_CONFIG_HOME=" + filepath.Join(profile, ".config"), "XDG_DATA_HOME=" + filepath.Join(profile, ".local", "share"),
		"XDG_CACHE_HOME=" + filepath.Join(profile, ".cache"), "PYTHONUTF8=1", "PYTHONNOUSERSITE=1", "PYTHONSAFEPATH=1", "COLAB_CLI_NO_BROWSER=1", "PYTHON_KEYRING_BACKEND=keyrings.alt.file.PlaintextKeyring",
	}
	// stdin 默认为关闭。授权链接、账号身份、令牌和 CLI 原始诊断均不对网页输出。
	cmd.WaitDelay = time.Second
	output, err := cmd.CombinedOutput()
	return classifyCLIIdentity(string(output), err)
}

func classifyCLIIdentity(output string, runErr error) CLIProfileStatus {
	if runErr != nil {
		if strings.Contains(strings.ToLower(output), "enter the authorization code") {
			return CLIProfileStatus{"login_required", "请在该 CLI 环境的本人终端运行 colab whoami，按 Google 页面提示授权后再次验证。"}
		}
		return CLIProfileStatus{"unavailable", "官方 CLI 验证未完成，请在该环境的终端运行 colab whoami 查看原因。"}
	}
	if !cliEmail.MatchString(output) {
		return CLIProfileStatus{"unavailable", "官方 CLI 未返回可确认的 Google 身份。"}
	}
	if !strings.Contains(output, "https://www.googleapis.com/auth/colaboratory") || !strings.Contains(output, "https://www.googleapis.com/auth/userinfo.email") {
		return CLIProfileStatus{"missing_scope", "官方 CLI 已验证身份，但当前授权缺少 Colab 或邮箱权限。"}
	}
	return CLIProfileStatus{"authorized", "官方 CLI 已验证 Google 身份和 Colab 权限。"}
}
