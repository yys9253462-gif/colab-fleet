package ledger

import (
	"strings"
	"testing"
)

func TestDiscordAndWecomAlerts(t *testing.T) {
	for _, body := range []string{"正文", strings.Repeat("示例", 1100)} {
		payload := buildWebhookPayload("discord", "test", "告警", body, "2026")
		content, ok := payload["content"].(string)
		if !ok || !strings.Contains(content, "告警") || len([]rune(content)) > 2000 || payload["allowed_mentions"] == nil {
			t.Fatal("Discord 缺少合规的消息正文或提及限制")
		}
	}
	if buildWebhookPayload("wecom", "test", "告警", "示例", "2026")["msgtype"] != "text" {
		t.Fatal("企业微信格式无效")
	}
}
