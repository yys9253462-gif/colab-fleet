//go:build with_quic

// 包 proxycore 在启用 with_quic 构建标签时注册原生 Hysteria2 与 TUIC 出站协议。
package proxycore

import (
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/protocol/hysteria2"
	"github.com/sagernet/sing-box/protocol/tuic"
)

func registerQUICOutbounds(registry *outbound.Registry) {
	hysteria2.RegisterOutbound(registry)
	tuic.RegisterOutbound(registry)
}
