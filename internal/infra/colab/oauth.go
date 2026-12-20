// 包 colab 实现谷歌开放授权（OAuth2 + PKCE S256）、令牌刷新与用户信息拉取。
package colab

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// DefaultGoogleAuthURL 谷歌官方开放授权页地址。
	DefaultGoogleAuthURL = "https://accounts.google.com/o/oauth2/v2/auth"
	// DefaultGoogleTokenURL 谷歌官方令牌换取与刷新地址。
	DefaultGoogleTokenURL = "https://oauth2.googleapis.com/token"
	// DefaultGoogleUserInfoURL 谷歌官方用户信息查询地址。
	DefaultGoogleUserInfoURL = "https://www.googleapis.com/oauth2/v2/userinfo"
	// OAuthCallbackPath 为本应用在控制面角色提供的 Google OAuth 回调地址。
	OAuthCallbackPath    = "/oauth/callback"
	GoogleIdentityScopes = "openid https://www.googleapis.com/auth/userinfo.email"
	GoogleColabScope     = "https://www.googleapis.com/auth/colaboratory"
	GoogleDriveFileScope = "https://www.googleapis.com/auth/drive.file"
	DefaultGoogleScopes  = GoogleIdentityScopes + " " + GoogleColabScope
)

var allowedGoogleTokenHosts = map[string]bool{
	"oauth2.googleapis.com": true,
	"www.googleapis.com":    true,
	"accounts.google.com":   true,
}

var (
	// ErrOAuthConfigIncomplete 表示缺少谷歌客户端标识（Client ID）。
	ErrOAuthConfigIncomplete = errors.New("未配置谷歌开放授权客户端标识（COLAB_NEXUS_GOOGLE_CLIENT_ID）")
	// ErrInvalidTokenURI 表示自定义令牌刷新地址命中服务器请求伪造（SSRF）防护拦截。
	ErrInvalidTokenURI = errors.New("令牌刷新地址不在谷歌官方受信任域名白名单内，已拦截防服务器请求伪造")
	// ErrOAuthExchangeFailed 表示向谷歌换取或刷新令牌被拒绝。
	ErrOAuthExchangeFailed = errors.New("谷歌开放授权令牌请求被拒绝")
)

var (
	secretTokenRedactRe  = regexp.MustCompile(`(?i)(Bearer\s+[^\s,'"]+|\bBasic\s+[A-Za-z0-9+/=_-]{4,}|ya29\.[A-Za-z0-9\-_]+(?:\.[A-Za-z0-9\-_]+)*|1//[A-Za-z0-9\-_]+(?:\.[A-Za-z0-9\-_]+)*|GOCSPX-[A-Za-z0-9\-_]+|\bAIza[0-9A-Za-z\-_]{20,}|\bgh[pousr]_[A-Za-z0-9]{20,}|\bgithub_pat_[A-Za-z0-9_]{20,}|eyJ[A-Za-z0-9\-_]+\.eyJ[A-Za-z0-9\-_]+\.[A-Za-z0-9\-_]+|sk-nexus-[A-Za-z0-9\-_]+|\bhf_[A-Za-z0-9\-_]+|\bnxs_[A-Za-z0-9\-_]+|\bnxt_[A-Za-z0-9\-_]+)`)
	headerSecretRedactRe = regexp.MustCompile(`(?i)(X-Goog-Colab-Token\s*:\s*)[^\s,'"<>]+`)
	proxyCredRedactRe    = regexp.MustCompile(`(?i)(https?|socks5h?)://[^\s/]+@`)
	querySecretRedactRe  = regexp.MustCompile(`(?i)((?:^|[?&|,\s"'(;])(?:colab-runtime-proxy-token|access_token|refresh_token|id_token|client_secret|client_assertion|api_key|proxy_token|code|token|key|secret|password)=)[^&\s"'<>]+`)
	jsonSecretRedactRe   = regexp.MustCompile(`(?i)("(?:access_token|refresh_token|id_token|client_secret|client_assertion|api_key|proxy_token|token|secret|password)"\s*:\s*")([^"\\]*(?:\\.[^"\\]*)*)"`)
)

