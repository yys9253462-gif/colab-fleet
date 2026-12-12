package ledger

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestSQLiteTimelineMigrationPreservesRowsAndUsesIndexes(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "timeline.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	migrations, err := goose.NewProvider(goose.DialectSQLite3, store.SQL,
		os.DirFS(filepath.Join("..", "..", "infra", "db", "migrations")), goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.DownTo(ctx, 24); err != nil {
		t.Fatal(err)
	}
	tables := []struct{ name, insert, filter, index string }{
		{"ledger_records", "INSERT INTO ledger_records(id,gpu_type,mode,created_at) VALUES(?,'T4','simulation',?)",
			"mode='simulation' AND ", "idx_ledger_mode_timeline"},
		{"audit_logs", "INSERT INTO audit_logs(id,action,resource,created_at) VALUES(?,'time.fixture','fixture',?)", "", "idx_audit_timeline"},
	}
	stamps := []struct{ raw, key string }{
		{"2028-02-29 08:45:00.100", "2028-02-29T08:45:00.1"},
		{"2028-02-29T08:45:00.100+00:00", "2028-02-29T08:45:00.1"},
		{"2027-02-29 08:45:00", "2027-02-29 08:45:00"},
		{"坏日期", "坏日期"},
	}
	for _, table := range tables {
		for _, stamp := range stamps {
			if _, err := store.SQL.ExecContext(ctx, table.insert, stamp.raw, stamp.raw); err != nil {
				t.Fatal(err)
			}
		}
	}
	check := func(upgraded bool) {
		t.Helper()
		for _, table := range tables {
			var count int
			if err := store.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table.name).Scan(&count); err != nil || count != len(stamps) {
				t.Fatalf("%s 行数 %d，错误 %v", table.name, count, err)
			}
			for _, stamp := range stamps {
				var raw, key string
				if err := store.Reader().QueryRowContext(ctx, "SELECT created_at, "+utcTimelineKeySQL+" FROM "+table.name+
					" WHERE id=?", stamp.raw).Scan(&raw, &key); err != nil || raw != stamp.raw || key != stamp.key {
					t.Fatalf("%s 原值 %q、排序键 %q，应为 %q、%q，错误 %v", table.name, raw, key, stamp.raw, stamp.key, err)
				}
			}
			if err := store.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_schema WHERE type='index' AND name=?", table.index).Scan(&count); err != nil || (count == 1) != upgraded {
				t.Fatalf("索引 %s 数量 %d，已升级=%v，错误 %v", table.index, count, upgraded, err)
			}
			if !upgraded {
				continue
			}
			rows, err := store.Reader().QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT id,created_at FROM "+table.name+
				" WHERE "+table.filter+utcTimelineWindowSQL+" ORDER BY "+utcTimelineOrderSQL+" LIMIT 50", "2028-02-01", "2028-03-01")
			if err != nil {
				t.Fatal(err)
			}
			var plan []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					rows.Close()
					t.Fatal(err)
				}
				plan = append(plan, detail)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			detail := strings.Join(plan, "\n")
			if !strings.Contains(detail, table.index) || strings.Contains(detail, "TEMP B-TREE") {
				t.Fatalf("%s 的范围查询应使用 %s 并按索引顺序返回，实际计划 %s", table.name, table.index, detail)
			}
		}
	}
	check(false)
	if _, err := migrations.UpTo(ctx, 25); err != nil {
		t.Fatal(err)
	}
	check(true)
	if _, err := migrations.DownTo(ctx, 24); err != nil {
		t.Fatal(err)
	}
	check(false)
}
