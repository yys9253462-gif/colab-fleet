package colab

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestS54P150PublicOperationPendingDoesNotClearSucceededOp 验证 P1-50：
// 公开接口后台创建操作在 done=true 且 error=nil（已成功建出实例）或空错误对象时，
// PublicOperationPending 绝不能返回 pending=false, err=nil 放行闭合线索；
// 仅当 done=true 且 error 包含明确错误码或错误说明时，才确认未建出实例。
func TestS54P150PublicOperationPendingDoesNotClearSucceededOp(t *testing.T) {
	cases := []struct {
		name        string
		body        string
		wantPending bool
		wantErr     error
	}{
		{
			name:        "排队中返回待定",
			body:        `{"name":"operations/op-1","done":false}`,
			wantPending: true,
		},
		{
			name:        "已成功无错误禁止放行闭合",
			body:        `{"name":"operations/op-1","done":true}`,
			wantPending: true,
		},
		{
			name:        "明确失败错误码确认未建卡",
			body:        `{"name":"operations/op-1","done":true,"error":{"code":8,"message":"RESOURCE_EXHAUSTED"}}`,
			wantPending: false,
		},
		{
			name:        "仅含非零错误码确认未建卡",
			body:        `{"name":"operations/op-1","done":true,"error":{"code":14}}`,
			wantPending: false,
		},
		{
			name:        "空错误封套不得当明确失败",
			body:        `{"name":"operations/op-1","done":true,"error":{}}`,
			wantPending: false,
			wantErr:     ErrInvalidAllocationReply,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1/operations/op-1" {
					t.Errorf("未预期的请求 %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			cli, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: srv.URL, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			pending, err := cli.PublicOperationPending(context.Background(), "fixture-tok", "operations/op-1")
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("期望返回 %v，实际 pending=%v err=%v", tc.wantErr, pending, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("未预期的错误：%v", err)
			}
			if pending != tc.wantPending {
				t.Fatalf("公开接口后台操作待定判定错误：body=%s 期望 pending=%v，实际 pending=%v", tc.body, tc.wantPending, pending)
			}
		})
	}
}

// TestS54P150PublicOperationStateThreeStates 验证公开接口后台操作三态枚举精确区分排队中、已成功与明确失败。
func TestS54P150PublicOperationStateThreeStates(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantState PublicOperationStatus
		wantErr   error
	}{
		{"排队中", `{"name":"operations/op-2","done":false}`, PublicOperationStatusPending, nil},
		{"已成功", `{"name":"operations/op-2","done":true}`, PublicOperationStatusSucceeded, nil},
		{"明确失败", `{"name":"operations/op-2","done":true,"error":{"code":8,"message":"RESOURCE_EXHAUSTED"}}`, PublicOperationStatusFailed, nil},
		{"空错误封套报错", `{"name":"operations/op-2","done":true,"error":{}}`, PublicOperationStatusPending, ErrInvalidAllocationReply},
		{"名称不匹配报错", `{"name":"operations/other","done":true,"error":{"code":8}}`, PublicOperationStatusPending, ErrInvalidAllocationReply},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			cli, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: srv.URL, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			got, err := cli.PublicOperationState(context.Background(), "fixture-tok", "operations/op-2")
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("期望返回 %v，实际 state=%v err=%v", tc.wantErr, got, err)
				}
				return
			}
			if err != nil || got != tc.wantState {
				t.Fatalf("三态判定不符：期望 state=%v err=nil，实际 state=%v err=%v", tc.wantState, got, err)
			}
		})
	}
}
