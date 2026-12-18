package db

import (
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestMigration0045GatewaySmartRoutingDefault(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "mig_0045.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	files, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, st.SQL, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}

	// 1. 回退至 44 并模拟老站默认 lowest_latency，升级至 45 后必须自动切换为 cache_aware。
	for _, oldStrategy := range []string{"lowest_latency", "", "health_first", "least_loaded", "priority"} {
		if _, err := provider.DownTo(ctx, 44); err != nil {
			t.Fatalf("回退至 44 失败: %v", err)
		}
		if _, err := st.SQL.ExecContext(ctx, `
			INSERT INTO gateway_config (id, routing_strategy, circuit_breaker_threshold, circuit_breaker_cooldown_seconds, max_retries, timeout_seconds, updated_at)
			VALUES (1, ?, 3, 60, 2, 300, '2026-12-19T00:00:00Z')
			ON CONFLICT(id) DO UPDATE SET routing_strategy = excluded.routing_strategy`, oldStrategy); err != nil {
			t.Fatalf("写入旧策略 %q 失败: %v", oldStrategy, err)
		}
		if _, err := provider.Up(ctx); err != nil {
			t.Fatalf("升级至 45 失败（旧策略=%q）: %v", oldStrategy, err)
		}
		var got string
		if err := st.SQL.QueryRowContext(ctx, `SELECT routing_strategy FROM gateway_config WHERE id = 1`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != "cache_aware" {
			t.Fatalf("旧策略 %q 升级 0045 后应自动切换为 cache_aware，实际 %q", oldStrategy, got)
		}
	}

	// 2. 反向保护：管理员显式选择的自定义策略（如 round_robin / failover）升级时必须完整保留。
	for _, explicit := range []string{"round_robin", "failover", "lowest_cost", "highest_balance", "least_inflight"} {
		if _, err := provider.DownTo(ctx, 44); err != nil {
			t.Fatalf("回退至 44 失败: %v", err)
		}
		if _, err := st.SQL.ExecContext(ctx, `UPDATE gateway_config SET routing_strategy = ? WHERE id = 1`, explicit); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.Up(ctx); err != nil {
			t.Fatalf("升级至 45 失败（显式策略=%q）: %v", explicit, err)
		}
		var got string
		if err := st.SQL.QueryRowContext(ctx, `SELECT routing_strategy FROM gateway_config WHERE id = 1`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != explicit {
			t.Fatalf("显式策略 %q 升级 0045 后不应被覆盖，实际 %q", explicit, got)
		}
	}

	// 3. 验证 0045 Down 可逆回退 cache_aware -> lowest_latency。
	if _, err := st.SQL.ExecContext(ctx, `UPDATE gateway_config SET routing_strategy = 'cache_aware' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 44); err != nil {
		t.Fatalf("0045 Down 失败: %v", err)
	}
	var rolledBack string
	if err := st.SQL.QueryRowContext(ctx, `SELECT routing_strategy FROM gateway_config WHERE id = 1`).Scan(&rolledBack); err != nil {
		t.Fatal(err)
	}
	if rolledBack != "lowest_latency" {
		t.Fatalf("0045 Down 后应回退至 lowest_latency，实际 %q", rolledBack)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("0045 二次 Up 失败: %v", err)
	}
}
