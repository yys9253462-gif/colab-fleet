package proxycore

import "strings"

// IsCloudMetadataHost 统一订阅、代理、隧道与推理端点的云服务保留主机。
// 是否允许回环和普通内网由不同业务入口另行判断。
func IsCloudMetadataHost(host string) bool {
	clean := strings.TrimRight(strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]")), ".")
	switch clean {
	case "169.254.169.254", "169.254.170.2", "100.100.100.200", "192.0.0.192", "fd00:ec2::254":
		return true
	}
	for _, domain := range []string{
		"metadata", "metadata.google.internal", "metadata.goog", "metadata.nic.google",
		"metadata.nic.internal", "metadata.platformequinix.com", "metadata.packet.net", "instance-data",
		"metadata.azure.internal", "metadata.tencentyun.com", "metadata.tencentcloud.com",
		"metadata.aliyun.com", "metadata.aliyuncs.com", "metadata.alibaba.com",
		"ec2.internal", "compute.internal", "internal.cloudapp.net",
	} {
		if clean == domain || strings.HasSuffix(clean, "."+domain) {
			return true
		}
	}
	return false
}
