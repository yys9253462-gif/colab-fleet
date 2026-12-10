// 包 proxycore 的轻量级按需 sing-box 注册表（零入站监听、不引入 tor/grpc/daemon 等无关重型组件）。
package proxycore

import (
	"context"

	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter/certificate"
	"github.com/sagernet/sing-box/adapter/endpoint"
	"github.com/sagernet/sing-box/adapter/inbound"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/adapter/service"
	"github.com/sagernet/sing-box/dns"
	"github.com/sagernet/sing-box/dns/transport/local"
	"github.com/sagernet/sing-box/protocol/anytls"
	"github.com/sagernet/sing-box/protocol/direct"
	sbhttp "github.com/sagernet/sing-box/protocol/http"
	"github.com/sagernet/sing-box/protocol/shadowsocks"
	"github.com/sagernet/sing-box/protocol/socks"
	"github.com/sagernet/sing-box/protocol/trojan"
	"github.com/sagernet/sing-box/protocol/vless"
	"github.com/sagernet/sing-box/protocol/vmess"
)

func buildBoxContext(ctx context.Context) context.Context {
	outReg := outbound.NewRegistry()
	direct.RegisterOutbound(outReg)
	socks.RegisterOutbound(outReg)
	sbhttp.RegisterOutbound(outReg)
	vless.RegisterOutbound(outReg)
	vmess.RegisterOutbound(outReg)
	trojan.RegisterOutbound(outReg)
	shadowsocks.RegisterOutbound(outReg)
	anytls.RegisterOutbound(outReg)
	registerQUICOutbounds(outReg)

	dnsReg := dns.NewTransportRegistry()
	local.RegisterTransport(dnsReg)

	return box.Context(
		ctx,
		inbound.NewRegistry(),
		outReg,
		endpoint.NewRegistry(),
		dnsReg,
		service.NewRegistry(),
		certificate.NewRegistry(),
	)
}
