// 本文件验证第 4 轮账号出口代理拉黑全部云元数据地址（含混淆数值写法）同时放行合法本机代理。
package accounts

import "testing"

func TestR4AccountProxyURLBlocksCloudMetadata(t *testing.T) {
	for _, bad := range []string{
		"http://169.254.169.254:80",
		"http://100.100.100.200:80",
		"http://metadata.google.internal:80",
		"http://metadata.goog:80",
		"http://[fd00:ec2::254]:80",
		"http://0xa9fea9fe:80",
		"http://2852039166:80",
	} {
		if _, err := validateProxyURL(bad); err == nil {
			t.Fatalf("账号出口代理必须拦截云元数据地址 %s", bad)
		}
	}
	if clean, err := validateProxyURL("http://127.0.0.1:7890"); err != nil || clean != "http://127.0.0.1:7890" {
		t.Fatalf("合法本机代理不应被误拦: clean=%q err=%v", clean, err)
	}
}
