package colab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

// These shapes match colaboratory.googleapis.com's v1beta discovery document.
type publicRuntimeSpec struct {
	Variant     string `json:"variant"`
	Accelerator string `json:"accelerator"`
	Shape       string `json:"shape"`
}

type publicRuntime struct {
	Name       string            `json:"name"`
	Spec       publicRuntimeSpec `json:"runtimeSpec"`
	Connection struct {
		URL      string    `json:"url"`
		Token    string    `json:"token"`
		Expires  time.Time `json:"expireTime"`
		Endpoint string    `json:"endpoint"`
	} `json:"connectionInfo"`
}

type publicOperation struct {
	Name  string `json:"name"`
	Done  bool   `json:"done"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Details []struct {
			Reason string `json:"reason"`
			Domain string `json:"domain"`
		} `json:"details"`
	} `json:"error"`
}

// extractErrorReasons 从后台操作错误明细中提取并去重规范化为大写原因码列表（如 NO_RUNTIMES）。
func (op publicOperation) extractErrorReasons() []string {
	if op.Error == nil || len(op.Error.Details) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(op.Error.Details))
	out := make([]string, 0, len(op.Error.Details))
	for _, d := range op.Error.Details {
		reason := strings.ToUpper(strings.TrimSpace(d.Reason))
		if reason == "" {
			continue
		}
		if _, dup := seen[reason]; dup {
			continue
		}
		seen[reason] = struct{}{}
		out = append(out, reason)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// hasValidError 判断后台操作是否携带有效的非空错误（Code 非零、Message 非空白或 Details 含有效原因码），
// 防止空封套 error:{} 被当作明确失败放行闭合线索或跳过补删核验。
func (op publicOperation) hasValidError() bool {
	return op.Error != nil && (op.Error.Code != 0 || strings.TrimSpace(op.Error.Message) != "" || len(op.extractErrorReasons()) > 0)
}

// operationError 构造包含脱敏消息与去重原因码的后台操作错误。
func (op publicOperation) operationError() *RuntimeOperationError {
	if op.Error == nil {
		return nil
	}
	return &RuntimeOperationError{
		Code:    op.Error.Code,
		Message: RedactSecrets(op.Error.Message),
		Reasons: op.extractErrorReasons(),
	}
}

var publicResourceSegment = regexp.MustCompile(`^[[:alnum:]_][[:alnum:]_.-]*$`)

// publicOpPollInterval 控制公开异步接口轮询后台操作的间隔（生产默认 1 秒，测试可覆写缩短）。
var publicOpPollInterval = time.Second

// ErrRuntimeCleanupUnconfirmed stops additional allocations until the exact
// previous runtime has been checked with the public API.
var ErrRuntimeCleanupUnconfirmed = errors.New("本次云端运行时的分配或释放结果尚未确认")

func (c *Client) publicRequest(ctx context.Context, method, path string, query url.Values, token string, payload, destination any) error {
	return c.publicRequestWithReceipt(ctx, method, path, query, token, payload, destination, nil)
}

func (c *Client) publicRequestWithReceipt(ctx context.Context, method, path string, query url.Values, token string, payload, destination any, receipt *AllocationReceipt) error {
	if strings.TrimSpace(token) == "" {
		return ErrAuth
	}
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	endpoint := c.baseURL + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if c.quotaProject != "" {
		req.Header.Set(HeaderGoogleUserProject, c.quotaProject)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := receipt.send(c.httpClient, req)
	if err != nil {
		return wrapSanitizedNetErr(ctx, fmt.Sprintf("Colab REST %s %s", method, path), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || resp.StatusCode == http.StatusPartialContent {
		var response struct {
			Error *struct {
				Code            int
				Status, Message string
				Details         []struct {
					Reason string `json:"reason"`
					Domain string `json:"domain"`
				} `json:"details"`
			}
		}
		// 非 2xx 时先读取完整原始正文，确认包含非空谷歌标准 {"error":{...}} 封套后再标记 HTTPComplete，
		// 避免代理/网关 HTML、空对象 {} 或非标 JSON 误标为完整业务拒绝。
		var nilReceipt *AllocationReceipt
		raw, readErr := nilReceipt.readReply(resp, 64<<10)
		if readErr != nil {
			return wrapSanitizedReadErr(ctx, fmt.Sprintf("读取 Colab REST %s 错误响应", path), readErr)
		}
		decodeErr := json.Unmarshal(raw, &response)
		structured := decodeErr == nil && response.Error != nil &&
			(response.Error.Code != 0 || strings.TrimSpace(response.Error.Status) != "" || strings.TrimSpace(response.Error.Message) != "")
		errText := ""
		if response.Error != nil {
			errText = strings.TrimSpace(response.Error.Status + " " + response.Error.Message)
		}
		if !structured || errText == "" {
			errText = string(raw)
		}
		apiErr := classifyTunnelHTTPError(method, path, resp.StatusCode, errText)
		if structured {
			apiErr.rawMessage = errText
			if receipt != nil {
				receipt.HTTPComplete = true
			}
			for _, d := range response.Error.Details {
				if reason := strings.ToUpper(strings.TrimSpace(d.Reason)); reason != "" {
					apiErr.publicErrorReasons = append(apiErr.publicErrorReasons, reason)
				}
			}
			status := strings.TrimSpace(response.Error.Status)
			code := response.Error.Code
			if resp.StatusCode == http.StatusNotFound {
				apiErr.publicNotFound = (status == "NOT_FOUND" && (code == 0 || code == http.StatusNotFound)) ||
					(status == "" && code == http.StatusNotFound)
			}
			if resp.StatusCode == http.StatusServiceUnavailable {
				apiErr.publicUnavailable = (status == "UNAVAILABLE" && (code == 0 || code == http.StatusServiceUnavailable)) ||
					(status == "" && code == http.StatusServiceUnavailable)
			}
			return apiErr
		}
		apiErr.unstructuredBody = true
		if receipt != nil {
			receipt.HTTPComplete = false
			return errors.Join(apiErr, ErrInvalidAllocationReply)
		}
		return apiErr
	}
	if destination == nil {
		// 即使不反序列化响应体（如 DELETE），也须完整读至 EOF 确认传输未中途断流并允许连接复用。
		if _, err := receipt.readReply(resp, 64<<10); err != nil {
			return wrapSanitizedReadErr(ctx, fmt.Sprintf("读取 Colab REST %s 响应", path), err)
		}
		return nil
	}
	// 读到完整 JSON 仍可能在响应结束前断流。只有完整接收后才能判作业务响应异常。
	const maxBody = 4 << 20
	raw, err := receipt.readReply(resp, maxBody)
	if err != nil {
		return wrapSanitizedReadErr(ctx, fmt.Sprintf("读取 Colab REST %s 响应", path), err)
	}
	if err := json.Unmarshal(raw, destination); err != nil {
		return fmt.Errorf("%w：Colab REST %s 响应无效: %w", ErrInvalidAllocationReply, path, err)
	}
	return nil
}

func (r publicRuntime) assignment() (ListedAssignment, error) {
	id, ok := strings.CutPrefix(r.Name, "runtimes/")
	if !ok || !publicResourceSegment.MatchString(id) || r.Spec.Variant == "" {
		return ListedAssignment{}, errors.New("Colab REST 返回无效运行时标识或规格")
	}
	proxy := RuntimeProxyInfo{URL: r.Connection.URL, Token: r.Connection.Token}
	if r.Connection.Expires.IsZero() {
		// 公开接口缺失绝对过期时间时禁止落回旧网页 3600 秒兜底，明确标记为已失效。
		proxy.TokenExpiresInSeconds = -1
	} else {
		proxy.ExpireAt = r.Connection.Expires.UTC()
		remaining := time.Until(r.Connection.Expires)
		sec := int(remaining.Seconds())
		if remaining <= 0 && sec >= 0 {
			sec = -1
		}
		proxy.TokenExpiresInSeconds = sec
	}
	accelerator := r.Spec.Accelerator
	switch r.Spec.Variant {
	case "VARIANT_CPU":
		accelerator = "CPU"
	case "VARIANT_GPU", "VARIANT_TPU":
		if accelerator == "" {
			return ListedAssignment{}, errors.New("Colab REST 的加速运行时缺少型号")
		}
	default:
		return ListedAssignment{}, errors.New("Colab REST 返回不支持的运行时规格")
	}
	return ListedAssignment{
		Endpoint:         id,
		PublicRuntimeID:  id,
		AllocChannel:     AllocChannelAsyncV1Beta,
		Accelerator:      accelerator,
		RuntimeProxyInfo: proxy,
	}, nil
}

// assignmentWithRuntimeID 在兼容 publicRuntime.assignment() 全部字段校验的前提下，
// 当连接信息中携带真实隧道端点（如 gpu-g4-s-...）时将其作为 Endpoint 返回，同时保留 PublicRuntimeID 供删除与复查兜底；
// 若未返回 connectionInfo.endpoint，则自然回退使用运行时标识 id。
func (r publicRuntime) assignmentWithRuntimeID() (ListedAssignment, error) {
	item, err := r.assignment()
	if err != nil {
		return ListedAssignment{}, err
	}
	if connEP := strings.TrimSpace(r.Connection.Endpoint); connEP != "" {
		item.Endpoint = connEP
	}
	return item, nil
}

// PublicHardwareSpec 将公开接口或命令行清单中的加速器名解析为权威硬件规格；
// 统一经由 LookupGPUSpec 归一化大小写、首尾空白、CPU 别名与张量处理器（V5E1/V6E1/TPU 等），
// 未知新型加速卡绝不静默回退为收费 T4。
func (a ListedAssignment) PublicHardwareSpec() GPUSpec {
	if known, ok := LookupGPUSpec(a.Accelerator); ok {
		return known
	}
	trimmed := strings.TrimSpace(a.Accelerator)
	return GPUSpec{Label: trimmed, Accelerator: trimmed}
}

func (c *Client) publicList(ctx context.Context, token string) ([]ListedAssignment, error) {
	type publicListBody struct {
		Runtimes json.RawMessage `json:"runtimes"`
	}
	var list *publicListBody
	if err := c.publicRequest(ctx, http.MethodGet, "/v1beta/runtimes", nil, token, nil, &list); err != nil {
		return nil, err
	}
	if list == nil {
		return nil, fmt.Errorf("%w：Colab REST 运行时清单响应为空（null）", ErrInvalidAllocationReply)
	}
	rawRuntimes := bytes.TrimSpace(list.Runtimes)
	if len(rawRuntimes) == 0 {
		return []ListedAssignment{}, nil
	}
	if bytes.Equal(rawRuntimes, []byte("null")) {
		return nil, fmt.Errorf("%w：Colab REST 运行时清单字段 runtimes 为 null", ErrInvalidAllocationReply)
	}
	var items []*publicRuntime
	if err := json.Unmarshal(rawRuntimes, &items); err != nil {
		return nil, fmt.Errorf("%w：Colab REST 运行时清单格式无效: %w", ErrInvalidAllocationReply, err)
	}
	out := make([]ListedAssignment, 0, len(items))
	for _, runtime := range items {
		if runtime == nil {
			return nil, fmt.Errorf("%w：Colab REST 运行时清单包含空项", ErrInvalidAllocationReply)
		}
		assignment, err := runtime.assignment()
		if err != nil {
			return nil, err
		}
		out = append(out, assignment)
	}
	return out, nil
}

func (c *Client) publicDelete(ctx context.Context, token, id string) error {
	if !publicResourceSegment.MatchString(id) {
		return errors.New("无效的 Colab REST 运行时标识")
	}
	return c.publicRequest(ctx, http.MethodDelete, "/v1beta/runtimes/"+id, url.Values{"allowMissing": {"true"}}, token, nil, nil)
}

// GetAssignment refreshes a single website runtime's connection information.
// Legacy credentials retain their original assignments-list lookup.
func (c *Client) GetAssignment(ctx context.Context, token, id string) (*ListedAssignment, error) {
	if c.publicV1Beta {
		if !publicResourceSegment.MatchString(id) {
			return nil, errors.New("无效的 Colab REST 运行时标识")
		}
		var runtime publicRuntime
		if err := c.publicRequest(ctx, http.MethodGet, "/v1beta/runtimes/"+id, nil, token, nil, &runtime); err != nil {
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.publicNotFound {
				return nil, nil
			}
			return nil, err
		}
		item, err := runtime.assignment()
		if err != nil {
			return nil, err
		}
		if item.Endpoint != id {
			return nil, errors.New("Colab 查询运行时标识不匹配")
		}
		return &item, nil
	}
	list, err := c.ListAssignments(ctx, token)
	if err != nil {
		return nil, err
	}
	for _, item := range list {
		if strings.EqualFold(strings.TrimSpace(item.Endpoint), strings.TrimSpace(id)) {
			return &item, nil
		}
	}
	return nil, nil
}

func (c *Client) UsesPublicAPI() bool { return c.publicV1Beta }

// RuntimeOperationError 保留后台操作的 RPC 状态码与错误明细原因码，与创建请求的 HTTP 响应分开记录。
type RuntimeOperationError struct {
	Code    int
	Message string
	Reasons []string
}

// HasReason 不区分大小写判断后台操作错误明细中是否包含指定原因码（如 NO_RUNTIMES）。
func (e *RuntimeOperationError) HasReason(reason string) bool {
	if e == nil {
		return false
	}
	want := strings.ToUpper(strings.TrimSpace(reason))
	if want == "" {
		return false
	}
	for _, r := range e.Reasons {
		if strings.ToUpper(strings.TrimSpace(r)) == want {
			return true
		}
	}
	return false
}

// isPublicTooManyAssignmentsMsg 判断谷歌后台操作 FAILED_PRECONDITION（RPC 9）是否明确指向活跃实例数量上限。
func isPublicTooManyAssignmentsMsg(msg string) bool {
	lower := strings.ToLower(strings.TrimSpace(msg))
	if lower == "" {
		return false
	}
	for _, needle := range []string{
		"too many",
		"maximum number of",
		"maximum runtime",
		"maximum assignment",
		"active runtime",
		"active assignment",
		"assignment limit",
		"runtime limit",
		"concurrent runtime",
		"max runtime",
		"max assignment",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func (e *RuntimeOperationError) isRateLimit() bool {
	if e == nil || e.HasReason("NO_RUNTIMES") {
		return false
	}
	if e.HasReason("RATE_LIMIT_EXCEEDED") || e.HasReason("USER_RATE_LIMIT_EXCEEDED") {
		return true
	}
	if e.Code != 8 {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(e.Message))
	for _, needle := range []string{
		"create_runtime_requests",
		"rate_limit_exceeded",
		"user_rate_limit_exceeded",
		"rate limit",
		"too many requests",
		"requests per minute",
		"per minute per user",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return strings.Contains(lower, "quota exceeded for quota metric") &&
		(strings.Contains(lower, "per minute") || strings.Contains(lower, "rate") || strings.Contains(lower, "requests"))
}

func (e *RuntimeOperationError) isNoCapacity() bool {
	if e == nil {
		return false
	}
	if e.isRateLimit() {
		return false
	}
	if e.Code == 8 || e.Code == 14 || e.HasReason("NO_RUNTIMES") {
		return true
	}
	return e.Code == 9 && strings.Contains(strings.ToLower(e.Message), "generic::resource_exhausted")
}

// 后台操作明确返回 RESOURCE_EXHAUSTED(8)（非速率限流）、UNAVAILABLE(14)、NO_RUNTIMES 或 RPC 9 且正文含 generic::resource_exhausted
// 时映射为无库存（ErrNoCapacity）；速率限流映射为 ErrRateLimit；命中无库存特征时绝不判为并发上限（ErrTooManyAssignments）；
// 仅在 RPC 9 且消息明确提示活跃实例数量上限时映射为 ErrTooManyAssignments。
func (e *RuntimeOperationError) Is(target error) bool {
	if e == nil {
		return false
	}
	if target == ErrRateLimit {
		return e.isRateLimit()
	}
	if target == ErrNoCapacity {
		return e.isNoCapacity()
	}
	if target == ErrTooManyAssignments {
		if e.isNoCapacity() || e.isRateLimit() {
			return false
		}
		return e.Code == 9 && isPublicTooManyAssignmentsMsg(e.Message)
	}
	return false
}

func (e *RuntimeOperationError) Error() string {
	return fmt.Sprintf("Colab 创建失败 (Google RPC %d): %s", e.Code, e.Message)
}

func publicRuntimeSpecFor(accelerator string, highMem bool) publicRuntimeSpec {
	accel := ToAccelerator(accelerator)
	spec := publicRuntimeSpec{
		Variant:     "VARIANT_GPU",
		Accelerator: accel,
		Shape:       "SHAPE_STANDARD",
	}
	switch accel {
	case "NONE", "":
		spec.Variant = "VARIANT_CPU"
		spec.Accelerator = ""
	case "V5E1", "V6E1":
		spec.Variant = "VARIANT_TPU"
	}
	if highMem && SupportsHighMem(accel) {
		spec.Shape = "SHAPE_HIGHMEM"
	}
	return spec
}

func (c *Client) publicAssign(ctx context.Context, token string, options AssignOptions) (result *AssignResult, retErr error) {
	spec := publicRuntimeSpecFor(options.Accelerator, options.HighMem)
	var catalog struct {
		Specs []struct {
			Key      publicRuntimeSpec
			Eligible bool
		} `json:"runtimeSpecs"`
	}
	if err := c.publicRequest(ctx, http.MethodGet, "/v1beta/runtimespecs", nil, token, nil, &catalog); err != nil {
		return nil, err
	}
	eligible := false
	for _, entry := range catalog.Specs {
		if entry.Key == spec && entry.Eligible {
			eligible = true
			break
		}
	}
	if !eligible {
		return nil, fmt.Errorf("%w: %s", ErrAcceleratorRejected, spec.Accelerator)
	}
	id := "nexus-" + uuid.NewString()
	if err := options.Receipt.recordPublicCreateIntent(id, true); err != nil {
		return nil, err
	}
	// No POST until both the DB intent and the review claim are durable.
	safeNoCreate := true
	defer func() {
		if safeNoCreate {
			if closeErr := options.Receipt.recordPublicCreateIntent(id, false); closeErr != nil {
				result = nil
				retErr = errors.Join(retErr, closeErr)
			}
		}
	}()
	query := url.Values{"runtimeId": {id}, "requestId": {uuid.NewString()}}
	if err := options.Receipt.record(id, ""); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var op publicOperation
	// 与旧网页接口一致：创建一经发出就要收完回执拿到后台操作名，停止任务或首胜取消不能中断在途请求。
	timeout := c.httpClient.Timeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	postCtx, cancelPost := allocationReceiptContext(ctx, timeout)
	safeNoCreate = false
	postErr := c.publicRequestWithReceipt(postCtx, http.MethodPost, "/v1beta/runtimes", query, token, map[string]any{"runtimeSpec": spec}, &op, options.Receipt)
	cancelPost()
	if err := postErr; err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && !apiErr.unstructuredBody && !errors.Is(err, ErrInvalidAllocationReply) &&
			((apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 && apiErr.StatusCode != http.StatusRequestTimeout) ||
				(options.Receipt.canReview() && apiErr.publicUnavailable && errors.Is(err, ErrNoCapacity))) {
			safeNoCreate = true
			return nil, err
		}
		if options.Receipt.canReview() {
			return nil, errors.Join(err, ErrRuntimeCleanupUnconfirmed)
		}
		cleanupErr := c.abandonPublicCreate(token, id, op, err)
		safeNoCreate = !errors.Is(cleanupErr, ErrRuntimeCleanupUnconfirmed)
		return nil, cleanupErr
	}
	// 只要非明确失败的回执且携带后台操作名（含同步 done=true 完成路径），均须落盘操作名，
	// 防止紧随其后的取消、最终一致性 404 或连接属性不全转入复核时缺失 claim.Operation 而跳过 PublicOperationPending 防护。
	if op.Name != "" && !(op.Done && op.hasValidError()) && options.Receipt.canReview() {
		if !validPublicOperation(op.Name) {
			return nil, ErrRuntimeCleanupUnconfirmed
		}
		if err := options.Receipt.record(id, op.Name); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil && !(op.Done && op.hasValidError()) {
		// 回执已收完但任务已停止：不限轮带着操作名交给复核，有限轮等操作落定后删除并确认。
		if options.Receipt.canReview() {
			return nil, errors.Join(err, ErrRuntimeCleanupUnconfirmed)
		}
		cleanupErr := c.abandonPublicCreate(token, id, op, err)
		safeNoCreate = !errors.Is(cleanupErr, ErrRuntimeCleanupUnconfirmed)
		return nil, cleanupErr
	}
	op, err := c.waitPublicOperation(ctx, token, op)
	if err != nil {
		if options.Receipt.canReview() {
			return nil, errors.Join(err, ErrRuntimeCleanupUnconfirmed)
		}
		cleanupErr := c.abandonPublicCreate(token, id, op, err)
		safeNoCreate = !errors.Is(cleanupErr, ErrRuntimeCleanupUnconfirmed)
		return nil, cleanupErr
	}
	if op.Error != nil {
		if !op.hasValidError() {
			if options.Receipt.canReview() {
				return nil, errors.Join(ErrInvalidAllocationReply, ErrRuntimeCleanupUnconfirmed)
			}
			cleanupErr := c.abandonPublicCreate(token, id, op, ErrInvalidAllocationReply)
			safeNoCreate = !errors.Is(cleanupErr, ErrRuntimeCleanupUnconfirmed)
			return nil, cleanupErr
		}
		safeNoCreate = true
		return nil, op.operationError()
	}
	var runtime publicRuntime
	if err := c.publicRequest(ctx, http.MethodGet, "/v1beta/runtimes/"+id, nil, token, nil, &runtime); err != nil {
		if options.Receipt.canReview() {
			return nil, errors.Join(err, ErrRuntimeCleanupUnconfirmed)
		}
		cleanupErr := c.abandonPublicCreate(token, id, op, err)
		safeNoCreate = !errors.Is(cleanupErr, ErrRuntimeCleanupUnconfirmed)
		return nil, cleanupErr
	}
	assignment, err := runtime.assignment()
	if err != nil || assignment.Endpoint != id || assignment.Accelerator != spec.Accelerator || assignment.RuntimeProxyInfo.URL == "" || assignment.RuntimeProxyInfo.Token == "" || assignment.RuntimeProxyInfo.TokenExpiresInSeconds <= 0 {
		if options.Receipt.canReview() {
			return nil, ErrRuntimeCleanupUnconfirmed
		}
		cleanupErr := c.abandonPublicCreate(token, id, op, errors.New("Colab 新运行时的标识、加速器或连接信息与请求不符"))
		safeNoCreate = !errors.Is(cleanupErr, ErrRuntimeCleanupUnconfirmed)
		return nil, cleanupErr
	}
	return &AssignResult{
		Endpoint:         id,
		PublicRuntimeID:  id,
		AllocChannel:     AllocChannelAsyncV1Beta,
		NotebookHash:     options.NotebookHash,
		Accelerator:      assignment.Accelerator,
		RuntimeProxyInfo: assignment.RuntimeProxyInfo,
	}, nil
}

func (c *Client) waitPublicOperation(ctx context.Context, token string, op publicOperation) (publicOperation, error) {
	if op.Done {
		return op, nil
	}
	if !validPublicOperation(op.Name) {
		return op, errors.New("Colab 返回无效的后台操作标识")
	}
	path := "/v1/" + op.Name
	for !op.Done {
		var next publicOperation
		if err := c.publicRequest(ctx, http.MethodGet, path, nil, token, nil, &next); err != nil {
			return op, err
		}
		if next.Name != op.Name {
			return op, errors.New("Colab 后台操作标识不匹配")
		}
		op = next
		if op.Done {
			break
		}
		interval := publicOpPollInterval
		if interval <= 0 {
			interval = 10 * time.Millisecond
		}
		wait := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			wait.Stop()
			return op, ctx.Err()
		case <-wait.C:
		}
	}
	return op, nil
}

func structuredNoCapacity(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && !apiErr.unstructuredBody && apiErr.publicUnavailable && !errors.Is(err, ErrInvalidAllocationReply) && errors.Is(err, ErrNoCapacity)
}

// A canceled HTTP client may have already created a billable runtime. Its unique
// user-supplied id lets us remove only this request's runtime after its operation settles.
func (c *Client) abandonPublicCreate(token, id string, op publicOperation, cause error) error {
	cleanup, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if op.Name != "" && !op.Done {
		settled, err := c.waitPublicOperation(cleanup, token, op)
		op = settled
		if err != nil {
			cause = errors.Join(cause, err)
		}
		if settled.Done && settled.hasValidError() {
			return cause
		}
	}
	removeCtx, stop := context.WithTimeout(context.Background(), 15*time.Second)
	defer stop()
	err := c.publicDelete(removeCtx, token, id)
	// 结构化的无库存拒绝没有建立后台操作，同样按运行时 ID 确认不存在，不能直接判为待核对。
	// 超时等含义不明的回复仍保留待核对，后台可能仍在创建。
	if err == nil && (op.Done || op.Name == "" && structuredNoCapacity(cause)) {
		verifyCtx, cancelVerify := context.WithTimeout(context.Background(), 15*time.Second)
		remaining, getErr := c.GetAssignment(verifyCtx, token, id)
		cancelVerify()
		if getErr == nil && remaining == nil {
			return cause
		}
		err = getErr
	}
	return errors.Join(cause, err, fmt.Errorf("%w；请检查 runtimes/%s", ErrRuntimeCleanupUnconfirmed, id))
}
