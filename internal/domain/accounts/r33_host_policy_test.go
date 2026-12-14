package accounts

import "testing"

func TestR33ProxyHostPolicy(t *testing.T) {
	for _, host := range []string{"192.0.0.192", "metadata.aliyuncs.com"} {
		if _, err := validateProxyURL("http://" + host); err == nil {
			t.Error("保留地址校验缺失")
		}
	}
}
