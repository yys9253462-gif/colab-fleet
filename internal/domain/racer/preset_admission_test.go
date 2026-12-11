package racer

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 默认验证 SQLite；提供测试 PostgreSQL URL 时，每个用例独立建 schema、执行迁移并清理。
func presetAdmissionService(t *testing.T) *Service {
	t.Helper()
	dsn := os.Getenv("NEXUS_TEST_PRESET_PG_DSN")
	if dsn == "" {
		return newRacerTestEnv(t, nil, nil).svc
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatal("请提供测试 PostgreSQL 的连接 URL")
	}
	admin, err := db.OpenPostgresWithOptions(t.Context(), dsn, db.PostgresPoolOptions{SkipMigrate: true})
	if err != nil {
		t.Fatal("无法连接测试 PostgreSQL")
	}
	t.Cleanup(func() { admin.Close() })
	schema := "racer_preset_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.SQL.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.SQL.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
			t.Error(err)
		}
	})
	query := u.Query()
	query.Set("search_path", schema)
	u.RawQuery = query.Encode()
	store, err := db.OpenPostgres(t.Context(), u.String())
	if err != nil {
		t.Fatal("无法初始化独立的预设测试 schema")
	}
	t.Cleanup(func() { store.Close() })
	svc := NewService(store, nil, nil, core.ModeSimulation, nil, nil)
	t.Cleanup(svc.Shutdown)
	return svc
}

// PostgreSQL 的 SHARE 锁允许旧实现完成两个 SELECT，但会挡住写入。
// 拿到闸门后的等待数量后再放行，不依赖调度先后或网络速度。
func holdPresetWrites(t *testing.T, store *db.Store) (wait func(int), release func()) {
	t.Helper()
	ctx := t.Context()
	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	if store.Dialect == db.DialectPostgres {
		if _, err := tx.ExecContext(ctx, "LOCK TABLE racer_presets IN SHARE MODE"); err != nil {
			t.Fatal(err)
		}
	}
	before := store.SQL.Stats().WaitCount
	return func(n int) {
			t.Helper()
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				waiting := int(store.SQL.Stats().WaitCount - before)
				if store.Dialect == db.DialectPostgres {
					if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_locks WHERE locktype='relation'
					AND relation='racer_presets'::regclass AND NOT granted`).Scan(&waiting); err != nil {
						t.Fatal(err)
					}
				}
				if waiting >= n {
					return
				}
				time.Sleep(time.Millisecond * 5)
			}
			t.Fatalf("等待保存预设的事务未达到 %d 个", n)
		}, func() {
			t.Helper()
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
		}
}

func TestConcurrentPresetAdmission(t *testing.T) {
	for _, scenario := range []string{"不同名竞争最后名额", "大小写不同的同名预设"} {
		t.Run(scenario, func(t *testing.T) {
			svc := presetAdmissionService(t)
			ctx := t.Context()
			other := NewService(svc.store, svc.vault, nil, core.ModeSimulation, nil, nil)
			t.Cleanup(other.Shutdown)
			names := [2]string{"Morning", " morning "}
			startCount := 0
			wantErr := ErrPresetConflict
			if scenario == "不同名竞争最后名额" {
				names = [2]string{"first", "second"}
				wantErr = ErrPresetLimit
				startCount = MaxPresetsLimit - 1
				for i := 0; i < startCount; i++ {
					id := fmt.Sprintf("seed-%d", i)
					if _, err := svc.store.SQL.ExecContext(ctx, `INSERT INTO racer_presets(id,name,gpu_tiers_json,created_at,updated_at)
						VALUES(?,?,'["T4"]','','')`, id, id); err != nil {
						t.Fatal(err)
					}
				}
			}
			wait, release := holdPresetWrites(t, svc.store)
			done := make(chan error, 2)
			for i, svc := range []*Service{svc, other} {
				go func() {
					_, err := svc.CreatePreset(ctx, CreatePresetRequest{Name: names[i], GPUTiers: []string{"T4"}}, "test")
					done <- err
				}()
			}
			wait(2)
			release()
			ok, rejected := 0, 0
			for range 2 {
				if err := <-done; err == nil {
					ok++
				} else if errors.Is(err, wantErr) {
					rejected++
				} else {
					t.Fatalf("预设保存返回意外错误：%v", err)
				}
			}
			all, err := svc.ListPresets(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var audits int
			if err := svc.store.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_logs WHERE action='racer.preset_created' AND status='ok'").Scan(&audits); err != nil {
				t.Fatal(err)
			}
			if ok != 1 || rejected != 1 || len(all) != startCount+1 || audits != 1 {
				t.Errorf("并发保存成功 %d、被拒 %d、总数 %d、成功审计 %d；期望 1/1/%d/1", ok, rejected, len(all), audits, startCount+1)
			}
		})
	}
}

func TestPresetCreateAndRestorePreserveNameOwnership(t *testing.T) {
	svc := presetAdmissionService(t)
	ctx := t.Context()
	restore := ledger.NewService(svc.store, svc.vault, core.Settings{Mode: core.ModeSimulation})
	snapshot := ledger.RedactedBackupSnapshot{SchemaVersion: "v2", Redacted: true, RacerPresets: []ledger.BackupPresetItem{
		{ID: "imported-fixture", Name: "morning", Description: "恢复的设置", GPUTiers: []string{"L4"}},
	}}
	wait, release := holdPresetWrites(t, svc.store)
	type result struct {
		item PresetOut
		err  error
	}
	created := make(chan result, 1)
	go func() {
		r, err := svc.CreatePreset(ctx, CreatePresetRequest{Name: "Morning", GPUTiers: []string{"T4"}}, "test")
		created <- result{r, err}
	}()
	wait(1)
	restored := make(chan error, 1)
	go func() { _, err := restore.RestoreBackup(ctx, snapshot, "test"); restored <- err }()
	wait(2)
	release()
	if err := <-restored; err != nil {
		t.Fatal(err)
	}
	r := <-created
	if r.err != nil && !errors.Is(r.err, ErrPresetConflict) {
		t.Fatal(r.err)
	}
	wantID := "imported-fixture"
	if r.err == nil {
		wantID = r.item.ID
	}
	// 恢复按名称覆盖，保留已有 ID。多次导入同一份备份仍然只有一条记录。
	if _, err := restore.RestoreBackup(ctx, snapshot, "test"); err != nil {
		t.Fatal(err)
	}
	items, err := svc.ListPresets(ctx)
	if err != nil || len(items) != 1 || items[0].ID != wantID || items[0].Description != "恢复的设置" || len(items[0].GPUTiers) != 1 || items[0].GPUTiers[0] != "L4" {
		t.Errorf("新增与导入交错后未按原有名称覆盖语义保存，记录数 %d，错误 %v", len(items), err)
	}
}
