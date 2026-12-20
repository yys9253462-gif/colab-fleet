package colab

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestS66GoogleNativeHTML503DoesNotTriggerUnconfirmedReview 验证同步通道 POST /tun/m/assign
// 收到谷歌原厂 HTML 503（含实体解码后的弯引号 That’s an error. / That’s all we know.）无库存页时，
// 必须识别为正常 ErrNoCapacity 无库存而非 ErrRuntimeCleanupUnconfirmed 待核对；
// 同时保持对第三方反代伪造 HTML 503、状态码错配页以及 HTML 401/404 的严格非结构化拦截防线。
func TestS66GoogleNativeHTML503DoesNotTriggerUnconfirmedReview(t *testing.T) {
	const (
		googleHTML503Entity = `<!DOCTYPE html><html lang=en><meta charset=utf-8><title>Error 503 (Service Unavailable)!!1</title><body><p><b>503.</b> <ins>That&#8217;s an error.</ins><p><ins>That&#8217;s all we know.</ins></body></html>`
		googleHTML503ASCII  = `<!DOCTYPE html><html lang=en><title>Error 503 (Service Unavailable)!!1</title><body><p><b>503.</b> <ins>That's an error.</ins><p>The service you requested is not available at this time.<p>Service error -27. <ins>That's all we know.</ins></body></html>`
		googleHTML429Entity = `<!DOCTYPE html><html lang=en><title>Error 429 (Too Many Requests)!!1</title><body><p><b>429.</b> <ins>That&#8217;s an error.</ins><p><ins>That&#8217;s all we know.</ins></body></html>`
		googleHTML412Entity = `<!DOCTYPE html><html lang=en><title>Error 412 (Precondition Failed)!!1</title><body><p><b>412.</b> <ins>That&#8217;s an error.</ins><p><ins>That&#8217;s all we know.</ins></body></html>`
		proxyFakeHTML503    = `<!DOCTYPE html><html><head><title>503 Service Unavailable</title></head><body><h1>Proxy Gateway Overloaded</h1></body></html>`
		mismatchedCode503   = `<!DOCTYPE html><html lang=en><title>Error 404 (Not Found)!!1</title><body><p><b>404.</b> <ins>That's an error.</ins><p><ins>That's all we know.</ins></body></html>`
		googleHTML401       = `<!DOCTYPE html><html lang=en><title>Error 401 (Unauthorized)!!1</title><body><p><b>401.</b> <ins>That's an error.</ins><p><ins>That's all we know.</ins></body></html>`
		googleHTML404       = `<!DOCTYPE html><html lang=en><title>Error 404 (Not Found)!!1</title><body><p><b>404.</b> <ins>That's an error.</ins><p><ins>That's all we know.</ins></body></html>`
	)

	cases := []struct {
		name             string
		status           int
		body             string
		wantErr          error
		wantUnconfirmed  bool
		wantUnstructured bool
	}{
		{
			name:             "谷歌原厂HTML503弯引号实体应判为正常无库存",
			status:           http.StatusServiceUnavailable,
			body:             googleHTML503Entity,
			wantErr:          ErrNoCapacity,
			wantUnconfirmed:  false,
			wantUnstructured: false,
		},
		{
			name:             "谷歌原厂HTML503直引号含ServiceError应判为正常无库存",
			status:           http.StatusServiceUnavailable,
			body:             googleHTML503ASCII,
			wantErr:          ErrNoCapacity,
			wantUnconfirmed:  false,
			wantUnstructured: false,
		},
		{
			name:             "谷歌原厂HTML429限流应直接返回限流而非待核对",
			status:           http.StatusTooManyRequests,
			body:             googleHTML429Entity,
			wantErr:          ErrRateLimit,
			wantUnconfirmed:  false,
			wantUnstructured: false,
		},
		{
			name:             "谷歌原厂HTML412配额满应直接返回配额满而非待核对",
			status:           http.StatusPreconditionFailed,
			body:             googleHTML412Entity,
			wantErr:          ErrTooManyAssignments,
			wantUnconfirmed:  false,
			wantUnstructured: false,
		},
		{
			name:             "第三方代理伪造HTML503仍须标非结构化并进入待核对",
			status:           http.StatusServiceUnavailable,
			body:             proxyFakeHTML503,
			wantErr:          ErrNoCapacity,
			wantUnconfirmed:  true,
			wantUnstructured: true,
		},
		{
			name:             "状态码与正文错配的HTML503不得放行仍须待核对",
			status:           http.StatusServiceUnavailable,
			body:             mismatchedCode503,
			wantErr:          ErrNoCapacity,
			wantUnconfirmed:  true,
			wantUnstructured: true,
		},
		{
			name:             "HTML401即便含谷歌双签名也绝不豁免非结构化防护",
			status:           http.StatusUnauthorized,
			body:             googleHTML401,
			wantErr:          ErrAuth,
			wantUnconfirmed:  true,
			wantUnstructured: true,
		},
		{
			name:             "HTML404即便含谷歌双签名也绝不豁免非结构化防护",
			status:           http.StatusNotFound,
			body:             googleHTML404,
			wantErr:          nil,
			wantUnconfirmed:  true,
			wantUnstructured: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/tun/m/assign" {
					http.NotFound(w, r)
					return
				}
				if r.Method == http.MethodGet {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-s66-test"}`))
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			cli, err := NewClient(ClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			receipt := &AllocationReceipt{}
			_, err = cli.Assign(t.Context(), "FAKE-S66-TOK-TEST-ONLY", AssignOptions{
				Accelerator: "G4",
				Receipt:     receipt,
			})
			if err == nil {
				t.Fatal("预期返回错误，实际为 nil")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("期望包含错误 %v，实际为 %v", tc.wantErr, err)
			}
			if gotUnconfirmed := errors.Is(err, ErrRuntimeCleanupUnconfirmed); gotUnconfirmed != tc.wantUnconfirmed {
				t.Fatalf("ErrRuntimeCleanupUnconfirmed 判定不符：got=%v want=%v err=%v", gotUnconfirmed, tc.wantUnconfirmed, err)
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("期望包装 *APIError，实际为 %v", err)
			}
			if gotUnstructured := apiErr.IsUnstructuredBody(); gotUnstructured != tc.wantUnstructured {
				t.Fatalf("IsUnstructuredBody() 判定不符：got=%v want=%v err=%v", gotUnstructured, tc.wantUnstructured, err)
			}
		})
	}
}