// wrapSanitizedNetErr 统一脱敏底层网络传输错误，仅对上下文取消与超时保留哨兵错误链。
func wrapSanitizedNetErr(ctx context.Context, action string, err error) error {
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return fmt.Errorf("%s已取消: %w", action, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return fmt.Errorf("%s超时: %w", action, context.DeadlineExceeded)
	}
	return fmt.Errorf("%s失败: %s", action, RedactSecrets(err.Error()))
}

// wrapSanitizedReadErr 统一脱敏响应体读取错误，保留取消、超时与完整性哨兵错误，杜绝网络层明文凭据外泄。
func wrapSanitizedReadErr(ctx context.Context, action string, err error) error {
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return fmt.Errorf("%s已取消: %w", action, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return fmt.Errorf("%s超时: %w", action, context.DeadlineExceeded)
	}
	if errors.Is(err, ErrInvalidAllocationReply) {
		return fmt.Errorf("%s失败: %w", action, ErrInvalidAllocationReply)
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%s失败: %w", action, io.ErrUnexpectedEOF)
	}
	return fmt.Errorf("%s失败: %s", action, RedactSecrets(err.Error()))
}

// DialContextFunc 定义可注入的底层网络拨号函数，便于对接代理池或离线单测。
type DialContextFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// OAuthConfig 封装谷歌 OAuth2 + PKCE 所需参数及可注入的测试/代理传输层。
type OAuthConfig struct {
	ClientType   string
	ClientID     string
	ClientSecret string
	RedirectURI  string
	Scopes       string
	AuthURL      string
	TokenURL     string
	UserInfoURL  string
	HTTPClient   *http.Client
	DialContext  DialContextFunc
	ProxyURL     string
	Timeout      time.Duration
}

// LoadOAuthConfigFromEnv 从环境变量加载谷歌开放授权客户端配置。
func LoadOAuthConfigFromEnv() OAuthConfig {
	redirectURI := strings.TrimSpace(os.Getenv("COLAB_NEXUS_GOOGLE_REDIRECT_URI"))
	if publicBase := strings.TrimRight(strings.TrimSpace(os.Getenv("COLAB_NEXUS_PUBLIC_BASE_URL")), "/"); redirectURI == "" && publicBase != "" {
		redirectURI = publicBase + OAuthCallbackPath
	}
	return OAuthConfig{
		ClientType:   strings.TrimSpace(os.Getenv("COLAB_NEXUS_GOOGLE_CLIENT_TYPE")),
		ClientID:     strings.TrimSpace(os.Getenv("COLAB_NEXUS_GOOGLE_CLIENT_ID")),
		ClientSecret: strings.TrimSpace(os.Getenv("COLAB_NEXUS_GOOGLE_CLIENT_SECRET")),
		RedirectURI:  redirectURI,
		Scopes:       DefaultGoogleScopes,
		AuthURL:      DefaultGoogleAuthURL,
		TokenURL:     DefaultGoogleTokenURL,
		UserInfoURL:  DefaultGoogleUserInfoURL,
		Timeout:      20 * time.Second,
	}
}

// PKCEPair 保存 RFC 7636 S256 校验对。
type PKCEPair struct {
	CodeVerifier  string
	CodeChallenge string
	Method        string
}

// GeneratePKCE 生成密码学安全的随机 PKCE 校验对（S256 算法）。
func GeneratePKCE() (PKCEPair, error) {
	buf := make([]byte, 48)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return PKCEPair{}, fmt.Errorf("生成开放授权随机校验串失败: %w", err)
	}
	verifier := base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	return PKCEPair{
		CodeVerifier:  verifier,
		CodeChallenge: challenge,
		Method:        "S256",
	}, nil
}

