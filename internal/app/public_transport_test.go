package app

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestPublicBodyReadFailureIsTransport(t *testing.T) {
	const catalog = `{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`
	for _, tc := range []struct {
		name, prefix string
		failed, post bool
	}{
		{"预检中途断流", `{"runtimeSpecs":[`, true, false},
		{"读完对象后断流", catalog, true, false},
		{"完整但非法", `{"runtimeSpecs":[`, false, false},
		{"超出响应体上限", catalog + strings.Repeat(" ", 4<<20), false, false},
		{"创建后断流", `{"done":true}`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posts, deletes := 0, 0
			c := receiptClient(t, true, func(req *http.Request) (*http.Response, error) {
				switch req.Method {
				case "DELETE":
					deletes++
					return replyReceipt("{}"), nil
				case "POST":
					posts++
				case "GET":
					if tc.post {
						return replyReceipt(catalog), nil
					}
				}
				var body io.Reader = strings.NewReader(tc.prefix)
				if tc.failed {
					body = io.MultiReader(body, iotest.ErrReader(io.ErrUnexpectedEOF))
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(body)}, nil
			})
			got, err := allocateWithColabClient(t.Context(), c, "fixture", racer.AllocateRequest{
				GPUPriority: []string{"T4", "L4"},
				DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("不应联网") },
			})
			var route *racer.ProxyRouteError
			viaProxy := errors.As(err, &route)
			invalid := errors.Is(err, colab.ErrInvalidAllocationReply)
			unknown := errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed)
			if got != nil || err == nil || viaProxy != (tc.failed && !tc.post) || invalid != !tc.failed ||
				unknown != tc.post || tc.post && (posts != 1 || deletes != 1) || !tc.post && posts != 0 {
				t.Errorf("传输错误=%t 响应无效=%t 待核对=%t 创建=%d 回收=%d", viaProxy, invalid, unknown, posts, deletes)
			}
		})
	}
}
