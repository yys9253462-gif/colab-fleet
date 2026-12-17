package colab

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// TestS55M1002PublicSyncDoneOperationRecordsOperationName 验证 M10-02：
// 公开接口 POST /v1beta/runtimes 同步返回 done=true 且非明确失败的回执（{"name":"operations/...","done":true}）时，
// 不限轮必须落盘 record(id, op.Name)，确保后续遭遇取消、最终一致性 404 或连接信息不完整转入复核后，
// 复核器可凭借 claim.Operation 调用 PublicOperationPending/State 防护不误闭真实计费实例。
func TestS55M1002PublicSyncDoneOperationRecordsOperationName(t *testing.T) {
	t.Run("同步完成创建后GET撞上最终一致性404_必须已落盘后台操作名", func(t *testing.T) {
		var mu sync.Mutex
		var runtimeID string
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
				_, _ = w.Write([]byte(`{"name":"operations/op-sync-404","done":true}`))
			case id != "" && r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes/"+id:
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
		var claims [][2]string
		rec := AllocationReceipt{
			RecordClaim: func(endpoint, operation string) error {
				claims = append(claims, [2]string{endpoint, operation})
				return nil
			},
		}
		_, err = cli.Assign(t.Context(), "fixture-tok", AssignOptions{Accelerator: "T4", Receipt: &rec})
		if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("GET 撞上 404 时应返回 ErrRuntimeCleanupUnconfirmed，实际：%v", err)
		}
		if len(claims) < 2 || claims[len(claims)-1] != [2]string{runtimeID, "operations/op-sync-404"} {
			t.Fatalf("同步完成创建回执必须落盘后台操作名 operations/op-sync-404，实际记录线索：%v", claims)
		}
	})

	t.Run("同步完成创建后遇取消_必须已落盘后台操作名", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var mu sync.Mutex
		var runtimeID string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/v1beta/runtimespecs":
				_, _ = w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
				mu.Lock()
				runtimeID = r.URL.Query().Get("runtimeId")
				mu.Unlock()
				cancel()
				_, _ = w.Write([]byte(`{"name":"operations/op-sync-cancel","done":true}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cli, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: srv.URL, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatal(err)
		}
		var claims [][2]string
		rec := AllocationReceipt{
			RecordClaim: func(endpoint, operation string) error {
				claims = append(claims, [2]string{endpoint, operation})
				return nil
			},
		}
		_, err = cli.Assign(ctx, "fixture-tok", AssignOptions{Accelerator: "T4", Receipt: &rec})
		if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || !errors.Is(err, context.Canceled) {
			t.Fatalf("同步完成后遇取消应返回取消+待核对，实际：%v", err)
		}
		if len(claims) < 2 || claims[len(claims)-1] != [2]string{runtimeID, "operations/op-sync-cancel"} {
			t.Fatalf("同步完成遇取消时必须落盘后台操作名，实际线索：%v", claims)
		}
	})

	t.Run("同步完成但空错误封套_同样落盘操作名供复核", func(t *testing.T) {
		var mu sync.Mutex
		var runtimeID string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v1beta/runtimespecs" {
				_, _ = w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
				return
			}
			mu.Lock()
			runtimeID = r.URL.Query().Get("runtimeId")
			mu.Unlock()
			_, _ = w.Write([]byte(`{"name":"operations/op-sync-empty-err","done":true,"error":{}}`))
		}))
		defer srv.Close()

		cli, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: srv.URL, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatal(err)
		}
		var claims [][2]string
		rec := AllocationReceipt{
			RecordClaim: func(endpoint, operation string) error {
				claims = append(claims, [2]string{endpoint, operation})
				return nil
			},
		}
		_, err = cli.Assign(t.Context(), "fixture-tok", AssignOptions{Accelerator: "T4", Receipt: &rec})
		if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || !errors.Is(err, ErrInvalidAllocationReply) {
			t.Fatalf("同步空错误封套应返回无效回执+待核对，实际：%v", err)
		}
		if len(claims) < 2 || claims[len(claims)-1] != [2]string{runtimeID, "operations/op-sync-empty-err"} {
			t.Fatalf("非明确失败的同步回执应落盘操作名，实际线索：%v", claims)
		}
	})

	t.Run("对照正例_同步明确失败带有效RPC错不重复落盘操作名", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v1beta/runtimespecs" {
				_, _ = w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"name":"operations/op-sync-fail","done":true,"error":{"code":8,"message":"RESOURCE_EXHAUSTED"}}`))
		}))
		defer srv.Close()

		cli, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: srv.URL, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatal(err)
		}
		var claims [][2]string
		rec := AllocationReceipt{
			RecordClaim: func(endpoint, operation string) error {
				claims = append(claims, [2]string{endpoint, operation})
				return nil
			},
		}
		_, err = cli.Assign(t.Context(), "fixture-tok", AssignOptions{Accelerator: "T4", Receipt: &rec})
		if !errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("同步明确 RPC 8 失败应返回无库存且不待核对，实际：%v", err)
		}
		if len(claims) != 1 || claims[0][1] != "" {
			t.Fatalf("同步明确失败回执不应落盘操作名，实际线索：%v", claims)
		}
	})
}
