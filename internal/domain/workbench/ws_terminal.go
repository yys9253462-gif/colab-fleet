// 包 workbench 的交互式网页终端 WebSocket 端点实现（基于 github.com/coder/websocket 与一次性 nxt_ 票据校验）。
package workbench

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const (
	// terminalMaxMessageBytes 单帧命令最大允许字节数（64 KB）。
	terminalMaxMessageBytes = 64 * 1024
	// terminalMaxPendingCommands 单条命令执行期间允许排队等待的后续有效命令上限。
	terminalMaxPendingCommands = 8
	// terminalSessionVerifyTimeout 单次复核管理员会话的数据库查询超时上限。
	terminalSessionVerifyTimeout = 5 * time.Second
	// terminalMaxTransientSessionErrors 数据库瞬时繁忙或锁竞争时最多连续宽容的复核次数。
	terminalMaxTransientSessionErrors = 3
	// terminalMaxConsecutiveNonTextFrames 连续忽略非文本帧的最大上限，防止对端洪泛二进制帧空转消耗 CPU。
	terminalMaxConsecutiveNonTextFrames = 32
	// terminalPingVerifyWindow 高频 ping 查库节流统计窗口。
	terminalPingVerifyWindow = 5 * time.Second
	// terminalPingVerifyMaxPerWindow 单个节流窗口内 ping 触发真实查库的最大次数（保即时吊销同时防洪泛放大查库）。
	terminalPingVerifyMaxPerWindow = 3
)

// terminalIdleTimeout 终端无有效文本交互时的空闲自动断连超时，防止反向代理下僵尸连接长期占内存（单测可安全缩窄）。
var terminalIdleTimeout = 30 * time.Minute

// terminalExecHeartbeatInterval 长耗时命令执行期间向客户端下发应用层保活心跳帧的周期（单测可安全缩窄）。
var terminalExecHeartbeatInterval = 15 * time.Second

// terminalIdleSessionCheckInterval 空闲交互终端定期复核管理员会话有效性的周期（单测可独立缩窄）。
var terminalIdleSessionCheckInterval = 30 * time.Second

// terminalExecDrainTimeout 终端断开或强退时等待后台命令执行协程收尾的上限（单测可调整）。
var terminalExecDrainTimeout = 3 * time.Second

// terminalCloseTimeout 发送规范关闭帧等待对端握手的短时限，超时后立即取消上下文硬关底层连接（单测可调整）。
var terminalCloseTimeout = 500 * time.Millisecond

type wsClientFrame struct {
	Type           string          `json:"type"`
	Command        string          `json:"command"`
	Data           string          `json:"data"`
	Language       string          `json:"language"`
	TimeoutSeconds json.RawMessage `json:"timeout_seconds"`
}

