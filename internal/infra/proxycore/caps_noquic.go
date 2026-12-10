//go:build !with_quic

// 包 proxycore 提供星穹算力台二代原生内嵌代理内核、全格式订阅解析与纵深安全防线。
package proxycore

// HasQUICSupport 指示当前二进制编译是否启用了 with_quic 特性标签（支持 Hysteria2/TUIC）。
const HasQUICSupport = false
