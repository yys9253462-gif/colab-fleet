package colab

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// P1-22：公开接口的订阅档位只在显式探测时请求，401/403 非致命并归类状态。
func TestS53P122PublicSubscriptionProbeIsOptional(t *testing.T) {
	calls := 0
	reply := ""
	code := http.StatusForbidden
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		w.Write([]byte(reply))
	}))
	defer server.Close()
	client, err := NewClient(ClientOptions{HTTPClient: server.Client(), BaseURL: server.URL, PublicV1Beta: true})
	if err != nil {
		t.Fatal(err)
	}
	info, err := client.GetCCUInfo(context.Background(), "token")
	if err != nil || !info.BalanceUnavailable || info.SubscriptionStatus != "" || calls != 0 {
		t.Fatalf("未要求探测却请求订阅：info=%+v err=%v calls=%d", info, err, calls)
	}
	for _, tc := range []struct {
		code       int
		reply      string
		wantStatus string
		wantTier   string
	}{
		{http.StatusForbidden, `{"error":{"details":[{"reason":"SERVICE_DISABLED"}]}}`, "api_disabled", ""},
		{http.StatusForbidden, `{"error":{"status":"PERMISSION_DENIED"}}`, "permission_denied", ""},
		{http.StatusInternalServerError, `oops`, "unavailable", ""},
		{http.StatusOK, `{"tier":"SUBSCRIPTION_TIER_PRO"}`, "ok", "pro"},
	} {
		code, reply = tc.code, tc.reply
		info, err := client.GetCCUInfo(WithSubscriptionProbe(context.Background()), "token")
		if err != nil || info.SubscriptionStatus != tc.wantStatus || info.SubscriptionTier != tc.wantTier {
			t.Fatalf("HTTP %d：info=%+v err=%v", tc.code, info, err)
		}
	}
}
