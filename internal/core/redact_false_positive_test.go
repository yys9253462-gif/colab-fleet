package core

import "testing"

// 统一脱敏不能改写普通文本，否则导出的配方模板、环境变量和日志会被破坏。
func TestRedactSecretsKeepsOrdinaryText(t *testing.T) {
	for _, s := range []string{
		"export HF_HUB_OFFLINE=1",
		"HF_HUB_ENABLE_HF_TRANSFER=1 HF_DATASETS_CACHE=/tmp/cache",
		"a basic workflow for beginners",
		"from huggingface_hub import hf_hub_download",
		"Basic authentication is disabled",
		"bearer of bad news",
	} {
		if got := RedactSecrets(s); got != s {
			t.Errorf("普通文本被改写：%q => %q", s, got)
		}
	}
	for _, s := range []string{
		"Authorization: Bearer eyJhbGciOi.abc123",
		"Authorization: Basic dXNlcjpwYXNzd29yZA==",
		"token hf_abcdefghijklmnopqrstuvwxyz0123456789",
	} {
		if got := RedactSecrets(s); got == s {
			t.Errorf("凭据未脱敏：%q", s)
		}
	}
}
