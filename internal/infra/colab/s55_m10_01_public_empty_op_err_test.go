package colab

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

// TestS55M1001PublicOperationEmptyErrorEnvelopeAlignedWithTriState 验证 M10-01：
// 公开接口创建与放弃补删路径收到 done=true 且 error:{}（Code==0 且 Message 全空白）空错误封套时，
// 必须与三态查询（assignment_review.go）保持一致：
// 1）不限轮返回同时包含 ErrInvalidAllocationReply 与 ErrRuntimeCleanupUnconfirmed 的错误（不返回普通 *RuntimeOperationError 导致误闭线索）；
// 2）有限轮走 abandonPublicCreate 执行 publicDelete 与 GetAssignment 补删复查；
// 3）取消后在 abandonPublicCreate 轮询等到 done=true, error:{} 时不得在第 435 行跳过补删与复查；
// 4）对照正例：带有效 Code/Message 的 done=true 操作错误仍按 *RuntimeOperationError 放行。
func TestS55M1001PublicOperationEmptyErrorEnvelopeAlignedWithTriState(t *testing.T) {
	t.Run("不限轮同步返回空error封套_返回ErrInvalidAllocationReply与ErrRuntimeCleanupUnconfirmed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v1beta/runtimespecs" {
				_, _ = w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"name":"operations/op-empty-sync","done":true,"error":{"code":0,"message":"   "}}`))
		}))
		defer srv.Close()

		cli, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: srv.URL, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatal(err)
		}
		rec := AllocationReceipt{RecordClaim: func(string, string) error { return nil }}
		_, err = cli.Assign(t.Context(), "fixture-tok", AssignOptions{Accelerator: "T4", Receipt: &rec})
		var opErr *RuntimeOperationError
		if errors.As(err, &opErr) {
			t.Fatalf("空 error 封套不得返回普通 *RuntimeOperationError（否则会误闭线索），实际：%v", err)
		}
		if !errors.Is(err, ErrInvalidAllocationReply) || !errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("不限轮空 error 封套必须返回 ErrInvalidAllocationReply + ErrRuntimeCleanupUnconfirmed，实际：%v", err)
		}
	})

	t.Run("有限轮同步返回空error封套_必须转入abandonPublicCreate补删并复查", func(t *testing.T) {
		var mu sync.Mutex
		var runtimeID string
		var deletes, gets atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			mu.Lock()
			id := runtimeID
			mu.Unlock()
			switch {
			case r.URL.Path == "/v1beta/runtimespecs":
				_, _ = w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
				mu.Lock()
				runtimeID = r.URL.Query().Get("runtimeId")
				mu.Unlock()
				_, _ = w.Write([]byte(`{"name":"operations/op-empty-finite","done":true,"error":{}}`))
			case id != "" && r.Method == http.MethodDelete && r.URL.Path == "/v1beta/runtimes/"+id:
				deletes.Add(1)
				_, _ = w.Write([]byte(`{}`))
			case id != "" && r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes/"+id:
				gets.Add(1)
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
		_, err = cli.Assign(t.Context(), "fixture-tok", AssignOptions{Accelerator: "T4"})
		var opErr *RuntimeOperationError
		if errors.As(err, &opErr) || !errors.Is(err, ErrInvalidAllocationReply) {
			t.Fatalf("有限轮空 error 封套应返回 ErrInvalidAllocationReply 而非 *RuntimeOperationError，实际：%v", err)
		}
		if deletes.Load() != 1 || gets.Load() != 1 {
			t.Fatalf("有限轮空 error 封套必须经 abandonPublicCreate 执行补删与 GetAssignment 复查，实际 deletes=%d gets=%d", deletes.Load(), gets.Load())
		}
	})

	t.Run("有限轮取消后abandonPublicCreate轮询等到空error封套_不得跳过补删与复查", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var mu sync.Mutex
		var runtimeID string
		var deletes, gets atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			mu.Lock()
			id := runtimeID
			mu.Unlock()
			switch {
			case r.URL.Path == "/v1beta/runtimespecs":
				_, _ = w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
				mu.Lock()
				runtimeID = r.URL.Query().Get("runtimeId")
				mu.Unlock()
				cancel()
				_, _ = w.Write([]byte(`{"name":"operations/op-abandon-empty","done":false}`))
			case r.URL.Path == "/v1/operations/op-abandon-empty":
				_, _ = w.Write([]byte(`{"name":"operations/op-abandon-empty","done":true,"error":{}}`))
			case id != "" && r.Method == http.MethodDelete && r.URL.Path == "/v1beta/runtimes/"+id:
				deletes.Add(1)
				_, _ = w.Write([]byte(`{}`))
			case id != "" && r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes/"+id:
				gets.Add(1)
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
		_, err = cli.Assign(ctx, "fixture-tok", AssignOptions{Accelerator: "T4"})
		if deletes.Load() != 1 || gets.Load() != 1 {
			t.Fatalf("abandonPublicCreate 遇到空 error 封套绝不得跳过补删与复查，实际 deletes=%d gets=%d err=%v", deletes.Load(), gets.Load(), err)
		}
	})

	t.Run("对照正例_携带有效RPC错误码时仍返回RuntimeOperationError", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v1beta/runtimespecs" {
				_, _ = w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"name":"operations/op-valid-err","done":true,"error":{"code":8,"message":"RESOURCE_EXHAUSTED"}}`))
		}))
		defer srv.Close()

		cli, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: srv.URL, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatal(err)
		}
		rec := AllocationReceipt{RecordClaim: func(string, string) error { return nil }}
		_, err = cli.Assign(t.Context(), "fixture-tok", AssignOptions{Accelerator: "T4", Receipt: &rec})
		var opErr *RuntimeOperationError
		if !errors.As(err, &opErr) || opErr.Code != 8 || !errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("明确有效 RPC 8 错误应返回 *RuntimeOperationError 且匹配 ErrNoCapacity，实际：%v", err)
		}
	})
}