type wsServerFrame struct {
	Type       string `json:"type"`
	NodeID     string `json:"node_id,omitempty"`
	ExitCode   *int   `json:"exit_code,omitempty"`
	Stdout     string `json:"stdout,omitempty"`
	Stderr     string `json:"stderr,omitempty"`
	Message    string `json:"message,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	Done       bool   `json:"done,omitempty"`
	Timestamp  string `json:"timestamp"`
}

// closeWSWithTimeout 在短超时内尝试向客户端发送规范关闭帧；
// 若对端半开或未回关闭确认，超时后立即触发 onTimeout（取消读上下文触发底层硬关）避免阻塞停机排水预算。
func closeWSWithTimeout(conn *websocket.Conn, code websocket.StatusCode, reason string, timeout time.Duration, onTimeout func()) {
	if conn == nil {
		return
	}
	if timeout <= 0 {
		timeout = terminalCloseTimeout
	}
	done := make(chan struct{})
	go func() {
		_ = conn.Close(code, reason)
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		if onTimeout != nil {
			onTimeout()
		}
		// 读上下文取消会立即触发底层套接字关闭；此处仅短等握手协程收敛，绝不无限卡死。
		grace := time.NewTimer(150 * time.Millisecond)
		defer grace.Stop()
		select {
		case <-done:
		case <-grace.C:
		}
	}
}

// normalizeOriginHost 规范化协议下的主机端口（剥离 http:80 与 https:443 默认端口），用于精确同源与白名单比对。
func normalizeOriginHost(scheme, rawHost string) string {
	host := strings.ToLower(strings.TrimSpace(rawHost))
	if host == "" {
		return ""
	}
	h, p, err := net.SplitHostPort(host)
	if err != nil {
		return strings.Trim(host, "[]")
	}
	h = strings.Trim(h, "[]")
	if (scheme == "http" && p == "80") || (scheme == "https" && p == "443") {
		return h
	}
	return net.JoinHostPort(h, p)
}

func parseOrigin(raw string, allowPath bool) (scheme, normHost, rawHost string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "null") {
		return "", "", "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", "", "", false
	}
	if !allowPath && (u.Path != "" || u.RawPath != "") {
		return "", "", "", false
	}
	s := strings.ToLower(strings.TrimSpace(u.Scheme))
	if s != "http" && s != "https" {
		return "", "", "", false
	}
	// 先校验是否为合法 IPv6 字面量地址，仅对非 IPv6 主机名禁止通配符及方括号字符，避免误拦合法 IPv6 来源。
	hostName := strings.TrimSpace(u.Hostname())
	isIPv6 := strings.Contains(hostName, ":") && net.ParseIP(hostName) != nil
	if isIPv6 {
		if strings.ContainsAny(u.Host, "*?") {
			return "", "", "", false
		}
	} else if strings.ContainsAny(u.Host, "*?[]") {
		return "", "", "", false
	}
	nh := normalizeOriginHost(s, u.Host)
	if nh == "" {
		return "", "", "", false
	}
	return s, nh, strings.ToLower(strings.TrimSpace(u.Host)), true
}

// parseExactOrigin 严格解析 HTTP Origin 请求头（禁止携带任何路径、查询串、片段或通配符）。
func parseExactOrigin(raw string) (scheme, normHost, rawHost string, ok bool) {
	return parseOrigin(raw, false)
}

// parseConfiguredOrigin 解析受信任面板基址或来源白名单配置（允许含前缀路径或尾斜杠，仅提取协议与主机端口）。
func parseConfiguredOrigin(raw string) (scheme, normHost, rawHost string, ok bool) {
	return parseOrigin(raw, true)
}

func escapeOriginPatternLiteral(s string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(s)
}

func (s *Service) effectiveProxySettings() core.Settings {
	if s != nil && s.proxySettingsSet {
		return s.proxySettings
	}
	trustRaw := strings.ToLower(strings.TrimSpace(os.Getenv("COLAB_NEXUS_TRUST_PROXY_HEADERS")))
	trust := trustRaw == "1" || trustRaw == "true" || trustRaw == "yes" || trustRaw == "on"
	var proxies []string
	if raw := strings.TrimSpace(os.Getenv("COLAB_NEXUS_TRUSTED_PROXIES")); raw != "" {
		for _, item := range strings.Split(raw, ",") {
			if clean := strings.TrimSpace(item); clean != "" {
				proxies = append(proxies, clean)
			}
		}
	}
	return core.Settings{
		TrustProxyHeaders: trust,
		TrustedProxies:    proxies,
	}
}

func (s *Service) isRequestHTTPS(req *http.Request) bool {
	if req == nil {
		return false
	}
	if req.TLS != nil {
		return true
	}
	settings := s.effectiveProxySettings()
	if !settings.TrustProxyHeaders {
		return false
	}
	peer := strings.TrimSpace(req.RemoteAddr)
	if host, _, err := net.SplitHostPort(peer); err == nil {
		peer = host
	}
	peer = strings.Trim(peer, "[]")
	if !settings.IsTrustedProxyAddr(peer) {
		return false
	}
	lines := req.Header.Values("X-Forwarded-Proto")
	if len(lines) == 0 {
		return false
	}
	// 与全站 http_middleware.go 口径一致：从右向左取最靠近后端可信代理追加的最右非空协议段，
	// 防止客户端伪造前置 X-Forwarded-Proto 绕过加密降级拦截。
	for i := len(lines) - 1; i >= 0; i-- {
		parts := strings.Split(lines[i], ",")
		for j := len(parts) - 1; j >= 0; j-- {
			proto := strings.TrimSpace(parts[j])
			if proto == "" {
				continue
			}
			return strings.EqualFold(proto, "https")
		}
	}
	return false
}

func (s *Service) configuredTrustedOrigins() []string {
	var rawList []string
	if s != nil {
		rawList = append(rawList, s.allowedWSOrigins...)
		if pub := strings.TrimSpace(s.proxySettings.PublicBaseURL); pub != "" {
			rawList = append(rawList, pub)
		}
	}
	if pub := strings.TrimSpace(os.Getenv("COLAB_NEXUS_PUBLIC_BASE_URL")); pub != "" {
		rawList = append(rawList, pub)
	}
	if extra := strings.TrimSpace(os.Getenv("COLAB_NEXUS_WS_ALLOWED_ORIGINS")); extra != "" {
		for _, item := range strings.Split(extra, ",") {
			if clean := strings.TrimSpace(item); clean != "" {
				rawList = append(rawList, clean)
			}
		}
	}
	return rawList
}

// isHostHTTPSByPublicBaseURL 判断请求主机名是否与已配置的 HTTPS 公网基址一致；
// 若一致，即便反代回源为 HTTP 且未开启 TrustProxyHeaders，也禁止放行同主机明文 http:// Origin 降级连接。
func (s *Service) isHostHTTPSByPublicBaseURL(reqHost string) bool {
	if strings.TrimSpace(reqHost) == "" {
		return false
	}
	var pubList []string
	if s != nil {
		if pub := strings.TrimSpace(s.proxySettings.PublicBaseURL); pub != "" {
			pubList = append(pubList, pub)
		}
	}
	if pub := strings.TrimSpace(os.Getenv("COLAB_NEXUS_PUBLIC_BASE_URL")); pub != "" {
		pubList = append(pubList, pub)
	}
	reqHTTPSHost := normalizeOriginHost("https", reqHost)
	reqHTTPHost := normalizeOriginHost("http", reqHost)
	for _, pub := range pubList {
		cs, cNormHost, _, valid := parseConfiguredOrigin(pub)
		if !valid || cs != "https" || cNormHost == "" {
			continue
		}
		if cNormHost == reqHTTPSHost || cNormHost == reqHTTPHost {
			return true
		}
	}
	return false
}

// validateWSOrigin 严格核验终端长连接请求来源头：无来源头的非浏览器客户端放行，携带来源头时仅放行同源或明确配置的受信任白名单来源。
func (s *Service) validateWSOrigin(req *http.Request) ([]string, bool) {
	if req == nil {
		return nil, false
	}
	rawOrigin := strings.TrimSpace(req.Header.Get("Origin"))
	if rawOrigin == "" {
		return nil, true
	}
	originScheme, originNormHost, originRawHost, ok := parseExactOrigin(rawOrigin)
	if !ok {
		return nil, false
	}
	// 1. 严格同源比对（直连加密通道、可信反代终止加密的 HTTPS 通道、或配置了同主机 HTTPS 公网基址均禁止降级为明文来源）。
	reqHost := strings.TrimSpace(req.Host)
	if reqHost != "" {
		requireHTTPS := s.isRequestHTTPS(req) || s.isHostHTTPSByPublicBaseURL(reqHost)
		if !requireHTTPS || originScheme == "https" {
			if normalizeOriginHost(originScheme, reqHost) == originNormHost {
				return []string{escapeOriginPatternLiteral(originScheme + "://" + originRawHost)}, true
			}
		}
	}
	// 2. 匹配显式配置的受信任公网基址或来源白名单（禁止通配符）。
	for _, cand := range s.configuredTrustedOrigins() {
		cs, cNormHost, _, valid := parseConfiguredOrigin(cand)
		if !valid {
			continue
		}
		if cs == originScheme && cNormHost == originNormHost {
			return []string{escapeOriginPatternLiteral(originScheme + "://" + originRawHost)}, true
		}
	}
	return nil, false
}

// MountWS 将基于 coder/websocket 的交互式远程终端挂载到 /api/workbench/ws/{node_id}，
// 同时兼容一代反代路由别名 /api/workbench/{node_id}/terminal，确保平滑切换无需改写已有反代配置。
func MountWS(r chi.Router, svc *Service, authSvc *auth.Service) {
	handler := func(w http.ResponseWriter, req *http.Request) {
		// 1. 停机排水检查与来源头白名单核验均前置到消费一次性流票据之前，避免无谓销毁合法票据并提前拦截跨站连接。
		select {
		case <-svc.ShutdownCh():
			writeWSError(w, http.StatusServiceUnavailable, "服务正在停机排水，请稍后重连终端")
			return
		default:
		}
		originPatterns, originAllowed := svc.validateWSOrigin(req)
		if !originAllowed {
			writeWSError(w, http.StatusForbidden, "终端连接来源不受信任，请从受信任面板域名发起连接")
			return
		}

		// 2. 鉴权严格区分底层数据库瞬时故障（503，不误踢登录态）与无效票据/会话（401）。
		sessionHash, authed, authErr := authenticateWSRequest(req.Context(), authSvc, req)
		if authErr != nil {
			writeWSError(w, http.StatusServiceUnavailable, "终端鉴权存储暂时不可用，请稍后重试")
			return
		}
		if !authed {
			writeWSError(w, http.StatusUnauthorized, "终端鉴权失败：请提供有效的一次性流票据或管理员会话令牌")
			return
		}

		nodeID := strings.TrimSpace(chi.URLParam(req, "node_id"))
		node, err := svc.GetNode(req.Context(), nodeID)
		if err != nil {
			if errors.Is(err, ErrNodeNotFound) {
				writeWSError(w, http.StatusNotFound, ErrNodeNotFound.Error())
				return
			}
			writeWSError(w, http.StatusInternalServerError, "查询终端目标节点失败")
			return
		}
		if node.Status == "stopped" {
			writeWSError(w, http.StatusConflict, ErrNodeStopped.Error())
			return
		}
		if svc.RuntimeMode(req.Context()) == core.ModeLive && node.Mode == string(core.ModeSimulation) {
			writeWSError(w, http.StatusConflict, ErrSimulationNode.Error())
			return
		}

		// 3. 单会话、单节点与全局并发终端连接上限核验，超限返回 429 防止协程与远端连接槽耗尽。
		reg, allowed, limitDetail := svc.acquireTerminalSlot(sessionHash, node.ID)
		if !allowed {
			w.Header().Set("Retry-After", "5")
			writeWSError(w, http.StatusTooManyRequests, limitDetail)
			return
		}

		conn, err := websocket.Accept(w, req, &websocket.AcceptOptions{
			OriginPatterns: originPatterns,
		})
		if err != nil {
			svc.releaseTerminalSlot(reg)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(terminalMaxMessageBytes)

		// 终端是长连接：每条命令执行前与长命令心跳期均复核管理员会话，
		// 仅在明确吊销/过期或持续不可恢复故障时强断，对数据库瞬时繁忙宽容重试。
		verifySession := func(ctx context.Context) (bool, error) {
			return authSvc.VerifySessionHash(ctx, sessionHash)
		}
		svc.serveAcquiredTerminal(req.Context(), conn, node, reg, verifySession)
	}
	r.Get("/api/workbench/ws/{node_id}", handler)
	r.Get("/api/workbench/{node_id}/terminal", handler)
}

const (
	// cwdFallbackSuffix 纯 cd 命令的目录包装：记录目录失效时回退家目录。
	cwdFallbackSuffix = " 2>/dev/null || cd ~; } && "
	// cwdGuardSuffix 普通命令的目录包装：记录目录失效时拒绝执行并提示。
	cwdGuardSuffix = " 2>/dev/null || { echo '当前工作目录已不存在，请先 cd 到有效目录' >&2; exit 1; }; "
)

// unwrapTerminalCwd 把终端的目录包装还原为 "cd 目录 && 命令"，供演练沙箱解析。
func unwrapTerminalCwd(cmd string) string {
	if strings.HasPrefix(cmd, "{ cd ") {
		if i := strings.Index(cmd, cwdFallbackSuffix); i > 0 {
			return "cd " + cmd[len("{ cd "):i] + " && " + cmd[i+len(cwdFallbackSuffix):]
		}
	}
	if strings.HasPrefix(cmd, "cd ") {
		if i := strings.Index(cmd, cwdGuardSuffix); i > 0 {
			return cmd[:i] + " && " + cmd[i+len(cwdGuardSuffix):]
		}
	}
	return cmd
}

func authenticateWSRequest(ctx context.Context, authSvc *auth.Service, r *http.Request) (string, bool, error) {
	if authSvc == nil {
		return "", false, nil
	}
	if ticket := strings.TrimSpace(r.URL.Query().Get("ticket")); ticket != "" {
		return authSvc.ConsumeStreamTicketSessionWithError(ctx, ticket, "workbench_ws")
	}
	if raw := auth.ExtractBearerToken(r.Header.Get("Authorization")); raw != "" {
		ok, err := authSvc.VerifySession(ctx, raw)
		if err != nil {
			return "", false, err
		}
		if ok {
			return core.HashToken(raw), true, nil
		}
	}
	return "", false, nil
}

// terminalSessionChecker 封装长连接周期会话复核：明确失效立即强断，瞬时数据库繁忙按上限宽容，并对高频 ping 查库限频。
type terminalSessionChecker struct {
	verify          func(context.Context) (bool, error)
	maxTransient    int
	consecutiveErrs int
	pingWindowStart time.Time
	pingChecksInWin int
	pingLastOK      bool
}

func newTerminalSessionChecker(verify func(context.Context) (bool, error)) *terminalSessionChecker {
	if verify == nil {
		return nil
	}
	return &terminalSessionChecker{
		verify:       verify,
		maxTransient: terminalMaxTransientSessionErrors,
	}
}

func (c *terminalSessionChecker) check(ctx context.Context) bool {
	if c == nil || c.verify == nil {
		return true
	}
	checkCtx, cancel := context.WithTimeout(ctx, terminalSessionVerifyTimeout)
	ok, err := c.verify(checkCtx)
	cancel()
	if err == nil {
		c.consecutiveErrs = 0
		c.pingLastOK = ok
		return ok
	}
	if ctx.Err() != nil {
		return false
	}
	if isTransientSessionDBError(err) {
		c.consecutiveErrs++
		if c.consecutiveErrs <= c.maxTransient {
			// 数据库瞬时写锁繁忙不等于会话被吊销：宽容放行本次，下次心跳或命令再复核。
			return true
		}
	}
	return false
}

// checkPing 对客户端主动发送的 ping 心跳帧做节流会话复核：
// 同一 5 秒窗口内前 3 次直查库（保障登出/吊销后立即可感知），超出窗口突发的高频 ping 若上次校验有效则直接放行回 pong，防止放大数据库查询。
func (c *terminalSessionChecker) checkPing(ctx context.Context) bool {
	if c == nil || c.verify == nil {
		return true
	}
	now := time.Now()
	if c.pingWindowStart.IsZero() || now.Sub(c.pingWindowStart) >= terminalPingVerifyWindow {
		c.pingWindowStart = now
		c.pingChecksInWin = 0
	}
	if c.pingChecksInWin >= terminalPingVerifyMaxPerWindow && c.pingLastOK && c.consecutiveErrs == 0 {
		return true
	}
	c.pingChecksInWin++
	return c.check(ctx)
}

// checkBeforeExec 发起新命令前的会话复核：对超时失效关闭（不放行吊销会话继续下发新命令），仅对明确锁忙短重试一次。
func (c *terminalSessionChecker) checkBeforeExec(ctx context.Context) bool {
	if c == nil || c.verify == nil {
		return true
	}
	for attempt := 0; attempt < 2; attempt++ {
		checkCtx, cancel := context.WithTimeout(ctx, terminalSessionVerifyTimeout)
		ok, err := c.verify(checkCtx)
		cancel()
		if err == nil {
			c.consecutiveErrs = 0
			return ok
		}
		if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
			return false
		}
		if !isTransientSessionDBError(err) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(120 * time.Millisecond):
		}
	}
	return false
}

func isTransientSessionDBError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "locked") ||
		strings.Contains(lower, "busy") ||
		strings.Contains(lower, "sqlite_busy") ||
		strings.Contains(lower, "sqlite_locked") ||
		strings.Contains(lower, "40p01") ||
		strings.Contains(lower, "40001") ||
		strings.Contains(lower, "deadlock") ||
		strings.Contains(lower, "could not serialize access") ||
		strings.Contains(lower, "too many connections") ||
		strings.Contains(lower, "try again")
}

// isAuxiliaryWSFrame 判断帧类型是否属于不产生命令执行的辅助控制帧（如心跳回包、窗口尺寸调整等）。
func isAuxiliaryWSFrame(frameType string) bool {
	switch frameType {
	case "", "exec", "input", "command", "cmd":
		return false
	default:
		return true
	}
}

// isExecutableWSFrame 判断解析后的终端输入是否属于需要入队或执行的有效命令帧。
func isExecutableWSFrame(cmd, frameType string) bool {
	return !isAuxiliaryWSFrame(frameType) && strings.TrimSpace(cmd) != ""
}

func serveTerminalLoop(ctx context.Context, conn *websocket.Conn, svc *Service, node NodeTarget, verifySession func(context.Context) (bool, error)) {
	serveTerminalSession(ctx, conn, svc, node, "", verifySession, nil)
}

func serveTerminalSession(ctx context.Context, conn *websocket.Conn, svc *Service, node NodeTarget, sessionHash string, verifySession func(context.Context) (bool, error), revoked <-chan struct{}) {
	if !svc.acquireBgTask() {
		closeWSWithTimeout(conn, websocket.StatusGoingAway, "服务正在优雅停机", terminalCloseTimeout, nil)
		return
	}
	defer svc.releaseBgTask()

	loopCtx, loopCancel := context.WithCancel(ctx)
	var bgWG sync.WaitGroup
	defer func() {
		loopCancel()
		bgWG.Wait()
	}()
	sessionChecker := newTerminalSessionChecker(verifySession)

	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		select {
		case <-svc.ShutdownCh():
			// 先在短时限内向客户端发送 1001 停机关闭帧，再取消会话上下文，杜绝并发硬断导致客户端丢失 1001 收到 1006。
			closeWSWithTimeout(conn, websocket.StatusGoingAway, "服务正在优雅停机", terminalCloseTimeout, loopCancel)
			loopCancel()
		case <-loopCtx.Done():
		}
	}()

	var writeMu sync.Mutex
	sendFrame := func(frame wsServerFrame) error {
		frame.Timestamp = core.UTCNowISO()
		raw, err := json.Marshal(frame)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		writeCtx, cancel := context.WithTimeout(loopCtx, 10*time.Second)
		defer cancel()
		return conn.Write(writeCtx, websocket.MessageText, raw)
	}

	var revokeAuditOnce sync.Once
	expired := func() {
		revokeAuditOnce.Do(func() {
			svc.recordTerminalRevokeAudit(ctx, node, sessionHash, "session_active", "管理员会话失效或被吊销，交互终端已强制断开")
		})
		_ = sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "管理员会话已失效，终端已断开，请重新登录"})
		closeWSWithTimeout(conn, websocket.StatusPolicyViolation, "会话已失效", terminalCloseTimeout, loopCancel)
	}
	cwd := "/content"
	if strings.EqualFold(node.SourceType, "ssh") {
		cwd = ""
	}
	prevCwd := ""
	welcome := fmt.Sprintf("已接入节点「%s」（%s · %s），支持会话级目录保持；输入 help 查看内置指令，输入 exit 断开连接。", node.Name, node.GPUType, node.ID)
	if err := sendFrame(wsServerFrame{Type: "system", NodeID: node.ID, Message: welcome}); err != nil {
		return
	}

	// 只有一个读取协程。执行中仍接收取消、断开和心跳，有效命令有界排队并按接收顺序返回。
	// 仅在收到有效文本帧时刷新空闲截止时间，严禁非文本（空二进制）帧无限重置空闲超时或空转刷 CPU。
	incoming := make(chan []byte, 1)
	idleTimeout := terminalIdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = 30 * time.Minute
	}
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		defer loopCancel()
		idleDeadline := time.Now().Add(idleTimeout)
		nonTextStreak := 0
		for {
			readCtx, cancel := context.WithDeadline(loopCtx, idleDeadline)
			typ, data, err := conn.Read(readCtx)
			cancel()
			if err != nil {
				return
			}
			if typ != websocket.MessageText {
				nonTextStreak++
				if nonTextStreak > terminalMaxConsecutiveNonTextFrames {
					return
				}
				continue
			}
			nonTextStreak = 0
			idleDeadline = time.Now().Add(idleTimeout)
			select {
			case incoming <- data:
			case <-loopCtx.Done():
				return
			}
		}
	}()
	idleCheckInterval := terminalIdleSessionCheckInterval
	if idleCheckInterval <= 0 {
		idleCheckInterval = 30 * time.Second
	}
	idleSessionTicker := time.NewTicker(idleCheckInterval)
	defer idleSessionTicker.Stop()

	var pending [][]byte
	for {
		var data []byte
		if len(pending) > 0 {
			data, pending = pending[0], pending[1:]
		} else {
			select {
			case <-revoked:
				expired()
				return
			case data = <-incoming:
			case <-idleSessionTicker.C:
				if sessionChecker != nil && !sessionChecker.check(loopCtx) {
					_ = sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "管理员会话已失效（已登出、改密或过期），终端已断开，请重新登录"})
					closeWSWithTimeout(conn, websocket.StatusPolicyViolation, "会话已失效", terminalCloseTimeout, loopCancel)
					return
				}
				continue
			case <-loopCtx.Done():
				return
			}
		}
		if loopCtx.Err() != nil {
			return
		}
		cmd, lang, frameType, timeoutSec, parseErr := parseWSFrame(data)
		if frameType == "cancel" {
			// 空闲态或迟到取消帧同样清空待执行队列，避免残留命令意外触发。
			pending = nil
			continue
		}
		if frameType == "invalid_json" {
			if sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "终端控制帧格式无效，已忽略"}) != nil {
				return
			}
			continue
		}
		if frameType == "ping" {
			if sessionChecker != nil && !sessionChecker.checkPing(loopCtx) {
				_ = sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "管理员会话已失效（已登出、改密或过期），终端已断开，请重新登录"})
				closeWSWithTimeout(conn, websocket.StatusPolicyViolation, "会话已失效", terminalCloseTimeout, loopCancel)
				return
			}
			if sendFrame(wsServerFrame{Type: "pong", NodeID: node.ID}) != nil {
				return
			}
			continue
		}
		if parseErr != "" {
			if sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: parseErr}) != nil {
				return
			}
			continue
		}
		if !isExecutableWSFrame(cmd, frameType) {
			continue
		}

		// 内置快捷指令仅在 Bash 模式下生效，严禁在 Python 模式下截胡 help() / exit() 等合法解释器语句。
		if lang == "bash" {
			lower := strings.ToLower(cmd)
			switch lower {
			case "clear", "cls":
				if sendFrame(wsServerFrame{Type: "clear", NodeID: node.ID, Message: "屏幕已清空", Done: true}) != nil {
					return
				}
				continue
			case "help":
				// 补发明确输出与完成回执帧，确保前端收到内置帮助后立即解除命令运行锁定态。
				helpText := "内置快捷指令：help（帮助）、clear（清屏）、exit（安全断开）；cd 命令会自动保持当前会话工作目录。"
				exitZero := 0
				if sendFrame(wsServerFrame{
					Type:     "output",
					NodeID:   node.ID,
					ExitCode: &exitZero,
					Stdout:   helpText + "\n",
					Message:  helpText,
					Done:     true,
				}) != nil {
					return
				}
				continue
			case "exit", "quit":
				_ = sendFrame(wsServerFrame{Type: "system", NodeID: node.ID, Message: "正在断开交互终端会话，再见", Done: true})
				closeWSWithTimeout(conn, websocket.StatusNormalClosure, "用户主动退出终端", terminalCloseTimeout, loopCancel)
				return
			}
		}

		if sessionChecker != nil && !sessionChecker.checkBeforeExec(loopCtx) {
			_ = sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "管理员会话已失效（已登出、改密或过期），终端已断开，请重新登录"})
			closeWSWithTimeout(conn, websocket.StatusPolicyViolation, "会话已失效", terminalCloseTimeout, loopCancel)
			return
		}

		select {
		case <-revoked:
			expired()
			return
		default:
		}
		// 保留用户原始命令与语言用于历史持久化；实际目录切换统一在外层壳执行，绝不侵入用户 Python 源码正文。
		rawCmd := cmd
		rawLang := lang
		execLang := lang
		execCode := cmd
		isPureCD := isPureCDCommand(lang, cmd)
		if isPureCD {
			cleanCD := trimCDComment(cmd)
			var localErr string
			execCode, localErr = preparePureCDExec(cleanCD, cwd, prevCwd)
			if localErr != "" {
				exitCode := 1
				if sendFrame(wsServerFrame{
					Type:     "output",
					NodeID:   node.ID,
					ExitCode: &exitCode,
					Stderr:   localErr + "\n",
					Done:     true,
				}) != nil {
					return
				}
				continue
			}
		} else if lang == "bash" && cwd != "" {
			// 非 cd 命令仍要求在记录目录内执行（不能悄悄换目录跑 rm 等命令），目录失效时给出明确提示。
			execCode = fmt.Sprintf("cd %s"+cwdGuardSuffix+"%s", shellSingleQuote(cwd), cmd)
		} else if lang == "python" && cwd != "" {
			// 通过外层命令行切换工作目录再运行脚本，避免在顶部插代码破坏前置特性导入语句。
			execLang = "bash"
			execCode = buildShellCwdPythonCommand(cwd, cmd)
		}

		if !svc.canStartTerminalExec(sessionHash, node.ID) {
			if sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "当前节点已有过多取消后尚未退出的后台命令，请等待其收敛后再重试"}) != nil {
				return
			}
			continue
		}
		// 一条命令对应一个取消上下文；命令执行协程仅计入服务级等待组而非会话等待组，
		// 保证会话在 3 秒收尾超时后立即释放连接登记与协程，同时服务停机排水仍完整等待在途命令收敛。
		type result struct {
			rec ExecutionRecord
			err error
		}
		if !svc.acquireBgTask() {
			_ = sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "服务正在停机排水，请稍后重连终端"})
			return
		}
		finished := make(chan result, 1)
		runCtx, stop := context.WithCancel(loopCtx)
		// S64-A28-02：使用互斥锁严格串行化 execDone 与 lingeringTracked 状态切换及配额增减，
		// 彻底消除无锁原子标志交错导致的 lingeringByKey 永久泄漏与终端配额锁死。
		var lingeringMu sync.Mutex
		var lingeringTracked bool
		var execDone bool
		go func(req ExecRequest, histLang, histCode string) {
			defer func() {
				lingeringMu.Lock()
				execDone = true
				if lingeringTracked {
					lingeringTracked = false
					svc.decLingeringExec(sessionHash, node.ID)
				}
				lingeringMu.Unlock()
				svc.releaseBgTask()
			}()
			rec, err := svc.execCodeWithRecord(runCtx, node.ID, req, histLang, histCode)
			finished <- result{rec, err}
		}(ExecRequest{Language: execLang, Code: execCode, TimeoutSeconds: timeoutSec}, rawLang, rawCmd)
		var rec ExecutionRecord
		var execErr error
		interval := terminalExecHeartbeatInterval
		if interval <= 0 {
			interval = 15 * time.Second
		}
		ticker := time.NewTicker(interval)
		drainExec := func() {
			stop()
			ticker.Stop()
			drainWait := terminalExecDrainTimeout
			if drainWait <= 0 {
				drainWait = 3 * time.Second
			}
			timer := time.NewTimer(drainWait)
			defer timer.Stop()
			select {
			case <-finished:
			case <-timer.C:
				// 后台执行协程超过 3 秒收尾窗口仍滞留：登记单会话单节点滞留计数，防反复断连打满节点并发配额。
				lingeringMu.Lock()
				if !execDone && !lingeringTracked {
					lingeringTracked = true
					svc.incLingeringExec(sessionHash, node.ID)
				}
				lingeringMu.Unlock()
			}
		}
		cancelled := false
	executing:
		for {
			select {
			case <-revoked:
				stop()
				ticker.Stop()
				expired()
				drainExec()
				return
			case <-loopCtx.Done():
				drainExec()
				return
			case <-ticker.C:
				if sessionChecker != nil && !sessionChecker.check(loopCtx) {
					stop()
					ticker.Stop()
					_ = sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "管理员会话已失效（已登出、改密或过期），运行中命令已停止，终端已断开"})
					closeWSWithTimeout(conn, websocket.StatusPolicyViolation, "会话已失效", terminalCloseTimeout, loopCancel)
					drainExec()
					return
				}
				if sendFrame(wsServerFrame{Type: "pong", NodeID: node.ID}) != nil {
					drainExec()
					return
				}
			case msg := <-incoming:
				nextCmd, _, kind := parseWSInput(msg)
				switch kind {
				case "cancel":
					// 取消当前命令时同步清空等待队列，绝不自动误执行已排队的后续危险命令。
					cancelled = true
					pending = nil
					stop()
				case "ping":
					if sessionChecker != nil && !sessionChecker.checkPing(loopCtx) {
						stop()
						ticker.Stop()
						_ = sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "管理员会话已失效（已登出、改密或过期），运行中命令已停止，终端已断开"})
						closeWSWithTimeout(conn, websocket.StatusPolicyViolation, "会话已失效", terminalCloseTimeout, loopCancel)
						drainExec()
						return
					}
					if sendFrame(wsServerFrame{Type: "pong", NodeID: node.ID}) != nil {
						drainExec()
						return
					}
				default:
					// 过滤空帧、心跳回包、窗口尺寸调整与损坏控制帧，绝不计入 8 帧排队上限误杀长命令。
					if !isExecutableWSFrame(nextCmd, kind) {
						continue
					}
					if len(pending) >= terminalMaxPendingCommands {
						stop()
						ticker.Stop()
						_ = sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "等待命令过多，终端已断开"})
						closeWSWithTimeout(conn, websocket.StatusPolicyViolation, "等待命令过多", terminalCloseTimeout, loopCancel)
						drainExec()
						return
					}
					pending = append(pending, msg)
				}
			case result := <-finished:
				select {
				case <-revoked:
					stop()
					ticker.Stop()
					expired()
					return
				default:
				}
				rec, execErr = result.rec, result.err
				wasCancelled := cancelled
				stop()
				ticker.Stop()
				// 若 execErr == nil，说明远端命令已真实执行成功并落库，严禁因 stop() 使 runCtx.Err()!=nil 而吞掉真实输出与 cwd 切换。
				if wasCancelled && execErr != nil && (errors.Is(execErr, context.Canceled) || runCtx.Err() != nil) {
					execErr = errTerminalCommandCanceled
				}
				break executing
			}
		}
		if execErr != nil {
			if sendFrame(wsServerFrame{
				Type:    "error",
				NodeID:  node.ID,
				Message: sanitizeTerminalExecError(node.ID, execErr),
			}) != nil {
				return
			}
			continue
		}
		if isPureCD && rec.ExitCode == 0 {
			lines := strings.Split(strings.TrimSuffix(rec.Stdout, "\n"), "\n")
			if last := strings.TrimSuffix(lines[len(lines)-1], "\r"); strings.HasPrefix(last, "/") && !strings.ContainsAny(last, "\x00\r\n") && utf8.ValidString(last) {
				if last != cwd {
					if cwd != "" {
						prevCwd = cwd
					}
					cwd = last
				}
			}
		}

		outMsg := ""
		if cancelled {
			outMsg = "命令在取消前已完成执行，已清空后续排队命令"
		}
		if sendFrame(wsServerFrame{
			Type:       "output",
			NodeID:     node.ID,
			ExitCode:   &rec.ExitCode,
			Stdout:     rec.Stdout,
			Stderr:     rec.Stderr,
			Message:    outMsg,
			DurationMS: rec.DurationMS,
			Done:       true,
		}) != nil {
			return
		}
	}
}

// buildShellCwdPythonCommand 在外层命令行切换到目标工作目录后再把原始脚本送给解释器，绝不改写脚本正文首行。
func buildShellCwdPythonCommand(cwd, pyCode string) string {
	var raw [12]byte
	marker := "__NEXUS_PY_EOF__"
	if _, err := rand.Read(raw[:]); err == nil {
		marker = "__NEXUS_PY_" + hex.EncodeToString(raw[:]) + "__"
	}
	for strings.Contains(pyCode, marker) {
		marker += "_X"
	}
	body := pyCode
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return fmt.Sprintf("cd %s"+cwdGuardSuffix+"python3 - <<'%s'\n%s%s", shellSingleQuote(cwd), marker, body, marker)
}

// isPureCDCommand 精确判定输入是否为单条安全目录切换命令，排除复合元字符、未闭合引号与行尾续行反斜杠。
func isPureCDCommand(lang, cmd string) bool {
	if lang != "bash" {
		return false
	}
	if cmd != "cd" && !strings.HasPrefix(cmd, "cd ") {
		return false
	}
	if strings.ContainsAny(cmd, "\r\n;|&<>$()`") {
		return false
	}
	var quote byte
	escaped := false
	prevUnescapedSpace := false
	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if escaped {
			escaped = false
			prevUnescapedSpace = false
			continue
		}
		if ch == '\\' && quote != '\'' {
			escaped = true
			prevUnescapedSpace = false
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			prevUnescapedSpace = false
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			prevUnescapedSpace = false
			continue
		}
		if ch == '#' && prevUnescapedSpace {
			// 未在引号与转义内的合法行尾注释，到此为止命令主体结束且无未闭合引号或续行反斜杠。
			return true
		}
		prevUnescapedSpace = ch == ' ' || ch == '\t'
	}
	return quote == 0 && !escaped
}

