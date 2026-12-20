package colab

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	// QuotaStatusReady 表示谷歌云配额项目已就绪，可直接调用公开异步抢卡接口。
	QuotaStatusReady = "ready"
	// QuotaStatusTOSRequired 表示账号尚未同意谷歌云服务条款，需先在控制台同意后一键启用。
	QuotaStatusTOSRequired = "tos_required"
	// QuotaStatusUnavailable 表示当前无法自动创建或启用可用配额项目（将平滑回退同步接口）。
	QuotaStatusUnavailable = "unavailable"
	// QuotaStatusDisabled 表示当前账号类型未启用或不需要官方命令行配额项目引导。
	QuotaStatusDisabled = "disabled"
)

// QuotaProjectBootstrapResult 描述一次自动或手动谷歌云配额项目引导与验证的结果。
type QuotaProjectBootstrapResult struct {
	ProjectID string
	Source    string // "auto" 或 "manual"
	Status    string // ready / tos_required / unavailable / disabled
	Message   string
	CheckedAt string
}

// 谷歌云管理面与公开接口基础地址及轮询节拍（生产默认官方地址，供单测注入本地测试服与缩短等待）。
var (
	gcpCRMBaseURL          = "https://cloudresourcemanager.googleapis.com"
	gcpServiceUsageBaseURL = "https://serviceusage.googleapis.com"
	gcpColabPublicBaseURL  = publicColabBaseURL

	gcpQuotaOpPollInterval    = time.Second
	gcpQuotaVerifyRetryDelay  = 1500 * time.Millisecond
	gcpQuotaOpMaxWait         = 45 * time.Second
	gcpQuotaVerifyMaxAttempts = 4
)

var gcpOpSegmentRe = regexp.MustCompile(`^[A-Za-z0-9_.:-]+$`)

type gcpErrorViolation struct {
	Type        string `json:"type"`
	Subject     string `json:"subject"`
	Description string `json:"description"`
}

type gcpErrorDetail struct {
	AtType     string              `json:"@type"`
	Type       string              `json:"type"`
	Reason     string              `json:"reason"`
	Violations []gcpErrorViolation `json:"violations"`
}

type gcpRPCErrorPayload struct {
	Code    int              `json:"code"`
	Status  string           `json:"status"`
	Message string           `json:"message"`
	Details []gcpErrorDetail `json:"details"`
}

type gcpHTTPError struct {
	apiErr  *APIError
	status  string
	message string
	details []gcpErrorDetail
}

func (e *gcpHTTPError) Error() string {
	if e.apiErr != nil {
		return e.apiErr.Error()
	}
	return fmt.Sprintf("谷歌云接口返回错误（%s）：%s", e.status, RedactSecrets(e.message))
}

func (e *gcpHTTPError) Unwrap() error {
	return e.apiErr
}

func (e *gcpHTTPError) statusCode() int {
	if e.apiErr != nil {
		return e.apiErr.StatusCode
	}
	return 0
}

func (e *gcpHTTPError) isTOS() bool {
	return isGCPTOSError(e.status, e.message, e.details)
}

func (e *gcpHTTPError) isServiceDisabled() bool {
	for _, d := range e.details {
		if strings.EqualFold(strings.TrimSpace(d.Reason), "SERVICE_DISABLED") {
			return true
		}
	}
	return strings.Contains(strings.ToUpper(e.message), "SERVICE_DISABLED")
}

func isGCPTOSError(status, message string, details []gcpErrorDetail) bool {
	for _, d := range details {
		if strings.EqualFold(strings.TrimSpace(d.Type), "TOS") || strings.EqualFold(strings.TrimSpace(d.Reason), "TOS") {
			return true
		}
		for _, v := range d.Violations {
			if strings.EqualFold(strings.TrimSpace(v.Type), "TOS") {
				return true
			}
			if strings.Contains(strings.ToLower(v.Description), "terms of service") {
				return true
			}
		}
	}
	lower := strings.ToLower(message)
	return strings.Contains(lower, "terms of service") || strings.Contains(lower, "tos_not_accepted")
}

