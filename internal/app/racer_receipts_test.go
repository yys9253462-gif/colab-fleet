package app

import (
	"context"
	"errors"
	"fmt"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
)

type receiptTransport func(*http.Request) (*http.Response, error)

func (f receiptTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func receiptClient(t *testing.T, public bool, call receiptTransport) *colab.Client {
	t.Helper()
	c, err := colab.NewClient(colab.ClientOptions{BaseURL: "https://fixture.invalid", HTTPClient: &http.Client{Transport: call}, PublicV1Beta: public})
	if err != nil {
		t.Fatal(err)
	}
	return c
}
func replyReceipt(body string) *http.Response {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
}
func TestLegacyPostFinishesAfterRoundCancel(t *testing.T) {
	for _, stage := range []string{"预检", "已发申请", "服务停机"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			shutdown, stop := context.WithCancel(t.Context())
			defer stop()
			posts := 0
			c := receiptClient(t, false, func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet {
					if stage == "预检" {
						cancel()
					}
					return replyReceipt(`{"token":"fixture"}`), nil
				}
				posts++
				if stage == "服务停机" {
					stop()
				} else {
					cancel()
				}
				if err := r.Context().Err(); err != nil {
					return nil, err
				}
				if _, ok := r.Context().Deadline(); !ok {
					t.Error("已发申请未保留独立超时")
				}
				return replyReceipt(`{"endpoint":"owned","accelerator":"T4"}`), nil
			})
			got, err := allocateWithColabClient(ctx, c, "fixture", racer.AllocateRequest{Shutdown: shutdown, GPUPriority: []string{"T4", "L4"}})
			switch stage {
			case "预检":
				if got != nil || posts != 0 || !errors.Is(err, context.Canceled) {
					t.Fatalf("预检取消仍发出 %d 次创建", posts)
				}
			case "已发申请":
				if err != nil || posts != 1 || got == nil || got.ColabEndpoint != "owned" {
					t.Fatalf("首胜取消丢失已发 POST 回执，创建次数 %d，待核对 %v", posts, errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed))
				}
			case "服务停机":
				if got != nil || posts != 1 || !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
					t.Fatal("服务停止应结束请求并保留未知状态")
				}
			}
		})
	}
}
func TestRacerBusinessErrorsDoNotTripProxy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		public   bool
		code     int
		fallback bool
	}{
		{"预检缺字段", false, 0, false}, {"预检格式错误", false, 0, false}, {"公开目录格式错误", true, 0, false},
		{"资源不足", true, 8, true}, {"服务不可用", true, 14, true}, {"参数拒绝", true, 3, false}, {"目录无资格", true, 0, true}, {"拨号失败", false, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c := receiptClient(t, tc.public, func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet {
					calls++
				}
				if tc.name == "拨号失败" {
					return nil, errors.New("连接失败")
				}
				if tc.name == "预检缺字段" {
					return replyReceipt("{}"), nil
				}
				if strings.HasSuffix(tc.name, "格式错误") {
					return replyReceipt("{"), nil
				}
				if tc.name == "目录无资格" {
					return replyReceipt(`{"runtimeSpecs":[]}`), nil
				}
				if r.Method == http.MethodGet {
					return replyReceipt(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true},{"key":{"variant":"VARIANT_GPU","accelerator":"L4","shape":"SHAPE_STANDARD"},"eligible":true}]}`), nil
				}
				return replyReceipt(fmt.Sprintf(`{"done":true,"error":{"code":%d}}`, tc.code)), nil
			})
			var events []racer.AllocationAttempt
			got, err := allocateWithColabClient(t.Context(), c, "fixture", racer.AllocateRequest{GPUPriority: []string{"T4", "L4"}, DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("不应联网") }, OnAttempt: func(e racer.AllocationAttempt) { events = append(events, e) }})
			var route *racer.ProxyRouteError
			want := 1
			if tc.fallback {
				want = 2
			}
			if got != nil || err == nil || errors.As(err, &route) != (tc.name == "拨号失败") || calls != want {
				t.Fatalf("代理故障=%t，尝试 %d 档，预期 %d", route != nil, calls, want)
			}
			if tc.code != 0 && tc.fallback && (!errors.Is(err, colab.ErrNoCapacity) || len(events) != 4 || events[1].Outcome != "no_capacity" || events[1].HTTPStatus != 200) {
				t.Error("RPC 无库存未保留实际 HTTP 回执及无库存语义")
			}
		})
	}
}

func TestCLITimeoutMarksSlowAttemptWithoutInventingHTTPStatus(t *testing.T) {
	var steps []racer.AllocationAttempt
	a := beginCardAttempt(racer.AllocateRequest{OnAttempt: func(e racer.AllocationAttempt) { steps = append(steps, e) }}, []string{"G4", "T4"}, 0)
	a.receipt = colab.AllocationReceipt{Started: true, TimedOut: true}
	a.failed(colab.ErrCLITimeoutNoAllocation, true)
	if len(steps) != 2 || steps[0].SlowRoute || !steps[1].SlowRoute || steps[1].Outcome != "no_capacity" || steps[1].HTTPStatus != 0 || steps[1].NextAccelerator != "T4" {
		t.Fatal("超时已复核后应按无库存换档，标记慢线路且不伪造 HTTP 状态")
	}
}
