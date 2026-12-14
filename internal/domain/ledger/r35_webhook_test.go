package ledger

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestR35WebhookMaskEdit(t *testing.T) {
	e := newLedgerTestEnv(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls.Add(1); w.WriteHeader(http.StatusOK) }))
	defer server.Close()
	e.svc.SetAllowPrivateWebhooksForTest(true)
	host := strings.TrimPrefix(server.URL, "http://")
	item := WebhookItem{ID: "fixture", Name: "本地测试", Channel: "generic", URL: "http://user:fixture@" + host + "/old", Enabled: true}
	stored, err := e.svc.encodeWebhooksForStorage([]WebhookItem{item}, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(stored)
	if _, err := e.store.SQL.Exec("INSERT INTO system_settings(key,value_json,updated_at) VALUES('webhooks',?,'')", string(data)); err != nil {
		t.Fatal(err)
	}
	masked := MaskWebhookURL(item.URL)
	item.URL = masked
	if _, err := e.svc.encodeWebhooksForStorage([]WebhookItem{item}, stored); err != nil {
		t.Fatal(err)
	}
	if got, err := e.svc.TestWebhook(t.Context(), WebhookTestRequest{ID: item.ID, URL: masked}, "test"); err != nil || !got.OK {
		t.Fatalf("原样测试失败 %v", err)
	}
	for _, raw := range []string{"http://***@" + host + "/new", "http://***@" + host + "/new?k=v", "http://***:new@" + host + "/***", "http://***@" + host + "?foo=bar", "http://***@127.0.0.1:1/***"} {
		item.URL = raw
		if _, err := e.svc.encodeWebhooksForStorage([]WebhookItem{item}, stored); !errors.Is(err, ErrInvalidLedgerInput) {
			t.Errorf("更改过的掩码可保存 %v", err)
		}
		if _, err := e.svc.TestWebhook(t.Context(), WebhookTestRequest{ID: item.ID, URL: raw}, "test"); !errors.Is(err, ErrInvalidLedgerInput) {
			t.Errorf("更改过的掩码可试发 %v", err)
		}
	}
	if calls.Load() != 1 {
		t.Errorf("错误试发旧通道 %d 次", calls.Load()-1)
	}
}