func validGCPOperationName(name string) bool {
	parts := strings.Split(name, "/")
	if len(parts) < 2 || parts[0] != "operations" {
		return false
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." || !gcpOpSegmentRe.MatchString(seg) {
			return false
		}
	}
	return true
}

func generateAutoQuotaProjectID() (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	const limit = 252 // 36 * 7，消除取模偏差
	out := make([]byte, 8)
	buf := make([]byte, 32)
	pos := 0
	for pos < len(out) {
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("生成隔离配额项目随机后缀失败: %w", err)
		}
		for _, b := range buf {
			if b >= limit {
				continue
			}
			out[pos] = alphabet[int(b)%len(alphabet)]
			pos++
			if pos == len(out) {
				break
			}
		}
	}
	return "colab-nexus-" + string(out), nil
}

func doGCPJSONRequest(
	ctx context.Context,
	hc *http.Client,
	method string,
	endpoint string,
	accessToken string,
	quotaProject string,
	payload any,
	destination any,
) error {
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("编码谷歌云请求体失败: %w", err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return fmt.Errorf("构造谷歌云 HTTP 请求失败: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if quotaProject != "" {
		req.Header.Set(HeaderGoogleUserProject, quotaProject)
	}

	// 复制客户端浅拷贝禁止跟随跨主机重定向，防止授权令牌外泄。
	safeClient := *hc
	safeClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	resp, err := safeClient.Do(req)
	if err != nil {
		return wrapSanitizedNetErr(ctx, fmt.Sprintf("请求谷歌云接口 %s", method), err)
	}
	defer resp.Body.Close()

	const maxBody = 2 << 20
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if readErr != nil {
		return wrapSanitizedReadErr(ctx, "读取谷歌云接口响应", readErr)
	}
	if len(raw) > maxBody {
		return errors.New("谷歌云接口响应超出允许大小上限")
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var envelope struct {
			Error *gcpRPCErrorPayload `json:"error"`
		}
		_ = json.Unmarshal(raw, &envelope)
		var gErr gcpHTTPError
		errText := string(raw)
		if envelope.Error != nil {
			gErr.status = strings.TrimSpace(envelope.Error.Status)
			gErr.message = strings.TrimSpace(envelope.Error.Message)
			gErr.details = envelope.Error.Details
			if combined := strings.TrimSpace(gErr.status + " " + gErr.message); combined != "" {
				errText = combined
			}
		}
		path := endpoint
		if parsed, pErr := url.Parse(endpoint); pErr == nil && parsed.Path != "" {
			path = parsed.Path
		}
		gErr.apiErr = classifyTunnelHTTPError(method, path, resp.StatusCode, errText)
		return &gErr
	}

	if destination != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, destination); err != nil {
			return fmt.Errorf("解析谷歌云接口 JSON 响应失败: %w", err)
		}
	}
	return nil
}

type gcpOperationResp struct {
	Name  string              `json:"name"`
	Done  bool                `json:"done"`
	Error *gcpRPCErrorPayload `json:"error"`
}

func gcpRPCCodeToHTTPStatus(code int) int {
	if code >= 100 && code <= 599 {
		return code
	}
	switch code {
	case 3: // INVALID_ARGUMENT
		return http.StatusBadRequest
	case 5: // NOT_FOUND
		return http.StatusNotFound
	case 6: // ALREADY_EXISTS
		return http.StatusConflict
	case 7: // PERMISSION_DENIED
		return http.StatusForbidden
	case 8: // RESOURCE_EXHAUSTED
		return http.StatusTooManyRequests
	case 9: // FAILED_PRECONDITION
		return http.StatusPreconditionFailed
	case 14: // UNAVAILABLE
		return http.StatusServiceUnavailable
	case 16: // UNAUTHENTICATED
		return http.StatusUnauthorized
	default:
		return code
	}
}

