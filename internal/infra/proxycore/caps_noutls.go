//go:build !with_utls

// 包 proxycore 提供星穹算力台二代原生内嵌代理内核、全格式订阅解析与纵深安全防线。
package proxycore

// HasUTLSSupport 指示当前二进制编译是否启用了 with_utls 特性标签（支持 uTLS 与 Reality 指纹伪装）。
const HasUTLSSupport = false
