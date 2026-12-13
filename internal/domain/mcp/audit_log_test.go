package mcp

import (
	"context"
	"testing"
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
