package ipcert

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	caddyAdminAddr      = "127.0.0.1:2019"
	caddyTempServerID   = "colab_fleet_acme_http"
	caddyTempRouteID    = "colab_fleet_ip_acme"
	maxCaddyConfigBytes = 2 << 20
)

var (
	caddyCleanupRetryDelay = 150 * time.Millisecond
	caddyWarnf             = log.Printf
)

// dialWithCancelGuard 保证上下文取消提前返回时，后台异步建好的连接会被立即关闭，避免句柄泄漏。
func dialWithCancelGuard(ctx context.Context, dialFn func(context.Context) (net.Conn, error)) (net.Conn, error) {
	type result struct {
		conn net.Conn
		err  error
	}
	ch := make(chan result)
	done := make(chan struct{})
	defer close(done)
	go func() {
		conn, err := dialFn(ctx)
		select {
		case ch <- result{conn: conn, err: err}:
		case <-done:
			if conn != nil {
				_ = conn.Close()
			}
		}
	}()
	select {
	case res := <-ch:
		if res.conn != nil && ctx.Err() != nil {
			_ = res.conn.Close()
			return nil, ctx.Err()
		}
		return res.conn, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type caddyTarget struct {
	label     string
	httpPort  string
	adminBase string
	dial      func(context.Context, string, string) (net.Conn, error)
}

type caddyBridge struct {
	target caddyTarget
	site   localSite
}

type caddyServerMeta struct {
	Listen []string          `json:"listen"`
	Routes []json.RawMessage `json:"routes"`
}

type caddyDiscovery func(context.Context, string, []dockerContainerInfo) (*caddyBridge, error)

func discoverCaddyBridge(ctx context.Context, ip string, containers []dockerContainerInfo) (*caddyBridge, error) {
	return discoverCaddyWithTargets(ctx, ip, defaultCaddyTargets(containers), localLoopbackSites(ip))
}

func defaultCaddyTargets(containers []dockerContainerInfo) []caddyTarget {
	targets := make([]caddyTarget, 0, len(containers)+1)
	var containerTargets []caddyTarget
	seenHost := false
	for _, c := range containers {
		if c.PID <= 1 {
			continue
		}
		port := c.ContainerPort
		if port == "" {
			port = "80"
		}
		dial, sameNetNS, ok := containerAdminDialer(c.PID)
		if !ok {
			continue
		}
		if sameNetNS {
			if seenHost {
				continue
			}
			seenHost = true
			targets = append(targets, caddyTarget{
				label:     "宿主机网络 Caddy（" + c.displayName() + "）",
				httpPort:  port,
				adminBase: "http://" + caddyAdminAddr,
			})
			continue
		}
		containerTargets = append(containerTargets, caddyTarget{
			label:     "Docker 容器 " + c.displayName(),
			httpPort:  port,
			adminBase: "http://" + caddyAdminAddr,
			dial:      dial,
		})
	}
	if !seenHost {
		// 将宿主机 Caddy 置于跨命名空间容器探测之前，避免多个慢容器在轮询到宿主机前拖垮探测预算。
		targets = append(targets, caddyTarget{
			label:     "宿主机 Caddy",
			httpPort:  "80",
			adminBase: "http://" + caddyAdminAddr,
		})
	}
	targets = append(targets, containerTargets...)
	return targets
}

func discoverCaddyWithTargets(ctx context.Context, ip string, targets []caddyTarget, sites []localSite) (*caddyBridge, error) {
	totalBudget := 12 * time.Second
	if n := len(targets); n > 2 {
		if expanded := time.Duration(n) * 5 * time.Second; expanded > totalBudget {
			totalBudget = min(expanded, 24*time.Second)
		}
	}
	check, cancel := context.WithTimeout(ctx, totalBudget)
	defer cancel()
	for _, target := range targets {
		if check.Err() != nil {
			return nil, check.Err()
		}
		// 给单个候选目标施加独立探测预算（最多 5 秒），避免单个慢目标耗尽全部候选预算。
		targetCtx, cancelTarget := context.WithTimeout(check, 5*time.Second)
		if _, err := target.inspectServers(targetCtx); err != nil {
			cancelTarget()
			continue
		}
		nonce := make([]byte, 48)
		if _, err := rand.Read(nonce); err != nil {
			cancelTarget()
			return nil, errors.New("无法生成 Caddy 验证预检内容")
		}
		token := base64.RawURLEncoding.EncodeToString(nonce[:24])
		proof := base64.RawURLEncoding.EncodeToString(nonce[24:])
		cleanup, err := target.injectWithCleanupErr(targetCtx, ip, token, proof)
		if err != nil {
			cancelTarget()
			continue
		}
		matched := localSite{}
		for _, site := range sites {
			if site.serves(targetCtx, ip, token, proof) {
				matched = site
				break
			}
		}
		cleanErr := cleanup()
		cancelTarget()
		if cleanErr != nil {
			// 探测阶段撤回失败说明共享 Caddy 处于异常态，绝不继续选用该目标。
			continue
		}
		if matched.httpAddr != "" {
			return &caddyBridge{target: target, site: matched}, nil
		}
	}
	if check.Err() != nil {
		return nil, check.Err()
	}
	return nil, errors.New("未找到可通过本机管理接口临时协作的 Caddy 服务")
}

func (b *caddyBridge) present(ctx context.Context, ip, token, proof string) (func(), error) {
	cleanupErrFn, err := b.presentWithCleanupErr(ctx, ip, token, proof)
	if err != nil {
		return nil, err
	}
	return func() { _ = cleanupErrFn() }, nil
}

func (b *caddyBridge) presentWithCleanupErr(ctx context.Context, ip, token, proof string) (func() error, error) {
	cleanup, err := b.target.injectWithCleanupErr(ctx, ip, token, proof)
	if err != nil {
		return nil, err
	}
	if !b.site.serves(ctx, ip, token, proof) {
		if cleanErr := cleanup(); cleanErr != nil {
			return nil, fmt.Errorf("Caddy 临时验证路由未能从公网 80 端口读回，且撤回配置失败（%v），请核对配置并手动执行 sudo systemctl reload caddy", cleanErr)
		}
		return nil, errors.New("Caddy 临时验证路由未能从公网 80 端口读回，已撤回配置")
	}
	return cleanup, nil
}

// caddySession 在一次 inject/present/cleanup 协作会话内复用单个带 Keep-Alive 且禁用重定向的客户端，
// 既阻断 302/307 误转发配置 JSON，又避免对容器网络命名空间每次请求重建并销毁独立 OS 线程。
type caddySession struct {
	target caddyTarget
	tr     *http.Transport
	client *http.Client
}

func newCaddySession(t caddyTarget) *caddySession {
	tr := &http.Transport{
		DisableKeepAlives:      false,
		DisableCompression:     true,
		MaxIdleConns:           2,
		MaxIdleConnsPerHost:    2,
		IdleConnTimeout:        15 * time.Second,
		MaxResponseHeaderBytes: 16384,
	}
	if t.dial != nil {
		tr.DialContext = t.dial
	}
	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &caddySession{target: t, tr: tr, client: client}
}

func (s *caddySession) close() {
	if s != nil && s.tr != nil {
		s.tr.CloseIdleConnections()
	}
}

func (t caddyTarget) httpClient(timeout time.Duration) *http.Client {
	tr := &http.Transport{
		DisableKeepAlives:      true,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 16384,
	}
	if t.dial != nil {
		tr.DialContext = t.dial
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (t caddyTarget) adminURL(suffix string) string {
	base := t.adminBase
	if base == "" {
		base = "http://" + caddyAdminAddr
	}
	return strings.TrimRight(base, "/") + suffix
}

func (t caddyTarget) inspectServers(ctx context.Context) (map[string]caddyServerMeta, error) {
	sess := newCaddySession(t)
	defer sess.close()
	return sess.inspectServers(ctx)
}

func (s *caddySession) inspectServers(ctx context.Context) (map[string]caddyServerMeta, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, s.target.adminURL("/config/apps/http/servers"), nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("Caddy 管理接口返回状态 %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxCaddyConfigBytes+1))
	if err != nil || len(raw) > maxCaddyConfigBytes {
		return nil, errors.New("Caddy 运行配置超出读取限制")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, errors.New("Caddy 尚未启用 HTTP 服务")
	}
	var servers map[string]caddyServerMeta
	if err := json.Unmarshal(trimmed, &servers); err != nil || len(servers) == 0 {
		return nil, errors.New("Caddy 运行配置不是有效的 HTTP 服务列表")
	}
	return servers, nil
}

func (t caddyTarget) inject(ctx context.Context, ip, token, proof string) (func(), error) {
	cleanupErrFn, err := t.injectWithCleanupErr(ctx, ip, token, proof)
	if err != nil {
		return nil, err
	}
	return func() { _ = cleanupErrFn() }, nil
}

func newCaddyTempIDs() (serverID, routeID string) {
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err != nil {
		suffix := fmt.Sprintf("%x", time.Now().UnixNano())
		return caddyTempServerID + "_" + suffix, caddyTempRouteID + "_" + suffix
	}
	suffix := hex.EncodeToString(buf[:])
	return caddyTempServerID + "_" + suffix, caddyTempRouteID + "_" + suffix
}

func isCaddyTempServerID(name string) bool {
	return name == caddyTempServerID || strings.HasPrefix(name, caddyTempServerID+"_")
}

func isCaddyTempRouteID(id string) bool {
	return id == caddyTempRouteID || strings.HasPrefix(id, caddyTempRouteID+"_")
}

func extractRouteID(raw json.RawMessage) string {
	var hdr struct {
		ID string `json:"@id"`
	}
	if json.Unmarshal(raw, &hdr) != nil {
		return ""
	}
	return hdr.ID
}

func caddyTempRouteURLFor(id string) string {
	return "/id/" + id
}

func (t caddyTarget) injectWithCleanupErr(ctx context.Context, ip, token, proof string) (func() error, error) {
	// 跨账号目录、跨进程按共享 Caddy 目标地址加互斥锁，避免不同账号目录并发签发互相清理在途路由。
	unlockCaddy, lockErr := lockCaddyTarget(t.adminBase)
	if lockErr != nil {
		return nil, lockErr
	}
	sess := newCaddySession(t)
	keepSession := false
	defer func() {
		if !keepSession {
			sess.close()
			unlockCaddy()
		}
	}()

	servers, err := sess.inspectServers(ctx)
	if err != nil {
		return nil, err
	}
	// 已持有共享 Caddy 目标互斥锁：安全清理历史强杀残留的本工具临时项，绝不发无保护的 DELETE .../routes。
	staleCleaned := false
	staleServerNames := make([]string, 0, len(servers))
	for name := range servers {
		if isCaddyTempServerID(name) {
			staleServerNames = append(staleServerNames, name)
		}
	}
	slices.Sort(staleServerNames)
	for _, name := range staleServerNames {
		if err := sess.deletePathWithRetry(ctx, "/config/apps/http/servers/"+url.PathEscape(name)); err != nil {
			return nil, fmt.Errorf("清理 %s 残留临时验证服务失败：%w", t.label, err)
		}
		staleCleaned = true
	}
	staleNames := make([]string, 0, len(servers))
	for name := range servers {
		if !isCaddyTempServerID(name) {
			staleNames = append(staleNames, name)
		}
	}
	slices.Sort(staleNames)
	for _, name := range staleNames {
		meta := servers[name]
		var staleRouteIDs []string
		for _, raw := range meta.Routes {
			if rid := extractRouteID(raw); isCaddyTempRouteID(rid) {
				staleRouteIDs = append(staleRouteIDs, rid)
			}
		}
		for _, rid := range staleRouteIDs {
			if err := sess.deletePathWithRetry(ctx, caddyTempRouteURLFor(rid)); err != nil {
				return nil, fmt.Errorf("清理 %s 残留临时验证路由失败：%w", t.label, err)
			}
			staleCleaned = true
		}
	}
	if staleCleaned {
		servers, err = sess.inspectServers(ctx)
		if err != nil {
			return nil, err
		}
	}
	port := t.httpPort
	if port == "" {
		port = "80"
	}
	tempServerID, tempRouteID := newCaddyTempIDs()
	tempRouteURL := caddyTempRouteURLFor(tempRouteID)
	route := map[string]any{
		"@id": tempRouteID,
		"match": []map[string]any{{
			"host":   []string{ip},
			"method": []string{http.MethodGet},
			"path":   []string{"/.well-known/acme-challenge/" + token},
		}},
		"handle": []map[string]any{{
			"handler":     "static_response",
			"status_code": http.StatusOK,
			"headers":     map[string][]string{"Content-Type": {"application/octet-stream"}},
			"body":        proof,
		}},
		"terminal": true,
	}

	wrapCleanupOnce := func(fn func() error) func() error {
		var (
			once sync.Once
			cerr error
		)
		return func() error {
			once.Do(func() {
				defer unlockCaddy()
				defer sess.close()
				cerr = fn()
			})
			return cerr
		}
	}

	serverName, hasRoutes := findCaddyHTTPServer(servers, ip, port)
	if serverName == "" {
		// 仅配了 HTTPS 域名（例如 :443）时，临时挂接带随机后缀的独立 HTTP 服务；非 80 非同号端口映射时禁用 automatic_https 防干扰同端口域名。
		serverBody := map[string]any{
			"listen": []string{":" + port},
			"routes": []any{route},
		}
		if port != "80" {
			serverBody["automatic_https"] = map[string]any{"disable": true}
		}
		targetPath := "/config/apps/http/servers/" + tempServerID
		if err := sess.sendJSON(ctx, http.MethodPut, targetPath, serverBody); err != nil {
			if shouldRollbackCaddyWrite(err) {
				// 写入超时、取消或网络断开时服务端可能已完成生效，使用可控收尾预算尽力撤回，防止临时服务永久残留。
				if rbErr := sess.deletePathWithRetry(ctx, targetPath); rbErr != nil {
					caddyWarnf("警告：向 %s 临时挂接 80 验证服务失败后回滚撤回失败（%v），请核对配置并手动执行 sudo systemctl reload caddy。", t.label, rbErr)
				}
			}
			return nil, fmt.Errorf("向 %s 临时挂接 80 验证服务失败：%w", t.label, err)
		}
		keepSession = true
		return wrapCleanupOnce(func() error {
			if err := sess.deletePathWithRetry(ctx, targetPath); err != nil {
				caddyWarnf("警告：撤回 %s 临时 80 验证服务失败（%v），请核对配置并手动执行 sudo systemctl reload caddy。", t.label, err)
				return fmt.Errorf("撤回 %s 临时 80 验证服务失败（%w），请核对配置并手动执行 sudo systemctl reload caddy", t.label, err)
			}
			return nil
		}), nil
	}

	escaped := url.PathEscape(serverName)
	routesPath := "/config/apps/http/servers/" + escaped + "/routes"
	if hasRoutes {
		// PUT 到 routes/0 在 Caddy 管理接口中表示在首位插入，不覆盖用户原有任何路由。
		if err := sess.sendJSON(ctx, http.MethodPut, routesPath+"/0", route); err != nil {
			if shouldRollbackCaddyWrite(err) {
				if rbErr := sess.deletePathWithRetry(ctx, tempRouteURL); rbErr != nil {
					caddyWarnf("警告：向 %s 首位插入临时验证路由失败后回滚撤回失败（%v），请核对配置并手动执行 sudo systemctl reload caddy。", t.label, rbErr)
				}
			}
			return nil, fmt.Errorf("向 %s 首位插入临时验证路由失败：%w", t.label, err)
		}
		keepSession = true
		return wrapCleanupOnce(func() error {
			if err := sess.deletePathWithRetry(ctx, tempRouteURL); err != nil {
				caddyWarnf("警告：撤回 %s 临时验证路由失败（%v），请核对配置并手动执行 sudo systemctl reload caddy。", t.label, err)
				return fmt.Errorf("撤回 %s 临时验证路由失败（%w），请核对配置并手动执行 sudo systemctl reload caddy", t.label, err)
			}
			return nil
		}), nil
	}

	if err := sess.sendJSON(ctx, http.MethodPut, routesPath, []any{route}); err != nil {
		if shouldRollbackCaddyWrite(err) {
			_ = sess.cleanupEmptyServerTempRoute(ctx, serverName, tempRouteID)
		}
		return nil, fmt.Errorf("向 %s 写入临时验证路由失败：%w", t.label, err)
	}
	keepSession = true
	return wrapCleanupOnce(func() error {
		return sess.cleanupEmptyServerTempRoute(ctx, serverName, tempRouteID)
	}), nil
}

// cleanupEmptyServerTempRoute 仅按本次随机 @id 删除临时验证路由，绝不向共享 Caddy 发出无乐观锁保护的 DELETE .../routes，
// 保留空数组 [] 以彻底消除检查与删除窗口内误删管理员并发新增业务路由的竞态。
func (s *caddySession) cleanupEmptyServerTempRoute(ctx context.Context, serverName, routeID string) error {
	if err := s.deletePathWithRetry(ctx, caddyTempRouteURLFor(routeID)); err != nil {
		caddyWarnf("警告：撤回 %s 临时验证路由失败（%v），请核对配置并手动执行 sudo systemctl reload caddy。", s.target.label, err)
		return fmt.Errorf("撤回 %s 临时验证路由失败（%w），请核对配置并手动执行 sudo systemctl reload caddy", s.target.label, err)
	}
	_ = serverName
	return nil
}

type caddyHTTPStatusError struct {
	code int
}

func (e caddyHTTPStatusError) Error() string {
	return fmt.Sprintf("状态码 %d", e.code)
}

// shouldRollbackCaddyWrite 仅对明确 4xx 客户端拒绝跳过回滚；超时、取消、网络断开与 5xx 均触发最佳努力撤回。
func shouldRollbackCaddyWrite(err error) bool {
	if err == nil {
		return false
	}
	var st caddyHTTPStatusError
	if errors.As(err, &st) {
		return st.code < 400 || st.code >= 500
	}
	return true
}

func routeHasID(raw json.RawMessage, id string) bool {
	var hdr struct {
		ID string `json:"@id"`
	}
	return json.Unmarshal(raw, &hdr) == nil && hdr.ID == id
}

func caddyTempRouteURL() string {
	return "/id/" + caddyTempRouteID
}

func (s *caddySession) sendJSON(ctx context.Context, method, path string, body any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, method, s.target.adminURL(path), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return caddyHTTPStatusError{code: resp.StatusCode}
	}
	return nil
}

func (s *caddySession) deletePath(path string, reqTimeout time.Duration) error {
	reqCtx, cancel := context.WithTimeout(context.Background(), reqTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodDelete, s.target.adminURL(path), nil)
	if err != nil {
		return err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	return fmt.Errorf("状态码 %d", resp.StatusCode)
}

func (s *caddySession) deletePathWithRetry(outerCtx context.Context, path string) error {
	// 当外层上下文已触发取消（如 SIGTERM 优雅停机）时，缩短单次超时与重试次数，
	// 既保留最小回滚窗口又不无视取消拖死进程退出超过 12 秒。
	attempts := 3
	reqTimeout := 4 * time.Second
	if outerCtx != nil && outerCtx.Err() != nil {
		attempts = 2
		reqTimeout = 1500 * time.Millisecond
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 && caddyCleanupRetryDelay > 0 {
			delay := caddyCleanupRetryDelay * time.Duration(attempt)
			if outerCtx != nil && outerCtx.Err() != nil && delay > 150*time.Millisecond {
				delay = 150 * time.Millisecond
			}
			time.Sleep(delay)
		}
		if err := s.deletePath(path, reqTimeout); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	return lastErr
}

// 查找已经显式监听目标 HTTP 端口的服务名；优先精确匹配公网 IP，其次通配监听。
func findCaddyHTTPServer(servers map[string]caddyServerMeta, ip, port string) (string, bool) {
	names := make([]string, 0, len(servers))
	for name := range servers {
		if isCaddyTempServerID(name) {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)
	var wildcardName string
	var wildcardRoutes bool
	for _, name := range names {
		meta := servers[name]
		for _, raw := range meta.Listen {
			kind := matchCaddyListenPort(raw, ip, port)
			if kind == 2 {
				return name, meta.Routes != nil
			}
			if kind == 1 && wildcardName == "" {
				wildcardName = name
				wildcardRoutes = meta.Routes != nil
			}
		}
	}
	return wildcardName, wildcardRoutes
}

// 返回 2 表示精确绑定该公网 IP，1 表示通配监听目标端口，0 表示不匹配。
// 本包仅面向公网 IPv4 签发短期证书，显式纯 IPv6 监听前缀（tcp6/）不接收 IPv4 流量，直接返回 0。
func matchCaddyListenPort(raw, ip, port string) int {
	addr := strings.TrimSpace(raw)
	lower := strings.ToLower(addr)
	if strings.HasPrefix(lower, "tcp6/") {
		return 0
	}
	for _, prefix := range []string{"tcp/", "tcp4/"} {
		if strings.HasPrefix(lower, prefix) {
			addr = addr[len(prefix):]
			break
		}
	}
	host, p, err := net.SplitHostPort(addr)
	if err != nil || p != port {
		return 0
	}
	switch host {
	case ip:
		return 2
	case "", "0.0.0.0", "::", "*":
		return 1
	default:
		return 0
	}
}
