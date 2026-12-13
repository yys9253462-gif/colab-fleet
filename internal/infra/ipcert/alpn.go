package ipcert

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"

	"golang.org/x/crypto/acme"
)

// RFC 8738 §6：验证 IPv4 时 SNI 是反向域名，但临时证书的 SAN 必须是原始 IP。
// 只响应本轮挑战，不接受普通网站连接、混合协议或其他 SNI。
func alpnListener(client *acme.Client, ln net.Listener, ip, token string) (net.Listener, error) {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is4() {
		return nil, errors.New("TLS-ALPN-01 只接受 IPv4 地址")
	}
	octets := addr.As4()
	sni := fmt.Sprintf("%d.%d.%d.%d.in-addr.arpa", octets[3], octets[2], octets[1], octets[0])
	cert, err := client.TLSALPN01ChallengeCert(token, ip)
	if err != nil {
		return nil, errors.New("无法生成 TLS-ALPN-01 临时验证证书")
	}
	return tls.NewListener(ln, &tls.Config{
		MinVersion: tls.VersionTLS12, SessionTicketsDisabled: true,
		NextProtos: []string{acme.ALPNProto},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if !strings.EqualFold(hello.ServerName, sni) || len(hello.SupportedProtos) != 1 || hello.SupportedProtos[0] != acme.ALPNProto {
				return nil, errors.New("不是当前 IP 的 TLS-ALPN-01 验证请求")
			}
			return &cert, nil
		},
	}), nil
}