func pollGCPOperation(
	ctx context.Context,
	hc *http.Client,
	baseURL string,
	accessToken string,
	op gcpOperationResp,
) error {
	if op.Done {
		if op.Error != nil {
			return &gcpHTTPError{
				status:  strings.TrimSpace(op.Error.Status),
				message: strings.TrimSpace(op.Error.Message),
				details: op.Error.Details,
				apiErr: &APIError{
					StatusCode: gcpRPCCodeToHTTPStatus(op.Error.Code),
					Method:     http.MethodGet,
					Endpoint:   "/v1/" + op.Name,
					Message:    fmt.Sprintf("谷歌云后台操作失败：%s", redactAndTruncate(op.Error.Message, 200)),
				},
			}
		}
		return nil
	}
	if !validGCPOperationName(op.Name) {
		return errors.New("谷歌云返回无效的后台操作标识")
	}

	pollCtx, cancel := context.WithTimeout(ctx, gcpQuotaOpMaxWait)
	defer cancel()

	endpoint := strings.TrimRight(baseURL, "/") + "/v1/" + op.Name
	for {
		if err := pollCtx.Err(); err != nil {
			return err
		}
		var next gcpOperationResp
		if err := doGCPJSONRequest(pollCtx, hc, http.MethodGet, endpoint, accessToken, "", nil, &next); err != nil {
			return err
		}
		if next.Done {
			if next.Error != nil {
				return &gcpHTTPError{
					status:  strings.TrimSpace(next.Error.Status),
					message: strings.TrimSpace(next.Error.Message),
					details: next.Error.Details,
					apiErr: &APIError{
						StatusCode: gcpRPCCodeToHTTPStatus(next.Error.Code),
						Method:     http.MethodGet,
						Endpoint:   "/v1/" + op.Name,
						Message:    fmt.Sprintf("谷歌云后台操作失败：%s", redactAndTruncate(next.Error.Message, 200)),
					},
				}
			}
			return nil
		}
		interval := gcpQuotaOpPollInterval
		if interval <= 0 {
			interval = 10 * time.Millisecond
		}
		timer := time.NewTimer(interval)
		select {
		case <-pollCtx.Done():
			timer.Stop()
			return pollCtx.Err()
		case <-timer.C:
		}
	}
}

func enableColabServiceForProject(ctx context.Context, hc *http.Client, accessToken, projectID string) error {
	endpoint := strings.TrimRight(gcpServiceUsageBaseURL, "/") +
		"/v1/projects/" + url.PathEscape(projectID) +
		"/services/colaboratory.googleapis.com:enable"
	var op gcpOperationResp
	if err := doGCPJSONRequest(ctx, hc, http.MethodPost, endpoint, accessToken, "", map[string]any{}, &op); err != nil {
		return err
	}
	if op.Name == "" && !op.Done && op.Error == nil {
		// 部分幂等响应可能返回空对象 {}，视作已完成交由后续 runtimespecs 验证兜底。
		return nil
	}
	return pollGCPOperation(ctx, hc, gcpServiceUsageBaseURL, accessToken, op)
}

func verifyQuotaProjectRuntimeSpecs(ctx context.Context, hc *http.Client, accessToken, projectID string, maxAttempts int) (bool, error) {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	endpoint := strings.TrimRight(gcpColabPublicBaseURL, "/") + "/v1beta/runtimespecs"
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			delay := gcpQuotaVerifyRetryDelay
			if delay <= 0 {
				delay = 10 * time.Millisecond
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return false, ctx.Err()
			case <-timer.C:
			}
		}
		var body json.RawMessage
		err := doGCPJSONRequest(ctx, hc, http.MethodGet, endpoint, accessToken, projectID, nil, &body)
		if err == nil {
			return true, nil
		}
		lastErr = err
		if isNativeHTTP401(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
		var gErr *gcpHTTPError
		if !errors.As(err, &gErr) {
			// 纯底层网络异常直接返回，避免无谓阻塞。
			return false, err
		}
		// 仅对刚启用服务后的短暂传播延迟（403 SERVICE_DISABLED / 404 / 5xx）执行重试。
		code := gErr.statusCode()
		retryable := (code == http.StatusForbidden && gErr.isServiceDisabled()) ||
			code == http.StatusNotFound ||
			code >= 500
		if !retryable {
			return false, err
		}
	}
	return false, lastErr
}

