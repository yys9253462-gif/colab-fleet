package colab

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// TestS54S53P215PublicErrorEnvelopeValidation 验证 S53-P2-15：
// 公开接口非 2xx 响应必须包含非空的谷歌标准 {"error":{...}} 封套才可标记 HTTPComplete 与结构化拒绝；
// 空对象 {}、null、空 error 对象或非标 JSON 体必须视作非结构化正文并保留待核对。
func TestS54S53P215PublicErrorEnvelopeValidation(t *testing.T) {
	invalidBodies := []struct {
		name   string
		status int
		body   string
	}{
		{"503空对象", http.StatusServiceUnavailable, `{}`},
		{"503空值null", http.StatusServiceUnavailable, `null`},
		{"503空error对象", http.StatusServiceUnavailable, `{"error":{}}`},
		{"503非标字段", http.StatusServiceUnavailable, `{"message":"upstream timeout"}`},
		{"400空对象", http.StatusBadRequest, `{}`},
		{"429非标字段", http.StatusTooManyRequests, `{"detail":"rate limited by edge"}`},
		{"403空error对象", http.StatusForbidden, `{"error":{"code":0,"status":"  ","message":""}}`},
	}

	for _, tc := range invalidBodies {
		t.Run("不限轮拒绝误标结构化_"+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1beta/runtimespecs" {
					_, _ = w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			cli, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: srv.URL, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			rec := AllocationReceipt{RecordClaim: func(string, string) error { return nil }}
			_, err = cli.Assign(context.Background(), "fixture-tok", AssignOptions{Accelerator: "T4", Receipt: &rec})
			if rec.HTTPComplete {
				t.Fatalf("非标准错误体 %s 不得标记 HTTPComplete=true", tc.body)
			}
			if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || !errors.Is(err, ErrInvalidAllocationReply) {
				t.Fatalf("非标准错误体 %s 必须返回待核对且包含无效分配回执，实际 err=%v", tc.body, err)
			}
		})
	}

	// 有限轮 503 遇非标准 JSON 或非 UNAVAILABLE/503 封套，不得被 structuredNoCapacity 放行。
	finiteCases := []struct {
		name string
		body string
	}{
		{"空对象", `{}`},
		{"非标JSON", `{"message":"edge unavailable"}`},
		{"空error对象", `{"error":{}}`},
		{"错误码和状态非UNAVAILABLE", `{"error":{"code":500,"status":"INTERNAL","message":"proxy fault"}}`},
	}
	for _, tc := range finiteCases {
		t.Run("有限轮503非标封套保持待核对_"+tc.name, func(t *testing.T) {
			var runtimeID string
			var deletes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/v1beta/runtimespecs":
					_, _ = w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
				case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
					runtimeID = r.URL.Query().Get("runtimeId")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(tc.body))
				case r.Method == http.MethodDelete && r.URL.Path == "/v1beta/runtimes/"+runtimeID:
					deletes.Add(1)
					_, _ = w.Write([]byte(`{}`))
				case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes/"+runtimeID:
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND"}}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			cli, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: srv.URL, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			_, err = cli.Assign(context.Background(), "fixture-tok", AssignOptions{Accelerator: "T4"})
			if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || deletes.Load() != 1 {
				t.Fatalf("有限轮非标 503 (%s) 不得抹除待核对：deletes=%d err=%v", tc.body, deletes.Load(), err)
			}
		})
	}

	// 对照正例：谷歌标准 UNAVAILABLE 503 封套继续准确识别为结构化无库存。
	t.Run("标准UNAVAILABLE_503封套正常识别", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v1beta/runtimespecs" {
				_, _ = w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":503,"status":"UNAVAILABLE","message":"no capacity"}}`))
		}))
		defer srv.Close()
		cli, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: srv.URL, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatal(err)
		}
		rec := AllocationReceipt{RecordClaim: func(string, string) error { return nil }}
		_, err = cli.Assign(context.Background(), "fixture-tok", AssignOptions{Accelerator: "T4", Receipt: &rec})
		if !rec.HTTPComplete || !errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("标准 503 UNAVAILABLE 应识别为完整无库存拒绝：complete=%v err=%v", rec.HTTPComplete, err)
		}
	})
}
