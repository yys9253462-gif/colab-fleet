package colab

import (
	"net/http"
	"testing"
)

// TestS54P273FetchSubscriptionRejectsUnstructuredAuthPages 验证 P2-73：
// 公开接口与旧网页订阅探测遇到非结构化 401/403 网关或代理拦截页（HTML/空体/null/数组）时，
// 必须保持 SubscriptionStatus="unavailable" 以便 1 小时后重试，不得错判为 permission_denied 锁死 24 小时；
// 仅在响应体为合法 JSON 对象时才按 error.details 归类为 api_disabled 或 permission_denied。
func TestS54P273FetchSubscriptionRejectsUnstructuredAuthPages(t *testing.T) {
	cases := []struct {
		name       string
		statusCode int
		body       string
		wantStatus string
	}{
		{"403超文本网关拦截页", http.StatusForbidden, "<html><body>Proxy Gateway 403 Forbidden</body></html>", "unavailable"},
		{"401超文本网关拦截页", http.StatusUnauthorized, "<!doctype html><title>Proxy Auth Required</title>", "unavailable"},
		{"403空响应体", http.StatusForbidden, "", "unavailable"},
		{"401纯文本", http.StatusUnauthorized, "proxy authentication required", "unavailable"},
		{"403顶层null", http.StatusForbidden, "null", "unavailable"},
		{"403数组非对象", http.StatusForbidden, `["denied"]`, "unavailable"},
		{"200顶层null", http.StatusOK, "null", "unavailable"},
		{"403标准结构化服务未开启", http.StatusForbidden, `{"error":{"details":[{"reason":"SERVICE_DISABLED"}]}}`, "api_disabled"},
		{"403标准结构化无权限", http.StatusForbidden, `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"forbidden"}}`, "permission_denied"},
		{"401标准结构化无权限", http.StatusUnauthorized, `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"unauthorized"}}`, "permission_denied"},
	}

	for _, publicMode := range []bool{true, false} {
		modeName := "旧网页"
		if publicMode {
			modeName = "公开接口"
		}
		for _, tc := range cases {
			t.Run(modeName+"_"+tc.name, func(t *testing.T) {
				hc := &http.Client{Transport: rightsTransport(func(r *http.Request) *http.Response {
					if !publicMode && r.URL.Path == "/tun/m/ccu-info" {
						return rightsResponse(http.StatusOK, `{"currentBalance":10,"consumptionRateHourly":0,"assignmentsCount":0}`)
					}
					return rightsResponse(tc.statusCode, tc.body)
				})}
				cli, err := NewClient(ClientOptions{PublicV1Beta: publicMode, HTTPClient: hc})
				if err != nil {
					t.Fatal(err)
				}
				info, err := cli.GetCCUInfo(WithSubscriptionProbe(t.Context()), "fixture-tok")
				if err != nil {
					t.Fatalf("订阅探测不应中断余额同步：%v", err)
				}
				if info.SubscriptionStatus != tc.wantStatus {
					t.Fatalf("%s 订阅探测分类错误（HTTP %d, body=%q）：期望 %q，实际 %q",
						modeName, tc.statusCode, tc.body, tc.wantStatus, info.SubscriptionStatus)
				}
			})
		}
	}
}
