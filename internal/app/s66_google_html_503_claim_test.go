package app

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS66GoogleHTML503ClaimResolvesAsNoCapacity 验证跨包全链路：
// 同步通道收到谷歌原厂 HTML 503（含弯引号实体）时，allocationClaim.resolve 直接安全闭合线索
// 且不触发账号待核对隔离，观测器归类为 no_capacity；
// 收到第三方代理伪造 HTML 503 时，仍严格保持未闭合并上报 unconfirmed 待核对。
func TestS66GoogleHTML503ClaimResolvesAsNoCapacity(t *testing.T) {
	const (
		googleHTML503 = `<!DOCTYPE html><html lang=en><meta charset=utf-8><title>Error 503 (Service Unavailable)!!1</title><body><p><b>503.</b> <ins>That&#8217;s an error.</ins><p><ins>That&#8217;s all we know.</ins></body></html>`
		proxyFake503  = `<!DOCTYPE html><html><head><title>503 Service Unavailable</title></head><body>Proxy Error</body></html>`
	)

	run := func(t *testing.T, body string) (resolveErr error, resolved bool, outcome string) {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/tun/m/assign" {
				http.NotFound(w, r)
				return
			}
			if r.Method == http.MethodGet {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-s66-app"}`))
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(body))
		}))
		defer srv.Close()

		cli, err := colab.NewClient(colab.ClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatal(err)
		}

		var lastClaim racer.ReviewClaim
		var gotOutcome string
		req := racer.AllocateRequest{
			AccountID:   "acc-s66-b1",
			RegionCode:  "JP",
			RegionLabel: "🇯🇵 日本",
			OnReviewClaim: func(c racer.ReviewClaim) error {
				lastClaim = c
				return nil
			},
			OnAttempt: func(ev racer.AllocationAttempt) {
				if ev.Outcome != "started" {
					gotOutcome = ev.Outcome
				}
			},
		}
		attempt := beginCardAttempt(req, []string{"G4"}, 0)
		attempt.receipt.AsyncThrottled = true
		claim := attempt.trackClaim(req, racer.ReviewClaim{Kind: "cli", Name: "nexus-s66-1", Accelerator: "G4"})

		_, assignErr := cli.Assign(t.Context(), "FAKE-S66-TOK-TEST-ONLY", colab.AssignOptions{
			Accelerator: "G4",
			Receipt:     &attempt.receipt,
		})
		resErr := claim.resolve(req, attempt.receipt, assignErr)
		reportErr := assignErr
		if resErr != nil {
			reportErr = resErr
		}
		attempt.failed(reportErr, false)
		return resErr, lastClaim.Resolved, gotOutcome
	}

	t.Run("谷歌原厂HTML503直接闭合线索且上报无库存", func(t *testing.T) {
		resErr, resolved, outcome := run(t, googleHTML503)
		if resErr != nil {
			t.Fatalf("谷歌原厂 HTML 503 不得触发待核对，实际 resolveErr=%v", resErr)
		}
		if !resolved {
			t.Fatal("谷歌原厂 HTML 503 应已安全闭合申请线索（Resolved=true）")
		}
		if outcome != "no_capacity" {
			t.Fatalf("观测结果应为 no_capacity，实际为 %q", outcome)
		}
	})

	t.Run("第三方代理伪造HTML503维持未闭合且上报待核对", func(t *testing.T) {
		resErr, resolved, outcome := run(t, proxyFake503)
		if resErr != nil && !errors.Is(resErr, colab.ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("期望 resolveErr 为 nil（底层已带待核对）或包含待核对，实际 %v", resErr)
		}
		if resolved {
			t.Fatal("第三方代理伪造 HTML 503 严禁闭合申请线索")
		}
		if outcome != "unconfirmed" {
			t.Fatalf("观测结果应为 unconfirmed，实际为 %q", outcome)
		}
	})
}
