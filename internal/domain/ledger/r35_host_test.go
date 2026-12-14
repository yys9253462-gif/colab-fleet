package ledger

import "testing"

func TestR35LedgerReservedHosts(t *testing.T) {
	for _, h := range []string{"metadata.nic.google", "metadata.platformequinix.com", "metadata.aliyuncs.com", "demo.compute.internal"} {
		if !isCloudMetadataProxyHost(h) {
			t.Error("保留域名未拒绝", h)
		}
	}
}