const (
	maxAutoQuotaCandidateProjects = 10
	maxAutoQuotaListPages         = 5
)

func listActiveGCPProjects(ctx context.Context, hc *http.Client, accessToken string) ([]string, error) {
	base := strings.TrimRight(gcpCRMBaseURL, "/") + "/v1/projects?filter=lifecycleState:ACTIVE"
	nexusProjects := make([]string, 0, maxAutoQuotaCandidateProjects)
	otherProjects := make([]string, 0, maxAutoQuotaCandidateProjects)
	seen := make(map[string]bool)
	pageToken := ""
	for page := 0; page < maxAutoQuotaListPages; page++ {
		endpoint := base
		if pageToken != "" {
			endpoint += "&pageToken=" + url.QueryEscape(pageToken)
		}
		var resp struct {
			Projects []struct {
				ProjectID      string `json:"projectId"`
				LifecycleState string `json:"lifecycleState"`
			} `json:"projects"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := doGCPJSONRequest(ctx, hc, http.MethodGet, endpoint, accessToken, "", nil, &resp); err != nil {
			// 已在前页收集到可用项目且翻页遇错时平滑返回已有候选，避免首页已取到仍整体失败。
			if page > 0 && (len(nexusProjects) > 0 || len(otherProjects) > 0) {
				break
			}
			return nil, err
		}
		// 优先复用已存在的 colab-nexus-* 隔离项目，其余活跃项目按原序紧随其后，最多枚举前 10 个候选。
		for _, item := range resp.Projects {
			if item.LifecycleState != "" && !strings.EqualFold(strings.TrimSpace(item.LifecycleState), "ACTIVE") {
				continue
			}
			pid, err := ValidateQuotaProjectID(strings.TrimSpace(item.ProjectID))
			if err != nil || seen[pid] {
				continue
			}
			seen[pid] = true
			if strings.HasPrefix(pid, "colab-nexus-") {
				nexusProjects = append(nexusProjects, pid)
			} else if len(otherProjects) < maxAutoQuotaCandidateProjects {
				otherProjects = append(otherProjects, pid)
			}
		}
		nextTok := strings.TrimSpace(resp.NextPageToken)
		if nextTok == "" || nextTok == pageToken || len(nexusProjects) >= maxAutoQuotaCandidateProjects {
			break
		}
		pageToken = nextTok
	}
	out := append(nexusProjects, otherProjects...)
	if len(out) > maxAutoQuotaCandidateProjects {
		out = out[:maxAutoQuotaCandidateProjects]
	}
	return out, nil
}

func createAutoGCPProject(ctx context.Context, hc *http.Client, accessToken string) (string, error) {
	endpoint := strings.TrimRight(gcpCRMBaseURL, "/") + "/v1/projects"
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		pid, err := generateAutoQuotaProjectID()
		if err != nil {
			return "", err
		}
		var op gcpOperationResp
		err = doGCPJSONRequest(ctx, hc, http.MethodPost, endpoint, accessToken, "", map[string]any{
			"projectId": pid,
			"name":      "Colab Nexus Quota",
		}, &op)
		if err != nil {
			lastErr = err
			var gErr *gcpHTTPError
			if errors.As(err, &gErr) && gErr.statusCode() == http.StatusConflict && attempt == 0 {
				// 极小概率随机项目编号碰撞，自动换号重试一次。
				continue
			}
			return "", err
		}
		if op.Name != "" || op.Error != nil {
			if err := pollGCPOperation(ctx, hc, gcpCRMBaseURL, accessToken, op); err != nil {
				return "", err
			}
		}
		return pid, nil
	}
	return "", lastErr
}

func formatQuotaUnavailableMessage(prefix string, err error) string {
	if err == nil {
		return prefix
	}
	detail := strings.TrimSpace(redactAndTruncate(err.Error(), 160))
	if detail == "" {
		return prefix
	}
	return fmt.Sprintf("%s：%s", prefix, detail)
}

func newQuotaResult(projectID, source, status, message string) *QuotaProjectBootstrapResult {
	return &QuotaProjectBootstrapResult{
		ProjectID: projectID,
		Source:    source,
		Status:    status,
		Message:   message,
		CheckedAt: time.Now().UTC().Format(time.RFC3339),
	}
}

// BootstrapQuotaProject 自动探测或按手动指定引导谷歌云配额项目，启用 colaboratory.googleapis.com 并验证可用性。
//   - 当 preferredProjectID 非空时走手动模式（Source="manual"），校验后启用并验证 GET /v1beta/runtimespecs；
//   - 当 preferredProjectID 为空时走零配置自动模式（Source="auto"）：优先复用前 10 个活跃项目中已启用接口者，
//     否则依次尝试启用；若账号无活跃项目则自动创建 colab-nexus-<8位随机> 免费隔离项目并启用接口；
//     若账号尚未同意谷歌云服务条款（Terms of Service），精准返回 Status=QuotaStatusTOSRequired 与中文引导提示。
func BootstrapQuotaProject(ctx context.Context, hc *http.Client, accessToken, preferredProjectID string) (*QuotaProjectBootstrapResult, error) {
	return bootstrapQuotaProjectWithAutoReuse(ctx, hc, accessToken, preferredProjectID, "")
}

func bootstrapQuotaProjectWithAutoReuse(ctx context.Context, hc *http.Client, accessToken, preferredProjectID, reusedAutoPID string) (*QuotaProjectBootstrapResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tok := strings.TrimSpace(accessToken)
	if tok == "" {
		return nil, ErrAuth
	}
	if hc == nil {
		var err error
		hc, err = BuildHTTPClient(nil, "", 30*time.Second)
		if err != nil {
			return nil, err
		}
	}

	// 手动指定模式：严格校验编号合法性，已启用直接放行，否则调用 Service Usage 启用并验证。
	if preferredProjectID != "" {
		pid, err := ValidateQuotaProjectID(preferredProjectID)
		if err != nil {
			return nil, err
		}
		ok, err := verifyQuotaProjectRuntimeSpecs(ctx, hc, tok, pid, 1)
		if ok {
			return newQuotaResult(pid, "manual", QuotaStatusReady, "手动指定的谷歌云配额项目已就绪"), nil
		}
		if err != nil {
			if isNativeHTTP401(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			var gErr *gcpHTTPError
			if !errors.As(err, &gErr) {
				return nil, err
			}
			if gErr.isTOS() {
				return newQuotaResult("", "manual", QuotaStatusTOSRequired, "该谷歌账号尚未同意谷歌云服务条款，请先在谷歌云控制台同意条款后再重试启用"), nil
			}
		}
		if err := enableColabServiceForProject(ctx, hc, tok, pid); err != nil {
			if isNativeHTTP401(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			var gErr *gcpHTTPError
			if errors.As(err, &gErr) {
				if gErr.isTOS() {
					return newQuotaResult("", "manual", QuotaStatusTOSRequired, "该谷歌账号尚未同意谷歌云服务条款，请先在谷歌云控制台同意条款后再重试启用"), nil
				}
				return newQuotaResult(pid, "manual", QuotaStatusUnavailable, formatQuotaUnavailableMessage("无法为指定项目启用谷歌协作笔记本公开接口", gErr)), nil
			}
			return nil, err
		}
		ok, err = verifyQuotaProjectRuntimeSpecs(ctx, hc, tok, pid, gcpQuotaVerifyMaxAttempts)
		if ok {
			return newQuotaResult(pid, "manual", QuotaStatusReady, "已为手动指定的配额项目启用并验证异步抢卡接口"), nil
		}
		if err != nil {
			if isNativeHTTP401(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			var gErr *gcpHTTPError
			if !errors.As(err, &gErr) {
				return nil, err
			}
			return newQuotaResult(pid, "manual", QuotaStatusUnavailable, formatQuotaUnavailableMessage("指定配额项目启用接口后验证未通过", gErr)), nil
		}
		return newQuotaResult(pid, "manual", QuotaStatusUnavailable, "指定配额项目验证异步抢卡接口未通过"), nil
	}

	// 若本次 401 重试前已成功自动创建隔离项目，直接复用该项目执行启用与验证，绝不二次创建孤儿项目。
	if cleanReuse := strings.TrimSpace(reusedAutoPID); cleanReuse != "" {
		return enableAndVerifyAutoProject(ctx, hc, tok, cleanReuse)
	}

	// 自动零配置模式：先查询活跃项目列表（优先 colab-nexus-*，最多检查前 10 个）。
	projects, err := listActiveGCPProjects(ctx, hc, tok)
	if err != nil {
		if isNativeHTTP401(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		var gErr *gcpHTTPError
		if errors.As(err, &gErr) {
			if gErr.isTOS() {
				return newQuotaResult("", "auto", QuotaStatusTOSRequired, "该谷歌账号尚未同意谷歌云服务条款，请先在谷歌云控制台同意条款后再点击一键启用"), nil
			}
			return newQuotaResult("", "auto", QuotaStatusUnavailable, formatQuotaUnavailableMessage("查询谷歌云项目列表失败，可尝试手动指定配额项目", gErr)), nil
		}
		return nil, err
	}

	var existingLastErr error
	if len(projects) > 0 {
		// 第一轮快检：优先复用已经启用 colaboratory.googleapis.com 的活跃项目（colab-nexus-* 已排在最前），避免多余写操作。
		for _, pid := range projects {
			ok, vErr := verifyQuotaProjectRuntimeSpecs(ctx, hc, tok, pid, 1)
			if ok {
				return newQuotaResult(pid, "auto", QuotaStatusReady, "已自动复用现有就绪谷歌云配额项目"), nil
			}
			if vErr != nil {
				if isNativeHTTP401(vErr) || errors.Is(vErr, context.Canceled) || errors.Is(vErr, context.DeadlineExceeded) {
					return nil, vErr
				}
				var gErr *gcpHTTPError
				if !errors.As(vErr, &gErr) {
					return nil, vErr
				}
				if gErr.isTOS() {
					return newQuotaResult("", "auto", QuotaStatusTOSRequired, "该谷歌账号尚未同意谷歌云服务条款，请先在谷歌云控制台同意条款后再点击一键启用"), nil
				}
			}
		}

		// 第二轮启用：依次对候选活跃项目尝试启用接口并验证生效。
		// 单个候选触发内部 45 秒轮询局部超时（ctx.Err()==nil）时跳过该候选继续尝试后续健康项目。
		for _, pid := range projects {
			if eErr := enableColabServiceForProject(ctx, hc, tok, pid); eErr != nil {
				if isNativeHTTP401(eErr) || errors.Is(eErr, context.Canceled) || ctx.Err() != nil {
					return nil, eErr
				}
				if errors.Is(eErr, context.DeadlineExceeded) {
					existingLastErr = eErr
					continue
				}
				var gErr *gcpHTTPError
				if errors.As(eErr, &gErr) {
					if gErr.isTOS() {
						return newQuotaResult("", "auto", QuotaStatusTOSRequired, "该谷歌账号尚未同意谷歌云服务条款，请先在谷歌云控制台同意条款后再点击一键启用"), nil
					}
					existingLastErr = gErr
					continue
				}
				return nil, eErr
			}
			ok, vErr := verifyQuotaProjectRuntimeSpecs(ctx, hc, tok, pid, gcpQuotaVerifyMaxAttempts)
			if ok {
				return newQuotaResult(pid, "auto", QuotaStatusReady, "已自动为现有谷歌云项目启用并验证异步抢卡接口"), nil
			}
			if vErr != nil {
				if isNativeHTTP401(vErr) || errors.Is(vErr, context.Canceled) || ctx.Err() != nil {
					return nil, vErr
				}
				if errors.Is(vErr, context.DeadlineExceeded) {
					existingLastErr = vErr
					continue
				}
				var gErr *gcpHTTPError
				if !errors.As(vErr, &gErr) {
					return nil, vErr
				}
				existingLastErr = gErr
			}
		}
		// 所有现有项目均因只读、权限不足或单项目超时未能启用时，自动继续向下回退尝试自建免费空隔离项目。
	}

	// 无可用现有项目（0 个活跃项目或现有项目均无权启用）：自动创建免费空隔离项目 colab-nexus-<8位随机> 并启用接口。
	pid, err := createAutoGCPProject(ctx, hc, tok)
	if err != nil {
		if isNativeHTTP401(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		var gErr *gcpHTTPError
		if errors.As(err, &gErr) {
			if gErr.isTOS() {
				return newQuotaResult("", "auto", QuotaStatusTOSRequired, "该谷歌账号尚未同意谷歌云服务条款，请先打开谷歌云控制台同意条款后再点击一键启用"), nil
			}
			if existingLastErr != nil {
				return newQuotaResult("", "auto", QuotaStatusUnavailable, formatQuotaUnavailableMessage("现有谷歌云项目无权启用接口，且自动创建隔离项目失败", gErr)), nil
			}
			return newQuotaResult("", "auto", QuotaStatusUnavailable, formatQuotaUnavailableMessage("自动创建谷歌云配额项目失败", gErr)), nil
		}
		return nil, err
	}

	return enableAndVerifyAutoProject(ctx, hc, tok, pid)
}

func enableAndVerifyAutoProject(ctx context.Context, hc *http.Client, tok, pid string) (*QuotaProjectBootstrapResult, error) {
	// 一旦自动隔离项目创建完成，后续任何阶段报错（含超时/取消/401/网络错）都必须随 err 回传携带 pid 的非空结果，
	// 供上层及时落盘 PendingAutoQuotaProject，彻底杜绝每次重试重复建孤儿项目。
	pendingRes := func(prefix string, err error) *QuotaProjectBootstrapResult {
		return newQuotaResult(pid, "auto", QuotaStatusUnavailable, formatQuotaUnavailableMessage(prefix, err))
	}

	// 刚创建的项目偶有 1~2 秒权限/元数据传播延迟，启用服务遇 403/404 时短暂重试一次。
	var enableErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			delay := gcpQuotaVerifyRetryDelay
			if delay <= 0 {
				delay = 10 * time.Millisecond
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return pendingRes("隔离配额项目已创建，等待启用接口时被取消或超时", ctx.Err()), ctx.Err()
			case <-timer.C:
			}
		}
		enableErr = enableColabServiceForProject(ctx, hc, tok, pid)
		if enableErr == nil {
			break
		}
		if isNativeHTTP401(enableErr) || errors.Is(enableErr, context.Canceled) || errors.Is(enableErr, context.DeadlineExceeded) {
			return pendingRes("隔离配额项目已创建，启用谷歌协作笔记本公开接口时中断", enableErr), enableErr
		}
		var gErr *gcpHTTPError
		if errors.As(enableErr, &gErr) {
			if gErr.isTOS() {
				return newQuotaResult(pid, "auto", QuotaStatusTOSRequired, "该谷歌账号尚未同意谷歌云服务条款，请先打开谷歌云控制台同意条款后再点击一键启用"), nil
			}
			if (gErr.statusCode() == http.StatusNotFound || gErr.statusCode() == http.StatusForbidden) && attempt == 0 {
				continue
			}
			return newQuotaResult(pid, "auto", QuotaStatusUnavailable, formatQuotaUnavailableMessage("隔离配额项目已创建，但启用谷歌协作笔记本公开接口失败", gErr)), nil
		}
		return pendingRes("隔离配额项目已创建，启用谷歌协作笔记本公开接口失败", enableErr), enableErr
	}

	ok, err := verifyQuotaProjectRuntimeSpecs(ctx, hc, tok, pid, gcpQuotaVerifyMaxAttempts)
	if ok {
		return newQuotaResult(pid, "auto", QuotaStatusReady, "已自动创建独立配额项目并启用异步抢卡接口"), nil
	}
	if err != nil {
		if isNativeHTTP401(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return pendingRes("隔离配额项目已启用接口，可用性验证时中断", err), err
		}
		var gErr *gcpHTTPError
		if !errors.As(err, &gErr) {
			return pendingRes("隔离配额项目已启用接口，可用性验证失败", err), err
		}
		return newQuotaResult(pid, "auto", QuotaStatusUnavailable, formatQuotaUnavailableMessage("隔离配额项目已启用接口，但可用性验证未通过", gErr)), nil
	}
	return newQuotaResult(pid, "auto", QuotaStatusUnavailable, "隔离配额项目验证异步抢卡接口未通过"), nil
}

// BootstrapQuotaProject 复用原生命令行账号的访问令牌与 HTTP/2 连接池（零 Python 子进程开销），
// 自动引导或验证谷歌云配额项目，遇 HTTP 401 时自动刷新访问令牌并重试一次；就绪后自动写入本句柄缓存。
func (p *CLIProfile) BootstrapQuotaProject(ctx context.Context, dialFn DialContextFunc, preferredProjectID string) (*QuotaProjectBootstrapResult, error) {
	if p == nil {
		return nil, errors.New("未初始化命令行环境")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.UsesWebADC() {
		return newQuotaResult("", "auto", QuotaStatusDisabled, "网页授权账号已直接使用公开异步接口，无需引导命令行配额项目"), nil
	}
	hc, cleanup, err := p.buildNativeHTTPClient(dialFn, 45*time.Second)
	if err != nil {
		if dialFn != nil {
			return nil, fmt.Errorf("%w：%s", ErrCLIProxyFailed, RedactSecrets(err.Error()))
		}
		return nil, err
	}
	defer cleanup()

	token, err := p.nativeAccessToken(ctx, dialFn, false)
	if err != nil {
		return nil, err
	}
	res, err := BootstrapQuotaProject(ctx, hc, token, preferredProjectID)
	if err != nil && isNativeHTTP401(err) {
		reusedAutoPID := ""
		if strings.TrimSpace(preferredProjectID) == "" && res != nil && strings.TrimSpace(res.ProjectID) != "" {
			reusedAutoPID = strings.TrimSpace(res.ProjectID)
		}
		refreshed, rErr := p.nativeAccessToken(ctx, dialFn, true)
		if rErr != nil {
			return res, rErr
		}
		res, err = bootstrapQuotaProjectWithAutoReuse(ctx, hc, refreshed, preferredProjectID, reusedAutoPID)
	}
	if err != nil {
		return res, classifyNativeTransportErr(ctx, dialFn, err)
	}
	if res != nil && res.Status == QuotaStatusReady && res.ProjectID != "" {
		p.SetQuotaProject(res.ProjectID)
	}
	return res, nil
}
