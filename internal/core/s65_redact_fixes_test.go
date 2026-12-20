// 本文件为 S65 核心凭据脱敏修复的先红后绿回归测试（S64-A32-02、S64-A32-03）。
package core

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestS65RedactSecretsForBackupMasksQuotedLiteralCredentials(t *testing.T) {
	// S64-A32-02：工作台执行历史直接调用 RedactSecretsForBackup，带引号的真实凭据字面量绝不可明文逃逸。
	input := strings.Join([]string{
		`export client_secret="FAKE-CS-QUOTED-9901"`,
		`secret='FAKE-SEC-SINGLE-9902'`,
		`access_token="FAKE-AT-DOUBLE-9903"`,
		`api_key="FAKE-AK-DOUBLE-9904"`,
		`refresh_token='FAKE-RT-SINGLE-9905'`,
		// 同时必须保留对 Shell 标准环境变量占位与空引号的豁免。
		`export client_secret="$CLIENT_SECRET"`,
		`export api_key="${API_KEY}"`,
		`export secret=""`,
	}, "\n")

	got := RedactSecretsForBackup(input)
	for _, leaked := range []string{
		"FAKE-CS-QUOTED-9901",
		"FAKE-SEC-SINGLE-9902",
		"FAKE-AT-DOUBLE-9903",
		"FAKE-AK-DOUBLE-9904",
		"FAKE-RT-SINGLE-9905",
	} {
		if strings.Contains(got, leaked) {
			t.Fatalf("S64-A32-02 RedactSecretsForBackup 漏脱敏带引号凭据 %q\n输出:\n%s", leaked, got)
		}
	}
	for _, keep := range []string{
		`client_secret="$CLIENT_SECRET"`,
		`api_key="${API_KEY}"`,
		`secret=""`,
	} {
		if !strings.Contains(got, keep) {
			t.Fatalf("RedactSecretsForBackup 破坏了环境变量占位或空引号豁免 %q\n输出:\n%s", keep, got)
		}
	}
	if again := RedactSecretsForBackup(got); again != got {
		t.Fatalf("RedactSecretsForBackup 不幂等:\n首次:\n%s\n二次:\n%s", got, again)
	}
}

func TestS65RedactJSONArraysAuthHeadersAndPureAlphaCredentials(t *testing.T) {
	// 1. jsonSecretFieldRe 覆盖 authorization / colab-runtime-proxy-token / pwd，且支持 JSON 字符串数组值。
	rawJSON := `{"Authorization":["Bearer PureAlphaSecretTokenXYZ","Basic dXNlcjpwYXNzd29yZA"],"colab-runtime-proxy-token":"FAKE-PROXY-TOK-001","pwd":"FAKE-JSON-PWD-002","Cookie":["sid=FAKE-ARR-CK1","tok=FAKE-ARR-CK2"],"safe":"ok"}`
	gotJSON := RedactSecrets(rawJSON)
	for _, leaked := range []string{
		"PureAlphaSecretTokenXYZ",
		"dXNlcjpwYXNzd29yZA",
		"FAKE-PROXY-TOK-001",
		"FAKE-JSON-PWD-002",
		"FAKE-ARR-CK1",
		"FAKE-ARR-CK2",
	} {
		if strings.Contains(gotJSON, leaked) {
			t.Fatalf("S64-A32-03 JSON 字段/数组脱敏遗漏 %q\n输出: %s", leaked, gotJSON)
		}
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(gotJSON), &parsed); err != nil {
		t.Fatalf("JSON 脱敏后破坏了合法 JSON 结构: %v\n输出: %s", err, gotJSON)
	}
	if parsed["safe"] != "ok" {
		t.Fatalf("JSON 脱敏误伤普通字段 safe: %v", parsed["safe"])
	}

	// 2. Authorization 协议头（含纯字母与自定义方案、Go http.Header 切片）与纯字母长 Bearer/Basic 凭据均须脱敏。
	rawText := strings.Join([]string{
		"Authorization: Token PureAlphaCustomSecret",
		"Authorization: Bearer PureAlphaMixedCaseToken",
		"map[Authorization:[Bearer PureAlphaSliceToken] Host:[keep.invalid]]",
		"curl -H 'Authorization: Digest realm=test, response=FAKE_DIGEST'",
		"using Bearer PureAlphaMixedCaseCred in log",
		"using Basic dXNlcjpwYXNzd29yZA in log",
	}, "\n")
	gotText := RedactSecrets(rawText)
	for _, leaked := range []string{
		"PureAlphaCustomSecret",
		"PureAlphaMixedCaseToken",
		"PureAlphaSliceToken",
		"FAKE_DIGEST",
		"PureAlphaMixedCaseCred",
		"dXNlcjpwYXNzd29yZA",
	} {
		if strings.Contains(gotText, leaked) {
			t.Fatalf("S64-A32-03 Authorization 头或纯字母凭据逃逸 %q\n输出:\n%s", leaked, gotText)
		}
	}
	if !strings.Contains(gotText, "Host:[keep.invalid]") {
		t.Fatalf("脱敏误伤了非敏感头 Host:\n%s", gotText)
	}

	// 3. 确保普通英文依然零误伤。
	for _, keep := range []string{
		"a basic workflow for beginners",
		"Basic authentication is disabled",
		"bearer of bad news",
	} {
		if got := RedactSecrets(keep); got != keep {
			t.Fatalf("普通英文文本被误脱敏: %q => %q", keep, got)
		}
	}
}
