package recipes

import (
	"strings"
	"testing"
)

func TestAuditCurlQuoting(t *testing.T) {
	for _, proto := range []string{"openai-chat", "openai-image", "openai-video"} {
		out, _, _ := buildGatewayExamples("https://example.invalid", "https://example.invalid/v1", proto, "demo's model", "test")
		if strings.Contains(out, "demo's model") || !strings.Contains(out, "'https://example.invalid/v1'") {
			t.Errorf("%s 示例参数没有独立转义", proto)
		}
	}
}
