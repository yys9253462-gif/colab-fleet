package auth

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func openSimulatedSharedAuthPair(t *testing.T) (*Service, *Service, *db.Store) {
	t.Helper()
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "cl64_shared_auth.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败：%v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.Dialect = db.DialectPostgres
	return NewService(store, 24), NewService(store, 24), store
}

func TestCL64_B08_05_SharedPrivBucketFailClosedAndIPv6Slash48(t *testing.T) {
	t.Run("PG共享模式下预留桶跨副本共享且不挤占主表2048计数", func(t *testing.T) {
		svcA, svcB, store := openSimulatedSharedAuthPair(t)
		ctx := context.Background()
		if _, _, err := svcA.SetupAdmin(ctx, "CL64-Shared-Admin-Pass!"); err != nil {
			t.Fatalf("初始化管理员失败：%v", err)
		}

		// 在共享表填满 2048 条公网已锁定来源
		expMS := time.Now().Add(3 * time.Minute).UnixMilli()
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < loginMaxTrackedKeys; i++ {
			sh := fmt.Sprintf("pubhash-%06d", i)
			if _, err := tx.ExecContext(ctx, `INSERT INTO control_login_limits(source_hash, masked, attempts, expires_ms) VALUES (?, '198.51.0.*', ?, ?)`, sh, loginMaxFailures, expMS); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		// 实例 A 回环失败 5 次 -> 实例 B 回环失败 5 次：必须在第 10 次触发跨副本锁定！
		for i := 0; i < 5; i++ {
			if _, _, _, err := svcA.Login(ctx, "wrong-pass", "127.0.0.1"); !errors.Is(err, ErrInvalidCredentials) {
				t.Fatalf("实例 A 第 %d 次预期 ErrInvalidCredentials，实际 %v", i+1, err)
			}
		}
		for i := 0; i < 4; i++ {
			if _, _, _, err := svcB.Login(ctx, "wrong-pass", "127.0.0.1"); !errors.Is(err, ErrInvalidCredentials) {
				t.Fatalf("实例 B 第 %d 次预期 ErrInvalidCredentials，实际 %v", i+6, err)
			}
		}
		if _, _, retrySec, err := svcB.Login(ctx, "wrong-pass", "127.0.0.1"); !errors.Is(err, ErrRateLimited) || retrySec <= 0 {
			t.Fatalf("共享模式下预留桶未跨副本共享！累计第 10 次预期 ErrRateLimited，实际 err=%v retry=%d", err, retrySec)
		}
		// 主表 2048 锁定数统计绝不能把预留桶算成第 2049 条
		if got := svcA.MainTableLockedCount(ctx); got != loginMaxTrackedKeys {
			t.Fatalf("MainTableLockedCount 预期严格为 %d，实际 %d", loginMaxTrackedKeys, got)
		}
	})

	t.Run("共享表查询故障时MainTableLockedCount绝不静默返回0放行", func(t *testing.T) {
		svcA, _, store := openSimulatedSharedAuthPair(t)
		_ = store.Close()
		if got := svcA.MainTableLockedCount(context.Background()); got == 0 {
			t.Fatalf("共享防爆破表查库失败时 MainTableLockedCount 静默返回 0（fail-open），存在绕过风险")
		}
	})

	t.Run("同一IPv6_48网段多64子网被锁定后自动联动拦截防低成本占满2016槽", func(t *testing.T) {
		svc := openTestAuthService(t)
		ctx := context.Background()
		if _, _, err := svc.SetupAdmin(ctx, "CL64-IPv6-Admin-Pass!"); err != nil {
			t.Fatal(err)
		}
		// 模拟同一 /48（2001:db8:beef::/48）下已有 8 个不同 /64 子网均被锁定
		for sub := 1; sub <= 8; sub++ {
			ip := fmt.Sprintf("2001:db8:beef:%x::1", sub)
			for j := 0; j < loginMaxFailures; j++ {
				svc.RecordLoginFailure(ip)
			}
		}
		// 同 /48 下第 9 个新 /64 子网发起错误登录应立即被 /48 聚合护栏拦下 429，不能再无限开新槽
		_, _, retrySec, err := svc.Login(ctx, "wrong-pass", "2001:db8:beef:9999::1")
		if !errors.Is(err, ErrRateLimited) || retrySec <= 0 {
			t.Fatalf("同 IPv6 /48 已有 8 个锁定 /64 子网时，第 9 个新 /64 应被聚合护栏拦为 429，实际 err=%v retry=%d", err, retrySec)
		}
	})
}
