//go:build !with_quic

// 包 proxycore 在未启用 with_quic 构建标签时为 Hysteria2 与 TUIC 注册明确存根，保证默认编译畅通。
package proxycore

import (
	"context"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
)

func registerQUICOutbounds(registry *outbound.Registry) {
	outbound.Register[option.Hysteria2OutboundOptions](registry, C.TypeHysteria2, func(_ context.Context, _ adapter.Router, _ log.ContextLogger, _ string, _ option.Hysteria2OutboundOptions) (adapter.Outbound, error) {
		return nil, C.ErrQUICNotIncluded
	})
	outbound.Register[option.TUICOutboundOptions](registry, C.TypeTUIC, func(_ context.Context, _ adapter.Router, _ log.ContextLogger, _ string, _ option.TUICOutboundOptions) (adapter.Outbound, error) {
		return nil, C.ErrQUICNotIncluded
	})
}
