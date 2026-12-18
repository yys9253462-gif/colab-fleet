package core

import (
	"context"
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

func TestResolveRuntimeModePriorityAndFallback(t *testing.T) {
	ctx := context.Background()
	conn, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开内存 SQLite 失败: %v", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `CREATE TABLE system_settings (key TEXT PRIMARY KEY, value_json TEXT NOT NULL)`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}

	// 1. 表空且 q=nil 时回退 fallback（空 fallback 兜底 live）。
	if got := ResolveRuntimeMode(ctx, nil, ""); got != ModeLive {
		t.Fatalf("空连接与空回退应返回 live，实际 %q", got)
	}
	if got := ResolveRuntimeMode(ctx, conn, ModeSimulation); got != ModeSimulation {
		t.Fatalf("空表应返回传入 fallback simulation，实际 %q", got)
	}

	// 2. 仅有遗留 key='mode' 时生效。
	_, _ = conn.ExecContext(ctx, `INSERT INTO system_settings (key, value_json) VALUES ('mode', '"simulation"')`)
	if got := ResolveRuntimeMode(ctx, conn, ModeLive); got != ModeSimulation {
		t.Fatalf("兜底 key='mode' 应解析为 simulation，实际 %q", got)
	}

	// 3. key='runtime_mode' 优先级高于 key='mode'（含对象封装）。
	_, _ = conn.ExecContext(ctx, `INSERT INTO system_settings (key, value_json) VALUES ('runtime_mode', '{"mode":"live"}')`)
	if got := ResolveRuntimeMode(ctx, conn, ModeSimulation); got != ModeLive {
		t.Fatalf("key='runtime_mode' 应覆盖 key='mode' 返回 live，实际 %q", got)
	}

	// 4. 非法值被安全忽略并回落到合法的 key='mode'。
	_, _ = conn.ExecContext(ctx, `UPDATE system_settings SET value_json = '"invalid_mode"' WHERE key = 'runtime_mode'`)
	if got := ResolveRuntimeMode(ctx, conn, ModeLive); got != ModeSimulation {
		t.Fatalf("runtime_mode 非法时应回退至合法 mode=simulation，实际 %q", got)
	}
}

func TestNormalizeRoutingStrategy(t *testing.T) {
	validCases := map[string]string{
		"least_inflight":  "least_inflight",
		"cache_aware":     "cache_aware",
		"round_robin":     "round_robin",
		"lowest_latency":  "lowest_latency",
		"lowest_cost":     "lowest_cost",
		"highest_balance": "highest_balance",
		"failover":        "failover",
		"HEALTH_FIRST":    "cache_aware",
		"least_loaded":    "cache_aware",
		"priority":        "cache_aware",
		"   ":             "cache_aware",
	}
	for raw, want := range validCases {
		got, ok := NormalizeRoutingStrategy(raw)
		if !ok || got != want {
			t.Fatalf("NormalizeRoutingStrategy(%q) = (%q, %v)，期望 (%q, true)", raw, got, ok, want)
		}
	}
	for _, bad := range []string{"random", "weighted", "sql_inject;drop"} {
		if got, ok := NormalizeRoutingStrategy(bad); ok || got != "" {
			t.Fatalf("反向断言失败：非法策略 %q 必须被拦截，实际 (%q, %v)", bad, got, ok)
		}
	}
}

func TestResolveOriginFromHeadersAndActiveStatuses(t *testing.T) {
	if got := ResolveOriginFromHeaders("colab.example.test", "https, http"); got != "https://colab.example.test" {
		t.Fatalf("多级反代 X-Forwarded-Proto 应取首段 https，实际 %q", got)
	}
	if got := ResolveOriginFromHeaders("colab.example.test, internal:8080", "HTTPS , http"); got != "https://colab.example.test" {
		t.Fatalf("多级反代 Host 应取首段并规范协议，实际 %q", got)
	}
	if got := ResolveOriginFromHeaders("127.0.0.1:8765", "javascript"); got != "http://127.0.0.1:8765" {
		t.Fatalf("非法协议头应安全回退 http，实际 %q", got)
	}
	if got := ResolveOriginFromHeaders("evil.com/path", "https"); got != "" {
		t.Fatalf("含路径污染的 Host 应返回空串，实际 %q", got)
	}

	if len(ActiveDeploymentStatuses) != 6 {
		t.Fatalf("活跃部署状态数量应为 6，实际 %d", len(ActiveDeploymentStatuses))
	}
	for _, st := range []string{"running", "deployed", "deploying", "starting", "loading", "downloading"} {
		if !IsActiveDeploymentStatus(st) {
			t.Fatalf("状态 %q 应识别为活跃占位状态", st)
		}
	}
	if IsActiveDeploymentStatus("stopped") || IsActiveDeploymentStatus("failed") {
		t.Fatal("stopped/failed 不应被判定为活跃占位状态")
	}
}

func TestEnablePublicDocsSettingDefaultFalseAndEnvToggle(t *testing.T) {
	t.Setenv("COLAB_NEXUS_ENABLE_PUBLIC_DOCS", "")
	if s := LoadSettings(); s.EnablePublicDocs {
		t.Fatal("安全默认断言失败：COLAB_NEXUS_ENABLE_PUBLIC_DOCS 未设置时默认必须为 false")
	}
	t.Setenv("COLAB_NEXUS_ENABLE_PUBLIC_DOCS", "true")
	if s := LoadSettings(); !s.EnablePublicDocs {
		t.Fatal("显式设置 COLAB_NEXUS_ENABLE_PUBLIC_DOCS=true 时应启用公网文档开关")
	}
	t.Setenv("COLAB_NEXUS_ENABLE_PUBLIC_DOCS", "1")
	if s := LoadSettings(); !s.EnablePublicDocs {
		t.Fatal("显式设置 COLAB_NEXUS_ENABLE_PUBLIC_DOCS=1 时应启用公网文档开关")
	}
}
