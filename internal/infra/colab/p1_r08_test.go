package colab

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// 有限轮数下公开接口结构化 503：操作从未建立，删除成功后应按运行时 ID 确认不存在并返回原错误。
func TestP1R08Structured503WithoutOperationConfirmsAbsence(t *testing.T) {
	var deletes, gets atomic.Int32
	var runtimeID string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1beta/runtimespecs":
			w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
		case r.Method == "POST" && r.URL.Path == "/v1beta/runtimes":
			runtimeID = r.URL.Query().Get("runtimeId")
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"error":{"code":503,"status":"UNAVAILABLE","message":"no capacity"}}`))
		case r.URL.Path == "/v1beta/runtimes/"+runtimeID && r.Method == "DELETE":
			deletes.Add(1)
			w.Write([]byte("{}"))
		case r.URL.Path == "/v1beta/runtimes/"+runtimeID && r.Method == "GET":
			gets.Add(1)
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND"}}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Assign(context.Background(), "fixture", AssignOptions{Accelerator: "T4"})
	if err == nil || errors.Is(err, ErrRuntimeCleanupUnconfirmed) || deletes.Load() != 1 || gets.Load() != 1 {
		t.Fatalf("delete=%d get=%d unconfirmed=%v err=%v", deletes.Load(), gets.Load(), errors.Is(err, ErrRuntimeCleanupUnconfirmed), err)
	}
	if !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("应保留无库存原错误：%v", err)
	}
}
