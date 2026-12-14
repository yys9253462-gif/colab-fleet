package app

import (
	"context"
	"log/slog"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// 官方 A100 分配回执未区分物理显存，不能把目录默认的 40 GB 当成实测值。
func allocationHardwareSpec(spec colab.GPUSpec) colab.GPUSpec {
	if spec.Accelerator == "A100" {
		spec.Label, spec.VRAMGB = "A100", 0
	}
	return spec
}

func (b *colabRuntimeBridge) measureAllocatedA100(ctx context.Context, req racer.AllocateRequest, profile *colab.CLIProfile, result *racer.AllocateResult) {
	if b.tunnels == nil || ctx.Err() != nil {
		return
	}
	expires, _ := parseRFC3339Flexible(result.ProxyTokenExpiresAt)
	opts := colab.TunnelConnectOptions{
		NodeID: result.RuntimeID, RuntimeID: result.ColabEndpoint, CLIProfile: profile,
		CLISessionName: result.CLISessionName, PublicV1Beta: result.PublicV1Beta,
		ProxyURL: result.ProxyURL, ProxyToken: result.ProxyToken, ProxyTokenExpiresAt: expires,
		SSHUser: "root", DialContext: colab.DialContextFunc(req.DialContext),
	}
	if profile == nil && req.DialContext == nil {
		outboundProxy, pErr := b.resolveDefaultProxyForAccount(ctx, req.AccountID)
		if pErr != nil {
			slog.Warn("解析 A100 显存探测出口代理失败，已跳过实测避免直连谷歌", "account_id", req.AccountID, "error", colab.RedactSecrets(pErr.Error()))
			return
		}
		opts.OutboundProxyURL = outboundProxy
	}
	// 入池会分配正式节点编号。临时隧道在本次核对返回时即关闭。
	defer b.tunnels.InvalidateNode(opts.NodeID)
	applyA100Telemetry(result, b.readColabTelemetry(ctx, opts))
}

func applyA100Telemetry(result *racer.AllocateResult, device *colab.NodeTelemetry) {
	if device == nil {
		return
	}
	name := strings.ToUpper(device.GPUName)
	if !strings.Contains(name, "A100") {
		return
	}
	gb := device.VRAMTotalGB
	// CUDA 驱动预留少量显存。只有落在完整 40G/80G 卡区间、且与型号相符时才分档。
	switch {
	case gb >= 36 && gb <= 41 && !strings.Contains(name, "80GB"):
		result.GPUType = "A100-40GB"
	case gb >= 72 && gb <= 81 && !strings.Contains(name, "40GB"):
		result.GPUType = "A100-80GB"
	default:
		return
	}
	result.VRAMTotalGB, result.VerifiedVRAMGB = gb, gb
}
