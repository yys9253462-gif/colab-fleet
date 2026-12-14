package accounts

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/cu"
)

func TestR35LegacyMicrosecondCharges(t *testing.T) {
	_, store, _, _ := newTestEnv(t, core.ModeLive)
	ctx := t.Context()
	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	instant := time.Date(2026, 12, 10, 2, 0, 0, 500000000, time.UTC)
	for i, raw := range []string{"2026-12-10 02:00:00.500000", "2026-12-10 02:00:00,500000", "2026-12-10T02:00:00.500000", "2026-12-10T02:00:00,500000Z"} {
		if got, ok := core.ParseUTCTimestamp(raw); !ok || !got.Equal(instant) {
			t.Errorf("原始时间 %q 解析为 %v", raw, got)
		}
		if _, err := tx.Exec("INSERT INTO ledger_records(id,account_id,gpu_type,mode,note,cu_consumed,created_at) VALUES(?,'a','T4','live','fixture',1,?)", i, raw); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO pool_nodes(id,name,account_id,gpu_type,status,cu_per_hour,last_heartbeat_at,created_at,updated_at,stopped_at)
 VALUES('peer','peer','a','T4','stopped',4,'','2026-12-10 02:00:00.499999','','2026-12-10 02:00:00,500001')`); err != nil {
		t.Fatal(err)
	}
	charges, _, err := cu.StopCharges(ctx, tx, "a", "node", "fixture", instant, instant)
	if err != nil || len(charges) != 4 {
		t.Fatalf("预期四笔，得到 %d，%v", len(charges), err)
	}
	for _, charge := range charges {
		if charge.Amount != 1 || charge.OtherRates != 4 {
			t.Errorf("遗漏同时间卡费率 %+v", charge)
		}
	}
}

func TestR35StopChargesUTCWindow(t *testing.T) {
	_, store, _, _ := newTestEnv(t, core.ModeLive)
	tx, err := store.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO ledger_records(id,account_id,gpu_type,mode,note,cu_consumed,created_at)
 VALUES('east','a','T4','live','fixture',2,'2026-12-10T01:00:00+14:00'),('west','a','T4','live','fixture',3,'2026-12-08T23:00:00-12:00')`); err != nil {
		t.Fatal(err)
	}
	for _, stamp := range []string{"2026-12-10T01:00:00+14:00", "2026-12-08T23:00:00-12:00"} {
		instant, err := time.Parse(time.RFC3339, stamp)
		if err != nil {
			t.Fatal(err)
		}
		charges, _, err := cu.StopCharges(t.Context(), tx, "a", "node", "fixture", instant, instant)
		if err != nil || len(charges) != 2 {
			t.Errorf("窗口 %s 只取回 %d 条，%v", stamp, len(charges), err)
		}
	}
}

func TestR35StopPrecisionUpgradeAndDelayedBilling(t *testing.T) {
	_, store, _, _ := newTestEnv(t, core.ModeLive)
	ctx := t.Context()
	p, err := goose.NewProvider(goose.DialectSQLite3, store.SQL, os.DirFS(filepath.Join("..", "..", "infra", "db", "migrations")), goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.DownTo(ctx, 33); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`INSERT INTO pool_nodes(id,name,account_id,gpu_type,status,cu_per_hour,verified_stopped,last_heartbeat_at,created_at,updated_at,stopped_at) VALUES
 ('peer','peer','a','T4','stopped',4,1,'','2026-12-10T01:00:00.500Z','2026-12-10T01:05:00Z','2026-12-10T01:00:00Z'),
 ('prior','prior','b','T4','stopped',4,1,'','2026-12-10T00:00:00Z','2026-12-10T01:00:00Z','2026-12-10T02:30:00Z'),
 ('unknown','unknown','c','T4','stopped',4,1,'','2026-12-10T01:00:00.500Z','2026-12-10T01:05:00Z','2026-12-10T01:00:00Z'),
 ('known','known','d','T4','stopped',4,1,'','2026-12-10T00:00:00Z','2026-12-10T01:05:00Z','2026-12-10T01:00:00.56Z');
 INSERT INTO audit_logs(id,resource,action,status,created_at) VALUES
 ('confirm','peer','pool.node_stopped','ok','2026-12-10T09:00:00.900+08:00'),
 ('old','prior','pool.node_stopped','ok','2026-12-10 00:00:01'),
 ('invalid','unknown','pool.node_stopped','error','2026-12-10T01:00:00.999Z'),
 ('later','known','pool.node_stopped','ok','2026-12-10T01:00:00.900Z');
 INSERT INTO accounts(id,alias,email,cu_balance,created_at,updated_at) VALUES('a','fixture','fixture@example.invalid',41,'','');
 INSERT INTO ledger_records(id,account_id,gpu_type,mode,note,cu_consumed,created_at) VALUES('l','a','T4','live','fixture',2,'2026-12-10 01:00:00.700');`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := store.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		for id, want := range map[string]string{"peer": "2026-12-10T01:00:00.9Z", "prior": "2026-12-10T02:30:00Z", "unknown": "2026-12-10T01:00:00Z", "known": "2026-12-10T01:00:00.56Z"} {
			var got string
			if err := store.SQL.QueryRow("SELECT stopped_at FROM pool_nodes WHERE id=?", id).Scan(&got); err != nil || got != want {
				t.Errorf("停机时间 %s 得到 %q 预期 %q：%v", id, got, want, err)
			}
		}
		var intact bool
		if err := store.SQL.QueryRow("SELECT (SELECT COUNT(*) FROM ledger_records)=1 AND (SELECT cu_consumed FROM ledger_records WHERE id='l')=2 AND (SELECT cu_balance FROM accounts WHERE id='a')=41").Scan(&intact); err != nil || !intact {
			t.Fatal("历史流水或余额被改写", err)
		}
		if _, err := p.DownTo(ctx, 33); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	tx, err := store.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	start := time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC)
	card, err := lookupStoppedNodeForDelayedBillingTx(ctx, tx, "a", start, start.Add(time.Second), 0.1)
	if err != nil || card == nil || card.id != "peer" {
		t.Errorf("延迟出账丢失同秒启停卡 %v %v", card, err)
	}
	charges, _, err := cu.StopCharges(ctx, tx, "a", "other", "fixture", start, start.Add(time.Second))
	if err != nil || len(charges) != 1 || charges[0].OtherRates != 4 {
		t.Errorf("同秒分摊漏卡 %v %v", charges, err)
	}
}