// TokenResponse 承载谷歌令牌端点返回的访问令牌与刷新令牌。
type TokenResponse struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresIn    int       `json:"expires_in"`
	TokenType    string    `json:"token_type"`
	Scope        string    `json:"scope"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// UserInfo 承载谷歌用户信息端点返回的身份资料。
type UserInfo struct {
	ID            string `json:"id"`
	Email         string `json:"email"`
	VerifiedEmail bool   `json:"verified_email"`
	Name          string `json:"name"`
	Picture       string `json:"picture"`
}

// OAuthClient 负责执行谷歌 OAuth2 + PKCE 授权 URL 构造、换证、刷新及用户信息查询。
type OAuthClient struct {
	cfg            OAuthConfig
	httpClient     *http.Client
	customTokenURL bool
}

// CloseIdleConnections 主动关闭底层空闲连接，防止短生命周期客户端泄漏空闲连接句柄。
func (c *OAuthClient) CloseIdleConnections() {
	if c != nil && c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

// NewOAuthClient 构造谷歌开放授权客户端（支持自定义端点、代理地址与自定义拨号器）。
func NewOAuthClient(cfg OAuthConfig) (*OAuthClient, error) {
	if strings.TrimSpace(cfg.Scopes) == "" {
		cfg.Scopes = DefaultGoogleScopes
	}
	if strings.TrimSpace(cfg.AuthURL) == "" {
		cfg.AuthURL = DefaultGoogleAuthURL
	}
	customTokenURL := false
	if strings.TrimSpace(cfg.TokenURL) == "" {
		cfg.TokenURL = DefaultGoogleTokenURL
	} else if strings.TrimRight(strings.TrimSpace(cfg.TokenURL), "/") != DefaultGoogleTokenURL {
		customTokenURL = true
	}
	if strings.TrimSpace(cfg.UserInfoURL) == "" {
		cfg.UserInfoURL = DefaultGoogleUserInfoURL
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 20 * time.Second
	}

	hc := cfg.HTTPClient
	if hc == nil {
		var err error
		hc, err = BuildHTTPClient(cfg.DialContext, cfg.ProxyURL, cfg.Timeout)
		if err != nil {
			return nil, err
		}
	}
	return &OAuthClient{
		cfg:            cfg,
		httpClient:     hc,
		customTokenURL: customTokenURL,
	}, nil
}

// BuildAuthURL 构造携带 PKCE S256 挑战值与防伪造状态码的谷歌开放授权跳转链接。
func (c *OAuthClient) BuildAuthURL(state, codeChallenge, loginHint string) (string, error) {
	if strings.TrimSpace(c.cfg.ClientID) == "" {
		return "", ErrOAuthConfigIncomplete
	}
	if strings.TrimSpace(c.cfg.RedirectURI) == "" {
		return "", errors.New("请设置与 Google Cloud 自有 OAuth 客户端中登记值一致的 COLAB_NEXUS_GOOGLE_REDIRECT_URI（如站点公网地址加 /oauth/callback）")
	}
	if strings.TrimSpace(state) == "" || strings.TrimSpace(codeChallenge) == "" {
		return "", errors.New("构造开放授权链接时 state 与 code_challenge 不能为空")
	}
	parsed, err := url.Parse(c.cfg.AuthURL)
	if err != nil {
		return "", fmt.Errorf("开放授权端点地址无效: %w", err)
	}
	q := parsed.Query()
	q.Set("client_id", strings.TrimSpace(c.cfg.ClientID))
	q.Set("redirect_uri", strings.TrimSpace(c.cfg.RedirectURI))
	q.Set("response_type", "code")
	q.Set("scope", strings.TrimSpace(c.cfg.Scopes))
	q.Set("access_type", "offline")
	q.Set("prompt", "consent")
	q.Set("state", strings.TrimSpace(state))
	q.Set("code_challenge", strings.TrimSpace(codeChallenge))
	q.Set("code_challenge_method", "S256")
	if hint := strings.TrimSpace(loginHint); hint != "" {
		q.Set("login_hint", hint)
	}
	parsed.RawQuery = q.Encode()
	return parsed.String(), nil
}

// ExchangeCode 使用授权码与 PKCE code_verifier 向谷歌换取访问令牌与刷新令牌。
func (c *OAuthClient) ExchangeCode(ctx context.Context, code, codeVerifier string) (*TokenResponse, error) {
	if strings.TrimSpace(c.cfg.ClientID) == "" {
		return nil, ErrOAuthConfigIncomplete
	}
	if strings.TrimSpace(c.cfg.RedirectURI) == "" {
		return nil, errors.New("缺少 Google OAuth 回调地址，请配置 COLAB_NEXUS_GOOGLE_REDIRECT_URI 后重新授权")
	}
	cleanCode := strings.TrimSpace(code)
	cleanVerifier := strings.TrimSpace(codeVerifier)
	if cleanCode == "" || cleanVerifier == "" {
		return nil, errors.New("授权码或 PKCE 校验原文不能为空")
	}

	form := url.Values{}
	form.Set("client_id", strings.TrimSpace(c.cfg.ClientID))
	if secret := strings.TrimSpace(c.cfg.ClientSecret); secret != "" {
		form.Set("client_secret", secret)
	}
	form.Set("code", cleanCode)
	form.Set("code_verifier", cleanVerifier)
	form.Set("grant_type", "authorization_code")
	form.Set("redirect_uri", strings.TrimSpace(c.cfg.RedirectURI))

	return c.postTokenForm(ctx, c.cfg.TokenURL, form)
}

// RefreshToken 使用刷新令牌向谷歌申请新的访问令牌（严格校验 tokenURI 白名单防 SSRF）。
func (c *OAuthClient) RefreshToken(ctx context.Context, refreshToken, tokenURI, clientID, clientSecret string) (*TokenResponse, error) {
	cleanRefresh := strings.TrimSpace(refreshToken)
	if cleanRefresh == "" {
		return nil, errors.New("缺少刷新令牌（refresh_token），请重新执行开放授权登录")
	}
	effClientID := strings.TrimSpace(clientID)
	if effClientID == "" {
		effClientID = strings.TrimSpace(c.cfg.ClientID)
	}
	if effClientID == "" {
		return nil, ErrOAuthConfigIncomplete
	}
	effSecret := strings.TrimSpace(clientSecret)
	if effSecret == "" {
		effSecret = strings.TrimSpace(c.cfg.ClientSecret)
	}

	targetURL := c.cfg.TokenURL
	if rawURI := strings.TrimSpace(tokenURI); rawURI != "" {
		// 若调用方显式为测试覆盖了 TokenURL 且传入的是官方默认地址，继续走测试注入地址；
		// 其他任何自定义地址均须通过官方域名白名单校验，杜绝 SSRF。
		if !(c.customTokenURL && strings.TrimRight(rawURI, "/") == DefaultGoogleTokenURL) {
			validated, err := ValidateGoogleTokenURI(rawURI)
			if err != nil {
				return nil, err
			}
			targetURL = validated
		}
	}

	form := url.Values{}
	form.Set("client_id", effClientID)
	if effSecret != "" {
		form.Set("client_secret", effSecret)
	}
	form.Set("refresh_token", cleanRefresh)
	form.Set("grant_type", "refresh_token")

	return c.postTokenForm(ctx, targetURL, form)
}

// FetchUserInfo 使用访问令牌拉取谷歌账号邮箱与基础身份信息。
func (c *OAuthClient) FetchUserInfo(ctx context.Context, accessToken string) (*UserInfo, error) {
	tok := strings.TrimSpace(accessToken)
	if tok == "" {
		return nil, errors.New("缺少访问令牌（access_token），无法查询谷歌用户信息")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.UserInfoURL, nil)
	if err != nil {
		return nil, fmt.Errorf("构造用户信息请求失败: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, wrapSanitizedNetErr(ctx, "请求谷歌用户信息接口", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, wrapSanitizedReadErr(ctx, "读取谷歌用户信息响应", err)
	}
	if resp.StatusCode >= 400 {
		if resp.StatusCode == http.StatusTooManyRequests {
			return nil, fmt.Errorf("%w: 用户信息接口触发限流（状态码 429）", ErrRateLimit)
		}
		if resp.StatusCode >= 500 || (resp.StatusCode == http.StatusForbidden && isUnstructuredTunnelErrorBody(body, resp.Header.Get("Content-Type"))) {
			return nil, &APIError{
				StatusCode:       resp.StatusCode,
				Message:          redactAndTruncate(string(body), 200),
				unstructuredBody: isUnstructuredTunnelErrorBody(body, resp.Header.Get("Content-Type")),
			}
		}
		return nil, fmt.Errorf("%w: 用户信息接口返回状态码 %d（%s）", ErrAuth, resp.StatusCode, redactAndTruncate(string(body), 200))
	}
	var info UserInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, fmt.Errorf("解析谷歌用户信息响应失败: %w", err)
	}
	return &info, nil
}

func (c *OAuthClient) postTokenForm(ctx context.Context, endpoint string, form url.Values) (*TokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("构造谷歌令牌请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, wrapSanitizedNetErr(ctx, "连接谷歌令牌端点", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, wrapSanitizedReadErr(ctx, "读取谷歌令牌响应", err)
	}
	if resp.StatusCode >= 400 {
		if resp.StatusCode == http.StatusTooManyRequests {
			return nil, fmt.Errorf("%w: 谷歌令牌端点触发限流（状态码 429）", ErrRateLimit)
		}
		if resp.StatusCode >= 500 || (resp.StatusCode == http.StatusForbidden && isUnstructuredTunnelErrorBody(body, resp.Header.Get("Content-Type"))) {
			return nil, &APIError{
				StatusCode:       resp.StatusCode,
				Message:          redactAndTruncate(string(body), 240),
				unstructuredBody: isUnstructuredTunnelErrorBody(body, resp.Header.Get("Content-Type")),
			}
		}
		return nil, fmt.Errorf("%w（状态码 %d）：%s", ErrOAuthExchangeFailed, resp.StatusCode, redactAndTruncate(string(body), 240))
	}

	var raw struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		TokenType    string `json:"token_type"`
		Scope        string `json:"scope"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("解析谷歌令牌响应失败: %w", err)
	}
	if strings.TrimSpace(raw.AccessToken) == "" {
		return nil, fmt.Errorf("%w：响应缺少有效 access_token", ErrOAuthExchangeFailed)
	}
	expiresIn := raw.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 3600
	}
	tokenType := strings.TrimSpace(raw.TokenType)
	if tokenType == "" {
		tokenType = "Bearer"
	}
	return &TokenResponse{
		AccessToken:  strings.TrimSpace(raw.AccessToken),
		RefreshToken: strings.TrimSpace(raw.RefreshToken),
		ExpiresIn:    expiresIn,
		TokenType:    tokenType,
		Scope:        strings.TrimSpace(raw.Scope),
		ExpiresAt:    time.Now().UTC().Add(time.Duration(expiresIn) * time.Second),
	}, nil
}

