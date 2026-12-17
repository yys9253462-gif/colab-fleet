package app

import (
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// S53 P1-16：旧网页复核找回迟到实例时，清单缺令牌或上一轮已写回端点，都要按笔记本补齐连接凭据。
func TestS53P1_16LegacyReviewFillsTunnelCredentials(t *testing.T) {
	const lookup = `{"endpoint":"mine","acc":"A100","runtimeProxyInfo":{"url":"https://runtime.example.invalid","token":"tk","tokenExpiresInSeconds":3600}}`
	base := racer.ReviewClaim{Kind: "legacy", NotebookHash: colab.GenerateNotebookHash(), Accelerator: "A100", PostIntent: true, ObservedAt: time.Now()}
	bound := base
	bound.Endpoint = "mine"
	for _, tc := range []struct {
		name   string
		claim  racer.ReviewClaim
		listed string
	}{
		{"清单只有地址没有令牌", base, `[{"endpoint":"mine","accelerator":"A100","runtimeProxyInfo":{"url":"https://runtime.example.invalid"}}]`},
		{"端点已写回线索后次轮重测", bound, `[{"endpoint":"mine","accelerator":"A100"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := reviewLegacyReply(t, tc.claim, 200, lookup, 1, tc.listed)
			if err != nil || len(out.Owned) != 1 {
				t.Fatalf("未找回实例 err=%v owned=%d uncertain=%v", err, len(out.Owned), out.Uncertain)
			}
			card := out.Owned[0]
			if card.ProxyURL == "" || card.ProxyToken == "" || card.ProxyTokenExpiresAt == "" {
				t.Fatalf("找回的实例缺少隧道凭据 url=%q token=%v", card.ProxyURL, card.ProxyToken != "")
			}
		})
	}
}
