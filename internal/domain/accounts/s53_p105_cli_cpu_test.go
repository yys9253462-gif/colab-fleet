package accounts

import (
	"context"
	"os"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// 用测试夹具 CLI 注册一个原生命令行账号，注册时按给定用量与会话清单完成首轮同步。
func s53RegisterCLIAccount(t *testing.T, s *Service, usage, sessions string) (string, string) {
	t.Helper()
	ctx := context.Background()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)
	start, err := s.startCLIEnvironment(ctx, "s53 cli")
	if err != nil {
		t.Fatal(err)
	}
	dir, finish, err := BeginCLIProfileLogin(ctx, s.store, s.settings.DataDir, start.EnvironmentID)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIReply(t, dir, "whoami", "Email: s53@example.test\nScopes:\n - https://www.googleapis.com/auth/colaboratory\n - https://www.googleapis.com/auth/userinfo.email")
	writeCLIReply(t, dir, "usage", usage)
	writeCLIReply(t, dir, "sessions", sessions)
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	out, err := s.completeCLIEnvironment(ctx, start.EnvironmentID)
	if err != nil || out.Status != "registered" {
		t.Fatalf("registered = %+v, %v", out, err)
	}
	return out.AccountID, dir
}

// P1-05：原生命令行账号的无卡 None 会话不能入池、不能分走真实显卡燃速、不能算作已持卡。
func TestS53P105CLISyncSkipsNoneSessions(t *testing.T) {
	ctx := context.Background()
	s, store, _, _ := newTestEnv(t, core.ModeLive)
	id, dir := s53RegisterCLIAccount(t, s,
		"Current balance: 42.15 compute units\nUsage rate: 1.96/hr\nActive assignments: 2",
		"[gpu-session] gpu-endpoint | Hardware: T4 | Shape: Normal | Variant: GPU\n[?] cpu-endpoint | Hardware: None | Shape: Normal | Variant: Default")
	if _, err := s.SyncAccount(ctx, id, "test"); err != nil {
		t.Fatal(err)
	}
	var cpuNodes int
	if err := store.SQL.QueryRow(`SELECT COUNT(*) FROM pool_nodes WHERE account_id=? AND colab_endpoint='cpu-endpoint'`, id).Scan(&cpuNodes); err != nil {
		t.Fatal(err)
	}
	var t4Rate float64
	if err := store.SQL.QueryRow(`SELECT cu_per_hour FROM pool_nodes WHERE account_id=? AND colab_endpoint='gpu-endpoint'`, id).Scan(&t4Rate); err != nil {
		t.Fatal(err)
	}
	acc, err := s.GetAccount(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if cpuNodes != 0 || t4Rate != 1.96 || acc.ActiveGPUCount != 1 {
		t.Fatalf("无卡会话入池或摊薄燃速：cpu_nodes=%d t4_rate=%.2f active_gpu=%d", cpuNodes, t4Rate, acc.ActiveGPUCount)
	}

	// 只剩无卡笔记本时，账号不能被判定为已持卡。
	writeCLIReply(t, dir, "usage", "Current balance: 42.15 compute units\nUsage rate: 0.00/hr\nActive assignments: 1")
	writeCLIReply(t, dir, "sessions", "[?] cpu-endpoint | Hardware: None | Shape: Normal | Variant: Default")
	if _, err := store.SQL.Exec(`UPDATE pool_nodes SET created_at='2000-01-01' WHERE account_id=?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncAccount(ctx, id, "test"); err != nil {
		t.Fatal(err)
	}
	if acc, err = s.GetAccount(ctx, id); err != nil || acc.ActiveGPUCount != 0 {
		t.Fatalf("只开无卡笔记本仍判定已持卡：active_gpu=%d err=%v", acc.ActiveGPUCount, err)
	}
}

// 升级前已入池的 None/VARIANT_CPU/空型号旧行不能算作已持卡。
func TestS53P105OccupiedCountIgnoresLegacyCPURows(t *testing.T) {
	ctx := context.Background()
	s, store, _, _ := newTestEnv(t, core.ModeLive)
	a, err := s.CreateAccount(ctx, AccountCreateInput{Alias: "旧行", Email: "legacy-cpu@example.invalid", CUBalance: 10}, "test")
	if err != nil {
		t.Fatal(err)
	}
	for i, gpu := range []string{"None", "VARIANT_CPU", " ", "cpu"} {
		ep := "legacy-ep-" + string(rune('a'+i))
		if _, err := store.SQL.Exec(`INSERT INTO pool_nodes(id,name,source_type,account_id,gpu_type,status,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at) VALUES (?,?,'colab',?,?,'running',?,'live','2000-01-01T00:00:00Z','2000-01-01T00:00:00Z','2000-01-01T00:00:00Z')`, ep, ep, a.ID, gpu, ep); err != nil {
			t.Fatal(err)
		}
	}
	acc, err := s.GetAccount(ctx, a.ID)
	if err != nil || acc.ActiveGPUCount != 0 {
		t.Fatalf("无卡旧行被计为已持卡：active_gpu=%d err=%v", acc.ActiveGPUCount, err)
	}
}

// 同账号一张 T4 与一个无卡会话并存时，官方燃速全部归 T4。
func TestS53P105BurnSplitIgnoresCPUNodes(t *testing.T) {
	got := DistributeOfficialBurnRate([]rateNode{{ID: "a-t4", GPUType: "T4"}, {ID: "b-cpu", GPUType: "None"}, {ID: "c-cpu", GPUType: "CPU", CUPerHour: 0.66}}, 1.96)
	if got["a-t4"] != 1.96 || got["b-cpu"] != 0 || got["c-cpu"] != 0 {
		t.Fatalf("燃速被无卡节点摊薄：%v", got)
	}
	// 只有无卡会话时保留原有行为，官方燃速仍记在该会话上。
	if only := DistributeOfficialBurnRate([]rateNode{{ID: "b-cpu", GPUType: "CPU"}}, 0.08); only["b-cpu"] != 0.08 {
		t.Fatalf("单个无卡会话燃速 = %v", only)
	}
}

// 同步实扣分摊：T4 与无卡会话并存时，官方降幅全部记到 T4。
func TestS53P105SyncDebitIgnoresCPUNodes(t *testing.T) {
	ctx := context.Background()
	s, store, _, _ := newTestEnv(t, core.ModeLive)
	a, err := s.CreateAccount(ctx, AccountCreateInput{Alias: "混合", Email: "mixed-cpu@example.invalid", CUBalance: 10}, "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range [][]any{{"n-a-t4", "T4", 1.96}, {"n-b-cpu", "CPU", 0.0}} {
		if _, err := store.SQL.Exec(`INSERT INTO pool_nodes(id,name,source_type,account_id,gpu_type,cu_per_hour,status,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at) VALUES (?,?,'colab',?,?,?,'running',?,'live','2000-01-01T00:00:00Z','2000-01-01T00:00:00Z','2000-01-01T00:00:00Z')`, row[0], row[0], a.ID, row[1], row[2], row[0]); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := writeBalanceSyncLedgerTx(ctx, tx, a.ID, 10, 8.04, 1.96, 1.96, "2026-01-01T01:00:00Z", "2026-01-01T01:00:00Z", "2026-01-01T00:00:00Z", nil); err != nil {
		t.Fatal(err)
	}
	var cpuDebit, t4Debit float64
	if err := tx.QueryRow(`SELECT COALESCE(SUM(CASE WHEN node_id='n-b-cpu' THEN cu_consumed END),0), COALESCE(SUM(CASE WHEN node_id='n-a-t4' THEN cu_consumed END),0) FROM ledger_records WHERE account_id=?`, a.ID).Scan(&cpuDebit, &t4Debit); err != nil {
		t.Fatal(err)
	}
	if cpuDebit != 0 || t4Debit != 1.96 {
		t.Fatalf("实扣被无卡会话分走：cpu=%.4f t4=%.4f", cpuDebit, t4Debit)
	}
}
