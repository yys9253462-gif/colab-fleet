// 包 colab 实现谷歌协作笔记本（Google Colab）原生隧道控制面协议客户端。
package colab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var (
	htmlStyleOrScriptRe  = regexp.MustCompile(`(?is)<(style|script)[^>]*>.*?</(style|script)>`)
	htmlTagStripRe       = regexp.MustCompile(`(?s)<[^>]+>`)
	whitespaceCollapseRe = regexp.MustCompile(`\s+`)
)

const (
	// DefaultColabBaseURL 谷歌协作笔记本官方隧道域名。
	DefaultColabBaseURL = "https://colab.research.google.com"
	// ColabClientAgent 官方要求的客户端标识请求头值。
	ColabClientAgent = "colab-cli"
	// HeaderColabClientAgent 谷歌客户端代理标识头名。
	HeaderColabClientAgent = "X-Colab-Client-Agent"
	// HeaderColabXSRFToken 谷歌分配与释放两步握手跨站防护令牌头名。
	HeaderColabXSRFToken = "X-Goog-Colab-Token"
	// HeaderGoogleUserProject 谷歌云公开接口配额计费项目请求头名。
	HeaderGoogleUserProject = "X-Goog-User-Project"
	// AllocChannelAsyncV1Beta 标识经由谷歌公开异步接口（v1beta/runtimes）完成的分配通道。
	AllocChannelAsyncV1Beta = "async_v1beta"
	// AllocChannelSyncTunnel 标识经由传统同步隧道接口（/tun/m/assign）完成的分配通道。
	AllocChannelSyncTunnel = "sync_tunnel"
)

var quotaProjectIDRe = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

// ValidateQuotaProjectID 严格校验谷歌云配额项目编号（仅允许合法 GCP 项目标识，严禁空白、换行与特殊字符防请求头注入）。
func ValidateQuotaProjectID(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("谷歌云配额项目编号不能为空")
	}
	if strings.ContainsAny(raw, " \t\r\n\v\f\x00") {
		return "", errors.New("谷歌云配额项目编号禁止包含空白或换行字符")
	}
	if !quotaProjectIDRe.MatchString(raw) {
		return "", errors.New("谷歌云配额项目编号格式无效（须为 6~30 位小写字母、数字或连字符，以小写字母开头且不能以连字符结尾）")
	}
	return raw, nil
}

var (
	// ErrAuth 表示访问令牌失效、未授权或账号受限（HTTP 401/403）。
	ErrAuth = errors.New("谷歌授权失效或访问被拒绝，请重新登录或检查账号状态")
	// ErrRateLimit 表示触发谷歌限流或配额上限（HTTP 429/412）。
	ErrRateLimit = errors.New("谷歌机房触发频率或并发配额限流，请冷却后重试")
	// ErrTooManyAssignments 表示当前账号活跃运行时数量达到上限（HTTP 412）。
	ErrTooManyAssignments = errors.New("当前谷歌账号活跃显卡实例数量已达上限（HTTP 412）")
	// ErrAcceleratorRejected 表示谷歌机房拒绝目标显卡档位或无权限（HTTP 400）。
	ErrAcceleratorRejected = errors.New("谷歌机房拒绝所选显卡档位，当前账号订阅或地区可能不支持该卡型")
	// ErrInvalidAllocationReply 表示官方接口返回的分配预检或操作响应无效，不代表代理断线。
	ErrInvalidAllocationReply = errors.New("谷歌分配接口返回无效响应")
	// ErrNoCapacity 表示谷歌机房当前暂无空闲显卡（HTTP 503）。
	ErrNoCapacity = errors.New("谷歌机房当前暂无空闲目标显卡（HTTP 503）")
	// ErrGeoRestricted 表示当前出口地区不支持谷歌协作笔记本服务。
	ErrGeoRestricted = errors.New("当前出口代理所在国家或地区暂不支持谷歌协作笔记本服务")
	// ErrBillingRestricted 表示账号存在账单冻结、欠费或风控限制。
	ErrBillingRestricted = errors.New("该谷歌账号可能存在账单冻结、欠费或风控限制")
)

