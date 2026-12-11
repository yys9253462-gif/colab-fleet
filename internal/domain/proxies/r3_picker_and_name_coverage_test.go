// 本文件攻克第 3 轮代理域 subscriptionSyncFailure 与 deriveDefaultSubName 零覆盖路径。
package proxies

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestR3SaveSubscriptionErrorAndDeriveDefaultSubName(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "proxies_r3.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	vault := core.NewVaultWithSecret(tmp, "FAKE-PROXIES-R3-KEY-TEST-ONLY")
	svc := NewService(store, vault)
	nowISO := core.UTCNowISO()

	// 1. 覆盖 subscriptionSyncFailure：写入含超长文本与查询密钥的错误并验证落库已脱敏截断。
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO proxy_subscriptions (id, name, source_type, url_encrypted, enabled, created_at, updated_at)
		VALUES ('sub-err-1', '异常测试源', 'url', '', 1, ?, ?)`, nowISO, nowISO)
	if err != nil {
		t.Fatalf("插入测试订阅失败: %v", err)
	}
	err = svc.subscriptionSyncFailure(ctx, "sub-err-1", "拉取失败 https://sub.example.invalid/feed?token=FAKE-SECRET-TOKEN "+strings.Repeat("x", 300), nowISO, 0)

	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("同步失败应提示可读原因：%v", err)
	}

	var savedErr string
	if err := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(last_error, '') FROM proxy_subscriptions WHERE id = 'sub-err-1'`).Scan(&savedErr); err != nil {
		t.Fatalf("回读订阅错误失败: %v", err)
	}
	if savedErr == "" || strings.Contains(savedErr, "FAKE-SECRET-TOKEN") {
		t.Fatalf("subscriptionSyncFailure 未写入或未脱敏: %q", savedErr)
	}

	// 2. 覆盖 deriveDefaultSubName 三条分支：显式名称、URL 域名推导、无 URL 手工导入默认名。
	if got := deriveDefaultSubName("https://edge.example.invalid/sub", "  自定义名称  "); got != "自定义名称" {
		t.Fatalf("显式推荐名分支异常: %q", got)
	}
	if got := deriveDefaultSubName("https://edge.example.invalid:8443/sub", ""); got != "订阅 · edge.example.invalid" {
		t.Fatalf("URL 域名推导分支异常: %q", got)
	}
	if got := deriveDefaultSubName("", ""); !strings.HasPrefix(got, "手工导入节点") {
		t.Fatalf("手工导入默认名分支异常: %q", got)
	}
}