func trimCDComment(cmd string) string {
	var quote byte
	escaped := false
	prevUnescapedSpace := false
	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if escaped {
			escaped = false
			prevUnescapedSpace = false
			continue
		}
		if ch == '\\' && quote != '\'' {
			escaped = true
			prevUnescapedSpace = false
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			prevUnescapedSpace = false
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			prevUnescapedSpace = false
			continue
		}
		if ch == '#' && prevUnescapedSpace {
			return strings.TrimSpace(cmd[:i])
		}
		prevUnescapedSpace = ch == ' ' || ch == '\t'
	}
	return cmd
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

type pureCDToken struct {
	val          string
	quotedFirst  bool
	prefixQuoted bool // 首个未引用 '/' 之前是否出现过引号或反斜杠转义（决定 Bash 是否禁止波浪号展开）。
}

func tokenizePureCDArgs(cleanCD string) []pureCDToken {
	rest := strings.TrimSpace(strings.TrimPrefix(cleanCD, "cd"))
	if rest == "" {
		return nil
	}
	var tokens []pureCDToken
	var cur strings.Builder
	inToken := false
	quotedFirst := false
	prefixQuoted := false
	seenUnquotedSlash := false
	var quote byte
	escaped := false

	flush := func() {
		if inToken {
			tokens = append(tokens, pureCDToken{
				val:          cur.String(),
				quotedFirst:  quotedFirst,
				prefixQuoted: prefixQuoted,
			})
			cur.Reset()
			inToken = false
			quotedFirst = false
			prefixQuoted = false
			seenUnquotedSlash = false
		}
	}

	for i := 0; i < len(rest); i++ {
		ch := rest[i]
		if escaped {
			if !inToken {
				inToken = true
				quotedFirst = true
			}
			if !seenUnquotedSlash {
				prefixQuoted = true
			}
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if quote != 0 {
			if quote == '"' && ch == '\\' {
				if !inToken {
					inToken = true
					quotedFirst = true
				}
				if !seenUnquotedSlash {
					prefixQuoted = true
				}
				// POSIX / GNU Bash 规则：双引号内反斜杠仅对 $、`、"、\ 与换行续行具备转义语义，
				// 对其余字符（如 \/、\a）必须原样保留字面反斜杠。
				if i+1 < len(rest) {
					next := rest[i+1]
					switch next {
					case '$', '`', '"', '\\':
						cur.WriteByte(next)
						i++
						continue
					case '\n':
						i++
						continue
					}
				}
				cur.WriteByte(ch)
				continue
			}
			if ch == quote {
				quote = 0
				continue
			}
			if !inToken {
				inToken = true
				quotedFirst = true
			}
			if !seenUnquotedSlash {
				prefixQuoted = true
			}
			cur.WriteByte(ch)
			continue
		}
		if ch == ' ' || ch == '\t' {
			flush()
			continue
		}
		if ch == '\\' {
			if !inToken {
				inToken = true
				quotedFirst = true
			}
			if !seenUnquotedSlash {
				prefixQuoted = true
			}
			escaped = true
			continue
		}
		if ch == '\'' || ch == '"' {
			if !inToken {
				inToken = true
				quotedFirst = true
			}
			if !seenUnquotedSlash {
				prefixQuoted = true
			}
			quote = ch
			continue
		}
		if !inToken {
			inToken = true
		}
		if ch == '/' {
			seenUnquotedSlash = true
		}
		cur.WriteByte(ch)
	}
	flush()
	return tokens
}

func isValidCDFlag(flag string) bool {
	if len(flag) < 2 || flag[0] != '-' {
		return false
	}
	for i := 1; i < len(flag); i++ {
		switch flag[i] {
		case 'L', 'P', 'e', '@':
		default:
			return false
		}
	}
	return true
}

// buildPureCDExecCommand 保留给单测及调用方直接获取纯 cd 的包装命令字符串。
func buildPureCDExecCommand(cleanCD, cwd, prevCwd string) string {
	execCode, localErr := preparePureCDExec(cleanCD, cwd, prevCwd)
	if localErr != "" {
		return fmt.Sprintf("echo %s >&2; exit 1", shellSingleQuote(localErr))
	}
	return execCode
}

// preparePureCDExec 按真实 GNU Bash 语义构造纯 cd 执行命令：
//  1. 去引号在调用内建 cd 前完成，因此 cd "-" / cd '-' / cd \- 与 cd - 同语义均切回会话 prevCwd；
//  2. cd -- -（及带合法选项如 cd -P -- -）改写为 cd [flags] -- ./- 并走 cwdGuardSuffix，
//     杜绝无状态子进程前置 cd '<cwd>' 设置 OLDPWD 后把 -- - 劫持切回子进程启动目录；
//  3. 仅首个未引用 '/' 之前无任何引号/转义的波浪号（如 ~、~/sub、~/"my dir"）及真实绝对路径免依赖旧 cwd；
//     cd "\/tmp"、cd ~"sub"、cd ~\sub 等均按相对路径走 cwdGuardSuffix。
func preparePureCDExec(cleanCD, cwd, prevCwd string) (execCode string, localErr string) {
	tokens := tokenizePureCDArgs(cleanCD)
	var flags []string
	var operands []pureCDToken
	endOfOpts := false
	isPrevDash := false

	for _, tok := range tokens {
		if !endOfOpts {
			if tok.val == "--" {
				endOfOpts = true
				continue
			}
			if tok.val == "-" {
				// S64-A28-06：遇到首个非选项操作数 '-' 即停止选项解析，防止 cd - -- / cd - -L 吃掉后续参数误切 prevCwd。
				endOfOpts = true
				isPrevDash = true
				operands = append(operands, tok)
				continue
			}
			if strings.HasPrefix(tok.val, "-") && isValidCDFlag(tok.val) {
				flags = append(flags, tok.val)
				continue
			}
			endOfOpts = true
		}
		operands = append(operands, tok)
	}

	if len(operands) == 0 {
		// cd / cd -P / cd -- ：无目标参数即切回家目录，不依赖旧 cwd。
		return cleanCD + " && pwd", ""
	}
	if len(operands) == 1 && isPrevDash {
		if prevCwd == "" {
			return "", "尚无上一个工作目录，请先切换到有效目录"
		}
		if len(flags) > 0 {
			return fmt.Sprintf("cd %s -- %s && pwd", strings.Join(flags, " "), shellSingleQuote(prevCwd)), ""
		}
		return fmt.Sprintf("cd -- %s && pwd", shellSingleQuote(prevCwd)), ""
	}
	if len(operands) == 1 && endOfOpts && operands[0].val == "-" {
		literalDashCmd := "cd -- ./-"
		if len(flags) > 0 {
			literalDashCmd = fmt.Sprintf("cd %s -- ./-", strings.Join(flags, " "))
		}
		if cwd != "" {
			return fmt.Sprintf("cd %s"+cwdGuardSuffix+"%s && pwd", shellSingleQuote(cwd), literalDashCmd), ""
		}
		return literalDashCmd + " && pwd", ""
	}
	if len(operands) == 1 {
		target := operands[0]
		if !target.prefixQuoted && (target.val == "~-" || strings.HasPrefix(target.val, "~-/")) {
			// S64-A28-06：Bash ~- 依赖会话 OLDPWD（即 prevCwd），绝不可跳过会话目录守护。
			if prevCwd == "" {
				return "", "尚无上一个工作目录，请先切换到有效目录"
			}
			if cwd != "" {
				return fmt.Sprintf("cd %s"+cwdGuardSuffix+"cd %s"+cwdGuardSuffix+"%s && pwd", shellSingleQuote(prevCwd), shellSingleQuote(cwd), cleanCD), ""
			}
			return fmt.Sprintf("OLDPWD=%s %s && pwd", shellSingleQuote(prevCwd), cleanCD), ""
		}
		if !target.prefixQuoted && (target.val == "~+" || strings.HasPrefix(target.val, "~+/")) {
			// S64-A28-06：Bash ~+ 展开为会话当前 PWD（cwd），必须先走 cwdGuardSuffix 定位到会话 cwd。
			if cwd != "" {
				return fmt.Sprintf("cd %s"+cwdGuardSuffix+"%s && pwd", shellSingleQuote(cwd), cleanCD), ""
			}
			return cleanCD + " && pwd", ""
		}
		if strings.HasPrefix(target.val, "/") || (!target.prefixQuoted && strings.HasPrefix(target.val, "~")) {
			return cleanCD + " && pwd", ""
		}
	}
	if cwd != "" {
		return fmt.Sprintf("cd %s"+cwdGuardSuffix+"%s && pwd", shellSingleQuote(cwd), cleanCD), ""
	}
	return cleanCD + " && pwd", ""
}

func parseWSInput(raw []byte) (cmd, lang, frameType string) {
	cmd, lang, frameType, _, _ = parseWSFrame(raw)
	return cmd, lang, frameType
}

// parseWSFrame 一次性解析终端控制帧并严格校验 timeout_seconds 类型与取值范围（1~600 精确整数，允许缺省或 null）。
func parseWSFrame(raw []byte) (cmd, lang, frameType string, timeoutSec int, errMsg string) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "", "bash", "", 0, ""
	}
	if strings.HasPrefix(trimmed, "{") {
		var f wsClientFrame
		if json.Unmarshal([]byte(trimmed), &f) == nil {
			ft := strings.ToLower(strings.TrimSpace(f.Type))
			if ft == "ping" {
				return "", "bash", "ping", 0, ""
			}
			c := strings.TrimSpace(f.Command)
			if c == "" {
				c = strings.TrimSpace(f.Data)
			}
			l := strings.ToLower(strings.TrimSpace(f.Language))
			if l == "" {
				l = "bash"
			}
			tSec := 0
			if len(f.TimeoutSeconds) > 0 {
				rawT := strings.TrimSpace(string(f.TimeoutSeconds))
				if rawT != "" && rawT != "null" {
					parsed, ok := parseStrictPositiveIntJSON(rawT)
					if !ok || parsed < 1 || parsed > MaxExecTimeoutSec {
						return c, l, ft, 0, "执行时限 timeout_seconds 须为 1 至 600 的整数"
					}
					tSec = parsed
				}
			}
			return c, l, ft, tSec, ""
		}
		// 明显以 JSON 对象键形式开头但语法损坏的控制帧（如被截断的 resize/ping），绝不降级当作 bash 命令执行。
		rest := strings.TrimLeft(trimmed[1:], " \t\r\n")
		if strings.HasPrefix(rest, "\"") {
			return "", "bash", "invalid_json", 0, ""
		}
	}
	return trimmed, "bash", "exec", 0, ""
}