// APIError 表示谷歌协作笔记本隧道接口返回的结构化协议错误。
type APIError struct {
	publicNotFound     bool
	publicUnavailable  bool
	unstructuredBody   bool
	publicErrorReasons []string
	rawMessage         string
	StatusCode         int
	Method             string
	Endpoint           string
	Message            string
	Err                error
}

// Error 返回已脱敏的中文错误描述。
func (e *APIError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("谷歌协作笔记本接口 %s %s 返回状态码 %d", e.Method, e.Endpoint, e.StatusCode)
}

// IsPublicNotFound 返回该错误是否经公开接口结构化解析确认为标准 NOT_FOUND 404。
func (e *APIError) IsPublicNotFound() bool {
	return e != nil && e.publicNotFound
}

// IsUnstructuredBody 返回该错误正文是否为非结构化响应（如反代 HTML 页面或纯文本），不可当作标准谷歌业务回执。
func (e *APIError) IsUnstructuredBody() bool {
	return e != nil && e.unstructuredBody
}

// Unwrap 支持 errors.Is 对哨兵错误进行精准匹配。
func (e *APIError) Unwrap() error {
	return e.Err
}

// CCUInfo 表示 /tun/m/ccu-info 返回的官方计算单元余额与小时消耗率。
type CCUInfo struct {
	Hardware              *HardwareEligibility `json:"-"`
	SubscriptionTier      string               `json:"-"`
	SubscriptionStatus    string               `json:"-"`
	BalanceUnavailable    bool                 `json:"-"`
	CurrentBalance        float64              `json:"currentBalance"`
	ConsumptionRateHourly float64              `json:"consumptionRateHourly"`
	AssignmentsCount      int                  `json:"assignmentsCount"`
}

// RuntimeProxyInfo 表示云端运行时的官方代理地址与访问令牌。
type RuntimeProxyInfo struct {
	Token                 string    `json:"token"`
	TokenExpiresInSeconds int       `json:"tokenExpiresInSeconds"`
	URL                   string    `json:"url"`
	ExpireAt              time.Time `json:"-"`
}

// ExpiresAt 返回运行时代理令牌的绝对过期时间（UTC）。
// 公开接口携带绝对过期时间 ExpireAt 时直接返回；显式负数秒数按已过期原样换算；
// 仅对未携带绝对过期时间且秒数为 0 的旧网页缺省回执保留 3600 秒兜底。
func (p RuntimeProxyInfo) ExpiresAt(now time.Time) time.Time {
	if !p.ExpireAt.IsZero() {
		return p.ExpireAt.UTC()
	}
	if p.TokenExpiresInSeconds < 0 {
		return now.UTC().Add(time.Duration(p.TokenExpiresInSeconds) * time.Second)
	}
	sec := p.TokenExpiresInSeconds
	if sec == 0 {
		sec = 3600
	}
	return now.UTC().Add(time.Duration(sec) * time.Second)
}

// ListedAssignment 表示 /tun/m/assignments 返回的单条云端活跃运行时记录。
type ListedAssignment struct {
	CLISessionName   string           `json:"-"`
	PublicRuntimeID  string           `json:"-"`
	AllocChannel     string           `json:"-"`
	Accelerator      string           `json:"accelerator"`
	Endpoint         string           `json:"endpoint"`
	Variant          int              `json:"variant"`
	MachineShape     int              `json:"machineShape"`
	RuntimeProxyInfo RuntimeProxyInfo `json:"runtimeProxyInfo"`
}

// AssignOptions 描述一次 /tun/m/assign 显卡分配请求参数。
type AssignOptions struct {
	Receipt      *AllocationReceipt
	NotebookHash string
	Variant      string
	Accelerator  string
	HighMem      bool
}

// AssignResult 表示一次显卡分配完成后的运行时元信息。
type AssignResult struct {
	NotebookHash     string           `json:"notebook_hash"`
	PublicRuntimeID  string           `json:"-"`
	AllocChannel     string           `json:"-"`
	Accelerator      string           `json:"accelerator"`
	Endpoint         string           `json:"endpoint"`
	Variant          int              `json:"variant"`
	RuntimeProxyInfo RuntimeProxyInfo `json:"runtimeProxyInfo"`
	ReusedExisting   bool             `json:"reused_existing"`
}

