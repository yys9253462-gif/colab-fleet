package colab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

func (p *CLIProfile) nativeColabClient(dial DialContextFunc, timeout time.Duration) (*Client, func(), error) {
	hc, cleanup, err := p.buildNativeHTTPClient(dial, timeout)
	if err != nil {
		if dial != nil {
			return nil, nil, fmt.Errorf("%w：%s", ErrCLIProxyFailed, RedactSecrets(err.Error()))
		}
		return nil, nil, err
	}
	client, err := NewClient(ClientOptions{
		BaseURL:      nativeColabBaseURL,
		QuotaProject: p.QuotaProject(),
		HTTPClient:   hc,
		Timeout:      timeout,
	})
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return client, cleanup, nil
}

// isNativeHTTP401 判断错误是否为谷歌接口返回的结构化 HTTP 401（访问令牌刚过期可强制刷新重试一次），
// 排除代理/中间网关返回的非结构化 HTML 401，避免无谓刷新 OAuth 令牌。
func isNativeHTTP401(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnauthorized && !apiErr.unstructuredBody
}

// classifyNativeTransportErr 区分上下文取消/超时、业务 API 错误与经代理发生的底层网络断流。
func classifyNativeTransportErr(ctx context.Context, dial DialContextFunc, err error) error {
	var ctxErr error
	if ctx != nil {
		ctxErr = ctx.Err()
	}
	return classifyNativeTransportErrWithCtxErr(ctxErr, dial, err)
}

