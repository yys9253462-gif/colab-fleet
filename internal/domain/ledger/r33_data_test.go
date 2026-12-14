package ledger

import (
	"strings"
	"testing"
)

func TestR33TimelineCastGuard(t *testing.T) {
	if !strings.Contains(utcTimelineIsCanonicalSQL, "THEN") || strings.Index(utcTimelineIsCanonicalSQL, "THEN") > strings.Index(utcTimelineIsCanonicalSQL, "CAST(") {
		t.Fatal("年份转型缺少独立 CASE 守卫")
	}
}
func TestR33MaskedUserInfo(t *testing.T) {
	got := MaskWebhookURL("https://test:example@example.org")
	if got != "https://***@example.org" || !isMaskedWebhookURL(got) {
		t.Fatalf("未标识根路径凭据 %q", got)
	}
}