func parseStrictPositiveIntJSON(raw string) (int, bool) {
	if raw == "" || strings.ContainsAny(raw, `".eE+-`) {
		return 0, false
	}
	var v int
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return 0, false
	}
	return v, true
}

func writeWSError(w http.ResponseWriter, statusCode int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"detail": message,
	})
}

var errTerminalCommandCanceled = errors.New("本次命令已取消")

// sanitizeTerminalExecError 将交互终端错误帧收口为受控中文提示，屏蔽底层数据库与本机路径报错。
func sanitizeTerminalExecError(nodeID string, err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, errTerminalCommandCanceled),
		errors.Is(err, ErrNodeNotFound),
		errors.Is(err, ErrNodeStopped),
		errors.Is(err, ErrSimulationNode),
		errors.Is(err, ErrInvalidInput),
		errors.Is(err, ErrNodeExecBusy),
		errors.Is(err, ErrExecutorUnavailable),
		errors.Is(err, ErrRemoteUnavailable):
		return err.Error()
	default:
		log.Printf("[工作台终端] 节点 %s 执行或落库底层异常：%s", nodeID, redactWorkbenchLogError(err.Error()))
		if strings.Contains(err.Error(), "保存工作台执行历史") {
			return "保存命令执行历史失败，请稍后重试"
		}
		return "执行远程命令失败，请稍后重试"
	}
}

