package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// ResolveEndpoint 满足 gateway.EndpointResolver：自动识别部署监听端口并经 Colab 隧道或自有 SSH 建立本地回环转发。
func (b *colabRuntimeBridge) ResolveEndpoint(ctx context.Context, nodeID, endpointURL, protocol string) (string, error) {
	return b.ResolveEndpointForDeployment(ctx, extractDeploymentHint(endpointURL), nodeID, endpointURL, protocol)
}

// ResolveEndpointForDeployment 按精确部署编号优先解析远端模型端口（防同卡多部署撞端口）并转发至本机回环。
func (b *colabRuntimeBridge) ResolveEndpointForDeployment(ctx context.Context, deploymentID, nodeID, endpointURL, protocol string) (string, error) {
	cacheKey := deploymentID + "|" + nodeID + "|" + protocol + "|" + endpointURL
	if hit, ok := b.routeCache.get(cacheKey); ok {
		if localURL, err := b.forwardResolved(ctx, nodeID, endpointURL, hit); err == nil {
			return localURL, nil
		}
		// 缓存转发失败时联动失效路由缓存与旧隧道并推进代际，避免继续复用僵尸连接。
		b.invalidateNodeTunnelAndRoute(nodeID)
	}
	startGen := b.routeCache.gen(nodeID)
	opts, sourceType, err := b.loadTunnelOpts(ctx, nodeID, false)
	if err != nil {
		cleanFallback := strings.TrimRight(strings.TrimSpace(endpointURL), "/")
		// 仅当目标节点确实是离线/测试静态外部直连 URL（非缺失隧道的 colab/ssh 节点）才允许原样回退；严禁吞错返回空地址！
		if cleanFallback != "" && sourceType != "colab" && sourceType != "ssh" &&
			(strings.HasPrefix(cleanFallback, "http://") || strings.HasPrefix(cleanFallback, "https://")) {
			return cleanFallback, nil
		}
		return "", fmt.Errorf("建立节点 %s 远端模型转发隧道失败: %w", nodeID, err)
	}
	remotePort := b.resolveDeploymentRemotePort(ctx, deploymentID, nodeID, endpointURL, protocol)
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
	cleanFallback := strings.TrimRight(strings.TrimSpace(endpointURL), "/")
	if cleanFallback != "" && (strings.HasPrefix(cleanFallback, "http://") || strings.HasPrefix(cleanFallback, "https://")) {
		return cleanFallback, nil
	}
	return "", fmt.Errorf("节点 %s 缺少合法的直连推理端点", nodeID)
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
		if freshOpts, _, rErr := reloadOpts(ctx, nodeID, true); rErr == nil && canOpenColabTunnel(freshOpts) {
			localURL, fErr = ensureForward(ctx, freshOpts, remotePort)
			if fErr == nil {
				opts = freshOpts
				writeGen = freshGen
			}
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

func (b *colabRuntimeBridge) resolveDeploymentRemotePort(ctx context.Context, deploymentID, nodeID, endpointURL, protocol string) int {
	var paramsRaw string
	if depID := strings.TrimSpace(deploymentID); depID != "" {
		_ = b.store.Reader().QueryRowContext(
			ctx,
			`SELECT COALESCE(params_json, '{}') FROM recipe_deployments WHERE id = ? AND node_id = ? LIMIT 1`,
			depID, nodeID,
		).Scan(&paramsRaw)
	}
	if strings.TrimSpace(paramsRaw) == "" {
		err := b.store.Reader().QueryRowContext(
			ctx,
			`SELECT COALESCE(params_json, '{}') FROM recipe_deployments
			 WHERE node_id = ? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`) AND LOWER(gateway_protocol) = LOWER(?)
			 ORDER BY created_at DESC LIMIT 1`,
			nodeID, strings.TrimSpace(protocol),
		).Scan(&paramsRaw)
		if err != nil {
			_ = b.store.Reader().QueryRowContext(
				ctx,
				`SELECT COALESCE(params_json, '{}') FROM recipe_deployments
				 WHERE node_id = ? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)
				 ORDER BY created_at DESC LIMIT 1`,
				nodeID,
			).Scan(&paramsRaw)
		}
	}
	if strings.TrimSpace(paramsRaw) != "" {
		var params map[string]any
		if json.Unmarshal([]byte(paramsRaw), &params) == nil {
			for _, key := range []string{"port", "service_port", "listen_port", "server_port"} {
				if p := parseAnyPort(params[key]); p > 0 {
					return p
				}
			}
		}
	}
	if u, uErr := url.Parse(strings.TrimSpace(endpointURL)); uErr == nil && u.Port() != "" {
		if p, pErr := strconv.Atoi(u.Port()); pErr == nil && p > 0 && p != 8080 && p != 443 && p != 80 && p != 22 {
			return p
		}
	}
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "openai-image", "image", "images":
		return 8188
	case "openai-video", "video", "videos":
		return 8200
	case "openai-audio", "audio", "audio-speech", "audio-transcriptions":
		return 8090
	default:
		return 8000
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
