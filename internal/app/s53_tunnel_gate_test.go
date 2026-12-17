package app

import (
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// S53 P1-13：没有会话名的官方 CLI 实例不能视为可开隧道。
func TestS53P1_13CanOpenTunnelRequiresCLISessionName(t *testing.T) {
	profile := &colab.CLIProfile{}
	if canOpenColabTunnel(colab.TunnelConnectOptions{CLIProfile: profile}) {
		t.Fatal("无会话名的 CLI 实例被判为可开隧道")
	}
	if !canOpenColabTunnel(colab.TunnelConnectOptions{CLIProfile: profile, CLISessionName: "nexus-a"}) {
		t.Fatal("有会话名的 CLI 实例被拒")
	}
	if !canOpenColabTunnel(colab.TunnelConnectOptions{ProxyURL: "https://x", ProxyToken: "t"}) {
		t.Fatal("网页实例凭据完整却被拒")
	}
}
