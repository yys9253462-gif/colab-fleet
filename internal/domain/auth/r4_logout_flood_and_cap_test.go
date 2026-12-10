// 本文件验证第 4 轮红队 P1-4 伪造 Bearer 登出不淹没审计日志表，以及 P0-3 防爆破失败表硬容量上限淘汰机制。
package auth

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestR4LogoutFakeBearerNoAuditFloodAndFailuresMapHardCap(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "auth_r4.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	svc := NewService(store, 24)
	validTok, _, err := svc.SetupAdmin(ctx, "FAKE-AUTH-R4-PASS-2026-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化管理员失败: %v", err)
	}

	// 1. 伪造 20 个随机 Bearer 连续调 Logout，audit_logs 中 auth.logout 记录数必须恒为 0！
	for i := 0; i < 20; i++ {
		if err := svc.Logout(ctx, fmt.Sprintf("FAKE-RANDOM-BEARER-%d-TEST-ONLY", i)); err != nil {
			t.Fatalf("伪造令牌 Logout 不应返回内部错误: %v", err)
		}
	}
	var logoutCount int
	_ = store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM audit_logs WHERE action = 'auth.logout'`).Scan(&logoutCount)
	if logoutCount != 0 {
		t.Fatalf("未命中的伪造 Bearer 注销不应写入 audit_logs 防审计表被淹没，实际写入 %d 条", logoutCount)
	}

	// 2. 真实会话首次 Logout 写 1 条审计，重复 Logout 不再追加。
	if err := svc.Logout(ctx, validTok); err != nil {
		t.Fatalf("真实会话注销失败: %v", err)
	}
	if err := svc.Logout(ctx, validTok); err != nil {
		t.Fatalf("重复注销不应报错: %v", err)
	}
	_ = store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM audit_logs WHERE action = 'auth.logout'`).Scan(&logoutCount)
	if logoutCount != 1 {
		t.Fatalf("有效会话首次及重复注销应精确写入 1 条审计，实际 %d 条", logoutCount)
	}

	// 3. 验证 s.failures 严格受 loginMaxTrackedKeys 硬容量上限约束（灌入超限 250 个不同来源绝不突破上限）。
	totalFlood := loginMaxTrackedKeys + 250
	for i := 0; i < totalFlood; i++ {
		svc.RecordLoginFailure(fmt.Sprintf("198.51.%d.%d", i/250, i%250))
	}
	svc.limitMu.Lock()
	mapSize := len(svc.failures)
	svc.limitMu.Unlock()
	if mapSize > loginMaxTrackedKeys {
		t.Fatalf("防爆破失败跟踪表超出硬容量上限: size=%d max=%d", mapSize, loginMaxTrackedKeys)
	}
}