// ValidateGoogleTokenURI 校验自定义 token_uri 必须指向谷歌官方受信任 HTTPS 域名，防止服务器请求伪造（SSRF）。
func ValidateGoogleTokenURI(rawURI string) (string, error) {
	cleaned := strings.TrimSpace(rawURI)
	if cleaned == "" {
		return DefaultGoogleTokenURL, nil
	}
	if strings.ContainsAny(cleaned, "\r\n\x00 ") {
		return "", fmt.Errorf("%w：包含非法控制或空白字符", ErrInvalidTokenURI)
	}
	parsed, err := url.Parse(cleaned)
	if err != nil {
		return "", fmt.Errorf("%w：地址解析失败", ErrInvalidTokenURI)
	}
	if strings.ToLower(parsed.Scheme) != "https" {
		return "", fmt.Errorf("%w：仅允许安全超文本协议（https）", ErrInvalidTokenURI)
	}
	host := strings.ToLower(parsed.Hostname())
	if !allowedGoogleTokenHosts[host] {
		return "", ErrInvalidTokenURI
	}
	if parsed.User != nil {
		return "", fmt.Errorf("%w：禁止携带内嵌账密", ErrInvalidTokenURI)
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return "", fmt.Errorf("%w：仅允许标准 443 端口", ErrInvalidTokenURI)
	}
	p := parsed.Path
	if strings.Contains(p, "..") || !(p == "/token" || strings.HasPrefix(p, "/oauth2/") || strings.HasPrefix(p, "/o/oauth2/")) {
		return "", fmt.Errorf("%w：令牌路径不合法", ErrInvalidTokenURI)
	}
	return cleaned, nil
}

