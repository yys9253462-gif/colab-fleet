package gateway

import (
	"context"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuditCancelledGateway(t *testing.T) {
	store, e := db.Open(t.Context(), filepath.Join(t.TempDir(), "qa.db"), "")
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	s := NewService(store)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.LogRequest(ctx, GatewayRequestLog{Protocol: "chat", StatusCode: 499, Mode: "simulation"})
	var n int
	if err := store.Reader().QueryRow("SELECT COUNT(*) FROM gateway_requests WHERE status_code=499").Scan(&n); err != nil || n != 1 {
		t.Errorf("请求中断记录丢失 %d %v", n, err)
	}
}
func TestAuditVoiceRetries(t *testing.T) {
	src, err := os.ReadFile("voices.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(src), "db.RunWithRetry(") < 3 {
		t.Fatal("训练音色登记或删除缺写入重试")
	}
}
