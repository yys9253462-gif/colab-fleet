package mcp

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestAuditAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s := NewService(nil, WithRequestLogger(func(ctx context.Context, _ string, _ string, _ int, _ int64, _ string) {
		if _, ok := ctx.Deadline(); ctx.Err() != nil || !ok {
			t.Error("审计应使用独立限时上下文")
		}
	}))
	s.recordMCPAudit(ctx, "", "tool", 499, 0, "")
}

// TestUnauthAuditNonBlockingDropAndWindowRollover 验证未注入异步记录器时 401 写库并发闸门非阻塞丢弃，以及窗口滑过后限流自动复位。
func TestUnauthAuditNonBlockingDropAndWindowRollover(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "mcp_unauth_sem.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	s := NewService(store)
	// 1. 预先占满 401 写库并发闸门，验证后续 401 审计立即非阻塞丢弃且不写库。
	s.unauthWriteSem <- struct{}{}
	done := make(chan struct{})
	go func() {
		s.recordMCPAuditWithSource(ctx, "198.51.100.88", "", "mcp.auth", http.StatusUnauthorized, 1, "无效密钥")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("未认证 401 写库闸门被占用时发生阻塞，未按非阻塞策略立即丢弃")
	}
	<-s.unauthWriteSem

	if s.DroppedUnauthAudits() != 1 {
		t.Fatalf("预期非阻塞丢弃计数为 1，实际 %d", s.DroppedUnauthAudits())
	}
	var cnt int
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_requests WHERE status_code = 401`).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 0 {
		t.Fatalf("被非阻塞丢弃的 401 审计不应写入数据库，实际写入 %d 条", cnt)
	}

	// 2. 验证时间窗口翻页后，单来源限流配额能够恢复而不永久锁死采样。
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	lim := newUnauthAuditLimiter()
	lim.nowFn = func() time.Time { return now }
	for i := 0; i < maxUnauthAuditPerIPPerWindow; i++ {
		if !lim.allow("203.0.113.7") {
			t.Fatalf("窗口内第 %d 次未认证 401 应放行采样", i+1)
		}
	}
	if lim.allow("203.0.113.7") {
		t.Fatal("超过单来源每窗口配额后必须拦截")
	}
	now = now.Add(unauthAuditWindow + time.Second)
	if !lim.allow("203.0.113.7") {
		t.Fatal("滑过统计窗口后单来源采样配额应恢复")
	}
}
