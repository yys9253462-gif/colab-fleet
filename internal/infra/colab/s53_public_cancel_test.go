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

// S53 P0-01：公开接口创建请求在途时任务被停止，必须收完回执拿到后台操作名，
// 不限轮登记操作名并保留待核对，有限轮等操作落定后再删除并确认不存在。
func newS53CancelDuringPublicCreate(t *testing.T, cancel context.CancelFunc) (*Client, *atomic.Int32, *atomic.Int32, *atomic.Int32, *string) {
	t.Helper()
	var polls, deletes, gets atomic.Int32
	var mu sync.Mutex
	runtimeID := new(string)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		id := *runtimeID
		mu.Unlock()
		switch {
		case r.URL.Path == "/v1beta/runtimespecs":
			w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			mu.Lock()
			*runtimeID = r.URL.Query().Get("runtimeId")
			mu.Unlock()
			// 请求已抵达服务器，停止任务恰在响应传回之前发生。
			cancel()
			w.Write([]byte(`{"name":"operations/s53"}`))
		case r.URL.Path == "/v1/operations/s53":
			polls.Add(1)
			w.Write([]byte(`{"name":"operations/s53","done":true}`))
		case id != "" && r.URL.Path == "/v1beta/runtimes/"+id && r.Method == http.MethodDelete:
			deletes.Add(1)
			w.Write([]byte("{}"))
		case id != "" && r.URL.Path == "/v1beta/runtimes/"+id && r.Method == http.MethodGet:
			gets.Add(1)
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":{"status":"NOT_FOUND"}}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return client, &polls, &deletes, &gets, runtimeID
}

func TestS53P0_01PublicCreateCancelledKeepsOperationForReview(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, _, deletes, _, runtimeID := newS53CancelDuringPublicCreate(t, cancel)
	var claims [][2]string
	receipt := &AllocationReceipt{RecordClaim: func(endpoint, op string) error {
		claims = append(claims, [2]string{endpoint, op})
		return nil
	}}
	_, err := client.Assign(ctx, "fixture", AssignOptions{Accelerator: "T4", Receipt: receipt})
	if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || !errors.Is(err, context.Canceled) {
		t.Fatalf("不限轮停止时应保留待核对，实际 %v", err)
	}
	if len(claims) < 2 || claims[len(claims)-1] != [2]string{*runtimeID, "operations/s53"} {
		t.Fatalf("未登记后台操作名，线索 %v", claims)
	}
	if deletes.Load() != 0 {
		t.Fatal("不限轮不应在库内直接删除")
	}
}

func TestS53P0_01PublicCreateCancelledFiniteWaitsOperationBeforeDelete(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, polls, deletes, gets, _ := newS53CancelDuringPublicCreate(t, cancel)
	_, err := client.Assign(ctx, "fixture", AssignOptions{Accelerator: "T4"})
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrRuntimeCleanupUnconfirmed) || polls.Load() != 1 || deletes.Load() != 1 || gets.Load() != 1 {
		t.Fatalf("有限轮停止应等操作落定后删除并确认，err=%v polls=%d deletes=%d gets=%d", err, polls.Load(), deletes.Load(), gets.Load())
	}
}