type terminalRegistration struct {
	once        sync.Once
	revoked     chan struct{}
	sessionHash string
}

func (s *Service) acquireTerminalSlot(sessionHash, nodeID string) (*terminalRegistration, bool, string) {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	if s.termRegs == nil {
		s.termRegs = make(map[*terminalRegistration]terminalRegMeta)
	}
	if s.termBySession == nil {
		s.termBySession = make(map[string]int)
	}
	if s.termByNode == nil {
		s.termByNode = make(map[string]int)
	}
	maxGlobal := s.maxTerminalsGlobal
	if maxGlobal <= 0 {
		maxGlobal = DefaultMaxTerminalsGlobal
	}
	maxSession := s.maxTerminalsSession
	if maxSession <= 0 {
		maxSession = DefaultMaxTerminalsPerSession
	}
	maxNode := s.maxTerminalsNode
	if maxNode <= 0 {
		maxNode = DefaultMaxTerminalsPerNode
	}
	if len(s.termRegs) >= maxGlobal {
		return nil, false, fmt.Sprintf("交互终端全局并发连接已达上限（%d 条），请关闭闲置终端页后重试", maxGlobal)
	}
	if sessionHash != "" && s.termBySession[sessionHash] >= maxSession {
		return nil, false, fmt.Sprintf("当前登录会话的交互终端并发连接已达上限（%d 条），请关闭多余终端页后重试", maxSession)
	}
	if nodeID != "" && s.termByNode[nodeID] >= maxNode {
		return nil, false, fmt.Sprintf("目标节点的交互终端并发连接已达上限（%d 条），请关闭同节点多余终端后重试", maxNode)
	}
	reg := &terminalRegistration{revoked: make(chan struct{}), sessionHash: sessionHash}
	s.termRegs[reg] = terminalRegMeta{sessionHash: sessionHash, nodeID: nodeID}
	if sessionHash != "" {
		s.termBySession[sessionHash]++
	}
	if nodeID != "" {
		s.termByNode[nodeID]++
	}
	return reg, true, ""
}

