package proxycore

import "testing"

func TestR35SubReservedHosts(t *testing.T) {
	for _, h := range []string{"metadata.nic.google", "metadata.platformequinix.com", "metadata.aliyuncs.com", "demo.compute.internal"} {
		if ValidateServerSafe(h) == nil {
			t.Error("保留域名未拒绝", h)
		}
	}
}
