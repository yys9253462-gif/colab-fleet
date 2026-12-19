package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// allowLoopbackStubForTest 仅由测试包 init() 打开，允许离线测试中的无部署回环桩绕过节点查库；
// 生产二进制中恒为 false，且彻底避免生产代码导入标准库 testing 包。
var allowLoopbackStubForTest bool

// ResolveEndpoint 满足 gateway.EndpointResolver：自动识别部署监听端口并经 Colab 隧道或自有 SSH 建立本地回环转发。
func (b *colabRuntimeBridge) ResolveEndpoint(ctx context.Context, nodeID, endpointURL, protocol string) (string, error) {
	return b.ResolveEndpointForDeployment(ctx, extractDeploymentHint(endpointURL), nodeID, endpointURL, protocol)
}

// ResolveEndpointForDeployment 按精确部署编号优先解析远端模型端口（防同卡多部署撞端口）并转发至本机回环。
func (b *colabRuntimeBridge) ResolveEndpointForDeployment(ctx context.Context, deploymentID, nodeID, endpointURL, protocol string) (string, error) {
	cacheKey := deploymentID + "|" + nodeID + "|" + protocol + "|" + endpointURL
	forceRefresh := false
	if hit, ok := b.routeCache.get(cacheKey); ok {
		localURL, err := b.forwardResolved(ctx, nodeID, endpointURL, hit)
		if err == nil {
			return localURL, nil
		}
		// 客户端主动取消或请求上下文超时绝非底层共享隧道故障，立即返回错误，严禁误拆健康持久化隧道或清空热路由缓存。
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", err
		}
		if errors.Is(err, colab.ErrTunnelAuth) {
			forceRefresh = true
		}
		// 非调用方取消/超时引起的缓存转发失败时，联动失效路由缓存与旧隧道并推进代际，避免继续复用僵尸连接。
		b.invalidateNodeTunnelAndRoute(nodeID)
	}
	startGen := b.routeCache.gen(nodeID)
	opts, sourceType, err := b.loadTunnelOpts(ctx, nodeID, forceRefresh)
	if err != nil {
		// 仅离线 Go 测试中的无部署回环桩允许没有节点。生产查库失败一律停止转发。
		if allowLoopbackStubForTest && deploymentID == "" && errors.Is(err, sql.ErrNoRows) {
			u, parseErr := url.Parse(strings.TrimSpace(endpointURL))
			if parseErr == nil && u.User == nil && (u.Scheme == "https" || u.Scheme == "http") && net.ParseIP(u.Hostname()).IsLoopback() {
				return strings.TrimRight(u.String(), "/"), nil
			}
		}
		return "", fmt.Errorf("建立节点 %s 远端模型转发隧道失败: %w", nodeID, err)
	}
	remotePort, portErr := b.resolveDeploymentRemotePort(ctx, deploymentID, nodeID, endpointURL, protocol)
	if portErr != nil {
		return "", fmt.Errorf("解析节点 %s 部署远端端口失败: %w", nodeID, portErr)
	}
	if sourceType == "ssh" {
		sshOpts, sshErr := b.loadSSHDirectOpts(ctx, nodeID)
		if sshErr != nil {
			return "", sshErr
		}
		localURL, fErr := b.tunnels.EnsureForwardSSH(ctx, sshOpts, remotePort)
		if fErr != nil {
			return "", fErr
		}
		b.routeCache.putIfGen(cacheKey, nodeID, startGen, resolvedRoute{sourceType: "ssh", sshOpts: sshOpts, remotePort: remotePort})
		return strings.TrimRight(localURL, "/"), nil
	}
	if sourceType == "colab" {
		if !canOpenColabTunnel(opts) {
			// 云端节点缺失隧道凭据或代理地址时严禁回退未校验 endpointURL，必须显式报错拦截。
			return "", fmt.Errorf("云端节点 %s 缺少有效的隧道凭据或代理地址，无法建立转发隧道", nodeID)
		}
		localURL, activeOpts, writeGen, fErr := b.ensureColabForwardWithRefreshGen(ctx, nodeID, opts, startGen, remotePort, b.tunnels.EnsureForward, b.loadTunnelOpts)
		if fErr != nil {
			return "", fErr
		}
		if canOpenColabTunnel(activeOpts) {
			b.routeCache.putIfGen(cacheKey, nodeID, writeGen, resolvedRoute{sourceType: "colab", opts: activeOpts, remotePort: remotePort})
		}
		return strings.TrimRight(localURL, "/"), nil
	}
	return "", fmt.Errorf("节点 %s 的推理连接类型未受支持", nodeID)
}

// ensureColabForwardWithRefresh 使用当前隧道参数建立转发；遇到代理令牌失效（ErrTunnelAuth）时强制刷新凭据重试，
// 建连成功后返回刷新后的有效隧道参数，确保调用方写入路由缓存的不是已过期旧凭据。
func (b *colabRuntimeBridge) ensureColabForwardWithRefresh(
	ctx context.Context,
	nodeID string,
	opts colab.TunnelConnectOptions,
	remotePort int,
	ensureForward func(context.Context, colab.TunnelConnectOptions, int) (string, error),
	reloadOpts func(context.Context, string, bool) (colab.TunnelConnectOptions, string, error),
) (string, colab.TunnelConnectOptions, error) {
	localURL, activeOpts, _, err := b.ensureColabForwardWithRefreshGen(ctx, nodeID, opts, b.routeCache.gen(nodeID), remotePort, ensureForward, reloadOpts)
	return localURL, activeOpts, err
}