// CallbackCodeAndState validates the contents of a Google callback before exchange.
func CallbackCodeAndState(q url.Values) (string, string, error) {
	switch q.Get("error") {
	case "access_denied":
		return "", "", errors.New("Google 未授予访问权限。若已取消，请返回原绑定标签重新生成授权链接并确认同意。")
	case "":
	default:
		return "", "", errors.New("Google 未能完成授权。请返回原绑定标签重新生成授权链接，并检查 Google 页面上的错误提示。")
	}
	code, state := strings.TrimSpace(q.Get("code")), strings.TrimSpace(q.Get("state"))
	if code == "" || state == "" {
		return "", "", errors.New("回调链接缺少授权码（code）或会话标识（state）。请复制 Google 跳回本站后地址栏中的完整链接。")
	}
	return code, state, nil
}

// ExtractCodeAndState accepts a complete callback URL or a single authorization code.
func ExtractCodeAndState(rawInput string) (code string, state string, err error) {
	text := strings.TrimSpace(rawInput)
	if text == "" {
		return "", "", errors.New("授权码不能为空")
	}
	if strings.HasPrefix(text, "http://") || strings.HasPrefix(text, "https://") || strings.Contains(text, "code=") || strings.Contains(text, "error=") {
		target := text
		if !strings.Contains(target, "://") {
			target = "http://callback.local/?" + strings.TrimLeft(target, "?")
		}
		parsed, parseErr := url.Parse(target)
		if parseErr != nil {
			return "", "", errors.New("回调链接格式无效，请复制浏览器地址栏中的完整链接。")
		}
		return CallbackCodeAndState(parsed.Query())
	}
	return text, "", nil
}

