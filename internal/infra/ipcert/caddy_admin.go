package ipcert

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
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
		targets = append(targets, caddyTarget{
			label:     "Docker 容器 " + c.displayName(),
			httpPort:  port,
			adminBase: "http://" + caddyAdminAddr,
			dial:      dial,
		})
	}
	if !seenHost {
		targets = append(targets, caddyTarget{
			label:     "宿主机 Caddy",
			httpPort:  "80",
			adminBase: "http://" + caddyAdminAddr,
		})
	}
	return targets
}

func discoverCaddyWithTargets(ctx context.Context, ip string, targets []caddyTarget, sites []localSite) (*caddyBridge, error) {
	check, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	for _, target := range targets {
		if check.Err() != nil {
			return nil, check.Err()
		}
		if _, err := target.inspectServers(check); err != nil {
			continue
		}
		nonce := make([]byte, 48)
		if _, err := rand.Read(nonce); err != nil {
			return nil, errors.New("无法生成 Caddy 验证预检内容")
		}
		token := base64.RawURLEncoding.EncodeToString(nonce[:24])
		proof := base64.RawURLEncoding.EncodeToString(nonce[24:])
		cleanup, err := target.inject(check, ip, token, proof)
		if err != nil {
			continue
		}
		matched := localSite{}
		for _, site := range sites {
			if site.serves(check, ip, token, proof) {
				matched = site
				break
			}
		}
		cleanup()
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
	cleanup, err := b.target.inject(ctx, ip, token, proof)
	if err != nil {
		return nil, err
	}
	if !b.site.serves(ctx, ip, token, proof) {
		cleanup()
		return nil, errors.New("Caddy 临时验证路由未能从公网 80 端口读回，已撤回配置")
	}
	return cleanup, nil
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
	return &http.Client{Timeout: timeout, Transport: tr}
}

func (t caddyTarget) adminURL(suffix string) string {
	base := t.adminBase
	if base == "" {
		base = "http://" + caddyAdminAddr
	}
	return strings.TrimRight(base, "/") + suffix
}

func (t caddyTarget) inspectServers(ctx context.Context) (map[string]caddyServerMeta, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, t.adminURL("/config/apps/http/servers"), nil)
	if err != nil {
		return nil, err
	}
	resp, err := t.httpClient(2 * time.Second).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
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
	servers, err := t.inspectServers(ctx)
	if err != nil {
		return nil, err
	}
	// 若上次运行被强杀残留了本工具专属临时项，先清理自身标识再重新挂载，绝不碰用户配置。
	staleCleaned := false
	if _, exists := servers[caddyTempServerID]; exists {
		if err := t.deletePathWithRetry("/config/apps/http/servers/" + caddyTempServerID); err != nil {
			return nil, fmt.Errorf("清理 %s 残留临时验证服务失败：%w", t.label, err)
		}
		staleCleaned = true
	}
	staleNames := make([]string, 0, len(servers))
	for name := range servers {
		if name != caddyTempServerID {
			staleNames = append(staleNames, name)
		}
	}
	slices.Sort(staleNames)
	for _, name := range staleNames {
		meta := servers[name]
		hasTemp := false
		for _, raw := range meta.Routes {
			if routeHasID(raw, caddyTempRouteID) {
				hasTemp = true
				break
			}
		}
		if !hasTemp {
			continue
		}
		if err := t.deletePathWithRetry(caddyTempRouteURL()); err != nil {
			return nil, fmt.Errorf("清理 %s 残留临时验证路由失败：%w", t.label, err)
		}
		staleCleaned = true
		if len(meta.Routes) == 1 {
			// 删后先复核当前服务列表，仅当确认路由数组已为空时再删除 routes 字段，避免误删并发新增的用户业务路由。
			current, inspectErr := t.inspectServers(ctx)
			if inspectErr != nil {
				return nil, fmt.Errorf("复核 %s 残留空路由字段失败：%w", t.label, inspectErr)
			}
			if srv, ok := current[name]; ok && srv.Routes != nil && len(srv.Routes) == 0 {
				routesPath := "/config/apps/http/servers/" + url.PathEscape(name) + "/routes"
				if err := t.deletePathWithRetry(routesPath); err != nil {
					return nil, fmt.Errorf("清理 %s 残留空路由字段失败：%w", t.label, err)
				}
			}
		}
		break
	}
	if staleCleaned {
		servers, err = t.inspectServers(ctx)
		if err != nil {
			return nil, err
		}
	}
	port := t.httpPort
	if port == "" {
		port = "80"
	}
	route := map[string]any{
		"@id": caddyTempRouteID,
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

	serverName, hasRoutes := findCaddyHTTPServer(servers, ip, port)
	if serverName == "" {
		// 仅配了 HTTPS 域名（例如 :443）时，临时挂接最小 HTTP 服务；Caddy 会自动保留所有域名的 HTTPS 跳转。
		serverBody := map[string]any{
			"listen": []string{":" + port},
			"routes": []any{route},
		}
		targetPath := "/config/apps/http/servers/" + caddyTempServerID
		if err := t.sendJSON(ctx, http.MethodPut, targetPath, serverBody); err != nil {
			if shouldRollbackCaddyWrite(err) {
				// 写入超时、取消或网络断开时服务端可能已完成生效，使用独立短超时尽力撤回，防止临时服务永久残留。
				if rbErr := t.deletePathWithRetry(targetPath); rbErr != nil {
					caddyWarnf("警告：向 %s 临时挂接 80 验证服务失败后回滚撤回失败（%v），请核对配置并手动执行 sudo systemctl reload caddy。", t.label, rbErr)
				}
			}
			return nil, fmt.Errorf("向 %s 临时挂接 80 验证服务失败：%w", t.label, err)
		}
		return sync.OnceFunc(func() {
			if err := t.deletePathWithRetry(targetPath); err != nil {
				caddyWarnf("警告：撤回 %s 临时 80 验证服务失败（%v），请核对配置并手动执行 sudo systemctl reload caddy。", t.label, err)
			}
		}), nil
	}

	escaped := url.PathEscape(serverName)
	routesPath := "/config/apps/http/servers/" + escaped + "/routes"
	if hasRoutes {
		// PUT 到 routes/0 在 Caddy 管理接口中表示在首位插入，不覆盖用户原有任何路由。
		if err := t.sendJSON(ctx, http.MethodPut, routesPath+"/0", route); err != nil {
			if shouldRollbackCaddyWrite(err) {
				if rbErr := t.deletePathWithRetry(caddyTempRouteURL()); rbErr != nil {
					caddyWarnf("警告：向 %s 首位插入临时验证路由失败后回滚撤回失败（%v），请核对配置并手动执行 sudo systemctl reload caddy。", t.label, rbErr)
				}
			}
			return nil, fmt.Errorf("向 %s 首位插入临时验证路由失败：%w", t.label, err)
		}
		return sync.OnceFunc(func() {
			if err := t.deletePathWithRetry(caddyTempRouteURL()); err != nil {
				caddyWarnf("警告：撤回 %s 临时验证路由失败（%v），请核对配置并手动执行 sudo systemctl reload caddy。", t.label, err)
			}
		}), nil
	}

	if err := t.sendJSON(ctx, http.MethodPut, routesPath, []any{route}); err != nil {
		if shouldRollbackCaddyWrite(err) {
			t.cleanupEmptyServerTempRoute(serverName, routesPath)
		}
		return nil, fmt.Errorf("向 %s 写入临时验证路由失败：%w", t.label, err)
	}
	return sync.OnceFunc(func() {
		t.cleanupEmptyServerTempRoute(serverName, routesPath)
	}), nil
}

// cleanupEmptyServerTempRoute 撤回挂在空路由服务上的临时验证路由，并在删后复核确认路由为空时移除空 routes 字段。
func (t caddyTarget) cleanupEmptyServerTempRoute(serverName, routesPath string) {
	if err := t.deletePathWithRetry(caddyTempRouteURL()); err != nil {
		caddyWarnf("警告：撤回 %s 临时验证路由失败（%v），请核对配置并手动执行 sudo systemctl reload caddy。", t.label, err)
		return
	}
	checkCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	current, err := t.inspectServers(checkCtx)
	if err != nil {
		caddyWarnf("警告：已删除 %s 临时验证路由，但复核空路由字段失败（%v）；如遇域名绑定提示配置漂移，请执行 sudo systemctl reload caddy。", t.label, err)
		return
	}
	if srv, ok := current[serverName]; ok && srv.Routes != nil && len(srv.Routes) == 0 {
		if err := t.deletePathWithRetry(routesPath); err != nil {
			caddyWarnf("警告：已删除 %s 临时验证路由，但清理空 routes 字段失败（%v），可能与磁盘配置产生漂移；请手动执行 sudo systemctl reload caddy。", t.label, err)
		}
	}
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

func (t caddyTarget) sendJSON(ctx context.Context, method, path string, body any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, method, t.adminURL(path), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.httpClient(3 * time.Second).Do(req)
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

func (t caddyTarget) deletePath(path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.adminURL(path), nil)
	if err != nil {
		return err
	}
	resp, err := t.httpClient(4 * time.Second).Do(req)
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

func (t caddyTarget) deletePathWithRetry(path string) error {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 && caddyCleanupRetryDelay > 0 {
			time.Sleep(caddyCleanupRetryDelay * time.Duration(attempt))
		}
		if err := t.deletePath(path); err == nil {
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
		if name == caddyTempServerID {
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
				return name, len(meta.Routes) > 0
			}
			if kind == 1 && wildcardName == "" {
				wildcardName = name
				wildcardRoutes = len(meta.Routes) > 0
			}
		}
	}
	return wildcardName, wildcardRoutes
}

// 返回 2 表示精确绑定该公网 IP，1 表示通配监听目标端口，0 表示不匹配。
func matchCaddyListenPort(raw, ip, port string) int {
	addr := strings.TrimSpace(raw)
	for _, prefix := range []string{"tcp/", "tcp4/", "tcp6/"} {
		if trimmed, ok := strings.CutPrefix(addr, prefix); ok {
			addr = trimmed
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
