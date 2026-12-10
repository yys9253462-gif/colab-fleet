package accounts

import (
	"context"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// OAuthConfigStatus 仅描述本站配置是否满足发起授权的前提；不包含任何配置值。
type OAuthConfigStatus struct {
	Mode    core.RuntimeMode `json:"mode" enum:"live,simulation"`
	Ready   bool             `json:"ready"`
	Issues  []string         `json:"issues" nullable:"false" doc:"稳定的配置问题标识"`
	Message string           `json:"message"`
}

func (s *Service) OAuthConfigStatus(ctx context.Context) OAuthConfigStatus {
	mode := s.ResolveRuntimeMode(ctx)
	if mode == core.ModeSimulation {
		return assessOAuthConfig(mode, colab.OAuthConfig{})
	}
	return assessOAuthConfig(mode, s.resolveOAuthConfig(ctx))
}

func assessOAuthConfig(mode core.RuntimeMode, cfg colab.OAuthConfig) OAuthConfigStatus {
	status := OAuthConfigStatus{Mode: mode, Issues: []string{}}
	if mode == core.ModeSimulation {
		status.Ready = true
		status.Message = "演练模式可直接测试账号绑定，无需 Google OAuth 配置。"
		return status
	}

	var messages []string
	addIssue := func(code, message string) {
		status.Issues = append(status.Issues, code)
		messages = append(messages, message)
	}
	clientType := strings.ToLower(strings.TrimSpace(cfg.ClientType))
	if strings.TrimSpace(cfg.ClientID) == "" {
		addIssue("missing_client_id", "请设置本站客户端 ID（COLAB_NEXUS_GOOGLE_CLIENT_ID）。")
	}
	switch clientType {
	case "", "web":
		if strings.TrimSpace(cfg.ClientSecret) == "" {
			addIssue("missing_client_secret", "请设置本站 Web 客户端密钥（COLAB_NEXUS_GOOGLE_CLIENT_SECRET）。")
		}
	case "desktop":
	default:
		addIssue("invalid_client_type", "COLAB_NEXUS_GOOGLE_CLIENT_TYPE 支持 web 或 desktop。")
	}

	redirect := strings.TrimSpace(cfg.RedirectURI)
	if redirect == "" {
		addIssue("missing_redirect_uri", "请设置在 Google Cloud 登记的回调地址（COLAB_NEXUS_GOOGLE_REDIRECT_URI）。")
	} else if !validOAuthRedirect(redirect, clientType == "desktop") {
		message := "请检查 COLAB_NEXUS_GOOGLE_REDIRECT_URI，公网回调须使用 HTTPS 域名，本机开发可使用 HTTP 回环地址。"
		if clientType == "desktop" {
			message = "桌面客户端须使用本机 HTTP 回环回调，请检查 COLAB_NEXUS_GOOGLE_REDIRECT_URI。"
		}
		addIssue("invalid_redirect_uri", message)
	}
	status.Ready = len(status.Issues) == 0
	if status.Ready {
		status.Message = "本站 OAuth 配置已就绪。请确认回调地址与 Google Cloud 的登记值完全一致。"
	} else {
		status.Message = strings.Join(messages, "")
	}
	return status
}

func validOAuthRedirect(raw string, desktop bool) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "#*\\ \t\r\n") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return false
		}
	}
	ip := net.ParseIP(u.Hostname())
	loopback := strings.EqualFold(u.Hostname(), "localhost") || ip.IsLoopback()
	if desktop {
		return u.Scheme == "http" && loopback
	}
	return (u.Scheme == "https" && (ip == nil || loopback)) || (u.Scheme == "http" && loopback)
}