// BuildHTTPClient 构造禁止自动重定向（防 302 SSRF）且支持自定义拨号器或出口代理的安全 HTTP 客户端：
// 1）传入自定义 dialer 时强制忽略 proxyURL，杜绝双代理叠加；
// 2）未传自定义 dialer 时，底层拨号器实施解析后 IP 核验与拨号锁址（阻断云元数据/链路本地，消除 DNS 重绑定）；
// 3）统一兼容 http/https/socks5/socks5h 代理协议。
func BuildHTTPClient(dialer DialContextFunc, proxyURL string, timeout time.Duration) (*http.Client, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	tr := &http.Transport{
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
	}
	if dialer != nil {
		tr.DialContext = dialer
		tr.Proxy = nil
	} else {
		nd := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
		tr.DialContext = newPinnedSafeDialContext(nd)
		if cleanProxy := strings.TrimSpace(proxyURL); cleanProxy != "" {
			parsed, _, _, err := parseAndValidateOutboundProxyURL(cleanProxy)
			if err != nil {
				return nil, fmt.Errorf("代理地址无效: %w", err)
			}
			// Go 标准库 net/http 对 socks5 与 socks5h 均采用远端域名解析；
			// 将 socks5h 规范为 socks5 确保兼容全版本 Go 标准库而不报 unsupported protocol scheme。
			if strings.EqualFold(parsed.Scheme, "socks5h") {
				cp := *parsed
				cp.Scheme = "socks5"
				parsed = &cp
			}
			tr.Proxy = http.ProxyURL(parsed)
		}
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

// RedactSecrets 对错误日志中的谷歌访问令牌、刷新令牌、基础认证、JSON 键值、Colab 跨站令牌头、查询/表单参数及代理账密执行彻底脱敏。
func RedactSecrets(raw string) string {
	clean := jsonSecretRedactRe.ReplaceAllString(raw, `${1}***REDACTED***"`)
	clean = querySecretRedactRe.ReplaceAllString(clean, "${1}***REDACTED***")
	clean = headerSecretRedactRe.ReplaceAllString(clean, "${1}***REDACTED***")
	clean = secretTokenRedactRe.ReplaceAllString(clean, "***REDACTED***")
	clean = proxyCredRedactRe.ReplaceAllString(clean, "$1://***:***@")
	return strings.TrimSpace(clean)
}

// redactAndTruncate 先全量脱敏再按 UTF-8 字符边界安全截断，杜绝跨截断边界切碎凭据而逃逸脱敏正则。
func redactAndTruncate(raw string, maxBytes int) string {
	return truncateText(RedactSecrets(raw), maxBytes)
}

func truncateText(s string, maxLen int) string {
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	cut := maxLen
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
