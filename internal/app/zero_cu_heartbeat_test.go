package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestZeroCUT4WorkerChecksOnlyOfficialSession(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", exe)
	app := newTestApp(t, core.RoleAll, core.ModeLive)
	profileID := "cli-00000000000000000000000000000001"
	profileDir := filepath.Join(app.Settings.DataDir, "cli_profiles", profileID)
	if err := os.MkdirAll(profileDir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"fixture-command-log": "",
		"fixture-sessions":    "[t4test] m-s-t4-test | Hardware: T4 | Shape: STANDARD | Variant: GPU\n",
	} {
		if err := os.WriteFile(filepath.Join(profileDir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`INSERT INTO accounts(id,alias,email,role,status,cli_profile_dir,created_at,updated_at) VALUES('t4','t4','cli-fixture@example.invalid','compute','active','cli-00000000000000000000000000000001','2026-01-01','2026-01-01')`,
		`INSERT INTO cli_account_environments(id,alias,account_id,result_status,balance_synced,expires_at) VALUES('cli-00000000000000000000000000000001','t4','t4','registered',1,'2099-01-01T00:00:00Z')`,
		`INSERT INTO pool_nodes(id,name,account_id,source_type,gpu_type,status,mode,zero_cu_t4,cli_session_name,colab_endpoint,idle_seconds,vram_used_gb,gpu_util_percent,keep_alive_enabled,last_heartbeat_at,created_at,updated_at)
		 VALUES('t4-test','t4','t4','colab','T4-16GB','running','live',1,'t4test','m-s-t4-test',72,3.5,17,1,'2026-01-01T00:00:00Z','2026-01-01','2026-01-01')`,
	} {
		if _, err := app.Store.SQL.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	// 同步账号会持续刷新普通心跳，人工给已有卡开启巡检后应能开始第一次巡检。
	if _, err := app.Store.SQL.Exec("UPDATE pool_nodes SET last_heartbeat_at=? WHERE id='t4-test'", core.UTCNowISO()); err != nil {
		t.Fatal(err)
	}
	count, err := app.Pool.RunKeepAliveTick(t.Context())
	if err != nil || count != 1 {
		t.Fatalf("后台巡检次数 %d，错误 %v", count, err)
	}
	trace, err := os.ReadFile(filepath.Join(profileDir, "fixture-command-log"))
	if err != nil || strings.Join(strings.Fields(string(trace)), " ") != "whoami sessions" {
		t.Errorf("检查在线节点仅应核对身份和会话，实际记录 %q，错误 %v", trace, err)
	}
	var ticks, idle, util int
	var vram float64
	if err := app.Store.Reader().QueryRow("SELECT keep_alive_count,idle_seconds,vram_used_gb,gpu_util_percent FROM pool_nodes WHERE id='t4-test'").Scan(&ticks, &idle, &vram, &util); err != nil || ticks != 1 || idle != 72 || vram != 3.5 || util != 17 {
		t.Errorf("计数 %d，空闲 %d，显存 %g，利用率 %d，错误 %v", ticks, idle, vram, util, err)
	}
	// 用户主动探测仍使用原有遥测路径；替身只记录命令，不连接外部服务。
	if _, err := app.Pool.HeartbeatNode(t.Context(), "t4-test", "test"); err != nil {
		t.Fatal(err)
	}
	trace, err = os.ReadFile(filepath.Join(profileDir, "fixture-command-log"))
	if err != nil || !strings.Contains(string(trace), "ssh\n") {
		t.Fatalf("主动探测未执行遥测：%q，错误 %v", trace, err)
	}
}