func (s *Service) registerTerminalUnbounded(sessionHash, nodeID string) *terminalRegistration {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	if s.termRegs == nil {
		s.termRegs = make(map[*terminalRegistration]terminalRegMeta)
	}
	if s.termBySession == nil {
		s.termBySession = make(map[string]int)
	}
	if s.termByNode == nil {
		s.termByNode = make(map[string]int)
	}
	reg := &terminalRegistration{revoked: make(chan struct{}), sessionHash: sessionHash}
	s.termRegs[reg] = terminalRegMeta{sessionHash: sessionHash, nodeID: nodeID}
	if sessionHash != "" {
		s.termBySession[sessionHash]++
	}
	if nodeID != "" {
		s.termByNode[nodeID]++
	}
	return reg
}

func (s *Service) releaseTerminalSlot(reg *terminalRegistration) {
	if reg == nil {
		return
	}
	s.termMu.Lock()
	if meta, ok := s.termRegs[reg]; ok {
		delete(s.termRegs, reg)
		if meta.sessionHash != "" {
			if cur := s.termBySession[meta.sessionHash]; cur <= 1 {
				delete(s.termBySession, meta.sessionHash)
			} else {
				s.termBySession[meta.sessionHash] = cur - 1
			}
		}
		if meta.nodeID != "" {
			if cur := s.termByNode[meta.nodeID]; cur <= 1 {
				delete(s.termByNode, meta.nodeID)
			} else {
				s.termByNode[meta.nodeID] = cur - 1
			}
		}
	}
	s.termMu.Unlock()
}

