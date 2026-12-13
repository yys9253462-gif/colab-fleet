// 本文件验证 PostgreSQL 连接串解析失败与脱敏路径在各类畸形密码场景下严禁泄露原始连接串或密码片段。
package db

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestPostgresDSNParseErrorNeverLeaksPassword(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	cases := []struct {
		name      string
		rawDSN    string
		forbidden []string
	}{
		{
			name:      "密码含未转义百分号触发 url.EscapeError",
			rawDSN:    "postgres://nexus:FAKE%PG%SECRET-TEST-ONLY@127.0.0.1:5432/colab_nexus?sslmode=disable",
			forbidden: []string{"FAKE", "SECRET", "%PG", "%SE", "TEST-ONLY"},
		},
		{
			name:      "postgresql 协议密码含未转义百分号",
			rawDSN:    "postgresql://nexus:my%pass-FAKE-999@db.internal:5432/nexus",
			forbidden: []string{"my%pass", "%pa", "FAKE-999"},
		},
		{
			name:      "密码含未转义斜杠触发端口解析错误",
			rawDSN:    "postgres://nexus:FAKE-SLASH-SECRET/sub@127.0.0.1:5432/nexus",
			forbidden: []string{"FAKE-SLASH-SECRET", "sub@"},
		},
		{
			name:      "密码含控制字符触发非法字符解析错误",
			rawDSN:    "postgres://nexus:FAKE-CTRL-SECRET\x7f@127.0.0.1:5432/nexus",
			forbidden: []string{"FAKE-CTRL-SECRET"},
		},
		{
			name:      "密码含非法方括号触发主机/用户信息解析错误",
			rawDSN:    "postgres://nexus:FAKE-BRACKET-SECRET[@127.0.0.1:5432/nexus",
			forbidden: []string{"FAKE-BRACKET-SECRET"},
		},
		{
			name:      "密码含数字接斜杠含未转义符号时拦截并防脱敏泄露",
			rawDSN:    "postgres://nexus:5432/FAKE-PATH-SECRET@127.0.0.1:5432/nexus",
			forbidden: []string{"FAKE-PATH-SECRET"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			masked := MaskDSN(tc.rawDSN)
			for _, secret := range tc.forbidden {
				if strings.Contains(masked, secret) {
					t.Fatalf("安全断言失败：MaskDSN 泄露敏感片段 %q：%s", secret, masked)
				}
			}

			_, valErr := ValidatePostgresDSN(tc.rawDSN)
			if !errors.Is(valErr, ErrInvalidPostgresDSN) {
				t.Fatalf("ValidatePostgresDSN 应返回 ErrInvalidPostgresDSN，实际: %v", valErr)
			}
			for _, secret := range tc.forbidden {
				if strings.Contains(valErr.Error(), secret) {
					t.Fatalf("安全断言失败：ValidatePostgresDSN 报错泄露敏感片段 %q：%s", secret, valErr.Error())
				}
			}

			_, openErr := OpenPostgres(ctx, tc.rawDSN)
			if !errors.Is(openErr, ErrInvalidPostgresDSN) {
				t.Fatalf("OpenPostgres 应返回 ErrInvalidPostgresDSN，实际: %v", openErr)
			}
			for _, secret := range tc.forbidden {
				if strings.Contains(openErr.Error(), secret) {
					t.Fatalf("安全断言失败：OpenPostgres 报错泄露敏感片段 %q：%s", secret, openErr.Error())
				}
			}
		})
	}
}