func (b *colabRuntimeBridge) ensureColabForwardWithRefreshGen(
	ctx context.Context,
	nodeID string,
	opts colab.TunnelConnectOptions,
	startGen uint64,
	remotePort int,
	ensureForward func(context.Context, colab.TunnelConnectOptions, int) (string, error),
	reloadOpts func(context.Context, string, bool) (colab.TunnelConnectOptions, string, error),
) (string, colab.TunnelConnectOptions, uint64, error) {
	writeGen := startGen
	localURL, fErr := ensureForward(ctx, opts, remotePort)
	if fErr != nil && errors.Is(fErr, colab.ErrTunnelAuth) {
		b.invalidateNodeTunnelAndRoute(nodeID)
		freshGen := b.routeCache.gen(nodeID)
		freshOpts, _, rErr := reloadOpts(ctx, nodeID, true)
		if rErr != nil {
			return "", opts, writeGen, errors.Join(fErr, fmt.Errorf("刷新运行时代理令牌失败: %w", rErr))
		}
		if !canOpenColabTunnel(freshOpts) {
			return "", opts, writeGen, errors.Join(fErr, errors.New("刷新后仍缺少有效的运行时代理凭据"))
		}
		localURL, fErr = ensureForward(ctx, freshOpts, remotePort)
		if fErr == nil {
			opts = freshOpts
			writeGen = freshGen
		}
	}
	return localURL, opts, writeGen, fErr
}

// forwardResolved 用缓存的隧道参数与远端端口直接建立或复用转发（跳过每请求 3~6 次数据库读取与解密）。
func (b *colabRuntimeBridge) forwardResolved(ctx context.Context, nodeID, endpointURL string, r resolvedRoute) (string, error) {
	var localURL string
	var err error
	if r.sourceType == "ssh" {
		localURL, err = b.tunnels.EnsureForwardSSH(ctx, r.sshOpts, r.remotePort)
	} else {
		localURL, err = b.tunnels.EnsureForward(ctx, r.opts, r.remotePort)
	}
	if err != nil {
		return "", err
	}
	return strings.TrimRight(localURL, "/"), nil
}

func (b *colabRuntimeBridge) resolveDeploymentRemotePort(ctx context.Context, deploymentID, nodeID, endpointURL, protocol string) (int, error) {
	var paramsRaw string
	if depID := strings.TrimSpace(deploymentID); depID != "" {
		err := b.store.Reader().QueryRowContext(
			ctx,
			`SELECT COALESCE(params_json, '{}') FROM recipe_deployments WHERE id = ? AND node_id = ? LIMIT 1`,
			depID, nodeID,
		).Scan(&paramsRaw)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return 0, fmt.Errorf("节点 %s 上不存在部署 %s，拒绝串连其他部署端口", nodeID, depID)
			}
			return 0, fmt.Errorf("查询部署 %s 远端端口配置失败: %w", depID, err)
		}
	} else {
		// 仅按当前请求协议精准匹配活跃部署，禁止跨协议无过滤兜底错路由至其他模态端口；
		// 数据库异常与上下文取消必须显式报错，绝不静默回退并污染 15 秒路由缓存。
		err := b.store.Reader().QueryRowContext(
			ctx,
			`SELECT COALESCE(params_json, '{}') FROM recipe_deployments
			 WHERE node_id = ? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`) AND LOWER(gateway_protocol) = LOWER(?)
			 ORDER BY created_at DESC LIMIT 1`,
			nodeID, strings.TrimSpace(protocol),
		).Scan(&paramsRaw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("按协议 %s 查询节点 %s 部署端口失败: %w", strings.TrimSpace(protocol), nodeID, err)
		}
	}
	if strings.TrimSpace(paramsRaw) != "" {
		var params map[string]any
		if json.Unmarshal([]byte(paramsRaw), &params) == nil {
			for _, key := range []string{"port", "service_port", "listen_port", "server_port"} {
				if p := parseAnyPort(params[key]); p > 0 {
					return p, nil
				}
			}
		}
	}
	if u, uErr := url.Parse(strings.TrimSpace(endpointURL)); uErr == nil && u.Port() != "" {
		if p, pErr := strconv.Atoi(u.Port()); pErr == nil && p > 0 && p <= 65535 && p != 8080 && p != 443 && p != 80 && p != 22 {
			return p, nil
		}
	}
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "openai-image", "image", "images":
		return 8188, nil
	case "openai-video", "video", "videos":
		return 8200, nil
	case "openai-audio", "audio", "audio-speech", "audio-transcriptions":
		return 8090, nil
	default:
		return 8000, nil
	}
}

func extractDeploymentHint(endpointURL string) string {
	u, err := url.Parse(strings.TrimSpace(endpointURL))
	if err != nil {
		return ""
	}
	if dep := strings.TrimSpace(u.Query().Get("deployment_id")); dep != "" {
		return dep
	}
	if strings.HasPrefix(u.Fragment, "dep=") {
		return strings.TrimSpace(strings.TrimPrefix(u.Fragment, "dep="))
	}
	return ""
}

func parseAnyPort(v any) int {
	switch t := v.(type) {
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) || math.Trunc(t) != t {
			return 0
		}
		if p := int(t); p >= 1 && p <= 65535 {
			return p
		}
	case int:
		if t >= 1 && t <= 65535 {
			return t
		}
	case string:
		if p, err := strconv.Atoi(strings.TrimSpace(t)); err == nil && p >= 1 && p <= 65535 {
			return p
		}
	}
	return 0
}