func (s *Service) activeTerminalCount() int {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	return len(s.termRegs)
}

// DisconnectSessionTerminals 断开指定会话，或除保留会话之外的所有终端。
func (s *Service) DisconnectSessionTerminals(hash string, others bool) {
	s.termMu.Lock()
	var targets []*terminalRegistration
	for reg, meta := range s.termRegs {
		if (meta.sessionHash == hash) != others {
			targets = append(targets, reg)
		}
	}
	s.termMu.Unlock()
	for _, reg := range targets {
		reg.once.Do(func() { close(reg.revoked) })
	}
}

func (svc *Service) serveRegisteredTerminal(ctx context.Context, conn *websocket.Conn, node NodeTarget, sessionHash string, verifySession func(context.Context) (bool, error)) {
	reg := svc.registerTerminalUnbounded(sessionHash, node.ID)
	svc.serveAcquiredTerminal(ctx, conn, node, reg, verifySession)
}

// recordTerminalRevokeAudit 在交互终端因管理员会话失效或被显式吊销强断时写入结构化审计记录，
// 全程最佳努力且仅留存脱敏会话指纹前缀，绝不阻塞关闭帧或暴露会话令牌原文。
func (svc *Service) recordTerminalRevokeAudit(ctx context.Context, node NodeTarget, sessionHash, stage, detail string) {
	if svc == nil || svc.store == nil || svc.store.SQL == nil {
		return
	}
	fp := strings.TrimSpace(sessionHash)
	if len(fp) > 12 {
		fp = fp[:12]
	}
	metaBytes, _ := json.Marshal(map[string]string{
		"node_id":             node.ID,
		"node_name":           node.Name,
		"stage":               stage,
		"session_fingerprint": fp,
	})
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	id := "aud-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	_ = db.RunWithRetry(auditCtx, 2, func() error {
		_, err := svc.store.SQL.ExecContext(auditCtx, `
INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
VALUES (?, 'admin', 'workbench.terminal.revoked', ?, 'revoked', ?, ?, ?)`,
			id, "node:"+node.ID, detail, string(metaBytes), core.UTCNowISO())
		return err
	})
}