// ClientOptions 配置原生谷歌 Colab 隧道控制面客户端。
type ClientOptions struct {
	PublicV1Beta bool
	BaseURL      string
	QuotaProject string
	HTTPClient   *http.Client
	DialContext  DialContextFunc
	ProxyURL     string
	Timeout      time.Duration
}

// Client 封装面向谷歌协作笔记本 /tun/m/* 隧道控制面的全原生 HTTP 协议调用。
type Client struct {
	publicV1Beta bool
	baseURL      string
	quotaProject string
	httpClient   *http.Client
}

// CloseIdleConnections 主动回收底层传输层空闲连接。
func (c *Client) CloseIdleConnections() {
	if c != nil && c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

// NewClient 构造谷歌 Colab 隧道控制面客户端，支持自定义 BaseURL、代理与拨号器。
func NewClient(opts ClientOptions) (*Client, error) {
	quotaProject := ""
	if opts.QuotaProject != "" {
		validated, err := ValidateQuotaProjectID(opts.QuotaProject)
		if err != nil {
			return nil, err
		}
		quotaProject = validated
	}
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultColabBaseURL
		if opts.PublicV1Beta {
			baseURL = publicColabBaseURL
		}
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	hc := opts.HTTPClient
	if hc == nil {
		var err error
		hc, err = BuildHTTPClient(opts.DialContext, opts.ProxyURL, timeout)
		if err != nil {
			return nil, err
		}
	}
	return &Client{
		publicV1Beta: opts.PublicV1Beta,
		baseURL:      baseURL,
		quotaProject: quotaProject,
		httpClient:   hc,
	}, nil
}

// GetCCUInfo 调用 GET /tun/m/ccu-info 查询谷歌账号官方实时计算单元余额与小时燃速。
func (c *Client) GetCCUInfo(ctx context.Context, accessToken string) (*CCUInfo, error) {
	if c.publicV1Beta {
		// 公开接口不提供余额。订阅档位与旧网页、命令行通道一样是可选探测：只在调用方要求时查询，
		// 子接口未启用、无权限或网络失败只记录状态，不阻断随后的实例清单同步。
		info := &CCUInfo{BalanceUnavailable: true}
		if subscriptionRequested(ctx) {
			info.SubscriptionStatus = "unavailable"
			c.fetchSubscription(ctx, c.baseURL, accessToken, info)
		}
		return info, nil
	}
	raw, err := c.doTunnelRequest(ctx, http.MethodGet, "/tun/m/ccu-info", nil, nil, accessToken)
	if err != nil {
		return nil, err
	}
	info, err := parseCCUInfo(raw)
	if err == nil && subscriptionRequested(ctx) {
		c.probeSubscription(ctx, accessToken, info)
	}
	return info, err
}

// ListAssignments 调用 GET /tun/m/assignments 查询当前账号云端所有活跃运行时实例。
func (c *Client) ListAssignments(ctx context.Context, accessToken string) ([]ListedAssignment, error) {
	if c.publicV1Beta {
		return c.publicList(ctx, accessToken)
	}
	raw, err := c.doTunnelRequest(ctx, http.MethodGet, "/tun/m/assignments", nil, nil, accessToken)
	if err != nil {
		return nil, err
	}
	var wrapper struct {
		Assignments []ListedAssignment `json:"assignments"`
	}
	if err := json.Unmarshal(raw, &wrapper); err != nil {
		return nil, fmt.Errorf("解析谷歌云端实例列表响应失败: %w", err)
	}
	if wrapper.Assignments == nil {
		return nil, errors.New("谷歌云端实例列表响应缺少 assignments 数组，无法确认实例状态")
	}
	for i := range wrapper.Assignments {
		endpoint := strings.TrimSpace(wrapper.Assignments[i].Endpoint)
		if endpoint == "" {
			return nil, fmt.Errorf("谷歌云端实例列表第 %d 项缺少 endpoint，无法确认实例状态", i+1)
		}
		wrapper.Assignments[i].Endpoint = endpoint
	}
	return wrapper.Assignments, nil
}

// Assign 执行标准两步握手协议（GET 拿跨站令牌 → POST 带 X-Goog-Colab-Token 与 {} 申请分配）获取云端运行时。
func (c *Client) Assign(ctx context.Context, accessToken string, opts AssignOptions) (*AssignResult, error) {
	if c.publicV1Beta {
		return c.publicAssign(ctx, accessToken, opts)
	}
	nbh := strings.TrimSpace(opts.NotebookHash)
	if nbh == "" {
		nbh = GenerateNotebookHash()
	} else if err := ValidateNotebookHash(nbh); err != nil {
		return nil, err
	}

	accel := ToAccelerator(opts.Accelerator)
	variant := strings.ToUpper(strings.TrimSpace(opts.Variant))
	if variant == "" {
		if accel == "NONE" {
			variant = "DEFAULT"
		} else {
			variant = "GPU"
		}
	}

	query := url.Values{}
	query.Set("nbh", nbh)
	if variant != "" {
		query.Set("variant", variant)
	}
	if accel != "" && accel != "NONE" {
		query.Set("accelerator", accel)
	}
	if opts.HighMem && SupportsHighMem(accel) {
		query.Set("shape", "hm")
	}

	// 第 1 步：GET /tun/m/assign 获取跨站防护令牌，或直接复用同一 nbh 已有分配。
	getRaw, err := c.doTunnelRequest(ctx, http.MethodGet, "/tun/m/assign", query, nil, accessToken)
	if err != nil {
		return nil, err
	}
	var step1 struct {
		Acc              string           `json:"acc"`
		NBH              string           `json:"nbh"`
		Token            string           `json:"token"`
		Variant          any              `json:"variant"`
		Endpoint         string           `json:"endpoint"`
		RuntimeProxyInfo RuntimeProxyInfo `json:"runtimeProxyInfo"`
	}
	if err := json.Unmarshal(getRaw, &step1); err != nil {
		return nil, fmt.Errorf("%w：解析谷歌分配预检响应失败: %w", ErrInvalidAllocationReply, err)
	}
	if strings.TrimSpace(step1.Endpoint) != "" && strings.TrimSpace(step1.RuntimeProxyInfo.URL) != "" {
		return &AssignResult{
			NotebookHash:     nbh,
			AllocChannel:     AllocChannelSyncTunnel,
			Accelerator:      accel,
			Endpoint:         strings.TrimSpace(step1.Endpoint),
			RuntimeProxyInfo: step1.RuntimeProxyInfo,
			ReusedExisting:   true,
		}, nil
	}
	xsrfToken := strings.TrimSpace(step1.Token)
	if xsrfToken == "" {
		return nil, fmt.Errorf("%w：谷歌分配预检响应缺少跨站防护令牌（X-Goog-Colab-Token）", ErrInvalidAllocationReply)
	}

	// 第 2 步：POST /tun/m/assign 携带 X-Goog-Colab-Token 与 {} 请求体完成真实分配。
	headers := map[string]string{
		HeaderColabXSRFToken: xsrfToken,
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := opts.Receipt.record("", ""); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	timeout := c.httpClient.Timeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	postCtx, cancel := allocationReceiptContext(ctx, timeout)
	defer cancel()
	postRaw, err := c.doTunnelRequestWithReceipt(postCtx, http.MethodPost, "/tun/m/assign", query, headers, accessToken, opts.Receipt)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && !apiErr.unstructuredBody &&
			((apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 && apiErr.StatusCode != http.StatusRequestTimeout) ||
				errors.Is(err, ErrNoCapacity)) {
			return nil, err
		}
		// 丢失 POST 回执可能掩盖云端已新建的计费实例，旧接口无调用方自选运行时 ID 可补释，必须进入待核对。
		return nil, errors.Join(err, ErrRuntimeCleanupUnconfirmed)
	}
	var step2 struct {
		Accelerator      string           `json:"accelerator"`
		Endpoint         string           `json:"endpoint"`
		Variant          int              `json:"variant"`
		RuntimeProxyInfo RuntimeProxyInfo `json:"runtimeProxyInfo"`
	}
	if err := json.Unmarshal(postRaw, &step2); err != nil {
		return nil, errors.Join(ErrRuntimeCleanupUnconfirmed, fmt.Errorf("解析谷歌分配提交响应失败: %w", err))
	}
	if strings.TrimSpace(step2.Endpoint) == "" {
		return nil, fmt.Errorf("%w：谷歌分配响应缺少有效运行时标识，请同步申请账号后核对", ErrRuntimeCleanupUnconfirmed)
	}
	return &AssignResult{
		NotebookHash:     nbh,
		AllocChannel:     AllocChannelSyncTunnel,
		Accelerator:      strings.TrimSpace(step2.Accelerator),
		Endpoint:         strings.TrimSpace(step2.Endpoint),
		Variant:          step2.Variant,
		RuntimeProxyInfo: step2.RuntimeProxyInfo,
		ReusedExisting:   false,
	}, nil
}

// Unassign 执行两步握手协议释放指定云端运行时并停止计费。
func (c *Client) Unassign(ctx context.Context, accessToken, endpoint string) error {
	if c.publicV1Beta {
		return c.publicDelete(ctx, accessToken, endpoint)
	}
	cleanEP := strings.TrimSpace(endpoint)
	if cleanEP == "" || cleanEP == "." || cleanEP == ".." || strings.ContainsAny(cleanEP, `/\`) {
		return errors.New("释放云端实例时 endpoint 不能为空或包含非法路径字符")
	}
	path := "/tun/m/unassign/" + url.PathEscape(cleanEP)

	// 第 1 步：GET 获取释放操作专属跨站防护令牌。
	getRaw, err := c.doTunnelRequest(ctx, http.MethodGet, path, nil, nil, accessToken)
	if err != nil {
		return err
	}
	var step1 struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(getRaw, &step1); err != nil {
		return fmt.Errorf("解析谷歌释放预检响应失败: %w", err)
	}
	if strings.TrimSpace(step1.Token) == "" {
		return errors.New("谷歌释放预检响应缺少跨站防护令牌（X-Goog-Colab-Token）")
	}

	// 第 2 步：POST 提交释放并发送 {} 防 411。
	headers := map[string]string{
		HeaderColabXSRFToken: strings.TrimSpace(step1.Token),
	}
	_, err = c.doTunnelRequest(ctx, http.MethodPost, path, nil, headers, accessToken)
	return err
}

func (c *Client) doTunnelRequest(
	ctx context.Context,
	method string,
	path string,
	query url.Values,
	extraHeaders map[string]string,
	accessToken string,
) ([]byte, error) {
	return c.doTunnelRequestWithReceipt(ctx, method, path, query, extraHeaders, accessToken, nil)
}

func (c *Client) doTunnelRequestWithReceipt(ctx context.Context, method, path string, query url.Values, extraHeaders map[string]string, accessToken string, receipt *AllocationReceipt) ([]byte, error) {
	tok := strings.TrimSpace(accessToken)
	if tok == "" {
		return nil, ErrAuth
	}

	fullURL, err := url.Parse(c.baseURL + path)
	if err != nil {
		return nil, fmt.Errorf("构造谷歌隧道请求地址失败: %w", err)
	}
	q := fullURL.Query()
	for k, vals := range query {
		for _, v := range vals {
			q.Add(k, v)
		}
	}
	q.Set("authuser", "0")
	fullURL.RawQuery = q.Encode()

	var bodyReader io.Reader
	if strings.EqualFold(method, http.MethodPost) {
		bodyReader = bytes.NewReader([]byte("{}"))
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL.String(), bodyReader)
	if err != nil {
		return nil, fmt.Errorf("构造谷歌隧道 HTTP 请求失败: %w", err)
	}
	if strings.EqualFold(method, http.MethodPost) {
		// 与官方 colab-cli 协议保持一致：仅发送 {} 载荷与精确长度防 411，不附加多余 Content-Type。
		req.ContentLength = 2
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	req.Header.Set(HeaderColabClientAgent, ColabClientAgent)
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := receipt.send(c.httpClient, req)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return nil, fmt.Errorf("调用谷歌隧道接口 %s %s 已取消: %w", method, path, context.Canceled)
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("调用谷歌隧道接口 %s %s 超时: %w", method, path, context.DeadlineExceeded)
		}
		return nil, fmt.Errorf("调用谷歌隧道接口 %s %s 失败: %s", method, path, RedactSecrets(err.Error()))
	}
	defer resp.Body.Close()

	rawBody, err := receipt.readReply(resp, 2<<20)
	if err != nil {
		return nil, wrapSanitizedReadErr(ctx, "读取谷歌隧道接口响应", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 || resp.StatusCode == http.StatusPartialContent {
		apiErr := classifyTunnelHTTPError(method, path, resp.StatusCode, string(rawBody))
		apiErr.unstructuredBody = isUnstructuredTunnelErrorBody(rawBody, resp.Header.Get("Content-Type")) &&
			!isGoogleNativeTunnelRejectionPage(resp.StatusCode, rawBody)
		return nil, apiErr
	}
	return StripXSSIPrefix(rawBody), nil
}

// isUnstructuredTunnelErrorBody 识别代理或边缘网关伪造的非结构化 HTML 错误页，
// 确保同步隧道接口遇到 HTML 401/404/503 时不再被误判为谷歌业务响应而跳过防线。
func isUnstructuredTunnelErrorBody(rawBody []byte, contentType string) bool {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if strings.Contains(ct, "text/html") || strings.Contains(ct, "application/xhtml") {
		return true
	}
	trimmed := bytes.TrimSpace(StripXSSIPrefix(rawBody))
	if len(trimmed) == 0 {
		return false
	}
	lower := strings.ToLower(string(trimmed))
	return strings.Contains(lower, "<!doctype") ||
		strings.Contains(lower, "<html") ||
		strings.Contains(lower, "<head") ||
		strings.Contains(lower, "<body") ||
		strings.Contains(lower, "<title")
}

// isGoogleNativeTunnelRejectionPage 识别谷歌前端（GFE/ESF）在同步隧道明确拒单时返回的标准 HTML 错误页
// （例如 /tun/m/assign 无库存返回的 "Error 503 (Service Unavailable)!!1 503. That’s an error. That’s all we know."）。
// 仅限明确业务拒单状态码（503/429/412/400），绝不豁免 401/403/404 与 500/502/504，
// 且要求同时匹配谷歌独有双签名与对应状态码，确保第三方反代伪造 HTML 仍被严格拦截进待核对。
func isGoogleNativeTunnelRejectionPage(statusCode int, rawBody []byte) bool {
	switch statusCode {
	case http.StatusServiceUnavailable, http.StatusTooManyRequests, http.StatusPreconditionFailed, http.StatusBadRequest:
	default:
		return false
	}
	readable := extractReadableErrorBody(string(rawBody))
	if readable == "" {
		return false
	}
	norm := strings.NewReplacer("\u2019", "'", "\u2018", "'").Replace(strings.ToLower(readable))
	if !strings.Contains(norm, "that's an error.") || !strings.Contains(norm, "that's all we know.") {
		return false
	}
	codeStr := fmt.Sprintf("%d", statusCode)
	return strings.Contains(norm, "error "+codeStr) || strings.Contains(norm, codeStr+".")
}

func extractReadableErrorBody(rawBody string) string {
	trimmed := strings.TrimSpace(rawBody)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if strings.Contains(lower, "<!doctype html") || strings.Contains(lower, "<html") {
		cleaned := htmlStyleOrScriptRe.ReplaceAllString(trimmed, " ")
		cleaned = htmlTagStripRe.ReplaceAllString(cleaned, " ")
		cleaned = html.UnescapeString(cleaned)
		cleaned = whitespaceCollapseRe.ReplaceAllString(cleaned, " ")
		return strings.TrimSpace(cleaned)
	}
	return whitespaceCollapseRe.ReplaceAllString(trimmed, " ")
}

func classifyTunnelHTTPError(method, endpoint string, statusCode int, rawBody string) *APIError {
	readable := extractReadableErrorBody(rawBody)
	safeBody := redactAndTruncate(readable, 240)
	lower := strings.ToLower(readable)

	if strings.Contains(lower, "not available in your country") ||
		strings.Contains(lower, "unsupported location") ||
		strings.Contains(lower, "geo-restricted") {
		return &APIError{
			StatusCode: statusCode,
			Method:     method,
			Endpoint:   endpoint,
			Message:    fmt.Sprintf("谷歌接口 %s 返回 %d：当前出口代理所在地区不受支持，请切换美国/日本/新加坡节点", endpoint, statusCode),
			Err:        ErrGeoRestricted,
		}
	}
	if isBillingOrAbuseRestricted(statusCode, lower) {
		return &APIError{
			StatusCode: statusCode,
			Method:     method,
			Endpoint:   endpoint,
			Message:    fmt.Sprintf("谷歌接口 %s 返回 %d：账号存在账单冻结或风控限制", endpoint, statusCode),
			Err:        ErrBillingRestricted,
		}
	}

	switch statusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return &APIError{
			StatusCode: statusCode,
			Method:     method,
			Endpoint:   endpoint,
			Message:    fmt.Sprintf("谷歌接口 %s 鉴权失败（HTTP %d）：%s", endpoint, statusCode, safeBody),
			Err:        ErrAuth,
		}
	case http.StatusPreconditionFailed:
		return &APIError{
			StatusCode: statusCode,
			Method:     method,
			Endpoint:   endpoint,
			Message:    fmt.Sprintf("谷歌接口 %s 触发并发配额上限（HTTP 412）：%s", endpoint, safeBody),
			Err:        ErrTooManyAssignments,
		}
	case http.StatusTooManyRequests:
		return &APIError{
			StatusCode: statusCode,
			Method:     method,
			Endpoint:   endpoint,
			Message:    fmt.Sprintf("谷歌接口 %s 触发限流冷却（HTTP 429）：%s", endpoint, safeBody),
			Err:        ErrRateLimit,
		}
	case http.StatusBadRequest:
		return &APIError{
			StatusCode: statusCode,
			Method:     method,
			Endpoint:   endpoint,
			Message:    fmt.Sprintf("谷歌接口 %s 拒绝当前显卡档位或请求参数（HTTP 400）：%s", endpoint, safeBody),
			Err:        ErrAcceleratorRejected,
		}
	case http.StatusServiceUnavailable:
		return &APIError{
			StatusCode: statusCode,
			Method:     method,
			Endpoint:   endpoint,
			Message:    fmt.Sprintf("谷歌机房暂无空闲资源（HTTP 503）：%s", safeBody),
			Err:        ErrNoCapacity,
		}
	default:
		return &APIError{
			StatusCode: statusCode,
			Method:     method,
			Endpoint:   endpoint,
			Message:    fmt.Sprintf("谷歌接口 %s %s 返回异常状态码 %d：%s", method, endpoint, statusCode, safeBody),
		}
	}
}

func isBillingOrAbuseRestricted(statusCode int, lower string) bool {
	if strings.Contains(lower, "account suspended") ||
		strings.Contains(lower, "abuse detected") ||
		strings.Contains(lower, "account has been suspended") ||
		strings.Contains(lower, "account has been disabled") {
		return true
	}
	// 仅针对 402/403 下明确的账单冻结或欠费短语归类，避免 400/404/429/503 或提示文档链接误伤为账号欠费。
	if statusCode != http.StatusPaymentRequired && statusCode != http.StatusForbidden {
		return false
	}
	if strings.Contains(lower, "not a billing") {
		return false
	}
	for _, phrase := range []string{
		"billing issue",
		"billing suspended",
		"billing disabled",
		"billing_disabled",
		"billing account is delinquent",
		"billing account is disabled",
		"billing account has been suspended",
		"billing account is closed",
		"billing required",
		"payment required",
		"delinquent billing",
		"overdue balance",
		"unpaid balance",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}
