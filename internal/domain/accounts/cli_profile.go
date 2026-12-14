package accounts

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// CLIProfileStatus 仅返回管理员指定的官方 CLI 环境的验证状态。
type CLIProfileStatus struct {
	Status  string `json:"status" enum:"authorized,missing_scope,login_required,not_configured,unavailable,busy,simulation"`
	Message string `json:"message"`
}

var cliEmail = regexp.MustCompile(`(?im)^\s*email\s*:\s*[^\s@]+@[^\s@]+\s*$`)

// isPrivateCLIProfileMode 核查官方命令行环境目录是否为真实目录且在类 Unix 系统上严格满足 0700 私有权限。
func isPrivateCLIProfileMode(goos string, mode fs.FileMode) bool {
	if mode&fs.ModeSymlink != 0 || !mode.IsDir() {
		return false
	}
	return goos == "windows" || mode.Perm()&0077 == 0
}

// hasEnvControlChars 检查环境变量值是否包含非法控制字符，防止环境注入。
func hasEnvControlChars(v string) bool {
	for _, r := range v {
		if r < 32 || r == 127 {
			return true
		}
	}
	return false
}

// buildCLIProfileVerifyEnv 构造隔离且安全的官方命令行核验环境变量：
// 保留 Python 沙箱隔离，同时按需透传系统基础、自定义根证书以及受检出口代理配置。
func buildCLIProfileVerifyEnv(profile, webADC, systemProxy string, lookupEnv func(string) (string, bool)) []string {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	reqTimeout := 45
	if rawTimeout, ok := lookupEnv("COLAB_NEXUS_CLI_REQUEST_TIMEOUT"); ok {
		if v, err := strconv.Atoi(strings.TrimSpace(rawTimeout)); err == nil && v >= 15 && v <= 180 {
			reqTimeout = v
		}
	}
	dataDir := filepath.Join(profile, ".local", "share")
	env := []string{
		"HOME=" + profile,
		"USERPROFILE=" + profile,
		"XDG_CONFIG_HOME=" + filepath.Join(profile, ".config"),
		"XDG_DATA_HOME=" + dataDir,
		"XDG_CACHE_HOME=" + filepath.Join(profile, ".cache"),
		"LOCALAPPDATA=" + dataDir,
		"APPDATA=" + dataDir,
		"COLAB_CLI_NO_BROWSER=1",
		"PYTHONUNBUFFERED=1",
		"PYTHONUTF8=1",
		"PYTHONNOUSERSITE=1",
		"PYTHONSAFEPATH=1",
		"NO_COLOR=1",
		"COLAB_CLI_ASSIGN_RETRIES=0",
		"COLAB_CLI_RETRY_BACKOFF=0",
		fmt.Sprintf("COLAB_CLI_REQUEST_TIMEOUT=%d", reqTimeout),
		"PYTHON_KEYRING_BACKEND=keyrings.alt.file.PlaintextKeyring",
	}
	if webADC != "" {
		env = append(env, "GOOGLE_APPLICATION_CREDENTIALS="+webADC)
	}
	// 按白名单透传系统基础变量及自定义证书链路径，避免 Windows 与企业内网证书场景验权失败。
	for _, name := range []string{
		"PATH", "SYSTEMROOT", "WINDIR", "TMP", "TEMP", "TMPDIR",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "REQUESTS_CA_BUNDLE", "WEBSOCKET_CLIENT_CA_BUNDLE",
	} {
		if v, ok := lookupEnv(name); ok && v != "" && !hasEnvControlChars(v) {
			env = append(env, name+"="+v)
		}
	}
	// 出口代理优先使用面板加密存储的系统默认代理；未配置时再安全校验并按需透传进程代理变量。
	if cleanProxy, err := validateProxyURL(systemProxy); err == nil && cleanProxy != "" {
		env = append(env,
			"HTTP_PROXY="+cleanProxy,
			"HTTPS_PROXY="+cleanProxy,
			"ALL_PROXY="+cleanProxy,
			"http_proxy="+cleanProxy,
			"https_proxy="+cleanProxy,
			"all_proxy="+cleanProxy,
			"NO_PROXY=localhost,127.0.0.1,::1",
			"no_proxy=localhost,127.0.0.1,::1",
		)
	} else {
		for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
			if raw, ok := lookupEnv(name); ok && strings.TrimSpace(raw) != "" {
				if clean, err := validateProxyURL(raw); err == nil && clean != "" {
					env = append(env, name+"="+clean)
				}
			}
		}
		for _, name := range []string{"NO_PROXY", "no_proxy"} {
			if raw, ok := lookupEnv(name); ok && strings.TrimSpace(raw) != "" && !hasEnvControlChars(raw) {
				env = append(env, name+"="+strings.TrimSpace(raw))
			}
		}
	}
	return env
}

