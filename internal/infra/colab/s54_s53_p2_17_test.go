package colab

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestS54S53P217PublicProxyTokenExpiryNeverInvertsToOneHour 验证 S53-P2-17：
// 公开接口返回的已过期、剩余不足 1 秒或缺失 expireTime 的运行时代理令牌，
// 经 RuntimeProxyInfo.ExpiresAt 换算后绝不得被钳制为 0 再反转为未来 1 小时有效；
// 同时保留旧网页接口 TokenExpiresInSeconds=0 的 3600 秒兜底兼容。
func TestS54S53P217PublicProxyTokenExpiryNeverInvertsToOneHour(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)

	cases := []struct {
		name       string
		expireTime string
		wantBefore time.Time
	}{
		{
			name:       "已过期10秒不得反转未来1小时",
			expireTime: now.Add(-10 * time.Second).Format(time.RFC3339Nano),
			wantBefore: now.Add(time.Second),
		},
		{
			name:       "已过期200毫秒不得反转未来1小时",
			expireTime: now.Add(-200 * time.Millisecond).Format(time.RFC3339Nano),
			wantBefore: now.Add(time.Second),
		},
		{
			name:       "剩余不足1秒不得反转未来1小时",
			expireTime: now.Add(450 * time.Millisecond).Format(time.RFC3339Nano),
			wantBefore: now.Add(2 * time.Second),
		},
		{
			name:       "缺失expireTime不得反转未来1小时",
			expireTime: "",
			wantBefore: now.Add(time.Second),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn := map[string]any{
					"url":   "https://runtime.prod.colab.dev",
					"token": "FAKE-EXPIRED-TOK-TEST-ONLY",
				}
				if tc.expireTime != "" {
					conn["expireTime"] = tc.expireTime
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name":           "runtimes/nexus-exp-check",
					"runtimeSpec":    map[string]any{"variant": "VARIANT_GPU", "accelerator": "T4", "shape": "SHAPE_STANDARD"},
					"connectionInfo": conn,
				})
			}))
			defer srv.Close()

			cli, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: srv.URL, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			item, err := cli.GetAssignment(context.Background(), "fixture-tok", "nexus-exp-check")
			if err != nil || item == nil {
				t.Fatalf("获取公开运行时失败：item=%v err=%v", item, err)
			}
			expAt := item.RuntimeProxyInfo.ExpiresAt(now)
			if !expAt.IsZero() && !expAt.Before(tc.wantBefore) {
				t.Fatalf("临界/已过期令牌被错误反转为远期有效：expireTime=%q got=%s now=%s", tc.expireTime, expAt.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
			}
			if !NeedsPublicCLITokenRefresh(expAt, now) {
				t.Fatalf("临界/已过期令牌应命中提前刷新：got=%s", expAt.Format(time.RFC3339Nano))
			}
			if err := validatePublicCLITokenExpiry(expAt, 20*time.Second, now); !errors.Is(err, ErrTunnelAuth) {
				t.Fatalf("临界/已过期令牌必须被隧道过期门禁拦截为 ErrTunnelAuth，实际 err=%v", err)
			}
		})
	}

	t.Run("旧网页缺省零秒仍保留3600秒兜底且公开有效令牌精确透传", func(t *testing.T) {
		legacy := RuntimeProxyInfo{URL: "https://legacy.prod.colab.dev", Token: "FAKE-LEGACY", TokenExpiresInSeconds: 0}
		if got := legacy.ExpiresAt(now); !got.Equal(now.Add(time.Hour)) {
			t.Fatalf("旧网页缺省零秒兜底被破坏：got=%s want=%s", got, now.Add(time.Hour))
		}

		future := now.Add(45 * time.Minute).Truncate(time.Second)
		rt := publicRuntime{
			Name: "runtimes/nexus-fresh",
			Spec: publicRuntimeSpec{Variant: "VARIANT_GPU", Accelerator: "L4", Shape: "SHAPE_STANDARD"},
		}
		rt.Connection.URL = "https://fresh.prod.colab.dev"
		rt.Connection.Token = "FAKE-FRESH"
		rt.Connection.Expires = future
		entry, err := rt.assignment()
		if err != nil {
			t.Fatal(err)
		}
		expAt := entry.RuntimeProxyInfo.ExpiresAt(now)
		if !expAt.Equal(future) {
			t.Fatalf("有效公开令牌绝对过期时间应精确透传：got=%s want=%s", expAt, future)
		}
		if NeedsPublicCLITokenRefresh(expAt, now) {
			t.Fatal("剩余 45 分钟的有效令牌不应触发提前刷新")
		}
		if err := validatePublicCLITokenExpiry(expAt, 20*time.Second, now); err != nil {
			t.Fatalf("剩余 45 分钟的有效令牌应通过门禁，实际 err=%v", err)
		}
	})
}