func (svc *Service) serveAcquiredTerminal(ctx context.Context, conn *websocket.Conn, node NodeTarget, reg *terminalRegistration, verifySession func(context.Context) (bool, error)) {
	defer svc.releaseTerminalSlot(reg)
	// 读协程依赖连接上下文。吊销只发信号，先完成错误帧和短超时关闭握手，再结束读协程。
	check, cancel := context.WithTimeout(ctx, terminalSessionVerifyTimeout)
	ok, err := verifySession(check)
	cancel()
	revokedBeforeStart := false
	select {
	case <-reg.revoked:
		ok, err = false, nil
		revokedBeforeStart = true
	default:
	}
	if !ok || err != nil {
		if err == nil {
			stage := "handshake_invalid"
			detail := "交互终端接入复核会话已失效，已拒绝并断开连接"
			if revokedBeforeStart {
				stage = "handshake_revoked"
				detail = "交互终端接入前会话被吊销，已强制断开连接"
			}
			svc.recordTerminalRevokeAudit(ctx, node, reg.sessionHash, stage, detail)
		}
		code, message := websocket.StatusPolicyViolation, "管理员会话已失效，请重新登录"
		if err != nil {
			code, message = websocket.StatusTryAgainLater, "会话校验暂时不可用，请稍后重试"
		}
		data, _ := json.Marshal(wsServerFrame{Type: "error", NodeID: node.ID, Message: message, Timestamp: core.UTCNowISO()})
		writeCtx, done := context.WithTimeout(ctx, terminalSessionVerifyTimeout)
		_ = conn.Write(writeCtx, websocket.MessageText, data)
		done()
		closeWSWithTimeout(conn, code, message, terminalCloseTimeout, nil)
		return
	}
	serveTerminalSession(ctx, conn, svc, node, reg.sessionHash, verifySession, reg.revoked)
}