func (s *Service) VerifyCLIProfile(ctx context.Context) CLIProfileStatus {
	if s.ResolveRuntimeMode(ctx) != core.ModeLive {
		return CLIProfileStatus{"simulation", "请在真实云端模式验证官方 CLI 授权。"}
	}
	bin := strings.TrimSpace(os.Getenv("COLAB_NEXUS_CLI_BIN"))
	profile := strings.TrimSpace(os.Getenv("COLAB_NEXUS_CLI_PROFILE_DIR"))
	if bin == "" || profile == "" {
		return CLIProfileStatus{"not_configured", "管理员尚未指定用于验证的官方 CLI 和已授权环境。"}
	}
	if !filepath.IsAbs(bin) || !filepath.IsAbs(profile) {
		return CLIProfileStatus{"unavailable", "请检查官方 CLI 和已授权环境的绝对路径、目录及访问权限。"}
	}
	binInfo, binErr := os.Stat(bin)
	info, err := os.Lstat(profile)
	if binErr != nil || !binInfo.Mode().IsRegular() || err != nil || info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return CLIProfileStatus{"unavailable", "请检查官方 CLI 和已授权环境的绝对路径、目录及访问权限。"}
	}
	if !isPrivateCLIProfileMode(runtime.GOOS, info.Mode()) {
		return CLIProfileStatus{"unavailable", "已授权的官方 CLI 环境目录须为私有目录，请将目录权限收紧为 0700 后重试。"}
	}
	cliProfile, profErr := colab.NewCLIProfile(bin, profile)
	if profErr != nil {
		return CLIProfileStatus{"unavailable", "请检查官方 CLI 可执行文件、0700 私有目录以及凭据文件权限。"}
	}
	if !s.cliVerification.TryLock() {
		return CLIProfileStatus{"busy", "已有验证正在运行，请稍后重试。"}
	}
	defer s.cliVerification.Unlock()

	cleanProfile := filepath.Clean(profile)
	// 与 colab.CLIProfile 共用同一目录操作锁 .nexus-operation.lock，防止验证与并发抢卡/同步争抢 sessions.json 和密钥环。
	opLease, acquired, leaseErr := colab.TryCLIEnvironmentLease(filepath.Join(cleanProfile, ".nexus-operation.lock"))
	if leaseErr != nil {
		return CLIProfileStatus{"unavailable", "无法锁定目标官方 CLI 环境目录，请检查目录权限。"}
	}
	if !acquired {
		return CLIProfileStatus{"busy", "目标官方 CLI 环境目录正在被其他任务使用，请稍后重试。"}
	}
	// WhoAmI 会在子进程完整生命周期持有同一目录锁，先行尝试仅用于快速反馈占用。
	opLease.Close()
	sysProxy, proxyErr := s.resolveSystemDefaultProxy(ctx)
	if proxyErr != nil {
		return CLIProfileStatus{"unavailable", "系统默认出口代理配置异常，已拒绝直连谷歌。"}
	}
	if sysProxy == "" {
		for _, key := range []string{"HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "HTTP_PROXY", "http_proxy"} {
			if raw := os.Getenv(key); raw != "" {
				clean, err := validateProxyURL(raw)
				if err != nil || clean == "" || hasEnvControlChars(raw) {
					return CLIProfileStatus{"unavailable", "环境代理配置无效，已拒绝直连谷歌。"}
				}
				if sysProxy == "" {
					sysProxy = clean
				}
			}
		}
	}
	cliProfile.SetDefaultProxy(sysProxy)
	checkCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	_, err = cliProfile.WhoAmI(checkCtx)
	if errors.Is(err, colab.ErrAuth) {
		return CLIProfileStatus{"missing_scope", "当前授权缺少 Colab 或邮箱权限，请重新授权。"}
	}
	if err != nil {
		return classifyCLIIdentity("", err)
	}
	return CLIProfileStatus{"authorized", "官方 CLI 已验证 Google 身份和 Colab 权限。"}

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