// classifyNativeTransportErrWithCtxErr 按实际执行该次网络请求的上下文错误（而非可能已被首胜取消的外层上下文）分类传输异常，
// 优先保留已收到的结构化业务/协议/代理错误，防止首胜取消并发竞态洗白 502/504/503/429/412/401、超时与代理断流。
func classifyNativeTransportErrWithCtxErr(ctxErr error, dial DialContextFunc, err error) error {
	if err == nil {
		return nil
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) ||
		errors.Is(err, ErrAuth) ||
		errors.Is(err, ErrRateLimit) ||
		errors.Is(err, ErrTooManyAssignments) ||
		errors.Is(err, ErrNoCapacity) ||
		errors.Is(err, ErrAcceleratorRejected) ||
		errors.Is(err, ErrGeoRestricted) ||
		errors.Is(err, ErrBillingRestricted) ||
		errors.Is(err, ErrCLIProxyFailed) ||
		errors.Is(err, errCLIReply) ||
		errors.Is(err, errCLISessionReply) {
		return err
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		if ctxErr == nil && dial != nil {
			return fmt.Errorf("%w：经代理请求超时", ErrCLIProxyFailed)
		}
		return context.DeadlineExceeded
	}
	if errors.Is(ctxErr, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	if dial != nil {
		return fmt.Errorf("%w：%s", ErrCLIProxyFailed, RedactSecrets(err.Error()))
	}
	return err
}

// nativeWhoAmI 通过 POST 表单调用谷歌 tokeninfo 接口核验邮箱与必需权限范围，
// 令牌置于表单正文中绝不进 URL 查询串；遇 400/401 自动强制刷新令牌重试一次。
func (p *CLIProfile) nativeWhoAmI(ctx context.Context, dial DialContextFunc) (CLIIdentity, error) {
	hc, cleanup, err := p.buildNativeHTTPClient(dial, 20*time.Second)
	if err != nil {
		if dial != nil {
			return CLIIdentity{}, fmt.Errorf("%w：%s", ErrCLIProxyFailed, RedactSecrets(err.Error()))
		}
		return CLIIdentity{}, err
	}
	defer cleanup()

	token, err := p.nativeAccessToken(ctx, dial, false)
	if err != nil {
		return CLIIdentity{}, err
	}
	id, needRefresh, err := nativeWhoAmIWithToken(ctx, hc, token)
	if err == nil {
		return id, nil
	}
	if needRefresh {
		token, refreshErr := p.nativeAccessToken(ctx, dial, true)
		if refreshErr != nil {
			return CLIIdentity{}, refreshErr
		}
		id, _, err = nativeWhoAmIWithToken(ctx, hc, token)
		if err == nil {
			return id, nil
		}
	}
	return CLIIdentity{}, classifyNativeTransportErr(ctx, dial, err)
}

func nativeWhoAmIWithToken(ctx context.Context, hc *http.Client, accessToken string) (CLIIdentity, bool, error) {
	form := url.Values{}
	form.Set("access_token", strings.TrimSpace(accessToken))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, nativeTokenInfoURL, strings.NewReader(form.Encode()))
	if err != nil {
		return CLIIdentity{}, false, fmt.Errorf("构造令牌核验请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := hc.Do(req)
	if err != nil {
		return CLIIdentity{}, false, wrapSanitizedNetErr(ctx, "核验官方命令行令牌", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return CLIIdentity{}, false, wrapSanitizedReadErr(ctx, "读取官方命令行令牌核验响应", err)
	}
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized {
		return CLIIdentity{}, true, ErrAuth
	}
	if resp.StatusCode == http.StatusForbidden {
		return CLIIdentity{}, false, ErrAuth
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return CLIIdentity{}, false, ErrRateLimit
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return CLIIdentity{}, false, &APIError{
			StatusCode: resp.StatusCode,
			Method:     http.MethodPost,
			Endpoint:   "/tokeninfo",
			Message:    fmt.Sprintf("令牌核验接口返回 HTTP %d", resp.StatusCode),
		}
	}

	var parsed struct {
		Email string `json:"email"`
		Scope string `json:"scope"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return CLIIdentity{}, false, errCLIReply
	}
	email := strings.TrimSpace(parsed.Email)
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email {
		return CLIIdentity{}, false, errCLIReply
	}
	scopes := strings.Fields(parsed.Scope)
	if !slices.Contains(scopes, GoogleColabScope) || !slices.Contains(scopes, "https://www.googleapis.com/auth/userinfo.email") {
		return CLIIdentity{}, false, ErrAuth
	}
	return CLIIdentity{Email: email, Scopes: scopes}, false, nil
}

// nativeUsage 原生查询 /tun/m/ccu-info（自动携带 Hardware 权限列表，遇 401 自动刷新重试一次）。
func (p *CLIProfile) nativeUsage(ctx context.Context, dial DialContextFunc) (*CCUInfo, error) {
	timeout := time.Duration(cliRequestTimeoutSeconds()) * time.Second
	if until, ok := ctx.Deadline(); ok {
		if rem := time.Until(until); rem > 0 && rem < timeout {
			timeout = rem
		}
	}
	client, cleanup, err := p.nativeColabClient(dial, timeout)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	token, err := p.nativeAccessToken(ctx, dial, false)
	if err != nil {
		return nil, err
	}
	info, err := client.GetCCUInfo(ctx, token)
	if err != nil && isNativeHTTP401(err) {
		token, refreshErr := p.nativeAccessToken(ctx, dial, true)
		if refreshErr != nil {
			return nil, refreshErr
		}
		info, err = client.GetCCUInfo(ctx, token)
	}
	if err != nil {
		return nil, classifyNativeTransportErr(ctx, dial, err)
	}
	return info, nil
}

// nativeSessions 原生查询 /tun/m/assignments 并结合本地 sessions.json 映射会话名称（只读不剪枝）。
func (p *CLIProfile) nativeSessions(ctx context.Context, dial DialContextFunc) ([]CLIListedSession, error) {
	timeout := time.Duration(cliRequestTimeoutSeconds()) * time.Second
	if until, ok := ctx.Deadline(); ok {
		if rem := time.Until(until); rem > 0 && rem < timeout {
			timeout = rem
		}
	}
	client, cleanup, err := p.nativeColabClient(dial, timeout)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	token, err := p.nativeAccessToken(ctx, dial, false)
	if err != nil {
		return nil, err
	}
	assignments, err := client.ListAssignments(ctx, token)
	if err != nil && isNativeHTTP401(err) {
		token, refreshErr := p.nativeAccessToken(ctx, dial, true)
		if refreshErr != nil {
			return nil, refreshErr
		}
		assignments, err = client.ListAssignments(ctx, token)
	}
	if err != nil {
		return nil, classifyNativeTransportErr(ctx, dial, err)
	}
	return p.mapAssignmentsToCLISessions(assignments)
}

func (p *CLIProfile) mapAssignmentsToCLISessions(assignments []ListedAssignment) ([]CLIListedSession, error) {
	local, err := p.localSessionIndex()
	if err != nil {
		return nil, err
	}
	return mapAssignmentsWithLocalIndex(assignments, local)
}

func mapAssignmentsWithLocalIndex(assignments []ListedAssignment, local map[string]CLIListedSession) ([]CLIListedSession, error) {
	byEndpoint := make(map[string]string, len(local))
	dupEndpoint := make(map[string]bool)
	for name, row := range local {
		ep := strings.TrimSpace(row.Endpoint)
		if name == "" || ep == "" {
			continue
		}
		if prev, exists := byEndpoint[ep]; exists && prev != name {
			dupEndpoint[ep] = true
			continue
		}
		byEndpoint[ep] = name
	}

	rows := make([]CLIListedSession, 0, len(assignments))
	seenEP := make(map[string]bool, len(assignments))
	for _, a := range assignments {
		ep := strings.TrimSpace(a.Endpoint)
		if ep == "" || seenEP[ep] {
			return nil, errCLISessionReply
		}
		seenEP[ep] = true
		name := ""
		if !dupEndpoint[ep] {
			name = byEndpoint[ep]
		}
		rows = append(rows, CLIListedSession{
			Name:        name,
			Endpoint:    ep,
			Accelerator: strings.TrimSpace(a.Accelerator),
		})
	}
	return rows, nil
}

// nativeTryInventory 在已持有 .nexus-operation.lock 时，通过共享 HTTP/2 连接池并行执行
// tokeninfo（身份）、assignments（云端实例清单）与 ccu-info（官方计费与用量）三次只读查询，
// 将原本 3 次串行 Python 冷启（~7.5s）压缩至单次往返（~0.2-0.3s），同时严格保持所有冲突与预检语义不变。
func (p *CLIProfile) nativeTryInventory(ctx context.Context, email string, review bool) ([]CLIListedSession, map[string]CLIListedSession, *CCUInfo, error) {
	token, err := p.nativeAccessToken(ctx, nil, false)
	if err != nil {
		return nil, nil, nil, err
	}
	hc, cleanup, err := p.buildNativeHTTPClient(nil, 25*time.Second)
	if err != nil {
		return nil, nil, nil, err
	}
	defer cleanup()

	client, err := NewClient(ClientOptions{
		BaseURL:      nativeColabBaseURL,
		QuotaProject: p.QuotaProject(),
		HTTPClient:   hc,
		Timeout:      25 * time.Second,
	})
	if err != nil {
		return nil, nil, nil, err
	}

	if review {
		if _, err = p.localSessionIndex(); err != nil {
			return nil, nil, nil, err
		}
	}

	runBundle := func(tok string) (CLIIdentity, bool, error, []ListedAssignment, error, *CCUInfo, error) {
		var (
			id          CLIIdentity
			idRefresh   bool
			idErr       error
			assignments []ListedAssignment
			listErr     error
			info        *CCUInfo
			usageErr    error
			wg          sync.WaitGroup
		)
		wg.Add(3)
		go func() {
			defer wg.Done()
			idCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			id, idRefresh, idErr = nativeWhoAmIWithToken(idCtx, hc, tok)
		}()
		go func() {
			defer wg.Done()
			assignments, listErr = client.ListAssignments(ctx, tok)
		}()
		go func() {
			defer wg.Done()
			usageCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			info, usageErr = client.GetCCUInfo(usageCtx, tok)
		}()
		wg.Wait()
		return id, idRefresh, idErr, assignments, listErr, info, usageErr
	}

	id, idRefresh, idErr, assignments, listErr, info, usageErr := runBundle(token)
	if idRefresh || isNativeHTTP401(listErr) || isNativeHTTP401(usageErr) {
		refreshedTok, refreshErr := p.nativeAccessToken(ctx, nil, true)
		if refreshErr != nil {
			return nil, nil, nil, refreshErr
		}
		id, _, idErr, assignments, listErr, info, usageErr = runBundle(refreshedTok)
	}

	if idErr != nil {
		return nil, nil, nil, classifyNativeTransportErr(ctx, nil, idErr)
	}
	if !strings.EqualFold(id.Email, email) {
		return nil, nil, nil, ErrCLIIdentityMismatch
	}
	p.SetVerifiedIdentity(id.Email)

	if listErr != nil {
		return nil, nil, nil, classifyNativeTransportErr(ctx, nil, listErr)
	}
	postLocal, postErr := p.localSessionIndex()
	if postErr != nil {
		return nil, nil, nil, postErr
	}
	sessions, mapErr := mapAssignmentsWithLocalIndex(assignments, postLocal)
	if mapErr != nil {
		return nil, nil, nil, mapErr
	}

	// 必须先拿用量并核对一致性，再决定能否剪除超 10 分钟死别名，防止云端清单瞬时漏项时误删活卡。
	var normUsageErr error
	if usageErr != nil {
		normUsageErr = classifyNativeTransportErr(ctx, nil, usageErr)
	}
	// 仅在 review==true（抢卡前/复核盘点）执行本地别名一致性校验与过期剪枝；
	// review==false（游离卡只读扫描）必须保留已查回的云端活跃清单 sessions，严禁因 ccu-info 抖动丢弃游离卡，
	// 也严禁对本地死别名触发 ErrAllocationPreflight、磁盘改写或公开接口外联。
	if !review {
		if normUsageErr != nil {
			return sessions, postLocal, nil, normUsageErr
		}
		return sessions, postLocal, info, nil
	}
	pruned, aliasErr := p.checkLocalAliasesWithUsage(ctx, postLocal, sessions, info, normUsageErr)
	if aliasErr != nil && !errors.Is(aliasErr, ErrAllocationPreflight) {
		return nil, nil, nil, aliasErr
	}
	if pruned {
		if refreshed, rErr := p.localSessionIndex(); rErr == nil {
			postLocal = refreshed
		}
	}
	if normUsageErr != nil {
		if !errors.Is(normUsageErr, ErrAuth) && !errors.Is(normUsageErr, ErrBillingRestricted) {
			return nil, nil, nil, errors.Join(ErrAllocationPreflight, ErrCLIUsageRead, normUsageErr)
		}
		return nil, nil, nil, normUsageErr
	}
	if aliasErr != nil {
		return sessions, postLocal, info, aliasErr
	}
	return sessions, postLocal, info, nil
}

// nativeUsageWithEntitlementsLocked 替代 cli_entitlements.py 子进程，直接经原生 HTTP/2 读取余额、燃速与硬件资格；
// 若调用方要求订阅探测且剩余时间充足（>= 6 秒），沿用 Client.GetCCUInfo 内置的订阅探测逻辑。
func (p *CLIProfile) nativeUsageWithEntitlementsLocked(ctx context.Context) (*CCUInfo, error) {
	probe := subscriptionRequested(ctx)
	reqCtx := ctx
	if probe {
		if until, ok := ctx.Deadline(); ok && time.Until(until) < 6*time.Second {
			// 时间紧张时仅查用量不追加订阅探测。
			reqCtx = context.WithValue(ctx, subscriptionProbeKey{}, false)
		}
	}
	info, err := p.nativeUsage(reqCtx, nil)
	if err != nil {
		return nil, err
	}
	if probe && info != nil && info.SubscriptionStatus == "" {
		info.SubscriptionStatus = "unavailable"
	}
	return info, nil
}

// DeletePublicRuntime 使用当前账号的访问令牌与配额项目请求头，在账号操作锁内调用谷歌公开接口
// DELETE /v1beta/runtimes/{runtimeID}?allowMissing=true 执行释放兜底。
func (p *CLIProfile) DeletePublicRuntime(ctx context.Context, runtimeID string) error {
	return p.DeletePublicRuntimeWithEndpoint(ctx, runtimeID, "")
}

// DeletePublicRuntimeWithEndpoint 在 .nexus-operation.lock 账号锁内调用公开接口删除指定运行时，
// 并同步按 runtimeID 与真实隧道端点 endpoint 清理本地 sessions.json，彻底消除按隧道端点漏释或残留别名问题。
func (p *CLIProfile) DeletePublicRuntimeWithEndpoint(ctx context.Context, runtimeID, endpoint string) error {
	if p == nil {
		return errors.New("未初始化命令行环境")
	}
	cleanID := strings.TrimSpace(runtimeID)
	if !publicResourceSegment.MatchString(cleanID) {
		return errors.New("无效的公开接口运行时标识")
	}
	cleanEP := strings.TrimSpace(endpoint)

	unlock, err := p.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	hc, cleanup, err := p.buildNativeHTTPClient(nil, 20*time.Second)
	if err != nil {
		return err
	}
	defer cleanup()

	pubClient, err := NewClient(ClientOptions{
		PublicV1Beta: true,
		BaseURL:      gcpColabPublicBaseURL,
		QuotaProject: p.QuotaProject(),
		HTTPClient:   hc,
		Timeout:      20 * time.Second,
	})
	if err != nil {
		return err
	}
	token, err := p.nativeAccessToken(ctx, nil, false)
	if err != nil {
		return err
	}
	err = pubClient.Unassign(ctx, token, cleanID)
	if err != nil && isNativeHTTP401(err) {
		refreshed, rErr := p.nativeAccessToken(ctx, nil, true)
		if rErr != nil {
			return rErr
		}
		err = pubClient.Unassign(ctx, refreshed, cleanID)
	}
	alreadyAbsent := false
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.publicNotFound {
			alreadyAbsent = true
		} else {
			return classifyNativeTransportErr(ctx, nil, err)
		}
	}
	// DELETE 返回结构化 404 时已确凿确认云端不存在，可直接清理本地会话；
	// 返回 200 仅表示后台删除受理，绝不在 ConfirmPublicRuntimeAbsent 确认结构化 404 离线前提前销毁 sessions.json。
	if alreadyAbsent {
		p.removeNativeSessionState("", cleanID)
		if cleanEP != "" && cleanEP != cleanID {
			p.removeNativeSessionState("", cleanEP)
		}
		return nil
	}
	if cleanEP != "" && cleanEP != cleanID {
		p.pendingDelMu.Lock()
		if p.pendingDelEndpoints == nil {
			p.pendingDelEndpoints = make(map[string]string)
		}
		p.pendingDelEndpoints[cleanID] = cleanEP
		p.pendingDelMu.Unlock()
	}
	return nil
}

// ConfirmPublicRuntimeAbsent 在账号操作锁内携带配额项目请求头调用 GET /v1beta/runtimes/{runtimeID}，
// 仅在谷歌返回结构化 404（NOT_FOUND）时返回 (true, nil)；实例仍在线返回 (false, nil)；
// 非结构化 404、网关异常或鉴权失败返回 (false, err)，杜绝凭旧清单缺项误判已停机。
func (p *CLIProfile) ConfirmPublicRuntimeAbsent(ctx context.Context, runtimeID string) (bool, error) {
	if p == nil {
		return false, errors.New("未初始化命令行环境")
	}
	cleanID := strings.TrimSpace(runtimeID)
	if !publicResourceSegment.MatchString(cleanID) {
		return false, errors.New("无效的公开接口运行时标识")
	}

	unlock, err := p.lock(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()

	return p.confirmPublicRuntimeAbsentUnlocked(ctx, cleanID)
}

func (p *CLIProfile) confirmPublicRuntimeAbsentUnlocked(ctx context.Context, cleanID string) (bool, error) {
	hc, cleanup, err := p.buildNativeHTTPClient(nil, 20*time.Second)
	if err != nil {
		return false, err
	}
	defer cleanup()

	pubClient, err := NewClient(ClientOptions{
		PublicV1Beta: true,
		BaseURL:      gcpColabPublicBaseURL,
		QuotaProject: p.QuotaProject(),
		HTTPClient:   hc,
		Timeout:      20 * time.Second,
	})
	if err != nil {
		return false, err
	}
	token, err := p.nativeAccessToken(ctx, nil, false)
	if err != nil {
		return false, err
	}
	item, err := pubClient.GetAssignment(ctx, token, cleanID)
	if err != nil && isNativeHTTP401(err) {
		refreshed, rErr := p.nativeAccessToken(ctx, nil, true)
		if rErr != nil {
			return false, rErr
		}
		item, err = pubClient.GetAssignment(ctx, refreshed, cleanID)
	}
	if err != nil {
		return false, classifyNativeTransportErr(ctx, nil, err)
	}
	if item == nil {
		// 公开接口已返回结构化 404 确凿确认离线：此时再清理本地 sessions.json（含关联的真实隧道端点与旁路映射端点）。
		p.removeNativeSessionState("", cleanID)
		p.pendingDelMu.Lock()
		mappedEP := p.pendingDelEndpoints[cleanID]
		delete(p.pendingDelEndpoints, cleanID)
		p.pendingDelMu.Unlock()
		if mappedEP != "" && mappedEP != cleanID {
			p.removeNativeSessionState("", mappedEP)
		}
		for _, ep := range lookupSidecarEndpointsForPublicRuntime(p.home, cleanID) {
			if ep != "" && ep != cleanID && ep != mappedEP {
				p.removeNativeSessionState("", ep)
			}
		}
		return true, nil
	}
	return false, nil
}

// CheckPublicOperation 只读查询公开异步后台创建操作的三态结果（排队中/明确失败/已成功）；
// 当操作已成功且提供非空 runtimeID 时，顺带查询 GET /v1beta/runtimes/{runtimeID} 提取最新连接信息与真实隧道端点
// （若谷歌返回结构化 404 则 assignment 为 nil 且 err 为 nil）。
// 无先验端点集合时仅允许 URL/Token 精确匹配，严禁启用唯一新增弱启发式以防误认领老卡。
func (p *CLIProfile) CheckPublicOperation(ctx context.Context, opName, runtimeID string) (PublicOperationStatus, *ListedAssignment, error) {
	return p.checkPublicOperationWithKnown(ctx, opName, runtimeID, nil, nil)
}

// CheckPublicOperationWithKnown 在 CheckPublicOperation 基础上接受调用方传入的先验端点集合与已认领端点映射：
// 仅当 priorEndpoints != nil 时允许在排除先验与已认领端点后启用同型号唯一新增兜底；
// 当 priorEndpoints == nil 时仅执行 URL/Token 精确匹配（同时排除 claimedEndpoints），杜绝老卡被误认领。
func (p *CLIProfile) CheckPublicOperationWithKnown(
	ctx context.Context,
	opName, runtimeID string,
	priorEndpoints map[string]bool,
	claimedEndpoints map[string]string,
) (PublicOperationStatus, *ListedAssignment, error) {
	return p.checkPublicOperationWithKnown(ctx, opName, runtimeID, priorEndpoints, claimedEndpoints)
}

func (p *CLIProfile) checkPublicOperationWithKnown(
	ctx context.Context,
	opName, runtimeID string,
	priorEndpoints map[string]bool,
	claimedEndpoints map[string]string,
) (PublicOperationStatus, *ListedAssignment, error) {
	if p == nil {
		return PublicOperationStatusPending, nil, errors.New("未初始化命令行环境")
	}
	cleanOp := strings.TrimSpace(opName)
	if !validPublicOperation(cleanOp) {
		return PublicOperationStatusPending, nil, ErrInvalidAllocationReply
	}
	cleanID := strings.TrimSpace(runtimeID)
	if cleanID != "" && !publicResourceSegment.MatchString(cleanID) {
		return PublicOperationStatusPending, nil, ErrInvalidAllocationReply
	}

	hc, cleanup, err := p.buildNativeHTTPClient(nil, 20*time.Second)
	if err != nil {
		return PublicOperationStatusPending, nil, err
	}
	defer cleanup()

	pubClient, err := NewClient(ClientOptions{
		PublicV1Beta: true,
		BaseURL:      gcpColabPublicBaseURL,
		QuotaProject: p.QuotaProject(),
		HTTPClient:   hc,
		Timeout:      20 * time.Second,
	})
	if err != nil {
		return PublicOperationStatusPending, nil, err
	}
	token, err := p.nativeAccessToken(ctx, nil, false)
	if err != nil {
		return PublicOperationStatusPending, nil, err
	}
	state, err := pubClient.PublicOperationState(ctx, token, cleanOp)
	if err != nil && isNativeHTTP401(err) {
		refreshed, rErr := p.nativeAccessToken(ctx, nil, true)
		if rErr != nil {
			return PublicOperationStatusPending, nil, rErr
		}
		token = refreshed
		state, err = pubClient.PublicOperationState(ctx, token, cleanOp)
	}
	if err != nil {
		return PublicOperationStatusPending, nil, classifyNativeTransportErr(ctx, nil, err)
	}
	if state != PublicOperationStatusSucceeded || cleanID == "" {
		return state, nil, nil
	}

	item, getErr := p.readPublicRuntimeWithKnown(ctx, pubClient, token, cleanID, priorEndpoints, claimedEndpoints)
	return PublicOperationStatusSucceeded, item, getErr
}

// ReadPublicRuntimeWithKnown recovers a pre-recorded runtime ID even when
// the create POST response (and operation name) never arrived. It never
// invokes a creation or deletion API; only a structured 404 means absent.
func (p *CLIProfile) ReadPublicRuntimeWithKnown(ctx context.Context, runtimeID string, priorEndpoints map[string]bool, claimedEndpoints map[string]string) (*ListedAssignment, error) {
	if p == nil {
		return nil, errors.New("CLI runtime profile unavailable")
	}
	cleanID := strings.TrimSpace(runtimeID)
	if !publicResourceSegment.MatchString(cleanID) {
		return nil, ErrInvalidAllocationReply
	}
	hc, cleanup, err := p.buildNativeHTTPClient(nil, 20*time.Second)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	pubClient, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: gcpColabPublicBaseURL, QuotaProject: p.QuotaProject(), HTTPClient: hc, Timeout: 20 * time.Second})
	if err != nil {
		return nil, err
	}
	token, err := p.nativeAccessToken(ctx, nil, false)
	if err != nil {
		return nil, err
	}
	return p.readPublicRuntimeWithKnown(ctx, pubClient, token, cleanID, priorEndpoints, claimedEndpoints)
}

func (p *CLIProfile) readPublicRuntimeWithKnown(ctx context.Context, pubClient *Client, token, cleanID string, priorEndpoints map[string]bool, claimedEndpoints map[string]string) (*ListedAssignment, error) {
	var runtime publicRuntime
	getErr := pubClient.publicRequest(ctx, http.MethodGet, "/v1beta/runtimes/"+cleanID, nil, token, nil, &runtime)
	if getErr != nil && isNativeHTTP401(getErr) {
		refreshed, rErr := p.nativeAccessToken(ctx, nil, true)
		if rErr != nil {
			return nil, rErr
		}
		token = refreshed
		getErr = pubClient.publicRequest(ctx, http.MethodGet, "/v1beta/runtimes/"+cleanID, nil, token, nil, &runtime)
	}
	if getErr != nil {
		var apiErr *APIError
		if errors.As(getErr, &apiErr) && apiErr.publicNotFound {
			return nil, nil
		}
		return nil, classifyNativeTransportErr(ctx, nil, getErr)
	}
	item, parseErr := runtime.assignmentWithRuntimeID()
	if parseErr != nil {
		return nil, parseErr
	}
	if item.PublicRuntimeID != cleanID {
		return nil, errors.New("Colab 查询运行时标识不匹配")
	}
	if !cliEndpointValue.MatchString(item.Endpoint) {
		item.Endpoint = cleanID
	}
	if item.Endpoint == cleanID {
		allowUniqueNew := func() bool { return priorEndpoints != nil }
		var isKnown endpointKnownFunc
		if priorEndpoints != nil || claimedEndpoints != nil {
			isKnown = func(ep string) bool {
				return priorEndpoints[ep] || claimedEndpoints[ep] != ""
			}
		}
		item.Endpoint, item.RuntimeProxyInfo = p.resolveTunnelEndpointForPublicRuntimeWithCtx(ctx, true, nil, token, cleanID, item, allowUniqueNew, isKnown)
	}
	return &item, nil
}
